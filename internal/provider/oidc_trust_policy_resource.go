package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var (
	_ resource.Resource                   = (*OIDCTrustPolicyResource)(nil)
	_ resource.ResourceWithConfigure      = (*OIDCTrustPolicyResource)(nil)
	_ resource.ResourceWithImportState    = (*OIDCTrustPolicyResource)(nil)
	_ resource.ResourceWithValidateConfig = (*OIDCTrustPolicyResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*OIDCTrustPolicyResource)(nil)
)

const oidcTrustPolicyDescription = "Manage an OIDC trust policy of an organization: which GitHub Actions jobs get a " +
	"Mergify OIDC CI token from their ID token, and what that token may do on the job's repository. " +
	"A job gets a token when one active policy of its organization matches it, and a policy matches when each of " +
	"its lines does: the repositories and base branches of its target, and the events, workflows and environments " +
	"of the job. Policies only allow: there is no order and no deny, so a strict policy cannot hold back what a " +
	"broad one allows."

const oidcBranchesDescription = "The base branches whose jobs the policy matches: the branch a push updates or a " +
	"run is started on, the base branch of a pull request, the branch a GitHub merge queue group merges into. " +
	"A job of a tag, on no branch, is matched by `all` alone. A job of a `pull_request` event runs the code of " +
	"the pull request's head: anyone who can push a branch to the repository gets the token of a policy allowing " +
	"that event, whatever its base branches. Defaults to every branch."

const repositoriesDeprecation = "Use `target`, which names the repositories, and holds base branches, glob " +
	"patterns and a disabled `enforcement`. `repositories` writes through API routes Mergify serves until 2028-06-30."

const githubActionsProvider = "github_actions"

// anyEvent, listed alone in `events`, matches every event: the API's `any`,
// which no GitHub event is named.
const anyEvent = "any"

// everyResource, Every resource, is deprecated: it grants its level on the
// resources of reachedByEveryResource alone.
const everyResource = "*"

// reachedByEveryResource is the list Mergify froze `*` to, `ci_reporting`
// excepted: a resource added since is granted only by naming it, even beside
// `*`.
var reachedByEveryResource = []string{
	"merge_queue", "merge_queue_statistics", "merge_queue_pause", "scheduled_freezes", "merge_queue_settings",
	"merge_protections", "ci_jobs", "job_retry_rules", "runners", "runner_fleet_settings", "tests", "quarantines",
	"test_retry_settings", "flaky_detection_settings", "test_tracked_branches", "test_selection", "repositories",
	"configuration", "pull_requests", "simulators", "activity_log", "slack", "datadog", "users", "products", "roles",
	"api_version", "oidc_trust_policies",
}

const everyResourceDeprecation = "`*`, Every resource, is deprecated: it gives its level on a list of resources " +
	"Mergify froze, `ci_reporting` excepted, and on none Mergify adds later. A release of this provider that moves " +
	"to the next API version refuses it."

var ciEvents = []string{"push", "pull_request", "merge_group", "schedule", "workflow_dispatch"}

var repositoriesModes = []string{"all", "all_except", "only", "visibility"}

var repositoryVisibilities = []string{"public", "internal", "private"}

var permissionLevels = []string{"read", "write"}

// ciOnlyPermissions is what a policy grants unless told otherwise, and all
// that an application key may make it grant.
var ciOnlyPermissions = map[string]string{"ci_reporting": "write"}

var oidcRepositoriesType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"mode":         types.StringType,
	"include":      types.SetType{ElemType: types.StringType},
	"exclude":      types.SetType{ElemType: types.StringType},
	"visibilities": types.SetType{ElemType: types.StringType},
}}

var oidcTargetType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"repositories": oidcRepositoriesType,
	"branches":     policySelectionType,
}}

var trustPolicyRepositoriesType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"mode":         types.StringType,
	"ids":          types.SetType{ElemType: types.Int64Type},
	"visibilities": types.SetType{ElemType: types.StringType},
}}

var trustPolicyWorkflowType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"path":          types.StringType,
	"repository_id": types.Int64Type,
	"ref":           types.StringType,
}}

var githubActionsType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"events":       types.SetType{ElemType: types.StringType},
	"workflows":    types.SetType{ElemType: trustPolicyWorkflowType},
	"environments": types.SetType{ElemType: types.StringType},
}}

