//go:build linux

// wfx-stepexec runs one organization step process as that RUN's uid (one
// per run, from the compiled range stepexec.UIDMin..UIDMax, 20000-29999),
// never as the server (uid 10001). It is installed root:wfx 4750, so only the
// server can start it, and it starts as root.
//
//	wfx-stepexec --uid <n> --init <run>
//	wfx-stepexec --uid <n> [--env-file <path>] --workdir <dir> -- <absolute program> [args...]
//	wfx-stepexec --uid <n> --rmdir <run> | --kill | --rss [--limit <bytes>]
//
// It runs as two processes. The SUPERVISOR is what the server started: it
// starts the CHILD stage (this binary again), then drops itself to real uid
// 10001 / effective uid <n> — the server can still signal it, it can signal
// the step, and it holds no root — relays the server's signals to the step's
// process group, and exits with the step's status. The child validates
// everything, drops to <n> for good and execs the program. Two processes
// because a step running as <n> cannot be signalled by 10001: exec in place
// would make a cancelled or timed-out step unkillable.
//
// There is no shell anywhere in here. The run's uid is the one value the
// server passes (--uid), and it is refused unless it lies inside the compiled
// range (stepexec.ValidUID); no flag or environment variable can widen it.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
)

const childFlag = "--child-stage"

// killAfter is how long a step has to stop after the server's signal before
// the supervisor kills its whole tree. Shorter than the server's own grace
// (the engine's WaitDelay, the bash tool's KillGraceMs).
const killAfter = 2 * time.Second

func main() {
	// Every credential and prctl below is applied to this thread and the
	// exec happens from it.
	runtime.LockOSThread()
	args := os.Args[1:]
	if len(args) > 0 && args[0] == childFlag {
		os.Exit(child(args[1:]))
	}
	os.Exit(supervise(args))
}

func fail(err error) int {
	var r *stepexec.Refusal
	if errors.As(err, &r) {
		fmt.Fprintln(os.Stderr, r.Error())
		return r.Code
	}
	fmt.Fprintln(os.Stderr, "wfx-stepexec:", err)
	return stepexec.ExitUsage
}

func refusal(code int, msg string) int {
	return fail(&stepexec.Refusal{Code: code, Msg: msg})
}

// preflight is what both stages check first: started setuid root, by the
// server.
func preflight() int {
	if unix.Geteuid() != 0 {
		return refusal(stepexec.ExitNotSetuid, "not running as setuid root")
	}
	if unix.Getuid() != stepexec.CallerUID {
		return refusal(stepexec.ExitCaller, "not started by the server's uid")
	}
	return 0
}

func supervise(args []string) int {
	if c := preflight(); c != 0 {
		return c
	}
	req, err := stepexec.Parse(args)
	if err != nil {
		return fail(err)
	}
	if req.Init != "" || req.Rmdir != "" || req.Kill || req.Snapshot != "" || req.OCFw != "" || req.DU != "" || req.RSS {
		// Nothing long-lived to supervise.
		return child(args)
	}
	uid := req.UID
	cmd := &exec.Cmd{
		Path:   "/proc/self/exe",
		Args:   append([]string{"wfx-stepexec", childFlag}, args...),
		Env:    []string{}, // the child reads its env from the env file only
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		// Its own process group, so the whole step — whatever it forks —
		// is signalled and reaped as one.
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	// Whatever the step forks and orphans is re-parented here, not to the
	// container's init, so it is killed and reaped with the step (reap).
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return refusal(stepexec.ExitSpawn, "could not become the step's reaper")
	}
	// Signals arriving before the child exists are queued, then relayed.
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	if err := cmd.Start(); err != nil {
		return refusal(stepexec.ExitSpawn, "could not start the step")
	}
	pgid := cmd.Process.Pid
	// No root while waiting. Real uid stays the server's so the server can
	// signal this process; effective uid is the step's so this process can
	// signal the step; saved uid the server's, so root can never come back.
	if err := unix.Setgroups([]int{}); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitDropGroups, "supervisor: setgroups failed")
	}
	if err := unix.Setresgid(uid, uid, uid); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitDropGID, "supervisor: setresgid failed")
	}
	if err := unix.Setresuid(stepexec.CallerUID, uid, stepexec.CallerUID); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitDropUID, "supervisor: setresuid failed")
	}
	if r, e, s := unix.Getresuid(); r != stepexec.CallerUID || e != uid || s != stepexec.CallerUID {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitVerify, "supervisor: uids did not drop")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	var force <-chan time.Time
loop:
	for {
		select {
		case s := <-sigs:
			_ = syscall.Kill(-pgid, s.(syscall.Signal))
			// A step that ignores the signal is killed shortly after, by
			// this process, before the server's own kill takes this
			// process (and with it the means to reap) away.
			if force == nil {
				force = time.After(killAfter)
			}
		case <-force:
			// Cancelled or timed out: EVERY process of the run's uid goes,
			// wherever it was re-parented or whatever session it made.
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			for _, pid := range childrenOf(os.Getpid()) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			killUID(uid)
		case werr = <-done:
			break loop
		}
	}
	// Anything the step left running goes with it.
	reap(pgid)
	if werr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return refusal(stepexec.ExitSpawn, "waiting for the step failed")
}

