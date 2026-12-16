package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// The full Mergify API version this provider release is built against,
// `YYYY-MM-DD.N`: a server serving only an older point of that date refuses
// it, rather than answering 404 on the additions it calls.
const apiVersion = "2026-11-20.22"

// pinnedVersion is apiVersion, read.
var pinnedVersion = func() fullVersion {
	version, ok := parseFullVersion(apiVersion)
	if !ok || version.point < 0 {
		panic("apiVersion is not a full version, YYYY-MM-DD.N: " + apiVersion)
	}
	return version
}()

type Client struct {
	endpoint  string
	token     string
	userAgent string
	http      *http.Client
	sunset    sunset
}

// sunset is the date Mergify's answers gave for the end of the API version
// this release calls, and whether it was warned of.
type sunset struct {
	mu     sync.Mutex
	date   string
	warned bool
}

func (s *sunset) note(value string) {
	if !isDate(value) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.date == "" {
		s.date = value
	}
}

// warnOfSunset adds the warning that Mergify stops serving the API version
// this release calls to diags, once per provider process.
func (c *Client) warnOfSunset(diags *diag.Diagnostics) {
	c.sunset.mu.Lock()
	defer c.sunset.mu.Unlock()
	if c.sunset.date == "" || c.sunset.warned {
		return
	}
	c.sunset.warned = true
	diags.AddWarning(
		"Mergify stops serving API version "+apiVersion+" on "+c.sunset.date,
		"This release of terraform-provider-mergify calls Mergify's API as version "+apiVersion+", which Mergify stops serving on "+c.sunset.date+
			" (UTC). Upgrade terraform-provider-mergify, whose newer releases call a newer version: "+howToUpgrade,
	)
}

// transport carries every Client's requests: the default one, but in the
// tests, which hold each request to the API contract.
var transport http.RoundTripper

func NewClient(endpoint, token, version string) *Client {
	return &Client{
		endpoint:  strings.TrimRight(endpoint, "/"),
		token:     token,
		userAgent: "terraform-provider-mergify/" + version,
		http:      &http.Client{Transport: transport},
	}
}

type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.StatusCode, e.Body)
}

func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// The code of Mergify's 400 to a request naming an API version it does not
// serve: one it never served, or no longer serves.
const apiVersionUnknown = "API_VERSION_UNKNOWN"

// How a Terraform user gets a newer release of this provider.
const howToUpgrade = "raise the version of Mergifyio/mergify in required_providers, then run `terraform init -upgrade`."

func isDate(value string) bool {
	_, err := time.Parse(time.DateOnly, value)
	return err == nil
}

// fullVersion is an API version as a Mergify server names it, `YYYY-MM-DD.N`,
// or the date alone from a server older than points, whose point is -1 so
// that it comes before every point of that date.
type fullVersion struct {
	date  string
	point int64
}

func parseFullVersion(value string) (fullVersion, bool) {
	date, point, found := strings.Cut(value, ".")
	if !isDate(date) {
		return fullVersion{}, false
	}
	if !found {
		return fullVersion{date: date, point: -1}, true
	}
	n, err := strconv.ParseUint(point, 10, 31)
	if err != nil || (len(point) > 1 && point[0] == '0') {
		return fullVersion{}, false
	}
	return fullVersion{date: date, point: int64(n)}, true
}

// compare orders versions by date, then point.
func (v fullVersion) compare(other fullVersion) int {
	return cmp.Or(strings.Compare(v.date, other.date), cmp.Compare(v.point, other.point))
}

func (v fullVersion) String() string {
	if v.point < 0 {
		return v.date
	}
	return v.date + "." + strconv.FormatInt(v.point, 10)
}

// versionRefusalError is a Mergify server refusing the API version this
// release calls, which it does to every request.
type versionRefusalError struct {
	err *APIError
	// The versions the server serves, oldest first.
	served []fullVersion
}

func (e *versionRefusalError) Unwrap() error { return e.err }

