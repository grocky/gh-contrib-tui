package ghapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrRateLimited reports that GitHub kept refusing a request for exceeding a
// rate limit, and the client stopped waiting for it to lift. It is temporary:
// the same request will succeed later.
var ErrRateLimited = errors.New("GitHub rate limit")

const (
	// maxRateLimitAttempts is how many times one request is sent before a
	// rate limit is reported rather than waited out.
	maxRateLimitAttempts = 4

	// maxRateLimitWait is the longest a single wait may be. A primary limit can
	// take most of an hour to reset, and nobody watches a spinner that long.
	maxRateLimitWait = 5 * time.Minute

	// secondaryLimitBackoff is the first wait when GitHub names no time: its
	// documentation asks for at least a minute, doubling on each repeat.
	secondaryLimitBackoff = time.Minute
)

// Progress receives short, human-readable descriptions of what a fetch is
// doing, for a front end to show while it waits.
type Progress func(message string)

func noProgress(string) {}

// rateLimitTransport waits out GitHub's rate limits the way its documentation
// asks: the Retry-After it names, else until the primary limit resets, else a
// minute, doubling each time. It sits beneath both the REST and GraphQL
// clients, so every request a fetch makes is covered, and says when it is
// waiting so that a long pause does not look like a hang.
type rateLimitTransport struct {
	base     http.RoundTripper
	progress Progress
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
}

func (t *rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		attemptReq := req
		if attempt > 1 {
			var err error
			if attemptReq, err = rewind(req); err != nil {
				return nil, err
			}
		}

		resp, err := t.base.RoundTrip(attemptReq)
		if err != nil {
			return nil, err
		}
		wait, reason, limited := rateLimitWait(resp, attempt, t.now())
		if !limited {
			return resp, nil
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if attempt >= maxRateLimitAttempts {
			return nil, fmt.Errorf("%w: %s, still refused after %d attempts", ErrRateLimited, reason, attempt)
		}
		if wait > maxRateLimitWait {
			return nil, fmt.Errorf("%w: %s, and it lifts in %s", ErrRateLimited, reason, wait.Round(time.Minute))
		}
		t.progress(fmt.Sprintf("%s · retrying in %s", reason, wait.Round(time.Second)))
		if err := t.sleep(req.Context(), wait); err != nil {
			return nil, err
		}
	}
}

// rewind makes a fresh copy of a request for another attempt. A body can be
// read once, so a retry needs GetBody, which net/http sets for the in-memory
// bodies both GitHub clients send.
func rewind(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return clone, nil
	}
	if req.GetBody == nil {
		return nil, fmt.Errorf("%w: cannot resend %s %s", ErrRateLimited, req.Method, req.URL.Path)
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	clone.Body = body
	return clone, nil
}

// rateLimitWait decides whether a response is a rate limit and, if so, how
// long to wait before asking again.
func rateLimitWait(resp *http.Response, attempt int, now time.Time) (time.Duration, string, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, "", false
	}

	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, "GitHub rate limit reached", true
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			// A second's grace: the reset is whole seconds, and clocks drift.
			wait := max(time.Unix(reset, 0).Sub(now)+time.Second, time.Second)
			return wait, "GitHub's hourly rate limit is used up", true
		}
	}

	// Without either header, only the message tells a secondary limit apart
	// from a 403 that means "not allowed", which must not be retried.
	if resp.StatusCode == http.StatusForbidden && !mentionsRateLimit(resp) {
		return 0, "", false
	}
	return secondaryLimitBackoff << (attempt - 1), "GitHub rate limit reached", true
}

// mentionsRateLimit peeks at an error body, leaving it readable for whoever
// handles the response next.
func mentionsRateLimit(resp *http.Response) bool {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return err == nil && strings.Contains(strings.ToLower(string(body)), "rate limit")
}

// sleepContext waits for d, or until ctx is done.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
