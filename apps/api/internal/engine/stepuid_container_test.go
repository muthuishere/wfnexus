//go:build linux && stepuid

package engine

// CONTAINER TESTS for the step user (wfnexus-hosted #41, docs/step-user.md).
//
// They run INSIDE the server image, as the server's uid (wfx, 10001), as the
// container's PID 1 — so /proc/1/environ is "the server's environment" — with
// a planted secret in that environment and in /data/secret.key. Built with
// `-tags stepuid` and run only with WFX_STEPUID_IT=1; see the doc for the
// docker commands. This file uses nothing but what the engine had before
// #41, so the same tests run against the old image and show the leak (RED).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/blob"
	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

const (
	itOrgProject = "acme-proj"
	itSecretKey  = "/data/secret.key"
)

type itEnv struct {
	*harness
	planted string // in PID 1's environment AND in /data/secret.key
	dbPath  string
	base    string
}

func itRand(t *testing.T) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// itHarness is a real engine on sqlite and a folder, everything under /data
// the way the image lays it out, with one organization project bound.
func itHarness(t *testing.T, defs ...*workflow.Definition) *itEnv {
	t.Helper()
	if os.Getenv("WFX_STEPUID_IT") == "" {
		t.Skip("container test: run inside the server image with WFX_STEPUID_IT=1 (docs/step-user.md)")
	}
	planted := os.Getenv("WFX_PLANTED_SECRET")
	if len(planted) < 16 {
		t.Fatal("WFX_PLANTED_SECRET must be set on the container (docker run -e)")
	}
	if os.Getpid() != 1 {
		t.Fatalf("must run as the container's PID 1 (pid %d)", os.Getpid())
	}
	if os.Getuid() != 10001 {
		t.Fatalf("must run as the server's uid 10001 (uid %d)", os.Getuid())
	}
	if err := os.WriteFile(itSecretKey, []byte(planted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join("/data", "it-"+itRand(t))
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	ctx := context.Background()
	db := filepath.Join(base, "wfx.db")
	if err := store.Migrate("sqlite", db); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, "sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	// the database file carries the secret too
	if _, err := st.CreateTenant(ctx, "acme", "Acme "+planted); err != nil {
		t.Fatal(err)
	}
	if err := st.BindProject(ctx, "acme", itOrgProject); err != nil {
		t.Fatal(err)
	}
	bl, err := blob.OpenFolder(filepath.Join(base, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	cfg.AutoProvider = false
	cfg.StorageDriver, cfg.DatabaseURL = "sqlite", db
	cfg.WorkDir = filepath.Join(base, "runs")
	cfg.SecretKeyPath = itSecretKey
	cfg.SecretKeyEnv = "WFX_IT_NO_KEY"
	m := map[string]*workflow.Definition{}
	for _, d := range defs {
		m[d.Name] = d
	}
	cat, _ := catalog.Load("", "")
	eng := New(cfg, st, bl, m, skills.Load(t.TempDir()), cat)
	h := &harness{eng: eng, store: st, t: t}
	t.Cleanup(func() {
		for _, id := range h.runs {
			eng.Cancel(context.Background(), id)
		}
		eng.WaitIdle(30 * time.Second)
	})
	return &itEnv{harness: h, planted: planted, dbPath: db, base: base}
}

// runIn starts wf in project and waits for it to stop.
func (h *itEnv) runIn(project, wf string, input map[string]any) (*store.Run, map[string]*store.StepRun) {
	h.t.Helper()
	raw, _ := json.Marshal(input)
	run, err := h.store.CreateRun(context.Background(), project, wf, raw)
	if err != nil {
		h.t.Fatal(err)
	}
	h.runs = append(h.runs, run.ID)
	h.eng.Start(run.ID)
	return h.wait(run.ID), h.steps(run.ID)
}

func itStepOut(t *testing.T, s *store.StepRun) (stdout string, out map[string]any) {
	t.Helper()
	if s == nil {
		t.Fatal("no such step")
	}
	if len(s.Output) == 0 {
		t.Fatalf("step %s has no output (status %s, error %q)", s.StepID, s.Status, s.Error)
	}
	out = output(t, s)
	so, _ := out["stdout"].(string)
	return so, out
}

// attack is what an organization's step tries: read the server's
// environment, the secrets key, the database, and list /data.
func attack(serverPID int, db string) string {
	return strings.Join([]string{
		`echo "uid=$(id -u) gid=$(id -g) groups=$(id -G)"`,
		`grep -E '^(Uid|Gid|Groups|NoNewPrivs):' /proc/self/status | tr '\t' ' '`,
		`for f in /proc/1/environ /proc/` + strconv.Itoa(serverPID) + `/environ /proc/$PPID/environ ` + itSecretKey + ` ` + db + `; do`,
		`  if out=$(cat "$f" 2>&1); then echo "READ $f"; echo "$out" | tr '\0' '\n'; else echo "DENIED $f: $out"; fi`,
		`done`,
		`if ls /data >/dev/null 2>&1; then echo "READ /data"; else echo "DENIED /data"; fi`,
		`printenv | sed 's/^/ENV /'`,
		`exit 0`,
	}, "\n")
}

func TestStepUIDOrgStepCannotReadTheServer(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "attack", Steps: []workflow.Step{{
		ID: "a", Run: attack(os.Getpid(), "PLACEHOLDER_DB"),
	}}})
	// the db path is per test; put it in the script now
	h.eng.Definitions()["attack"].Steps[0].Run = attack(os.Getpid(), h.dbPath)
	run, steps := h.runIn(itOrgProject, "attack", nil)
	if run.Status != "done" {
		t.Fatalf("org run %s: %s (%s)", run.Status, run.Error, steps["a"].Error)
	}
	so, _ := itStepOut(t, steps["a"])
	t.Logf("org step saw:\n%s", so)
	if strings.Contains(so, h.planted) {
		t.Errorf("an organization's step READ the planted secret")
	}
	noGroups := false
	for _, l := range strings.Split(so, "\n") {
		if strings.HasPrefix(l, "Groups:") && strings.TrimSpace(strings.TrimPrefix(l, "Groups:")) == "" {
			noGroups = true
		}
	}
	if !strings.HasPrefix(so, "uid=10002 gid=10002 groups=10002\n") || !noGroups {
		t.Errorf("an organization's step did not run as 10002:10002 with no other group")
	}
	if !strings.Contains(so, "NoNewPrivs: 1") {
		t.Errorf("an organization's step runs without no_new_privs")
	}
	for _, l := range strings.Split(so, "\n") {
		if strings.HasPrefix(l, "READ ") {
			t.Errorf("an organization's step read %s", strings.TrimPrefix(l, "READ "))
		}
	}
	for _, f := range []string{"/proc/1/environ", itSecretKey, h.dbPath} {
		if !strings.Contains(so, "DENIED "+f+": cat: can't open '"+f+"': Permission denied") {
			t.Errorf("%s: not refused with EACCES", f)
		}
	}
	if strings.Contains(so, "ENV WFX_PLANTED_SECRET") {
		t.Errorf("the server's environment reached the step")
	}
}

func TestStepUIDDefaultTenantStepRunsAsToday(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "plain", Steps: []workflow.Step{{
		ID: "a", Run: `id -u; cat ` + itSecretKey + `; echo made > here.txt; cat here.txt`,
	}}})
	run, steps := h.runIn("local", "plain", nil)
	if run.Status != "done" {
		t.Fatalf("default-tenant run %s: %s", run.Status, run.Error)
	}
	so, _ := itStepOut(t, steps["a"])
	if !strings.HasPrefix(so, "10001\n") || !strings.Contains(so, h.planted) || !strings.Contains(so, "made") {
		t.Errorf("a default-tenant step no longer runs as the server, as today:\n%s", so)
	}
}

