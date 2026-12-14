package ghapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v66/github"
	"github.com/shurcooL/githubv4"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
)

// Contribution history is assembled from the search APIs rather than from
// GraphQL's contributionsCollection.
//
// contributionsCollection ignores activity in private and internal
// repositories -- on GitHub Enterprise Server it does not even report it as
// restricted, so the omission is invisible. Measured against
// github.example.com, a user with 237 contributions on their profile
// reported 3 through that endpoint, because every repository they work in is
// private or internal. The search APIs honour the token's actual read access
// instead, so a `repo`-scoped token sees the real history. See
// docs/design/contribution-history.md.

const (
	// searchPageSize is the maximum GitHub allows for a search page.
	searchPageSize = 100

	// maxSearchPages bounds each search stream. Hitting it truncates the
	// report, which is always recorded as a warning on it -- a silently short
	// report is exactly the failure mode this file exists to fix.
	maxSearchPages = 10

	// searchResultCap is the most results GitHub returns for one search,
	// however the pages are asked for.
	searchResultCap = 1000
)

// FetchContributions returns the contribution report for a user over a range.
func (c *Client) FetchContributions(ctx context.Context, username string, window contrib.Range) (*contrib.Report, error) {
	return c.FetchContributionsReporting(ctx, username, window, noProgress)
}

// FetchContributionsReporting is FetchContributions, describing each step to
// progress as it starts -- including any wait for a rate limit to lift, which
// can run to minutes and would otherwise look like a hang.
func (c *Client) FetchContributionsReporting(ctx context.Context, username string, window contrib.Range, progress Progress) (*contrib.Report, error) {
	if progress == nil {
		progress = noProgress
	}
	c.logf("[gray]rest base=%s[-]", c.cfg.RestBase)
	c.logf("[gray]graphql endpoint=%s[-]", c.cfg.GraphQLURL)
	c.logf("[gray]host source=%s[-]", c.cfg.Host)

	return withTokensReporting(c, ctx, "contributions", progress, func(httpClient *http.Client) (*contrib.Report, error) {
		gql := c.newGraphQLClient(httpClient)

		progress("looking up @" + strings.TrimPrefix(username, "@"))
		report, authorID, err := c.resolveUser(ctx, gql, username)
		if err != nil {
			return nil, err
		}

		var events []contrib.Event

		authored, truncated, err := c.searchAuthored(ctx, gql, report.Login, window, progress)
		if err != nil {
			return nil, fmt.Errorf("searching authored pull requests and issues: %w", err)
		}
		events = append(events, authored...)
		if truncated {
			report.Warnings = append(report.Warnings, truncationWarning("pull request and issue search"))
		}

		reviewed, truncated, err := c.searchReviews(ctx, gql, report.Login, window, progress)
		if err != nil {
			return nil, fmt.Errorf("searching reviews: %w", err)
		}
		events = append(events, reviewed...)
		if truncated {
			report.Warnings = append(report.Warnings, truncationWarning("review search"))
		}

		commits, commitWarnings, err := c.searchCommits(ctx, httpClient, report.Login, window, progress)
		switch {
		case err == nil:
			events = append(events, commits...)
			report.Warnings = append(report.Warnings, commitWarnings...)
		case ctx.Err() != nil:
			// Cancelled or out of time: not a source the deployment lacks, so
			// not something a partial report can stand in for.
			return nil, fmt.Errorf("searching commits: %w", ctx.Err())
		case isUnauthorized(err):
			// Let withTokens move on to the next credential rather than
			// reporting a commit-less history as if it were complete.
			return nil, err
		default:
			// Commit search is the one stream a deployment can plausibly have
			// disabled, and the other three are still worth showing.
			c.logf("[yellow]commit search failed: %v[-]", err)
			report.Warnings = append(report.Warnings, fmt.Sprintf("commits unavailable: %v", err))
			report.Incomplete = report.Incomplete || errors.Is(err, ErrRateLimited)
		}

		// Strictly after the commit search, so that when the same commit turns
		// up in both streams the default-branch copy is the one dedupe keeps
		// and a landed commit is never labelled with a branch.
		branched, err := c.searchBranchCommits(ctx, gql, authorID, window, progress)
		switch {
		case err == nil:
			events = append(events, branched...)
		case ctx.Err() != nil:
			return nil, fmt.Errorf("scanning branches: %w", ctx.Err())
		case isUnauthorized(err):
			return nil, err
		default:
			// Non-fatal for the same reason as commit search: an incomplete
			// commit count is better than no report, as long as it says so.
			c.logf("[yellow]branch scan failed: %v[-]", err)
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("commits on unmerged branches unavailable: %v", err))
			report.Incomplete = report.Incomplete || errors.Is(err, ErrRateLimited)
		}

		report.Collection = contrib.NewCollection(events, window)
		cc := report.Collection
		c.logf("[gray]contributions commits=%d issues=%d prs=%d (merged %d) reviews=%d[-]",
			cc.TotalCommits, cc.TotalIssues, cc.TotalPullRequests, cc.TotalMergedPullRequests, cc.TotalReviews)
		return report, nil
	})
}

