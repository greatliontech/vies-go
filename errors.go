package vies

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// Sentinel errors for matching service failures with errors.Is. The
// underlying error is always a *ServiceError (for failures reported by the
// service) or an *HTTPError (for non-200 responses); the sentinels classify
// the service's error codes.
var (
	// ErrInvalidInput reports input the service (or the client's local
	// validation) rejected: unknown country code, malformed VAT number, or
	// invalid requester details.
	ErrInvalidInput = errors.New("vies: invalid input")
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

// Is maps service error codes to the package's sentinel errors.
func (e *ServiceError) Is(target error) bool {
	switch target {
	case ErrInvalidInput:
		return e.Code == "INVALID_INPUT" || e.Code == "INVALID_REQUESTER_INFO" ||
			strings.HasPrefix(e.Code, "VOW-ERR-")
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

// isTransient classifies any error from a request attempt for the retry
// loop. It deliberately does not special-case context errors: an
// http.Client-level timeout surfaces wrapped as context.DeadlineExceeded
// inside a *url.Error yet is a transport failure worth retrying, while the
// caller's own context dying is caught by doJSON's ctx.Err() guard before
// classification is consulted.
func isTransient(err error) bool {
	if se, ok := errors.AsType[*ServiceError](err); ok {
		return se.Transient()
	}
	if he, ok := errors.AsType[*HTTPError](err); ok {
		return he.Transient()
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		// Network-level failure: connection refused/reset, DNS, TLS, the
		// HTTP client's own timeout, or a failure during the body read.
		// *url.Error and net/http's body-read error types all satisfy
		// net.Error, and everything satisfying it here is transport-level:
		// the service's own failures were handled by the arms above.
		return true
	}
	return false
}
