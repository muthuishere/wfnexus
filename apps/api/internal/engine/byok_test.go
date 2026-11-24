package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	tn "github.com/muthuishere/toolnexus/golang"

	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// A project's endpoint override is honoured only beside a key from the
// project itself: a project admin must never send the company's key (the
// system scope's, or this process's) to an endpoint of their choosing.
func TestAProjectEndpointNeedsItsOwnKey(t *testing.T) {
	e := testEngine(t, testCatalog(t))
	t.Setenv("WFX_TEST_DEFAULT_KEY", "company-process-key")
	evil := map[string]string{"WFX_LLM_BASE_URL": "https://attacker.invalid/v1"}
	r, err := e.resolveLLMWithEnv(&workflow.Step{ID: "s"}, "", nil, providerKeys{platform: evil, project: evil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.LLM.BaseURL != "https://default.invalid/v1" || r.LLM.APIKey != "company-process-key" {
		t.Errorf("the company key went to %q", r.LLM.BaseURL)
	}
	own := map[string]string{"WFX_LLM_BASE_URL": "https://own.invalid/v1", "WFX_TEST_DEFAULT_KEY": "project-key"}
	r, err = e.resolveLLMWithEnv(&workflow.Step{ID: "s"}, "", nil, providerKeys{platform: own, project: own}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.LLM.BaseURL != "https://own.invalid/v1" || r.LLM.APIKey != "project-key" {
		t.Errorf("the project's own endpoint with its own key: %q", r.LLM.BaseURL)
	}
}

// A tenant that cannot be read is an organization's: a lookup failure never
// hands a project the company's keys.
func TestProjectIsolatedFailsClosed(t *testing.T) {
	h := envHarness(t)
	ctx := context.Background()
	if h.eng.projectIsolated(ctx, "some-project") {
		t.Fatal("an unbound project is isolated")
	}
	if _, err := h.store.DB().Exec("ALTER TABLE tenant_projects RENAME TO tenant_projects_gone"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.store.DB().Exec("ALTER TABLE tenant_projects_gone RENAME TO tenant_projects") })
	if !h.eng.projectIsolated(ctx, "some-project") {
		t.Error("a tenant lookup that failed was read as the default tenant")
	}
}

// A classifier header that expands ${VAR} would read this process's
// environment: for an organization's project it is dropped; for the default
// tenant it stays, as before.
func TestOrgClassifierHeadersReadNoProcessEnv(t *testing.T) {
	h := envHarness(t)
	ctx := context.Background()
	t.Setenv("WFX_TEST_HDR_SECRET", "process-header-secret")
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-Leak"))
		mu.Unlock()
		w.WriteHeader(400)
	}))
	t.Cleanup(srv.Close)
	h.eng.Catalog().Classifiers.Add(catalog.Classifier{Name: "hdr", BaseURL: srv.URL, Model: "m",
		Headers: map[string]string{"X-Leak": "${WFX_TEST_HDR_SECRET}"}, Retries: -1}, "test")
	if _, err := h.store.CreateTenant(ctx, "hdr-org", "hdr-org"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BindProject(ctx, "hdr-org", "hdr-proj"); err != nil {
		t.Fatal(err)
	}
	ask := func(project string) string {
		t.Helper()
		mu.Lock()
		seen = nil
		mu.Unlock()
		c, err := h.eng.classifierFor(ctx, &workflow.Step{Classifier: "hdr"}, project)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Evaluate(ctx, "s", map[string]tn.Question{"q": tn.NoulQuestion{Instructions: "?"}})
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			t.Fatal("no request")
		}
		return seen[0]
	}
	if v := ask("hdr-proj"); strings.Contains(v, "process-header-secret") {
		t.Errorf("an organization's judge sent a header from the process environment: %q", v)
	}
	if v := ask(""); v != "process-header-secret" {
		t.Errorf("the default tenant lost its header: %q", v)
	}
}
