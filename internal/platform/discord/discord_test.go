package discord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
)

// fakeDiscord serves one webhook, the way Discord answers.
type fakeDiscord struct {
	mu     sync.Mutex
	posts  []map[string]any
	query  []string
	status int // for posts; 0 = 200
	body   string
}

func (f *fakeDiscord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/webhooks/42/tok") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		io.WriteString(w, `{"name":"go-live","guild_id":"7","channel_id":"9"}`)
	case http.MethodPost:
		f.mu.Lock()
		defer f.mu.Unlock()
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		f.posts = append(f.posts, m)
		f.query = append(f.query, r.URL.RawQuery)
		if f.status != 0 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(f.status)
			io.WriteString(w, f.body)
			return
		}
		io.WriteString(w, `{"id":"1001","channel_id":"9"}`)
	}
}

func setup(t *testing.T, target config.Target) (*Adapter, *fakeDiscord, *httptest.Server, *secrets.Memory) {
	t.Helper()
	f := &fakeDiscord{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := secrets.NewMemory()
	a := New(platform.Deps{ID: "discord-tns", Target: target, Secrets: s, HTTP: srv.Client()})
	a.AllowAnyHost = true
	return a, f, srv, s
}

func TestLoginSendAndLink(t *testing.T) {
	a, f, srv, s := setup(t, config.Target{Kind: "discord", Username: "Aaron"})
	ctx := context.Background()
	if h := a.Check(ctx); h.OK {
		t.Fatal("Check before login should fail")
	}
	if r := a.Send(ctx, platform.Draft{Text: "x"}); r.State != platform.Failed {
		t.Fatalf("send before login = %+v", r)
	}
	if _, err := a.Login(ctx, srv.URL+"/api/webhooks/42/nope"); err == nil {
		t.Fatal("login with an unknown webhook should fail")
	}
	h, err := a.Login(ctx, " "+srv.URL+"/api/webhooks/42/tok ")
	if err != nil || !h.OK || !strings.Contains(h.Detail, "go-live") {
		t.Fatalf("login = %+v, %v", h, err)
	}
	if raw, _ := s.Get("discord-tns"); !strings.Contains(raw, `"guild_id":"7"`) {
		t.Errorf("stored = %s", raw)
	}
	if h := a.Check(ctx); !h.OK {
		t.Errorf("Check after login = %+v", h)
	}

	d := a.Render(platform.Draft{Text: "Live: <@&5> https://twitch.tv/x", Mentions: []string{"roles"}})
	r := a.Send(ctx, d)
	if r.State != platform.Sent || r.URL != "https://discord.com/channels/7/9/1001" || r.ID != "1001" {
		t.Fatalf("send = %+v", r)
	}
	p := f.posts[0]
	if p["content"] != d.Text || p["username"] != "Aaron" {
		t.Errorf("posted %+v", p)
	}
	if am := p["allowed_mentions"].(map[string]any)["parse"].([]any); len(am) != 1 || am[0] != "roles" {
		t.Errorf("allowed_mentions = %v", am)
	}
	if f.query[0] != "wait=true" {
		t.Errorf("query = %q", f.query[0])
	}
}

func TestNoMentionsMeansNoPings(t *testing.T) {
	a, f, srv, _ := setup(t, config.Target{Kind: "discord", ThreadID: "55"})
	a.Login(context.Background(), srv.URL+"/api/webhooks/42/tok")
	a.Send(context.Background(), platform.Draft{Text: "@everyone live"})
	am := f.posts[0]["allowed_mentions"].(map[string]any)["parse"]
	if list, ok := am.([]any); !ok || len(list) != 0 {
		t.Errorf("parse must be an empty list, got %#v", am)
	}
	if f.query[0] != "thread_id=55&wait=true" {
		t.Errorf("query = %q", f.query[0])
	}
}

func TestRateLimitedIsFailedWithRetryAfter(t *testing.T) {
	a, f, srv, _ := setup(t, config.Target{Kind: "discord"})
	a.Login(context.Background(), srv.URL+"/api/webhooks/42/tok")
	f.status, f.body = 429, `{"message":"You are being rate limited.","retry_after":1.5}`
	r := a.Send(context.Background(), platform.Draft{Text: "x"})
	if r.State != platform.Failed || r.RetryAfter != 2*time.Second || !strings.Contains(r.Error, "rate limited") {
		t.Errorf("429 = %+v", r)
	}
	if strings.Contains(r.Error, "tok") {
		t.Errorf("error leaks the webhook token: %s", r.Error)
	}
}

func TestDroppedConnectionIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"name":"x"}`)
			return
		}
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close() // took the post, never answered
	}))
	defer srv.Close()
	s := secrets.NewMemory()
	a := New(platform.Deps{ID: "d", Target: config.Target{Kind: "discord"}, Secrets: s, HTTP: srv.Client()})
	a.AllowAnyHost = true
	if _, err := a.Login(context.Background(), srv.URL+"/api/webhooks/42/tok"); err != nil {
		t.Fatal(err)
	}
	r := a.Send(context.Background(), platform.Draft{Text: "x"})
	if r.State != platform.Unknown {
		t.Errorf("a dropped answer = %+v, want unknown", r)
	}
	if strings.Contains(r.Error, "/tok") {
		t.Errorf("error leaks the webhook token: %s", r.Error)
	}
}

func TestRender(t *testing.T) {
	a := New(platform.Deps{})
	d := a.Render(platform.Draft{Text: strings.Repeat("🔧", 1001)})
	if d.Count != 2002 || !d.Blocked() {
		t.Errorf("1001 wrenches = %d units, blocked %v", d.Count, d.Blocked())
	}
	d = a.Render(platform.Draft{Text: "<@&1> @everyone live"})
	if d.Blocked() || len(d.Problems) != 2 {
		t.Errorf("unpinged mentions should warn twice: %+v", d.Problems)
	}
	d = a.Render(platform.Draft{Text: "@everyone live", Mentions: []string{"everyone"}})
	if len(d.Problems) != 1 || d.Problems[0].Code != "pings-everyone" {
		t.Errorf("pinging everyone should say so: %+v", d.Problems)
	}
	if d := a.Render(platform.Draft{Text: "  "}); !d.Blocked() {
		t.Error("empty should block")
	}
}

func TestParseURL(t *testing.T) {
	a := New(platform.Deps{})
	for raw, ok := range map[string]bool{
		"https://discord.com/api/webhooks/123/abc-_.x":          true,
		"https://discord.com/api/v10/webhooks/123/abc":          true,
		"https://discordapp.com/api/webhooks/123/abc":           true,
		"http://discord.com/api/webhooks/123/abc":               false,
		"https://evil.example/api/webhooks/123/abc":             false,
		"https://discord.com/api/webhooks/123":                  false,
		"https://discord.com/api/webhooks/123/abc?wait=true":    false,
		"https://discord.com.evil.example/api/webhooks/123/abc": false,
	} {
		if _, err := a.parseURL(raw); (err == nil) != ok {
			t.Errorf("parseURL(%q) err = %v", raw, err)
		}
	}
}
