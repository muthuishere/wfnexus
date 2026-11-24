package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/muthuishere/wfnexus/agentadapter"

	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// AN ORGANIZATION'S STEPS RUN AS ANOTHER USER (wfnexus-hosted #41).
//
// The env allowlist (byok.go) decides what a step's process is GIVEN. It
// cannot decide what that process can READ: run as the server's own uid, a
// step reads /proc/<server pid>/environ (the server's original environment,
// every secret in it), /data/secret.key and the database, whatever it was
// given. So every process an organization's step starts — a `run:` shell,
// an agent CLI or ACP agent, the agent's `bash` tool, and git in its
// workspace — goes through wfx-stepexec and runs as uid 10002, in a run
// directory under stepexec.StepRoot, outside /data.
//
// Fail closed: with the helper missing or not installed setuid (any machine
// but the server image, e.g. a developer's Mac) an organization's run is
// refused. It never falls back to running as the server. A default-tenant
// project — every project of a single-owner install — runs as before.

// stepHelper is the helper the engine runs. A var only so a test can point
// it at a path that is NOT a valid helper; stepexec.Check still decides.
var stepHelper = stepexec.HelperPath

// runIsolated says whether a run belongs to an organization's project.
func (e *Engine) runIsolated(ctx context.Context, runID uuid.UUID) bool {
	return e.projectIsolated(ctx, e.projectOfRun(ctx, runID))
}

// orgExec starts an organization's processes through the helper.
type orgExec struct {
	// envDir is the server's own (0700, under /data) and never reachable by
	// the step user: the env files live there.
	envDir string
}

// orgExec returns the launcher for an organization's step, or the refusal
// that stops the step when the helper cannot be used.
func (e *Engine) orgExec() (*orgExec, error) {
	if err := stepexec.Check(stepHelper); err != nil {
		return nil, fmt.Errorf("this project belongs to an organization and its steps run only as the separate step user, which this server cannot do: %w", err)
	}
	if e.cfg.WorkDir == "" {
		return nil, errors.New("an organization's steps need the server's work dir (WFX_WORKDIR)")
	}
	dir := filepath.Join(e.cfg.WorkDir, ".step-env")
	if stepexec.UnderRoot(dir) {
		return nil, errors.New("the server's work dir must not be under " + stepexec.StepRoot)
	}
	// What the step user must never read has to be closed to it by its
	// permissions, not by convention: a volume made from an older image
	// (/data 0755) would hand it the secrets key. Checked, and refused.
	private := []string{e.cfg.WorkDir, e.cfg.SecretKeyPath}
	if e.cfg.StorageDriver == "sqlite" {
		db := strings.TrimPrefix(e.cfg.DatabaseURL, "file:")
		db, _, _ = strings.Cut(db, "?")
		private = append(private, db)
	}
	for _, p := range private {
		if p != "" && stepUserCanReach(p, stepexec.StepUID, stepexec.StepGID) {
			return nil, fmt.Errorf("%s is readable by the step user; make its directory private to the server (chmod 0700 /data) before an organization's steps can run", p)
		}
	}
	// The share root must be the server's and closed to writes by anyone
	// else (stepexec.ShareRoot).
	if err := checkShareRoot(); err != nil {
		return nil, err
	}
	return &orgExec{envDir: dir}, nil
}

