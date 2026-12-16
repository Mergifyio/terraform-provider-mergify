package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// fakeTrustPoliciesAPI mimics the OIDC trust policy routes of the Mergify API
// for one organization: the policies API, the list of repositories, and the
// deprecated routes the releases up to 0.7.0 call, which show a policy only
// while their shape holds it.
type fakeTrustPoliciesAPI struct {
	mu    sync.Mutex
	owner string
	// The organization's repositories Mergify's GitHub App can access, by
	// id, and those of them archived, which the list leaves out.
	repositories map[int64]string
	archived     map[int64]bool
	// Whether the key lacks Repositories at Read, which the list takes.
	listRefused bool
	maxPolicies int
	// Whether the caller is an organization admin signed in as themselves,
	// rather than an application key.
	admin    bool
	policies map[string]*OIDCPolicy
	created  int
	// Every request, as `<method> <path>`, and every write the fake could
	// decode.
	requests []string
	writes   []fakeTrustPolicyWrite
}

type fakeTrustPolicyWrite struct {
	request string
	body    map[string]json.RawMessage
}

// legacyTrustPolicy is an OIDC trust policy as the deprecated
// `/ci/{owner}/oidc/trust-policies` routes shape it.
type legacyTrustPolicy struct {
	ID           string                  `json:"id,omitempty"`
	Name         string                  `json:"name"`
	Provider     string                  `json:"provider"`
	Repositories legacyRepositories      `json:"repositories"`
	Conditions   GitHubActionsConditions `json:"conditions"`
	Permissions  map[string]string       `json:"permissions"`
}

type legacyRepositories struct {
	Mode         string   `json:"mode"`
	IDs          []int64  `json:"ids,omitempty"`
	Visibilities []string `json:"visibilities,omitempty"`
}

// fakeRepositoriesPerPage is the size of a page of the fake's list of
// repositories, small for a list of several pages.
const fakeRepositoriesPerPage = 2

func newFakeTrustPoliciesAPI(t *testing.T) (*fakeTrustPoliciesAPI, *httptest.Server) {
	api := &fakeTrustPoliciesAPI{
		owner:        "acme",
		repositories: map[int64]string{1001: "engine", 1002: "docs", 1003: "workflows", 1004: "api", 1005: "web"},
		archived:     map[int64]bool{},
		maxPolicies:  100,
		policies:     map[string]*OIDCPolicy{},
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *fakeTrustPoliciesAPI) set(update func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	update()
}

// add stores a policy as if created outside Terraform, and returns its id.
func (a *fakeTrustPoliciesAPI) add(policy OIDCPolicy) string {
	a.created++
	policy.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", a.created)
	if policy.Enforcement == "" {
		policy.Enforcement = "active"
	}
	if policy.Settings.Permissions == nil {
		policy.Settings.Permissions = maps.Clone(ciOnlyPermissions)
	}
	a.policies[policy.ID] = &policy
	return policy.ID
}

// only returns the one policy the fake holds.
func (a *fakeTrustPoliciesAPI) only() (*OIDCPolicy, error) {
	if len(a.policies) != 1 {
		return nil, fmt.Errorf("%d policies, want 1", len(a.policies))
	}
	for _, p := range a.policies {
		return p, nil
	}
	return nil, nil
}

// repository returns the id and the name of the repository name names, as
// GitHub spells it.
func (a *fakeTrustPoliciesAPI) repository(name string) (int64, string, bool) {
	for id, known := range a.repositories {
		if strings.EqualFold(known, name) {
			return id, known, true
		}
	}
	return 0, "", false
}

// renameIn renames the repository from to as each policy names it: a policy
// keeps a repository through a rename.
func (a *fakeTrustPoliciesAPI) renameIn(from, to string) {
	for _, p := range a.policies {
		for _, names := range [][]string{p.Target.Repositories.Include, p.Target.Repositories.Exclude} {
			for i, name := range names {
				if strings.EqualFold(name, from) {
					names[i] = to
				}
			}
		}
	}
}

// rename renames the repository of id on GitHub.
func (a *fakeTrustPoliciesAPI) rename(id int64, name string) {
	a.renameIn(a.repositories[id], name)
	a.repositories[id] = name
}

// remove deletes the repository of id: a policy naming it shows it gone.
func (a *fakeTrustPoliciesAPI) remove(id int64) {
	a.renameIn(a.repositories[id], goneRepository(id))
	delete(a.repositories, id)
}

// listRepositories answers a page of the list of repositories, by name, the
// archived ones left out.
func (a *fakeTrustPoliciesAPI) listRepositories(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("per_page") != "100" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": "per_page: want the largest page, 100"})
		return
	}
	if a.listRefused {
		writeAPIError(w, http.StatusForbidden, "APPLICATION_KEY_REFUSED", "The application key lacks Repositories: Read.")
		return
	}
	var listed []listedRepository
	for id, name := range a.repositories {
		if !a.archived[id] {
			listed = append(listed, listedRepository{ID: id, Name: name, EnabledProducts: []string{}})
		}
	}
	slices.SortFunc(listed, func(x, y listedRepository) int { return strings.Compare(x.Name, y.Name) })
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	end := min(start+fakeRepositoriesPerPage, len(listed))
	if end < len(listed) {
		w.Header().Set("Link", fmt.Sprintf(`<https://elsewhere.example/v1/orgs/%s/repositories?cursor=%d&per_page=100>; rel="next"`, a.owner, end))
	}
	writeJSON(w, http.StatusOK, map[string]any{"repositories": listed[start:end]})
}

