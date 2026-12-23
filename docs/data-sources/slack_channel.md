---
page_title: "mergify_slack_channel Data Source - mergify"
subcategory: ""
description: |-
  Look up a Slack channel connected to a Mergify organization.
---

# mergify_slack_channel (Data Source)

Look up a Slack channel connected to a Mergify organization, to attach
notification configurations to it with the `mergify_slack_*_notification`
resources.

Channels are connected from the Mergify dashboard, through Slack's
authorization flow. Terraform cannot connect or disconnect one.

## Application key permissions

The application key needs Slack at Read (`slack: read` in the
[API Reference][api-reference]). The `mergify_slack_*_notification`
resources need Slack at Read & write, which includes it.

## Example Usage

```terraform
data "mergify_slack_channel" "merge_queue" {
  owner = "Mergifyio"
  name  = "#merge-queue"
}

# A private channel or a direct message is looked up by its ID.
data "mergify_slack_channel" "private" {
  owner = "Mergifyio"
  id    = "efb5681e-7906-4ee9-843b-42e956052987"
}
```

## Private channels and direct messages

Mergify shows the name of a public channel only. The dashboard and the
API show any other one as `Private channel` followed by the first 8
characters of its ID, so its real name finds nothing: set `id` instead of
`name`, to its whole ID. A Mergify server too old to send `visibility`, as
an on-premise install can be, still shows every name, and there `name`
finds a private channel too.

Looking up a name that matches no channel fails with an error listing the
ID of each private channel connected to the organization. The API lists
them too, with the same application key:

```shell
curl -H "Authorization: Bearer $MERGIFY_TOKEN" \
  https://api.mergify.com/v1/integrations/<owner>/configuration/slack
```

To see which channel an ID is, find it in the dashboard by its first 8
characters, and send a test message from one of its notifications.

## Schema

### Required

- `owner` (String) GitHub organization the channel is connected to.

### Optional

Exactly one of `id` and `name` is required; the other one is read.

- `id` (String) ID of the Slack channel configuration, to pass as
  `channel_id` to the `mergify_slack_*_notification` resources. Finds any
  channel, private channels and direct messages included.
- `name` (String) Slack channel name, with or without the leading `#`.
  Finds public channels only, except on a Mergify server too old to send
  `visibility`, where it finds any channel. When a channel was reconnected
  after Mergify lost access to it, the working connection is picked over
  the disabled one.
- `workspace` (String) Slack workspace name. Required only when channels
  with the same name are connected from several workspaces.

### Read-Only

- `visibility` (String) `public` when everyone in the Slack workspace can
  see the channel; `private` for a private channel, a direct message, or
  a channel Slack does not confirm is public. Null when the Mergify
  server is too old to say, as an on-premise install can be.
- `disabled_at` (String) When Mergify stopped being able to post to the
  channel, e.g. after the app was removed from the Slack workspace. Null
  while the channel receives notifications.
- `disabled_reason` (String) Why Mergify cannot post to the channel
  anymore. Null while the channel receives notifications.

[api-reference]: https://docs.mergify.com/api
