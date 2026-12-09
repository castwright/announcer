package bluesky

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// OpenGraph is what a page says about itself for a card.
type OpenGraph struct {
	Title       string
	Description string
	Image       string
}

const maxPage = 1 << 20

// CardService is Bluesky's own link-card extractor, the one the official app
// uses. Some sites (Twitch among them) sometimes hand an unknown fetcher a
// generic page; the extractor gets the real one. Empty means fetch the page
// directly. Only the link goes to it, and the link is going on Bluesky anyway.
var CardService = "https://cardyb.bsky.app/v1/extract"

// extract asks CardService for a link's card.
func (a *Adapter) extract(ctx context.Context, link string) (OpenGraph, error) {
	svc := a.CardService
	if svc == "" {
		return OpenGraph{}, errors.New("no card service")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc+"?url="+url.QueryEscape(link), nil)
	if err != nil {
		return OpenGraph{}, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return OpenGraph{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return OpenGraph{}, fmt.Errorf("the card service answered HTTP %d", resp.StatusCode)
	}
	var out struct {
		Error       string `json:"error"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Image       string `json:"image"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil {
		return OpenGraph{}, err
	}
	if out.Error != "" || out.Title == "" {
		return OpenGraph{}, errors.New("the card service had no card")
	}
	return OpenGraph{Title: out.Title, Description: out.Description, Image: out.Image}, nil
}

// fetchOG reads a page's Open Graph tags (falling back to <title> and the
// description meta).
func (a *Adapter) fetchOG(ctx context.Context, link string) (OpenGraph, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return OpenGraph{}, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/html")
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return OpenGraph{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return OpenGraph{}, fmt.Errorf("the page answered HTTP %d", resp.StatusCode)
	}
	og := ParseOG(io.LimitReader(resp.Body, maxPage))
	if og.Image != "" {
		if u, err := resp.Request.URL.Parse(og.Image); err == nil {
			og.Image = u.String()
		}
	}
	if og.Title == "" {
		og.Title = link
	}
	return og, nil
}

// ParseOG reads Open Graph tags from HTML, stopping at </head>.
func ParseOG(r io.Reader) OpenGraph {
	var og OpenGraph
	var title, desc string
	z := html.NewTokenizer(r)
	inTitle := false
	for {
		switch z.Next() {
		case html.ErrorToken:
			return finish(og, title, desc)
		case html.EndTagToken:
			name, _ := z.TagName()
			if string(name) == "head" {
				return finish(og, title, desc)
			}
			inTitle = false
		case html.TextToken:
			if inTitle && title == "" {
				title = strings.TrimSpace(string(z.Text()))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, has := z.TagName()
			switch string(name) {
			case "title":
				inTitle = true
			case "meta":
				var prop, content string
				for has {
					var k, v []byte
					k, v, has = z.TagAttr()
					switch string(k) {
					case "property", "name":
						prop = strings.ToLower(string(v))
					case "content":
						content = strings.TrimSpace(string(v))
					}
				}
				switch prop {
				case "og:title":
					og.Title = content
				case "og:description":
					og.Description = content
				case "og:image", "og:image:url", "og:image:secure_url":
					if og.Image == "" {
						og.Image = content
					}
				case "description":
					desc = content
				}
			}
		}
	}
}

func finish(og OpenGraph, title, desc string) OpenGraph {
	if og.Title == "" {
		og.Title = title
	}
	if og.Description == "" {
		og.Description = desc
	}
	return og
}

// card builds an app.bsky.embed.external for link, uploading the page's
// image as the thumbnail when it's small enough. A card without a thumbnail
// is still a card; an error means no card at all.
func (a *Adapter) card(ctx context.Context, s stored, link string) (map[string]any, error) {
	og, err := a.extract(ctx, link)
	if err != nil {
		og, err = a.fetchOG(ctx, link)
	}
	if err != nil {
		return nil, err
	}
	external := map[string]any{
		"uri":         link,
		"title":       truncate(og.Title, 300),
		"description": truncate(og.Description, 1000),
	}
	if og.Image != "" {
		blob, err := a.thumb(ctx, s, og.Image)
		if expired(err) {
			return nil, err
		}
		if err == nil {
			external["thumb"] = blob
		}
	}
	return map[string]any{"$type": "app.bsky.embed.external", "external": external}, nil
}

func (a *Adapter) thumb(ctx context.Context, s stored, img string) (any, error) {
	u, err := url.Parse(img)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("the card image isn't a web URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := a.deps.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode/100 != 2 || !strings.HasPrefix(ct, "image/") {
		return nil, errors.New("the card image didn't load")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxThumb+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxThumb {
		return nil, errors.New("the card image is over 1 MB")
	}
	var out struct {
		Blob any `json:"blob"`
	}
	if err := a.call(ctx, http.MethodPost, "com.atproto.repo.uploadBlob", s.Access, nil,
		bytes.NewReader(data), ct, &out); err != nil {
		return nil, err
	}
	return out.Blob, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
