// Package config reads announcer's config.toml: the targets, the variables
// and the templates. It never holds a secret. Webhook URLs, app passwords and
// tokens live in the OS keyring (package secrets), keyed by target id.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/castwright/announcer/internal/template"
)

// Config is config.toml.
type Config struct {
	// Default is the template `send` and `preview` use without --preset.
	Default string `toml:"default"`
	// Vars are values every template can use, e.g. url = "https://twitch.tv/…".
	Vars map[string]string `toml:"vars"`
	// Targets are the places a message can go, by id.
	Targets map[string]Target `toml:"targets"`
	// Templates are the messages, by name ("bench", "dj").
	Templates map[string]Template `toml:"templates"`
}

// Target is one account on one platform. Only the fields for its kind mean
// anything.
type Target struct {
	Kind     string `toml:"kind"`
	Disabled bool   `toml:"disabled"`

	// discord
	Mentions  []string `toml:"mentions"`   // what pings: "users", "roles", "everyone"
	Username  string   `toml:"username"`   // overrides the webhook's name
	AvatarURL string   `toml:"avatar_url"` // overrides the webhook's avatar
	ThreadID  string   `toml:"thread_id"`  // post into a thread or forum post

	// twitch, youtube
	ClientID string `toml:"client_id"` // the Twitch app's, or the Google OAuth client's (Desktop app)
	Channel  string `toml:"channel"`   // whose chat; defaults to the signed-in account
	Color    string `toml:"color"`     // announcement colour: primary, blue, green, orange, purple
	Message  string `toml:"message"`   // "announcement" (default) or "chat"

	// threads, facebook, instagram (Meta)
	ConfigID    string `toml:"config_id"`    // facebook, instagram: the Facebook Login for Business configuration
	Page        string `toml:"page"`         // facebook, instagram: the Page's name or id, when you manage more than one
	ImageURL    string `toml:"image_url"`    // instagram: the picture to post; {vars} work here
	APIVersion  string `toml:"api_version"`  // Graph API version; defaults to the one announcer was built for
	RedirectURI string `toml:"redirect_uri"` // must match the app's; defaults to announcer's bounce page

	// bluesky
	Handle string   `toml:"handle"` // e.g. iammrcupp.bsky.social
	PDS    string   `toml:"pds"`    // defaults to https://bsky.social
	Langs  []string `toml:"langs"`  // e.g. ["en"]
}

// Template is one message, with per-target overrides.
type Template struct {
	Body string `toml:"body"`
	// Targets the template sends to by default. Empty means every enabled
	// target.
	Targets  []string            `toml:"targets"`
	Override map[string]Override `toml:"override"`
}

// Override replaces parts of a template for one target.
type Override struct {
	Body     string   `toml:"body"`
	Mentions []string `toml:"mentions"` // discord: replaces the target's mentions for this template
}

// FileName is the config file's name inside Dir.
const FileName = "config.toml"

// ErrNoConfig is Load's answer when there's no config file yet.
var ErrNoConfig = errors.New("no config file")

// Dir is where config.toml and history.jsonl live: $ANNOUNCER_CONFIG_DIR, or
// "announcer" in the OS's config folder.
func Dir() (string, error) {
	if d := os.Getenv("ANNOUNCER_CONFIG_DIR"); d != "" {
		return d, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "announcer"), nil
}

// Load reads and checks config.toml in dir. kinds are the platform kinds this
// build knows.
func Load(dir string, kinds []string) (*Config, error) {
	path := filepath.Join(dir, FileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s", ErrNoConfig, path)
	}
	if err != nil {
		return nil, err
	}
	return Parse(string(data), kinds)
}

// Parse reads and checks a config from text.
func Parse(text string, kinds []string) (*Config, error) {
	var c Config
	md, err := toml.Decode(text, &c)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("config: unknown keys: %s", strings.Join(keys, ", "))
	}
	if err := c.check(kinds); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