// Error names the way out the versions the server serves point to: one
// serving only newer versions than this release's retired it, one serving
// only older ones predates this release, one serving both may be either.
func (e *versionRefusalError) Error() string {
	refused := "This release of terraform-provider-mergify calls Mergify's API as version " + apiVersion + ", which this Mergify server does not serve"
	if len(e.served) == 0 {
		return refused + ". Upgrade Mergify, or upgrade terraform-provider-mergify: " + howToUpgrade
	}
	names := make([]string, len(e.served))
	for i, version := range e.served {
		names[i] = version.String()
	}
	refused += " (it serves " + strings.Join(names, ", ") + "). "
	switch {
	case e.served[0].compare(pinnedVersion) > 0:
		return refused + "Upgrade terraform-provider-mergify: " + howToUpgrade
	case e.served[len(e.served)-1].compare(pinnedVersion) < 0:
		return refused + "Upgrade Mergify to a release that serves " + apiVersion +
			", or use an older release of terraform-provider-mergify: lower the version of Mergifyio/mergify in required_providers, then run `terraform init -upgrade`."
	default:
		return refused + "Upgrade Mergify, or upgrade terraform-provider-mergify: " + howToUpgrade
	}
}

// versionRefusal returns err as a refusal of the API version this release
// calls, or nil when it is not one.
func versionRefusal(err *APIError) *versionRefusalError {
	if err.StatusCode != http.StatusBadRequest {
		return nil
	}
	if code, _ := APIErrorCode(err); code != apiVersionUnknown {
		return nil
	}
	var body struct {
		ServedVersions []string `json:"served_versions"`
	}
	_ = json.Unmarshal([]byte(err.Body), &body)
	var served []fullVersion
	for _, value := range body.ServedVersions {
		if version, ok := parseFullVersion(value); ok {
			served = append(served, version)
		}
	}
	slices.SortFunc(served, fullVersion.compare)
	return &versionRefusalError{err: err, served: served}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	_, err := c.send(ctx, method, path, body, out)
	return err
}

// send is do, giving the answer's headers too.
func (c *Client) send(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Mergify-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.sunset.note(resp.Header.Get("Mergify-Version-Sunset"))

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: string(respBody)}
		if refusal := versionRefusal(apiErr); refusal != nil {
			return nil, refusal
		}
		return nil, apiErr
	}

	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return nil, fmt.Errorf("decode response body: %w", err)
		}
	}
	return resp.Header, nil
}

// listedRepository is a repository of an organization's list of
// repositories.
type listedRepository struct {
	Name            string   `json:"name"`
	EnabledProducts []string `json:"enabled_products"`
}

type repositoriesPage struct {
	// A pointer, to tell an answer without the list from an empty page.
	Repositories *[]listedRepository `json:"repositories"`
}

// walkRepositories calls visit with each repository of the organization's
// list, by name, until it returns true or the list ends. The list leaves out
// the repositories Mergify does not know, and the archived ones. A list the
// walk cannot follow to its end fails it.
func (c *Client) walkRepositories(ctx context.Context, owner string, visit func(listedRepository) bool) error {
	path := "/orgs/" + url.PathEscape(owner) + "/repositories"
	query := url.Values{"per_page": {"100"}}
	for {
		var page repositoriesPage
		header, err := c.send(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &page)
		if IsNotFound(err) {
			return fmt.Errorf(
				"%w: Mergify does not list the repositories of %s. Either Mergify is not installed on %s, or this Mergify server "+
					"is older than this release of terraform-provider-mergify: upgrade Mergify, or use a release of the provider "+
					"that works with it (https://docs.mergify.com/enterprise/compatibility)",
				err, owner, owner,
			)
		}
		if err != nil {
			return err
		}
		if page.Repositories == nil {
			return fmt.Errorf("GET %s: Mergify's answer holds no list of repositories", path)
		}
		for _, r := range *page.Repositories {
			if visit(r) {
				return nil
			}
		}
		cursor, err := nextCursor(header)
		if err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
		if cursor == "" {
			return nil
		}
		if cursor == query.Get("cursor") {
			return fmt.Errorf("GET %s: the next page Mergify links to is the page it answered", path)
		}
		query.Set("cursor", cursor)
	}
}

