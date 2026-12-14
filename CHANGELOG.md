# Changelog

What changed in each release, written for the people using it. Every change
that someone using the app would notice adds a line under **Unreleased** in the
same commit; `make release` turns that section into the release's notes.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [v0.2.0] - 2026-12-14

### Added

- `--web` serves the dashboard and details pages in your browser and opens it
  once the server is ready. Details pages show the person's profile picture.
- The web dashboard can add and remove teammates, suggesting from the user
  directory, and refetch everyone, or one person, past the cache.
- Every fetch shows its progress live in the web pages and in the server's
  log: the search it is on, the repository it is scanning, and any wait for a
  rate limit to lift.

### Changed

- Searches are paced to GitHub's limit of 30 a minute, and a rate-limited
  request waits as long as GitHub asks before trying again, so a long date
  range fetches slowly instead of failing.
- A commit search with more than 1,000 results is split into smaller date
  ranges, so a year of commits is counted in full rather than stopping at the
  first 1,000.

### Fixed

- A fetch that is cancelled or times out no longer caches a report with no
  commits in it.
- A report missing a source because of a rate limit is marked incomplete and
  is not cached, so the gap is not served for the next hour.
- A search that stops short now says so on the report instead of only in the
  log.

## [v0.1.1] - 2026-11-18

### Added

- `.deb`, `.rpm` and `.apk` packages with each release, so Linux users can
  install and remove the app with their package manager.

## [v0.1.0] - 2026-11-18

The first release.

### Added

- A team dashboard: everyone on your team, ranked by contributions, with their
  totals and a contribution calendar, painted from a cache and refreshed
  behind it.
- A details screen for one person: totals, a contribution calendar, the
  repositories their work went to as bars or tiles, and every commit, pull
  request, issue and review, each openable in a browser.
- History assembled from the search APIs rather than the contributions API, so
  work in private and internal repositories is counted, and commits that only
  exist on unmerged branches are found and labelled with their branch.
- Adding teammates with autocomplete across every member of your
  organizations, including suspended and departed accounts.
- Dates that name a day, a month or a year, in either separator.
- github.com and GitHub Enterprise Server, with tokens from `GITHUB_TOKEN`,
  `GH_TOKEN` or the `gh` CLI, falling back to the next when one is rejected.
- Install from Homebrew, `go install`, or signed release archives for Linux,
  macOS and Windows; `--version` reports the build.
