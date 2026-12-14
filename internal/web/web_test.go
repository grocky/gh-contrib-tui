package web_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
	"github.com/grocky/gh-contrib-tui/internal/ghapi"
	"github.com/grocky/gh-contrib-tui/internal/logging"
	"github.com/grocky/gh-contrib-tui/internal/reportcache"
	"github.com/grocky/gh-contrib-tui/internal/teamconfig"
	"github.com/grocky/gh-contrib-tui/internal/web"
)

// fakeService answers from a fixed set of reports and records what it was asked.
type fakeService struct {
	mu      sync.Mutex
	reports map[string]*contrib.Report
	errs    map[string]error
	viewer  contrib.Person
	fetched []string
	windows []contrib.Range

	// gate, when set, holds every fetch after its first progress message
	// until the gate is closed.
	gate chan struct{}
}

func (f *fakeService) FetchContributionsReporting(ctx context.Context, login string, window contrib.Range, progress ghapi.Progress) (*contrib.Report, error) {
	f.mu.Lock()
	f.fetched = append(f.fetched, login)
	f.windows = append(f.windows, window)
	gate := f.gate
	f.mu.Unlock()

	progress("searching commits")
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := f.errs[login]; err != nil {
		return nil, err
	}
	if r, ok := f.reports[login]; ok {
		return r, nil
	}
	return nil, ghapi.ErrUserNotFound
}

func (f *fakeService) Viewer(context.Context) (contrib.Person, error) {
	if f.viewer.Login == "" {
		return contrib.Person{}, errors.New("no viewer")
	}
	return f.viewer, nil
}

func (f *fakeService) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fetched)
}

type fakeDirectory struct{ people []contrib.Person }

func (f fakeDirectory) Load() ([]contrib.Person, bool) { return f.people, len(f.people) > 0 }

type fakeTeams struct {
	team  teamconfig.Team
	err   error
	saved *teamconfig.Team
}

func (f *fakeTeams) Load() (teamconfig.Team, error) { return f.team, f.err }
func (f *fakeTeams) Save(team teamconfig.Team) error {
	f.saved = &team
	return nil
}

// fakeCache holds entries by login; the window each lookup asked for is kept so
// tests can check which range a page resolved to.
type fakeCache struct {
	mu      sync.Mutex
	entries map[string]reportcache.Entry
	loads   []contrib.Range
	stored  []string
}

func (f *fakeCache) Load(login string, window contrib.Range) (reportcache.Entry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, window)
	e, ok := f.entries[login]
	return e, ok
}

// Store keeps incomplete reports out, as reportcache does.
func (f *fakeCache) Store(login string, _ contrib.Range, report *contrib.Report) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if report.Incomplete {
		return nil
	}
	f.stored = append(f.stored, login)
	if f.entries == nil {
		f.entries = map[string]reportcache.Entry{}
	}
	f.entries[login] = reportcache.Entry{Report: report, FetchedAt: time.Now(), Fresh: true}
	return nil
}

func day(s string) time.Time {
	t, err := time.Parse(contrib.DateFormat, s)
	if err != nil {
		panic(err)
	}
	return t.Add(10 * time.Hour)
}

func sampleReport(login, name string, events ...contrib.Event) *contrib.Report {
	window := contrib.Range{From: day("2026-07-01"), To: day("2026-07-29")}
	return &contrib.Report{
		Login:      login,
		Name:       name,
		AvatarURL:  "https://avatars.example.com/" + login,
		Collection: contrib.NewCollection(events, window),
	}
}

func busyReport() *contrib.Report {
	return sampleReport("mona", "Mona Lisa",
		contrib.Event{OccurredAt: day("2026-07-02"), Kind: contrib.KindAuthored, Repo: "acme/api",
			Title: "Add pagination", URL: "https://example.com/pr/1", Merged: true},
		contrib.Event{OccurredAt: day("2026-07-03"), Kind: contrib.KindCommit, Repo: "acme/api",
			Title: "Fix <script> escaping", URL: "https://example.com/c/1"},
		contrib.Event{OccurredAt: day("2026-07-04"), Kind: contrib.KindCommit, Repo: "acme/web",
			Title: "Spike", URL: "https://example.com/c/2", Branch: "feature-x"},
		contrib.Event{OccurredAt: day("2026-07-05"), Kind: contrib.KindReviewed, Repo: "acme/web",
			Title: "Review me", URL: "https://example.com/pr/9"},
		contrib.Event{OccurredAt: day("2026-07-06"), Kind: contrib.KindIssue, Repo: "acme/api",
			Title: "It broke", URL: "https://example.com/i/1"},
	)
}

