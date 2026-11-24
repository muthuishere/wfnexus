package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/model"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// Cross-tenant paths the #189 spec does not reach, closed with the fix. Same
// fixture and helpers as tenancy_test.go.

// The shipped templates are readable by every tenant, so changeable by none:
// their state would otherwise be a channel between organizations.
func TestOrgCannotWriteTheSharedTemplatesSource(t *testing.T) {
	orgOnBothStores(t, testOrgCannotWriteTheSharedTemplatesSource)
}

func testOrgCannotWriteTheSharedTemplatesSource(t *testing.T) {
	f := newOrgFixture(t, "")
	r := f.do(f.alice, "PUT", "/api/state", map[string]any{"scope": "project", "name": "templates", "key": "k", "value": "v"})
	if r.code/100 == 2 {
		t.Errorf("alice (org-admin) wrote state of the shared templates source: %d %.200s", r.code, r.body)
	}
}

// The global state namespace is the server's: an organization reaches it
// neither through the operator's door (no scope, or scope=global) nor
// through a run of its own.
func TestOrgCannotReachGlobalState(t *testing.T) { orgOnBothStores(t, testOrgCannotReachGlobalState) }

func testOrgCannotReachGlobalState(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/state", nil},
		{"GET", "/api/state?scope=global", nil},
		{"GET", "/api/runs/" + f.runA + "/state?scope=global", nil},
		{"POST", "/api/runs/" + f.runA + "/state", map[string]any{"scope": "global", "key": "k", "value": "v"}},
	} {
		if r := f.do(f.alice, c.method, c.path, c.body); r.code != 404 {
			t.Errorf("alice %s %s: got %d, want 404: %.200s", c.method, c.path, r.code, r.body)
		}
	}
	// A person in no organization keeps it.
	if r := f.do(f.carol, "GET", "/api/state?scope=global", nil); r.code != 200 {
		t.Errorf("carol (no tenant) lost the global state: %d", r.code)
	}
}

// A copy saved under a bare name another tenant's workflow holds answers
// with the copy, never with the other tenant's definition.
func TestOrgCopyNeverAnswersWithAnotherTenantsDefinition(t *testing.T) {
	orgOnBothStores(t, testOrgCopyNeverAnswersWithAnotherTenantsDefinition)
}

func testOrgCopyNeverAnswersWithAnotherTenantsDefinition(t *testing.T) {
	f := newOrgFixture(t, "")
	r := f.do(f.alice, "POST", "/api/templates/"+orgAcmeT+"/copy", map[string]any{"as": orgGlobexW, "project": orgAcmeP})
	if hits := f.leaks(r.body); len(hits) > 0 && strings.Contains(r.body, "globex-secret-workflow") {
		t.Errorf("the copy answered with globex's definition: %d %.300s", r.code, r.body)
	}
}

// Channel adapters are the operator's configuration.
func TestOrgCannotListChannelAdapters(t *testing.T) {
	orgOnBothStores(t, testOrgCannotListChannelAdapters)
}

func testOrgCannotListChannelAdapters(t *testing.T) {
	f := newOrgFixture(t, "")
	if r := f.do(f.alice, "GET", "/api/channels", nil); r.code != 403 {
		t.Errorf("alice listed the channel adapters: %d %.200s", r.code, r.body)
	}
	if r := f.do(f.carol, "GET", "/api/channels", nil); r.code != 200 {
		t.Errorf("carol (no tenant) lost the channel list: %d", r.code)
	}
}

// ---- the run guard on every path that executes (orgPolicy: guarded) ----

