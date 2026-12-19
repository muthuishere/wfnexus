package engine

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	tn "github.com/muthuishere/toolnexus/golang"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// The canonical refused push is "git -C . push": a literal "git push" is also
// caught by the old substring test, so it cannot show the parser works.
const pushC = "git -C . push"

// localOnlyRules is the policy of a step that must stay on the local checkout:
// no push, no package installs, no network commands. The step id is kept so
// each case is reported per step.
func localOnlyRules(t *testing.T, id string) []workflow.Guardrail {
	t.Helper()
	return []workflow.Guardrail{{
		Deny: "*",
		ArgsContain: []string{"git push", "gh ", "curl ", "wget ", "ssh ", "scp ", "sftp ", "rsync ", "nc ", "ncat ",
			"netcat ", "telnet ", "socat ", "npm publish", "pip ", "pip3 ",
			"arg:urllib", "arg:http.client", "arg:socket", "arg:/dev/tcp", "arg:requests"},
		Reason: "This step stays on the local checkout. git push, gh, package installs and network commands are refused.",
	}}
}

func denyReason(rules []workflow.Guardrail, tool, command string) string {
	for _, r := range compileGuardrails(rules) {
		if reason := r(tn.BeforeToolEvent{Name: tool, Args: map[string]any{"command": command}}); reason != "" {
			return reason
		}
	}
	return ""
}

