package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var (
	_ resource.Resource                = (*MergeQueuePolicyResource)(nil)
	_ resource.ResourceWithConfigure   = (*MergeQueuePolicyResource)(nil)
	_ resource.ResourceWithImportState = (*MergeQueuePolicyResource)(nil)
)

const batchPullRequestDescription = "Whether the merge queue opens a draft pull request to check a batch. " +
	"When `false`, Mergify pushes the batch to its queue branch and reads the CI of that branch's head commit, " +
	"with no pull request: the CI of the base branch must run on a `push` to the branches under the " +
	"`queue_branch_prefix` of your queue rules (`mergify/merge-queue/` by default). " +
	"A queue rule that uses `merge_method: fast-forward` or `allow_queue_branch_edit`, or " +
	"`merge_method: merge-batch` in the `isolated` mode or with a `merge_bot_account` in the `parallel` mode, " +
	"needs a draft pull request: unless its checks run in place, Mergify does not queue a pull request for " +
	"such a rule on a base branch where this is `false`."

const mergeQueuePolicyRule = "Every active merge queue policy whose target holds a base branch applies to it, " +
	"with no order between them. For each setting, a branch gets the default when no policy that applies sets it, " +
	"their value when they agree, and the safest value when they disagree: for `batch_pull_request`, `true`, " +
	"a draft pull request, which works with any CI."

const patternDescription = "A name, or a glob pattern matching names as the `*=` condition operator does: " +
	"`*` matches within one path segment, `**` across `/`. `~ALL`, alone in `include_patterns`, matches every one."

const patternsDeprecation = "Use `mode`, `include` and `exclude`, which take no `~` pattern. " +
	"Mergify serves the patterns until 2028-06-30."

var enforcements = []string{"active", "disabled"}

// The patterns that read back as written: `~ALL` alone among those
// included, and not among those excluded, which Mergify saves as a target
// selecting nothing. Mergify saves `~DEFAULT_BRANCH` as a branch name.
const (
	allPattern           = "~ALL"
	defaultBranchPattern = "~DEFAULT_BRANCH"
)

var mergeQueuePolicySelectionType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"mode":             types.StringType,
	"include":          types.SetType{ElemType: types.StringType},
	"exclude":          types.SetType{ElemType: types.StringType},
	"include_patterns": types.SetType{ElemType: types.StringType},
	"exclude_patterns": types.SetType{ElemType: types.StringType},
}}

type mergeQueuePolicySelectionModel struct {
	policySelectionModel
	IncludePatterns types.Set `tfsdk:"include_patterns"`
	ExcludePatterns types.Set `tfsdk:"exclude_patterns"`
}

var mergeQueuePolicySettingsType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"batch_pull_request": types.BoolType,
}}

// mergeQueuePolicyHolder is what holds a merge queue policy: an organization,
// whose policies target its repositories and their base branches, or a
// repository, whose policies target its own base branches. The two differ
// only by the arguments naming the holder and the repositories of the
// target, so a single resource implementation serves both.
type mergeQueuePolicyHolder int

const (
	organizationHolder mergeQueuePolicyHolder = iota
	repositoryHolder
)

func (h mergeQueuePolicyHolder) typeSuffix() string {
	return [...]string{"_organization_merge_queue_policy", "_repository_merge_queue_policy"}[h]
}

func (h mergeQueuePolicyHolder) importIDForm() string {
	return [...]string{"<owner>:<policy_id>", "<owner>/<repository>:<policy_id>"}[h]
}

// parseImportID reads an import ID. A policy id is a UUID, and neither an
// owner nor a repository name holds a `:` or a `/`.
func (h mergeQueuePolicyHolder) parseImportID(id string) (MergeQueuePolicyScope, string, bool) {
	var scope MergeQueuePolicyScope
	holder, policyID, found := strings.Cut(id, ":")
	if !found || policyID == "" || strings.ContainsAny(policyID, ":/") {
		return scope, "", false
	}
	if h == organizationHolder {
		scope.Owner = holder
		return scope, policyID, scope.Owner != "" && !strings.Contains(scope.Owner, "/")
	}
	scope.Owner, scope.Repository, found = strings.Cut(holder, "/")
	return scope, policyID, found && scope.Owner != "" && scope.Repository != "" && !strings.Contains(scope.Repository, "/")
}

