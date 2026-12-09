package castwright

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/castwright/castwrighttest"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestResolve(t *testing.T) {
	managed := map[string]string{"CASTWRIGHT_API": "http://127.0.0.1:4466/", "CASTWRIGHT_PLUGIN_TOKEN_FILE": "/run/tok", "CASTWRIGHT_PLUGIN_API": "1,2"}
	s, err := Resolve(env(managed), Flags{On: true})
	if err != nil || s.Mode != Managed || s.API != "http://127.0.0.1:4466" || s.TokenFile != "/run/tok" {
		t.Errorf("managed: %+v %v", s, err)
	}
	managed["CASTWRIGHT_PLUGIN_API"] = "2"
	if _, err := Resolve(env(managed), Flags{}); err == nil || !strings.Contains(err.Error(), "speaks 1") {
		t.Errorf("unsupported API: %v", err)
	}
	if s, err := Resolve(env(nil), Flags{}); err != nil || s.Mode != Off {
		t.Errorf("off: %+v %v", s, err)
	}
	if _, err := Resolve(env(nil), Flags{On: true}); err == nil {
		t.Error("attached without a token file")
	}
	s, err = Resolve(env(nil), Flags{On: true, TokenFile: "/tmp/t"})
	if err != nil || s.Mode != Attached || s.API != DefaultAPI {
		t.Errorf("attached: %+v %v", s, err)
	}
	if _, err := Resolve(env(nil), Flags{On: true, TokenFile: "/tmp/t", API: "127.0.0.1:4466"}); err == nil {
		t.Error("an address without a scheme")
	}
	if got := wsURL("https://x.example:9/base/"); got != "wss://x.example:9/base/ws" {
		t.Errorf("wsURL = %s", got)
	}
	for in, want := range map[string]string{"v1.2.3": "1.2.3", "dev": DevVersion, "1.2": DevVersion, "0.3.0-rc.1": "0.3.0-rc.1"} {
		if got := PluginVersion(in); got != want {
			t.Errorf("PluginVersion(%q) = %q", in, got)
		}
	}
}

func TestStream(t *testing.T) {
	var s Stream
	s.applyLive(json.RawMessage(`{"live":true,"since_unix":1765300000,"recording":true,"youtube":[{"output":"a","state":"preparing"},{"output":"b","state":"live","broadcast":{"id":"xyz","title":"t","source":"created","auto_stop":true}}]}`))
	s.applyType(json.RawMessage(`{"active":"BENCH","layout":null,"types":[{"id":"BENCH","name":"Bench"},{"id":"DJ","name":"DJ"}]}`))
	s.applyInfo(json.RawMessage(`{"twitch":{"error":"not signed in"},"youtube":{"broadcast":"xyz","title":"Fixing a G11","category":"Science & Technology","output":"b"}}`))
	if !s.Live || s.Since != 1765300000 || s.YouTubeID != "xyz" || s.StreamType != "BENCH" || s.StreamTypeName != "Bench" ||
		s.Title != "Fixing a G11" || s.Game != "Science & Technology" || s.InfoError != "not signed in" {
		t.Errorf("stream = %+v", s)
	}
	v := s.Vars()
	if v["title"] != "Fixing a G11" || v["stream_type"] != "Bench" || v["youtube_url"] != "https://www.youtube.com/watch?v=xyz" || v["youtube_id"] != "xyz" {
		t.Errorf("vars = %v", v)
	}

	// Off air: since_unix is null; nothing unknown becomes a variable.
	var off Stream
	off.applyLive(json.RawMessage(`{"live":false,"since_unix":null}`))
	off.applyType(json.RawMessage(`{"active":null,"types":[]}`))
	off.applyInfo(json.RawMessage(`{}`))
	if off.Live || off.Since != 0 || len(off.Vars()) != 0 {
		t.Errorf("off air = %+v %v", off, off.Vars())
	}
}

type host struct {
	mu      sync.Mutex
	on      bool
	streams []Stream
}

func (h *host) Connected(on bool) { h.mu.Lock(); h.on = on; h.mu.Unlock() }
func (h *host) Stream(s Stream)   { h.mu.Lock(); h.streams = append(h.streams, s); h.mu.Unlock() }
func (h *host) Action(context.Context, string, json.RawMessage) (any, *Error) {
	return map[string]any{"ok": true}, nil
}

// A grant without actions:provide and docks:provide: the engine refuses a
// hello offering them, so the next offers nothing and still connects.
func TestHelloWithLessGranted(t *testing.T) {
	engine := castwrighttest.New("tok", []string{"state:read"}, nil)
	defer engine.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("tok"), 0o600)
	var logs []string
	var mu sync.Mutex
	h := &host{}
	ctx, cancel := context.WithCancel(context.Background())
	a := Start(ctx, Options{
		Settings: Settings{Mode: Attached, API: engine.URL, TokenFile: tokenFile},
		Version:  "1.0.0", BaseURL: "http://127.0.0.1:1", Host: h,
		Log:     func(s string) { mu.Lock(); logs = append(logs, s); mu.Unlock() },
		Backoff: func(int) time.Duration { return 10 * time.Millisecond },
	})
	defer func() { cancel(); <-a.Done() }()
	if _, ok := engine.WaitConnected(5 * time.Second); !ok {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("never connected: %v", logs)
	}
	var hellos []string
	for _, c := range engine.Calls() {
		if c.Method == "plugin.hello" {
			hellos = append(hellos, string(c.Params))
		}
	}
	if len(hellos) != 2 || !strings.Contains(hellos[0], `"actions"`) || strings.Contains(hellos[1], `"actions"`) || strings.Contains(hellos[1], `"docks"`) {
		t.Errorf("hellos:\n%s", strings.Join(hellos, "\n"))
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "grant announcer") {
		t.Errorf("logs: %s", joined)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !a.Granted("state:read") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !a.Granted("state:read") || a.Granted("actions:provide") {
		t.Error("granted")
	}
}
