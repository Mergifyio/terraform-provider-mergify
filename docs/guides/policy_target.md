---
page_title: "Upgrading to the shared policy target"
subcategory: ""
description: |-
  Move merge queue policies and OIDC trust policies to the target every Mergify policy shares.
---

# Upgrading to the shared policy target

Every kind of Mergify policy now selects what it applies to the same
way: the repositories, and their base branches, each `all` of them or
`only` those `include` matches, but those `exclude` matches. The
releases of the provider after 0.6.0 write it:

- `mergify_organization_merge_queue_policy` and
  `mergify_repository_merge_queue_policy` take `mode`, `include` and
  `exclude` in each of `target.repositories` and `target.branches`.
  `include_patterns` and `exclude_patterns` are deprecated.
- `mergify_oidc_trust_policy` takes `target`, which names the
  repositories, holds glob patterns and base branches, and
  `enforcement`, which disables a policy without deleting it.
  `repositories`, which named repositories by id, is deprecated.
- The `mergify_merge_queue_branch_settings` data source reads `mode`,
  `include` and `exclude` beside the deprecated patterns.

## What keeps working

A configuration written for 0.6.0 plans no change after the upgrade,
but for the patterns below. The deprecated attributes keep working,
with a warning at each plan, until Mergify stops serving the API fields
and routes they use, on 2028-06-30.

## What fails the plan

Mergify saves a merge queue policy's patterns as the selection they
make, and reads that selection back: three patterns do not read back as
written, and now fail the plan with what to do.

- `~DEFAULT_BRANCH` is saved as the name of the default branch of the
  repositories the policy targets, `main` when they do not share one:
  name the branch instead, `include = ["main"]` with `mode = "only"`.
- `~ALL` beside other patterns in `include_patterns` is saved alone:
  list it alone, or set `mode = "all"`.
- `~ALL` in `exclude_patterns` selects nothing: set
  `enforcement = "disabled"` to keep the policy without applying it.

## Moving off the deprecated attributes

Upgrade the provider and run `terraform plan`: it plans no change. Then
rewrite each selection, and plan again: once the configuration says
what the policy already holds, the plan shows no change.

- Merge queue policies: [Moving off the
  patterns](https://registry.terraform.io/providers/Mergifyio/mergify/latest/docs/resources/organization_merge_queue_policy#moving-off-the-patterns).
- OIDC trust policies: [Moving off
  `repositories`](https://registry.terraform.io/providers/Mergifyio/mergify/latest/docs/resources/oidc_trust_policy#moving-off-repositories).

## Mergify Enterprise

The first of these releases calls the Mergify API version
`2026-11-20.22`: use it with a Mergify Enterprise release that serves
that version, as [Mergify Enterprise
compatibility](https://docs.mergify.com/enterprise/compatibility)
lists.