func (h mergeQueuePolicyHolder) targetType() types.ObjectType {
	attrTypes := map[string]attr.Type{"branches": mergeQueuePolicySelectionType}
	if h == organizationHolder {
		attrTypes["repositories"] = mergeQueuePolicySelectionType
	}
	return types.ObjectType{AttrTypes: attrTypes}
}

type MergeQueuePolicyResource struct {
	client *Client
	holder mergeQueuePolicyHolder
}

func NewOrganizationMergeQueuePolicyResource() resource.Resource {
	return &MergeQueuePolicyResource{holder: organizationHolder}
}

func NewRepositoryMergeQueuePolicyResource() resource.Resource {
	return &MergeQueuePolicyResource{holder: repositoryHolder}
}

func (r *MergeQueuePolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + r.holder.typeSuffix()
}

func requiredReplacingString(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Required:    true,
		Description: description,
		PlanModifiers: []planmodifier.String{
			stringplanmodifier.RequiresReplace(),
		},
	}
}

// selectionAttribute is what the target selects of the repositories or of
// the base branches, its entries described by entries, which a
// configuration sets either with `mode`, `include` and `exclude`, or with
// the deprecated patterns.
func selectionAttribute(description, entries string, branches bool) schema.SingleNestedAttribute {
	deprecated := "Deprecated: " + patternsDeprecation + " "
	var once []validator.Set
	if !branches {
		once = []validator.Set{repositoriesOnce{}}
	}
	return schema.SingleNestedAttribute{
		Required:      true,
		Description:   description,
		Validators:    []validator.Object{selectionForMode{}, patternsOrMode{branches}},
		PlanModifiers: []planmodifier.Object{selectionPlan{}},
		Attributes: map[string]schema.Attribute{
			"mode": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: selectionModeDescription + " Required unless the deprecated `include_patterns` is set.",
				Validators:  []validator.String{stringOneOf(selectionModes)},
			},
			"include": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Description: includeDescription(entries),
				Validators:  once,
			},
			"exclude": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Description: excludeDescription(entries),
				Validators:  once,
			},
			"include_patterns": schema.SetAttribute{
				Optional:           true,
				Computed:           true,
				ElementType:        types.StringType,
				DeprecationMessage: patternsDeprecation,
				Description:        deprecated + "The ones targeted, at least one. " + patternDescription,
				Validators:         append([]validator.Set{setNotEmpty{"Must hold at least one pattern."}}, once...),
			},
			"exclude_patterns": schema.SetAttribute{
				Optional:           true,
				Computed:           true,
				ElementType:        types.StringType,
				DeprecationMessage: patternsDeprecation,
				Description:        deprecated + "The ones never targeted, even when included. " + patternDescription + " Defaults to none.",
				Validators:         once,
			},
		},
	}
}

