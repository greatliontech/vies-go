package vies

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
)

func FuzzNormalizeVATNumber(f *testing.F) {
	seeds := []struct {
		cc  string
		vat string
	}{
		{"BE", "0417497106"},
		{"be", "be 0417.497/106"},
		{"NL", "NL\u2013123456789B01"},
		{"GR", "GR 123-456-789"},
		{"EL", "el\u2212123456789"},
		{"EL", "ELGR123456789"},
		{"DE", "DEDE123456789"},
		{"DE", "DEDE"},
		{"AT", "ATU12345678"},
		{"XI", "XI123456789"},
		{"GB", "123456789"},
		{"XX", "123456789"},
		{"", ""},
		{"BE", ""},
		{"BE", "BE"},
		{"BE", " -./\t\n\u2010\u2212"},
		{"BE", "0417$497106"},
		{"BE", "0417\x00497106"},
		{"BE", "0417\xff497106"},
	}
	for _, s := range seeds {
		f.Add(s.cc, s.vat)
	}

	f.Fuzz(func(t *testing.T, cc string, vat string) {
		// Also exercise ParseVATNumber across the combined identifier.
		if pCC, pNum, pErr := ParseVATNumber(cc + vat); pErr != nil {
			if !errors.Is(pErr, ErrInvalidInput) || pCC != 0 || pNum != "" {
				t.Fatalf("ParseVATNumber(%q) = (%v, %q, %v), want (0, \"\", ErrInvalidInput)", cc+vat, pCC, pNum, pErr)
			}
		} else {
			if !pCC.Valid() || !isCanonicalAlnum(pNum) {
				t.Fatalf("ParseVATNumber(%q) = (%v, %q, nil), invalid output", cc+vat, pCC, pNum)
			}
			reNorm, reErr := NormalizeVATNumber(pCC, pCC.String()+pNum)
			if reErr != nil || reNorm != pNum {
				t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want (%q, nil)", pCC, pCC.String()+pNum, reNorm, reErr, pNum)
			}
		}

		parsedCC, parseErr := ParseCountryCode(cc)
		if parseErr != nil {
			if !errors.Is(parseErr, ErrInvalidInput) || parsedCC != 0 {
				t.Fatalf("ParseCountryCode(%q) = (%v, %v), want (0, ErrInvalidInput)", cc, parsedCC, parseErr)
			}
			// Exercise raw invalid CountryCode values as well.
			invalidCode := CountryCode(0)
			if len(cc) > 0 && !CountryCode(cc[0]).Valid() {
				invalidCode = CountryCode(cc[0])
			}
			if got, err := NormalizeVATNumber(invalidCode, vat); !errors.Is(err, ErrInvalidInput) || got != "" {
				t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want ErrInvalidInput", invalidCode, vat, got, err)
			}
			return
		}

		norm, err := NormalizeVATNumber(parsedCC, vat)
		if err != nil {
			if !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) || norm != "" {
				t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want (\"\", ErrInvalidInput)", parsedCC, vat, norm, err)
			}
			return
		}

		assertNormalizedVATInvariants(t, parsedCC, vat, norm)
	})
}

