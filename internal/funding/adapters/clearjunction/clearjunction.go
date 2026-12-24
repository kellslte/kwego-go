// Package clearjunction is the Clear Junction adapter for receiving accounts and payins, written
// against the provider's OpenAPI contract (api-docs.clearjunction.com, read 2026-12-10).
package clearjunction

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
)

// Name identifies the provider in accounts, payins and ledger labels.
const Name = "clearjunction"

const dateLayout = "2006-01-02T15:04:05.000Z"

type Config struct {
	BaseURL       string
	APIKey        string
	APIPassword   string
	WalletUUID    string // optional: only some integration scenarios use it
	IBANCountry   string // optional: the contract fixes it to GB
	PostbackURL   string // where allocation notifications are sent
	AllowInsecure bool
	Timeout       time.Duration
}

type Client struct {
	cfg  Config
	base string
	http *http.Client
	clk  clock.Clock
}

func New(cfg Config, clk clock.Clock) (*Client, error) {
	u, err := httpx.ValidateBase(cfg.BaseURL, cfg.AllowInsecure)
	if err != nil {
		return nil, fmt.Errorf("clearjunction: %w", err)
	}
	if cfg.APIKey == "" || cfg.APIPassword == "" || cfg.PostbackURL == "" || (cfg.IBANCountry != "" && cfg.IBANCountry != "GB") {
		return nil, errors.New("clearjunction: key, password and postback URL are required, and the IBAN country can only be GB")
	}
	// The provider calls back over HTTPS only.
	if _, err := httpx.ValidateBase(cfg.PostbackURL, cfg.AllowInsecure); err != nil {
		return nil, fmt.Errorf("clearjunction: postback URL: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	return &Client{cfg: cfg, base: strings.TrimRight(u.String(), "/"), http: httpx.NewClient(cfg.Timeout), clk: clk}, nil
}

var _ app.Provider = (*Client)(nil)

func (c *Client) Name() string { return Name }

// asciiUpper matches PHP's strtoupper, which the signature scheme is defined by: bytes outside
// a-z are left alone.
func asciiUpper(b []byte) []byte {
	out := bytes.Clone(b)
	for i, ch := range out {
		if ch >= 'a' && ch <= 'z' {
			out[i] = ch - ('a' - 'A')
		}
	}
	return out
}

func hexSHA512(b []byte) string {
	h := sha512.Sum512(b)
	return hex.EncodeToString(h[:])
}

// signature is SHA-512 over UPPER(key) + date + UPPER(SHA-512(password)) + UPPER(body).
func signature(apiKey, password, date string, body []byte) string {
	msg := append(asciiUpper([]byte(apiKey)), date...)
	msg = append(msg, asciiUpper([]byte(hexSHA512([]byte(password))))...)
	return hexSHA512(append(msg, asciiUpper(body)...))
}

// bearer is how the contract sends a signature, in requests and notifications alike.
const bearer = "Bearer "

// Verify authenticates a notification over its exact bytes. A bare hash is accepted as well as
// the documented "Bearer " form, because the integration in production receives bare ones. The date is not checked for age: a
// replay only makes us ask the provider again.
func (c *Client) Verify(h http.Header, body []byte) error {
	date, got := h.Get("Date"), strings.ToLower(strings.TrimPrefix(h.Get("Authorization"), bearer))
	keyOK := subtle.ConstantTimeCompare([]byte(h.Get("X-API-KEY")), []byte(c.cfg.APIKey))
	sigOK := subtle.ConstantTimeCompare([]byte(got), []byte(signature(c.cfg.APIKey, c.cfg.APIPassword, date, body)))
	if date == "" || keyOK&sigOK != 1 {
		return errors.New("clearjunction: bad signature")
	}
	return nil
}

// apiError is a refused call: the HTTP status and the provider's error codes, nothing else of
// the body.
type apiError struct {
	status int
	codes  []string
}

func (e apiError) Error() string {
	return fmt.Sprintf("clearjunction: status %d %v", e.status, e.codes)
}

// Error codes of the contract that change what we do. Any other refusal is an unknown outcome:
// notably 012 (duplicate order) and 409 (similar request in progress) mean the order exists.
const (
	codeInvalidRequest = "007"
	codeNotFound       = "016"
)

func hasCode(err error, code string) bool {
	var ae apiError
	return errors.As(err, &ae) && ae.status == http.StatusBadRequest && slices.Contains(ae.codes, code)
}

// call never puts the URL or a response body in an error: both can carry customer data.
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("clearjunction: cannot build the request")
	}
	date := c.clk.Now().UTC().Format(dateLayout)
	req.Header.Set("X-API-KEY", c.cfg.APIKey)
	req.Header.Set("Date", date)
	req.Header.Set("Authorization", bearer+signature(c.cfg.APIKey, c.cfg.APIPassword, date, body))
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return errors.New("clearjunction: transport error")
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := httpx.ReadBody(res.Body)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var body struct {
			Errors []struct {
				Code json.RawMessage `json:"code"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(raw, &body) // an unreadable body leaves no codes: an unknown outcome
		refused := apiError{status: res.StatusCode}
		for _, e := range body.Errors {
			// "007" in the contract, but a bare number in some of its examples.
			refused.codes = append(refused.codes, strings.Trim(string(e.Code), `"`))
		}
		return refused
	}
	if err != nil || json.Unmarshal(raw, out) != nil {
		return errors.New("clearjunction: unreadable response")
	}
	return nil
}

