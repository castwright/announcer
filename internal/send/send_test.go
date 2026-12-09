package send

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
)

// fake is an adapter whose sends end however the test says.
type fake struct {
	mu    sync.Mutex
	max   int
	ends  []platform.State
	sends []platform.Draft
}

func (f *fake) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = len([]rune(d.Text)), f.max, "chars"
	if d.Count > f.max {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long", Message: "too long"})
	}
	return d
}

func (f *fake) Send(_ context.Context, d platform.Draft) platform.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, d)
	st := platform.Sent
	if len(f.ends) > 0 {
		st, f.ends = f.ends[0], f.ends[1:]
	}
	return platform.Result{State: st}
}

func (f *fake) Check(context.Context) platform.Health { return platform.Health{OK: true} }
func (f *fake) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{OK: true}, nil
}

const cfgText = `
default = "bench"
[vars]
url = "https://twitch.tv/iammrcupp"
[targets.a]
kind = "discord"
mentions = ["users"]
[targets.b]
kind = "bluesky"
handle = "x.bsky.social"
[templates.bench]
body = "Live on {platform}: {title} {url}"
[templates.bench.override.a]
body = "<@&1> {title} {url}"
mentions = ["roles"]
`

func setup(t *testing.T) (*config.Config, map[string]platform.Adapter, *fake, *fake) {
	t.Helper()
	cfg, err := config.Parse(cfgText, []string{"discord", "bluesky"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := &fake{max: 100}, &fake{max: 100}
	return cfg, map[string]platform.Adapter{"a": a, "b": b}, a, b
}

func TestPrepare(t *testing.T) {
	cfg, ads, _, _ := setup(t)
	now := time.Date(2026, 12, 8, 18, 30, 12, 0, time.UTC)
	p, err := Prepare(cfg, ads, "", map[string]string{"title": "Fixing a G11"}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.ID, "20261208T183012Z-") || p.Template != "bench" || len(p.Drafts) != 2 {
		t.Fatalf("plan = %+v", p)
	}
	a, b := p.Drafts[0], p.Drafts[1]
	if a.Text != "<@&1> Fixing a G11 https://twitch.tv/iammrcupp" || a.Mentions[0] != "roles" {
		t.Errorf("override not applied: %+v", a)
	}
	if b.Text != "Live on bluesky: Fixing a G11 https://twitch.tv/iammrcupp" {
		t.Errorf("b = %q", b.Text)
	}
	if a.Attempt != 1 || a.SendID != p.ID || a.Count == 0 {
		t.Errorf("draft fields: %+v", a)
	}
}

func TestPrepareMissingVarBlocks(t *testing.T) {
	cfg, ads, _, _ := setup(t)
	p, err := Prepare(cfg, ads, "", nil, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range p.Drafts {
		if !d.Blocked() || d.Problems[0].Code != "missing-var" {
			t.Errorf("%s should be blocked on {title}: %+v", d.Target, d.Problems)
		}
	}
	if !p.Blocked() {
		t.Error("plan should be blocked")
	}
}

func TestRunAndRetry(t *testing.T) {
	cfg, ads, a, b := setup(t)
	b.max = 5 // b is over its limit: skipped, never sent
	a.ends = []platform.State{platform.Failed, platform.Sent}
	p, _ := Prepare(cfg, ads, "", map[string]string{"title": "T"}, nil, time.Now())
	var heard []string
	res := Run(context.Background(), p.Drafts, ads, func(d platform.Draft, r platform.Result) {
		heard = append(heard, d.Target+"="+string(r.State))
	})
	if res["a"].State != platform.Failed || res["b"].State != platform.Skipped {
		t.Fatalf("results = %+v", res)
	}
	if len(b.sends) != 0 {
		t.Error("a blocked draft was sent")
	}
	if len(heard) != 2 || res["a"].At.IsZero() {
		t.Errorf("heard %v, at %v", heard, res["a"].At)
	}

	again := Retryable(p.Drafts, res, false)
	if len(again) != 1 || again[0].Target != "a" || again[0].Attempt != 2 {
		t.Fatalf("retryable = %+v", again)
	}
	res2 := Run(context.Background(), again, ads, nil)
	if res2["a"].State != platform.Sent || len(a.sends) != 2 || a.sends[1].Attempt != 2 {
		t.Errorf("retry: %+v, sends %d", res2, len(a.sends))
	}
}

func TestRetryableUnknownNeedsAsking(t *testing.T) {
	ds := []platform.Draft{{Target: "a", Attempt: 1}, {Target: "b", Attempt: 3}, {Target: "c", Attempt: 1}}
	latest := map[string]platform.Result{
		"a": {State: platform.Unknown}, "b": {State: platform.Failed}, "c": {State: platform.Sent},
	}
	if got := Retryable(ds, latest, false); len(got) != 1 || got[0].Target != "b" || got[0].Attempt != 4 {
		t.Errorf("without unknown: %+v", got)
	}
	if got := Retryable(ds, latest, true); len(got) != 2 {
		t.Errorf("with unknown: %+v", got)
	}
}

func TestBuildEditedBodyAndText(t *testing.T) {
	cfg, ads, _, _ := setup(t)
	p, err := Build(cfg, ads, Request{
		Body:  "On air: {title}",
		Vars:  map[string]string{"title": "G11"},
		Texts: map[string]string{"b": strings.Repeat("x", 101)},
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a, b := p.Drafts[0], p.Drafts[1]
	if a.Text != "On air: G11" || a.Mentions[0] != "roles" {
		t.Errorf("an edited body replaces the override's body, keeps its mentions: %+v", a)
	}
	if !b.Blocked() || b.Problems[0].Code != "too-long" {
		t.Errorf("an edited text is still measured: %+v", b.Problems)
	}
	if _, err := Build(cfg, ads, Request{To: []string{"a"}, Texts: map[string]string{"b": "x"}}, time.Now()); err == nil {
		t.Error("text for a target outside the send should be refused")
	}
	// An edited text stands in for a body with a missing variable.
	p, _ = Build(cfg, ads, Request{To: []string{"b"}, Texts: map[string]string{"b": "fine"}}, time.Now())
	if p.Drafts[0].Blocked() {
		t.Errorf("edited text still blocked: %+v", p.Drafts[0].Problems)
	}
}

func TestBuildImage(t *testing.T) {
	cfg, err := config.Parse(`
[targets.ig]
kind = "instagram"
client_id = "x"
config_id = "y"
image_url = "https://i.ytimg.com/vi/{youtube_id}/maxresdefault_live.jpg"
[templates.live]
body = "Live now"
`, []string{"instagram"})
	if err != nil {
		t.Fatal(err)
	}
	ads := map[string]platform.Adapter{"ig": &fake{max: 100}}
	p, err := Build(cfg, ads, Request{Vars: map[string]string{"youtube_id": "abc"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if d := p.Drafts[0]; d.Image != "https://i.ytimg.com/vi/abc/maxresdefault_live.jpg" || d.Blocked() {
		t.Errorf("%+v", d)
	}
	p, _ = Build(cfg, ads, Request{}, time.Now())
	if d := p.Drafts[0]; !d.Blocked() || !strings.Contains(d.Problems[0].Message, "image_url") {
		t.Errorf("no youtube_id: %+v", d.Problems)
	}
}