func quietReport() *contrib.Report {
	return sampleReport("hubot", "Hubot",
		contrib.Event{OccurredAt: day("2026-07-02"), Kind: contrib.KindCommit, Repo: "acme/bot",
			Title: "Beep", URL: "https://example.com/c/9"},
	)
}

type fixture struct {
	svc     *fakeService
	teams   *fakeTeams
	cache   *fakeCache
	dir     fakeDirectory
	server  *web.Server
	handler http.Handler
	logs    *logRecorder
}

// logRecorder keeps what the server logs, rendered the way the terminal's
// plain logger would show it.
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) logf(format string, args ...any) {
	var b strings.Builder
	logging.Notable(&b)(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if line := strings.TrimSpace(b.String()); line != "" {
		l.lines = append(l.lines, line)
	}
}

func (l *logRecorder) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		svc: &fakeService{reports: map[string]*contrib.Report{
			"mona":  busyReport(),
			"hubot": quietReport(),
		}},
		teams: &fakeTeams{team: teamconfig.Team{Members: []contrib.Person{
			{Login: "hubot", Name: "Hubot"},
			{Login: "mona", Name: "Mona Lisa"},
		}}},
		cache: &fakeCache{},
		dir: fakeDirectory{people: []contrib.Person{
			{Login: "octo", Name: "Octo Cat", Active: true},
			{Login: "mona", Name: "Mona Lisa", Active: true},
		}},
		logs: &logRecorder{},
	}
	f.server = web.NewServer(f.svc, f.teams, f.cache, f.dir, "github.example.com", f.logs.logf)
	t.Cleanup(f.server.Close)
	f.handler = f.server.Handler()
	return f
}

func (f *fixture) cacheFresh(r *contrib.Report) {
	if f.cache.entries == nil {
		f.cache.entries = map[string]reportcache.Entry{}
	}
	f.cache.entries[r.Login] = reportcache.Entry{Report: r, FetchedAt: time.Now(), Fresh: true}
}

func (f *fixture) get(t *testing.T, target string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	return f.serve(req)
}

// post submits a form as the dashboard page itself would: same origin.
func (f *fixture) post(t *testing.T, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *fixture) serve(req *http.Request) (int, string) {
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Body)
	return rec.Code, string(body)
}

func savedLogins(f *fixture) []string {
	if f.teams.saved == nil {
		return nil
	}
	var logins []string
	for _, m := range f.teams.saved.Members {
		logins = append(logins, m.Login)
	}
	return logins
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("body does not contain %q", want)
		}
	}
}

func TestDashboard_ShowsCachedTotalsBusiestFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	f.cacheFresh(quietReport())

	code, body := f.get(t, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", code)
	}
	mustContain(t, body,
		"github.example.com",
		`href="/people/mona"`,
		"Mona Lisa", "@mona",
		`data-total="5"`,
		"1 merged",
	)
	if strings.Index(body, "@mona") > strings.Index(body, "@hubot") {
		t.Errorf("mona (5) should be ranked above hubot (1)")
	}
	if strings.Contains(body, `data-refresh="`) {
		t.Errorf("fresh rows should not ask to be refreshed")
	}
	if n := f.svc.fetchCount(); n != 0 {
		t.Errorf("dashboard fetched %d reports; it should paint from the cache and leave fetching to the rows", n)
	}
}

func TestDashboard_DefaultsToTheTrailingThirtyDays(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	f.get(t, "/")
	want := contrib.TrailingDays(30)
	if len(f.cache.loads) == 0 || f.cache.loads[0] != want {
		t.Fatalf("dashboard window = %v, want %v", f.cache.loads, want)
	}
}

func TestDashboard_RejectsAnUnreadableDate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	code, body := f.get(t, "/?from=yesterday")
	if code != http.StatusBadRequest {
		t.Fatalf("GET /?from=yesterday = %d, want 400", code)
	}
	mustContain(t, body, "invalid from date")
}

