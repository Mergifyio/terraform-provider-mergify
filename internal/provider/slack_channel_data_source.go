package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource                   = (*SlackChannelDataSource)(nil)
	_ datasource.DataSourceWithConfigure      = (*SlackChannelDataSource)(nil)
	_ datasource.DataSourceWithValidateConfig = (*SlackChannelDataSource)(nil)
)

type SlackChannelDataSource struct {
	client *Client
}

type SlackChannelDataSourceModel struct {
	ID             types.String `tfsdk:"id"`
	Owner          types.String `tfsdk:"owner"`
	Name           types.String `tfsdk:"name"`
	Visibility     types.String `tfsdk:"visibility"`
	Workspace      types.String `tfsdk:"workspace"`
	DisabledAt     types.String `tfsdk:"disabled_at"`
	DisabledReason types.String `tfsdk:"disabled_reason"`
}

func NewSlackChannelDataSource() datasource.DataSource {
	return &SlackChannelDataSource{}
}

func (d *SlackChannelDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_slack_channel"
}

func (d *SlackChannelDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Look up a Slack channel connected to a Mergify organization. Channels are connected from the Mergify dashboard; Terraform cannot connect one.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "ID of the Slack channel configuration, to pass as `channel_id` to the `mergify_slack_*_notification` resources. Set it to look up any channel, private channels and direct messages included. Exactly one of `id` and `name` is required.",
			},
			"owner": schema.StringAttribute{
				Required:    true,
				Description: "GitHub organization the channel is connected to.",
			},
			"name": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Slack channel name, with or without the leading `#`. Finds public channels only: Mergify does not show the name of a private channel or a direct message, looked up by `id` instead. A Mergify server too old to send `visibility` still shows every name, and there it finds any channel. Exactly one of `id` and `name` is required.",
			},
			"visibility": schema.StringAttribute{
				Computed:    true,
				Description: "`public` when everyone in the Slack workspace can see the channel, `private` for a private channel, a direct message, or a channel Slack does not confirm is public. Null when the Mergify server is too old to say.",
			},
			"workspace": schema.StringAttribute{
				Optional:    true,
				Description: "Slack workspace name. Required only when channels with the same name are connected from several workspaces.",
			},
			"disabled_at": schema.StringAttribute{
				Computed:    true,
				Description: "When Mergify stopped being able to post to the channel. Null while the channel receives notifications.",
			},
			"disabled_reason": schema.StringAttribute{
				Computed:    true,
				Description: "Why Mergify cannot post to the channel anymore. Null while the channel receives notifications.",
			},
		},
	}
}

func (d *SlackChannelDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected provider data type",
			fmt.Sprintf("Expected *Client, got %T. This is a provider bug; please report it.", req.ProviderData),
		)
		return
	}
	d.client = client
}

func (d *SlackChannelDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var data SlackChannelDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.ID.IsUnknown() || data.Name.IsUnknown() {
		return
	}
	if data.ID.IsNull() == data.Name.IsNull() {
		resp.Diagnostics.AddError(
			"Set exactly one of `id` and `name`",
			"A Slack channel is looked up by its `name` when it is public, or by its `id`, which works for private channels and direct messages too.",
		)
	}
}

func (d *SlackChannelDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	defer d.client.warnOfSunset(&resp.Diagnostics)
	var data SlackChannelDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	configuration, err := d.client.GetSlackConfiguration(ctx, data.Owner.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Mergify API error listing Slack channels", err.Error())
		return
	}

	name := strings.TrimPrefix(data.Name.ValueString(), "#")
	var matches []SlackChannel
	for _, ch := range configuration.Channels {
		if data.ID.IsNull() {
			if strings.TrimPrefix(ch.SlackChannel, "#") != name {
				continue
			}
		} else if !strings.EqualFold(ch.ID, data.ID.ValueString()) {
			continue
		}
		if !data.Workspace.IsNull() && (ch.SlackTeamName == nil || *ch.SlackTeamName != data.Workspace.ValueString()) {
			continue
		}
		matches = append(matches, ch)
	}
	// Reconnecting a channel Mergify can no longer post to adds a new one and
	// leaves the disabled one behind: the one that works is the one wanted.
	var enabled []SlackChannel
	for _, ch := range matches {
		if ch.DisabledAt == nil {
			enabled = append(enabled, ch)
		}
	}
	if len(enabled) > 0 {
		matches = enabled
	}

	if len(matches) == 0 {
		wanted := fmt.Sprintf("named %q", data.Name.ValueString())
		if !data.ID.IsNull() {
			wanted = fmt.Sprintf("with the ID %q", data.ID.ValueString())
		}
		resp.Diagnostics.AddError(
			"Slack channel not found",
			fmt.Sprintf("No Slack channel %s%s is connected to %s.", wanted, workspaceSuffix(data.Workspace), data.Owner.ValueString())+
				howToFindSlackChannel(configuration.Channels),
		)
		return
	}
	if len(matches) > 1 {
		resp.Diagnostics.AddError(
			"Several Slack channels match",
			fmt.Sprintf("%d Slack channels named %q are connected to %s. Set `workspace` to pick one when they are in different workspaces, or `id` instead of `name`:\n%s",
				len(matches), data.Name.ValueString(), data.Owner.ValueString(), listSlackChannels(matches)),
		)
		return
	}

	ch := matches[0]
	// What the configuration sets stays as it spells it.
	if data.ID.IsNull() {
		data.ID = types.StringValue(ch.ID)
	} else {
		data.Name = types.StringValue(ch.SlackChannel)
	}
	data.Visibility = types.StringPointerValue(ch.Visibility)
	data.DisabledAt = types.StringPointerValue(ch.DisabledAt)
	data.DisabledReason = types.StringPointerValue(ch.DisabledReason)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func workspaceSuffix(workspace types.String) string {
	if workspace.IsNull() {
		return ""
	}
	return fmt.Sprintf(" in workspace %q", workspace.ValueString())
}

// howToFindSlackChannel ends the error of a lookup that matched none of the
// organization's channels. A server too old to send the visibility still names
// its private channels, so nothing is said of them.
func howToFindSlackChannel(channels []SlackChannel) string {
	const connect = " Connect it from the Mergify dashboard first."
	var private []SlackChannel
	for _, ch := range channels {
		if ch.Visibility != nil && *ch.Visibility == "private" {
			private = append(private, ch)
		}
	}
	if len(private) == 0 {
		return connect
	}
	return connect + "\n\nA private channel or a direct message is not found by its name, which Mergify does not show: set `id` instead of `name`, to the whole ID of one of these:\n" +
		listSlackChannels(private) +
		"\n\nThe Mergify dashboard shows each as `Private channel` followed by the first 8 characters of its ID. To see which channel it is, send a test message there from one of its notifications."
}

// listSlackChannels lists channels by ID, one per line, indented so that
// Terraform does not wrap them.
func listSlackChannels(channels []SlackChannel) string {
	lines := make([]string, 0, len(channels))
	for _, ch := range channels {
		line := "  " + ch.ID
		if ch.SlackTeamName != nil {
			line += fmt.Sprintf(" in workspace %q", *ch.SlackTeamName)
		}
		if ch.DisabledAt != nil {
			line += ", disabled"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
