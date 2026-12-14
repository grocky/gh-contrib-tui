package ghapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/config"
)

// sleepRecorder stands in for waiting: it records each wait and returns at once.
type sleepRecorder struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *sleepRecorder) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = append(s.waits, d)
	return ctx.Err()
}

func (s *sleepRecorder) recorded() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.waits...)
}

type limitedResponse struct {
	status  int
	headers map[string]string
	body    string
}

var secondaryLimit = limitedResponse{
	status: http.StatusForbidden,
	body:   `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`,
}

// scriptedServer answers each request with the next scripted response, then
// with a successful viewer lookup once the script runs out.
func scriptedServer(t *testing.T, script ...limitedResponse) (*Client, *sleepRecorder, *int) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		n := calls
		calls++
		mu.Unlock()
		if n < len(script) {
			for k, v := range script[n].headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(script[n].status)
			io.WriteString(w, script[n].body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, viewerPayload)
	}))
	t.Cleanup(srv.Close)

	sleeps := &sleepRecorder{}
	client := New(
		WithConfig(config.Config{Host: "github.example.com", GraphQLURL: srv.URL + "/api/graphql", RestBase: srv.URL + "/api/v3/"}),
		WithTokenResolver(staticTokens("test-token")),
		withSleep(sleeps.sleep),
		withClock(func() time.Time { return time.Unix(1_800_000_000, 0) }),
	)
	return client, sleeps, &calls
}

func TestRateLimit_RetriesAfterTheWaitGitHubAsksFor(t *testing.T) {
	limited := secondaryLimit
	limited.headers = map[string]string{"Retry-After": "7"}
	client, sleeps, calls := scriptedServer(t, limited)

	person, err := client.Viewer(t.Context())
	if err != nil || person.Login == "" {
		t.Fatalf("Viewer() = %+v, %v; want the viewer after one retry", person, err)
	}
	if got := sleeps.recorded(); len(got) != 1 || got[0] != 7*time.Second {
		t.Errorf("waits = %v, want [7s]", got)
	}
	if *calls != 2 {
		t.Errorf("requests = %d, want 2", *calls)
	}
}

func TestRateLimit_BacksOffExponentiallyWithoutAWaitHeader(t *testing.T) {
	client, sleeps, _ := scriptedServer(t, secondaryLimit, secondaryLimit)

	if _, err := client.Viewer(t.Context()); err != nil {
		t.Fatalf("Viewer() error = %v, want success on the third attempt", err)
	}
	want := []time.Duration{time.Minute, 2 * time.Minute}
	if got := sleeps.recorded(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestRateLimit_WaitsForThePrimaryLimitToReset(t *testing.T) {
	reset := time.Unix(1_800_000_000, 0).Add(90 * time.Second)
	client, sleeps, _ := scriptedServer(t, limitedResponse{
		status: http.StatusForbidden,
		headers: map[string]string{
			"X-RateLimit-Remaining": "0",
			"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
		},
		body: `{"message":"API rate limit exceeded"}`,
	})

	if _, err := client.Viewer(t.Context()); err != nil {
		t.Fatalf("Viewer() error = %v", err)
	}
	if got := sleeps.recorded(); len(got) != 1 || got[0] != 91*time.Second {
		t.Errorf("waits = %v, want [91s]: until the reset, plus a second for clock skew", got)
	}
}

func TestRateLimit_GivesUpRatherThanWaitingTooLong(t *testing.T) {
	reset := time.Unix(1_800_000_000, 0).Add(40 * time.Minute)
	limited := limitedResponse{
		status: http.StatusForbidden,
		headers: map[string]string{
			"X-RateLimit-Remaining": "0",
			"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
		},
		body: `{"message":"API rate limit exceeded"}`,
	}
	// GraphQL is limited, and so is the REST fallback.
	client, sleeps, _ := scriptedServer(t, limited, limited)

	_, err := client.Viewer(t.Context())
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("Viewer() error = %v, want ErrRateLimited", err)
	}
	if got := sleeps.recorded(); len(got) != 0 {
		t.Errorf("waits = %v, want none for a reset 40 minutes away", got)
	}
}

func TestRateLimit_GivesUpAfterRepeatedLimits(t *testing.T) {
	script := make([]limitedResponse, 2*maxRateLimitAttempts)
	for i := range script {
		script[i] = secondaryLimit
	}
	client, _, _ := scriptedServer(t, script...)

	if _, err := client.Viewer(t.Context()); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("Viewer() error = %v, want ErrRateLimited", err)
	}
}

// A 403 is also how GitHub says "you may not see this". Retrying that would
// only make the user wait for the same answer.
func TestRateLimit_LeavesOtherForbiddenResponsesAlone(t *testing.T) {
	client, sleeps, _ := scriptedServer(t,
		limitedResponse{status: http.StatusForbidden, body: `{"message":"Resource not accessible by integration"}`},
	)

	_, _ = client.Viewer(t.Context())
	if got := sleeps.recorded(); len(got) != 0 {
		t.Errorf("waits = %v, want none for a permission error", got)
	}
}
