# gh-contrib-tuis

A terminal dashboard for GitHub contribution activity. It opens on a team
summary — everyone you follow, ranked by how much they have been doing — and
drills into one person's history: their totals, a contribution calendar, which
repositories the work went to, and the individual commits, pull requests, issues
and reviews behind the numbers.

It works against github.com and against GitHub Enterprise Server.

<img src="docs/images/dashboard.svg" alt="The team dashboard: a row per person with their totals and a minified
contribution calendar, ranked by contributions" width="100%">

Pressing enter on a row opens that person's history — their totals, a
contribution calendar, where the work went, and the contributions themselves:

<img src="docs/images/details.svg" alt="The details screen: summary, contribution calendar, a bar chart of
repositories, and the list of contributions" width="100%">

`alt+r` switches the repository breakdown from ranked bars to a single row
divided by share:

<img src="docs/images/details-tiles.svg" alt="The repositories panel in tiles mode: one row divided by share, with
the repository names beneath" width="100%">

## Why not the contributions API

GitHub's `contributionsCollection` ignores activity in private and internal
repositories, and on Enterprise Server it does not report the omission — the
count simply comes back small. One user with 237 contributions on their profile
reported 3 through that endpoint, because every repository they work in is
private.

This tool assembles history from the search APIs instead, which honour whatever
the token can actually read. A `repo`-scoped token sees the real history.

Search has a blind spot of its own: `/search/commits` indexes a repository's
default branch and nothing else, so work pushed to a feature branch and not yet
merged is missing entirely — one user here showed **0 commits** for a month in
which they had made **5**, all on branches. So the commits are gathered twice:
from commit search, and by walking the branches of repositories pushed to
inside the window. A commit found only on a branch is counted like any other
and shown as `owner/repo@branch`, so unmerged work is visible as unmerged.

## Requirements

- A GitHub token with the `repo` scope, and `read:org` if you want
  organization-wide autocomplete