// GetRepositoryProducts reads the repository's products from the
// organization's list of repositories: found is false when the list leaves it
// out. Not from the repository's own route, which refuses an application key
// a repository it does not know.
func (c *Client) GetRepositoryProducts(ctx context.Context, owner, repository string) (products []string, found bool, err error) {
	err = c.walkRepositories(ctx, owner, func(r listedRepository) bool {
		if strings.EqualFold(r.Name, repository) {
			products, found = r.EnabledProducts, true
		}
		return found
	})
	if err != nil {
		return nil, false, err
	}
	return products, found, nil
}

// nextCursor is the cursor of the answer's `next` link (RFC 8288), "" when it
// has none: the next page is asked of the provider's own endpoint, whatever
// host the link names.
func nextCursor(header http.Header) (string, error) {
	for _, field := range header.Values("Link") {
		for _, link := range strings.Split(field, ",") {
			target, params, _ := strings.Cut(link, ";")
			if !relIsNext(params) {
				continue
			}
			target = strings.Trim(strings.TrimSpace(target), "<>")
			if u, err := url.Parse(target); err == nil && u.Query().Get("cursor") != "" {
				return u.Query().Get("cursor"), nil
			}
			return "", fmt.Errorf("the next link Mergify answered names no cursor: %s", target)
		}
	}
	return "", nil
}

func relIsNext(params string) bool {
	for _, param := range strings.Split(params, ";") {
		name, value, _ := strings.Cut(param, "=")
		if strings.EqualFold(strings.TrimSpace(name), "rel") {
			return slices.ContainsFunc(strings.Fields(strings.Trim(strings.TrimSpace(value), `"`)), func(rel string) bool {
				return strings.EqualFold(rel, "next")
			})
		}
	}
	return false
}

type setProductsRequest struct {
	Products []string `json:"products"`
}

func (c *Client) SetRepositoryProducts(ctx context.Context, owner, repository string, products []string) error {
	if products == nil {
		products = []string{}
	}
	return c.do(ctx, http.MethodPut, "/products/"+owner+"/"+repository, setProductsRequest{Products: products}, nil)
}

type defaultProductsResponse struct {
	Products []string `json:"products"`
}

