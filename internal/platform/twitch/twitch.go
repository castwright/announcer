// Package twitch sends a chat announcement (or a plain chat message) to a
// Twitch channel. Twitch has no feed or post API, so chat is where a go-live
// line can go.
//
// Sign-in is Twitch's device code flow with a public client: no client
// secret, the person approves in their browser, and the client ID sits in
// config because it isn't a secret. Refresh tokens are single-use, so every
// refresh stores the new pair before anything else happens.
package twitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
	"github.com/castwright/announcer/internal/textcount"
)

// MaxMessage is a chat message's or an announcement's limit.
const MaxMessage = 500

// Scopes announcer asks for: announcements and plain chat messages.
var Scopes = []string{"moderator:manage:announcements", "user:write:chat"}

// Kind registers Twitch.
var Kind = platform.Kind{
	Name: "twitch",
	New:  func(d platform.Deps) platform.Adapter { return New(d) },
}

// Adapter sends to one channel's chat.
type Adapter struct {
	deps platform.Deps
	mu   sync.Mutex // one refresh at a time: refresh tokens are single-use

	// Where Twitch lives; tests point these at a fake.
	IDBase  string
	APIBase string
	// Now is the clock, for token expiry.
	Now func() time.Time
	// MinPoll is the shortest wait between device-code polls.
	MinPoll time.Duration
}

// New returns the adapter for one target.
func New(d platform.Deps) *Adapter {
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	return &Adapter{deps: d, IDBase: "https://id.twitch.tv", APIBase: "https://api.twitch.tv", Now: time.Now, MinPoll: time.Second}
}

// stored is the keyring entry.
type stored struct {
	Access    string    `json:"access"`
	Refresh   string    `json:"refresh"`
	ExpiresAt time.Time `json:"expires_at"`
	UserID    string    `json:"user_id"`
	Login     string    `json:"login"`
	ChannelID string    `json:"channel_id"`
	Channel   string    `json:"channel"`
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

// helixMessage reads Twitch's error body: {"error","status","message"}.
func helixMessage(body []byte) string {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Error
}

func (a *Adapter) form(ctx context.Context, path string, v url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.IDBase+path, strings.NewReader(v.Encode()))
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.ReadError(resp, helixMessage)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (a *Adapter) helix(ctx context.Context, method, path string, q url.Values, token string, in, out any) error {
	u := a.APIBase + "/helix" + path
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
	req.Header.Set("Client-Id", a.deps.Target.ClientID)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.ReadError(resp, helixMessage)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type tokenResponse struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ExpiresIn int    `json:"expires_in"`
}

func (a *Adapter) apply(s *stored, t tokenResponse) {
	s.Access, s.Refresh = t.Access, t.Refresh
	s.ExpiresAt = a.Now().Add(time.Duration(t.ExpiresIn) * time.Second).UTC()
}

func unauthorized(err error) bool {
	var he *platform.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusUnauthorized
}

// refresh swaps the refresh token for a new pair and stores it at once.
// Callers hold a.mu.
func (a *Adapter) refresh(ctx context.Context, s stored) (stored, error) {
	var t tokenResponse
	err := a.form(ctx, "/oauth2/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.Refresh},
		"client_id":     {a.deps.Target.ClientID},
	}, &t)
	if err != nil {
		var he *platform.HTTPError
		if errors.As(err, &he) && (he.Status == http.StatusBadRequest || he.Status == http.StatusUnauthorized) {
			return s, fmt.Errorf("Twitch refused the stored sign-in (%s): run `announcer login %s` again", he.Message, a.deps.ID)
		}
		return s, err
	}
	a.apply(&s, t)
	if err := a.save(s); err != nil {
		return s, err
	}
	return s, nil
}

// authed runs fn with a fresh-enough access token, refreshing first when it
// has run out and once more if Twitch says 401.
func (a *Adapter) authed(ctx context.Context, fn func(s stored) error) error {
	a.mu.Lock()
	s, err := a.load()
	if err == nil && a.Now().After(s.ExpiresAt.Add(-time.Minute)) {
		s, err = a.refresh(ctx, s)
	}
	a.mu.Unlock()
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	err = fn(s)
	if !unauthorized(err) {
		return err
	}
	a.mu.Lock()
	// Another call may have refreshed already; only refresh if not.
	if cur, lerr := a.load(); lerr == nil && cur.Refresh != s.Refresh {
		s = cur
	} else {
		s, err = a.refresh(ctx, s)
	}
	a.mu.Unlock()
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	return fn(s)
}

func (a *Adapter) mode() string {
	if a.deps.Target.Message == "chat" {
		return "chat"
	}
	return "announcement"
}

// Render measures the message against Twitch's 500.
func (a *Adapter) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Runes(d.Text), MaxMessage, "chars"
	if strings.TrimSpace(d.Text) == "" {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "empty", Message: "the message is empty"})
	}
	if d.Count > MaxMessage {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; Twitch chat takes %d", d.Count, MaxMessage)})
	}
	if strings.Contains(d.Text, "\n") {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "one-line",
			Message: "Twitch chat is one line: line breaks become spaces"})
	}
	return d
}