// reap kills what the step left behind — its process group, and anything
// re-parented to this process (subreaper) that left the group — and waits
// for all of it, so no step process outlives the step, not even as a zombie.
func reap(pgid int) {
	self := os.Getpid()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		for _, pid := range childrenOf(self) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		for {
			pid, err := unix.Wait4(-1, nil, unix.WNOHANG, nil)
			if pid <= 0 || err != nil {
				if errors.Is(err, unix.ECHILD) {
					return
				}
				break
			}
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// killUID SIGKILLs every process whose real uid is uid, until none is left
// (a fork between the scan and the kill is caught by the next pass). The
// caller's effective uid is uid, so the kernel lets it signal exactly
// those — never kill(-1), which from a real uid of 10001 would reach the
// server too.
func killUID(uid int) {
	self := os.Getpid()
	for pass := 0; pass < 50; pass++ {
		found := 0
		for _, pid := range uidProcs(uid) {
			if pid == self {
				continue
			}
			found++
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		// (no wait here: the supervisor reaps its own children, and a
		// killed process stops counting once it is a zombie)
		if found == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// uidProcs lists the live (not zombie) processes whose real uid is uid.
func uidProcs(uid int) []int {
	var out []int
	ents, _ := os.ReadDir("/proc")
	want := strconv.Itoa(uid)
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/status")
		if err != nil {
			continue
		}
		var ruid, state string
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "Uid:" {
				ruid = f[1]
			}
			if len(f) >= 2 && f[0] == "State:" {
				state = f[1]
			}
		}
		if ruid == want && state != "Z" {
			out = append(out, pid)
		}
	}
	return out
}

// childrenOf lists the pids whose parent is ppid.
func childrenOf(ppid int) []int {
	var out []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may hold spaces and parens
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) >= 2 {
			if p, err := strconv.Atoi(f[1]); err == nil && p == ppid {
				out = append(out, pid)
			}
		}
	}
	return out
}

func toInfo(st *unix.Stat_t) stepexec.FileInfo {
	return stepexec.FileInfo{
		UID:     int(st.Uid),
		Mode:    st.Mode & 0o7777,
		Regular: st.Mode&unix.S_IFMT == unix.S_IFREG,
		Dir:     st.Mode&unix.S_IFMT == unix.S_IFDIR,
		Symlink: st.Mode&unix.S_IFMT == unix.S_IFLNK,
		Nlink:   uint64(st.Nlink),
	}
}

func lstat(p string) (stepexec.FileInfo, error) {
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		return stepexec.FileInfo{}, err
	}
	return toInfo(&st), nil
}

// readEnvFile opens the env file as root, so it is held to the rule that
// keeps that harmless (stepexec.CheckEnvFile): checked by lstat before the
// open (no device or fifo is ever opened), opened without following a
// symlink, and checked again on the open descriptor, which must be the same
// file.
func readEnvFile(p string, caller int) ([]string, error) {
	if !filepath.IsAbs(p) {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvFile, Msg: "env file is not an absolute path"}
	}
	var before unix.Stat_t
	if err := unix.Lstat(p, &before); err != nil {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvFile, Msg: "env file cannot be read"}
	}
	if err := stepexec.CheckEnvFile(toInfo(&before), caller); err != nil {
		return nil, err
	}
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvFile, Msg: "env file cannot be opened"}
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || after.Dev != before.Dev || after.Ino != before.Ino {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvFile, Msg: "env file changed while it was opened"}
	}
	if err := stepexec.CheckEnvFile(toInfo(&after), caller); err != nil {
		return nil, err
	}
	if after.Size > stepexec.MaxEnvBytes {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvEntry, Msg: "env file too large"}
	}
	b := make([]byte, after.Size+1)
	n, _ := f.Read(b)
	for n < len(b) {
		m, err := f.Read(b[n:])
		n += m
		if err != nil || m == 0 {
			break
		}
	}
	if n > int(after.Size) {
		return nil, &stepexec.Refusal{Code: stepexec.ExitEnvFile, Msg: "env file grew while it was read"}
	}
	return stepexec.ParseEnv(b[:n])
}