// absProgram makes argv[0] an absolute path, resolved on the server's PATH:
// the helper itself never searches.
func absProgram(argv []string) ([]string, error) {
	if len(argv) == 0 {
		return nil, errors.New("no program")
	}
	out := append([]string{}, argv...)
	if !filepath.IsAbs(out[0]) {
		p, err := exec.LookPath(out[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", out[0], err)
		}
		if out[0], err = filepath.Abs(p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// wrap is the helper argv for argv as the step user in workdir, with env as
// its whole environment, and the function that removes the env file.
func (o *orgExec) wrap(workdir string, argv, env []string) ([]string, func(), error) {
	argv, err := absProgram(argv)
	if err != nil {
		return nil, nil, err
	}
	envFile, drop := "", func() {}
	if env != nil {
		if envFile, drop, err = stepexec.WriteEnvFile(o.envDir, env); err != nil {
			return nil, nil, fmt.Errorf("step env file: %w", err)
		}
	}
	return stepexec.Wrap(stepHelper, envFile, workdir, argv), drop, nil
}

// command is exec.CommandContext for argv as the step user. Cancelling ctx
// sends the helper SIGTERM, which it relays to the step's whole process
// group (the server may not signal a 10002 process itself); WaitDelay then
// kills the helper, and the step goes with it (parent-death signal).
func (o *orgExec) command(ctx context.Context, workdir string, argv, env []string) (*exec.Cmd, func(), error) {
	full, drop, err := o.wrap(workdir, argv, env)
	if err != nil {
		return nil, nil, err
	}
	c := exec.CommandContext(ctx, full[0], full[1:]...)
	c.Dir = workdir
	c.Env = []string{} // the helper reads nothing from its own environment
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 10 * time.Second
	return c, drop, nil
}

// helperRefusal is the error for a process that exited with one of the
// helper's own codes: the step never started, and this says why.
func helperRefusal(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stepexec.ExitError(ee.ExitCode())
	}
	return nil
}

// helperRefused is helperRefusal for a step whose stderr was captured: only
// an exit the HELPER announced on stderr ("wfx-stepexec: ...") counts, so a
// step that itself exits 213 is still the step's verdict. The helper's line
// names a reason, never a value.
func helperRefused(err error, stderr string) error {
	r := helperRefusal(err)
	if r == nil {
		return nil
	}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "wfx-stepexec: ") {
			return fmt.Errorf("%w: %s", r, strings.TrimPrefix(line, "wfx-stepexec: "))
		}
	}
	return nil
}

// orgRunDir makes an organization run's directory, StepRoot/<run>, as the
// step user (so it is the step user's, never the server's), and points the
// server's usual path, WorkDir/<run>, at it — every server-side path under
// the run (calls/, secrets/, the checkout) then lands there too.
func (e *Engine) orgRunDir(ctx context.Context, runID uuid.UUID) (string, error) {
	if _, err := e.orgExec(); err != nil {
		return "", err
	}
	real := filepath.Join(stepexec.StepRoot, runID.String())
	out, err := exec.CommandContext(ctx, stepHelper, "--init", runID.String()).CombinedOutput()
	if err != nil {
		if r := helperRefusal(err); r != nil {
			return "", fmt.Errorf("run directory: %w", r)
		}
		return "", fmt.Errorf("run directory: %v: %s", err, bytes.TrimSpace(out))
	}
	link := filepath.Join(e.cfg.WorkDir, runID.String())
	if err := os.MkdirAll(e.cfg.WorkDir, 0o755); err != nil {
		return "", err
	}
	fi, err := os.Lstat(link)
	switch {
	case os.IsNotExist(err):
		if err := os.Symlink(real, link); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	case fi.Mode()&os.ModeSymlink == 0:
		return "", fmt.Errorf("run directory %s exists and is not the step user's; refusing to run an organization's step in it", link)
	default:
		if t, _ := os.Readlink(link); t != real {
			return "", fmt.Errorf("run directory %s points elsewhere; refusing", link)
		}
	}
	return real, nil
}

// orgDirOf is the run directory (StepRoot/<run>) a path under StepRoot
// belongs to, or "".
func orgDirOf(p string) string {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(stepexec.StepRoot, real)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.Join(stepexec.StepRoot, strings.SplitN(rel, string(filepath.Separator), 2)[0])
}

// orgShareDir is the server's own directory for one organization run under
// stepexec.ShareRoot (2750, group wfxstep): the step user may read in it,
// never create or rename.
func (e *Engine) orgShareDir(runID uuid.UUID) (string, error) {
	dir := filepath.Join(stepexec.ShareRoot, runID.String())
	if err := os.Mkdir(dir, 0o750); err != nil && !os.IsExist(err) {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is not a directory of the server's", dir)
	}
	return dir, os.Chmod(dir, os.ModeSetgid|0o750)
}

// shareTemp makes a fresh directory in a share dir, PRIVATE until fill has
// put its files in it; then the files get fileMode and the directory 2750.
// Nothing is ever written where the step user could have put something
// first.
func shareTemp(shareDir, pattern string, fileMode os.FileMode, fill func(dir string) error) (string, error) {
	dir, err := os.MkdirTemp(shareDir, pattern)
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) { os.RemoveAll(dir); return "", err }
	if err := fill(dir); err != nil {
		return fail(err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return fail(err)
	}
	for _, ent := range ents {
		if err := os.Chmod(filepath.Join(dir, ent.Name()), fileMode); err != nil {
			return fail(err)
		}
	}
	if err := os.Chmod(dir, os.ModeSetgid|0o750); err != nil {
		return fail(err)
	}
	return dir, nil
}

// orgPath says whether dir is, or reaches through a link into, the step
// root: an organization's. Decided on the path as given (lexically, and by
// any link along it pointing into the step root) as well as resolved, so a
// step that swaps its checkout for a link OUT of the step root does not turn
// the server's git back into the server's.
func orgPath(dir string) bool {
	in := func(p string) bool {
		p = filepath.Clean(p)
		return p == stepexec.StepRoot || strings.HasPrefix(p, stepexec.StepRoot+string(filepath.Separator))
	}
	if dir == "" {
		return false
	}
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if in(p) {
			return true
		}
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if t, err := os.Readlink(p); err == nil && in(t) {
				return true
			}
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	return stepexec.UnderRoot(dir)
}

// gitAt runs git in dir. In an organization's run directory it runs as the
// step user: a step can write .git/config (core.fsmonitor, a diff driver,
// a hook) and git run there as the server would execute it as the server.
func gitAt(ctx context.Context, dir string, args ...string) *exec.Cmd {
	if orgPath(dir) {
		// The helper resolves dir itself and refuses one outside the step
		// root: never the server's git.
		argv := stepexec.Wrap(stepHelper, "", filepath.Clean(dir), append([]string{"/usr/bin/git"}, args...))
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		c.Env = []string{}
		return c
	}
	return exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
}

// orgToolEnv is the environment the step user's own setup commands get
// (clone, mkdir): enough for git, nothing of the server's.
func orgToolEnv(home string) []string {
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + home,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https:http:ssh:git:file",
	}
}

