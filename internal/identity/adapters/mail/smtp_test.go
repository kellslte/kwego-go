package mail_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/mail"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

// fakeSMTP is a minimal server: enough of RFC 5321 to accept one message.
type fakeSMTP struct {
	ln       net.Listener
	mu       sync.Mutex
	from     string
	rcpts    []string
	data     string
	rcptCode string // reply to RCPT, default 250
	starttls *tls.Config
	offerTLS bool
}

func serve(t *testing.T, implicit *tls.Config, f *fakeSMTP) {
	t.Helper()
	var err error
	if implicit != nil {
		f.ln, err = tls.Listen("tcp", "127.0.0.1:0", implicit)
	} else {
		f.ln, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ln.Close() })
	go func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
}

func (f *fakeSMTP) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	w := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
	w("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			if f.offerTLS {
				w("250-fake\r\n250 STARTTLS")
			} else {
				w("250 fake")
			}
		case cmd == "STARTTLS":
			w("220 go ahead")
			tc := tls.Server(c, f.starttls)
			if tc.HandshakeContext(context.Background()) != nil {
				return
			}
			c, r = tc, bufio.NewReader(tc)
			w = func(s string) { _, _ = tc.Write([]byte(s + "\r\n")) }
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			f.mu.Lock()
			f.from = strings.TrimSpace(line[10:])
			f.mu.Unlock()
			w("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			if f.rcptCode != "" {
				w(f.rcptCode)
				continue
			}
			f.mu.Lock()
			f.rcpts = append(f.rcpts, strings.TrimSpace(line[8:]))
			f.mu.Unlock()
			w("250 ok")
		case cmd == "DATA":
			w("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			w("250 queued")
		case cmd == "QUIT":
			w("221 bye")
			return
		default:
			w("250 ok")
		}
	}
}

func port(f *fakeSMTP) string { _, p, _ := net.SplitHostPort(f.ln.Addr().String()); return p }

func selfSigned(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, pool
}

func cfg(f *fakeSMTP, enc mail.Encryption) mail.Config {
	return mail.Config{Host: "127.0.0.1", Port: port(f), Encryption: enc, FromEmail: "no-reply@kwego.example", FromName: "KwegoFx",
		Clock: clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))}
}

func TestDeliversOverLoopbackPlain(t *testing.T) {
	f := &fakeSMTP{}
	serve(t, nil, f)
	s, err := mail.NewSMTP(cfg(f, mail.None))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Send(context.Background(), "ada@example.com", "Your code", "Code: 123456\nExpires in 10 minutes."); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(f.from, "no-reply@kwego.example") || len(f.rcpts) != 1 || !strings.Contains(f.rcpts[0], "ada@example.com") {
		t.Fatalf("%q %v", f.from, f.rcpts)
	}
	for _, want := range []string{"Subject: Your code", "To: ada@example.com", "Content-Type: text/plain", "Code: 123456"} {
		if !strings.Contains(f.data, want) {
			t.Errorf("message lacks %q:\n%s", want, f.data)
		}
	}
}

func TestImplicitTLSAndStartTLSAreVerifiedAndStartTLSIsNeverDowngraded(t *testing.T) {
	tcfg, pool := selfSigned(t)
	f := &fakeSMTP{}
	serve(t, tcfg, f)
	c := cfg(f, mail.Implicit)
	c.TLS = &tls.Config{RootCAs: pool}
	s, _ := mail.NewSMTP(c)
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); err != nil {
		t.Fatalf("implicit TLS: %v", err)
	}
	// Untrusted certificate: refused.
	c.TLS = &tls.Config{RootCAs: x509.NewCertPool()}
	s, _ = mail.NewSMTP(c)
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("untrusted certificate accepted: %v", err)
	}
	// STARTTLS required but not offered: refuse, do not send in clear.
	f2 := &fakeSMTP{offerTLS: false}
	serve(t, nil, f2)
	c2 := cfg(f2, mail.StartTLS)
	s2, _ := mail.NewSMTP(c2)
	if err := s2.Send(context.Background(), "ada@example.com", "s", "b"); err == nil || f2.data != "" {
		t.Fatalf("a message went out without TLS: %v", err)
	}
	// STARTTLS offered and trusted.
	f3 := &fakeSMTP{offerTLS: true, starttls: tcfg}
	serve(t, nil, f3)
	c3 := cfg(f3, mail.StartTLS)
	c3.TLS = &tls.Config{RootCAs: pool}
	s3, _ := mail.NewSMTP(c3)
	if err := s3.Send(context.Background(), "ada@example.com", "s", "b"); err != nil {
		t.Fatalf("starttls: %v", err)
	}
}

func TestHeaderInjectionAndBadRecipientsAreRefused(t *testing.T) {
	f := &fakeSMTP{}
	serve(t, nil, f)
	s, _ := mail.NewSMTP(cfg(f, mail.None))
	for _, to := range []string{"a@b.co\r\nBcc: x@y.z", "a@b.co, c@d.co", "Name <a@b.co>", "not-an-address", ""} {
		if err := s.Send(context.Background(), to, "s", "b"); !errors.Is(err, mail.ErrRejected) {
			t.Errorf("%q: %v", to, err)
		}
	}
	if err := s.Send(context.Background(), "ada@example.com", "Hi\r\nBcc: evil@x.y", "body"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(f.data, "\r\nBcc:") || len(f.rcpts) != 1 {
		t.Fatalf("header injection succeeded:\n%s", f.data)
	}
}

func TestServerRefusalIsDefinitiveAndOutagesAreRetryable(t *testing.T) {
	f := &fakeSMTP{rcptCode: "550 5.1.1 no such user"}
	serve(t, nil, f)
	s, _ := mail.NewSMTP(cfg(f, mail.None))
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrRejected) {
		t.Fatalf("5xx: %v", err)
	}
	f.rcptCode = "550 5.7.1 relay access denied" // ours to fix: must keep retrying, not drop the code
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("policy refusal: %v", err)
	}
	f.rcptCode = "550 relay not permitted" // no enhanced code: could be our relay setup
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("bare 550: %v", err)
	}
	f.rcptCode = "554 transaction failed"
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("non-recipient 5xx: %v", err)
	}
	f.rcptCode = "451 try later"
	if err := s.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("4xx: %v", err)
	}
	dead := cfg(f, mail.None)
	dead.Port = "1" // nothing listens
	s2, _ := mail.NewSMTP(dead)
	if err := s2.Send(context.Background(), "ada@example.com", "s", "b"); !errors.Is(err, mail.ErrTemporary) {
		t.Fatalf("connection refused: %v", err)
	}
}

func TestConfigRefusesUnsafeCombinations(t *testing.T) {
	clk := clock.NewFixed(time.Now())
	base := mail.Config{Host: "smtp.example.com", FromEmail: "no-reply@kwego.example", Clock: clk}
	for name, c := range map[string]mail.Config{
		"plain to a remote host":  {Host: "smtp.example.com", Encryption: mail.None, FromEmail: base.FromEmail, Clock: clk},
		"credentials without TLS": {Host: "127.0.0.1", Encryption: mail.None, Username: "u", Password: "p", FromEmail: base.FromEmail, Clock: clk},
		"bad from":                {Host: base.Host, FromEmail: "nope", Clock: clk},
		"unknown encryption":      {Host: base.Host, Encryption: "tls1.0", FromEmail: base.FromEmail, Clock: clk},
		"newline in from name":    {Host: base.Host, FromEmail: base.FromEmail, FromName: "A\r\nBcc: x", Clock: clk},
	} {
		if _, err := mail.NewSMTP(c); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