func (r *MergeQueuePolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	targetAttributes := map[string]schema.Attribute{
		"branches": selectionAttribute("The base branches the policy applies to: the base branch of a pull request or of a merge queue batch.",
			"branch "+globDescription, true),
	}
	attributes := map[string]schema.Attribute{
		"id": schema.StringAttribute{
			Computed:    true,
			Description: "The id of the policy.",
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"name": schema.StringAttribute{
			Required:    true,
			Description: "The policy's name, unique among the policies of its organization or repository.",
		},
		"enforcement": schema.StringAttribute{
			Optional:    true,
			Computed:    true,
			Default:     stringdefault.StaticString("active"),
			Description: "`active` applies the policy; `disabled` keeps it listed without applying it. Defaults to `active`.",
			Validators:  []validator.String{stringOneOf(enforcements)},
		},
		"settings": schema.SingleNestedAttribute{
			Required:    true,
			Description: "The merge queue settings the policy sets, at least one. A setting left out is not set by the policy.",
			Validators:  []validator.Object{setsSomething{}},
			Attributes: map[string]schema.Attribute{
				"batch_pull_request": schema.BoolAttribute{
					Optional:    true,
					Description: batchPullRequestDescription,
				},
			},
		},
	}
	var description string
	switch r.holder {
	case organizationHolder:
		description = "Manage a merge queue policy of an organization, which sets merge queue settings for the base branches of the repositories it targets. " + mergeQueuePolicyRule
		attributes["owner"] = requiredReplacingString("GitHub organization holding the policy.")
		targetAttributes["repositories"] = selectionAttribute("The repositories the policy applies to. "+repositoryNamesDescription,
			"repository names or glob patterns matching them, as the `*=` condition operator reads them (`app-*`)", false)
	case repositoryHolder:
		description = "Manage a merge queue policy of a repository, which sets merge queue settings for the base branches of the repository it targets. " + mergeQueuePolicyRule
		attributes["owner"] = requiredReplacingString("GitHub organization or user that owns the repository.")
		attributes["repository"] = requiredReplacingString("GitHub repository holding the policy.")
	}
	attributes["target"] = schema.SingleNestedAttribute{
		Required:    true,
		Description: "What the policy applies to.",
		Attributes:  targetAttributes,
	}
	resp.Schema = schema.Schema{Description: description, Attributes: attributes}
}

func (r *MergeQueuePolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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
	r.client = client
}

func (r *MergeQueuePolicyResource) scope(ctx context.Context, from attributeGetter, diags *diag.Diagnostics) MergeQueuePolicyScope {
	scope := MergeQueuePolicyScope{Owner: getString(ctx, from, "owner", diags)}
	if r.holder == repositoryHolder {
		scope.Repository = getString(ctx, from, "repository", diags)
	}
	return scope
}

// getSelection reads the selection at at of the plan, in the shape config
// sets it.
func getSelection(ctx context.Context, plan, config attributeGetter, at path.Path, diags *diag.Diagnostics) MergeQueuePolicySelection {
	var selection mergeQueuePolicySelectionModel
	diags.Append(plan.GetAttribute(ctx, at, &selection)...)
	var mode types.String
	diags.Append(config.GetAttribute(ctx, at.AtName("mode"), &mode)...)
	if mode.IsNull() {
		return MergeQueuePolicySelection{
			AsPatterns:      true,
			IncludePatterns: orEmpty(setToStrings(ctx, selection.IncludePatterns, diags)),
			ExcludePatterns: orEmpty(setToStrings(ctx, selection.ExcludePatterns, diags)),
		}
	}
	return MergeQueuePolicySelection{PolicySelection: selection.selection(ctx, diags)}
}

// policy reads the policy the plan describes.
func (r *MergeQueuePolicyResource) policy(ctx context.Context, plan, config attributeGetter, diags *diag.Diagnostics) MergeQueuePolicy {
	target := path.Root("target")
	policy := MergeQueuePolicy{
		Name:        getString(ctx, plan, "name", diags),
		Enforcement: getString(ctx, plan, "enforcement", diags),
		Target: MergeQueuePolicyTarget{
			Branches: getSelection(ctx, plan, config, target.AtName("branches"), diags),
		},
	}
	if r.holder == organizationHolder {
		repositories := getSelection(ctx, plan, config, target.AtName("repositories"), diags)
		policy.Target.Repositories = &repositories
	}
	var batchPullRequest types.Bool
	diags.Append(plan.GetAttribute(ctx, path.Root("settings").AtName("batch_pull_request"), &batchPullRequest)...)
	policy.Settings.BatchPullRequest = batchPullRequest.ValueBoolPointer()
	return policy
}

// mergeQueueSelectionValue is the selection Mergify answered, each name
// spelled as one of known equal to it but for case.
func mergeQueueSelectionValue(ctx context.Context, selection MergeQueuePolicySelection, known []string, diags *diag.Diagnostics) types.Object {
	value, d := types.ObjectValueFrom(ctx, mergeQueuePolicySelectionType.AttrTypes, mergeQueuePolicySelectionModel{
		policySelectionModel: selectionModel(ctx, selection.PolicySelection, known, diags),
		IncludePatterns:      setFrom(ctx, types.StringType, keepCasing(known, selection.IncludePatterns), diags),
		ExcludePatterns:      setFrom(ctx, types.StringType, keepCasing(known, selection.ExcludePatterns), diags),
	})
	diags.Append(d...)
	return value
}

func settingsValue(settings MergeQueuePolicySettings, diags *diag.Diagnostics) attr.Value {
	value, d := types.ObjectValue(mergeQueuePolicySettingsType.AttrTypes, map[string]attr.Value{
		"batch_pull_request": types.BoolPointerValue(settings.BatchPullRequest),
	})
	diags.Append(d...)
	return value
}

// setState stores the policy as the API answered it, its repositories
// spelled as known, the plan or the state, spells them.
func (r *MergeQueuePolicyResource) setState(ctx context.Context, policy *MergeQueuePolicy, known attributeGetter, state attributeSetter, diags *diag.Diagnostics) {
	targetValues := map[string]attr.Value{
		"branches": mergeQueueSelectionValue(ctx, policy.Target.Branches, nil, diags),
	}
	if r.holder == organizationHolder {
		var repositories MergeQueuePolicySelection
		if policy.Target.Repositories != nil {
			repositories = *policy.Target.Repositories
		}
		var selection types.Object
		diags.Append(known.GetAttribute(ctx, path.Root("target").AtName("repositories"), &selection)...)
		names := selectedNames(ctx, selection, diags, "include", "exclude", "include_patterns", "exclude_patterns")
		targetValues["repositories"] = mergeQueueSelectionValue(ctx, repositories, names, diags)
	}
	target, d := types.ObjectValue(r.holder.targetType().AttrTypes, targetValues)
	diags.Append(d...)

	diags.Append(state.SetAttribute(ctx, path.Root("id"), strings.ToLower(policy.ID))...)
	diags.Append(state.SetAttribute(ctx, path.Root("name"), policy.Name)...)
	diags.Append(state.SetAttribute(ctx, path.Root("enforcement"), policy.Enforcement)...)
	diags.Append(state.SetAttribute(ctx, path.Root("target"), target)...)
	diags.Append(state.SetAttribute(ctx, path.Root("settings"), settingsValue(policy.Settings, diags))...)
}

type attributeSetter interface {
	SetAttribute(ctx context.Context, p path.Path, value any) diag.Diagnostics
}

func addMergeQueuePolicyError(diags *diag.Diagnostics, action string, err error) {
	code, detail := APIErrorCode(err)
	switch code {
	case "MERGE_QUEUE_SETTING_NOT_AVAILABLE":
		// Only a Mergify server released before `false` was open to every
		// organization still answers it.
		diags.AddAttributeError(path.Root("settings").AtName("batch_pull_request"), "batch_pull_request = false is not available to this organization", detail)
	case "MERGE_QUEUE_POLICY_INVALID_PATTERN":
		diags.AddAttributeError(path.Root("target"), "Invalid merge queue policy target pattern", detail)
	case "MERGE_QUEUE_POLICY_REPOSITORY_UNKNOWN":
		diags.AddAttributeError(path.Root("target").AtName("repositories"), "Unknown repository in merge queue policy", detail)
	case "MERGE_QUEUE_POLICY_NAME_TAKEN":
		diags.AddAttributeError(path.Root("name"), "Merge queue policy name already taken", detail)
	case "MERGE_QUEUE_POLICY_LIMIT_REACHED":
		diags.AddError("Too many merge queue policies", detail)
	default:
		diags.AddError("Mergify API error "+action+" merge queue policy", err.Error())
	}
}

func (r *MergeQueuePolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	scope := r.scope(ctx, req.Plan, &resp.Diagnostics)
	policy := r.policy(ctx, req.Plan, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.client.CreateMergeQueuePolicy(ctx, scope, policy)
	if err != nil {
		addMergeQueuePolicyError(&resp.Diagnostics, "creating", err)
		return
	}
	if created.ID == "" {
		resp.Diagnostics.AddError("Mergify API error creating merge queue policy", "The API did not return the id of the created policy.")
		return
	}

	resp.State.Raw = req.Plan.Raw
	r.setState(ctx, created, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *MergeQueuePolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	scope := r.scope(ctx, req.State, &resp.Diagnostics)
	id := getString(ctx, req.State, "id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	policy, err := r.client.GetMergeQueuePolicy(ctx, scope, id)
	if err != nil {
		if IsNotFound(err) {
			// The policy, its repository or its organization is gone.
			resp.State.RemoveResource(ctx)
			return
		}
		addMergeQueuePolicyError(&resp.Diagnostics, "reading", err)
		return
	}
	r.setState(ctx, policy, req.State, &resp.State, &resp.Diagnostics)
}

func (r *MergeQueuePolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	scope := r.scope(ctx, req.Plan, &resp.Diagnostics)
	id := getString(ctx, req.State, "id", &resp.Diagnostics)
	policy := r.policy(ctx, req.Plan, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	updated, err := r.client.UpdateMergeQueuePolicy(ctx, scope, id, policy)
	if err != nil {
		addMergeQueuePolicyError(&resp.Diagnostics, "updating", err)
		return
	}

	resp.State.Raw = req.Plan.Raw
	r.setState(ctx, updated, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *MergeQueuePolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	scope := r.scope(ctx, req.State, &resp.Diagnostics)
	id := getString(ctx, req.State, "id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.DeleteMergeQueuePolicy(ctx, scope, id); err != nil && !IsNotFound(err) {
		addMergeQueuePolicyError(&resp.Diagnostics, "deleting", err)
	}
}

func (r *MergeQueuePolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	scope, policyID, ok := r.holder.parseImportID(req.ID)
	if !ok {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			"Expected import ID in the form `"+r.holder.importIDForm()+"`, got: "+req.ID,
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("owner"), scope.Owner)...)
	if r.holder == repositoryHolder {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("repository"), scope.Repository)...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), policyID)...)
}

// setNotEmpty refuses a set holding no element, answering detail.
type setNotEmpty struct{ detail string }

func (setNotEmpty) Description(context.Context) string { return "must hold at least one element" }

func (v setNotEmpty) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v setNotEmpty) ValidateSet(_ context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if len(req.ConfigValue.Elements()) == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Empty set", v.detail)
	}
}

