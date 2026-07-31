# Vendored VIES OpenAPI spec

This directory holds the European Commission's official Swagger 2.0
definition of the VIES on-the-Web REST endpoints, vendored so the library
generates reproducibly against a known input.

## Source

- Upstream: <https://ec.europa.eu/assets/taxud/vow-information/swagger_publicVAT.yaml>
  (linked from the [VIES technical information page](https://ec.europa.eu/taxation_customs/vies/#/technical-information))
- Pinned content: see [`VERSION`](./VERSION)

## Updating

The upstream file is unversioned; the pin is by content hash.

1. Download the upstream file over `specs/swagger_publicVAT.yaml`.
2. Refresh `VERSION` (fetch date + `sha256sum`).
3. Regenerate: `task gen` (or `go generate ./...`).
4. Review the diff, update the hand-written layer if the contract moved, commit.
