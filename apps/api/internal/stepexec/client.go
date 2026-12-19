package stepexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Wrap is the argv that runs argv as the step user in workdir: the helper,
// then the real program. lim carries the per-run resource ceilings (zero
// fields are the helper's compiled defaults). envFile may be "" (the program
// gets an empty environment). The helper's own environment is never passed
// on, so what the caller puts in the helper's Env does not matter. browser
// is true for a web.* step only: it may run the image's Chromium (BrowserGID).
func Wrap(helper string, uid int, lim RLimits, browser bool, envFile, workdir string, argv []string) []string {
	out := []string{helper, "--uid", strconv.Itoa(uid)}
	if browser {
		out = append(out, "--browser")
	}
	if lim.NProc > 0 {
		out = append(out, "--rlimit-nproc", strconv.Itoa(lim.NProc))
	}
	if lim.AS > 0 {
		out = append(out, "--rlimit-as", strconv.FormatInt(lim.AS, 10))
	}
	if lim.FSize > 0 {
		out = append(out, "--rlimit-fsize", strconv.FormatInt(lim.FSize, 10))
	}
	if envFile != "" {
		out = append(out, "--env-file", envFile)
	}
	out = append(out, "--workdir", workdir, "--")
	return append(out, argv...)
}

// helperInfo is what Check needs to know about the installed helper.
type helperInfo struct {
	exists  bool
	regular bool
	uid     int
	gid     int
	mode    fs.FileMode
}

// statHelper is replaced on Linux (client_linux.go) to read uid/gid.
var statHelper = func(p string) (helperInfo, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return helperInfo{}, err
	}
	return helperInfo{exists: true, regular: fi.Mode().IsRegular(), uid: -1, gid: -1, mode: fi.Mode()}, nil
}

// ErrUnavailable is why an organization's step is refused when the helper is
// not usable here. It is never a reason to run the step as the server.
var ErrUnavailable = errors.New("organization steps run only as the separate step user, through " + HelperPath)

// Check says whether the helper is installed as it must be: Linux, a regular
// file owned root:wfx, setuid, mode 4750, and the step root present. Any
// miss is an error and the caller refuses the step.
func Check(helper string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("%w: this platform (%s) has no step user", ErrUnavailable, runtime.GOOS)
	}
	hi, err := statHelper(helper)
	if err != nil || !hi.exists {
		return fmt.Errorf("%w: the helper is missing", ErrUnavailable)
	}
	if err := checkHelperInfo(hi); err != nil {
		return err
	}
	if fi, err := os.Stat(StepRoot); err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: %s is missing", ErrUnavailable, StepRoot)
	}
	return nil
}

// checkHelperInfo is the installed-helper rule: a regular file, root:wfx,
// setuid, 0750 — exactly what infra/Dockerfile installs, and nothing looser.
func checkHelperInfo(hi helperInfo) error {
	switch {
	case !hi.regular:
		return fmt.Errorf("%w: the helper is not a regular file", ErrUnavailable)
	case hi.uid != 0:
		return fmt.Errorf("%w: the helper is not owned by root", ErrUnavailable)
	case hi.gid != CallerGID:
		return fmt.Errorf("%w: the helper's group is not the server's", ErrUnavailable)
	case hi.mode&fs.ModeSetuid == 0:
		return fmt.Errorf("%w: the helper is not setuid", ErrUnavailable)
	case hi.mode.Perm() != 0o750:
		return fmt.Errorf("%w: the helper's mode is not 4750", ErrUnavailable)
	}
	return nil
}

// UnderRoot says whether dir resolves into StepRoot, i.e. is an
// organization's run directory. The server never runs anything there as
// itself (git included): a step could have planted a config that executes.
func UnderRoot(dir string) bool {
	if dir == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		real = filepath.Clean(dir)
	}
	return real == StepRoot || strings.HasPrefix(real, StepRoot+string(filepath.Separator))
}

// WriteEnvFile writes env as a private (0600) file in dir, which must be the
// server's own and never reachable by the step user, and returns its path
// and the function that removes it.
func WriteEnvFile(dir string, env []string) (string, func(), error) {
	b, err := EncodeEnv(env)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(dir, "step-*.env")
	if err != nil {
		return "", nil, err
	}
	p := f.Name()
	drop := func() { _ = os.Remove(p) }
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		drop()
		return "", nil, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		drop()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		drop()
		return "", nil, err
	}
	return p, drop, nil
}

// ExitError turns a helper's exit code into an error naming the refusal, or
// nil when the code is not one of the helper's.
func ExitError(code int) error {
	if !IsRefusal(code) {
		return nil
	}
	return &Refusal{Code: code, Msg: Reason(code)}
}