// stringOneOf refuses a string that is not one of values.
type stringOneOf []string

func (v stringOneOf) Description(context.Context) string {
	return "must be one of `" + strings.Join(v, "`, `") + "`"
}

func (v stringOneOf) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v stringOneOf) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if !slices.Contains(v, req.ConfigValue.ValueString()) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid value", "Got `"+req.ConfigValue.ValueString()+"`, "+v.Description(ctx)+".")
	}
}

// setsSomething refuses an object whose attributes are all null: a policy
// sets at least one setting.
type setsSomething struct{}

func (setsSomething) Description(context.Context) string { return "must set at least one setting" }

func (v setsSomething) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (setsSomething) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, value := range req.ConfigValue.Attributes() {
		if !value.IsNull() {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(req.Path, "No setting set", "A merge queue policy sets at least one setting.")
}

// patternsOrMode refuses a selection set both ways, or neither, and the
// deprecated patterns that Mergify would not read back as written.
type patternsOrMode struct {
	// Whether the selection is of base branches, rather than repositories.
	branches bool
}

func (patternsOrMode) Description(context.Context) string {
	return "either `mode`, `include` and `exclude`, or the deprecated `include_patterns` and `exclude_patterns`"
}

func (v patternsOrMode) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v patternsOrMode) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var selection mergeQueuePolicySelectionModel
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &selection, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	const both = "Set `mode`, `include` and `exclude` in place of the deprecated `include_patterns` and `exclude_patterns`."
	switch {
	case selection.Mode.IsNull() && selection.IncludePatterns.IsNull():
		resp.Diagnostics.AddAttributeError(req.Path.AtName("mode"), "Missing mode", "Set `mode`, `all` or `only`.")
	case !selection.IncludePatterns.IsNull() && !selection.Mode.IsNull():
		resp.Diagnostics.AddAttributeError(req.Path.AtName("include_patterns"), "Both mode and patterns", both)
	case !selection.ExcludePatterns.IsNull() && !selection.Mode.IsNull():
		resp.Diagnostics.AddAttributeError(req.Path.AtName("exclude_patterns"), "Both mode and patterns", both)
	case !selection.IncludePatterns.IsNull() && !(selection.Include.IsNull() && selection.Exclude.IsNull()):
		resp.Diagnostics.AddAttributeError(req.Path.AtName("include_patterns"), "Both patterns and include or exclude", both)
	}
	for _, at := range []struct {
		name     string
		patterns types.Set
	}{{"include_patterns", selection.IncludePatterns}, {"exclude_patterns", selection.ExcludePatterns}} {
		holds := func(pattern string) bool {
			return slices.ContainsFunc(at.patterns.Elements(), types.StringValue(pattern).Equal)
		}
		switch {
		case v.branches && holds(defaultBranchPattern):
			resp.Diagnostics.AddAttributeError(req.Path.AtName(at.name), "~DEFAULT_BRANCH in patterns",
				"Mergify saves `~DEFAULT_BRANCH` as the name of the default branch of the repositories the policy "+
					"targets, `main` when they do not share one, which the next plan would show as a change: name the "+
					"branch instead, with `mode = \"only\"` and `include = [\"main\"]` for instance.")
		case at.name == "exclude_patterns" && holds(allPattern):
			resp.Diagnostics.AddAttributeError(req.Path.AtName(at.name), "~ALL excluded",
				"Excluding every one selects nothing: set `enforcement = \"disabled\"` to keep the policy without applying it.")
		case holds(allPattern) && len(at.patterns.Elements()) > 1:
			resp.Diagnostics.AddAttributeError(req.Path.AtName(at.name), "~ALL with other patterns",
				"`~ALL` includes every one, which Mergify saves alone: list it alone, or set `mode = \"all\"`.")
		}
	}
}

