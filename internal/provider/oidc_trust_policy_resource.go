package provider

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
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

const repositoriesDeprecation = "Use `target`, which names the repositories, archived ones included, and holds base " +
	"branches, glob patterns and a disabled `enforcement`."

const repositoriesListNeed = "The deprecated `repositories` reads the repositories of its ids from the organization's " +
	"list of repositories, which takes Repositories at Read on the application key."

// maxSelectedRepositories is the most repositories a target includes, or
// excludes.
const maxSelectedRepositories = 100

// gitHubRepositoryName is what a GitHub repository name is made of: a name
// of a target holding anything else is a glob pattern.
var gitHubRepositoryName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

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
// with a disabled policy, which it never held.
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

// target reads the target the plan describes.
func (m oidcTrustPolicyModel) target(ctx context.Context, diags *diag.Diagnostics) OIDCPolicyTarget {
	var target oidcTargetModel
	diags.Append(m.Target.As(ctx, &target, basetypes.ObjectAsOptions{})...)
	var repositories oidcRepositoriesModel
	diags.Append(target.Repositories.As(ctx, &repositories, basetypes.ObjectAsOptions{})...)
	var branches policySelectionModel
	diags.Append(target.Branches.As(ctx, &branches, basetypes.ObjectAsOptions{})...)
	return OIDCPolicyTarget{
		Repositories: OIDCPolicyRepositories{
			PolicySelection: repositories.selection(ctx, diags),
			Visibilities:    setToStrings(ctx, repositories.Visibilities, diags),
		},
		Branches: branches.selection(ctx, diags),
	}
}

// policy reads the policy the plan describes, of target.
func (m oidcTrustPolicyModel) policy(ctx context.Context, target OIDCPolicyTarget, diags *diag.Diagnostics) OIDCPolicy {
	return OIDCPolicy{
		Name:        m.Name.ValueString(),
		Enforcement: m.Enforcement.ValueString(),
		Target:      target,
		Settings: OIDCPolicySettings{
			Provider:    githubActionsProvider,
			Conditions:  m.conditions(ctx, diags),
			Permissions: m.permissions(ctx, diags),
		},
	}
}

// deprecatedRepositories is the deprecated `repositories`: IDs for the `only`
// and `all_except` modes, Visibilities for the `visibility` mode.
type deprecatedRepositories struct {
	Mode         string
	IDs          []int64
	Visibilities []string
}

func (m trustPolicyRepositoriesModel) repositories(ctx context.Context, diags *diag.Diagnostics) deprecatedRepositories {
	ids := setElements[int64](ctx, m.IDs, diags)
	slices.Sort(ids)
	return deprecatedRepositories{
		Mode:         m.Mode.ValueString(),
		IDs:          ids,
		Visibilities: setToStrings(ctx, m.Visibilities, diags),
	}
}

// goneRepository is how a target shows the repository of id once Mergify's
// GitHub App no longer reaches it, which only the policy holding it accepts
// back.
func goneRepository(id int64) string {
	return "#" + strconv.FormatInt(id, 10)
}

// targetOfRepositories is the target the deprecated `repositories` says:
// every base branch, and each repository of an id by its name in the
// organization's list of repositories, which the policy keeps through a
// rename. A repository the list leaves out, an archived one among them, is
// sent as gone (goneRepository).
func (r *OIDCTrustPolicyResource) targetOfRepositories(ctx context.Context, owner string, repositories deprecatedRepositories, diags *diag.Diagnostics) OIDCPolicyTarget {
	target := OIDCPolicyTarget{
		Repositories: OIDCPolicyRepositories{PolicySelection: PolicySelection{Mode: "all", Include: []string{}, Exclude: []string{}}},
		Branches:     PolicySelection{Mode: "all", Include: []string{}, Exclude: []string{}},
	}
	switch repositories.Mode {
	case "visibility":
		target.Repositories.Visibilities = repositories.Visibilities
		return target
	case "only", "all_except":
	default:
		return target
	}
	if len(repositories.IDs) > maxSelectedRepositories {
		diags.AddAttributeError(path.Root("repositories").AtName("ids"), "Too many repository ids",
			fmt.Sprintf("A policy names at most %d repositories: move to `target`, whose glob patterns match "+
				"several repositories each.", maxSelectedRepositories))
		return target
	}
	names := make(map[int64]string, len(repositories.IDs))
	err := r.client.walkRepositories(ctx, owner, func(listed listedRepository) bool {
		if slices.Contains(repositories.IDs, listed.ID) {
			names[listed.ID] = listed.Name
		}
		return len(names) == len(repositories.IDs)
	})
	if err != nil {
		diags.AddError("Mergify API error reading the repositories of "+owner, err.Error()+"\n\n"+repositoriesListNeed)
		return target
	}
	selected := make([]string, 0, len(repositories.IDs))
	for _, id := range repositories.IDs {
		name, ok := names[id]
		if !ok {
			name = goneRepository(id)
		}
		selected = append(selected, name)
	}
	if repositories.Mode == "only" {
		target.Repositories.Mode, target.Repositories.Include = "only", selected
	} else {
		target.Repositories.Exclude = selected
	}
	return target
}

