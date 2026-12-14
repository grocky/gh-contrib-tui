package ghapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
)

func TestSearchPacer_SpacesSearchesApart(t *testing.T) {
	sleeps := &sleepRecorder{}
	now := time.Unix(1_800_000_000, 0)
	p := newSearchPacer(2*time.Second, func() time.Time { return now }, sleeps.sleep)

	for range 3 {
		if err := p.wait(t.Context()); err != nil {
			t.Fatalf("wait: %v", err)
		}
	}
	// The first goes at once; each after it is held back by one more interval,
	// however many callers are asking at the same moment.
	want := []time.Duration{2 * time.Second, 4 * time.Second}
	if got := sleeps.recorded(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestFetchContributions_PacesItsSearches(t *testing.T) {
	sleeps := &sleepRecorder{}
	now := time.Unix(1_800_000_000, 0)
	client, _ := contributionsServerWith(t, serveCommits(nil), withSearchInterval(2*time.Second),
		withSleep(sleeps.sleep), withClock(func() time.Time { return now }))

	if _, err := client.FetchContributions(t.Context(), "octocat", testWindow()); err != nil {
		t.Fatalf("FetchContributions: %v", err)
	}
	// Three searches -- authored, reviews, commits -- so two waits.
	if got := sleeps.recorded(); len(got) != 2 {
		t.Errorf("waits = %v, want two, between three searches", got)
	}
}

var authorDateRange = regexp.MustCompile(`author-date:(\d{4}-\d{2}-\d{2})\.\.(\d{4}-\d{2}-\d{2})`)

// serveCommits answers commit search from perDay: how many commits were
// authored on each day. It honours the date range in the query and pages the
// way GitHub does, including stopping at 1,000 results.
func serveCommits(perDay map[string]int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m := authorDateRange.FindStringSubmatch(r.URL.Query().Get("q"))
		var items []map[string]any
		if m != nil {
			from, _ := time.Parse(contrib.DateFormat, m[1])
			to, _ := time.Parse(contrib.DateFormat, m[2])
			for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
				day := d.Format(contrib.DateFormat)
				for i := range perDay[day] {
					items = append(items, map[string]any{
						"html_url":   fmt.Sprintf("https://example.com/commit/%s-%d", day, i),
						"commit":     map[string]any{"message": "work", "author": map[string]any{"date": day + "T10:00:00Z"}},
						"repository": map[string]any{"full_name": "acme/repo1"},
					})
				}
			}
		}
		total := len(items)
		visible := items[:min(total, 1000)]

		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page = max(page, 1)
		start, end := min((page-1)*100, len(visible)), min(page*100, len(visible))
		if end < len(visible) {
			next := *r.URL
			q := next.Query()
			q.Set("page", strconv.Itoa(page+1))
			next.RawQuery = q.Encode()
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s>; rel="next"`, r.Host, next.RequestURI()))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": total, "items": visible[start:end]})
	}
}

// commitDays spreads n commits a day over [from, to].
func commitDays(from, to string, n int) map[string]int {
	days := map[string]int{}
	start, _ := time.Parse(contrib.DateFormat, from)
	end, _ := time.Parse(contrib.DateFormat, to)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		days[d.Format(contrib.DateFormat)] = n
	}
	return days
}

// Search stops at 1,000 results however the pages are asked for. A window
// with more commits than that is searched in pieces small enough to see whole.
func TestFetchContributions_SplitsACommitSearchTooBigToSeeWhole(t *testing.T) {
	var (
		mu     sync.Mutex
		ranges []string
	)
	serve := serveCommits(commitDays("2026-07-01", "2026-07-29", 50)) // 1,450 commits
	client, _ := contributionsServerWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			mu.Lock()
			ranges = append(ranges, authorDateRange.FindString(r.URL.Query().Get("q")))
			mu.Unlock()
		}
		serve(w, r)
	})

	report, err := client.FetchContributions(t.Context(), "octocat", testWindow())
	if err != nil {
		t.Fatalf("FetchContributions: %v", err)
	}
	// 1,450 from search, plus the one commit the branch scan finds.
	if got := report.Collection.TotalCommits; got != 1451 {
		t.Errorf("commits = %d, want all 1,451", got)
	}
	for _, w := range report.Warnings {
		if strings.Contains(w, "truncated") {
			t.Errorf("unexpected warning: %s", w)
		}
	}
	want := []string{
		"author-date:2026-07-01..2026-07-29",
		"author-date:2026-07-01..2026-07-15",
		"author-date:2026-07-16..2026-07-29",
	}
	if strings.Join(ranges, " ") != strings.Join(want, " ") {
		t.Errorf("searched %v, want the whole window then its halves %v", ranges, want)
	}
}

// One day can still hold more than search will return. That cannot be split
// further, so the report has to say it is short.
func TestFetchContributions_WarnsWhenADayHasMoreCommitsThanSearchReturns(t *testing.T) {
	client, _ := contributionsServerWith(t, serveCommits(map[string]int{"2026-07-10": 1200}))

	report, err := client.FetchContributions(t.Context(), "octocat", testWindow())
	if err != nil {
		t.Fatalf("FetchContributions: %v", err)
	}
	found := false
	for _, w := range report.Warnings {
		found = found || strings.Contains(w, "commit search truncated")
	}
	if !found {
		t.Errorf("warnings = %v, want one saying commit search was truncated", report.Warnings)
	}
}

func TestFetchContributionsReporting_SaysWhatItIsDoing(t *testing.T) {
	sleeps := &sleepRecorder{}
	limitedOnce := false
	client, _ := contributionsServerWith(t, func(w http.ResponseWriter, r *http.Request) {
		if !limitedOnce {
			limitedOnce = true
			w.WriteHeader(secondaryLimit.status)
			fmt.Fprint(w, secondaryLimit.body)
			return
		}
		serveCommits(nil)(w, r)
	}, withSleep(sleeps.sleep))

	var got []string
	_, err := client.FetchContributionsReporting(t.Context(), "octocat", testWindow(), func(msg string) {
		got = append(got, msg)
	})
	if err != nil {
		t.Fatalf("FetchContributionsReporting: %v", err)
	}

	want := []string{
		"looking up @octocat",
		"searching pull requests and issues",
		"searching reviews",
		"searching commits",
		"GitHub rate limit reached · retrying in 1m0s",
		"scanning branches · 1 of 1: acme/repo1",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("progress =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
