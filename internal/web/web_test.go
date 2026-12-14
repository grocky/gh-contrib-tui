package web_test

import (
	"context"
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
}

func (f *fakeService) FetchContributions(ctx context.Context, login string, window contrib.Range) (*contrib.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, login)
	f.windows = append(f.windows, window)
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

func (f *fakeCache) Store(login string, _ contrib.Range, report *contrib.Report) error {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	handler http.Handler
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
	}
	f.handler = web.NewServer(f.svc, f.teams, f.cache, f.dir, "github.example.com", nil).Handler()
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

func TestDashboard_MarksRowsWithoutFreshDataForRefresh(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	stale := quietReport()
	f.cache.entries["hubot"] = reportcache.Entry{Report: stale, FetchedAt: time.Now().Add(-3 * time.Hour)}

	_, body := f.get(t, "/")
	mustContain(t, body, `data-refresh="/people/hubot/row"`, "refreshing")
	if strings.Contains(body, `data-refresh="/people/mona/row"`) {
		t.Errorf("a fresh row should not be refreshed")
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

func TestDashboard_HonoursTheRequestedWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	_, body := f.get(t, "/?from=2026-05&to=2026-07")
	want, _ := contrib.ParseRange("2026-05", "2026-07")
	if len(f.cache.loads) == 0 || f.cache.loads[0] != want {
		t.Fatalf("dashboard window = %v, want %v", f.cache.loads, want)
	}
	// Rows refresh, and open, over the same window the page is showing.
	mustContain(t, body, `/people/mona/row?from=2026-05&amp;to=2026-07`, `/people/mona?from=2026-05&amp;to=2026-07`)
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

func TestRow_FetchesAndCachesAReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	code, body := f.get(t, "/people/mona/row")
	if code != http.StatusOK {
		t.Fatalf("GET row = %d, want 200", code)
	}
	mustContain(t, body, `data-total="5"`, "Mona Lisa", "just now")
	if strings.Contains(body, `data-refresh="`) {
		t.Errorf("a freshly fetched row should not ask to be refreshed again")
	}
	if len(f.cache.stored) != 1 || f.cache.stored[0] != "mona" {
		t.Errorf("stored = %v, want [mona]", f.cache.stored)
	}
}

func TestRow_ReportsAFailedFetch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.errs = map[string]error{"mona": errors.New("rate limited\nretry later")}

	_, body := f.get(t, "/people/mona/row")
	mustContain(t, body, "failed: rate limited")
	if strings.Contains(body, "retry later") {
		t.Errorf("only the first line of an error belongs on a row")
	}
}

func TestDetails_ShowsTheProfileAndItsContributions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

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
	if got := f.svc.windows; len(got) != 1 || got[0] != contrib.TrailingMonths(3) {
		t.Errorf("details window = %v, want the trailing three months", got)
	}
}

func TestDetails_FallsBackToInitialsWithoutAnAvatar(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := busyReport()
	r.AvatarURL = ""
	f.svc.reports["mona"] = r

	_, body := f.get(t, "/people/mona")
	if strings.Contains(body, `<img class="avatar"`) {
		t.Errorf("no avatar URL should mean no image")
	}
	mustContain(t, body, `class="avatar initials">M<`)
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

func TestDetails_ShowsAStaleReportWhenTheRefreshFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cache.entries = map[string]reportcache.Entry{
		"mona": {Report: busyReport(), FetchedAt: time.Now().Add(-5 * time.Hour)},
	}
	f.svc.errs = map[string]error{"mona": errors.New("network down")}

	code, body := f.get(t, "/people/mona")
	if code != http.StatusOK {
		t.Fatalf("GET /people/mona = %d, want 200 with the stale report", code)
	}
	mustContain(t, body, "Mona Lisa", "network down", "5h ago")
}

func TestDetails_UnknownUserIsNotFound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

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

	code, body := f.get(t, "/people/mona")
	if code != http.StatusBadGateway {
		t.Fatalf("GET /people/mona = %d, want 502", code)
	}
	mustContain(t, body, "network down")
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

// A browser drops in-flight requests when the page navigates away, which is
// what clicking into someone's details does while other rows are still
// loading. The fetch is worth finishing anyway: it is the cache the next page
// load paints from.
func TestRow_FinishesTheFetchWhenTheBrowserGoesAway(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/people/mona/row", nil)
	f.serve(req)

	if len(f.cache.stored) != 1 || f.cache.stored[0] != "mona" {
		t.Errorf("stored = %v, want mona cached despite the client leaving", f.cache.stored)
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

func TestDashboard_RefreshRefetchesEvenFreshRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())
	f.cacheFresh(quietReport())

	_, body := f.get(t, "/?refresh=1&from=2026-05")
	mustContain(t, body, `data-refresh="/people/mona/row?from=2026-05"`, `data-refresh="/people/hubot/row?from=2026-05"`)
	if strings.Contains(body, "refresh=1&amp;") || strings.Contains(body, "?refresh=1\"") {
		t.Errorf("links should not carry the refresh on to the pages they open")
	}
}

func TestDetails_RefreshRefetchesAFreshReport(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cacheFresh(busyReport())

	f.get(t, "/people/mona?refresh=1")
	if n := f.svc.fetchCount(); n != 1 {
		t.Errorf("fetched %d times, want a refetch past the fresh cache", n)
	}
}
