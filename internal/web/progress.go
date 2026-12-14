package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
)

// progressInterval is how often a progress stream looks for news.
const progressInterval = 200 * time.Millisecond

// progressEvent is one message on a progress stream.
type progressEvent struct {
	Login   string `json:"login"`
	Message string `json:"message,omitempty"`

	// HTML is the person's dashboard row, rendered once their fetch is over.
	HTML string `json:"html,omitempty"`
}

// progressURL is where a page listens for its fetches. view says which page
// is asking, which decides the window empty dates fall back to.
func progressURL(logins []string, query, view string, refresh bool) string {
	q, _ := url.ParseQuery(strings.TrimPrefix(query, "?"))
	q["login"] = logins
	if view != "" {
		q.Set("view", view)
	}
	if refresh {
		q.Set("refresh", "1")
	}
	return "/progress?" + q.Encode()
}

// progress streams, as server-sent events, how each named person's fetch is
// going. It starts the fetches it needs, joining any already running, and
// sends:
//
//   - progress: what a fetch is doing now
//   - done: a fetch finished, with the person's new dashboard row
//   - failed: a fetch failed, with its error and the row as it now stands
//   - end: nothing is left to report
//
// One stream carries a whole page's fetches, so a big team does not use up
// the handful of connections a browser allows each host.
func (s *Server) progress(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	fallback := contrib.TrailingDays(dashboardDays)
	if r.URL.Query().Get("view") == "details" {
		fallback = contrib.TrailingMonths(detailsMonths)
	}
	window, query, err := windowFrom(r, fallback)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	refresh := r.URL.Query().Has("refresh")

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	send := func(event string, payload progressEvent) {
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	}

	pending := map[string]*job{}
	for _, login := range r.URL.Query()["login"] {
		login = strings.TrimSpace(login)
		if login == "" {
			continue
		}
		if entry, ok := s.cached(login, window); ok && entry.Fresh && !refresh {
			row := rowView{Person: contrib.Person{Login: login}, Query: query, Report: entry.Report, FetchedAt: entry.FetchedAt}
			send("done", progressEvent{Login: login, HTML: s.rowHTML(row)})
			continue
		}
		pending[login] = s.startFetch(r.Context(), login, window)
	}

	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	said := map[string]string{}
	for {
		for login, j := range pending {
			st := j.state()
			if !st.finished {
				if st.message != said[login] {
					send("progress", progressEvent{Login: login, Message: st.message})
					said[login] = st.message
				}
				continue
			}
			delete(pending, login)
			row := rowView{Person: contrib.Person{Login: login}, Query: query}
			if st.err != nil {
				row.Err = firstLine(st.err.Error())
				if entry, ok := s.cached(login, window); ok {
					row.Report, row.FetchedAt = entry.Report, entry.FetchedAt
				}
				send("failed", progressEvent{Login: login, Message: row.Err, HTML: s.rowHTML(row)})
				continue
			}
			row.Report, row.FetchedAt = st.report, st.finishedAt
			send("done", progressEvent{Login: login, HTML: s.rowHTML(row)})
		}
		if len(pending) == 0 {
			send("end", progressEvent{})
			flusher.Flush()
			return
		}
		flusher.Flush()

		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

// rowHTML renders one dashboard row for the page to swap in.
func (s *Server) rowHTML(row rowView) string {
	if row.Report != nil && row.Person.Name == "" {
		row.Person.Name = row.Report.Name
	}
	var b strings.Builder
	if err := s.pages.ExecuteTemplate(&b, "row", row); err != nil {
		s.logf("[red]rendering a row: %v[-]", err)
		return ""
	}
	return b.String()
}
