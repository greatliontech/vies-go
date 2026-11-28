package vies

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func closedVIESCatalog() map[CountryCode]string {
	return map[CountryCode]string{
		AT: "AT", BE: "BE", BG: "BG", CY: "CY", CZ: "CZ", DE: "DE", DK: "DK",
		EE: "EE", EL: "EL", ES: "ES", FI: "FI", FR: "FR", HR: "HR", HU: "HU",
		IE: "IE", IT: "IT", LT: "LT", LU: "LU", LV: "LV", MT: "MT", NL: "NL",
		PL: "PL", PT: "PT", RO: "RO", SE: "SE", SI: "SI", SK: "SK", XI: "XI",
	}
}

func catalogCodes() []CountryCode {
	return []CountryCode{
		AT, BE, BG, CY, CZ, DE, DK, EE, EL, ES, FI, FR, HR, HU,
		IE, IT, LT, LU, LV, MT, NL, PL, PT, RO, SE, SI, SK, XI,
	}
}

func supportedSeparators() []rune {
	return []rune{
		' ', '\t', '\n', '\v', '\f', '\r',
		'-', '.', '/',
		'\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212',
	}
}

func allSentinels() []error {
	return []error{
		ErrInvalidInput,
		ErrInvalidRequester,
		ErrMSUnavailable,
		ErrServiceUnavailable,
		ErrTimeout,
		ErrIPBlocked,
		ErrVATBlocked,
		ErrTooManyRequests,
	}
}

type serviceCodeSpec struct {
	code      string
	sentinel  error
	transient bool
}

func knownServiceCodeSpecs() []serviceCodeSpec {
	return []serviceCodeSpec{
		{"INVALID_INPUT", ErrInvalidInput, false},
		{"INVALID_REQUESTER_INFO", ErrInvalidRequester, false},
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
}

func knownServiceCodes() map[string]serviceCodeSpec {
	specs := knownServiceCodeSpecs()
	m := make(map[string]serviceCodeSpec, len(specs))
	for _, s := range specs {
		m[s.code] = s
	}
	return m
}

func assertNormalizedVATInvariants(tb rapid.TB, cc CountryCode, rawVAT, norm string) {
	tb.Helper()
	if !cc.Valid() {
		tb.Fatalf("NormalizeVATNumber(%v, %q) succeeded on invalid CountryCode", cc, rawVAT)
	}
	if !isCanonicalAlnum(norm) {
		tb.Fatalf("NormalizeVATNumber(%v, %q) = %q, want non-empty [0-9A-Z]+", cc, rawVAT, norm)
	}

	// Re-applying with an explicit prefix always reproduces norm verbatim.
	withPrefix, err := NormalizeVATNumber(cc, cc.String()+norm)
	if err != nil || withPrefix != norm {
		tb.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want (%q, nil)", cc, cc.String()+norm, withPrefix, err, norm)
	}

	// Standard unprefixed outputs are strictly idempotent; outputs that still
	// carry a second prefix (from doubled-prefix inputs like DEDE123 or DEDE)
	// strip that remaining prefix on a second call.
	norm2, err2 := NormalizeVATNumber(cc, norm)
	if !hasLeadingCountryPrefix(cc, norm) {
		if err2 != nil || norm2 != norm {
			tb.Fatalf("idempotence failed for (%v, %q -> %q): second call = (%q, %v)", cc, rawVAT, norm, norm2, err2)
		}
	} else if len(norm) == 2 {
		if !errors.Is(err2, ErrInvalidInput) || norm2 != "" {
			tb.Fatalf("second strip on prefix-only %q = (%q, %v), want ErrInvalidInput", norm, norm2, err2)
		}
	} else if err2 != nil || norm2 != norm[2:] {
		tb.Fatalf("second strip on doubled-prefix %q = (%q, %v), want (%q, nil)", norm, norm2, err2, norm[2:])
	}
}

func hasLeadingCountryPrefix(cc CountryCode, s string) bool {
	if !cc.Valid() {
		return false
	}
	return strings.HasPrefix(s, cc.String()) || (cc == EL && strings.HasPrefix(s, "GR"))
}

func isCanonicalAlnum(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isCanonicalVATByte(s[i]) {
			return false
		}
	}
	return true
}

func genValidCountryCode() *rapid.Generator[CountryCode] {
	return rapid.SampledFrom(catalogCodes())
}

func genInvalidCountryCode() *rapid.Generator[CountryCode] {
	return rapid.OneOf(
		rapid.Just(CountryCode(0)),
		rapid.Map(rapid.Uint8Range(uint8(XI)+1, math.MaxUint8), func(v uint8) CountryCode {
			return CountryCode(v)
		}),
	)
}

func genSeparatorCluster(maxRunes int) *rapid.Generator[string] {
	return rapid.StringOfN(rapid.SampledFrom(supportedSeparators()), 0, maxRunes, maxRunes*4)
}

func drawMixedCaseAndSeparators(t *rapid.T, label, canonical string, maxSep int) string {
	var b strings.Builder
	b.WriteString(genSeparatorCluster(maxSep).Draw(t, label+"_lead"))
	for i := 0; i < len(canonical); i++ {
		ch := canonical[i]
		if ch >= 'A' && ch <= 'Z' && rapid.Bool().Draw(t, fmt.Sprintf("%s_lc_%d", label, i)) {
			ch += 'a' - 'A'
		}
		b.WriteByte(ch)
		b.WriteString(genSeparatorCluster(maxSep).Draw(t, fmt.Sprintf("%s_sep_%d", label, i)))
	}
	return b.String()
}

func drawFormattedVAT(t *rapid.T, cc CountryCode, canonical string, includePrefix bool) string {
	raw := canonical
	if includePrefix {
		prefix := cc.String()
		if cc == EL && rapid.Bool().Draw(t, "useGRAlias") {
			prefix = "GR"
		}
		raw = prefix + canonical
	}
	return drawMixedCaseAndSeparators(t, "vat", raw, 2)
}

