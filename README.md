# Terraform Provider for Mergify

Manage [Mergify](https://mergify.com) resources via Terraform.

## Status

Early development. Currently exposes:

- `mergify_repository_products` — manage which Mergify products are enabled on a GitHub repository.
- `mergify_organization_default_products` — manage the products enabled by default on new repositories.
- `mergify_slack_merge_queue_notification`, `mergify_slack_ci_insights_notification`,
  `mergify_slack_test_quarantine_notification` — post notifications to a Slack channel
  connected from the Mergify dashboard, looked up with the `mergify_slack_channel` data source.
- `mergify_organization_merge_queue_policy`, `mergify_repository_merge_queue_policy` — manage the
  merge queue policies of an organization or a repository, which set merge queue settings for the
  repositories and base branches they target; the `mergify_merge_queue_branch_settings` data source
  reads what a base branch uses, and which policies decided it.
- `mergify_oidc_trust_policy` — manage the OIDC trust policies of an organization, which decide
  which GitHub Actions jobs get a Mergify OIDC CI token from their ID token, instead of a CI key
  kept in a secret.

## Usage

```hcl
terraform {
  required_providers {
    mergify = {
      source  = "Mergifyio/mergify"
      version = "~> 0.1"
    }
  }
}

provider "mergify" {
  # token = "..."           # or set MERGIFY_TOKEN
  # endpoint = "https://api.mergify.com/v1"  # or set MERGIFY_ENDPOINT
}

resource "mergify_repository_products" "monorepo" {
  owner      = "Mergifyio"
  repository = "monorepo"
  products   = ["merge_queue", "merge_protections", "ci_insights"]
}
```

## Authentication

Provide a Mergify application key (see [Mergify API auth][auth]) via, in priority order:

1. The `token` provider attribute
2. The `MERGIFY_TOKEN` environment variable

The `GITHUB_TOKEN` environment variable is not used.

The key needs the permissions of the resources and data sources you use, listed in
[docs/index.md](docs/index.md#application-key-permissions) and on each resource's page: grant
each by name. **Every resource** (`*`) reaches only a list of resources Mergify froze, none it
adds later.

[auth]: https://docs.mergify.com/api/usage

## Development

```bash
make tidy   # populate go.sum
make build  # build the provider
make test   # run tests
```

To use the locally-built provider, run `make install` and configure a
[dev_overrides][devo] block in `~/.terraformrc`.

[devo]: https://developer.hashicorp.com/terraform/cli/config/config-file#development-overrides-for-provider-developers

## License

Mozilla Public License 2.0. See [LICENSE](LICENSE).
