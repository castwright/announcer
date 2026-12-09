package template

import (
	"errors"
	"reflect"
	"testing"
)

func TestRender(t *testing.T) {
	vars := map[string]string{"title": "Fixing a 2019 MacBook", "url": "https://twitch.tv/iammrcupp", "game_2": "Science"}
	cases := []struct{ in, want string }{
		{"Live: {title} {url}", "Live: Fixing a 2019 MacBook https://twitch.tv/iammrcupp"},
		{"{{title}} is literal", "{title} is literal"},
		{"}} and {{", "} and {"},
		{"<@&1234> {title}", "<@&1234> Fixing a 2019 MacBook"},
		{"{ title } {Title} {1x} {", "{ title } {Title} {1x} {"},
		{"{game_2}", "Science"},
		{"no vars", "no vars"},
		{"", ""},
		{"émoji 🔧 {title}", "émoji 🔧 Fixing a 2019 MacBook"},
	}
	for _, c := range cases {
		got, err := Render(c.in, vars)
		if err != nil || got != c.want {
			t.Errorf("Render(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestRenderMissing(t *testing.T) {
	got, err := Render("Live: {title} {game} {title} {url}", map[string]string{"url": "u", "game": ""})
	var m *MissingError
	if !errors.As(err, &m) {
		t.Fatalf("want MissingError, got %v", err)
	}
	if !reflect.DeepEqual(m.Names, []string{"game", "title"}) {
		t.Errorf("names = %v", m.Names)
	}
	if got != "Live: {title} {game} {title} u" {
		t.Errorf("text = %q", got)
	}
	if err.Error() != "no value for {game}, {title}" {
		t.Errorf("message = %q", err.Error())
	}
}

func TestNames(t *testing.T) {
	got := Names("{url} {{title}} {title} {url} {x_1}")
	if !reflect.DeepEqual(got, []string{"url", "title", "x_1"}) {
		t.Errorf("Names = %v", got)
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{"title": true, "x_1": true, "": false, "1x": false, "Title": false, "a-b": false, "_a": false} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) != %v", name, want)
		}
	}
}
