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
is present and false MUST surface as a `*ServiceError` regardless of HTTP
status — the spec declares the failure envelope for 200, 400, and 500
alike — selecting the first error wrapper carrying a non-whitespace string
`error` code verbatim (along with its string `message` when well-typed), or
falling back to the synthetic code `UNKNOWN` with the first non-empty
string `message` across the wrappers when none carries a non-whitespace
string code. A body without an explicit `actionSucceed: false` is never
treated as the envelope.

**REQ-http-error** (wire): A non-200 response without the failure envelope
MUST surface as an `*HTTPError` carrying the status code.

Two defensive size bounds sit outside the requirements above: response
bodies exceeding 1 MiB — far above any observed VIES response — fail closed
without decoding truncated bytes, and `*HTTPError.Body` retains at most
4 KiB of a non-200 body.

## Behavior

**REQ-failure-not-verdict** (behavior): A failed call — including an HTTP
200 body missing the endpoint's required discriminator field (`valid` on
VAT checks, `vow.available` on status checks) — MUST return a nil result
and a non-nil error; validity or availability is never synthesized from a
failure or an incomplete payload. A VAT check has three outcomes — valid,
invalid, unknown — and only the service may rule between the first two.

**REQ-error-classes** (behavior): A `*ServiceError` MUST, by its verbatim
code, match the package sentinels via `errors.Is` — `INVALID_INPUT` maps
to `ErrInvalidInput`; `INVALID_REQUESTER_INFO` to `ErrInvalidRequester`;
`MS_UNAVAILABLE` to `ErrMSUnavailable`; `SERVICE_UNAVAILABLE` to
`ErrServiceUnavailable`; `TIMEOUT` to `ErrTimeout`; `IP_BLOCKED` to
`ErrIPBlocked`; `VAT_BLOCKED` to `ErrVATBlocked`; the four
`*_MAX_CONCURRENT_REQ*` codes to `ErrTooManyRequests`; and any other code
(including `VOW-ERR-*` gateway faults) matches none of these sentinels —
and report exactly the transient-failure class through `Transient()`.

**REQ-rate-limit** (behavior): The outbound request rate MUST NOT exceed
the configured limit (default 10 requests/second with burst 10) regardless
of caller concurrency; one limiter is shared across all calls on a client,
and waiting for it respects the caller's context, matching
`context.DeadlineExceeded` when a token cannot be acquired before the
context deadline.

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

**REQ-cache-raw-bypass** (behavior): `CheckVATConsultation` and the raw
endpoint methods MUST NOT read or populate the plain-check cache, so every
consultation reaches the service and obtains its own fresh
`requestIdentifier`.

**REQ-consultation** (behavior): `CheckVATConsultation` MUST validate and
normalize the target `(country, vatNumber)` with `ErrInvalidInput` on
local failure and the requester `(requesterCountry, requesterVATNumber)`
with `ErrInvalidRequester` on local failure (applying the same
normalization rules, including stripping one leading requester country or
`GR`→`EL` prefix), then invoke `CheckVATNumber` directly without consulting
or populating the cache.

**REQ-country-enum** (behavior): `CountryCode` MUST enumerate exactly the
27 EU member-state codes (`EL` for Greece) plus `XI`, with `Valid()`
reporting membership, `String()` returning the two-letter uppercase code
the service accepts, and every other value of the type invalid.

**REQ-country-parse** (behavior): `ParseCountryCode` MUST map
case-insensitive input with surrounding whitespace to the matching code,
accept `GR` as an alias for `EL`, and reject anything else (including
`GB`, post-Brexit) with `ErrInvalidInput`.

**REQ-vat-split** (behavior): `ParseVATNumber` MUST split a full VAT
identifier — a country prefix followed by the national number, matched
case-insensitively with ASCII whitespace, hyphens, dots, slashes, and
Unicode dashes (`U+2010`–`U+2015`, `U+2212`) stripped and `GR` accepted as
an alias for `EL` — into its `CountryCode` and uppercase ASCII
alphanumeric number, rejecting a missing or unserved prefix, an empty
remainder, or any remaining non-alphanumeric character with
`ErrInvalidInput`.

**REQ-input-normalization** (behavior): `NormalizeVATNumber` (and
`CheckVAT` through it) MUST reject an invalid `CountryCode` value locally
with `ErrInvalidInput` and canonicalize the VAT number — ASCII letters
uppercased, ASCII whitespace, hyphens, dots, slashes, and Unicode dashes
(`U+2010`–`U+2015`, `U+2212`) stripped, one leading country-code prefix
removed (the country's own code, or either spelling for Greece), and an
empty remainder or any remaining non-ASCII or non-alphanumeric byte
rejected locally with `ErrInvalidInput` — so that no network request is
spent on input the service is certain to reject.