func isGlob(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[{")
}

// selectAll is the selection of every repository, or every base branch.
var selectAll = PolicySelection{Mode: "all", Include: []string{}, Exclude: []string{}}

// checkSelection checks a selection as the API does, and gives it empty
// lists for those left out.
func checkSelection(selection *PolicySelection) string {
	switch {
	case selection.Mode != "all" && selection.Mode != "only":
		return "mode: Field required"
	case selection.Mode == "only" && len(selection.Include) == 0:
		return "`only` includes at least one name or pattern"
	case selection.Mode == "all" && len(selection.Include) > 0:
		return "`all` includes nothing"
	}
	selection.Include, selection.Exclude = orEmpty(selection.Include), orEmpty(selection.Exclude)
	return ""
}

// spellAsGitHub spells each repository of names lookup knows as GitHub
// does, and returns the first one it does not know, glob patterns aside.
func spellAsGitHub(names []string, lookup func(string) (string, bool)) string {
	unknown := ""
	for i, name := range names {
		if isGlob(name) {
			continue
		}
		if spelling, ok := lookup(name); ok {
			names[i] = spelling
		} else if unknown == "" {
			unknown = name
		}
	}
	return unknown
}

func beyondCI(permissions map[string]string) bool {
	for grantee := range permissions {
		if grantee != "ci_reporting" {
			return true
		}
	}
	return false
}

func everyBranch(branches PolicySelection) bool {
	return branches.Mode == "all" && len(branches.Exclude) == 0
}

// legacy is the policy as the deprecated routes show it, false when their
// shape cannot hold it.
func (a *fakeTrustPoliciesAPI) legacy(policy *OIDCPolicy) (*legacyTrustPolicy, bool) {
	repositories := policy.Target.Repositories
	if policy.Enforcement != "active" || !everyBranch(policy.Target.Branches) {
		return nil, false
	}
	ids := func(names []string) ([]int64, bool) {
		var out []int64
		for _, name := range names {
			id, ok := goneID(name)
			if !ok {
				id, _, ok = a.repository(name)
			}
			if !ok {
				return nil, false
			}
			out = append(out, id)
		}
		return out, true
	}
	var shown legacyRepositories
	switch {
	case repositories.Visibilities != nil:
		if repositories.Mode != "all" || len(repositories.Exclude) > 0 {
			return nil, false
		}
		shown = legacyRepositories{Mode: "visibility", Visibilities: repositories.Visibilities}
	case repositories.Mode == "all" && len(repositories.Exclude) == 0:
		shown = legacyRepositories{Mode: "all"}
	case repositories.Mode == "all":
		excluded, ok := ids(repositories.Exclude)
		if !ok {
			return nil, false
		}
		shown = legacyRepositories{Mode: "all_except", IDs: excluded}
	default:
		included, ok := ids(repositories.Include)
		if !ok || len(repositories.Exclude) > 0 {
			return nil, false
		}
		shown = legacyRepositories{Mode: "only", IDs: included}
	}
	return &legacyTrustPolicy{
		ID:           policy.ID,
		Name:         policy.Name,
		Provider:     policy.Settings.Provider,
		Repositories: shown,
		Conditions:   policy.Settings.Conditions,
		Permissions:  policy.Settings.Permissions,
	}, true
}

// fromLegacy is the policy a write to the deprecated routes makes, or why
// they refuse it.
func (a *fakeTrustPoliciesAPI) fromLegacy(w http.ResponseWriter, policy legacyTrustPolicy) (*OIDCPolicy, bool) {
	repositories := policy.Repositories
	if !slices.Contains(repositoriesModes, repositories.Mode) ||
		(repositories.Mode == "only" || repositories.Mode == "all_except") != (len(repositories.IDs) > 0) ||
		(repositories.Mode == "visibility") != (len(repositories.Visibilities) > 0) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "repositories: does not match any of the allowed modes"})
		return nil, false
	}
	var names []string
	for _, id := range repositories.IDs {
		name, ok := a.repositories[id]
		if !ok {
			a.refuseRepository(w, fmt.Sprint(id))
			return nil, false
		}
		names = append(names, name)
	}
	target := OIDCPolicyTarget{
		Repositories: OIDCPolicyRepositories{PolicySelection: selectAll},
		Branches:     selectAll,
	}
	switch repositories.Mode {
	case "only":
		target.Repositories.Mode, target.Repositories.Include = "only", names
	case "all_except":
		target.Repositories.Exclude = names
	case "visibility":
		target.Repositories.Visibilities = repositories.Visibilities
	}
	return &OIDCPolicy{
		Name:        policy.Name,
		Enforcement: "active",
		Target:      target,
		Settings: OIDCPolicySettings{
			Provider:    policy.Provider,
			Conditions:  policy.Conditions,
			Permissions: policy.Permissions,
		},
	}, true
}

func (a *fakeTrustPoliciesAPI) refuseRepository(w http.ResponseWriter, named string) {
	writeAPIError(w, http.StatusUnprocessableEntity, "CI_TRUST_POLICY_REPOSITORY_UNKNOWN",
		fmt.Sprintf("%s has no repository Mergify's GitHub App can access named %s.", a.owner, named))
}

// validate checks a policy as the API does before writing it over stored,
// nil for a new one, spells its repositories as GitHub does, and answers the
// refusal when there is one.
func (a *fakeTrustPoliciesAPI) validate(w http.ResponseWriter, stored, policy *OIDCPolicy) bool {
	unprocessable := func(detail string) bool {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": detail})
		return false
	}
	target := &policy.Target
	conditions := policy.Settings.Conditions
	switch {
	case policy.Name == "" || policy.Settings.Provider != githubActionsProvider:
		return unprocessable("name and provider: Field required")
	case policy.Enforcement != "active" && policy.Enforcement != "disabled":
		return unprocessable("enforcement: invalid")
	case conditions.Events != nil && len(conditions.Events) == 0,
		conditions.Workflows != nil && len(conditions.Workflows) == 0,
		conditions.Environments != nil && len(conditions.Environments) == 0:
		return unprocessable("conditions: List should have at least 1 item")
	case target.Repositories.Visibilities != nil && len(target.Repositories.Visibilities) == 0:
		return unprocessable("visibilities: List should have at least 1 item")
	}
	for _, selection := range []*PolicySelection{&target.Repositories.PolicySelection, &target.Branches} {
		if problem := checkSelection(selection); problem != "" {
			return unprocessable(problem)
		}
	}
	// A repository shown gone is taken back by the policy holding it alone.
	held := map[string]bool{}
	if stored != nil {
		for _, name := range slices.Concat(stored.Target.Repositories.Include, stored.Target.Repositories.Exclude) {
			held[name] = true
		}
	}
	lookup := func(name string) (string, bool) {
		if _, gone := goneID(name); gone {
			return name, held[name]
		}
		_, spelling, ok := a.repository(name)
		return spelling, ok
	}
	for _, names := range [][]string{target.Repositories.Include, target.Repositories.Exclude} {
		if unknown := spellAsGitHub(names, lookup); unknown != "" {
			a.refuseRepository(w, unknown)
			return false
		}
	}
	for _, workflow := range conditions.Workflows {
		if workflow.RepositoryID == nil {
			if workflow.Ref != nil {
				return unprocessable("conditions.workflows: Extra inputs are not permitted: ref")
			}
			continue
		}
		if _, ok := a.repositories[*workflow.RepositoryID]; !ok {
			a.refuseRepository(w, fmt.Sprint(*workflow.RepositoryID))
			return false
		}
	}
	for otherID, other := range a.policies {
		if (stored == nil || otherID != stored.ID) && other.Name == policy.Name {
			writeAPIError(w, http.StatusConflict, "CI_TRUST_POLICY_NAME_TAKEN",
				fmt.Sprintf("Another trust policy is already named %q. Pick another name, or edit that policy instead.", policy.Name))
			return false
		}
	}
	if !a.admin && (beyondCI(policy.Settings.Permissions) || (stored != nil && beyondCI(stored.Settings.Permissions))) {
		a.refuseGrant(w)
		return false
	}
	return true
}