// digits is the phone form the provider is sent in production: no plus, no spaces.
func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, s)
}

type ibanResponse struct {
	ClientOrder string `json:"clientOrder"`
	Status      string `json:"status"`
	IBAN        string `json:"iban"`
}

// result reads an allocation answer for OUR order; anything unrecognised stays pending.
func (r ibanResponse) result(clientOrder string) (app.IBANResult, error) {
	if r.ClientOrder != clientOrder {
		return app.IBANResult{}, errors.New("clearjunction: the answer is for another order")
	}
	switch strings.ToLower(r.Status) {
	case "allocated":
		return app.IBANResult{State: app.IBANAllocated, IBAN: r.IBAN}, nil
	case "declined", "rejected", "failed":
		return app.IBANResult{State: app.IBANDeclined}, nil
	}
	return app.IBANResult{State: app.IBANPending}, nil
}

func (c *Client) CreateIBAN(ctx context.Context, r app.IBANRequest) (app.IBANResult, error) {
	d := r.Details
	a := r.Address
	address := map[string]string{"country": a.Country, "zip": a.PostalCode, "city": a.City, "street": a.Street()}
	document := map[string]string{"type": r.DocumentType, "number": r.DocumentNumber,
		"issuedCountryCode": d.DocumentCountry, "expirationDate": d.DocumentExpiry}
	person := map[string]any{
		"firstName": r.FirstName, "lastName": r.LastName, "email": r.Email,
		"birthDate": r.BirthDate, "address": address, "document": document,
	}
	for field, v := range map[string]string{"middleName": r.MiddleName, "phone": digits(r.Phone), "birthPlace": d.BirthPlace} {
		if v != "" {
			person[field] = v
		}
	}
	if a.State != "" {
		address["state"] = a.State
	}
	order := map[string]any{
		"clientOrder": r.ClientOrder, "postbackUrl": c.cfg.PostbackURL, "ibansGroup": "DEFAULT",
		"registrant": map[string]any{"clientCustomerId": r.CustomerID, "individual": person},
	}
	if c.cfg.WalletUUID != "" {
		order["walletUuid"] = c.cfg.WalletUUID
	}
	if c.cfg.IBANCountry != "" {
		order["ibanCountry"] = c.cfg.IBANCountry
	}
	var out ibanResponse
	err := c.call(ctx, http.MethodPost, "/v7/gate/allocate/v3/create/iban", order, &out)
	if hasCode(err, codeInvalidRequest) {
		return app.IBANResult{}, app.ErrProviderRejected
	}
	if err != nil {
		return app.IBANResult{}, err
	}
	return out.result(r.ClientOrder)
}

// notFound: the contract answers an unknown reference with 400 and code 016. A 404 means a wrong
// path, which must not be read as "never received".
func notFound(err error) error {
	if hasCode(err, codeNotFound) {
		return app.ErrProviderNotFound
	}
	return err
}

func (c *Client) IBANStatus(ctx context.Context, clientOrder string) (app.IBANResult, error) {
	var out ibanResponse
	if err := c.call(ctx, http.MethodGet, "/v7/gate/allocate/v2/status/iban/clientOrder/"+url.PathEscape(clientOrder), nil, &out); err != nil {
		return app.IBANResult{}, notFound(err)
	}
	return out.result(clientOrder)
}

