// Package web serves the browser front end: the same team dashboard and
// per-person details the terminal UI shows, as HTML pages on a local server.
// Like the terminal UI it owns presentation only; GitHub access, the roster,
// and the report cache are supplied by the caller.
package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
	"github.com/grocky/gh-contrib-tui/internal/ghapi"
	"github.com/grocky/gh-contrib-tui/internal/logging"
	"github.com/grocky/gh-contrib-tui/internal/reportcache"
	"github.com/grocky/gh-contrib-tui/internal/teamconfig"
)

// The default windows the two pages open on, matching the terminal UI: the
// dashboard asks what the team has been up to lately, details reads one
// person's history over a longer span.
const (
	dashboardDays = 30
	detailsMonths = 3
)

// ContributionService is the GitHub-facing behavior the pages depend on.
// ghapi.Client satisfies it.
type ContributionService interface {
	FetchContributionsReporting(ctx context.Context, username string, window contrib.Range, progress ghapi.Progress) (*contrib.Report, error)
	Viewer(ctx context.Context) (contrib.Person, error)
}

// TeamStore persists the dashboard's roster. teamconfig.Store satisfies it.
type TeamStore interface {
	Load() (teamconfig.Team, error)
	Save(team teamconfig.Team) error
}

// ReportCache serves reports between runs. reportcache.Cache satisfies it.
type ReportCache interface {
	Load(login string, window contrib.Range) (reportcache.Entry, bool)
	Store(login string, window contrib.Range, report *contrib.Report) error
}

// DirectoryCache serves the user directory the TUI collects, which is what
// the add field suggests from. directorycache.Cache satisfies it.
type DirectoryCache interface {
	Load() ([]contrib.Person, bool)
}

//go:embed templates/*.html
var templateFS embed.FS

// Server renders the pages.
type Server struct {
	svc     ContributionService
	teams   TeamStore
	reports ReportCache
	people  DirectoryCache
	host    string
	logf    logging.Logf
	pages   *template.Template

	// cacheMu serializes the report cache: it is a read-modify-write of one
	// file, and the dashboard's rows all refresh at once.
	cacheMu sync.Mutex

	// teamMu serializes changes to the roster for the same reason.
	teamMu sync.Mutex

	// The fetches running in the background, and those that finished in the
	// last minute; see jobs.go.
	jobsMu  sync.Mutex
	running map[string]*job
	recent  map[string]*job
	jobsWG  sync.WaitGroup
}

// NewServer builds a Server for one GitHub host. The report cache and the
// directory may be nil.
func NewServer(svc ContributionService, teams TeamStore, reports ReportCache, people DirectoryCache, host string, logf logging.Logf) *Server {
	return &Server{
		svc:     svc,
		teams:   teams,
		reports: reports,
		people:  people,
		host:    host,
		logf:    logging.OrNop(logf),
		pages:   template.Must(template.New("").Funcs(templateFuncs).ParseFS(templateFS, "templates/*.html")),
		running: map[string]*job{},
		recent:  map[string]*job{},
	}
}

// Handler routes the pages.
//
// Changes to the team are refused unless they come from this server's own
// pages. The server sits on a loopback port any site can guess, and a form on
// any page the user visits can be submitted to it.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /people/{login}", s.details)
	mux.HandleFunc("GET /progress", s.progress)
	mux.HandleFunc("POST /team", s.addMember)
	mux.HandleFunc("POST /team/{login}/remove", s.removeMember)
	return http.NewCrossOriginProtection().Handler(mux)
}

