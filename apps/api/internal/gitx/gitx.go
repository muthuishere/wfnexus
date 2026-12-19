// Package gitx is the one way the server runs git.
//
// What it neutralises, and what each claim is tested by (gitx_test.go):
//
//	core.fsmonitor            -c core.fsmonitor=false           canary: fsmonitor script
//	hooks (repo or global)    -c core.hooksPath=/dev/null       canary: hook scripts
//	ext:: transport           -c protocol.ext.allow=never       canary: clone ext::
//	attributes file           -c core.attributesFile=/dev/null  canary: XDG/global attributes + filter
//	diff.external, textconv   -c diff.external= and --no-ext-diff --no-textconv
//	                          after diff, log, show             canaries for both
//	user, system and global git config and the system attributes file are ignored
//	(GIT_CONFIG_GLOBAL=/dev/null, GIT_CONFIG_NOSYSTEM=1, GIT_ATTR_NOSYSTEM=1);
//	canary: an uploadpack.packObjectsHook in the user's config. (A -c for that
//	key does not reach the upload-pack of a local transport, so the environment
//	is the only thing that stops it, and the one caller that keeps the global
//	config, EnvKeepingGlobalConfig for the proposal push, is exposed to the
//	operator's OWN global config, which no tenant writes.)
//
// What it does NOT neutralise: a clean/smudge FILTER (filter.<name>.*) that a
// hostile repository's own .git/config defines and its .git/info/attributes
// selects still runs on add and checkout, and so does a merge driver on merge.
// There is no -c that blanks a driver whose name it does not know. So gitx must
// never be pointed at a directory a tenant can write for add, checkout, merge or
// commit -a: those run as the tenant's own step uid (engine.gitAt, the helper),
// and the server-side calls are on the project's own checkout, remote clones
// and the owner's repositories. TestAFilterInARepoConfigStillRuns pins this
// limit, so it cannot be forgotten or quietly claimed away.
//
// For those the control is CheckRepo (check.go): see below.
package gitx

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Config is the -c set placed before the git subcommand.
var Config = []string{
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "protocol.ext.allow=never",
	"-c", "core.attributesFile=/dev/null",
	"-c", "diff.external=",
}

// Env is appended to the environment of every server-side git.
var Env = []string{
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_ATTR_NOSYSTEM=1",
	"GIT_TERMINAL_PROMPT=0",
}

// EnvKeepingGlobalConfig is Env without GIT_CONFIG_GLOBAL: for the one caller
// (the proposal push) that needs the operator's credential helper.
func EnvKeepingGlobalConfig() []string {
	out := make([]string, 0, len(Env))
	for _, e := range Env {
		if e != "GIT_CONFIG_GLOBAL=/dev/null" {
			out = append(out, e)
		}
	}
	return out
}

// diffy are the subcommands that can run a diff driver; they get
// --no-ext-diff --no-textconv.
var diffy = map[string]bool{"diff": true, "log": true, "show": true}

// Args returns args with the hardening -c set in front, and, after a diff, log
// or show, the flags that stop an external diff or a textconv.
func Args(args ...string) []string {
	out := make([]string, 0, len(Config)+len(args)+2)
	out = append(out, Config...)
	i := subcommand(args)
	if i < 0 || !diffy[args[i]] {
		return append(out, args...)
	}
	out = append(out, args[:i+1]...)
	out = append(out, "--no-ext-diff", "--no-textconv")
	return append(out, args[i+1:]...)
}

// subcommand is the index of the git subcommand in args: the first word that is
// not an option, skipping the value of -C and -c.
func subcommand(args []string) int {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree":
			i++
		case len(a) > 0 && a[0] == '-':
		default:
			return i
		}
	}
	return -1
}

// inherited is the only part of the server's environment a git sees. Nothing
// else is passed on: not GIT_* (GIT_DIR, GIT_CONFIG_COUNT, GIT_EXEC_PATH,
// GIT_SSH_COMMAND, ...), not HOME or XDG_CONFIG_HOME (reset below).
var inherited = map[string]bool{
	"PATH": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "LC_MESSAGES": true,
	"TZ": true, "TMPDIR": true, "SSH_AUTH_SOCK": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CURL_CA_BUNDLE": true,
}

var (
	homeOnce sync.Once
	homeDir  string
)

// EmptyHome is an empty, private directory used as HOME and XDG_CONFIG_HOME of
// every gitx git, so no ~/.gitconfig, ~/.config/git/{config,attributes,ignore}
// or ~/.ssh of the server's user is read.
func EmptyHome() string {
	homeOnce.Do(func() {
		d, err := os.MkdirTemp("", "gitx-home-")
		if err != nil {
			d = "/nonexistent-gitx-home"
		}
		homeDir = d
	})
	return homeDir
}

// CleanEnv is the environment of a gitx git: the allow-listed part of base (the
// process environment when nil), HOME and XDG_CONFIG_HOME at EmptyHome, Env,
// then extra last, so a caller's own variables (a credential, a narrower
// GIT_ALLOW_PROTOCOL) still win.
func CleanEnv(base []string, extra ...string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+len(Env)+len(extra)+2)
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok && inherited[k] {
			out = append(out, kv)
		}
	}
	h := EmptyHome()
	out = append(out, "HOME="+h, "XDG_CONFIG_HOME="+h)
	out = append(out, Env...)
	return append(out, extra...)
}

// PushEnv is the environment of the one caller that PUSHES with the operator's
// own credentials (the proposal flow): the process environment as it is,
// because the credential helper lives in the operator's HOME and global config,
// plus the parts of Env that do not remove it. The -c set, --no-ext-diff and
// --no-textconv apply to it all the same (Args), and the proposal flow calls
// CheckRepo on the repository first.
func PushEnv(base []string, extra ...string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := append([]string{}, base...)
	out = append(out, EnvKeepingGlobalConfig()...)
	return append(out, extra...)
}

// Command is git with Args(args...) and the hardened environment.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	return CommandEnv(ctx, nil, args...)
}

// CommandEnv is Command with extra environment appended last (a credential, a
// narrower GIT_ALLOW_PROTOCOL).
func CommandEnv(ctx context.Context, extra []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "git", Args(args...)...)
	c.Env = CleanEnv(os.Environ(), extra...)
	return c
}
