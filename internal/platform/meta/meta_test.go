package meta

import (
	"context"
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

// fakeMeta is threads.com, graph.threads.com, facebook.com and
// graph.facebook.com in one.
type fakeMeta struct {
	t        *testing.T
	mu       sync.Mutex
	redirect string // the redirect_uri the code exchange has to carry

	threadsToken string // the live long-lived Threads token
	refreshed    int
	posts        []url.Values // Threads containers
	published    []string

	pages     string // /me/accounts answer
	feed      []url.Values
	pageToken string
	media     []url.Values
	polls     int
	readyAt   int    // the poll that says FINISHED
	failWith  string // a container status_code to answer with instead
	igPublish int
}

func (f *fakeMeta) graphError(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(400)
	io.WriteString(w, `{"error":{"message":"`+msg+`","type":"OAuthException","code":`+itoa(code)+`}}`)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func (f *fakeMeta) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "token") {
		f.t.Errorf("a POST put a token in its URL: %s", r.URL)
	}
	r.ParseForm()
	tok := r.Form.Get("access_token")
	switch p := r.URL.Path; {
	// Threads
	case p == "/oauth/access_token":
		if r.Form.Get("client_secret") != "tsecret" || r.Form.Get("code") != "tcode" ||
			r.Form.Get("redirect_uri") != f.redirect || r.Form.Get("grant_type") != "authorization_code" {
			f.graphError(w, 100, "bad exchange")
			return
		}
		io.WriteString(w, `{"access_token":"short","user_id":17841400000000001}`)
	case p == "/access_token":
		if r.Form.Get("grant_type") != "th_exchange_token" || tok != "short" || r.Form.Get("client_secret") != "tsecret" {
			f.graphError(w, 100, "bad long exchange")
			return
		}
		f.threadsToken = "long1"
		io.WriteString(w, `{"access_token":"long1","token_type":"bearer","expires_in":5184000}`)
	case p == "/refresh_access_token":
		if r.Form.Get("grant_type") != "th_refresh_token" || tok != f.threadsToken {
			f.graphError(w, 190, "bad refresh")
			return
		}
		f.refreshed++
		f.threadsToken = "long" + itoa(f.refreshed+1)
		io.WriteString(w, `{"access_token":"`+f.threadsToken+`","expires_in":5184000}`)
	case p == "/v1.0/me":
		if tok != f.threadsToken {
			f.graphError(w, 190, "Error validating access token")
			return
		}
		io.WriteString(w, `{"id":"17841400000000001","username":"iammrcupp"}`)
	case p == "/v1.0/17841400000000001/threads":
		if tok != f.threadsToken {
			f.graphError(w, 190, "Error validating access token")
			return
		}
		f.posts = append(f.posts, r.Form)
		io.WriteString(w, `{"id":"container1"}`)
	case p == "/v1.0/17841400000000001/threads_publish":
		f.published = append(f.published, r.Form.Get("creation_id"))
		io.WriteString(w, `{"id":"post1"}`)
	case p == "/v1.0/post1":
		io.WriteString(w, `{"permalink":"https://www.threads.com/@iammrcupp/post/abc"}`)

	// Facebook
	case p == "/v27.0/oauth/access_token" && r.Form.Get("grant_type") == "fb_exchange_token":
		if r.Form.Get("fb_exchange_token") != "fbshort" || r.Form.Get("client_secret") != "fbsecret" {
			f.graphError(w, 100, "bad fb exchange")
			return
		}
		io.WriteString(w, `{"access_token":"fblong","token_type":"bearer"}`)
	case p == "/v27.0/oauth/access_token":
		if r.Form.Get("code") != "fbcode" || r.Form.Get("client_secret") != "fbsecret" || r.Form.Get("redirect_uri") != f.redirect {
			f.graphError(w, 100, "bad fb code")
			return
		}
		io.WriteString(w, `{"access_token":"fbshort"}`)
	case p == "/v27.0/me/accounts":
		if tok != "fblong" {
			f.graphError(w, 190, "bad user token")
			return
		}
		io.WriteString(w, f.pages)
	case p == "/v27.0/111/feed":
		if tok != f.pageToken {
			f.graphError(w, 190, "Error validating access token: The session has been invalidated")
			return
		}
		f.feed = append(f.feed, r.Form)
		io.WriteString(w, `{"id":"111_999"}`)
	case p == "/v27.0/111":
		io.WriteString(w, `{"name":"YOLO Electronics Repair","id":"111"}`)

	// Instagram
	case p == "/v27.0/178/media":
		f.media = append(f.media, r.Form)
		io.WriteString(w, `{"id":"c1"}`)
	case p == "/v27.0/c1":
		f.polls++
		switch {
		case f.failWith != "":
			io.WriteString(w, `{"status_code":"`+f.failWith+`","status":"Error: image too small"}`)
		case f.polls >= f.readyAt:
			io.WriteString(w, `{"status_code":"FINISHED"}`)
		default:
			io.WriteString(w, `{"status_code":"IN_PROGRESS"}`)
		}
	case p == "/v27.0/178/media_publish":
		if r.Form.Get("creation_id") != "c1" {
			f.graphError(w, 100, "bad creation id")
			return
		}
		f.igPublish++
		io.WriteString(w, `{"id":"ig1"}`)
	case p == "/v27.0/ig1":
		io.WriteString(w, `{"permalink":"https://www.instagram.com/p/xyz/"}`)
	case p == "/v27.0/178":
		io.WriteString(w, `{"username":"iammrcupp"}`)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, p)
		w.WriteHeader(404)
	}
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func serve(t *testing.T) (*fakeMeta, *httptest.Server) {
	f := &fakeMeta{t: t, readyAt: 1, pageToken: "pt", redirect: PasteRedirect}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

// pasteFrom answers the paste prompt with the redirect a browser would end
// on, built from the state in the URL show was given.
func pasteFrom(shown *string, code string) func() (string, error) {
	return func() (string, error) {
		u, _ := url.Parse(*shown)
		return PasteRedirect + "?code=" + code + "&state=" + u.Query().Get("state") + "#_", nil
	}
}

func TestCodeFrom(t *testing.T) {
	for _, tc := range []struct {
		pasted, want, err string
	}{
		{"https://localhost:7467/callback/meta?code=abc&state=s1#_", "abc", ""},
		{"  ?code=abc&state=s1#_=_ ", "abc", ""},
		{"code=abc&state=s1", "abc", ""},
		{"https://localhost:7467/callback/meta?code=abc&state=other", "", "different sign-in"},
		{"https://localhost:7467/callback/meta?error=access_denied&error_reason=user_denied&state=s1", "", "user_denied"},
		{"https://localhost:7467/callback/meta?state=s1", "", "no code"},
	} {
		got, err := codeFrom(tc.pasted, "s1")
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: err %v, want %q", tc.pasted, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q: %q, %v", tc.pasted, got, err)
		}
	}
}