func TestPropertyCountryCodeBijection(t *testing.T) {
	catalog := closedVIESCatalog()
	codes := catalogCodes()
	if len(catalog) != 28 || len(codes) != 28 {
		t.Fatalf("catalog size = %d/%d, want 28 (27 EU + XI)", len(catalog), len(codes))
	}

	codeByString := make(map[string]CountryCode, len(catalog)+1)
	for cc, code := range catalog {
		codeByString[code] = cc
	}
	codeByString["GR"] = EL

	// Exhaustively check every uint8 value against the closed 28-code catalog.
	for raw := range 256 {
		cc := CountryCode(raw)
		wantCode, wantValid := catalog[cc]
		if cc.Valid() != wantValid {
			t.Fatalf("CountryCode(%d).Valid() = %v, want %v", raw, cc.Valid(), wantValid)
		}
		if wantValid {
			if got := cc.String(); got != wantCode {
				t.Fatalf("CountryCode(%d).String() = %q, want %q", raw, got, wantCode)
			}
			parsed, err := ParseCountryCode(wantCode)
			if err != nil || parsed != cc {
				t.Fatalf("ParseCountryCode(%q) = (%v, %v), want (%v, nil)", wantCode, parsed, err, cc)
			}
		} else {
			wantPlaceholder := fmt.Sprintf("CountryCode(%d)", raw)
			if got := cc.String(); got != wantPlaceholder {
				t.Fatalf("CountryCode(%d).String() = %q, want %q", raw, got, wantPlaceholder)
			}
			if _, err := ParseCountryCode(wantPlaceholder); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("ParseCountryCode(%q) err = %v, want ErrInvalidInput", wantPlaceholder, err)
			}
		}
	}

	rapid.Check(t, func(t *rapid.T) {
		in := rapid.OneOf(
			rapid.String(),
			rapid.StringMatching(`[ \t\r\n]{0,3}[A-Za-z0-9]{0,4}[ \t\r\n]{0,3}`),
			rapid.SampledFrom([]string{"GB", "gb", " GB ", "GR", "gr", "gR", "XI", "xi", "EL", "el", "XX", "UK"}),
		).Draw(t, "countryInput")

		got, err := ParseCountryCode(in)
		trimmed := strings.TrimSpace(in)
		wantCC, ok := CountryCode(0), false
		if len(trimmed) == 2 && trimmed[0] < 0x80 && trimmed[1] < 0x80 {
			wantCC, ok = codeByString[strings.ToUpper(trimmed)]
		}
		if ok {
			if err != nil || got != wantCC || !got.Valid() {
				t.Fatalf("ParseCountryCode(%q) = (%v, %v), want (%v, nil)", in, got, err, wantCC)
			}
		} else {
			if err == nil || !errors.Is(err, ErrInvalidInput) || got != 0 {
				t.Fatalf("ParseCountryCode(%q) = (%v, %v), want (0, ErrInvalidInput)", in, got, err)
			}
		}
	})
}

func TestPropertyNormalizeVATNumberIdempotence(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cc := genValidCountryCode().Draw(t, "cc")
		vat := rapid.OneOf(
			rapid.Custom(func(t *rapid.T) string {
				body := rapid.StringMatching(`[0-9A-Z]{1,18}`).Draw(t, "body")
				return drawFormattedVAT(t, cc, body, rapid.Bool().Draw(t, "prefix"))
			}),
			rapid.Custom(func(t *rapid.T) string {
				// Explicitly include doubled-prefix inputs such as DEDE123 or ELGR123.
				p1 := cc.String()
				p2 := cc.String()
				if cc == EL && rapid.Bool().Draw(t, "p1GR") {
					p1 = "GR"
				}
				if cc == EL && rapid.Bool().Draw(t, "p2GR") {
					p2 = "GR"
				}
				tail := rapid.StringMatching(`[0-9A-Z]{0,12}`).Draw(t, "tail")
				return drawMixedCaseAndSeparators(t, "doubled", p1+p2+tail, 1)
			}),
			rapid.String(),
		).Draw(t, "vat")

		norm, err := NormalizeVATNumber(cc, vat)
		if err != nil {
			if !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) || norm != "" {
				t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want (\"\", ErrInvalidInput)", cc, vat, norm, err)
			}
			return
		}

		assertNormalizedVATInvariants(t, cc, vat, norm)
	})
}

func TestPropertyNormalizeVATNumberSeparatorAndPrefixInvariance(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cc := genValidCountryCode().Draw(t, "cc")
		nat := rapid.StringMatching(`[0-9A-Z]{1,20}`).Filter(func(s string) bool {
			return !hasLeadingCountryPrefix(cc, s)
		}).Draw(t, "nationalBody")

		formA := drawFormattedVAT(t, cc, nat, rapid.Bool().Draw(t, "prefixA"))
		formB := drawFormattedVAT(t, cc, nat, rapid.Bool().Draw(t, "prefixB"))

		gotA, errA := NormalizeVATNumber(cc, formA)
		gotB, errB := NormalizeVATNumber(cc, formB)
		if errA != nil || errB != nil || gotA != nat || gotB != nat || !isCanonicalAlnum(gotA) {
			t.Fatalf("invariance mismatch for (%v, %q): formA=%q -> (%q, %v), formB=%q -> (%q, %v)",
				cc, nat, formA, gotA, errA, formB, gotB, errB)
		}

		// With an explicit country prefix (including GR for EL), ParseVATNumber
		// splits into the exact same (CountryCode, nationalBody) pair, even when
		// nationalBody itself starts with the country letters (e.g. FR + FR12345).
		anyBody := rapid.StringMatching(`[0-9A-Z]{1,20}`).Draw(t, "anyBody")
		prefixed := drawFormattedVAT(t, cc, anyBody, true)
		parsedCC, parsedNum, err := ParseVATNumber(prefixed)
		if err != nil || parsedCC != cc || parsedNum != anyBody {
			t.Fatalf("ParseVATNumber(%q) = (%v, %q, %v), want (%v, %q, nil)",
				prefixed, parsedCC, parsedNum, err, cc, anyBody)
		}
		normPrefixed, err := NormalizeVATNumber(cc, prefixed)
		if err != nil || normPrefixed != anyBody {
			t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want (%q, nil)",
				cc, prefixed, normPrefixed, err, anyBody)
		}
	})
}

