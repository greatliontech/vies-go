# vies-go — client contract

Go client for the European Commission's VIES service (VAT Information
Exchange System). The wire contract — endpoints, request/response schemas,
enums, and the failure envelope — is the Commission's official Swagger
definition vendored at `specs/swagger_publicVAT.yaml`; this document states
the behavior the library guarantees on top of that contract.

**plain check** (term): A VAT validation performed through `CheckVAT`,
carrying only a country code and a VAT number — no requester identification
and no trader details.

**consultation** (term): A check carrying requester identification
(`requesterMemberStateCode` and `requesterNumber`). The service records it
and returns a `requestIdentifier`, the consultation number usable as audit
evidence toward tax authorities.

**transient failure** (term): A failure worth retrying: the service error
codes `MS_UNAVAILABLE`, `SERVICE_UNAVAILABLE`, `TIMEOUT`,
`GLOBAL_MAX_CONCURRENT_REQ`, `GLOBAL_MAX_CONCURRENT_REQ_TIME`,
`MS_MAX_CONCURRENT_REQ`, `MS_MAX_CONCURRENT_REQ_TIME`; HTTP statuses 429
and 5xx; and network-level transport failures, including the HTTP client's
own timeout — as distinct from the caller's context expiring, which always
ends the call. Every other failure is permanent, and a service code the
library does not recognize is permanent.

## Wire

**REQ-generated-wire** (wire): The wire types and raw endpoint methods
(`gen_types.go`, `gen_api.go`) are generated from the vendored spec
`specs/swagger_publicVAT.yaml`; regenerating from that spec MUST reproduce
the committed files byte for byte.

**REQ-error-envelope** (wire): A response body whose `actionSucceed` field
is present and false MUST surface as a `*ServiceError` carrying the first
error wrapper's code and message verbatim, regardless of HTTP status — the
spec declares the failure envelope for 200, 400, and 500 alike. A body
without an explicit `actionSucceed: false` is never treated as the
envelope.

**REQ-http-error** (wire): A non-200 response without the failure envelope
MUST surface as an `*HTTPError` carrying the status code.

Two defensive bounds sit outside the requirements above: an envelope with
`actionSucceed: false` but no error wrappers surfaces as a `*ServiceError`
with the synthetic code `UNKNOWN`, and response bodies are read up to
1 MiB — far above any observed VIES response; past the cap the surplus is
not read.

## Behavior

**REQ-failure-not-verdict** (behavior): A failed call MUST return a nil
result and a non-nil error; validity is never synthesized from a failure. A
VAT check has three outcomes — valid, invalid, unknown — and only the
service may rule between the first two.

**REQ-error-classes** (behavior): A `*ServiceError` MUST, by its verbatim
code, match the package sentinels via `errors.Is` — `INVALID_INPUT`,
`INVALID_REQUESTER_INFO`, and `VOW-ERR-*` map to `ErrInvalidInput`;
`MS_UNAVAILABLE` to `ErrMSUnavailable`; `SERVICE_UNAVAILABLE` to
`ErrServiceUnavailable`; `TIMEOUT` to `ErrTimeout`; `IP_BLOCKED` to
`ErrIPBlocked`; `VAT_BLOCKED` to `ErrVATBlocked`; the four
`*_MAX_CONCURRENT_REQ*` codes to `ErrTooManyRequests` — and report exactly
the transient-failure class through `Transient()`.

**REQ-rate-limit** (behavior): The outbound request rate MUST NOT exceed
the configured limit (default 10 requests/second with burst 10) regardless
of caller concurrency; one limiter is shared across all calls on a client,
and waiting for it respects the caller's context.

**REQ-retry** (behavior): A call MUST retry only transient failures, up to
the configured total attempts (default 3) with jittered exponential backoff
(500 ms base, 5 s cap), surfacing a permanent failure after exactly one
attempt.

**REQ-retry-context** (behavior): Cancelling the caller's context MUST
abort the call immediately, including during a backoff wait.

**REQ-cache** (behavior): A successful plain-check result MUST be cached
(default TTL 1 hour, capacity 10 000 entries) and served for repeat plain
checks within the TTL.

**REQ-cache-expiry** (behavior): A cache entry older than its TTL MUST NOT
be served.

**REQ-cache-no-failures** (behavior): A failed call MUST NOT populate the
cache.

**REQ-cache-raw-bypass** (behavior): The raw endpoint methods MUST NOT be
served from the cache, so a consultation always obtains its own fresh
`requestIdentifier`.

**REQ-country-enum** (behavior): `CountryCode` MUST enumerate exactly the
27 EU member-state codes (`EL` for Greece) plus `XI`, with `String()`
returning the two-letter uppercase code the service accepts and every
other value of the type invalid.

**REQ-country-parse** (behavior): `ParseCountryCode` MUST map
case-insensitive input with surrounding whitespace to the matching code,
accept `GR` as an alias for `EL`, and reject anything else (including
`GB`, post-Brexit) with `ErrInvalidInput`.

**REQ-vat-split** (behavior): `ParseVATNumber` MUST split a full VAT
identifier — a country prefix followed by the national number, matched
case-insensitively with spaces, tabs, dots, and hyphens ignored and `GR`
accepted as an alias for `EL` — into its `CountryCode` and normalized
number, rejecting a missing or unserved prefix and an empty remainder with
`ErrInvalidInput`.

**REQ-input-normalization** (behavior): `CheckVAT` MUST reject an invalid
`CountryCode` value locally with `ErrInvalidInput` and normalize the VAT
number before sending — uppercased, stripped of spaces, tabs, dots, and
hyphens, one leading country-code prefix removed (the country's own code,
or either spelling for Greece), an empty remainder rejected locally — so
that no network request is spent on input the service is certain to
reject.
