// Package bluesky posts to Bluesky (or any AT Protocol PDS) with an app
// password.
//
// Bluesky doesn't link anything by itself: links and hashtags are facets
// with UTF-8 byte offsets, and a link card is an embed the client builds
// from the page's Open Graph tags. This package does both.
//
// Every post has a record key worked out from the send and the target, so a
// retry writes to the same key. Before a retry it asks whether that record
// is already there, which is what makes an "unknown" Bluesky send safe to
// retry.
package bluesky

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
	"github.com/castwright/announcer/internal/textcount"
)

// Limits from the app.bsky.feed.post lexicon.
const (
	MaxGraphemes = 300
	MaxBytes     = 3000
	MaxThumb     = 1_000_000
	DefaultPDS   = "https://bsky.social"
	collection   = "app.bsky.feed.post"
)

// UserAgent is sent when fetching a link's page for its card.
var UserAgent = "announcer (+https://github.com/castwright/announcer)"

// Kind registers Bluesky.
var Kind = platform.Kind{
	Name:   "bluesky",
	Prompt: "App password (Settings → Privacy and security → App passwords), not your account password",
	New:    func(d platform.Deps) platform.Adapter { return New(d) },
}

// Adapter posts as one account.
type Adapter struct {
	deps platform.Deps
	mu   sync.Mutex // one session refresh at a time
	// CardService is where link cards come from first (see the package
	// var). Tests point it at a fake.
	CardService string
}

// New returns the adapter for one target.
func New(d platform.Deps) *Adapter {
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	return &Adapter{deps: d, CardService: CardService}
}

func (a *Adapter) pds() string {
	if p := a.deps.Target.PDS; p != "" {
		return strings.TrimRight(p, "/")
	}
	return DefaultPDS
}

// stored is the keyring entry.
type stored struct {
	Password string `json:"app_password"`
	DID      string `json:"did,omitempty"`
	Handle   string `json:"handle,omitempty"`
	Access   string `json:"access,omitempty"`
	Refresh  string `json:"refresh,omitempty"`
}

var appPassword = regexp.MustCompile(`^[a-z0-9]{4}-[a-z0-9]{4}-[a-z0-9]{4}-[a-z0-9]{4}$`)

func (a *Adapter) load() (stored, error) {
	raw, err := a.deps.Secrets.Get(a.deps.ID)
	if errors.Is(err, secrets.ErrNotFound) {
		return stored{}, platform.ErrNotLoggedIn
	}
	if err != nil {
		return stored{}, err
	}
	var s stored
	if json.Unmarshal([]byte(raw), &s) != nil || s.Password == "" {
		return stored{}, fmt.Errorf("the keyring entry for %s is damaged: run `announcer login %s` again", a.deps.ID, a.deps.ID)
	}
	return s, nil
}

func (a *Adapter) save(s stored) error {
	b, _ := json.Marshal(s)
	return a.deps.Secrets.Set(a.deps.ID, string(b))
}

// xrpcError is a PDS's error body.
type xrpcError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func xrpcMessage(body []byte) string {
	var e xrpcError
	if json.Unmarshal(body, &e) != nil || e.Error == "" {
		return ""
	}
	if e.Message == "" {
		return e.Error
	}
	return e.Error + ": " + e.Message
}