// repositoriesShape is the mode of the deprecated `repositories` holding
// policy, and the repositories that mode lists, as the target names them;
// false when it cannot hold the policy: a disabled one, one of some base
// branches, or one whose repositories no mode of it says.
func repositoriesShape(policy *OIDCPolicy) (string, []string, bool) {
	repositories, branches := policy.Target.Repositories, policy.Target.Branches
	if policy.Enforcement != "active" || branches.Mode != "all" || len(branches.Exclude) > 0 ||
		(repositories.Mode == "all" && len(repositories.Include) > 0) {
		return "", nil, false
	}
	var mode string
	var names []string
	switch {
	case repositories.Visibilities != nil:
		if repositories.Mode != "all" || len(repositories.Exclude) > 0 {
			return "", nil, false
		}
		mode = "visibility"
	case repositories.Mode == "all" && len(repositories.Exclude) == 0:
		mode = "all"
	case repositories.Mode == "all":
		mode, names = "all_except", repositories.Exclude
	case repositories.Mode == "only" && len(repositories.Include) > 0 && len(repositories.Exclude) == 0:
		mode, names = "only", repositories.Include
	default:
		return "", nil, false
	}
	for _, name := range names {
		if _, ok := goneID(name); !ok && !gitHubRepositoryName.MatchString(name) {
			// A glob pattern.
			return "", nil, false
		}
	}
	return mode, names, true
}

// goneID is the id of a repository a target shows as gone.
func goneID(name string) (int64, bool) {
	digits, ok := strings.CutPrefix(name, "#")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	return id, err == nil
}

