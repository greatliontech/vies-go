package vies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

const validCheckBody = `{
  "countryCode" : "BE",
  "vatNumber" : "0417497106",
  "requestDate" : "2026-07-31T11:36:50.816Z",
  "valid" : true,
  "requestIdentifier" : "",
  "name" : "NV Anheuser-Busch InBev",
  "address" : "Brouwerijplein 1\n3000 Leuven",
  "traderName" : "---",
  "traderStreet" : "---",
  "traderPostalCode" : "---",
  "traderCity" : "---",
  "traderCompanyType" : "---",
  "traderNameMatch" : "NOT_PROCESSED",
  "traderStreetMatch" : "NOT_PROCESSED",
  "traderPostalCodeMatch" : "NOT_PROCESSED",
  "traderCityMatch" : "NOT_PROCESSED",
  "traderCompanyTypeMatch" : "NOT_PROCESSED"
}`

const invalidCheckBody = `{
  "countryCode" : "BE",
  "vatNumber" : "0000000000",
  "requestDate" : "2026-07-31T11:36:50.816Z",
  "valid" : false,
  "requestIdentifier" : "",
  "name" : "---",
  "address" : "---"
}`

func serviceErrorBody(code, message string) string {
	if message == "" {
		return fmt.Sprintf(`{"actionSucceed": false, "errorWrappers": [{"error": %q}]}`, code)
	}
	return fmt.Sprintf(`{"actionSucceed": false, "errorWrappers": [{"error": %q, "message": %q}]}`, code, message)
}

// testClient returns a Client against srv with rate limiting off and
// millisecond backoff so retry tests run fast.
func testClient(srv *httptest.Server, opts ...Option) *Client {
	c := New(append([]Option{WithBaseURL(srv.URL), WithoutRateLimit()}, opts...)...)
	c.backoffBase = time.Millisecond
	c.backoffCap = 2 * time.Millisecond
	return c
}

func TestCheckDecodesResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/check-vat-number" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	res, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	if err != nil {
		t.Fatalf("CheckVAT: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if res.Name != "NV Anheuser-Busch InBev" {
		t.Errorf("Name = %q", res.Name)
	}
	if res.TraderName != "---" {
		t.Errorf(`TraderName = %q, want the verbatim "---" placeholder`, res.TraderName)
	}
	if res.TraderNameMatch != MatchNotProcessed {
		t.Errorf("TraderNameMatch = %q", res.TraderNameMatch)
	}
	want := time.Date(2026, 7, 31, 11, 36, 50, 816e6, time.UTC)
	if !res.RequestDate.Equal(want) {
		t.Errorf("RequestDate = %v, want %v", res.RequestDate, want)
	}
}

func TestCheckInvalidVerdictCached(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, invalidCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv)
	for range 2 {
		res, err := c.CheckVAT(context.Background(), BE, "0000000000")
		if err != nil {
			t.Fatalf("CheckVAT: %v", err)
		}
		if res.Valid {
			t.Fatal("Valid = true, want false")
		}
		if res.VATNumber != "0000000000" {
			t.Errorf("VATNumber = %q, want 0000000000", res.VATNumber)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (explicit valid:false verdict must be cached)", n)
	}
}

