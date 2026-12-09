// Package meta posts to Meta's three: Threads, a Facebook Page, and an
// Instagram professional account. One Meta app at developers.facebook.com
// covers all three, with the Threads, Instagram and Pages use cases.
//
// Sign-in is OAuth with a redirect Meta insists is https. announcer doesn't
// serve https, so the browser ends on https://localhost:7467/callback/meta,
// a page that doesn't load, and the person pastes that address back. The
// code in it is single-use and lasts minutes; the state in it has to match
// the one announcer sent.
//
// Tokens go in the keyring with the app secret, never in config. Threads
// tokens last 60 days and are refreshed as they age. A Page token taken
// from a long-lived user token doesn't expire, and the Instagram account
// linked to that Page posts with it too.
package meta

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
	"github.com/castwright/announcer/internal/textcount"
)

// DefaultVersion is the Graph API version announcer was built against.
// A target's api_version overrides it.
const DefaultVersion = "v27.0"

// BounceRedirect is the redirect URI announcer uses unless a target says
// otherwise. Meta only redirects to https, and announcer doesn't serve
// https, so this static page (docs/meta-callback.html, on GitHub Pages)
// forwards the browser to http://127.0.0.1:<port>/callback/meta, where
// `announcer login` is listening. The port rides in the state.
const BounceRedirect = "https://castwright.github.io/announcer/meta-callback.html"

// PasteRedirect is the fallback for a browser on another computer: nothing
// loads there, and the person pastes that page's address back.
const PasteRedirect = "https://localhost:7467/callback/meta"

// DefaultRedirect is the redirect URI the Meta app has to list.
const DefaultRedirect = BounceRedirect

