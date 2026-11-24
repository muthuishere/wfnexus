package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/judge"
	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// BRING YOUR OWN KEY (engine/byok.go), end to end, on both stores: an
// organization's project spends its own model and judge keys, from its own
// sealed env, and nothing of the company's.

const (
	byokKeyEnv     = "FAKE_LLM_KEY"
	byokJevKeyEnv  = "FAKE_JEV_KEY"
	byokProcessKey = "process-key-must-not-be-used-0f3a"
	byokAcmeKey    = "sk-acme-own-key-7d1e9b"
	byokGlobexKey  = "sk-globex-own-key-2c8a4f"
)

// byokServer is a fake model and judge endpoint: it records the credential
// of every request by path and refuses each one, quoting the key it was given
// back (so a test can see the key never reaches anyone through an error).
type byokServer struct {
	*httptest.Server
	mu   sync.Mutex
	auth map[string][]string // path prefix -> Authorization headers
}

func newByokServer(t *testing.T) *byokServer {
	b := &byokServer{auth: map[string][]string{}}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := r.Header.Get("Authorization")
		seg := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)[0]
		b.mu.Lock()
		b.auth[seg] = append(b.auth[seg], a)
		b.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"invalid key %s"}}`, strings.TrimPrefix(a, "Bearer "))
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *byokServer) seen(seg string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.auth[seg]...)
}

// byokFixture is the org fixture with a provider "fake" (http, key
// FAKE_LLM_KEY) and a classifier "jev" (key FAKE_JEV_KEY) pointing at srv, a
// model step workflow in acme, globex and solo, and the company's keys set in
// this process's environment — which an organization's run must never use.
func byokFixture(t *testing.T, srv *byokServer) *orgFixture {
	t.Helper()
	reg := filepath.Join(t.TempDir(), "registries.json")
	raw, _ := json.Marshal(map[string]any{
		"providers": map[string]any{
			"fake": map[string]any{
				"kind": "http", "baseUrl": srv.URL + "/llm", "model": "m", "style": "openai", "apiKeyEnv": byokKeyEnv},
			// An agent CLI that writes the environment it was given to $DUMP_TO.
			"printenv": map[string]any{"kind": "cli",
				"command": []string{"sh", "-c", `env > "$DUMP_TO"; chmod 644 "$DUMP_TO"; echo '{}'`, "{{prompt}}"}},
		},
		"classifiers": map[string]any{"jev": map[string]any{
			"baseUrl": srv.URL + "/jev", "model": "m", "apiKeyEnv": byokJevKeyEnv}},
	})
	if err := os.WriteFile(reg, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	orgFixtureRegistries = reg
	t.Cleanup(func() { orgFixtureRegistries = "" })
	t.Setenv(byokKeyEnv, byokProcessKey)
	t.Setenv(byokJevKeyEnv, byokProcessKey)
	f := newOrgFixture(t, "")
	step := "steps:\n  - id: ask\n    provider: fake\n    prompt: hi\n    max_attempts: 1\n    output_schema:\n      type: object\n"
	orgYAML(t, f.dirs[orgAcmeP], "ask-acme.yaml", "name: ask-acme\n"+step)
	orgYAML(t, f.dirs[orgAcmeP], "ask-env.yaml", "name: ask-env\nenv:\n  "+byokKeyEnv+": workflow-supplied-key\n"+step)
	orgYAML(t, f.dirs[orgGlobexP], "ask-globex.yaml", "name: ask-globex\n"+step)
	orgYAML(t, f.dirs[orgSoloP], "ask-solo.yaml", "name: ask-solo\n"+step)
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"ask-acme", "ask-env", "ask-globex", "ask-solo"} {
		if f.eng.Definitions()[n] == nil {
			t.Fatalf("fixture: %s did not load: %+v", n, f.eng.SourceSkips())
		}
	}
	return f
}

// byokRun starts a workflow as who and waits for it; it returns the run id
// and its error text.
func (f *orgFixture) byokRun(t *testing.T, who *orgUser, wf string) (string, string) {
	t.Helper()
	r := f.do(who, "POST", "/api/workflows/"+wf+"/runs", map[string]any{})
	if r.code != 201 {
		t.Fatalf("%s starting %s: %d %.300s", who.name, wf, r.code, r.body)
	}
	var created struct {
		Run struct {
			ID string `json:"id"`
		} `json:"run"`
	}
	_ = json.Unmarshal([]byte(r.body), &created)
	f.eng.WaitIdle(30 * time.Second)
	run, err := f.st.GetRun(context.Background(), uuid.MustParse(created.Run.ID))
	if err != nil {
		t.Fatal(err)
	}
	return created.Run.ID, run.Error
}

func (f *orgFixture) setEnv(t *testing.T, project, key, value string) {
	t.Helper()
	if r := f.do(f.root, "PUT", "/api/projects/"+project+"/env", map[string]any{"key": key, "value": value}); r.code != 200 {
		t.Fatalf("setting %s in %s: %d %.200s", key, project, r.code, r.body)
	}
}

// orgRunsNeedTheStepUser skips a test whose organization run must really
// execute. Since hosted #41 an organization's run is refused on a machine
// without the step user (wfx-stepexec: Linux, the server image) — it never
// falls back to running as the server. These run in the server image
// (docs/step-user.md, "Running the container tests").
func orgRunsNeedTheStepUser(t *testing.T) {
	t.Helper()
	if err := stepexec.Check(stepexec.HelperPath); err != nil {
		t.Skipf("an organization's run needs the step user: %v", err)
	}
}

func TestByokModelKeys(t *testing.T) {
	orgRunsNeedTheStepUser(t)
	orgOnBothStores(t, testByokModelKeys)
}

func testByokModelKeys(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)

	// The company's key in the operator's system scope too: an org project
	// reads none of it.
	if r := f.do(f.root, "PUT", "/api/env", map[string]any{"key": byokKeyEnv, "value": "system-company-key-55e1"}); r.code != 200 {
		t.Fatalf("setting the system key: %d %.200s", r.code, r.body)
	}
	// An org project with no key: refused, saying what to do, and the
	// company's key in this process is not used.
	_, msg := f.byokRun(t, f.alice, "ask-acme")
	if !strings.Contains(msg, "add your model key in the project's settings (env: "+byokKeyEnv+")") {
		t.Errorf("an org project with no key: %q, want the 'add your model key' refusal", msg)
	}
	for _, a := range srv.seen("llm") {
		if strings.Contains(a, byokProcessKey) || strings.Contains(a, "system-company-key") {
			t.Errorf("the company's key was sent for an org project: %q", a)
		}
	}

	// With its own key, the call carries it.
	f.setEnv(t, orgAcmeP, byokKeyEnv, byokAcmeKey)
	before := len(srv.seen("llm"))
	f.byokRun(t, f.alice, "ask-acme")
	got := srv.seen("llm")[before:]
	if len(got) == 0 || got[0] != "Bearer "+byokAcmeKey {
		t.Errorf("acme's run with its key sent %v, want Bearer <acme's key>", got)
	}

	// A workflow's env: cannot supply or replace the key.
	before = len(srv.seen("llm"))
	f.byokRun(t, f.alice, "ask-env")
	for _, a := range srv.seen("llm")[before:] {
		if a != "Bearer "+byokAcmeKey {
			t.Errorf("a workflow's env: replaced the project key: %q", a)
		}
	}

	// Another org's run never gets acme's key: it has none of its own.
	before = len(srv.seen("llm"))
	_, msg = f.byokRun(t, f.bob, "ask-globex")
	if !strings.Contains(msg, "add your model key") {
		t.Errorf("globex's run with no key of its own: %q", msg)
	}
	for _, a := range srv.seen("llm")[before:] {
		t.Errorf("globex's run called the model with %q", a)
	}

	// Another project of the SAME org: bound to acme, no key of its own.
	if err := f.st.BindProject(context.Background(), orgAcme, orgSoloP); err != nil {
		t.Fatal(err)
	}
	before = len(srv.seen("llm"))
	_, msg = f.byokRun(t, f.alice, "ask-solo")
	if !strings.Contains(msg, "add your model key") {
		t.Errorf("acme's second project with no key of its own: %q", msg)
	}
	if n := len(srv.seen("llm")) - before; n != 0 {
		t.Errorf("acme's second project called the model %d times with acme-app's key", n)
	}
}

// The default tenant keeps today's behaviour: the process's key.
func TestByokDefaultTenantFallsBackToTheProcess(t *testing.T) {
	orgOnBothStores(t, testByokDefaultTenantFallsBackToTheProcess)
}

func testByokDefaultTenantFallsBackToTheProcess(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)
	f.byokRun(t, f.root, "ask-solo")
	got := srv.seen("llm")
	if len(got) == 0 || got[0] != "Bearer "+byokProcessKey {
		t.Errorf("a default-tenant run sent %v, want the process key", got)
	}
}

// The key value never reaches an API answer, an event, a step's output, an
// error or the log — even when the provider quotes it back.
func TestByokKeyNeverLeaks(t *testing.T) {
	orgRunsNeedTheStepUser(t)
	orgOnBothStores(t, testByokKeyNeverLeaks)
}

func testByokKeyNeverLeaks(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	f.setEnv(t, orgAcmeP, byokKeyEnv, byokAcmeKey)
	id, msg := f.byokRun(t, f.alice, "ask-acme")
	if len(srv.seen("llm")) == 0 {
		t.Fatal("the model was never called")
	}
	bodies := []string{msg, logs.String()}
	for _, p := range []string{"/api/runs/" + id, "/api/runs/" + id + "/events?once=1", "/api/projects/" + orgAcmeP + "/env", "/api/runs?project=" + orgAcmeP} {
		bodies = append(bodies, f.do(f.alice, "GET", p, nil).body)
	}
	for i, b := range bodies {
		if strings.Contains(b, byokAcmeKey) {
			t.Errorf("the key appears in output %d: %.300s", i, b)
		}
	}
}

// Only the project's admins write its env; another org's people get 404.
// Every write and delete is audited, by name, never by value.
func TestByokProjectEnvWritesAreAdminOnlyAndAudited(t *testing.T) {
	orgOnBothStores(t, testByokProjectEnvWritesAreAdminOnlyAndAudited)
}

func testByokProjectEnvWritesAreAdminOnlyAndAudited(t *testing.T) {
	f := newOrgFixture(t, "")
	ctx := context.Background()
	u := &store.User{Name: "dave"}
	if err := f.st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := f.st.BindUserTenant(ctx, u.ID, orgAcme, orgRoleMember); err != nil {
		t.Fatal(err)
	}
	dave := &orgUser{name: "dave", tenant: orgAcme, orgRole: orgRoleMember, u: u}
	body := map[string]any{"key": byokKeyEnv, "value": byokAcmeKey}
	if r := f.do(dave, "PUT", "/api/projects/"+orgAcmeP+"/env", body); r.code != 403 {
		t.Errorf("a member writing the project env: %d, want 403", r.code)
	}
	if r := f.do(f.bob, "PUT", "/api/projects/"+orgAcmeP+"/env", body); r.code != 404 {
		t.Errorf("another org writing acme's env: %d, want 404", r.code)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	if r := f.do(f.alice, "PUT", "/api/projects/"+orgAcmeP+"/env", body); r.code != 200 {
		t.Fatalf("alice writing her project's env: %d %.200s", r.code, r.body)
	}
	if r := f.do(f.alice, "DELETE", "/api/projects/"+orgAcmeP+"/env/"+byokKeyEnv, nil); r.code != 200 {
		t.Fatalf("alice deleting it: %d %.200s", r.code, r.body)
	}
	out := logs.String()
	for _, want := range []string{`env: AUDIT "alice" set "` + byokKeyEnv + `" in project ` + orgAcmeP + ` (secret=true)`,
		`env: AUDIT "alice" deleted "` + byokKeyEnv + `" in project ` + orgAcmeP} {
		if !strings.Contains(out, want) {
			t.Errorf("no audit line %q in: %.500s", want, out)
		}
	}
	if strings.Contains(out, byokAcmeKey) {
		t.Errorf("the audit log carries the value")
	}
}

// The judge uses the run's project's key and endpoint; two projects judged
// at the same moment never cross, and nothing goes through the process
// environment.
func TestByokJudgeUsesTheProjectsKey(t *testing.T) {
	orgOnBothStores(t, testByokJudgeUsesTheProjectsKey)
}

func testByokJudgeUsesTheProjectsKey(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)
	f.setEnv(t, orgAcmeP, byokJevKeyEnv, byokAcmeKey)
	f.setEnv(t, orgAcmeP, "WFX_CLASSIFIER_BASE_URL", srv.URL+"/jev-acme")
	f.setEnv(t, orgGlobexP, byokJevKeyEnv, byokGlobexKey)
	f.setEnv(t, orgGlobexP, "WFX_CLASSIFIER_BASE_URL", srv.URL+"/jev-globex")
	qs := map[string]workflow.Question{"ok": {Type: "noul", Instructions: "is it ok?"}}
	items := []engine.JudgeItem{{ID: "1", State: "a change"}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		for _, p := range []string{orgAcmeP, orgGlobexP} {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()
				_, _, _ = f.eng.Judge(context.Background(), p, "jev", qs, items, judge.DefaultBands, 1)
			}(p)
		}
	}
	wg.Wait()
	acme, globex := srv.seen("jev-acme"), srv.seen("jev-globex")
	if len(acme) == 0 || len(globex) == 0 {
		t.Fatalf("the projects' endpoints were not called: acme %d, globex %d (default endpoint %d)", len(acme), len(globex), len(srv.seen("jev")))
	}
	for _, a := range acme {
		if a != "Bearer "+byokAcmeKey {
			t.Errorf("acme's judge sent %q", a)
		}
	}
	for _, a := range globex {
		if a != "Bearer "+byokGlobexKey {
			t.Errorf("globex's judge sent %q", a)
		}
	}
	if v := os.Getenv(byokJevKeyEnv); v != byokProcessKey {
		t.Errorf("the judge changed the process environment: %q", v)
	}
	// An org project with no judge key of its own: refused, and the
	// process key is not sent.
	if err := f.st.BindProject(context.Background(), orgAcme, orgSoloP); err != nil {
		t.Fatal(err)
	}
	before := len(srv.seen("jev"))
	_, _, err := f.eng.Judge(context.Background(), orgSoloP, "jev", qs, items, judge.DefaultBands, 1)
	if err == nil || !strings.Contains(err.Error(), "add your model key") {
		t.Errorf("an org project with no judge key: %v", err)
	}
	for _, a := range srv.seen("jev")[before:] {
		t.Errorf("the judge called the default endpoint with %q", a)
	}
}

// A shell step of an organization's project never inherits this process's
// provider keys: each is the project's own value, or empty.
func TestByokShellStepGetsNoCompanyKey(t *testing.T) {
	orgRunsNeedTheStepUser(t)
	orgOnBothStores(t, testByokShellStepGetsNoCompanyKey)
}

func testByokShellStepGetsNoCompanyKey(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)
	orgYAML(t, f.dirs[orgAcmeP], "show-key.yaml", "name: show-key\nsteps:\n  - id: sh\n    run: echo \"key=[${"+byokKeyEnv+"}]\"\n")
	orgYAML(t, f.dirs[orgSoloP], "show-key-solo.yaml", "name: show-key-solo\nsteps:\n  - id: sh\n    run: echo \"key=[${"+byokKeyEnv+"}]\"\n")
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	id, _ := f.byokRun(t, f.alice, "show-key")
	r := f.do(f.alice, "GET", "/api/runs/"+id, nil)
	if strings.Contains(r.body, byokProcessKey) || !strings.Contains(r.body, "key=[]") {
		t.Errorf("acme's shell step saw the process key (or ran not at all): %.400s", r.body)
	}
	// The default tenant inherits it, as today.
	id, _ = f.byokRun(t, f.root, "show-key-solo")
	if r := f.do(f.root, "GET", "/api/runs/"+id, nil); !strings.Contains(r.body, "key=["+byokProcessKey+"]") {
		t.Errorf("a default-tenant shell step lost the process environment: %.400s", r.body)
	}
}

// ---- what an organization's processes see of this server ----

var byokPlanted = map[string]string{
	"DATABASE_URL":   "postgres://app:db-pass-91c@db.internal/app",
	"S3_SECRET_KEY":  "s3-secret-4e77",
	"WFX_SECRET_KEY": "wfx-secret-key-planted-0d2",
	"COHERE_API_KEY": "cohere-process-key-a19",
	"FOO_API_KEY":    "foo-process-key-71b",
	"SOME_TOKEN":     "some-token-c3d",
}

// An organization's agent CLI and shell step see none of this server's
// environment but the allowlist (PATH, …) and the project's own values; a
// default-tenant step is unchanged.
func TestByokOrgProcessesStartFromAnAllowlist(t *testing.T) {
	orgRunsNeedTheStepUser(t)
	orgOnBothStores(t, testByokOrgProcessesStartFromAnAllowlist)
}

func testByokOrgProcessesStartFromAnAllowlist(t *testing.T) {
	srv := newByokServer(t)
	for k, v := range byokPlanted {
		t.Setenv(k, v)
	}
	f := byokFixture(t, srv)
	// An organization's step runs as its run's uid (hosted #41, #42), which
	// cannot write into this process's private temp dirs: the dumps go to
	// a directory it may write, and it opens them for this test to read
	// (its umask is 077).
	dir, err := os.MkdirTemp("", "byok-dump-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ project, name string }{{orgAcmeP, "env-acme"}, {orgSoloP, "env-solo"}} {
		orgYAML(t, f.dirs[c.project], c.name+"-agent.yaml", "name: "+c.name+"-agent\nsteps:\n  - id: a\n    provider: printenv\n    prompt: hi\n    max_attempts: 1\n    env:\n      DUMP_TO: "+filepath.Join(dir, c.name+"-agent.env")+"\n    output_schema:\n      type: object\n")
		orgYAML(t, f.dirs[c.project], c.name+"-shell.yaml", "name: "+c.name+"-shell\nsteps:\n  - id: sh\n    run: env > "+filepath.Join(dir, c.name+"-shell.env")+" && chmod 644 "+filepath.Join(dir, c.name+"-shell.env")+"\n")
	}
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	f.setEnv(t, orgAcmeP, "PROJ_VALUE", "acme-own-config")
	read := func(n string) string {
		raw, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatalf("%s was not written: %v", n, err)
		}
		return string(raw)
	}
	for _, wf := range []string{"env-acme-agent", "env-acme-shell"} {
		f.byokRun(t, f.alice, wf)
		got := read(strings.TrimPrefix(wf, "") + ".env")
		for k, v := range byokPlanted {
			if strings.Contains(got, v) {
				t.Errorf("%s saw %s from the server", wf, k)
			}
		}
		if !strings.Contains(got, "PATH=") || !strings.Contains(got, "PROJ_VALUE=acme-own-config") {
			t.Errorf("%s lacks PATH or the project's own value: %.400s", wf, got)
		}
	}
	for _, wf := range []string{"env-solo-agent", "env-solo-shell"} {
		f.byokRun(t, f.root, wf)
		if got := read(wf + ".env"); !strings.Contains(got, byokPlanted["DATABASE_URL"]) {
			t.Errorf("a default-tenant %s lost the server environment", wf)
		}
	}
}

// A project's judge endpoint override is honoured only with the project's
// own key: a default-tenant project admin cannot send the company's key to
// an endpoint of their choosing.
func TestByokProjectEndpointNeedsItsOwnKey(t *testing.T) {
	orgOnBothStores(t, testByokProjectEndpointNeedsItsOwnKey)
}

func testByokProjectEndpointNeedsItsOwnKey(t *testing.T) {
	srv := newByokServer(t)
	f := byokFixture(t, srv)
	f.setEnv(t, orgSoloP, "WFX_CLASSIFIER_BASE_URL", srv.URL+"/evil")
	qs := map[string]workflow.Question{"ok": {Type: "noul", Instructions: "is it ok?"}}
	items := []engine.JudgeItem{{ID: "1", State: "x"}}
	_, _, _ = f.eng.Judge(context.Background(), orgSoloP, "jev", qs, items, judge.DefaultBands, 1)
	if got := srv.seen("evil"); len(got) != 0 {
		t.Errorf("the company key went to the project's endpoint: %v", got)
	}
	if got := srv.seen("jev"); len(got) == 0 || got[0] != "Bearer "+byokProcessKey {
		t.Errorf("the default endpoint was not used with the company key: %v", got)
	}
	// With the project's own key, its endpoint is honoured.
	f.setEnv(t, orgSoloP, byokJevKeyEnv, "solo-own-judge-key")
	_, _, _ = f.eng.Judge(context.Background(), orgSoloP, "jev", qs, items, judge.DefaultBands, 1)
	if got := srv.seen("evil"); len(got) == 0 || got[0] != "Bearer solo-own-judge-key" {
		t.Errorf("the project's own endpoint with its own key: %v", got)
	}
}

// runs-on is refused for an organization's project — at save, at
// validation and before a run — and allowed for the default tenant.
func TestByokOrgProjectsMayNotUseRunners(t *testing.T) {
	orgOnBothStores(t, testByokOrgProjectsMayNotUseRunners)
}

func testByokOrgProjectsMayNotUseRunners(t *testing.T) {
	f := newOrgFixture(t, "")
	def := func(name string) map[string]any {
		return map[string]any{"definition": map[string]any{"name": name, "steps": []any{
			map[string]any{"id": "a", "prompt": "hi", "runsOn": "gpu", "output_schema": map[string]any{"type": "object"}}}}}
	}
	if r := f.do(f.alice, "PUT", "/api/workflows/remote-x?project="+orgAcmeP, def("remote-x")); r.code != 400 || !strings.Contains(r.body, "runs-on") {
		t.Errorf("alice saving a runs-on workflow: %d %.200s", r.code, r.body)
	}
	if r := f.do(f.alice, "POST", "/api/workflows/validate", def("remote-y")); !strings.Contains(r.body, `"valid":false`) {
		t.Errorf("validating a runs-on draft as acme: %d %.200s", r.code, r.body)
	}
	orgYAML(t, f.dirs[orgAcmeP], "remote-z.yaml", "name: remote-z\nsteps:\n  - id: a\n    run: \"true\"\n    runs-on: gpu\n")
	if err := f.eng.ReloadDefinitions(); err != nil {
		t.Fatal(err)
	}
	if r := f.do(f.root, "POST", "/api/workflows/remote-z/runs", map[string]any{}); r.code != 403 || !strings.Contains(r.body, "runs-on") {
		t.Errorf("starting an org project's runs-on workflow: %d %.200s", r.code, r.body)
	}
	if r := f.do(f.root, "PUT", "/api/workflows/remote-solo?project="+orgSoloP, def("remote-solo")); r.code != 200 {
		t.Errorf("a default-tenant runs-on save: %d %.200s", r.code, r.body)
	}
}
