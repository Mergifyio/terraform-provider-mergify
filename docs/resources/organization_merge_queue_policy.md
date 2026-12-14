---
page_title: "mergify_organization_merge_queue_policy Resource - mergify"
subcategory: ""
description: |-
  Manage a merge queue policy of an organization.
---

# mergify_organization_merge_queue_policy (Resource)

Manage a merge queue policy of an organization: the merge queue settings
it sets for the base branches of the repositories it targets. A
repository's own policies are managed with
`mergify_repository_merge_queue_policy`.

Every active merge queue policy whose target holds a base branch applies
to it, with no order between them. For each setting, a branch gets the
default when no policy that applies sets it, their value when they
agree, and the safest value when they disagree: for
`batch_pull_request`, `true`, a draft pull request, which works with any
CI. The `mergify_merge_queue_branch_settings` data source reads what a
base branch gets, and why.

Writing a policy requires the organization admin role. The merge queues
of its repositories apply a change on their next pass. Destroying the
resource deletes the policy.

## Application key permissions

The application key needs Merge Queue Settings at Read & write
(`merge_queue_settings: write` in the [API Reference][api-reference]).

## Example Usage

```terraform
# The main and release branches of every repository but docs check their
# batches without a draft pull request.
resource "mergify_organization_merge_queue_policy" "no_drafts" {
  owner = "Mergifyio"
  name  = "Batches without draft pull requests"

  target = {
    repositories = {
      mode    = "all"
      exclude = ["docs"]
    }
    branches = {
      mode    = "only"
      include = ["main", "release/*"]
    }
  }

  settings = {
    batch_pull_request = false
  }
}
```

## Schema

### Required

- `owner` (String) GitHub organization holding the policy. Changing this
  attribute forces resource replacement.
- `name` (String) The policy's name, unique among the policies of its
  organization or repository.
- `target` (Attributes) What the policy applies to: `repositories` and
  `branches`. See the nested schemas below.
- `settings` (Attributes) The merge queue settings the policy sets, at
  least one. See the nested schema below.

### Optional

- `enforcement` (String) `active` applies the policy; `disabled` keeps
  it listed without applying it. Defaults to `active`.

### Read-Only

- `id` (String) The id of the policy.

### Nested Schema for `target`

Required:

- `repositories` (Attributes) The repositories the policy applies to.
  See below.
- `branches` (Attributes) The base branches the policy applies to: the
  base branch of a pull request or of a merge queue batch. See below.

### Nested Schema for `target.repositories`

Optional:

- `mode` (String) `all`: every repository, those to come included;
  `only`: those `include` matches. Required unless the deprecated
  `include_patterns` is set.
- `include` (Set of String) With `only`, the repositories selected, at
  least one: repository names, or glob patterns matching them as the
  `*=` condition operator reads them (`app-*`). None with `all`.
- `exclude` (Set of String) The repositories never selected, even when
  included: names or glob patterns. Defaults to none.
- `include_patterns` (Set of String, Deprecated) The repositories
  targeted, at least one: a name, or a glob pattern matching names as
  the `*=` condition operator does, `~ALL`, alone, for every one. Use
  `mode` and `include` instead (see [Moving off the
  patterns](#moving-off-the-patterns)).
- `exclude_patterns` (Set of String, Deprecated) The repositories never
  targeted, even when included. Use `exclude` instead.

A name is a repository Mergify's GitHub App is installed on, which the
policy keeps through a rename. Once the repository is deleted,
transferred, or the app is no longer installed on it, Mergify shows it
as `#` followed by its id, which only that policy accepts back. A name
spelled with another case than GitHub's is kept as spelled.

### Nested Schema for `target.branches`

Optional:

- `mode` (String) `all`: every branch, those to come included; `only`:
  those `include` matches. Required unless the deprecated
  `include_patterns` is set.
- `include` (Set of String) With `only`, the branches selected, at least
  one: branch names or glob patterns as the `*=` condition operator
  reads them (`release/*`, `stable/**`), a literal `{`, `}` or `,`
  escaped with `\`. None with `all`.
- `exclude` (Set of String) The branches never selected, even when
  included: names or glob patterns. Defaults to none.
- `include_patterns` (Set of String, Deprecated) The base branches
  targeted, at least one: a name, or a glob pattern matching names as
  the `*=` condition operator does, `~ALL`, alone, for every one. Use
  `mode` and `include` instead (see [Moving off the
  patterns](#moving-off-the-patterns)).
- `exclude_patterns` (Set of String, Deprecated) The base branches never
  targeted, even when included. Use `exclude` instead.

### Nested Schema for `settings`

Optional:

- `batch_pull_request` (Boolean) Whether the merge queue opens a draft
  pull request to check a batch. When `false`, Mergify pushes the batch
  to its queue branch and reads the CI of that branch's head commit,
  with no pull request: the CI of the base branch must run on a `push`
  to the branches under the `queue_branch_prefix` of your queue rules
  (`mergify/merge-queue/` by default). A queue rule that uses
  `merge_method: fast-forward` or `allow_queue_branch_edit`, or
  `merge_method: merge-batch` in the `isolated` mode or with a
  `merge_bot_account` in the `parallel` mode, needs a draft pull
  request: unless its checks run in place, Mergify does not queue a pull
  request for such a rule on a base branch where this is `false`. Left
  out, the policy does not set it.

A pattern the API refuses fails the apply with `Invalid merge queue
policy target pattern`, a repository name Mergify's GitHub App cannot
access in the organization with `Unknown repository in merge queue
policy`, a name another policy of the same organization
or repository holds with `Merge queue policy name already taken`. An
organization, and a repository, hold at most 100 policies: past that,
the apply fails with `Too many merge queue policies`.

## Moving off the patterns

`include_patterns` and `exclude_patterns` keep working, marked
deprecated, until Mergify stops serving them on 2028-06-30. Mergify now
saves what they select as a `mode`, an `include` and an `exclude`, which
the provider reads back beside them:

| Deprecated patterns                                | Selection                                    |
|----------------------------------------------------|----------------------------------------------|
| `include_patterns = ["~ALL"]`                      | `mode = "all"`                               |
| `include_patterns = ["~ALL"]`, `exclude_patterns = [<x>]` | `mode = "all"`, `exclude = [<x>]`     |
| `include_patterns = [<y>]`, `exclude_patterns = [<x>]`    | `mode = "only"`, `include = [<y>]`, `exclude = [<x>]` |

Once the configuration of each selection says what the policy already
holds, the plan shows no change, and a configuration still on the
patterns plans none either. The patterns no Mergify saves as written
fail the plan: `~DEFAULT_BRANCH`, which Mergify saves as the name of the
default branch of the repositories the policy targets, `main` when they
do not share one, so name the branch instead; `~ALL` beside other
patterns, which it saves alone; and `~ALL` among those excluded, which
selects nothing, so set `enforcement = "disabled"` to keep the policy
without applying it.

## Import

A merge queue policy can be imported using `<owner>:<policy_id>`:

```shell
terraform import mergify_organization_merge_queue_policy.no_drafts Mergifyio:0b7e4c1a-1f0e-4a8e-9c52-5d1c1d0a2b3c
```

[api-reference]: https://docs.mergify.com/api
