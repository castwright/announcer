package youtube

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
)

// fakeGoogle is accounts.google.com, oauth2.googleapis.com and the YouTube API.
type fakeGoogle struct {
	mu        sync.Mutex
	challenge string
	access    int
	refreshes int
	revoked   bool
	live      bool
	posted    []map[string]any
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ParseForm()
	bearer := "Bearer at" + string(rune('0'+f.access))
	switch r.URL.Path {
	case "/token":
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("code") != "good-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"Bad code"}`)
				return
			}
			f.access++
			io.WriteString(w, `{"access_token":"at`+string(rune('0'+f.access))+`","refresh_token":"rt","expires_in":3599}`)
		case "refresh_token":
			if f.revoked || r.Form.Get("refresh_token") != "rt" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
				return
			}
			f.refreshes++
			f.access++
			io.WriteString(w, `{"access_token":"at`+string(rune('0'+f.access))+`","expires_in":3599}`)
		}
	case "/yt/channels":
		io.WriteString(w, `{"items":[{"id":"UC1","snippet":{"title":"IamMrCupp"}}]}`)
	case "/yt/liveBroadcasts":
		if r.Header.Get("Authorization") != bearer {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`)
			return
		}
		if r.URL.Query().Get("broadcastStatus") != "active" || !f.live {
			io.WriteString(w, `{"items":[]}`)
			return
		}
		io.WriteString(w, `{"items":[{"id":"vid1","snippet":{"liveChatId":"chat1"}}]}`)
	case "/yt/liveChat/messages":
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		f.posted = append(f.posted, m)
		io.WriteString(w, `{"id":"msg1"}`)
	default:
		http.NotFound(w, r)
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T) (*Adapter, *fakeGoogle, *secrets.Memory, *clock) {
	t.Helper()
	f := &fakeGoogle{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := secrets.NewMemory()
	a := New(platform.Deps{ID: "youtube", Target: config.Target{Kind: "youtube", ClientID: "cid"}, Secrets: s, HTTP: srv.Client()})
	a.AuthURL, a.TokenURL, a.APIBase = srv.URL+"/auth", srv.URL+"/token", srv.URL+"/yt"
	c := &clock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	a.Now = c.now
	return a, f, s, c
}

// browser plays the person: open the auth URL, come back to the redirect.
func browser(t *testing.T, f *fakeGoogle, code string, tamperState bool) func(platform.DeviceCode) {
	return func(dc platform.DeviceCode) {
		u, err := url.Parse(dc.URL)
		if err != nil {
			t.Error(err)
			return
		}
		q := u.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "offline" || q.Get("scope") != Scope {
			t.Errorf("auth URL = %s", dc.URL)
		}
		f.mu.Lock()
		f.challenge = q.Get("code_challenge")
		f.mu.Unlock()
		state := q.Get("state")
		go func() {
			if tamperState {
				resp, err := http.Get(q.Get("redirect_uri") + "?state=wrong&code=" + code)
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode != 400 {
						t.Errorf("wrong state answered %d", resp.StatusCode)
					}
				}
			}
			resp, err := http.Get(q.Get("redirect_uri") + "?" + url.Values{"state": {state}, "code": {code}}.Encode())
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
}

func login(t *testing.T, a *Adapter, f *fakeGoogle) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := a.LoginInteractive(ctx, "csecret", browser(t, f, "good-code", true))
	if err != nil || h.Detail != "signed in as IamMrCupp" {
		t.Fatalf("login: %+v %v", h, err)
	}
}

func TestLoginAndSendWhileLive(t *testing.T) {
	a, f, s, _ := setup(t)
	login(t, a, f)
	raw, _ := s.Get("youtube")
	if !strings.Contains(raw, `"client_secret":"csecret"`) || !strings.Contains(raw, `"refresh":"rt"`) {
		t.Errorf("stored = %s", raw)
	}
	if r := a.Send(context.Background(), platform.Draft{Text: "x"}); r.State != platform.Failed || !strings.Contains(r.Error, "only exists while") {
		t.Errorf("send while offline = %+v", r)
	}
	if h := a.Check(context.Background()); !h.OK || h.Detail != "signed in as IamMrCupp, not live now" {
		t.Errorf("Check = %+v", h)
	}
	f.live = true
	r := a.Send(context.Background(), platform.Draft{Text: "Live now:\nfixing a G11"})
	if r.State != platform.Sent || r.ID != "msg1" || r.URL != "https://www.youtube.com/watch?v=vid1" {
		t.Fatalf("send = %+v", r)
	}
	sn := f.posted[0]["snippet"].(map[string]any)
	if sn["liveChatId"] != "chat1" || sn["textMessageDetails"].(map[string]any)["messageText"] != "Live now: fixing a G11" {
		t.Errorf("posted %v", sn)
	}
}

func TestBadCodeStoresNothing(t *testing.T) {
	a, f, s, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.LoginInteractive(ctx, "csecret", browser(t, f, "bad-code", false)); err == nil {
		t.Fatal("bad code logged in")
	}
	if _, err := s.Get("youtube"); err == nil {
		t.Error("stored after a failed login")
	}
}

func TestExpiryAnd401Refresh(t *testing.T) {
	a, f, _, c := setup(t)
	login(t, a, f)
	f.live = true
	c.t = c.t.Add(2 * time.Hour)
	if r := a.Send(context.Background(), platform.Draft{Text: "x"}); r.State != platform.Sent {
		t.Fatalf("after expiry = %+v", r)
	}
	if f.refreshes != 1 {
		t.Errorf("refreshes = %d", f.refreshes)
	}
	f.mu.Lock()
	f.access++ // Google dropped the access token early
	f.mu.Unlock()
	if r := a.Send(context.Background(), platform.Draft{Text: "x"}); r.State != platform.Sent {
		t.Fatalf("after 401 = %+v", r)
	}
	if f.refreshes != 2 {
		t.Errorf("refreshes = %d", f.refreshes)
	}
}

func TestRevokedSaysLogInAgain(t *testing.T) {
	a, f, _, c := setup(t)
	login(t, a, f)
	f.revoked = true
	c.t = c.t.Add(2 * time.Hour)
	r := a.Send(context.Background(), platform.Draft{Text: "x"})
	if r.State != platform.Failed || !strings.Contains(r.Error, "announcer login youtube") {
		t.Errorf("send = %+v", r)
	}
}

func TestRender(t *testing.T) {
	a := New(platform.Deps{})
	if d := a.Render(platform.Draft{Text: strings.Repeat("a", 200)}); d.Blocked() {
		t.Error("200 fits")
	}
	if d := a.Render(platform.Draft{Text: strings.Repeat("a", 201)}); !d.Blocked() {
		t.Error("201 should block")
	}
}