func TestPropertyNormalizeVATNumberInvalidRejection(t *testing.T) {
	disallowedFragments := []string{
		"\x00", "\x07", "\x08", "\x0e", "\x1f", "\x7f",
		"!", "\"", "#", "$", "%", "&", "'", "(", ")", "*", "+", ",",
		":", ";", "<", "=", ">", "?", "@",
		"[", "\\", "]", "^", "_", "`", "{", "|", "}", "~",
		"\u00a0", "\u200f", "\u2016", "\u2211", "\u2213",
		"ä", "ß", "\u0131", "\u212a", "１", "\ufffd",
		"\x80", "\xc0", "\xff", // invalid UTF-8 bytes
	}

	rapid.Check(t, func(t *rapid.T) {
		validCC := genValidCountryCode().Draw(t, "validCC")
		invalidCC := genInvalidCountryCode().Draw(t, "invalidCC")
		validBody := rapid.StringMatching(`[0-9A-Z]{1,16}`).Draw(t, "validBody")

		// 1. Invalid CountryCode always fails with ErrInvalidInput.
		if got, err := NormalizeVATNumber(invalidCC, validBody); !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) || got != "" {
			t.Fatalf("NormalizeVATNumber(invalid %v, %q) = (%q, %v), want ErrInvalidInput", invalidCC, validBody, got, err)
		}

		// 2. Empty remainder (separators only, or single prefix + separators only).
		emptyPrefix := ""
		if rapid.Bool().Draw(t, "includeOnlyPrefix") {
			emptyPrefix = validCC.String()
			if validCC == EL && rapid.Bool().Draw(t, "emptyGR") {
				emptyPrefix = "GR"
			}
		}
		emptyInput := drawMixedCaseAndSeparators(t, "empty", emptyPrefix, 3)
		if got, err := NormalizeVATNumber(validCC, emptyInput); !errors.Is(err, ErrInvalidInput) || got != "" {
			t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want ErrInvalidInput on empty body", validCC, emptyInput, got, err)
		}

		// 3. Valid VAT string corrupted with a disallowed fragment fails locally.
		base := drawFormattedVAT(t, validCC, validBody, rapid.Bool().Draw(t, "basePrefix"))
		badFrag := rapid.SampledFrom(disallowedFragments).Draw(t, "badFrag")
		pos := rapid.IntRange(0, len(base)).Draw(t, "pos")
		corrupted := base[:pos] + badFrag + base[pos:]

		if got, err := NormalizeVATNumber(validCC, corrupted); !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) || got != "" {
			t.Fatalf("NormalizeVATNumber(%v, %q) = (%q, %v), want ErrInvalidInput", validCC, corrupted, got, err)
		}

		// Consultation distinguishes target ErrInvalidInput from requester ErrInvalidRequester without hitting transport.
		var transportHits atomic.Int32
		c := New(
			WithoutRateLimit(),
			WithoutRetries(),
			WithoutCache(),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					transportHits.Add(1)
					return nil, errors.New("unexpected transport call")
				}),
			}),
		)
		reqCC := genValidCountryCode().Draw(t, "reqCC")
		if _, err := c.CheckVATConsultation(context.Background(), invalidCC, validBody, reqCC, validBody); !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) {
			t.Fatalf("CheckVATConsultation bad target country err = %v, want ErrInvalidInput only", err)
		}
		if _, err := c.CheckVATConsultation(context.Background(), validCC, corrupted, reqCC, validBody); !errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidRequester) {
			t.Fatalf("CheckVATConsultation bad target err = %v, want ErrInvalidInput only", err)
		}
		if _, err := c.CheckVATConsultation(context.Background(), validCC, validBody, invalidCC, validBody); !errors.Is(err, ErrInvalidRequester) || errors.Is(err, ErrInvalidInput) {
			t.Fatalf("CheckVATConsultation bad requester country err = %v, want ErrInvalidRequester only", err)
		}
		if _, err := c.CheckVATConsultation(context.Background(), validCC, validBody, reqCC, corrupted); !errors.Is(err, ErrInvalidRequester) || errors.Is(err, ErrInvalidInput) {
			t.Fatalf("CheckVATConsultation bad requester err = %v, want ErrInvalidRequester only", err)
		}
		if hits := transportHits.Load(); hits != 0 {
			t.Fatalf("transport hits = %d, want 0 on local validation failure", hits)
		}
	})
}

