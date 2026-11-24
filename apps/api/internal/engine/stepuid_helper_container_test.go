//go:build linux && stepuid

package engine

// The helper itself, and the agent paths, in the server image (see
// stepuid_container_test.go for how these run).

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/muthuishere/wfnexus/agentadapter"

	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
)

// itRunDir is a real organization run directory, made by the step user.
func itRunDir(t *testing.T, h *itEnv) string {
	t.Helper()
	id := uuid.New()
	dir, err := h.eng.orgRunDir(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.eng.removeOrgRunDir(filepath.Join(h.eng.cfg.WorkDir, id.String())) })
	return dir
}

// itRunUID is the uid a run directory was given.
func itRunUID(t *testing.T, dir string) string {
	t.Helper()
	uid, err := runUID(dir)
	if err != nil {
		t.Fatal(err)
	}
	return strconv.Itoa(uid)
}

// helper runs wfx-stepexec directly, as the server, with env as ITS OWN
// environment, and returns the exit code and combined output.
func helper(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	c := exec.Command(stepexec.HelperPath, args...)
	c.Env = env
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	err := c.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, b.String()
	case errors.As(err, &ee):
		return ee.ExitCode(), b.String()
	}
	t.Fatalf("helper did not run: %v", err)
	return -1, ""
}

