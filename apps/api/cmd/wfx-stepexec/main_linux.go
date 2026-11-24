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
	if req.Init != "" {
		// Nothing long-lived to supervise.
		return child(args)
	}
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
	if err := unix.Setresgid(stepexec.StepGID, stepexec.StepGID, stepexec.StepGID); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitDropGID, "supervisor: setresgid failed")
	}
	if err := unix.Setresuid(stepexec.CallerUID, stepexec.StepUID, stepexec.CallerUID); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return refusal(stepexec.ExitDropUID, "supervisor: setresuid failed")
	}
	if r, e, s := unix.Getresuid(); r != stepexec.CallerUID || e != stepexec.StepUID || s != stepexec.CallerUID {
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
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			for _, pid := range childrenOf(os.Getpid()) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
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
func dropToStep() int {
	if err := unix.Setgroups([]int{}); err != nil {
		return refusal(stepexec.ExitDropGroups, "setgroups failed")
	}
	if err := unix.Setgid(stepexec.StepGID); err != nil {
		return refusal(stepexec.ExitDropGID, "setgid failed")
	}
	if err := unix.Setuid(stepexec.StepUID); err != nil {
		return refusal(stepexec.ExitDropUID, "setuid failed")
	}
	ru, eu, su := unix.Getresuid()
	rg, eg, sg := unix.Getresgid()
	if unix.Getuid() != stepexec.StepUID || unix.Geteuid() != stepexec.StepUID ||
		unix.Getgid() != stepexec.StepGID || unix.Getegid() != stepexec.StepGID ||
		ru != stepexec.StepUID || eu != stepexec.StepUID || su != stepexec.StepUID ||
		rg != stepexec.StepGID || eg != stepexec.StepGID || sg != stepexec.StepGID {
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
	if req.Init != "" {
		// The run directory is made BY the step user, so it is the step
		// user's: nothing is created or chowned as root.
		if c := dropToStep(); c != 0 {
			return c
		}
		dir := filepath.Join(stepexec.StepRoot, req.Init)
		if err := unix.Mkdir(dir, 0o770); err != nil && !errors.Is(err, unix.EEXIST) {
			return refusal(stepexec.ExitInit, "mkdir failed")
		}
		var st unix.Stat_t
		if err := unix.Lstat(dir, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != stepexec.StepUID {
			return refusal(stepexec.ExitInit, "run directory exists and is not the step user's")
		}
		// setgid: everything made inside belongs to group wfxstep, which the
		// server is a member of — that is how it reads results and cleans up.
		if err := unix.Chmod(dir, 0o2770); err != nil {
			return refusal(stepexec.ExitInit, "chmod failed")
		}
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
	workdir, err := stepexec.CheckWorkdir(wd, stepexec.StepRoot, filepath.EvalSymlinks, lstat)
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
	if c := dropToStep(); c != 0 {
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
	unix.Umask(0o007)
	if env == nil {
		env = []string{}
	}
	// The RESOLVED path is executed; argv[0] stays as given (busybox picks
	// its applet from it).
	err = unix.Exec(target, req.Argv, env)
	return refusal(stepexec.ExitExec, "exec failed: "+errno(err))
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