func skipJSONValue(dec *json.Decoder, firstTok json.Token) error {
	if _, ok := firstTok.(json.Delim); !ok {
		return nil
	}
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, isDelim := tok.(json.Delim); isDelim {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

type wireJSONFacts struct {
	isObject           bool
	actionSucceedFalse bool
	hasBoolValid       bool
	validVal           bool
	hasBoolAvailable   bool
	availableVal       bool
}

func inspectWireJSON(body []byte) wireJSONFacts {
	if !json.Valid(body) {
		return wireJSONFacts{}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return wireJSONFacts{}
	}
	var facts wireJSONFacts
	facts.isObject = true
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return wireJSONFacts{}
		}
		key, ok := kTok.(string)
		if !ok {
			return wireJSONFacts{}
		}
		vTok, err := dec.Token()
		if err != nil {
			return wireJSONFacts{}
		}
		switch {
		case bytes.EqualFold([]byte(key), []byte("actionSucceed")):
			if b, isBool := vTok.(bool); isBool && !b {
				facts.actionSucceedFalse = true
			} else {
				facts.actionSucceedFalse = false
			}
			if err := skipJSONValue(dec, vTok); err != nil {
				return wireJSONFacts{}
			}
		case bytes.EqualFold([]byte(key), []byte("valid")):
			if b, isBool := vTok.(bool); isBool {
				facts.hasBoolValid = true
				facts.validVal = b
			} else {
				facts.hasBoolValid = false
			}
			if err := skipJSONValue(dec, vTok); err != nil {
				return wireJSONFacts{}
			}
		case bytes.EqualFold([]byte(key), []byte("vow")):
			// Each top-level "vow" occurrence replaces the prior "vow" value whole.
			facts.hasBoolAvailable = false
			switch vTok {
			case nil:
			case json.Delim('{'):
				for dec.More() {
					innerK, err := dec.Token()
					if err != nil {
						return wireJSONFacts{}
					}
					innerKey, ok := innerK.(string)
					if !ok {
						return wireJSONFacts{}
					}
					innerV, err := dec.Token()
					if err != nil {
						return wireJSONFacts{}
					}
					if bytes.EqualFold([]byte(innerKey), []byte("available")) {
						if b, isBool := innerV.(bool); isBool {
							facts.hasBoolAvailable = true
							facts.availableVal = b
						} else {
							facts.hasBoolAvailable = false
						}
					}
					if err := skipJSONValue(dec, innerV); err != nil {
						return wireJSONFacts{}
					}
				}
				if endTok, err := dec.Token(); err != nil || endTok != json.Delim('}') {
					return wireJSONFacts{}
				}
			default:
				if err := skipJSONValue(dec, vTok); err != nil {
					return wireJSONFacts{}
				}
			}
		default:
			if err := skipJSONValue(dec, vTok); err != nil {
				return wireJSONFacts{}
			}
		}
	}
	return facts
}

func FuzzCheckVATWireDecode(f *testing.F) {
	seeds := []struct {
		status int
		body   []byte
	}{
		{http.StatusOK, []byte(validCheckBody)},
		{http.StatusOK, []byte(invalidCheckBody)},
		{http.StatusOK, []byte(`{}`)},
		{http.StatusOK, []byte(`{"valid":null}`)},
		{http.StatusOK, []byte(`{"valid":"false"}`)},
		{http.StatusOK, []byte(`null`)},
		{http.StatusOK, []byte(`[]`)},
		{http.StatusOK, []byte(``)},
		{http.StatusOK, []byte(`{"countryCode":"BE","valid":tr`)},
		{http.StatusOK, []byte(`{"actionSucceed":false,"errorWrappers":[{"error":"MS_UNAVAILABLE"}]}`)},
		{http.StatusOK, []byte(`{"actionSucceed":false,"errorWrappers":[{"error":"MS_UNAVAILABLE","message":123}]}`)},
		{http.StatusOK, []byte(`{"actionSucceed":false,"valid":true,"errorWrappers":123}`)},
		{http.StatusOK, []byte(`{"actionSucceed":"bad","actionSucceed":false,"valid":true}`)},
		{http.StatusBadRequest, []byte(`{"actionSucceed":false,"errorWrappers":[{"error":"INVALID_INPUT","message":"bad"}]}`)},
		{http.StatusBadRequest, []byte(`{"errorWrappers":[{"error":"NOPE"}]}`)},
		{http.StatusInternalServerError, []byte(`internal server error`)},
		{http.StatusTooManyRequests, []byte(`rate limited`)},
	}
	for _, s := range seeds {
		f.Add(s.status, s.body)
	}

	f.Fuzz(func(t *testing.T, statusCode int, body []byte) {
		c := New(
			WithoutRateLimit(),
			WithoutRetries(),
			WithoutCache(),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(body)),
					}, nil
				}),
			}),
		)

		res, err := c.CheckVAT(context.Background(), BE, "0417497106")
		facts := inspectWireJSON(body)

		if len(body) <= maxResponseBytes && facts.isObject && facts.actionSucceedFalse {
			if err == nil || res != nil {
				t.Fatalf("actionSucceed:false payload %q (status %d) returned (%+v, nil)", body, statusCode, res)
			}
			if _, ok := errors.AsType[*ServiceError](err); !ok {
				t.Fatalf("actionSucceed:false payload %q (status %d) err = %v (%T), want *ServiceError", body, statusCode, err, err)
			}
		}

		if err != nil {
			if res != nil {
				t.Fatalf("CheckVAT returned non-nil response %+v alongside error %v", res, err)
			}
			return
		}

		if res == nil {
			t.Fatal("CheckVAT returned (nil, nil)")
		}
		if statusCode != http.StatusOK {
			t.Fatalf("CheckVAT succeeded on non-200 status %d", statusCode)
		}
		if len(body) > maxResponseBytes {
			t.Fatalf("CheckVAT succeeded on oversized %d-byte body", len(body))
		}
		if !facts.isObject || facts.actionSucceedFalse || !facts.hasBoolValid || res.Valid != facts.validVal {
			t.Fatalf("CheckVAT succeeded with Valid=%v on body %q (facts=%+v)", res.Valid, body, facts)
		}
	})
}

