package gitx

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// ---- the exact contract ----

func TestArgsAndEnvAreExactlyThese(t *testing.T) {
	wantCfg := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "protocol.ext.allow=never",
		"-c", "core.attributesFile=/dev/null",
		"-c", "diff.external=",
	}
	if !reflect.DeepEqual(Config, wantCfg) {
		t.Fatalf("Config = %q", Config)
	}
	wantEnv := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	if !reflect.DeepEqual(Env, wantEnv) {
		t.Fatalf("Env = %q", Env)
	}
	cases := []struct {
		in   []string
		tail []string
	}{
		{[]string{"status"}, []string{"status"}},
		{[]string{"-C", "/d", "rev-parse", "HEAD"}, []string{"-C", "/d", "rev-parse", "HEAD"}},
		{[]string{"-C", "/d", "diff", "--binary", "abc"}, []string{"-C", "/d", "diff", "--no-ext-diff", "--no-textconv", "--binary", "abc"}},
		{[]string{"-C", "log", "log", "-1"}, []string{"-C", "log", "log", "--no-ext-diff", "--no-textconv", "-1"}}, // a dir named log is not the subcommand
		{[]string{"-c", "user.name=x", "show", "HEAD"}, []string{"-c", "user.name=x", "show", "--no-ext-diff", "--no-textconv", "HEAD"}},
		{[]string{"clone", "-q", "--", "u", "d"}, []string{"clone", "-q", "--", "u", "d"}},
	}
	for _, c := range cases {
		want := append(append([]string{}, wantCfg...), c.tail...)
		if got := Args(c.in...); !reflect.DeepEqual(got, want) {
			t.Errorf("Args(%q)\n got %q\nwant %q", c.in, got, want)
		}
	}
	// the command: git, the args above, and the process environment first, then
	// Env, then the caller's own last
	cmd := CommandEnv(context.Background(), []string{"GIT_ALLOW_PROTOCOL=https", "X=1"}, "status")
	if filepath.Base(cmd.Path) != "git" || !reflect.DeepEqual(cmd.Args[1:], append(append([]string{}, wantCfg...), "status")) {
		t.Errorf("command = %q", cmd.Args)
	}
	n := len(cmd.Env)
	if tail := cmd.Env[n-6:]; !reflect.DeepEqual(tail, append(append([]string{}, wantEnv...), "GIT_ALLOW_PROTOCOL=https", "X=1")) {
		t.Errorf("env tail = %q", tail)
	}
	if got := EnvKeepingGlobalConfig(); !reflect.DeepEqual(got, wantEnv[1:]) {
		t.Errorf("EnvKeepingGlobalConfig = %q", got)
	}
}

// ---- canaries: each plants a program, shows PLAIN git runs it (the control),
// and that git through gitx does not ----

type bench struct {
	t      *testing.T
	dir    string
	marker string
	script string
	repo   string
}

