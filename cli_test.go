package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/platform/bluesky"
	"github.com/castwright/announcer/internal/platform/discord"
	"github.com/castwright/announcer/internal/secrets"
)

// fakeHook is a Discord webhook that fails while broken is set.
type fakeHook struct {
	mu     sync.Mutex
	broken bool
	posts  []string
}

func (f *fakeHook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		io.WriteString(w, `{"name":"go-live","guild_id":"7","channel_id":"9"}`)
		return
	}
	if f.broken {
		w.WriteHeader(500)
		io.WriteString(w, `{"message":"oops"}`)
		return
	}
	var m struct{ Content string }
	json.NewDecoder(r.Body).Decode(&m)
	f.posts = append(f.posts, m.Content)
	io.WriteString(w, `{"id":"1","channel_id":"9"}`)
}

type harness struct {
	t     *testing.T
	dir   string
	store *secrets.Memory
	srv   *httptest.Server
	hookA *fakeHook
	hookB *fakeHook
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, dir: t.TempDir(), store: secrets.NewMemory(), hookA: &fakeHook{}, hookB: &fakeHook{}}
	mux := http.NewServeMux()
	mux.Handle("/api/webhooks/1/a", h.hookA)
	mux.Handle("/api/webhooks/2/b", h.hookB)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) env(stdin string) (*Env, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	test := discord.Kind
	test.New = func(d platform.Deps) platform.Adapter {
		a := discord.New(d)
		a.AllowAnyHost = true
		return a
	}
	return &Env{
		Stdin:      strings.NewReader(stdin),
		Stdout:     &out,
		Stderr:     &errb,
		ReadSecret: func() (string, error) { return "", io.EOF },
		Kinds:      map[string]platform.Kind{"discord": test, "bluesky": bluesky.Kind},
		HTTP:       h.srv.Client(),
		Now:        func() time.Time { return time.Date(2026, 12, 8, 18, 30, 0, 0, time.UTC) },
		Secrets:    func() (secrets.Store, error) { return h.store, nil },
		ConfigDir:  func() (string, error) { return h.dir, nil },
		Getenv:     func(string) string { return "" },
	}, &out, &errb
}

func (h *harness) run(stdin string, args ...string) (int, string, string) {
	h.t.Helper()
	env, out, errb := h.env(stdin)
	code := run(context.Background(), args, env)
	return code, out.String(), errb.String()
}

const testConfig = `
default = "bench"
[vars]
url = "https://twitch.tv/iammrcupp"
[targets.discord-tns]
kind = "discord"
[targets.discord-two]
kind = "discord"
[templates.bench]
body = "Live on the bench: {title} {url}"
`

func TestCLIEndToEnd(t *testing.T) {
	h := newHarness(t)

	if code, _, errs := h.run("", "targets"); code != exitError || !strings.Contains(errs, "announcer init") {
		t.Fatalf("no config: %d %q", code, errs)
	}
	if code, out, _ := h.run("", "init"); code != exitOK || !strings.Contains(out, "Wrote") {
		t.Fatalf("init: %d %s", code, out)
	}
	if code, _, _ := h.run("", "init"); code != exitError {
		t.Fatal("a second init must not overwrite")
	}
	if err := os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	if code, _, errs := h.run(h.srv.URL+"/api/webhooks/1/a\n", "login", "discord-tns"); code != exitOK {
		t.Fatalf("login: %s", errs)
	}
	if code, _, errs := h.run(h.srv.URL+"/api/webhooks/2/b", "login", "discord-two"); code != exitOK {
		t.Fatalf("login without a newline: %s", errs)
	}
	if code, _, _ := h.run(h.srv.URL+"/api/webhooks/9/zz\n", "login", "discord-two"); code != exitError {
		t.Fatal("login to an unknown webhook should fail")
	}
	if _, out, _ := h.run("", "targets"); strings.Count(out, "✓") != 2 {
		t.Fatalf("targets:\n%s", out)
	}

	// a missing variable blocks everything
	if code, out, _ := h.run("", "preview"); code != exitError || !strings.Contains(out, "no value for {title}") {
		t.Fatalf("preview without title: %d\n%s", code, out)
	}
	code, out, _ := h.run("", "preview", "--var", "title=Fixing a G11")
	if code != exitOK || !strings.Contains(out, "Live on the bench: Fixing a G11 https://twitch.tv/iammrcupp") {
		t.Fatalf("preview: %d\n%s", code, out)
	}

	// not a terminal and no --yes: refuse
	if code, _, errs := h.run("", "send", "--var", "title=x"); code != exitError || !strings.Contains(errs, "--yes") {
		t.Fatalf("send without --yes: %d %s", code, errs)
	}
	if len(h.hookA.posts) != 0 {
		t.Fatal("it sent without --yes")
	}

	// one target broken: partial, and retry sends only that one
	h.hookB.broken = true
	code, out, _ = h.run("", "send", "-y", "--var", "title=Fixing a G11")
	if code != exitPartial || !strings.Contains(out, "✗ discord-two") || !strings.Contains(out, "announcer retry 20261208T183000Z-") {
		t.Fatalf("send: %d\n%s", code, out)
	}
	if strings.Contains(out, "/api/webhooks/2/b") {
		t.Fatalf("output leaks a webhook token:\n%s", out)
	}
	h.hookB.broken = false
	code, out, _ = h.run("", "retry", "-y")
	if code != exitOK || !strings.Contains(out, "✓ discord-two") || strings.Contains(out, "discord-tns") {
		t.Fatalf("retry: %d\n%s", code, out)
	}
	if len(h.hookA.posts) != 1 || len(h.hookB.posts) != 1 {
		t.Fatalf("posts: a=%d b=%d (each should be exactly 1)", len(h.hookA.posts), len(h.hookB.posts))
	}
	if code, out, _ := h.run("", "retry", "-y"); code != exitOK || !strings.Contains(out, "Nothing to retry") {
		t.Fatalf("second retry: %d %s", code, out)
	}

	_, out, _ = h.run("", "history")
	if !strings.Contains(out, "discord-tns sent, discord-two sent") {
		t.Fatalf("history:\n%s", out)
	}
	hist, _ := os.ReadFile(filepath.Join(h.dir, "history.jsonl"))
	if bytes.Contains(hist, []byte("/webhooks/")) {
		t.Fatal("history holds a webhook URL")
	}

	if code, out, _ := h.run("", "logout", "discord-two"); code != exitOK || !strings.Contains(out, "Forgot") {
		t.Fatalf("logout: %s", out)
	}
	if _, err := h.store.Get("discord-two"); err == nil {
		t.Fatal("logout left the secret")
	}
}

