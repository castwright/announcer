package twitch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
)

// fakeTwitch is id.twitch.tv and api.twitch.tv in one.
type fakeTwitch struct {
	mu        sync.Mutex
	polls     int // token polls before approval
	gen       int // token generation: access "a<gen>", refresh "r<gen>"
	refreshes int
	announces []map[string]string
	annQuery  []string
	chats     []map[string]string
	dropChat  bool
	revoked   bool
}

func (f *fakeTwitch) tokens(w http.ResponseWriter) {
	f.gen++
	json.NewEncoder(w).Encode(map[string]any{
		"access_token": "a" + itoa(f.gen), "refresh_token": "r" + itoa(f.gen), "expires_in": 14400,
	})
}

func itoa(n int) string { return strconv.Itoa(n) }

func herr(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"status": status, "message": msg})
}

func (f *fakeTwitch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ParseForm()
	current := "Bearer a" + itoa(f.gen)
	switch r.URL.Path {
	case "/oauth2/device":
		if r.Form.Get("client_id") != "cid" || !strings.Contains(r.Form.Get("scopes"), "moderator:manage:announcements") {
			herr(w, 400, "bad device request")
			return
		}
		io.WriteString(w, `{"device_code":"dev","user_code":"ABCD-EFGH","verification_uri":"https://www.twitch.tv/activate?device-code=ABCD-EFGH","expires_in":1800,"interval":0}`)
	case "/oauth2/token":
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			f.polls++
			if f.polls < 2 {
				herr(w, 400, "authorization_pending")
				return
			}
			f.tokens(w)
		case "refresh_token":
			if f.revoked || r.Form.Get("refresh_token") != "r"+itoa(f.gen) {
				herr(w, 400, "Invalid refresh token")
				return
			}
			f.refreshes++
			f.tokens(w)
		}
	case "/oauth2/validate":
		if r.Header.Get("Authorization") != "OAuth a"+itoa(f.gen) {
			herr(w, 401, "invalid access token")
			return
		}
		io.WriteString(w, `{"login":"iammrcupp","user_id":"111","scopes":["moderator:manage:announcements","user:write:chat"]}`)
	case "/helix/users":
		if r.URL.Query().Get("login") == "techno1d" {
			io.WriteString(w, `{"data":[{"id":"222","login":"techno1d"}]}`)
			return
		}
		io.WriteString(w, `{"data":[]}`)
	case "/helix/chat/announcements":
		if r.Header.Get("Authorization") != current || r.Header.Get("Client-Id") != "cid" {
			herr(w, 401, "Invalid OAuth token")
			return
		}
		var m map[string]string
		json.NewDecoder(r.Body).Decode(&m)
		f.announces = append(f.announces, m)
		f.annQuery = append(f.annQuery, r.URL.RawQuery)
		w.WriteHeader(204)
	case "/helix/chat/messages":
		if r.Header.Get("Authorization") != current {
			herr(w, 401, "Invalid OAuth token")
			return
		}
		var m map[string]string
		json.NewDecoder(r.Body).Decode(&m)
		f.chats = append(f.chats, m)
		if f.dropChat {
			io.WriteString(w, `{"data":[{"message_id":"","is_sent":false,"drop_reason":{"code":"msg_duplicate","message":"Your message is identical to the one you sent within the last 30 seconds."}}]}`)
			return
		}
		io.WriteString(w, `{"data":[{"message_id":"m1","is_sent":true}]}`)
	default:
		http.NotFound(w, r)
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T, target config.Target) (*Adapter, *fakeTwitch, *secrets.Memory, *clock) {
	t.Helper()
	f := &fakeTwitch{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := secrets.NewMemory()
	target.Kind, target.ClientID = "twitch", "cid"
	a := New(platform.Deps{ID: "twitch", Target: target, Secrets: s, HTTP: srv.Client()})
	a.IDBase, a.APIBase = srv.URL, srv.URL
	c := &clock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	a.Now = c.now
	a.MinPoll = time.Millisecond
	return a, f, s, c
}

func login(t *testing.T, a *Adapter) platform.DeviceCode {
	t.Helper()
	var shown platform.DeviceCode
	h, err := a.LoginInteractive(context.Background(), "", func(dc platform.DeviceCode) { shown = dc })
	if err != nil || !h.OK {
		t.Fatalf("login: %+v %v", h, err)
	}
	return shown
}

func TestLoginAndAnnounce(t *testing.T) {
	a, f, s, _ := setup(t, config.Target{Color: "purple"})
	if _, err := a.Login(context.Background(), "x"); err == nil {
		t.Error("a typed secret should be refused")
	}
	if r := a.Send(context.Background(), platform.Draft{Text: "x"}); r.State != platform.Failed {
		t.Fatalf("send before login = %+v", r)
	}
	dc := login(t, a)
	if dc.UserCode != "ABCD-EFGH" || dc.ExpiresIn != 30*time.Minute || f.polls != 2 {
		t.Errorf("device code %+v after %d polls", dc, f.polls)
	}
	raw, _ := s.Get("twitch")
	if !strings.Contains(raw, `"refresh":"r1"`) || !strings.Contains(raw, `"channel":"iammrcupp"`) {
		t.Errorf("stored = %s", raw)
	}
	r := a.Send(context.Background(), a.Render(platform.Draft{Text: "Live on the bench:\nfixing a G11"}))
	if r.State != platform.Sent || r.URL != "https://www.twitch.tv/iammrcupp" {
		t.Fatalf("send = %+v", r)
	}
	if got := f.announces[0]; got["message"] != "Live on the bench: fixing a G11" || got["color"] != "purple" {
		t.Errorf("announced %v", got)
	}
	if f.annQuery[0] != "broadcaster_id=111&moderator_id=111" {
		t.Errorf("query = %s", f.annQuery[0])
	}
	if h := a.Check(context.Background()); !h.OK || !strings.Contains(h.Detail, "announcement in #iammrcupp") {
		t.Errorf("Check = %+v", h)
	}
}

func TestExpiredTokenRefreshesAndStoresTheNewPair(t *testing.T) {
	a, f, s, c := setup(t, config.Target{})
	login(t, a)
	c.t = c.t.Add(5 * time.Hour) // past the 4 h access token
	if r := a.Send(context.Background(), platform.Draft{Text: "hi"}); r.State != platform.Sent {
		t.Fatalf("send = %+v", r)
	}
	raw, _ := s.Get("twitch")
	if f.refreshes != 1 || !strings.Contains(raw, `"refresh":"r2"`) {
		t.Errorf("refreshes %d, stored %s", f.refreshes, raw)
	}
}

func Test401RefreshesOnce(t *testing.T) {
	a, f, _, _ := setup(t, config.Target{})
	login(t, a)
	// Twitch dropped the access token early; the refresh token still works.
	raw, _ := a.deps.Secrets.Get("twitch")
	a.deps.Secrets.Set("twitch", strings.Replace(raw, `"access":"a1"`, `"access":"stale"`, 1))
	if r := a.Send(context.Background(), platform.Draft{Text: "hi"}); r.State != platform.Sent {
		t.Fatalf("send = %+v", r)
	}
	if f.refreshes != 1 {
		t.Errorf("refreshes = %d", f.refreshes)
	}
}

func TestRevokedSignInSaysLogInAgain(t *testing.T) {
	a, f, _, c := setup(t, config.Target{})
	login(t, a)
	f.revoked = true
	c.t = c.t.Add(5 * time.Hour)
	r := a.Send(context.Background(), platform.Draft{Text: "hi"})
	if r.State != platform.Failed || !strings.Contains(r.Error, "announcer login twitch") {
		t.Errorf("send = %+v", r)
	}
}

func TestChatModeAndOtherChannel(t *testing.T) {
	a, f, _, _ := setup(t, config.Target{Message: "chat", Channel: "#TechNo1d"})
	login(t, a)
	r := a.Send(context.Background(), platform.Draft{Text: "hi"})
	if r.State != platform.Sent || r.ID != "m1" || r.URL != "https://www.twitch.tv/techno1d" {
		t.Fatalf("send = %+v", r)
	}
	if m := f.chats[0]; m["broadcaster_id"] != "222" || m["sender_id"] != "111" {
		t.Errorf("chat = %v", m)
	}
	f.dropChat = true
	if r := a.Send(context.Background(), platform.Draft{Text: "hi"}); r.State != platform.Failed || !strings.Contains(r.Error, "identical") {
		t.Errorf("dropped = %+v", r)
	}
}

func TestUnknownChannel(t *testing.T) {
	a, _, s, _ := setup(t, config.Target{Channel: "nobody"})
	_, err := a.LoginInteractive(context.Background(), "", func(platform.DeviceCode) {})
	if err == nil || !strings.Contains(err.Error(), "no channel") {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.Get("twitch"); err == nil {
		t.Error("a failed login stored something")
	}
}

func TestRender(t *testing.T) {
	a := New(platform.Deps{})
	if d := a.Render(platform.Draft{Text: strings.Repeat("🔧", 500)}); d.Blocked() {
		t.Error("500 wrenches fit")
	}
	if d := a.Render(platform.Draft{Text: strings.Repeat("a", 501)}); !d.Blocked() {
		t.Error("501 should block")
	}
	if d := a.Render(platform.Draft{Text: "a\nb"}); d.Blocked() || len(d.Problems) != 1 {
		t.Errorf("newline should warn: %+v", d.Problems)
	}
}
