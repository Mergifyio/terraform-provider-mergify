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