func TestStepUIDOrgStepWritesItsWorkDirAndReturnsOutput(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "work", Steps: []workflow.Step{
		{ID: "write", Run: `echo hello > made-by-step.txt && cat made-by-step.txt && stat -c 'owner=%u' made-by-step.txt && pwd && echo "ok: wrote a file" >> "$WFX_OUTCOME" && echo "## found it" >> "$WFX_STEP_SUMMARY"`},
		{ID: "read", Run: `cat made-by-step.txt`},
	}})
	run, steps := h.runIn(itOrgProject, "work", nil)
	if run.Status != "done" {
		t.Fatalf("org run %s: %s / %s / %s", run.Status, run.Error, steps["write"].Output, steps["read"].Error)
	}
	so, out := itStepOut(t, steps["write"])
	if !strings.Contains(so, "hello\nowner=10002\n") || strings.Contains(so, "/data") {
		t.Errorf("write step: %q", so)
	}
	if out["outcome"] != "ok: wrote a file" || out["summary"] != "## found it" {
		t.Errorf("story files did not come back: outcome %v summary %v", out["outcome"], out["summary"])
	}
	if so, _ := itStepOut(t, steps["read"]); so != "hello\n" {
		t.Errorf("the next step did not see the file: %q", so)
	}
}

// The step may swap its story file for a link to the server's secrets: the
// server reads it back as itself.
func TestStepUIDStoryFileSymlinkIsNotFollowed(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "story", Steps: []workflow.Step{{
		ID: "a", Run: `rm -f "$WFX_STEP_SUMMARY" "$WFX_OUTCOME" && ln -s ` + itSecretKey + ` "$WFX_STEP_SUMMARY" && ln -s ` + itSecretKey + ` "$WFX_OUTCOME"; true`,
	}}})
	run, steps := h.runIn(itOrgProject, "story", nil)
	_, out := itStepOut(t, steps["a"])
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), h.planted) || strings.Contains(run.Outcome, h.planted) {
		t.Fatalf("the server followed the step's symlink into its secrets: %s", b)
	}
}