// Send posts the draft to chat.
func (a *Adapter) Send(ctx context.Context, d platform.Draft) platform.Result {
	text := strings.Join(strings.Fields(d.Text), " ")
	var res platform.Result
	err := a.authed(ctx, func(s stored) error {
		res = platform.Result{State: platform.Sent, URL: "https://www.twitch.tv/" + s.Channel}
		if a.mode() == "chat" {
			var out struct {
				Data []struct {
					MessageID  string `json:"message_id"`
					IsSent     bool   `json:"is_sent"`
					DropReason *struct {
						Message string `json:"message"`
					} `json:"drop_reason"`
				} `json:"data"`
			}
			err := a.helix(ctx, http.MethodPost, "/chat/messages", nil, s.Access,
				map[string]string{"broadcaster_id": s.ChannelID, "sender_id": s.UserID, "message": text}, &out)
			if err != nil {
				return err
			}
			if len(out.Data) == 0 || !out.Data[0].IsSent {
				why := "Twitch didn't send it"
				if len(out.Data) > 0 && out.Data[0].DropReason != nil {
					why = out.Data[0].DropReason.Message
				}
				return &platform.HTTPError{Status: http.StatusOK, Message: "dropped: " + why}
			}
			res.ID = out.Data[0].MessageID
			return nil
		}
		color := a.deps.Target.Color
		if color == "" {
			color = "primary"
		}
		q := url.Values{"broadcaster_id": {s.ChannelID}, "moderator_id": {s.UserID}}
		return a.helix(ctx, http.MethodPost, "/chat/announcements", q, s.Access,
			map[string]string{"message": text, "color": color}, nil)
	})
	if err != nil {
		return platform.Outcome(err)
	}
	return res
}

// Check validates the stored sign-in.
func (a *Adapter) Check(ctx context.Context) platform.Health {
	var who string
	err := a.authed(ctx, func(s stored) error {
		v, err := a.validate(ctx, s.Access)
		if err != nil {
			return err
		}
		who = fmt.Sprintf("signed in as %s, %s in #%s", v.Login, a.mode(), s.Channel)
		return nil
	})
	if err != nil {
		return platform.Health{Detail: platform.Redact(err.Error())}
	}
	return platform.Health{OK: true, Detail: who}
}

type validated struct {
	Login  string   `json:"login"`
	UserID string   `json:"user_id"`
	Scopes []string `json:"scopes"`
}

func (a *Adapter) validate(ctx context.Context, token string) (validated, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.IDBase+"/oauth2/validate", nil)
	if err != nil {
		return validated{}, err
	}
	req.Header.Set("Authorization", "OAuth "+token)
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return validated{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return validated{}, platform.ReadError(resp, helixMessage)
	}
	var v validated
	return v, json.NewDecoder(resp.Body).Decode(&v)
}

// Login isn't how Twitch signs in: it's a device code. See LoginInteractive.
func (a *Adapter) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{}, errors.New("Twitch signs in through the browser: run `announcer login` on a terminal")
}

// LoginInteractive runs Twitch's device code flow: show the code, wait for
// the person to approve, store the tokens.
func (a *Adapter) LoginInteractive(ctx context.Context, _ string, show func(platform.DeviceCode)) (platform.Health, error) {
	if a.deps.Target.ClientID == "" {
		return platform.Health{}, errors.New("this target has no client_id in config.toml")
	}
	scope := strings.Join(Scopes, " ")
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if err := a.form(ctx, "/oauth2/device", url.Values{"client_id": {a.deps.Target.ClientID}, "scopes": {scope}}, &dc); err != nil {
		return platform.Health{}, fmt.Errorf("asking Twitch for a code: %w", err)
	}
	show(platform.DeviceCode{URL: dc.VerificationURI, UserCode: dc.UserCode, ExpiresIn: time.Duration(dc.ExpiresIn) * time.Second})

	interval := max(time.Duration(dc.Interval)*time.Second, a.MinPoll)
	deadline := a.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	var t tokenResponse
	for {
		select {
		case <-ctx.Done():
			return platform.Health{}, ctx.Err()
		case <-time.After(interval):
		}
		err := a.form(ctx, "/oauth2/token", url.Values{
			"client_id":   {a.deps.Target.ClientID},
			"scopes":      {scope},
			"device_code": {dc.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &t)
		if err == nil {
			break
		}
		var he *platform.HTTPError
		if !errors.As(err, &he) {
			return platform.Health{}, err
		}
		switch he.Message {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		default:
			return platform.Health{}, fmt.Errorf("Twitch: %s", he.Message)
		}
		if a.Now().After(deadline) {
			return platform.Health{}, errors.New("the code ran out before it was approved")
		}
	}

	v, err := a.validate(ctx, t.Access)
	if err != nil {
		return platform.Health{}, fmt.Errorf("checking the new sign-in: %w", err)
	}
	s := stored{UserID: v.UserID, Login: v.Login, ChannelID: v.UserID, Channel: v.Login}
	a.apply(&s, t)
	if ch := strings.ToLower(strings.TrimPrefix(a.deps.Target.Channel, "#")); ch != "" && ch != v.Login {
		var users struct {
			Data []struct {
				ID    string `json:"id"`
				Login string `json:"login"`
			} `json:"data"`
		}
		if err := a.helix(ctx, http.MethodGet, "/users", url.Values{"login": {ch}}, t.Access, nil, &users); err != nil {
			return platform.Health{}, fmt.Errorf("looking up channel %s: %w", ch, err)
		}
		if len(users.Data) == 0 {
			return platform.Health{}, fmt.Errorf("Twitch has no channel %q", ch)
		}
		s.ChannelID, s.Channel = users.Data[0].ID, users.Data[0].Login
	}
	if err := a.save(s); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: fmt.Sprintf("signed in as %s, %s in #%s", v.Login, a.mode(), s.Channel)}, nil
}
