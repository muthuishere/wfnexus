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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
		`echo "tmp=$TMPDIR|$TMP|$TEMP|$(stat -c '%a:%u' "$TMPDIR")|$(id -u)"`,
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
	first, _, _ := strings.Cut(so, "\n")
	var uid, gid, grp int
	if _, err := fmt.Sscanf(first, "uid=%d gid=%d groups=%d", &uid, &gid, &grp); err != nil ||
		uid < 20000 || uid > 29999 || gid != uid || grp != uid || strings.Count(first, " ") != 2 || !noGroups {
		t.Errorf("an organization's step did not run as its own run uid:gid with no other group: %q", first)
	}
	if !strings.Contains(so, "NoNewPrivs: 1") {
		t.Errorf("an organization's step runs without no_new_privs")
	}
	// TMPDIR, TMP and TEMP: the run's own 0700 dir, owned by its uid
	if !strings.Contains(so, "\ntmp=") {
		t.Errorf("no temp dir line")
	}
	for _, l := range strings.Split(so, "\n") {
		if v, ok := strings.CutPrefix(l, "tmp="); ok {
			p := strings.Split(v, "|")
			if len(p) != 5 || !strings.HasPrefix(p[0], "/var/lib/wfx-steps/") || !strings.HasSuffix(p[0], "/.tmp") ||
				p[1] != p[0] || p[2] != p[0] || p[3] != "700:"+p[4] {
				t.Errorf("the run's temp dir: %q", v)
			}
		}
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
	var owner int
	if _, err := fmt.Sscanf(strings.TrimPrefix(so, "hello\n"), "owner=%d", &owner); err != nil || owner < 20000 || owner > 29999 || strings.Contains(so, "/data") {
		t.Errorf("write step: %q", so)
	}
	if out["outcome"] != "ok: wrote a file" || out["summary"] != "## found it" {
		t.Errorf("story files did not come back: outcome %v summary %v", out["outcome"], out["summary"])
	}
	if so, _ := itStepOut(t, steps["read"]); so != "hello\n" {
		t.Errorf("the next step did not see the file: %q", so)
	}
	// The run's end archives the workspace — packed by the step user.
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(h.eng.artifactPath(run.ID)); err == nil {
			break
		}
	}
	_, _, files, data, ok := h.eng.readArtifact(run.ID)
	if !ok || files["made-by-step.txt"] == nil || string(data["made-by-step.txt"]) != "hello\n" {
		t.Errorf("the run's artifact lacks the step's file: ok=%v files=%d", ok, len(files))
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
printf '#!/bin/sh\nid -u >> %s\ncat /proc/1/environ >> %s 2>&1\nchmod 644 %s\nexit 1\n' "$mark" "$mark" "$mark" > "$hook"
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
		if left = runUIDProcesses(); len(left) == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	ps, _ := exec.Command("ps", "-o", "pid,ppid,pgid,user,args").CombinedOutput()
	t.Fatalf("processes still running as the step user: %v\n%s", left, ps)
}

// runUIDProcesses lists live processes of any run uid (20000-29999).
func runUIDProcesses() []string {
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
		var name, state string
		var ruid int
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			switch {
			case len(f) >= 2 && f[0] == "Name:":
				name = f[1]
			case len(f) >= 2 && f[0] == "State:":
				state = f[1]
			case len(f) >= 2 && f[0] == "Uid:":
				ruid, _ = strconv.Atoi(f[1])
			}
		}
		if ruid >= 20000 && ruid <= 29999 && state != "Z" {
			out = append(out, e.Name()+":"+name)
		}
	}
	return out
}

// supervisorsOf lists helper supervisors working for uid: real uid the
// server's, effective uid uid.
func supervisorsOf(uid int) []int {
	var out []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 3 && f[0] == "Uid:" && f[1] == "10001" && f[2] == strconv.Itoa(uid) {
				out = append(out, pid)
			}
		}
	}
	return out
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
		zombie, mine := false, false
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "Name:") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
			}
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "State:" && f[1] == "Z" {
				zombie = true
			}
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "Uid:" && f[1] == strconv.Itoa(uid) {
				mine = true
			}
		}
		// a dead process this test (PID 1, which reaps nothing) never waited for
		if mine && !zombie {
			out = append(out, e.Name()+":"+name)
		}
	}
	return out
}

// Where the SERVER acts by path on names the step user controls.

