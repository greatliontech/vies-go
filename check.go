package vies

import (
	"context"
	"fmt"
	"strings"
)

// stripSeparators uppercases s and removes the separators commonly written
// inside VAT numbers.
func stripSeparators(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch r {
		case ' ', '\t', '.', '-':
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ParseVATNumber splits a full VAT identifier — a country prefix followed
// by the national number, e.g. "BE 0417.497.106" — into its CountryCode
// and normalized number. Matching is case-insensitive, separators (spaces,
// tabs, dots, hyphens) are ignored, and GR is accepted as an alias for EL.
// A missing or unserved prefix and an empty remainder fail with
// ErrInvalidInput. Exactly one prefix is consumed: a doubled prefix stays
// in the returned number.
func ParseVATNumber(s string) (CountryCode, string, error) {
	cleaned := stripSeparators(s)
	if len(cleaned) < 3 {
		return 0, "", fmt.Errorf("vies: %q is not a full VAT identifier: %w", s, ErrInvalidInput)
	}
	country, err := ParseCountryCode(cleaned[:2])
	if err != nil {
		return 0, "", err
	}
	return country, cleaned[2:], nil
}

// normalizeVATNumber canonicalizes a VAT number for the given country. It
// fails locally (wrapping ErrInvalidInput) rather than spending a network
// request on input the service is certain to reject.
func normalizeVATNumber(country CountryCode, vatNumber string) (string, error) {
	num := stripSeparators(vatNumber)
	// Strip at most one leading country prefix; for Greece either spelling
	// counts, but never both.
	if trimmed := strings.TrimPrefix(num, country.String()); trimmed != num {
		num = trimmed
	} else if country == EL {
		num = strings.TrimPrefix(num, "GR")
	}
	if num == "" {
		return "", fmt.Errorf("vies: empty VAT number: %w", ErrInvalidInput)
	}
	return num, nil
}

// CheckVAT validates one VAT number: the convenience path over the raw
// CheckVATNumber operation.
//
// The VAT number is normalized before sending — uppercased, with spaces,
// dots, hyphens, and a leading country prefix stripped. Input VIES cannot
// serve fails locally with ErrInvalidInput; use ParseCountryCode to obtain
// the CountryCode from external input.
//
// Results are served from the client's in-memory cache when a result younger
// than the cache TTL exists; failures are never cached. Because this path
// carries no requester details it never returns a RequestIdentifier — for a
// recorded consultation call CheckVATNumber, which always reaches the
// service.
//
// Response fields are returned exactly as the service sends them; absent
// trader data is transmitted as the placeholder "---".
func (c *Client) CheckVAT(ctx context.Context, country CountryCode, vatNumber string) (*CheckVATResponse, error) {
	if !country.valid() {
		return nil, fmt.Errorf("vies: %v: %w", country, ErrInvalidInput)
	}
	num, err := normalizeVATNumber(country, vatNumber)
	if err != nil {
		return nil, err
	}
	cacheKey := country.String() + " " + num
	if c.cache != nil {
		if res, ok := c.cache.get(cacheKey); ok {
			return &res, nil
		}
	}
	res, err := c.CheckVATNumber(ctx, CheckVATRequest{CountryCode: country.String(), VATNumber: num})
	if err != nil {
		return nil, err
	}
	if c.cache != nil {
		c.cache.set(cacheKey, *res)
	}
	return res, nil
}