func TestPropertyWireEnvelopeAndErrorClassification(t *testing.T) {
	specs := knownServiceCodeSpecs()
	knownCodeList := make([]string, len(specs))
	for i, s := range specs {
		knownCodeList[i] = s.code
	}

	knownCodes := knownServiceCodes()
	sentinels := allSentinels()

	genUnknownCode := rapid.OneOf(
		rapid.StringMatching(`VOW-ERR-[0-9]{1,5}`),
		rapid.StringMatching(`FUTURE_[A-Z0-9_]{1,16}`),
		rapid.StringN(1, 24, 48).Filter(func(s string) bool {
			if strings.TrimSpace(s) == "" {
				return false
			}
			_, known := knownCodes[s]
			return !known
		}),
	)

	type rawItem struct {
		raw       json.RawMessage
		wellTyped bool
		code      string
		message   string
	}

	genWrapperItem := rapid.Custom(func(t *rapid.T) rawItem {
		switch rapid.IntRange(0, 6).Draw(t, "wrapperKind") {
		case 0: // Known service error code with string message
			code := rapid.SampledFrom(knownCodeList).Draw(t, "knownCode")
			msg := rapid.StringN(0, 24, 48).Draw(t, "msg")
			b, _ := json.Marshal(ErrorWrapper{Error: code, Message: msg})
			return rawItem{raw: b, wellTyped: true, code: code, message: msg}
		case 1: // Unknown future / gateway code
			code := genUnknownCode.Draw(t, "unknownCode")
			msg := rapid.StringN(0, 24, 48).Draw(t, "msg")
			b, _ := json.Marshal(ErrorWrapper{Error: code, Message: msg})
			return rawItem{raw: b, wellTyped: true, code: code, message: msg}
		case 2: // Blank or whitespace-only code with optional message
			blank := rapid.SampledFrom([]string{"", " ", "   ", "\t\n"}).Draw(t, "blank")
			msg := rapid.StringN(0, 24, 48).Draw(t, "msg")
			b, _ := json.Marshal(ErrorWrapper{Error: blank, Message: msg})
			return rawItem{raw: b, wellTyped: true, code: blank, message: msg}
		case 3: // Valid code alongside malformed non-string message
			code := rapid.SampledFrom(knownCodeList).Draw(t, "codeWithBadMsg")
			b, _ := json.Marshal(map[string]any{"error": code, "message": 123})
			return rawItem{raw: b, wellTyped: true, code: code, message: ""}
		case 4: // Malformed non-string error alongside valid string message
			msg := rapid.StringN(0, 24, 48).Draw(t, "msgWithBadErr")
			b, _ := json.Marshal(map[string]any{"error": 123, "message": msg})
			return rawItem{raw: b, wellTyped: true, code: "", message: msg}
		case 5: // JSON null element
			return rawItem{raw: json.RawMessage("null"), wellTyped: true}
		default: // Malformed non-object wrapper element
			raw := rapid.SampledFrom([]string{`123`, `"oops"`, `true`, `[]`}).Draw(t, "malformedElem")
			return rawItem{raw: json.RawMessage(raw), wellTyped: false}
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		status := rapid.SampledFrom([]int{200, 400, 401, 403, 404, 429, 500, 502, 503}).Draw(t, "status")
		items := rapid.SliceOfN(genWrapperItem, 0, 5).Draw(t, "items")
		maxAttempts := rapid.IntRange(2, 4).Draw(t, "maxAttempts")

		wantCode := "UNKNOWN"
		wantMsg := ""
		var fallbackMsg string
		for _, it := range items {
			if !it.wellTyped {
				continue
			}
			if strings.TrimSpace(it.code) != "" {
				wantCode = it.code
				wantMsg = it.message
				break
			}
			if fallbackMsg == "" && it.message != "" {
				fallbackMsg = it.message
			}
		}
		if wantCode == "UNKNOWN" && wantMsg == "" {
			wantMsg = fallbackMsg
		}

		envelopeMap := map[string]any{
			"actionSucceed": false,
		}
		if rapid.Bool().Draw(t, "includeWrappersKey") || len(items) > 0 {
			rawSlice := make([]json.RawMessage, len(items))
			for i, it := range items {
				rawSlice[i] = it.raw
			}
			envelopeMap["errorWrappers"] = rawSlice
		}
		// Include decoy success fields to prove actionSucceed:false always wins.
		if rapid.Bool().Draw(t, "decoyValidField") {
			envelopeMap["valid"] = rapid.Bool().Draw(t, "decoyValidVal")
			envelopeMap["vow"] = map[string]any{"available": true}
		}
		payload, err := json.Marshal(envelopeMap)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}

		var hits atomic.Int32
		c := New(
			WithoutRateLimit(),
			WithoutCache(),
			WithRetries(maxAttempts),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(payload)),
					}, nil
				}),
			}),
		)
		c.backoffBase = 0
		c.backoffCap = 0

		res, callErr := c.CheckVAT(context.Background(), BE, "0417497106")
		if res != nil || callErr == nil {
			t.Fatalf("CheckVAT on failure envelope %s returned (%+v, %v), want (nil, *ServiceError)", payload, res, callErr)
		}
		se, ok := errors.AsType[*ServiceError](callErr)
		if !ok {
			t.Fatalf("err = %v (%T), want *ServiceError", callErr, callErr)
		}
		if se.Code != wantCode || se.Message != wantMsg {
			t.Fatalf("ServiceError = (%q, %q), want (%q, %q) for payload %s", se.Code, se.Message, wantCode, wantMsg, payload)
		}

		spec, isKnown := knownCodes[wantCode]
		wantTransient := isKnown && spec.transient
		if se.Transient() != wantTransient || isTransient(callErr) != wantTransient {
			t.Fatalf("code %q: Transient()=%v isTransient=%v, want %v", wantCode, se.Transient(), isTransient(callErr), wantTransient)
		}

		// Sentinel disjointness: INVALID_REQUESTER_INFO <-> ErrInvalidRequester,
		// INVALID_INPUT <-> ErrInvalidInput, unknown codes -> no sentinel.
		for _, sentinel := range sentinels {
			wantMatch := isKnown && spec.sentinel == sentinel
			if errors.Is(callErr, sentinel) != wantMatch {
				t.Fatalf("code %q: errors.Is(%v) = %v, want %v", wantCode, sentinel, !wantMatch, wantMatch)
			}
		}

		wantHits := int32(1)
		if wantTransient {
			wantHits = int32(maxAttempts)
		}
		if gotHits := hits.Load(); gotHits != wantHits {
			t.Fatalf("code %q (transient=%v): attempts = %d, want %d", wantCode, wantTransient, gotHits, wantHits)
		}

		// CheckStatus also surfaces the exact same *ServiceError rather than Available:false.
		st, stErr := c.CheckStatus(context.Background())
		if st != nil || stErr == nil {
			t.Fatalf("CheckStatus on failure envelope %s returned (%+v, %v), want (nil, *ServiceError)", payload, st, stErr)
		}
		if stSE, ok := errors.AsType[*ServiceError](stErr); !ok || stSE.Code != wantCode || stSE.Message != wantMsg {
			t.Fatalf("CheckStatus ServiceError = (%+v, %v), want (%q, %q)", stSE, stErr, wantCode, wantMsg)
		}
	})
}

func TestPropertyHTTP200MissingDiscriminatorFailsClosed(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		obj := map[string]any{}
		if rapid.Bool().Draw(t, "hasCountry") {
			obj["countryCode"] = "BE"
		}
		if rapid.Bool().Draw(t, "hasVAT") {
			obj["vatNumber"] = "0417497106"
		}
		if rapid.Bool().Draw(t, "hasName") {
			obj["name"] = rapid.StringN(0, 20, 40).Draw(t, "name")
		}
		if rapid.Bool().Draw(t, "hasReqID") {
			obj["requestIdentifier"] = "WAPIAAAAZ999"
		}
		if rapid.Bool().Draw(t, "actionSucceedTrue") {
			obj["actionSucceed"] = true
		}

		// Set "valid" to omitted, null, or a non-boolean JSON value.
		switch rapid.IntRange(0, 5).Draw(t, "badValidKind") {
		case 0: // omitted
		case 1:
			obj["valid"] = nil
		case 2:
			obj["valid"] = rapid.SampledFrom([]string{"false", "true", ""}).Draw(t, "strValid")
		case 3:
			obj["valid"] = rapid.IntRange(0, 1).Draw(t, "numValid")
		case 4:
			obj["valid"] = map[string]any{"nested": true}
		case 5:
			obj["valid"] = []bool{true}
		}

		// Set "vow" to omitted, null, empty object, or non-boolean "available".
		switch rapid.IntRange(0, 6).Draw(t, "badVOWKind") {
		case 0: // omitted
		case 1:
			obj["vow"] = nil
		case 2:
			obj["vow"] = map[string]any{}
		case 3:
			obj["vow"] = map[string]any{"available": nil}
		case 4:
			obj["vow"] = map[string]any{"available": "false"}
		case 5:
			obj["vow"] = map[string]any{"available": 0}
		case 6:
			obj["vow"] = []any{"available"}
		}
		if rapid.Bool().Draw(t, "hasCountries") {
			obj["countries"] = []map[string]any{{"countryCode": "BE", "availability": "Available"}}
		}

		payload, err := json.Marshal(obj)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}

		var hits atomic.Int32
		c := New(
			WithoutRateLimit(),
			WithRetries(3),
			WithCache(time.Hour, 16),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(payload)),
					}, nil
				}),
			}),
		)
		c.backoffBase = 0
		c.backoffCap = 0

		ctx := context.Background()
		if res, err := c.CheckVAT(ctx, BE, "0417497106"); err == nil || res != nil {
			t.Fatalf("CheckVAT(%s) = (%+v, %v), want fail-closed (nil, error)", payload, res, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("malformed 200 retried %d times, want 1", hits.Load())
		}
		if len(c.cache.entries) != 0 {
			t.Fatalf("malformed 200 populated cache: %+v", c.cache.entries)
		}
		if res, err := c.CheckVATConsultation(ctx, BE, "0417497106", ES, "B12345674"); err == nil || res != nil {
			t.Fatalf("CheckVATConsultation(%s) = (%+v, %v), want fail-closed (nil, error)", payload, res, err)
		}
		if res, err := c.CheckVATTestService(ctx, CheckVATRequest{CountryCode: "BE", VATNumber: "0417497106"}); err == nil || res != nil {
			t.Fatalf("CheckVATTestService(%s) = (%+v, %v), want fail-closed (nil, error)", payload, res, err)
		}
		if st, err := c.CheckStatus(ctx); err == nil || st != nil {
			t.Fatalf("CheckStatus(%s) = (%+v, %v), want fail-closed (nil, error)", payload, st, err)
		}
	})
}