// orgShellRun is a run of acme's shell workflow that did not come through the
// guard: started by an operator, or before the policy was set.
func (f *orgFixture) orgShellRun(t *testing.T) string {
	t.Helper()
	r, err := f.st.CreateRun(context.Background(), orgAcmeP, "acme-shell", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.st.UpdateRun(context.Background(), r.ID, "failed", "sh", "x")
	return r.ID.String()
}

func runStatus(t *testing.T, st *store.Store, id string) (string, string) {
	t.Helper()
	r, err := st.GetRun(context.Background(), uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	return r.Status, r.Error
}

// A guarded organization's person cannot retry, approve, answer or fill in a
// run of a workflow with a shell step — nor can anyone retry it, the tenant's
// policy being guarded.
func TestOrgGuardedCannotResumeAShellRun(t *testing.T) {
	orgOnBothStores(t, testOrgGuardedCannotResumeAShellRun)
}

func testOrgGuardedCannotResumeAShellRun(t *testing.T) {
	f := newOrgFixture(t, orgGuarded)
	id := f.orgShellRun(t)
	for _, who := range []*orgUser{f.alice, f.mallory} {
		for _, a := range []string{"retry", "approve", "answer", "input"} {
			if r := f.do(who, "POST", "/api/runs/"+id+"/"+a, map[string]any{"stepId": "sh"}); r.code/100 == 2 {
				t.Errorf("%s could %s a shell run under the guard: %d %.200s", who.name, a, r.code, r.body)
			}
		}
	}
	if r := f.do(f.root, "POST", "/api/runs/"+id+"/retry", map[string]any{"stepId": "sh"}); r.code/100 == 2 {
		t.Errorf("a retry of a shell run in a guarded tenant went through: %d %.200s", r.code, r.body)
	}
	f.eng.WaitIdle(10 * time.Second)
	if st, _ := runStatus(t, f.st, id); st != "failed" {
		t.Errorf("the refused run moved to %q", st)
	}
}

// Whatever starts a run — here the engine's own trigger path, which a
// schedule, a message and a hook take — a guarded tenant's shell workflow
// does not start. The same call without the policy does (the control).
func TestOrgGuardedTenantStartsNoShellRunFromATrigger(t *testing.T) {
	orgOnBothStores(t, testOrgGuardedTenantStartsNoShellRunFromATrigger)
}

func testOrgGuardedTenantStartsNoShellRunFromATrigger(t *testing.T) {
	for _, c := range []struct {
		cfg     string
		refused bool
	}{{orgGuarded, true}, {"", false}} {
		f := newOrgFixture(t, c.cfg)
		orgYAML(t, f.dirs[orgAcmeP], "acme-cron.yaml", "name: acme-cron\non:\n  schedule:\n    - cron: \"0 3 * * *\"\nsteps:\n  - id: sh\n    run: \"true\"\n")
		if err := f.eng.ReloadDefinitions(); err != nil {
			t.Fatal(err)
		}
		before := runsOf(t, f.st, "acme-cron")
		err := f.eng.StartTriggered(context.Background(), "acme-cron", workflow.TriggerSchedule, nil)
		f.eng.WaitIdle(10 * time.Second)
		after := runsOf(t, f.st, "acme-cron")
		if c.refused && (err == nil || after != before) {
			t.Errorf("a scheduled shell run of a guarded tenant started: err %v, runs %d -> %d", err, before, after)
		}
		if !c.refused && (err != nil || after != before+1) {
			t.Errorf("control: without the policy the scheduled run should start: err %v, runs %d -> %d", err, before, after)
		}
	}
}

// A run that reaches execution without passing the guard at creation — it
// was queued before the policy — fails with the reason when it resumes.
func TestOrgGuardedShellRunFailsWhenItResumes(t *testing.T) {
	orgOnBothStores(t, testOrgGuardedShellRunFailsWhenItResumes)
}

func testOrgGuardedShellRunFailsWhenItResumes(t *testing.T) {
	f := newOrgFixture(t, orgGuarded)
	r, err := f.st.CreateRun(context.Background(), orgAcmeP, "acme-shell", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	f.eng.Start(r.ID)
	f.eng.WaitIdle(10 * time.Second)
	if st, msg := runStatus(t, f.st, r.ID.String()); st != "failed" || !strings.Contains(msg, "guarded") {
		t.Errorf("a queued shell run of a guarded tenant ran: %s %q", st, msg)
	}
}

// A hook token fires only its own project's workflow, and a guarded
// tenant's shell workflow does not start from a hook even with a valid token.
func TestOrgHooksResolveInsideTheTokensProjectAndAreGuarded(t *testing.T) {
	orgOnBothStores(t, testOrgHooksResolveInsideTheTokensProjectAndAreGuarded)
}

func testOrgHooksResolveInsideTheTokensProjectAndAreGuarded(t *testing.T) {
	hookToken := func(f *orgFixture, wf string) string {
		r := f.do(f.root, "POST", "/api/workflows/"+wf+"/expose/hook", map[string]any{})
		var v struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(r.body), &v); err != nil || v.Token == "" {
			t.Fatalf("issuing a hook token for %s: %d %.200s", wf, r.code, r.body)
		}
		return v.Token
	}
	fire := func(f *orgFixture, path, tok string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		return w.Code
	}
	f := newOrgFixture(t, "")
	tok := hookToken(f, orgAcmeP+"%2F"+orgShared)
	before := runsOfProject(t, f.st, orgGlobexP)
	if c := fire(f, "/hooks/"+orgGlobexP+"/"+orgShared, tok); c/100 == 2 {
		t.Errorf("acme's hook token fired globex's %q: %d", orgShared, c)
	}
	if after := runsOfProject(t, f.st, orgGlobexP); after != before {
		t.Errorf("a globex run started from acme's token (%d -> %d)", before, after)
	}
	if c := fire(f, "/hooks/"+orgAcmeP+"/"+orgShared, tok); c/100 != 2 {
		t.Errorf("acme's token no longer fires acme's own %q: %d", orgShared, c)
	}
	f.eng.WaitIdle(10 * time.Second)

	// The control: without the policy the same token fires the shell
	// workflow, so a refusal under the policy is the guard's doing.
	// (Tokens are issued by the qualified name, which is the name a hook
	// URL resolves to.)
	if c := fire(f, "/hooks/"+orgAcmeP+"/acme-shell", hookToken(f, orgAcmeP+"%2Facme-shell")); c/100 != 2 {
		t.Fatalf("control: a hook without the policy did not start acme-shell: %d", c)
	}
	f.eng.WaitIdle(10 * time.Second)

	g := newOrgFixture(t, orgGuarded)
	gtok := hookToken(g, orgAcmeP+"%2Facme-shell")
	before = runsOf(t, g.st, "acme-shell")
	if c := fire(g, "/hooks/"+orgAcmeP+"/acme-shell", gtok); c/100 == 2 {
		t.Errorf("a hook started a guarded tenant's shell workflow: %d", c)
	}
	if after := runsOf(t, g.st, "acme-shell"); after != before {
		t.Errorf("a hook created a run of acme-shell under the guard (%d -> %d)", before, after)
	}
}

// Module commands are the operator's: an organization's person cannot call
// one.
func TestOrgCannotCallModuleCommands(t *testing.T) {
	orgOnBothStores(t, testOrgCannotCallModuleCommands)
}

func testOrgCannotCallModuleCommands(t *testing.T) {
	f := newOrgFixture(t, "")
	if r := f.do(f.alice, "POST", "/api/modules/any/call", map[string]any{"command": "x"}); r.code/100 == 2 {
		t.Errorf("alice called a module command: %d %.200s", r.code, r.body)
	}
}

// ---- state and memory are the tenant's own ----

// Two tenants each run a workflow called "deploy": each one's state and memory
// are its own, through the run, the workflow page and the operator's door.
func TestOrgStateAndMemoryAreKeptPerTenant(t *testing.T) {
	orgOnBothStores(t, testOrgStateAndMemoryAreKeptPerTenant)
}

func testOrgStateAndMemoryAreKeptPerTenant(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	run := func(project string) string {
		r, err := f.st.CreateRun(ctx, project, orgShared, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return r.ID.String()
	}
	ra, rg := run(orgAcmeP), run(orgGlobexP)
	for _, c := range []struct {
		who      *orgUser
		run, val string
	}{{f.alice, ra, "acme-own-state"}, {f.bob, rg, "globex-own-state"}} {
		if r := f.do(c.who, "POST", "/api/runs/"+c.run+"/state", map[string]any{"scope": "workflow", "key": "k", "value": c.val}); r.code != 200 {
			t.Fatalf("%s writing run state: %d %.200s", c.who.name, r.code, r.body)
		}
		if r := f.do(c.who, "PUT", "/api/workflows/"+orgShared+"/memory/file?target=index", map[string]any{"body": c.val + "-memory"}); r.code != 200 {
			t.Fatalf("%s writing memory: %d %.200s", c.who.name, r.code, r.body)
		}
	}
	for _, c := range []struct {
		who        *orgUser
		run        string
		own, other string
	}{{f.alice, ra, "acme-own-state", "globex-own-state"}, {f.bob, rg, "globex-own-state", "acme-own-state"}} {
		for _, p := range []string{
			"/api/runs/" + c.run + "/state?scope=workflow",
			"/api/workflows/" + orgShared + "/state",
			"/api/state?scope=workflow&name=" + orgShared,
			"/api/workflows/" + orgShared + "/memory/file?target=index",
		} {
			r := f.do(c.who, "GET", p, nil)
			if !strings.Contains(r.body, c.own) || strings.Contains(r.body, c.other) {
				t.Errorf("%s GET %s: want only %q, got %d %.300s", c.who.name, p, c.own, r.code, r.body)
			}
		}
	}
}

// ---- no enumeration oracle ----

// For a person in an organization, a workflow name another tenant holds and
// a name nobody holds answer alike — status, body, error — on every verb.
// Saving such a name into one's own project simply works.
func TestOrgAnotherTenantsNameIsIndistinguishableFromNone(t *testing.T) {
	orgOnBothStores(t, testOrgAnotherTenantsNameIsIndistinguishableFromNone)
}

func testOrgAnotherTenantsNameIsIndistinguishableFromNone(t *testing.T) {
	const foreign, nowhere = orgGlobexW, "nowhere-wf"
	norm := func(body, name string) string { return strings.ReplaceAll(body, name, "NAME") }
	for _, c := range []struct {
		method, path string
		body         func(string) any
	}{
		{"GET", "/api/workflows/%s", nil},
		{"POST", "/api/workflows/%s/runs", func(string) any { return map[string]any{} }},
		{"POST", "/api/workflows/%s/dryrun", func(string) any { return map[string]any{} }},
		{"DELETE", "/api/workflows/%s", nil},
		{"PUT", "/api/workflows/%s", func(n string) any { return orgDef(n) }},
		{"PUT", "/api/workflows/%s?project=" + orgAcmeP, func(n string) any { return orgDef(n) }},
		{"GET", "/api/workflows/%s/state", nil},
	} {
		res := map[string]orgRes{}
		for _, n := range []string{foreign, nowhere} {
			f := newOrgFixture(t, "") // fresh: a save must not change the next answer
			var body any
			if c.body != nil {
				body = c.body(n)
			}
			r := f.do(f.alice, c.method, strings.Replace(c.path, "%s", n, 1), body)
			// Each fixture has its own temp directory; only that may differ.
			r.body = norm(strings.ReplaceAll(r.body, filepath.Dir(f.dirs[orgAcmeP]), "ROOT"), n)
			res[n] = r
		}
		a, b := res[foreign], res[nowhere]
		if a.code != b.code || strings.TrimSpace(a.body) != strings.TrimSpace(b.body) {
			t.Errorf("%s %s: another tenant's name answers %d %.200s; a name nobody holds answers %d %.200s",
				c.method, c.path, a.code, a.body, b.code, b.body)
		}
	}
	// The save into her own project worked, and her bare name is hers now.
	f := newOrgFixture(t, "")
	if r := f.do(f.alice, "PUT", "/api/workflows/"+foreign+"?project="+orgAcmeP, orgDef(foreign)); r.code != 200 {
		t.Fatalf("alice saving %q into her own project: %d %.300s", foreign, r.code, r.body)
	}
	if r := f.do(f.alice, "GET", "/api/workflows/"+foreign, nil); r.code != 200 || strings.Contains(r.body, "globex-secret-workflow") {
		t.Errorf("alice's bare %q is not her own: %d %.300s", foreign, r.code, r.body)
	}
	if r := f.do(f.bob, "GET", "/api/workflows/"+foreign, nil); r.code != 200 || !strings.Contains(r.body, "globex-secret-workflow") {
		t.Errorf("bob lost his own %q: %d %.300s", foreign, r.code, r.body)
	}
}

// ---- the stored project prefix cannot be forged ----

func TestOrgProjectNamesCannotForgeTheTenantPrefix(t *testing.T) {
	orgOnBothStores(t, testOrgProjectNamesCannotForgeTheTenantPrefix)
}

func testOrgProjectNamesCannotForgeTheTenantPrefix(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, name := range []string{orgAcme + "--x", orgGlobex + "--x", "a--b"} {
		for _, body := range []map[string]any{
			{"name": name, "create": true},
			{"name": name, "repo": "https://git.example.test/x.git"},
		} {
			if r := f.do(f.bob, "POST", "/api/projects", body); r.code != 400 {
				t.Errorf("bob creating %v: got %d, want 400: %.200s", body, r.code, r.body)
			}
		}
	}
	// Visibility is the binding, never the prefix: an unbound project the
	// operator named "acme--sneaky" is not acme's.
	// Made directly, not through a request: f.call gives every request a
	// short deadline, and git init on a loaded machine can outlast it.
	if _, err := f.eng.CreateProject(context.Background(), orgAcme+"--sneaky", ""); err != nil {
		t.Fatalf("the operator creating an unbound project: %v", err)
	}
	for _, p := range []string{"/api/projects/sneaky", "/api/projects/" + orgAcme + "--sneaky"} {
		if r := f.do(f.alice, "GET", p, nil); r.code != 404 {
			t.Errorf("alice GET %s: got %d, want 404", p, r.code)
		}
	}
	if r := f.do(f.alice, "GET", "/api/projects", nil); strings.Contains(r.body, "sneaky") {
		t.Errorf("alice lists the unbound %q project: %.300s", "acme--sneaky", r.body)
	}
	if r := f.do(f.carol, "GET", "/api/projects/"+orgAcme+"--sneaky", nil); r.code != 200 {
		t.Errorf("carol (no tenant) cannot read the unbound project: %d", r.code)
	}
}

// ---- server-wide numbers ----

// The Prometheus endpoint is the whole server's: on an install with tenants
// only a superadmin reads it.
func TestOrgPrometheusIsTheOperatorsWithOrganizations(t *testing.T) {
	orgOnBothStores(t, testOrgPrometheusIsTheOperatorsWithOrganizations)
}

func testOrgPrometheusIsTheOperatorsWithOrganizations(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, who := range []*orgUser{f.alice, f.carol} {
		if r := f.do(who, "GET", "/metrics", nil); r.code != 403 {
			t.Errorf("%s GET /metrics on an install with organizations: got %d, want 403", who.name, r.code)
		}
	}
	if r := f.do(f.root, "GET", "/metrics", nil); r.code != 200 {
		t.Errorf("the superadmin lost /metrics: %d", r.code)
	}
	// Without tenants, as before: a signed-in person reads it.
	h, st := testServer(t, "127.0.0.1:8090")
	u := &store.User{Name: "plain"}
	if err := st.CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/metrics", nil)
	req = req.WithContext(withSubject(req.Context(), &Subject{Kind: SubjectUser, Name: u.Name, User: u}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("without organizations a signed-in person lost /metrics: %d", w.Code)
	}
}

// The runners are the server's: an organization's metrics leave them out.
func TestOrgMetricsLeaveOutTheRunners(t *testing.T) {
	orgOnBothStores(t, testOrgMetricsLeaveOutTheRunners)
}

func testOrgMetricsLeaveOutTheRunners(t *testing.T) {
	f := newOrgFixture(t, "")
	if err := f.st.RegisterWorker(context.Background(), &store.Worker{Name: "runner-1"}, "h"); err != nil {
		t.Fatal(err)
	}
	read := func(who *orgUser) store.Metrics {
		var m store.Metrics
		r := f.do(who, "GET", "/api/metrics", nil)
		if err := json.Unmarshal([]byte(r.body), &m); err != nil {
			t.Fatalf("%d %s", r.code, r.body)
		}
		return m
	}
	if m := read(f.alice); m.Workers.Total != 0 || len(m.Workers.Workers) != 0 {
		t.Errorf("alice's metrics show the server's runners: %+v", m.Workers)
	}
	if m := read(f.carol); m.Workers.Total != 1 {
		t.Errorf("carol (no tenant) lost the runners: %+v", m.Workers)
	}
}

// ---- public doors ----

// An MCP token reaches only its own project: acme's token for its `deploy`
// never reaches globex's `deploy`, neither by the workflow door nor by the
// project door.
func TestOrgMCPTokenStaysInItsProject(t *testing.T) {
	orgOnBothStores(t, testOrgMCPTokenStaysInItsProject)
}

func testOrgMCPTokenStaysInItsProject(t *testing.T) {
	f := newOrgFixture(t, "")
	r := f.do(f.root, "POST", "/api/workflows/"+orgAcmeP+"%2F"+orgShared+"/expose/mcp", map[string]any{})
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(r.body), &v); err != nil || v.Token == "" {
		t.Fatalf("issuing an mcp token: %d %.200s", r.code, r.body)
	}
	call := func(path string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
		req.Header.Set("Authorization", "Bearer "+v.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		return w.Code
	}
	for _, p := range []string{"/mcp/" + orgGlobexP + "/" + orgShared, "/mcp/" + orgGlobexP} {
		if c := call(p); c != http.StatusUnauthorized {
			t.Errorf("acme's MCP token on %s: got %d, want 401", p, c)
		}
	}
	if c := call("/mcp/" + orgAcmeP + "/" + orgShared); c == http.StatusUnauthorized {
		t.Errorf("acme's MCP token no longer reaches acme's own %q: %d", orgShared, c)
	}
}

// ---- end to end: a real sign-in, no injected subject ----

// orgE2EServer is a server off loopback (every request needs a real
// credential) with the organization provider of the sign-in tests, and its
// own work directory so projects people create stay in the test's temp dir.
func orgE2EServer(t *testing.T, op *mockOP) (http.Handler, *store.Store) {
	t.Helper()
	t.Setenv("TEST_SSO_SECRET", "s3cret-value")
	dir := t.TempDir()
	st := orgStore(t)
	for name, perms := range DefaultRoles() {
		if err := st.UpsertRole(context.Background(), name, perms); err != nil {
			t.Fatal(err)
		}
	}
	const addr = "0.0.0.0:8090"
	cfg := config.Config{Addr: addr, Auth: orgConfig(op, nil), PublicURL: testPublicURL,
		WorkDir: filepath.Join(dir, "work"), WorkflowsDir: filepath.Join(dir, "local"), ArtifactDir: filepath.Join(dir, "artifacts"),
		SecretKeyEnv: "WFX_ORGTEST_NO_SUCH_KEY", SecretKeyPath: filepath.Join(dir, "secret.key")}
	eng := engine.New(cfg, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	t.Cleanup(func() { eng.WaitIdle(10 * time.Second) })
	return New(eng, st, nil, addr, "", nil), st
}

// Two people sign in through the OIDC provider, each into their own
// organization, and each starts a project called "x". Each reaches their own
// by its short name and never the other's, by any name; the platform's own
// (default-tenant) project is not theirs either.
func TestOrgEndToEndSignInCrossTenantIsNotFound(t *testing.T) {
	orgOnBothStores(t, testOrgEndToEndSignInCrossTenantIsNotFound)
}

func testOrgEndToEndSignInCrossTenantIsNotFound(t *testing.T) {
	op := newMockOP(t, "s3cret-value")
	h, _ := orgE2EServer(t, op)
	signIn := func(sub, user, org string) string {
		op.sub = sub
		op.userinfo["preferred_username"] = user
		idClaims(op, map[string]any{"tid": org, "roles": "Org.Admin"})
		w, _ := oauthFlow(t, h, "sso", nil)
		if w.Code != 303 || oauthSession(w) == "" {
			t.Fatalf("sign-in of %s into %s: %d %s", user, org, w.Code, w.Body)
		}
		return oauthSession(w)
	}
	ann := signIn("e2e-ann", "ann", "acme")
	gus := signIn("e2e-gus", "gus", "globex")
	for _, c := range []string{ann, gus} {
		if r := withCookie(h, "POST", "/api/projects", c, map[string]any{"name": "x", "create": true}); r.Code != 201 {
			t.Fatalf("creating project x: %d %s", r.Code, r.Body)
		}
	}
	acmeX := storedProjectName(store.OrgTenantID("sso", "acme"), "x")
	globexX := storedProjectName(store.OrgTenantID("sso", "globex"), "x")
	own := func(cookie, stored string) {
		r := withCookie(h, "GET", "/api/projects/x", cookie, nil)
		if r.Code != 200 || !strings.Contains(r.Body.String(), stored) {
			t.Errorf("GET /api/projects/x: want the caller's own %s, got %d %.300s", stored, r.Code, r.Body)
		}
	}
	own(ann, acmeX)
	own(gus, globexX)
	for _, c := range []struct {
		who, cookie, other string
	}{{"ann", ann, globexX}, {"gus", gus, acmeX}} {
		for _, p := range []string{"/api/projects/" + c.other, "/api/projects/local", "/api/projects/" + c.other + "/env"} {
			if r := withCookie(h, "GET", p, c.cookie, nil); r.Code != 404 {
				t.Errorf("%s GET %s: got %d, want 404: %.200s", c.who, p, r.Code, r.Body)
			}
		}
		if r := withCookie(h, "GET", "/api/projects", c.cookie, nil); strings.Contains(r.Body.String(), c.other) {
			t.Errorf("%s lists the other organization's project: %.300s", c.who, r.Body)
		}
	}
}

// ---- the default tenant, from both sides ----

// An organization's person does not reach the unbound project of the
// platform (the default tenant's) by any name.
func TestOrgCannotReachTheDefaultTenantsProject(t *testing.T) {
	orgOnBothStores(t, testOrgCannotReachTheDefaultTenantsProject)
}

func testOrgCannotReachTheDefaultTenantsProject(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/projects/" + orgSoloP, nil},
		{"GET", "/api/projects/" + orgSoloP + "/env", nil},
		{"GET", "/api/workflows/solo-wf", nil},
		{"GET", "/api/workflows/" + orgSoloP + "%2Fsolo-wf", nil},
		{"POST", "/api/workflows/solo-wf/runs", map[string]any{}},
		{"PUT", "/api/workflows/planted?project=" + orgSoloP, orgDef("planted")},
	} {
		for _, who := range []*orgUser{f.alice, f.mallory} {
			if r := f.do(who, c.method, c.path, c.body); r.code != 404 {
				t.Errorf("%s %s %s: got %d, want 404: %.200s", who.name, c.method, c.path, r.code, r.body)
			}
		}
	}
	if r := f.do(f.alice, "GET", "/api/projects", nil); strings.Contains(r.body, `"`+orgSoloP+`"`) {
		t.Errorf("alice lists the default tenant's project: %.300s", r.body)
	}
}

// A person in no organization, on an install that has organizations, sees
// the default tenant only: every unbound project, no bound one.
func TestOrgTenantlessSeesOnlyTheDefaultTenant(t *testing.T) {
	orgOnBothStores(t, testOrgTenantlessSeesOnlyTheDefaultTenant)
}

func testOrgTenantlessSeesOnlyTheDefaultTenant(t *testing.T) {
	f := newOrgFixture(t, "")
	r := f.do(f.carol, "GET", "/api/projects", nil)
	if !strings.Contains(r.body, `"`+orgSoloP+`"`) {
		t.Errorf("carol does not list the unbound project: %.300s", r.body)
	}
	for _, bound := range []string{orgAcmeP, orgGlobexP} {
		if strings.Contains(r.body, `"`+bound+`"`) {
			t.Errorf("carol lists the bound project %s: %.300s", bound, r.body)
		}
		if g := f.do(f.carol, "GET", "/api/projects/"+bound, nil); g.code != 404 {
			t.Errorf("carol GET a bound project %s: got %d, want 404", bound, g.code)
		}
	}
	for _, p := range []string{"/api/workflows/" + orgAcmeW, "/api/runs/" + f.runG, "/api/runs/" + f.runA} {
		if g := f.do(f.carol, "GET", p, nil); g.code != 404 {
			t.Errorf("carol GET %s: got %d, want 404", p, g.code)
		}
	}
	if g := f.do(f.carol, "GET", "/api/projects/"+orgSoloP, nil); g.code != 200 {
		t.Errorf("carol cannot read the unbound project: %d", g.code)
	}
}

// ---- positive twins: the owner is not refused ----

// For every request another tenant is refused with 404, globex's own member
// (bob) is not: the 404s are the boundary's doing, not a broken route.
func TestOrgOwnerIsNotRefusedWhereOthersGet404(t *testing.T) {
	orgOnBothStores(t, testOrgOwnerIsNotRefusedWhereOthersGet404)
}

func testOrgOwnerIsNotRefusedWhereOthersGet404(t *testing.T) {
	// The same request, made by globex's own: only what names ACME in it
	// changes — the person granted a role (a grant never crosses the
	// boundary, so an acme person is unknown to bob) and the project a copy
	// goes into.
	own := strings.NewReplacer("/members/mallory", "/members/bob", "/members/alice", "/members/bob")
	ownBody := func(b any) any {
		if m, ok := b.(map[string]any); ok && m["project"] == orgAcmeP {
			c := map[string]any{}
			for k, v := range m {
				c[k] = v
			}
			c["project"] = orgGlobexP
			return c
		}
		return b
	}
	// Reads share one fixture and run first: every fixture resets the
	// database, so a write's fresh fixture would empty the shared one.
	var reads, writes []orgCase
	for _, c := range orgCases() {
		if c.kind != deny404 || c.noProbe {
			continue
		}
		if c.method == "GET" {
			reads = append(reads, c)
		} else {
			writes = append(writes, c)
		}
	}
	shared := newOrgFixture(t, "")
	check := func(t *testing.T, f *orgFixture, c orgCase) {
		rep := f.placeholders(false)
		path := own.Replace(rep.Replace(c.path))
		res := f.call(f.handlerFor(c), f.bob, c.method, path, ownBody(fillBody(c.body, rep)))
		if res.code == http.StatusNotFound {
			t.Errorf("bob (globex's own) %s %s: 404 %.200s", c.method, path, res.body)
		}
	}
	for _, c := range reads {
		c := c
		t.Run(c.name, func(t *testing.T) { check(t, shared, c) })
	}
	for _, c := range writes {
		c := c
		t.Run(c.name, func(t *testing.T) { check(t, newOrgFixture(t, ""), c) })
	}
}

// ---- the operator's routes ----

// Every route the allow-list calls the superadmin's, and the server-level
// routes the decision keeps for the operator, refuse an organization's
// org-admin and member (403 or 404).
func TestOrgOperatorRoutesAreRefusedToOrganizations(t *testing.T) {
	orgOnBothStores(t, testOrgOperatorRoutesAreRefusedToOrganizations)
}

func testOrgOperatorRoutesAreRefusedToOrganizations(t *testing.T) {
	f := newOrgFixture(t, "")
	fill := strings.NewReplacer("{name}", "x", "{tenant}", orgAcme, "{id}", uuid.NewString(), "{key}", "K",
		"{account}", "a", "{watch}", "w", "{profile}", "p", "{tag}", "t", "{provider}", "sso")
	var reqs []string
	for r, why := range orgRouteAllowList {
		if strings.HasPrefix(why, "superadmin") {
			reqs = append(reqs, r)
		}
	}
	reqs = append(reqs, "POST /api/channels/send", "POST /api/channels/{name}/receive", "POST /api/modules/{name}/call",
		"POST /api/judge", "GET /api/doctor", "GET /api/doctor/wfx", "GET /api/channels",
		"GET /api/modules/{name}/services/{account}/watches")
	sort.Strings(reqs)
	for _, rq := range reqs {
		method, route, _ := strings.Cut(rq, " ")
		path := fill.Replace(route)
		for _, who := range []*orgUser{f.alice, f.mallory} {
			if r := f.do(who, method, path, map[string]any{}); r.code != 403 && r.code != 404 {
				t.Errorf("%s %s %s: got %d, want 403 or 404: %.200s", who.name, method, path, r.code, r.body)
			}
		}
	}
	// The operator still reaches the reads.
	for _, p := range []string{"/api/doctor", "/api/channels"} {
		if r := f.do(f.root, "GET", p, nil); r.code != 200 {
			t.Errorf("the superadmin lost GET %s: %d", p, r.code)
		}
	}
}

// ---- real drift, a double-encoded name ----

// globex's project has real drift: the superadmin sees it; acme proposes it
// neither by naming globex nor by listing everything.
func TestOrgRealDriftStaysInItsTenant(t *testing.T) {
	orgOnBothStores(t, testOrgRealDriftStaysInItsTenant)
}

func testOrgRealDriftStaysInItsTenant(t *testing.T) {
	f := newOrgFixture(t, "")
	if r := f.do(f.root, "GET", "/api/proposals/drift?project="+orgGlobexP, nil); !strings.Contains(r.body, orgGlobexW) {
		t.Fatalf("fixture: the superadmin sees no drift in globex: %d %.300s", r.code, r.body)
	}
	if r := f.do(f.alice, "GET", "/api/proposals/drift", nil); strings.Contains(r.body, orgGlobexW) {
		t.Errorf("alice's drift listing shows globex's: %.300s", r.body)
	}
	before, _ := f.st.ListProposals(context.Background(), store.ProposalFilter{Project: orgGlobexP})
	if r := f.do(f.alice, "POST", "/api/proposals/drift", map[string]any{"project": orgGlobexP, "workflow": orgGlobexW}); r.code != 404 {
		t.Errorf("alice proposing globex's drift: got %d, want 404: %.200s", r.code, r.body)
	}
	if after, _ := f.st.ListProposals(context.Background(), store.ProposalFilter{Project: orgGlobexP}); len(after) != len(before) {
		t.Errorf("a proposal appeared in globex (%d -> %d)", len(before), len(after))
	}
	// The real artifact: the superadmin reads it, acme gets 404.
	if r := f.do(f.root, "GET", "/api/runs/"+f.runG+"/artifacts/"+f.artG, nil); r.code != 200 || !strings.Contains(r.body, "globex-secret-artifact") {
		t.Errorf("fixture: the superadmin cannot read globex's artifact: %d %.200s", r.code, r.body)
	}
}

// A double-encoded slash is not decoded twice: it reaches nothing, for the
// superadmin as for anyone.
func TestOrgDoubleEncodedNameReachesNothing(t *testing.T) {
	orgOnBothStores(t, testOrgDoubleEncodedNameReachesNothing)
}

func testOrgDoubleEncodedNameReachesNothing(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, who := range []*orgUser{f.root, f.alice, f.mallory} {
		if r := f.do(who, "GET", "/api/workflows/"+orgGlobexP+"%252F"+orgGlobexW, nil); r.code != 404 || len(f.leaks(r.body)) > 0 {
			t.Errorf("%s GET a double-encoded name: %d %.200s", who.name, r.code, r.body)
		}
	}
}

// ---- inside one organization: member vs org-admin ----

func TestOrgMemberAndOrgAdminInsideOneOrg(t *testing.T) {
	orgOnBothStores(t, testOrgMemberAndOrgAdminInsideOneOrg)
}

func testOrgMemberAndOrgAdminInsideOneOrg(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	u := &store.User{Name: "dave"}
	if err := f.st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.SetSubject(ctx, u.ID, orgProviderName, "sub-dave"); err != nil || !ok {
		t.Fatalf("SetSubject: %v %v", ok, err)
	}
	if err := f.st.BindUserTenant(ctx, u.ID, orgAcme, orgRoleMember); err != nil {
		t.Fatal(err)
	}
	dave := &orgUser{name: "dave", tenant: orgAcme, orgRole: orgRoleMember, u: u}
	adminOnly := []struct {
		method, path string
		body         any
	}{
		{"PUT", "/api/projects/" + orgAcmeP + "/members/mallory", map[string]any{"role": "project_admin"}},
		{"POST", "/api/projects/" + orgAcmeP + "/expose/mcp", map[string]any{}},
		{"GET", "/api/projects/" + orgAcmeP + "/env", nil},
		{"PUT", "/api/projects/" + orgAcmeP + "/env", map[string]any{"key": "K", "value": "v"}},
		{"PATCH", "/api/projects/" + orgAcmeP, map[string]any{"category": "security"}},
		{"PUT", "/api/workflows/" + orgAcmeW + "/members/mallory", map[string]any{"role": "workflow_runner"}},
		{"POST", "/api/workflows/" + orgAcmeW + "/expose/hook", map[string]any{}},
	}
	for _, c := range adminOnly {
		if r := f.do(dave, c.method, c.path, c.body); r.code != 403 {
			t.Errorf("dave (member) %s %s: got %d, want 403: %.200s", c.method, c.path, r.code, r.body)
		}
		if r := f.do(f.alice, c.method, c.path, c.body); r.code/100 != 2 {
			t.Errorf("alice (org-admin) %s %s: got %d, want 2xx: %.200s", c.method, c.path, r.code, r.body)
		}
	}
	// What a member may do in the tenant.
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/projects/" + orgAcmeP, nil},
		{"POST", "/api/workflows/" + orgAcmeW + "/runs", map[string]any{}},
		{"PUT", "/api/workflows/dave-wf?project=" + orgAcmeP, orgDef("dave-wf")},
		{"POST", "/api/projects", map[string]any{"name": "daves", "create": true}},
	} {
		if r := f.do(dave, c.method, c.path, c.body); r.code/100 != 2 {
			t.Errorf("dave (member) %s %s: got %d, want 2xx: %.200s", c.method, c.path, r.code, r.body)
		}
	}
}

// ---- listings: filters, limits and totals ----

// Whatever the filters, limits and windows, an organization's listings hold
// none of another tenant's items and its totals count its own only.
func TestOrgListingsFiltersAndTotalsStayInTheTenant(t *testing.T) {
	orgOnBothStores(t, testOrgListingsFiltersAndTotalsStayInTheTenant)
}

func testOrgListingsFiltersAndTotalsStayInTheTenant(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, p := range []string{
		"/api/runs?limit=1", "/api/runs?limit=500", "/api/runs?status=succeeded", "/api/runs?status=awaiting_approval",
		"/api/runs?status=succeeded,awaiting_approval&limit=2", "/api/runs?workflow=" + orgShared,
		"/api/proposals?status=pending", "/api/proposals?workflow=" + orgGlobexW,
		"/api/conversations?limit=1", "/api/conversations?limit=500",
		"/api/channels/messages?limit=1", "/api/channels/messages?channel=chat",
		"/api/templates", "/api/workflows", "/api/projects", "/api/sources",
	} {
		r := f.do(f.alice, "GET", p, nil)
		if hits := f.leaks(r.body); len(hits) > 0 {
			t.Errorf("alice GET %s shows another tenant's items %v", p, hits)
		}
	}
	for _, p := range []string{"/api/bundles?name=" + orgGlobexW, "/api/bundles?kind=workflow"} {
		if r := f.call(f.bundles, f.alice, "GET", p, nil); len(f.leaks(r.body)) > 0 {
			t.Errorf("alice GET %s shows another tenant's bundles", p)
		}
	}
	for _, w := range []string{"24h", "7d", "30d"} {
		var m store.Metrics
		r := f.do(f.alice, "GET", "/api/metrics?window="+w, nil)
		if err := json.Unmarshal([]byte(r.body), &m); err != nil {
			t.Fatalf("%d %s", r.code, r.body)
		}
		total := 0
		for _, n := range m.Runs.ByStatus {
			total += n
		}
		if m.Runs.Total != 1 || total != 1 || m.Queue.RunsQueued+m.Queue.RunsRunning != 0 || m.Approvals.Waiting != 0 {
			t.Errorf("window %s: alice's totals count globex (total %d, by status %d, live %d/%d, waiting %d)",
				w, m.Runs.Total, total, m.Queue.RunsQueued, m.Queue.RunsRunning, m.Approvals.Waiting)
		}
	}
	// The project listing's run counts are the tenant's.
	var ps []map[string]any
	_ = json.Unmarshal([]byte(f.do(f.alice, "GET", "/api/projects", nil).body), &ps)
	for _, p := range ps {
		if p["name"] == orgAcmeP && fmt.Sprint(p["runs"]) != "1" {
			t.Errorf("acme-app's run count for alice: %v", p["runs"])
		}
	}
}

// ---- start: resolves inside the parent's tenant ----

// A workflow of acme's that starts another by name starts acme's own — by a
// bare name, by a qualified name, and when acme's name is shadowed by
// globex's (`deploy`, which globex loads first). Another tenant's workflow
// answers as one not loaded; nothing starts in globex.
func TestOrgStartResolvesInsideTheParentsTenant(t *testing.T) {
	orgRunsNeedTheStepUser(t)
	orgOnBothStores(t, testOrgStartResolvesInsideTheParentsTenant)
}

func testOrgStartResolvesInsideTheParentsTenant(t *testing.T) {
	for _, c := range []struct {
		name, target string
		started      bool // a child starts, in acme
	}{
		{"bare", orgGlobexW, false},
		{"qualified", orgGlobexP + "/" + orgGlobexW, false},
		{"own name shadowed", orgShared, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOrgFixture(t, "")
			orgYAML(t, f.dirs[orgAcmeP], "acme-launch.yaml", "name: acme-launch\nsteps:\n  - id: go\n    start: {workflow: \""+c.target+"\"}\n")
			if err := f.eng.ReloadDefinitions(); err != nil {
				t.Fatal(err)
			}
			beforeG, beforeA := runsOfProject(t, f.st, orgGlobexP), runsOfProject(t, f.st, orgAcmeP)
			r := f.do(f.alice, "POST", "/api/workflows/acme-launch/runs", map[string]any{})
			if r.code != 201 {
				t.Fatalf("alice starting acme-launch: %d %.300s", r.code, r.body)
			}
			f.eng.WaitIdle(15 * time.Second)
			var created struct {
				Run struct {
					ID string `json:"id"`
				} `json:"run"`
			}
			_ = json.Unmarshal([]byte(r.body), &created)
			st, msg := runStatus(t, f.st, created.Run.ID)
			// Another tenant's target answers exactly as one not loaded.
			if !c.started && (st != "failed" || msg != fmt.Sprintf("start: workflow %q is not loaded", c.target)) {
				t.Errorf("start: %q: the parent ended %s %q, want failed: not loaded", c.target, st, msg)
			}
			if c.started && st != "done" {
				t.Errorf("start: %q: the parent ended %s %q, want done", c.target, st, msg)
			}
			if after := runsOfProject(t, f.st, orgGlobexP); after != beforeG {
				t.Errorf("start: %q from acme started a globex run (%d -> %d)", c.target, beforeG, after)
			}
			afterA := runsOfProject(t, f.st, orgAcmeP)
			if c.started && afterA != beforeA+2 { // the parent and its child
				t.Errorf("start: %q did not start acme's own: acme runs %d -> %d", c.target, beforeA, afterA)
			}
			if !c.started && afterA != beforeA+1 {
				t.Errorf("start: %q: acme runs %d -> %d, want only the parent", c.target, beforeA, afterA)
			}
		})
	}
}

// A child in another tenant — from before the rule — is not shown: not in
// the parent's children, not as a run.child event.
func TestOrgChildrenOfAnotherTenantAreNotShown(t *testing.T) {
	orgOnBothStores(t, testOrgChildrenOfAnotherTenantAreNotShown)
}

func testOrgChildrenOfAnotherTenantAreNotShown(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	parent := uuid.MustParse(f.runA)
	child := uuid.MustParse(f.runsG[1])
	if err := f.st.SetRunLinks(ctx, child, parent.String(), "go", "nowait", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AppendEvent(ctx, parent, "go", "run.child", map[string]any{"runId": child.String(), "workflow": orgGlobexW, "mode": "nowait"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/runs/" + f.runA, "/api/runs/" + f.runA + "/events?once=1"} {
		r := f.do(f.alice, "GET", p, nil)
		if r.code != 200 || strings.Contains(r.body, child.String()) || strings.Contains(r.body, orgGlobexW) {
			t.Errorf("alice GET %s shows globex's child: %d %.300s", p, r.code, r.body)
		}
	}
	// The superadmin still sees it: the filter is the caller's tenant.
	if r := f.do(f.root, "GET", "/api/runs/"+f.runA, nil); !strings.Contains(r.body, child.String()) {
		t.Errorf("the superadmin lost the child: %.300s", r.body)
	}
}

// ---- walls that had no test ----

// A copy's destination is checked: acme copies its own template into
// globex's project and gets 404, and nothing lands there.
func TestOrgCopyIntoAnotherTenantIsNotFound(t *testing.T) {
	orgOnBothStores(t, testOrgCopyIntoAnotherTenantIsNotFound)
}

func testOrgCopyIntoAnotherTenantIsNotFound(t *testing.T) {
	f := newOrgFixture(t, "")
	before := f.witness()
	for _, who := range []*orgUser{f.alice, f.mallory} {
		r := f.do(who, "POST", "/api/templates/"+orgAcmeT+"/copy", map[string]any{"as": "planted-copy", "project": orgGlobexP})
		if r.code != 404 {
			t.Errorf("%s copying into globex: got %d, want 404: %.200s", who.name, r.code, r.body)
		}
	}
	if after := f.witness(); after["disk"] != before["disk"] {
		t.Errorf("a copy landed in globex's project")
	}
}

// A grant never crosses the boundary: alice cannot make globex's bob a
// member of acme's project or workflow.
func TestOrgGrantToAnotherTenantsPersonIsRefused(t *testing.T) {
	orgOnBothStores(t, testOrgGrantToAnotherTenantsPersonIsRefused)
}

func testOrgGrantToAnotherTenantsPersonIsRefused(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, p := range []string{"/api/projects/" + orgAcmeP + "/members/bob", "/api/workflows/" + orgAcmeW + "/members/bob"} {
		if r := f.do(f.alice, "PUT", p, map[string]any{}); r.code != 404 {
			t.Errorf("alice granting bob on %s: got %d, want 404: %.200s", p, r.code, r.body)
		}
	}
	gs, err := f.st.GrantsOf(context.Background(), f.bob.u.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g.Name == orgAcmeP || g.Name == orgAcmeW {
			t.Errorf("bob holds a grant on acme's %s", g.Name)
		}
	}
	// Her own tenant's person she can grant.
	if r := f.do(f.alice, "PUT", "/api/projects/"+orgAcmeP+"/members/mallory", map[string]any{}); r.code != 200 {
		t.Errorf("alice granting mallory on her own project: %d %.200s", r.code, r.body)
	}
}

// The workflow page leaves the server's global state out for an
// organization's person, and shows it to a person in no organization.
func TestOrgWorkflowPageLeavesOutGlobalState(t *testing.T) {
	orgOnBothStores(t, testOrgWorkflowPageLeavesOutGlobalState)
}

func testOrgWorkflowPageLeavesOutGlobalState(t *testing.T) {
	f := newOrgFixture(t, "")
	if err := f.st.PutState(context.Background(), "global", "", "gk", "server-global-value"); err != nil {
		t.Fatal(err)
	}
	if r := f.do(f.alice, "GET", "/api/workflows/"+orgAcmeW+"/state", nil); r.code != 200 || strings.Contains(r.body, "server-global-value") {
		t.Errorf("alice's workflow page shows global state: %d %.300s", r.code, r.body)
	}
	if r := f.do(f.carol, "GET", "/api/workflows/solo-wf/state", nil); !strings.Contains(r.body, "server-global-value") {
		t.Errorf("carol's workflow page lost global state: %.300s", r.body)
	}
}

// ---- names: case behaves the same on both stores ----

// Mixed-case names resolve exactly, on Postgres and SQLite alike: `Deploy`
// is not `deploy`, `Acme--x` is refused like `acme--x`, and a project an
// operator named `ACME-APP` is not acme's `acme-app`.
func TestOrgNamesAreCaseExactOnEveryStore(t *testing.T) {
	orgOnBothStores(t, testOrgNamesAreCaseExactOnEveryStore)
}

func testOrgNamesAreCaseExactOnEveryStore(t *testing.T) {
	f := newOrgFixture(t, "")
	if r := f.do(f.alice, "GET", "/api/workflows/Deploy", nil); r.code != 404 {
		t.Errorf("alice GET Deploy: got %d, want 404 (deploy is not Deploy)", r.code)
	}
	if r := f.do(f.bob, "GET", "/api/workflows/DEPLOY", nil); r.code != 404 {
		t.Errorf("bob GET DEPLOY: got %d, want 404", r.code)
	}
	for _, name := range []string{"Acme--x", "ACME--X", "x--Y"} {
		if r := f.do(f.bob, "POST", "/api/projects", map[string]any{"name": name, "create": true}); r.code != 400 {
			t.Errorf("bob creating %q: got %d, want 400", name, r.code)
		}
	}
	if r := f.do(f.alice, "GET", "/api/projects/ACME-APP", nil); r.code != 404 {
		t.Errorf("alice GET ACME-APP: got %d, want 404", r.code)
	}
	// Bindings are looked up exactly: a project bound to acme under one case
	// is not found under another, on either store. (Two projects that differ
	// only in case are not created here: they are directories, and a
	// case-insensitive file system — a Mac's — would make them one.)
	if err := f.st.BindProject(context.Background(), orgAcme, "Case-App"); err != nil {
		t.Fatal(err)
	}
	if m, err := f.st.ProjectTenants(context.Background()); err != nil || m["Case-App"] != orgAcme || m["case-app"] != "" {
		t.Errorf("bindings by case: %v %v", m, err)
	}
	if got, err := f.st.ProjectTenant(context.Background(), "case-app"); err != nil || got != store.DefaultTenant {
		t.Errorf("ProjectTenant(case-app) = %q %v, want the default tenant", got, err)
	}
	// The organization's tenant id is derived exactly: a claim that differs
	// in case is another organization.
	if store.OrgTenantID("sso", "Acme") == store.OrgTenantID("sso", "acme") {
		t.Errorf("OrgTenantID folds case")
	}
}

// A run guard refusal is the request refused (403, with the reason), not
// the server failing (500).
func TestOrgRunGuardRefusalIs403(t *testing.T) { orgOnBothStores(t, testOrgRunGuardRefusalIs403) }

func testOrgRunGuardRefusalIs403(t *testing.T) {
	f := newOrgFixture(t, orgGuarded)
	r := f.do(f.root, "POST", "/api/workflows/acme-shell/runs", map[string]any{})
	if r.code != 403 || !strings.Contains(r.body, "guarded") {
		t.Errorf("a guarded tenant's shell run: got %d, want 403 with the reason: %.200s", r.code, r.body)
	}
}

// ---- the workflow state page reads only an existing, visible workflow ----

// Step state of every tenant is on disk; the workflow state page names a
// workflow that must exist and be the caller's, and every row it returns is
// the caller's tenant's. A wildcard, a project's name, a stored org project
// name and a case variant read nothing — as a person in no organization and
// as an organization's — and each owner still sees their own.
func TestOrgWorkflowStatePageReadsOnlyAVisibleWorkflow(t *testing.T) {
	orgOnBothStores(t, testOrgWorkflowStatePageReadsOnlyAVisibleWorkflow)
}

func testOrgWorkflowStatePageReadsOnlyAVisibleWorkflow(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	for _, s := range []struct{ name, val string }{
		{orgGlobexP + "/" + orgGlobexW + "/a", "globex-step-secret"},
		{orgAcmeP + "/" + orgAcmeW + "/a", "acme-step-value"},
		{"solo-wf/a", "solo-step-value"},
	} {
		if err := f.st.PutState(ctx, "step", s.name, "k", s.val); err != nil {
			t.Fatal(err)
		}
	}
	// carol's own workflow whose name, read as a LIKE pattern, also matches
	// globex's project ("_" is any one character): the prefix must be exact
	// and every row must be hers, so it shows none of globex's.
	orgYAML(t, f.dirs[orgSoloP], "globex_app.yaml", orgWF("globex_app", ""))
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	if r := f.do(f.carol, "GET", "/api/workflows/globex_app/state", nil); r.code != 200 || strings.Contains(r.body, "globex-step-secret") {
		t.Errorf("carol's own globex_app state page: %d %.300s", r.code, r.body)
	}
	for _, who := range []*orgUser{f.carol, f.alice, f.mallory} {
		for _, name := range []string{"%25", "_", "%25%25", orgGlobexP, "globex_app_x", "GLOBEX-APP", orgAcmeP, orgAcme + "--x", "Globex-App%2F" + orgGlobexW} {
			r := f.do(who, "GET", "/api/workflows/"+name+"/state", nil)
			if r.code != 404 || strings.Contains(r.body, "step-") {
				t.Errorf("%s GET /api/workflows/%s/state: got %d, want the never-existed 404: %.200s", who.name, name, r.code, r.body)
			}
		}
	}
	for _, c := range []struct {
		who       *orgUser
		wf, own   string
		forbidden []string
	}{
		{f.carol, "solo-wf", "solo-step-value", []string{"globex-step-secret", "acme-step-value"}},
		{f.alice, orgAcmeW, "acme-step-value", []string{"globex-step-secret", "solo-step-value"}},
		{f.bob, orgGlobexW, "globex-step-secret", []string{"acme-step-value", "solo-step-value"}},
	} {
		r := f.do(c.who, "GET", "/api/workflows/"+c.wf+"/state", nil)
		if r.code != 200 || !strings.Contains(r.body, c.own) {
			t.Errorf("%s lost their own step state: %d %.300s", c.who.name, r.code, r.body)
		}
		for _, x := range c.forbidden {
			if strings.Contains(r.body, x) {
				t.Errorf("%s's state page shows %q", c.who.name, x)
			}
		}
	}
}

// ---- the limit is applied to the tenant's own items ----

// Another tenant's newer conversations and messages do not push the caller's
// own off a one-item page.
func TestOrgLimitIsAppliedToTheTenantsOwnItems(t *testing.T) {
	orgOnBothStores(t, testOrgLimitIsAppliedToTheTenantsOwnItems)
}

func testOrgLimitIsAppliedToTheTenantsOwnItems(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	// acme's message first, then globex's newer ones.
	if _, err := f.st.InsertChannelMessage(ctx, &store.ChannelMessage{Channel: "chat", MsgID: "a1", Sender: "x", Text: "acme-own-message"}); err != nil {
		t.Fatal(err)
	}
	_ = f.st.SetChannelMessageOutcome(ctx, "chat", "a1", f.runA, "started")
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("g-new-%d", i)
		if _, err := f.st.InsertChannelMessage(ctx, &store.ChannelMessage{Channel: "chat", MsgID: id, Sender: "x", Text: "globex-secret-newer"}); err != nil {
			t.Fatal(err)
		}
		_ = f.st.SetChannelMessageOutcome(ctx, "chat", id, f.runG, "started")
		// globex's conversation, touched after acme's.
		time.Sleep(2 * time.Millisecond)
		if err := f.st.TouchConversation(ctx, model.Conversation{Channel: "chat", Chat: fmt.Sprintf("globex-chat-%d", i), Workflow: orgGlobexW, Project: orgGlobexP, LastRunID: f.runG}); err != nil {
			t.Fatal(err)
		}
	}
	if r := f.do(f.alice, "GET", "/api/channels/messages?limit=1", nil); !strings.Contains(r.body, "acme-own-message") || len(f.leaks(r.body)) > 0 {
		t.Errorf("alice's one-message page: %d %.300s", r.code, r.body)
	}
	if r := f.do(f.alice, "GET", "/api/conversations?limit=1", nil); !strings.Contains(r.body, "acme-chat") || len(f.leaks(r.body)) > 0 {
		t.Errorf("alice's one-conversation page: %d %.300s", r.code, r.body)
	}
}

// ---- state rows outlive their workflows: they stay their tenant's ----

// acme's state rows whose workflow is gone are still acme's: a person in no
// organization who owns workflows named like acme's stored project
// ("acme--x") or like acme's project ("acme-app") reads none of them, by the
// workflow page or the operator's door. acme still reads its own live state.
func TestOrgStaleStateRowsStayTheirTenants(t *testing.T) {
	orgOnBothStores(t, testOrgStaleStateRowsStayTheirTenants)
}

func testOrgStaleStateRowsStayTheirTenants(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	if err := f.st.BindProject(ctx, orgAcme, orgAcme+"--x"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct{ scope, name, val string }{
		{"step", orgAcme + "--x/wf/a", "acme-stale-step"},
		{"workflow", orgAcme + "--x/wf", "acme-stale-wf"},
		{"step", orgAcmeP + "/acme-gone/a", "acme-stale-gone"},
		{"workflow", orgAcmeP + "/acme-gone", "acme-stale-gone-wf"},
		{"step", orgAcmeP + "/" + orgAcmeW + "/a", "acme-live-step"},
	} {
		if err := f.st.PutState(ctx, s.scope, s.name, "k", s.val); err != nil {
			t.Fatal(err)
		}
	}
	// carol's own workflows, named like acme's stored project and project
	// (put on disk by an operator: through the API she cannot name one
	// "acme--x", see TestOrgNoOneSquatsAnOrgStoredName).
	orgYAML(t, f.dirs[orgSoloP], "squat-x.yaml", orgWF(orgAcme+"--x", ""))
	orgYAML(t, f.dirs[orgSoloP], "squat-app.yaml", orgWF(orgAcmeP, ""))
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/api/workflows/" + orgAcme + "--x/state",
		"/api/workflows/" + orgAcmeP + "/state",
	} {
		r := f.do(f.carol, "GET", p, nil)
		if r.code != 200 || strings.Contains(r.body, "acme-") {
			t.Errorf("carol GET %s: %d %.300s", p, r.code, r.body)
		}
	}
	for _, q := range []string{
		"scope=workflow&name=" + orgAcme + "--x/wf",
		"scope=step&name=" + orgAcme + "--x/wf/a",
		"scope=workflow&name=" + orgAcmeP + "/acme-gone",
		"scope=step&name=" + orgAcmeP + "/acme-gone/a",
	} {
		if r := f.do(f.carol, "GET", "/api/state?"+q, nil); r.code != 404 || strings.Contains(r.body, "acme-") {
			t.Errorf("carol GET /api/state?%s: %d %.300s", q, r.code, r.body)
		}
	}
	// The owner twin: acme reads its own live state.
	if r := f.do(f.alice, "GET", "/api/workflows/"+orgAcmeW+"/state", nil); !strings.Contains(r.body, "acme-live-step") {
		t.Errorf("alice lost her own live step state: %d %.300s", r.code, r.body)
	}
}

// No one but an organization (in its own namespace) or the operator names a
// project or workflow with "--" on an install with organizations.
func TestOrgNoOneSquatsAnOrgStoredName(t *testing.T) {
	orgOnBothStores(t, testOrgNoOneSquatsAnOrgStoredName)
}

func testOrgNoOneSquatsAnOrgStoredName(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, p := range []string{orgSoloP, "local"} {
		if err := f.st.SetMember(context.Background(), store.MemberProject, p, f.carol.u.ID, store.ProjectAdmin); err != nil {
			t.Fatal(err)
		}
	}
	name := orgAcme + "--x"
	if r := f.do(f.carol, "PUT", "/api/workflows/"+name+"?project="+orgSoloP, orgDef(name)); r.code != 400 {
		t.Errorf("carol saving workflow %q: got %d, want 400: %.200s", name, r.code, r.body)
	}
	if f.eng.Definitions()[name] != nil {
		t.Errorf("carol's %q exists", name)
	}
	// Without "--" she saves as before; the operator may use it.
	if r := f.do(f.carol, "PUT", "/api/workflows/plain-x?project="+orgSoloP, orgDef("plain-x")); r.code != 200 {
		t.Errorf("carol saving plain-x: %d %.200s", r.code, r.body)
	}
	if r := f.do(f.root, "PUT", "/api/workflows/op--x?project="+orgSoloP, orgDef("op--x")); r.code != 200 {
		t.Errorf("the operator saving op--x: %d %.200s", r.code, r.body)
	}
}

// A workflow's state goes with it; a project's with the project; and a
// project bound to a tenant keeps its workflows' state under their bound
// names.
func TestOrgStateGoesWithItsWorkflowAndProject(t *testing.T) {
	orgOnBothStores(t, testOrgStateGoesWithItsWorkflowAndProject)
}

func testOrgStateGoesWithItsWorkflowAndProject(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	count := func(scope, name string, prefix bool) int {
		var vs []store.StateVar
		var err error
		if prefix {
			vs, err = f.st.ListStateByPrefix(ctx, scope, name)
		} else {
			vs, err = f.st.ListState(ctx, scope, name)
		}
		if err != nil {
			t.Fatal(err)
		}
		return len(vs)
	}
	// A local workflow deleted: its state rows go.
	if r := f.do(f.root, "PUT", "/api/workflows/tmp-wf", orgDef("tmp-wf")); r.code != 200 {
		t.Fatalf("saving tmp-wf: %d %.200s", r.code, r.body)
	}
	_ = f.st.PutState(ctx, "workflow", "tmp-wf", "k", "v")
	_ = f.st.PutState(ctx, "step", "tmp-wf/a", "k", "v")
	if r := f.do(f.root, "DELETE", "/api/workflows/tmp-wf", nil); r.code != 200 {
		t.Fatalf("deleting tmp-wf: %d %.200s", r.code, r.body)
	}
	if n := count("workflow", "tmp-wf", false) + count("step", "tmp-wf/", true); n != 0 {
		t.Errorf("a deleted workflow left %d state rows", n)
	}
	// A project removed: its state rows go.
	_ = f.st.PutState(ctx, "step", orgAcmeP+"/"+orgAcmeW+"/a", "k", "v")
	if r := f.do(f.root, "DELETE", "/api/projects/"+orgAcmeP, nil); r.code != 200 {
		t.Fatalf("removing acme-app: %d %.200s", r.code, r.body)
	}
	if n := count("project", orgAcmeP, false) + count("step", orgAcmeP+"/", true) + count("workflow", orgAcmeP+"/", true); n != 0 {
		t.Errorf("a removed project left %d state rows", n)
	}
	// A project bound: its workflows' bare-keyed state moves to the bound
	// key, so nothing bare (the default tenant's) is left of it.
	_ = f.st.PutState(ctx, "workflow", "solo-wf", "k", "solo-before-bind")
	_ = f.st.PutState(ctx, "step", "solo-wf/a", "k", "solo-step-before-bind")
	if r := f.do(f.root, "POST", "/api/tenants/"+orgAcme+"/projects", map[string]any{"project": orgSoloP}); r.code/100 != 2 {
		t.Fatalf("binding solo-app: %d %.200s", r.code, r.body)
	}
	if count("workflow", "solo-wf", false)+count("step", "solo-wf/", true) != 0 ||
		count("workflow", orgSoloP+"/solo-wf", false) != 1 || count("step", orgSoloP+"/solo-wf/", true) != 1 {
		t.Errorf("binding did not move solo-wf's state to %s/solo-wf", orgSoloP)
	}
}

// ---- lows ----

// "--" in a name: 400 to a person who may create there, 403 to one who may
// not (authorization refuses first, as for any create they may not make).
func TestOrgSeparatorRefusalCodes(t *testing.T) { orgOnBothStores(t, testOrgSeparatorRefusalCodes) }

func testOrgSeparatorRefusalCodes(t *testing.T) {
	f := newOrgFixture(t, "")
	name := orgAcme + "--x"
	if r := f.do(f.carol, "PUT", "/api/workflows/"+name+"?project="+orgSoloP, orgDef(name)); r.code != 403 {
		t.Errorf("carol (no role) saving %q: got %d, want 403", name, r.code)
	}
	if r := f.do(f.carol, "POST", "/api/projects", map[string]any{"name": name, "create": true}); r.code != 403 {
		t.Errorf("carol creating project %q: got %d, want 403", name, r.code)
	}
	if err := f.st.SetMember(context.Background(), store.MemberProject, orgSoloP, f.carol.u.ID, store.ProjectAdmin); err != nil {
		t.Fatal(err)
	}
	if r := f.do(f.carol, "PUT", "/api/workflows/"+name+"?project="+orgSoloP, orgDef(name)); r.code != 400 {
		t.Errorf("carol (project admin) saving %q: got %d, want 400", name, r.code)
	}
}

// A project named "acme--y" that an operator made before organizations
// blocks acme's "y"; the refusal is the same answer as any refused create
// and never names the stored name or says it exists.
func TestOrgCreateRefusalNamesNothing(t *testing.T) {
	orgOnBothStores(t, testOrgCreateRefusalNamesNothing)
}

func testOrgCreateRefusalNamesNothing(t *testing.T) {
	f := newOrgFixture(t, "")
	if _, err := f.eng.CreateProject(context.Background(), orgAcme+"--y", ""); err != nil {
		t.Fatal(err)
	}
	squat := f.do(f.alice, "POST", "/api/projects", map[string]any{"name": "y", "create": true})
	if squat.code != 400 || strings.Contains(squat.body, "--y") || strings.Contains(squat.body, "exist") {
		t.Errorf("alice creating y over a pre-org acme--y: %d %.200s", squat.code, squat.body)
	}
	if r := f.do(f.alice, "POST", "/api/projects", map[string]any{"name": "z", "create": true}); r.code != 201 {
		t.Fatalf("alice creating z: %d %.200s", r.code, r.body)
	}
	again := f.do(f.alice, "POST", "/api/projects", map[string]any{"name": "z", "create": true})
	if again.code != squat.code || strings.TrimSpace(again.body) != strings.TrimSpace(squat.body) {
		t.Errorf("two refusals differ: %d %s / %d %s", squat.code, squat.body, again.code, again.body)
	}
}

// A binding whose state cannot move is refused: the project stays unbound
// and its state where it was.
func TestOrgBindIsRefusedWhenStateCannotMove(t *testing.T) {
	orgOnBothStores(t, testOrgBindIsRefusedWhenStateCannotMove)
}

func testOrgBindIsRefusedWhenStateCannotMove(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	if err := f.st.PutState(ctx, "workflow", "solo-wf", "k", "solo-bare"); err != nil {
		t.Fatal(err)
	}
	if orgStoreKind == "pg" {
		execSQL(t, f.st, "CREATE FUNCTION refuse_state() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$")
		execSQL(t, f.st, "CREATE TRIGGER refuse_state BEFORE INSERT ON state_vars FOR EACH ROW EXECUTE FUNCTION refuse_state()")
		t.Cleanup(func() {
			_, _ = f.st.DB().Exec("DROP TRIGGER IF EXISTS refuse_state ON state_vars")
			_, _ = f.st.DB().Exec("DROP FUNCTION IF EXISTS refuse_state()")
		})
	} else {
		execSQL(t, f.st, "CREATE TRIGGER refuse_state BEFORE INSERT ON state_vars BEGIN SELECT RAISE(ABORT, 'refused'); END")
	}
	if r := f.do(f.root, "POST", "/api/tenants/"+orgAcme+"/projects", map[string]any{"project": orgSoloP}); r.code/100 == 2 {
		t.Errorf("a binding whose state could not move went through: %d %.200s", r.code, r.body)
	}
	if tp := f.tenantProjects(t, orgAcme); strings.Contains(strings.Join(tp, ","), orgSoloP) {
		t.Errorf("solo-app was bound anyway: %v", tp)
	}
	if vs, err := f.st.ListState(ctx, "workflow", "solo-wf"); err != nil || len(vs) != 1 {
		t.Errorf("solo-wf's state moved or vanished: %v %v", vs, err)
	}
}

// An org-admin deletes her own tenant's workflow, and its state goes with it.
func TestOrgAdminDeletesHerWorkflowAndItsState(t *testing.T) {
	orgOnBothStores(t, testOrgAdminDeletesHerWorkflowAndItsState)
}

func testOrgAdminDeletesHerWorkflowAndItsState(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	key := orgAcmeP + "/" + orgAcmeW
	_ = f.st.PutState(ctx, "workflow", key, "k", "acme-doomed")
	_ = f.st.PutState(ctx, "step", key+"/a", "k", "acme-doomed-step")
	if r := f.do(f.alice, "DELETE", "/api/workflows/"+orgAcmeW, nil); r.code != 200 {
		t.Fatalf("alice deleting her own %s: %d %.200s", orgAcmeW, r.code, r.body)
	}
	if f.eng.Definitions()[orgAcmeW] != nil || f.eng.Definitions()[key] != nil {
		t.Errorf("%s is still loaded", orgAcmeW)
	}
	wf, _ := f.st.ListState(ctx, "workflow", key)
	steps, _ := f.st.ListStateByPrefix(ctx, "step", key+"/")
	if len(wf)+len(steps) != 0 {
		t.Errorf("the deleted workflow left %d state rows", len(wf)+len(steps))
	}
	// globex's workflow of another name is untouched.
	if f.eng.Definitions()[orgGlobexW] == nil {
		t.Errorf("globex's workflow went too")
	}
}

// ---- re-binding moves nobody else's state ----

func orgStateCount(t *testing.T, st *store.Store, scope, name string, prefix bool) int {
	t.Helper()
	var vs []store.StateVar
	var err error
	if prefix {
		vs, err = st.ListStateByPrefix(context.Background(), scope, name)
	} else {
		vs, err = st.ListState(context.Background(), scope, name)
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(vs)
}

// Binding acme's bound project to globex is refused (409) and moves none of
// acme's state; binding it to acme again changes nothing.
func TestOrgRebindMovesNoState(t *testing.T) { orgOnBothStores(t, testOrgRebindMovesNoState) }

func testOrgRebindMovesNoState(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	key := orgAcmeP + "/" + orgAcmeW
	_ = f.st.PutState(ctx, "workflow", key, "k", "acme-bound")
	_ = f.st.PutState(ctx, "step", key+"/a", "k", "acme-bound-step")
	counts := func() (int, int) {
		return orgStateCount(t, f.st, "workflow", key, false) + orgStateCount(t, f.st, "step", key+"/", true),
			orgStateCount(t, f.st, "workflow", orgAcmeW, false) + orgStateCount(t, f.st, "step", orgAcmeW+"/", true)
	}
	// (The fixture also holds a bare row of acme-only from before its
	// project was bound; it must stay exactly as it is too.)
	q0, bare0 := counts()
	check := func(what string) {
		t.Helper()
		if q, bare := counts(); q != q0 || bare != bare0 {
			t.Errorf("%s: acme's state qualified %d (was %d), bare %d (was %d)", what, q, q0, bare, bare0)
		}
	}
	if r := f.do(f.root, "POST", "/api/tenants/"+orgGlobex+"/projects", map[string]any{"project": orgAcmeP}); r.code != 409 {
		t.Errorf("binding acme's project to globex: got %d, want 409: %.200s", r.code, r.body)
	}
	check("after a refused re-bind to another tenant")
	if r := f.do(f.root, "POST", "/api/tenants/"+orgAcme+"/projects", map[string]any{"project": orgAcmeP}); r.code != 200 {
		t.Errorf("binding acme's project to acme again: got %d, want 200: %.200s", r.code, r.body)
	}
	check("after a re-bind to the same tenant")
}

// A failure part way through moving a project's state undoes exactly what
// this request moved: a row that was already under the bound name before is
// left there.
func TestOrgFailedBindUndoesOnlyItsOwnMoves(t *testing.T) {
	orgOnBothStores(t, testOrgFailedBindUndoesOnlyItsOwnMoves)
}

func testOrgFailedBindUndoesOnlyItsOwnMoves(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	qualified := orgSoloP + "/solo-wf"
	_ = f.st.PutState(ctx, "workflow", qualified, "pre", "already-qualified")
	// The same key under both names: the move leaves the qualified one (it
	// does not overwrite), and the undo must not delete it.
	_ = f.st.PutState(ctx, "workflow", qualified, "same", "qualified-same")
	_ = f.st.PutState(ctx, "workflow", "solo-wf", "same", "bare-same")
	_ = f.st.PutState(ctx, "workflow", "solo-wf", "k", "bare-wf")
	_ = f.st.PutState(ctx, "step", "solo-wf/a", "k", "bare-step")
	// Step rows cannot be written: the workflow row moves, then the step
	// row fails.
	if orgStoreKind == "pg" {
		execSQL(t, f.st, "CREATE FUNCTION refuse_step() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.scope = 'step' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$")
		execSQL(t, f.st, "CREATE TRIGGER refuse_step BEFORE INSERT ON state_vars FOR EACH ROW EXECUTE FUNCTION refuse_step()")
		t.Cleanup(func() {
			_, _ = f.st.DB().Exec("DROP TRIGGER IF EXISTS refuse_step ON state_vars")
			_, _ = f.st.DB().Exec("DROP FUNCTION IF EXISTS refuse_step()")
		})
	} else {
		execSQL(t, f.st, "CREATE TRIGGER refuse_step BEFORE INSERT ON state_vars WHEN NEW.scope = 'step' BEGIN SELECT RAISE(ABORT, 'refused'); END")
	}
	if r := f.do(f.root, "POST", "/api/tenants/"+orgAcme+"/projects", map[string]any{"project": orgSoloP}); r.code/100 == 2 {
		t.Fatalf("the binding went through: %d %.200s", r.code, r.body)
	}
	if tp := f.tenantProjects(t, orgAcme); strings.Contains(strings.Join(tp, ","), orgSoloP) {
		t.Errorf("solo-app was bound anyway: %v", tp)
	}
	vs, _ := f.st.ListState(ctx, "workflow", qualified)
	got := map[string]string{}
	for _, v := range vs {
		got[v.Key] = v.Value
	}
	if len(got) != 2 || got["pre"] != "already-qualified" || got["same"] != "qualified-same" {
		t.Errorf("the rows already under %s: %v, want pre and same, untouched", qualified, got)
	}
	if v, ok, _ := f.st.GetState(ctx, "workflow", "solo-wf", "same"); !ok || v != "bare-same" {
		t.Errorf("the bare 'same' row after the undo: %q %v, want bare-same", v, ok)
	}
	if n := orgStateCount(t, f.st, "workflow", "solo-wf", false) + orgStateCount(t, f.st, "step", "solo-wf/", true); n != 3 {
		t.Errorf("solo-wf's bare rows after the undo: %d, want 3", n)
	}
}

// A person in no organization and with no role writing to a workflow gets
// the same answer for one of another tenant and one that never existed.
func TestOrgTenantlessWriteToForeignOrMissingWorkflowIsAlike(t *testing.T) {
	orgOnBothStores(t, testOrgTenantlessWriteToForeignOrMissingWorkflowIsAlike)
}

func testOrgTenantlessWriteToForeignOrMissingWorkflowIsAlike(t *testing.T) {
	f := newOrgFixture(t, "")
	for _, c := range []struct{ method, sub string }{{"DELETE", ""}, {"POST", "/runs"}, {"POST", "/dryrun"}, {"DELETE", "/memory"}} {
		a := f.do(f.carol, c.method, "/api/workflows/"+orgGlobexW+c.sub, map[string]any{})
		b := f.do(f.carol, c.method, "/api/workflows/never-existed"+c.sub, map[string]any{})
		if a.code != b.code || strings.TrimSpace(a.body) != strings.TrimSpace(b.body) {
			t.Errorf("carol %s %s: another tenant's %d %s / never existed %d %s", c.method, c.sub, a.code, a.body, b.code, b.body)
		}
	}
}

// Two binds of one unbound project to two tenants at the same moment: one
// wins, and every one of its workflows' state rows ends under the bound
// names — the loser's undo must not move the winner's rows back.
func TestOrgConcurrentBindsLeaveTheWinnersStateBound(t *testing.T) {
	orgOnBothStores(t, testOrgConcurrentBindsLeaveTheWinnersStateBound)
}

func testOrgConcurrentBindsLeaveTheWinnersStateBound(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	for round := 0; round < 10; round++ {
		project := fmt.Sprintf("race-%d", round)
		src, err := f.eng.CreateProject(ctx, project, "")
		if err != nil {
			t.Fatal(err)
		}
		wf := fmt.Sprintf("race-wf-%d", round)
		orgYAML(t, src.Dir, wf+".yaml", orgWF(wf, ""))
		if err := f.eng.ReloadDefinitions(); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 4; i++ {
			_ = f.st.PutState(ctx, "workflow", wf, fmt.Sprintf("k%d", i), "v")
			_ = f.st.PutState(ctx, "step", fmt.Sprintf("%s/s%d", wf, i), "k", "v")
		}
		codes := make(chan int, 2)
		var wg sync.WaitGroup
		for _, tenant := range []string{orgAcme, orgGlobex} {
			wg.Add(1)
			go func(tenant string) {
				defer wg.Done()
				req := httptest.NewRequest("POST", "/api/tenants/"+tenant+"/projects", strings.NewReader(`{"project":"`+project+`"}`))
				req.Header.Set("Content-Type", "application/json")
				req = orgAs(req, f.root)
				w := httptest.NewRecorder()
				f.h.ServeHTTP(w, req)
				codes <- w.Code
			}(tenant)
		}
		wg.Wait()
		close(codes)
		ok, conflict := 0, 0
		for c := range codes {
			switch c {
			case 200:
				ok++
			case 409:
				conflict++
			}
		}
		if ok != 1 || conflict != 1 {
			t.Fatalf("round %d: %d wins and %d refusals, want exactly one each", round, ok, conflict)
		}
		bare := orgStateCount(t, f.st, "workflow", wf, false) + orgStateCount(t, f.st, "step", wf+"/", true)
		bound := orgStateCount(t, f.st, "workflow", project+"/"+wf, false) + orgStateCount(t, f.st, "step", project+"/"+wf+"/", true)
		if bare != 0 || bound != 8 {
			t.Errorf("round %d: the winner's state: bare %d (want 0), bound %d (want 8)", round, bare, bound)
		}
	}
}
