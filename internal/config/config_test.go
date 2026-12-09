package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var kinds = []string{"bluesky", "discord", "facebook", "instagram", "threads", "twitch", "youtube"}

const good = `
default = "bench"

[vars]
url = "https://twitch.tv/iammrcupp"

[targets.discord-tns]
kind = "discord"
mentions = ["roles"]

[targets.discord-other]
kind = "discord"
disabled = true

[targets.bluesky]
kind = "bluesky"
handle = "iammrcupp.bsky.social"

[templates.bench]
body = "Live on the bench: {title} — {url}"

[templates.bench.override.discord-tns]
body = "<@&1> bench: {title} — {url}"

[templates.dj]
body = "DJ set: {url}"
targets = ["bluesky", "discord-other"]
`

func TestParse(t *testing.T) {
	c, err := Parse(good, kinds)
	if err != nil {
		t.Fatal(err)
	}
	if c.Targets["discord-tns"].Mentions[0] != "roles" || c.Templates["bench"].Override["discord-tns"].Body == "" {
		t.Errorf("decoded wrong: %+v", c)
	}
	name, tp, err := c.Template("")
	if err != nil || name != "bench" || tp.Body == "" {
		t.Errorf("default template = %q %v", name, err)
	}
	got, _ := c.Recipients(tp, nil)
	if !reflect.DeepEqual(got, []string{"bluesky", "discord-tns"}) {
		t.Errorf("recipients = %v", got)
	}
	_, dj, _ := c.Template("dj")
	got, _ = c.Recipients(dj, nil)
	if !reflect.DeepEqual(got, []string{"bluesky"}) {
		t.Errorf("dj recipients = %v (disabled target must drop out)", got)
	}
	if _, err := c.Recipients(tp, []string{"discord-other"}); err == nil {
		t.Error("asking for a disabled target by name should fail")
	}
	if _, err := c.Recipients(tp, []string{"nope"}); err == nil {
		t.Error("asking for an unknown target should fail")
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"unknown key":        "[targets.a]\nkind = \"discord\"\nwebhook = \"x\"\n",
		"unknown kind":       "[targets.a]\nkind = \"myspace\"\n",
		"bad id":             "[targets.A]\nkind = \"discord\"\n",
		"bad mention":        "[targets.a]\nkind = \"discord\"\nmentions = [\"here\"]\n",
		"bluesky no handle":  "[targets.a]\nkind = \"bluesky\"\n",
		"youtube no client":  "[targets.a]\nkind = \"youtube\"\n",
		"twitch no client":   "[targets.a]\nkind = \"twitch\"\n",
		"twitch bad color":   "[targets.a]\nkind = \"twitch\"\nclient_id = \"x\"\ncolor = \"red\"\n",
		"twitch bad mode":    "[targets.a]\nkind = \"twitch\"\nclient_id = \"x\"\nmessage = \"whisper\"\n",
		"threads no client":  "[targets.a]\nkind = \"threads\"\n",
		"facebook no config": "[targets.a]\nkind = \"facebook\"\nclient_id = \"x\"\n",
		"instagram no image": "[targets.a]\nkind = \"instagram\"\nclient_id = \"x\"\nconfig_id = \"y\"\n",
		"bad var":            "[vars]\nTitle = \"x\"\n",
		"empty body":         "[templates.a]\nbody = \" \"\n",
		"unknown target":     "[templates.a]\nbody = \"x\"\ntargets = [\"b\"]\n",
		"unknown override":   "[templates.a]\nbody = \"x\"\n[templates.a.override.b]\nbody = \"y\"\n",
		"unknown default":    "default = \"x\"\n",
	}
	for name, text := range cases {
		if _, err := Parse(text, kinds); err == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
}

func TestExampleParses(t *testing.T) {
	if _, err := Parse(Example, kinds); err != nil {
		t.Fatal(err)
	}
}

func TestLoadMissing(t *testing.T) {
	_, err := Load(t.TempDir(), kinds)
	if !errors.Is(err, ErrNoConfig) {
		t.Fatalf("want ErrNoConfig, got %v", err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, kinds); err != nil {
		t.Fatal(err)
	}
}

func TestDirOverride(t *testing.T) {
	t.Setenv("ANNOUNCER_CONFIG_DIR", "/x/y")
	if d, _ := Dir(); d != "/x/y" {
		t.Errorf("Dir = %q", d)
	}
	t.Setenv("ANNOUNCER_CONFIG_DIR", "")
	if d, _ := Dir(); !strings.HasSuffix(d, "announcer") {
		t.Errorf("Dir = %q", d)
	}
}