// asStep runs argv as the step user in dir and returns its combined output.
func (o *orgExec) asStep(ctx context.Context, dir string, stdin io.Reader, argv ...string) ([]byte, error) {
	c, drop, err := o.command(ctx, dir, argv, orgToolEnv(dir))
	if err != nil {
		return nil, err
	}
	defer drop()
	c.Stdin = stdin
	out, err := c.CombinedOutput()
	if err != nil {
		if r := helperRefused(err, string(out)); r != nil {
			return out, r
		}
		return out, fmt.Errorf("%s: %v: %s", filepath.Base(argv[0]), err, bytes.TrimSpace(out))
	}
	return out, nil
}

// prepareOrgWorkspace is prepareWorkspace for an organization's run. The
// checkout is made BY the step user in the run directory, so every file in
// it is the step user's and git there never has to trust another owner:
//
//   - repo_path (the project's checkout, which the step user cannot read —
//     it is under /data): the server bundles it into the run directory and
//     the step user clones the bundle. Never a git worktree, whose .git
//     points back into /data; never the checkout itself (isolate: false).
//   - repo_url: the step user clones it, with no credential of the server's.
//   - neither: an empty directory, made by the step user.
func (e *Engine) prepareOrgWorkspace(ctx context.Context, runID uuid.UUID, input map[string]any) (string, error) {
	org, err := e.orgExec()
	if err != nil {
		return "", err
	}
	runDir, err := e.orgRunDir(ctx, runID)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(runDir, "repo")
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() {
		return dir, nil // resumed: the run's own checkout
	}
	if p, _ := input["repo_path"].(string); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", err
		}
		if isolate, ok := input["isolate"].(bool); ok && !isolate {
			return "", errors.New("an organization's run always works in its own copy of the repository (isolate: false is not available)")
		}
		base, _ := input["base_branch"].(string)
		if base == "" {
			base = "HEAD"
		}
		if art, ok := e.artifactBase(runID); ok && art != "" {
			base = art
		}
		// Server-side git, on the project's checkout — not a step's.
		sha, err := exec.CommandContext(ctx, "git", "-C", p, "rev-parse", "--verify", "-q", base+"^{commit}").Output()
		if err != nil {
			return "", fmt.Errorf("base %q is not a commit of %s", base, p)
		}
		// The bundle is streamed to the step user, who writes and clones it:
		// the server writes nothing into the run directory.
		bundle := exec.CommandContext(ctx, "git", "-C", p, "bundle", "create", "-q", "-", "HEAD", "--all")
		pipe, err := bundle.StdoutPipe()
		if err != nil {
			return "", err
		}
		var bundleErr bytes.Buffer
		bundle.Stderr = &bundleErr
		if err := bundle.Start(); err != nil {
			return "", fmt.Errorf("git bundle: %w", err)
		}
		_, cloneErr := org.asStep(ctx, runDir, pipe, "/bin/sh", "-c",
			`cat > .wfx-seed.bundle && git clone -q --no-checkout .wfx-seed.bundle repo; rc=$?; rm -f .wfx-seed.bundle; exit $rc`)
		if err := bundle.Wait(); err != nil {
			return "", fmt.Errorf("git bundle: %v: %s", err, bytes.TrimSpace(bundleErr.Bytes()))
		}
		if cloneErr != nil {
			return "", cloneErr
		}
		if _, err := org.asStep(ctx, runDir, nil, "/usr/bin/git", "-C", "repo", "checkout", "-q", "--detach", strings.TrimSpace(string(sha))); err != nil {
			return "", err
		}
		e.emit(ctx, runID, "", "log", map[string]any{"text": "checkout " + dir + " from " + base + " (as the step user)"})
		return dir, e.restoreOrNote(ctx, runID, dir)
	}
	if url, _ := input["repo_url"].(string); url != "" {
		args := []string{"/usr/bin/git", "clone", "-q", "--depth", "50"}
		if b, _ := input["base_branch"].(string); b != "" {
			args = append(args, "--branch", b)
		}
		args = append(args, "--", url, "repo")
		e.emit(ctx, runID, "", "log", map[string]any{"text": "git clone " + url + " (as the step user)"})
		if _, err := org.asStep(ctx, runDir, nil, args...); err != nil {
			return "", fmt.Errorf("git clone: %w", err)
		}
		if base, ok := e.artifactBase(runID); ok && base != "" {
			if out, err := org.asStep(ctx, runDir, nil, "/usr/bin/git", "-C", "repo", "checkout", "-q", "--detach", base); err != nil {
				e.emit(ctx, runID, "", "log", map[string]any{"text": fmt.Sprintf("restore: base %s not in the clone (%v): %s", base, err, bytes.TrimSpace(out))})
			}
		}
		return dir, e.restoreOrNote(ctx, runID, dir)
	}
	if _, err := org.asStep(ctx, runDir, nil, "/bin/sh", "-c", "mkdir repo"); err != nil {
		return "", err
	}
	return dir, e.restoreOrNote(ctx, runID, dir)
}

