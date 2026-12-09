package httpprovider

import (
	"encoding/json"
	"errors"
	"net/url"

	"github.com/kwegofx/kwegofx/internal/payout/app"
)

// Reference is the worked example dialect: a small, sane JSON payout API.
// COPY THIS FILE to start a new provider, then change the paths, field names and
// status words to match that provider's documentation. See README "Add a provider".
//
//	POST /v1/payouts                        201/200 {"id","status":"accepted"}   422/400 {"status":"rejected","code"}
//	GET  /v1/payouts/by-reference/{ref}     200 {"id","status":"pending|processing|paid|failed","code"}   404 unknown
//	webhook body                            {"reference","status":"paid|failed|pending|processing","id","code"}
type Reference struct{}

var (
	_ Dialect      = Reference{}
	_ EventDialect = Reference{}
)

type refDestination struct {
	BankCode      string `json:"bank_code"`
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
	Country       string `json:"country"`
}

func (Reference) SubmitCall(r app.SubmitRequest) (Call, error) {
	body, err := json.Marshal(struct {
		Reference   string         `json:"reference"` // our claim key: the provider's idempotency reference
		Amount      string         `json:"amount"`    // decimal string in major units, never a float
		Currency    string         `json:"currency"`
		Destination refDestination `json:"destination"`
	}{
		Reference: r.ClaimKey, Amount: r.Amount.String(), Currency: r.Amount.Currency().Code(),
		Destination: refDestination{r.Destination.BankCode, r.Destination.AccountNumber, r.Destination.AccountName, r.Destination.Country},
	})
	if err != nil {
		return Call{}, errors.New("encode") // never include the payload in an error
	}
	return Call{Method: "POST", Path: "/v1/payouts", Body: body}, nil
}

type refReply struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Code   string `json:"code"`
}

func (Reference) ParseSubmit(status int, body []byte) app.SubmitResult {
	var r refReply
	if json.Unmarshal(body, &r) != nil {
		return app.SubmitResult{} // malformed: unknown, never a guess
	}
	switch {
	case (status == 200 || status == 201) && r.Status == "accepted" && r.ID != "":
		return app.SubmitResult{Outcome: app.Accepted, Reference: r.ID}
	case (status == 400 || status == 422) && r.Status == "rejected":
		return app.SubmitResult{Outcome: app.Rejected, Code: r.Code}
	}
	return app.SubmitResult{} // 401, 403, 409, 404, odd bodies: not proof either way
}

func (Reference) LookupCall(claimKey string) (Call, error) {
	return Call{Method: "GET", Path: "/v1/payouts/by-reference/" + url.PathEscape(claimKey)}, nil
}

func (Reference) ParseLookup(status int, body []byte) app.LookupResult {
	if status != 200 {
		return app.LookupResult{} // 404 is "never heard of it", which is not proof of non-submission
	}
	var r refReply
	if json.Unmarshal(body, &r) != nil {
		return app.LookupResult{}
	}
	switch r.Status {
	case "pending", "processing":
		return app.LookupResult{Status: app.LookupPending, Reference: r.ID}
	case "paid":
		return app.LookupResult{Status: app.LookupSettled, Reference: r.ID}
	case "failed":
		return app.LookupResult{Status: app.LookupFailed, Code: r.Code}
	}
	return app.LookupResult{}
}

// ErrIgnoreEvent: a verified event that carries no outcome yet (still processing).
var ErrIgnoreEvent = errors.New("httpprovider: event carries no outcome")

// ErrBadEvent: a verified but unusable event body.
var ErrBadEvent = errors.New("httpprovider: unusable event")

// EventDialect reads a webhook body that has ALREADY passed signature verification.
// The returned event has no Provider: the webhook handler sets it from the endpoint
// whose secret verified the call, so it can never be supplied by the sender.
type EventDialect interface {
	ParseEvent(body []byte) (app.ProviderEvent, error)
}

func (Reference) ParseEvent(body []byte) (app.ProviderEvent, error) {
	var e struct {
		Reference string `json:"reference"`
		refReply
	}
	if json.Unmarshal(body, &e) != nil || e.Reference == "" {
		return app.ProviderEvent{}, ErrBadEvent
	}
	switch e.Status {
	case "paid":
		if e.ID == "" {
			return app.ProviderEvent{}, ErrBadEvent // settlement without the provider's own id is not proof
		}
		return app.ProviderEvent{ClaimKey: e.Reference, Settled: true, Reference: e.ID, StrictRef: true}, nil // Reference: one id everywhere
	case "failed":
		return app.ProviderEvent{ClaimKey: e.Reference, Code: cleanCode(e.Code, "provider_failed")}, nil
	case "pending", "processing":
		return app.ProviderEvent{}, ErrIgnoreEvent
	}
	return app.ProviderEvent{}, ErrBadEvent
}