// dropToStep is the one-way drop: supplementary groups (none, or the browser
// group for a web step), then gid, then uid, each checked; then every id
// verified and root proven gone.
func dropToStep(uid int, browser bool) int {
	groups := stepexec.StepGroups(browser)
	if err := unix.Setgroups(groups); err != nil {
		return refusal(stepexec.ExitDropGroups, "setgroups failed")
	}
	if !stepexec.ValidUID(uid) {
		return refusal(stepexec.ExitUID, "not a run uid")
	}
	if err := unix.Setgid(uid); err != nil {
		return refusal(stepexec.ExitDropGID, "setgid failed")
	}
	if err := unix.Setuid(uid); err != nil {
		return refusal(stepexec.ExitDropUID, "setuid failed")
	}
	ru, eu, su := unix.Getresuid()
	rg, eg, sg := unix.Getresgid()
	if unix.Getuid() != uid || unix.Geteuid() != uid ||
		unix.Getgid() != uid || unix.Getegid() != uid ||
		ru != uid || eu != uid || su != uid ||
		rg != uid || eg != uid || sg != uid {
		return refusal(stepexec.ExitVerify, "ids are not the step user's after the drop")
	}
	if g, err := unix.Getgroups(); err != nil || !slices.Equal(g, groups) {
		return refusal(stepexec.ExitVerify, "supplementary groups are not the step's after the drop")
	}
	// Root must not be recoverable.
	if err := unix.Setuid(0); err == nil {
		return refusal(stepexec.ExitVerify, "root came back after the drop")
	}
	if err := unix.Setgid(0); err == nil {
		return refusal(stepexec.ExitVerify, "gid 0 came back after the drop")
	}
	return 0
}

func child(args []string) int {
	if c := preflight(); c != 0 {
		return c
	}
	parent := unix.Getppid()
	req, err := stepexec.Parse(args)
	if err != nil {
		return fail(err)
	}
	switch {
	case req.Init != "":
		return initRunDir(req.Init, req.UID)
	case req.Rmdir != "":
		return rmRunDir(req.Rmdir, req.UID)
	case req.Snapshot != "":
		return snapshotRO(req.Snapshot, req.UID)
	case req.OCFw != "":
		return ocFirewall(req.OCFw, req.UID, req.Port)
	case req.DU != "":
		// As root: the run's directories are 0700 to the run's uid, so the
		// server's disk watchdog cannot measure one itself. The walk never
		// follows a link and never opens a file, only lstats.
		return duRunDir(req.DU, req.UID, req.Limit)
	case req.RSS:
		return rssOfUID(req.UID, req.Limit)
	case req.Kill:
		// As the run's uid, never root: it can signal that uid's
		// processes and nothing else.
		if c := dropToStep(req.UID, false); c != 0 {
			return c
		}
		killUID(req.UID)
		return 0
	}

	// --- validate, as root, before anything changes ---
	var env []string
	if req.EnvFile != "" {
		if env, err = readEnvFile(req.EnvFile, stepexec.CallerUID); err != nil {
			return fail(err)
		}
	}
	// With egress denied the rules are re-checked at EVERY spawn, not trusted
	// from a marker written once at boot: a flushed or never-installed rule
	// set stops the step instead of leaving the run uid with an open network.
	if c := checkEgressRules(); c != 0 {
		return c
	}
	target, err := stepexec.CheckTarget(req.Argv[0], filepath.EvalSymlinks)
	if err != nil {
		return fail(err)
	}
	// "." is the directory the helper was started in (the agent `bash`
	// tool sets it per call); it is held to exactly the same rule.
	wd := req.Workdir
	if wd == "." {
		if wd, err = unix.Getwd(); err != nil {
			return refusal(stepexec.ExitWorkdir, "cannot read the current directory")
		}
	}
	workdir, err := stepexec.CheckWorkdir(wd, stepexec.StepRoot, req.UID, filepath.EvalSymlinks, lstat)
	if err != nil {
		return fail(err)
	}
	// Nothing inherited survives the exec except stdin, stdout and stderr.
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		if c := cloexecFallback(); c != 0 {
			return c
		}
	}

	// --- drop, for good ---
	if c := dropToStep(req.UID, req.Browser); c != 0 {
		return c
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return refusal(stepexec.ExitNoNewPrivs, "PR_SET_NO_NEW_PRIVS failed")
	}
	if v, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0); err != nil || v != 1 {
		return refusal(stepexec.ExitNoNewPrivs, "no_new_privs did not stick")
	}
	// The run's resource ceilings, as the run's uid and before the exec, so
	// the exec'd program is born capped. RLIMIT_NPROC counts per real uid,
	// and a run's uid is one per run: the cap is per run, concurrent steps
	// included. Both the soft and the hard value are set: an unprivileged
	// process may only lower them, which is all this does.
	if c := setStepLimits(req.RLimits); c != 0 {
		return c
	}
	// A credential change clears the parent-death signal, so it is set
	// here, after the drop: if the supervisor is killed outright the step
	// goes too. Then make sure the supervisor did not die in between.
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0); err != nil || unix.Getppid() != parent {
		return refusal(stepexec.ExitParentGone, "the supervisor is gone")
	}
	// Entered as the step user: its own permissions decide.
	if err := unix.Chdir(workdir); err != nil {
		return refusal(stepexec.ExitChdir, "chdir failed")
	}
	// Nothing the run makes is readable by anyone else, /tmp included.
	unix.Umask(0o077)
	// The run's own temp dir, made by the run's uid, 0700; TMPDIR, TMP and
	// TEMP point there whatever the env file said.
	// (for a read-only copy, <run>.ro, the run's own directory is <run>)
	runDir := filepath.Join(stepexec.StepRoot, strings.TrimSuffix(strings.SplitN(strings.TrimPrefix(workdir, stepexec.StepRoot+"/"), "/", 2)[0], stepexec.ROSuffix))
	tmp := filepath.Join(runDir, stepexec.TmpName)
	if err := unix.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return refusal(stepexec.ExitChdir, "cannot make the run's temp dir")
	}
	var tst unix.Stat_t
	if err := unix.Lstat(tmp, &tst); err != nil || tst.Mode&unix.S_IFMT != unix.S_IFDIR || int(tst.Uid) != req.UID {
		return refusal(stepexec.ExitChdir, "the run's temp dir is not the run's")
	}
	var kept []string
	for _, kv := range env {
		if n, _, _ := strings.Cut(kv, "="); n != "TMPDIR" && n != "TMP" && n != "TEMP" {
			kept = append(kept, kv)
		}
	}
	env = append(kept, "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	// The RESOLVED path is executed; argv[0] stays as given (busybox picks
	// its applet from it).
	err = unix.Exec(target, req.Argv, env)
	return refusal(stepexec.ExitExec, "exec failed: "+errno(err))
}