func FuzzStatusWireDecode(f *testing.F) {
	seeds := []struct {
		status int
		body   []byte
	}{
		{http.StatusOK, []byte(`{"vow":{"available":true},"countries":[{"countryCode":"AT","availability":"Available"}]}`)},
		{http.StatusOK, []byte(`{"vow":{"available":false},"countries":[]}`)},
		{http.StatusOK, []byte(`{}`)},
		{http.StatusOK, []byte(`{"vow":null}`)},
		{http.StatusOK, []byte(`{"vow":{}}`)},
		{http.StatusOK, []byte(`{"vow":{"available":null}}`)},
		{http.StatusOK, []byte(`{"vow":{"available":"false"}}`)},
		{http.StatusOK, []byte(`{"vow":{"available":true},"vow":null}`)},
		{http.StatusOK, []byte(`{"vow":{"available":true},"vow":{}}`)},
		{http.StatusOK, []byte(`{"vow":{"available":true},"vow":{"available":null}}`)},
		{http.StatusOK, []byte(`null`)},
		{http.StatusOK, []byte(``)},
		{http.StatusOK, []byte(`{"vow":{"avail`)},
		{http.StatusOK, []byte(`{"actionSucceed":false,"vow":{"available":true},"errorWrappers":[{"error":"SERVICE_UNAVAILABLE"}]}`)},
		{http.StatusInternalServerError, []byte(`{"actionSucceed":false,"errorWrappers":[{"error":"TIMEOUT"}]}`)},
		{http.StatusServiceUnavailable, []byte(`service unavailable`)},
	}
	for _, s := range seeds {
		f.Add(s.status, s.body)
	}

	f.Fuzz(func(t *testing.T, statusCode int, body []byte) {
		c := New(
			WithoutRateLimit(),
			WithoutRetries(),
			WithoutCache(),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(body)),
					}, nil
				}),
			}),
		)

		st, err := c.CheckStatus(context.Background())
		facts := inspectWireJSON(body)

		if len(body) <= maxResponseBytes && facts.isObject && facts.actionSucceedFalse {
			if err == nil || st != nil {
				t.Fatalf("actionSucceed:false payload %q (status %d) returned (%+v, nil)", body, statusCode, st)
			}
			if _, ok := errors.AsType[*ServiceError](err); !ok {
				t.Fatalf("actionSucceed:false payload %q (status %d) err = %v (%T), want *ServiceError", body, statusCode, err, err)
			}
		}

		if err != nil {
			if st != nil {
				t.Fatalf("CheckStatus returned non-nil response %+v alongside error %v", st, err)
			}
			return
		}

		if st == nil {
			t.Fatal("CheckStatus returned (nil, nil)")
		}
		if statusCode != http.StatusOK {
			t.Fatalf("CheckStatus succeeded on non-200 status %d", statusCode)
		}
		if len(body) > maxResponseBytes {
			t.Fatalf("CheckStatus succeeded on oversized %d-byte body", len(body))
		}
		if !facts.isObject || facts.actionSucceedFalse || !facts.hasBoolAvailable || st.VOW.Available != facts.availableVal {
			t.Fatalf("CheckStatus succeeded with Available=%v on body %q (facts=%+v)", st.VOW.Available, body, facts)
		}
	})
}
