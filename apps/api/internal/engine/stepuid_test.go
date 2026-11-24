package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muthuishere/wfnexus/agentadapter"

	"github.com/muthuishere/wfnexus/apps/api/internal/blob"
	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// stepUIDEngine is a real engine on sqlite with one organization project,
// on a machine with NO usable helper (a developer's machine, CI).
func stepUIDEngine(t *testing.T, def *workflow.Definition) (*Engine, *store.Store) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := filepath.Join(dir, "w.db")
	if err := store.Migrate("sqlite", db); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, "sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.CreateTenant(ctx, "acme", "Acme"); err != nil {
		t.Fatal(err)
	}
	if err := st.BindProject(ctx, "acme", "acme-proj"); err != nil {
		t.Fatal(err)
	}
	bl, err := blob.OpenFolder(filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	cfg.AutoProvider = false
	cfg.StorageDriver, cfg.DatabaseURL = "sqlite", db
	cfg.WorkDir = filepath.Join(dir, "runs")
	cat, _ := catalog.Load("", "")
	e := New(cfg, st, bl, map[string]*workflow.Definition{def.Name: def}, skills.Load(t.TempDir()), cat)
	t.Cleanup(func() { e.WaitIdle(10 * time.Second) })
	return e, st
}

func waitRun(t *testing.T, st *store.Store, run *store.Run) *store.Run {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		r, err := st.GetRun(context.Background(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		switch r.Status {
		case "done", "failed", "cancelled", "awaiting_approval", "needs_input":
			return r
		}
	}
	t.Fatal("run did not stop")
	return nil
}

// FAIL CLOSED: without the helper, an organization's step does not run at
// all — never as the server — and says why. A default-tenant step on the
// same machine runs exactly as before.
func TestAnOrganizationsStepIsRefusedWithoutTheStepUser(t *testing.T) {
	if stepexec.Check(stepHelper) == nil {
		t.Skip("this machine has a working helper; the container tests cover it")
	}
	mark := filepath.Join(t.TempDir(), "ran")
	e, st := stepUIDEngine(t, &workflow.Definition{Name: "w", Steps: []workflow.Step{{ID: "s", Run: "touch " + mark}}})
	ctx := context.Background()

	run, err := st.CreateRun(ctx, "acme-proj", "w", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	e.Start(run.ID)
	r := waitRun(t, st, run)
	if r.Status != "failed" || !strings.Contains(r.Error, "step user") {
		t.Fatalf("an organization's run without the helper: %s %q", r.Status, r.Error)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("an organization's step RAN without the step user")
	}

	run, _ = st.CreateRun(ctx, "local", "w", json.RawMessage(`{}`))
	e.Start(run.ID)
	if r := waitRun(t, st, run); r.Status != "done" {
		t.Fatalf("a default-tenant step stopped running: %s %q", r.Status, r.Error)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatal("the default-tenant step did not run")
	}
}

func TestOrgExecRefusesWithoutAUsableHelper(t *testing.T) {
	old := stepHelper
	t.Cleanup(func() { stepHelper = old })
	// an ordinary executable where the helper should be: not root's, not setuid
	stepHelper = filepath.Join(t.TempDir(), "wfx-stepexec")
	if err := os.WriteFile(stepHelper, []byte("#!/bin/sh\nexec \"$@\"\n"), 0o4750); err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: config.Config{WorkDir: t.TempDir()}}
	if _, err := e.orgExec(); err == nil {
		t.Fatal("a helper that is not setuid root was accepted")
	}
	if _, _, err := e.orgBashShell(t.TempDir(), nil, providerKeys{isolated: true}); err == nil {
		t.Fatal("the bash tool's shell was built without a usable helper")
	}
}

// The agent adapters start the helper; the real program follows `--`, with
// the arguments the adapter would have given it, in the same order.
func TestAgentCommandsAreWrappedInTheHelper(t *testing.T) {
	o := &orgExec{envDir: t.TempDir(), uid: 20007}
	wd := "/var/lib/wfx-steps/r/repo"
	a := agentadapter.OpenCode(agentadapter.CLI{})
	a.Env = []string{"STEP=1"}
	drop, err := o.wrapCommandAgent(a, wd)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	if a.Bin != stepHelper {
		t.Fatalf("bin %q", a.Bin)
	}
	got := strings.Join(a.Args, " ")
	if !strings.HasPrefix(got, "--uid 20007 --env-file ") || !strings.Contains(got, " --workdir "+wd+" -- /") || !strings.HasSuffix(got, "opencode run --standalone") {
		t.Fatalf("args %q", got)
	}
	for _, kv := range a.Env {
		if kv == "STEP=1" {
			t.Fatal("the step's env went into the helper's own environment, not its env file")
		}
	}
	envFile := a.Args[3]
	b, _ := os.ReadFile(envFile)
	if env, _ := stepexec.ParseEnv(b); strings.Join(env, ",") != "STEP=1" {
		t.Fatalf("env file %q", env)
	}
	if fi, _ := os.Stat(envFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode %v", fi.Mode())
	}
	drop()
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatal("the env file outlived the agent")
	}

	// ACP: the model flag sits right after the real binary, where the
	// adapter would have put it, and the protocol has nothing to choose.
	cfg := agentadapter.ACP{Bin: "/bin/sh", Argv: []string{"acp"}, ModelFlag: "--model", Model: "m1", ExtraArgs: []string{"--x"}, Env: []string{"K=v"}}
	drop, err = o.wrapACP(&cfg, wd)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	got = cfg.Bin + " " + strings.Join(cfg.Argv, " ")
	if !strings.HasPrefix(got, stepHelper+" --uid 20007 --env-file ") || !strings.HasSuffix(got, "-- /bin/sh --model m1 acp --x") {
		t.Fatalf("acp argv %q", got)
	}
	if cfg.ModelFlag != "" || cfg.Model != "" || cfg.ExtraArgs != nil || cfg.Cwd != wd {
		t.Fatalf("acp cfg %+v", cfg)
	}
}