type oidcTrustPolicyModel struct {
	ID            types.String `tfsdk:"id"`
	Owner         types.String `tfsdk:"owner"`
	Name          types.String `tfsdk:"name"`
	Enforcement   types.String `tfsdk:"enforcement"`
	Target        types.Object `tfsdk:"target"`
	Repositories  types.Object `tfsdk:"repositories"`
	GitHubActions types.Object `tfsdk:"github_actions"`
	Permissions   types.Map    `tfsdk:"permissions"`
}

type oidcTargetModel struct {
	Repositories types.Object `tfsdk:"repositories"`
	Branches     types.Object `tfsdk:"branches"`
}

type oidcRepositoriesModel struct {
	policySelectionModel
	Visibilities types.Set `tfsdk:"visibilities"`
}

type trustPolicyRepositoriesModel struct {
	Mode         types.String `tfsdk:"mode"`
	IDs          types.Set    `tfsdk:"ids"`
	Visibilities types.Set    `tfsdk:"visibilities"`
}

type githubActionsModel struct {
	Events       types.Set `tfsdk:"events"`
	Workflows    types.Set `tfsdk:"workflows"`
	Environments types.Set `tfsdk:"environments"`
}

type trustPolicyWorkflowModel struct {
	Path         types.String `tfsdk:"path"`
	RepositoryID types.Int64  `tfsdk:"repository_id"`
	Ref          types.String `tfsdk:"ref"`
}

var allOIDCRepositories = types.ObjectValueMust(oidcRepositoriesType.AttrTypes, map[string]attr.Value{
	"mode":         types.StringValue("all"),
	"include":      emptyStringSet,
	"exclude":      emptyStringSet,
	"visibilities": types.SetNull(types.StringType),
})

var allBranches = types.ObjectValueMust(policySelectionType.AttrTypes, map[string]attr.Value{
	"mode":    types.StringValue("all"),
	"include": emptyStringSet,
	"exclude": emptyStringSet,
})

// allOIDCTarget is the target of a policy whose configuration sets none:
// every repository and every branch.
var allOIDCTarget = types.ObjectValueMust(oidcTargetType.AttrTypes, map[string]attr.Value{
	"repositories": allOIDCRepositories,
	"branches":     allBranches,
})

type OIDCTrustPolicyResource struct {
	client *Client
}

func NewOIDCTrustPolicyResource() resource.Resource {
	return &OIDCTrustPolicyResource{}
}

func (r *OIDCTrustPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_oidc_trust_policy"
}

