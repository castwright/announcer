# announcer

[![License: MIT](https://img.shields.io/github/license/castwright/announcer)](LICENSE)
[![Language: Go](https://img.shields.io/badge/language-Go-00ADD8?logo=go&logoColor=white)](https://go.dev/)

Going live means posting "I'm live" in half a dozen places by hand, and by the
third one chat is already asking where the link is. announcer sends one message
to all of them at once, shows you each platform's version before it goes out,
and tells you exactly which posts landed — with a retry for the ones that
didn't.

It's one small executable that runs on your own machine. Secrets live in your
OS keyring, never in a file. Part of [Castwright](https://github.com/castwright),
and it runs as a Castwright plugin too, but it doesn't need Castwright.

## Platforms

| Platform | What it posts | Status |
|---|---|---|
| Discord | A message through a channel webhook. Any number of servers and channels. | ✅ |
| Bluesky | A post with linked URLs, #tags, and a link card | ✅ |
| Twitch | A chat announcement (or a plain chat line), in your channel or one you moderate | ✅ |
| YouTube | A live-chat message while you're live (YouTube has no public API for community posts yet) | ✅ |
| Threads | A text post, with the first link as its preview card | ✅ |
| Facebook | A post on a Page you manage, as the Page (the API can't post to a personal profile) | ✅ |
| Instagram | A picture with a caption, on a professional account linked to a Page | ✅ |

X is out: its API now charges per post, $0.20 for one with a link. TikTok is
out: unaudited apps can only post privately, and only video or photos.

## Install

Grab the archive for your machine from
[Releases](https://github.com/castwright/announcer/releases), unpack it, and put
`announcer` somewhere on your `PATH`.

| System | Archive |
|---|---|
| Linux (x64 / ARM) | `announcer_<version>_linux_amd64.tar.gz` / `_linux_arm64.tar.gz` |
| Windows (x64 / ARM) | `announcer_<version>_windows_amd64.zip` / `_windows_arm64.zip` |
| macOS (Intel / Apple silicon) | `announcer_<version>_darwin_amd64.tar.gz` / `_darwin_arm64.tar.gz` |

macOS builds are signed with a Developer ID and notarized, so they run without a
Gatekeeper prompt. `SHA256SUMS` on each release lists every archive's checksum:
`sha256sum -c SHA256SUMS --ignore-missing` (on macOS,
`shasum -a 256 -c SHA256SUMS --ignore-missing`). The archive also carries the
`castwright-plugin.toml` for [running it under Castwright](#with-castwright).

## Quick start

```bash
announcer init                     # writes an example config.toml and says where
announcer login discord            # paste the channel's webhook URL
announcer login bluesky            # paste an app password, not your account password
announcer targets                  # ✓ for each target that's ready
announcer preview --var title="Fixing a 2019 MacBook"
announcer send    --var title="Fixing a 2019 MacBook"
announcer serve                    # or do all of that in a browser
```

Twitch and YouTube sign in through the browser: `announcer login twitch` shows
a code to enter at twitch.tv/activate, and `announcer login youtube` asks for
your Google OAuth client's secret, then gives you a link to open. Like the
Meta app secrets below, it's asked for once and reused on later logins.

### Meta: Threads, Facebook and Instagram

One app at [developers.facebook.com](https://developers.facebook.com/apps)
covers all three:

1. Create an app with the **Threads**, **Instagram** and **Pages** use cases.
   You're the only person using it, so it stays in development and needs no
   review.
2. Threads: add `threads_basic` and `threads_content_publish`, add
   `https://castwright.github.io/announcer/meta-callback.html` as a redirect
   callback URL, and add
   your Threads profile as a Threads tester. Accept the invite in Threads
   under Settings → Account → Website permissions.
3. Pages and Instagram: add `pages_manage_posts`, then in **Facebook Login
   for Business** add the same redirect URI and make a configuration (user
   access token, with the Page and Instagram permissions). Its ID is the
   target's `config_id`.

`announcer login threads` asks for the Threads app secret; `facebook` and
`instagram` ask for the Meta app secret. Then it gives you a link: open it on
the same computer and allow it, and announcer takes it from there.

It asks for an app secret once. The secret is kept in the keyring with the
sign-in, and a later login reuses it: the same target's, or another target's
on the same app (same `client_id`; Facebook and Instagram count as one Meta
app). `announcer login --new-secret <target>` asks again, for when you reset it.

Meta only redirects to https, and announcer only listens on plain http on
your computer. So the redirect is a static page
([docs/meta-callback.html](docs/meta-callback.html), on GitHub Pages) that
forwards your browser to `http://127.0.0.1:<port>/callback/meta`, where
`announcer login` is waiting. The port is the first part of the `state`, and
the page won't send you anywhere but 127.0.0.1. The code passes through that
page's address, so it's in GitHub's request logs. It works once, for a few
minutes, and only with your app secret.

Signing in from a browser on another computer? Set
`redirect_uri = "https://localhost:7467/callback/meta"` on the target and add
that to the app too. The browser then lands on a page that doesn't load; copy
its address and paste it into announcer.

A Threads sign-in lasts 60 days. announcer renews it on its own once it's a
day old and when fewer than 45 days are left, so a send or an `announcer targets`
now and then keeps it alive. Facebook and Instagram keep a Page token, which
doesn't run out. Changing your Facebook password or removing the app does
kill it.

Instagram won't post text alone. Set `image_url` on the target; it takes
`{vars}` like a template does, so in Castwright
`https://i.ytimg.com/vi/{youtube_id}/maxresdefault_live.jpg` posts the live
thumbnail. Links in a caption aren't clickable, so give Instagram its own
body that says "link in bio".

## The web UI

`announcer serve` prints a link to a page on this computer. Pick a template,
fill in the blanks, tick the targets, and preview: you get one card per
platform with its count and any problems, and you can edit a single card to
change just that platform's text. Send stays off until the preview matches what
you're about to send. Results show which posts landed, with a retry button for
the ones that didn't, and the last 20 sends are underneath.

The page only listens on loopback. The printed link carries a one-run token
that becomes a cookie, so other pages in your browser can't send through it.

## With Castwright

announcer can run as a [Castwright](https://github.com/castwright/castwright)
plugin. Going live gets the Announce dock ready, with the stream's title,
category and stream type filled in. It still waits for you to tap it. A
Stream Deck key can call `announce.send` instead.

You need the engine first. Each [Castwright release](https://github.com/castwright/castwright/releases)
has a `.deb` for Ubuntu and a macOS tarball; the engine's README covers
[installing them](https://github.com/castwright/castwright#install).

To install it, put the release archive's files in
`<config>/castwright/plugins/announcer/` (`~/.config` on Linux,
`~/Library/Application Support` on macOS, `%APPDATA%` on Windows), then enable
announcer in the booth's plugin manager. It asks for three permissions:

- `state:read`, to see when you go live and what the stream is called
- `docks:provide`, for the dock
- `actions:provide`, for `announce.send` and `announce.retry`

The engine starts it, and the dock is at `plugin://announcer/dock`. To run it
yourself against an engine that's already up, make it a token in the plugin
manager, save the token to a file, and run:

```bash
announcer --castwright --castwright-token-file ~/.config/announcer/castwright-token
```

What the engine adds to your templates:

| Variable | From |
|---|---|
| `{title}` | the stream title (Twitch's, else the YouTube broadcast's) |
| `{game}` | the Twitch category |
| `{stream_type}` | the active stream type's name |
| `{youtube_id}` | that broadcast's video ID, for a thumbnail address |
| `{youtube_url}` | the watch link for the broadcast this go-live uses |

A template named for the stream type wins: with stream type `BENCH`, the
`bench` template is picked. Otherwise it uses `default`.

Each go-live gets one announcement. announcer remembers it in
`castwright.json`, beside `config.toml`. A second tap, a second key press or a
restart is refused until the next go-live, unless you ask for it again: the
dock asks first, and the action takes `force: true`. `announce.send` also
refuses while you're off air. announcer only reads the title and category,
never changes them: the engine owns those.

`announce.send` answers as soon as the send starts, because an action only
gets five seconds. The dock shows how each target did. `announce.retry`
resends to the targets that failed. A target whose result is unknown is left
alone unless the call says `unknown: true`, because it may already have
posted.

## Config

`config.toml` lives in your OS's config folder (`~/Library/Application
Support/announcer` on macOS, `~/.config/announcer` on Linux,
`%APPDATA%\announcer` on Windows), or wherever `ANNOUNCER_CONFIG_DIR` points.

```toml
default = "bench"

[vars]
url = "https://twitch.tv/yourname"

[targets.discord-tns]
kind = "discord"
mentions = ["roles"]          # let <@&role-id> in a message ping that role

[targets.discord-friends]
kind = "discord"

[targets.bluesky]
kind = "bluesky"
handle = "yourname.bsky.social"
langs = ["en"]

[targets.threads]
kind = "threads"
client_id = "2219…"           # the Threads app ID

[targets.instagram]
kind = "instagram"
client_id = "1817…"           # the Meta app ID
config_id = "1903…"           # the Facebook Login for Business configuration
page = "Your Page"            # the Page the Instagram account is linked to
image_url = "https://i.ytimg.com/vi/{youtube_id}/maxresdefault_live.jpg"

[templates.bench]
body = "Live on the bench: {title} — {url}"

[templates.bench.override.instagram]
body = "Live on the bench: {title}. Link in bio."

[templates.bench.override.discord-tns]
body = "<@&123456789012345678> bench is live: {title} — {url}"

[templates.dj]
body = "DJ set, now: {url}"
targets = ["discord-friends", "bluesky"]
```

- A **target** is one account on one platform. Two Discord channels are two
  targets.
- `{name}` in a template is a variable: from `[vars]`, from `--var name=value`,
  or `{platform}` (the target's kind). `{{` and `}}` are literal braces.
- A variable with no value blocks the send for that target. You'll never post
  "Live now: " with a hole in it.
- Each target can override the body. That's how Instagram gets "link in bio"
  and Discord gets a role ping.
- Pings are opt-in. A Discord target pings nobody unless its `mentions` (or
  the override's) say so.

## Sending, and when it doesn't all land

`announcer send` prints each target's text with its length against that
platform's limit, asks before sending, then reports each target:

```text
✓ discord-tns          https://discord.com/channels/…
✗ bluesky              HTTP 502: UpstreamFailure
? discord-friends      no answer (context deadline exceeded). It may have posted: check before retrying with --unknown

Send 20261208T183012Z-3f9a. Not sent: bluesky, discord-friends. `announcer retry 20261208T183012Z-3f9a` tries again.
```

- **✓ sent**, **✗ failed** (the platform said no, so retrying is safe), **?
  unknown** (the request went out and no answer came back, so it may have
  posted), **- skipped** (blocked in the preview).
- `announcer retry` resends only the failed ones. `--unknown` adds the
  unknown ones once you've checked. Bluesky checks for you: a retried post that
  already landed isn't posted twice.
- Over a platform's limit blocks that target. Nothing is ever cut short.
- Exit code 0 means everything went out, 2 means some didn't, and 1 means
  nothing did. Every send is in `history.jsonl` beside the config, without
  secrets.

`--yes` skips the question, for scripts. Without a terminal, announcer won't
send unless you pass it.

## Secrets

`announcer login <target>` asks for the secret with typing hidden, checks it
with the platform, and stores it in the OS keyring: Keychain, Secret Service or
Credential Manager. It's under the service `announcer`, one entry per target.
Nothing secret goes in `config.toml`, `history.jsonl` or the output.
`ANNOUNCER_KEYRING_SERVICE` moves everything to another service, which is handy
for testing.

What announcer stores, what it sends and how to remove it:
[docs/PRIVACY.md](docs/PRIVACY.md).

## Building

```bash
go build .
go test -race ./...
```

Go 1.27, no cgo. Tests never touch a real platform or your real keyring.
`go build -tags nocastwright .` leaves Castwright mode out.

## Licence

MIT. See [LICENSE](LICENSE).
