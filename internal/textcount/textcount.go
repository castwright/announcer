// Package textcount measures text the way each platform does. Platforms
// don't agree on what a character is: Bluesky counts graphemes, Discord
// counts what a JavaScript string's length says (UTF-16 code units),
// Mastodon swaps every URL for a fixed 23, and byte caps count UTF-8.
package textcount

import (
	"regexp"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Graphemes is the number of user-perceived characters: 🔧 is 1, and so is
// a flag or a family emoji.
func Graphemes(s string) int {
	return uniseg.GraphemeClusterCount(s)
}

// UTF16 is the number of UTF-16 code units, which is what a JavaScript
// string's length counts. 🔧 is 2.
func UTF16(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// Runes is the number of Unicode code points.
func Runes(s string) int {
	return utf8.RuneCountInString(s)
}

// Bytes is the length in UTF-8.
func Bytes(s string) int {
	return len(s)
}

// URL finds http and https links the way a reader would see them: up to the
// next whitespace, without trailing punctuation that ends a sentence.
var URL = regexp.MustCompile(`https?://[^\s<>"]+[^\s<>".,;:!?)\]'}]`)

// Span is a byte range in a string.
type Span struct {
	Start, End int
}

// URLs lists the links in s as byte ranges.
func URLs(s string) []Span {
	var out []Span
	for _, m := range URL.FindAllStringIndex(s, -1) {
		out = append(out, Span{m[0], m[1]})
	}
	return out
}

// Hashtag finds #tags: a # at the start or after whitespace, then letters,
// digits or underscores, at least one of them not a digit.
var Hashtag = regexp.MustCompile(`(?:^|\s)(#[\p{L}\p{M}\p{N}_]*[\p{L}\p{M}_][\p{L}\p{M}\p{N}_]*)`)

// Hashtags lists the #tags in s as byte ranges, # included.
func Hashtags(s string) []Span {
	var out []Span
	for _, m := range Hashtag.FindAllStringSubmatchIndex(s, -1) {
		out = append(out, Span{m[2], m[3]})
	}
	return out
}

// RunesWithURLsAs counts code points, with every link counted as perURL
// instead of its own length. That's Mastodon's rule (23).
func RunesWithURLsAs(s string, perURL int) int {
	n := Runes(s)
	for _, u := range URLs(s) {
		n += perURL - Runes(s[u.Start:u.End])
	}
	return n
}