// graphMessage reads Meta's error shape:
// {"error":{"message":"…","type":"OAuthException","code":190}}.
func graphMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    int    `json:"code"`
			User    string `json:"error_user_msg"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error.Message == "" {
		return ""
	}
	msg := e.Error.Message
	if e.Error.User != "" {
		msg += " (" + e.Error.User + ")"
	}
	if e.Error.Code != 0 {
		return fmt.Sprintf("%s %d: %s", e.Error.Type, e.Error.Code, msg)
	}
	return msg
}

// signInGone reports whether Meta said the token is no good (code 190).
func signInGone(err error) bool {
	var he *platform.HTTPError
	return errors.As(err, &he) && strings.Contains(he.Message, " 190: ")
}

func randomState() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// codeFrom takes the code out of the address the browser ended on. The
// whole address, or just its ?query, will do.
func codeFrom(pasted, state string) (string, error) {
	pasted = strings.TrimSpace(pasted)
	raw := pasted
	if i := strings.IndexByte(pasted, '?'); i >= 0 {
		raw = pasted[i+1:]
	}
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i] // Meta tacks on #_ or #_=_
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", fmt.Errorf("that doesn't look like the address the browser ended on: %w", err)
	}
	if e := q.Get("error"); e != "" {
		why := q.Get("error_description")
		if why == "" {
			why = q.Get("error_reason")
		}
		return "", fmt.Errorf("Meta said %s: %s", e, why)
	}
	if q.Get("state") != state {
		return "", errors.New("that address is from a different sign-in: start again and paste the one this sign-in ends on")
	}
	code := q.Get("code")
	if code == "" {
		return "", errors.New("there's no code in that address")
	}
	return code, nil
}

// authorize sends the person to Meta and returns the code it hands back,
// with the redirect URI it used. With the bounce page as the redirect, it
// listens on a loopback port named in the state and catches the code
// itself; otherwise, or when it can't listen, the person pastes the address
// the browser ended on. dialog builds the link from the redirect and state.
func (b *base) authorize(ctx context.Context, dialog func(redirect, state string) string, show func(platform.DeviceCode), paste func() (string, error)) (code, redirect string, err error) {
	redirect = b.redirect()
	if redirect == BounceRedirect {
		if ln, lerr := net.Listen("tcp", "127.0.0.1:0"); lerr == nil {
			defer ln.Close()
			state := fmt.Sprintf("%d.%s", ln.Addr().(*net.TCPAddr).Port, randomState())
			show(platform.DeviceCode{URL: dialog(redirect, state)})
			code, err = catch(ctx, ln, state)
			return code, redirect, err
		}
	}
	state := randomState()
	show(platform.DeviceCode{URL: dialog(redirect, state), Paste: true})
	pasted, err := paste()
	if err != nil {
		return "", redirect, err
	}
	code, err = codeFrom(pasted, state)
	return code, redirect, err
}

// catch serves /callback/meta on ln until the sign-in with this state comes
// back, or ctx ends. A request with any other state is turned away, and it
// keeps waiting.
func catch(ctx context.Context, ln net.Listener, state string) (string, error) {
	type answer struct {
		code string
		err  error
	}
	got := make(chan answer, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback/meta" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("state") != state {
			http.Error(w, "This sign-in isn't the one announcer is waiting for.", http.StatusBadRequest)
			return
		}
		code, err := codeFrom(r.URL.RawQuery, state)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if err != nil {
			fmt.Fprintf(w, "<p>Sign-in didn't finish: %s. You can close this tab.</p>", html.EscapeString(err.Error()))
		} else {
			io.WriteString(w, "<p>Signed in. You can close this tab and go back to announcer.</p>")
		}
		select {
		case got <- answer{code, err}:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case a := <-got:
		return a.code, a.err
	}
}

// base is what the three adapters share: the keyring entry, the HTTP
// client, the clock.
type base struct {
	deps platform.Deps
	mu   sync.Mutex
	// Now is the clock, for token age.
	Now func() time.Time
}

func newBase(d platform.Deps) base {
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	return base{deps: d, Now: time.Now}
}

func (b *base) load(into any, ok func() bool) error {
	raw, err := b.deps.Secrets.Get(b.deps.ID)
	if errors.Is(err, secrets.ErrNotFound) {
		return platform.ErrNotLoggedIn
	}
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(raw), into) != nil || !ok() {
		return fmt.Errorf("the keyring entry for %s is damaged: run `announcer login %s` again", b.deps.ID, b.deps.ID)
	}
	return nil
}

func (b *base) save(v any) error {
	j, _ := json.Marshal(v)
	return b.deps.Secrets.Set(b.deps.ID, string(j))
}

func (b *base) redirect() string {
	if r := b.deps.Target.RedirectURI; r != "" {
		return r
	}
	return DefaultRedirect
}

func (b *base) version() string {
	if v := b.deps.Target.APIVersion; v != "" {
		return v
	}
	return DefaultVersion
}

// call sends form as the query (GET) or as a form body (POST) and decodes
// a 2xx answer into out. Tokens ride in the form, so a POST never puts one
// in a URL; a GET's URL is redacted before it reaches an error.
func (b *base) call(ctx context.Context, method, u string, form url.Values, out any) error {
	var body io.Reader
	if method == http.MethodGet {
		if len(form) > 0 {
			u += "?" + form.Encode()
		}
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return platform.NeverSent{Err: errors.New(platform.Redact(err.Error()))}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := b.deps.HTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			ue.URL = platform.Redact(ue.URL)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.ReadError(resp, graphMessage)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// firstLink is the first http(s) link in text, for a preview card.
func firstLink(text string) string {
	if u := textcount.URLs(text); len(u) > 0 {
		return text[u[0].Start:u[0].End]
	}
	return ""
}

func empty(d platform.Draft) []platform.Problem {
	if strings.TrimSpace(d.Text) == "" {
		return []platform.Problem{{Level: "error", Code: "empty", Message: "the message is empty"}}
	}
	return nil
}

func browserOnly(name string) error {
	return fmt.Errorf("%s signs in through the browser: run `announcer login` on this computer", name)
}

// days is how long until t, in whole days, for a person.
func days(d time.Duration) string {
	n := int(d.Hours() / 24)
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}
