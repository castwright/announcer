// announcer sends one go-live message to every platform at once.
//
// See README.md, or `announcer help`.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"time"

	"golang.org/x/term"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/platform/bluesky"
	"github.com/castwright/announcer/internal/platform/discord"
	"github.com/castwright/announcer/internal/platform/meta"
	"github.com/castwright/announcer/internal/platform/twitch"
	"github.com/castwright/announcer/internal/platform/youtube"
	"github.com/castwright/announcer/internal/secrets"
)

// version is set at release time with -ldflags "-X main.version=…".
var version = "dev"

// kinds are the platforms this build can send to.
var kinds = map[string]platform.Kind{
	discord.Kind.Name: discord.Kind,
	bluesky.Kind.Name: bluesky.Kind,
	twitch.Kind.Name:  twitch.Kind,
	youtube.Kind.Name: youtube.Kind,

	meta.ThreadsKind.Name:   meta.ThreadsKind,
	meta.FacebookKind.Name:  meta.FacebookKind,
	meta.InstagramKind.Name: meta.InstagramKind,
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	env := &Env{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		IsTTY:  term.IsTerminal(int(os.Stdin.Fd())),
		ReadSecret: func() (string, error) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			os.Stderr.WriteString("\n")
			return string(b), err
		},
		Kinds: kinds,
		HTTP:  &http.Client{Timeout: 60 * time.Second},
		Now:   time.Now,
		Secrets: func() (secrets.Store, error) {
			return secrets.NewKeyring()
		},
		ConfigDir: config.Dir,
		Getenv:    os.Getenv,
	}
	os.Exit(run(ctx, os.Args[1:], env))
}
