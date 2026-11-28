package vies

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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

	defaultBackoffBase         = 500 * time.Millisecond
	defaultBackoffCap          = 5 * time.Second
	defaultHTTPTimeout         = 30 * time.Second
	defaultMaxIdleConnsPerHost = 16

	// maxResponseBytes bounds a valid response body; VIES responses are well
	// under 1 MiB, and bodies exceeding this cap fail closed rather than
	// decoding truncated JSON.
	maxResponseBytes      = 1 << 20
	maxErrorBodyBytes     = 4096
	maxResponseDrainBytes = 8192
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

// WithHTTPClient replaces the default HTTP client (which has a 30 s timeout
// and a cloned default transport with MaxIdleConnsPerHost = 16). A nil hc is
// ignored.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.hc = hc
		}
	}
}

// WithBaseURL points the client at a different endpoint, e.g. a test server.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithRateLimit replaces the default limit of 10 requests/second, burst 10.
// Non-positive, NaN, infinite, or rate.Inf perSecond values disable rate
// limiting; otherwise burst values below 1 are clamped to 1.
func WithRateLimit(perSecond float64, burst int) Option {
	return func(c *Client) {
		if !(perSecond > 0) || math.IsInf(perSecond, 1) || perSecond >= float64(rate.Inf) {
			c.limiter = nil
			return
		}
		c.limiter = rate.NewLimiter(rate.Limit(perSecond), max(burst, 1))
	}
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

func defaultHTTPClient() *http.Client {
	var rt http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := dt.Clone()
		tr.MaxIdleConnsPerHost = defaultMaxIdleConnsPerHost
		rt = tr
	}
	return &http.Client{
		Timeout:   defaultHTTPTimeout,
		Transport: rt,
	}
}

// New returns a Client for the official VIES service with the default
// resilience layer: rate limiting (10 req/s, burst 10), 3 attempts on
// transient failures, and a 1-hour result cache.
func New(opts ...Option) *Client {
	c := &Client{
		baseURL:     DefaultBaseURL,
		hc:          defaultHTTPClient(),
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
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !errors.Is(err, ctxErr) {
				return nil, ctxErr
			}
			return nil, err
		}
		if !isTransient(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// wireEnvelope is the failure shape of CommonResponse as the service sends
// it on any status (200, 400, 500): {"actionSucceed": false,
// "errorWrappers": [...]}. Both fields stay raw during envelope detection so
// malformed sibling or duplicate values cannot mask an explicit
// actionSucceed: false failure.
type wireEnvelope struct {
	ActionSucceed json.RawMessage `json:"actionSucceed"`
	ErrorWrappers json.RawMessage `json:"errorWrappers"`
}

func (c *Client) doOnce(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if c.limiter != nil {
		if err := c.limiter.Wait(ctx); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				if errors.Is(ctx.Err(), context.Canceled) {
					err = fmt.Errorf("%w: %w", err, context.Canceled)
				} else {
					err = fmt.Errorf("%w: %w", err, context.DeadlineExceeded)
				}
			}
			return nil, &rateLimitError{err: err}
		}
	} else if err := ctx.Err(); err != nil {
		return nil, err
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, &bodyReadError{err: err}
	}
	if len(data) > maxResponseBytes {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
		return nil, fmt.Errorf("vies: response body exceeds %d bytes", maxResponseBytes)
	}
	// The spec declares the CommonResponse failure envelope for 200, 400,
	// and 500 alike, so envelope detection runs before the status check.
	var env wireEnvelope
	if err := json.Unmarshal(data, &env); err == nil &&
		bytes.Equal(bytes.TrimSpace(env.ActionSucceed), []byte("false")) {
		se := &ServiceError{Code: "UNKNOWN"}
		var rawWrappers []json.RawMessage
		if json.Unmarshal(env.ErrorWrappers, &rawWrappers) == nil {
			for _, raw := range rawWrappers {
				var ew struct {
					Error   json.RawMessage `json:"error"`
					Message json.RawMessage `json:"message"`
				}
				if json.Unmarshal(raw, &ew) != nil {
					continue
				}
				var msg string
				_ = json.Unmarshal(ew.Message, &msg)
				var code string
				if json.Unmarshal(ew.Error, &code) == nil && strings.TrimSpace(code) != "" {
					se.Code = code
					se.Message = msg
					break
				}
				if se.Message == "" {
					se.Message = msg
				}
			}
		}
		return nil, se
	}
	if resp.StatusCode != http.StatusOK {
		errBody := data
		if len(errBody) > maxErrorBodyBytes {
			errBody = errBody[:maxErrorBodyBytes]
		}
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	return data, nil
}

// unmarshalWire decodes a 200 CheckVATResponse while requiring an explicit
// non-null "valid" boolean on the wire, preventing empty or non-VIES HTTP 200
// JSON payloads from synthesizing Valid == false.
func (r *CheckVATResponse) unmarshalWire(data []byte) error {
	var wire struct {
		CheckVATResponse
		Valid *bool `json:"valid"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Valid == nil {
		return errors.New(`missing required field "valid"`)
	}
	*r = wire.CheckVATResponse
	r.Valid = *wire.Valid
	return nil
}

// unmarshalWire decodes a 200 StatusInformationResponse while requiring an
// explicit non-null "vow.available" boolean on the wire, preventing empty or
// incomplete HTTP 200 JSON payloads from synthesizing Available == false.
func (r *StatusInformationResponse) unmarshalWire(data []byte) error {
	var wire struct {
		VOW       json.RawMessage `json:"vow"`
		Countries []CountryStatus `json:"countries"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var vow struct {
		Available *bool `json:"available"`
	}
	if err := json.Unmarshal(wire.VOW, &vow); err != nil {
		return err
	}
	if vow.Available == nil {
		return errors.New(`missing required field "vow.available"`)
	}
	var out StatusInformationResponse
	out.VOW.Available = *vow.Available
	out.Countries = wire.Countries
	*r = out
	return nil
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
