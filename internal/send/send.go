// Package send turns a template into one draft per target, sends them all at
// once, and retries the ones that didn't land.
package send

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/template"
)

// Timeout is how long one target gets to answer.
var Timeout = 20 * time.Second

// Plan is a send that hasn't gone out yet: every target's draft.
type Plan struct {
	ID       string            `json:"id"`
	At       time.Time         `json:"at"`
	Template string            `json:"template"`
	Vars     map[string]string `json:"vars,omitempty"`
	Drafts   []platform.Draft  `json:"drafts"`
}

// NewID is a send id: sortable by time, readable, and unique enough for one
// person's history (20261208T183012Z-3f9a).
func NewID(t time.Time) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}

// Request is what a person asked to send.
type Request struct {
	Template string            `json:"template"`        // empty: the config's default
	Body     string            `json:"body,omitempty"`  // replaces the template's body (and its overrides)
	Vars     map[string]string `json:"vars,omitempty"`  // win over the config's
	To       []string          `json:"to,omitempty"`    // empty: the template's targets
	Texts    map[string]string `json:"texts,omitempty"` // one target's finished text, as edited
}

// Prepare renders a template for each recipient. vars from the command line
// win over the config's. A draft with a problem is still in the plan, so the
// preview can show it; Run skips the blocked ones.
func Prepare(cfg *config.Config, adapters map[string]platform.Adapter, templateName string, vars map[string]string, asked []string, now time.Time) (*Plan, error) {
	return Build(cfg, adapters, Request{Template: templateName, Vars: vars, To: asked}, now)
}

// Build is Prepare for a full Request.
func Build(cfg *config.Config, adapters map[string]platform.Adapter, req Request, now time.Time) (*Plan, error) {
	name, tp, err := cfg.Template(req.Template)
	if err != nil {
		return nil, err
	}
	ids, err := cfg.Recipients(tp, req.To)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, errors.New("no targets: add one to config.toml, or enable one")
	}
	for id := range req.Texts {
		if !slices.Contains(ids, id) {
			return nil, fmt.Errorf("edited text for %q, which isn't in this send", id)
		}
	}
	all := map[string]string{}
	maps.Copy(all, cfg.Vars)
	maps.Copy(all, req.Vars)
	p := &Plan{ID: NewID(now), At: now.UTC(), Template: name, Vars: req.Vars}
	for _, id := range ids {
		t := cfg.Targets[id]
		body, mentions := tp.Body, t.Mentions
		o, hasOverride := tp.Override[id]
		if hasOverride && o.Mentions != nil {
			mentions = o.Mentions
		}
		switch {
		case req.Body != "":
			body = req.Body
		case hasOverride && o.Body != "":
			body = o.Body
		}
		these := maps.Clone(all)
		these["platform"] = t.Kind
		text, rerr := template.Render(body, these)
		d := platform.Draft{
			SendID: p.ID, At: p.At, Target: id, Kind: t.Kind,
			Text: text, Mentions: mentions, Attempt: 1,
		}
		var missing *template.MissingError
		if t.ImageURL != "" {
			img, ierr := template.Render(t.ImageURL, these)
			d.Image = img
			if errors.As(ierr, &missing) {
				d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "missing-var", Message: "image_url: " + missing.Error()})
			}
		}
		if edited, ok := req.Texts[id]; ok {
			d.Text = edited
		} else if errors.As(rerr, &missing) {
			d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "missing-var", Message: missing.Error()})
		}
		if a, ok := adapters[id]; ok {
			d = a.Render(d)
		} else {
			d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "no-adapter", Message: "this build can't send to " + t.Kind})
		}
		p.Drafts = append(p.Drafts, d)
	}
	return p, nil
}

// Blocked reports whether every draft in the plan is blocked.
func (p *Plan) Blocked() bool {
	for _, d := range p.Drafts {
		if !d.Blocked() {
			return false
		}
	}
	return true
}

// Run sends every draft at once and returns each target's result. onResult,
// if set, hears each one as it lands (from several goroutines, one at a
// time).
func Run(ctx context.Context, drafts []platform.Draft, adapters map[string]platform.Adapter, onResult func(platform.Draft, platform.Result)) map[string]platform.Result {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]platform.Result{}
	)
	report := func(d platform.Draft, r platform.Result) {
		mu.Lock()
		defer mu.Unlock()
		out[d.Target] = r
		if onResult != nil {
			onResult(d, r)
		}
	}
	for _, d := range drafts {
		if d.Blocked() {
			report(d, platform.Result{State: platform.Skipped, At: time.Now().UTC(), Error: firstError(d)})
			continue
		}
		a := adapters[d.Target]
		wg.Add(1)
		go func() {
			defer wg.Done()
			tctx, cancel := context.WithTimeout(ctx, Timeout)
			defer cancel()
			r := a.Send(tctx, d)
			if r.At.IsZero() {
				r.At = time.Now().UTC()
			}
			report(d, r)
		}()
	}
	wg.Wait()
	return out
}

func firstError(d platform.Draft) string {
	for _, p := range d.Problems {
		if p.Level == "error" {
			return p.Message
		}
	}
	return ""
}

// Retryable picks the drafts of a past send worth sending again: the failed
// ones, plus the unknown ones when unknown is set (they may have posted, so
// a person has to say so). Each comes back with its attempt counted up, so
// drafts should carry their latest attempt (history.Send.Drafts does).
func Retryable(drafts []platform.Draft, latest map[string]platform.Result, unknown bool) []platform.Draft {
	var out []platform.Draft
	for _, d := range drafts {
		r, ok := latest[d.Target]
		if !ok {
			continue
		}
		if r.State == platform.Failed || (unknown && r.State == platform.Unknown) {
			d.Attempt = max(d.Attempt, 1) + 1
			out = append(out, d)
		}
	}
	return out
}
