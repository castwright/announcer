// Package youtube posts a line in the live chat of the signed-in channel's
// current broadcast. YouTube's community posts have no public API, so live
// chat is the one place a go-live line can go, and only while a broadcast is
// live.
//
// Sign-in is Google's loopback flow for a "Desktop app" OAuth client: a
// one-off listener on 127.0.0.1, PKCE, and the browser on this computer. The
// client secret of a Desktop client isn't really secret, but it's kept in the
// keyring with the refresh token anyway, not in config.
package youtube

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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

// MaxMessage is YouTube live chat's limit.
const MaxMessage = 200

// Scope lets announcer post in live chat (and read which broadcast is live).
const Scope = "https://www.googleapis.com/auth/youtube"

// Kind registers YouTube.
var Kind = platform.Kind{
	Name:   "youtube",
	Prompt: "The OAuth client's secret",
	New:    func(d platform.Deps) platform.Adapter { return New(d) },
}

// ErrNotLive is what a send says when no broadcast is live.
var ErrNotLive = errors.New("no live broadcast on this channel right now: YouTube chat only exists while you're live")

// Adapter sends to the live chat of one channel's current broadcast.
type Adapter struct {
	deps platform.Deps
	mu   sync.Mutex

	// Where Google lives; tests point these at a fake.
	AuthURL  string
	TokenURL string
	APIBase  string
	// Now is the clock, for token expiry.
	Now func() time.Time
}

// New returns the adapter for one target.
func New(d platform.Deps) *Adapter {
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	return &Adapter{
		deps:     d,
		AuthURL:  "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL: "https://oauth2.googleapis.com/token",
		APIBase:  "https://www.googleapis.com/youtube/v3",
		Now:      time.Now,
	}
}

type stored struct {
	ClientSecret string    `json:"client_secret"`
	Refresh      string    `json:"refresh"`
	Access       string    `json:"access"`
	ExpiresAt    time.Time `json:"expires_at"`
	ChannelID    string    `json:"channel_id"`
	Channel      string    `json:"channel"`
}

// KeptSecret is the OAuth client's secret from the last sign-in.
func (a *Adapter) KeptSecret() string {
	s, err := a.load()
	if err != nil {
		return ""
	}
	return s.ClientSecret
}

func (a *Adapter) load() (stored, error) {
	raw, err := a.deps.Secrets.Get(a.deps.ID)
	if errors.Is(err, secrets.ErrNotFound) {
		return stored{}, platform.ErrNotLoggedIn
	}
	if err != nil {
		return stored{}, err
	}
	var s stored
	if json.Unmarshal([]byte(raw), &s) != nil || s.Refresh == "" {
		return stored{}, fmt.Errorf("the keyring entry for %s is damaged: run `announcer login %s` again", a.deps.ID, a.deps.ID)
	}
	return s, nil
}

func (a *Adapter) save(s stored) error {
	b, _ := json.Marshal(s)
	return a.deps.Secrets.Set(a.deps.ID, string(b))
}