// initRunDir makes StepRoot/<name> for uid, as root (the step root is
// root's 0711: no run can create, rename or remove in it), mode 0711, and
// hands it to uid. An existing one must already be a real directory of
// uid's. Done on a descriptor opened without following a link.
func initRunDir(name string, uid int) int {
	dir := filepath.Join(stepexec.StepRoot, name)
	if err := unix.Mkdir(dir, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return refusal(stepexec.ExitInit, "mkdir failed")
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return refusal(stepexec.ExitInit, "run directory is not a directory")
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return refusal(stepexec.ExitInit, "stat failed")
	}
	switch int(st.Uid) {
	case 0: // just made
		if err := unix.Fchown(fd, uid, uid); err != nil {
			return refusal(stepexec.ExitInit, "chown failed")
		}
		// enter, not list, for others: the server starts processes there
		// (an ACP agent's cwd); everything inside is the run's alone
		if err := unix.Fchmod(fd, 0o711); err != nil {
			return refusal(stepexec.ExitInit, "chmod failed")
		}
	case uid:
	default:
		return refusal(stepexec.ExitInit, "run directory belongs to another uid")
	}
	return 0
}

// rmRunDir removes StepRoot/<name> — already emptied by uid itself — if it
// is uid's. rmdir never follows a link and never removes a non-empty dir.
func rmRunDir(name string, uid int) int {
	// the run's read-only copy (root's, made by --ro-snapshot) goes first
	ro := filepath.Join(stepexec.StepRoot, name+stepexec.ROSuffix)
	var rst unix.Stat_t
	if err := unix.Lstat(ro, &rst); err == nil {
		if rst.Mode&unix.S_IFMT != unix.S_IFDIR || rst.Uid != 0 {
			return refusal(stepexec.ExitInit, "read-only copy is not root's")
		}
		if err := os.RemoveAll(ro); err != nil {
			return refusal(stepexec.ExitInit, "removing the read-only copy failed")
		}
	}
	dir := filepath.Join(stepexec.StepRoot, name)
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return 0
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != uid {
		return refusal(stepexec.ExitInit, "run directory is not the run's")
	}
	if err := unix.Rmdir(dir); err != nil {
		return refusal(stepexec.ExitInit, "rmdir failed")
	}
	return 0
}