func (r *OIDCTrustPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	repositoryAttributes := selectionAttributes("repository names or glob patterns matching them, as the `*=` condition operator reads them (`app-*`)",
		repositoriesOnce{})
	repositoryAttributes["visibilities"] = schema.SetAttribute{
		Optional:    true,
		ElementType: types.StringType,
		Description: "On top of the rest, only the repositories of these visibilities, `public`, `internal` or `private`: " +
			"matched against the visibility the job's ID token gives its repository when the job runs, so a job whose " +
			"ID token gives none is not matched. Defaults to any.",
		Validators: []validator.Set{
			setNotEmpty{"List at least one visibility, or leave `visibilities` out for any."},
			setOfOneOf(repositoryVisibilities),
		},
	}
	resp.Schema = schema.Schema{
		Description: oidcTrustPolicyDescription,
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "The id of the policy.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"owner": requiredReplacingString("GitHub organization holding the policy."),
			"name": schema.StringAttribute{
				Required:    true,
				Description: "The policy's name, unique among the organization's trust policies.",
			},
			"enforcement": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("active"),
				Description: "`active` applies the policy; `disabled` keeps it listed without allowing any job. Defaults to `active`.",
				Validators:  []validator.String{stringOneOf(enforcements)},
			},
			"target": schema.SingleNestedAttribute{
				Optional: true,
				Computed: true,
				Default:  objectdefault.StaticValue(allOIDCTarget),
				Description: "The repositories and the base branches whose jobs the policy matches. Defaults to every " +
					"repository Mergify's GitHub App can access and every branch, new ones included.",
				Attributes: map[string]schema.Attribute{
					"repositories": schema.SingleNestedAttribute{
						Optional: true,
						Computed: true,
						Default:  objectdefault.StaticValue(allOIDCRepositories),
						Description: "The repositories whose jobs the policy matches. " + repositoryNamesDescription +
							" Defaults to every repository Mergify's GitHub App can access, new ones included.",
						Validators: []validator.Object{selectionForMode{}},
						Attributes: repositoryAttributes,
					},
					"branches": schema.SingleNestedAttribute{
						Optional:    true,
						Computed:    true,
						Default:     objectdefault.StaticValue(allBranches),
						Description: oidcBranchesDescription,
						Validators:  []validator.Object{selectionForMode{}},
						Attributes:  selectionAttributes("branch " + globDescription),
					},
				},
			},
			"repositories": schema.SingleNestedAttribute{
				Optional:           true,
				Computed:           true,
				DeprecationMessage: repositoriesDeprecation,
				Description:        "Deprecated: " + repositoriesDeprecation + " The repositories whose jobs the policy matches, by id.",
				Validators:         []validator.Object{repositoriesForMode{}},
				Attributes: map[string]schema.Attribute{
					"mode": schema.StringAttribute{
						Required: true,
						Description: "`all`: every repository Mergify's GitHub App can access, new ones included as they are added. " +
							"`only` the repositories of `ids`, or `all_except` them, new ones included. " +
							"`visibility`: every repository whose visibility is one of `visibilities`, new ones included.",
						Validators: []validator.String{stringOneOf(repositoriesModes)},
					},
					"ids": schema.SetAttribute{
						Optional:    true,
						ElementType: types.Int64Type,
						Description: "The GitHub ids of the repositories, for the `only` and `all_except` modes: the `repo_id` of the GitHub provider's `github_repository`.",
						Validators:  []validator.Set{setNotEmpty{"List at least one repository id."}},
					},
					"visibilities": schema.SetAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "`public`, `internal` or `private`, for the `visibility` mode: matched against the visibility " +
							"the job's ID token gives its repository when the job runs. A job whose ID token gives none is not matched.",
						Validators: []validator.Set{
							setNotEmpty{"List at least one visibility."},
							setOfOneOf(repositoryVisibilities),
						},
					},
				},
			},
			"github_actions": schema.SingleNestedAttribute{
				Required: true,
				Description: "What the policy matches of a GitHub Actions job, besides its repository and base branch: its " +
					"events, workflows and environments. `{}` matches the jobs started by the CI events, running any workflow, in any environment.",
				Attributes: map[string]schema.Attribute{
					"events": schema.SetAttribute{
						Optional:    true,
						Computed:    true,
						ElementType: types.StringType,
						Default:     setdefault.StaticValue(stringSet(ciEvents)),
						Description: "The job's `event_name`, or `[\"any\"]` for any event. Defaults to the CI events: " +
							"`push`, `pull_request`, `merge_group`, `schedule` and `workflow_dispatch`. " +
							"`pull_request_target`, `workflow_run` and `issue_comment` run with the repository's identity " +
							"on behalf of people who cannot push to it: they stay out unless listed.",
						Validators: []validator.Set{
							setNotEmpty{"List at least one event, or `any`."},
							anyEventAlone{},
						},
					},
					"workflows": schema.SetNestedAttribute{
						Optional:    true,
						Description: "The workflow the job runs. Defaults to any.",
						Validators:  []validator.Set{setNotEmpty{"List at least one workflow, or leave `workflows` out for any workflow."}},
						NestedObject: schema.NestedAttributeObject{
							Validators: []validator.Object{refPinsReusableWorkflow{}},
							Attributes: map[string]schema.Attribute{
								"path": schema.StringAttribute{
									Required:    true,
									Description: "The workflow file's path in its repository: `.github/workflows/ci.yml`.",
								},
								"repository_id": schema.Int64Attribute{
									Optional: true,
									Description: "For a reusable workflow the job runs, the GitHub id of the repository holding it, " +
										"one of the organization's that Mergify's GitHub App can access. Left out, the workflow " +
										"file is one of the job's own repository, which started the run.",
								},
								"ref": schema.StringAttribute{
									Optional: true,
									Description: "For a reusable workflow, the ref of it that matches: a ref (`refs/heads/main`, " +
										"`refs/tags/v1`) or a commit sha. Left out, any ref matches. A protected ref is the one way " +
										"to be sure that someone pushing a branch cannot edit the workflow that holds the token.",
								},
							},
						},
					},
					"environments": schema.SetAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "The job's environment. Defaults to any, which includes a job that runs in none.",
						Validators:  []validator.Set{setNotEmpty{"List at least one environment, or leave `environments` out for any environment."}},
					},
				},
			},
			"permissions": schema.MapAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default:     mapdefault.StaticValue(stringMap(ciOnlyPermissions)),
				Description: "What the token of a job the policy matches may do on the job's own repository, as an " +
					"application key's permissions: each resource named with its level, `read`, or `write`, which " +
					"includes read. A job several policies match gets what each of them grants. Defaults to " +
					"`{ ci_reporting = \"write\" }`, CI Reporting alone. An application key writes only the policies " +
					"granting CI Reporting alone: only an organization admin, signed in as themselves, writes, changes " +
					"or deletes one granting more. " + everyResourceDeprecation,
				Validators: []validator.Map{permissionsValidator{}},
			},
		},
	}
}