var mentionKinds = []string{"users", "roles", "everyone"}

func (c *Config) check(kinds []string) error {
	for name := range c.Vars {
		if !template.ValidName(name) {
			return fmt.Errorf("vars.%s: a variable name is lower-case letters, digits and _, starting with a letter", name)
		}
	}
	for id, t := range c.Targets {
		if !idRE.MatchString(id) {
			return fmt.Errorf("targets.%s: an id is lower-case letters, digits and -, at most 40", id)
		}
		if !slices.Contains(kinds, t.Kind) {
			return fmt.Errorf("targets.%s: kind %q isn't one of %s", id, t.Kind, strings.Join(kinds, ", "))
		}
		if err := checkMentions(t.Mentions); err != nil {
			return fmt.Errorf("targets.%s: %w", id, err)
		}
		if t.Kind == "bluesky" && t.Handle == "" {
			return fmt.Errorf("targets.%s: a bluesky target needs handle", id)
		}
		if t.Kind == "youtube" && t.ClientID == "" {
			return fmt.Errorf("targets.%s: a youtube target needs client_id (a Google OAuth client of type Desktop app)", id)
		}
		switch t.Kind {
		case "threads":
			if t.ClientID == "" {
				return fmt.Errorf("targets.%s: a threads target needs client_id (the Threads app ID, under App settings → Basic)", id)
			}
		case "facebook", "instagram":
			if t.ClientID == "" || t.ConfigID == "" {
				return fmt.Errorf("targets.%s: a %s target needs client_id (the Meta app ID) and config_id (a Facebook Login for Business configuration)", id, t.Kind)
			}
		}
		if t.Kind == "instagram" && t.ImageURL == "" {
			return fmt.Errorf("targets.%s: an instagram target needs image_url: Instagram won't post text without a picture", id)
		}
		if t.Kind == "twitch" {
			if t.ClientID == "" {
				return fmt.Errorf("targets.%s: a twitch target needs client_id (your Twitch app's, from dev.twitch.tv/console)", id)
			}
			if t.Color != "" && !slices.Contains([]string{"primary", "blue", "green", "orange", "purple"}, t.Color) {
				return fmt.Errorf("targets.%s: color %q isn't one of primary, blue, green, orange, purple", id, t.Color)
			}
			if t.Message != "" && t.Message != "announcement" && t.Message != "chat" {
				return fmt.Errorf("targets.%s: message is \"announcement\" or \"chat\"", id)
			}
		}
	}
	for name, tp := range c.Templates {
		if !idRE.MatchString(name) {
			return fmt.Errorf("templates.%s: a template name is lower-case letters, digits and -", name)
		}
		if strings.TrimSpace(tp.Body) == "" {
			return fmt.Errorf("templates.%s: body is empty", name)
		}
		for _, id := range tp.Targets {
			if _, ok := c.Targets[id]; !ok {
				return fmt.Errorf("templates.%s: no target %q", name, id)
			}
		}
		for id, o := range tp.Override {
			if _, ok := c.Targets[id]; !ok {
				return fmt.Errorf("templates.%s.override.%s: no such target", name, id)
			}
			if err := checkMentions(o.Mentions); err != nil {
				return fmt.Errorf("templates.%s.override.%s: %w", name, id, err)
			}
		}
	}
	if c.Default != "" {
		if _, ok := c.Templates[c.Default]; !ok {
			return fmt.Errorf("default: no template %q", c.Default)
		}
	}
	return nil
}

func checkMentions(m []string) error {
	for _, k := range m {
		if !slices.Contains(mentionKinds, k) {
			return fmt.Errorf("mentions: %q isn't one of %s", k, strings.Join(mentionKinds, ", "))
		}
	}
	return nil
}