func (a *fakeTrustPoliciesAPI) refuseGrant(w http.ResponseWriter) {
	writeAPIError(w, http.StatusForbidden, "CI_TRUST_POLICY_GRANT_REFUSED",
		"An application key writes only the trust policies that grant CI Reporting alone. An organization admin can "+
			"write this one, signed in as themselves, in the Mergify dashboard or with the mergify CLI.")
}

// decode reads the body of a write into out, recording it, or answers why
// it cannot.
func (a *fakeTrustPoliciesAPI) decode(w http.ResponseWriter, r *http.Request, out any, fields ...string) bool {
	body, problem := decodeStrict(r, fields...)
	if problem == "" {
		a.writes = append(a.writes, fakeTrustPolicyWrite{r.Method + " " + r.URL.EscapedPath(), body})
		raw, _ := json.Marshal(body)
		if err := json.Unmarshal(raw, out); err != nil {
			problem = err.Error()
		}
	}
	if problem != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": problem})
		return false
	}
	return true
}

// write stores policy over stored, nil for a new one, once validated, and
// returns it.
func (a *fakeTrustPoliciesAPI) write(w http.ResponseWriter, stored, policy *OIDCPolicy) (*OIDCPolicy, bool) {
	if !a.validate(w, stored, policy) {
		return nil, false
	}
	if stored != nil {
		policy.ID = stored.ID
		a.policies[stored.ID] = policy
		return policy, true
	}
	if len(a.policies) >= a.maxPolicies {
		writeAPIError(w, http.StatusUnprocessableEntity, "CI_TRUST_POLICY_LIMIT_REACHED",
			fmt.Sprintf("%s already has %d trust policies, the most an organization can have.", a.owner, a.maxPolicies))
		return nil, false
	}
	return a.policies[a.add(*policy)], true
}

// decodeLegacy reads the body of a write to the deprecated routes as the
// policy it makes, or answers why it cannot.
func (a *fakeTrustPoliciesAPI) decodeLegacy(w http.ResponseWriter, r *http.Request) (*OIDCPolicy, bool) {
	var policy legacyTrustPolicy
	if !a.decode(w, r, &policy, "name", "provider", "repositories", "conditions", "permissions") {
		return nil, false
	}
	return a.fromLegacy(w, policy)
}

// answer answers policy, as the deprecated routes show it when legacy.
func (a *fakeTrustPoliciesAPI) answer(w http.ResponseWriter, status int, policy *OIDCPolicy, legacy bool) {
	if legacy {
		shown, _ := a.legacy(policy)
		writeJSON(w, status, shown)
		return
	}
	writeJSON(w, status, policy)
}

func (a *fakeTrustPoliciesAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, r.Method+" "+r.URL.EscapedPath())

	if r.Header.Get("Authorization") != "Bearer test-token" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"detail": "Unauthorized"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if r.Method == http.MethodGet && r.URL.Path == "/orgs/"+a.owner+"/repositories" {
		a.listRepositories(w, r)
		return
	}
	var legacy bool
	switch {
	case len(parts) >= 4 && parts[0] == "ci" && parts[1] == a.owner && parts[2] == "oidc" && parts[3] == "trust-policies":
		legacy = true
	case len(parts) >= 4 && parts[0] == "orgs" && parts[1] == a.owner && parts[2] == "oidc" && parts[3] == "policies":
	default:
		parts = nil
	}
	if len(parts) < 4 || len(parts) > 5 {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
		return
	}

	if len(parts) == 4 {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method Not Allowed"})
			return
		}
		policy, ok := &OIDCPolicy{Enforcement: "active"}, false
		if legacy {
			policy, ok = a.decodeLegacy(w, r)
		} else {
			ok = a.decode(w, r, policy, "name", "enforcement", "target", "settings")
		}
		if !ok {
			return
		}
		if created, ok := a.write(w, nil, policy); ok {
			a.answer(w, http.StatusCreated, created, legacy)
		}
		return
	}

	stored, ok := a.policies[parts[4]]
	if !ok {
		writeAPIError(w, http.StatusNotFound, "CI_TRUST_POLICY_NOT_FOUND", a.owner+" has no trust policy with this id.")
		return
	}
	if _, holds := a.legacy(stored); legacy && !holds && r.Method != http.MethodDelete {
		writeAPIError(w, http.StatusConflict, "CI_TRUST_POLICY_SHAPE_UNSUPPORTED",
			"The policy holds base branches, repository patterns or a disabled enforcement, which this route cannot show.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.answer(w, http.StatusOK, stored, legacy)
	case http.MethodPatch:
		var patched *OIDCPolicy
		if legacy {
			if patched, ok = a.decodeLegacy(w, r); !ok {
				return
			}
		} else {
			// A field left out keeps its value, but permissions are
			// replaced whole, which decoding over a map would merge.
			patched = &OIDCPolicy{}
			*patched = *stored
			patched.Settings.Permissions = nil
			// Decoded into, the lists would be the stored ones.
			repositories := &patched.Target.Repositories
			repositories.Include, repositories.Exclude = slices.Clone(repositories.Include), slices.Clone(repositories.Exclude)
			repositories.Visibilities = slices.Clone(repositories.Visibilities)
			branches := &patched.Target.Branches
			branches.Include, branches.Exclude = slices.Clone(branches.Include), slices.Clone(branches.Exclude)
			if !a.decode(w, r, patched, "name", "enforcement", "target", "settings") {
				return
			}
			if patched.Settings.Permissions == nil {
				patched.Settings.Permissions = stored.Settings.Permissions
			}
		}
		if updated, ok := a.write(w, stored, patched); ok {
			a.answer(w, http.StatusOK, updated, legacy)
		}
	case http.MethodDelete:
		if !a.admin && beyondCI(stored.Settings.Permissions) {
			a.refuseGrant(w)
			return
		}
		delete(a.policies, stored.ID)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method Not Allowed"})
	}
}

func checkTrustPolicies(api *fakeTrustPoliciesAPI, check func() error) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		api.mu.Lock()
		defer api.mu.Unlock()
		return check()
	}
}

// checkOnlyTrustPolicy checks the one policy the fake API holds.
func checkOnlyTrustPolicy(api *fakeTrustPoliciesAPI, check func(*OIDCPolicy) error) resource.TestCheckFunc {
	return checkTrustPolicies(api, func() error {
		p, err := api.only()
		if err != nil {
			return err
		}
		return check(p)
	})
}