func (c *Client) GetDefaultProducts(ctx context.Context, owner string) ([]string, error) {
	var resp defaultProductsResponse
	if err := c.do(ctx, http.MethodGet, "/default_products/"+owner, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Products, nil
}

func (c *Client) SetDefaultProducts(ctx context.Context, owner string, products []string) error {
	if products == nil {
		products = []string{}
	}
	return c.do(ctx, http.MethodPut, "/default_products/"+owner, setProductsRequest{Products: products}, nil)
}

type SlackChannel struct {
	ID             string  `json:"id"`
	SlackChannel   string  `json:"slack_channel"`
	SlackTeamName  *string `json:"slack_team_name"`
	DisabledAt     *string `json:"disabled_at"`
	DisabledReason *string `json:"disabled_reason"`
	// Raw configurations keyed by the response field holding a product's
	// configurations, e.g. `merge_queue_configs`. Decoded on demand, so a
	// product this provider does not manage cannot break the listing.
	Configs map[string]json.RawMessage `json:"-"`
}

func (ch *SlackChannel) UnmarshalJSON(data []byte) error {
	type plain SlackChannel
	if err := json.Unmarshal(data, (*plain)(ch)); err != nil {
		return err
	}
	return json.Unmarshal(data, &ch.Configs)
}

// Notification returns the configuration `id` held in the `responseKey`
// field of the channel, or nil when there is none.
func (ch *SlackChannel) Notification(responseKey, id string) (*SlackNotification, error) {
	raw, ok := ch.Configs[responseKey]
	if !ok {
		return nil, nil
	}
	var configs []SlackNotification
	if err := json.Unmarshal(raw, &configs); err != nil {
		return nil, fmt.Errorf("decode %s: %w", responseKey, err)
	}
	for i := range configs {
		if strings.EqualFold(configs[i].ID, id) {
			return &configs[i], nil
		}
	}
	return nil, nil
}

// SlackNotification is a notification configuration of any product: the
// fields besides `id`, `repositories` and `events` that hold a list of
// strings are the product's filters, and which ones exist depends on the
// product.
type SlackNotification struct {
	ID           string
	Repositories []string
	// The merge queue events with the outcomes each one posts, which the API
	// always spells out.
	Events  []SlackNotificationEvent
	Filters map[string][]string
}

// SlackNotificationEvent is a merge queue event narrowed to some of its
// outcomes; empty outcomes in a request means every outcome.
type SlackNotificationEvent struct {
	Type     string   `json:"type"`
	Outcomes []string `json:"outcomes"`
}

func (n *SlackNotification) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	n.Filters = map[string][]string{}
	for key, raw := range fields {
		switch key {
		case "id":
			if err := json.Unmarshal(raw, &n.ID); err != nil {
				return fmt.Errorf("decode id: %w", err)
			}
		case "repositories":
			var repositories []struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &repositories); err != nil {
				return fmt.Errorf("decode repositories: %w", err)
			}
			n.Repositories = make([]string, 0, len(repositories))
			for _, r := range repositories {
				n.Repositories = append(n.Repositories, r.Name)
			}
		case "events":
			if err := json.Unmarshal(raw, &n.Events); err != nil {
				return fmt.Errorf("decode events: %w", err)
			}
		default:
			// Any other shape is a field the provider does not manage.
			var values []string
			if json.Unmarshal(raw, &values) == nil {
				n.Filters[key] = values
			}
		}
	}
	return nil
}

type SlackConfiguration struct {
	Channels []SlackChannel `json:"channels"`
	// The outcomes each merge queue event can have, keyed by event.
	MergeQueueEventPossibleOutcomes map[string][]string `json:"merge_queue_event_possible_outcomes"`
}

func slackPath(owner string, segments ...string) string {
	path := "/integrations/" + url.PathEscape(owner) + "/configuration/slack"
	for _, s := range segments {
		path += "/" + url.PathEscape(s)
	}
	return path
}