// restoreOrgArtifact is restoreArtifact into an organization's workspace:
// the patch is applied and the files are unpacked BY the step user. As the
// server, a symlink the step left in the artifact would be a way to write
// anywhere the server can.
func (e *Engine) restoreOrgArtifact(ctx context.Context, runID uuid.UUID, ws string, m artifactManifest, patch []byte, files map[string]*tar.Header, data map[string][]byte) error {
	org, err := e.orgExec()
	if err != nil {
		return err
	}
	if len(patch) > 0 && m.Git {
		if out, err := org.asStep(ctx, ws, bytes.NewReader(patch), "/usr/bin/git", "apply", "--binary", "--whitespace=nowarn", "-"); err != nil {
			e.emit(ctx, runID, "", "log", map[string]any{"text": fmt.Sprintf("restore: changes.patch did not apply cleanly (%v): %s", err, bytes.TrimSpace(out))})
		}
	}
	if len(files) > 0 {
		var entries []tarEntry
		for rel, h := range files {
			entries = append(entries, tarEntry{hdr: *h, name: rel, body: data[rel]})
		}
		if err := org.untar(ctx, ws, entries); err != nil {
			return fmt.Errorf("restore: %w", err)
		}
	}
	e.emit(ctx, runID, "", "log", map[string]any{"text": fmt.Sprintf("restored the run's workspace from its artifact (base %s, %d file(s), as the step user)", m.BaseSHA, len(files))})
	return nil
}

