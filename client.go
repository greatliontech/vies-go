package vies

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// DefaultBaseURL is the production endpoint of the official VIES REST API.
const DefaultBaseURL = "https://ec.europa.eu/taxation_customs/vies/rest-api"

// Defaults for the resilience layer. The rate limit follows the service's
// published guideline of about 10 requests per second per client.
const (
	DefaultRateLimit   = 10.0
	DefaultBurst       = 10
	DefaultMaxAttempts = 3
	DefaultCacheTTL    = time.Hour
	DefaultCacheSize   = 10000

	defaultBackoffBase = 500 * time.Millisecond
	defaultBackoffCap  = 5 * time.Second
	defaultHTTPTimeout = 30 * time.Second

	// maxResponseBytes bounds how much of a response body is read; VIES
	// responses are well under 1 MiB.
	maxResponseBytes = 1 << 20
)

// Client is a VIES API client. It is safe for concurrent use; the rate
// limiter and cache are shared across all calls on the same Client.
type Client struct {
	baseURL     string
	hc          *http.Client
	limiter     *rate.Limiter
	maxAttempts int
	backoffBase time.Duration
	backoffCap  time.Duration
	cache       *ttlCache
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient replaces the default HTTP client (which has a 30 s timeout).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.hc = hc }
}

// WithBaseURL points the client at a different endpoint, e.g. a test server.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithRateLimit replaces the default limit of 10 requests/second, burst 10.
func WithRateLimit(perSecond float64, burst int) Option {
	return func(c *Client) { c.limiter = rate.NewLimiter(rate.Limit(perSecond), burst) }
}

// WithoutRateLimit disables client-side rate limiting. The service blocks
// IPs that exceed its soft limit; only disable this if the caller limits
// request rate itself.
func WithoutRateLimit() Option {
	return func(c *Client) { c.limiter = nil }
}

// WithRetries sets the total number of attempts per call (minimum 1).
// Only transient failures are retried.
func WithRetries(maxAttempts int) Option {
	return func(c *Client) { c.maxAttempts = max(maxAttempts, 1) }
}

// WithoutRetries disables retries; every call makes exactly one attempt.
func WithoutRetries() Option {
	return WithRetries(1)
}

// WithCache replaces the default result cache (TTL 1 hour, 10 000 entries).
func WithCache(ttl time.Duration, maxEntries int) Option {
	return func(c *Client) { c.cache = newTTLCache(ttl, maxEntries, time.Now) }
}

// WithoutCache disables the result cache.
func WithoutCache() Option {
	return func(c *Client) { c.cache = nil }
}

// New returns a Client for the official VIES service with the default
// resilience layer: rate limiting (10 req/s, burst 10), 3 attempts on
// transient failures, and a 1-hour result cache.
func New(opts ...Option) *Client {
	c := &Client{
		baseURL:     DefaultBaseURL,
		hc:          &http.Client{Timeout: defaultHTTPTimeout},
		limiter:     rate.NewLimiter(rate.Limit(DefaultRateLimit), DefaultBurst),
		maxAttempts: DefaultMaxAttempts,
		backoffBase: defaultBackoffBase,
		backoffCap:  defaultBackoffCap,
		cache:       newTTLCache(DefaultCacheTTL, DefaultCacheSize, time.Now),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// doJSON performs one API call with rate limiting and bounded retries, and
// returns the raw response body of the first successful attempt.
func (c *Client) doJSON(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < c.maxAttempts; attempt++ {
		if attempt > 0 {
			if err := c.backoff(ctx, attempt); err != nil {
				return nil, err
			}
		}
		data, err := c.doOnce(ctx, method, path, body)
		if err == nil {
			return data, nil
		}
		// The caller's context dying always ends the call, checked here
		// rather than by error identity: an http.Client-level timeout also
		// surfaces as context.DeadlineExceeded, and that one is a transport
		// failure worth retrying.
		if ctx.Err() != nil || !isTransient(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// wireEnvelope is the failure shape of CommonResponse as the service sends
// it on any status (200, 400, 500): {"actionSucceed": false,
// "errorWrappers": [...]}. It differs from the generated CommonResponse in
// one load-bearing way: ActionSucceed is a pointer, because successful
// response bodies carry no actionSucceed field at all and only its explicit
// false may be read as failure.
type wireEnvelope struct {
	ActionSucceed *bool         `json:"actionSucceed"`
	ErrorWrappers ErrorWrappers `json:"errorWrappers"`
}

func (c *Client) doOnce(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if c.limiter != nil {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	// The spec declares the CommonResponse failure envelope for 200, 400,
	// and 500 alike, so envelope detection runs before the status check.
	var env wireEnvelope
	if err := json.Unmarshal(data, &env); err == nil &&
		env.ActionSucceed != nil && !*env.ActionSucceed {
		se := &ServiceError{Code: "UNKNOWN"}
		if len(env.ErrorWrappers) > 0 {
			se.Code = env.ErrorWrappers[0].Error
			se.Message = env.ErrorWrappers[0].Message
		}
		return nil, se
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(data)}
	}
	return data, nil
}

// backoffDelay computes the delay before retry number attempt (1-based):
// exponential growth from base capped at maxDelay, then jittered into
// [d/2, d] to avoid retry synchronization.
func backoffDelay(base, maxDelay time.Duration, attempt int) time.Duration {
	// Clamp before shifting: a large attempt number would overflow the
	// shift into a negative duration and feed rand.N a non-positive span.
	// An over-width right shift saturates to 0 in Go, so the comparison
	// alone rejects every overflowing attempt.
	d := maxDelay
	if s := uint(attempt - 1); base <= maxDelay>>s {
		d = base << s
	}
	return d/2 + rand.N(d/2+1)
}

// backoff sleeps before retry number attempt (1-based), honoring ctx.
func (c *Client) backoff(ctx context.Context, attempt int) error {
	t := time.NewTimer(backoffDelay(c.backoffBase, c.backoffCap, attempt))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
