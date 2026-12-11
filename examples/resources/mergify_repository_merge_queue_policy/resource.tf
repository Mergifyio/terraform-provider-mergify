resource "mergify_repository_merge_queue_policy" "main" {
  owner      = "Mergifyio"
  repository = "monorepo"
  name       = "main without draft pull requests"

  target = {
    branches = {
      mode    = "only"
      include = ["main"]
    }
  }

  settings = {
    batch_pull_request = false
  }
}