// Template finds a template by name, or the default with name "".
func (c *Config) Template(name string) (string, Template, error) {
	if name == "" {
		name = c.Default
	}
	if name == "" {
		if len(c.Templates) == 1 {
			for n, t := range c.Templates {
				return n, t, nil
			}
		}
		return "", Template{}, fmt.Errorf("no template named, and no default set (have: %s)", strings.Join(c.TemplateNames(), ", "))
	}
	t, ok := c.Templates[name]
	if !ok {
		return "", Template{}, fmt.Errorf("no template %q (have: %s)", name, strings.Join(c.TemplateNames(), ", "))
	}
	return name, t, nil
}

// TemplateNames lists the templates, sorted.
func (c *Config) TemplateNames() []string {
	out := make([]string, 0, len(c.Templates))
	for n := range c.Templates {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// TargetIDs lists the targets, sorted.
func (c *Config) TargetIDs() []string {
	out := make([]string, 0, len(c.Targets))
	for id := range c.Targets {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Recipients is who a send goes to: the ids asked for, or else the
// template's targets, or else every enabled target. An id asked for by name
// must exist and be enabled.
func (c *Config) Recipients(t Template, asked []string) ([]string, error) {
	if len(asked) > 0 {
		for _, id := range asked {
			tg, ok := c.Targets[id]
			if !ok {
				return nil, fmt.Errorf("no target %q (have: %s)", id, strings.Join(c.TargetIDs(), ", "))
			}
			if tg.Disabled {
				return nil, fmt.Errorf("target %q is disabled", id)
			}
		}
		return asked, nil
	}
	var out []string
	if len(t.Targets) > 0 {
		for _, id := range t.Targets {
			if !c.Targets[id].Disabled {
				out = append(out, id)
			}
		}
		return out, nil
	}
	for _, id := range c.TargetIDs() {
		if !c.Targets[id].Disabled {
			out = append(out, id)
		}
	}
	return out, nil
}

// Example is the config `announcer init` writes.
const Example = `# announcer config. Secrets (webhook URLs, app passwords) are never kept here:
# ` + "`announcer login <target>`" + ` puts them in your OS keyring.

default = "live"

[vars]
url = "https://twitch.tv/yourname"
# Anything here can be used as {name} in a template. --var name=value on the
# command line wins over it.

[targets.discord]
kind = "discord"
# mentions = ["roles"]   # let a <@&role-id> in the message ping that role

[targets.bluesky]
kind = "bluesky"
handle = "yourname.bsky.social"

# [targets.youtube]       # your live chat, while a broadcast is live
# kind = "youtube"
# client_id = "....apps.googleusercontent.com"   # a Google OAuth client, type Desktop app

# [targets.twitch]
# kind = "twitch"
# client_id = "..."      # your Twitch app's (dev.twitch.tv/console, a public client)
# color = "purple"       # announcement colour: primary, blue, green, orange, purple
# message = "chat"       # a plain chat line instead of an announcement
# channel = "someone"    # another channel you moderate; defaults to your own

# Meta: one app at developers.facebook.com with the Threads, Instagram and
# Pages use cases, and https://castwright.github.io/announcer/meta-callback.html
# as its redirect.

# [targets.threads]
# kind = "threads"
# client_id = "..."      # the Threads app ID (App settings → Basic)

# [targets.facebook]      # a Page you manage; the API can't post to a profile
# kind = "facebook"
# client_id = "..."      # the Meta app ID
# config_id = "..."      # Facebook Login for Business → Configurations
# page = "Your Page"     # which Page, if you manage more than one

# [targets.instagram]     # a professional account linked to a Page
# kind = "instagram"
# client_id = "..."
# config_id = "..."
# page = "Your Page"     # the Page the Instagram account is linked to
# image_url = "https://i.ytimg.com/vi/{youtube_id}/maxresdefault_live.jpg"

[templates.live]
body = "Live now: {title} — {url}"

# [templates.live.override.discord]
# body = "<@&123456789012345678> live now: {title} — {url}"
# mentions = ["roles"]
`
