# terraform-provider-mergify

The README's "Development" section has the commands: `make build`,
`make test`, `make install`.

## The API version a release calls

`apiVersion` in `internal/provider/client.go` is the full Mergify API
version, `YYYY-MM-DD.N`, every request of the provider names in its
`Mergify-Version` header. A release calls the version it was built and
tested against, whatever version the user's organization is on.

A released API version keeps every operation and field it serves, and
gains the ones Mergify adds to the API, each with a higher point of it
(`2026-11-20.1`); a removal or a breaking change comes only with a newer
version ([API Versions](https://docs.mergify.com/api/versions)). So:

- Calling an operation or field added since the pinned point needs the pin
  raised to the point that added it: a Mergify server without it then
  refuses the provider, rather than answering 404.
- Move the pin to a newer date when the provider needs what only that date
  serves, or before the pinned date stops being served: Mergify's answers
  then carry that date in a `Mergify-Version-Sunset` header. Each
  version's page under [API Versions](https://docs.mergify.com/api/versions)
  says what it changes: adapt every call it changes in the same pull
  request.
- Never pin `next`: it is not released, and changes until it is.
- A moved pin reaches users only with a release: a `v*` tag pushed on
  `main` runs `.github/workflows/release.yml`, which builds and publishes
  it.

## The API contract

`internal/provider/contract/api.json` is the contract the provider calls:
the operations `api.provenance.toml` beside it lists, cut by
`tools/pin-api-contract` from the document Mergify released for the version
`apiVersion` names (`api-public-<date>.<point>.json`), which is never
rewritten. Each release carries it, and it says which Mergify servers the
release works with.

- The tests hold every request the provider sends to it: one to an operation
  it lacks fails, and a run of the whole suite fails when no test calls one
  of its operations.
- Copy with `tools/pin-api-contract --source <directory>`, a directory
  holding the documents of the pinned date's points: it cuts the pinned
  point's document or, when that point lacks an operation listed, the newest
  one, and then moves `apiVersion`, and the registry page naming it, to that
  point. CI runs `--check`.
- Mergify's maintainers hold those documents: in an outside contribution,
  list the operation in `api.provenance.toml`, and a maintainer copies it.