func TestDashboard_SeedsAFirstLaunchWithTheViewer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.teams.team, f.teams.err = teamconfig.Team{}, teamconfig.ErrNotConfigured
	f.svc.viewer = contrib.Person{Login: "mona", Name: "Mona Lisa"}

	_, body := f.get(t, "/")
	mustContain(t, body, "@mona")
	if f.teams.saved == nil || len(f.teams.saved.Members) != 1 || f.teams.saved.Members[0].Login != "mona" {
		t.Errorf("saved team = %+v, want just mona", f.teams.saved)
	}
}

func TestDashboard_SaysSoWhenTheTeamIsEmpty(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.teams.team = teamconfig.Team{}

	_, body := f.get(t, "/")
	mustContain(t, body, "Nobody on your team yet")
}

func TestDetails_UsesAFreshCachedReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())

	_, body := f.get(t, "/people/mona")
	mustContain(t, body, "Mona Lisa")
	if n := f.svc.fetchCount(); n != 0 {
		t.Errorf("fetched %d times with a fresh report cached", n)
	}
}

func TestRequireHost(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := web.RequireHost(ok, "127.0.0.1:4000", "localhost:4000")

	tests := []struct {
		name string
		host string
		want int
	}{
		{name: "loopback address", host: "127.0.0.1:4000", want: http.StatusOK},
		{name: "localhost", host: "localhost:4000", want: http.StatusOK},
		{name: "rebound foreign name", host: "evil.example.com:4000", want: http.StatusMisdirectedRequest},
		{name: "other port", host: "127.0.0.1:5000", want: http.StatusMisdirectedRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("RequireHost(%q) = %d, want %d", tc.host, rec.Code, tc.want)
			}
		})
	}
}

func TestAddMember_SavesThemWithTheirDirectoryName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	rec := f.post(t, "/team", url.Values{"login": {" octo "}, "from": {"2026-05"}, "to": {""}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /team = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/?from=2026-05" {
		t.Errorf("redirect = %q, want back to the dashboard over the same window", loc)
	}
	if got, want := savedLogins(f), []string{"hubot", "mona", "octo"}; !slices.Equal(got, want) {
		t.Fatalf("saved = %v, want %v", got, want)
	}
	if got := f.teams.saved.Members[2]; got.Name != "Octo Cat" || !got.Active {
		t.Errorf("added = %+v, want the directory's name and active flag", got)
	}
}

func TestAddMember_AcceptsALoginTheDirectoryHasNotSeen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	f.post(t, "/team", url.Values{"login": {"stranger"}})
	if got, want := savedLogins(f), []string{"hubot", "mona", "stranger"}; !slices.Equal(got, want) {
		t.Fatalf("saved = %v, want %v", got, want)
	}
}

func TestAddMember_SaysSoWhenTheyAreAlreadyOnTheTeam(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	rec := f.post(t, "/team", url.Values{"login": {"MONA"}})
	if f.teams.saved != nil {
		t.Errorf("saved %v for someone already on the team", savedLogins(f))
	}
	loc := rec.Header().Get("Location")
	if loc != "/?already=MONA" {
		t.Fatalf("redirect = %q, want a notice", loc)
	}
	_, body := f.get(t, loc)
	mustContain(t, body, "MONA is already on your team")
}

func TestAddMember_IgnoresAnEmptyLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	rec := f.post(t, "/team", url.Values{"login": {"  "}})
	if rec.Code != http.StatusSeeOther || f.teams.saved != nil {
		t.Errorf("POST /team with no login = %d, saved %v; want a redirect and no change", rec.Code, savedLogins(f))
	}
}

func TestRemoveMember(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	rec := f.post(t, "/team/hubot/remove", url.Values{"to": {"2026-07"}, "from": {"2026-05"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST remove = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/?from=2026-05&to=2026-07" {
		t.Errorf("redirect = %q", loc)
	}
	if got, want := savedLogins(f), []string{"mona"}; !slices.Equal(got, want) {
		t.Errorf("saved = %v, want %v", got, want)
	}
}

// The server is on a guessable loopback port, and any page the user visits
// can submit a form to it. Only the app's own pages may change the team.
func TestTeamChanges_RefuseCrossSiteRequests(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/team/mona/remove", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	code, _ := f.serve(req)
	if code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", code)
	}
	if f.teams.saved != nil {
		t.Errorf("a cross-site request changed the team: %v", savedLogins(f))
	}
}

func TestDashboard_OffersTheDirectoryForAdding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	_, body := f.get(t, "/")
	mustContain(t, body, `<form class="add" method="post" action="/team">`, `<option value="octo">Octo Cat</option>`)
}