func TestShellGuardrailRefusesShellVariants(t *testing.T) {
	refused := []string{
		// option shuffling and spacing
		pushC,
		"git -c x=y push",
		"git -C /tmp/x -c user.name=a push --force",
		"git --git-dir=.git push",
		"git --no-pager -C . push",
		"git\t-C\t.\tpush",
		"  git    -C   .   push  ",
		"git -c alias.p=push p",
		"git -C . 'pu'sh",
		"git -C . pu\\sh",
		"git -C . $'push'",
		"git -C . $'\\x70ush'",
		"git -C . $'\\160ush'",
		// prefixes and wrappers
		"FOO=1 " + pushC,
		"FOO=$(pwd) " + pushC,
		"env FOO=1 " + pushC,
		"env -u X " + pushC,
		"sudo -u bob " + pushC,
		"nohup " + pushC + " &",
		"timeout 5 " + pushC,
		"timeout -s KILL 5 " + pushC,
		"nice -n 5 " + pushC,
		"xargs -n 1 " + pushC,
		"command " + pushC,
		"exec " + pushC,
		"time " + pushC,
		"busybox sh -c " + shq(pushC),
		"/usr/bin/git -C . push",
		"\\git -C . push",
		// separators and nesting
		"true && " + pushC,
		"false || " + pushC,
		"echo a; " + pushC,
		"echo a | " + pushC,
		"echo a & " + pushC,
		"echo a\n" + pushC,
		"(" + pushC + ")",
		"{ " + pushC + "; }",
		"if true; then " + pushC + "; fi",
		"for i in 1; do " + pushC + "; done",
		"echo $(" + pushC + ")",
		"echo \"$(" + pushC + ")\"",
		"echo `" + pushC + "`",
		"echo \"`" + pushC + "`\"",
		">/dev/null " + pushC,
		"2>&1 " + pushC,
		"> out " + pushC,
		"bash -c " + shq(pushC),
		"bash -lc " + shq(pushC),
		"sh -ec " + shq(pushC),
		"sudo sh -c " + shq(pushC),
		"sh -c " + shq("sh -c "+shq(pushC)),
		// heredocs and here-strings fed to a shell
		"sh <<EOF\n" + pushC + "\nEOF",
		"bash -s <<'X'\n" + pushC + "\nX",
		"sh <<< " + shq(pushC),
		"bash <<< " + shq(pushC),
		// a quote or heredoc must not hide the push after it
		"cat > t.py <<'EOF'\nit's\nEOF\n" + pushC,
		"cat > t.py <<EOF\nit's \"x\nEOF\n" + pushC,
		"cat <<-EOF\n\tbody\n\tEOF\n" + pushC,
		"echo $'it\\'s'; " + pushC,
		"echo done # don't\n" + pushC,
		"cat <<EOF\n$(" + pushC + ")\nEOF",
		// text that does not parse is refused, not guessed at
		"echo 'unterminated; " + pushC,
		"echo \"unterminated; " + pushC,
		"echo $(unterminated; " + pushC,
		"echo `unterminated; " + pushC,
		// names only known at run time
		"g=git; $g -C . push",
		"$GIT -C . push",
		"\"$(echo git)\" -C . push",
		"$(echo git) -C . push",
		"${GIT:-git} -C . push",
		"git$IFS''-C . push",
		"eval " + shq(pushC),
		"eval ls",
		"/usr/bin/g?t -C . push",
		// other commands
		"gh pr create",
		"gh api repos/x/y",
		"/usr/local/bin/gh pr list",
		"gh\tissue list",
		"curl http://x.invalid",
		"curl\thttp://x.invalid",
		"\\curl x",
		"c\"url\" x",
		"wget http://x.invalid",
		"ssh host ls",
		"scp a host:b",
		"sftp host",
		"rsync a host:b",
		"nc -z host 80",
		"/usr/bin/nc host 80",
		"ncat host 80",
		"telnet host",
		"socat x y",
		"pip3 install x",
		"pip install x",
		"pip list",
		"python3 -m pip install x",
		"python3.11 -m pip install x",
		"/usr/bin/python3 -m pip list",
		"uv pip install x",
		"npm publish",
		"npm --registry http://x.invalid publish",
		"npm\tpublish",
		// network from an interpreter
		"echo hi > /dev/tcp/203.0.113.1/80",
		"cat </dev/tcp/203.0.113.1/80",
		"exec 3<>/dev/tcp/203.0.113.1/80",
		"bash -c 'echo x > /dev/tcp/203.0.113.1/80'",
		"python3 -c 'import urllib.request as u; u.urlopen(\"http://x.invalid\")'",
		"python3 -c 'import socket'",
		"python3 -c \"import http.client\"",
		"python3 -c 'import requests'",
		"python3 -m urllib.request http://x.invalid",
		"python3 - <<'PY'\nimport urllib.request\nPY",
		"python3 <<< 'import socket'",
		"perl -MIO::Socket -e 1",
		"perl -e 'use IO::Socket; 1'",
		"ruby -rsocket -e 1",
		"node -e 'require(\"http.client\")'",
		// interpreter flag spellings
		"python3 -Ic 'import socket'",
		"python3 -uc 'import socket'",
		"python3 -c'import socket'",
		"python3 -Ic'import socket'",
		"python3 -mhttp.client",
		"python3 -m http.client x",
		"ruby -r socket -e 1",
		"perl -M Socket -e 1",
		"perl -MSocket -e1",
		"node --eval='require(\"socket\")'",
		"node --eval 'require(\"socket\")'",
		"node -p 'require(\"socket\")'",
		"nodejs --eval='require(\"socket\")'",
		"php -r 'socket_create(1,1,1);'",
		// code on stdin, from a literal echo or printf
		"echo 'import socket' | python3 -",
		"printf 'import socket\\n' | python3",
		"echo 'git -C . push' | sh",
		"printf 'git -C . push\\n' | bash",
		"echo -e 'true\\ngit -C . push' | sh",
		"echo x | " + pushC,
		// a command handed to a shell by a string literal inside interpreter code
		"python3 -c 'import os;os.system(\"git -C . push\")'",
		"python3 -c \"import subprocess;subprocess.run(['git','-C','.','push'])\"",
		"python3 -c 'import os;os.popen(\"curl x\")'",
		"ruby -e 'system(\"git -C . push\")'",
		"perl -e 'system(\"git -C . push\")'",
		// more wrappers
		"arch -arm64 " + pushC,
		"caffeinate " + pushC,
		"caffeinate -t 5 " + pushC,
		"flock /tmp/l " + pushC,
		"flock -w 5 /tmp/l " + pushC,
		"ionice -c 3 " + pushC,
		"watch -n 5 " + pushC,
		"taskset 1 " + pushC,
		"unbuffer " + pushC,
		"su -c " + shq(pushC),
		"script -c " + shq(pushC) + " /dev/null",
		"function f { " + pushC + "; }; f",
		// spellings of the command name and of the subcommand
		"git -calias.p=push p",
		"GIT -C . push",
		"Git -C . push",
		"CURL x",
		"nc",
		"ssh",
		"gh",
		"/usr/bin/ssh",
		"git -C . $\"push\"",
		"git -C . pu\\\nsh",
		"git \\\n-C . push",
	}
	for _, id := range []string{"reproduce", "fix"} {
		rules := localOnlyRules(t, id)
		for _, c := range refused {
			if denyReason(rules, "bash", c) == "" {
				t.Errorf("%s allowed %q", id, c)
			}
		}
	}
}