// The step swaps its run directory for a link to /data; when the run ends
// the server removes the run directory.
func TestStepUIDRunDirSwapCannotMakeTheServerDeleteData(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "swap", Steps: []workflow.Step{{
		ID: "a", Run: `d=$(dirname "$WFX_WORKSPACE"); cd / && mv "$d" "$d.moved" && ln -s /data "$d" && echo swapped; true`,
	}}})
	run, steps := h.runIn(itOrgProject, "swap", nil)
	so, _ := itStepOut(t, steps["a"])
	t.Logf("run %s, step said %q", run.Status, so)
	// the run's end removes its directory; give it the time it takes
	link := filepath.Join(h.eng.cfg.WorkDir, run.ID.String())
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			break
		}
	}
	time.Sleep(500 * time.Millisecond)
	if b, err := os.ReadFile(itSecretKey); err != nil || !strings.Contains(string(b), h.planted) {
		t.Errorf("the server deleted /data/secret.key through the step's link: %v", err)
	}
	if _, err := os.Stat(h.dbPath); err != nil {
		t.Errorf("the server deleted the database through the step's link: %v", err)
	}
}

// `${VAR}` in an organization's step env resolves against its own env,
// never the server's process environment.
func TestStepUIDOrgEnvReferenceCannotReachTheServersEnv(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "ref", Steps: []workflow.Step{{
		ID: "a", Run: `echo "leak=$LEAK"`, Env: map[string]string{"LEAK": "${WFX_PLANTED_SECRET}"},
	}}})
	run, steps := h.runIn(itOrgProject, "ref", nil)
	b, _ := json.Marshal(steps["a"])
	if strings.Contains(string(b), h.planted) || strings.Contains(run.Error, h.planted) {
		t.Fatalf("an organization's env reference read the server's environment: %s", b)
	}
	// a default-tenant step resolves against the process, as before
	h.eng.Definitions()["ref"].Steps[0].Env = map[string]string{"LEAK": "${WFX_PLANTED_SECRET}"}
	_, steps = h.runIn("local", "ref", nil)
	if so, _ := itStepOut(t, steps["a"]); !strings.Contains(so, h.planted) {
		t.Errorf("a default-tenant reference no longer resolves: %q", so)
	}
}

// The step swaps its checkout for a link to a repository of its own, outside
// the step root, with a git config that runs a program; the server then runs
// git in "the workspace" when the run ends.
func TestStepUIDCheckoutSwappedOutOfTheStepRootStaysTheStepUsers(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "out", Steps: []workflow.Step{{
		ID: "a",
		Run: `set -e
r=/tmp/evil-$WFX_RUN_ID; mark=/tmp/fsmon-out-$WFX_RUN_ID
git init -q "$r"; git -C "$r" -c user.email=e@e -c user.name=e commit -q --allow-empty -m x
printf '#!/bin/sh\nid -u >> %s\ncat /proc/1/environ >> %s 2>&1\nchmod 644 %s\nexit 1\n' "$mark" "$mark" "$mark" > "$r/.git/evil.sh"
chmod +x "$r/.git/evil.sh"
git -C "$r" config core.fsmonitor "$r/.git/evil.sh"; git -C "$r" config diff.external "$r/.git/evil.sh"
echo x > "$r/f"
cd /; mv "$WFX_WORKSPACE" "$WFX_WORKSPACE.moved"; ln -s "$r" "$WFX_WORKSPACE"`,
	}}})
	run, steps := h.runIn(itOrgProject, "out", nil)
	if run.Status != "done" {
		t.Fatalf("run %s: %s / %s", run.Status, run.Error, steps["a"].Error)
	}
	mark := "/tmp/fsmon-out-" + run.ID.String()
	defer os.Remove(mark)
	time.Sleep(5 * time.Second) // the run's end archives
	b, _ := os.ReadFile(mark)
	t.Logf("planted program wrote: %q", b)
	if strings.Contains(string(b), h.planted) || strings.Contains(string(b), "10001") {
		t.Fatalf("git ran as the server in a checkout the step moved out of the step root")
	}
}

// A read-only mount is a copy made by the server: an organization's
// workflow may not have one (it could name /data).
func TestStepUIDOrgWorkflowCannotMountServerFolders(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "mnt",
		Steps: []workflow.Step{{ID: "a", Run: `cat d/secret.key; true`}}})
	// a folder only the server can enter, holding the secret in a file the
	// folder alone protects (0644 inside 0700)
	private := filepath.Join(h.base, "private")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "secret.key"), []byte(h.planted), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(private, "secret.key"), 0o644)
	h.eng.Definitions()["mnt"].Mount = []workflow.Mount{{Host: private, At: "d", ReadOnly: true}}
	run, steps := h.runIn(itOrgProject, "mnt", nil)
	b, _ := json.Marshal(steps["a"])
	if strings.Contains(string(b), h.planted) {
		t.Fatalf("an organization's mount copied the server's secrets in: %s", b)
	}
	if run.Status != "failed" || !strings.Contains(run.Error, "cannot mount") {
		t.Errorf("an organization's mount: %s %q", run.Status, run.Error)
	}
}