// resolveUser confirms the login exists and picks up the display name and
// avatar, along with the node ID the branch scan filters commit history by.
func (c *Client) resolveUser(ctx context.Context, gql *githubv4.Client, username string) (*contrib.Report, githubv4.ID, error) {
	var q userQuery
	if err := gql.Query(ctx, &q, map[string]any{"login": githubv4.String(username)}); err != nil {
		return nil, nil, fmt.Errorf("graphql query failed: %w", err)
	}
	if q.User.Login == "" {
		return nil, nil, ErrUserNotFound
	}
	report := &contrib.Report{
		Login:     string(q.User.Login),
		Name:      string(q.User.Name),
		AvatarURL: uriString(q.User.AvatarURL),
	}
	return report, q.User.ID, nil
}

// searchAuthored collects the pull requests and issues opened in the window.
func (c *Client) searchAuthored(ctx context.Context, gql *githubv4.Client, login string, window contrib.Range, progress Progress) ([]contrib.Event, bool, error) {
	query := fmt.Sprintf("author:%s created:%s..%s", login, day(window.From), day(window.To))

	var events []contrib.Event
	truncated, err := paginate(ctx, c, progress, "searching pull requests and issues", func(cursor *githubv4.String) (pageInfoFragment, error) {
		var q authoredSearchQuery
		vars := map[string]any{"query": githubv4.String(query), "cursor": cursor}
		if err := gql.Query(ctx, &q, vars); err != nil {
			return pageInfoFragment{}, err
		}
		for _, node := range q.Search.Nodes {
			switch node.Typename {
			case "PullRequest":
				pr := node.PullRequest
				events = append(events, contrib.Event{
					OccurredAt: pr.CreatedAt.Time,
					Kind:       contrib.KindAuthored,
					Repo:       string(pr.Repository.NameWithOwner),
					Title:      string(pr.Title),
					URL:        uriString(pr.URL),
					Merged:     bool(pr.Merged),
				})
			case "Issue":
				issue := node.Issue
				events = append(events, contrib.Event{
					OccurredAt: issue.CreatedAt.Time,
					Kind:       contrib.KindIssue,
					Repo:       string(issue.Repository.NameWithOwner),
					Title:      string(issue.Title),
					URL:        uriString(issue.URL),
				})
			}
		}
		return q.Search.PageInfo, nil
	})
	return events, truncated, err
}

// searchReviews collects individual review submissions. Search cannot filter
// on review time, so it asks for every pull request the user has reviewed that
// was touched since the window opened -- a superset -- and each review carries
// its own timestamp for the domain layer to filter on.
func (c *Client) searchReviews(ctx context.Context, gql *githubv4.Client, login string, window contrib.Range, progress Progress) ([]contrib.Event, bool, error) {
	query := fmt.Sprintf("is:pr reviewed-by:%s updated:>=%s", login, day(window.From))

	var events []contrib.Event
	truncated, err := paginate(ctx, c, progress, "searching reviews", func(cursor *githubv4.String) (pageInfoFragment, error) {
		var q reviewSearchQuery
		vars := map[string]any{
			"query":  githubv4.String(query),
			"cursor": cursor,
			"login":  githubv4.String(login),
		}
		if err := gql.Query(ctx, &q, vars); err != nil {
			return pageInfoFragment{}, err
		}
		for _, node := range q.Search.Nodes {
			pr := node.PullRequest
			for _, review := range pr.Reviews.Nodes {
				url := uriString(review.URL)
				if url == "" {
					url = uriString(pr.URL)
				}
				events = append(events, contrib.Event{
					OccurredAt: review.SubmittedAt.Time,
					Kind:       contrib.KindReviewed,
					Repo:       string(pr.Repository.NameWithOwner),
					Title:      string(pr.Title),
					URL:        url,
				})
			}
		}
		return q.Search.PageInfo, nil
	})
	return events, truncated, err
}

// searchCommits collects commits authored in the window. This is the one
// stream with no GraphQL equivalent, so it goes through REST search. Its
// warnings say where the result is short.
func (c *Client) searchCommits(ctx context.Context, httpClient *http.Client, login string, window contrib.Range, progress Progress) ([]contrib.Event, []string, error) {
	rest, err := c.newRESTClient(httpClient)
	if err != nil {
		return nil, nil, err
	}
	s := commitSearch{c: c, rest: rest, login: login, whole: window, progress: progress}
	return s.searchRange(ctx, window)
}

// commitSearch is one fetch's commit search, which may run as several
// searches over pieces of the window.
type commitSearch struct {
	c        *Client
	rest     *github.Client
	login    string
	whole    contrib.Range
	progress Progress
}

