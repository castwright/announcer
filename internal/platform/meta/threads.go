package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/textcount"
)

// ThreadsMax is a post's limit. Threads counts emoji by their UTF-8 bytes,
// so announcer counts every character that way: it can only err short.
const ThreadsMax = 500

// ThreadsMaxLinks is how many links one post may carry.
const ThreadsMaxLinks = 5

// ThreadsScopes let announcer read the profile and publish.
const ThreadsScopes = "threads_basic,threads_content_publish"

// refreshAfter is how old a Threads token has to be before Meta will
// refresh it, and refreshWithin is when announcer starts trying.
const (
	refreshAfter  = 24 * time.Hour
	refreshWithin = 45 * 24 * time.Hour
)

// ThreadsKind registers Threads.
var ThreadsKind = platform.Kind{
	Name:   "threads",
	Prompt: "The Threads app secret",
	New:    func(d platform.Deps) platform.Adapter { return NewThreads(d) },
}

// Threads posts as one Threads profile.
type Threads struct {
	base
	// Where Threads lives; tests point these at a fake.
	AuthURL  string
	GraphURL string
}

// NewThreads returns the adapter for one target.
func NewThreads(d platform.Deps) *Threads {
	return &Threads{
		base:     newBase(d),
		AuthURL:  "https://www.threads.com/oauth/authorize",
		GraphURL: "https://graph.threads.com",
	}
}

type threadsStored struct {
	AppSecret string    `json:"app_secret"`
	Token     string    `json:"token"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	UserID    string    `json:"user_id"`
	Username  string    `json:"username"`
}

// KeptSecret is the Threads app secret from the last sign-in.
func (t *Threads) KeptSecret() string {
	s, err := t.load()
	if err != nil {
		return ""
	}
	return s.AppSecret
}

func (t *Threads) load() (threadsStored, error) {
	var s threadsStored
	err := t.base.load(&s, func() bool { return s.Token != "" && s.UserID != "" })
	return s, err
}

// fresh returns the stored sign-in, refreshed first when it's old enough
// for Meta to allow it and young enough that it's worth it. A failed
// refresh of a token that still works isn't an error.
func (t *Threads) fresh(ctx context.Context) (threadsStored, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil {
		return s, err
	}
	now := t.Now()
	if now.After(s.ExpiresAt) {
		return s, fmt.Errorf("the Threads sign-in ran out on %s: run `announcer login %s` again", s.ExpiresAt.Format("2006-01-02"), t.deps.ID)
	}
	if now.Sub(s.IssuedAt) < refreshAfter || s.ExpiresAt.Sub(now) > refreshWithin {
		return s, nil
	}
	var out struct {
		Token     string `json:"access_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	err = t.call(ctx, http.MethodGet, t.GraphURL+"/refresh_access_token",
		url.Values{"grant_type": {"th_refresh_token"}, "access_token": {s.Token}}, &out)
	if err != nil || out.Token == "" {
		return s, nil
	}
	s.Token, s.IssuedAt = out.Token, now.UTC()
	s.ExpiresAt = now.Add(time.Duration(out.ExpiresIn) * time.Second).UTC()
	return s, t.save(s)
}

func (t *Threads) gone(err error) error {
	if signInGone(err) {
		return fmt.Errorf("Threads refused the stored sign-in (%w): run `announcer login %s` again", err, t.deps.ID)
	}
	return err
}

// Render measures the post against Threads' 500 and its five links.
func (t *Threads) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Bytes(d.Text), ThreadsMax, "bytes"
	d.Problems = append(d.Problems, empty(d)...)
	if d.Count > ThreadsMax {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d bytes; Threads takes %d (it counts emoji by their bytes)", d.Count, ThreadsMax)})
	}
	if n := len(textcount.URLs(d.Text)); n > ThreadsMaxLinks {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-many-links",
			Message: fmt.Sprintf("%d links; Threads takes %d", n, ThreadsMaxLinks)})
	}
	return d
}