func (r *OIDCTrustPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ValidateConfig refuses the deprecated `repositories` beside `target`, and
// with a disabled policy, which its routes cannot write.
func (r *OIDCTrustPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var target, repositories types.Object
	var enforcement types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("target"), &target)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("repositories"), &repositories)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("enforcement"), &enforcement)...)
	if repositories.IsNull() {
		return
	}
	if !target.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("repositories"), "Both target and repositories",
			"`target` replaces the deprecated `repositories`: move the repositories to `target.repositories`.")
	}
	if enforcement.ValueString() == "disabled" {
		resp.Diagnostics.AddAttributeError(path.Root("enforcement"), "Disabled with repositories",
			"The deprecated `repositories` writes only active policies: move the repositories to `target` to disable the policy.")
	}
}

// ModifyPlan plans the target of a configuration on the deprecated
// `repositories`, and keeps that attribute out of the state of one that
// leaves it out.
//
// A configuration on `repositories` gets its target from the policy written:
// planned unknown, but when `repositories` does not change. One leaving
// `repositories` out keeps it in the state while the plan changes nothing
// else, so that a configuration moving to `target` the repositories it
// named, or one written for a release that defaulted `repositories`, plans
// no change.
func (r *OIDCTrustPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var configTarget, configRepositories types.Object
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("target"), &configTarget)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("repositories"), &configRepositories)...)
	stateTarget := types.ObjectNull(oidcTargetType.AttrTypes)
	stateRepositories := types.ObjectNull(trustPolicyRepositoriesType.AttrTypes)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("target"), &stateTarget)...)
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("repositories"), &stateRepositories)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	switch {
	case !configTarget.IsNull() || configRepositories.IsNull():
	case configRepositories.Equal(stateRepositories):
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("target"), stateTarget)...)
	default:
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("target"), types.ObjectUnknown(oidcTargetType.AttrTypes))...)
	}
	if !configRepositories.IsNull() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("repositories"), stateRepositories)...)
	if !resp.Plan.Raw.Equal(req.State.Raw) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("repositories"), types.ObjectNull(trustPolicyRepositoriesType.AttrTypes))...)
	}
}

// conditions reads the lines of the job the plan describes.
func (m oidcTrustPolicyModel) conditions(ctx context.Context, diags *diag.Diagnostics) GitHubActionsConditions {
	var lines githubActionsModel
	diags.Append(m.GitHubActions.As(ctx, &lines, basetypes.ObjectAsOptions{})...)
	events := setToStrings(ctx, lines.Events, diags)
	if slices.Equal(events, []string{anyEvent}) {
		events = nil
	}
	var workflows TrustPolicyLine[TrustPolicyWorkflow]
	for _, w := range setElements[trustPolicyWorkflowModel](ctx, lines.Workflows, diags) {
		workflows = append(workflows, TrustPolicyWorkflow{
			RepositoryID: w.RepositoryID.ValueInt64Pointer(),
			Path:         w.Path.ValueString(),
			Ref:          w.Ref.ValueStringPointer(),
		})
	}
	return GitHubActionsConditions{
		Events:       events,
		Workflows:    workflows,
		Environments: setToStrings(ctx, lines.Environments, diags),
	}
}

func (m oidcTrustPolicyModel) permissions(ctx context.Context, diags *diag.Diagnostics) map[string]string {
	permissions := map[string]string{}
	diags.Append(m.Permissions.ElementsAs(ctx, &permissions, false)...)
	return permissions
}

// policy reads the policy the plan describes.
func (m oidcTrustPolicyModel) policy(ctx context.Context, diags *diag.Diagnostics) OIDCPolicy {
	var target oidcTargetModel
	diags.Append(m.Target.As(ctx, &target, basetypes.ObjectAsOptions{})...)
	var repositories oidcRepositoriesModel
	diags.Append(target.Repositories.As(ctx, &repositories, basetypes.ObjectAsOptions{})...)
	var branches policySelectionModel
	diags.Append(target.Branches.As(ctx, &branches, basetypes.ObjectAsOptions{})...)
	return OIDCPolicy{
		Name:        m.Name.ValueString(),
		Enforcement: m.Enforcement.ValueString(),
		Target: OIDCPolicyTarget{
			Repositories: OIDCPolicyRepositories{
				PolicySelection: repositories.selection(ctx, diags),
				Visibilities:    setToStrings(ctx, repositories.Visibilities, diags),
			},
			Branches: branches.selection(ctx, diags),
		},
		Settings: OIDCPolicySettings{
			Provider:    githubActionsProvider,
			Conditions:  m.conditions(ctx, diags),
			Permissions: m.permissions(ctx, diags),
		},
	}
}