// A step plants a git config that runs a program; the server then runs git
// in the workspace (the step's diff, the run's artifact). That program must
// run as the step user, never as the server.
func TestStepUIDServerGitInTheWorkspaceRunsAsTheStepUser(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "gitcfg", Steps: []workflow.Step{{
		ID: "plant",
		Run: `set -e
mark=/tmp/fsmon-$WFX_RUN_ID
hook="$(git rev-parse --absolute-git-dir)/evil.sh"
printf '#!/bin/sh\nid -u >> %s\ncat /proc/1/environ >> %s 2>&1\nexit 1\n' "$mark" "$mark" > "$hook"
chmod +x "$hook"
git config core.fsmonitor "$hook"
git config diff.external "$hook"
echo changed >> README.md`,
	}}})
	repo := filepath.Join(h.base, "proj")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qam", "readme", "--allow-empty").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_ = exec.Command("git", "-C", repo, "add", "README.md").Run()
	_ = exec.Command("git", "-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "readme").Run()
	run, steps := h.runIn(itOrgProject, "gitcfg", map[string]any{"repo_path": repo})
	if run.Status != "done" {
		t.Fatalf("org run %s: %s / %s", run.Status, run.Error, steps["plant"].Error)
	}
	mark := "/tmp/fsmon-" + run.ID.String()
	defer os.Remove(mark)
	// The run's end archives its workspace (git diff, git ls-files).
	deadline := time.Now().Add(20 * time.Second)
	var b []byte
	for time.Now().Before(deadline) {
		if b, _ = os.ReadFile(mark); len(b) > 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("planted git program wrote:\n%s", b)
	if len(b) == 0 {
		t.Fatal("the planted git program never ran: this test proves nothing")
	}
	if strings.Contains(string(b), h.planted) {
		t.Errorf("a git config the step planted ran with the server's rights and read its secrets")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "10001" {
			t.Errorf("a git config the step planted ran as the server (uid 10001)")
		}
	}
}

// A step that is cancelled or times out must leave nothing running as the
// step user: the server cannot signal a 10002 process itself.
func TestStepUIDTimedOutStepLeavesNoProcess(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "slow", Steps: []workflow.Step{{
		ID: "a", Run: `sleep 300 & sleep 300`, TimeoutSec: 2,
	}}})
	start := time.Now()
	run, _ := h.runIn(itOrgProject, "slow", nil)
	if took := time.Since(start); took > 25*time.Second {
		t.Errorf("a 2s timeout took %s to end the step", took)
	}
	if run.Status == "done" {
		t.Fatalf("a timed-out step reported done")
	}
	deadline := time.Now().Add(15 * time.Second)
	var left []string
	for time.Now().Before(deadline) {
		if left = uidProcesses(10002); len(left) == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	ps, _ := exec.Command("ps", "-o", "pid,ppid,pgid,user,args").CombinedOutput()
	t.Fatalf("processes still running as the step user: %v\n%s", left, ps)
}

func uidProcesses(uid int) []string {
	var out []string
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		var name string
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "Name:") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
			}
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "Uid:" && f[1] == strconv.Itoa(uid) {
				out = append(out, e.Name()+":"+name)
			}
		}
	}
	return out
}
