data "mergify_slack_channel" "merge_queue" {
  owner = "Mergifyio"
  name  = "#merge-queue"
}

# A private channel or a direct message is looked up by its ID.
data "mergify_slack_channel" "private" {
  owner = "Mergifyio"
  id    = "efb5681e-7906-4ee9-843b-42e956052987"
}