// ocFirewall sets, removes, checks or flushes the per-port rules for an agent
// server's loopback port (wfnexus-hosted, opencode --standalone follow-up).
//
// An agent CLI's private server listens on loopback, which every run shares.
// Its own password refuses a stranger at the HTTP layer; these rules refuse the
// connection itself, before any HTTP: in the WFX-EGRESS chain (which every run
// uid's packets pass through) a connection to the port from the turn's own run
// uid is accepted, and one from any other run uid is rejected with a reset.
// The two rules are inserted at the TOP of the chain, ACCEPT first, so the
// generic loopback accept below them never gets to decide for this port.
//
//	add    insert the pair for (uid, port)
//	del    remove that pair
//	has    exit 0 only if both rules are present
//	flush  remove every pair of uid, whatever the port (a run's end)
//
// With no deny marker (egress is not enforced) it does nothing and says so by
// succeeding: there are no chain and no rules to edit. Anything else that goes
// wrong is a refusal, never a silent success.
func ocFirewall(op string, uid, port int) int {
	if _, err := os.Stat(stepexec.EgressMarker); err != nil {
		if op == "has" {
			return refusal(stepexec.ExitFirewall, "egress rules are not in force here")
		}
		return 0
	}
	bins := []string{"/usr/sbin/iptables"}
	if _, err := os.Stat("/proc/net/if_inet6"); err == nil {
		bins = append(bins, "/usr/sbin/ip6tables")
	}
	run := func(bin string, args ...string) error {
		cmd := exec.Command(bin, args...)
		cmd.Env = []string{}
		// iptables insists on a REAL uid 0; this stage has effective root only
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 0, Gid: 0}}
		return cmd.Run()
	}
	tag := fmt.Sprintf("wfx-oc-%d-%d", uid, port)
	rules := func(verb string) [][]string {
		accept := []string{"-w", verb, "WFX-EGRESS"}
		reject := []string{"-w", verb, "WFX-EGRESS"}
		if verb == "-I" {
			accept = append(accept, "1")
			reject = append(reject, "1")
		}
		accept = append(accept, "-o", "lo", "-p", "tcp", "--dport", strconv.Itoa(port),
			"-m", "owner", "--uid-owner", strconv.Itoa(uid), "-m", "comment", "--comment", tag, "-j", "ACCEPT")
		reject = append(reject, "-o", "lo", "-p", "tcp", "--dport", strconv.Itoa(port),
			"-m", "comment", "--comment", tag, "-j", "REJECT", "--reject-with", "tcp-reset")
		return [][]string{reject, accept} // inserted in this order: ACCEPT ends up first
	}
	switch op {
	case "add":
		for _, bin := range bins {
			for _, args := range rules("-I") {
				if err := run(bin, args...); err != nil {
					_ = ocFirewall("del", uid, port)
					return refusal(stepexec.ExitFirewall, "could not add the agent server rules")
				}
			}
		}
	case "del":
		for _, bin := range bins {
			for _, args := range rules("-D") {
				_ = run(bin, args...) // already gone is fine
			}
		}
	case "has":
		for _, bin := range bins {
			for _, args := range rules("-C") {
				if err := run(bin, args...); err != nil {
					return refusal(stepexec.ExitFirewall, "the agent server rules are not in place")
				}
			}
		}
	case "flush":
		for _, bin := range bins {
			out, err := exec.Command(bin, "-w", "-S", "WFX-EGRESS").Output()
			if err != nil {
				continue
			}
			prefix := fmt.Sprintf("wfx-oc-%d-", uid)
			for _, line := range strings.Split(string(out), "\n") {
				if !strings.HasPrefix(line, "-A WFX-EGRESS ") || !strings.Contains(line, prefix) {
					continue
				}
				args := append([]string{"-w", "-D"}, strings.Fields(strings.TrimPrefix(line, "-A "))...)
				_ = run(bin, args...)
			}
		}
	}
	return 0
}

func errno(err error) string {
	var en unix.Errno
	if errors.As(err, &en) {
		return en.Error()
	}
	return "unknown error"
}

// setStepLimits applies the run's resource ceilings. Zero fields take the
// compiled defaults; RLIMIT_CORE is always 0 (a run's core dump is its own
// memory, written into its directory — nothing should ever read one).
func setStepLimits(lim stepexec.RLimits) int {
	orInt := func(v, def int) uint64 {
		if v <= 0 {
			return uint64(def)
		}
		return uint64(v)
	}
	or64 := func(v, def int64) uint64 {
		if v <= 0 {
			return uint64(def)
		}
		return uint64(v)
	}
	for _, p := range []struct {
		res int
		v   uint64
	}{
		{unix.RLIMIT_CORE, 0},
		{unix.RLIMIT_NPROC, orInt(lim.NProc, stepexec.DefaultRLimitNProc)},
		{unix.RLIMIT_AS, or64(lim.AS, stepexec.DefaultRLimitASBytes)},
		{unix.RLIMIT_FSIZE, or64(lim.FSize, stepexec.DefaultRLimitFSizeBytes)},
	} {
		rl := unix.Rlimit{Cur: p.v, Max: p.v}
		if err := unix.Setrlimit(p.res, &rl); err != nil {
			return refusal(stepexec.ExitRLimit, "setrlimit failed: "+errno(err))
		}
		var got unix.Rlimit
		if err := unix.Getrlimit(p.res, &got); err != nil || got.Cur != p.v || got.Max != p.v {
			return refusal(stepexec.ExitRLimit, "a resource limit did not stick")
		}
	}
	return 0
}

