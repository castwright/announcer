//go:build !nocastwright

package main

// Plugin mode from the outside: cmdPlugin against the fake engine, with
// two fake Discord webhooks as the targets.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/castwright/castwrighttest"
)

const pluginToken = "cw-test-token-never-printed-8e2a"

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var dockLine = regexp.MustCompile(`dock at (http://127\.0\.0\.1:\d+)/dock`)

type plugin struct {
	t      *testing.T
	base   string
	token  string
	out    *syncBuf
	errs   *syncBuf
	done   chan error
	cancel context.CancelFunc
}

// startPlugin runs `announcer --castwright` as the engine would start it.
func startPlugin(t *testing.T, h *harness, engine *castwrighttest.Engine) *plugin {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte(pluginToken+"\n"), 0o600)
	env, _, _ := h.env("")
	p := &plugin{t: t, out: &syncBuf{}, errs: &syncBuf{}, done: make(chan error, 1)}
	env.Stdout, env.Stderr = p.out, p.errs
	vars := map[string]string{
		"CASTWRIGHT_API":               engine.URL,
		"CASTWRIGHT_PLUGIN_TOKEN_FILE": tokenFile,
		"CASTWRIGHT_PLUGIN_API":        "1",
		"CASTWRIGHT_PLUGIN_ID":         "announcer",
	}
	env.Getenv = func(k string) string { return vars[k] }
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	go func() { p.done <- cmdPlugin(ctx, env, []string{"--castwright"}) }()
	t.Cleanup(func() {
		cancel()
		<-p.done
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := dockLine.FindStringSubmatch(p.out.String()); m != nil {
			p.base = m[1]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.base == "" {
		t.Fatalf("no dock line:\n%s\n%s", p.out.String(), p.errs.String())
	}
	return p
}

func (p *plugin) do(method, path string, headers map[string]string, body string) (int, string) {
	p.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, p.base+path, r)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (p *plugin) dock(method, path, body string) (int, string) {
	p.t.Helper()
	if p.token == "" {
		code, s := p.do("GET", "/api/dock/session", nil, "")
		var v struct{ Token string }
		if code != 200 || json.Unmarshal([]byte(s), &v) != nil || v.Token == "" {
			p.t.Fatalf("session: %d %s", code, s)
		}
		p.token = v.Token
	}
	return p.do(method, path, map[string]string{dockTokenHeader: p.token, "Content-Type": "application/json"}, body)
}

// action invokes one of announcer's actions the way the engine does.
func action(t *testing.T, engine *castwrighttest.Engine, conn *castwrighttest.Conn, id, name string, params any) string {
	t.Helper()
	conn.Event("plugin.action", map[string]any{"call_id": id, "action": name, "params": params, "timeout_ms": 5000})
	for {
		c, ok := engine.NextCall("plugin.action.result", 5*time.Second)
		if !ok {
			t.Fatalf("no answer to %s", name)
		}
		if strings.Contains(string(c.Params), `"call_id":"`+id+`"`) {
			return string(c.Params)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fakeHook) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

func (f *fakeHook) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.posts) == 0 {
		return ""
	}
	return f.posts[len(f.posts)-1]
}

const pluginConfig = `
default = "bench"
[vars]
url = "https://twitch.tv/iammrcupp"
[targets.discord-tns]
kind = "discord"
[targets.discord-two]
kind = "discord"
[templates.bench]
body = "Live on the bench: {title} ({game}) {url}"
[templates.dj]
body = "DJ set: {title} {youtube_url}"
`

func TestCastwrightPlugin(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte(pluginConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, path := range map[string]string{"discord-tns": "/api/webhooks/1/a", "discord-two": "/api/webhooks/2/b"} {
		if code, _, errs := h.run(h.srv.URL+path+"\n", "login", id); code != exitOK {
			t.Fatalf("login %s: %s", id, errs)
		}
	}

	engine := castwrighttest.New(pluginToken, []string{"state:read", "actions:provide", "docks:provide"}, nil)
	defer engine.Close()
	live := map[string]any{"live": false, "since_unix": nil, "recording": false}
	engine.Answer("live.get", live)
	engine.Answer("stream-type.get", map[string]any{"active": "DJ", "types": []any{
		map[string]any{"id": "BENCH", "name": "Bench"}, map[string]any{"id": "DJ", "name": "DJ set"}}})
	engine.Answer("stream-info.get", map[string]any{
		"twitch":  map[string]any{"title": "Friday house", "category": "Music", "tags": []string{}, "language": "en"},
		"youtube": map[string]any{"error": "not signed in", "output": "yt"},
	})
	p := startPlugin(t, h, engine)
	conn, ok := engine.WaitConnected(5 * time.Second)
	if !ok {
		t.Fatalf("no hello:\n%s", p.errs.String())
	}

	var hello struct {
		ID, Version, API string
		BaseURL          string `json:"base_url"`
		Provides         struct{ Docks, Actions []string }
	}
	json.Unmarshal(engine.Calls()[0].Params, &hello)
	if hello.ID != "announcer" || hello.API != "1" || hello.Version != "0.0.0-dev" || hello.BaseURL != p.base ||
		fmt.Sprint(hello.Provides.Docks) != "[dock]" || fmt.Sprint(hello.Provides.Actions) != "[announce.send announce.retry]" {
		t.Errorf("hello = %s", engine.Calls()[0].Params)
	}
	for _, a := range engine.Auth() {
		if a != "Bearer "+pluginToken {
			t.Errorf("auth header %q", a)
		}
	}
	if code, body := p.do("GET", "/healthz", nil, ""); code != 200 || body != `{"ok":true}` {
		t.Errorf("/healthz = %d %s", code, body)
	}
	if code, body := p.do("GET", "/dock", nil, ""); code != 200 || !strings.Contains(body, "Announce") {
		t.Errorf("/dock = %d", code)
	}

	// The dock's guards: a page elsewhere can't have the token, and the API
	// wants it.
	if code, _ := p.do("GET", "/api/dock/session", map[string]string{"Origin": "https://evil.example"}, ""); code != 403 {
		t.Errorf("session from another origin: %d", code)
	}
	if code, _ := p.do("GET", "/api/dock/state", nil, ""); code != 403 {
		t.Errorf("state without the token: %d", code)
	}
	if code, _ := p.do("GET", "/api/dock/state", map[string]string{dockTokenHeader: "wrong"}, ""); code != 403 {
		t.Errorf("state with a wrong token: %d", code)
	}

	// Off air: the dock knows the stream, and the action won't post.
	var st struct {
		Connected bool
		Ready     bool
		Done      bool
		Template  string
		Stream    struct {
			Live        bool
			Title, Game string
		}
	}
	waitFor(t, "the stream info", func() bool {
		_, s := p.dock("GET", "/api/dock/state", "")
		json.Unmarshal([]byte(s), &st)
		return st.Connected && st.Stream.Title != ""
	})
	if st.Stream.Live || st.Ready || st.Stream.Game != "Music" || st.Template != "dj" {
		t.Errorf("off air state: %+v", st)
	}
	if got := action(t, engine, conn, "c-1", "announce.send", map[string]any{}); !strings.Contains(got, `"code":409`) || !strings.Contains(got, "isn't live") {
		t.Errorf("send while off air: %s", got)
	}

	// The stream type changes off air: the dock follows it, by the engine's
	// event when one comes (a stream-type event doesn't reach a plugin's
	// token today) and by reading it again when none does.
	for _, want := range []struct {
		id, template string
		event        bool
	}{{"BENCH", "bench", true}, {"DJ", "dj", true}, {"BENCH", "bench", false}, {"DJ", "dj", false}} {
		reply := map[string]any{"active": want.id, "types": []any{
			map[string]any{"id": "BENCH", "name": "Bench"}, map[string]any{"id": "DJ", "name": "DJ set"}}}
		engine.Answer("stream-type.get", reply)
		if want.event {
			conn.Event("stream-type", reply)
		}
		waitFor(t, "template "+want.template, func() bool {
			_, s := p.dock("GET", "/api/dock/state", "")
			json.Unmarshal([]byte(s), &st)
			return st.Template == want.template
		})
	}

	// Going live: the dock gets ready; nothing posts by itself.
	engine.Answer("live.get", map[string]any{"live": true, "since_unix": 1765300000, "recording": true,
		"youtube": []any{map[string]any{"output": "yt", "state": "live", "broadcast": map[string]any{"id": "abc123", "title": "x", "source": "created", "auto_stop": true}}}})
	conn.Event("live", map[string]any{"live": true, "since_unix": 1765300000})
	waitFor(t, "ready", func() bool {
		_, s := p.dock("GET", "/api/dock/state", "")
		json.Unmarshal([]byte(s), &st)
		return st.Ready
	})
	time.Sleep(100 * time.Millisecond)
	if h.hookA.count()+h.hookB.count() != 0 {
		t.Fatal("going live posted by itself")
	}

	// The Stream Deck key: the stream type's template, the engine's vars.
	got := action(t, engine, conn, "c-2", "announce.send", map[string]any{})
	if !strings.Contains(got, `"template":"dj"`) || !strings.Contains(got, `"targets":["discord-tns","discord-two"]`) {
		t.Fatalf("announce.send: %s", got)
	}
	waitFor(t, "both posts", func() bool { return h.hookA.count() == 1 && h.hookB.count() == 1 })
	if want := "DJ set: Friday house https://www.youtube.com/watch?v=abc123"; h.hookA.last() != want {
		t.Errorf("posted %q, want %q", h.hookA.last(), want)
	}

	// The same go-live again: refused, from the action and from a restart.
	if got := action(t, engine, conn, "c-3", "announce.send", map[string]any{}); !strings.Contains(got, `"code":409`) || !strings.Contains(got, "already announced") {
		t.Errorf("second send: %s", got)
	}
	waitFor(t, "done", func() bool {
		_, s := p.dock("GET", "/api/dock/state", "")
		json.Unmarshal([]byte(s), &st)
		return st.Done && !st.Ready
	})

	// Retry: nothing failed, so nothing to do. Then a target that fails,
	// retried.
	if got := action(t, engine, conn, "c-4", "announce.retry", map[string]any{}); !strings.Contains(got, `"code":409`) {
		t.Errorf("retry with nothing failed: %s", got)
	}
	h.hookB.mu.Lock()
	h.hookB.broken = true
	h.hookB.mu.Unlock()
	if got := action(t, engine, conn, "c-5", "announce.send", map[string]any{"template": "bench", "force": true}); strings.Contains(got, "error") {
		t.Fatalf("forced send: %s", got)
	}
	waitFor(t, "discord-two to fail", func() bool {
		_, s := p.dock("GET", "/api/dock/state", "")
		var v struct {
			Last struct {
				Latest map[string]struct{ State string }
			}
		}
		json.Unmarshal([]byte(s), &v)
		return v.Last.Latest["discord-two"].State == "failed" && v.Last.Latest["discord-tns"].State == "sent"
	})
	if want := "Live on the bench: Friday house (Music) https://twitch.tv/iammrcupp"; h.hookA.last() != want {
		t.Errorf("posted %q, want %q", h.hookA.last(), want)
	}
	h.hookB.mu.Lock()
	h.hookB.broken = false
	h.hookB.mu.Unlock()
	if got := action(t, engine, conn, "c-6", "announce.retry", map[string]any{}); !strings.Contains(got, `"targets":["discord-two"]`) {
		t.Fatalf("retry: %s", got)
	}
	waitFor(t, "the retried post", func() bool { return h.hookB.count() == 2 })

	// Bad params and unknown actions are refused, not crashed on.
	if got := action(t, engine, conn, "c-7", "announce.send", map[string]any{"nope": 1}); !strings.Contains(got, `"code":400`) {
		t.Errorf("bad params: %s", got)
	}
	if got := action(t, engine, conn, "c-8", "announce.nope", map[string]any{}); !strings.Contains(got, `"code":404`) {
		t.Errorf("unknown action: %s", got)
	}

	// The dock's own send previews first and checks what it showed.
	code, body := p.dock("POST", "/api/dock/announce", `{"template":"dj","force":true,"expect":{"discord-tns":"stale"}}`)
	if code != 409 || !strings.Contains(body, "changed") {
		t.Errorf("stale dock send: %d %s", code, body)
	}

	// Shutdown: managed, so announcer stops.
	conn.Event("plugin.shutdown", map[string]any{"reason": "engine-exit", "grace_ms": 2000})
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("exit: %v", err)
		}
		p.done <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("didn't stop after plugin.shutdown")
	}
	for _, s := range []string{p.out.String(), p.errs.String()} {
		if strings.Contains(s, pluginToken) || strings.Contains(s, p.token) {
			t.Fatalf("printed a token:\n%s", s)
		}
	}
}

// TestCastwrightConformance runs Castwright's own conformance suite
// (castwright-plugin-fake) against the binary, started the way the engine
// starts a plugin. CI sets CASTWRIGHT_PLUGIN_FAKE.
func TestCastwrightConformance(t *testing.T) {
	fake := os.Getenv("CASTWRIGHT_PLUGIN_FAKE")
	if fake == "" {
		t.Skip("CASTWRIGHT_PLUGIN_FAKE isn't set")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "announcer")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	plugin := filepath.Join(dir, "announcer")
	if err := os.CopyFS(plugin, os.DirFS("castwright")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(bin)
	if err := os.WriteFile(filepath.Join(plugin, "announcer"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	// No config: the actions answer, but nothing can be sent, and no
	// keyring is touched.
	cmd := exec.Command(fake, plugin, "--expect", "live.get", "--expect", "stream-info.get")
	cmd.Env = append(os.Environ(), "ANNOUNCER_CONFIG_DIR="+filepath.Join(dir, "config"))
	out, err := cmd.CombinedOutput()
	t.Logf("castwright-plugin-fake:\n%s", out)
	if err != nil {
		t.Fatalf("conformance failed: %v", err)
	}
}
