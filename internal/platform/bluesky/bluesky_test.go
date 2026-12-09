package bluesky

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

const pw = "abcd-efgh-ijkl-mnop"

// fakePDS is enough of a PDS (and a web page with a card) for the adapter.
type fakePDS struct {
	mu        sync.Mutex
	sessions  int
	refreshes int
	expireNow bool // the next authed call answers ExpiredToken
	records   map[string]map[string]any
	blobs     int
	dropNext  bool // take the next createRecord, then drop the connection
	extracts  int
	srv       *httptest.Server
}

func newFake(t *testing.T) *fakePDS {
	f := &fakePDS{records: map[string]map[string]any{}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func xerr(w http.ResponseWriter, status int, name string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": name, "message": name + " msg"})
}

func (f *fakePDS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/extract":
		f.extracts++
		u := r.URL.Query().Get("url")
		if !strings.HasSuffix(u, "/page") {
			io.WriteString(w, `{"error":"failed to fetch"}`)
			return
		}
		io.WriteString(w, `{"error":"","title":"IamMrCupp - Twitch","description":"from the card service","image":"`+f.srv.URL+`/thumb.jpg"}`)
		return
	case "/direct":
		io.WriteString(w, `<html><head><title>fallback</title>
<meta property="og:title" content="iammrcupp - Twitch">
<meta property="og:description" content="Board repair, live">
<meta property="og:image" content="/thumb.jpg"></head><body>x</body></html>`)
		return
	case "/thumb.jpg":
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte{0xff, 0xd8, 0xff, 0xd9})
		return
	case "/xrpc/com.atproto.server.createSession":
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		if in["identifier"] != "iammrcupp.bsky.social" || in["password"] != pw {
			xerr(w, 401, "AuthenticationRequired")
			return
		}
		f.sessions++
		json.NewEncoder(w).Encode(map[string]string{"did": "did:plc:abc", "handle": "iammrcupp.bsky.social", "accessJwt": "acc", "refreshJwt": "ref"})
		return
	case "/xrpc/com.atproto.server.refreshSession":
		if r.Header.Get("Authorization") != "Bearer ref" {
			xerr(w, 400, "ExpiredToken")
			return
		}
		f.refreshes++
		json.NewEncoder(w).Encode(map[string]string{"did": "did:plc:abc", "handle": "iammrcupp.bsky.social", "accessJwt": "acc", "refreshJwt": "ref"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer acc" || f.expireNow {
		f.expireNow = false
		xerr(w, 400, "ExpiredToken")
		return
	}
	switch r.URL.Path {
	case "/xrpc/com.atproto.server.getSession":
		io.WriteString(w, `{"handle":"iammrcupp.bsky.social","did":"did:plc:abc"}`)
	case "/xrpc/com.atproto.repo.uploadBlob":
		f.blobs++
		io.WriteString(w, `{"blob":{"$type":"blob","ref":{"$link":"bafk"},"mimeType":"image/jpeg","size":4}}`)
	case "/xrpc/com.atproto.repo.getRecord":
		rkey := r.URL.Query().Get("rkey")
		if _, ok := f.records[rkey]; !ok {
			xerr(w, 400, "RecordNotFound")
			return
		}
		io.WriteString(w, `{"uri":"at://did:plc:abc/app.bsky.feed.post/`+rkey+`"}`)
	case "/xrpc/com.atproto.repo.createRecord":
		var in struct {
			Repo, Collection, Rkey string
			Record                 map[string]any
		}
		json.NewDecoder(r.Body).Decode(&in)
		if _, dup := f.records[in.Rkey]; dup {
			xerr(w, 400, "InvalidRequest")
			return
		}
		f.records[in.Rkey] = in.Record
		if f.dropNext {
			f.dropNext = false
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"uri": "at://" + in.Repo + "/" + in.Collection + "/" + in.Rkey, "cid": "bafy"})
	default:
		http.NotFound(w, r)
	}
}

func adapter(f *fakePDS) (*Adapter, *secrets.Memory) {
	s := secrets.NewMemory()
	a := New(platform.Deps{
		ID:      "bluesky",
		Target:  config.Target{Kind: "bluesky", Handle: "iammrcupp.bsky.social", PDS: f.srv.URL, Langs: []string{"en"}},
		Secrets: s,
		HTTP:    f.srv.Client(),
	})
	a.CardService = f.srv.URL + "/extract"
	return a, s
}

func draft(text string) platform.Draft {
	return platform.Draft{SendID: "20261208T183012Z-abcd", At: time.Date(2026, 12, 8, 18, 30, 12, 0, time.UTC), Target: "bluesky", Text: text, Attempt: 1}
}

func TestLoginRefusesAccountPasswords(t *testing.T) {
	f := newFake(t)
	a, s := adapter(f)
	if _, err := a.Login(context.Background(), "hunter2"); err == nil || !strings.Contains(err.Error(), "app password") {
		t.Fatalf("a non-app password should be refused before any request: %v", err)
	}
	if f.sessions != 0 {
		t.Error("it signed in with a non-app password")
	}
	if _, err := a.Login(context.Background(), "zzzz-zzzz-zzzz-zzzz"); err == nil {
		t.Fatal("a wrong app password should fail")
	}
	h, err := a.Login(context.Background(), " "+pw+"\n")
	if err != nil || h.Detail != "signed in as @iammrcupp.bsky.social" {
		t.Fatalf("login = %+v %v", h, err)
	}
	raw, _ := s.Get("bluesky")
	if !strings.Contains(raw, `"access":"acc"`) || !strings.Contains(raw, pw) {
		t.Errorf("stored = %s", raw)
	}
}

func TestSendWithFacetsAndCard(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	ctx := context.Background()
	a.Login(ctx, pw)
	link := f.srv.URL + "/page"
	d := a.Render(draft("Live: fixing a G11 🔧 " + link + " #repair"))
	if d.Blocked() || d.Unit != "graphemes" {
		t.Fatalf("render = %+v", d)
	}
	r := a.Send(ctx, d)
	if r.State != platform.Sent || r.Note != "" {
		t.Fatalf("send = %+v", r)
	}
	rkey := RecordKey(d)
	if r.URL != "https://bsky.app/profile/iammrcupp.bsky.social/post/"+rkey {
		t.Errorf("url = %s", r.URL)
	}
	rec := f.records[rkey]
	facets := rec["facets"].([]any)
	if len(facets) != 2 {
		t.Fatalf("facets = %v", facets)
	}
	first := facets[0].(map[string]any)
	idx := first["index"].(map[string]any)
	start, end := int(idx["byteStart"].(float64)), int(idx["byteEnd"].(float64))
	if d.Text[start:end] != link {
		t.Errorf("link facet covers %q", d.Text[start:end])
	}
	ext := rec["embed"].(map[string]any)["external"].(map[string]any)
	if ext["title"] != "IamMrCupp - Twitch" || ext["description"] != "from the card service" || ext["thumb"] == nil {
		t.Errorf("card = %v", ext)
	}
	if rec["langs"].([]any)[0] != "en" || f.blobs != 1 {
		t.Errorf("langs %v, blobs %d", rec["langs"], f.blobs)
	}
	if f.sessions != 1 {
		t.Errorf("sending signed in again (%d sessions): the session should be reused", f.sessions)
	}
}

func TestExpiredTokenRefreshes(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	ctx := context.Background()
	a.Login(ctx, pw)
	f.expireNow = true
	if r := a.Send(ctx, a.Render(draft("no link here"))); r.State != platform.Sent {
		t.Fatalf("send = %+v", r)
	}
	if f.refreshes != 1 || f.sessions != 1 {
		t.Errorf("refreshes %d sessions %d", f.refreshes, f.sessions)
	}
}

func TestUnknownThenRetryDoesNotDoublePost(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	ctx := context.Background()
	a.Login(ctx, pw)
	d := a.Render(draft("going live"))
	f.dropNext = true
	if r := a.Send(ctx, d); r.State != platform.Unknown {
		t.Fatalf("a dropped answer = %+v, want unknown", r)
	}
	d.Attempt = 2
	r := a.Send(ctx, d)
	if r.State != platform.Sent || !strings.Contains(r.Note, "already posted") {
		t.Fatalf("retry = %+v", r)
	}
	if len(f.records) != 1 {
		t.Errorf("%d records: the retry double-posted", len(f.records))
	}
}

func TestCardFallsBackToThePage(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	ctx := context.Background()
	a.Login(ctx, pw)
	d := a.Render(draft("live " + f.srv.URL + "/direct"))
	if r := a.Send(ctx, d); r.State != platform.Sent || r.Note != "" {
		t.Fatalf("send = %+v", r)
	}
	ext := f.records[RecordKey(d)]["embed"].(map[string]any)["external"].(map[string]any)
	if ext["title"] != "iammrcupp - Twitch" || ext["description"] != "Board repair, live" || ext["thumb"] == nil {
		t.Errorf("fallback card = %v", ext)
	}
	if f.extracts != 1 {
		t.Errorf("card service asked %d times", f.extracts)
	}
}

func TestBadCardStillPosts(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	ctx := context.Background()
	a.Login(ctx, pw)
	r := a.Send(ctx, a.Render(draft("live "+f.srv.URL+"/missing")))
	if r.State != platform.Sent || !strings.HasPrefix(r.Note, "no link card") {
		t.Errorf("send = %+v", r)
	}
}

func TestCheck(t *testing.T) {
	f := newFake(t)
	a, _ := adapter(f)
	if h := a.Check(context.Background()); h.OK {
		t.Error("Check before login should fail")
	}
	a.Login(context.Background(), pw)
	if h := a.Check(context.Background()); !h.OK || !strings.Contains(h.Detail, "iammrcupp") {
		t.Errorf("Check = %+v", h)
	}
}

func TestRender(t *testing.T) {
	a := New(platform.Deps{})
	if d := a.Render(draft(strings.Repeat("🔧", 300))); d.Blocked() || d.Count != 300 {
		t.Errorf("300 wrenches are 300 graphemes and fit: %+v", d.Problems)
	}
	if d := a.Render(draft(strings.Repeat("a", 301))); !d.Blocked() {
		t.Error("301 should block")
	}
	if d := a.Render(draft(strings.Repeat("👩‍🔧", 280))); !d.Blocked() {
		t.Error("3080 bytes should block even under 300 graphemes")
	}
	if d := a.Render(draft("thanks @someone.bsky.social")); len(d.Problems) != 1 || d.Problems[0].Level != "warn" {
		t.Errorf("mention warning: %+v", d.Problems)
	}
}

func TestRecordKey(t *testing.T) {
	d := draft("x")
	k := RecordKey(d)
	if len(k) != 13 || k != RecordKey(d) {
		t.Fatalf("key %q isn't a stable 13-char TID", k)
	}
	if k[0] < '2' || k[0] > 'j' {
		t.Errorf("first char %q: top bit must be 0", k[0])
	}
	other := d
	other.Target = "bluesky-2"
	if RecordKey(other) == k {
		t.Error("two targets got the same key")
	}
}

func TestParseOG(t *testing.T) {
	og := ParseOG(strings.NewReader(`<html><head><title> Plain </title><meta name="description" content="desc"></head><meta property="og:title" content="after head">`))
	if og.Title != "Plain" || og.Description != "desc" {
		t.Errorf("og = %+v", og)
	}
}