// checkLastWrite checks the request and the body of the last write the fake
// API was sent, the request a pattern.
func checkLastWrite(api *fakeTrustPoliciesAPI, request string, check func(map[string]json.RawMessage) error) resource.TestCheckFunc {
	re := regexp.MustCompile("^" + request + "$")
	return checkTrustPolicies(api, func() error {
		if len(api.writes) == 0 {
			return fmt.Errorf("no write among %v", api.requests)
		}
		last := api.writes[len(api.writes)-1]
		if !re.MatchString(last.request) {
			return fmt.Errorf("last write: got %s, want %s", last.request, request)
		}
		if check == nil {
			return nil
		}
		return check(last.body)
	})
}

func sendsPermissions(want string) func(map[string]json.RawMessage) error {
	return func(body map[string]json.RawMessage) error {
		var settings struct {
			Permissions json.RawMessage `json:"permissions"`
		}
		_ = json.Unmarshal(body["settings"], &settings)
		if string(settings.Permissions) != want {
			return fmt.Errorf("permissions: got %s, want %s", settings.Permissions, want)
		}
		return nil
	}
}

func checkNoTrustPolicy(api *fakeTrustPoliciesAPI) resource.TestCheckFunc {
	return checkTrustPolicies(api, func() error {
		if len(api.policies) != 0 {
			return fmt.Errorf("%d policies left, want none", len(api.policies))
		}
		if !slices.ContainsFunc(api.requests, regexp.MustCompile("^DELETE /orgs/acme/oidc/policies/[-0-9a-f]+$").MatchString) {
			return fmt.Errorf("no DELETE among %v", api.requests)
		}
		return nil
	})
}

func trustPolicyConfig(srv *httptest.Server, attributes string) string {
	return providerConfig(srv) + fmt.Sprintf(`
resource "mergify_oidc_trust_policy" "test" {
  owner = "acme"
  %s
}
`, attributes)
}

const trustPolicyDefaults = `
  name           = "CI on every repository"
  github_actions = {}
`

const trustPolicyEveryField = `
  name        = "Deploys"
  enforcement = "disabled"
  target = {
    repositories = {
      mode    = "only"
      include = ["engine", "app-*"]
      exclude = ["docs"]
    }
    branches = {
      mode    = "only"
      include = ["main", "release/*"]
    }
  }
  github_actions = {
    events = ["push", "workflow_dispatch"]
    workflows = [
      { path = ".github/workflows/deploy.yml" },
      { repository_id = 1003, path = ".github/workflows/release.yml", ref = "refs/heads/main" },
    ]
    environments = ["production"]
  }
`

const trustPolicyResource = "mergify_oidc_trust_policy.test"

// targetsEverything checks the policy targets every repository and branch.
func targetsEverything(p *OIDCPolicy) error {
	repositories := p.Target.Repositories
	if repositories.Mode != "all" || len(repositories.Exclude) > 0 || repositories.Visibilities != nil || !everyBranch(p.Target.Branches) {
		return fmt.Errorf("target: got %+v, want every repository and branch", p.Target)
	}
	return nil
}

func TestOIDCTrustPolicy(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	name := trustPolicyResource
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, trustPolicyDefaults),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrWith(name, "id", func(value string) error {
						id = value
						return nil
					}),
					resource.TestCheckResourceAttr(name, "enforcement", "active"),
					resource.TestCheckResourceAttr(name, "target.repositories.mode", "all"),
					resource.TestCheckResourceAttr(name, "target.repositories.include.#", "0"),
					resource.TestCheckNoResourceAttr(name, "target.repositories.visibilities"),
					resource.TestCheckResourceAttr(name, "target.branches.mode", "all"),
					resource.TestCheckNoResourceAttr(name, "repositories"),
					resource.TestCheckResourceAttr(name, "github_actions.events.#", "5"),
					resource.TestCheckTypeSetElemAttr(name, "github_actions.events.*", "merge_group"),
					resource.TestCheckNoResourceAttr(name, "github_actions.workflows.#"),
					resource.TestCheckNoResourceAttr(name, "github_actions.environments.#"),
					resource.TestCheckResourceAttr(name, "permissions.%", "1"),
					resource.TestCheckResourceAttr(name, "permissions.ci_reporting", "write"),
					checkLastWrite(api, "POST /orgs/acme/oidc/policies", sendsPermissions(`{"ci_reporting":"write"}`)),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						c := p.Settings.Conditions
						switch {
						case p.Name != "CI on every repository" || p.Settings.Provider != githubActionsProvider || p.Enforcement != "active":
							return fmt.Errorf("got %+v", p)
						case !sameElements(c.Events, ciEvents):
							return fmt.Errorf("events: got %+v, want the CI events", c.Events)
						case c.Workflows != nil || c.Environments != nil:
							return fmt.Errorf("workflows and environments: got %+v %+v, want any", c.Workflows, c.Environments)
						}
						return targetsEverything(p)
					}),
				),
			},
			{
				ResourceName:      name,
				ImportState:       true,
				ImportStateIdFunc: importID(name, "acme"),
				ImportStateVerify: true,
			},
			{
				// Every field changes in place, through a PATCH of the same
				// policy.
				Config: trustPolicyConfig(srv, trustPolicyEveryField),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrWith(name, "id", func(value string) error {
						if value != id {
							return fmt.Errorf("id: got %s, want %s: the policy was replaced", value, id)
						}
						return nil
					}),
					resource.TestCheckResourceAttr(name, "enforcement", "disabled"),
					resource.TestCheckResourceAttr(name, "target.repositories.include.#", "2"),
					resource.TestCheckResourceAttr(name, "target.branches.include.#", "2"),
					resource.TestCheckResourceAttr(name, "github_actions.workflows.#", "2"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", sendsPermissions(`{"ci_reporting":"write"}`)),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						c := p.Settings.Conditions
						repositories, branches := p.Target.Repositories, p.Target.Branches
						workflows := []TrustPolicyWorkflow{
							{Path: ".github/workflows/deploy.yml"},
							{RepositoryID: pointer(int64(1003)), Path: ".github/workflows/release.yml", Ref: pointer("refs/heads/main")},
						}
						switch {
						case p.Name != "Deploys" || p.Enforcement != "disabled":
							return fmt.Errorf("got %+v", p)
						case repositories.Mode != "only" || !sameElements(repositories.Include, []string{"engine", "app-*"}) ||
							!slices.Equal(repositories.Exclude, []string{"docs"}):
							return fmt.Errorf("repositories: got %+v", repositories)
						case branches.Mode != "only" || !sameElements(branches.Include, []string{"main", "release/*"}):
							return fmt.Errorf("branches: got %+v", branches)
						case !sameElements(c.Events, []string{"push", "workflow_dispatch"}):
							return fmt.Errorf("events: got %+v", c.Events)
						case len(c.Workflows) != 2 || !slices.ContainsFunc(c.Workflows, func(w TrustPolicyWorkflow) bool { return reflect.DeepEqual(w, workflows[0]) }) ||
							!slices.ContainsFunc(c.Workflows, func(w TrustPolicyWorkflow) bool { return reflect.DeepEqual(w, workflows[1]) }):
							return fmt.Errorf("workflows: got %+v", c.Workflows)
						case !slices.Equal(c.Environments, []string{"production"}):
							return fmt.Errorf("environments: got %+v", c.Environments)
						}
						return nil
					}),
				),
			},
			{
				ResourceName:      name,
				ImportState:       true,
				ImportStateIdFunc: importID(name, "acme"),
				ImportStateVerify: true,
			},
			{
				// A change made outside Terraform shows in the plan.
				PreConfig: func() {
					api.set(func() {
						p, _ := api.only()
						p.Target.Branches = selectAll
					})
				},
				Config:             trustPolicyConfig(srv, trustPolicyEveryField),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Left out of the configuration, a field takes its default
				// back.
				Config: trustPolicyConfig(srv, trustPolicyDefaults),
				Check: checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
					c := p.Settings.Conditions
					switch {
					case p.Enforcement != "active":
						return fmt.Errorf("enforcement: got %s", p.Enforcement)
					case !sameElements(c.Events, ciEvents):
						return fmt.Errorf("events: got %+v, want the CI events", c.Events)
					case c.Workflows != nil || c.Environments != nil:
						return fmt.Errorf("workflows and environments: got %+v %+v, want any", c.Workflows, c.Environments)
					}
					return targetsEverything(p)
				}),
			},
			{
				// A target sets the repositories or the branches alone, the
				// other one every one, and a repository spelled with another
				// case than GitHub's.
				Config: trustPolicyConfig(srv, `
  name = "CI on private repositories"
  target = {
    repositories = {
      mode         = "all"
      exclude      = ["Docs"]
      visibilities = ["private", "internal"]
    }
  }
  github_actions = {
    events = ["any"]
  }
`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "target.repositories.exclude.0", "Docs"),
					resource.TestCheckResourceAttr(name, "target.branches.mode", "all"),
					resource.TestCheckResourceAttr(name, "github_actions.events.#", "1"),
					resource.TestCheckTypeSetElemAttr(name, "github_actions.events.*", "any"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", func(body map[string]json.RawMessage) error {
						if want := `"events":"any"`; !strings.Contains(string(body["settings"]), want) {
							return fmt.Errorf("settings: got %s, want %s", body["settings"], want)
						}
						return nil
					}),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						repositories := p.Target.Repositories
						if p.Settings.Conditions.Events != nil || !slices.Equal(repositories.Exclude, []string{"docs"}) ||
							!sameElements(repositories.Visibilities, []string{"internal", "private"}) || !everyBranch(p.Target.Branches) {
							return fmt.Errorf("got %+v", p)
						}
						return nil
					}),
				),
			},
			{
				// A policy deleted outside Terraform is created again.
				PreConfig: func() {
					api.set(func() { api.policies = map[string]*OIDCPolicy{} })
				},
				Config: trustPolicyConfig(srv, trustPolicyDefaults),
				Check: checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
					if p.ID == id {
						return fmt.Errorf("id %s reused", id)
					}
					return nil
				}),
			},
		},
	})
}