type streamEvent struct {
	name string
	data struct {
		Login   string `json:"login"`
		Message string `json:"message"`
		HTML    string `json:"html"`
	}
}

// parseEvents reads a server-sent event stream.
func parseEvents(t *testing.T, body string) []streamEvent {
	t.Helper()
	var events []streamEvent
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var e streamEvent
		for _, line := range strings.Split(block, "\n") {
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				e.name = name
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				if err := json.Unmarshal([]byte(data), &e.data); err != nil {
					t.Fatalf("event data %q: %v", data, err)
				}
			}
		}
		events = append(events, e)
	}
	return events
}

// stream runs a progress stream to its end, which with the fake service is as
// soon as every fetch it started has finished.
func (f *fixture) stream(t *testing.T, target string) []streamEvent {
	t.Helper()
	code, body := f.get(t, target)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", target, code, body)
	}
	return parseEvents(t, body)
}

func eventNames(events []streamEvent) string {
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, e.name+":"+e.data.Login)
	}
	return strings.Join(names, " ")
}

func TestDashboard_FollowsRowsWithoutFreshData(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	f.cache.entries["hubot"] = reportcache.Entry{Report: quietReport(), FetchedAt: time.Now().Add(-3 * time.Hour)}

	_, body := f.get(t, "/")
	mustContain(t, body, `data-progress="/progress?login=hubot"`, `data-login="hubot" data-name="Hubot" data-total="1" data-pending`, "refreshing")
	if strings.Contains(body, `data-login="mona" data-name="Mona Lisa" data-total="5" data-pending`) {
		t.Errorf("a fresh row should not be waiting on a fetch")
	}
}

func TestDashboard_HasNothingToFollowWhenEveryRowIsFresh(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	f.cacheFresh(quietReport())

	_, body := f.get(t, "/")
	if strings.Contains(body, "data-progress=") {
		t.Errorf("a dashboard with nothing to fetch should open no progress stream")
	}
}

func TestDashboard_HonoursTheRequestedWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	_, body := f.get(t, "/?from=2026-05&to=2026-07")
	want, _ := contrib.ParseRange("2026-05", "2026-07")
	if len(f.cache.loads) == 0 || f.cache.loads[0] != want {
		t.Fatalf("dashboard window = %v, want %v", f.cache.loads, want)
	}
	// Rows fetch, and open, over the same window the page is showing.
	mustContain(t, body,
		`data-progress="/progress?from=2026-05&amp;login=hubot&amp;login=mona&amp;to=2026-07"`,
		`href="/people/mona?from=2026-05&amp;to=2026-07"`)
}

func TestDashboard_RefreshRefetchesEvenFreshRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	f.cacheFresh(quietReport())

	_, body := f.get(t, "/?refresh=1&from=2026-05")
	mustContain(t, body, `data-progress="/progress?from=2026-05&amp;login=hubot&amp;login=mona&amp;refresh=1"`)
	mustContain(t, body, `href="/people/mona?from=2026-05"`)
}

func TestProgress_FetchesCachesAndSendsTheNewRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	events := f.stream(t, "/progress?login=mona")
	if got := eventNames(events); !strings.HasSuffix(got, "done:mona end:") {
		t.Fatalf("events = %s, want mona done then the end", got)
	}
	mustContain(t, events[len(events)-2].data.HTML, `data-total="5"`, "Mona Lisa", "just now")
	if strings.Contains(events[len(events)-2].data.HTML, "data-pending") {
		t.Errorf("a freshly fetched row should not be waiting on a fetch")
	}
	if len(f.cache.stored) != 1 || f.cache.stored[0] != "mona" {
		t.Errorf("stored = %v, want [mona]", f.cache.stored)
	}
	if got := f.svc.windows; len(got) != 1 || got[0] != contrib.TrailingDays(30) {
		t.Errorf("window = %v, want the dashboard's trailing 30 days", got)
	}
}

func TestProgress_ReportsAFailedFetch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.errs = map[string]error{"mona": errors.New("rate limited\nretry later")}

	events := f.stream(t, "/progress?login=mona")
	failed := events[len(events)-2]
	if failed.name != "failed" || failed.data.Message != "rate limited" {
		t.Fatalf("events = %s, last before the end %+v; want mona failed", eventNames(events), failed)
	}
	mustContain(t, failed.data.HTML, "failed: rate limited")
	if strings.Contains(failed.data.HTML, "retry later") {
		t.Errorf("only the first line of an error belongs on a row")
	}
}

