package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintCLIExitStatus(t *testing.T) {
	if os.Getenv("WFX_LINT_TEST_CHILD") == "1" {
		os.Args = append([]string{os.Args[0], "lint"}, os.Getenv("WFX_LINT_TEST_PATH"))
		main()
		return
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "short.yaml")
	os.WriteFile(p, []byte("name: short\nsteps:\n - id: one\n   run: go test\n   output_schema: {type: object}\n - id: two\n   run: go vet\n   output_schema: {type: object}\n"), 0600)
	cmd := exec.Command(os.Args[0], "-test.run=^TestLintCLIExitStatus$")
	cmd.Env = append(os.Environ(), "WFX_LINT_TEST_CHILD=1", "WFX_LINT_TEST_PATH="+p)
	out, err := cmd.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 {
		t.Fatalf("exit=%v output=%s", err, out)
	}
	if !strings.Contains(string(out), "FAIL") || !strings.Contains(string(out), "2 real steps") {
		t.Fatalf("output=%s", out)
	}
}

func TestLintCLIExplicitFixturesAndDefaults(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"wfnexus/workflows", "wfnexus/templates", "config/workflows", "testdata"} {
		os.MkdirAll(filepath.Join(root, dir), 0700)
	}
	var body strings.Builder
	body.WriteString("name: valid\nsteps:\n")
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&body, " - id: step%d\n   run: go test ./package%d\n   output_schema: {type: object}\n", i, i)
	}
	os.WriteFile(filepath.Join(root, "wfnexus/workflows/valid.yaml"), []byte(body.String()), 0600)
	bad := filepath.Join(root, "testdata/broken.yaml")
	os.WriteFile(bad, []byte("oops: ["), 0600)
	t.Chdir(root)
	var out bytes.Buffer
	if err := lintTo(nil, &out); err != nil || !strings.Contains(out.String(), "OK") {
		t.Fatalf("defaults: %v %s", err, out.String())
	}
	out.Reset()
	if err := lintTo([]string{bad}, &out); err == nil || !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("explicit fixture: %v %s", err, out.String())
	}
}

func TestLintCLIUsesLocalCatalog(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "wfnexus/workflows"), 0700)
	p := filepath.Join(root, "wfnexus/workflows/unknown.yaml")
	var body strings.Builder
	body.WriteString("name: unknown\nsteps:\n")
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&body, " - id: step%d\n   prompt: examine evidence\n   skills: [nonexistent-skill]\n   output_schema: {type: object}\n", i)
	}
	os.WriteFile(p, []byte(body.String()), 0600)
	t.Chdir(root)
	var out bytes.Buffer
	if err := lintTo([]string{p}, &out); err == nil || !strings.Contains(out.String(), "nonexistent-skill") {
		t.Fatalf("catalog validation: %v %s", err, out.String())
	}
}