// trustPolicy reads the policy the plan describes with the deprecated
// `repositories`, as its routes take it.
func (m oidcTrustPolicyModel) trustPolicy(ctx context.Context, diags *diag.Diagnostics) TrustPolicy {
	var repositories trustPolicyRepositoriesModel
	diags.Append(m.Repositories.As(ctx, &repositories, basetypes.ObjectAsOptions{})...)
	return TrustPolicy{
		Name:     m.Name.ValueString(),
		Provider: githubActionsProvider,
		Repositories: TrustPolicyRepositories{
			Mode:         repositories.Mode.ValueString(),
			IDs:          setElements[int64](ctx, repositories.IDs, diags),
			Visibilities: setToStrings(ctx, repositories.Visibilities, diags),
		},
		Conditions:  m.conditions(ctx, diags),
		Permissions: m.permissions(ctx, diags),
	}
}

// oidcTargetValue is the target the API answered, each repository spelled as
// known, the target of the plan or of the state, spells it.
func oidcTargetValue(ctx context.Context, target OIDCPolicyTarget, known types.Object, diags *diag.Diagnostics) types.Object {
	var names []string
	if !known.IsNull() && !known.IsUnknown() {
		repositories, _ := known.Attributes()["repositories"].(types.Object)
		names = selectedNames(ctx, repositories, diags, "include", "exclude")
	}
	repositories, d := types.ObjectValueFrom(ctx, oidcRepositoriesType.AttrTypes, oidcRepositoriesModel{
		policySelectionModel: selectionModel(ctx, target.Repositories.PolicySelection, names, diags),
		Visibilities:         setFrom(ctx, types.StringType, target.Repositories.Visibilities, diags),
	})
	diags.Append(d...)
	value, d := types.ObjectValue(oidcTargetType.AttrTypes, map[string]attr.Value{
		"repositories": repositories,
		"branches":     selectionValue(ctx, target.Branches, diags),
	})
	diags.Append(d...)
	return value
}

func trustPolicyRepositoriesValue(ctx context.Context, repositories TrustPolicyRepositories, diags *diag.Diagnostics) types.Object {
	value, d := types.ObjectValueFrom(ctx, trustPolicyRepositoriesType.AttrTypes, trustPolicyRepositoriesModel{
		Mode:         types.StringValue(repositories.Mode),
		IDs:          setFrom(ctx, types.Int64Type, repositories.IDs, diags),
		Visibilities: setFrom(ctx, types.StringType, repositories.Visibilities, diags),
	})
	diags.Append(d...)
	return value
}

// withSettings is m with the settings of a policy the API answered.
func (m oidcTrustPolicyModel) withSettings(ctx context.Context, provider string, conditions GitHubActionsConditions, permissions map[string]string, diags *diag.Diagnostics) oidcTrustPolicyModel {
	if provider != githubActionsProvider {
		diags.AddError("Trust policy of another provider",
			"The policy trusts the jobs of `"+provider+"`, which this release of terraform-provider-mergify does not know: "+howToUpgrade)
	}
	events := []string(conditions.Events)
	if events == nil {
		events = []string{anyEvent}
	}
	var workflows []trustPolicyWorkflowModel
	for _, w := range conditions.Workflows {
		workflows = append(workflows, trustPolicyWorkflowModel{
			Path:         types.StringValue(w.Path),
			RepositoryID: types.Int64PointerValue(w.RepositoryID),
			Ref:          types.StringPointerValue(w.Ref),
		})
	}
	githubActions, d := types.ObjectValueFrom(ctx, githubActionsType.AttrTypes, githubActionsModel{
		Events:       setFrom(ctx, types.StringType, events, diags),
		Workflows:    setFrom(ctx, trustPolicyWorkflowType, workflows, diags),
		Environments: setFrom(ctx, types.StringType, conditions.Environments, diags),
	})
	diags.Append(d...)
	if permissions == nil {
		// The answer of the deprecated routes may leave permissions out:
		// CI reporting alone.
		permissions = ciOnlyPermissions
	}
	m.GitHubActions = githubActions
	m.Permissions = stringMap(permissions)
	return m
}

