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
