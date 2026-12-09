package meta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/castwright/announcer/internal/platform"
)

// pageLogin is the Facebook Login for Business flow that Facebook and
// Instagram targets share: the dialog, the code, a long-lived user token,
// and the Page token /me/accounts hands out for it. That Page token doesn't
// expire, so it's all that's kept.
type pageLogin struct {
	base
	// Where Facebook lives; tests point these at a fake.
	DialogURL string
	GraphURL  string
}

func newPageLogin(d platform.Deps) pageLogin {
	return pageLogin{base: newBase(d), DialogURL: "https://www.facebook.com", GraphURL: "https://graph.facebook.com"}
}

// graph is the versioned Graph API root.
func (p *pageLogin) graph() string {
	return p.GraphURL + "/" + p.version()
}

type page struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Token     string `json:"access_token"`
	Instagram struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"instagram_business_account"`
}

type pageStored struct {
	AppSecret string `json:"app_secret"`
	PageID    string `json:"page_id"`
	Page      string `json:"page"`
	Token     string `json:"token"`
	IGID      string `json:"ig_id,omitempty"`
	IGUser    string `json:"ig_username,omitempty"`
}

func (p *pageLogin) load() (pageStored, error) {
	var s pageStored
	err := p.base.load(&s, func() bool { return s.Token != "" && s.PageID != "" })
	return s, err
}

// KeptSecret is the Meta app secret from the last sign-in.
func (p *pageLogin) KeptSecret() string {
	s, err := p.load()
	if err != nil {
		return ""
	}
	return s.AppSecret
}

func (p *pageLogin) gone(err error) error {
	if signInGone(err) {
		return fmt.Errorf("Facebook refused the stored Page token (%w): run `announcer login %s` again", err, p.deps.ID)
	}
	return err
}

// login runs the dialog and returns the Page this target names.
func (p *pageLogin) login(ctx context.Context, appSecret string, show func(platform.DeviceCode), paste func() (string, error)) (page, error) {
	code, redirect, err := p.authorize(ctx, func(redirect, state string) string {
		return p.DialogURL + "/" + p.version() + "/dialog/oauth?" + url.Values{
			"client_id":     {p.deps.Target.ClientID},
			"config_id":     {p.deps.Target.ConfigID},
			"redirect_uri":  {redirect},
			"response_type": {"code"},
			"state":         {state},
		}.Encode()
	}, show, paste)
	if err != nil {
		return page{}, err
	}
	var short, long struct {
		Token string `json:"access_token"`
	}
	if err := p.call(ctx, http.MethodGet, p.graph()+"/oauth/access_token", url.Values{
		"client_id":     {p.deps.Target.ClientID},
		"client_secret": {appSecret},
		"redirect_uri":  {redirect},
		"code":          {code},
	}, &short); err != nil {
		return page{}, fmt.Errorf("trading the code for a token: %w", err)
	}
	if err := p.call(ctx, http.MethodGet, p.graph()+"/oauth/access_token", url.Values{
		"grant_type":        {"fb_exchange_token"},
		"client_id":         {p.deps.Target.ClientID},
		"client_secret":     {appSecret},
		"fb_exchange_token": {short.Token},
	}, &long); err != nil {
		return page{}, fmt.Errorf("getting a long-lived token: %w", err)
	}
	var pages struct {
		Data []page `json:"data"`
	}
	if err := p.call(ctx, http.MethodGet, p.graph()+"/me/accounts", url.Values{
		"fields":       {"id,name,access_token,instagram_business_account{id,username}"},
		"limit":        {"100"},
		"access_token": {long.Token},
	}, &pages); err != nil {
		return page{}, fmt.Errorf("listing your Pages: %w", err)
	}
	return pickPage(pages.Data, p.deps.Target.Page)
}

// pickPage finds the Page config names, by id or by name, or the only one.
func pickPage(pages []page, want string) (page, error) {
	if len(pages) == 0 {
		return page{}, errors.New("that sign-in shared no Pages: log in again and tick the Page when Facebook asks which ones")
	}
	names := make([]string, len(pages))
	for i, pg := range pages {
		names[i] = pg.Name
		if want != "" && (pg.ID == want || strings.EqualFold(pg.Name, want)) {
			return pg, nil
		}
	}
	if want == "" && len(pages) == 1 {
		return pages[0], nil
	}
	if want == "" {
		return page{}, fmt.Errorf("that sign-in shared %d Pages (%s): set page in config.toml to the one you want", len(pages), strings.Join(names, ", "))
	}
	return page{}, fmt.Errorf("no Page %q in that sign-in (it shared %s)", want, strings.Join(names, ", "))
}