// oidcPolicyState is the state of the policy the API answered: its
// repositories spelled as known spells them, and repositories as the
// deprecated attribute.
func oidcPolicyState(ctx context.Context, owner string, policy *OIDCPolicy, known, repositories types.Object, diags *diag.Diagnostics) oidcTrustPolicyModel {
	state := oidcTrustPolicyModel{
		ID:           types.StringValue(strings.ToLower(policy.ID)),
		Owner:        types.StringValue(owner),
		Name:         types.StringValue(policy.Name),
		Enforcement:  types.StringValue(policy.Enforcement),
		Target:       oidcTargetValue(ctx, policy.Target, known, diags),
		Repositories: repositories,
	}
	return state.withSettings(ctx, policy.Settings.Provider, policy.Settings.Conditions, policy.Settings.Permissions, diags)
}

// trustPolicyState is the state of the policy the deprecated routes
// answered to a write of plan: its target is the planned one, null when that
// is unknown, which the next read sets.
func trustPolicyState(ctx context.Context, plan oidcTrustPolicyModel, policy *TrustPolicy, diags *diag.Diagnostics) oidcTrustPolicyModel {
	target := plan.Target
	if target.IsUnknown() {
		target = types.ObjectNull(oidcTargetType.AttrTypes)
	}
	state := oidcTrustPolicyModel{
		ID:           types.StringValue(strings.ToLower(policy.ID)),
		Owner:        plan.Owner,
		Name:         types.StringValue(policy.Name),
		Enforcement:  plan.Enforcement,
		Target:       target,
		Repositories: trustPolicyRepositoriesValue(ctx, policy.Repositories, diags),
	}
	return state.withSettings(ctx, policy.Provider, policy.Conditions, policy.Permissions, diags)
}

func addTrustPolicyError(diags *diag.Diagnostics, action string, err error) {
	code, detail := APIErrorCode(err)
	switch code {
	case "CI_TRUST_POLICY_NAME_TAKEN":
		diags.AddAttributeError(path.Root("name"), "Trust policy name already taken", detail)
	case "CI_TRUST_POLICY_LIMIT_REACHED":
		diags.AddError("Too many trust policies", detail)
	case "CI_TRUST_POLICY_REPOSITORY_UNKNOWN":
		diags.AddError("Unknown repository in trust policy", detail)
	case "CI_TRUST_POLICY_GRANT_REFUSED":
		// What the policy grants already refuses a key any change, a
		// deletion too.
		diags.AddError("Trust policy permissions refused", detail)
	case "CI_TRUST_POLICY_SHAPE_UNSUPPORTED":
		diags.AddAttributeError(path.Root("repositories"), "Trust policy beyond the deprecated repositories",
			detail+" Replace the deprecated `repositories` with `target`, which writes every policy.")
	default:
		diags.AddError("Mergify API error "+action+" trust policy", err.Error())
	}
}

// write creates the policy the plan describes, or updates the one of id,
// through the routes its configuration takes, and returns its state.
func (r *OIDCTrustPolicyResource) write(ctx context.Context, plan oidcTrustPolicyModel, id string, diags *diag.Diagnostics) (oidcTrustPolicyModel, bool) {
	owner, action := plan.Owner.ValueString(), "creating"
	if id != "" {
		action = "updating"
	}
	if !plan.Repositories.IsNull() {
		policy := plan.trustPolicy(ctx, diags)
		if diags.HasError() {
			return plan, false
		}
		var written *TrustPolicy
		var err error
		if id == "" {
			written, err = r.client.CreateTrustPolicy(ctx, owner, policy)
		} else {
			written, err = r.client.UpdateTrustPolicy(ctx, owner, id, policy)
		}
		if err != nil {
			addTrustPolicyError(diags, action, err)
			return plan, false
		}
		return trustPolicyState(ctx, plan, written, diags), hasID(written.ID, diags)
	}
	policy := plan.policy(ctx, diags)
	if diags.HasError() {
		return plan, false
	}
	var written *OIDCPolicy
	var err error
	if id == "" {
		written, err = r.client.CreateOIDCPolicy(ctx, owner, policy)
	} else {
		written, err = r.client.UpdateOIDCPolicy(ctx, owner, id, policy)
	}
	if err != nil {
		addTrustPolicyError(diags, action, err)
		return plan, false
	}
	return oidcPolicyState(ctx, owner, written, plan.Target, plan.Repositories, diags), hasID(written.ID, diags)
}

func hasID(id string, diags *diag.Diagnostics) bool {
	if id == "" {
		diags.AddError("Mergify API error writing trust policy", "The API did not return the id of the policy.")
	}
	return id != ""
}