// duRunDir measures StepRoot/<name>, the run directory of uid: every entry's
// ALLOCATED blocks (st_blocks, 512-byte units — a sparse file costs what it
// holds), each hardlinked inode counted once, a symlink counted itself and
// never followed. As root, because the run's directories are 0700 to the
// run's uid and the server's disk watchdog cannot walk one itself. The walk
// is by descriptor with O_NOFOLLOW at every level, so a link the run swaps in
// mid-walk is skipped, never followed out. Once the total passes limit the
// walk stops (a runaway tree would take as long to walk as it took to write),
// prints what it had already measured, and exits ExitDiskOver.
func duRunDir(name string, uid int, limit int64) int {
	dir := filepath.Join(stepexec.StepRoot, name)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return refusal(stepexec.ExitInit, "run directory cannot be opened")
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != uid {
		return refusal(stepexec.ExitInit, "run directory is not the run's")
	}
	d := &du{limit: limit, seen: map[duID]bool{}}
	d.add(&st)
	if !d.over {
		d.walk(fd, 0)
	}
	fmt.Fprintln(os.Stdout, d.total)
	if d.over {
		fmt.Fprintf(os.Stderr, "wfx-stepexec: %s is over its disk limit (%d > %d bytes)\n", dir, d.total, limit)
		return stepexec.ExitDiskOver
	}
	return 0
}

// osProc is the real /proc.
type osProc struct{}

func (osProc) Pids() ([]int, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out, nil
}

func (osProc) Status(pid int) ([]byte, error) {
	return os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
}

// rssOfUID prints the resident memory, in bytes, of every process of uid (the
// run's, however many steps share it) and exits ExitRSSOver when it is past
// limit. A measurement that cannot be made exits ExitRSSMeasure with nothing
// on stdout: the caller must not read silence as "under the limit". Reading
// /proc/<pid>/status needs no privilege beyond what the helper has; it never
// opens anything of the run's.
func rssOfUID(uid int, limit int64) int {
	total, _, err := stepexec.SumRSS(osProc{}, uid)
	if err != nil {
		return refusal(stepexec.ExitRSSMeasure, "cannot measure memory: "+err.Error())
	}
	fmt.Fprintln(os.Stdout, total)
	if limit > 0 && total > limit {
		fmt.Fprintf(os.Stderr, "wfx-stepexec: uid %d holds %d bytes of resident memory, over its limit (%d)\n", uid, total, limit)
		return stepexec.ExitRSSOver
	}
	return 0
}

type duID struct{ dev, ino uint64 }

type du struct {
	total int64
	limit int64
	over  bool
	seen  map[duID]bool
}

// add counts one entry by its lstat. A non-directory with more than one link
// is counted once per inode; a directory's extra links are its children's "..",
// not a second name.
func (d *du) add(st *unix.Stat_t) {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR && st.Nlink > 1 {
		id := duID{uint64(st.Dev), uint64(st.Ino)}
		if d.seen[id] {
			return
		}
		d.seen[id] = true
	}
	d.total += int64(st.Blocks) * 512
	if d.limit > 0 && d.total > d.limit {
		d.over = true
	}
}

// walk adds every entry under dirFd. Anything that vanishes or is swapped
// mid-walk is skipped: the next interval's measurement catches what is there.
// Past depth 128 the walk stops descending — the entries up top still count.
func (d *du) walk(dirFd, depth int) {
	if d.over || depth > 128 {
		return
	}
	dupFd, err := unix.Dup(dirFd)
	if err != nil {
		return
	}
	dir := os.NewFile(uintptr(dupFd), "du")
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return
	}
	for _, n := range names {
		if d.over {
			return
		}
		if n == "." || n == ".." || strings.ContainsRune(n, '/') {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dirFd, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		d.add(&st)
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			sub, err := openDirAt(dirFd, n)
			if err != nil {
				continue // swapped for a link, or gone
			}
			var after unix.Stat_t
			if unix.Fstat(sub, &after) != nil || after.Ino != st.Ino || after.Dev != st.Dev {
				unix.Close(sub)
				continue
			}
			d.walk(sub, depth+1)
			unix.Close(sub)
		}
	}
}

// cloexecFallback marks every open descriptor above 2 close-on-exec, for a
// kernel without close_range (< 5.11). Run as root, so /proc/self/fd is
// readable.
func cloexecFallback() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return refusal(stepexec.ExitCloseFDs, "cannot list descriptors")
	}
	for _, e := range ents {
		var fd int
		if _, err := fmt.Sscanf(e.Name(), "%d", &fd); err != nil || fd <= 2 {
			continue
		}
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil && !errors.Is(err, unix.EBADF) {
			return refusal(stepexec.ExitCloseFDs, "cannot mark a descriptor close-on-exec")
		}
	}
	return 0
}