func TestMissingRequiredFieldsFailClosed(t *testing.T) {
	badBodies := []string{
		`{}`,
		`{"message":"maintenance"}`,
		`{"valid":null}`,
		`{"vow":null}`,
		`{"vow":{}}`,
		`{"vow":{"available":null}}`,
		`{"vow":{"available":true},"vow":{}}`,
		`null`,
	}

	for _, body := range badBodies {
		t.Run(body, func(t *testing.T) {
			var hits atomic.Int32
			returnValid := atomic.Bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if returnValid.Load() {
					fmt.Fprint(w, validCheckBody)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer srv.Close()

			c := testClient(srv, WithRetries(3))
			ctx := context.Background()

			if res, err := c.CheckVAT(ctx, BE, "0417497106"); err == nil || res != nil {
				t.Fatalf("CheckVAT on %s = (%+v, %v), want (nil, error)", body, res, err)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("CheckVAT server hits = %d, want 1 (malformed 200 payload is permanent)", n)
			}

			// Prove the failed decode did not poison the cache with Valid: false.
			returnValid.Store(true)
			res, err := c.CheckVAT(ctx, BE, "0417497106")
			if err != nil || !res.Valid {
				t.Fatalf("subsequent CheckVAT = (%+v, %v), want valid result", res, err)
			}
			if n := hits.Load(); n != 2 {
				t.Errorf("server hits after recovery = %d, want 2", n)
			}

			returnValid.Store(false)
			req := CheckVATRequest{CountryCode: "BE", VATNumber: "0417497106"}
			if res, err := c.CheckVATNumber(ctx, req); err == nil || res != nil {
				t.Fatalf("CheckVATNumber on %s = (%+v, %v), want (nil, error)", body, res, err)
			}
			if res, err := c.CheckVATTestService(ctx, req); err == nil || res != nil {
				t.Fatalf("CheckVATTestService on %s = (%+v, %v), want (nil, error)", body, res, err)
			}
			if st, err := c.CheckStatus(ctx); err == nil || st != nil {
				t.Fatalf("CheckStatus on %s = (%+v, %v), want (nil, error)", body, st, err)
			}
		})
	}

	// Explicit {"vow":{"available":false}} is a valid negative availability payload.
	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"vow":{"available":false},"countries":[]}`)
	}))
	defer downSrv.Close()
	st, err := testClient(downSrv).CheckStatus(context.Background())
	if err != nil || st == nil || st.VOW.Available {
		t.Fatalf("CheckStatus(available:false) = (%+v, %v), want VOW.Available == false", st, err)
	}
}

func TestEnvelopeEmptyErrorWrappersUsesUnknownCode(t *testing.T) {
	tests := []struct {
		body     string
		wantCode string
		wantMsg  string
	}{
		{`{"actionSucceed": false}`, "UNKNOWN", ""},
		{`{"actionSucceed": false, "errorWrappers": null}`, "UNKNOWN", ""},
		{`{"actionSucceed": false, "errorWrappers": []}`, "UNKNOWN", ""},
		{`{"actionSucceed": false, "errorWrappers": [{}]}`, "UNKNOWN", ""},
		{`{"actionSucceed": false, "errorWrappers": [{"message": "fault"}]}`, "UNKNOWN", "fault"},
		{`{"actionSucceed": false, "errorWrappers": [{"error": "   ", "message": "fault"}]}`, "UNKNOWN", "fault"},
		{`{"actionSucceed": false, "errorWrappers": [123]}`, "UNKNOWN", ""},
		// Malformed errorWrappers object alongside "valid": false must still
		// surface as *ServiceError and never fall through to CheckVATResponse!
		{`{"valid": false, "actionSucceed": false, "errorWrappers": {"error": "MS_UNAVAILABLE"}}`, "UNKNOWN", ""},
		// An earlier malformed duplicate actionSucceed key must not mask a
		// final actionSucceed: false failure alongside "valid": true.
		{`{"actionSucceed": "bad", "actionSucceed": false, "valid": true, "errorWrappers": [{"error": "MS_UNAVAILABLE", "message": "down"}]}`, "MS_UNAVAILABLE", "down"},
		// Valid first wrapper survives a malformed trailing element or non-string message.
		{`{"actionSucceed": false, "errorWrappers": [{"error": "INVALID_INPUT", "message": "bad"}, 123]}`, "INVALID_INPUT", "bad"},
		{`{"actionSucceed": false, "errorWrappers": [{"error": "MS_UNAVAILABLE", "message": 123}]}`, "MS_UNAVAILABLE", ""},
		{`{"actionSucceed": false, "errorWrappers": [{"error": 123, "error": "MS_UNAVAILABLE", "message": "down"}]}`, "MS_UNAVAILABLE", "down"},
		{`{"actionSucceed": false, "errorWrappers": [{"error": 123, "message": "m1"}, {"error": "MS_UNAVAILABLE", "message": "down"}]}`, "MS_UNAVAILABLE", "down"},
		{`{"actionSucceed": false, "errorWrappers": [{"error": 123, "message": "m1"}]}`, "UNKNOWN", "m1"},
		// Non-empty code in a later wrapper wins over an earlier code-less wrapper,
		// and non-blank codes are preserved verbatim while whitespace-only is blank.
		{`{"actionSucceed": false, "errorWrappers": [{"message": "m1"}, {"error": "MS_UNAVAILABLE", "message": "down"}]}`, "MS_UNAVAILABLE", "down"},
		{`{"actionSucceed": false, "errorWrappers": [{"message": "m1"}, {"error": "MS_UNAVAILABLE"}]}`, "MS_UNAVAILABLE", ""},
		{`{"actionSucceed": false, "errorWrappers": [{"error": "   "}, {"error": " VOW-ERR-1 ", "message": "verbatim"}]}`, " VOW-ERR-1 ", "verbatim"},
		// When no wrapper carries a code, keep UNKNOWN and the first non-empty message.
		{`{"actionSucceed": false, "errorWrappers": [123, {}, {"message": "m1"}, {"message": "m2"}]}`, "UNKNOWN", "m1"},
	}

	for _, tt := range tests {
		returnValid := atomic.Bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if returnValid.Load() {
				fmt.Fprint(w, validCheckBody)
				return
			}
			fmt.Fprint(w, tt.body)
		}))
		c := testClient(srv, WithoutRetries())
		res, err := c.CheckVAT(context.Background(), BE, "0417497106")
		if res != nil {
			srv.Close()
			t.Fatalf("body %s: res = %+v, want nil", tt.body, res)
		}
		se, ok := errors.AsType[*ServiceError](err)
		if !ok {
			srv.Close()
			t.Fatalf("body %s: err = %v (%T), want *ServiceError", tt.body, err, err)
		}
		if se.Code != tt.wantCode || se.Message != tt.wantMsg {
			t.Errorf("body %s: got (%q, %q), want (%q, %q)", tt.body, se.Code, se.Message, tt.wantCode, tt.wantMsg)
		}
		// Ensure cache was never poisoned with Valid: false.
		returnValid.Store(true)
		validRes, validErr := c.CheckVAT(context.Background(), BE, "0417497106")
		srv.Close()
		if validErr != nil || !validRes.Valid {
			t.Fatalf("body %s poisoned cache: follow-up CheckVAT = (%+v, %v)", tt.body, validRes, validErr)
		}
	}

	// A later wrapper carrying MS_UNAVAILABLE after a code-less wrapper must
	// be surfaced as transient MS_UNAVAILABLE and retried.
	var retryHits atomic.Int32
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryHits.Add(1) == 1 {
			fmt.Fprint(w, `{"actionSucceed":false,"errorWrappers":[{"message":"m1"},{"error":"MS_UNAVAILABLE","message":"down"}]}`)
			return
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer retrySrv.Close()
	res, err := testClient(retrySrv, WithRetries(3)).CheckVAT(context.Background(), BE, "0417497106")
	if err != nil || !res.Valid {
		t.Fatalf("later-wrapper MS_UNAVAILABLE retry = (%+v, %v), want valid result", res, err)
	}
	if n := retryHits.Load(); n != 2 {
		t.Errorf("later-wrapper MS_UNAVAILABLE hits = %d, want 2", n)
	}
}

func TestOversizedResponseFailsClosed(t *testing.T) {
	const prefix = `{"valid":true,"name":"`
	const suffix = `"}`

	makePayload := func(totalLen int) string {
		pad := totalLen - len(prefix) - len(suffix)
		return prefix + strings.Repeat("A", pad) + suffix
	}

	// Exact 1 MiB boundary succeeds.
	exactSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, makePayload(maxResponseBytes))
	}))
	defer exactSrv.Close()
	res, err := testClient(exactSrv).CheckVAT(context.Background(), BE, "0417497106")
	if err != nil || !res.Valid {
		t.Fatalf("exact 1 MiB response: res=%+v, err=%v; want valid response", res, err)
	}

	// 1 MiB + 1 byte fails closed without decoding truncated bytes — even when
	// the first 1 MiB alone is syntactically complete JSON.
	var overHits atomic.Int32
	overSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		overHits.Add(1)
		fmt.Fprint(w, makePayload(maxResponseBytes)+"\n")
	}))
	defer overSrv.Close()
	res, err = testClient(overSrv, WithRetries(3)).CheckVAT(context.Background(), BE, "0417497106")
	if err == nil || res != nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized response: res=%+v, err=%v; want oversized-response error", res, err)
	}
	if n := overHits.Load(); n != 1 {
		t.Errorf("oversized response hits = %d, want 1 (not retried)", n)
	}
}

