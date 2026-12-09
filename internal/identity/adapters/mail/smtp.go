// Package mail sends identity email over SMTP, as the Laravel app does (MAIL_HOST, port, user,
// password, encryption). Standard library only. Credentials are only ever offered over TLS; plain
// SMTP is accepted solely for a loopback host (a local test server).
package mail

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
)

type Encryption string

const (
	StartTLS Encryption = "starttls" // connect in clear, upgrade before anything else (port 587)
	Implicit Encryption = "ssl"      // TLS from the first byte (port 465)
	None     Encryption = "none"     // loopback only
)

type Config struct {
	Host       string
	Port       string
	Username   string
	Password   string
	Encryption Encryption
	FromEmail  string
	FromName   string
	Timeout    time.Duration
	Clock      clock.Clock
	TLS        *tls.Config // tests only (trust a test CA); nil in production
}

var (
	ErrRejected  = errors.New("mail: the server refused the message")
	ErrTemporary = errors.New("mail: the mail server is temporarily unavailable")
)

type SMTP struct{ cfg Config }

func NewSMTP(cfg Config) (*SMTP, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.Port == "" {
		cfg.Port = "587"
	}
	if cfg.Encryption == "" {
		cfg.Encryption = StartTLS
	}
	from, err := mail.ParseAddress(cfg.FromEmail)
	if err != nil || from.Name != "" || cfg.Host == "" || cfg.Clock == nil {
		return nil, errors.New("smtp: host, a bare from address and a clock are required")
	}
	switch cfg.Encryption {
	case StartTLS, Implicit:
	case None:
		if !httpx.IsLoopbackHost(cfg.Host) {
			return nil, errors.New("smtp: unencrypted SMTP is only allowed to a loopback host")
		}
	default:
		return nil, errors.New("smtp: encryption must be starttls, ssl or none")
	}
	if cfg.Username != "" && cfg.Encryption == None {
		return nil, errors.New("smtp: credentials are never sent without TLS")
	}
	if strings.ContainsAny(cfg.FromName, "\r\n") || strings.ContainsAny(cfg.Username+cfg.Password, "\r\n") {
		return nil, errors.New("smtp: control characters in configuration")
	}
	return &SMTP{cfg: cfg}, nil
}

// Send delivers a plain-text message. to must be a bare address; subject and body are sanitised so
// a recipient-controlled value can never inject headers or extra recipients.
func (s *SMTP) Send(ctx context.Context, to, subject, body string) error {
	rcpt, err := mail.ParseAddress(to)
	if err != nil || rcpt.Name != "" || rcpt.Address != to || strings.ContainsAny(to, "\r\n<>,;") {
		return ErrRejected
	}
	msg := s.build(to, subject, body)

	d := net.Dialer{Timeout: s.cfg.Timeout}
	addr := net.JoinHostPort(s.cfg.Host, s.cfg.Port)
	tlsCfg := s.cfg.TLS
	if tlsCfg == nil {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tlsCfg = tlsCfg.Clone()
	tlsCfg.ServerName = s.cfg.Host

	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return ErrTemporary
	}
	deadline := time.Now().Add(s.cfg.Timeout) //nolint:forbidigo // a wall-clock I/O deadline, not business time
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	if s.cfg.Encryption == Implicit {
		conn = tls.Client(conn, tlsCfg)
	}
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		_ = conn.Close()
		return ErrTemporary
	}
	defer func() { _ = c.Close() }()
	if s.cfg.Encryption == StartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return ErrTemporary // never downgrade: refuse to continue in clear
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return ErrTemporary
		}
	}
	if s.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)); err != nil {
			return ErrTemporary // our credentials: an operator problem, not this recipient's
		}
	}
	if err := c.Mail(s.cfg.FromEmail); err != nil {
		return ErrTemporary // our sender address or policy: an operator problem, not the recipient's
	}
	if err := c.Rcpt(to); err != nil {
		return classifyRecipient(err)
	}
	w, err := c.Data()
	if err != nil {
		return ErrTemporary
	}
	if _, err := io.WriteString(w, msg); err != nil {
		return ErrTemporary
	}
	if err := w.Close(); err != nil {
		return ErrTemporary // after DATA the outcome can be unknown; callers retry, duplicates are harmless codes
	}
	_ = c.Quit()
	return nil
}

// classifyRecipient: only a refusal of THIS recipient is definitive (no such mailbox, bad
// address) and says so with an enhanced 5.1.x status. A bare 550 ("relay not permitted"), 5.7.x
// (policy, relay, authentication) and anything else may describe us or the server, so they retry
// and surface to the operator instead of silently dropping the code.
func classifyRecipient(err error) error {
	var te *textproto.Error
	if errors.As(err, &te) && (te.Code == 550 || te.Code == 551 || te.Code == 553) && strings.HasPrefix(te.Msg, "5.1.") {
		return ErrRejected
	}
	return ErrTemporary
}

func (s *SMTP) build(to, subject, body string) string {
	clean := func(v string) string {
		return strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == 0 {
				return ' '
			}
			return r
		}, v)
	}
	from := (&mail.Address{Name: clean(s.cfg.FromName), Address: s.cfg.FromEmail}).String()
	domain := s.cfg.FromEmail[strings.LastIndex(s.cfg.FromEmail, "@")+1:]
	now := s.cfg.Clock.Now().UTC()
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", from)
	h("To", to)
	h("Subject", mime.QEncoding.Encode("utf-8", clean(subject)))
	h("Date", now.Format(time.RFC1123Z))
	h("Message-ID", fmt.Sprintf("<%s.%d@%s>", base64.RawURLEncoding.EncodeToString([]byte(now.Format(time.RFC3339Nano)+to)), now.UnixNano(), domain))
	h("MIME-Version", "1.0")
	h("Content-Type", `text/plain; charset="utf-8"`)
	h("Content-Transfer-Encoding", "quoted-printable")
	h("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")))
	_ = qp.Close()
	return b.String()
}
