package vies

import (
	"context"
	"fmt"
	"strings"
)

// memberStates are the country codes VIES accepts: the EU member states
// (with EL for Greece) and XI for Northern Ireland.
var memberStates = map[string]bool{
	"AT": true, "BE": true, "BG": true, "CY": true, "CZ": true, "DE": true,
	"DK": true, "EE": true, "EL": true, "ES": true, "FI": true, "FR": true,
	"HR": true, "HU": true, "IE": true, "IT": true, "LT": true, "LU": true,
	"LV": true, "MT": true, "NL": true, "PL": true, "PT": true, "RO": true,
	"SE": true, "SI": true, "SK": true, "XI": true,
}

// normalizeInput validates the country code and canonicalizes the VAT
// number. It fails locally (wrapping ErrInvalidInput) rather than spending a
// network request on input the service is certain to reject.
func normalizeInput(countryCode, vatNumber string) (cc, num string, err error) {
	given := strings.ToUpper(strings.TrimSpace(countryCode))
	cc = given
	if cc == "GR" {
		cc = "EL"
	}
	if !memberStates[cc] {
		return "", "", fmt.Errorf("vies: country code %q is not served by VIES: %w", countryCode, ErrInvalidInput)
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(vatNumber) {
		switch r {
		case ' ', '\t', '.', '-':
		default:
			b.WriteRune(r)
		}
	}
	num = b.String()
	// Strip at most one leading country prefix; for the GR/EL alias either
	// spelling counts, but never both.
	if trimmed := strings.TrimPrefix(num, cc); trimmed != num {
		num = trimmed
	} else if given != cc {
		num = strings.TrimPrefix(num, given)
	}
	if num == "" {
		return "", "", fmt.Errorf("vies: empty VAT number: %w", ErrInvalidInput)
	}
	return cc, num, nil
}

// CheckVAT validates one VAT number: the convenience path over the raw
// CheckVATNumber operation.
//
// Input is normalized before sending — the country code is uppercased (GR is
// accepted as an alias for EL), and spaces, dots, hyphens, and a leading
// country prefix are stripped from the number. Input VIES cannot serve
// (including GB, post-Brexit) fails locally with ErrInvalidInput.
//
// Results are served from the client's in-memory cache when a result younger
// than the cache TTL exists; failures are never cached. Because this path
// carries no requester details it never returns a RequestIdentifier — for a
// recorded consultation call CheckVATNumber, which always reaches the
// service.
//
// Response fields are returned exactly as the service sends them; absent
// trader data is transmitted as the placeholder "---".
func (c *Client) CheckVAT(ctx context.Context, countryCode, vatNumber string) (*CheckVATResponse, error) {
	cc, num, err := normalizeInput(countryCode, vatNumber)
	if err != nil {
		return nil, err
	}
	cacheKey := cc + " " + num
	if c.cache != nil {
		if res, ok := c.cache.get(cacheKey); ok {
			return &res, nil
		}
	}
	res, err := c.CheckVATNumber(ctx, CheckVATRequest{CountryCode: cc, VATNumber: num})
	if err != nil {
		return nil, err
	}
	if c.cache != nil {
		c.cache.set(cacheKey, *res)
	}
	return res, nil
}
