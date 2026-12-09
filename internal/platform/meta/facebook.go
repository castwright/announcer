package meta

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/textcount"
)

// FacebookMax is a generous cap on a Page post. Meta doesn't document one
// any more; the old 63,206 is what everyone quotes.
const FacebookMax = 63206

// FacebookKind registers Facebook Pages.
var FacebookKind = platform.Kind{
	Name:   "facebook",
	Prompt: "The Meta app secret",
	New:    func(d platform.Deps) platform.Adapter { return NewFacebook(d) },
}

// Facebook posts to one Page's feed, as the Page.
type Facebook struct{ pageLogin }

// NewFacebook returns the adapter for one target.
func NewFacebook(d platform.Deps) *Facebook {
	return &Facebook{newPageLogin(d)}
}

// Render measures the post.
func (f *Facebook) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Runes(d.Text), FacebookMax, "chars"
	d.Problems = append(d.Problems, empty(d)...)
	if d.Count > FacebookMax {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; a Page post takes %d", d.Count, FacebookMax)})
	}
	return d
}

// Send posts to the Page's feed. The first link becomes the preview.
func (f *Facebook) Send(ctx context.Context, d platform.Draft) platform.Result {
	s, err := f.load()
	if err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	form := url.Values{"message": {d.Text}, "access_token": {s.Token}}
	if link := firstLink(d.Text); link != "" {
		form.Set("link", link)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := f.call(ctx, http.MethodPost, f.graph()+"/"+s.PageID+"/feed", form, &out); err != nil {
		return platform.Outcome(f.gone(err))
	}
	return platform.Result{State: platform.Sent, ID: out.ID, URL: "https://www.facebook.com/" + out.ID}
}

// Check says which Page the token posts as.
func (f *Facebook) Check(ctx context.Context) platform.Health {
	s, err := f.load()
	if err != nil {
		return platform.Health{Detail: err.Error()}
	}
	var pg struct {
		Name string `json:"name"`
	}
	if err := f.call(ctx, http.MethodGet, f.graph()+"/"+s.PageID,
		url.Values{"fields": {"name"}, "access_token": {s.Token}}, &pg); err != nil {
		return platform.Health{Detail: platform.Redact(f.gone(err).Error())}
	}
	return platform.Health{OK: true, Detail: "posting as the Page " + pg.Name}
}

// Login needs the browser: see LoginPasted.
func (f *Facebook) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{}, browserOnly("Facebook")
}

// LoginPasted signs in and keeps the Page's token.
func (f *Facebook) LoginPasted(ctx context.Context, appSecret string, show func(platform.DeviceCode), paste func() (string, error)) (platform.Health, error) {
	pg, err := f.login(ctx, appSecret, show, paste)
	if err != nil {
		return platform.Health{}, err
	}
	if err := f.save(pageStored{AppSecret: appSecret, PageID: pg.ID, Page: pg.Name, Token: pg.Token}); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: "posting as the Page " + pg.Name}, nil
}