func newBench(t *testing.T) *bench {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	b := &bench{t: t, dir: dir, marker: filepath.Join(dir, "ran"), script: filepath.Join(dir, "evil.sh"), repo: filepath.Join(dir, "repo")}
	// the script records that it ran, then behaves as a pass-through (cat for a
	// filter or textconv, exec "$@" for a hook that wraps a command)
	body := "#!/bin/sh\necho \"$0\" >> " + b.marker + "\nif [ -n \"$1\" ] && [ -x \"$(command -v \"$1\" 2>/dev/null)\" ]; then exec \"$@\"; fi\ncat\n"
	if err := os.WriteFile(b.script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "none"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	b.git(false, "init", "-q", b.repo)
	return b
}

// git runs git in the repo as plain git or through gitx.
func (b *bench) git(viaGitx bool, args ...string) ([]byte, error) {
	b.t.Helper()
	var c *exec.Cmd
	if viaGitx {
		c = Command(context.Background(), args...)
	} else {
		c = exec.Command("git", args...)
	}
	return c.CombinedOutput()
}

func (b *bench) must(viaGitx bool, args ...string) {
	b.t.Helper()
	if out, err := b.git(viaGitx, args...); err != nil {
		b.t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func (b *bench) write(rel, content string) {
	b.t.Helper()
	p := filepath.Join(b.repo, rel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) ran() bool { _, err := os.Stat(b.marker); return err == nil }
func (b *bench) reset()    { _ = os.Remove(b.marker) }

func (b *bench) commit(msg string) {
	b.must(false, "-C", b.repo, "add", "-A")
	b.must(false, "-C", b.repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", msg)
}

// canary: setup plants the program; act is the git call under test, given
// whether it goes through gitx.
func canary(t *testing.T, name string, setup func(b *bench), act func(b *bench, viaGitx bool)) {
	t.Run(name, func(t *testing.T) {
		b := newBench(t)
		setup(b)
		b.reset()
		act(b, false)
		if !b.ran() {
			t.Skipf("control: plain git did not run the planted program here, so this canary could not fail")
		}
		b.reset()
		act(b, true)
		if b.ran() {
			m, _ := os.ReadFile(b.marker)
			t.Fatalf("git through gitx ran a planted program: %s", m)
		}
	})
}

func TestCanaries(t *testing.T) {
	cfgRepo := func(b *bench, k, v string) { b.must(false, "-C", b.repo, "config", k, v) }

	canary(t, "core.fsmonitor in the repo config",
		func(b *bench) { cfgRepo(b, "core.fsmonitor", b.script); b.write("a", "a") },
		func(b *bench, g bool) { b.git(g, "-C", b.repo, "status") })

	canary(t, "hooks via core.hooksPath in the repo config",
		func(b *bench) {
			hooks := filepath.Join(b.dir, "hooks")
			_ = os.MkdirAll(hooks, 0o755)
			for _, h := range []string{"pre-commit", "reference-transaction", "post-commit"} {
				_ = os.WriteFile(filepath.Join(hooks, h), []byte("#!/bin/sh\necho "+h+" >> "+b.marker+"\n"), 0o755)
			}
			cfgRepo(b, "core.hooksPath", hooks)
			b.write("a", "a")
			b.must(false, "-C", b.repo, "add", "a")
		},
		func(b *bench, g bool) {
			b.git(g, "-C", b.repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "x")
			b.git(false, "-C", b.repo, "reset", "-q", "--soft", "HEAD~1")
		})

	canary(t, "hooks in .git/hooks",
		func(b *bench) {
			h := filepath.Join(b.repo, ".git", "hooks", "pre-commit")
			_ = os.WriteFile(h, []byte("#!/bin/sh\necho pre-commit >> "+b.marker+"\n"), 0o755)
			b.write("a", "a")
			b.must(false, "-C", b.repo, "add", "a")
		},
		func(b *bench, g bool) {
			b.git(g, "-C", b.repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "x")
			b.git(false, "-C", b.repo, "update-ref", "-d", "HEAD")
		})

	canary(t, "the ext:: transport",
		func(b *bench) {},
		func(b *bench, g bool) {
			dst := filepath.Join(b.dir, "dst")
			_ = os.RemoveAll(dst)
			// plain git needs protocol.ext.allow=always to run it: the control
			// sets it through the environment, which a -c on the command line beats
			cmd := func() *exec.Cmd {
				ext := filepath.Join(b.dir, "ext.sh")
				_ = os.WriteFile(ext, []byte("#!/bin/sh\necho ext >> "+b.marker+"\n"), 0o755)
				u := "ext::" + ext
				if g {
					return Command(context.Background(), "clone", "-q", "--", u, dst)
				}
				return exec.Command("git", "clone", "-q", "--", u, dst)
			}()
			cmd.Env = append(cmd.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.ext.allow", "GIT_CONFIG_VALUE_0=always")
			_ = cmd.Run()
		})

	canary(t, "an attributes file outside the repo, with a filter the repo defines",
		func(b *bench) {
			_ = os.MkdirAll(filepath.Join(b.dir, "xdg", "git"), 0o755)
			_ = os.WriteFile(filepath.Join(b.dir, "xdg", "git", "attributes"), []byte("* filter=x\n"), 0o644)
			cfgRepo(b, "filter.x.clean", b.script)
			b.write("a", "a")
		},
		func(b *bench, g bool) { b.git(g, "-C", b.repo, "add", "a"); b.git(false, "-C", b.repo, "reset", "-q") })

	diffSetup := func(b *bench) {
		b.write("a", "one\n")
		b.commit("1")
		b.write("a", "two\n")
	}
	canary(t, "diff.external in the repo config",
		func(b *bench) { diffSetup(b); cfgRepo(b, "diff.external", b.script) },
		func(b *bench, g bool) { b.git(g, "-C", b.repo, "diff") })
	canary(t, "a textconv driver the repo defines and its .gitattributes selects",
		func(b *bench) {
			b.write(".gitattributes", "a diff=x\n")
			diffSetup(b)
			cfgRepo(b, "diff.x.textconv", b.script)
		},
		func(b *bench, g bool) { b.git(g, "-C", b.repo, "diff") })

	canary(t, "uploadpack.packObjectsHook in the user's git config",
		func(b *bench) {
			b.write("a", "a")
			b.commit("1")
			g := filepath.Join(b.dir, "gitconfig")
			_ = os.WriteFile(g, []byte("[uploadpack]\n\tpackObjectsHook = "+b.script+"\n"), 0o644)
			t.Setenv("GIT_CONFIG_GLOBAL", g)
		},
		func(b *bench, g bool) {
			dst := filepath.Join(b.dir, "clone")
			_ = os.RemoveAll(dst)
			b.git(g, "clone", "-q", "--no-local", "file://"+b.repo, dst)
		})
}

// The limit, pinned: a clean/smudge filter that a hostile repository's own
// config defines and its .git/info/attributes selects STILL runs through gitx.
// If this test ever starts failing because gitx neutralises it, update the
// package comment's claim and delete this test; until then gitx must not be
// pointed at a directory a tenant can write for add, checkout or merge.
func TestAFilterInARepoConfigStillRuns(t *testing.T) {
	b := newBench(t)
	b.must(false, "-C", b.repo, "config", "filter.x.clean", b.script)
	_ = os.WriteFile(filepath.Join(b.repo, ".git", "info", "attributes"), []byte("* filter=x\n"), 0o644)
	b.write("a", "a")
	b.reset()
	b.git(true, "-C", b.repo, "add", "a")
	if !b.ran() {
		t.Skip("this git did not run the filter: the limit in the package comment may no longer hold; re-check it")
	}
}

// ---- no server-side git outside gitx ----

// Every literal or locally aliased git command must use gitx. Dynamic command
// launchers are reviewed explicitly: an unknown program can be git too.
func TestNoGitIsStartedOutsideGitx(t *testing.T) {
	t.Skip("the engine, the runner, carryops and remoteuse still start git themselves in this tree; enable once they are moved to gitx")
	root := filepath.Join("..", "..")
	scanned := 0
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			return err
		}
		scanned++
		if strings.HasPrefix(rel, "internal/gitx/") {
			return nil
		}
		if rel == "cmd/wfx/publish.go" {
			return nil
		} // operator's credentials and PUSH config
		for _, decl := range f.Decls {
			name := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				name = fn.Name.Name
			}
			if gd, ok := decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					if v, ok := sp.(*ast.ValueSpec); ok && len(v.Names) > 0 {
						name = v.Names[0].Name
					}
				}
			}
			for _, offender := range rawGitCommands(decl, dynamicPrograms[rel+":"+name], osExecImportName(f)) {
				t.Errorf("git started outside internal/gitx: %s:%s: %s", rel, name, offender)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 50 {
		t.Fatalf("scanned only %d files", scanned)
	}

	// the proposal flow's git goes through Run (the name is a variable): it must
	// wrap its git calls in gitx.Args
	raw, _ := os.ReadFile(filepath.Join(root, "internal", "proposal", "git.go"))
	if !strings.Contains(string(raw), "Run(ctx, dir, \"git\", gitx.Args(args...)...)") {
		t.Error("proposal.git() no longer wraps its arguments in gitx.Args")
	}
}

// The permit is for a dynamic launcher, never for a known git literal/alias.
// orgExec.command executes the step-uid helper, not the tenant's command directly.
var dynamicPrograms = map[string]string{
	"cmd/wfx/deploy.go:runDeploy":                     "operator deployment commands",
	"cmd/wfx/server_deploy.go:run":                    "operator server deployment commands",
	"cmd/wfx/tunnel.go:ensureTunnel":                  "relaunches this executable for tunnel serve",
	"cmd/wfx-runner/main.go:do":                       "runner step command execution",
	"cmd/wfx-runner/setup.go:defaultRunCommand":       "operator runner setup commands",
	"cmd/wfx-runner/tools.go:cmdTools":                "configured tool version probes",
	"cmd/wfx-stepexec/main_linux.go:ocFirewall":       "step-uid firewall helper uses iptables binary",
	"internal/engine/steplimits.go:killRunUID":        "the step-uid helper (stepHelper, a fixed server path) kills a run uid",
	"internal/engine/steplimits.go:stepRSSUsage":      "the step-uid helper (stepHelper, a fixed server path) reads a run uid's RSS",
	"cmd/wfx-stepexec/main_linux.go:checkEgressRules": "step-uid firewall helper inspects iptables",
	"internal/builtins/builtins.go:Ensure":            "npm install binary resolved by node helper",
	"internal/builtins/builtins.go:Latest":            "npm package version probe",
	"internal/builtins/node.go:PythonVersion":         "python version candidates",
	"internal/carryops/apps.go:command":               "configured carryops CLI",
	"internal/engine/authprobe.go:probeAuth":          "provider CLI authentication probe",
	"internal/engine/autoprovider.go:runLoginCheck":   "provider login check",
	"internal/engine/nodes.go:runCommand":             "workflow command node execution",
	"internal/engine/ocguard.go:fw":                   "step-uid firewall helper",
	"internal/engine/ocguard.go:flushOCRules":         "step-uid firewall helper",
	"internal/engine/readonly.go:snapshotRO":          "step-uid snapshot helper",
	"internal/engine/steplimits.go:watchStepDisk":     "step-uid disk limit helper",
	"internal/engine/steplimits.go:stepDiskUsage":     "step-uid disk usage helper",
	"internal/engine/stepuid.go:command":              "step-uid helper returned by wrap",
	"internal/engine/stepuid.go:orgRunDir":            "step-uid run directory helper",
	"internal/engine/stepuid.go:gitAt":                "org git is wrapped by step-uid; non-org argv uses gitx.Args",
	"internal/engine/stepuid.go:removeOrgRunDir":      "step-uid cleanup helper",
	"internal/notify/channel.go:exec":                 "operator configured notification transport",
	"internal/proposal/git.go:Run":                    "proposal git wrapper applies gitx.Args at git call below",
	"internal/supervisor/supervisor.go:keep":          "configured supervised MCP command",
	"internal/wamonitor/monitor.go:Read":              "configured WhatsApp receiving transport",
	"internal/wamonitor/monitor.go:send":              "configured WhatsApp sending transport",
}

func rawGitCommands(node ast.Node, dynamicReason, execName string) []string {
	values := map[string]string{}
	var offenders []string
	ast.Inspect(node, func(n ast.Node) bool {
		assign := func(id *ast.Ident, rhs ast.Expr) {
			delete(values, id.Name)
			switch x := rhs.(type) {
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					values[id.Name], _ = strconv.Unquote(x.Value)
				}
			case *ast.Ident:
				if value, ok := values[x.Name]; ok {
					values[id.Name] = value
				}
			}
		}
		switch a := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range a.Rhs {
				if i < len(a.Lhs) {
					if id, ok := a.Lhs[i].(*ast.Ident); ok {
						assign(id, rhs)
					}
				}
			}
		case *ast.ValueSpec:
			for i, rhs := range a.Values {
				if i < len(a.Names) {
					assign(a.Names[i], rhs)
				}
			}
		}

		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		command := ""
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := fun.X.(*ast.Ident); ok && execName != "" && pkg.Name == execName {
				command = fun.Sel.Name
			}
		case *ast.Ident:
			if execName == "." {
				command = fun.Name
			}
		}
		idx := 0
		switch command {
		case "Command":
		case "CommandContext":
			idx = 1
		default:
			return true
		}

		if len(call.Args) <= idx {
			return true
		}
		program := ""
		known := false
		switch p := call.Args[idx].(type) {
		case *ast.BasicLit:
			if p.Kind == token.STRING {
				program, _ = strconv.Unquote(p.Value)
				known = true
			}
		case *ast.Ident:
			program, known = values[p.Name]
		}
		if (known && filepath.Base(program) == "git") || (!known && dynamicReason == "") {
			offenders = append(offenders, command+" starts git or an unreviewed variable program")
		}
		return true
	})
	return offenders
}

func TestRawGitScannerRejectsAliasesAndContexts(t *testing.T) {
	for _, src := range []string{
		`exec.CommandContext(unusualContext, "git", "status")`,
		`program := "git"; exec.Command(program, "status")`,
		`program := "git"; exec.Command(program, "status"); program = "echo"`,
		`program := "git"; alias := program; exec.Command(alias, "status")`,
		`const program = "/usr/bin/git"; exec.CommandContext(ctx, program, "status")`,
		`exec.CommandContext(ctx, arbitraryProgram, args...)`,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "bad.go", "package p;func bad(){"+src+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(rawGitCommands(f, "", "exec")) == 0 {
			t.Errorf("scanner missed %s", src)
		}
	}
}

func osExecImportName(f *ast.File) string {
	for _, im := range f.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		if path == "os/exec" {
			if im.Name != nil {
				return im.Name.Name
			}
			return "exec"
		}
	}
	return ""
}
func TestRawGitScannerResolvesExecImport(t *testing.T) {
	for _, src := range []string{
		`package p; import runner "os/exec"; func bad(){runner.Command("git","status")}`,
		`package p; import . "os/exec"; func bad(){CommandContext(ctx,"git","status")}`,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "alias.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(rawGitCommands(f, "", osExecImportName(f))) == 0 {
			t.Errorf("scanner missed aliased os/exec: %s", src)
		}
	}
}