// selectionPlan plans the attributes of a selection its configuration
// leaves out: those of the other way of setting it are the state's when the
// configured ones are, and unknown otherwise, as Mergify derives them.
type selectionPlan struct{}

func (selectionPlan) Description(context.Context) string {
	return "plans the selection the configuration does not set as the one the state holds"
}

func (v selectionPlan) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (selectionPlan) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var plan, state mergeQueuePolicySelectionModel
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	held := !req.StateValue.IsNull() && !req.StateValue.IsUnknown()
	if held {
		resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	orNone := func(set types.Set) types.Set {
		if set.IsNull() {
			return emptyStringSet
		}
		return set
	}
	unknown := types.SetUnknown(types.StringType)
	if !plan.Mode.IsNull() {
		plan.Include, plan.Exclude = orNone(plan.Include), orNone(plan.Exclude)
		plan.IncludePatterns, plan.ExcludePatterns = unknown, unknown
		if held && !state.IncludePatterns.IsNull() && plan.Mode.Equal(state.Mode) && plan.Include.Equal(state.Include) && plan.Exclude.Equal(state.Exclude) {
			plan.IncludePatterns, plan.ExcludePatterns = state.IncludePatterns, state.ExcludePatterns
		}
	} else {
		plan.ExcludePatterns = orNone(plan.ExcludePatterns)
		plan.Mode, plan.Include, plan.Exclude = types.StringUnknown(), unknown, unknown
		// A state written by 0.6.0, not refreshed, holds no mode.
		if held && !state.Mode.IsNull() && plan.IncludePatterns.Equal(state.IncludePatterns) && plan.ExcludePatterns.Equal(state.ExcludePatterns) {
			plan.Mode, plan.Include, plan.Exclude = state.Mode, state.Include, state.Exclude
		}
	}
	value, d := types.ObjectValueFrom(ctx, mergeQueuePolicySelectionType.AttrTypes, plan)
	resp.Diagnostics.Append(d...)
	resp.PlanValue = value
}
