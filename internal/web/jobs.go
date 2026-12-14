package web

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/contrib"
)

const (
	// fetchTimeout bounds one report fetch. Fetches outlive the requests that
	// start them, and may sit out several rate-limit waits of a minute or two,
	// so this is generous; it exists so a fetch cannot run forever.
	fetchTimeout = 10 * time.Minute

	// recentResultTTL is how long a finished fetch's result waits for the
	// details page that asked for it to reload and pick it up.
	recentResultTTL = time.Minute
)

// job is one report fetch running in the background. Every page asking for
// the same person over the same window watches the same job, so a dashboard
// row and a details page never fetch the same thing twice.
type job struct {
	login  string
	window contrib.Range
	done   chan struct{}
	cancel context.CancelFunc

	mu         sync.Mutex
	message    string
	report     *contrib.Report
	err        error
	finishedAt time.Time
}

// setMessage records what the fetch is doing now. It is the fetch's progress
// callback, so it is called from the fetch's goroutine.
func (j *job) setMessage(message string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.message = message
}

func (j *job) finish(report *contrib.Report, err error) {
	j.mu.Lock()
	j.report, j.err, j.finishedAt = report, err, time.Now()
	j.mu.Unlock()
	close(j.done)
}

// jobState is a snapshot of a job.
type jobState struct {
	message    string
	finished   bool
	report     *contrib.Report
	err        error
	finishedAt time.Time
}

func (j *job) state() jobState {
	select {
	case <-j.done:
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		return jobState{message: j.message}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return jobState{message: j.message, finished: true, report: j.report, err: j.err, finishedAt: j.finishedAt}
}

func jobKey(login string, window contrib.Range) string {
	return strings.ToLower(login) + "|" + window.From.Format(time.RFC3339) + "|" + window.To.Format(time.RFC3339)
}

// startFetch returns the job fetching login's report over window, starting
// one if none is running. The fetch is detached from ctx's cancellation: the
// page that asked may navigate away, and the result is still what the next
// page load wants from the cache.
func (s *Server) startFetch(ctx context.Context, login string, window contrib.Range) *job {
	key := jobKey(login, window)
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if j, ok := s.running[key]; ok {
		return j
	}

	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchTimeout)
	j := &job{login: login, window: window, done: make(chan struct{}), cancel: cancel, message: "waiting to start"}
	s.running[key] = j
	s.jobsWG.Add(1)
	go s.runFetch(fetchCtx, key, j)
	return j
}

func (s *Server) runFetch(ctx context.Context, key string, j *job) {
	defer s.jobsWG.Done()
	defer j.cancel()

	// Every line names the fetch, since a dashboard runs several at once and
	// their steps interleave.
	label := fmt.Sprintf("%s %s..%s", j.login,
		j.window.From.UTC().Format(contrib.DateFormat), j.window.To.UTC().Format(contrib.DateFormat))
	s.logf("%s: fetching", label)
	started := time.Now()
	progress := func(message string) {
		j.setMessage(message)
		s.logf("%s: %s", label, message)
	}

	report, err := s.svc.FetchContributionsReporting(ctx, j.login, j.window, progress)
	took := time.Since(started).Round(100 * time.Millisecond)
	switch {
	case err != nil:
		s.logf("[red]%s: failed after %s: %v[-]", label, took, err)
	default:
		for _, warning := range report.Warnings {
			s.logf("[yellow]%s: %s[-]", label, warning)
		}
		if report.Incomplete {
			s.logf("[yellow]%s: incomplete after %s; not cached[-]", label, took)
		} else {
			s.logf("[green]%s: done in %s, %d contributions[-]", label, took, report.Collection.Calendar.Total)
		}
		s.store(j.login, j.window, report)
	}
	j.finish(report, err)

	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	delete(s.running, key)
	s.recent[key] = j
	for k, old := range s.recent {
		if time.Since(old.state().finishedAt) > recentResultTTL {
			delete(s.recent, k)
		}
	}
}

// takeRecent hands over a fetch that finished in the last minute, once. It is
// how a details page that reloads on completion shows that fetch's result even
// when there is nothing in the cache to show: an error, or a report too
// incomplete to cache.
func (s *Server) takeRecent(login string, window contrib.Range) (jobState, bool) {
	key := jobKey(login, window)
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	j, ok := s.recent[key]
	if !ok {
		return jobState{}, false
	}
	delete(s.recent, key)
	st := j.state()
	if time.Since(st.finishedAt) > recentResultTTL {
		return jobState{}, false
	}
	return st, true
}

// Close cancels the fetches still running and waits for them to stop.
func (s *Server) Close() {
	s.jobsMu.Lock()
	for _, j := range s.running {
		j.cancel()
	}
	s.jobsMu.Unlock()
	s.jobsWG.Wait()
}