func TestProgress_SendsAFreshCachedRowWithoutFetching(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())

	events := f.stream(t, "/progress?login=mona")
	if got := eventNames(events); got != "done:mona end:" {
		t.Errorf("events = %s", got)
	}
	if n := f.svc.fetchCount(); n != 0 {
		t.Errorf("fetched %d times with a fresh report cached", n)
	}
}

func TestProgress_RefreshRefetchesAFreshReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())

	f.stream(t, "/progress?login=mona&refresh=1")
	if n := f.svc.fetchCount(); n != 1 {
		t.Errorf("fetched %d times, want a refetch past the fresh cache", n)
	}
}

func TestProgress_DetailsFallBackToTheDetailsWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	f.stream(t, "/progress?login=mona&view=details")
	if got := f.svc.windows; len(got) != 1 || got[0] != contrib.TrailingMonths(3) {
		t.Errorf("window = %v, want the trailing three months", got)
	}
}

// Two pages following the same person over the same window -- a dashboard
// row and a details page, say -- watch one fetch rather than starting two, and
// both hear what it is doing while it runs.
func TestProgress_StreamsProgressFromOneSharedFetch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.gate = make(chan struct{})
	srv := httptest.NewServer(f.handler)
	t.Cleanup(srv.Close)

	open := func() *bufio.Reader {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/progress?login=mona", nil)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("opening a stream: %v", err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return bufio.NewReader(res.Body)
	}
	readUntil := func(r *bufio.Reader, want string) {
		t.Helper()
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("stream ended before %q: %v", want, err)
			}
			if strings.Contains(line, want) {
				return
			}
		}
	}

	first := open()
	readUntil(first, `"message":"searching commits"`)
	second := open()
	readUntil(second, `"message":"searching commits"`)

	close(f.svc.gate)
	readUntil(first, "event: done")
	readUntil(second, "event: done")
	if n := f.svc.fetchCount(); n != 1 {
		t.Errorf("fetched %d times, want one fetch shared by both streams", n)
	}
}

// A browser drops its streams whenever the page navigates, which is what
// clicking into someone's details does while other rows are still loading.
// The fetch is worth finishing anyway: it is the cache the next page load
// paints from.
func TestProgress_FinishesTheFetchWhenTheBrowserGoesAway(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/progress?login=mona", nil)
	f.serve(req)

	deadline := time.Now().Add(5 * time.Second)
	for {
		f.cache.mu.Lock()
		stored := slices.Clone(f.cache.stored)
		f.cache.mu.Unlock()
		if len(stored) == 1 && stored[0] == "mona" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored = %v, want mona cached despite the client leaving", stored)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDetails_OpensOnProgressWithoutACurrentReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	code, body := f.get(t, "/people/mona")
	if code != http.StatusOK {
		t.Fatalf("GET /people/mona = %d, want 200", code)
	}
	mustContain(t, body, `data-progress="/progress?login=mona&amp;view=details"`, "fetching contributions")
	if n := f.svc.fetchCount(); n != 0 {
		t.Errorf("the page fetched %d times itself; fetching is the stream's job", n)
	}
}

func TestDetails_ShowsTheProfileAndItsContributions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	f.stream(t, "/progress?login=mona&view=details")
	code, body := f.get(t, "/people/mona")
	if code != http.StatusOK {
		t.Fatalf("GET /people/mona = %d, want 200", code)
	}
	mustContain(t, body,
		`<img class="avatar" src="https://avatars.example.com/mona"`,
		"Mona Lisa",
		`href="https://github.example.com/mona"`,
		// Summary.
		`data-stat="total">5<`, `data-stat="commits">2<`, `data-stat="prs">1<`,
		`data-stat="issues">1<`, `data-stat="reviews">1<`, "1 merged",
		// Repositories, busiest first.
		"acme/api", "acme/web",
		// Contributions, linked, labelled, and with unmerged branches named.
		`href="https://example.com/pr/1"`, ">merged<", ">review<",
		"acme/web@feature-x",
		// Titles are text, never markup.
		"Fix &lt;script&gt; escaping",
	)
	if strings.Index(body, "acme/api") > strings.Index(body, "acme/web") {
		t.Errorf("acme/api (3) should be listed above acme/web (2)")
	}
	if strings.Contains(body, `id="progress"`) {
		t.Errorf("a current report should not be shown as still loading")
	}
}