// googleMessage reads either error shape Google uses.
func googleMessage(body []byte) string {
	var e struct {
		Error any    `json:"error"`
		Desc  string `json:"error_description"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	switch v := e.Error.(type) {
	case string:
		if e.Desc != "" {
			return v + ": " + e.Desc
		}
		return v
	case map[string]any:
		msg, _ := v["message"].(string)
		if errs, ok := v["errors"].([]any); ok && len(errs) > 0 {
			if first, ok := errs[0].(map[string]any); ok {
				if r, _ := first["reason"].(string); r != "" {
					return r + ": " + msg
				}
			}
		}
		return msg
	}
	return ""
}

type tokenResponse struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ExpiresIn int    `json:"expires_in"`
}

func (a *Adapter) token(ctx context.Context, v url.Values) (tokenResponse, error) {
	var t tokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.TokenURL, strings.NewReader(v.Encode()))
	if err != nil {
		return t, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return t, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return t, platform.ReadError(resp, googleMessage)
	}
	return t, json.NewDecoder(resp.Body).Decode(&t)
}

func (a *Adapter) api(ctx context.Context, method, path string, q url.Values, token string, in, out any) error {
	u := a.APIBase + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.ReadError(resp, googleMessage)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// fresh returns a stored sign-in whose access token is good for a while.
// Google doesn't rotate refresh tokens, so only the access token changes.
func (a *Adapter) fresh(ctx context.Context, force bool) (stored, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.load()
	if err != nil {
		return s, err
	}
	if !force && s.Access != "" && a.Now().Before(s.ExpiresAt.Add(-time.Minute)) {
		return s, nil
	}
	t, err := a.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.Refresh},
		"client_id":     {a.deps.Target.ClientID},
		"client_secret": {s.ClientSecret},
	})
	if err != nil {
		var he *platform.HTTPError
		if errors.As(err, &he) && strings.HasPrefix(he.Message, "invalid_grant") {
			return s, fmt.Errorf("Google refused the stored sign-in (%s): run `announcer login %s` again. If the OAuth app is in Testing, sign-ins last 7 days", he.Message, a.deps.ID)
		}
		return s, err
	}
	s.Access = t.Access
	s.ExpiresAt = a.Now().Add(time.Duration(t.ExpiresIn) * time.Second).UTC()
	if t.Refresh != "" {
		s.Refresh = t.Refresh
	}
	return s, a.save(s)
}

// authed runs fn with a fresh token, and once more after a 401.
func (a *Adapter) authed(ctx context.Context, fn func(stored) error) error {
	s, err := a.fresh(ctx, false)
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	err = fn(s)
	var he *platform.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusUnauthorized {
		return err
	}
	if s, err = a.fresh(ctx, true); err != nil {
		return platform.NeverSent{Err: err}
	}
	return fn(s)
}

// Render measures the message against live chat's 200.
func (a *Adapter) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Runes(d.Text), MaxMessage, "chars"
	if strings.TrimSpace(d.Text) == "" {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "empty", Message: "the message is empty"})
	}
	if d.Count > MaxMessage {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; YouTube live chat takes %d", d.Count, MaxMessage)})
	}
	d.Problems = append(d.Problems, platform.Problem{Level: "info", Code: "live-only",
		Message: "YouTube chat only exists while a broadcast is live; send once you're on air"})
	return d
}

type broadcast struct {
	ID         string
	LiveChatID string
}

// live finds the channel's live broadcast.
func (a *Adapter) live(ctx context.Context, token string) (broadcast, error) {
	var out struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				LiveChatID string `json:"liveChatId"`
			} `json:"snippet"`
		} `json:"items"`
	}
	q := url.Values{"part": {"snippet"}, "broadcastStatus": {"active"}, "broadcastType": {"all"}, "maxResults": {"5"}}
	if err := a.api(ctx, http.MethodGet, "/liveBroadcasts", q, token, nil, &out); err != nil {
		return broadcast{}, platform.NeverSent{Err: err}
	}
	for _, it := range out.Items {
		if it.Snippet.LiveChatID != "" {
			return broadcast{ID: it.ID, LiveChatID: it.Snippet.LiveChatID}, nil
		}
	}
	return broadcast{}, platform.NeverSent{Err: ErrNotLive}
}

// Send posts the draft in the live broadcast's chat.
func (a *Adapter) Send(ctx context.Context, d platform.Draft) platform.Result {
	text := strings.Join(strings.Fields(d.Text), " ")
	var res platform.Result
	err := a.authed(ctx, func(s stored) error {
		b, err := a.live(ctx, s.Access)
		if err != nil {
			return err
		}
		var out struct {
			ID string `json:"id"`
		}
		body := map[string]any{"snippet": map[string]any{
			"liveChatId":         b.LiveChatID,
			"type":               "textMessageEvent",
			"textMessageDetails": map[string]string{"messageText": text},
		}}
		if err := a.api(ctx, http.MethodPost, "/liveChat/messages", url.Values{"part": {"snippet"}}, s.Access, body, &out); err != nil {
			return err
		}
		res = platform.Result{State: platform.Sent, ID: out.ID, URL: "https://www.youtube.com/watch?v=" + b.ID}
		return nil
	})
	if err != nil {
		return platform.Outcome(err)
	}
	return res
}

// Check refreshes the sign-in and says whose channel it is and whether it's live.
func (a *Adapter) Check(ctx context.Context) platform.Health {
	var detail string
	err := a.authed(ctx, func(s stored) error {
		detail = "signed in as " + s.Channel
		_, err := a.live(ctx, s.Access)
		switch {
		case errors.Is(err, ErrNotLive):
			detail += ", not live now"
		case err != nil:
			return err
		default:
			detail += ", live now"
		}
		return nil
	})
	if err != nil {
		return platform.Health{Detail: platform.Redact(err.Error())}
	}
	return platform.Health{OK: true, Detail: detail}
}

// Login needs the browser: see LoginInteractive.
func (a *Adapter) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{}, errors.New("YouTube signs in through the browser: run `announcer login` on this computer")
}

func randomString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// LoginInteractive runs Google's loopback flow with PKCE: listen on
// 127.0.0.1, send the person to Google, take the code that comes back.
func (a *Adapter) LoginInteractive(ctx context.Context, clientSecret string, show func(platform.DeviceCode)) (platform.Health, error) {
	if a.deps.Target.ClientID == "" {
		return platform.Health{}, errors.New("this target has no client_id in config.toml")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return platform.Health{}, err
	}
	defer ln.Close()
	redirect := "http://" + ln.Addr().String() + "/callback"
	state, verifier := randomString(24), randomString(48)
	sum := sha256.Sum256([]byte(verifier))

	type answer struct{ code, err string }
	got := make(chan answer, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("state") != state {
			http.Error(w, "This sign-in link isn't the one announcer is waiting for.", http.StatusBadRequest)
			return
		}
		a := answer{code: q.Get("code"), err: q.Get("error")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if a.code == "" {
			fmt.Fprintf(w, "<p>Sign-in didn't finish: %s. You can close this tab.</p>", html.EscapeString(a.err))
		} else {
			io.WriteString(w, "<p>Signed in. You can close this tab and go back to announcer.</p>")
		}
		select {
		case got <- a:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	auth := a.AuthURL + "?" + url.Values{
		"client_id":             {a.deps.Target.ClientID},
		"redirect_uri":          {redirect},
		"response_type":         {"code"},
		"scope":                 {Scope},
		"access_type":           {"offline"},
		"prompt":                {"consent"},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}.Encode()
	show(platform.DeviceCode{URL: auth})

	var ans answer
	select {
	case <-ctx.Done():
		return platform.Health{}, ctx.Err()
	case ans = <-got:
	}
	if ans.code == "" {
		return platform.Health{}, fmt.Errorf("Google said %q", ans.err)
	}
	t, err := a.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {ans.code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirect},
		"client_id":     {a.deps.Target.ClientID},
		"client_secret": {clientSecret},
	})
	if err != nil {
		return platform.Health{}, fmt.Errorf("trading the code for a token: %w", err)
	}
	if t.Refresh == "" {
		return platform.Health{}, errors.New("Google sent no refresh token; remove announcer's access at myaccount.google.com/permissions and log in again")
	}
	var ch struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
		} `json:"items"`
	}
	if err := a.api(ctx, http.MethodGet, "/channels", url.Values{"part": {"snippet"}, "mine": {"true"}}, t.Access, nil, &ch); err != nil {
		return platform.Health{}, fmt.Errorf("looking up your channel: %w", err)
	}
	if len(ch.Items) == 0 {
		return platform.Health{}, errors.New("that Google account has no YouTube channel")
	}
	s := stored{
		ClientSecret: clientSecret, Refresh: t.Refresh, Access: t.Access,
		ExpiresAt: a.Now().Add(time.Duration(t.ExpiresIn) * time.Second).UTC(),
		ChannelID: ch.Items[0].ID, Channel: ch.Items[0].Snippet.Title,
	}
	if err := a.save(s); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: "signed in as " + s.Channel}, nil
}
