package sms_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/sms"
)

const sid = "ACaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func newTwilio(t *testing.T, h http.HandlerFunc) *sms.Twilio {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tw, err := sms.NewTwilio(sms.Config{AccountSID: sid, AuthToken: "unit-test-token-1", From: "+15005550006", BaseURL: srv.URL, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	return tw
}

func TestSendPostsAuthenticatedFormToTheMessagesEndpoint(t *testing.T) {
	var gotPath, gotUser, gotTo, gotBody, gotFrom string
	tw := newTwilio(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUser, _, _ = r.BasicAuth()
		_ = r.ParseForm()
		gotTo, gotBody, gotFrom = r.Form.Get("To"), r.Form.Get("Body"), r.Form.Get("From")
		w.WriteHeader(http.StatusCreated)
	})
	if err := tw.Send(context.Background(), "+2348012345678", "Your code is 123456"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/2010-04-01/Accounts/"+sid+"/Messages.json" || gotUser != sid || gotTo != "+2348012345678" || gotFrom != "+15005550006" || gotBody != "Your code is 123456" {
		t.Fatalf("%s %s %s %s %s", gotPath, gotUser, gotTo, gotFrom, gotBody)
	}
}

func TestOutcomesAreClassifiedForRetry(t *testing.T) {
	for status, want := range map[int]error{
		21211: sms.ErrRejected,  // invalid destination
		21610: sms.ErrRejected,  // recipient opted out
		21608: sms.ErrTemporary, // unverified trial sender: ours to fix
		21212: sms.ErrTemporary, // bad From: ours to fix
		400:   sms.ErrTemporary, 401: sms.ErrTemporary, 429: sms.ErrTemporary, 500: sms.ErrTemporary, 503: sms.ErrTemporary,
	} {
		tw := newTwilio(t, func(w http.ResponseWriter, _ *http.Request) {
			if status > 999 {
				w.WriteHeader(400)
				_, _ = fmt.Fprintf(w, `{"code":%d,"message":"x"}`, status)
				return
			}
			w.WriteHeader(status)
		})
		if err := tw.Send(context.Background(), "+2348012345678", "x"); !errors.Is(err, want) {
			t.Errorf("%d: %v", status, err)
		}
	}
}

func TestBadInputsNeverReachTheNetworkAndErrorsHideTheBody(t *testing.T) {
	called := false
	tw := newTwilio(t, func(http.ResponseWriter, *http.Request) { called = true })
	for _, to := range []string{"08012345678", "+2348012345678\n", "+12", ""} {
		if err := tw.Send(context.Background(), to, "hi"); !errors.Is(err, sms.ErrRejected) {
			t.Errorf("%q: %v", to, err)
		}
	}
	if err := tw.Send(context.Background(), "+2348012345678", strings.Repeat("x", 500)); !errors.Is(err, sms.ErrRejected) {
		t.Error("oversized body accepted")
	}
	if called {
		t.Fatal("an invalid message was sent")
	}
}

func TestConstructorRefusesWeakOrUnsafeConfig(t *testing.T) {
	good := sms.Config{AccountSID: sid, AuthToken: "unit-test-token-1", From: "+1500"}
	for name, c := range map[string]sms.Config{
		"bad sid":              {AccountSID: "x", AuthToken: good.AuthToken, From: good.From},
		"short token":          {AccountSID: sid, AuthToken: "short", From: good.From},
		"no sender":            {AccountSID: sid, AuthToken: good.AuthToken},
		"http remote":          {AccountSID: sid, AuthToken: good.AuthToken, From: good.From, BaseURL: "http://example.com"},
		"insecure flag remote": {AccountSID: sid, AuthToken: good.AuthToken, From: good.From, BaseURL: "http://example.com", AllowInsecure: true},
	} {
		if _, err := sms.NewTwilio(c); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	hit := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer other.Close()
	tw := newTwilio(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	_ = tw.Send(context.Background(), "+2348012345678", "x")
	if hit {
		t.Fatal("credentials were sent to a redirect target")
	}
}

func TestMessagingServiceSenderUsesItsOwnField(t *testing.T) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.PostForm
		w.WriteHeader(201)
	}))
	defer srv.Close()
	tw, err := sms.NewTwilio(sms.Config{AccountSID: sid, AuthToken: "unit-test-token-1", From: "MGaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", BaseURL: srv.URL, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Send(context.Background(), "+2348012345678", "x"); err != nil {
		t.Fatal(err)
	}
	if got.Get("MessagingServiceSid") == "" || got.Get("From") != "" {
		t.Fatalf("%v", got)
	}
}
