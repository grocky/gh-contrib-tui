package web

import (
	"fmt"
	"html/template"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
)

// miniWeeks bounds the dashboard's calendar, as it does in the terminal.
const miniWeeks = 26

type dashboardPage struct {
	Host     string
	From, To string
	Window   contrib.Range
	Rows     []rowView
	Error    string

	// Query carries the page's dates on to its forms' redirects and links.
	Query string

	// Already names someone an add found on the team already.
	Already string

	// People is the directory the add field suggests from.
	People []contrib.Person

	// ProgressURL streams the fetches for rows without a current report;
	// empty when every row is current.
	ProgressURL string
}

type detailsPage struct {
	Host      string
	Login     string
	From, To  string
	Window    contrib.Range
	Report    *contrib.Report
	FetchedAt time.Time
	Error     string

	// ProgressURL streams the fetch this page is waiting on; empty when the
	// report on show is current.
	ProgressURL string
}

// rowView is one team member on the dashboard and whatever is known about
// them so far.
type rowView struct {
	Person    contrib.Person
	Report    *contrib.Report
	FetchedAt time.Time

	// Query carries the page's dates on to the row's links.
	Query string

	Loading bool
	Stale   bool
	Err     string

	// Refresh asks for a refetch whatever the age of the data, which is what
	// the dashboard's refresh button is for.
	Refresh bool
}

// Href opens the member's details over the dashboard's window.
func (r rowView) Href() string { return "/people/" + r.Person.Login + r.Query }

// Pending reports whether the row is waiting on a fetch: it has no report,
// an old one, or was asked to refresh.
func (r rowView) Pending() bool { return r.Loading || r.Stale || r.Refresh }

// DisplayName prefers the roster's name, then the report's, then the login.
func (r rowView) DisplayName() string {
	if r.Person.Name != "" {
		return r.Person.Name
	}
	if r.Report != nil {
		return r.Report.DisplayName()
	}
	return r.Person.Login
}

// Status says where the row's data came from and how old it is, so a number
// nobody has refreshed in a day is never mistaken for a live one.
func (r rowView) Status() string {
	switch {
	case r.Err != "":
		return "failed: " + r.Err
	case r.Report != nil && r.Report.Incomplete:
		return "incomplete, not cached · " + ago(r.FetchedAt)
	case r.Loading:
		return "loading…"
	case r.Stale || r.Refresh:
		return ago(r.FetchedAt) + " · refreshing"
	default:
		return ago(r.FetchedAt)
	}
}

// StatusClass colours the status line.
func (r rowView) StatusClass() string {
	switch {
	case r.Err != "":
		return "danger"
	case r.Stale, r.Report != nil && r.Report.Incomplete:
		return "warning"
	default:
		return "faint"
	}
}

// sortRows puts the busiest first. A row with no report cannot be ranked, so
// it waits at the bottom rather than being counted as a zero; ties fall back
// to the name so the order is stable between refreshes.
func sortRows(rows []rowView) {
	slices.SortStableFunc(rows, func(a, b rowView) int {
		if (a.Report != nil) != (b.Report != nil) {
			if a.Report != nil {
				return -1
			}
			return 1
		}
		if a.Report != nil {
			if at, bt := a.Report.Collection.Calendar.Total, b.Report.Collection.Calendar.Total; at != bt {
				return bt - at
			}
		}
		return strings.Compare(strings.ToLower(a.DisplayName()), strings.ToLower(b.DisplayName()))
	})
}

// calendarView is the heatmap as week columns of weekday cells.
type calendarView struct {
	Weeks []weekView

	// Mini is the dashboard's compact calendar, which has no room for month
	// labels.
	Mini bool
}

type weekView struct {
	// Month labels the first column of each month.
	Month string
	Days  []dayView
}

type dayView struct {
	Level int
	Title string
}

// newCalendar lays a calendar out for the page. A positive maxWeeks asks for
// the dashboard's compact calendar of at most that many recent weeks.
func newCalendar(cal contrib.Calendar, maxWeeks int) calendarView {
	weeks := cal.Weeks
	if maxWeeks > 0 && len(weeks) > maxWeeks {
		weeks = weeks[len(weeks)-maxWeeks:]
	}

	levels := map[string]int{}
	for i, color := range contrib.HeatLevels() {
		levels[color] = i
	}

	view := calendarView{Weeks: make([]weekView, 0, len(weeks)), Mini: maxWeeks > 0}
	lastMonth := time.Month(0)
	for _, week := range weeks {
		wv := weekView{Days: make([]dayView, 0, len(week.Days))}
		if len(week.Days) > 0 {
			if m := week.Days[0].Date.Month(); m != lastMonth {
				wv.Month = m.String()[:3]
				lastMonth = m
			}
		}
		for _, day := range week.Days {
			noun := "contributions"
			if day.Count == 1 {
				noun = "contribution"
			}
			wv.Days = append(wv.Days, dayView{
				Level: levels[day.Color],
				Title: fmt.Sprintf("%d %s on %s", day.Count, noun, day.Date.Format("Mon Jan 2, 2006")),
			})
		}
		view.Weeks = append(view.Weeks, wv)
	}
	return view
}

// repoView is one repository's share of a report, with its bar scaled to the
// busiest repository so the longest bar fills the column.
type repoView struct {
	Repo    string
	Count   int
	Percent int
	Width   int
}

func newRepos(report *contrib.Report) []repoView {
	totals := contrib.RepoTotals(report)
	if len(totals) == 0 {
		return nil
	}
	sum := contrib.TotalOf(totals)
	largest := totals[0].Count
	views := make([]repoView, 0, len(totals))
	for _, t := range totals {
		views = append(views, repoView{
			Repo:    t.Repo,
			Count:   t.Count,
			Percent: int(t.Share(sum)*100 + 0.5),
			Width:   max(t.Count*100/largest, 1),
		})
	}
	return views
}

// eventView is one contribution in the details list.
type eventView struct {
	Date     string
	Label    string
	Kind     string
	Title    string
	URL      string
	Location string
}

func newEvents(report *contrib.Report) []eventView {
	events := contrib.Events(report)
	views := make([]eventView, 0, len(events))
	for _, e := range events {
		location := e.Repo
		if e.Branch != "" {
			location += "@" + e.Branch
		}
		views = append(views, eventView{
			Date:     e.OccurredAt.Format("Jan 02"),
			Label:    eventLabel(e),
			Kind:     e.Kind,
			Title:    e.Title,
			URL:      e.URL,
			Location: location,
		})
	}
	return views
}

// eventLabel is the badge text for a contribution, as the terminal shows it.
func eventLabel(e contrib.Event) string {
	switch e.Kind {
	case contrib.KindAuthored:
		if e.Merged {
			return "merged"
		}
		return "pr"
	case contrib.KindReviewed:
		return "review"
	default:
		return e.Kind
	}
}

// initial is the letter an avatar placeholder shows.
func initial(name string) string {
	r, _ := utf8.DecodeRuneInString(strings.TrimSpace(name))
	if r == utf8.RuneError {
		return "?"
	}
	return string(unicode.ToUpper(r))
}

// ago renders how long since a report was fetched, at the resolution people
// actually care about.
func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func dateOf(t time.Time) string { return t.Format(contrib.DateFormat) }

var templateFuncs = template.FuncMap{
	"calendar": newCalendar,
	"repos":    newRepos,
	"events":   newEvents,
	"initial":  initial,
	"ago":      ago,
	"date":     dateOf,
	"miniWeeks": func() int {
		return miniWeeks
	},
}