const trustPolicyByIDs = `
  name = "Deploys"
  repositories = {
    mode = "only"
    ids  = [1001]
  }
  github_actions = {
    events = ["push"]
  }
`

// checkIncludes checks the repositories the one policy includes.
func checkIncludes(api *fakeTrustPoliciesAPI, names ...string) resource.TestCheckFunc {
	return checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
		if repositories := p.Target.Repositories; repositories.Mode != "only" || !sameElements(repositories.Include, names) {
			return fmt.Errorf("repositories: got %+v, want only %v", repositories, names)
		}
		return nil
	})
}

// The deprecated `repositories` writes through the policies API, each id as
// its repository's name, and a configuration moves off it to `target` with
// no change planned.
func TestOIDCTrustPolicyDeprecatedRepositories(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	name := trustPolicyResource
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, trustPolicyByIDs),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "repositories.mode", "only"),
					resource.TestCheckTypeSetElemAttr(name, "repositories.ids.*", "1001"),
					resource.TestCheckResourceAttr(name, "enforcement", "active"),
					resource.TestCheckResourceAttr(name, "target.repositories.include.0", "engine"),
					resource.TestCheckResourceAttr(name, "target.branches.mode", "all"),
					checkLastWrite(api, "POST /orgs/acme/oidc/policies", nil),
					checkIncludes(api, "engine"),
				),
			},
			{
				// Read back, the target names the repository.
				RefreshState: true,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "target.repositories.include.0", "engine"),
					resource.TestCheckResourceAttr(name, "repositories.ids.#", "1"),
				),
			},
			{
				// Renamed, the repository keeps its id.
				PreConfig: func() { api.set(func() { api.rename(1001, "core") }) },
				Config:    trustPolicyConfig(srv, trustPolicyByIDs),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// A repository added outside Terraform shows in the plan, which
				// takes it out again.
				PreConfig: func() {
					api.set(func() {
						p, _ := api.only()
						p.Target.Repositories.Include = append(p.Target.Repositories.Include, "docs")
					})
				},
				Config: trustPolicyConfig(srv, trustPolicyByIDs),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate)},
				},
				Check: checkIncludes(api, "core"),
			},
			{
				// Every page of the list is read.
				Config: trustPolicyConfig(srv, strings.Replace(trustPolicyByIDs, `[1001]`, `[1001, 1003, 1005]`, 1)),
				Check:  checkIncludes(api, "core", "workflows", "web"),
			},
			{
				Config: trustPolicyConfig(srv, strings.Replace(trustPolicyByIDs, `mode = "only"`, `mode = "all_except"`, 1)),
				Check: resource.ComposeTestCheckFunc(
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", nil),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						if repositories := p.Target.Repositories; repositories.Mode != "all" || !slices.Equal(repositories.Exclude, []string{"core"}) {
							return fmt.Errorf("repositories: got %+v", repositories)
						}
						return nil
					}),
				),
			},
			{
				// The same repositories in `target`: nothing to change.
				Config: trustPolicyConfig(srv, `
  name = "Deploys"
  target = {
    repositories = {
      mode    = "all"
      exclude = ["core"]
    }
  }
  github_actions = {
    events = ["push"]
  }
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, plancheck.ResourceActionNoop)},
				},
			},
			{
				// Changed in `target`, the policy is written through the
				// policies API, and the deprecated attribute leaves the state.
				Config: trustPolicyConfig(srv, `
  name = "Deploys"
  target = {
    repositories = {
      mode    = "only"
      include = ["core"]
    }
    branches = {
      mode    = "only"
      include = ["main"]
    }
  }
  github_actions = {
    events = ["push"]
  }
`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckNoResourceAttr(name, "repositories"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", nil),
				),
			},
			{
				// Back on `repositories`, the policy is written on every base
				// branch again.
				Config: trustPolicyConfig(srv, trustPolicyByIDs),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "repositories.ids.#", "1"),
					resource.TestCheckResourceAttr(name, "target.branches.mode", "all"),
					checkIncludes(api, "core"),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						if !everyBranch(p.Target.Branches) {
							return fmt.Errorf("branches: got %+v, want every one", p.Target.Branches)
						}
						return nil
					}),
				),
			},
		},
	})
}

// A repository the list of repositories leaves out: an archived one keeps the
// state, and is refused once written, a deleted one is written back as the
// policy shows it.
func TestOIDCTrustPolicyDeprecatedRepositoriesLeftOutOfTheList(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	byIDs := strings.Replace(trustPolicyByIDs, `[1001]`, `[1001, 1002]`, 1)
	changed := strings.Replace(byIDs, `["push"]`, `["push", "merge_group"]`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, byIDs),
				Check:  checkIncludes(api, "engine", "docs"),
			},
			{
				// Archived, the repository's id cannot be read: the state
				// keeps it.
				PreConfig: func() { api.set(func() { api.archived[1002] = true }) },
				Config:    trustPolicyConfig(srv, byIDs),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// The rest changed outside Terraform still shows in the plan.
				PreConfig: func() {
					api.set(func() {
						p, _ := api.only()
						p.Target.Repositories.Include = []string{"api", "docs"}
					})
				},
				Config:             trustPolicyConfig(srv, byIDs),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Written, the archived repository is refused.
				PreConfig: func() {
					api.set(func() {
						p, _ := api.only()
						p.Target.Repositories.Include = []string{"engine", "docs"}
					})
				},
				Config:      trustPolicyConfig(srv, changed),
				ExpectError: regexp.MustCompile("(?s)Unknown repository in trust policy.*#1002.*move to\\s+`target`"),
			},
			{
				// Deleted, the policy shows it gone, and takes it back.
				PreConfig: func() {
					api.set(func() {
						delete(api.archived, 1002)
						api.remove(1002)
					})
				},
				Config: trustPolicyConfig(srv, changed),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(trustPolicyResource, "repositories.ids.#", "2"),
					resource.TestCheckResourceAttr(trustPolicyResource, "github_actions.events.#", "2"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", nil),
					checkIncludes(api, "engine", "#1002"),
				),
			},
		},
	})
}

// A key that cannot read the list of repositories still plans a policy on
// `repositories`, and its write says what the key lacks.
func TestOIDCTrustPolicyDeprecatedRepositoriesListRefused(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, trustPolicyByIDs),
			},
			{
				PreConfig: func() { api.set(func() { api.listRefused = true }) },
				Config:    trustPolicyConfig(srv, trustPolicyByIDs),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config:      trustPolicyConfig(srv, strings.Replace(trustPolicyByIDs, `[1001]`, `[1001, 1002]`, 1)),
				ExpectError: regexp.MustCompile(`(?s)Mergify API error reading the repositories of acme.*lacks Repositories: Read.*takes\s+Repositories\s+at\s+Read`),
			},
		},
	})
}

// A state written by a release whose `repositories` defaulted to every
// repository plans no change.
func TestOIDCTrustPolicyDefaultRepositoriesInState(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, `
  name           = "CI on every repository"
  repositories   = { mode = "all" }
  github_actions = {}
`),
			},
			{
				Config: trustPolicyConfig(srv, trustPolicyDefaults),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(trustPolicyResource, plancheck.ResourceActionNoop)},
				},
			},
		},
	})
}

// The provider as the release before the shared policy target shipped it,
// from the registry: a state it wrote plans no change.
var v060 = map[string]resource.ExternalProvider{
	"mergify": {Source: "Mergifyio/mergify", VersionConstraint: "0.6.0"},
}

// A state 0.6.0 wrote, with `repositories` set or defaulted, through the
// deprecated routes, plans no change.
func TestOIDCTrustPolicyUpgrade(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	config := trustPolicyConfig(srv, trustPolicyDefaults) + `
resource "mergify_oidc_trust_policy" "by_ids" {
  owner = "acme"
` + trustPolicyByIDs + `
}
`
	resource.UnitTest(t, resource.TestCase{
		CheckDestroy: checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				ExternalProviders: v060,
				Config:            config,
				Check: checkTrustPolicies(api, func() error {
					if n := len(slices.DeleteFunc(slices.Clone(api.requests), func(r string) bool { return r != "POST /ci/acme/oidc/trust-policies" })); n != 2 {
						return fmt.Errorf("%d policies created through the deprecated routes, want 2: %v", n, api.requests)
					}
					return nil
				}),
			},
			{
				ProtoV6ProviderFactories: testProviderFactories(),
				Config:                   config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

func TestOIDCTrustPolicyPermissions(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	api.admin = true
	name := trustPolicyResource
	const granting = `
  name           = "Merge queue pauses"
  github_actions = { environments = ["production"] }
  permissions    = { ci_reporting = "write", merge_queue_pause = "write" }
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkNoTrustPolicy(api),
		Steps: []resource.TestStep{
			{
				Config: trustPolicyConfig(srv, granting),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "permissions.%", "2"),
					resource.TestCheckResourceAttr(name, "permissions.merge_queue_pause", "write"),
					checkLastWrite(api, "POST /orgs/acme/oidc/policies", sendsPermissions(`{"ci_reporting":"write","merge_queue_pause":"write"}`)),
				),
			},
			{
				ResourceName:      name,
				ImportState:       true,
				ImportStateIdFunc: importID(name, "acme"),
				ImportStateVerify: true,
			},
			{
				Config: trustPolicyConfig(srv, `
  name           = "Merge queue pauses"
  github_actions = { environments = ["production"] }
  permissions    = { "*" = "read", ci_reporting = "write" }
`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "permissions.*", "read"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", sendsPermissions(`{"*":"read","ci_reporting":"write"}`)),
				),
			},
			{
				// An application key changes nothing of a policy granting
				// more than CI reporting.
				PreConfig: func() { api.set(func() { api.admin = false }) },
				Config: trustPolicyConfig(srv, `
  name           = "Renamed"
  github_actions = { environments = ["production"] }
  permissions    = { "*" = "read", ci_reporting = "write" }
`),
				ExpectError: regexp.MustCompile(`(?s)Trust policy permissions refused.*An application key writes only`),
			},
			{
				// Left out of the configuration, permissions take CI reporting
				// alone back, which the PATCH says: the policy grants more.
				PreConfig: func() { api.set(func() { api.admin = true }) },
				Config: trustPolicyConfig(srv, `
  name           = "Merge queue pauses"
  github_actions = { environments = ["production"] }
`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "permissions.%", "1"),
					checkLastWrite(api, "PATCH /orgs/acme/oidc/policies/[-0-9a-f]+", sendsPermissions(`{"ci_reporting":"write"}`)),
					checkOnlyTrustPolicy(api, func(p *OIDCPolicy) error {
						if !maps.Equal(p.Settings.Permissions, ciOnlyPermissions) {
							return fmt.Errorf("permissions: got %v, want CI reporting alone", p.Settings.Permissions)
						}
						return nil
					}),
				),
			},
			{
				// An application key cannot make it grant more, and destroys
				// it once it grants CI reporting alone.
				PreConfig:   func() { api.set(func() { api.admin = false }) },
				Config:      trustPolicyConfig(srv, granting),
				ExpectError: regexp.MustCompile(`(?s)Trust policy permissions refused.*An application key writes only`),
			},
		},
	})
}

func TestOIDCTrustPolicyRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*fakeTrustPoliciesAPI)
		config string
		want   string
	}{
		{
			name: "name taken",
			setup: func(api *fakeTrustPoliciesAPI) {
				api.add(OIDCPolicy{
					Name:   "CI on every repository",
					Target: OIDCPolicyTarget{Repositories: OIDCPolicyRepositories{PolicySelection: selectAll}, Branches: selectAll},
					Settings: OIDCPolicySettings{
						Provider:   githubActionsProvider,
						Conditions: GitHubActionsConditions{Events: slices.Clone(ciEvents)},
					},
				})
			},
			config: trustPolicyDefaults,
			want:   `Trust policy name already taken.*already\s+named`,
		},
		{
			name:   "limit reached",
			setup:  func(api *fakeTrustPoliciesAPI) { api.maxPolicies = 0 },
			config: trustPolicyDefaults,
			want:   `Too many trust policies.*the\s+most`,
		},
		{
			name: "unknown repository",
			config: `
  name           = "CI"
  target         = { repositories = { mode = "only", include = ["gone"] } }
  github_actions = {}
`,
			want: `Unknown repository in trust policy.*gone`,
		},
		{
			name: "unknown repository id",
			config: `
  name           = "CI"
  repositories   = { mode = "all_except", ids = [999] }
  github_actions = {}
`,
			want: `Unknown repository in trust policy.*999`,
		},
		{
			name: "too many repository ids",
			config: `
  name           = "CI"
  repositories   = { mode = "only", ids = range(1, 102) }
  github_actions = {}
`,
			want: "Too many repository ids.*at most 100",
		},
		{
			name: "grant by an application key",
			config: `
  name           = "CI"
  github_actions = {}
  permissions    = { ci_reporting = "write", merge_queue_pause = "write" }
`,
			want: `Trust policy permissions refused.*An\s+application\s+key`,
		},
		{
			name: "target and repositories",
			config: `
  name           = "CI"
  target         = { repositories = { mode = "all" } }
  repositories   = { mode = "all" }
  github_actions = {}
`,
			want: "Both target and repositories",
		},
		{
			name: "disabled with repositories",
			config: `
  name           = "CI"
  enforcement    = "disabled"
  repositories   = { mode = "all" }
  github_actions = {}
`,
			want: "Disabled with repositories",
		},
		{
			name: "repository twice",
			config: `
  name           = "CI"
  target         = { repositories = { mode = "only", include = ["engine", "Engine"] } }
  github_actions = {}
`,
			want: "Repository listed twice.*name the same repository",
		},
		{
			name: "only without include",
			config: `
  name           = "CI"
  target         = { branches = { mode = "only" } }
  github_actions = {}
`,
			want: "Nothing included",
		},
		{
			name: "all with include",
			config: `
  name           = "CI"
  target         = { repositories = { mode = "all", include = ["engine"] } }
  github_actions = {}
`,
			want: "Included with all",
		},
		{
			name: "invalid selection mode",
			config: `
  name           = "CI"
  target         = { branches = { mode = "some", include = ["main"] } }
  github_actions = {}
`,
			want: "Invalid value.*must be one of `all`, `only`",
		},
		{
			name: "invalid target visibility",
			config: `
  name           = "CI"
  target         = { repositories = { mode = "all", visibilities = ["secret"] } }
  github_actions = {}
`,
			want: "Invalid value.*Got `secret`",
		},
		{
			name: "invalid enforcement",
			config: `
  name           = "CI"
  enforcement    = "evaluate"
  github_actions = {}
`,
			want: "Invalid value.*must be one of `active`, `disabled`",
		},
		{
			name: "invalid mode",
			config: `
  name           = "CI"
  repositories   = { mode = "some" }
  github_actions = {}
`,
			want: "Invalid value.*must be one of `all`",
		},
		{
			name: "ids for all",
			config: `
  name           = "CI"
  repositories   = { mode = "all", ids = [1001] }
  github_actions = {}
`,
			want: "Unexpected ids.*The `all` mode takes no `ids`",
		},
		{
			name: "only without ids",
			config: `
  name           = "CI"
  repositories   = { mode = "only" }
  github_actions = {}
`,
			want: "Missing ids",
		},
		{
			name: "visibility without visibilities",
			config: `
  name           = "CI"
  repositories   = { mode = "visibility", ids = [1001] }
  github_actions = {}
`,
			want: "Missing visibilities.*Unexpected ids|Unexpected ids.*Missing visibilities",
		},
		{
			name: "no repository id",
			config: `
  name           = "CI"
  repositories   = { mode = "only", ids = [] }
  github_actions = {}
`,
			want: "Empty set.*List at least one repository id",
		},
		{
			name: "invalid visibility",
			config: `
  name           = "CI"
  repositories   = { mode = "visibility", visibilities = ["secret"] }
  github_actions = {}
`,
			want: "Invalid value.*Got `secret`",
		},
		{
			name: "any with other events",
			config: `
  name           = "CI"
  github_actions = { events = ["any", "push"] }
`,
			want: "Events listed with any",
		},
		{
			name: "no event",
			config: `
  name           = "CI"
  github_actions = { events = [] }
`,
			want: "Empty set.*List at least one event",
		},
		{
			name: "no workflow",
			config: `
  name           = "CI"
  github_actions = { workflows = [] }
`,
			want: "Empty set.*leave\\s+`workflows`\\s+out",
		},
		{
			name: "no environment",
			config: `
  name           = "CI"
  github_actions = { environments = [] }
`,
			want: "Empty set.*leave\\s+`environments`\\s+out",
		},
		{
			name: "ref of an own workflow",
			config: `
  name           = "CI"
  github_actions = { workflows = [{ path = ".github/workflows/ci.yml", ref = "refs/heads/main" }] }
`,
			want: "Ref without repository_id",
		},
		{
			name: "invalid level",
			config: `
  name           = "CI"
  github_actions = {}
  permissions    = { ci_reporting = "admin" }
`,
			want: "Invalid value.*Got `admin`",
		},
		{
			name: "no permission",
			config: `
  name           = "CI"
  github_actions = {}
  permissions    = {}
`,
			want: "No permission",
		},
		{
			name: "permission granted twice",
			config: `
  name           = "CI"
  github_actions = {}
  permissions    = { "*" = "write", merge_queue = "read", ci_reporting = "write" }
`,
			want: "Permission granted twice.*`\\*` grants `merge_queue` at `read`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakeTrustPoliciesAPI(t)
			if tc.setup != nil {
				tc.setup(api)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProviderFactories(),
				Steps: []resource.TestStep{
					{
						Config:      trustPolicyConfig(srv, tc.config),
						ExpectError: regexp.MustCompile("(?s)" + tc.want),
					},
				},
			})
		})
	}
}

