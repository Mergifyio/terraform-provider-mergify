package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// fakeProductsAPI mimics the product routes of the Mergify API for the
// organization `acme`, whose repositories are `docs`, and `engine` until it
// is gone.
type fakeProductsAPI struct {
	mu       sync.Mutex
	engine   []string
	gone     bool
	defaults []string
}

func newFakeProductsAPI(t *testing.T) (*fakeProductsAPI, *httptest.Server) {
	api := &fakeProductsAPI{engine: []string{}, defaults: []string{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *fakeProductsAPI) set(update func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	update()
}

func (a *fakeProductsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	set := func(products *[]string) {
		var body setProductsRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Products == nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": "products is required"})
			return
		}
		*products = body.Products
		w.WriteHeader(http.StatusNoContent)
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /orgs/acme/repositories":
		if r.URL.Query().Get("per_page") != "100" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": "per_page: want the largest page, 100"})
			return
		}
		// One repository a page, so that reaching `engine` takes the next
		// link, which names another host than the endpoint.
		repositories := []map[string]any{{"name": "docs", "enabled_products": []string{}}}
		if !a.gone {
			repositories = append(repositories, map[string]any{"name": "engine", "enabled_products": a.engine})
		}
		i, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		if i+1 < len(repositories) {
			w.Header().Set("Link", fmt.Sprintf(`<https://elsewhere.example/v1/orgs/acme/repositories?cursor=%d&per_page=100>; rel="next"`, i+1))
		}
		writeJSON(w, http.StatusOK, map[string]any{"repositories": repositories[i : i+1]})
	case "PUT /products/acme/engine":
		set(&a.engine)
	case "GET /default_products/acme":
		writeJSON(w, http.StatusOK, map[string]any{"products": a.defaults})
	case "PUT /default_products/acme":
		set(&a.defaults)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not Found"})
	}
}

func checkProducts(api *fakeProductsAPI, products *[]string, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		api.mu.Lock()
		defer api.mu.Unlock()
		if got := sorted(*products); !slices.Equal(got, sorted(want)) {
			return fmt.Errorf("products: got %v, want %v", got, want)
		}
		return nil
	}
}

func repositoryProductsConfig(srv *httptest.Server, products string) string {
	return providerConfig(srv) + fmt.Sprintf(`
resource "mergify_repository_products" "test" {
  owner      = "acme"
  repository = "engine"
  products   = %s
}
`, products)
}

func TestRepositoryProducts(t *testing.T) {
	api, srv := newFakeProductsAPI(t)
	name := "mergify_repository_products.test"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkProducts(api, &api.engine),
		Steps: []resource.TestStep{
			{
				Config: repositoryProductsConfig(srv, `["merge_queue", "ci_insights"]`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "id", "acme/engine"),
					checkProducts(api, &api.engine, "merge_queue", "ci_insights"),
				),
			},
			{
				Config: repositoryProductsConfig(srv, `["merge_queue"]`),
				Check:  checkProducts(api, &api.engine, "merge_queue"),
			},
			{
				ResourceName:      name,
				ImportState:       true,
				ImportStateId:     "acme/engine",
				ImportStateVerify: true,
			},
			{
				// Mergify no longer knows the repository: its products are
				// planned to be set again.
				PreConfig:          func() { api.set(func() { api.gone = true }) },
				Config:             repositoryProductsConfig(srv, `["merge_queue"]`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionCreate),
					},
				},
			},
			{
				PreConfig: func() { api.set(func() { api.gone = false }) },
				Config:    repositoryProductsConfig(srv, `["merge_queue"]`),
			},
		},
	})
}

func organizationDefaultProductsConfig(srv *httptest.Server, products string) string {
	return providerConfig(srv) + fmt.Sprintf(`
resource "mergify_organization_default_products" "test" {
  organization = "acme"
  products     = %s
}
`, products)
}

func TestOrganizationDefaultProducts(t *testing.T) {
	api, srv := newFakeProductsAPI(t)
	name := "mergify_organization_default_products.test"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories(),
		CheckDestroy:             checkProducts(api, &api.defaults),
		Steps: []resource.TestStep{
			{
				Config: organizationDefaultProductsConfig(srv, `["merge_queue", "workflow_automation"]`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(name, "id", "acme"),
					checkProducts(api, &api.defaults, "merge_queue", "workflow_automation"),
				),
			},
			{
				Config: organizationDefaultProductsConfig(srv, `["ci_insights"]`),
				Check:  checkProducts(api, &api.defaults, "ci_insights"),
			},
			{
				ResourceName:      name,
				ImportState:       true,
				ImportStateId:     "acme",
				ImportStateVerify: true,
			},
		},
	})
}

func TestNextCursorReadsTheNextLink(t *testing.T) {
	for _, tc := range []struct {
		links []string
		want  string
	}{
		{[]string{`<https://api.mergify.com/v1/orgs/acme/repositories?cursor=abc&per_page=100>; rel="next"`}, "abc"},
		{[]string{`<https://x/?cursor=p>; rel="prev",<https://x/?cursor=n%3D>; rel="next"`}, "n="},
		{[]string{`<https://x/?cursor=n>; REL = next`}, "n"},
		{[]string{`<https://x/style.css>; rel=preload`, `<https://x/?cursor=n>; rel="next"`}, "n"},
		{[]string{`<https://x/?cursor=p>; rel="prev"`}, ""},
		{nil, ""},
	} {
		header := http.Header{"Link": tc.links}
		if got, err := nextCursor(header); err != nil || got != tc.want {
			t.Errorf("nextCursor(%q): got %q, %v; want %q", tc.links, got, err, tc.want)
		}
	}
	if _, err := nextCursor(http.Header{"Link": {`<https://x/?per_page=100>; rel="next"`}}); err == nil {
		t.Error("a next link naming no cursor: got no error")
	}
}

// A read that cannot walk the whole list fails, rather than reading the
// repository as gone.
func TestRepositoryProductsReadFailsWhenTheListCannotBeWalked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page2 func(w http.ResponseWriter)
		want  string
	}{
		{"a refused second page", func(w http.ResponseWriter) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "boom"})
		}, "500"},
		{"a second page linking to itself", func(w http.ResponseWriter) {
			w.Header().Set("Link", `<https://x/?cursor=2&per_page=100>; rel="next"`)
			writeJSON(w, http.StatusOK, map[string]any{"repositories": []any{}})
		}, "the page it answered"},
		{"a second page without the list", func(w http.ResponseWriter) {
			writeJSON(w, http.StatusOK, map[string]any{})
		}, "holds no list of repositories"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("cursor") == "" {
					w.Header().Set("Link", `<https://x/?cursor=2&per_page=100>; rel="next"`)
					writeJSON(w, http.StatusOK, map[string]any{"repositories": []any{}})
					return
				}
				tc.page2(w)
			}))
			t.Cleanup(srv.Close)

			_, found, err := NewClient(srv.URL, "test-token", "test").GetRepositoryProducts(context.Background(), "acme", "engine")
			if err == nil || found || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got found=%v, %v; want an error saying %q", found, err, tc.want)
			}
		})
	}
}

func TestRepositoryProductsReadSaysWhatToDoOnAServerWithoutTheList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not Found"})
	}))
	t.Cleanup(srv.Close)

	_, _, err := NewClient(srv.URL, "test-token", "test").GetRepositoryProducts(context.Background(), "acme", "engine")
	if err == nil || !IsNotFound(err) || !strings.Contains(err.Error(), "upgrade Mergify, or use a release of the provider") {
		t.Errorf("got %v", err)
	}
}