// call does one XRPC request. in is JSON-encoded unless it's an io.Reader,
// which goes as-is with contentType.
func (a *Adapter) call(ctx context.Context, method, nsid, token string, q url.Values, in any, contentType string, out any) error {
	u := a.pds() + "/xrpc/" + nsid
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var body io.Reader
	switch v := in.(type) {
	case nil:
	case io.Reader:
		body = v
	default:
		b, _ := json.Marshal(v)
		body = bytes.NewReader(b)
		contentType = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return platform.NeverSent{Err: err}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return platform.ReadError(resp, xrpcMessage)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type session struct {
	DID     string `json:"did"`
	Handle  string `json:"handle"`
	Access  string `json:"accessJwt"`
	Refresh string `json:"refreshJwt"`
}

func (a *Adapter) createSession(ctx context.Context, password string) (session, error) {
	var s session
	err := a.call(ctx, http.MethodPost, "com.atproto.server.createSession", "", nil,
		map[string]string{"identifier": a.deps.Target.Handle, "password": password}, "", &s)
	return s, err
}

// expired reports whether an error means the access token needs refreshing.
func expired(err error) bool {
	var he *platform.HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusUnauthorized ||
		(he.Status == http.StatusBadRequest && strings.HasPrefix(he.Message, "ExpiredToken")))
}

// authed runs fn with a working access token: the stored one, then a
// refreshed one, then a new session from the app password. createSession is
// limited to 30 per 5 minutes, so it's the last resort.
func (a *Adapter) authed(ctx context.Context, fn func(s stored) error) error {
	a.mu.Lock()
	s, err := a.load()
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if s.Access != "" {
		err = fn(s)
		if !expired(err) {
			return err
		}
	}
	a.mu.Lock()
	s, err = a.renew(ctx, s)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return fn(s)
}

func (a *Adapter) renew(ctx context.Context, s stored) (stored, error) {
	var ns session
	err := errors.New("no session")
	if s.Refresh != "" {
		err = a.call(ctx, http.MethodPost, "com.atproto.server.refreshSession", s.Refresh, nil, nil, "", &ns)
	}
	if err != nil {
		ns, err = a.createSession(ctx, s.Password)
		if err != nil {
			return s, fmt.Errorf("signing in again: %w", err)
		}
	}
	s.DID, s.Handle, s.Access, s.Refresh = ns.DID, ns.Handle, ns.Access, ns.Refresh
	if err := a.save(s); err != nil {
		return s, err
	}
	return s, nil
}

// Render measures the post against 300 graphemes and 3000 bytes.
func (a *Adapter) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Graphemes(d.Text), MaxGraphemes, "graphemes"
	if strings.TrimSpace(d.Text) == "" {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "empty", Message: "the post is empty"})
	}
	if d.Count > MaxGraphemes {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; Bluesky takes %d", d.Count, MaxGraphemes)})
	}
	if n := textcount.Bytes(d.Text); n > MaxBytes {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d bytes; Bluesky takes %d", n, MaxBytes)})
	}
	if strings.Contains(d.Text, "@") && mention.MatchString(d.Text) {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "no-mentions",
			Message: "@handles go out as plain text for now, not as mentions"})
	}
	return d
}

var mention = regexp.MustCompile(`(?:^|\s)@[a-zA-Z0-9.-]+\.[a-z]+`)

// Facet is a link or tag over a byte range of the text.
type Facet struct {
	Index    ByteSlice `json:"index"`
	Features []any     `json:"features"`
}

// ByteSlice is a facet's range, in UTF-8 bytes.
type ByteSlice struct {
	Start int `json:"byteStart"`
	End   int `json:"byteEnd"`
}

type linkFeature struct {
	Type string `json:"$type"`
	URI  string `json:"uri"`
}

type tagFeature struct {
	Type string `json:"$type"`
	Tag  string `json:"tag"`
}

// Facets finds the links and hashtags in text.
func Facets(text string) []Facet {
	var out []Facet
	for _, u := range textcount.URLs(text) {
		out = append(out, Facet{
			Index:    ByteSlice{u.Start, u.End},
			Features: []any{linkFeature{"app.bsky.richtext.facet#link", text[u.Start:u.End]}},
		})
	}
	for _, h := range textcount.Hashtags(text) {
		tag := text[h.Start+1 : h.End]
		if textcount.Graphemes(tag) > 64 {
			continue
		}
		out = append(out, Facet{
			Index:    ByteSlice{h.Start, h.End},
			Features: []any{tagFeature{"app.bsky.richtext.facet#tag", tag}},
		})
	}
	return out
}