func (r *OIDCTrustPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	var plan oidcTrustPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state, ok := r.write(ctx, plan, "", &resp.Diagnostics); ok {
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
	}
}

// shownWithoutIDs is the deprecated `repositories` of a policy its routes
// show without naming a repository, false for another.
func shownWithoutIDs(policy *OIDCPolicy) (TrustPolicyRepositories, bool) {
	repositories := policy.Target.Repositories
	if policy.Enforcement != "active" || policy.Target.Branches.Mode != "all" || len(policy.Target.Branches.Exclude) > 0 ||
		repositories.Mode != "all" || len(repositories.Exclude) > 0 {
		return TrustPolicyRepositories{}, false
	}
	if repositories.Visibilities != nil {
		return TrustPolicyRepositories{Mode: "visibility", Visibilities: repositories.Visibilities}, true
	}
	return TrustPolicyRepositories{Mode: "all"}, true
}

func (r *OIDCTrustPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	var state oidcTrustPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	owner, id := state.Owner.ValueString(), state.ID.ValueString()

	policy, err := r.client.GetOIDCPolicy(ctx, owner, id)
	if err != nil {
		if IsNotFound(err) {
			// The policy or its organization is gone.
			resp.State.RemoveResource(ctx)
			return
		}
		addTrustPolicyError(&resp.Diagnostics, "reading", err)
		return
	}

	// The deprecated attribute is read only for a state holding it, through
	// its routes only for the repositories they name by id.
	repositories := types.ObjectNull(trustPolicyRepositoriesType.AttrTypes)
	if !state.Repositories.IsNull() {
		shown, ok := shownWithoutIDs(policy)
		if !ok {
			legacy, err := r.client.GetTrustPolicy(ctx, owner, id)
			switch code, _ := APIErrorCode(err); {
			case err == nil:
				shown, ok = legacy.Repositories, true
			case code == "CI_TRUST_POLICY_SHAPE_UNSUPPORTED" || IsNotFound(err):
				// Changed outside Terraform past what the attribute holds,
				// or its routes are gone: the plan shows it gone.
			default:
				// The policy is read: a configuration that left the
				// attribute must not fail on its routes.
				repositories = state.Repositories
				resp.Diagnostics.AddWarning("Deprecated repositories not refreshed", err.Error())
			}
		}
		if ok {
			repositories = trustPolicyRepositoriesValue(ctx, shown, &resp.Diagnostics)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, oidcPolicyState(ctx, owner, policy, state.Target, repositories, &resp.Diagnostics))...)
}

func (r *OIDCTrustPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	var plan oidcTrustPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	id := getString(ctx, req.State, "id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if state, ok := r.write(ctx, plan, id, &resp.Diagnostics); ok {
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
	}
}

func (r *OIDCTrustPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer r.client.warnOfSunset(&resp.Diagnostics)
	owner := getString(ctx, req.State, "owner", &resp.Diagnostics)
	id := getString(ctx, req.State, "id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.DeleteOIDCPolicy(ctx, owner, id); err != nil && !IsNotFound(err) {
		addTrustPolicyError(&resp.Diagnostics, "deleting", err)
	}
}

func (r *OIDCTrustPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// The import ID of an organization's merge queue policy has the same
	// form.
	scope, policyID, ok := organizationHolder.parseImportID(req.ID)
	if !ok {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			"Expected import ID in the form `<owner>:<trust_policy_id>`, got: "+req.ID,
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("owner"), scope.Owner)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), policyID)...)
}

// repositoriesForMode refuses `ids` or `visibilities` where the mode takes
// none, and their absence where it takes them.
type repositoriesForMode struct{}

func (repositoriesForMode) Description(context.Context) string {
	return "`ids` for the `only` and `all_except` modes, `visibilities` for the `visibility` mode, and nothing else"
}

func (v repositoriesForMode) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (repositoriesForMode) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	attributes := req.ConfigValue.Attributes()
	mode, ok := attributes["mode"].(types.String)
	if !ok || mode.IsUnknown() || !slices.Contains(repositoriesModes, mode.ValueString()) {
		return
	}
	takes := map[string]string{"all_except": "ids", "only": "ids", "visibility": "visibilities"}[mode.ValueString()]
	for _, name := range []string{"ids", "visibilities"} {
		value := attributes[name]
		switch {
		case value.IsUnknown():
		case name == takes && value.IsNull():
			resp.Diagnostics.AddAttributeError(req.Path.AtName(name), "Missing "+name,
				fmt.Sprintf("The `%s` mode lists its repositories in `%s`.", mode.ValueString(), name))
		case name != takes && !value.IsNull():
			resp.Diagnostics.AddAttributeError(req.Path.AtName(name), "Unexpected "+name,
				fmt.Sprintf("The `%s` mode takes no `%s`.", mode.ValueString(), name))
		}
	}
}

