package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lintFixture(t *testing.T, dir, name string, commands ...string) string {
	t.Helper()
	var s strings.Builder
	fmt.Fprintf(&s, "name: %s\nsteps:\n", name)
	for i, c := range commands {
		fmt.Fprintf(&s, "  - id: step%d\n    run: %q\n    output_schema: {type: object}\n", i, c)
	}
	p := filepath.Join(dir, name+".yaml")
	if err := os.WriteFile(p, []byte(s.String()), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLintMinimumRealSteps(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commands []string
		count    int
		fail     bool
	}{
		{"two", []string{"go test ./...", "go vet ./..."}, 2, true},
		{"four", []string{"go test ./...", "go vet ./...", "git diff", "git status"}, 4, true},
		{"readonly", []string{"ls", "cat README.md", "pwd", "date", "env"}, 0, true},
		{"duplicates", []string{"go test ./...", "go test ./...", "go test ./...", "go test ./...", "go test ./..."}, 1, true},
		{"five", []string{"go test ./...", "go vet ./...", "git diff", "git status", "go build ./..."}, 5, false},
		{"padding", []string{"go test ./...", "echo ready", "sleep 1", "git status", "go build ./..."}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := lintFixture(t, t.TempDir(), tc.name, tc.commands...)
			got := LintPaths([]string{p}, nil)
			if len(got) != 1 {
				t.Fatalf("results: %+v", got)
			}
			if got[0].Count != tc.count || (got[0].Err != nil) != tc.fail {
				t.Fatalf("got %+v, want count=%d fail=%v", got[0], tc.count, tc.fail)
			}
		})
	}
}

func TestLintUsesLoaderValidationAndContinues(t *testing.T) {
	dir := t.TempDir()
	lintFixture(t, dir, "good", "go test", "go vet", "git diff", "git status", "go build")
	os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("name: broken\nsteps:\n - id: missing-action\n"), 0600)
	got := LintPaths([]string{dir}, nil)
	if len(got) != 2 || got[0].Err == nil || got[1].Err != nil {
		t.Fatalf("results: %+v", got)
	}
}

func TestArchiveNeverLoadedOrLinted(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive")
	os.Mkdir(archive, 0700)
	os.WriteFile(filepath.Join(archive, "workflow.yaml"), []byte("not: [valid"), 0600)
	p := lintFixture(t, dir, "active", "go test", "go vet", "git diff", "git status", "go build")
	got := LintPaths([]string{dir, archive, filepath.Join(archive, "workflow.yaml")}, nil)
	if len(got) != 1 || got[0].Path != p || got[0].Err != nil {
		t.Fatalf("results: %+v", got)
	}
	archived, archiveErr := LoadDir(archive, nil)
	if archiveErr != nil || len(archived) != 0 {
		t.Fatalf("direct archive source: %v %v", archived, archiveErr)
	}
	defs, err := LoadDir(dir, nil)
	if err != nil || len(defs) != 1 {
		t.Fatalf("server loader: %v %v", defs, err)
	}
}

func TestRealStepDefinition(t *testing.T) {
	for _, s := range []string{"", "# comment", "echo hello", "set -eu; echo hi", "echo 'hello; go test'", "echo hello && sleep 1; :", "printf '%s' hi\ntrue\nexit 0", "echo \"$VAR\"", "echo '$('", "echo $(ls)", "echo `pwd`", "cat < README.md", "bash -lc 'ls'", "bash --version"} {
		if realScript(s) {
			t.Errorf("padding counted: %q", s)
		}
	}
	for _, s := range []string{"./test", "../scripts/test", "go test ./...", "echo done; go test", "echo hi > report.txt", "echo $(git status)", "echo `git status`", "go test; bash", "bash -lc 'go test ./...'"} {
		if !realScript(s) {
			t.Errorf("work excluded: %q", s)
		}
	}
	got := CountRealSteps([]Step{{Steps: []Step{{Run: "go test"}, {Run: "go vet"}}}, {Run: "echo hi", RequiresApproval: true}, {Prompt: "Review the changes and identify concrete regressions with evidence"}, {Soul: "auditor"}, {Judge: &Decide{}}, {Send: &SendStep{}}, {Start: &StartStep{}}, {Run: "sleep 1"}})
	if got != 8 {
		t.Fatalf("nested/actions/gate count=%d, want 8", got)
	}
}

func TestLintExplicitBundleIncludesSidecarValidation(t *testing.T) {
	for _, base := range []string{"workflow.yaml", "workflow.yml"} {
		t.Run(base, func(t *testing.T) {
			dir := t.TempDir()
			bundle := filepath.Join(dir, "bundle")
			os.Mkdir(bundle, 0700)
			p := lintFixture(t, bundle, "bundle", "go test", "go vet", "git diff", "git status", "go build")
			def := filepath.Join(bundle, base)
			os.Rename(p, def)
			os.Symlink("missing", filepath.Join(bundle, "unsafe"))
			for _, path := range []string{bundle, def} {
				got := LintPaths([]string{path}, nil)
				if len(got) != 1 || got[0].Err == nil || !strings.Contains(got[0].Err.Error(), "symlink") {
					t.Fatalf("%s: %+v", path, got)
				}
			}
		})
	}
}

func TestLintExplicitFileResolvesSiblings(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "shared.yaml"), []byte("name: shared\non: workflow_call\nsteps:\n - id: work\n   run: go test\n   output_schema: {type: object}\n"), 0600)
	p := filepath.Join(dir, "caller.yaml")
	os.WriteFile(p, []byte("name: caller\nsteps:\n - id: call\n   uses: shared\n"), 0600)
	got := LintPaths([]string{p}, nil)
	if len(got) != 1 || got[0].Count != 1 || got[0].Err == nil || got[0].Err.Error() != RealStepRule {
		t.Fatalf("results: %+v", got)
	}
}

