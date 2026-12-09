package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/history"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/send"
)

//go:embed web/index.html
var indexHTML []byte

// The web UI listens on loopback only. A random token in the link it prints
// becomes a SameSite=Strict cookie; every API call also needs a custom header
// (so a page on another site can't send one without a CORS preflight, which
// this server never answers) and a loopback Host (against DNS rebinding).
const (
	cookieName  = "announcer"
	tokenHeader = "X-Announcer"
)

type webServer struct {
	env    *Env
	token  string
	sendMu sync.Mutex // one send or retry at a time: a double click mustn't post twice

	// Plugin mode (castwright_on.go) sets these.
	headerToken bool                     // the token may come as X-Announcer-Token instead of the cookie
	extraVars   func() map[string]string // the engine's variables; a request's own win
	more        func(*http.ServeMux)     // more routes
}

// dockTokenHeader carries the token for pages that can't hold the cookie
// (the dock, in a frame of another origin).
const dockTokenHeader = "X-Announcer-Token"

func newWebServer(env *Env) *webServer {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return &webServer{env: env, token: hex.EncodeToString(b[:])}
}

// loopbackAddr refuses an address that isn't this computer's.
func loopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("--addr %s isn't loopback: announcer only listens on this computer", addr)
	}
	return nil
}

// serveUntil serves h on ln until ctx ends.
func serveUntil(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func cmdServe(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	addr := fs.String("addr", "127.0.0.1:7466", "where to listen (loopback only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := loopbackAddr(*addr); err != nil {
		return err
	}
	if _, err := load(env); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	ws := newWebServer(env)
	fmt.Fprintf(env.Stdout, "announcer is at http://%s/?t=%s\n(only this computer can reach it; Ctrl-C stops it)\n", ln.Addr(), ws.token)
	return serveUntil(ctx, ln, ws.routes())
}

func (ws *webServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", ws.index)
	mux.HandleFunc("GET /api/state", ws.api(ws.state))
	mux.HandleFunc("GET /api/health", ws.api(ws.health))
	mux.HandleFunc("GET /api/history", ws.api(ws.history))
	mux.HandleFunc("POST /api/preview", ws.api(ws.preview))
	mux.HandleFunc("POST /api/send", ws.api(ws.send))
	mux.HandleFunc("POST /api/retry", ws.api(ws.retry))
	if ws.more != nil {
		ws.more(mux)
	}
	return ws.guard(mux)
}

func loopbackHost(h string) bool {
	host, _, err := net.SplitHostPort(h)
	if err != nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (ws *webServer) authed(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(ws.token)) == 1
}

// apiAuthed is an API call's check: the cookie plus the custom header, or in
// plugin mode the token in its own header. Either header makes a cross-site
// request need a CORS preflight, which this server never answers.
func (ws *webServer) apiAuthed(r *http.Request) bool {
	if ws.headerToken {
		if t := r.Header.Get(dockTokenHeader); t != "" {
			return subtle.ConstantTimeCompare([]byte(t), []byte(ws.token)) == 1
		}
	}
	return ws.authed(r) && r.Header.Get(tokenHeader) == "1"
}

func (ws *webServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "wrong host", http.StatusMisdirectedRequest)
			return
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (ws *webServer) index(w http.ResponseWriter, r *http.Request) {
	if t := r.URL.Query().Get("t"); t != "" {
		if subtle.ConstantTimeCompare([]byte(t), []byte(ws.token)) != 1 {
			http.Error(w, "That link is from an older run of announcer serve. Use the one it printed this time.", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: ws.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !ws.authed(r) {
		http.Error(w, "Open the link `announcer serve` printed.", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(indexHTML)
}

type apiFunc func(r *http.Request, l *loaded) (any, int, error)

// api checks the cookie and header, loads the config fresh (so edits to
// config.toml show without a restart), and writes JSON.
func (ws *webServer) api(fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ws.apiAuthed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		w.Header().Set("Content-Type", "application/json")
		l, err := load(ws.env)
		var out any
		code := http.StatusOK
		if err == nil {
			out, code, err = fn(r, l)
		} else {
			code = http.StatusInternalServerError
		}
		if err != nil {
			if code == 0 || code == http.StatusOK {
				code = http.StatusBadRequest
			}
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": platform.Redact(err.Error())})
			return
		}
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(out)
	}
}

type stateTemplate struct {
	Name      string            `json:"name"`
	Body      string            `json:"body"`
	Targets   []string          `json:"targets"`
	Overrides map[string]string `json:"overrides,omitempty"`
}

type stateTarget struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Disabled bool   `json:"disabled"`
}

func (ws *webServer) state(_ *http.Request, l *loaded) (any, int, error) {
	out := struct {
		Version   string            `json:"version"`
		Default   string            `json:"default"`
		Vars      map[string]string `json:"vars"`
		Templates []stateTemplate   `json:"templates"`
		Targets   []stateTarget     `json:"targets"`
	}{Version: version, Default: l.cfg.Default, Vars: l.cfg.Vars}
	for _, name := range l.cfg.TemplateNames() {
		_, tp, _ := l.cfg.Template(name)
		ids, _ := l.cfg.Recipients(tp, nil)
		st := stateTemplate{Name: name, Body: tp.Body, Targets: ids}
		for id, o := range tp.Override {
			if o.Body != "" {
				if st.Overrides == nil {
					st.Overrides = map[string]string{}
				}
				st.Overrides[id] = o.Body
			}
		}
		out.Templates = append(out.Templates, st)
	}
	for _, id := range l.cfg.TargetIDs() {
		t := l.cfg.Targets[id]
		out.Targets = append(out.Targets, stateTarget{ID: id, Kind: t.Kind, Disabled: t.Disabled})
	}
	return out, 0, nil
}

func (ws *webServer) health(r *http.Request, l *loaded) (any, int, error) {
	out := map[string]platform.Health{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for id, a := range l.adapters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			h := a.Check(ctx)
			mu.Lock()
			out[id] = h
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out, 0, nil
}

type historyItem struct {
	ID       string                     `json:"id"`
	At       time.Time                  `json:"at"`
	Template string                     `json:"template"`
	Drafts   []platform.Draft           `json:"drafts"`
	Latest   map[string]platform.Result `json:"latest"`
	Attempts map[string]int             `json:"attempts"`
}

func item(s *history.Send) historyItem {
	it := historyItem{ID: s.Plan.ID, At: s.Plan.At, Template: s.Plan.Template, Drafts: s.Plan.Drafts, Latest: s.Latest(), Attempts: map[string]int{}}
	for t, as := range s.Attempts {
		it.Attempts[t] = len(as)
	}
	return it
}

func (ws *webServer) history(_ *http.Request, l *loaded) (any, int, error) {
	all, err := history.Open(l.dir).All()
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	out := []historyItem{}
	for i, s := range all {
		if i == 20 {
			break
		}
		out = append(out, item(s))
	}
	return out, 0, nil
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad request: %w", err)
	}
	return nil
}

func (ws *webServer) preview(r *http.Request, l *loaded) (any, int, error) {
	var req send.Request
	if err := decode(r, &req); err != nil {
		return nil, 0, err
	}
	p, err := send.Build(l.cfg, l.adapters, ws.withEngineVars(req), ws.env.Now())
	return p, 0, err
}

// withEngineVars adds the engine's variables under the request's own.
func (ws *webServer) withEngineVars(req send.Request) send.Request {
	if ws.extraVars == nil {
		return req
	}
	vars := ws.extraVars()
	for k, v := range req.Vars {
		vars[k] = v
	}
	req.Vars = vars
	return req
}

// sendRequest is a Request plus the texts the person saw: the send goes out
// only if they're still what would be sent.
type sendRequest struct {
	send.Request
	Expect map[string]string `json:"expect"`
}

func (ws *webServer) send(r *http.Request, l *loaded) (any, int, error) {
	var req sendRequest
	if err := decode(r, &req); err != nil {
		return nil, 0, err
	}
	p, err := send.Build(l.cfg, l.adapters, ws.withEngineVars(req.Request), ws.env.Now())
	if err != nil {
		return nil, 0, err
	}
	var changed []string
	for _, d := range p.Drafts {
		if !d.Blocked() && req.Expect[d.Target] != d.Text {
			changed = append(changed, d.Target)
		}
	}
	if len(changed) > 0 || len(req.Expect) == 0 {
		return nil, http.StatusConflict, fmt.Errorf("the text for %s changed since the preview (config.toml edited?): preview again", strings.Join(changed, ", "))
	}
	if p.Blocked() {
		return nil, 0, errors.New("every target is blocked; nothing sent")
	}
	ws.sendMu.Lock()
	defer ws.sendMu.Unlock()
	log := history.Open(l.dir)
	if err := log.Started(p); err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("history: %w", err)
	}
	return ws.deliver(r.Context(), l, log, p.ID, p.Drafts)
}

func (ws *webServer) deliver(ctx context.Context, l *loaded, log *history.Log, id string, drafts []platform.Draft) (any, int, error) {
	// A closed tab mustn't cut a send off halfway.
	ctx = context.WithoutCancel(ctx)
	send.Run(ctx, drafts, l.adapters, func(d platform.Draft, r platform.Result) {
		_ = log.Result(d, r)
	})
	s, err := log.Get(id)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return item(s), 0, nil
}

func (ws *webServer) retry(r *http.Request, l *loaded) (any, int, error) {
	var req struct {
		ID      string   `json:"id"`
		Targets []string `json:"targets"`
		Unknown bool     `json:"unknown"`
	}
	if err := decode(r, &req); err != nil {
		return nil, 0, err
	}
	ws.sendMu.Lock()
	defer ws.sendMu.Unlock()
	log := history.Open(l.dir)
	s, err := log.Get(req.ID)
	if err != nil {
		return nil, http.StatusNotFound, err
	}
	var kept []platform.Draft
	for _, d := range send.Retryable(s.Drafts(), s.Latest(), req.Unknown) {
		if _, ok := l.adapters[d.Target]; ok && (len(req.Targets) == 0 || slices.Contains(req.Targets, d.Target)) {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		return nil, http.StatusConflict, errors.New("nothing to retry (an unknown result needs checking first, then retry it as unknown)")
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Target < kept[j].Target })
	return ws.deliver(r.Context(), l, log, s.Plan.ID, kept)
}