func (c *Client) Payin(ctx context.Context, orderReference string) (domain.Evidence, error) {
	var out struct {
		OrderReference    string      `json:"orderReference"`
		TransactionType   string      `json:"transactionType"`
		Status            string      `json:"status"`
		Currency          string      `json:"currency"`
		OperationCurrency string      `json:"operationCurrency"`
		Amount            json.Number `json:"amount"`
		OperationAmount   json.Number `json:"operationAmount"`
		Returned          bool        `json:"returned"`
		SubStatuses       struct {
			OperStatus       string `json:"operStatus"`
			ComplianceStatus string `json:"complianceStatus"`
		} `json:"subStatuses"`
		Payee struct {
			ClientCustomerID string `json:"clientCustomerId"`
		} `json:"payee"`
		PaymentDetails struct {
			PayeeRequisite struct {
				IBAN          string `json:"iban"`
				SortCode      string `json:"sortCode"`
				AccountNumber string `json:"accountNumber"`
			} `json:"payeeRequisite"`
		} `json:"paymentDetails"`
	}
	if err := c.call(ctx, http.MethodGet, "/v7/gate/status/invoice/orderReference/"+url.PathEscape(orderReference), nil, &out); err != nil {
		return domain.Evidence{}, notFound(err)
	}
	local := digits(out.PaymentDetails.PayeeRequisite.SortCode) + digits(out.PaymentDetails.PayeeRequisite.AccountNumber)
	return domain.Evidence{
		LocalAccount:   local,
		OrderReference: out.OrderReference, TransactionType: out.TransactionType, Status: out.Status,
		OperStatus: out.SubStatuses.OperStatus, ComplianceStatus: out.SubStatuses.ComplianceStatus,
		Currency: out.Currency, OperationCurrency: out.OperationCurrency,
		Amount: out.Amount.String(), OperationAmount: out.OperationAmount.String(),
		Returned: out.Returned, CustomerID: out.Payee.ClientCustomerID, IBAN: out.PaymentDetails.PayeeRequisite.IBAN,
	}, nil
}

type refundStatus struct {
	OrderReference string `json:"orderReference"`
	Related        string `json:"relatedOrderReference"`
	Status         string `json:"status"`
}

func (c *Client) refund(ctx context.Context, refundReference string) (refundStatus, error) {
	var out refundStatus
	if err := c.call(ctx, http.MethodGet, "/v7/gate/status/refund/orderReference/"+url.PathEscape(refundReference), nil, &out); err != nil {
		return out, notFound(err)
	}
	if !strings.EqualFold(out.OrderReference, refundReference) {
		return out, errors.New("clearjunction: the answer is for another refund")
	}
	return out, nil
}

func (c *Client) RefundDeclined(ctx context.Context, refundReference string) (bool, error) {
	out, err := c.refund(ctx, refundReference)
	return strings.EqualFold(out.Status, "declined"), err
}

func (c *Client) RefundedOrder(ctx context.Context, refundReference string) (string, error) {
	out, err := c.refund(ctx, refundReference)
	if err == nil && out.Related == "" {
		err = errors.New("clearjunction: the refund names no original order")
	}
	return out.Related, err
}

// Report reads the transaction report of our wallet, or of the whole account when no wallet is
// configured. The contract documents no paging.
//
// ponytail: one response, bounded by httpx.MaxBody; a report that outgrows it fails the job
// loudly. Shorten the period asked for if volume ever gets there.
func (c *Client) Report(ctx context.Context, from, to time.Time) ([]domain.ReportEntry, error) {
	in := map[string]string{"timestampFrom": from.UTC().Format(time.RFC3339), "timestampTo": to.UTC().Format(time.RFC3339)}
	if c.cfg.WalletUUID != "" {
		in["walletUuid"] = c.cfg.WalletUUID
	}
	var out struct {
		Report []struct {
			OrderReference  string      `json:"orderReference"`
			TransactionType string      `json:"transactionType"`
			OperStatus      string      `json:"operStatus"`
			Amount          json.Number `json:"amount"`
			Currency        string      `json:"currency"`
		} `json:"report"`
	}
	if err := c.call(ctx, http.MethodPost, "/v7/gate/reports/transactionReport", in, &out); err != nil {
		return nil, err
	}
	if out.Report == nil {
		return nil, errors.New("clearjunction: the answer carries no report") // never read as "nothing happened"
	}
	entries := make([]domain.ReportEntry, len(out.Report))
	for i, r := range out.Report {
		if r.OrderReference == "" || r.TransactionType == "" {
			return nil, errors.New("clearjunction: a report row names no order or type")
		}
		entries[i] = domain.ReportEntry{OrderReference: r.OrderReference, Type: r.TransactionType,
			Status: r.OperStatus, Amount: r.Amount.String(), Currency: r.Currency}
	}
	return entries, nil
}