// checkEgressRules verifies, as root, that the firewall rules the entrypoint
// installed for the run uids are still there: the jump from OUTPUT into the
// WFX-EGRESS chain and the chain's final REJECT, for IPv4 and (where the
// kernel has it) IPv6. Only when the entrypoint wrote the deny marker; with
// no marker egress is not enforced here and the server says so (checkEgress).
func checkEgressRules() int {
	if _, err := os.Stat(stepexec.EgressMarker); err != nil {
		return 0
	}
	type probe struct{ bin string }
	bins := []string{"/usr/sbin/iptables"}
	if _, err := os.Stat("/proc/net/if_inet6"); err == nil {
		bins = append(bins, "/usr/sbin/ip6tables")
	}
	rng := fmt.Sprintf("%d-%d", stepexec.UIDMin, stepexec.UIDMax)
	for _, bin := range bins {
		for _, args := range [][]string{
			{"-w", "-C", "OUTPUT", "-m", "owner", "--uid-owner", rng, "-j", "WFX-EGRESS"},
			{"-w", "-C", "WFX-EGRESS", "-j", "REJECT"},
		} {
			cmd := exec.Command(bin, args...)
			cmd.Env = []string{}
			// iptables insists on a REAL uid 0; this stage has effective root only
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 0, Gid: 0}}
			var eb bytes.Buffer
			cmd.Stderr = &eb
			if err := cmd.Run(); err != nil {
				return refusal(stepexec.ExitEgress, "the egress rule check failed: "+filepath.Base(bin)+" "+strings.Join(args[1:], " ")+": "+err.Error()+" "+strings.TrimSpace(eb.String()))
			}
		}
	}
	return 0
}

// snapshotRO makes StepRoot/<name>.ro/repo, a ROOT-OWNED copy of the run's
// checkout StepRoot/<name>/repo, for a step that must not change it. As root,
// reading a tree the run's uid owns, so nothing here ever follows a link: the
// walk is by descriptor (openat with O_NOFOLLOW at every component), regular
// files are copied by content, symlinks are recreated as text and never
// followed, everything else is skipped, and so is any file that is not the
// run's own or has another name (a hard link to something of root's would
// otherwise be copied out under the run's own permissions).
//
// Owner root, group the RUN's gid (= its uid), dirs 0750, files 0640 (0750 when
// the source had an exec bit): the run reads its copy, cannot write, unlink,
// chmod or rename anything in it or the copy itself (the step root is root's),
// and every OTHER run uid gets EACCES, even though a run's path is visible to
// the others in /proc/<pid>/cmdline.
func snapshotRO(name string, uid int) int {
	run := filepath.Join(stepexec.StepRoot, name)
	rfd, err := unix.Open(run, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return refusal(stepexec.ExitSnapshot, "run directory cannot be opened")
	}
	defer unix.Close(rfd)
	var rs unix.Stat_t
	if err := unix.Fstat(rfd, &rs); err != nil || int(rs.Uid) != uid {
		return refusal(stepexec.ExitSnapshot, "run directory is not the run's")
	}
	src, err := openDirAt(rfd, "repo")
	if err != nil {
		return refusal(stepexec.ExitSnapshot, "no checkout to copy")
	}
	defer unix.Close(src)
	roPath := filepath.Join(stepexec.StepRoot, name+stepexec.ROSuffix)
	if st := (unix.Stat_t{}); unix.Lstat(roPath, &st) == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 {
			return refusal(stepexec.ExitSnapshot, "an old read-only copy is not root's")
		}
		if err := os.RemoveAll(roPath); err != nil {
			return refusal(stepexec.ExitSnapshot, "could not replace the old read-only copy")
		}
	}
	if err := unix.Mkdir(roPath, 0o750); err != nil {
		return refusal(stepexec.ExitSnapshot, "mkdir failed")
	}
	roFd, err := openDirPath(roPath)
	if err != nil {
		return refusal(stepexec.ExitSnapshot, "cannot open the copy")
	}
	defer unix.Close(roFd)
	if err := unix.Fchown(roFd, 0, uid); err != nil {
		return refusal(stepexec.ExitSnapshot, "chown failed")
	}
	if err := unix.Fchmod(roFd, 0o750); err != nil {
		return refusal(stepexec.ExitSnapshot, "chmod failed")
	}
	s := &snapshot{uid: uid, gid: uid, chown: true, files: 1_000_000, bytes: 4 << 30}
	if err := unix.Mkdirat(roFd, "repo", 0o750); err != nil {
		return refusal(stepexec.ExitSnapshot, "mkdir failed")
	}
	dst, err := openDirAt(roFd, "repo")
	if err != nil {
		return refusal(stepexec.ExitSnapshot, "cannot open the copy")
	}
	defer unix.Close(dst)
	if err := s.own(dst, 0o750); err != nil {
		return refusal(stepexec.ExitSnapshot, "chown failed")
	}
	if err := copyTree(src, dst, 0, s); err != nil {
		_ = os.RemoveAll(roPath)
		return refusal(stepexec.ExitSnapshot, err.Error())
	}
	if s.skipped > 0 {
		fmt.Fprintf(os.Stderr, "wfx-stepexec: %d entries skipped (not the run's, another name, too large)\n", s.skipped)
	}
	return 0
}

// maxFileBytes bounds one file of the copy; a bigger one is skipped, not copied.
const maxFileBytes = 1 << 30

type snapshot struct {
	uid, gid int
	// chown is false only in the unit test, which is not root
	chown   bool
	files   int
	bytes   int64
	skipped int
}