func TestPropertyHTTPErrorClassificationAndBodyCap(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := rapid.IntRange(201, 599).Draw(t, "status")
		bodyLen := rapid.IntRange(0, maxErrorBodyBytes+2048).Draw(t, "bodyLen")
		fillByte := byte(rapid.Uint8Range('A', 'Z').Draw(t, "fillByte"))
		payload := bytes.Repeat([]byte{fillByte}, bodyLen)
		maxAttempts := rapid.IntRange(1, 4).Draw(t, "maxAttempts")

		var hits atomic.Int32
		c := New(
			WithoutRateLimit(),
			WithoutCache(),
			WithRetries(maxAttempts),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(bytes.NewReader(payload)),
					}, nil
				}),
			}),
		)
		c.backoffBase = 0
		c.backoffCap = 0

		res, err := c.CheckVAT(context.Background(), BE, "0417497106")
		if res != nil || err == nil {
			t.Fatalf("status %d: got (%+v, %v), want (nil, *HTTPError)", status, res, err)
		}
		he, ok := errors.AsType[*HTTPError](err)
		if !ok {
			t.Fatalf("status %d: err = %v (%T), want *HTTPError", status, err, err)
		}
		wantCap := min(bodyLen, maxErrorBodyBytes)
		if he.StatusCode != status || len(he.Body) != wantCap || he.Body != string(payload[:wantCap]) {
			t.Fatalf("status %d: HTTPError = (code=%d, len=%d), want (code=%d, len=%d)",
				status, he.StatusCode, len(he.Body), status, wantCap)
		}
		wantTransient := status == http.StatusTooManyRequests || status >= 500
		if he.Transient() != wantTransient {
			t.Fatalf("status %d: Transient() = %v, want %v", status, he.Transient(), wantTransient)
		}
		wantHits := int32(1)
		if wantTransient {
			wantHits = int32(maxAttempts)
		}
		if got := hits.Load(); got != wantHits {
			t.Fatalf("status %d: hits = %d, want %d", status, got, wantHits)
		}
	})
}

func TestPropertyBackoffDelayBounds(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := time.Duration(rapid.Int64Range(1, int64(10*time.Second)).Draw(t, "base"))
		maxDelay := time.Duration(rapid.Int64Range(int64(base), int64(time.Minute)).Draw(t, "maxDelay"))
		attempt := rapid.OneOf(
			rapid.IntRange(1, 16),
			rapid.IntRange(17, 128),
			rapid.IntRange(129, math.MaxInt32),
		).Draw(t, "attempt")

		want := maxDelay
		if s := uint(attempt - 1); base <= maxDelay>>s {
			want = base << s
		}
		got := backoffDelay(base, maxDelay, attempt)
		if got < want/2 || got > want {
			t.Fatalf("backoffDelay(%v, %v, %d) = %v, outside [%v, %v]",
				base, maxDelay, attempt, got, want/2, want)
		}
	})
}

type scriptedReply struct {
	status  int
	body    []byte
	err     error
	readErr error
}

type failingTailReader struct {
	prefix []byte
	err    error
	done   bool
}

func (r *failingTailReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if !r.done {
		r.done = true
		return 0, r.err
	}
	return 0, io.EOF
}

type modelEntry struct {
	res     CheckVATResponse
	expires time.Time
}

type clientCacheStateMachine struct {
	now          time.Time
	ttl          time.Duration
	maxEntries   int
	maxAttempts  int
	client       *Client
	keyPool      []cacheKey
	model        map[cacheKey]modelEntry
	queue        []scriptedReply
	hits         int
	expectedHits int
	seq          int
}

func newClientCacheStateMachine(t *rapid.T) *clientCacheStateMachine {
	sm := &clientCacheStateMachine{
		now:         time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC),
		ttl:         time.Duration(rapid.IntRange(1, 3600).Draw(t, "ttlSeconds")) * time.Second,
		maxEntries:  rapid.IntRange(1, 4).Draw(t, "maxEntries"),
		maxAttempts: rapid.IntRange(1, 4).Draw(t, "maxAttempts"),
		keyPool: []cacheKey{
			{country: BE, num: "0417497106"},
			{country: NL, num: "0417497106"}, // same digits, distinct country
			{country: EL, num: "123456789"},  // exercises EL / GR alias normalization
			{country: DE, num: "999999999"},
			{country: FR, num: "AB123456789"},
			{country: XI, num: "123456789"},
		},
		model: make(map[cacheKey]modelEntry),
	}

	sm.client = New(
		WithoutRateLimit(),
		WithRetries(sm.maxAttempts),
		WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sm.hits++
				if len(sm.queue) == 0 {
					return nil, errors.New("unexpected transport call with empty scripted queue")
				}
				step := sm.queue[0]
				sm.queue = sm.queue[1:]
				if step.err != nil {
					return nil, step.err
				}
				var body io.Reader = bytes.NewReader(step.body)
				if step.readErr != nil {
					body = &failingTailReader{prefix: step.body, err: step.readErr}
				}
				return &http.Response{
					StatusCode: step.status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(body),
				}, nil
			}),
		}),
	)
	sm.client.backoffBase = 0
	sm.client.backoffCap = 0
	sm.client.cache = newTTLCache(sm.ttl, sm.maxEntries, func() time.Time { return sm.now })
	return sm
}