func TestDetails_FallsBackToInitialsWithoutAnAvatar(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := busyReport()
	r.AvatarURL = ""
	f.cacheFresh(r)

	_, body := f.get(t, "/people/mona")
	if strings.Contains(body, `<img class="avatar"`) {
		t.Errorf("no avatar URL should mean no image")
	}
	mustContain(t, body, `class="avatar initials">M<`)
}

func TestDetails_ShowsAStaleReportWhileRefreshingAndAfterTheRefreshFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cache.entries = map[string]reportcache.Entry{
		"mona": {Report: busyReport(), FetchedAt: time.Now().Add(-5 * time.Hour)},
	}
	f.svc.errs = map[string]error{"mona": errors.New("network down")}

	_, body := f.get(t, "/people/mona")
	mustContain(t, body, "Mona Lisa", "refreshing contributions", "5h ago")

	f.stream(t, "/progress?login=mona&view=details")
	code, body := f.get(t, "/people/mona")
	if code != http.StatusOK {
		t.Fatalf("GET /people/mona = %d, want 200 with the stale report", code)
	}
	mustContain(t, body, "Mona Lisa", "refresh failed: network down", "5h ago")
}

func TestDetails_UnknownUserIsNotFound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	f.stream(t, "/progress?login=ghost&view=details")
	code, body := f.get(t, "/people/ghost")
	if code != http.StatusNotFound {
		t.Fatalf("GET /people/ghost = %d, want 404", code)
	}
	mustContain(t, body, "ghost")
}

func TestDetails_FetchFailureIsABadGateway(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.errs = map[string]error{"mona": errors.New("network down")}

	f.stream(t, "/progress?login=mona&view=details")
	code, body := f.get(t, "/people/mona")
	if code != http.StatusBadGateway {
		t.Fatalf("GET /people/mona = %d, want 502", code)
	}
	mustContain(t, body, "network down")
}

// An incomplete report cannot be cached, so the reload that follows its fetch
// is handed the result directly -- once. Looking again fetches again.
func TestDetails_ShowsAnIncompleteReportOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := busyReport()
	r.Incomplete = true
	r.Warnings = []string{"commits unavailable: GitHub rate limit"}
	f.svc.reports["mona"] = r

	f.stream(t, "/progress?login=mona&view=details")
	_, body := f.get(t, "/people/mona")
	mustContain(t, body, "Mona Lisa", "incomplete and was not cached", "commits unavailable: GitHub rate limit")

	_, body = f.get(t, "/people/mona")
	mustContain(t, body, `data-progress="/progress?login=mona&amp;view=details"`)
}

func TestDetails_RefreshFollowsAFetchPastAFreshReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())

	_, body := f.get(t, "/people/mona?refresh=1")
	mustContain(t, body, "Mona Lisa", `data-progress="/progress?login=mona&amp;refresh=1&amp;view=details"`)
}

// The terminal running the server shows what each fetch is doing, as the
// page does, so a slow or failing fetch can be followed from either.
func TestProgress_LogsEachFetchAsItGoes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.errs = map[string]error{"hubot": errors.New("network down")}
	r := busyReport()
	r.Incomplete = true
	r.Warnings = []string{"commits unavailable: GitHub rate limit"}
	f.svc.reports["mona"] = r

	f.stream(t, "/progress?login=mona&login=hubot&from=2026-07-01&to=2026-07-29")

	window := "2026-07-01..2026-07-29"
	want := []string{
		"mona " + window + ": fetching",
		"mona " + window + ": searching commits",
		"mona " + window + ": commits unavailable: GitHub rate limit",
		"mona " + window + ": incomplete after ",
		"hubot " + window + ": fetching",
		"hubot " + window + ": searching commits",
		"hubot " + window + ": failed after ",
	}
	logs := strings.Join(f.logs.all(), "\n")
	for _, w := range want {
		if !strings.Contains(logs, w) {
			t.Errorf("logs missing %q; got:\n%s", w, logs)
		}
	}
	if !strings.Contains(logs, "network down") {
		t.Errorf("the failure's reason should be logged; got:\n%s", logs)
	}
}
