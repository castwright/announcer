package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOutcome(t *testing.T) {
	cases := []struct {
		err  error
		want State
	}{
		{&HTTPError{Status: 400}, Failed},
		{fmt.Errorf("wrapped: %w", &HTTPError{Status: 503}), Failed},
		{ErrNotLoggedIn, Failed},
		{NeverSent{errors.New("bad url")}, Failed},
		{&net.DNSError{Err: "no such host", Name: "x"}, Failed},
		{&net.OpError{Op: "dial", Err: errors.New("refused")}, Failed},
		{&net.OpError{Op: "read", Err: errors.New("reset")}, Unknown},
		{context.DeadlineExceeded, Unknown},
	}
	for _, c := range cases {
		if got := Outcome(c.err); got.State != c.want {
			t.Errorf("Outcome(%v) = %s, want %s", c.err, got.State, c.want)
		}
	}
	if r := Outcome(&HTTPError{Status: 429, RetryAfter: 3 * time.Second}); r.RetryAfter != 3*time.Second {
		t.Errorf("RetryAfter lost: %+v", r)
	}
}

func TestOutcomeFromARealDial(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	_, err := http.Get(addr)
	if got := Outcome(err); got.State != Failed {
		t.Errorf("a refused connection is %s, want failed (%v)", got.State, err)
	}
}

func TestRedact(t *testing.T) {
	in := `Post "https://discord.com/api/webhooks/123456/abcDEF-_.xyz?wait=true": EOF; Bearer eyJhbGciOi.x.y; https://user:pw@h/p?token=s`
	out := Redact(in)
	for _, secret := range []string{"abcDEF", "eyJhbGciOi", "pw@", "token=s"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q survived: %s", secret, out)
		}
	}
	if !strings.Contains(out, "/webhooks/123456/…") {
		t.Errorf("webhook id should stay: %s", out)
	}
}

func TestRetryAfter(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, "2": 2 * time.Second, "0.5": 500 * time.Millisecond, "x": 0, "-1": 0} {
		if got := RetryAfter(in); got != want {
			t.Errorf("RetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestReadError(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Retry-After", "4")
	rec.WriteHeader(429)
	rec.WriteString(strings.Repeat("x", 500))
	e := ReadError(rec.Result(), nil)
	if e.Status != 429 || e.RetryAfter != 4*time.Second || len(e.Message) > 304 {
		t.Errorf("ReadError = %+v", e)
	}
}