func TestOIDCTrustPolicyOfAnotherProvider(t *testing.T) {
	api, srv := newFakeTrustPoliciesAPI(t)
	id := api.add(OIDCPolicy{
		Name:     "Pipelines",
		Target:   OIDCPolicyTarget{Repositories: OIDCPolicyRepositories{PolicySelection: selectAll}, Branches: selectAll},
		Settings: OIDCPolicySettings{Provider: "mergify_pipeline"},
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		Steps: []resource.TestStep{
			{
				Config:        trustPolicyConfig(srv, trustPolicyDefaults),
				ResourceName:  trustPolicyResource,
				ImportState:   true,
				ImportStateId: "acme:" + id,
				ExpectError:   regexp.MustCompile("(?s)Trust policy of another provider.*`mergify_pipeline`"),
			},
		},
	})
}

func TestTrustPolicyLineRefusesNull(t *testing.T) {
	var conditions GitHubActionsConditions
	err := json.Unmarshal([]byte(`{"events": "any", "workflows": null, "environments": ["production"]}`), &conditions)
	if err == nil || !strings.Contains(err.Error(), "got null") {
		t.Fatalf("got %v, want null refused rather than read as any", err)
	}
}

func TestTrustPolicyValidatorsSkipUnknown(t *testing.T) {
	ctx := t.Context()
	repositories := types.ObjectValueMust(trustPolicyRepositoriesType.AttrTypes, map[string]attr.Value{
		"mode":         types.StringValue("all"),
		"ids":          types.SetUnknown(types.Int64Type),
		"visibilities": types.SetNull(types.StringType),
	})
	var repositoriesResp validator.ObjectResponse
	repositoriesForMode{}.ValidateObject(ctx, validator.ObjectRequest{ConfigValue: repositories}, &repositoriesResp)
	workflow := types.ObjectValueMust(trustPolicyWorkflowType.AttrTypes, map[string]attr.Value{
		"path":          types.StringValue(".github/workflows/ci.yml"),
		"repository_id": types.Int64Null(),
		"ref":           types.StringUnknown(),
	})
	var selectionResp validator.ObjectResponse
	selectionForMode{}.ValidateObject(ctx, validator.ObjectRequest{ConfigValue: types.ObjectValueMust(policySelectionType.AttrTypes, map[string]attr.Value{
		"mode":    types.StringValue("only"),
		"include": types.SetUnknown(types.StringType),
		"exclude": types.SetNull(types.StringType),
	})}, &selectionResp)
	var workflowResp validator.ObjectResponse
	refPinsReusableWorkflow{}.ValidateObject(ctx, validator.ObjectRequest{ConfigValue: workflow}, &workflowResp)
	// A variable defaulting to null is unknown when validated.
	for name, diags := range map[string]diag.Diagnostics{"repositories": repositoriesResp.Diagnostics, "selection": selectionResp.Diagnostics, "workflow": workflowResp.Diagnostics} {
		if diags.HasError() {
			t.Errorf("%s: got %v, want no error on an unknown value", name, diags)
		}
	}
}