func TestHTTPErrorBodyCappedAt4KiB(t *testing.T) {
	for _, size := range []int{maxErrorBodyBytes, maxErrorBodyBytes + 1, 10000} {
		payload := strings.Repeat("X", size)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, payload)
		}))
		_, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
		srv.Close()
		he, ok := errors.AsType[*HTTPError](err)
		if !ok {
			t.Fatalf("size %d: err = %v (%T), want *HTTPError", size, err, err)
		}
		wantLen := min(size, maxErrorBodyBytes)
		if len(he.Body) != wantLen || he.Body != payload[:wantLen] {
			t.Errorf("size %d: len(HTTPError.Body) = %d, want %d", size, len(he.Body), wantLen)
		}
	}
}

func TestCheckServiceFailureIsErrorNotInvalid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, serviceErrorBody("MS_UNAVAILABLE", ""))
	}))
	defer srv.Close()

	res, err := testClient(srv, WithoutRetries()).CheckVAT(context.Background(), DE, "999999999")
	if res != nil {
		t.Fatalf("result = %+v, want nil: a service failure must never carry a validity verdict", res)
	}
	if !errors.Is(err, ErrMSUnavailable) {
		t.Fatalf("err = %v, want ErrMSUnavailable", err)
	}
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		t.Fatalf("err = %T, want *ServiceError", err)
	}
	if !se.Transient() {
		t.Error("MS_UNAVAILABLE should be transient")
	}
}

func TestPermanentErrorNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, serviceErrorBody("INVALID_INPUT", ""))
	}))
	defer srv.Close()

	_, err := testClient(srv).CheckVAT(context.Background(), DE, "999999999")
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (permanent errors must not be retried)", n)
	}
}

func TestUnknownServiceCodeIsPermanent(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, serviceErrorBody("SOME_FUTURE_CODE", "new failure mode"))
	}))
	defer srv.Close()

	_, err := testClient(srv).CheckVAT(context.Background(), DE, "999999999")
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		t.Fatalf("err = %v, want *ServiceError", err)
	}
	if se.Code != "SOME_FUTURE_CODE" || se.Transient() {
		t.Errorf("got code %q transient=%v, want permanent SOME_FUTURE_CODE", se.Code, se.Transient())
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
}

func TestTransientErrorRetriedThenSucceeds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			fmt.Fprint(w, serviceErrorBody("SERVICE_UNAVAILABLE", ""))
			return
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	res, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	if err != nil {
		t.Fatalf("CheckVAT: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2", n)
	}
}

func TestRetriesExhausted(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := testClient(srv, WithRetries(3)).CheckVAT(context.Background(), BE, "0417497106")
	he, ok := errors.AsType[*HTTPError](err)
	if !ok {
		t.Fatalf("err = %v, want *HTTPError", err)
	}
	if he.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("StatusCode = %d", he.StatusCode)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("server hits = %d, want 3 (all attempts consumed)", n)
	}
}

func TestHTTP4xxNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	_, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	if _, ok := errors.AsType[*HTTPError](err); !ok {
		t.Fatalf("err = %v, want *HTTPError", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
}

func TestEnvelopeOnNon200Status(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, serviceErrorBody("INVALID_INPUT", "bad request"))
	}))
	defer srv.Close()

	_, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		t.Fatalf("err = %v (%T), want *ServiceError: the failure envelope is declared for 400/500 too", err, err)
	}
	if se.Code != "INVALID_INPUT" || se.Message != "bad request" {
		t.Errorf("got %q/%q, want verbatim code and message", se.Code, se.Message)
	}
}

func TestServiceErrorClassification(t *testing.T) {
	tests := append(knownServiceCodeSpecs(),
		serviceCodeSpec{code: "VOW-ERR-1"},
		serviceCodeSpec{code: "VOW-ERR-2600"},
		serviceCodeSpec{code: "UNKNOWN"},
	)
	sentinels := allSentinels()
	for _, tt := range tests {
		se := &ServiceError{Code: tt.code}
		if tt.sentinel != nil && !errors.Is(se, tt.sentinel) {
			t.Errorf("%s: does not match %v", tt.code, tt.sentinel)
		}
		for _, other := range sentinels {
			if other != tt.sentinel && errors.Is(se, other) {
				t.Errorf("%s: unexpectedly matches %v", tt.code, other)
			}
		}
		if se.Transient() != tt.transient {
			t.Errorf("%s: Transient() = %v, want %v", tt.code, se.Transient(), tt.transient)
		}
	}
}

func TestRateLimitBoundsConcurrentCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	// Burst 1 at 100 req/s: 4 calls need at least 3 refill intervals of
	// 10 ms each, no matter how many goroutines fire at once.
	c := New(WithBaseURL(srv.URL), WithoutCache(), WithRateLimit(100, 1))
	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := c.CheckVAT(context.Background(), BE, "0417497106"); err != nil {
				t.Errorf("CheckVAT: %v", err)
			}
		})
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("4 calls at 100 req/s burst 1 finished in %v, want >= 30ms", elapsed)
	}
}

func TestCacheServesSecondCall(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv)
	for range 2 {
		res, err := c.CheckVAT(context.Background(), BE, "0417497106")
		if err != nil {
			t.Fatalf("CheckVAT: %v", err)
		}
		if !res.Valid {
			t.Error("Valid = false, want true")
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (second call served from cache)", n)
	}
}

func TestCacheExpiry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	c := testClient(srv)
	c.cache = newTTLCache(time.Hour, 10, clock)

	ctx := context.Background()
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(time.Hour + time.Second)
	mu.Unlock()
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
		t.Fatal(err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2 (expired entry must not be served)", n)
	}
}

func TestCacheNeverStoresErrors(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			fmt.Fprint(w, serviceErrorBody("MS_UNAVAILABLE", ""))
			return
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv, WithoutRetries())
	ctx := context.Background()
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); !errors.Is(err, ErrMSUnavailable) {
		t.Fatalf("first call err = %v, want ErrMSUnavailable", err)
	}
	res, err := c.CheckVAT(ctx, BE, "0417497106")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2 (failure must not be cached)", n)
	}
}

func TestConsultationBypassesCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		fmt.Fprintf(w, `{"countryCode":"BE","vatNumber":"0417497106","requestDate":"2026-07-31T11:36:50.816Z","valid":true,"requestIdentifier":"REQ-%d"}`, n)
	}))
	defer srv.Close()

	c := testClient(srv)
	ctx := context.Background()
	// A consultation before any plain check must not populate the plain cache.
	res1, err := c.CheckVATConsultation(ctx, BE, "0417497106", ES, "ESB12345674")
	if err != nil || res1.RequestIdentifier != "REQ-1" {
		t.Fatalf("first CheckVATConsultation = (%+v, %v)", res1, err)
	}
	// Plain check still reaches the server and populates the plain cache.
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
		t.Fatal(err)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("hits after plain check = %d, want 2", n)
	}
	// Subsequent consultations bypass the warm plain cache every time.
	res2, err := c.CheckVATConsultation(ctx, BE, "0417497106", ES, "ESB12345674")
	if err != nil || res2.RequestIdentifier != "REQ-3" {
		t.Fatalf("second CheckVATConsultation = (%+v, %v)", res2, err)
	}
	req := CheckVATRequest{
		CountryCode:              "BE",
		VATNumber:                "0417497106",
		RequesterMemberStateCode: "BE",
		RequesterNumber:          "0417497106",
	}
	for range 2 {
		if _, err := c.CheckVATNumber(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if n := hits.Load(); n != 5 {
		t.Errorf("server hits = %d, want 5 (consultations and raw CheckVATNumber always reach the service)", n)
	}
}

func TestCheckVATConsultation(t *testing.T) {
	tests := []struct {
		country       CountryCode
		vat           string
		reqCountry    CountryCode
		reqVAT        string
		wantCountry   string
		wantVAT       string
		wantReqMember string
		wantReqNum    string
	}{
		{
			country: BE, vat: "be 0417.497/106",
			reqCountry: ES, reqVAT: "ESB12345674",
			wantCountry: "BE", wantVAT: "0417497106",
			wantReqMember: "ES", wantReqNum: "B12345674",
		},
		{
			country: NL, vat: "NL\u2013123456789B01",
			reqCountry: EL, reqVAT: "gr - 123.456.789",
			wantCountry: "NL", wantVAT: "123456789B01",
			wantReqMember: "EL", wantReqNum: "123456789",
		},
	}

	for _, tt := range tests {
		var got CheckVATRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"countryCode":"BE","vatNumber":"0417497106","requestDate":"2026-07-31T11:36:50.816Z","valid":true,"requestIdentifier":"WAPIAAAAZ12345"}`)
		}))
		res, err := testClient(srv).CheckVATConsultation(context.Background(), tt.country, tt.vat, tt.reqCountry, tt.reqVAT)
		srv.Close()
		if err != nil {
			t.Fatalf("CheckVATConsultation: %v", err)
		}
		if !res.Valid || res.RequestIdentifier != "WAPIAAAAZ12345" {
			t.Errorf("got res = %+v", res)
		}
		if got.CountryCode != tt.wantCountry || got.VATNumber != tt.wantVAT ||
			got.RequesterMemberStateCode != tt.wantReqMember || got.RequesterNumber != tt.wantReqNum {
			t.Errorf("sent %+v, want (%s/%s requester %s/%s)",
				got, tt.wantCountry, tt.wantVAT, tt.wantReqMember, tt.wantReqNum)
		}
	}
}

func TestCheckVATConsultationInvalidRequesterServiceError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, serviceErrorBody("INVALID_REQUESTER_INFO", "requester not enrolled in ROI"))
	}))
	defer srv.Close()

	res, err := testClient(srv, WithRetries(3)).CheckVATConsultation(context.Background(), BE, "0417497106", ES, "ESB12345674")
	if res != nil {
		t.Fatalf("res = %+v, want nil", res)
	}
	if !errors.Is(err, ErrInvalidRequester) {
		t.Fatalf("err = %v, want ErrInvalidRequester", err)
	}
	if errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v, must not match ErrInvalidInput", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (INVALID_REQUESTER_INFO is permanent)", n)
	}
}

func TestCheckVATConsultationInvalidInputFailsLocally(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	c := testClient(srv)
	ctx := context.Background()

	// Invalid target fails with ErrInvalidInput (never ErrInvalidRequester).
	for _, tt := range []struct {
		country CountryCode
		vat     string
	}{
		{CountryCode(0), "0417497106"},
		{BE, ""},
		{BE, "BE"},
		{BE, "0417$497106"},
	} {
		_, err := c.CheckVATConsultation(ctx, tt.country, tt.vat, ES, "ESB12345674")
		if !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) {
			t.Errorf("bad target (%v, %q): err = %v, want ErrInvalidInput only", tt.country, tt.vat, err)
		}
	}

	// Invalid requester fails with ErrInvalidRequester (never ErrInvalidInput).
	for _, tt := range []struct {
		reqCountry CountryCode
		reqVAT     string
	}{
		{CountryCode(0), "B12345674"},
		{CountryCode(99), "B12345674"},
		{ES, ""},
		{ES, "ES"},
		{EL, "GR"},
		{ES, "B123$4567"},
		{ES, "B123\x004567"},
		{ES, "B123ä4567"},
	} {
		_, err := c.CheckVATConsultation(ctx, BE, "0417497106", tt.reqCountry, tt.reqVAT)
		if !errors.Is(err, ErrInvalidRequester) || errors.Is(err, ErrInvalidInput) {
			t.Errorf("bad requester (%v, %q): err = %v, want ErrInvalidRequester only", tt.reqCountry, tt.reqVAT, err)
		}
	}

	if n := hits.Load(); n != 0 {
		t.Errorf("server hits = %d, want 0", n)
	}
}

func TestParseCountryCode(t *testing.T) {
	// Every enumerated code round-trips through its string form.
	for c := AT; c <= XI; c++ {
		got, err := ParseCountryCode(c.String())
		if err != nil || got != c {
			t.Errorf("ParseCountryCode(%q) = %v, %v; want %v", c.String(), got, err, c)
		}
	}
	for _, tt := range []struct {
		in   string
		want CountryCode
	}{
		{"at", AT},
		{"cz", CZ},
		{"be", BE},
		{" BE ", BE},
		{"GR", EL},
		{"gr", EL},
		{"xi", XI},
	} {
		got, err := ParseCountryCode(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("ParseCountryCode(%q) = %v, %v; want %v", tt.in, got, err, tt.want)
		}
	}
	for _, in := range []string{"", "XX", "GB", "B", "BEL", "12", "`t", "{z", "s\u0131"} {
		if got, err := ParseCountryCode(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ParseCountryCode(%q) = %v, %v; want ErrInvalidInput", in, got, err)
		}
	}
}

func TestCountryCodeString(t *testing.T) {
	if CountryCode(0).Valid() || (XI + 1).Valid() || CountryCode(200).Valid() {
		t.Error("out-of-range CountryCode reported Valid() = true")
	}
	for c := AT; c <= XI; c++ {
		if !c.Valid() {
			t.Errorf("CountryCode %d (%s) reported Valid() = false", uint8(c), c)
		}
	}
	if BE.String() != "BE" || EL.String() != "EL" || XI.String() != "XI" {
		t.Errorf("String() mismatches: %s %s %s", BE, EL, XI)
	}
	if got := CountryCode(0).String(); got != "CountryCode(0)" {
		t.Errorf("zero value String() = %q", got)
	}
	if got := CountryCode(200).String(); got != "CountryCode(200)" {
		t.Errorf("out-of-range String() = %q", got)
	}
}

func TestParseVATNumber(t *testing.T) {
	for _, tt := range []struct {
		in      string
		country CountryCode
		num     string
	}{
		{"BE0417497106", BE, "0417497106"},
		{"be 0417.497/106", BE, "0417497106"},
		{"BE\u20130417\u2212497\u2010106", BE, "0417497106"},
		{"GR123456789", EL, "123456789"},
		{"el-12345678 9\n", EL, "123456789"},
		{"ATU12345678", AT, "U12345678"},
		{"NL123456789B01", NL, "123456789B01"},
		// The minimum full identifier: prefix plus a one-character number.
		{"BE1", BE, "1"},
	} {
		country, num, err := ParseVATNumber(tt.in)
		if err != nil || country != tt.country || num != tt.num {
			t.Errorf("ParseVATNumber(%q) = %v, %q, %v; want %v, %q",
				tt.in, country, num, err, tt.country, tt.num)
		}
	}
	for _, in := range []string{
		"", "B", "BE", "BE ", "XX123456789", "GB123456789", "123456789",
		"BE0417$497106", "BE0417\x00497106", "BE0417ä497106",
	} {
		if _, _, err := ParseVATNumber(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ParseVATNumber(%q) err = %v, want ErrInvalidInput", in, err)
		}
	}
}

func TestNormalizeVATNumber(t *testing.T) {
	valid := []struct {
		country CountryCode
		in      string
		want    string
	}{
		{BE, "0417497106", "0417497106"},
		{BE, "BE0417497106", "0417497106"},
		{NL, "09AZaz12", "09AZAZ12"},
		{BE, " \t\n\v\f\r0417-497.106/01 ", "041749710601"},
		// Every supported Unicode dash (U+2010..U+2015 and U+2212).
		{BE, "04\u201017\u201149\u201271\u201306\u201400\u201501\u221202", "0417497106000102"},
		{EL, "GR 123456789", "123456789"},
		{EL, "el-123456789", "123456789"},
	}
	for _, tt := range valid {
		got, err := NormalizeVATNumber(tt.country, tt.in)
		if err != nil || got != tt.want {
			t.Errorf("NormalizeVATNumber(%v, %q) = %q, %v; want %q, nil", tt.country, tt.in, got, err, tt.want)
		}
	}

	// Zero-alloc fast path when input is already canonical uppercase ASCII alphanumeric.
	if allocs := testing.AllocsPerRun(100, func() {
		_, _ = NormalizeVATNumber(BE, "0417497106")
		_, _ = NormalizeVATNumber(BE, "BE0417497106")
	}); allocs != 0 {
		t.Errorf("canonical NormalizeVATNumber allocated %.1f times, want 0", allocs)
	}

	invalid := []struct {
		country CountryCode
		in      string
	}{
		{CountryCode(0), "0417497106"},
		{XI + 1, "0417497106"},
		{BE, ""},
		{BE, " -./\t\n\u2013\u2212"},
		{BE, "BE"},
		{EL, "GR"},
		// ASCII control bytes outside whitespace.
		{BE, "0417\x00497106"},
		{BE, "0417\x08497106"},
		{BE, "0417\x0e497106"},
		{BE, "0417\x1f497106"},
		{BE, "0417\x7f497106"},
		// ASCII punctuation around digit/letter boundaries.
		{BE, "0417:497106"}, // '9' + 1
		{BE, "0417@497106"}, // 'A' - 1
		{BE, "0417[497106"}, // 'Z' + 1
		{BE, "0417`497106"}, // 'a' - 1
		{BE, "0417{497106"}, // 'z' + 1
		{BE, "0417+497106"},
		{BE, "0417_497106"},
		{BE, "0417*497106"},
		// Non-ASCII runes and Unicode dash range neighbors.
		{BE, "0417\u200f497106"}, // U+2010 - 1
		{BE, "0417\u2016497106"}, // U+2015 + 1
		{BE, "0417\u2211497106"}, // U+2212 - 1
		{BE, "0417\u2213497106"}, // U+2212 + 1
		{BE, "0417\u00a0497106"}, // NBSP
		{BE, "0417ä497106"},
		{BE, "0417\u0131497106"}, // Turkish dotless i
		{BE, "0417\u212a497106"}, // Kelvin sign
		{BE, "0417１497106"},      // fullwidth digit
		{BE, "0417\xff497106"},   // invalid UTF-8 byte
	}
	for _, tt := range invalid {
		if got, err := NormalizeVATNumber(tt.country, tt.in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("NormalizeVATNumber(%v, %q) = %q, %v; want ErrInvalidInput", tt.country, tt.in, got, err)
		}
	}
}

func TestVATNumberNormalization(t *testing.T) {
	tests := []struct {
		country CountryCode
		number  string
		wantNum string
	}{
		{BE, "0417.497.106", "0417497106"},
		{BE, "BE 0417497106", "0417497106"},
		{BE, "0417-497/106", "0417497106"},
		{BE, "0417\t497 106", "0417497106"},
		{EL, "GR123456789", "123456789"},
		{EL, "el123456789", "123456789"},
		{AT, "atu12345678", "U12345678"},
		// A doubled prefix is stripped exactly once.
		{DE, "DEDE123456789", "DE123456789"},
		// The GR/EL alias never strips both spellings.
		{EL, "ELGR123456789", "GR123456789"},
		// The GR alias is only a prefix for Greece.
		{DE, "GR123456789", "GR123456789"},
	}
	for _, tt := range tests {
		var got CheckVATRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, validCheckBody)
		}))
		if _, err := testClient(srv).CheckVAT(context.Background(), tt.country, tt.number); err != nil {
			t.Errorf("CheckVAT(%v, %q): %v", tt.country, tt.number, err)
		}
		if got.CountryCode != tt.country.String() || got.VATNumber != tt.wantNum {
			t.Errorf("CheckVAT(%v, %q) sent (%q, %q), want (%q, %q)",
				tt.country, tt.number, got.CountryCode, got.VATNumber, tt.country.String(), tt.wantNum)
		}
		srv.Close()
	}
}

