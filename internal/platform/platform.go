// Package platform is what every platform adapter shares: the draft a
// template renders into, the result of sending it, and the Adapter interface.
package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/secrets"
)

// Problem is something the preview has to show. An "error" blocks the send
// for that target; a "warn" doesn't; an "info" is only a note.
type Problem struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Draft is one target's message, rendered and measured.
type Draft struct {
	SendID   string    `json:"send_id"`
	At       time.Time `json:"at"`
	Target   string    `json:"target"`
	Kind     string    `json:"kind"`
	Text     string    `json:"text"`
	Count    int       `json:"count"`
	Max      int       `json:"max"`
	Unit     string    `json:"unit"`
	Mentions []string  `json:"mentions,omitempty"`
	// Image is the address of a picture to post with the text, for
	// platforms that want one (Instagram). Rendered from the target's
	// image_url.
	Image    string    `json:"image,omitempty"`
	Problems []Problem `json:"problems,omitempty"`
	// Attempt is 1 for the first send, 2 for the first retry, and so on.
	Attempt int `json:"attempt"`
}

// Blocked reports whether a Problem stops this draft going out.
func (d Draft) Blocked() bool {
	for _, p := range d.Problems {
		if p.Level == "error" {
			return true
		}
	}
	return false
}

// State is how a send to one target ended.
type State string

const (
	// Sent: the platform took it.
	Sent State = "sent"
	// Failed: the platform said no, or it never reached the platform. Safe
	// to retry.
	Failed State = "failed"
	// Unknown: the request went out and no answer came back. It may have
	// posted.
	Unknown State = "unknown"
	// Skipped: a preview error blocked it.
	Skipped State = "skipped"
)

// Result is how a send to one target ended.
type Result struct {
	State      State         `json:"state"`
	At         time.Time     `json:"at"`
	URL        string        `json:"url,omitempty"`
	ID         string        `json:"id,omitempty"`
	Error      string        `json:"error,omitempty"`
	Note       string        `json:"note,omitempty"`
	RetryAfter time.Duration `json:"retry_after,omitempty"`
}

// Health is whether a target is ready to send.
type Health struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"` // "connected as @x", "no webhook stored"
}

// Adapter sends to one target.
type Adapter interface {
	// Render measures text for this platform and lists its problems. It
	// does no I/O.
	Render(d Draft) Draft
	// Send posts a rendered draft.
	Send(ctx context.Context, d Draft) Result
	// Check says whether the stored secret still works.
	Check(ctx context.Context) Health
	// Login checks a secret a person typed in, and stores it.
	Login(ctx context.Context, secret string) (Health, error)
}

// Interactive is an adapter whose login is a flow in the browser rather
// than a secret typed in. secret is what Kind.Prompt asked for first, if
// anything. show tells the person where to go and what to enter;
// LoginInteractive returns once they have, or ctx ends.
type Interactive interface {
	LoginInteractive(ctx context.Context, secret string, show func(DeviceCode)) (Health, error)
}

// SecretKeeper is an adapter that keeps the app secret Kind.Prompt asked
// for alongside its sign-in. login reuses it, from this target or another
// with the same client_id, instead of asking again.
type SecretKeeper interface {
	KeptSecret() string // "" when there's none
}

// Pasted is an adapter whose browser login ends on a page that doesn't
// load: Meta only redirects to https, and nothing listens there. The person
// copies that page's address and paste returns it.
type Pasted interface {
	LoginPasted(ctx context.Context, secret string, show func(DeviceCode), paste func() (string, error)) (Health, error)
}

// DeviceCode is what a person needs to finish a browser login.
type DeviceCode struct {
	URL      string // open this
	UserCode string // and enter this; empty when there's nothing to type
	// Paste: the browser ends on a page that doesn't load, and the person
	// copies its address back (platform.Pasted). Otherwise the adapter
	// catches the sign-in itself.
	Paste     bool
	ExpiresIn time.Duration
}

// Deps are what an adapter is built from.
type Deps struct {
	ID      string
	Target  config.Target
	Secrets secrets.Store
	HTTP    *http.Client
}

// Kind is one platform.
type Kind struct {
	Name string
	// Prompt is what `announcer login` asks for.
	Prompt string
	New    func(Deps) Adapter
}

// ErrNotLoggedIn is what a send says when nothing is stored for a target.
var ErrNotLoggedIn = errors.New("not logged in: run `announcer login <target>`")

// HTTPError is a platform's refusal.
type HTTPError struct {
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

// ReadError turns a non-2xx response into an *HTTPError, with at most 300
// bytes of the body as the message. The body is the platform's, never ours,
// so it can't hold our secret; it's still cut short so a page of HTML
// doesn't end up in history.
func ReadError(resp *http.Response, message func([]byte) string) *HTTPError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	e := &HTTPError{Status: resp.StatusCode, RetryAfter: RetryAfter(resp.Header.Get("Retry-After"))}
	if message != nil {
		e.Message = message(body)
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
	}
	if len(e.Message) > 300 {
		e.Message = e.Message[:300] + "…"
	}
	return e
}

// RetryAfter reads a Retry-After header in seconds (fractions allowed).
func RetryAfter(h string) time.Duration {
	if h == "" {
		return 0
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(h), 64)
	if err != nil || f < 0 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

// Outcome turns a send's error into a Result. An error from the platform, or
// one from before the request left (no DNS, no connection), is Failed. Any
// other transport error happened after the request may have gone out, so
// it's Unknown.
func Outcome(err error) Result {
	r := Result{At: time.Now().UTC(), Error: Redact(err.Error())}
	var he *HTTPError
	switch {
	case errors.As(err, &he):
		r.State = Failed
		r.RetryAfter = he.RetryAfter
	case errors.Is(err, ErrNotLoggedIn), neverSent(err):
		r.State = Failed
	default:
		r.State = Unknown
	}
	return r
}

// NeverSent is an error that happened before a request was written.
type NeverSent struct{ Err error }

func (e NeverSent) Error() string { return e.Err.Error() }
func (e NeverSent) Unwrap() error { return e.Err }

func neverSent(err error) bool {
	var ns NeverSent
	if errors.As(err, &ns) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	return false
}

// Redact removes anything that looks like a credential from text bound for a
// person or for history: URL query strings and userinfo, Discord webhook
// tokens, and bearer tokens.
func Redact(s string) string {
	s = webhookPath.ReplaceAllString(s, "/webhooks/$1/…")
	s = bearer.ReplaceAllString(s, "Bearer …")
	return urlish.ReplaceAllStringFunc(s, func(m string) string {
		m = userinfo.ReplaceAllString(m, "//…@")
		return query.ReplaceAllString(m, "?…")
	})
}
