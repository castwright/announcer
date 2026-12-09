// Package castwright is announcer's optional Castwright plugin mode: it
// connects to a Castwright engine as the plugin "announcer", says
// plugin.hello, follows the engine's live state and stream info, and
// answers the announce.* actions. It never posts on its own: a person taps
// the dock or a Stream Deck key.
//
// It runs only when the engine starts announcer (CASTWRIGHT_API and
// CASTWRIGHT_PLUGIN_TOKEN_FILE set) or --castwright asks for it. The
// nocastwright build tag leaves it out of the binary.
//
// The wire format is the Castwright plugin API v1 (castwright/castwright
// docs/plugin-api.md), which is MIT OR Apache-2.0. The settings and
// connection code started as duplexchat's (castwright/duplexchat, MIT).
package castwright

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// ID is the plugin id, the manifest's and the hello's.
const ID = "announcer"

// API is the plugin API major the adapter speaks.
const API = "1"

// DefaultAPI is where an attached announcer looks for the engine when
// --castwright-api isn't given.
const DefaultAPI = "http://127.0.0.1:4466"

// Mode is how the adapter was turned on.
type Mode int

const (
	Off      Mode = iota
	Managed       // the engine started this process
	Attached      // already running; the person gave it a token
)

func (m Mode) String() string {
	switch m {
	case Managed:
		return "managed"
	case Attached:
		return "attached"
	}
	return "off"
}

// Settings are how to reach the engine. The token itself is read from
// TokenFile on every connect and never kept in Settings, printed or logged.
type Settings struct {
	Mode      Mode
	API       string // the engine's base URL, http://host:port
	TokenFile string
}

// Flags are the command line's say.
type Flags struct {
	On        bool   // --castwright
	API       string // --castwright-api
	TokenFile string // --castwright-token-file
}

// Resolve decides whether the adapter runs, from the environment the engine
// sets for a plugin it starts and from the flags. The engine's variables
// win: a managed copy also gets --castwright from its manifest. An error
// means the person asked for it and it can't run.
func Resolve(getenv func(string) string, f Flags) (Settings, error) {
	api, tokenFile := getenv("CASTWRIGHT_API"), getenv("CASTWRIGHT_PLUGIN_TOKEN_FILE")
	if api != "" && tokenFile != "" {
		if majors := getenv("CASTWRIGHT_PLUGIN_API"); majors != "" && !speaks(majors) {
			return Settings{}, fmt.Errorf("the engine speaks plugin API %s; this announcer speaks %s", majors, API)
		}
		if err := checkAPI(api); err != nil {
			return Settings{}, err
		}
		return Settings{Mode: Managed, API: strings.TrimRight(api, "/"), TokenFile: tokenFile}, nil
	}
	if !f.On {
		return Settings{}, nil
	}
	if f.TokenFile == "" {
		return Settings{}, errors.New("--castwright needs --castwright-token-file: the file holding the token the plugin manager made for announcer")
	}
	api = f.API
	if api == "" {
		api = DefaultAPI
	}
	if err := checkAPI(api); err != nil {
		return Settings{}, err
	}
	return Settings{Mode: Attached, API: strings.TrimRight(api, "/"), TokenFile: f.TokenFile}, nil
}

func speaks(majors string) bool {
	for _, m := range strings.Split(majors, ",") {
		if strings.TrimSpace(m) == API {
			return true
		}
	}
	return false
}

func checkAPI(api string) error {
	u, err := url.Parse(api)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the Castwright address must look like %s, not %q", DefaultAPI, api)
	}
	return nil
}

// wsURL is the engine's /ws for its base URL.
func wsURL(api string) string {
	u, _ := url.Parse(api)
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	return u.String()
}

// readToken reads the token file. The token is one line; surrounding space
// is dropped. The error never contains the token.
func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("can't read the Castwright token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("the Castwright token file is empty")
	}
	return tok, nil
}

var semver = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)([-+][0-9A-Za-z.+-]+)?$`)

// DevVersion is the version a build without one says it is, and the version
// the repository's castwright-plugin.toml carries until a release stamps it.
const DevVersion = "0.0.0-dev"

// PluginVersion is the version for the manifest and the hello: the build's
// own when it's semver ("1.9.0"), DevVersion otherwise ("dev").
func PluginVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if semver.MatchString(v) {
		return v
	}
	return DevVersion
}