// `*` warns that it is deprecated, and grants nothing beyond the list Mergify
// froze it to: a resource added since is granted beside it.
func TestEveryResourceDeprecatedAndFrozen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		permissions map[string]string
		warns       bool
		refused     string
	}{
		{name: "named", permissions: map[string]string{"ci_reporting": "write", "merge_queue_pause": "write"}},
		{name: "every resource", permissions: map[string]string{"*": "write", "ci_reporting": "write"}, warns: true},
		{name: "added later beside it", permissions: map[string]string{"*": "write", "added_later": "read"}, warns: true},
		{name: "frozen beside it", permissions: map[string]string{"*": "write", "merge_queue": "read"}, warns: true, refused: "Permission granted twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp validator.MapResponse
			permissionsValidator{}.ValidateMap(t.Context(), validator.MapRequest{ConfigValue: stringMap(tc.permissions)}, &resp)
			if warns := resp.Diagnostics.WarningsCount() == 1 && resp.Diagnostics.Warnings()[0].Summary() == "Every resource is deprecated"; warns != tc.warns {
				t.Errorf("got warnings %v, want the deprecation: %v", resp.Diagnostics.Warnings(), tc.warns)
			}
			var refused []string
			for _, d := range resp.Diagnostics.Errors() {
				refused = append(refused, d.Summary())
			}
			var want []string
			if tc.refused != "" {
				want = []string{tc.refused}
			}
			if !slices.Equal(refused, want) {
				t.Errorf("got errors %v, want %v", refused, want)
			}
		})
	}
}

// The resource page lists what `*` reaches as the validator holds it.
func TestReachedByEveryResourceDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "resources", "oidc_trust_policy.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "## Moving off Every resource\n\n")
	if !ok {
		t.Fatal("docs/resources/oidc_trust_policy.md has no Moving off Every resource section")
	}
	paragraph, _, _ := strings.Cut(section, "\n\n")
	var documented []string
	for _, match := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(paragraph, -1) {
		documented = append(documented, match[1])
	}
	if !slices.Equal(documented, reachedByEveryResource) {
		t.Errorf("the page lists %v, want %v", documented, reachedByEveryResource)
	}
}

// The frozen list names resources of the contract.
func TestReachedByEveryResourceIsInTheContract(t *testing.T) {
	var contract struct {
		Components struct {
			Schemas struct {
				Resource struct {
					Enum []string `json:"enum"`
				} `json:"Resource"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(contractDocument, &contract); err != nil {
		t.Fatal(err)
	}
	for _, resource := range reachedByEveryResource {
		if !slices.Contains(contract.Components.Schemas.Resource.Enum, resource) {
			t.Errorf("%q is no Resource of the contract", resource)
		}
	}
}