func TestLintIncludesDryrunAuthoringChecks(t *testing.T) {
	dir := t.TempDir()
	p := lintFixture(t, dir, "safe", "go test", "go vet", "git diff", "git status", "go build")
	raw, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(raw), "name: safe", "name: ../unsafe", 1)), 0600)
	got := LintPaths([]string{p}, nil)
	if len(got) != 1 || got[0].Err == nil || !strings.Contains(got[0].Err.Error(), "workflow name") {
		t.Fatalf("results: %+v", got)
	}
}

func TestPromptSubstance(t *testing.T) {
	for _, prompt := range []string{"", "  \t\n", "review", "{{ .Input.very_long_template_name_that_is_not_a_prompt }}", "one two three four five six seven", "Carefully inspect repository changes identify regressions thoroughly", "a b c d e f g h", "{{ .Input.long_name }} review these changes", "{{ .Input.long_name }} {{ .Input.another_long_name }} {{ .Input.third_long_name }}"} {
		if got := CountRealSteps([]Step{{Prompt: prompt}}); got != 0 {
			t.Errorf("padding %q: %d", prompt, got)
		}
	}
	if got := CountRealSteps([]Step{{Prompt: "Review the changes and identify concrete regressions with evidence"}}); got != 1 {
		t.Fatalf("substantive prompt: %d", got)
	}
}

func TestShellWrapperSubstance(t *testing.T) {
	for _, shell := range []string{"sh", "bash"} {
		if realScript(shell + " -c 'ls'") {
			t.Errorf("%s padding counted", shell)
		}
		if !realScript(shell + " -c 'go test ./...'") {
			t.Errorf("%s work excluded", shell)
		}
	}
}

func TestReadOnlyPadding(t *testing.T) {
	for _, command := range strings.Fields("ls cat pwd date env printenv whoami hostname touch wc test [ head tail true false echo printf sleep : exit set export cd rem uname id which type") {
		if realScript(command + " argument") {
			t.Errorf("padding counted: %s", command)
		}
	}
}

func TestWorkflowRootUnderArchiveAncestor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "archive", "repo", "workflows")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	p := lintFixture(t, root, "active", "go test", "go vet", "git diff", "git status", "go build")
	for _, path := range []string{root, p} {
		got := LintPaths([]string{path}, nil)
		if len(got) != 1 || got[0].Err != nil || got[0].Count != 5 {
			t.Fatalf("lint %s: %+v", path, got)
		}
	}
	defs, err := LoadDir(root, nil)
	if err != nil || len(defs) != 1 {
		t.Fatalf("load: %v %v", defs, err)
	}
}

// The schema uses a list of fact guards, not a boolean expression. Literal
// false must be rejected rather than silently counted as a runnable action.
func TestLiteralFalseGuardRejected(t *testing.T) {
	for _, raw := range []string{
		"name: disabled\nsteps:\n - id: never\n   run: go test\n   when: false\n",
		"name: disabled\njobs:\n  never:\n    if: false\n    steps:\n     - id: never\n       run: go test\n",
	} {
		p := filepath.Join(t.TempDir(), "disabled.yaml")
		if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		got := LintPaths([]string{p}, nil)
		if len(got) != 1 || got[0].Err == nil || got[0].Count != 0 {
			t.Fatalf("literal false counted: %+v", got)
		}
	}
}

func TestDistinctActionContexts(t *testing.T) {
	steps := []Step{
		{ID: "one", Name: "first", Run: "go test", Env: map[string]string{"MODE": "one"}},
		{ID: "two", Name: "second", Run: "go test", Env: map[string]string{"MODE": "two"}},
		{Steps: []Step{{ID: "duplicate", Name: "renamed", Needs: []string{"two"}, Run: "go test", Env: map[string]string{"MODE": "one"}}}},
	}
	if got := CountRealSteps(steps); got != 2 {
		t.Fatalf("distinct contexts with nested duplicate: got %d, want 2", got)
	}
}

func TestActionShellNormalization(t *testing.T) {
	for _, commands := range [][]string{
		{"go test", "  go  test\t ", "go test # x", "\ngo test\n"},
		{"go test\ngo vet", "go  test # tests\ngo\tvet # vet"},
	} {
		var steps []Step
		for _, command := range commands {
			steps = append(steps, Step{Run: command})
		}
		if got := CountRealSteps(steps); got != 1 {
			t.Errorf("%q: got %d, want 1", commands, got)
		}
	}
	for _, pair := range [][2]string{
		{`go test 'a  b'`, `go test 'a b'`},
		{`go test "# x"`, `go test "# y"`},
		{`go test a#x`, `go test a#y`},
		{`go test a\ b`, `go test a b`},
		{"go\ntest", "go test"},
		{"tool x\\ ", "tool x\\\t"},
	} {
		if got := CountRealSteps([]Step{{Run: pair[0]}, {Run: pair[1]}}); got != 2 {
			t.Errorf("%q: got %d, want 2", pair, got)
		}
	}
}

func TestDevNullRedirectSubstance(t *testing.T) {
	for _, command := range []string{"ls > /dev/null", "cat x >/dev/null 2>&1", "echo hi >>/dev/null", ">/dev/null", "2>/dev/null"} {
		if realScript(command) {
			t.Errorf("padding counted: %q", command)
		}
	}
	for _, command := range []string{"go test ./... > /dev/null", "go test ./... >/dev/null 2>&1", "ls >/dev/null; go test", "echo $(git status) >/dev/null", "echo hi >/dev/null.log", "ls >report.txt 2>&1"} {
		if !realScript(command) {
			t.Errorf("work excluded: %q", command)
		}
	}
}
