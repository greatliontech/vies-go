package vies

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Sentinel errors for matching failures with errors.Is. Service-reported
// failures wrap a *ServiceError (or *HTTPError for non-200 responses without
// the failure envelope); ErrInvalidInput and ErrInvalidRequester are also
// returned directly by local input validation without an underlying
// *ServiceError or *HTTPError.
var (
	// ErrInvalidInput reports target VAT input rejected by the service
	// (INVALID_INPUT) or by local validation: unserved country code or empty
	// or malformed VAT number.
	ErrInvalidInput = errors.New("vies: invalid input")
	// ErrInvalidRequester reports requester identification rejected by the
	// service (INVALID_REQUESTER_INFO) or by local consultation validation
	// (for example, a domestic VAT number not enrolled for intra-EU VIES
	// consultations). The target VAT number itself may still be valid via a
	// plain CheckVAT call.
	ErrInvalidRequester = errors.New("vies: invalid requester")
	// ErrMSUnavailable reports that the queried member state's database is
	// temporarily unavailable.
	ErrMSUnavailable = errors.New("vies: member state service unavailable")
	// ErrServiceUnavailable reports that the VIES service itself is down.
	ErrServiceUnavailable = errors.New("vies: service unavailable")
	// ErrTimeout reports that the member state did not answer in time.
	ErrTimeout = errors.New("vies: member state service timeout")
	// ErrIPBlocked reports that the service has blocked the caller's IP.
	ErrIPBlocked = errors.New("vies: requester IP is blocked")
	// ErrVATBlocked reports that the service refuses queries for this VAT
	// number.
	ErrVATBlocked = errors.New("vies: VAT number is blocked")
	// ErrTooManyRequests reports that a concurrent-request limit of the
	// service was exceeded.
	ErrTooManyRequests = errors.New("vies: too many requests")
)

// ServiceError is a failure reported by the VIES service in its response
// body. Code is the verbatim service error code (e.g. "MS_UNAVAILABLE").
type ServiceError struct {
	Code    string
	Message string
}

func (e *ServiceError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("vies: service error %s: %s", e.Code, e.Message)
	}
	return "vies: service error " + e.Code
}

// Transient reports whether the failure is worth retrying. Unknown codes are
// permanent.
func (e *ServiceError) Transient() bool {
	switch e.Code {
	case "MS_UNAVAILABLE", "SERVICE_UNAVAILABLE", "TIMEOUT",
		"GLOBAL_MAX_CONCURRENT_REQ", "GLOBAL_MAX_CONCURRENT_REQ_TIME",
		"MS_MAX_CONCURRENT_REQ", "MS_MAX_CONCURRENT_REQ_TIME":
		return true
	}
	return false
}

// Is maps service error codes to the package's sentinel errors. Internal
// gateway faults such as VOW-ERR-* remain inspectable via *ServiceError
// without matching target or requester input sentinels.
func (e *ServiceError) Is(target error) bool {
	switch target {
	case ErrInvalidInput:
		return e.Code == "INVALID_INPUT"
	case ErrInvalidRequester:
		return e.Code == "INVALID_REQUESTER_INFO"
	case ErrMSUnavailable:
		return e.Code == "MS_UNAVAILABLE"
	case ErrServiceUnavailable:
		return e.Code == "SERVICE_UNAVAILABLE"
	case ErrTimeout:
		return e.Code == "TIMEOUT"
	case ErrIPBlocked:
		return e.Code == "IP_BLOCKED"
	case ErrVATBlocked:
		return e.Code == "VAT_BLOCKED"
	case ErrTooManyRequests:
		return e.Code == "GLOBAL_MAX_CONCURRENT_REQ" || e.Code == "GLOBAL_MAX_CONCURRENT_REQ_TIME" ||
			e.Code == "MS_MAX_CONCURRENT_REQ" || e.Code == "MS_MAX_CONCURRENT_REQ_TIME"
	}
	return false
}

// HTTPError is a non-200 HTTP response from the service.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("vies: unexpected HTTP status %d", e.StatusCode)
}

// Transient reports whether the failure is worth retrying.
func (e *HTTPError) Transient() bool {
	return e.StatusCode == 429 || e.StatusCode >= 500
}

// rateLimitError wraps a client-side rate-limiter admission failure. It
// distinguishes caller-deadline admission rejection (which wraps
// context.DeadlineExceeded while ctx.Err() may still be nil) from an
// http.Client transport timeout so the retry loop never sleeps on a doomed
// caller deadline.
type rateLimitError struct {
	err error
}

func (e *rateLimitError) Error() string {
	return "vies: rate limit: " + e.err.Error()
}

func (e *rateLimitError) Unwrap() error {
	return e.err
}

// bodyReadError wraps an error encountered while reading an HTTP response
// body, including mid-stream drops such as io.ErrUnexpectedEOF or HTTP/2
// stream resets that do not implement net.Error.
type bodyReadError struct {
	err error
}

func (e *bodyReadError) Error() string {
	return "vies: reading response body: " + e.err.Error()
}

func (e *bodyReadError) Unwrap() error {
	return e.err
}

// isTransient classifies any error from a request attempt for the retry
// loop. It deliberately does not special-case bare context.DeadlineExceeded:
// an http.Client-level timeout surfaces wrapped as context.DeadlineExceeded
// inside a *url.Error yet is a transport failure worth retrying, while the
// caller's own context dying is caught by doJSON's ctx.Err() guard (and
// pre-expiry limiter rejections by *rateLimitError) before net.Error is
// consulted.
func isTransient(err error) bool {
	if se, ok := errors.AsType[*ServiceError](err); ok {
		return se.Transient()
	}
	if he, ok := errors.AsType[*HTTPError](err); ok {
		return he.Transient()
	}
	if _, ok := errors.AsType[*rateLimitError](err); ok {
		return false
	}
	if bre, ok := errors.AsType[*bodyReadError](err); ok {
		return !errors.Is(bre.err, context.Canceled)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		// Network-level failure: connection refused/reset, DNS, TLS, or the
		// HTTP client's own timeout during request dispatch.
		return true
	}
	return false
}