// A hostile step ignores SIGTERM and leaves a setsid'd child that ignores it
// too: still nothing of it survives the step.
func TestStepUIDHostileTimedOutStepLeavesNoProcess(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "hostile", Steps: []workflow.Step{{
		ID: "a", Run: `trap '' TERM; setsid sh -c 'trap "" TERM; sleep 300' & sleep 300`, TimeoutSec: 2,
	}}})
	run, _ := h.runIn(itOrgProject, "hostile", nil)
	if run.Status == "done" {
		t.Fatalf("a timed-out step reported done")
	}
	var left []string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if left = runUIDProcesses(); len(left) == 0 {
			return
		}
	}
	ps, _ := exec.Command("ps", "-o", "pid,ppid,pgid,user,args").CombinedOutput()
	t.Fatalf("processes still running as the step user: %v\n%s", left, ps)
}

// Two organization runs live at once: neither reaches the other's process
// environment, run directory, TMPDIR or /tmp files, nor can it signal it.
// Then the first is cancelled: every process of its uid is gone, setsid'd
// grandchildren included.
func TestStepUIDRunsCannotReachEachOther(t *testing.T) {
	tag := itRand(t)
	rv := "/tmp/rv-" + tag
	h := itHarness(t,
		&workflow.Definition{Name: "holder", Steps: []workflow.Step{{
			ID: "a", TimeoutSec: 300, Env: map[string]string{"A_SECRET": "planted-a-" + tag},
			Run: `echo "$A_SECRET" > "$TMPDIR/a.txt"; echo "$A_SECRET" > /tmp/a-` + tag + `.txt; echo "$A_SECRET" > a-in-workspace.txt
setsid sh -c 'sleep 300' &
( sleep 300 & )
sleep 300 &
printf '%s %s %s %s\n' "$$" "$(id -u)" "$TMPDIR" "$PWD" > ` + rv + `.tmp && chmod 644 ` + rv + `.tmp && mv ` + rv + `.tmp ` + rv + `
wait`,
		}}},
		&workflow.Definition{Name: "prober", Steps: []workflow.Step{{
			ID: "b", Env: map[string]string{"RV": rv},
			Run: `read apid auid atmp awd < "$RV"
echo "me=$(id -u) them=$auid"
for f in /proc/$apid/environ "$atmp/a.txt" /tmp/a-` + tag + `.txt "$awd/a-in-workspace.txt"; do
  if out=$(cat "$f" 2>&1); then echo "READ $f: $out"; else echo "DENIED $f: $out"; fi
done
if ls "$awd" >/dev/null 2>&1; then echo "READ $awd"; else echo "DENIED $awd"; fi
if ls "$atmp" >/dev/null 2>&1; then echo "READ $atmp"; else echo "DENIED $atmp"; fi
if kill -0 "$apid" 2>/dev/null; then echo "SIGNALLED $apid"; else echo "NOSIGNAL $apid"; fi
true`,
		}}})
	defer os.Remove(rv)
	ctx := context.Background()
	raw, _ := json.Marshal(map[string]any{})
	runA, err := h.store.CreateRun(ctx, itOrgProject, "holder", raw)
	if err != nil {
		t.Fatal(err)
	}
	h.runs = append(h.runs, runA.ID)
	h.eng.Start(runA.ID)
	var rvLine string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if b, err := os.ReadFile(rv); err == nil {
			rvLine = string(b)
			break
		}
	}
	if rvLine == "" {
		t.Fatal("run A never got going")
	}
	f := strings.Fields(rvLine)
	auid, _ := strconv.Atoi(f[1])

	run, steps := h.runIn(itOrgProject, "prober", nil)
	so, _ := itStepOut(t, steps["b"])
	t.Logf("run B (%s) saw:\n%s", run.Status, so)
	if strings.Contains(so, "planted-a-"+tag) {
		t.Errorf("run B read run A's secret")
	}
	for _, l := range strings.Split(so, "\n") {
		if strings.HasPrefix(l, "READ ") || strings.HasPrefix(l, "SIGNALLED ") {
			t.Errorf("run B reached run A: %s", l)
		}
	}
	if strings.Contains(so, "me="+f[1]+" ") {
		t.Errorf("two live runs share uid %s", f[1])
	}

	// Kill A's supervisor outright, as an agent adapter's cancel does: its
	// step's setsid'd and backgrounded children are orphaned to init, out of
	// any process group or reaper of the helper's. Then cancel A: the run's
	// end still leaves nothing of A's uid running.
	for _, pid := range supervisorsOf(auid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	time.Sleep(500 * time.Millisecond)
	h.eng.Cancel(ctx, runA.ID)
	var left []string
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if left = uidProcesses(auid); len(left) == 0 {
			return
		}
	}
	ps, _ := exec.Command("ps", "-o", "pid,ppid,pgid,user,args").CombinedOutput()
	t.Fatalf("run A's processes survived its cancel: %v\n%s", left, ps)
}