// removeOrgRunDir removes an organization run's directory, given the
// server's symlink to it, and the run's share directory. The run directory
// is removed BY THE STEP USER: the step may have swapped it for a link to
// /data, and a recursive delete through that link as the server would empty
// /data. The helper refuses a run directory that is a link, and as the step
// user a delete can only reach what the step user could delete anyway.
func (e *Engine) removeOrgRunDir(link string) bool {
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(link)
	if err == nil && filepath.Dir(target) == stepexec.StepRoot && stepexec.ValidRunName(filepath.Base(target)) {
		if org, err := e.orgExec(); err != nil {
			log.Printf("engine: leaving %s: %v", target, err)
		} else if out, err := org.asStep(context.Background(), target, nil, "/bin/sh", "-c", `d=$(pwd -P) && cd / && rm -rf -- "$d"`); err != nil {
			log.Printf("engine: removing %s: %v %s", target, err, bytes.TrimSpace(out))
		}
		_ = os.RemoveAll(filepath.Join(stepexec.ShareRoot, filepath.Base(target)))
	}
	_ = os.Remove(link)
	return true
}

// tarEntry is one file for untar.
type tarEntry struct {
	hdr  tar.Header
	name string
	body []byte
}

// untar unpacks entries into dir AS THE STEP USER (busybox tar): files the
// server puts into an organization's workspace are written by the step user,
// so a link the step planted cannot carry a server write anywhere.
func (o *orgExec) untar(ctx context.Context, dir string, entries []tarEntry) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, en := range entries {
		h := en.hdr
		h.Name = en.name
		if h.Typeflag != tar.TypeSymlink {
			h.Size = int64(len(en.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeSymlink {
			if _, err := tw.Write(en.body); err != nil {
				return err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := o.asStep(ctx, dir, &buf, "/bin/busybox", "tar", "-x", "-f", "-")
	return err
}

// orgCallDir makes a module call's directory, calls/<key> in the run
// directory, as the step user, and checks it is still inside the run.
func (o *orgExec) orgCallDir(ctx context.Context, runDir, callDir string) error {
	rel, err := filepath.Rel(runDir, callDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		// callDir is under WorkDir/<run>, the symlink: compare resolved
		real, rerr := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(callDir)))
		if rerr != nil || real != runDir {
			return fmt.Errorf("call directory %s is not in the run directory", callDir)
		}
		rel = filepath.Join("calls", filepath.Base(callDir))
	}
	if _, err := o.asStep(ctx, runDir, nil, "/bin/sh", "-c", `mkdir -p -- "$0"`, rel); err != nil {
		return err
	}
	if orgDirOf(callDir) != runDir {
		return fmt.Errorf("call directory %s left the run directory", callDir)
	}
	return nil
}

// orgShellKey carries the agent `bash` tool's shell for an organization's
// step into buildToolkit.
type orgShellKey struct{}

type orgShell struct {
	argv []string // the helper, then /bin/sh -c
	base string   // the workspace: file tools are confined to it
}

func withOrgShell(ctx context.Context, s orgShell) context.Context {
	return context.WithValue(ctx, orgShellKey{}, s)
}

func orgShellFrom(ctx context.Context) (orgShell, bool) {
	s, ok := ctx.Value(orgShellKey{}).(orgShell)
	return s, ok
}

// wrapCommandAgent makes a one-shot agent CLI run as the step user: the
// helper becomes the binary and the CLI's own argv follows `--`. Its
// environment goes in the env file; the helper process itself gets the
// masked environment (byok.go).
func (o *orgExec) wrapCommandAgent(a *agentadapter.CommandAgent, workdir string) (func(), error) {
	argv, drop, err := o.wrap(workdir, append([]string{a.Bin}, a.Args...), a.Env)
	if err != nil {
		return nil, err
	}
	a.Bin, a.Args, a.Env = argv[0], argv[1:], orgMaskEnv(workdir)
	return drop, nil
}

// wrapACP is wrapCommandAgent for an ACP agent's config, before the agent
// is made. A model flag goes right after the real binary, where the adapter
// would have put it; the protocol then has nothing left to choose.
func (o *orgExec) wrapACP(cfg *agentadapter.ACP, workdir string) (func(), error) {
	if d := agentadapter.ACPPresets["devin"]; cfg.Argv == nil {
		cfg.Argv, cfg.ModelFlag = d.Argv, d.ModelFlag
		if cfg.Bin == "" {
			cfg.Bin = d.Bin
		}
	}
	argv := []string{cfg.Bin}
	if cfg.ModelFlag != "" && cfg.Model != "" {
		argv = append(argv, cfg.ModelFlag, cfg.Model)
		cfg.Model = ""
	}
	argv = append(append(argv, cfg.Argv...), cfg.ExtraArgs...)
	cwd := cfg.Cwd
	if cwd == "" {
		cwd = workdir
	}
	wrapped, drop, err := o.wrap(cwd, argv, cfg.Env)
	if err != nil {
		return nil, err
	}
	cfg.Bin, cfg.Argv, cfg.ExtraArgs, cfg.ModelFlag = wrapped[0], wrapped[1:], nil, ""
	cfg.Cwd, cfg.Env = cwd, orgMaskEnv(workdir)
	return drop, nil
}

// orgBashShell is the agent `bash` tool's shell for an organization's step:
// the helper with the step's whole environment, starting in the directory
// the tool sets per call ("."), then /bin/sh -c.
func (e *Engine) orgBashShell(workdir string, env map[string]string, keys providerKeys) (orgShell, func(), error) {
	org, err := e.orgExec()
	if err != nil {
		return orgShell{}, nil, err
	}
	if orgDirOf(workdir) == "" {
		return orgShell{}, nil, fmt.Errorf("an organization's step runs only in its own run directory under %s", stepexec.StepRoot)
	}
	resolved, err := resolveStepEnv(env, true)
	if err != nil {
		return orgShell{}, nil, err
	}
	full := append(append(orgBaseEnv(workdir), resolved...), e.isolationEnv(keys)...)
	argv, drop, err := org.wrap(".", []string{"/bin/sh", "-c"}, full)
	if err != nil {
		return orgShell{}, nil, err
	}
	return orgShell{argv: argv, base: workdir}, drop, nil
}

// resolveStepEnv expands a step's env references. An organization's step
// resolves them against its own env only (the project's values, the run's
// facts, the file's own names) — never this process's environment, where
// `${DATABASE_URL}` would hand it the server's.
func resolveStepEnv(env map[string]string, isolated bool) ([]string, error) {
	if !isolated {
		return workflow.ResolveEnv(env)
	}
	return workflow.ResolveEnvFrom(env, func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	})
}

// stageOrgFiles is prepareAttachments for an organization's run.
func (e *Engine) stageOrgFiles(ctx context.Context, runID uuid.UUID, def *workflow.Definition, workdir string) error {
	if len(def.Mount) > 0 {
		return errors.New("an organization's workflow cannot mount folders of the server (mount:); put what it needs in the repository or in the workflow's files")
	}
	if len(def.Files) > 0 {
		if err := workflow.CheckFiles("workflow files", def.Files, nil); err != nil {
			return err
		}
		org, err := e.orgExec()
		if err != nil {
			return err
		}
		var entries []tarEntry
		for _, f := range def.Files {
			mode := int64(f.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			entries = append(entries, tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Mode: mode, ModTime: time.Now()},
				name: filepath.ToSlash(filepath.Clean(filepath.FromSlash(f.Path))), body: f.Body})
		}
		if err := org.untar(ctx, workdir, entries); err != nil {
			return fmt.Errorf("workflow files: %w", err)
		}
	}
	e.mu.Lock()
	if e.attached == nil {
		e.attached = map[uuid.UUID]mountState{}
	}
	e.attached[runID] = mountState{Files: def.Files}
	e.mu.Unlock()
	return nil
}

// maxCopyOut caps a file the step user hands the server (an attachment).
const maxCopyOut = 64 << 20

// asStepOut is asStep with stdout alone returned, capped at max bytes.
func (o *orgExec) asStepOut(ctx context.Context, dir string, stdin io.Reader, max int64, argv ...string) ([]byte, error) {
	c, drop, err := o.command(ctx, dir, argv, orgToolEnv(dir))
	if err != nil {
		return nil, err
	}
	defer drop()
	c.Stdin = stdin
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	b, rerr := io.ReadAll(io.LimitReader(out, max+1))
	_, _ = io.Copy(io.Discard, out)
	if err := c.Wait(); err != nil {
		if r := helperRefused(err, stderr.String()); r != nil {
			return nil, r
		}
		return nil, fmt.Errorf("%s: %v: %s", filepath.Base(argv[0]), err, bytes.TrimSpace(stderr.Bytes()))
	}
	if rerr != nil {
		return nil, rerr
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("more than %d bytes", max)
	}
	return b, nil
}

// orgCopyOut is a file of an organization's workspace, read BY THE STEP
// USER and handed to the server as a private copy: whatever the step swaps
// the path for, the bytes are only what the step user could read.
func (e *Engine) orgCopyOut(ctx context.Context, workdir, path string) (string, func(), error) {
	org, err := e.orgExec()
	if err != nil {
		return "", nil, err
	}
	b, err := org.asStepOut(ctx, workdir, nil, maxCopyOut, "/bin/sh", "-c", `exec cat -- "$0"`, path)
	if err != nil {
		return "", nil, fmt.Errorf("attachment: %w", err)
	}
	dir, err := os.MkdirTemp("", "wfx-attach-")
	if err != nil {
		return "", nil, err
	}
	done := func() { os.RemoveAll(dir) }
	p := filepath.Join(dir, filepath.Base(path))
	if err := os.WriteFile(p, b, 0o600); err != nil {
		done()
		return "", nil, err
	}
	return p, done, nil
}

// orgTarOut is the archive's files of an organization's workspace, packed
// BY THE STEP USER (busybox tar, links stored as links), read back as tar
// entries: the server never opens a workspace file by path.
func (e *Engine) orgTarOut(ctx context.Context, ws string, rels []string) (*tar.Reader, error) {
	org, err := e.orgExec()
	if err != nil {
		return nil, err
	}
	if len(rels) == 0 {
		return tar.NewReader(bytes.NewReader(nil)), nil
	}
	list := strings.Join(rels, "\n") + "\n"
	b, err := org.asStepOut(ctx, ws, strings.NewReader(list), 1<<30, "/bin/busybox", "tar", "-c", "-f", "-", "-T", "-")
	if err != nil {
		return nil, fmt.Errorf("archive: %w", err)
	}
	return tar.NewReader(bytes.NewReader(b)), nil
}