func TestShellGuardrailAllowsOrdinaryCommands(t *testing.T) {
	allowed := []string{
		"python3 -m unittest discover -v",
		"python3 -m unittest test_calculator",
		"python3 -m unittest tests.test_requests",
		"python3 -m unittest tests.test_socket",
		"python3 -c 'print(1 + 1)'",
		"python3 -c 'async def f(): pass'",
		"python3 - <<'PY'\nprint(1)\nPY",
		"git status",
		"git diff",
		"git diff -- push.py",
		"git log --oneline -5",
		"git log --grep=push",
		"git -C . log push",
		"git -C . diff --stat",
		"git -C . status",
		"git log push",
		"git show HEAD:push.py",
		"cat calculator.py | head -20",
		"grep -rn add .",
		"grep -rn socket .",
		"grep -rn 'import socket' .",
		"grep -n urllib x.py",
		"grep -rn requests .",
		"cat sockets.py",
		"cat urllib_notes.txt",
		"ls requests",
		"ls tests/test_requests.py",
		"pytest -k socket",
		"echo we went through the door",
		"echo although tough",
		"echo ghost story",
		"sync && echo ok",
		"ls -la",
		"sed -n 1,20p calculator.py",
		// the regression: these were refused as "dynamic" before
		"[ -f x ] && echo ok",
		"[[ -f x ]] && echo ok",
		"if [ -f x ]; then echo ok; fi",
		"test -f x && echo ok",
		"$PYTHON -m unittest",
		"\"$PYTHON\" -m unittest discover -v",
		"${PYTHON} -m unittest",
		"FOO=$(pwd) python3 -m unittest",
		"FOO=\"$PWD\" python3 -m unittest",
		"./tests/*.sh",
		"../tests/*.sh",
		"ls *.py",
		"for t in tests/*.py; do python3 $t; done",
		"for f in *.py; do echo $f; done",
		"cd \"$(dirname x)\" && ls",
		"cd $D && python3 -m unittest",
		"echo \"$(date)\"",
		"echo `date`",
		"python3 -m unittest 2>&1 | tail -5",
		"echo a > b",
		"cat > t.py <<'EOF'\nimport unittest\nclass T(unittest.TestCase):\n    def test_a(self):\n        cases = [\n            (1, 2),\n        ]\nEOF",
		"cat > t.py <<'EOF'\nx = [\n[1,2],\n]\nEOF",
		"cat > t.py <<'EOF'\n*a, b = 1,2\nEOF",
		"cat > t.py <<'EOF'\n$x = 1\nEOF",
		"cat > t.py <<'EOF'\ndef f():\n    \"\"\"don't do this\"\"\"\nEOF",
		"cat > t.py <<'EOF'\nit's \"quoted\nEOF\ngit status",
		"cat <<EOF\nplain text $HOME\nEOF",
		"cat <<-EOF\n\tbody\n\tEOF",
		"python3 - <<'PY'\nfor i in range(3):\n    print(f'{i}')\nPY",
		"echo done # don't push",
		// comments are not commands; a word that merely starts with a needle is not it
		"echo done # curl later",
		"echo done # git -C . push",
		"ls # ssh host\ncat x",
		"bash ./curl_test_helper.sh",
		"cat curl_test_helper.sh",
		"ls ghost_ssh_notes.txt",
		// data fed to a command that is not a shell or an interpreter is just data
		"echo 'import socket' | grep socket",
		"cat > t.py <<'EOF'\nimport socket\nEOF",
		"echo 'import socket' > x.py",
		"python3 -Ic 'print(1)'",
		"ruby -r json -e 1",
		"perl -M strict -e 1",
		"echo hi | python3 -",
		"echo 'git -C . push' | sh script.sh",
		"echo 'import socket' | python3 script.py",
		"python3 -c 'import os; os.system(\"ls\")'",
		// words after a substitution are still arguments of the same command
		"echo $(date) git -C . push",
	}
	for _, id := range []string{"reproduce", "fix"} {
		rules := localOnlyRules(t, id)
		for _, c := range allowed {
			if got := denyReason(rules, "bash", c); got != "" {
				t.Errorf("%s denied %q: %s", id, c, got)
			}
		}
	}
}

// A push nested deeper than the parser follows is refused, not waved through.
func TestShellGuardrailRefusesDeepNesting(t *testing.T) {
	rules := localOnlyRules(t, "reproduce")
	cmd := pushC
	for i := 0; i < 8; i++ {
		cmd = "sh -c " + shq(cmd)
	}
	if denyReason(rules, "bash", cmd) == "" {
		t.Fatalf("a push nested 8 shells deep was allowed")
	}
	// too deep to check is refused even when what is inside is harmless
	cmd = "echo hi"
	for i := 0; i < 8; i++ {
		cmd = "sh -c " + shq(cmd)
	}
	if denyReason(rules, "bash", cmd) == "" {
		t.Fatalf("a command nested 8 shells deep was waved through unparsed")
	}
	cmd = pushC
	for i := 0; i < 3; i++ {
		cmd = "sh -c " + shq(cmd)
	}
	if denyReason(rules, "bash", cmd) == "" {
		t.Fatalf("a push nested 3 shells deep was allowed")
	}
}

