---
page_title: "mergify_oidc_trust_policy Resource - mergify"
subcategory: ""
description: |-
  Manage an OIDC trust policy of an organization.
---

# mergify_oidc_trust_policy (Resource)

Manage an OIDC trust policy of an organization: which GitHub Actions
jobs get a Mergify OIDC CI token from their ID token, and what that
token may do on the job's repository. [OIDC Authentication for GitHub
Actions][oidc] says how a job exchanges its ID token.

A job gets a token when one active policy of its organization matches
it, and a policy matches when each of its lines does: the repositories
and the base branches of `target`, and the `events`, `workflows` and
`environments` of `github_actions`. Policies only allow: there is no
order and no deny, so a strict policy cannot hold back what a broad one
allows.

A change applies to the next exchange: the tokens already issued keep
what the policy granted until they expire, within the hour. Destroying
the resource deletes the policy, and the jobs only it allowed get no
token from then on.

## Application key permissions

The application key needs OIDC Trust Policies at Read & write
(`oidc_trust_policies: write` in the [API Reference][api-reference]).

An application key writes, changes and deletes only the policies that
grant CI Reporting alone, which is what `permissions` defaults to. A
policy granting more is written by an organization admin, signed in as
themselves, in the Mergify dashboard or with the `mergify` CLI.
Terraform still reads what a policy grants: a grant added outside
Terraform shows in the plan, and applying it fails with `Trust policy
permissions refused`.

## Example Usage

```terraform
# The CI jobs of every repository get a Mergify OIDC CI token, which uploads
# their test results and CI data: no CI key to keep in a secret.
resource "mergify_oidc_trust_policy" "ci" {
  owner          = "Mergifyio"
  name           = "CI on every repository"
  github_actions = {}
}

data "github_repository" "workflows" {
  full_name = "Mergifyio/workflows"
}

# Or trust fewer jobs: those of app, on its main and release branches, that
# run the release workflow of Mergifyio/workflows, at its protected main
# branch, in app's production environment. Policies only allow, so this one
# narrows nothing while the one above exists.
resource "mergify_oidc_trust_policy" "app_releases" {
  owner = "Mergifyio"
  name  = "app releases"

  target = {
    repositories = {
      mode    = "only"
      include = ["app"]
    }
    branches = {
      mode    = "only"
      include = ["main", "release/*"]
    }
  }

  github_actions = {
    events = ["push", "workflow_dispatch"]
    workflows = [{
      repository_id = data.github_repository.workflows.repo_id
      path          = ".github/workflows/release.yml"
      ref           = "refs/heads/main"
    }]
    environments = ["production"]
  }
}
```

## Schema

### Required

- `owner` (String) GitHub organization holding the policy. Changing this
  attribute forces resource replacement.
- `name` (String) The policy's name, unique among the organization's
  trust policies.
- `github_actions` (Attributes) What the policy matches of a GitHub
  Actions job, besides its repository and base branch: its events,
  workflows and environments. `{}` matches the jobs started by the CI events, running
  any workflow, in any environment. See the nested schema below.

### Optional

- `enforcement` (String) `active` applies the policy; `disabled` keeps
  it listed without allowing any job. Defaults to `active`.
- `target` (Attributes) The repositories and the base branches whose
  jobs the policy matches. Defaults to every repository Mergify's GitHub
  App can access and every branch, new ones included. See the nested
  schema below.