func TestInvalidInputFailsLocally(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	c := testClient(srv)
	for _, tt := range []struct {
		country CountryCode
		number  string
	}{
		{CountryCode(0), "123456789"},   // zero value is invalid
		{CountryCode(200), "123456789"}, // out of range is invalid
		{DE, ""},
		{DE, " .- "},
		{DE, "DE"}, // nothing left after prefix strip
	} {
		_, err := c.CheckVAT(context.Background(), tt.country, tt.number)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("CheckVAT(%v, %q) err = %v, want ErrInvalidInput", tt.country, tt.number, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("server hits = %d, want 0 (invalid input must fail locally)", n)
	}
}

func TestStatusDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/check-status" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"vow":{"available":true},"countries":[
			{"countryCode":"AT","availability":"Available"},
			{"countryCode":"BE","availability":"Unavailable"}]}`)
	}))
	defer srv.Close()

	st, err := testClient(srv).CheckStatus(context.Background())
	if err != nil {
		t.Fatalf("CheckStatus: %v", err)
	}
	if !st.VOW.Available {
		t.Error("VOW.Available = false, want true")
	}
	want := []CountryStatus{
		{CountryCode: "AT", Availability: CountryStatusAvailabilityAvailable},
		{CountryCode: "BE", Availability: CountryStatusAvailabilityUnavailable},
	}
	if len(st.Countries) != len(want) {
		t.Fatalf("Countries = %v", st.Countries)
	}
	for i, w := range want {
		if st.Countries[i] != w {
			t.Errorf("Countries[%d] = %v, want %v", i, st.Countries[i], w)
		}
	}
}

func TestContextCancellationAbortsRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, serviceErrorBody("SERVICE_UNAVAILABLE", ""))
	}))
	defer srv.Close()

	c := testClient(srv, WithRetries(10))
	c.backoffBase = time.Hour // the canceled context, not the timer, must end the wait
	c.backoffCap = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.CheckVAT(ctx, BE, "0417497106")
		done <- err
	}()
	// Let the first attempt land, then cancel during backoff.
	for hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CheckVAT did not return after context cancellation")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
}

func TestBackoffDelayBounds(t *testing.T) {
	const base, maxDelay = 500 * time.Millisecond, 5 * time.Second
	for attempt := 1; attempt <= 6; attempt++ {
		want := min(base<<(attempt-1), maxDelay)
		for range 100 {
			d := backoffDelay(base, maxDelay, attempt)
			if d < want/2 || d > want {
				t.Fatalf("attempt %d: delay %v outside jitter window [%v, %v]", attempt, d, want/2, want)
			}
		}
	}
	// Attempts large enough to overflow the shift saturate at maxDelay
	// instead of panicking.
	for _, attempt := range []int{36, 64, 1000} {
		d := backoffDelay(base, maxDelay, attempt)
		if d < maxDelay/2 || d > maxDelay {
			t.Errorf("attempt %d: delay %v outside saturation window [%v, %v]", attempt, d, maxDelay/2, maxDelay)
		}
	}
}

func TestHTTPClientTimeoutRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			time.Sleep(300 * time.Millisecond) // outlast the client timeout
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv, WithHTTPClient(&http.Client{Timeout: 60 * time.Millisecond}))
	res, err := c.CheckVAT(context.Background(), BE, "0417497106")
	if err != nil {
		t.Fatalf("CheckVAT after transport timeout: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2 (transport timeout must be retried)", n)
	}
}

func TestBodyReadTimeoutRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			// Send headers and a partial body, then stall past the client
			// timeout: this failure surfaces from the body read, not from
			// http.Client.Do.
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"countryCode"`)
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
			return
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv, WithHTTPClient(&http.Client{Timeout: 60 * time.Millisecond}))
	res, err := c.CheckVAT(context.Background(), BE, "0417497106")
	if err != nil {
		t.Fatalf("CheckVAT after body-read timeout: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2 (body-read timeout must be retried)", n)
	}
}

func TestBodyPrematureAbortRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"countryCode":"BE"`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	res, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	if err != nil {
		t.Fatalf("CheckVAT after mid-body abort: %v", err)
	}
	if !res.Valid {
		t.Error("Valid = false, want true")
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server hits = %d, want 2 (mid-body stream drop must be retried)", n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCanceledContextNeverServesCacheHit(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv)
	if _, err := c.CheckVAT(context.Background(), BE, "0417497106"); err != nil {
		t.Fatalf("priming CheckVAT: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, err := c.CheckVAT(canceledCtx, BE, "0417497106"); !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("CheckVAT(canceledCtx) = (%+v, %v), want (nil, context.Canceled)", res, err)
	}

	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if res, err := c.CheckVAT(expiredCtx, BE, "0417497106"); !errors.Is(err, context.DeadlineExceeded) || res != nil {
		t.Fatalf("CheckVAT(expiredCtx) = (%+v, %v), want (nil, context.DeadlineExceeded)", res, err)
	}

	// WithoutRateLimit + a custom RoundTripper that ignores req.Context() must
	// still reject an already-canceled context before invoking RoundTrip.
	var cannedHits atomic.Int32
	canned := New(
		WithoutRateLimit(),
		WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				cannedHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"vow":{"available":true},"valid":true}`)),
				}, nil
			}),
		}),
	)
	if st, err := canned.CheckStatus(canceledCtx); !errors.Is(err, context.Canceled) || st != nil {
		t.Fatalf("CheckStatus(canceledCtx) = (%+v, %v), want (nil, context.Canceled)", st, err)
	}
	if res, err := canned.CheckVATConsultation(canceledCtx, BE, "0417497106", ES, "ESB12345674"); !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("CheckVATConsultation(canceledCtx) = (%+v, %v), want (nil, context.Canceled)", res, err)
	}
	if res, err := canned.CheckVATConsultation(canceledCtx, CountryCode(0), "", CountryCode(0), ""); !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("CheckVATConsultation(canceledCtx, bad input) = (%+v, %v), want context.Canceled before input validation", res, err)
	}
	if n := cannedHits.Load(); n != 0 {
		t.Errorf("canned RoundTripper hits = %d, want 0", n)
	}
}

