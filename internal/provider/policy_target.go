package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The target every kind of Mergify policy shares: which repositories, and
// which of their base branches, it applies to.

var selectionModes = []string{"all", "only"}

const selectionModeDescription = "`all`: every one, those to come included; `only`: those `include` matches."

const globDescription = "names or glob patterns as the `*=` condition operator reads them (`release/*`, `stable/**`), " +
	"a literal `{`, `}` or `,` escaped with `\\`"

const repositoryNamesDescription = "A name is a repository Mergify's GitHub App is installed on, which the policy keeps " +
	"through a rename. Once the repository is deleted, transferred, or the app is no longer installed on it, Mergify " +
	"shows it as `#` followed by its id, which only that policy accepts back."

// PolicySelection is what a policy's target selects of the repositories or
// of the base branches: `all` of them, or `only` those Include matches, but
// those Exclude matches.
type PolicySelection struct {
	Mode    string   `json:"mode"`
	Include []string `json:"include"`
	Exclude []string `json:"exclude"`
}

var policySelectionType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"mode":    types.StringType,
	"include": types.SetType{ElemType: types.StringType},
	"exclude": types.SetType{ElemType: types.StringType},
}}

type policySelectionModel struct {
	Mode    types.String `tfsdk:"mode"`
	Include types.Set    `tfsdk:"include"`
	Exclude types.Set    `tfsdk:"exclude"`
}

var emptyStringSet = types.SetValueMust(types.StringType, []attr.Value{})

func includeDescription(entries string) string {
	return "With `only`, those selected, at least one: " + entries + ". None with `all`."
}

func excludeDescription(entries string) string {
	return "Never selected, even when included: " + entries + ". Defaults to none."
}

// selectionAttributes are the attributes of a selection, its entries
// described by entries and checked by validators.
func selectionAttributes(entries string, validators ...validator.Set) map[string]schema.Attribute {
	include := emptyStringSetAttribute(includeDescription(entries))
	exclude := emptyStringSetAttribute(excludeDescription(entries))
	include.Validators, exclude.Validators = validators, validators
	return map[string]schema.Attribute{
		"mode": schema.StringAttribute{
			Required:    true,
			Description: selectionModeDescription,
			Validators:  []validator.String{stringOneOf(selectionModes)},
		},
		"include": include,
		"exclude": exclude,
	}
}

func (m policySelectionModel) selection(ctx context.Context, diags *diag.Diagnostics) PolicySelection {
	return PolicySelection{
		Mode:    m.Mode.ValueString(),
		Include: orEmpty(setToStrings(ctx, m.Include, diags)),
		Exclude: orEmpty(setToStrings(ctx, m.Exclude, diags)),
	}
}

// selectionModel is the selection Mergify answered, each name spelled as
// the one of known equal to it but for case: GitHub repository names ignore
// case, and Mergify answers a repository by the name GitHub gives it, which
// may not be the one the configuration spells.
func selectionModel(ctx context.Context, selection PolicySelection, known []string, diags *diag.Diagnostics) policySelectionModel {
	return policySelectionModel{
		Mode:    types.StringValue(selection.Mode),
		Include: setFrom(ctx, types.StringType, keepCasing(known, selection.Include), diags),
		Exclude: setFrom(ctx, types.StringType, keepCasing(known, selection.Exclude), diags),
	}
}

func selectionValue(ctx context.Context, selection PolicySelection, diags *diag.Diagnostics) types.Object {
	value, d := types.ObjectValueFrom(ctx, policySelectionType.AttrTypes, selectionModel(ctx, selection, nil, diags))
	diags.Append(d...)
	return value
}

// selectedNames is every name or pattern the attributes of selection hold,
// none when it is unknown.
func selectedNames(ctx context.Context, selection types.Object, diags *diag.Diagnostics, attributes ...string) []string {
	if selection.IsNull() || selection.IsUnknown() {
		return nil
	}
	var names []string
	for _, name := range attributes {
		if set, ok := selection.Attributes()[name].(types.Set); ok && !set.IsUnknown() {
			names = append(names, setToStrings(ctx, set, diags)...)
		}
	}
	return names
}

// selectionForMode refuses an `only` selection including nothing, and an
// `all` one including something.
type selectionForMode struct{}

func (selectionForMode) Description(context.Context) string {
	return "`include` lists at least one entry with `only`, and none with `all`"
}

func (v selectionForMode) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (selectionForMode) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	attributes := req.ConfigValue.Attributes()
	mode, ok := attributes["mode"].(types.String)
	include, isSet := attributes["include"].(types.Set)
	if !ok || !isSet || mode.IsNull() || mode.IsUnknown() || include.IsUnknown() {
		return
	}
	switch {
	case mode.ValueString() == "only" && len(include.Elements()) == 0:
		resp.Diagnostics.AddAttributeError(req.Path.AtName("include"), "Nothing included",
			"The `only` mode selects those `include` matches: list at least one.")
	case mode.ValueString() == "all" && len(include.Elements()) > 0:
		resp.Diagnostics.AddAttributeError(req.Path.AtName("include"), "Included with all",
			"The `all` mode selects every one: leave `include` out, or set `mode` to `only`.")
	}
}

// repositoriesOnce refuses a set naming one repository twice, in two cases:
// Mergify saves it once, which the state could not match.
type repositoriesOnce struct{}

func (repositoriesOnce) Description(context.Context) string {
	return "names each repository once, whatever its case"
}

func (v repositoriesOnce) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (repositoriesOnce) ValidateSet(_ context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	seen := map[string]string{}
	for _, element := range req.ConfigValue.Elements() {
		name, ok := element.(types.String)
		if !ok || name.IsNull() || name.IsUnknown() {
			continue
		}
		folded := strings.ToLower(name.ValueString())
		if other, twice := seen[folded]; twice {
			resp.Diagnostics.AddAttributeError(req.Path, "Repository listed twice",
				"`"+other+"` and `"+name.ValueString()+"` name the same repository: list it once.")
			return
		}
		seen[folded] = name.ValueString()
	}
}