func TestOnlyTheHelpersOwnRefusalCounts(t *testing.T) {
	err := exec.Command("sh", "-c", "exit 213").Run()
	if helperRefused(err, "the step's own stderr") != nil {
		t.Fatal("a step that exits 213 was read as a helper refusal")
	}
	r := helperRefused(err, "wfx-stepexec: env file is not owned by the caller (exit 213)\n")
	if r == nil || !strings.Contains(r.Error(), "env file") {
		t.Fatalf("helper refusal: %v", r)
	}
	if helperRefused(exec.Command("sh", "-c", "exit 0").Run(), "") != nil {
		t.Fatal("success read as a refusal")
	}
}

// An organization's `${VAR}` reads its own env only; the default tenant
// still reads this process's, as before.
func TestAnOrganizationsEnvReferencesNeverReadTheProcess(t *testing.T) {
	t.Setenv("WFX_TEST_SERVER_ONLY", "server-secret")
	env := map[string]string{"A": "${WFX_TEST_SERVER_ONLY}"}
	if got, err := resolveStepEnv(env, true); err == nil || strings.Contains(strings.Join(got, ","), "server-secret") {
		t.Fatalf("isolated: %v %v", got, err)
	}
	own := map[string]string{"TOKEN": "own-value", "A": "Bearer ${TOKEN}"}
	if got, err := resolveStepEnv(own, true); err != nil || strings.Join(got, ",") != "A=Bearer own-value,TOKEN=own-value" {
		t.Fatalf("isolated, own name: %v %v", got, err)
	}
	if got, err := resolveStepEnv(env, false); err != nil || strings.Join(got, ",") != "A=server-secret" {
		t.Fatalf("default tenant: %v %v", got, err)
	}
}

func TestOrgPathSeesThroughLinksIntoTheStepRoot(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "run")
	if err := os.Symlink(filepath.Join(stepexec.StepRoot, "r1"), link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(stepexec.StepRoot, "r1", "repo"), filepath.Join(link, "repo"), link} {
		if !orgPath(p) {
			t.Errorf("%s: not seen as an organization's", p)
		}
	}
	if orgPath(dir) || orgPath("") || orgPath("/var/lib/wfx-stepsX/r") {
		t.Error("a path outside the step root was taken for an organization's")
	}
}

func TestOrgDirOfReadsThePathNotTheDisk(t *testing.T) {
	root := stepexec.StepRoot
	for in, want := range map[string]string{
		root + "/r1/repo/x": root + "/r1",
		root + "/r1":        root + "/r1",
		root:                "",
		root + "/../etc":    "",
		root + "X/r1":       "",
		"/data/runs/r1":     "",
		"":                  "",
	} {
		if got := orgDirOf(in); got != want {
			t.Errorf("orgDirOf(%q) = %q, want %q", in, got, want)
		}
	}
	link := filepath.Join(t.TempDir(), "run")
	_ = os.Symlink(root+"/r2", link)
	if got := orgDirOf(filepath.Join(link, "repo", "calls")); got != root+"/r2" {
		t.Errorf("through the server's link: %q", got)
	}
}

func TestOrgToolkitWithholdsServerFileTools(t *testing.T) {
	all := []string{"bash", "read", "write", "edit", "glob", "grep", "apply_patch", "webfetch", "todowrite", "question"}
	c := withholdServerFileTools(skills.BuiltinAllowlist(all))
	for _, n := range []string{"read", "write", "edit", "glob", "grep", "apply_patch"} {
		if c.Tools[n] {
			t.Errorf("%s kept for an organization", n)
		}
	}
	for _, n := range []string{"bash", "webfetch", "todowrite", "question"} {
		if !c.Tools[n] {
			t.Errorf("%s withheld from an organization", n)
		}
	}
	// a tool the step did not ask for stays off
	if c := withholdServerFileTools(skills.BuiltinAllowlist([]string{"read"})); c.Tools["bash"] {
		t.Error("bash switched on for a step that did not ask for it")
	}
}

func TestLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:8090": true, "localhost:8090": true, "[::1]:8090": true, ":8090": false, "0.0.0.0:8090": false, "10.0.0.5:8090": false} {
		if loopbackAddr(addr) != want {
			t.Errorf("loopbackAddr(%q) != %v", addr, want)
		}
	}
}