func TestEnvelopeRequiresExplicitActionSucceedFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"errorWrappers":[{"error":"NOPE"}]}`) // no actionSucceed
	}))
	defer srv.Close()

	_, err := testClient(srv).CheckVAT(context.Background(), BE, "0417497106")
	if _, ok := errors.AsType[*ServiceError](err); ok {
		t.Fatalf("err = %v, wrongly parsed as the failure envelope without actionSucceed:false", err)
	}
	he, ok := errors.AsType[*HTTPError](err)
	if !ok || he.StatusCode != http.StatusBadRequest {
		t.Fatalf("err = %v, want *HTTPError with status 400", err)
	}
}

type postWaitErrCtx struct {
	context.Context
	after error
}

func (c *postWaitErrCtx) Err() error {
	return c.after
}

func TestRateLimitWaitRespectsContext(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	// 0.01 req/s, burst 1, WithRetries(3): the first call consumes the burst;
	// the second needs 100 s for a token, cannot be admitted within its 1.5 s
	// deadline, must match context.DeadlineExceeded, and must fail fast while
	// ctx itself is still live (never sleeping in retry backoff until ctx
	// expires).
	c := New(WithBaseURL(srv.URL), WithoutCache(), WithRetries(3), WithRateLimit(0.01, 1))
	c.backoffBase = 10 * time.Second
	c.backoffCap = 10 * time.Second
	if _, err := c.CheckVAT(context.Background(), BE, "0417497106"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err := c.CheckVAT(ctx, BE, "0417497106")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second call err = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	if ctx.Err() != nil {
		t.Errorf("ctx.Err() = %v after limiter rejection; want nil (fail-fast without sleeping until deadline)", ctx.Err())
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}

	// Simulate ctx expiring or canceling concurrently right after limiter.Wait
	// returns its pre-deadline error (TOCTOU window between Wait and ctx.Err()).
	req := CheckVATRequest{CountryCode: "BE", VATNumber: "0417497106"}
	if _, err := c.CheckVATNumber(&postWaitErrCtx{Context: ctx, after: context.DeadlineExceeded}, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("TOCTOU deadline expiry err = %v, want context.DeadlineExceeded", err)
	}
	racedCancelErrCtx := &postWaitErrCtx{Context: ctx, after: context.Canceled}
	_, err = c.CheckVATNumber(racedCancelErrCtx, req)
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("TOCTOU concurrent cancel err = %v, want context.Canceled without DeadlineExceeded", err)
	}

	// An already-canceled context surfaces context.Canceled, not DeadlineExceeded,
	// both through CheckVAT's early guard and through CheckVATNumber -> limiter.Wait.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = c.CheckVAT(canceledCtx, BE, "0417497106")
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("canceled CheckVAT err = %v, want context.Canceled without DeadlineExceeded", err)
	}
	_, err = c.CheckVATNumber(canceledCtx, req)
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("canceled CheckVATNumber err = %v, want context.Canceled without DeadlineExceeded", err)
	}
}

func TestBackoffSurfacesContextError(t *testing.T) {
	c := New()
	c.backoffBase = time.Hour // only cancellation may end the wait
	c.backoffCap = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.backoff(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("backoff on canceled context returned %v, want context.Canceled", err)
	}
}

func TestOptionsApply(t *testing.T) {
	def := New()
	if def.hc == nil || def.hc.Timeout != defaultHTTPTimeout {
		t.Fatalf("default HTTP client = %+v", def.hc)
	}
	tr, ok := def.hc.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("default Transport = %T, want cloned *http.Transport", def.hc.Transport)
	}
	if tr.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost {
		t.Errorf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, defaultMaxIdleConnsPerHost)
	}
	if tr == http.DefaultTransport {
		t.Error("default Transport mutated http.DefaultTransport instead of cloning")
	}

	// WithHTTPClient(nil) preserves the default client.
	withNil := New(WithHTTPClient(nil))
	if withNil.hc == nil {
		t.Fatal("WithHTTPClient(nil) set c.hc to nil")
	}

	hc := &http.Client{}
	c := New(
		WithHTTPClient(hc),
		WithHTTPClient(nil), // must not clobber hc either
		WithBaseURL("http://example.test/base/"),
		WithCache(5*time.Minute, 7),
		WithRetries(0),
	)
	if c.hc != hc {
		t.Error("WithHTTPClient did not preserve the supplied non-nil client")
	}
	if c.baseURL != "http://example.test/base" {
		t.Errorf("WithBaseURL kept the trailing slash: %q", c.baseURL)
	}
	if c.cache == nil || c.cache.ttl != 5*time.Minute || c.cache.max != 7 {
		t.Errorf("WithCache not applied: %+v", c.cache)
	}
	if c.maxAttempts != 1 {
		t.Errorf("WithRetries(0) → maxAttempts %d, want clamped to 1", c.maxAttempts)
	}

	// Non-positive, NaN, +Inf, or rate.Inf rate limits disable the limiter; burst < 1 clamps to 1.
	for _, rps := range []float64{0, -1, math.NaN(), math.Inf(-1), math.Inf(1), float64(rate.Inf)} {
		disabled := New(WithRateLimit(rps, 10))
		if disabled.limiter != nil {
			t.Errorf("WithRateLimit(%v, 10) limiter = %v, want nil", rps, disabled.limiter)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()
	if _, err := New(WithBaseURL(srv.URL), WithRateLimit(math.Inf(1), 10)).CheckVAT(context.Background(), BE, "0417497106"); err != nil {
		t.Errorf("WithRateLimit(+Inf, 10) CheckVAT failed: %v", err)
	}
	for _, burst := range []int{0, -3} {
		clamped := New(WithBaseURL(srv.URL), WithRateLimit(10, burst))
		if clamped.limiter == nil || clamped.limiter.Burst() != 1 {
			t.Fatalf("WithRateLimit(10, %d) burst = %v, want 1", burst, clamped.limiter)
		}
		if _, err := clamped.CheckVAT(context.Background(), BE, "0417497106"); err != nil {
			t.Errorf("WithRateLimit(10, %d) CheckVAT failed: %v", burst, err)
		}
	}
}

func TestCacheEvictsWhenFull(t *testing.T) {
	now := time.Now()
	c := newTTLCache(time.Hour, 2, func() time.Time { return now })
	c.set(cacheKey{country: BE, num: "a"}, CheckVATResponse{VATNumber: "a"})
	c.set(cacheKey{country: BE, num: "b"}, CheckVATResponse{VATNumber: "b"})
	c.set(cacheKey{country: BE, num: "c"}, CheckVATResponse{VATNumber: "c"})
	if len(c.entries) > 2 {
		t.Errorf("cache holds %d entries, want <= 2", len(c.entries))
	}
	if _, ok := c.get(cacheKey{country: BE, num: "c"}); !ok {
		t.Error("most recently set entry was evicted")
	}
}