func (c *Client) GetSlackConfiguration(ctx context.Context, owner string) (*SlackConfiguration, error) {
	var resp SlackConfiguration
	if err := c.do(ctx, http.MethodGet, slackPath(owner), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SlackNotificationBody is the request body of a notification configuration:
// `repositories` plus the product's filters, each a list of strings, or the
// merge queue's `events`.
type SlackNotificationBody map[string]any

func (c *Client) CreateSlackNotification(ctx context.Context, owner, channelID, product string, body SlackNotificationBody) (*SlackNotification, error) {
	var resp SlackNotification
	if err := c.do(ctx, http.MethodPost, slackPath(owner, channelID, product), body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) UpdateSlackNotification(ctx context.Context, owner, channelID, product, id string, body SlackNotificationBody) error {
	return c.do(ctx, http.MethodPut, slackPath(owner, channelID, product, id), body, nil)
}

func (c *Client) DeleteSlackNotification(ctx context.Context, owner, channelID, product, id string) error {
	return c.do(ctx, http.MethodDelete, slackPath(owner, channelID, product, id), nil, nil)
}

// APIErrorCode returns the `error_code` and `detail` of a Mergify API error
// body, empty when err is not an API error or its body carries neither.
func APIErrorCode(err error) (code, detail string) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return "", ""
	}
	var body struct {
		ErrorCode string `json:"error_code"`
		Detail    string `json:"detail"`
	}
	if json.Unmarshal([]byte(apiErr.Body), &body) != nil {
		return "", ""
	}
	return body.ErrorCode, body.Detail
}

// MergeQueuePolicySettings is what a merge queue policy sets: a nil value is
// a setting the policy leaves alone.
type MergeQueuePolicySettings struct {
	BatchPullRequest *bool `json:"batch_pull_request,omitempty"`
}

// MergeQueuePolicySelection is what a merge queue policy's target selects,
// as Mergify answers it: the selection, and the deprecated patterns it
// makes. A request sends the selection, or the patterns when AsPatterns.
type MergeQueuePolicySelection struct {
	PolicySelection
	IncludePatterns []string `json:"include_patterns"`
	ExcludePatterns []string `json:"exclude_patterns"`
	AsPatterns      bool     `json:"-"`
}

func (s MergeQueuePolicySelection) MarshalJSON() ([]byte, error) {
	if s.AsPatterns {
		return json.Marshal(struct {
			IncludePatterns []string `json:"include_patterns"`
			ExcludePatterns []string `json:"exclude_patterns"`
		}{s.IncludePatterns, s.ExcludePatterns})
	}
	return json.Marshal(s.PolicySelection)
}

// MergeQueuePolicyTarget is what a policy applies to. Repositories is nil
// for a repository's policy, which applies to its own repository.
type MergeQueuePolicyTarget struct {
	Repositories *MergeQueuePolicySelection `json:"repositories,omitempty"`
	Branches     MergeQueuePolicySelection  `json:"branches"`
}

type MergeQueuePolicy struct {
	ID          string                   `json:"id,omitempty"`
	Name        string                   `json:"name"`
	Enforcement string                   `json:"enforcement"`
	Repository  *string                  `json:"repository,omitempty"`
	Target      MergeQueuePolicyTarget   `json:"target"`
	Settings    MergeQueuePolicySettings `json:"settings"`
}

// mergeQueuePolicyPatch is the body of a PATCH, which sends every field so
// that it replaces the policy: a setting sent as `null` is no longer set by
// it, where a POST leaves it out.
type mergeQueuePolicyPatch struct {
	Name        string                 `json:"name"`
	Enforcement string                 `json:"enforcement"`
	Target      MergeQueuePolicyTarget `json:"target"`
	Settings    struct {
		BatchPullRequest *bool `json:"batch_pull_request"`
	} `json:"settings"`
}

// MergeQueuePolicyScope names the organization, or the repository, holding
// merge queue policies: Repository is empty for the organization.
type MergeQueuePolicyScope struct {
	Owner      string
	Repository string
}

func (s MergeQueuePolicyScope) path(policyID string) string {
	path := "/orgs/" + url.PathEscape(s.Owner)
	if s.Repository != "" {
		path += "/repositories/" + url.PathEscape(s.Repository)
	}
	path += "/merge-queue/policies"
	if policyID != "" {
		path += "/" + url.PathEscape(policyID)
	}
	return path
}

func (c *Client) CreateMergeQueuePolicy(ctx context.Context, scope MergeQueuePolicyScope, policy MergeQueuePolicy) (*MergeQueuePolicy, error) {
	var resp MergeQueuePolicy
	if err := c.do(ctx, http.MethodPost, scope.path(""), policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) GetMergeQueuePolicy(ctx context.Context, scope MergeQueuePolicyScope, policyID string) (*MergeQueuePolicy, error) {
	var resp MergeQueuePolicy
	if err := c.do(ctx, http.MethodGet, scope.path(policyID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateMergeQueuePolicy replaces every field of the policy with policy's.
func (c *Client) UpdateMergeQueuePolicy(ctx context.Context, scope MergeQueuePolicyScope, policyID string, policy MergeQueuePolicy) (*MergeQueuePolicy, error) {
	patch := mergeQueuePolicyPatch{Name: policy.Name, Enforcement: policy.Enforcement, Target: policy.Target}
	patch.Settings.BatchPullRequest = policy.Settings.BatchPullRequest
	var resp MergeQueuePolicy
	if err := c.do(ctx, http.MethodPatch, scope.path(policyID), patch, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) DeleteMergeQueuePolicy(ctx context.Context, scope MergeQueuePolicyScope, policyID string) error {
	return c.do(ctx, http.MethodDelete, scope.path(policyID), nil, nil)
}

// MergeQueueSettingDecision is how a setting of a base branch was settled.
type MergeQueueSettingDecision struct {
	Rule      string   `json:"rule"`
	PolicyIDs []string `json:"policy_ids"`
}

// MergeQueueBranchSettings is what the merge queue of a base branch uses,
// how each value was settled, and the policies applying to the branch.
type MergeQueueBranchSettings struct {
	Branch   string `json:"branch"`
	Settings struct {
		BatchPullRequest bool `json:"batch_pull_request"`
	} `json:"settings"`
	Decisions struct {
		BatchPullRequest MergeQueueSettingDecision `json:"batch_pull_request"`
	} `json:"decisions"`
	Policies []MergeQueuePolicy `json:"policies"`
}

func (c *Client) GetMergeQueueBranchSettings(ctx context.Context, owner, repository, branch string) (*MergeQueueBranchSettings, error) {
	var resp MergeQueueBranchSettings
	path := "/orgs/" + url.PathEscape(owner) + "/repositories/" + url.PathEscape(repository) + "/merge-queue/branches/" + url.PathEscape(branch) + "/settings"
	if err := c.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// TrustPolicyLine is a line of a trust policy's conditions: the values it
// lists, or, nil, every value, which the API names `any`.
type TrustPolicyLine[T any] []T

func (l TrustPolicyLine[T]) MarshalJSON() ([]byte, error) {
	if l == nil {
		return json.Marshal("any")
	}
	return json.Marshal([]T(l))
}

func (l *TrustPolicyLine[T]) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return errors.New("a trust policy line is a list or `any`, got null")
	}
	var word string
	if json.Unmarshal(data, &word) == nil {
		if word != "any" {
			return fmt.Errorf("a trust policy line is a list or `any`, got %q", word)
		}
		*l = nil
		return nil
	}
	var listed []T
	if err := json.Unmarshal(data, &listed); err != nil {
		return err
	}
	*l = TrustPolicyLine[T](listed)
	return nil
}

// TrustPolicyRepositories is the repositories whose jobs a trust policy
// matches: IDs for the `only` and `all_except` modes, Visibilities for the
// `visibility` mode.
type TrustPolicyRepositories struct {
	Mode         string   `json:"mode"`
	IDs          []int64  `json:"ids,omitempty"`
	Visibilities []string `json:"visibilities,omitempty"`
}

// TrustPolicyWorkflow is a workflow file of the job's own repository, or,
// with a RepositoryID, a reusable workflow the job runs.
type TrustPolicyWorkflow struct {
	RepositoryID *int64  `json:"repository_id,omitempty"`
	Path         string  `json:"path"`
	Ref          *string `json:"ref,omitempty"`
}

// GitHubActionsConditions is what a trust policy matches of a GitHub Actions
// job, besides its repository.
type GitHubActionsConditions struct {
	Events       TrustPolicyLine[string]              `json:"events"`
	Workflows    TrustPolicyLine[TrustPolicyWorkflow] `json:"workflows"`
	Environments TrustPolicyLine[string]              `json:"environments"`
}

// TrustPolicy is an OIDC trust policy as the deprecated
// `/ci/{owner}/oidc/trust-policies` routes shape it, which hold only an
// active policy, on every base branch, of the repositories named by id, of a
// visibility, or all of them. The deprecated `repositories` attribute of
// `mergify_oidc_trust_policy` writes through them until Mergify removes them.
type TrustPolicy struct {
	ID           string                  `json:"id,omitempty"`
	Name         string                  `json:"name"`
	Provider     string                  `json:"provider"`
	Repositories TrustPolicyRepositories `json:"repositories"`
	Conditions   GitHubActionsConditions `json:"conditions"`
	Permissions  map[string]string       `json:"permissions"`
}

func trustPoliciesPath(owner, policyID string) string {
	path := "/ci/" + url.PathEscape(owner) + "/oidc/trust-policies"
	if policyID != "" {
		path += "/" + url.PathEscape(policyID)
	}
	return path
}

func (c *Client) CreateTrustPolicy(ctx context.Context, owner string, policy TrustPolicy) (*TrustPolicy, error) {
	var resp TrustPolicy
	if err := c.do(ctx, http.MethodPost, trustPoliciesPath(owner, ""), policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) GetTrustPolicy(ctx context.Context, owner, policyID string) (*TrustPolicy, error) {
	var resp TrustPolicy
	if err := c.do(ctx, http.MethodGet, trustPoliciesPath(owner, policyID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateTrustPolicy sets every field of the policy to policy's.
func (c *Client) UpdateTrustPolicy(ctx context.Context, owner, policyID string, policy TrustPolicy) (*TrustPolicy, error) {
	var resp TrustPolicy
	if err := c.do(ctx, http.MethodPatch, trustPoliciesPath(owner, policyID), policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// OIDCPolicyRepositories is what an OIDC trust policy's target selects of
// the organization's repositories: Visibilities, nil for any, narrows it.
type OIDCPolicyRepositories struct {
	PolicySelection
	Visibilities []string `json:"visibilities"`
}

// OIDCPolicyTarget is the repositories, and the base branches, whose jobs an
// OIDC trust policy matches.
type OIDCPolicyTarget struct {
	Repositories OIDCPolicyRepositories `json:"repositories"`
	Branches     PolicySelection        `json:"branches"`
}

// OIDCPolicySettings is what an OIDC trust policy matches of a job besides
// its target, for the CI of Provider, and what the job's token may do.
type OIDCPolicySettings struct {
	Provider    string                  `json:"provider"`
	Conditions  GitHubActionsConditions `json:"conditions"`
	Permissions map[string]string       `json:"permissions"`
}

// OIDCPolicy is an OIDC trust policy of an organization: which CI jobs get a
// Mergify OIDC CI token from their ID token, and what that token may do.
type OIDCPolicy struct {
	ID          string             `json:"id,omitempty"`
	Name        string             `json:"name"`
	Enforcement string             `json:"enforcement"`
	Target      OIDCPolicyTarget   `json:"target"`
	Settings    OIDCPolicySettings `json:"settings"`
}

func oidcPoliciesPath(owner, policyID string) string {
	path := "/orgs/" + url.PathEscape(owner) + "/oidc/policies"
	if policyID != "" {
		path += "/" + url.PathEscape(policyID)
	}
	return path
}

func (c *Client) CreateOIDCPolicy(ctx context.Context, owner string, policy OIDCPolicy) (*OIDCPolicy, error) {
	var resp OIDCPolicy
	if err := c.do(ctx, http.MethodPost, oidcPoliciesPath(owner, ""), policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) GetOIDCPolicy(ctx context.Context, owner, policyID string) (*OIDCPolicy, error) {
	var resp OIDCPolicy
	if err := c.do(ctx, http.MethodGet, oidcPoliciesPath(owner, policyID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateOIDCPolicy sets every field of the policy to policy's.
func (c *Client) UpdateOIDCPolicy(ctx context.Context, owner, policyID string, policy OIDCPolicy) (*OIDCPolicy, error) {
	var resp OIDCPolicy
	if err := c.do(ctx, http.MethodPatch, oidcPoliciesPath(owner, policyID), policy, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) DeleteOIDCPolicy(ctx context.Context, owner, policyID string) error {
	return c.do(ctx, http.MethodDelete, oidcPoliciesPath(owner, policyID), nil, nil)
}
