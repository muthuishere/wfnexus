package stepexec

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func code(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("not a refusal: %v", err)
	}
	return r.Code
}

func TestParse(t *testing.T) {
	ok := []string{"--uid", "20001", "--env-file", "/x/e", "--workdir", "/w", "--", "/bin/bash", "-c", "id"}
	r, err := Parse(ok)
	if err != nil || r.UID != 20001 || r.EnvFile != "/x/e" || r.Workdir != "/w" || strings.Join(r.Argv, " ") != "/bin/bash -c id" {
		t.Fatalf("parse: %+v %v", r, err)
	}
	// Everything after -- is the program's, flags included.
	r, err = Parse([]string{"--uid", "29999", "--workdir", "/w", "--", "/bin/sh", "--workdir", "--uid", "0"})
	if err != nil || len(r.Argv) != 4 || r.UID != 29999 {
		t.Fatalf("after --: %+v %v", r, err)
	}
	if r, err := Parse([]string{"--uid", "20000", "--init", "run-1"}); err != nil || r.Init != "run-1" || r.UID != 20000 {
		t.Fatalf("init: %+v %v", r, err)
	}
	if r, err := Parse([]string{"--uid", "20000", "--rmdir", "run-1"}); err != nil || r.Rmdir != "run-1" {
		t.Fatalf("rmdir: %+v %v", r, err)
	}
	if r, err := Parse([]string{"--kill", "--uid", "25000"}); err != nil || !r.Kill || r.UID != 25000 {
		t.Fatalf("kill: %+v %v", r, err)
	}
	run := func(uid string) []string { return []string{"--uid", uid, "--workdir", "/w", "--", "/bin/sh"} }
	cases := []struct {
		args []string
		want int
	}{
		// The uid: only the compiled range, spelled plainly.
		{run("0"), ExitUID},
		{run("10001"), ExitUID},
		{run("10002"), ExitUID},
		{run("19999"), ExitUID},
		{run("30000"), ExitUID},
		{run("-1"), ExitUID},
		{run("+20000"), ExitUID},
		{run("020000"), ExitUID},
		{run(" 20000"), ExitUID},
		{run("20000 "), ExitUID},
		{run("2e4"), ExitUID},
		{run("0x4e20"), ExitUID},
		{run("4294967296"), ExitUID}, // wraps to 0 in 32 bits
		{run("4294987296"), ExitUID}, // wraps to 20000 in 32 bits
		{run("root"), ExitUID},
		{[]string{"--workdir", "/w", "--", "/bin/sh"}, ExitUID}, // no uid at all
		{[]string{"--uid", "20000", "--uid", "20001", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid=20000", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		// No other spelling names a user.
		{[]string{"--uid", "20000", "--user", "root", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "--gid", "0", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "-u", "10001", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "/bin/sh"}, ExitUsage},               // no --
		{[]string{"--uid", "20000", "--workdir", "/w"}, ExitUsage},       // no program
		{[]string{"--uid", "20000", "--workdir", "/w", "--"}, ExitUsage}, // no program
		{[]string{"--uid", "20000", "--", "/bin/sh"}, ExitUsage},         // no workdir
		{[]string{"--uid", "20000", "--workdir"}, ExitUsage},             // no value
		{[]string{"--uid", "20000", "--workdir", "/a", "--workdir", "/b", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "--env-file", "/a", "--env-file", "/b", "--workdir", "/w", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "--init", "r", "--workdir", "/w"}, ExitUsage},
		{[]string{"--uid", "20000", "--init", "r", "--kill"}, ExitUsage},
		{[]string{"--uid", "20000", "--kill", "--", "/bin/sh"}, ExitUsage},
		{[]string{"--uid", "20000", "--init", "../etc"}, ExitInit},
		{[]string{"--uid", "20000", "--init", "a/b"}, ExitInit},
		{[]string{"--uid", "20000", "--init", ".hidden"}, ExitInit},
		{[]string{"--uid", "20000", "--init", "-rf"}, ExitInit},
		{[]string{"--uid", "20000", "--rmdir", ".."}, ExitInit},
		{[]string{"--uid", "0", "--kill"}, ExitUID},
		{[]string{"--uid", "10001", "--init", "r"}, ExitUID},
	}
	for _, c := range cases {
		if _, err := Parse(c.args); code(t, err) != c.want {
			t.Errorf("Parse(%q) = %v, want exit %d", c.args, err, c.want)
		}
	}
}

func TestParseEnv(t *testing.T) {
	env, err := ParseEnv([]byte("A=1\x00B=two=2\x00A=3\x00EMPTY=\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(env, ",") != "A=3,B=two=2,EMPTY=" {
		t.Fatalf("env = %q", env)
	}
	for _, bad := range []string{"NOEQUALS", "=x", "1A=x", "A-B=x", "A B=x", "LD PRELOAD=/x"} {
		_, err := ParseEnv([]byte(bad + "\x00"))
		if code(t, err) != ExitEnvEntry {
			t.Errorf("ParseEnv(%q) = %v, want exit %d", bad, err, ExitEnvEntry)
		}
		// A refusal never repeats the entry: it may be a secret.
		if err != nil && strings.Contains(err.Error(), bad) {
			t.Errorf("refusal echoes the entry: %v", err)
		}
	}
	if _, err := ParseEnv(make([]byte, MaxEnvBytes+1)); code(t, err) != ExitEnvEntry {
		t.Errorf("oversized env file: %v", err)
	}
	var many []byte
	for i := 0; i <= MaxEnvEntries; i++ {
		many = append(many, []byte("V"+strings.Repeat("x", 1)+itoa(i)+"=1\x00")...)
	}
	if _, err := ParseEnv(many); code(t, err) != ExitEnvEntry {
		t.Errorf("too many entries: %v", err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestEncodeEnvRoundTrip(t *testing.T) {
	in := []string{"PATH=/bin", "SECRET=a=b c", "EMPTY="}
	b, err := EncodeEnv(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseEnv(b)
	if err != nil || strings.Join(out, "|") != strings.Join(in, "|") {
		t.Fatalf("round trip: %q %v", out, err)
	}
	if _, err := EncodeEnv([]string{"A=x\x00B=y"}); err == nil {
		t.Fatal("a NUL inside a value must be refused, not split")
	}
}

func TestCheckEnvFile(t *testing.T) {
	good := FileInfo{UID: CallerUID, Mode: 0o600, Regular: true, Nlink: 1}
	if err := CheckEnvFile(good, CallerUID); err != nil {
		t.Fatal(err)
	}
	bad := map[string]FileInfo{
		"symlink":        {UID: CallerUID, Mode: 0o600, Symlink: true, Nlink: 1},
		"fifo/device":    {UID: CallerUID, Mode: 0o600, Nlink: 1},
		"root's file":    {UID: 0, Mode: 0o600, Regular: true, Nlink: 1},
		"a run's file":   {UID: UIDMin, Mode: 0o600, Regular: true, Nlink: 1},
		"group-read":     {UID: CallerUID, Mode: 0o640, Regular: true, Nlink: 1},
		"world-read":     {UID: CallerUID, Mode: 0o604, Regular: true, Nlink: 1},
		"hard-linked":    {UID: CallerUID, Mode: 0o600, Regular: true, Nlink: 2},
		"world-writable": {UID: CallerUID, Mode: 0o602, Regular: true, Nlink: 1},
	}
	for name, fi := range bad {
		if code(t, CheckEnvFile(fi, CallerUID)) != ExitEnvFile {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fakeFS resolves and lstats over a table, so the rules are tested without
// root or a real /var/lib/wfx-steps.
type fakeFS struct {
	links map[string]string // resolved form of a path
	infos map[string]FileInfo
}

func (f fakeFS) resolve(p string) (string, error) {
	if r, ok := f.links[p]; ok {
		return r, nil
	}
	if _, ok := f.infos[p]; ok {
		return p, nil
	}
	return "", os.ErrNotExist
}

func (f fakeFS) lstat(p string) (FileInfo, error) {
	if fi, ok := f.infos[p]; ok {
		return fi, nil
	}
	return FileInfo{}, os.ErrNotExist
}

func TestCheckTarget(t *testing.T) {
	fs := fakeFS{
		links: map[string]string{
			"/bin/sh":                     "/bin/busybox",
			"/usr/local/bin/opencode":     "/usr/local/lib/opencode/bin/opencode",
			"/home/wfx/.local/bin/claude": "/home/wfx/.local/share/claude/versions/2.1.331",
			// a symlink planted to reach the server binary
			"/var/lib/wfx-steps/r/bash": "/usr/local/bin/wfx-server",
			"/tmp/sh":                   "/bin/busybox",
		},
		infos: map[string]FileInfo{
			"/bin/bash": {}, "/bin/busybox": {}, "/usr/bin/git": {},
			"/usr/local/bin/wfx-server": {}, "/usr/local/libexec/wfx-stepexec": {},
			"/usr/bin/python3": {},
		},
	}
	for _, ok := range []struct{ in, want string }{
		{"/bin/bash", "/bin/bash"},
		{"/bin/sh", "/bin/busybox"},
		{"/usr/bin/git", "/usr/bin/git"},
		{"/usr/local/bin/opencode", "/usr/local/lib/opencode/bin/opencode"},
		{"/home/wfx/.local/bin/claude", "/home/wfx/.local/share/claude/versions/2.1.331"},
		// a symlink to an allowed program is that program
		{"/tmp/sh", "/bin/busybox"},
	} {
		got, err := CheckTarget(ok.in, fs.resolve)
		if err != nil || got != ok.want {
			t.Errorf("CheckTarget(%q) = %q, %v; want %q", ok.in, got, err, ok.want)
		}
	}
	for _, bad := range []struct {
		in   string
		want int
	}{
		{"bash", ExitTargetRelative},
		{"./bash", ExitTargetRelative},
		{"bin/sh", ExitTargetRelative},
		{"/bin/../bin/bash", ExitTargetRelative}, // not clean
		{"", ExitTargetRelative},
		{"/usr/local/bin/wfx-server", ExitTargetNotAllowed},
		{"/usr/local/libexec/wfx-stepexec", ExitTargetNotAllowed},
		{"/usr/bin/python3", ExitTargetNotAllowed},
		{"/nonexistent", ExitTargetNotAllowed},
		{"/var/lib/wfx-steps/r/bash", ExitTargetSymlink},
	} {
		if _, err := CheckTarget(bad.in, fs.resolve); code(t, err) != bad.want {
			t.Errorf("CheckTarget(%q) = %v, want exit %d", bad.in, err, bad.want)
		}
	}
}

func TestAllowedProgramPatternsStayInTheirDirectory(t *testing.T) {
	for _, p := range []string{
		"/home/wfx/.local/share/claude/versions/2.1.331",
		"/home/wfx/.local/share/devin/cli/_versions/3000.14.30821/bin/devin",
	} {
		if !AllowedProgram(p) {
			t.Errorf("%s should be allowed", p)
		}
	}
	for _, p := range []string{
		"/home/wfx/.local/share/claude/versions/x/../../../../../usr/local/bin/wfx-server",
		"/home/wfx/.local/share/claude/versions/a/b",
		"/home/wfx/.local/share/claude/versions",
		"/home/wfx/.local/share/devin/cli/_versions/x/bin/devin/../../../../../../../../bin/x",
		"/bin/bash/",
		"bin/bash",
	} {
		if AllowedProgram(p) {
			t.Errorf("%s must not be allowed", p)
		}
	}
}

func TestCheckWorkdir(t *testing.T) {
	root := "/var/lib/wfx-steps"
	fs := fakeFS{
		links: map[string]string{
			"/data/runs/r1/repo": root + "/r1/repo", // the server's symlinked path
			root + "/r1/escape":  "/data",           // a symlink a step planted
			root + "/r1/up":      root,
		},
		infos: map[string]FileInfo{
			root:              {Dir: true, UID: 0},
			root + "/r1":      {Dir: true, UID: 20001, Mode: 0o2770},
			root + "/r1/repo": {Dir: true, UID: 20001},
			root + "/r1/file": {Regular: true, UID: 20001},
			root + "/r2":      {Dir: true, UID: CallerUID, Mode: 0o2770}, // made by the server
			root + "/r2/repo": {Dir: true, UID: 20001},
			root + "/r3":      {Dir: true, UID: 20001, Mode: 0o2777}, // world-writable
			root + "/r4":      {Dir: true, UID: 0},
			"/data":           {Dir: true, UID: CallerUID},
			"/tmp":            {Dir: true, UID: 0},
		},
	}
	for _, ok := range []struct{ in, want string }{
		{root + "/r1", root + "/r1"},
		{root + "/r1/repo", root + "/r1/repo"},
		{"/data/runs/r1/repo", root + "/r1/repo"},
	} {
		got, err := CheckWorkdir(ok.in, root, 20001, fs.resolve, fs.lstat)
		if err != nil || got != ok.want {
			t.Errorf("CheckWorkdir(%q) = %q, %v", ok.in, got, err)
		}
	}
	for _, bad := range []struct {
		in   string
		want int
	}{
		{"r1/repo", ExitWorkdir},
		{root, ExitWorkdir},
		{"/tmp", ExitWorkdir},
		{"/data", ExitWorkdir},
		{root + "/r1/escape", ExitWorkdir},
		{root + "/r1/up", ExitWorkdir},
		{root + "/r1/file", ExitWorkdir},
		{root + "/nope", ExitWorkdir},
		{root + "/r2/repo", ExitWorkdirOwner},
		{root + "/r3", ExitWorkdirOwner},
		{root + "/r4", ExitWorkdirOwner},
	} {
		if _, err := CheckWorkdir(bad.in, root, 20001, fs.resolve, fs.lstat); code(t, err) != bad.want {
			t.Errorf("CheckWorkdir(%q) = %v, want exit %d", bad.in, err, bad.want)
		}
	}
}

func TestCheckWorkdirOnARealSymlinkedTree(t *testing.T) {
	// The real resolver: a symlink inside the run dir that leaves the root
	// is refused even though the path given starts under the root.
	base := t.TempDir()
	root := filepath.Join(base, "steps")
	if err := os.MkdirAll(filepath.Join(root, "r"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, filepath.Join(root, "r", "out")); err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	_, err := CheckWorkdir(filepath.Join(root, "r", "out"), root, 20001, filepath.EvalSymlinks,
		func(string) (FileInfo, error) { return FileInfo{Dir: true, UID: 20001}, nil })
	if code(t, err) != ExitWorkdir {
		t.Fatalf("symlink out of the root: %v", err)
	}
}

func TestExitCodesAreDistinct(t *testing.T) {
	codes := []int{ExitUsage, ExitNotSetuid, ExitCaller, ExitEnvFile, ExitEnvEntry, ExitWorkdir,
		ExitWorkdirOwner, ExitTargetRelative, ExitTargetNotAllowed, ExitTargetSymlink, ExitDropGroups,
		ExitDropGID, ExitDropUID, ExitVerify, ExitNoNewPrivs, ExitCloseFDs, ExitChdir, ExitExec,
		ExitSpawn, ExitInit, ExitParentGone, ExitDiskOver, ExitRSSOver, ExitRSSMeasure}
	seen := map[int]bool{}
	for _, c := range codes {
		if seen[c] {
			t.Errorf("exit code %d used twice", c)
		}
		seen[c] = true
		if c < 200 || c > 254 {
			t.Errorf("exit code %d is in the range ordinary programs use", c)
		}
		if !IsRefusal(c) || Reason(c) == "" {
			t.Errorf("exit code %d has no reason", c)
		}
	}
	for _, c := range []int{0, 1, 2, 126, 127, 130, 137, 143} {
		if IsRefusal(c) {
			t.Errorf("an ordinary exit %d reads as a refusal", c)
		}
	}
}

func TestWrapAndEnvFile(t *testing.T) {
	got := Wrap(HelperPath, 20001, RLimits{}, false, "/data/x.env", "/var/lib/wfx-steps/r", []string{"/bin/bash", "-c", "id"})
	want := HelperPath + " --uid 20001 --env-file /data/x.env --workdir /var/lib/wfx-steps/r -- /bin/bash -c id"
	if strings.Join(got, " ") != want {
		t.Fatalf("Wrap = %q", got)
	}
	got = Wrap(HelperPath, 20001, RLimits{NProc: 64, AS: 4 << 30, FSize: 1 << 30}, false, "", "/var/lib/wfx-steps/r", []string{"/bin/sh"})
	want = HelperPath + " --uid 20001 --rlimit-nproc 64 --rlimit-as 4294967296 --rlimit-fsize 1073741824 --workdir /var/lib/wfx-steps/r -- /bin/sh"
	if strings.Join(got, " ") != want {
		t.Fatalf("Wrap with limits = %q", got)
	}
	got = Wrap(HelperPath, 20001, RLimits{}, true, "", "/var/lib/wfx-steps/r", []string{"/bin/sh"})
	want = HelperPath + " --uid 20001 --browser --workdir /var/lib/wfx-steps/r -- /bin/sh"
	if strings.Join(got, " ") != want {
		t.Fatalf("Wrap for a web step = %q", got)
	}
	dir := filepath.Join(t.TempDir(), "envs")
	p, drop, err := WriteEnvFile(dir, []string{"A=1", "TOKEN=s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode: %v %v", fi.Mode(), err)
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o700 {
		t.Fatalf("env dir mode %v", di.Mode())
	}
	b, _ := os.ReadFile(p)
	if env, err := ParseEnv(b); err != nil || strings.Join(env, ",") != "A=1,TOKEN=s3cret" {
		t.Fatalf("env file: %q %v", env, err)
	}
	drop()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("drop left the env file")
	}
}

func TestCheckRefusesOffLinuxOrMisinstalled(t *testing.T) {
	err := Check(filepath.Join(t.TempDir(), "missing"))
	if err == nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a missing helper must be unavailable: %v", err)
	}
	// A plain executable (not setuid root) is never accepted.
	p := filepath.Join(t.TempDir(), "wfx-stepexec")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Check(p); err == nil {
		t.Fatal("a non-setuid helper was accepted")
	}
}

func TestCheckHelperInfo(t *testing.T) {
	good := helperInfo{exists: true, regular: true, uid: 0, gid: CallerGID, mode: fs.ModeSetuid | 0o750}
	if err := checkHelperInfo(good); err != nil {
		t.Fatalf("the installed helper is refused: %v", err)
	}
	bad := map[string]func(*helperInfo){
		"not setuid":          func(h *helperInfo) { h.mode = 0o750 },
		"world-executable":    func(h *helperInfo) { h.mode = fs.ModeSetuid | 0o755 },
		"group-writable":      func(h *helperInfo) { h.mode = fs.ModeSetuid | 0o770 },
		"owned by the server": func(h *helperInfo) { h.uid = CallerUID },
		"group root":          func(h *helperInfo) { h.gid = 0 },
		"group a run's":       func(h *helperInfo) { h.gid = UIDMin },
		"not a file":          func(h *helperInfo) { h.regular = false },
	}
	for name, mut := range bad {
		hi := good
		mut(&hi)
		if err := checkHelperInfo(hi); err == nil || !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}

func TestReadOnlyCopyIsAWorkdirOnlyWhenRootOwned(t *testing.T) {
	root := "/var/lib/wfx-steps"
	fs := fakeFS{infos: map[string]FileInfo{
		root:                 {Dir: true, UID: 0},
		root + "/r1":         {Dir: true, UID: 20001, Mode: 0o711},
		root + "/r1.ro":      {Dir: true, UID: 0, Mode: 0o755},
		root + "/r1.ro/repo": {Dir: true, UID: 0, Mode: 0o755},
		root + "/r2":         {Dir: true, UID: 20001, Mode: 0o711},
		root + "/r2.ro":      {Dir: true, UID: 20001, Mode: 0o755}, // the run's own: a swapped copy
		root + "/r2.ro/repo": {Dir: true, UID: 20001},
		root + "/r3.ro":      {Dir: true, UID: 0, Mode: 0o755}, // no run directory of the uid's
		root + "/r3.ro/repo": {Dir: true, UID: 0},
	}}
	if got, err := CheckWorkdir(root+"/r1.ro/repo", root, 20001, fs.resolve, fs.lstat); err != nil || got != root+"/r1.ro/repo" {
		t.Errorf("root-owned copy: %q %v", got, err)
	}
	for _, bad := range []string{root + "/r2.ro/repo", root + "/r3.ro/repo"} {
		if _, err := CheckWorkdir(bad, root, 20001, fs.resolve, fs.lstat); err == nil {
			t.Errorf("%s must be refused", bad)
		}
	}
}

func TestOCFirewallFlags(t *testing.T) {
	for args, want := range map[string]struct {
		mode string
		port int
	}{
		"--uid 20001 --oc-fw add --port 12345": {"add", 12345},
		"--uid 20001 --oc-fw del --port 29999": {"del", 29999},
		"--uid 20001 --oc-fw has --port 10000": {"has", 10000},
		"--uid 20001 --oc-fw flush":            {"flush", 0},
	} {
		r, err := Parse(strings.Fields(args))
		if err != nil || r.OCFw != want.mode || r.Port != want.port {
			t.Errorf("%s: %+v %v", args, r, err)
		}
	}
	for _, bad := range []string{
		"--uid 20001 --oc-fw add",                          // no port
		"--uid 20001 --oc-fw flush --port 12345",           // flush takes none
		"--uid 20001 --oc-fw zap --port 12345",             // unknown op
		"--uid 20001 --oc-fw add --port 80",                // privileged
		"--uid 20001 --oc-fw add --port 9999",              // below the range
		"--uid 20001 --oc-fw add --port 30000",             // above it
		"--uid 20001 --oc-fw add --port 08899",             // leading zero
		"--uid 20001 --oc-fw add --port 12x45",             // not a number
		"--uid 20001 --oc-fw add --port 12345 --kill",      // two modes
		"--uid 20001 --port 12345",                         // port without a mode
		"--uid 10001 --oc-fw add --port 12345",             // the server's own uid
		"--uid 0 --oc-fw add --port 12345",                 // root
		"--oc-fw add --port 12345",                         // no uid
		"--uid 20001 --oc-fw add --port 12345 --workdir /", // nothing else
	} {
		if _, err := Parse(strings.Fields(bad)); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestSnapshotFlagAndRunNames(t *testing.T) {
	r, err := Parse([]string{"--uid", "20001", "--ro-snapshot", "abc-1"})
	if err != nil || r.Snapshot != "abc-1" {
		t.Fatalf("%+v %v", r, err)
	}
	for _, args := range [][]string{
		{"--uid", "20001", "--ro-snapshot", "abc.ro"},
		{"--uid", "20001", "--ro-snapshot", "a", "--init", "b"},
		{"--uid", "20001", "--ro-snapshot", "a", "--workdir", "/x"},
	} {
		if _, err := Parse(args); err == nil {
			t.Errorf("%v must be refused", args)
		}
	}
	if ValidRunName("x.ro") {
		t.Errorf("a name ending in .ro would collide with a read-only copy")
	}
}

func TestParseRLimitFlags(t *testing.T) {
	r, err := Parse([]string{"--uid", "20001", "--rlimit-nproc", "64", "--rlimit-as", "4294967296", "--rlimit-fsize", "1073741824", "--workdir", "/w", "--", "/bin/sh"})
	if err != nil || r.NProc != 64 || r.AS != 4294967296 || r.FSize != 1073741824 {
		t.Fatalf("rlimit flags: %+v %v", r, err)
	}
	// no flags: zero fields, i.e. the helper's compiled defaults
	r, err = Parse([]string{"--uid", "20001", "--workdir", "/w", "--", "/bin/sh"})
	if err != nil || r.NProc != 0 || r.AS != 0 || r.FSize != 0 {
		t.Fatalf("no flags must mean defaults: %+v %v", r, err)
	}
	run := func(flag, v string) []string {
		return []string{"--uid", "20001", flag, v, "--workdir", "/w", "--", "/bin/sh"}
	}
	for _, bad := range [][]string{
		run("--rlimit-nproc", "0"),                 // zero is not settable
		run("--rlimit-nproc", "8"),                 // under the floor
		run("--rlimit-nproc", "99999"),             // over the ceiling
		run("--rlimit-nproc", "-1"),                // no sign
		run("--rlimit-nproc", "256 "),              // no whitespace
		run("--rlimit-nproc", "0x100"),             // no base prefix
		run("--rlimit-as", "100"),                  // under the floor
		run("--rlimit-as", "99999999999999999999"), // over the ceiling (and 64-bit)
		run("--rlimit-fsize", "1M"),                // no suffixes
		run("--rlimit-as", ""),                     // no empty value
		{"--uid", "20001", "--rlimit-nproc", "64", "--rlimit-nproc", "64", "--workdir", "/w", "--", "/bin/sh"}, // twice
		{"--uid", "20001", "--rlimit-as", "1"},                                    // under the floor
		{"--uid", "20001", "--init", "r", "--rlimit-nproc", "64"},                 // a mode takes no rlimits
		{"--uid", "20001", "--kill", "--rlimit-fsize", "1073741824"},              // likewise
		{"--uid", "20001", "--du", "r", "--rlimit-as", "4294967296"},              // likewise
		{"--uid", "20001", "--workdir", "/w", "--limit", "1024", "--", "/bin/sh"}, // --limit needs --du
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

func TestParseDU(t *testing.T) {
	r, err := Parse([]string{"--uid", "20001", "--du", "run-1", "--limit", "2147483648"})
	if err != nil || r.DU != "run-1" || r.Limit != 2147483648 {
		t.Fatalf("du: %+v %v", r, err)
	}
	r, err = Parse([]string{"--uid", "20001", "--du", "run-1"})
	if err != nil || r.DU != "run-1" || r.Limit != 0 {
		t.Fatalf("du without a limit walks the whole tree: %+v %v", r, err)
	}
	for _, bad := range [][]string{
		{"--uid", "20001", "--du", "../r"},                                                // not a run name
		{"--uid", "20001", "--du", "x.ro"},                                                // the read-only copy is root's
		{"--uid", "20001", "--du", "r", "--init", "s"},                                    // one mode only
		{"--uid", "20001", "--du", "r", "--limit", "0"},                                   // no zero
		{"--uid", "20001", "--du", "r", "--limit", "-1"},                                  // no sign
		{"--uid", "20001", "--du", "r", "--limit", "2147483648", "--limit", "2147483648"}, // twice
		{"--uid", "20001", "--du", "r", "--workdir", "/w"},                                // nothing else
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

// Only a web step is given the browser group; every other step has none.
func TestBrowserGroupIsForWebStepsOnly(t *testing.T) {
	if g := StepGroups(false); len(g) != 0 {
		t.Fatalf("an ordinary step got groups %v", g)
	}
	if g := StepGroups(true); len(g) != 1 || g[0] != BrowserGID {
		t.Fatalf("a web step's groups: %v", g)
	}
	if BrowserGID >= UIDMin && BrowserGID <= UIDMax || BrowserGID == CallerGID {
		t.Fatalf("the browser group %d collides with a run's or the server's id", BrowserGID)
	}
	r, err := Parse([]string{"--uid", "20001", "--browser", "--workdir", "/w", "--", "/bin/sh"})
	if err != nil || !r.Browser {
		t.Fatalf("--browser: %+v %v", r, err)
	}
	if r, err := Parse([]string{"--uid", "20001", "--workdir", "/w", "--", "/bin/sh"}); err != nil || r.Browser {
		t.Fatalf("no --browser must mean none: %+v %v", r, err)
	}
	for _, args := range [][]string{
		{"--uid", "20001", "--browser", "--kill"},
		{"--uid", "20001", "--browser", "--init", "run-1"},
		{"--uid", "20001", "--browser", "--rss"},
	} {
		if _, err := Parse(args); code(t, err) != ExitUsage {
			t.Fatalf("%v: --browser belongs to the exec form only", args)
		}
	}
}
