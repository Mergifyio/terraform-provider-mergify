package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// fakeProductsAPI mimics the product routes of the Mergify API for the
// organization `acme`, whose one repository is `engine`.
type fakeProductsAPI struct {
	mu       sync.Mutex
	engine   []string
	defaults []string
}

func newFakeProductsAPI(t *testing.T) (*fakeProductsAPI, *httptest.Server) {
	api := &fakeProductsAPI{engine: []string{}, defaults: []string{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return api, srv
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
	case "GET /repos/acme":
		writeJSON(w, http.StatusOK, map[string]any{
			"repositories": []map[string]any{{"name": "engine", "enabled_products": a.engine}},
		})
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