func TestCLIToAndUnknownTarget(t *testing.T) {
	h := newHarness(t)
	os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte(testConfig), 0o600)
	h.run(h.srv.URL+"/api/webhooks/1/a\n", "login", "discord-tns")
	code, out, _ := h.run("", "send", "-y", "--to", "discord-tns", "--var", "title=x")
	if code != exitOK || strings.Contains(out, "discord-two") {
		t.Fatalf("--to: %d\n%s", code, out)
	}
	if code, _, errs := h.run("", "send", "-y", "--to", "myspace", "--var", "title=x"); code != exitError || !strings.Contains(errs, `no target "myspace"`) {
		t.Fatalf("unknown target: %d %s", code, errs)
	}
}

func TestCLIUsage(t *testing.T) {
	h := newHarness(t)
	if code, _, _ := h.run(""); code != exitError {
		t.Error("no args should be an error")
	}
	if code, out, _ := h.run("", "help"); code != exitOK || !strings.Contains(out, "announcer send") {
		t.Errorf("help: %s", out)
	}
	if code, out, _ := h.run("", "version"); code != exitOK || strings.TrimSpace(out) != "dev" {
		t.Errorf("version: %q", out)
	}
}

// pasted is an adapter that signs in by a pasted address, like Meta's.
type pasted struct {
	platform.Adapter
	secret, address string
	kept            string // what KeptSecret returns
}

func (p *pasted) KeptSecret() string { return p.kept }

func (p *pasted) LoginPasted(_ context.Context, secret string, show func(platform.DeviceCode), paste func() (string, error)) (platform.Health, error) {
	show(platform.DeviceCode{URL: "https://example.com/dialog", Paste: true})
	a, err := paste()
	p.secret, p.address = secret, a
	return platform.Health{OK: true, Detail: "posting as the Page Test"}, err
}

func TestCLILoginPasted(t *testing.T) {
	h := newHarness(t)
	os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte("[targets.fb]\nkind = \"pasted\"\n[templates.a]\nbody = \"x\"\n"), 0o600)
	env, out, _ := h.env("app-secret\nhttps://localhost:7467/callback/meta?code=c&state=s\n")
	p := &pasted{}
	env.Kinds = map[string]platform.Kind{"pasted": {Name: "pasted", Prompt: "The Meta app secret", New: func(platform.Deps) platform.Adapter { return p }}}
	if code := run(context.Background(), []string{"login", "fb"}, env); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if p.secret != "app-secret" || !strings.Contains(p.address, "code=c") {
		t.Errorf("got %q %q", p.secret, p.address)
	}
	if !strings.Contains(out.String(), "https://example.com/dialog") || !strings.Contains(out.String(), "doesn't load") {
		t.Errorf("output %s", out)
	}
}

// TestCLILoginKeptSecret: a second Meta target reuses the app secret the
// first already holds, so nothing asks 1Password (or anyone) again.
func TestCLILoginKeptSecret(t *testing.T) {
	h := newHarness(t)
	os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte(`[targets.fb]
kind = "facebook"
client_id = "app1"
config_id = "c"
[targets.ig]
kind = "instagram"
client_id = "app1"
config_id = "c"
image_url = "https://example.com/a.jpg"
[targets.other]
kind = "instagram"
client_id = "app2"
config_id = "c"
image_url = "https://example.com/a.jpg"
[templates.a]
body = "x"
`), 0o600)
	adapters := map[string]*pasted{"fb": {kept: "s1"}, "ig": {}, "other": {}}
	kinds := func() map[string]platform.Kind {
		k := platform.Kind{Prompt: "The Meta app secret", New: func(d platform.Deps) platform.Adapter { return adapters[d.ID] }}
		return map[string]platform.Kind{"facebook": k, "instagram": k}
	}
	login := func(input string, args ...string) (string, *pasted) {
		env, out, errs := h.env(input)
		env.Kinds = kinds()
		if code := run(context.Background(), append([]string{"login"}, args...), env); code != 0 {
			t.Fatalf("login %v: exit %d: %s %s", args, code, out, errs)
		}
		return out.String(), adapters[args[len(args)-1]]
	}

	out, p := login("https://x/callback?code=c\n", "ig")
	if p.secret != "s1" || !strings.Contains(out, "already stored for fb") {
		t.Errorf("reuse: secret %q, output %s", p.secret, out)
	}
	if _, p = login("typed\nhttps://x/callback?code=c\n", "other"); p.secret != "typed" {
		t.Errorf("another app's target took someone else's secret: %q", p.secret)
	}
	if _, p = login("fresh\nhttps://x/callback?code=c\n", "--new-secret", "ig"); p.secret != "fresh" {
		t.Errorf("--new-secret: %q", p.secret)
	}
}
