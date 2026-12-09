package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// webHarness is a logged-in harness with the web UI's handler in front of it.
func webHarness(t *testing.T) (*harness, http.Handler, *webServer) {
	t.Helper()
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.dir, "config.toml"), []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, path := range map[string]string{"discord-tns": "/api/webhooks/1/a", "discord-two": "/api/webhooks/2/b"} {
		if code, _, errs := h.run(h.srv.URL+path+"\n", "login", id); code != exitOK {
			t.Fatalf("login %s: %s", id, errs)
		}
	}
	env, _, _ := h.env("")
	ws := &webServer{env: env, token: "tok"}
	return h, ws.routes(), ws
}

type call struct {
	method, path, body, host string
	cookie, header           bool
}

func do(t *testing.T, hd http.Handler, c call) (int, string) {
	t.Helper()
	var body io.Reader
	if c.body != "" {
		body = strings.NewReader(c.body)
	}
	req := httptest.NewRequest(c.method, c.path, body)
	req.Host = "127.0.0.1:7466"
	if c.host != "" {
		req.Host = c.host
	}
	if c.cookie {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: "tok"})
	}
	if c.header {
		req.Header.Set(tokenHeader, "1")
	}
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func ok(method, path, body string) call {
	return call{method: method, path: path, body: body, cookie: true, header: true}
}

func TestWebGuards(t *testing.T) {
	_, hd, _ := webHarness(t)
	cases := map[string]struct {
		c    call
		want int
	}{
		"no cookie":         {call{method: "GET", path: "/api/state", header: true}, 403},
		"no header":         {call{method: "GET", path: "/api/state", cookie: true}, 403},
		"rebound host":      {call{method: "GET", path: "/api/state", cookie: true, header: true, host: "evil.example:7466"}, 421},
		"page without link": {call{method: "GET", path: "/"}, 403},
		"old link":          {call{method: "GET", path: "/?t=nope"}, 403},
		"page with cookie":  {call{method: "GET", path: "/", cookie: true}, 200},
		"state":             {ok("GET", "/api/state", ""), 200},
		"localhost is fine": {call{method: "GET", path: "/api/state", cookie: true, header: true, host: "localhost:7466"}, 200},
		"unknown field":     {ok("POST", "/api/preview", `{"template":"bench","nope":1}`), 400},
	}
	for name, tc := range cases {
		if code, body := do(t, hd, tc.c); code != tc.want {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}

	// The printed link sets a strict, HttpOnly cookie and drops the token from the URL.
	req := httptest.NewRequest("GET", "/?t=tok", nil)
	req.Host = "127.0.0.1:7466"
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, req)
	c := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || len(c) != 1 || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Errorf("link: %d %v %+v", w.Code, w.Header(), c)
	}
}

func TestWebPreviewSendRetry(t *testing.T) {
	h, hd, _ := webHarness(t)

	code, body := do(t, hd, ok("POST", "/api/preview", `{"vars":{"title":"G11"},"texts":{"discord-two":"just two"}}`))
	if code != 200 || !strings.Contains(body, "Live on the bench: G11 https://twitch.tv/iammrcupp") || !strings.Contains(body, `"text":"just two"`) {
		t.Fatalf("preview: %d %s", code, body)
	}

	// The texts the person saw must still be what goes out.
	req := `{"vars":{"title":"G11"},"texts":{"discord-two":"just two"},"expect":{"discord-tns":"something else","discord-two":"just two"}}`
	if code, body := do(t, hd, ok("POST", "/api/send", req)); code != http.StatusConflict || !strings.Contains(body, "discord-tns") {
		t.Fatalf("stale send: %d %s", code, body)
	}
	if code, _ := do(t, hd, ok("POST", "/api/send", `{"vars":{"title":"G11"}}`)); code != http.StatusConflict {
		t.Fatal("a send without expect should be refused")
	}
	if len(h.hookA.posts)+len(h.hookB.posts) != 0 {
		t.Fatal("a refused send posted")
	}

	h.hookB.broken = true
	req = `{"vars":{"title":"G11"},"texts":{"discord-two":"just two"},"expect":{"discord-tns":"Live on the bench: G11 https://twitch.tv/iammrcupp","discord-two":"just two"}}`
	code, body = do(t, hd, ok("POST", "/api/send", req))
	if code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	var it historyItem
	json.Unmarshal([]byte(body), &it)
	if it.Latest["discord-tns"].State != "sent" || it.Latest["discord-two"].State != "failed" {
		t.Fatalf("results: %+v", it.Latest)
	}
	if strings.Contains(body, "/api/webhooks/2/b") {
		t.Fatalf("a webhook token leaked: %s", body)
	}

	h.hookB.broken = false
	code, body = do(t, hd, ok("POST", "/api/retry", `{"id":"`+it.ID+`"}`))
	json.Unmarshal([]byte(body), &it)
	if code != 200 || it.Latest["discord-two"].State != "sent" || it.Attempts["discord-two"] != 2 || it.Attempts["discord-tns"] != 1 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if len(h.hookA.posts) != 1 || len(h.hookB.posts) != 1 || h.hookB.posts[0] != "just two" {
		t.Fatalf("posts: %v %v", h.hookA.posts, h.hookB.posts)
	}
	if code, _ := do(t, hd, ok("POST", "/api/retry", `{"id":"`+it.ID+`"}`)); code != http.StatusConflict {
		t.Error("nothing left to retry should say so")
	}

	code, body = do(t, hd, ok("GET", "/api/history", ""))
	if code != 200 || !strings.Contains(body, it.ID) {
		t.Fatalf("history: %d %s", code, body)
	}
	code, body = do(t, hd, ok("GET", "/api/health", ""))
	if code != 200 || strings.Count(body, `"ok":true`) != 2 {
		t.Fatalf("health: %d %s", code, body)
	}
}
