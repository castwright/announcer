// Package discord posts through a channel webhook. A webhook needs no bot and
// no sign-in: its URL is the whole credential, so it lives in the keyring
// and never in config, history or a log. One target is one webhook, so many
// servers and channels are just many targets.
package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
	"github.com/castwright/announcer/internal/textcount"
)

// MaxContent is a message's limit, in UTF-16 units like Discord's client.
const MaxContent = 2000

// Kind registers Discord.
var Kind = platform.Kind{
	Name:   "discord",
	Prompt: "Webhook URL (Channel settings → Integrations → Webhooks → Copy Webhook URL)",
	New:    func(d platform.Deps) platform.Adapter { return New(d) },
}

// Adapter posts to one webhook.
type Adapter struct {
	deps platform.Deps
	// AllowAnyHost lets tests point a webhook at an httptest server.
	AllowAnyHost bool
}

// New returns the adapter for one target.
func New(d platform.Deps) *Adapter {
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	return &Adapter{deps: d}
}

// stored is the keyring entry: the webhook URL, plus where it posts, read
// from Discord at login so a sent message can link back to itself.
type stored struct {
	URL       string `json:"url"`
	GuildID   string `json:"guild_id,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	Name      string `json:"name,omitempty"`
}

var webhookPath = regexp.MustCompile(`^/api(?:/v\d+)?/webhooks/\d+/[A-Za-z0-9_.\-]+/?$`)

func (a *Adapter) parseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("that isn't a URL")
	}
	if a.AllowAnyHost {
		return u, nil
	}
	switch u.Host {
	case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
	default:
		return nil, errors.New("a webhook URL starts https://discord.com/api/webhooks/")
	}
	if u.Scheme != "https" || !webhookPath.MatchString(u.Path) || u.RawQuery != "" {
		return nil, errors.New("a webhook URL looks like https://discord.com/api/webhooks/<id>/<token>")
	}
	return u, nil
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
	if json.Unmarshal([]byte(raw), &s) != nil || s.URL == "" {
		return stored{}, fmt.Errorf("the keyring entry for %s is damaged: run `announcer login %s` again", a.deps.ID, a.deps.ID)
	}
	return s, nil
}

// Render measures the message against Discord's 2000 and warns about pings.
func (a *Adapter) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.UTF16(d.Text), MaxContent, "chars"
	if strings.TrimSpace(d.Text) == "" {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "empty", Message: "the message is empty"})
	}
	if d.Count > MaxContent {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; Discord takes %d", d.Count, MaxContent)})
	}
	pings := map[string]bool{}
	for _, m := range d.Mentions {
		pings[m] = true
	}
	if (strings.Contains(d.Text, "@everyone") || strings.Contains(d.Text, "@here")) && !pings["everyone"] {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "no-ping",
			Message: "@everyone/@here won't ping: add mentions = [\"everyone\"] to ping"})
	}
	if roleMention.MatchString(d.Text) && !pings["roles"] {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "no-ping",
			Message: "the role mention won't ping: add mentions = [\"roles\"] to ping"})
	}
	if pings["everyone"] {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "pings-everyone",
			Message: "this pings @everyone"})
	}
	return d
}

var roleMention = regexp.MustCompile(`<@&\d+>`)

type message struct {
	Content         string   `json:"content"`
	Username        string   `json:"username,omitempty"`
	AvatarURL       string   `json:"avatar_url,omitempty"`
	AllowedMentions mentions `json:"allowed_mentions"`
}

type mentions struct {
	// Always sent, never null: Discord's default for a missing
	// allowed_mentions is its own, and pings should only ever be asked for.
	Parse []string `json:"parse"`
}

type sentMessage struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id"`
}

// Send posts the draft and returns the message's link.
func (a *Adapter) Send(ctx context.Context, d platform.Draft) platform.Result {
	s, err := a.load()
	if err != nil {
		return platform.Outcome(err)
	}
	u, err := a.parseURL(s.URL)
	if err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	q := url.Values{"wait": {"true"}}
	if t := a.deps.Target.ThreadID; t != "" {
		q.Set("thread_id", t)
	}
	u.RawQuery = q.Encode()
	parse := []string{}
	if d.Mentions != nil {
		parse = d.Mentions
	}
	body, _ := json.Marshal(message{
		Content:         d.Text,
		Username:        a.deps.Target.Username,
		AvatarURL:       a.deps.Target.AvatarURL,
		AllowedMentions: mentions{Parse: parse},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return platform.Outcome(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.Outcome(platform.ReadError(resp, discordMessage))
	}
	var m sentMessage
	_ = json.NewDecoder(resp.Body).Decode(&m)
	r := platform.Result{State: platform.Sent, ID: m.ID}
	guild := m.GuildID
	if guild == "" {
		guild = s.GuildID
	}
	if guild != "" && m.ChannelID != "" && m.ID != "" {
		r.URL = fmt.Sprintf("https://discord.com/channels/%s/%s/%s", guild, m.ChannelID, m.ID)
	}
	return r
}

// discordMessage pulls Discord's own error text (and the seconds to wait on
// a 429) out of an error body.
func discordMessage(body []byte) string {
	var e struct {
		Message    string  `json:"message"`
		RetryAfter float64 `json:"retry_after"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (retry in %.1fs)", e.Message, e.RetryAfter)
	}
	return e.Message
}

type webhookInfo struct {
	Name      string `json:"name"`
	GuildID   string `json:"guild_id"`
	ChannelID string `json:"channel_id"`
}

// info asks Discord about the webhook. GET on a webhook URL needs no other
// auth and posts nothing.
func (a *Adapter) info(ctx context.Context, raw string) (webhookInfo, error) {
	u, err := a.parseURL(raw)
	if err != nil {
		return webhookInfo{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return webhookInfo{}, err
	}
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return webhookInfo{}, errors.New(platform.Redact(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized {
		return webhookInfo{}, errors.New("Discord doesn't know that webhook: it may have been deleted")
	}
	if resp.StatusCode/100 != 2 {
		return webhookInfo{}, platform.ReadError(resp, discordMessage)
	}
	var w webhookInfo
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return webhookInfo{}, fmt.Errorf("Discord's answer didn't parse: %w", err)
	}
	return w, nil
}

// Check says whether the stored webhook still exists.
func (a *Adapter) Check(ctx context.Context) platform.Health {
	s, err := a.load()
	if err != nil {
		return platform.Health{Detail: err.Error()}
	}
	w, err := a.info(ctx, s.URL)
	if err != nil {
		return platform.Health{Detail: err.Error()}
	}
	return platform.Health{OK: true, Detail: describe(w)}
}

// Login checks a webhook URL with Discord and stores it.
func (a *Adapter) Login(ctx context.Context, secret string) (platform.Health, error) {
	raw := strings.TrimSpace(secret)
	w, err := a.info(ctx, raw)
	if err != nil {
		return platform.Health{}, err
	}
	b, _ := json.Marshal(stored{URL: raw, GuildID: w.GuildID, ChannelID: w.ChannelID, Name: w.Name})
	if err := a.deps.Secrets.Set(a.deps.ID, string(b)); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: describe(w)}, nil
}

func describe(w webhookInfo) string {
	if w.Name == "" {
		return "webhook OK"
	}
	return fmt.Sprintf("webhook %q in channel %s", w.Name, w.ChannelID)
}