// Send makes a text container and publishes it. Nothing shows until the
// publish, so a failure before it is safe to retry.
func (t *Threads) Send(ctx context.Context, d platform.Draft) platform.Result {
	s, err := t.fresh(ctx)
	if err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	base := t.GraphURL + "/v1.0/" + s.UserID
	form := url.Values{"media_type": {"TEXT"}, "text": {d.Text}, "access_token": {s.Token}}
	if link := firstLink(d.Text); link != "" {
		form.Set("link_attachment", link)
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := t.call(ctx, http.MethodPost, base+"/threads", form, &made); err != nil {
		return platform.Outcome(platform.NeverSent{Err: t.gone(err)})
	}
	var pub struct {
		ID string `json:"id"`
	}
	err = t.call(ctx, http.MethodPost, base+"/threads_publish",
		url.Values{"creation_id": {made.ID}, "access_token": {s.Token}}, &pub)
	if err != nil {
		return platform.Outcome(t.gone(err))
	}
	r := platform.Result{State: platform.Sent, ID: pub.ID, URL: "https://www.threads.com/@" + s.Username}
	var link struct {
		Permalink string `json:"permalink"`
	}
	if t.call(ctx, http.MethodGet, t.GraphURL+"/v1.0/"+pub.ID,
		url.Values{"fields": {"permalink"}, "access_token": {s.Token}}, &link) == nil && link.Permalink != "" {
		r.URL = link.Permalink
	}
	return r
}

// Check refreshes the token if it's due and says whose it is and how long
// it has left.
func (t *Threads) Check(ctx context.Context) platform.Health {
	s, err := t.fresh(ctx)
	if err != nil {
		return platform.Health{Detail: platform.Redact(err.Error())}
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := t.call(ctx, http.MethodGet, t.GraphURL+"/v1.0/me",
		url.Values{"fields": {"id,username"}, "access_token": {s.Token}}, &me); err != nil {
		return platform.Health{Detail: platform.Redact(t.gone(err).Error())}
	}
	left := s.ExpiresAt.Sub(t.Now())
	detail := "signed in as @" + me.Username + ", sign-in good for " + days(left)
	if left < 7*24*time.Hour {
		detail += ": refresh failed, run `announcer login " + t.deps.ID + "` soon"
	}
	return platform.Health{OK: true, Detail: detail}
}

// Login needs the browser: see LoginPasted.
func (t *Threads) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{}, browserOnly("Threads")
}

// LoginPasted sends the person to Threads, takes the code that comes back
// (caught, or pasted), and trades it for a 60-day token.
func (t *Threads) LoginPasted(ctx context.Context, appSecret string, show func(platform.DeviceCode), paste func() (string, error)) (platform.Health, error) {
	code, redirect, err := t.authorize(ctx, func(redirect, state string) string {
		return t.AuthURL + "?" + url.Values{
			"client_id":     {t.deps.Target.ClientID},
			"redirect_uri":  {redirect},
			"scope":         {ThreadsScopes},
			"response_type": {"code"},
			"state":         {state},
		}.Encode()
	}, show, paste)
	if err != nil {
		return platform.Health{}, err
	}
	var short struct {
		Token  string      `json:"access_token"`
		UserID json.Number `json:"user_id"`
	}
	if err := t.call(ctx, http.MethodPost, t.GraphURL+"/oauth/access_token", url.Values{
		"client_id":     {t.deps.Target.ClientID},
		"client_secret": {appSecret},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {redirect},
		"code":          {code},
	}, &short); err != nil {
		return platform.Health{}, fmt.Errorf("trading the code for a token: %w", err)
	}
	var long struct {
		Token     string `json:"access_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if err := t.call(ctx, http.MethodGet, t.GraphURL+"/access_token", url.Values{
		"grant_type":    {"th_exchange_token"},
		"client_secret": {appSecret},
		"access_token":  {short.Token},
	}, &long); err != nil {
		return platform.Health{}, fmt.Errorf("getting a 60-day token: %w", err)
	}
	if long.Token == "" {
		return platform.Health{}, errors.New("Threads sent no long-lived token")
	}
	var me struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := t.call(ctx, http.MethodGet, t.GraphURL+"/v1.0/me",
		url.Values{"fields": {"id,username"}, "access_token": {long.Token}}, &me); err != nil {
		return platform.Health{}, fmt.Errorf("looking up your profile: %w", err)
	}
	if me.ID == "" {
		me.ID = short.UserID.String()
	}
	now := t.Now()
	s := threadsStored{
		AppSecret: appSecret, Token: long.Token, UserID: me.ID, Username: me.Username,
		IssuedAt: now.UTC(), ExpiresAt: now.Add(time.Duration(long.ExpiresIn) * time.Second).UTC(),
	}
	if err := t.save(s); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: "signed in as @" + s.Username + ", sign-in good for " + days(s.ExpiresAt.Sub(now))}, nil
}
