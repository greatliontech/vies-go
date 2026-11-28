package vies

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"
)

func isCanonicalVATByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z')
}

func isUnicodeDash(r rune) bool {
	return (r >= '\u2010' && r <= '\u2015') || r == '\u2212'
}

// cleanVATIdentifier strips supported whitespace and dash/dot/slash separators,
// uppercases ASCII letters, and rejects any remaining non-alphanumeric ASCII
// byte, non-ASCII rune, or invalid UTF-8 sequence with sentinel.
func cleanVATIdentifier(s string, sentinel error) (string, error) {
	clean := len(s) > 0
	for i := 0; i < len(s); i++ {
		if !isCanonicalVATByte(s[i]) {
			clean = false
			break
		}
	}
	if clean {
		return s, nil
	}

	var b strings.Builder
	b.Grow(len(s))
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z':
			b.WriteByte(byte(r))
		case r >= 'a' && r <= 'z':
			b.WriteByte(byte(r - ('a' - 'A')))
		case r == ' ', r == '\t', r == '\n', r == '\v', r == '\f', r == '\r',
			r == '-', r == '.', r == '/':
		case isUnicodeDash(r):
		default:
			if r == utf8.RuneError {
				if _, width := utf8.DecodeRuneInString(s[i:]); width == 1 {
					return "", fmt.Errorf("vies: invalid UTF-8 byte 0x%02x in VAT number: %w", s[i], sentinel)
				}
			}
			return "", fmt.Errorf("vies: invalid character %q in VAT number: %w", r, sentinel)
		}
	}
	return b.String(), nil
}

// ParseVATNumber splits a full VAT identifier — a country prefix followed
// by the national number, e.g. "BE 0417.497.106" — into its CountryCode
// and normalized number. Matching is case-insensitive over ASCII letters,
// separators (ASCII whitespace, hyphens, dots, slashes, and Unicode dashes
// U+2010–U+2015 and U+2212) are stripped, and GR is accepted as an alias for
// EL. A missing or unserved prefix, an empty remainder, or any non-alphanumeric
// character fails with ErrInvalidInput. Exactly one prefix is consumed: a
// doubled prefix stays in the returned number.
func ParseVATNumber(s string) (CountryCode, string, error) {
	cleaned, err := cleanVATIdentifier(s, ErrInvalidInput)
	if err != nil {
		return 0, "", err
	}
	if len(cleaned) < 3 {
		return 0, "", fmt.Errorf("vies: %q is not a full VAT identifier: %w", s, ErrInvalidInput)
	}
	country, err := ParseCountryCode(cleaned[:2])
	if err != nil {
		return 0, "", err
	}
	return country, cleaned[2:], nil
}

// NormalizeVATNumber canonicalizes vatNumber for country: it validates
// country.Valid(), strips ASCII whitespace, hyphens, dots, slashes, and
// Unicode dashes (U+2010–U+2015, U+2212), uppercases ASCII letters, strips at
// most one leading country prefix (or GR for Greece), and rejects an empty
// remainder or any remaining non-ASCII or control/punctuation character
// locally with ErrInvalidInput.
func NormalizeVATNumber(country CountryCode, vatNumber string) (string, error) {
	return normalizeVATNumberWithSentinel(country, vatNumber, ErrInvalidInput)
}

func normalizeVATNumberWithSentinel(country CountryCode, vatNumber string, sentinel error) (string, error) {
	if !country.Valid() {
		return "", fmt.Errorf("vies: %v: %w", country, sentinel)
	}
	num, err := cleanVATIdentifier(vatNumber, sentinel)
	if err != nil {
		return "", err
	}
	// Strip at most one leading country prefix; for Greece either spelling
	// counts, but never both.
	if trimmed, ok := strings.CutPrefix(num, country.String()); ok {
		num = trimmed
	} else if country == EL {
		num = strings.TrimPrefix(num, "GR")
	}
	if num == "" {
		return "", fmt.Errorf("vies: empty VAT number: %w", sentinel)
	}
	return num, nil
}

// CheckVAT validates one VAT number: the convenience path over the raw
// CheckVATNumber operation.
//
// The VAT number is normalized via NormalizeVATNumber before sending. Input
// VIES cannot serve fails locally with ErrInvalidInput; use ParseCountryCode
// to obtain the CountryCode from external input.
//
// Results are served from the client's in-memory cache when a result younger
// than the cache TTL exists; failures are never cached. Because this path
// carries no requester details it never returns a RequestIdentifier — for a
// recorded consultation call CheckVATConsultation (or CheckVATNumber when
// supplying trader matching fields), which always reaches the service.
//
// Response fields are returned exactly as the service sends them; absent
// trader data is transmitted as the placeholder "---".
func (c *Client) CheckVAT(ctx context.Context, country CountryCode, vatNumber string) (*CheckVATResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	num, err := NormalizeVATNumber(country, vatNumber)
	if err != nil {
		return nil, err
	}
	key := cacheKey{country: country, num: num}
	if c.cache != nil {
		if res, ok := c.cache.get(key); ok {
			return &res, nil
		}
	}
	res, err := c.CheckVATNumber(ctx, CheckVATRequest{CountryCode: country.String(), VATNumber: num})
	if err != nil {
		return nil, err
	}
	if c.cache != nil {
		c.cache.set(key, *res)
	}
	return res, nil
}

// CheckVATConsultation performs a recorded VAT consultation carrying the
// caller's own EU/XI VAT identification, returning a fresh RequestIdentifier
// from VIES usable as audit evidence toward tax authorities.
//
// Target (country, vatNumber) is normalized with NormalizeVATNumber (wrapping
// ErrInvalidInput on local validation failure); requester (requesterCountry,
// requesterVATNumber) is normalized with the same character and prefix-stripping
// rules (wrapping ErrInvalidRequester on local validation failure, and matching
// ErrInvalidRequester if VIES returns INVALID_REQUESTER_INFO).
//
// The call invokes CheckVATNumber directly, bypassing the plain verdict cache
// so every consultation obtains its own freshly minted RequestIdentifier.
func (c *Client) CheckVATConsultation(
	ctx context.Context,
	country CountryCode,
	vatNumber string,
	requesterCountry CountryCode,
	requesterVATNumber string,
) (*CheckVATResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	num, err := NormalizeVATNumber(country, vatNumber)
	if err != nil {
		return nil, err
	}
	reqNum, err := normalizeVATNumberWithSentinel(requesterCountry, requesterVATNumber, ErrInvalidRequester)
	if err != nil {
		return nil, err
	}
	return c.CheckVATNumber(ctx, CheckVATRequest{
		CountryCode:              country.String(),
		VATNumber:                num,
		RequesterMemberStateCode: requesterCountry.String(),
		RequesterNumber:          reqNum,
	})
}