func newThreads(t *testing.T) (*Threads, *fakeMeta, *secrets.Memory, *clock) {
	f, srv := serve(t)
	store := secrets.NewMemory()
	a := NewThreads(platform.Deps{ID: "threads", Target: config.Target{Kind: "threads", ClientID: "tid", RedirectURI: PasteRedirect}, Secrets: store, HTTP: srv.Client()})
	a.AuthURL, a.GraphURL = srv.URL+"/oauth/authorize", srv.URL
	c := &clock{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	a.Now = c.Now
	return a, f, store, c
}

func TestThreads(t *testing.T) {
	ctx := context.Background()
	a, f, store, c := newThreads(t)

	var shown string
	h, err := a.LoginPasted(ctx, "tsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "tcode"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.Detail, "@iammrcupp") || !strings.Contains(h.Detail, "60 days") {
		t.Errorf("detail %q", h.Detail)
	}
	q, _ := url.Parse(shown)
	if q.Query().Get("scope") != ThreadsScopes || q.Query().Get("redirect_uri") != PasteRedirect || q.Query().Get("client_id") != "tid" {
		t.Errorf("auth URL %s", shown)
	}
	raw, _ := store.Get("threads")
	if strings.Contains(raw, "short") || !strings.Contains(raw, "long1") {
		t.Errorf("stored %s", raw)
	}

	// A wrong state stores nothing.
	store.Delete("threads")
	_, err = a.LoginPasted(ctx, "tsecret", func(platform.DeviceCode) {}, func() (string, error) {
		return PasteRedirect + "?code=tcode&state=nope", nil
	})
	if err == nil {
		t.Fatal("a pasted address from another sign-in was taken")
	}
	if _, err := store.Get("threads"); err == nil {
		t.Fatal("stored something after a refused sign-in")
	}
	a.LoginPasted(ctx, "tsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "tcode"))

	d := a.Render(platform.Draft{Text: "Live now 🔧 https://twitch.tv/iammrcupp"})
	if d.Count != len("Live now 🔧 https://twitch.tv/iammrcupp") || d.Unit != "bytes" || d.Blocked() {
		t.Errorf("render %+v", d)
	}
	r := a.Send(ctx, d)
	if r.State != platform.Sent || r.URL != "https://www.threads.com/@iammrcupp/post/abc" {
		t.Fatalf("send %+v", r)
	}
	if got := f.posts[0]; got.Get("media_type") != "TEXT" || got.Get("link_attachment") != "https://twitch.tv/iammrcupp" {
		t.Errorf("container %v", got)
	}
	if f.refreshed != 0 {
		t.Errorf("refreshed a fresh token")
	}

	// 10 days on: past 24 h, but 50 days left, so no refresh yet.
	c.now = c.now.Add(10 * 24 * time.Hour)
	a.Send(ctx, d)
	if f.refreshed != 0 {
		t.Errorf("refreshed with 50 days left")
	}
	// 30 days on: 30 left, so it refreshes and keeps the new token.
	c.now = c.now.Add(20 * 24 * time.Hour)
	if h := a.Check(ctx); !h.OK || !strings.Contains(h.Detail, "60 days") {
		t.Errorf("check %+v", h)
	}
	if f.refreshed != 1 {
		t.Errorf("refreshed %d times", f.refreshed)
	}
	if r := a.Send(ctx, d); r.State != platform.Sent {
		t.Errorf("send after refresh %+v", r)
	}

	// Past expiry: a clear error, and it never went out.
	c.now = c.now.Add(90 * 24 * time.Hour)
	r = a.Send(ctx, d)
	if r.State != platform.Failed || !strings.Contains(r.Error, "login threads") {
		t.Errorf("expired send %+v", r)
	}

	long := a.Render(platform.Draft{Text: strings.Repeat("🔧", 126)})
	if !long.Blocked() {
		t.Errorf("504 bytes passed: %+v", long)
	}
	links := a.Render(platform.Draft{Text: "a https://a.io b https://b.io c https://c.io d https://d.io e https://e.io f https://f.io"})
	if !links.Blocked() {
		t.Errorf("six links passed")
	}
}

func TestThreadsRevoked(t *testing.T) {
	ctx := context.Background()
	a, f, _, _ := newThreads(t)
	var shown string
	if _, err := a.LoginPasted(ctx, "tsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "tcode")); err != nil {
		t.Fatal(err)
	}
	f.threadsToken = "someone-else"
	r := a.Send(ctx, a.Render(platform.Draft{Text: "hi"}))
	if r.State != platform.Failed || !strings.Contains(r.Error, "login threads") {
		t.Errorf("%+v", r)
	}
	if h := a.Check(ctx); h.OK {
		t.Errorf("check passed with a dead token")
	}
}

const twoPages = `{"data":[
 {"id":"111","name":"YOLO Electronics Repair","access_token":"pt","instagram_business_account":{"id":"178","username":"iammrcupp"}},
 {"id":"222","name":"Emotional Support Pizza","access_token":"pt2"}]}`

func pageDeps(t *testing.T, srv *httptest.Server, kind, page string) platform.Deps {
	return platform.Deps{ID: kind, Target: config.Target{Kind: kind, ClientID: "fbid", ConfigID: "cfg", Page: page, RedirectURI: PasteRedirect},
		Secrets: secrets.NewMemory(), HTTP: srv.Client()}
}

func TestFacebook(t *testing.T) {
	ctx := context.Background()
	f, srv := serve(t)
	f.pages = twoPages

	a := NewFacebook(pageDeps(t, srv, "facebook", ""))
	a.DialogURL, a.GraphURL = srv.URL, srv.URL
	var shown string
	_, err := a.LoginPasted(ctx, "fbsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "fbcode"))
	if err == nil || !strings.Contains(err.Error(), "set page") {
		t.Fatalf("two Pages and none named: %v", err)
	}

	a = NewFacebook(pageDeps(t, srv, "facebook", "yolo electronics repair"))
	a.DialogURL, a.GraphURL = srv.URL, srv.URL
	h, err := a.LoginPasted(ctx, "fbsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "fbcode"))
	if err != nil || !strings.Contains(h.Detail, "YOLO Electronics Repair") {
		t.Fatalf("%+v %v", h, err)
	}
	u, _ := url.Parse(shown)
	if u.Path != "/v27.0/dialog/oauth" || u.Query().Get("config_id") != "cfg" {
		t.Errorf("dialog %s", shown)
	}
	raw, _ := a.deps.Secrets.Get("facebook")
	if strings.Contains(raw, "fblong") || !strings.Contains(raw, `"token":"pt"`) {
		t.Errorf("stored %s", raw)
	}

	r := a.Send(ctx, a.Render(platform.Draft{Text: "Live now https://twitch.tv/iammrcupp"}))
	if r.State != platform.Sent || r.URL != "https://www.facebook.com/111_999" {
		t.Fatalf("send %+v", r)
	}
	if f.feed[0].Get("link") != "https://twitch.tv/iammrcupp" {
		t.Errorf("feed %v", f.feed[0])
	}
	if h := a.Check(ctx); !h.OK {
		t.Errorf("check %+v", h)
	}

	f.pageToken = "changed"
	r = a.Send(ctx, a.Render(platform.Draft{Text: "hi"}))
	if r.State != platform.Failed || !strings.Contains(r.Error, "login facebook") {
		t.Errorf("revoked %+v", r)
	}
}

func TestInstagram(t *testing.T) {
	ctx := context.Background()
	f, srv := serve(t)
	f.pages = twoPages
	f.readyAt = 3

	a := NewInstagram(pageDeps(t, srv, "instagram", "Emotional Support Pizza"))
	a.DialogURL, a.GraphURL, a.PollEvery = srv.URL, srv.URL, time.Millisecond
	var shown string
	if _, err := a.LoginPasted(ctx, "fbsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "fbcode")); err == nil ||
		!strings.Contains(err.Error(), "no Instagram") {
		t.Fatalf("a Page with no Instagram: %v", err)
	}

	a = NewInstagram(pageDeps(t, srv, "instagram", "111"))
	a.DialogURL, a.GraphURL, a.PollEvery = srv.URL, srv.URL, time.Millisecond
	h, err := a.LoginPasted(ctx, "fbsecret", func(dc platform.DeviceCode) { shown = dc.URL }, pasteFrom(&shown, "fbcode"))
	if err != nil || !strings.Contains(h.Detail, "@iammrcupp") {
		t.Fatalf("%+v %v", h, err)
	}

	if d := a.Render(platform.Draft{Text: "Live now"}); !d.Blocked() {
		t.Errorf("no picture passed")
	}
	d := a.Render(platform.Draft{Text: "Live now https://twitch.tv/x", Image: "https://i.ytimg.com/vi/abc/maxresdefault_live.jpg"})
	if d.Blocked() || len(d.Problems) != 1 || d.Problems[0].Code != "dead-links" {
		t.Errorf("render %+v", d.Problems)
	}
	if d := a.Render(platform.Draft{Text: "x", Image: "https://example.com/a.png"}); d.Blocked() || d.Problems[0].Code != "not-jpeg" {
		t.Errorf("png %+v", d.Problems)
	}

	r := a.Send(ctx, d)
	if r.State != platform.Sent || r.URL != "https://www.instagram.com/p/xyz/" || f.polls != 3 {
		t.Fatalf("send %+v after %d polls", r, f.polls)
	}
	if f.media[0].Get("image_url") != d.Image || f.media[0].Get("caption") != d.Text {
		t.Errorf("media %v", f.media[0])
	}
	if h := a.Check(ctx); !h.OK || !strings.Contains(h.Detail, "YOLO") {
		t.Errorf("check %+v", h)
	}

	// A picture Instagram can't use fails before anything is published.
	f.failWith = "ERROR"
	r = a.Send(ctx, d)
	if r.State != platform.Failed || !strings.Contains(r.Error, "image too small") || f.igPublish != 1 {
		t.Errorf("bad picture %+v, %d published", r, f.igPublish)
	}

	// Never finishing in time is a safe failure too.
	f.failWith, f.readyAt, f.polls = "", 1<<30, 0
	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	r = a.Send(tctx, d)
	if r.State != platform.Failed || f.igPublish != 1 {
		t.Errorf("slow picture %+v", r)
	}
}

// TestCatch is the default sign-in: the bounce page sends the browser to the
// port in the state, and announcer catches the code without a paste.
func TestCatch(t *testing.T) {
	ctx := context.Background()
	f, srv := serve(t)
	f.redirect = BounceRedirect
	a := NewThreads(platform.Deps{ID: "threads", Target: config.Target{Kind: "threads", ClientID: "tid"},
		Secrets: secrets.NewMemory(), HTTP: srv.Client()})
	a.AuthURL, a.GraphURL = srv.URL+"/oauth/authorize", srv.URL

	browser := func(dc platform.DeviceCode) {
		if dc.Paste {
			t.Errorf("asked for a paste with the bounce page as the redirect")
		}
		u, _ := url.Parse(dc.URL)
		q := u.Query()
		if q.Get("redirect_uri") != BounceRedirect {
			t.Errorf("redirect %q", q.Get("redirect_uri"))
		}
		state := q.Get("state")
		port, _, ok := strings.Cut(state, ".")
		if !ok {
			t.Errorf("state %q has no port", state)
		}
		go func() {
			// What the bounce page does, after a stray from another sign-in.
			base := "http://127.0.0.1:" + port + "/callback/meta?"
			if resp, err := http.Get(base + "code=x&state=" + port + ".other"); err == nil {
				if resp.StatusCode != 400 {
					t.Errorf("a stray sign-in got %d", resp.StatusCode)
				}
				resp.Body.Close()
			}
			resp, err := http.Get(base + "code=tcode&state=" + url.QueryEscape(state))
			if err != nil {
				t.Error(err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(body), "Signed in") {
				t.Errorf("callback page %s", body)
			}
		}()
	}
	h, err := a.LoginPasted(ctx, "tsecret", browser, func() (string, error) {
		t.Error("asked for a paste")
		return "", io.EOF
	})
	if err != nil || !strings.Contains(h.Detail, "@iammrcupp") {
		t.Fatalf("%+v %v", h, err)
	}

	// Meta says no: the error comes back through the page too.
	a.deps.Secrets.Delete("threads")
	_, err = a.LoginPasted(ctx, "tsecret", func(dc platform.DeviceCode) {
		u, _ := url.Parse(dc.URL)
		state := u.Query().Get("state")
		port, _, _ := strings.Cut(state, ".")
		go http.Get("http://127.0.0.1:" + port + "/callback/meta?error=access_denied&error_reason=user_denied&state=" + url.QueryEscape(state))
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "user_denied") {
		t.Errorf("denied: %v", err)
	}
}