// RecordKey is the post's record key: a TID built from the send's time,
// with a clock id hashed from the send and the target. The same draft
// always gets the same key.
func RecordKey(d platform.Draft) string {
	h := fnv.New64a()
	h.Write([]byte(d.SendID + "\x00" + d.Target))
	v := uint64(d.At.UnixMicro())<<10 | h.Sum64()&0x3ff
	const alphabet = "234567abcdefghijklmnopqrstuvwxyz"
	var b [13]byte
	for i := 12; i >= 0; i-- {
		b[i] = alphabet[v&31]
		v >>= 5
	}
	return string(b[:])
}

type createRecordOut struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}

// Send posts the draft, with a link card for its first link when the page
// has one.
func (a *Adapter) Send(ctx context.Context, d platform.Draft) platform.Result {
	rkey := RecordKey(d)
	var res platform.Result
	err := a.authed(ctx, func(s stored) error {
		if d.Attempt > 1 {
			// A retry: if the record is there, the last try landed.
			var got struct {
				URI string `json:"uri"`
			}
			q := url.Values{"repo": {s.DID}, "collection": {collection}, "rkey": {rkey}}
			err := a.call(ctx, http.MethodGet, "com.atproto.repo.getRecord", s.Access, q, nil, "", &got)
			if err == nil {
				res = platform.Result{State: platform.Sent, ID: got.URI, URL: postURL(s, rkey), Note: "already posted by an earlier try"}
				return nil
			}
			if expired(err) {
				return err
			}
		}
		record := map[string]any{
			"$type":     collection,
			"text":      d.Text,
			"createdAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		}
		if langs := a.deps.Target.Langs; len(langs) > 0 {
			record["langs"] = langs
		}
		if f := Facets(d.Text); len(f) > 0 {
			record["facets"] = f
		}
		var note string
		if links := textcount.URLs(d.Text); len(links) > 0 {
			link := d.Text[links[0].Start:links[0].End]
			embed, err := a.card(ctx, s, link)
			if expired(err) {
				return err
			}
			if err != nil {
				note = "no link card: " + platform.Redact(err.Error())
			} else {
				record["embed"] = embed
			}
		}
		var out createRecordOut
		err := a.call(ctx, http.MethodPost, "com.atproto.repo.createRecord", s.Access, nil,
			map[string]any{"repo": s.DID, "collection": collection, "rkey": rkey, "record": record}, "", &out)
		if err != nil {
			return err
		}
		res = platform.Result{State: platform.Sent, ID: out.URI, URL: postURL(s, rkey), Note: note}
		return nil
	})
	if err != nil {
		return platform.Outcome(err)
	}
	return res
}

func postURL(s stored, rkey string) string {
	who := s.Handle
	if who == "" {
		who = s.DID
	}
	return "https://bsky.app/profile/" + who + "/post/" + rkey
}

// Check signs in (reusing the session) and says as whom.
func (a *Adapter) Check(ctx context.Context) platform.Health {
	var who string
	err := a.authed(ctx, func(s stored) error {
		var out struct {
			Handle string `json:"handle"`
		}
		if err := a.call(ctx, http.MethodGet, "com.atproto.server.getSession", s.Access, nil, nil, "", &out); err != nil {
			return err
		}
		who = out.Handle
		return nil
	})
	if err != nil {
		return platform.Health{Detail: platform.Redact(err.Error())}
	}
	return platform.Health{OK: true, Detail: "signed in as @" + who}
}

// Login checks an app password by signing in, and stores it with the
// session.
func (a *Adapter) Login(ctx context.Context, secret string) (platform.Health, error) {
	pw := strings.TrimSpace(secret)
	if !appPassword.MatchString(pw) {
		return platform.Health{}, errors.New("that isn't an app password (xxxx-xxxx-xxxx-xxxx). Make one in Bluesky's settings; never use your account password here")
	}
	if a.deps.Target.Handle == "" {
		return platform.Health{}, errors.New("this target has no handle in config.toml")
	}
	ns, err := a.createSession(ctx, pw)
	if err != nil {
		return platform.Health{}, errors.New(platform.Redact(err.Error()))
	}
	if err := a.save(stored{Password: pw, DID: ns.DID, Handle: ns.Handle, Access: ns.Access, Refresh: ns.Refresh}); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: "signed in as @" + ns.Handle}, nil
}
