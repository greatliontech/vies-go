# vies-go

Go client for the European Commission's official [VIES](https://ec.europa.eu/taxation_customs/vies/)
REST API, validating EU VAT identification numbers straight from the
member states' registries. The service is public and free. No account or
API key is involved.

The wire types and endpoint methods are generated from the Commission's
official Swagger definition, vendored under [`specs/`](specs/), so the
library tracks the published contract exactly. On top of that sits a
resilience layer, enabled by default because the upstream service
rate-limits by IP, has regular per-member-state outages, and returns errors
that must not be confused with "invalid number":

- **Rate limiting**: a token bucket at 10 requests/second (the service's
  guideline), shared across the client.
- **Bounded retries**: 3 attempts on transient failures (`MS_UNAVAILABLE`,
  timeouts, concurrency limits, 5xx) with jittered exponential backoff.
  Permanent failures (invalid input, invalid requester, blocked IP) are
  never retried.
- **Result caching**: `CheckVAT` results (both `Valid: true` and
  `Valid: false` verdicts) are cached in memory for 1 hour. Consultations
  and the raw endpoint methods always reach the service.

Every layer is tunable or removable via options.

## Install

```sh
go get github.com/greatliontech/vies-go
```

## Usage

```go
client := vies.New()

res, err := client.CheckVAT(ctx, vies.BE, "0417497106")
if err != nil {
	// A failure is an error, never a verdict: the number might still be
	// valid. Match failure classes with errors.Is.
	if errors.Is(err, vies.ErrMSUnavailable) {
		// Belgium's registry is down. Retry later.
	}
	return err
}
if res.Valid {
	fmt.Println(res.Name, res.Address)
}
```

Countries are an exhaustive `CountryCode` enum covering the 27 EU member
states (`vies.EL` for Greece) plus `vies.XI` for Northern Ireland. Convert
external input with `vies.ParseCountryCode`, which is case-insensitive,
accepts `GR` as an alias for `EL`, and rejects anything VIES does not serve
(including `GB`, post-Brexit) with `ErrInvalidInput`.

The VAT number is canonicalized via `vies.NormalizeVATNumber` before
sending: ASCII letters are uppercased, whitespace, hyphens, dots, slashes,
Unicode dashes, and a leading country prefix are stripped, and malformed
non-alphanumeric characters are rejected locally with `ErrInvalidInput`, so
`CheckVAT(ctx, vies.BE, "BE 0417.497.106")` works directly:

```go
num, err := vies.NormalizeVATNumber(vies.BE, "BE 0417.497.106")
// num == "0417497106"
```

For input that carries the country inside the identifier, split it first:

```go
country, num, err := vies.ParseVATNumber("BE 0417.497.106")
if err != nil {
	return err // not a VAT identifier VIES can serve
}
res, err := client.CheckVAT(ctx, country, num)
```

Response fields arrive exactly as the service sends them. Member states
that withhold trader data transmit the placeholder `"---"`.

### Recorded consultations

Supply your own EU/XI VAT identification via `CheckVATConsultation` to
receive a freshly minted `RequestIdentifier`, the consultation number that
serves as audit evidence toward tax authorities that you verified a
counterparty. Both target and requester numbers are normalized, and the
plain-check cache is bypassed so VIES issues a fresh `RequestIdentifier` on
every call:

```go
res, err := client.CheckVATConsultation(ctx, vies.BE, "0417497106", vies.NL, "NL123456789B01")
if errors.Is(err, vies.ErrInvalidRequester) {
	// Requester VAT number is not enrolled for intra-EU VIES consultations
	// (e.g. domestic NIF not registered in ROI); fall back to a plain check.
	res, err = client.CheckVAT(ctx, vies.BE, "0417497106")
}
if err != nil {
	return err
}
// res.RequestIdentifier holds the consultation number when issued.
```

When supplying optional trader details (name, street, postal code, city,
company type) for approximate matching, call the generated `CheckVATNumber`
method directly with a `CheckVATRequest`; per-field matching results are
reported in the `Trader*Match` response fields.

### Service status and sandbox

```go
st, err := client.CheckStatus(ctx)
// st.VOW.Available, and per-member-state availability in st.Countries.

res, err := client.CheckVATTestService(ctx, req) // official test endpoint
```

### Tuning the defaults

```go
client := vies.New(
	vies.WithBaseURL(vies.DefaultBaseURL), // or a test/proxy endpoint
	vies.WithRateLimit(5, 5),              // stay well under the guideline
	vies.WithRetries(5),                   // more patience with outages
	vies.WithCache(24*time.Hour, 50000),   // longer TTL, bigger cache
	vies.WithHTTPClient(customHTTPClient),
)

thin := vies.New( // no resilience layer at all
	vies.WithoutRateLimit(),
	vies.WithoutRetries(),
	vies.WithoutCache(),
)
```

## Error handling

Service failures surface as `*vies.ServiceError` (verbatim upstream code
plus message, on any HTTP status) and match these sentinels via `errors.Is`:
`ErrInvalidInput`, `ErrInvalidRequester`, `ErrMSUnavailable`,
`ErrServiceUnavailable`, `ErrTimeout`, `ErrIPBlocked`, `ErrVATBlocked`,
`ErrTooManyRequests`. Unmapped gateway codes (such as `VOW-ERR-*`) remain
inspectable via `*vies.ServiceError` without matching `ErrInvalidInput`.
Non-200 responses without the failure envelope surface as `*vies.HTTPError`.
Both expose `Transient() bool`, the same classification the retry layer uses.

## Development

- The generator `cmd/viesgen` is its own Go module, so its YAML dependency
  never reaches importers of the library. At runtime the library depends only
  on `golang.org/x/time` (`pgregory.net/rapid` is used only in tests), and a
  root `go.work` ties the two modules together for development.
- `task gen` regenerates `gen_*.go` from the vendored spec (a golden test
  fails if the committed files drift).
- `task test` runs vet and `-race` tests for both modules.
- The behavior contract lives in [docs/specs/vies-client.md](docs/specs/vies-client.md).
  Requirements are verified against the code with `stipulator verify`.
