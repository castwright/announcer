// Package template fills `{name}` variables into an announcement.
//
// The syntax is deliberately small: `{name}` is a variable when name is
// lower-case letters, digits and underscores, starting with a letter.
// `{{` and `}}` are a literal brace. Any other brace is left as written, so
// Discord's `<@&123>` and a stray `{ }` survive untouched.
//
// A variable with no value is an error, never an empty string: a go-live post
// that reads "Live now: " is worse than a red box in the preview.
package template

import (
	"fmt"
	"sort"
	"strings"
)

// MissingError lists the variables a body uses that have no value.
type MissingError struct {
	Names []string
}

func (e *MissingError) Error() string {
	return "no value for " + strings.Join(wrap(e.Names), ", ")
}

func wrap(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "{" + n + "}"
	}
	return out
}

// Render fills body's variables from vars. On a *MissingError it still
// returns the text with the missing variables left as written, so a preview
// can show where they are.
func Render(body string, vars map[string]string) (string, error) {
	var b strings.Builder
	missing := map[string]bool{}
	for i := 0; i < len(body); {
		c := body[i]
		switch {
		case c == '{' && i+1 < len(body) && body[i+1] == '{':
			b.WriteByte('{')
			i += 2
		case c == '}' && i+1 < len(body) && body[i+1] == '}':
			b.WriteByte('}')
			i += 2
		case c == '{':
			name, ok := varAt(body, i)
			if !ok {
				b.WriteByte(c)
				i++
				continue
			}
			if v, set := vars[name]; set && v != "" {
				b.WriteString(v)
			} else {
				missing[name] = true
				b.WriteString("{" + name + "}")
			}
			i += len(name) + 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for n := range missing {
			names = append(names, n)
		}
		sort.Strings(names)
		return b.String(), &MissingError{Names: names}
	}
	return b.String(), nil
}

// Names lists the variables body uses, in order of first use.
func Names(body string) []string {
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(body); i++ {
		if body[i] == '{' && i+1 < len(body) && body[i+1] == '{' {
			i++
			continue
		}
		if body[i] != '{' {
			continue
		}
		if name, ok := varAt(body, i); ok && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// varAt reads a variable name starting at the '{' at i.
func varAt(s string, i int) (string, bool) {
	j := i + 1
	for j < len(s) && isNameByte(s[j], j == i+1) {
		j++
	}
	if j == i+1 || j >= len(s) || s[j] != '}' {
		return "", false
	}
	return s[i+1 : j], true
}

func isNameByte(c byte, first bool) bool {
	if c >= 'a' && c <= 'z' {
		return true
	}
	if first {
		return false
	}
	return c == '_' || (c >= '0' && c <= '9')
}

// ValidName reports whether name can be used as `{name}`.
func ValidName(name string) bool {
	_, ok := varAt("{"+name+"}", 0)
	return ok
}

// Check returns an error naming any variable in body that vars can't fill.
func Check(body string, vars map[string]string) error {
	_, err := Render(body, vars)
	if err != nil {
		return fmt.Errorf("template: %w", err)
	}
	return nil
}