func (sm *clientCacheStateMachine) drawTransientReply(t *rapid.T, label string) scriptedReply {
	switch rapid.IntRange(0, 4).Draw(t, label) {
	case 0:
		return scriptedReply{status: http.StatusOK, body: []byte(serviceErrorBody("MS_UNAVAILABLE", "down"))}
	case 1:
		return scriptedReply{status: http.StatusOK, body: []byte(serviceErrorBody("GLOBAL_MAX_CONCURRENT_REQ", "busy"))}
	case 2:
		status := rapid.SampledFrom([]int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable}).Draw(t, label+"_status")
		return scriptedReply{status: status, body: []byte("upstream unavailable")}
	case 3:
		return scriptedReply{err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}}
	default:
		return scriptedReply{status: http.StatusOK, body: []byte(`{"valid":`), readErr: io.ErrUnexpectedEOF}
	}
}

func (sm *clientCacheStateMachine) modelLookup(key cacheKey) (CheckVATResponse, bool) {
	e, ok := sm.model[key]
	if !ok {
		return CheckVATResponse{}, false
	}
	if sm.now.After(e.expires) {
		delete(sm.model, key)
		return CheckVATResponse{}, false
	}
	return e.res, true
}

func (sm *clientCacheStateMachine) modelStore(t *rapid.T, key cacheKey, res CheckVATResponse) {
	if _, exists := sm.model[key]; !exists && len(sm.model) >= sm.maxEntries {
		evictedExpired := false
		for k, e := range sm.model {
			if sm.now.After(e.expires) {
				delete(sm.model, k)
				evictedExpired = true
			}
		}
		if !evictedExpired {
			// Every entry was live at capacity: ttlCache must retain maxEntries-1
			// prior live entries plus the newly stored key. Sync the single
			// map-order-chosen victim from c.cache.entries after verifying exact
			// subset cardinality.
			var dropped []cacheKey
			for k := range sm.model {
				if _, stillThere := sm.client.cache.entries[k]; !stillThere {
					dropped = append(dropped, k)
				}
			}
			if len(dropped) != 1 {
				t.Fatalf("live-full eviction dropped %d prior entries (%v), want 1", len(dropped), dropped)
			}
			delete(sm.model, dropped[0])
		}
	}
	sm.model[key] = modelEntry{
		res:     res,
		expires: sm.now.Add(sm.ttl),
	}
}