- Optional: the [`gh` CLI](https://cli.github.com), which the app will borrow a
  token and a hostname from
- Against a private GitHub Enterprise Server: the internal VPN, which the
  host is only reachable from
- Go 1.25 or newer, only to build from source

## Install

With Homebrew, on macOS or Linux:

```sh
brew install grocky/tap/gh-contrib-tui
```

With Go:

```sh
go install github.com/grocky/gh-contrib-tui/cmd/gh-contrib-tui@latest
```

Or download an archive for your platform from the
[releases page](https://github.com/grocky/gh-contrib-tui/releases), check it, and
put `gh-contrib-tui` on your `PATH`:

```sh
gh attestation verify gh-contrib-tui_*.tar.gz --repo grocky/gh-contrib-tui
```

On Linux, the same page has packages that install `gh-contrib-tui` to
`/usr/bin`, and that your package manager can remove again later:

```sh
sudo apt install ./gh-contrib-tui_<version>_linux_amd64.deb   # Debian, Ubuntu
sudo dnf install ./gh-contrib-tui_<version>_linux_amd64.rpm   # Fedora, RHEL
sudo apk add --allow-untrusted ./gh-contrib-tui_<version>_linux_amd64.apk   # Alpine
```

They don't update themselves; install the next release's package over them.
Opening links uses `xdg-open` and copying uses `xclip` or `wl-copy`, which
are suggested but not required.

The macOS binaries are not notarized. If you downloaded one in a browser,
Gatekeeper will refuse to open it until you clear the quarantine flag:

```sh
xattr -d com.apple.quarantine ./gh-contrib-tui
```

Windows archives are published but untested.

`gh-contrib-tui --version` reports which build you have.

From a checkout:

```sh
make build   # writes bin/gh-contrib-tui (and the screenshot tools)
make run     # or run it straight from the source tree
```

## Authentication

Tokens are tried in order, and the first that authenticates wins:

1. `GITHUB_TOKEN`
2. `GH_TOKEN`
3. `gh auth token`

If a request comes back unauthorized, the next candidate is tried before giving
up, so a stale environment variable does not block a working `gh` login.

The host is resolved from `GITHUB_HOSTNAME`, then `GH_HOST`, then `gh auth
status`, falling back to github.com.

### GitHub Enterprise Server

`github.example.com` is only reachable from the internal network, so you
must be on the VPN for anything to work — the app, `gh`, and `git` alike. Off
the VPN the host does not resolve or the connection times out, and the failure
looks like a dead network rather than a bad token: `dial tcp: lookup
github.example.com: no such host`, or a fetch that hangs and then errors.
Connect first, then re-check the token.

### When authentication does not work

Start by asking what token you have and what it is allowed to do:

```sh
gh auth status              # which host, which account, which scopes
```

That reads the `gh` login only. To ask the same of whatever token the app would
actually pick up, send it at the API and read the scopes off the response
headers — GitHub reports them on every authenticated REST request:

```sh
curl -sI -H "Authorization: Bearer $GITHUB_TOKEN" \
  https://github.example.com/api/v3/user | grep -i x-oauth-scopes
```

Use `https://api.github.com/user` for github.com. `X-OAuth-Scopes` lists what
the token carries; a `200` with an empty list means the token authenticates but
grants nothing — expect empty results rather than errors. Fine-grained personal
access tokens and GitHub App tokens have no scopes at all and always report an
empty header; their permissions are only visible on the token's own settings
page.

| Symptom | Likely cause |
| --- | --- |
| `... failed for all token sources; refresh credentials` | every candidate token is expired or revoked — `gh auth login`, or replace `GITHUB_TOKEN` |
| Authenticates, but everyone shows 0 contributions | the token is missing `repo`, so private and internal repositories are invisible |
| Adding someone autocompletes nothing | the token is missing `read:org` |
| A stale `GITHUB_TOKEN` seems to be winning | it is tried first; `unset GITHUB_TOKEN GH_TOKEN` to fall through to `gh` |
| Requests hang or the host will not resolve | not on the VPN (Enterprise Server only) |

`alt+L` opens the log pane, which names the token source it tried and a
fingerprint of the token itself — first and last four characters and its length,
never the whole thing — so you can tell which credential a failure belongs to.

## Using it

The app opens on the **dashboard**: one row per person on your team, showing
their totals and a minified contribution calendar, ranked by contributions.
Pressing enter on a row opens the **details** screen for that person.

| Key | Where | What |
| --- | --- | --- |
| `enter` | dashboard | open the selected person's details |
| `a` | dashboard | add someone to the team |
| `x` | dashboard | remove the selected person |
| `esc` | details | back to the dashboard |
| `alt+r` | details | switch the repository chart between bars and tiles |
| `ctrl+r` | both | refetch — everyone on the dashboard, this person on details |
| `/` | both | filter the list |
| `enter` | details | open the selected contribution in a browser |
| `ctrl+y` | details | copy the selected contribution's URL |
| `tab` | both | move between the fields and the list |
| `ctrl+u` | both | reload the user directory from GitHub |
| `alt+L` | both | show the log pane |
| `ctrl+c` | both | quit |

Adding someone autocompletes against every member of your organizations,
matching on login or display name. Accounts that only appear through team
membership — suspended or departed people — are listed and marked, because a
departed teammate is often exactly who you want to look up. See
[docs/design/user-suggestions.md](docs/design/user-suggestions.md).

### In the browser

```sh
gh-contrib-tui --web
```

serves the same dashboard and details as web pages on a local address and
opens your default browser on them once the server is ready. The details page
also shows the person's profile picture. Press `ctrl+c` in the terminal to stop
the server.

Add someone with the field above the team. It suggests from the user
directory the terminal app collects (`ctrl+u` there refreshes it), and takes
any login, as the terminal does. `×` on a row removes that person. **Refresh
all** refetches everyone past the cache, and **refresh** on a details page does
the same for one person.

Whatever is not already cached is fetched after the page opens, and the page
shows each fetch as it goes: which search it is on, which repository's branches
it is scanning, and any wait for GitHub's rate limit to lift. Rows swap in as
their fetches finish; a details page reloads when its fetch is done. A fetch
carries on even if you click away, and two pages asking for the same person
and dates share one fetch.

### Rate limits

GitHub allows 30 searches a minute, returns at most 1,000 results for any one
search, and refuses bursts it judges excessive (its "secondary" limits). So the
app spaces its searches two seconds apart, across everyone being fetched at
once; splits a commit search with more than 1,000 results into smaller date
ranges until each can be read whole; and when GitHub does refuse a request,
waits as long as GitHub asks (or a minute, then two) before trying again. A long
range fetches slowly rather than failing.

If GitHub is still refusing after that, the report is shown with what it is
missing and marked incomplete, and is not cached, so the next look fetches
again rather than serving the gap for an hour.

Both front ends share the team file, the report cache and the directory, so a
change in one shows up in the other, and whichever ran last leaves the other
with warm numbers. Dates go in the `From` and `To` fields at the top of each
page, written the same way as in the terminal.

The server listens on `127.0.0.1` only, on a port chosen at launch, and answers
only requests addressed to that host and port. Changes to the team are accepted
only from its own pages, never from a form on another site. If no browser opens, the
address is printed in the terminal.

### Dates

The dashboard summarizes the trailing 30 days, details the trailing 3 months.
The `From` and `To` placeholders always spell out the window an empty field
resolves to.

Dates may name a day, a month, or a year, with either separator. A partial date
names a period, and the two ends of the window take opposite ends of it:

| Typed | Resolves to |
| --- | --- |
| `2026-05-04` | that day |
| `2026-05` in `From` | 2026-05-01 |
| `2026-05` in `To` | 2026-05-31 |
| `2026/05` | the same, slashes and dashes are interchangeable |
| `2025` in `To` | 2025-12-31 |

## Where it keeps things

Everything is scoped by host, so github.com and an Enterprise deployment never
share a team or a cached report.

| What | Where | Lifetime |
| --- | --- | --- |
| Your team | `<config>/gh-contrib/team-<host>.json` | until you change it |
| Contribution reports | `<cache>/gh-contrib/reports-<host>.json` | 1 hour |
| User directory | `<cache>/gh-contrib/directory-<host>.json` | 24 hours |

`<config>` is `$XDG_CONFIG_HOME` and `<cache>` is `$XDG_CACHE_HOME` when they
are set to absolute paths, on macOS as well as Linux. Otherwise they are your
platform's own: `~/.config` and `~/.cache` on Linux, `~/Library/Application
Support` and `~/Library/Caches` on macOS.

If you set `XDG_CONFIG_HOME` after a team was saved under `~/Library/Application
Support`, the next launch copies it into the new location. The original is left
where it was.

The team file is written indented and is meant to be edited by hand. The two
caches are disposable: delete them and the next launch refetches.

Reports paint from cache first and refresh behind what is already on screen, so
a launch shows numbers immediately rather than a screen of spinners. `ctrl+r`
goes past the cache whatever its age.

## Environment

| Variable | Effect |
| --- | --- |
| `GITHUB_TOKEN`, `GH_TOKEN` | API tokens, tried before the `gh` CLI |
| `GITHUB_HOSTNAME`, `GH_HOST` | which GitHub to talk to |
| `GH_USER` | open straight to this person's details, skipping the dashboard (also with `--web`) |

## Layout of the source

```
cmd/gh-contrib-tui   the binary: wires a client, the stores, and a front end
cmd/ansi2svg             turns a captured terminal frame into an SVG
cmd/screenshots          renders the README's frames and converts them
internal/contrib         the domain — reports, events, calendars, date ranges.
                         No GitHub client, no terminal.
internal/ghapi           GitHub GraphQL and REST, and the credential fallback
internal/ui              the bubbletea model, its two screens, and lipgloss
internal/web             the same two screens as HTML pages, for --web
internal/auth            token discovery
internal/config          which GitHub deployment, and its endpoints
internal/teamconfig      the team roster, in the config directory
internal/reportcache     contribution reports, in the cache directory
internal/directorycache  the user directory, in the cache directory
internal/platform        opening a browser and the clipboard, per OS
internal/userdirs        the config and cache base dirs, XDG first
internal/logging         the logger the pane reads from, and its plain
                         stderr counterpart for --web
internal/ansisvg         the ANSI-to-SVG conversion behind both commands
```

The domain package knows nothing about GitHub or the terminal, and both front
ends reach GitHub only through an interface each defines itself, so both are testable
without a network.

## Development

```sh
make test        # the suite
make test-race   # with the race detector
make audit       # goimports, go vet, staticcheck, race tests, go mod verify
make help        # everything else
```

### Releasing

A pushed `v*` tag is the whole release. CI reruns the audit, GoReleaser publishes
the archives and `checksums.txt` with a provenance attestation, the Homebrew tap
formula is bumped, and the Go proxy is warmed for `go install`.

The release notes are the version's section of [CHANGELOG.md](CHANGELOG.md), not
a list of commits. Each change someone using the app would notice adds a line
under **Unreleased** in the same commit — what it lets them do, not how it was
built — and `make release` turns that section into the release:

```sh
make snapshot                              # dry run: every archive into dist/
make release VERSION=v0.2.0                # check, audit, record, tag and push
make release-notes VERSION=v0.2.0          # print what a release's notes say
```

`make release` refuses to run with nothing under Unreleased. Otherwise it renames
that section to the version and today's date, commits it, and tags and pushes
that commit.

The tap bump needs a `HOMEBREW_TAP_TOKEN` secret that can push to
`grocky/homebrew-tap`.

Tests are written before the code they cover, and cover the fallbacks as well as
the happy path — narrow terminals, missing scopes, corrupt caches, and slow
answers arriving after the user has moved on.

### The screenshots

They are the real screens rather than mockups, and they regenerate with one
command:

```sh
make screenshots                       # writes docs/images/*.svg
go run ./cmd/screenshots -ansi /tmp/f  # keeps the captured frames too
```

That command owns the sample team and their histories, renders each frame
through the UI itself, and converts it. Two runs produce identical files.

The conversion is ours rather than a library's, which is worth explaining. These
frames are an unusual input: a dense grid of box-drawing and block characters
where a general converter has to typeset what is really geometry, and then the
output only lines up if the reader's font agrees with the grid. `cmd/ansi2svg`
draws them instead — blocks are rectangles, borders are stroked paths — so
nothing depends on a font being installed or embedded, and gaps of two or more
spaces become position rather than text, since a renderer collapses those and
the calendar's month labels would bunch up against its left edge.

[wader/ansisvg](https://github.com/wader/ansisvg) was measured against it on
these same frames. Its `--grid` mode drew the panel borders as broken dashes
unless a font was embedded, which took one image from 113 KB to 3.3 MB, and
positioning every character on the grid left visible gaps inside words. It is a
good tool for ordinary coloured output; a full-screen TUI frame is not that.

`cmd/ansi2svg` remains for converting a frame captured some other way:

```sh
some-program-that-prints-a-frame | go run ./cmd/ansi2svg -o out.svg
```

## Also in this repo

`scripts/github-contrib` is the shell script this started as: one `gh api
graphql` call against `contributionsCollection`. It is kept for reference, and
is subject to the under-counting described above.