func TestStepUIDHelperIsInstalledAndChecked(t *testing.T) {
	h := itHarness(t)
	if err := stepexec.Check(stepexec.HelperPath); err != nil {
		t.Fatalf("the image's helper fails its own check: %v", err)
	}
	if _, err := h.eng.orgExec(); err != nil {
		t.Fatalf("org steps refused in the image: %v", err)
	}
	// A /data the step user can read (a volume from an older image, a key
	// written 0644) is refused, not trusted.
	if err := os.Chmod("/data", 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod("/data", 0o700)
	if _, err := h.eng.orgExec(); err != nil {
		t.Fatalf("/data 0755 with only private files in it was refused: %v", err)
	}
	if err := os.Chmod(itSecretKey, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(itSecretKey, 0o600)
	if _, err := h.eng.orgExec(); err == nil || !strings.Contains(err.Error(), "readable by the step user") {
		t.Fatalf("org steps allowed with /data 0755: %v", err)
	}
	_ = os.Chmod(itSecretKey, 0o600)
	// An API bound to loopback asks no credentials: refused while
	// organizations' steps share the machine.
	h.eng.cfg.Addr = "127.0.0.1:8090"
	if _, err := h.eng.orgExec(); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("org steps allowed with a loopback-only API: %v", err)
	}
	h.eng.cfg.Addr = ":8090"
}

func TestStepUIDHelperCannotBeMadeToRunAsTheServerOrRoot(t *testing.T) {
	h := itHarness(t)
	wd := itRunDir(t, h)
	u := itRunUID(t, wd)
	run := func(env []string, args ...string) (int, string) {
		t.Helper()
		return helper(t, env, append([]string{"--uid", u}, args...)...)
	}
	id := []string{"/bin/sh", "-c", "id -u; id -g; id -G"}
	// 0. The uid: only the compiled range, whatever the mode.
	for _, bad := range []string{"0", "10001", "10002", "19999", "30000", "-1", "+20000", "020000", "65534", "4294967296"} {
		for _, args := range [][]string{
			append([]string{"--uid", bad, "--workdir", wd, "--"}, id...),
			{"--uid", bad, "--init", "x-" + itRand(t)},
			{"--uid", bad, "--kill"},
		} {
			if code, out := helper(t, nil, args...); code != stepexec.ExitUID {
				t.Errorf("%v: exit %d %q, want %d", args[:3], code, out, stepexec.ExitUID)
			}
		}
	}
	if code, out := helper(t, nil, append([]string{"--workdir", wd, "--"}, id...)...); code != stepexec.ExitUID {
		t.Errorf("no --uid: exit %d %q", code, out)
	}
	// 1. Its own environment cannot steer it: whatever a caller puts there,
	//    the child is 10002 and sees none of it.
	code, out := run([]string{"UID=0", "EUID=0", "USER=root", "WFX_STEP_UID=0", "WFX_STEP_UID=10001", "LD_PRELOAD=/nonexistent.so", "HOME=/root"},
		append([]string{"--workdir", wd, "--"}, id...)...)
	if code != 0 || out != u+"\n"+u+"\n"+u+"\n" {
		t.Errorf("env-steered helper: exit %d %q", code, out)
	}
	code, out = run([]string{"SECRET_IN_HELPER_ENV=leak"}, "--workdir", wd, "--", "/bin/sh", "-c", "printenv")
	if code != 0 || strings.Contains(out, "leak") {
		t.Errorf("the helper passed its own environment on: exit %d %q", code, out)
	}
	// 2. argv cannot name a user; anything but its own flags is refused.
	for _, args := range [][]string{
		append([]string{"--uid", "0", "--workdir", wd, "--"}, id...), // a second --uid
		append([]string{"--user", "wfx", "--workdir", wd, "--"}, id...),
		append([]string{"-u", "0", "--workdir", wd, "--"}, id...),
	} {
		if code, out := run(nil, args...); code != stepexec.ExitUsage {
			t.Errorf("%v: exit %d %q, want %d", args[:2], code, out, stepexec.ExitUsage)
		}
	}
	// 3. targets
	link := filepath.Join(wd, "bash")
	if code, out := run(nil, "--workdir", wd, "--", "/bin/sh", "-c", "ln -s /usr/local/bin/wfx-server bash"); code != 0 {
		t.Fatalf("link: %d %s", code, out)
	}
	for _, c := range []struct {
		argv []string
		want int
	}{
		{[]string{link, "--version"}, stepexec.ExitTargetSymlink},                        // a symlinked target
		{[]string{"/usr/local/bin/wfx-server", "--help"}, stepexec.ExitTargetNotAllowed}, // not allowlisted
		{[]string{stepexec.HelperPath, "--init", "x"}, stepexec.ExitTargetNotAllowed},    // itself
		{[]string{"/usr/bin/python3.12", "-c", "print(1)"}, stepexec.ExitTargetNotAllowed},
		{[]string{"/usr/bin/python3", "-c", "print(1)"}, stepexec.ExitTargetSymlink}, // -> python3.12
		{[]string{"/bin/su", "-c", "id"}, stepexec.ExitTargetSymlink},                // busybox applet by its own name is still busybox...
		{[]string{"bash", "-c", "id"}, stepexec.ExitTargetRelative},                  // relative
		{[]string{"./bash", "-c", "id"}, stepexec.ExitTargetRelative},
		{[]string{"/bin/../bin/bash", "-c", "id"}, stepexec.ExitTargetRelative},
	} {
		code, out := run(nil, append([]string{"--workdir", wd, "--"}, c.argv...)...)
		if c.argv[0] == "/bin/su" {
			// /bin/su is a busybox applet link: allowed as busybox, and
			// busybox su as a run uid with no_new_privs cannot become anyone.
			if strings.Contains(out, "uid=0") || strings.Contains(out, "uid=10001") {
				t.Errorf("su through busybox changed user: %q", out)
			}
			continue
		}
		if code != c.want {
			t.Errorf("%v: exit %d %q, want %d", c.argv, code, out, c.want)
		}
	}
	// 4. work dirs: outside the step root, the step root itself, another
	//    run's, through a symlink out. (The server cannot even make a
	//    directory in the step root: it is root's, 0711.)
	if err := os.Mkdir(filepath.Join(stepexec.StepRoot, "made-by-server-"+itRand(t)), 0o770); err == nil {
		t.Errorf("the server made a directory in the step root")
	}
	other := itRunDir(t, h)
	if itRunUID(t, other) == u {
		t.Fatalf("two live runs share uid %s", u)
	}
	out1 := filepath.Join(other, "out")
	if _, err := h.eng.orgExecFor(other); err != nil {
		t.Fatal(err)
	}
	if code, out := helper(t, nil, "--uid", itRunUID(t, other), "--workdir", other, "--", "/bin/sh", "-c", "ln -s /data out"); code != 0 {
		t.Fatalf("link: %d %s", code, out)
	}
	for _, c := range []struct {
		wd   string
		want int
	}{
		{"/data", stepexec.ExitWorkdir},
		{"/tmp", stepexec.ExitWorkdir},
		{stepexec.StepRoot, stepexec.ExitWorkdir},
		{out1, stepexec.ExitWorkdir},
		{"relative", stepexec.ExitWorkdir},
		{other, stepexec.ExitWorkdirOwner}, // another run's, with this run's uid
	} {
		if code, out := run(nil, append([]string{"--workdir", c.wd, "--"}, id...)...); code != c.want {
			t.Errorf("workdir %s: exit %d %q, want %d", c.wd, code, out, c.want)
		}
	}
	// 5. env files the helper (root) must not read for the caller
	priv := filepath.Join(h.base, "env-ok")
	if err := os.WriteFile(priv, []byte("A=1\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := run(nil, "--env-file", priv, "--workdir", wd, "--", "/bin/sh", "-c", "printenv A"); code != 0 || out != "1\n" {
		t.Errorf("a private env file: exit %d %q", code, out)
	}
	open := filepath.Join(h.base, "env-open")
	_ = os.WriteFile(open, []byte("A=1\x00"), 0o644)
	_ = os.Chmod(open, 0o644)
	keyLink := filepath.Join(h.base, "env-link")
	_ = os.Symlink(itSecretKey, keyLink)
	bad := filepath.Join(h.base, "env-bad")
	_ = os.WriteFile(bad, []byte("NOT A VAR\x00"), 0o600)
	for _, c := range []struct {
		path string
		want int
	}{
		{open, stepexec.ExitEnvFile},
		{keyLink, stepexec.ExitEnvFile},       // a symlink to the secrets key
		{"/etc/shadow", stepexec.ExitEnvFile}, // root's
		{"/proc/1/environ", stepexec.ExitEnvFile},
		{"/dev/zero", stepexec.ExitEnvFile},
		{"relative.env", stepexec.ExitEnvFile},
		{bad, stepexec.ExitEnvEntry},
	} {
		code, out := run(nil, "--env-file", c.path, "--workdir", wd, "--", "/bin/sh", "-c", "env")
		if code != c.want {
			t.Errorf("env file %s: exit %d %q, want %d", c.path, code, out, c.want)
		}
		if strings.Contains(out, h.planted) {
			t.Errorf("env file %s: the helper printed the secret", c.path)
		}
	}
	// 6. --init cannot reach outside the step root
	for _, name := range []string{"../data", "a/b", ".", ".."} {
		if code, out := run(nil, "--init", name); code != stepexec.ExitInit {
			t.Errorf("--init %q: exit %d %q", name, code, out)
		}
	}
	// 7. fds: nothing above 2 reaches the program
	f, err := os.Open(itSecretKey)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// both through the supervisor and straight into the child stage
	for _, pre := range [][]string{nil, {"--child-stage"}} {
		args := append(append([]string{}, pre...), "--uid", u, "--workdir", wd, "--", "/bin/sh", "-c", "ls /proc/self/fd; cat <&3")
		c := exec.Command(stepexec.HelperPath, args...)
		c.ExtraFiles = []*os.File{f}
		b, _ := c.CombinedOutput()
		if strings.Contains(string(b), h.planted) {
			t.Errorf("%v: an inherited descriptor reached the step: %q", pre, b)
		}
	}
}

// The agent paths: a one-shot CLI and the `bash` tool run as the step user.
func TestStepUIDAgentCLIAndBashToolRunAsTheStepUser(t *testing.T) {
	h := itHarness(t)
	wd := itRunDir(t, h)
	u := itRunUID(t, wd)
	org, err := h.eng.orgExecFor(wd)
	if err != nil {
		t.Fatal(err)
	}
	probe := "id -u; cat /proc/1/environ 2>&1 | tr '\\0' '\\n'; printenv"
	p := catalog.Provider{Name: "shcli", Kind: catalog.KindCLI, Command: []string{"/bin/sh", "-c", probe}}
	env := append(orgBaseEnv(wd), "STEP_VAR=given")
	ag, closeAgent, err := localAgent(p, "", wd, env, org)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAgent()
	reply, err := ag.Execute(context.Background(), agentadapter.Turn{Prompt: "hi", Workdir: wd})
	if err != nil {
		t.Fatalf("cli: %v", err)
	}
	if !strings.HasPrefix(reply, u+"\n") || strings.Contains(reply, h.planted) || !strings.Contains(reply, "STEP_VAR=given") {
		t.Errorf("agent CLI as the step user: %q", reply)
	}

	sh, drop, err := h.eng.orgBashShell(wd, map[string]string{"FROM_STEP": "yes"}, providerKeys{isolated: true})
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	all := []string{"bash", "read", "write", "edit", "glob", "grep", "apply_patch", "webfetch", "todowrite"}
	tk, err := h.eng.buildToolkit(withOrgShell(context.Background(), sh), "t", nil, all, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tk.Close()
	have := map[string]bool{}
	for _, tl := range tk.Tools() {
		have[tl.Name] = true
	}
	for _, n := range []string{"read", "write", "edit", "glob", "grep", "apply_patch"} {
		if have[n] {
			t.Errorf("an organization's agent has the server-side file tool %q", n)
		}
		// a call the model makes anyway is refused
		if res, err := tk.Execute(context.Background(), n, map[string]any{"path": itSecretKey, "pattern": "*", "content": "x"}); err == nil && !res.IsError {
			t.Errorf("a forced %s call ran: %q", n, res.Output)
		} else if strings.Contains(res.Output, h.planted) {
			t.Errorf("a forced %s call read the secret", n)
		}
	}
	if !have["bash"] {
		t.Fatal("an organization's agent lost its bash tool")
	}
	// the default tenant keeps them
	def, err := h.eng.buildToolkit(context.Background(), "t", nil, all, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer def.Close()
	if _, ok := def.Get("read"); !ok {
		t.Error("a default-tenant agent lost the read tool")
	}
	// the helper here inherits the server's whole environment (toolnexus
	// sets none): its /proc entry must be closed to the step too
	res, err := tk.Execute(context.Background(), "bash", map[string]any{"command": probe + "; cat /proc/$PPID/environ 2>&1 | tr '\\0' '\\n'", "workdir": wd})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Output, u+"\n") || strings.Contains(res.Output, h.planted) || !strings.Contains(res.Output, "FROM_STEP=yes") {
		t.Errorf("bash tool as the run's uid: %q", res.Output)
	}
}

// An attachment is read by the step user: a link to the server's secrets
// yields nothing, a file of the step's yields its bytes.
func TestStepUIDAttachmentIsReadByTheStepUser(t *testing.T) {
	h := itHarness(t)
	wd := itRunDir(t, h)
	org, err := h.eng.orgExecFor(wd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := org.asStep(context.Background(), wd, nil, "/bin/sh", "-c", "echo report > r.txt && ln -s "+itSecretKey+" leak.txt"); err != nil {
		t.Fatal(err)
	}
	p, done, err := h.eng.orgCopyOut(context.Background(), wd, filepath.Join(wd, "r.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if b, _ := os.ReadFile(p); string(b) != "report\n" {
		t.Errorf("copy of the step's file: %q", b)
	}
	if p, done, err := h.eng.orgCopyOut(context.Background(), wd, filepath.Join(wd, "leak.txt")); err == nil {
		b, _ := os.ReadFile(p)
		done()
		if strings.Contains(string(b), h.planted) {
			t.Fatal("an attachment link to the secrets key was read")
		}
	}
}