// describe says which search is running, naming the piece of the window once
// the window has been split.
func (s commitSearch) describe(window contrib.Range, page int) string {
	msg := "searching commits"
	if window != s.whole {
		msg += fmt.Sprintf(" %s to %s", day(window.From), day(window.To))
	}
	if page > 1 {
		msg += fmt.Sprintf(" · page %d", page)
	}
	return msg
}

// searchCommitRange searches one stretch of the window. Search returns at
// most searchResultCap results, so a stretch holding more than that is split
// in half and each half searched in turn, until every piece can be seen whole.
// The first page reports the total, so a window that fits costs nothing extra.
func (s commitSearch) searchRange(ctx context.Context, window contrib.Range) ([]contrib.Event, []string, error) {
	c := s.c
	query := fmt.Sprintf("author:%s author-date:%s..%s", s.login, day(window.From), day(window.To))

	var (
		events []contrib.Event
		total  int
	)
	opts := &github.SearchOptions{ListOptions: github.ListOptions{PerPage: searchPageSize}}
	for page := 1; ; page++ {
		s.progress(s.describe(window, page))
		if err := c.searches.wait(ctx); err != nil {
			return nil, nil, err
		}
		result, resp, err := s.rest.Search.Commits(ctx, query, opts)
		if err != nil {
			return nil, nil, err
		}

		if page == 1 {
			total = result.GetTotal()
			if first, second, ok := splitWindow(window); ok && total > searchResultCap {
				c.logf("[gray]commit search %s..%s has %d results; splitting it[-]", day(window.From), day(window.To), total)
				return s.searchHalves(ctx, first, second)
			}
		}

		for _, item := range result.Commits {
			commit := item.GetCommit()
			events = append(events, contrib.Event{
				OccurredAt: commit.GetAuthor().GetDate().Time,
				Kind:       contrib.KindCommit,
				Repo:       item.GetRepository().GetFullName(),
				Title:      firstLine(commit.GetMessage()),
				URL:        item.GetHTMLURL(),
			})
		}
		if resp == nil || resp.NextPage == 0 || page >= maxSearchPages {
			break
		}
		opts.Page = resp.NextPage
	}

	if total > len(events) {
		// Only a single day can get here: it cannot be split any further.
		warning := fmt.Sprintf("commit search truncated at %d of %d results for %s..%s",
			len(events), total, day(window.From), day(window.To))
		c.logf("[yellow]%s[-]", warning)
		return events, []string{warning}, nil
	}
	return events, nil, nil
}

func (s commitSearch) searchHalves(ctx context.Context, first, second contrib.Range) ([]contrib.Event, []string, error) {
	a, aWarnings, err := s.searchRange(ctx, first)
	if err != nil {
		return nil, nil, err
	}
	b, bWarnings, err := s.searchRange(ctx, second)
	if err != nil {
		return nil, nil, err
	}
	return append(a, b...), append(aWarnings, bWarnings...), nil
}

// splitWindow halves a window on a day boundary, the earlier half taking the
// odd day. A single day cannot be split: search qualifiers are whole days.
func splitWindow(window contrib.Range) (contrib.Range, contrib.Range, bool) {
	firstDay := dayStart(window.From)
	days := int(dayStart(window.To).Sub(firstDay)/(24*time.Hour)) + 1
	if days < 2 {
		return contrib.Range{}, contrib.Range{}, false
	}
	secondStart := firstDay.AddDate(0, 0, (days+1)/2)
	return contrib.Range{From: window.From, To: secondStart.Add(-time.Second)},
		contrib.Range{From: secondStart, To: window.To}, true
}

func dayStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// paginate walks a GraphQL search connection, pacing each page and
// announcing it as describe, and reports whether it stopped at maxSearchPages
// with results still unread.
func paginate(ctx context.Context, c *Client, progress Progress, describe string, page func(cursor *githubv4.String) (pageInfoFragment, error)) (bool, error) {
	var cursor *githubv4.String
	for i := 0; i < maxSearchPages; i++ {
		if i == 0 {
			progress(describe)
		} else {
			progress(fmt.Sprintf("%s · page %d", describe, i+1))
		}
		if err := c.searches.wait(ctx); err != nil {
			return false, err
		}
		info, err := page(cursor)
		if err != nil {
			return false, err
		}
		if !bool(info.HasNextPage) {
			return false, nil
		}
		end := info.EndCursor
		cursor = &end
	}
	return true, nil
}

// truncationWarning says a search stream hit its cap.
func truncationWarning(stream string) string {
	return fmt.Sprintf("%s truncated at %d results; narrow the date range for a complete count",
		stream, maxSearchPages*searchPageSize)
}

// day renders a time as the YYYY-MM-DD a search qualifier expects.
func day(t time.Time) string {
	return t.UTC().Format(contrib.DateFormat)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
