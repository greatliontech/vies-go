package vies

import (
	"fmt"
	"strings"
)

// CountryCode identifies a member state served by VIES. The zero value and
// every value outside the enumerated constants are invalid; ParseCountryCode
// is the only way to obtain a CountryCode from external input.
type CountryCode uint8

// The member states served by VIES: the 27 EU member states (EL for
// Greece) and XI for Northern Ireland.
const (
	AT CountryCode = iota + 1 // Austria
	BE                        // Belgium
	BG                        // Bulgaria
	CY                        // Cyprus
	CZ                        // Czechia
	DE                        // Germany
	DK                        // Denmark
	EE                        // Estonia
	EL                        // Greece
	ES                        // Spain
	FI                        // Finland
	FR                        // France
	HR                        // Croatia
	HU                        // Hungary
	IE                        // Ireland
	IT                        // Italy
	LT                        // Lithuania
	LU                        // Luxembourg
	LV                        // Latvia
	MT                        // Malta
	NL                        // Netherlands
	PL                        // Poland
	PT                        // Portugal
	RO                        // Romania
	SE                        // Sweden
	SI                        // Slovenia
	SK                        // Slovakia
	XI                        // Northern Ireland
)

var countryNames = [...]string{
	AT: "AT", BE: "BE", BG: "BG", CY: "CY", CZ: "CZ", DE: "DE", DK: "DK",
	EE: "EE", EL: "EL", ES: "ES", FI: "FI", FR: "FR", HR: "HR", HU: "HU",
	IE: "IE", IT: "IT", LT: "LT", LU: "LU", LV: "LV", MT: "MT", NL: "NL",
	PL: "PL", PT: "PT", RO: "RO", SE: "SE", SI: "SI", SK: "SK", XI: "XI",
}

// valid reports whether c is one of the enumerated country codes.
func (c CountryCode) valid() bool {
	return c >= AT && c <= XI
}

// String returns the two-letter uppercase code the VIES service accepts,
// or a CountryCode(n) placeholder for values outside the enumeration.
func (c CountryCode) String() string {
	if c.valid() {
		return countryNames[c]
	}
	return fmt.Sprintf("CountryCode(%d)", uint8(c))
}

// ParseCountryCode converts external input to a CountryCode. Matching is
// case-insensitive and ignores surrounding whitespace; GR is accepted as an
// alias for EL. Anything else — including GB, which VIES no longer serves —
// fails with ErrInvalidInput.
func ParseCountryCode(s string) (CountryCode, error) {
	u := strings.ToUpper(strings.TrimSpace(s))
	if u == "GR" {
		u = "EL"
	}
	for c := AT; c <= XI; c++ {
		if countryNames[c] == u {
			return c, nil
		}
	}
	return 0, fmt.Errorf("vies: country code %q is not served by VIES: %w", s, ErrInvalidInput)
}
