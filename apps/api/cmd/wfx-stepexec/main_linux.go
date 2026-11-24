//go:build linux

// wfx-stepexec runs one organization step process as the step user (uid
// 10002), never as the server (uid 10001). It is installed root:wfx 4750, so
// only the server can start it, and it starts as root.
//
//	wfx-stepexec --init <run>
//	wfx-stepexec [--env-file <path>] --workdir <dir> -- <absolute program> [args...]
//
// It runs as two processes. The SUPERVISOR is what the server started: it
// starts the CHILD stage (this binary again), then drops itself to real uid
// 10001 / effective uid 10002 — the server can still signal it, it can signal
// the step, and it holds no root — relays the server's signals to the step's
// process group, and exits with the step's status. The child validates
// everything, drops to 10002 for good and execs the program. Two processes
// because a step running as 10002 cannot be signalled by 10001: exec in place
// would make a cancelled or timed-out step unkillable.
//
// There is no shell anywhere in here, and no flag, env variable or argument
// that names a uid: the target uid is a constant (internal/stepexec).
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
	if req.Init != "" || req.Rmdir != "" || req.Kill {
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

// dropToStep is the one-way drop: supplementary groups, then gid, then uid,
// each checked; then every id verified and root proven gone.
func dropToStep(uid int) int {
	if err := unix.Setgroups([]int{}); err != nil {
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
	if g, err := unix.Getgroups(); err != nil || len(g) != 0 {
		return refusal(stepexec.ExitVerify, "supplementary groups are not empty after the drop")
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
	case req.Kill:
		// As the run's uid, never root: it can signal that uid's
		// processes and nothing else.
		if c := dropToStep(req.UID); c != 0 {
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
	if c := dropToStep(req.UID); c != 0 {
		return c
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return refusal(stepexec.ExitNoNewPrivs, "PR_SET_NO_NEW_PRIVS failed")
	}
	if v, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0); err != nil || v != 1 {
		return refusal(stepexec.ExitNoNewPrivs, "no_new_privs did not stick")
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
	runDir := filepath.Join(stepexec.StepRoot, strings.SplitN(strings.TrimPrefix(workdir, stepexec.StepRoot+"/"), "/", 2)[0])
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

func errno(err error) string {
	var en unix.Errno
	if errors.As(err, &en) {
		return en.Error()
	}
	return "unknown error"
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
