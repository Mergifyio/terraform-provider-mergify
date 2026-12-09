package provider

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The API contract the provider pins (AGENTS.md, "The API contract").
//
//go:embed contract/api.json
var contractDocument []byte

var contractMethods = []string{"get", "put", "post", "delete", "patch"}

type contractOperation struct {
	name     string
	method   string
	segments []string
}

func (o contractOperation) parameters() int {
	return len(slices.DeleteFunc(slices.Clone(o.segments), func(segment string) bool { return !strings.HasPrefix(segment, "{") }))
}

func (o contractOperation) matches(method string, segments []string) bool {
	if method != o.method || len(segments) != len(o.segments) {
		return false
	}
	for i, segment := range o.segments {
		parameter := strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}")
		if (parameter && segments[i] == "") || (!parameter && segments[i] != segment) {
			return false
		}
	}
	return true
}

// contractCheck is the tests' transport: it fails a request to an operation
// the contract lacks, and records the operations called.
type contractCheck struct {
	next       http.RoundTripper
	operations []contractOperation
	mu         sync.Mutex
	called     map[string]bool
}

func newContractCheck(document []byte, next http.RoundTripper) (*contractCheck, error) {
	var contract struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(document, &contract); err != nil {
		return nil, fmt.Errorf("contract/api.json: %w", err)
	}
	check := &contractCheck{next: next, called: map[string]bool{}}
	for path, item := range contract.Paths {
		for method := range item {
			if slices.Contains(contractMethods, method) {
				check.operations = append(check.operations, contractOperation{
					name:     strings.ToUpper(method) + " " + path,
					method:   strings.ToUpper(method),
					segments: strings.Split(strings.TrimPrefix(path, "/"), "/"),
				})
			}
		}
	}
	// A request matching several operations is the one naming the most of its path.
	slices.SortFunc(check.operations, func(a, b contractOperation) int {
		return cmp.Or(cmp.Compare(a.parameters(), b.parameters()), strings.Compare(a.name, b.name))
	})
	return check, nil
}

func (c *contractCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	segments := strings.Split(strings.TrimPrefix(req.URL.EscapedPath(), "/"), "/")
	i := slices.IndexFunc(c.operations, func(o contractOperation) bool { return o.matches(req.Method, segments) })
	if i < 0 {
		return nil, fmt.Errorf(
			"%s %s is no operation of the API contract the provider pins: list it in"+
				" internal/provider/contract/api.provenance.toml, then copy again with tools/pin-api-contract",
			req.Method, req.URL.Path,
		)
	}
	c.mu.Lock()
	c.called[c.operations[i].name] = true
	c.mu.Unlock()
	return c.next.RoundTrip(req)
}

func (c *contractCheck) uncalled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for _, operation := range c.operations {
		if !c.called[operation.name] {
			names = append(names, operation.name)
		}
	}
	slices.Sort(names)
	return names
}

// wholeSuite reports whether every test ran, the only run that can tell an
// operation no test calls.
func wholeSuite() bool {
	for _, name := range []string{"test.run", "test.skip", "test.list"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return false
		}
	}
	return !testing.Short()
}

func TestMain(m *testing.M) {
	check, err := newContractCheck(contractDocument, http.DefaultTransport)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	transport = check
	code := m.Run()
	if uncalled := check.uncalled(); code == 0 && wholeSuite() && len(uncalled) > 0 {
		fmt.Fprintf(os.Stderr, "no test calls these operations of contract/api.json: test them, or drop them from api.provenance.toml and copy again with tools/pin-api-contract\n  %s\n", strings.Join(uncalled, "\n  "))
		code = 1
	}
	os.Exit(code)
}

// answering is a transport answering every request with its status.
type answering int

func (status answering) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(status), Body: http.NoBody}, nil
}

func TestContractCheckFailsARequestOutsideTheContract(t *testing.T) {
	check, err := newContractCheck(contractDocument, answering(http.StatusOK))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		sent         bool
	}{
		{http.MethodGet, "/orgs/acme/repositories", true},
		{http.MethodPut, "/integrations/acme/configuration/slack/c%2F1/merge_queue_notification/n1", true},
		{http.MethodPost, "/orgs/acme/repositories", false},
		{http.MethodGet, "/orgs/acme/repositories/engine", false},
		{http.MethodGet, "/orgs//repositories", false},
		{http.MethodGet, "/repos/acme", false},
	} {
		req, err := http.NewRequest(tc.method, "http://127.0.0.1:1"+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := check.RoundTrip(req); (err == nil) != tc.sent {
			t.Errorf("%s %s: sent = %v, want %v (%v)", tc.method, tc.path, err == nil, tc.sent, err)
		}
	}
}

func TestContractCheckCreditsTheOperationNamingTheMostOfThePath(t *testing.T) {
	document := []byte(`{"paths": {"/policies/{policy_id}": {"get": {}}, "/policies/defaults": {"get": {}}}}`)
	// Map order differs from one build of the operations to the next.
	for range 20 {
		check, err := newContractCheck(document, answering(http.StatusOK))
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/policies/defaults", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := check.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		if got := check.uncalled(); !slices.Equal(got, []string{"GET /policies/{policy_id}"}) {
			t.Fatalf("uncalled: got %v, want the parameterized operation only", got)
		}
	}
}