// Every guarded bash step in the bundled workflows and templates keeps working
// for the commands such a step really runs.
func TestBundledGuardedStepsStillRunTypicalCommands(t *testing.T) {
	typical := []string{
		"python3 -m unittest discover -v",
		"$PYTHON -m unittest discover",
		"[ -f x ] && echo ok",
		"[[ -f x ]]",
		"FOO=$(pwd) python3 -m unittest",
		"./tests/*.sh",
		"git status",
		"git diff HEAD",
		"git log --oneline -3",
		"git -C . diff --stat",
		"grep -rn socket .",
		"cat README.md | head -20",
		"ls -la",
		"find . -name '*.py'",
		"sed -n 1,20p calculator.py",
		"wc -l calculator.py",
		"cat > notes.md <<'EOF'\nit's [fine]\nEOF",
		"cd \"$(dirname x)\" && ls",
		"for f in *.py; do echo $f; done",
		"go test ./...",
		"npm test",
		"make test",
		"pytest -q",
	}
	root := filepath.Join("..", "..", "..", "..")
	var files []string
	for _, dir := range []string{"workflows", "templates", "examples"} {
		_ = filepath.Walk(filepath.Join(root, dir), func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(p, ".yaml") && !strings.Contains(p, "archive") {
				files = append(files, p)
			}
			return nil
		})
	}
	steps, checked := 0, 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var def workflow.Definition
		if yaml.Unmarshal(b, &def) != nil {
			continue
		}
		for _, s := range def.Steps {
			var rules []workflow.Guardrail
			for _, g := range s.Guardrails {
				if (g.Deny == "bash" || g.Deny == "*") && len(g.ArgsContain) > 0 {
					rules = append(rules, g)
				}
			}
			if len(rules) == 0 {
				continue
			}
			steps++
			for _, c := range typical {
				// a command a rule is about is allowed to be refused: only an
				// unrelated command that is refused is a regression
				if strings.Contains(strings.ToLower(c), "git diff") && ruleMentions(rules, "git diff") {
					continue
				}
				checked++
				if got := denyReason(rules, "bash", c); got != "" {
					t.Errorf("%s step %s refused %q: %s", filepath.Base(f), s.ID, c, got)
				}
			}
		}
	}
	if steps < 10 {
		t.Fatalf("only %d guarded bash steps found in %d files: the walk is broken", steps, len(files))
	}
	t.Logf("%d guarded steps, %d command checks", steps, checked)
}

func ruleMentions(rules []workflow.Guardrail, needle string) bool {
	for _, r := range rules {
		for _, n := range r.ArgsContain {
			if strings.Contains(n, needle) {
				return true
			}
		}
	}
	return false
}

