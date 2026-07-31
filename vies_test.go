package vies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	tests := []struct {
		code      string
		sentinel  error
		transient bool
	}{
		{"INVALID_INPUT", ErrInvalidInput, false},
		{"INVALID_REQUESTER_INFO", ErrInvalidInput, false},
		{"VOW-ERR-2600", ErrInvalidInput, false},
		{"MS_UNAVAILABLE", ErrMSUnavailable, true},
		{"SERVICE_UNAVAILABLE", ErrServiceUnavailable, true},
		{"TIMEOUT", ErrTimeout, true},
		{"IP_BLOCKED", ErrIPBlocked, false},
		{"VAT_BLOCKED", ErrVATBlocked, false},
		{"GLOBAL_MAX_CONCURRENT_REQ", ErrTooManyRequests, true},
		{"GLOBAL_MAX_CONCURRENT_REQ_TIME", ErrTooManyRequests, true},
		{"MS_MAX_CONCURRENT_REQ", ErrTooManyRequests, true},
		{"MS_MAX_CONCURRENT_REQ_TIME", ErrTooManyRequests, true},
	}
	sentinels := []error{
		ErrInvalidInput, ErrMSUnavailable, ErrServiceUnavailable, ErrTimeout,
		ErrIPBlocked, ErrVATBlocked, ErrTooManyRequests,
	}
	for _, tt := range tests {
		se := &ServiceError{Code: tt.code}
		if !errors.Is(se, tt.sentinel) {
			t.Errorf("%s: does not match %v", tt.code, tt.sentinel)
		}
		for _, other := range sentinels {
			if other != tt.sentinel && errors.Is(se, other) {
				t.Errorf("%s: also matches %v", tt.code, other)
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
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := testClient(srv)
	ctx := context.Background()
	// Prime the cache with a plain check.
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
		t.Fatal(err)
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
	if n := hits.Load(); n != 3 {
		t.Errorf("server hits = %d, want 3 (every raw CheckVATNumber call must reach the service)", n)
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
	for _, in := range []string{"", "XX", "GB", "B", "BEL", "12"} {
		if got, err := ParseCountryCode(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ParseCountryCode(%q) = %v, %v; want ErrInvalidInput", in, got, err)
		}
	}
}

func TestCountryCodeString(t *testing.T) {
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
		{"be 0417.497.106", BE, "0417497106"},
		{"GR123456789", EL, "123456789"},
		{"el-12345678 9", EL, "123456789"},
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
	for _, in := range []string{"", "B", "BE", "BE ", "XX123456789", "GB123456789", "123456789"} {
		if _, _, err := ParseVATNumber(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ParseVATNumber(%q) err = %v, want ErrInvalidInput", in, err)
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
		{BE, "0417-497-106", "0417497106"},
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

func TestRateLimitWaitRespectsContext(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	// 0.01 req/s, burst 1: the first call consumes the burst; the second
	// cannot be admitted within its 50 ms deadline and must fail fast.
	c := New(WithBaseURL(srv.URL), WithoutCache(), WithoutRetries(), WithRateLimit(0.01, 1))
	if _, err := c.CheckVAT(context.Background(), BE, "0417497106"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.CheckVAT(ctx, BE, "0417497106")
	if err == nil {
		t.Fatal("second call succeeded, want limiter admission failure")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("limiter wait ignored the context deadline (took %v)", elapsed)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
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
	hc := &http.Client{}
	c := New(
		WithHTTPClient(hc),
		WithBaseURL("http://example.test/base/"),
		WithCache(5*time.Minute, 7),
		WithRetries(0),
	)
	if c.hc != hc {
		t.Error("WithHTTPClient did not install the supplied client")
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
}

func TestCacheEvictsWhenFull(t *testing.T) {
	now := time.Now()
	c := newTTLCache(time.Hour, 2, func() time.Time { return now })
	c.set("a", CheckVATResponse{VATNumber: "a"})
	c.set("b", CheckVATResponse{VATNumber: "b"})
	c.set("c", CheckVATResponse{VATNumber: "c"})
	if len(c.entries) > 2 {
		t.Errorf("cache holds %d entries, want <= 2", len(c.entries))
	}
	if _, ok := c.get("c"); !ok {
		t.Error("most recently set entry was evicted")
	}
}
