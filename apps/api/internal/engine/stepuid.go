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

// sharedDir makes a directory the server creates for an organization's step
// (story files, data files, a call dir, a scratch dir) usable by the step
// user: group wfxstep through the run directory's setgid bit, rwx for the
// group, nothing for others.
func sharedDir(dir string) error {
	if err := os.MkdirAll(dir, 0o770); err != nil {
		return err
	}
	return os.Chmod(dir, os.ModeSetgid|0o770)
}

// sharedTemp is os.MkdirTemp inside an organization's run directory.
func sharedTemp(runDir, pattern string) (string, error) {
	dir, err := os.MkdirTemp(runDir, pattern)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, os.ModeSetgid|0o770); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// gitAt runs git in dir. In an organization's run directory it runs as the
// step user: a step can write .git/config (core.fsmonitor, a diff driver,
// a hook) and git run there as the server would execute it as the server.
func gitAt(ctx context.Context, dir string, args ...string) *exec.Cmd {
	if stepexec.UnderRoot(dir) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			real = dir
		}
		argv := stepexec.Wrap(stepHelper, "", real, append([]string{"/usr/bin/git"}, args...))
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
		bundle := filepath.Join(runDir, ".wfx-seed.bundle")
		if out, err := exec.CommandContext(ctx, "git", "-C", p, "bundle", "create", "-q", bundle, "HEAD", "--all").CombinedOutput(); err != nil {
			return "", fmt.Errorf("git bundle: %v: %s", err, bytes.TrimSpace(out))
		}
		defer os.Remove(bundle)
		if err := os.Chmod(bundle, 0o640); err != nil {
			return "", err
		}
		if _, err := org.asStep(ctx, runDir, nil, "/usr/bin/git", "clone", "-q", "--no-checkout", bundle, "repo"); err != nil {
			return "", err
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
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for rel, h := range files {
			hh := *h
			hh.Name = rel
			if err := tw.WriteHeader(&hh); err != nil {
				return err
			}
			if hh.Typeflag != tar.TypeSymlink {
				if _, err := tw.Write(data[rel]); err != nil {
					return err
				}
			}
		}
		if err := tw.Close(); err != nil {
			return err
		}
		if _, err := org.asStep(ctx, ws, &buf, "/bin/busybox", "tar", "-x", "-f", "-"); err != nil {
			return fmt.Errorf("restore: %w", err)
		}
	}
	e.emit(ctx, runID, "", "log", map[string]any{"text": fmt.Sprintf("restored the run's workspace from its artifact (base %s, %d file(s), as the step user)", m.BaseSHA, len(files))})
	return nil
}

// removeOrgRunDir removes an organization run's directory through the
// server's symlink to it. The step user's files are group-writable (the
// helper's umask), so the server — a member of that group — can delete them.
func removeOrgRunDir(link string) bool {
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	if target, err := os.Readlink(link); err == nil && filepath.Dir(target) == stepexec.StepRoot && stepexec.ValidRunName(filepath.Base(target)) {
		// Child by child: os.RemoveAll(target) would open the step root,
		// which the server may enter but not list (0730).
		ents, _ := os.ReadDir(target)
		for _, ent := range ents {
			if err := os.RemoveAll(filepath.Join(target, ent.Name())); err != nil {
				log.Printf("engine: removing %s: %v", target, err)
			}
		}
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			log.Printf("engine: removing %s: %v", target, err)
		}
	}
	_ = os.Remove(link)
	return true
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
	resolved, err := workflow.ResolveEnv(env)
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