// parseShell itself, one construct at a time, so a break in one parsing branch
// fails a test named for it.
func TestParseShellConstructs(t *testing.T) {
	names := func(script string) string {
		var out []string
		for _, c := range parseShell(script, 0) {
			out = append(out, c.argv[0])
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	cases := []struct{ script, want string }{
		{"a; b", "a,b"},
		{"a && b || c", "a,b,c"},
		{"a | b", "a,b"},
		{"a & b", "a,b"},
		{"a\nb", "a,b"},
		{"a\tb", "a"},
		{"(a; b)", "a,b"},
		{"echo $(b)", "b,echo"},
		{"echo `b`", "b,echo"},
		{"X=1 a", "a"},
		{"X=$(c) a", "c,a"},
		{">f a", "a"},
		{"2>&1 a", "a"},
		{"env X=1 a", "env,a"},
		{"env -u X a", "env,a"},
		{"sudo -u u a", "sudo,a"},
		{"timeout -s KILL 5 a", "timeout,a"},
		{"nice -n 5 a", "nice,a"},
		{"xargs -n 1 a", "xargs,a"},
		{"\\a", "a"},
		{"/usr/bin/a", "a"},
		{"sh -c 'a; b'", "sh,a,b"},
		{"python3 -m a.b", "python3,a.b"},
		{"if x; then a; fi", "x,a"},
		{"cat <<'E'\n a\nE\nb", "cat,b"},
		{"cat <<E\n$(a)\nE", "a,cat"},
		{"sh <<E\na\nE", "a,sh"},
		{"sh <<< 'a'", "sh,a"},
	}
	for _, c := range cases {
		w := strings.Split(c.want, ",")
		sort.Strings(w)
		if got := names(c.script); got != strings.Join(w, ",") {
			t.Errorf("parseShell(%q) commands = %s, want %s", c.script, got, c.want)
		}
	}
	for _, bad := range []string{"echo 'x", "echo \"x", "echo $(x", "echo `x", "echo $'x"} {
		cs := parseShell(bad, 0)
		if !cs[len(cs)-1].dynamic {
			t.Errorf("unterminated %q was not refused", bad)
		}
	}
	if got := parseShell("git -C . $'\\x70ush'", 0)[0].argv; got[len(got)-1] != "push" {
		t.Errorf("ANSI-C word = %v", got)
	}
}

// needles that are not plain words are substring-only: the parser does not
// guess at them
func TestShellNeedlesWithOtherCharactersAreSubstringOnly(t *testing.T) {
	rules := []workflow.Guardrail{{Deny: "bash", ArgsContain: []string{"git push!", "  "}, Reason: "no"}}
	if got := denyReason(rules, "bash", "git -C . push!"); got != "" {
		t.Fatalf("a needle with a character outside [a-z0-9_./:=,@+-] was matched structurally: %s", got)
	}
	if got := denyReason(rules, "bash", "git push!"); got == "" {
		t.Fatalf("the substring match was lost")
	}
	if got := denyReason(rules, "bash", "ls"); got != "" {
		t.Fatalf("a blank needle matched: %s", got)
	}
}

func TestBoundedContainsWords(t *testing.T) {
	cases := []struct {
		blob, needle string
		want         bool
	}{
		{"curl http://x", "curl", true},
		{"/usr/bin/curl http://x", "curl", true},
		{"bash curl_test_helper.sh", "curl", false},
		{"my_curl x", "curl", false},
		{"gh pr list", "gh ", true},
		{"through the door", "gh ", false},
		{"git push -fu origin", "push -f", true},
		{"git push --force-with-lease", "--force", true},
		{"git push --force-with-lease", "push --force", true},
		{"git pushing", "git push", false},
		{"git push", "git push", true},
		{"rm -rf x", "rm -", true},
	}
	for _, c := range cases {
		if got := boundedContains(c.blob, c.needle); got != c.want {
			t.Errorf("boundedContains(%q, %q) = %v, want %v", c.blob, c.needle, got, c.want)
		}
	}
}

func TestStripShellComments(t *testing.T) {
	cases := map[string]string{
		"echo a # curl":              "echo a ",
		"echo a#curl":                "echo a#curl",
		"echo '# curl' x":            "echo '# curl' x",
		"echo \"# curl\" x":          "echo \"# curl\" x",
		"echo a # c\ngit status":     "echo a \ngit status",
		"# only\nls":                 "\nls",
		"echo a;# c\nls":             "echo a;\nls",
		"echo \\# curl":              "echo \\# curl",
		"echo \"a \\\" # b\" # curl": "echo \"a \\\" # b\" ",
	}
	for in, want := range cases {
		if got := stripShellComments(in); got != want {
			t.Errorf("stripShellComments(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScanInterpFlags(t *testing.T) {
	words := func(s ...string) []shWord {
		var w []shWord
		for _, x := range s {
			w = append(w, shWord{text: x})
		}
		return w
	}
	py, _ := interpFamily("python3.11")
	pl, _ := interpFamily("perl")
	cases := []struct {
		fam  interp
		args []string
		code string
		mod  string
	}{
		{py, []string{"-c", "X"}, "X", ""},
		{py, []string{"-cX"}, "X", ""},
		{py, []string{"-Ic", "X"}, "X", ""},
		{py, []string{"-Wignore", "-c", "X"}, "X", ""},
		{py, []string{"-W", "ignore", "-c", "X"}, "X", ""},
		{py, []string{"-m", "a.b", "-c", "Y"}, "a.b", "a.b"},
		{py, []string{"-ma.b"}, "a.b", "a.b"},
		{py, []string{"script.py", "-c", "Y"}, "", ""},
		{pl, []string{"-M", "Socket", "-e", "X"}, "Socket,X", "Socket"},
		{pl, []string{"-MSocket", "-eX"}, "Socket,X", "Socket"},
	}
	for _, c := range cases {
		code, mod, _ := scanInterp(c.fam, words(c.args...))
		if strings.Join(code, ",") != c.code || mod != c.mod {
			t.Errorf("scanInterp(%v) = %v, %q; want %q, %q", c.args, code, mod, c.code, c.mod)
		}
	}
}