// readRepositories is the deprecated `repositories` of policy, for a state
// holding held: each repository of the target by its id, read from the
// organization's list of repositories. Null when no mode of it holds the
// policy, which then plans to write it.
//
// The list leaves out the archived repositories: one the target names keeps
// held, with a warning, while the rest of the target matches held and held
// names as many ids the list leaves out. The repository of each of those
// cannot be told, but none of them runs a job while archived.
func (r *OIDCTrustPolicyResource) readRepositories(ctx context.Context, owner string, policy *OIDCPolicy, held types.Object, diags *diag.Diagnostics) types.Object {
	gone := types.ObjectNull(trustPolicyRepositoriesType.AttrTypes)
	mode, names, ok := repositoriesShape(policy)
	if !ok {
		return gone
	}
	shown := deprecatedRepositories{Mode: mode}
	if mode == "visibility" {
		shown.Visibilities = policy.Target.Repositories.Visibilities
	}
	// The names to read the id of, lowercased as GitHub matches them.
	wanted := map[string]string{}
	for _, name := range names {
		if id, ok := goneID(name); ok {
			shown.IDs = append(shown.IDs, id)
		} else {
			wanted[strings.ToLower(name)] = name
		}
	}
	listed := map[int64]bool{}
	if len(wanted) > 0 {
		err := r.client.walkRepositories(ctx, owner, func(repository listedRepository) bool {
			listed[repository.ID] = true
			if _, ok := wanted[strings.ToLower(repository.Name)]; ok {
				delete(wanted, strings.ToLower(repository.Name))
				shown.IDs = append(shown.IDs, repository.ID)
			}
			return len(wanted) == 0
		})
		if err != nil {
			// The policy is read: a configuration that left the attribute
			// must not fail on the list.
			diags.AddWarning("Deprecated repositories not refreshed", err.Error()+"\n\n"+repositoriesListNeed)
			return held
		}
	}
	if len(wanted) == 0 {
		return repositoriesValue(ctx, shown, diags)
	}
	// The whole list was read: listed holds each repository of it.
	var heldModel trustPolicyRepositoriesModel
	diags.Append(held.As(ctx, &heldModel, basetypes.ObjectAsOptions{})...)
	heldRepositories := heldModel.repositories(ctx, diags)
	unlisted := slices.DeleteFunc(slices.Clone(heldRepositories.IDs), func(id int64) bool { return slices.Contains(shown.IDs, id) })
	if heldRepositories.Mode != mode || len(unlisted) != len(wanted) ||
		slices.ContainsFunc(shown.IDs, func(id int64) bool { return !slices.Contains(heldRepositories.IDs, id) }) ||
		slices.ContainsFunc(unlisted, func(id int64) bool { return listed[id] }) {
		return gone
	}
	diags.AddWarning("Deprecated repositories not refreshed",
		fmt.Sprintf("The policy names %s, which Mergify's list of the repositories of %s leaves out, as it does an archived "+
			"repository: the provider cannot read its id, and keeps `repositories` as it was. Move to `target`, which names "+
			"repositories, archived ones included.", strings.Join(slices.Sorted(maps.Values(wanted)), ", "), owner))
	return held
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

func repositoriesValue(ctx context.Context, repositories deprecatedRepositories, diags *diag.Diagnostics) types.Object {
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

// addTrustPolicyError reports err, the answer to a write of a policy whose
// configuration sets the deprecated `repositories` when byID.
func addTrustPolicyError(diags *diag.Diagnostics, action string, err error, byID bool) {
	code, detail := APIErrorCode(err)
	switch code {
	case "CI_TRUST_POLICY_NAME_TAKEN":
		diags.AddAttributeError(path.Root("name"), "Trust policy name already taken", detail)
	case "CI_TRUST_POLICY_LIMIT_REACHED":
		diags.AddError("Too many trust policies", detail)
	case "CI_TRUST_POLICY_REPOSITORY_UNKNOWN":
		if byID {
			detail += " The deprecated `repositories` names a repository Mergify's list of repositories leaves out, " +
				"an archived one among them, as `#` followed by its id, which only a policy holding it already takes: " +
				"remove that id, or move to `target`, which names repositories, archived ones included."
		}
		diags.AddError("Unknown repository in trust policy", detail)
	case "CI_TRUST_POLICY_GRANT_REFUSED":
		// What the policy grants already refuses a key any change, a
		// deletion too.
		diags.AddError("Trust policy permissions refused", detail)
	default:
		diags.AddError("Mergify API error "+action+" trust policy", err.Error())
	}
}

// write creates the policy the plan describes, or updates the one of id,
// and returns its state.
func (r *OIDCTrustPolicyResource) write(ctx context.Context, plan oidcTrustPolicyModel, id string, diags *diag.Diagnostics) (oidcTrustPolicyModel, bool) {
	owner, action := plan.Owner.ValueString(), "creating"
	if id != "" {
		action = "updating"
	}
	byID := !plan.Repositories.IsNull()
	var target OIDCPolicyTarget
	if byID {
		var repositories trustPolicyRepositoriesModel
		diags.Append(plan.Repositories.As(ctx, &repositories, basetypes.ObjectAsOptions{})...)
		target = r.targetOfRepositories(ctx, owner, repositories.repositories(ctx, diags), diags)
	} else {
		target = plan.target(ctx, diags)
	}
	policy := plan.policy(ctx, target, diags)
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
		addTrustPolicyError(diags, action, err, byID)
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
		addTrustPolicyError(&resp.Diagnostics, "reading", err, false)
		return
	}

	// The deprecated attribute is read only for a state holding it.
	repositories := types.ObjectNull(trustPolicyRepositoriesType.AttrTypes)
	if !state.Repositories.IsNull() {
		repositories = r.readRepositories(ctx, owner, policy, state.Repositories, &resp.Diagnostics)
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
		addTrustPolicyError(&resp.Diagnostics, "deleting", err, false)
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