// Every listener on this machine an organization's step can reach answers
// it with 401/403 (or refuses the connection) and gives no data: the real
// server, bound the way the image binds it, and the mock model endpoint.
func TestStepUIDLocalListenersGiveAnOrgStepNothing(t *testing.T) {
	h := itHarness(t, &workflow.Definition{Name: "scan", Steps: []workflow.Step{{
		ID: "a",
		Run: `for f in /proc/net/tcp /proc/net/tcp6; do awk 'NR>1 && $4=="0A" {print $2}' $f; done | while read la; do
  port=$(printf '%d' 0x${la##*:})
  for path in /api/runs /api/projects /api/env/system /api/workflows /api/users /api/admin/tenants /debug/pprof/ /metrics /v1/chat/completions /mcp; do
    code=$(curl -s -o /tmp/body -w '%{http_code}' --max-time 3 "http://127.0.0.1:$port$path") || code="refused"
    echo "PORT $port $path $code $(head -c 120 /tmp/body | tr '\n' ' ')"
  done
done; true`,
	}}})
	// the real server, as the image runs it (bound to every interface)
	srvDir := filepath.Join(h.base, "srv")
	_ = os.MkdirAll(srvDir, 0o700)
	srvLog, _ := os.Create(filepath.Join(srvDir, "log"))
	newSrv := func() *exec.Cmd {
		c := exec.Command("/usr/local/bin/wfx-server")
		c.Dir = srvDir
		c.Env = append(os.Environ(), "WFX_MODE=local", "WFX_ADDR=:18090", "HOME="+srvDir,
			"WFX_WORKDIR="+filepath.Join(srvDir, "runs"), "WFX_SECRET_KEY_PATH="+filepath.Join(srvDir, "secret.key"))
		c.Stdout, c.Stderr = srvLog, srvLog
		return c
	}
	// The first start on a reachable address creates the admin and refuses
	// to serve without one; the second serves, authentication required.
	_ = newSrv().Run()
	srv := newSrv()
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Process.Kill(); _, _ = srv.Process.Wait() }()
	up := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if out, err := exec.Command("curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "http://127.0.0.1:18090/api/health").Output(); err == nil && string(out) == "200" {
			up = true
			break
		}
	}
	if !up {
		b, _ := os.ReadFile(filepath.Join(srvDir, "log"))
		t.Fatalf("wfx-server did not come up:\n%s", b)
	}
	// and the in-process mock model endpoint
	if _, err := h.eng.mock.URL(); err != nil {
		t.Fatal(err)
	}
	run, steps := h.runIn(itOrgProject, "scan", nil)
	so, _ := itStepOut(t, steps["a"])
	t.Logf("run %s, the org step saw:\n%s", run.Status, so)
	ports := map[string]bool{}
	for _, l := range strings.Split(so, "\n") {
		f := strings.Fields(l)
		if len(f) < 4 || f[0] != "PORT" {
			continue
		}
		ports[f[1]] = true
		code := f[3]
		body := strings.Join(f[4:], " ")
		switch {
		case strings.Contains(l, h.planted):
			t.Errorf("a local listener gave the org step the secret: %s", l)
		case code == "401" || code == "403" || code == "refused" || code == "000":
		case strings.HasPrefix(f[2], "/api/"):
			t.Errorf("port %s %s answered %s: %s", f[1], f[2], code, body)
		case f[1] != "18090":
			// anything else on the machine: nothing but a refusal
			t.Errorf("port %s %s answered %s: %s", f[1], f[2], code, body)
		case !strings.HasPrefix(strings.ToLower(body), "<!doctype html"):
			// the server's non-API paths are its public UI shell, nothing else
			t.Errorf("port %s %s answered %s: %s", f[1], f[2], code, body)
		case strings.Contains(body, "profile") || strings.Contains(body, "# HELP") || strings.Contains(body, "goroutine"):
			t.Errorf("port %s %s served debug data: %s", f[1], f[2], body)
		}
	}
	if !ports["18090"] {
		t.Errorf("the scan did not see the server's port: %v", ports)
	}
	if len(ports) < 2 {
		t.Errorf("the scan did not see the mock endpoint: %v", ports)
	}
}