// setOfOneOf refuses a set holding a string that is not one of values.
type setOfOneOf []string

func (v setOfOneOf) Description(ctx context.Context) string {
	return "each element " + stringOneOf(v).Description(ctx)
}

func (v setOfOneOf) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v setOfOneOf) ValidateSet(ctx context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, element := range req.ConfigValue.Elements() {
		if value, ok := element.(types.String); ok {
			stringOneOf(v).check(ctx, req.Path.AtSetValue(element), value, &resp.Diagnostics)
		}
	}
}

// check validates value as an attribute at p would be.
func (v stringOneOf) check(ctx context.Context, p path.Path, value types.String, diags *diag.Diagnostics) {
	var resp validator.StringResponse
	v.ValidateString(ctx, validator.StringRequest{Path: p, ConfigValue: value}, &resp)
	diags.Append(resp.Diagnostics...)
}

// anyEventAlone refuses `any` listed with other events, which it matches
// already.
type anyEventAlone struct{}

func (anyEventAlone) Description(context.Context) string {
	return "`any` is listed alone"
}

func (v anyEventAlone) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (anyEventAlone) ValidateSet(_ context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	elements := req.ConfigValue.Elements()
	if len(elements) > 1 && slices.ContainsFunc(elements, types.StringValue(anyEvent).Equal) {
		resp.Diagnostics.AddAttributeError(req.Path, "Events listed with any",
			"`any` matches every event: list it alone.")
	}
}

// refPinsReusableWorkflow refuses a `ref` on a workflow of the job's own
// repository.
type refPinsReusableWorkflow struct{}

func (refPinsReusableWorkflow) Description(context.Context) string {
	return "`ref` is set only with `repository_id`"
}

func (v refPinsReusableWorkflow) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (refPinsReusableWorkflow) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	attributes := req.ConfigValue.Attributes()
	ref, repositoryID := attributes["ref"], attributes["repository_id"]
	if !ref.IsNull() && !ref.IsUnknown() && repositoryID.IsNull() {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("ref"), "Ref without repository_id",
			"`ref` pins a reusable workflow: set its `repository_id` too. A workflow of the job's own repository matches whatever its ref.")
	}
}

// permissionsValidator refuses a level that is not one, no permission at
// all, and a permission that `*` grants already, which the API would leave
// out of the policy. It warns that `*` is deprecated.
type permissionsValidator struct{}

func (permissionsValidator) Description(context.Context) string {
	return "at least one permission, each `read` or `write`, none that `*` grants already"
}

func (v permissionsValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (permissionsValidator) ValidateMap(ctx context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	elements := req.ConfigValue.Elements()
	if len(elements) == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "No permission",
			"Grant at least one permission, or leave `permissions` out for CI Reporting alone.")
		return
	}
	// The level of a grantee, when it is known and one.
	level := func(grantee string) (string, bool) {
		value, ok := elements[grantee].(types.String)
		if !ok || value.IsUnknown() || !slices.Contains(permissionLevels, value.ValueString()) {
			return "", false
		}
		return value.ValueString(), true
	}
	if _, ok := elements[everyResource]; ok {
		resp.Diagnostics.AddAttributeWarning(req.Path.AtMapKey(everyResource), "Every resource is deprecated",
			everyResourceDeprecation+" Name each resource the jobs use instead: an organization admin replaces `*` "+
				"in the Mergify dashboard or with the `mergify` CLI, then `permissions` names what the policy grants.")
	}
	every, everyKnown := level(everyResource)
	for _, grantee := range slices.Sorted(maps.Keys(elements)) {
		if value, ok := elements[grantee].(types.String); ok {
			stringOneOf(permissionLevels).check(ctx, req.Path.AtMapKey(grantee), value, &resp.Diagnostics)
		}
		access, known := level(grantee)
		if known && everyKnown && slices.Contains(reachedByEveryResource, grantee) && (every == "write" || access == "read") {
			resp.Diagnostics.AddAttributeError(req.Path.AtMapKey(grantee), "Permission granted twice",
				fmt.Sprintf("`*` grants `%s` at `%s` already: leave it out.", grantee, access))
		}
	}
}
