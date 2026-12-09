package meta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/textcount"
)

// Instagram's caption limits.
const (
	InstagramMax      = 2200
	InstagramHashtags = 30
)

// InstagramKind registers Instagram.
var InstagramKind = platform.Kind{
	Name:   "instagram",
	Prompt: "The Meta app secret",
	New:    func(d platform.Deps) platform.Adapter { return NewInstagram(d) },
}

// Instagram posts a picture with a caption to the professional account
// linked to a Page. Instagram has no text-only posts.
type Instagram struct {
	pageLogin
	// PollEvery is how often to ask whether the picture is ready.
	PollEvery time.Duration
}

// NewInstagram returns the adapter for one target.
func NewInstagram(d platform.Deps) *Instagram {
	return &Instagram{pageLogin: newPageLogin(d), PollEvery: 2 * time.Second}
}

// Render measures the caption and checks there's a picture.
func (g *Instagram) Render(d platform.Draft) platform.Draft {
	d.Count, d.Max, d.Unit = textcount.Runes(d.Text), InstagramMax, "chars"
	d.Problems = append(d.Problems, empty(d)...)
	if d.Count > InstagramMax {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-long",
			Message: fmt.Sprintf("%d characters; an Instagram caption takes %d", d.Count, InstagramMax)})
	}
	if n := len(textcount.Hashtags(d.Text)); n > InstagramHashtags {
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "too-many-hashtags",
			Message: fmt.Sprintf("%d hashtags; Instagram takes %d", n, InstagramHashtags)})
	}
	switch img := strings.ToLower(d.Image); {
	case img == "":
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "no-image",
			Message: "Instagram needs a picture: set image_url on the target"})
	case !strings.HasPrefix(img, "https://") && !strings.HasPrefix(img, "http://"):
		d.Problems = append(d.Problems, platform.Problem{Level: "error", Code: "bad-image",
			Message: "image_url has to be a public http(s) address Instagram can fetch"})
	default:
		path, _, _ := strings.Cut(img, "?")
		if !strings.HasSuffix(path, ".jpg") && !strings.HasSuffix(path, ".jpeg") {
			d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "not-jpeg",
				Message: "Instagram only takes JPEG; this address doesn't end in .jpg"})
		}
	}
	if len(textcount.URLs(d.Text)) > 0 {
		d.Problems = append(d.Problems, platform.Problem{Level: "warn", Code: "dead-links",
			Message: "links in an Instagram caption aren't clickable: say \"link in bio\" instead"})
	}
	return d
}

// errNotReady is a container that never finished.
var errNotReady = errors.New("Instagram didn't finish with the picture in time")

// Send makes a media container from the picture, waits for Instagram to
// fetch it, and publishes. Nothing shows until the publish, so a failure
// before it is safe to retry.
func (g *Instagram) Send(ctx context.Context, d platform.Draft) platform.Result {
	s, err := g.load()
	if err == nil && s.IGID == "" {
		err = fmt.Errorf("the keyring entry for %s has no Instagram account: run `announcer login %s` again", g.deps.ID, g.deps.ID)
	}
	if err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	root := g.graph() + "/" + s.IGID
	var made struct {
		ID string `json:"id"`
	}
	if err := g.call(ctx, http.MethodPost, root+"/media",
		url.Values{"image_url": {d.Image}, "caption": {d.Text}, "access_token": {s.Token}}, &made); err != nil {
		return platform.Outcome(platform.NeverSent{Err: g.gone(err)})
	}
	if err := g.wait(ctx, made.ID, s.Token); err != nil {
		return platform.Outcome(platform.NeverSent{Err: err})
	}
	var pub struct {
		ID string `json:"id"`
	}
	if err := g.call(ctx, http.MethodPost, root+"/media_publish",
		url.Values{"creation_id": {made.ID}, "access_token": {s.Token}}, &pub); err != nil {
		return platform.Outcome(g.gone(err))
	}
	r := platform.Result{State: platform.Sent, ID: pub.ID, URL: "https://www.instagram.com/" + s.IGUser + "/"}
	var link struct {
		Permalink string `json:"permalink"`
	}
	if g.call(ctx, http.MethodGet, g.graph()+"/"+pub.ID,
		url.Values{"fields": {"permalink"}, "access_token": {s.Token}}, &link) == nil && link.Permalink != "" {
		r.URL = link.Permalink
	}
	return r
}

// wait polls a container until it's FINISHED.
func (g *Instagram) wait(ctx context.Context, id, token string) error {
	for {
		var st struct {
			Code   string `json:"status_code"`
			Status string `json:"status"`
		}
		if err := g.call(ctx, http.MethodGet, g.graph()+"/"+id,
			url.Values{"fields": {"status_code,status"}, "access_token": {token}}, &st); err != nil {
			return err
		}
		switch st.Code {
		case "FINISHED", "PUBLISHED":
			return nil
		case "ERROR", "EXPIRED":
			why := st.Status
			if why == "" {
				why = st.Code
			}
			return fmt.Errorf("Instagram couldn't use the picture: %s", why)
		}
		select {
		case <-ctx.Done():
			return errNotReady
		case <-time.After(g.PollEvery):
		}
	}
}

// Check says which account the token posts as.
func (g *Instagram) Check(ctx context.Context) platform.Health {
	s, err := g.load()
	if err != nil {
		return platform.Health{Detail: err.Error()}
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := g.call(ctx, http.MethodGet, g.graph()+"/"+s.IGID,
		url.Values{"fields": {"username"}, "access_token": {s.Token}}, &me); err != nil {
		return platform.Health{Detail: platform.Redact(g.gone(err).Error())}
	}
	return platform.Health{OK: true, Detail: "posting as @" + me.Username + " (linked to " + s.Page + ")"}
}

// Login needs the browser: see LoginPasted.
func (g *Instagram) Login(context.Context, string) (platform.Health, error) {
	return platform.Health{}, browserOnly("Instagram")
}

// LoginPasted signs in through Facebook and keeps the token of the Page the
// Instagram account is linked to.
func (g *Instagram) LoginPasted(ctx context.Context, appSecret string, show func(platform.DeviceCode), paste func() (string, error)) (platform.Health, error) {
	pg, err := g.login(ctx, appSecret, show, paste)
	if err != nil {
		return platform.Health{}, err
	}
	if pg.Instagram.ID == "" {
		return platform.Health{}, fmt.Errorf("the Page %s has no Instagram professional account linked (or the sign-in didn't share it)", pg.Name)
	}
	s := pageStored{AppSecret: appSecret, PageID: pg.ID, Page: pg.Name, Token: pg.Token, IGID: pg.Instagram.ID, IGUser: pg.Instagram.Username}
	if err := g.save(s); err != nil {
		return platform.Health{}, err
	}
	return platform.Health{OK: true, Detail: "posting as @" + s.IGUser + " (linked to " + s.Page + ")"}, nil
}