// own gives a copied entry to root:<run gid> with mode.
func (s *snapshot) own(fd int, mode uint32) error {
	if s.chown {
		if err := unix.Fchown(fd, 0, s.gid); err != nil {
			return err
		}
	}
	return unix.Fchmod(fd, mode)
}

// openDirAt opens a directory under parent without following a link.
func openDirAt(parent int, name string) (int, error) {
	return unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func openDirPath(p string) (int, error) {
	return unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openFileAt opens a regular file under parent without following a link and
// without blocking on a fifo.
func openFileAt(parent int, name string) (int, error) {
	return unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
}

func copyTree(srcFd, dstFd, depth int, s *snapshot) error {
	if depth > 64 {
		return errors.New("checkout is nested too deeply")
	}
	dupFd, err := unix.Dup(srcFd)
	if err != nil {
		return errors.New("cannot list a directory")
	}
	dir := os.NewFile(uintptr(dupFd), "src")
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return errors.New("cannot list a directory")
	}
	for _, n := range names {
		if n == "." || n == ".." || strings.ContainsRune(n, '/') {
			continue
		}
		if s.files--; s.files < 0 {
			return errors.New("checkout has too many files")
		}
		var st unix.Stat_t
		if err := unix.Fstatat(srcFd, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue // gone: the step is not running now, but be safe
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			sub, err := openDirAt(srcFd, n)
			if err != nil {
				return errors.New("cannot open a directory")
			}
			var after unix.Stat_t
			if unix.Fstat(sub, &after) != nil || after.Ino != st.Ino || after.Dev != st.Dev {
				unix.Close(sub)
				return errors.New("a directory changed while it was copied")
			}
			if err := unix.Mkdirat(dstFd, n, 0o750); err != nil {
				unix.Close(sub)
				return errors.New("mkdir failed")
			}
			d, err := openDirAt(dstFd, n)
			if err != nil {
				unix.Close(sub)
				return errors.New("cannot open the copy")
			}
			err = s.own(d, 0o750)
			if err == nil {
				err = copyTree(sub, d, depth+1, s)
			}
			unix.Close(sub)
			unix.Close(d)
			if err != nil {
				return err
			}
		case unix.S_IFREG:
			if err := s.copyFile(srcFd, dstFd, n, &st); err != nil {
				return err
			}
		case unix.S_IFLNK:
			buf := make([]byte, 4096)
			l, err := unix.Readlinkat(srcFd, n, buf)
			if err != nil || l >= len(buf) {
				continue
			}
			if err := unix.Symlinkat(string(buf[:l]), dstFd, n); err != nil {
				return errors.New("symlink failed")
			}
		}
	}
	return nil
}

// copyFile copies one regular file, or skips it. Skipped: a file that is not
// the run's own (a hard link the run made to a file of root's or of another
// run is still that file's inode: copying it would publish it under the
// run's own permissions), one with more than one name, and one over
// maxFileBytes. Holes are kept, so a sparse file costs what it holds, and no
// more than its size at open is ever read, so a file growing under the copy
// cannot run it on.
func (s *snapshot) copyFile(srcFd, dstFd int, n string, st *unix.Stat_t) error {
	in, err := openFileAt(srcFd, n)
	if err != nil {
		return errors.New("cannot open a file")
	}
	defer unix.Close(in)
	var after unix.Stat_t
	if unix.Fstat(in, &after) != nil || after.Ino != st.Ino || after.Dev != st.Dev || after.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("a file changed while it was copied")
	}
	if int(after.Uid) != s.uid || after.Nlink > 1 || after.Size > maxFileBytes {
		s.skipped++
		return nil
	}
	if s.bytes -= after.Size; s.bytes < 0 {
		return errors.New("checkout is too large")
	}
	mode := uint32(0o640)
	if after.Mode&0o111 != 0 {
		mode = 0o750
	}
	out, err := unix.Openat(dstFd, n, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return errors.New("cannot create a file")
	}
	defer unix.Close(out)
	if err := unix.Ftruncate(out, after.Size); err != nil {
		return errors.New("copy failed")
	}
	// copy only the data extents
	var off int64
	buf := make([]byte, 1<<20)
	for off < after.Size {
		data, err := unix.Seek(in, off, unix.SEEK_DATA)
		if err != nil {
			break // no more data (ENXIO) or no hole support: the rest is a hole
		}
		hole, err := unix.Seek(in, data, unix.SEEK_HOLE)
		if err != nil || hole > after.Size {
			hole = after.Size
		}
		for data < hole {
			want := int64(len(buf))
			if hole-data < want {
				want = hole - data
			}
			r, err := unix.Pread(in, buf[:want], data)
			if err != nil || r == 0 {
				return errors.New("copy failed")
			}
			if _, err := unix.Pwrite(out, buf[:r], data); err != nil {
				return errors.New("copy failed")
			}
			data += int64(r)
		}
		off = hole
	}
	if err := s.own(out, mode); err != nil {
		return errors.New("chown failed")
	}
	return nil
}
