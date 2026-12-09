package textcount

import (
	"reflect"
	"testing"
)

func TestCounts(t *testing.T) {
	cases := []struct {
		s                              string
		graphemes, utf16, runes, bytes int
	}{
		{"hello", 5, 5, 5, 5},
		{"é", 1, 1, 1, 2},
		{"é", 1, 2, 2, 3},
		{"🔧", 1, 2, 1, 4},
		{"🇨🇦", 1, 4, 2, 8},
		{"👩‍🔧", 1, 5, 3, 11},
		{"", 0, 0, 0, 0},
	}
	for _, c := range cases {
		if g := Graphemes(c.s); g != c.graphemes {
			t.Errorf("Graphemes(%q) = %d, want %d", c.s, g, c.graphemes)
		}
		if u := UTF16(c.s); u != c.utf16 {
			t.Errorf("UTF16(%q) = %d, want %d", c.s, u, c.utf16)
		}
		if r := Runes(c.s); r != c.runes {
			t.Errorf("Runes(%q) = %d, want %d", c.s, r, c.runes)
		}
		if b := Bytes(c.s); b != c.bytes {
			t.Errorf("Bytes(%q) = %d, want %d", c.s, b, c.bytes)
		}
	}
}

func TestURLs(t *testing.T) {
	s := "Live now: https://twitch.tv/iammrcupp. Also (https://youtube.com/@x/live) and http://a.b/c?d=e!"
	var got []string
	for _, u := range URLs(s) {
		got = append(got, s[u.Start:u.End])
	}
	want := []string{"https://twitch.tv/iammrcupp", "https://youtube.com/@x/live", "http://a.b/c?d=e"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("URLs = %q, want %q", got, want)
	}
}

func TestHashtags(t *testing.T) {
	s := "#repair live: board#notatag #2019 #MacBook_Pro, #électronique"
	var got []string
	for _, h := range Hashtags(s) {
		got = append(got, s[h.Start:h.End])
	}
	want := []string{"#repair", "#MacBook_Pro", "#électronique"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Hashtags = %q, want %q", got, want)
	}
}

func TestRunesWithURLsAs(t *testing.T) {
	s := "Live https://twitch.tv/iammrcupp/with/a/very/long/path"
	if n := RunesWithURLsAs(s, 23); n != 5+23 {
		t.Errorf("got %d, want 28", n)
	}
}
