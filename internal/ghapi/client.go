// Package ghapi talks to the GitHub GraphQL and REST APIs and returns domain
// values from the contrib package. It owns credential fallback: every request
// walks the available token candidates until one authenticates.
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
	"golang.org/x/oauth2"

	"github.com/grocky/gh-contrib-tui/internal/auth"
	"github.com/grocky/gh-contrib-tui/internal/config"
	"github.com/grocky/gh-contrib-tui/internal/logging"
)

// ErrUserNotFound is returned when the queried login is missing or the token
// cannot see it.
var ErrUserNotFound = errors.New("user not found or inaccessible")

// TokenResolver supplies the ordered token candidates a Client will try.
type TokenResolver func() ([]auth.Candidate, error)

// Client queries GitHub for contribution data and user suggestions.
type Client struct {
	cfg    config.Config
	tokens TokenResolver
	logf   logging.Logf

	// sleep and now are the clock rate-limit waits run on; tests replace them.
	sleep func(context.Context, time.Duration) error
	now   func() time.Time

	// searches paces search requests across every fetch using this client.
	searches *searchPacer
}

// Option customizes a Client.
type Option func(*Client)

// WithConfig overrides the auto-resolved GitHub deployment.
func WithConfig(cfg config.Config) Option {
	return func(c *Client) { c.cfg = cfg }
}

// WithTokenResolver overrides how tokens are discovered.
func WithTokenResolver(r TokenResolver) Option {
	return func(c *Client) { c.tokens = r }
}

// WithLogger attaches a progress logger.
func WithLogger(logf logging.Logf) Option {
	return func(c *Client) { c.logf = logging.OrNop(logf) }
}

// New builds a Client. By default it resolves the GitHub host from the
// environment and discovers tokens from the environment and the gh CLI.
func New(opts ...Option) *Client {
	c := &Client{
		cfg:    config.Resolve(),
		tokens: auth.ResolveCandidates,
		logf:   logging.Nop,
		sleep:  sleepContext,
		now:    time.Now,
	}
	c.searches = newSearchPacer(searchInterval,
		func() time.Time { return c.now() },
		func(ctx context.Context, d time.Duration) error { return c.sleep(ctx, d) })
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// withSearchInterval overrides how far apart searches are held, for tests.
func withSearchInterval(d time.Duration) Option {
	return func(c *Client) { c.searches.interval = d }
}

// withSleep replaces how rate-limit waits wait, for tests.
func withSleep(sleep func(context.Context, time.Duration) error) Option {
	return func(c *Client) { c.sleep = sleep }
}

// withClock replaces the clock rate-limit resets are measured against, for
// tests.
func withClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// Config reports the resolved GitHub deployment.
func (c *Client) Config() config.Config { return c.cfg }

// withTokens runs call against each token candidate in turn, advancing to the
// next candidate only when the failure looks like an authentication problem.
func withTokens[T any](c *Client, ctx context.Context, label string, call func(*http.Client) (T, error)) (T, error) {
	return withTokensReporting(c, ctx, label, noProgress, call)
}

// withTokensReporting is withTokens with rate-limit waits reported to
// progress.
func withTokensReporting[T any](c *Client, ctx context.Context, label string, progress Progress, call func(*http.Client) (T, error)) (T, error) {
	var zero T
	candidates, err := c.tokens()
	if err != nil {
		return zero, err
	}
	for i, candidate := range candidates {
		c.logf("[gray]%s token source=%s (attempt %d/%d) fingerprint=%s[-]",
			label, candidate.Source, i+1, len(candidates), candidate.Fingerprint())

		httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: candidate.Token}))
		httpClient.Transport = &rateLimitTransport{
			base:     httpClient.Transport,
			progress: progress,
			sleep:    c.sleep,
			now:      c.now,
		}
		result, err := call(httpClient)
		if err == nil {
			return result, nil
		}
		if isUnauthorized(err) && i < len(candidates)-1 {
			c.logf("[yellow]%s unauthorized with %s, trying next token source[-]", label, candidate.Source)
			continue
		}
		return zero, err
	}
	return zero, fmt.Errorf("%s failed for all token sources; refresh credentials", label)
}

func (c *Client) newGraphQLClient(httpClient *http.Client) *githubv4.Client {
	if c.cfg.IsDotcom() {
		return githubv4.NewClient(httpClient)
	}
	return githubv4.NewEnterpriseClient(c.cfg.GraphQLURL, httpClient)
}

func (c *Client) newRESTClient(httpClient *http.Client) (*github.Client, error) {
	if c.cfg.IsDotcom() {
		return github.NewClient(httpClient), nil
	}
	return github.NewClient(httpClient).WithEnterpriseURLs(c.cfg.RestBase, c.cfg.UploadBase)
}

// isUnauthorized reports whether an API error looks like a credential problem
// worth retrying with a different token.
func isUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	var errResp *github.ErrorResponse
	if errors.As(err, &errResp) && errResp.Response != nil {
		return errResp.Response.StatusCode == http.StatusUnauthorized
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "401") ||
		strings.Contains(s, "unauthorized") ||
		strings.Contains(s, "bad credentials")
}
