package vies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestServiceErrorString(t *testing.T) {
	withMsg := &ServiceError{Code: "MS_UNAVAILABLE", Message: "try later"}
	if got, want := withMsg.Error(), "vies: service error MS_UNAVAILABLE: try later"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	bare := &ServiceError{Code: "TIMEOUT"}
	if got, want := bare.Error(), "vies: service error TIMEOUT"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestHTTPErrorString(t *testing.T) {
	e := &HTTPError{StatusCode: 503}
	if got := e.Error(); !strings.Contains(got, "503") {
		t.Errorf("Error() = %q, want status code present", got)
	}
}

func TestHTTPErrorTransient(t *testing.T) {
	for _, tt := range []struct {
		status    int
		transient bool
	}{
		{200, false},
		{400, false},
		{404, false},
		{428, false},
		{429, true},
		{430, false},
		{499, false},
		{500, true},
		{503, true},
	} {
		e := &HTTPError{StatusCode: tt.status}
		if e.Transient() != tt.transient {
			t.Errorf("status %d: Transient() = %v, want %v", tt.status, e.Transient(), tt.transient)
		}
	}
}

func TestIsTransientClassification(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"bare context canceled", context.Canceled, false},
		// context.DeadlineExceeded satisfies net.Error with Timeout()=true.
		// Classification only runs once doJSON has ruled out the caller's
		// context, so any bare/transport deadline error it sees is transport-level.
		{"bare deadline exceeded", context.DeadlineExceeded, true},
		// A rate-limiter deadline rejection wraps context.DeadlineExceeded
		// while ctx.Err() is still nil, and must never be retried.
		{"rate limit deadline rejection", &rateLimitError{err: fmt.Errorf("wait: %w", context.DeadlineExceeded)}, false},
		// A deadline inside a transport error is the HTTP client's own
		// timeout — transient. The caller's context dying is excluded by
		// doJSON's ctx.Err() guard, never by classification.
		{"deadline inside transport error", &url.Error{Op: "Post", URL: "x", Err: context.DeadlineExceeded}, true},
		{"network failure", &url.Error{Op: "Post", URL: "x", Err: io.EOF}, true},
		// A reset mid-body-read surfaces as *net.OpError with
		// Timeout() == false — still a transport failure.
		{"reset during body read", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, true},
		{"premature EOF during body read", &bodyReadError{err: io.ErrUnexpectedEOF}, true},
		{"client timeout during body read", &bodyReadError{err: context.DeadlineExceeded}, true},
		{"canceled context during body read", &bodyReadError{err: context.Canceled}, false},
		{"transient service error", &ServiceError{Code: "MS_UNAVAILABLE"}, true},
		{"permanent service error", &ServiceError{Code: "INVALID_INPUT"}, false},
		{"permanent requester error", &ServiceError{Code: "INVALID_REQUESTER_INFO"}, false},
		{"permanent gateway error", &ServiceError{Code: "VOW-ERR-1"}, false},
		{"transient http error", &HTTPError{StatusCode: 502}, true},
		{"permanent http error", &HTTPError{StatusCode: 400}, false},
		{"unknown error", errors.New("mystery"), false},
	} {
		if got := isTransient(tt.err); got != tt.transient {
			t.Errorf("%s: isTransient = %v, want %v", tt.name, got, tt.transient)
		}
	}
}