// RequireHost refuses requests addressed to any host but the given ones. The
// server is bound to loopback, but a page on another site can rebind its own
// name to 127.0.0.1 and read whatever answers; checking the Host header is
// what tells those requests apart from the browser tab this server opened.
func RequireHost(next http.Handler, hosts ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(hosts, r.Host) {
			http.Error(w, "unrecognized host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// windowFrom resolves the request's from/to parameters, from the URL or a
// submitted form, falling back to the page's own default when neither is
// given. The query it returns carries the typed dates on to the links the page
// renders, so every page reached from it covers the same range.
func windowFrom(r *http.Request, fallback contrib.Range) (contrib.Range, string, error) {
	from := strings.TrimSpace(r.FormValue("from"))
	to := strings.TrimSpace(r.FormValue("to"))
	if from == "" && to == "" {
		return fallback, "", nil
	}
	window, err := contrib.ParseRange(from, to)
	if err != nil {
		return contrib.Range{}, "", err
	}
	q := url.Values{}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	return window, "?" + q.Encode(), nil
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	page := dashboardPage{
		Host:    s.host,
		From:    r.URL.Query().Get("from"),
		To:      r.URL.Query().Get("to"),
		Already: r.URL.Query().Get("already"),
		People:  s.directory(),
	}
	refresh := r.URL.Query().Has("refresh")

	window, query, err := windowFrom(r, contrib.TrailingDays(dashboardDays))
	if err != nil {
		page.Error = err.Error()
		s.render(w, http.StatusBadRequest, "dashboard", page)
		return
	}
	page.Window, page.Query = window, query

	team, err := s.loadTeam(r.Context())
	if err != nil {
		page.Error = err.Error()
		s.render(w, http.StatusInternalServerError, "dashboard", page)
		return
	}

	rows := make([]rowView, 0, len(team.Members))
	var pending []string
	for _, person := range team.Members {
		row := rowView{Person: person, Query: query, Loading: true, Refresh: refresh}
		if entry, ok := s.cached(person.Login, window); ok {
			row.Report, row.FetchedAt, row.Loading = entry.Report, entry.FetchedAt, false
			row.Stale = !entry.Fresh
		}
		if row.Pending() {
			pending = append(pending, person.Login)
		}
		rows = append(rows, row)
	}
	sortRows(rows)
	page.Rows = rows
	if len(pending) > 0 {
		page.ProgressURL = progressURL(pending, query, "", refresh)
	}
	s.render(w, http.StatusOK, "dashboard", page)
}

// loadTeam reads the roster. A first launch -- no config at all -- is seeded
// with whoever is running the app, exactly as the terminal UI does, so the
// dashboard never opens on an empty page with no way in.
func (s *Server) loadTeam(ctx context.Context) (teamconfig.Team, error) {
	team, err := s.teams.Load()
	if !errors.Is(err, teamconfig.ErrNotConfigured) {
		if err != nil {
			return teamconfig.Team{}, fmt.Errorf("team config unreadable: %w", err)
		}
		return team, nil
	}

	viewer, err := s.svc.Viewer(ctx)
	if err != nil {
		return teamconfig.Team{}, fmt.Errorf("no team configured, and could not identify you: %w", err)
	}
	team = teamconfig.Team{}.Add(viewer)
	if err := s.teams.Save(team); err != nil {
		s.logf("[yellow]saving the seeded team: %v[-]", err)
	}
	return team, nil
}

// addMember puts someone on the team. Like the terminal's add field it takes
// any login, picking up a display name from the directory when it knows the
// account; a login that does not exist shows up as a row that failed to load,
// and can be removed again.
func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	_, query, err := windowFrom(r, contrib.TrailingDays(dashboardDays))
	if err != nil {
		query = ""
	}
	login := strings.TrimSpace(r.FormValue("login"))
	if login == "" {
		http.Redirect(w, r, "/"+query, http.StatusSeeOther)
		return
	}

	s.teamMu.Lock()
	defer s.teamMu.Unlock()
	team, err := s.loadTeam(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if team.Has(login) {
		q, _ := url.ParseQuery(strings.TrimPrefix(query, "?"))
		q.Set("already", login)
		http.Redirect(w, r, "/?"+q.Encode(), http.StatusSeeOther)
		return
	}

	person := contrib.Person{Login: login, Active: true}
	for _, known := range s.directory() {
		if strings.EqualFold(known.Login, login) {
			person = known
			break
		}
	}
	if err := s.teams.Save(team.Add(person)); err != nil {
		http.Error(w, "saving the team: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("[green]added %s to your team[-]", person.Login)
	http.Redirect(w, r, "/"+query, http.StatusSeeOther)
}

// removeMember takes someone off the team.
func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	_, query, err := windowFrom(r, contrib.TrailingDays(dashboardDays))
	if err != nil {
		query = ""
	}
	login := r.PathValue("login")

	s.teamMu.Lock()
	defer s.teamMu.Unlock()
	team, err := s.loadTeam(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.teams.Save(team.Remove(login)); err != nil {
		http.Error(w, "saving the team: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("[yellow]removed %s from your team[-]", login)
	http.Redirect(w, r, "/"+query, http.StatusSeeOther)
}

// directory is everyone the add field can suggest, or nothing when the TUI
// has not collected a directory yet.
func (s *Server) directory() []contrib.Person {
	if s.people == nil {
		return nil
	}
	people, _ := s.people.Load()
	return people
}

// details renders one person's history. With a current report cached it is
// shown at once; otherwise the page opens on the fetch's progress, over
// whatever older report there is, and reloads when the fetch is done.
func (s *Server) details(w http.ResponseWriter, r *http.Request) {
	login := r.PathValue("login")
	page := detailsPage{Host: s.host, Login: login, From: r.URL.Query().Get("from"), To: r.URL.Query().Get("to")}

	window, query, err := windowFrom(r, contrib.TrailingMonths(detailsMonths))
	if err != nil {
		page.Error = err.Error()
		s.render(w, http.StatusBadRequest, "details", page)
		return
	}
	page.Window = window
	entry, cached := s.cached(login, window)

	if st, ok := s.takeRecent(login, window); ok {
		switch {
		case st.err == nil:
			page.Report, page.FetchedAt = st.report, st.finishedAt
			s.render(w, http.StatusOK, "details", page)
		case cached:
			// An old answer that says how old it is beats no answer.
			page.Report, page.FetchedAt = entry.Report, entry.FetchedAt
			page.Error = "refresh failed: " + firstLine(st.err.Error())
			s.render(w, http.StatusOK, "details", page)
		case errors.Is(st.err, ghapi.ErrUserNotFound):
			page.Error = fmt.Sprintf("%s: %v", login, st.err)
			s.render(w, http.StatusNotFound, "details", page)
		default:
			page.Error = firstLine(st.err.Error())
			s.render(w, http.StatusBadGateway, "details", page)
		}
		return
	}

	if cached {
		page.Report, page.FetchedAt = entry.Report, entry.FetchedAt
		if entry.Fresh && !r.URL.Query().Has("refresh") {
			s.render(w, http.StatusOK, "details", page)
			return
		}
	}
	page.ProgressURL = progressURL([]string{login}, query, "details", r.URL.Query().Has("refresh"))
	s.render(w, http.StatusOK, "details", page)
}

// store caches a fetched report. The cache itself refuses incomplete ones.
func (s *Server) store(login string, window contrib.Range, report *contrib.Report) {
	if s.reports == nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if err := s.reports.Store(login, window, report); err != nil {
		s.logf("[yellow]caching %s: %v[-]", login, err)
	}
}

// cached reads the report cache, which may not be configured at all.
func (s *Server) cached(login string, window contrib.Range) (reportcache.Entry, bool) {
	if s.reports == nil {
		return reportcache.Entry{}, false
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entry, ok := s.reports.Load(login, window)
	if !ok || entry.Report == nil {
		return reportcache.Entry{}, false
	}
	return entry, true
}

func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	var b strings.Builder
	if err := s.pages.ExecuteTemplate(&b, name, data); err != nil {
		s.logf("[red]rendering %s: %v[-]", name, err)
		http.Error(w, "rendering failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(b.String()))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}