- `repositories` (Attributes, Deprecated) The repositories whose jobs
  the policy matches, by id: use `target` instead (see [Moving off
  `repositories`](#moving-off-repositories)). See the nested schema
  below.
- `permissions` (Map of String) What the token of a job the policy
  matches may do on the job's own repository, resource by resource, as
  an application key's permissions: `read`, or `write`, which includes
  read. `*` gives its level on every resource but `ci_reporting`. A job
  several policies match gets what each of them grants. Defaults to
  `{ ci_reporting = "write" }`, CI Reporting alone: an application key
  writes no other (see [Application key
  permissions](#application-key-permissions)).

### Read-Only

- `id` (String) The id of the policy.

### Nested Schema for `target`

Optional:

- `repositories` (Attributes) The repositories whose jobs the policy
  matches. Defaults to every repository Mergify's GitHub App can access,
  new ones included. See the nested schema below.
- `branches` (Attributes) The base branches whose jobs the policy
  matches: the branch a push updates or a run is started on, the base
  branch of a pull request, the branch a GitHub merge queue group merges
  into. A job of a tag, on no branch, is matched by `all` alone. A job of
  a `pull_request` event runs the code of the pull request's head: anyone
  who can push a branch to the repository gets the token of a policy
  allowing that event, whatever its base branches. Defaults to every
  branch. See the nested schema below.

### Nested Schema for `target.repositories`

Required:

- `mode` (String) `all`: every repository Mergify's GitHub App can
  access, new ones included; `only`: those `include` matches.

Optional:

- `include` (Set of String) With `only`, the repositories selected, at
  least one: repository names, or glob patterns matching them as the
  `*=` condition operator reads them (`app-*`). None with `all`.
- `exclude` (Set of String) Repositories never selected, even when
  included: names or glob patterns. Defaults to none.
- `visibilities` (Set of String) On top of the rest, only the
  repositories of these visibilities, `public`, `internal` or `private`:
  matched against the visibility the job's ID token gives its repository
  when the job runs, so a job whose ID token gives none is not matched.
  Defaults to any.

A name is a repository Mergify's GitHub App is installed on, which the
policy keeps through a rename. Once the repository is deleted,
transferred, or the app is no longer installed on it, Mergify shows it
as `#` followed by its id, which only that policy accepts back. A name
spelled with another case than GitHub's is kept as spelled.

### Nested Schema for `target.branches`

Required:

- `mode` (String) `all`: every branch, new ones included; `only`: those
  `include` matches.

Optional:

- `include` (Set of String) With `only`, the branches selected, at least
  one: branch names or glob patterns as the `*=` condition operator
  reads them (`release/*`, `stable/**`), a literal `{`, `}` or `,`
  escaped with `\`. None with `all`.
- `exclude` (Set of String) Branches never selected, even when included:
  names or glob patterns. Defaults to none.

### Nested Schema for `repositories`

Deprecated: use `target`. `repositories` writes only an active policy,
on every base branch, through API routes Mergify serves until
2028-06-30, and cannot be set beside `target` or with a disabled
`enforcement`.

Required:

- `mode` (String) `all`: every repository Mergify's GitHub App can
  access, new ones included as they are added. `only` the repositories
  of `ids`, or `all_except` them, new ones included. `visibility`: every
  repository whose visibility is one of `visibilities`, new ones
  included.

Optional:

- `ids` (Set of Number) The GitHub ids of the repositories, for the
  `only` and `all_except` modes: the `repo_id` of the GitHub provider's
  `github_repository`.
- `visibilities` (Set of String) `public`, `internal` or `private`, for
  the `visibility` mode: matched against the visibility the job's ID
  token gives its repository when the job runs. A job whose ID token
  gives none is not matched.

### Nested Schema for `github_actions`

Optional:

- `events` (Set of String) The job's `event_name`, or `["any"]` for any
  event. Defaults to the CI events: `push`, `pull_request`,
  `merge_group`, `schedule` and `workflow_dispatch`.
  `pull_request_target`, `workflow_run` and `issue_comment` run with the
  repository's identity on behalf of people who cannot push to it: they
  stay out unless listed.
- `workflows` (Attributes Set) The workflow the job runs. Defaults to
  any. See the nested schema below.
- `environments` (Set of String) The job's environment. Defaults to any,
  which includes a job that runs in none.

### Nested Schema for `github_actions.workflows`

Required:

- `path` (String) The workflow file's path in its repository:
  `.github/workflows/ci.yml`.

Optional:

- `repository_id` (Number) For a reusable workflow the job runs, the
  GitHub id of the repository holding it, one of the organization's
  that Mergify's GitHub App can access. Left out, the workflow file is
  one of the job's own repository, which started the run.
- `ref` (String) For a reusable workflow, the ref of it that matches: a
  ref (`refs/heads/main`, `refs/tags/v1`) or a commit sha. Left out, any
  ref matches. A protected ref is the one way to be sure that someone
  pushing a branch cannot edit the workflow that holds the token.

A name another policy of the organization holds fails the apply with
`Trust policy name already taken`, a repository name or id Mergify's
GitHub App cannot access in the organization with `Unknown repository
in trust policy`. An organization holds at most 100 policies: past
that, the apply fails with `Too many trust policies`.

## Moving off `repositories`

`repositories` keeps working as it did, marked deprecated, until
Mergify stops serving its API routes on 2028-06-30. `target` replaces
it, naming the repositories rather than their ids:

| `repositories`                                 | `target.repositories`                             |
|------------------------------------------------|---------------------------------------------------|
| left out, or `{ mode = "all" }`                | left out                                          |
| `{ mode = "only", ids = [...] }`               | `{ mode = "only", include = [<names>] }`          |
| `{ mode = "all_except", ids = [...] }`         | `{ mode = "all", exclude = [<names>] }`           |
| `{ mode = "visibility", visibilities = [...] }`| `{ mode = "all", visibilities = [...] }`          |

`terraform state show` lists the names of the repositories under
`target.repositories` once the provider has read the policy: copy them,
or take `name` from the GitHub provider's `github_repository`. Once the
configuration says what the policy already holds, the plan shows no
change. A configuration that left `repositories` out plans no change
either.

## Import

A trust policy can be imported using `<owner>:<trust_policy_id>`, the
id `mergify oidc trust-policies list` shows. An imported policy is read
into `target`: a configuration setting the deprecated `repositories`
plans to write it once.

```shell
terraform import mergify_oidc_trust_policy.ci Mergifyio:0b7e4c1a-1f0e-4a8e-9c52-5d1c1d0a2b3c
```

[oidc]: https://docs.mergify.com/integrations/gha/oidc
[api-reference]: https://docs.mergify.com/api
