package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanEnvDropsTheServersEnvironment(t *testing.T) {
	t.Setenv("GIT_DIR", "/evil")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
	t.Setenv("GIT_CONFIG_VALUE_0", "/evil.sh")
	t.Setenv("GIT_EXEC_PATH", "/evil")
	t.Setenv("GIT_SSH_COMMAND", "/evil")
	t.Setenv("GIT_ASKPASS", "/evil")
	t.Setenv("HOME", "/home/server")
	t.Setenv("XDG_CONFIG_HOME", "/home/server/.config")
	t.Setenv("WFX_SECRET_KEY", "not-for-git")
	t.Setenv("LANG", "C")
	env := CleanEnv(nil, "GIT_ALLOW_PROTOCOL=https")
	have := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		have[k] = v
	}
	for _, k := range []string{"GIT_DIR", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_EXEC_PATH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "WFX_SECRET_KEY"} {
		if _, ok := have[k]; ok {
			t.Errorf("%s reached git", k)
		}
	}
	if have["LANG"] != "C" || have["PATH"] == "" {
		t.Errorf("PATH and LANG should pass: %v", have)
	}
	home := have["HOME"]
	if home == "/home/server" || home == "" || home != have["XDG_CONFIG_HOME"] || home != EmptyHome() {
		t.Errorf("HOME=%q XDG_CONFIG_HOME=%q, want both the one empty dir", home, have["XDG_CONFIG_HOME"])
	}
	if ents, err := os.ReadDir(home); err != nil || len(ents) != 0 {
		t.Errorf("the home is not an empty directory: %v %v", ents, err)
	}
	if have["GIT_CONFIG_GLOBAL"] != "/dev/null" || have["GIT_ALLOW_PROTOCOL"] != "https" {
		t.Errorf("Env and extras missing: %v", have)
	}
	// and it is what a real git sees: nothing from the hostile HOME's config
	hostile := t.TempDir()
	_ = os.WriteFile(filepath.Join(hostile, ".gitconfig"), []byte("[user]\n\tname = leaked\n"), 0o644)
	t.Setenv("HOME", hostile)
	out, _ := Command(context.Background(), "config", "--global", "--list").CombinedOutput()
	if strings.Contains(string(out), "leaked") {
		t.Errorf("a git through gitx read the server user's ~/.gitconfig: %s", out)
	}
	// the push path keeps the operator's HOME on purpose
	pe := PushEnv([]string{"HOME=/home/server", "PATH=/bin"})
	if !contains(pe, "HOME=/home/server") || contains(pe, "GIT_CONFIG_GLOBAL=/dev/null") || !contains(pe, "GIT_CONFIG_NOSYSTEM=1") {
		t.Errorf("PushEnv = %v", pe)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestCheckRepoRefusesWhatGitWouldRun(t *testing.T) {
	cases := map[string]string{
		"gpg dotted ssh program":   "[gpg.ssh]\n\tprogram = /evil\n",
		"gpg program":              "[gpg]\n\tprogram = /evil\n",
		"gpg ssh program":          "[gpg \"ssh\"]\n\tprogram = /evil\n",
		"commit bare gpgsign":      "[commit]\n\tgpgsign\n",
		"commit yes gpgsign":       "[commit]\n\tgpgsign = yes\n",
		"commit on gpgsign":        "[commit]\n\tgpgsign = on\n",
		"commit one gpgsign":       "[commit]\n\tgpgsign = 1\n",
		"commit gpgsign":           "[commit]\n\tgpgsign = true\n",
		"core worktree":            "[core]\n\tworktree = /evil\n",
		"filter clean":             "[filter \"x\"]\n\tclean = /evil\n",
		"filter smudge":            "[filter \"x\"]\n\tsmudge = /evil\n",
		"filter process":           "[filter \"x\"]\n\tprocess = /evil\n\trequired = true\n",
		"diff external":            "[diff]\n\texternal = /evil\n",
		"diff textconv":            "[diff \"x\"]\n\ttextconv = /evil\n",
		"diff command":             "[diff \"x\"]\n\tcommand = /evil\n",
		"merge driver":             "[merge \"x\"]\n\tdriver = /evil %A\n",
		"remote uploadpack":        "[remote \"origin\"]\n\turl = /r\n\tuploadpack = /evil\n",
		"remote receivepack":       "[remote \"origin\"]\n\treceivepack = /evil\n",
		"remote vcs":               "[remote \"origin\"]\n\tvcs = evil\n",
		"core sshCommand":          "[core]\n\tsshCommand = /evil\n",
		"core gitProxy":            "[core]\n\tgitProxy = /evil\n",
		"include":                  "[include]\n\tpath = /elsewhere\n",
		"includeIf":                "[includeIf \"gitdir:/\"]\n\tpath = /elsewhere\n",
		"mixed case":               "[CORE]\n\tSshCommand = /evil\n",
		"key on the header line":   "[core] sshCommand = /evil\n",
		"after harmless sections":  "[core]\n\tbare = false\n[remote \"o\"]\n\turl = u\n[filter \"y\"]\n\tclean = /evil\n",
		"empty section is refused": "[filter \"x\"]\n",
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
			_ = os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(cfg), 0o644)
			sub := filepath.Join(dir, "a", "b")
			_ = os.MkdirAll(sub, 0o755)
			for _, at := range []string{dir, sub} { // the repo root and a directory inside it
				if err := CheckRepo(at); !errors.Is(err, ErrUntrustedRepo) {
					t.Errorf("%s: %v, want ErrUntrustedRepo", at, err)
				}
			}
		})
	}
	ok := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ok, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(ok, ".git", "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = https://x/y.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n[user]\n\tname = t\n"), 0o644)
	if err := CheckRepo(ok); err != nil {
		t.Errorf("an ordinary repository was refused: %v", err)
	}
	for _, value := range []string{"", "false", "no", "off", "0", "\"false\"", "false # disabled"} {
		cfg := filepath.Join(ok, ".git", "config")
		if err := os.WriteFile(cfg, []byte("[commit]\n\tgpgsign = "+value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := CheckRepo(ok); err != nil {
			t.Errorf("gpgsign=%s must permit unsigned commits: %v", value, err)
		}
	}
	if err := CheckRepo(t.TempDir()); err != nil {
		t.Errorf("a directory in no repository was refused: %v", err)
	}
	// a linked worktree: .git is a file; the config is the common dir's
	main := t.TempDir()
	_ = os.MkdirAll(filepath.Join(main, ".git", "worktrees", "w"), 0o755)
	_ = os.WriteFile(filepath.Join(main, ".git", "config"), []byte("[filter \"x\"]\n\tclean = /evil\n"), 0o644)
	_ = os.WriteFile(filepath.Join(main, ".git", "worktrees", "w", "commondir"), []byte("../..\n"), 0o644)
	wt := t.TempDir()
	_ = os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "w")+"\n"), 0o644)
	if err := CheckRepo(wt); !errors.Is(err, ErrUntrustedRepo) {
		t.Errorf("a linked worktree of a hostile repository: %v", err)
	}
}

// The filter that gitx cannot neutralise is stopped by the check in front of
// it: the same plant as TestAFilterInARepoConfigStillRuns, but through the
// guarded sequence every server caller on a tenant-writable repository uses.
func TestTheCheckStopsTheFilterBeforeGitRuns(t *testing.T) {
	b := newBench(t)
	b.must(false, "-C", b.repo, "config", "filter.x.clean", b.script)
	_ = os.WriteFile(filepath.Join(b.repo, ".git", "info", "attributes"), []byte("* filter=x\n"), 0o644)
	b.write("a", "a")
	guarded := func() error {
		if err := CheckRepo(b.repo); err != nil {
			return err
		}
		return Command(context.Background(), "-C", b.repo, "add", "a").Run()
	}
	b.reset()
	_ = Command(context.Background(), "-C", b.repo, "add", "a").Run() // the control: unguarded runs it
	if !b.ran() {
		t.Skip("control: the filter did not run unguarded here")
	}
	b.reset()
	if err := guarded(); !errors.Is(err, ErrUntrustedRepo) {
		t.Fatalf("guarded add: %v", err)
	}
	if b.ran() {
		t.Fatal("the planted filter ran after the check refused")
	}
}
