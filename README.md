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
  Permanent failures (invalid input, blocked IP) are never retried.
- **Result caching**: `CheckVAT` results are cached in memory for 1 hour.
  The raw endpoint methods always reach the service.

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

The VAT number is normalized before sending. It is uppercased, and spaces,
dots, hyphens, and a leading country prefix are stripped, so
`CheckVAT(ctx, vies.BE, "BE 0417.497.106")` works.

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

Supply your own VAT number via the raw endpoint to receive a
`RequestIdentifier`, the consultation number that serves as evidence toward
tax authorities that you verified a counterparty:

```go
res, err := client.CheckVATNumber(ctx, vies.CheckVATRequest{
	CountryCode:              vies.BE.String(),
	VATNumber:                "0417497106",
	RequesterMemberStateCode: vies.NL.String(),
	RequesterNumber:          "123456789B01",
})
// res.RequestIdentifier holds the consultation number. Keep it with your records.
```

`CheckVATRequest` also carries optional trader details (name, street, postal
code, city, company type) for approximate matching. Whether a member state
processes them is reported per field in the `Trader*Match` response values.

### Service status and sandbox

```go
st, err := client.CheckStatus(ctx)
// st.VOW.Available, and per-member-state availability in st.Countries.

res, err := client.CheckVATTestService(ctx, req) // official test endpoint
```

### Tuning the defaults

```go
client := vies.New(
	vies.WithRateLimit(5, 5),            // stay well under the guideline
	vies.WithRetries(5),                 // more patience with outages
	vies.WithCache(24*time.Hour, 50000), // longer TTL, bigger cache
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
`ErrInvalidInput`, `ErrMSUnavailable`, `ErrServiceUnavailable`, `ErrTimeout`,
`ErrIPBlocked`, `ErrVATBlocked`, `ErrTooManyRequests`. Non-200 responses
without the failure envelope surface as `*vies.HTTPError`. Both expose
`Transient() bool`, the same classification the retry layer uses.

## Development

- The generator `cmd/viesgen` is its own Go module, so its YAML dependency
  never reaches importers of the library. The library module depends only
  on `golang.org/x/time`, and a root `go.work` ties the two together for
  development.
- `task gen` regenerates `gen_*.go` from the vendored spec (a golden test
  fails if the committed files drift).
- `task test` runs vet and tests for both modules.
- The behavior contract lives in [docs/specs/vies-client.md](docs/specs/vies-client.md).
  Requirements are verified against the code with `stipulator check`.