func (sm *clientCacheStateMachine) CheckVATSuccess(t *rapid.T) {
	key := rapid.SampledFrom(sm.keyPool).Draw(t, "key")
	formatted := drawFormattedVAT(t, key.country, key.num, rapid.Bool().Draw(t, "prefix"))
	transientCount := rapid.IntRange(0, sm.maxAttempts-1).Draw(t, "transientCount")
	validVerdict := rapid.Bool().Draw(t, "validVerdict")
	sm.seq++
	tag := fmt.Sprintf("TRADER-%d", sm.seq)

	wireBody, err := json.Marshal(map[string]any{
		"countryCode": key.country.String(),
		"vatNumber":   key.num,
		"requestDate": "2026-07-31T12:00:00Z",
		"valid":       validVerdict,
		"name":        tag,
		"address":     "---",
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	cached, wantCacheHit := sm.modelLookup(key)
	sm.queue = sm.queue[:0]
	if !wantCacheHit {
		for i := range transientCount {
			sm.queue = append(sm.queue, sm.drawTransientReply(t, fmt.Sprintf("transient_%d", i)))
		}
		sm.queue = append(sm.queue, scriptedReply{status: http.StatusOK, body: wireBody})
	}

	got, callErr := sm.client.CheckVAT(context.Background(), key.country, formatted)
	if callErr != nil || got == nil {
		t.Fatalf("CheckVAT(%v, %q) = (%+v, %v), want success", key.country, formatted, got, callErr)
	}

	if wantCacheHit {
		if *got != cached {
			t.Fatalf("cache hit mismatch: got %+v, want %+v", *got, cached)
		}
	} else {
		sm.expectedHits += transientCount + 1
		if got.Valid != validVerdict || got.Name != tag {
			t.Fatalf("fresh response = %+v, want Valid=%v Name=%q", *got, validVerdict, tag)
		}
		sm.modelStore(t, key, *got)
	}

	// Mutate the caller's returned struct to verify cache entries are isolated copies.
	got.Valid = !got.Valid
	got.Name = "CALLER-MUTATED"
}

func (sm *clientCacheStateMachine) CheckVATError(t *rapid.T) {
	key := rapid.SampledFrom(sm.keyPool).Draw(t, "key")
	formatted := drawFormattedVAT(t, key.country, key.num, rapid.Bool().Draw(t, "prefix"))
	errKind := rapid.IntRange(0, 5).Draw(t, "errKind")

	cached, wantCacheHit := sm.modelLookup(key)
	sm.queue = sm.queue[:0]
	wantAttempts := 1
	if !wantCacheHit {
		switch errKind {
		case 0: // Exhausted transient ServiceError / HTTP 5xx
			wantAttempts = sm.maxAttempts
			for i := range sm.maxAttempts {
				sm.queue = append(sm.queue, sm.drawTransientReply(t, fmt.Sprintf("exhaust_%d", i)))
			}
		case 1: // Permanent INVALID_INPUT
			sm.queue = append(sm.queue, scriptedReply{status: http.StatusOK, body: []byte(serviceErrorBody("INVALID_INPUT", "bad"))})
		case 2: // Permanent INVALID_REQUESTER_INFO
			sm.queue = append(sm.queue, scriptedReply{status: http.StatusBadRequest, body: []byte(serviceErrorBody("INVALID_REQUESTER_INFO", "not enrolled"))})
		case 3: // Permanent HTTP 4xx without envelope
			sm.queue = append(sm.queue, scriptedReply{status: http.StatusBadRequest, body: []byte("bad gateway syntax")})
		case 4: // HTTP 200 missing required "valid" boolean
			sm.queue = append(sm.queue, scriptedReply{status: http.StatusOK, body: []byte(`{"countryCode":"BE","name":"missing-valid"}`)})
		default: // HTTP 200 truncated/malformed JSON
			sm.queue = append(sm.queue, scriptedReply{status: http.StatusOK, body: []byte(`{"valid":`)})
		}
	}

	got, callErr := sm.client.CheckVAT(context.Background(), key.country, formatted)
	if wantCacheHit {
		if callErr != nil || got == nil || *got != cached {
			t.Fatalf("warm cache hit failed during error step: got (%+v, %v), want %+v", got, callErr, cached)
		}
		got.Name = "CALLER-MUTATED"
		return
	}

	sm.expectedHits += wantAttempts
	if callErr == nil || got != nil {
		t.Fatalf("error kind %d unexpectedly succeeded: (%+v, %v)", errKind, got, callErr)
	}
	if errKind == 1 && (!errors.Is(callErr, ErrInvalidInput) || errors.Is(callErr, ErrInvalidRequester)) {
		t.Fatalf("INVALID_INPUT classification wrong: %v", callErr)
	}
	if errKind == 2 && (!errors.Is(callErr, ErrInvalidRequester) || errors.Is(callErr, ErrInvalidInput)) {
		t.Fatalf("INVALID_REQUESTER_INFO classification wrong: %v", callErr)
	}
}

func (sm *clientCacheStateMachine) CheckVATInvalidLocal(t *rapid.T) {
	sm.queue = sm.queue[:0]
	if rapid.Bool().Draw(t, "badCountry") {
		badCC := genInvalidCountryCode().Draw(t, "badCC")
		if res, err := sm.client.CheckVAT(context.Background(), badCC, "0417497106"); !errors.Is(err, ErrInvalidInput) || res != nil {
			t.Fatalf("CheckVAT(invalid country) = (%+v, %v), want ErrInvalidInput", res, err)
		}
		return
	}
	key := rapid.SampledFrom(sm.keyPool).Draw(t, "key")
	if res, err := sm.client.CheckVAT(context.Background(), key.country, key.num+"$"); !errors.Is(err, ErrInvalidInput) || res != nil {
		t.Fatalf("CheckVAT(invalid vat) = (%+v, %v), want ErrInvalidInput", res, err)
	}
}

func (sm *clientCacheStateMachine) CheckVATConsultationBypass(t *rapid.T) {
	target := rapid.SampledFrom(sm.keyPool).Draw(t, "target")
	requester := rapid.SampledFrom(sm.keyPool).Draw(t, "requester")
	targetVAT := drawFormattedVAT(t, target.country, target.num, rapid.Bool().Draw(t, "targetPrefix"))
	reqVAT := drawFormattedVAT(t, requester.country, requester.num, rapid.Bool().Draw(t, "reqPrefix"))

	sm.seq++
	reqID := fmt.Sprintf("CONSULT-%d", sm.seq)
	verdict := rapid.Bool().Draw(t, "consultVerdict")

	sm.queue = sm.queue[:0]
	if rapid.Bool().Draw(t, "consultError") {
		sm.queue = append(sm.queue, scriptedReply{
			status: http.StatusOK,
			body:   []byte(serviceErrorBody("INVALID_REQUESTER_INFO", "requester rejected")),
		})
		sm.expectedHits++
		res, err := sm.client.CheckVATConsultation(context.Background(), target.country, targetVAT, requester.country, reqVAT)
		if !errors.Is(err, ErrInvalidRequester) || errors.Is(err, ErrInvalidInput) || res != nil {
			t.Fatalf("CheckVATConsultation error = (%+v, %v), want ErrInvalidRequester", res, err)
		}
		return
	}

	body, _ := json.Marshal(map[string]any{
		"countryCode":       target.country.String(),
		"vatNumber":         target.num,
		"requestDate":       "2026-07-31T12:00:00Z",
		"valid":             verdict,
		"requestIdentifier": reqID,
		"name":              "CONSULT-ONLY",
	})
	sm.queue = append(sm.queue, scriptedReply{status: http.StatusOK, body: body})
	sm.expectedHits++

	res, err := sm.client.CheckVATConsultation(context.Background(), target.country, targetVAT, requester.country, reqVAT)
	if err != nil || res == nil || res.RequestIdentifier != reqID || res.Valid != verdict {
		t.Fatalf("CheckVATConsultation = (%+v, %v), want RequestIdentifier=%q Valid=%v", res, err, reqID, verdict)
	}
}

func (sm *clientCacheStateMachine) CheckVATApproxBypass(t *rapid.T) {
	target := rapid.SampledFrom(sm.keyPool).Draw(t, "target")
	verdict := rapid.Bool().Draw(t, "approxVerdict")
	body, _ := json.Marshal(map[string]any{
		"countryCode":     target.country.String(),
		"vatNumber":       target.num,
		"requestDate":     "2026-07-31T12:00:00Z",
		"valid":           verdict,
		"traderName":      "APPROX-TRADER",
		"traderNameMatch": string(MatchValid),
	})
	sm.queue = []scriptedReply{{status: http.StatusOK, body: body}}
	sm.expectedHits++

	res, err := sm.client.CheckVATNumber(context.Background(), CheckVATRequest{
		CountryCode: target.country.String(),
		VATNumber:   target.num,
		TraderName:  "Approx Input",
	})
	if err != nil || res == nil || res.TraderNameMatch != MatchValid || res.Valid != verdict {
		t.Fatalf("CheckVATNumber(approx) = (%+v, %v), want TraderNameMatch=VALID Valid=%v", res, err, verdict)
	}
}

func (sm *clientCacheStateMachine) AdvanceClock(t *rapid.T) {
	// Include exact TTL boundary steps (now == expires vs now == expires + 1ns)
	// whenever the model holds entries.
	var candidates []time.Duration
	candidates = append(candidates, 0, sm.ttl/3, sm.ttl, sm.ttl+time.Nanosecond, 2*sm.ttl)
	for _, e := range sm.model {
		if rem := e.expires.Sub(sm.now); rem >= 0 {
			candidates = append(candidates, rem, rem+time.Nanosecond)
		}
	}
	delta := rapid.SampledFrom(candidates).Draw(t, "clockDelta")
	sm.now = sm.now.Add(delta)
}

func (sm *clientCacheStateMachine) Check(t *rapid.T) {
	if sm.hits != sm.expectedHits {
		t.Fatalf("transport hits = %d, want %d", sm.hits, sm.expectedHits)
	}
	if len(sm.queue) != 0 {
		t.Fatalf("%d unconsumed scripted replies remain", len(sm.queue))
	}
	if len(sm.client.cache.entries) > sm.maxEntries {
		t.Fatalf("cache size = %d exceeds maxEntries = %d", len(sm.client.cache.entries), sm.maxEntries)
	}

	// Every live entry in ttlCache must match the model, and every live entry
	// in the model must be present in ttlCache with identical value and expiry.
	for k, actual := range sm.client.cache.entries {
		if strings.HasPrefix(actual.res.RequestIdentifier, "CONSULT-") || actual.res.Name == "CONSULT-ONLY" {
			t.Fatalf("consultation response leaked into plain cache under %+v: %+v", k, actual.res)
		}
		if actual.res.TraderName == "APPROX-TRADER" {
			t.Fatalf("approximate-matching CheckVATNumber leaked into plain cache under %+v: %+v", k, actual.res)
		}
		if actual.res.Name == "CALLER-MUTATED" {
			t.Fatalf("caller mutation aliased cached entry under %+v", k)
		}
		if sm.now.After(actual.expires) {
			continue
		}
		want, ok := sm.model[k]
		if !ok || sm.now.After(want.expires) {
			t.Fatalf("unexpected live cache entry %+v = %+v not in model", k, actual)
		}
		if actual.res != want.res || !actual.expires.Equal(want.expires) {
			t.Fatalf("cache entry %+v = (%+v, %v), want (%+v, %v)", k, actual.res, actual.expires, want.res, want.expires)
		}
	}
	for k, want := range sm.model {
		if sm.now.After(want.expires) {
			continue
		}
		actual, ok := sm.client.cache.entries[k]
		if !ok {
			t.Fatalf("live model entry %+v missing from cache", k)
		}
		if actual.res != want.res || !actual.expires.Equal(want.expires) {
			t.Fatalf("model entry %+v mismatch: got (%+v, %v), want (%+v, %v)", k, actual.res, actual.expires, want.res, want.expires)
		}
	}
}

func TestPropertyClientCacheStateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sm := newClientCacheStateMachine(t)
		t.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestPropertyConcurrentClientIsolation(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		maxEntries := rapid.IntRange(1, 4).Draw(t, "maxEntries")
		workers := rapid.IntRange(2, 8).Draw(t, "workers")
		ops := rapid.SliceOfN(rapid.IntRange(0, 5), workers, workers*3).Draw(t, "ops")

		var seq atomic.Int64
		c := New(
			WithRateLimit(100000, workers),
			WithRetries(2),
			WithCache(time.Minute, maxEntries),
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					n := seq.Add(1)
					if strings.HasSuffix(r.URL.Path, "/check-status") {
						if n%3 == 0 {
							return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"vow":{}}`))}, nil
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"vow":{"available":true},"countries":[]}`))}, nil
					}
					switch n % 5 {
					case 0:
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(serviceErrorBody("MS_UNAVAILABLE", "")))}, nil
					case 1:
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
					default:
						var req CheckVATRequest
						if r.Body != nil {
							_ = json.NewDecoder(r.Body).Decode(&req)
						}
						reqID := ""
						if req.RequesterNumber != "" {
							reqID = fmt.Sprintf("REQ-%d", n)
						}
						body, _ := json.Marshal(map[string]any{
							"countryCode":       req.CountryCode,
							"vatNumber":         req.VATNumber,
							"valid":             n%2 == 0,
							"requestIdentifier": reqID,
							"traderName":        req.TraderName,
						})
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
					}
				}),
			}),
		)
		c.backoffBase = 0
		c.backoffCap = 0

		codes := catalogCodes()
		errCh := make(chan string, len(ops))
		var wg sync.WaitGroup
		for i, op := range ops {
			wg.Go(func() {
				ctx := context.Background()
				// Small 3x2 colliding pool (6 keys across up to 24 workers) so
				// concurrent CheckVAT, CheckVATConsultation, and CheckVATNumber
				// calls contend directly on identical cacheKey{country, num} entries.
				cc := codes[i%3]
				num := fmt.Sprintf("123456%d", i%2)
				switch op {
				case 0:
					res, err := c.CheckVAT(ctx, cc, cc.String()+" "+num)
					if err == nil && (res == nil || res.RequestIdentifier != "" || res.TraderName != "") {
						errCh <- fmt.Sprintf("CheckVAT returned tainted response: %+v", res)
					}
				case 1:
					res, err := c.CheckVATConsultation(ctx, cc, num, ES, "ESB12345674")
					if err == nil && (res == nil || !strings.HasPrefix(res.RequestIdentifier, "REQ-")) {
						errCh <- fmt.Sprintf("CheckVATConsultation missing RequestIdentifier: %+v", res)
					}
				case 2:
					res, err := c.CheckVATNumber(ctx, CheckVATRequest{
						CountryCode: cc.String(),
						VATNumber:   num,
						TraderName:  "ACME",
					})
					if err == nil && (res == nil || res.TraderName != "ACME") {
						errCh <- fmt.Sprintf("CheckVATNumber(approx) unexpected response: %+v", res)
					}
				case 3:
					st, err := c.CheckStatus(ctx)
					if err == nil && (st == nil || !st.VOW.Available) {
						errCh <- fmt.Sprintf("CheckStatus unexpected response: %+v", st)
					}
				case 4:
					if _, err := c.CheckVAT(ctx, CountryCode(0), num); !errors.Is(err, ErrInvalidInput) {
						errCh <- fmt.Sprintf("invalid CountryCode err = %v", err)
					}
				default:
					if _, err := c.CheckVATConsultation(ctx, cc, num, ES, "bad$vat"); !errors.Is(err, ErrInvalidRequester) {
						errCh <- fmt.Sprintf("invalid requester err = %v", err)
					}
				}
			})
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}

		c.cache.mu.Lock()
		nEntries := len(c.cache.entries)
		for k, e := range c.cache.entries {
			if e.res.RequestIdentifier != "" || e.res.TraderName != "" {
				t.Errorf("plain cache poisoned at %+v: %+v", k, e.res)
			}
		}
		c.cache.mu.Unlock()
		if nEntries > maxEntries {
			t.Fatalf("concurrent cache size = %d > %d", nEntries, maxEntries)
		}
	})
}
