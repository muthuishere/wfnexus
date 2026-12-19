package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/n8nimport"
)

const n8nExport = `{"name":"My Flow","nodes":[{"name":"A"},{"name":"B"}],"connections":{}}`

// fakeN8N stands in for the converter and records what it was given. The
// YAML it returns is a real, loadable workflow so --apply can check it.
type fakeN8N struct {
	data []byte
	opts n8nimport.Options
	res  *n8nimport.Result
	err  error
}

func useFakeN8N(t *testing.T) *fakeN8N {
	t.Helper()
	f := &fakeN8N{}
	old := convertN8N
	convertN8N = func(data []byte, opts n8nimport.Options) (*n8nimport.Result, error) {
		f.data, f.opts = data, opts
		if f.err != nil {
			return nil, f.err
		}
		if f.res != nil {
			return f.res, nil
		}
		name := opts.Name
		if name == "" {
			name = "my-flow"
		}
		return &n8nimport.Result{
			Name:     name,
			YAML:     []byte("name: " + name + "\nsteps:\n  - id: one\n    prompt: hi\n    output_schema:\n      type: object\n"),
			Warnings: []string{"node B (n8n-nodes-base.slack) has no equivalent", "credentials were not copied"},
			Nodes:    2,
			Steps:    1,
		}, nil
	}
	t.Cleanup(func() { convertN8N = old })
	return f
}

// runN8N runs the command in an empty directory holding export.json.
func runN8N(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := importN8NTo(args, strings.NewReader(stdin), &out, &errOut)
	return out.String(), errOut.String(), err
}

func n8nDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "export.json"), []byte(n8nExport), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return dir
}

func TestImportN8NFileWritesNameYAMLAndWarns(t *testing.T) {
	f := useFakeN8N(t)
	dir := n8nDir(t)
	out, errOut, err := runN8N(t, "", "export.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(f.data) != n8nExport || f.opts.Name != "" {
		t.Fatalf("converter got %q %+v", f.data, f.opts)
	}
	if out != "wrote my-flow.yaml (2 nodes -> 1 steps)\n" {
		t.Fatalf("stdout %q", out)
	}
	if errOut != "warning: node B (n8n-nodes-base.slack) has no equivalent\nwarning: credentials were not copied\n" {
		t.Fatalf("stderr %q", errOut)
	}
	got, err := os.ReadFile(filepath.Join(dir, "my-flow.yaml"))
	if err != nil || !strings.HasPrefix(string(got), "name: my-flow\n") {
		t.Fatalf("file: %v %q", err, got)
	}
}

func TestImportN8NStdinAndName(t *testing.T) {
	f := useFakeN8N(t)
	dir := t.TempDir()
	t.Chdir(dir)
	out, _, err := runN8N(t, n8nExport, "--name", "renamed", "-")
	if err != nil {
		t.Fatal(err)
	}
	if string(f.data) != n8nExport || f.opts.Name != "renamed" {
		t.Fatalf("converter got %q %+v", f.data, f.opts)
	}
	if !strings.Contains(out, "wrote renamed.yaml") {
		t.Fatalf("stdout %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "renamed.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestImportN8NOutPathAndStdout(t *testing.T) {
	useFakeN8N(t)
	dir := n8nDir(t)
	target := filepath.Join(dir, "sub.yaml")
	out, _, err := runN8N(t, "", "export.json", "--out", target)
	if err != nil || !strings.Contains(out, "wrote "+target+" (2 nodes -> 1 steps)") {
		t.Fatalf("--out path: %v %q", err, out)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "my-flow.yaml")); err == nil {
		t.Fatal("--out also wrote the default file")
	}

	out, errOut, err := runN8N(t, "", "export.json", "--out", "-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "name: my-flow\nsteps:\n") || strings.Contains(out, "wrote") {
		t.Fatalf("--out - printed %q", out)
	}
	if !strings.Contains(errOut, "warning: credentials were not copied") {
		t.Fatalf("stderr %q", errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "my-flow.yaml")); err == nil {
		t.Fatal("--out - wrote a file")
	}
}

func TestImportN8NRefusesToOverwriteWithoutForce(t *testing.T) {
	useFakeN8N(t)
	dir := n8nDir(t)
	existing := filepath.Join(dir, "my-flow.yaml")
	os.WriteFile(existing, []byte("mine\n"), 0o600)
	_, _, err := runN8N(t, "", "export.json")
	if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(existing); string(got) != "mine\n" {
		t.Fatalf("the file was overwritten: %q", got)
	}
	if _, _, err := runN8N(t, "", "export.json", "--force"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(existing); !strings.HasPrefix(string(got), "name: my-flow\n") {
		t.Fatalf("--force did not overwrite: %q", got)
	}
}

func TestImportN8NJSON(t *testing.T) {
	useFakeN8N(t)
	dir := n8nDir(t)
	out, errOut, err := runN8N(t, "", "export.json", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Name     string   `json:"name"`
		YAML     string   `json:"yaml"`
		Warnings []string `json:"warnings"`
		Nodes    int      `json:"nodes"`
		Steps    int      `json:"steps"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if got.Name != "my-flow" || !strings.HasPrefix(got.YAML, "name: my-flow\n") || len(got.Warnings) != 2 || got.Nodes != 2 || got.Steps != 1 {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(errOut, "warning: ") {
		t.Fatalf("stderr %q", errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "my-flow.yaml")); err == nil {
		t.Fatal("--json wrote a file nobody asked for")
	}
}

func TestImportN8NJSONWithNoWarningsIsAnEmptyList(t *testing.T) {
	f := useFakeN8N(t)
	f.res = &n8nimport.Result{Name: "w", YAML: []byte("name: w\n"), Nodes: 1, Steps: 1}
	n8nDir(t)
	out, errOut, err := runN8N(t, "", "export.json", "--json")
	if err != nil || !strings.Contains(out, `"warnings": []`) || errOut != "" {
		t.Fatalf("%v %q %q", err, out, errOut)
	}
}

func TestImportN8NFailures(t *testing.T) {
	f := useFakeN8N(t)
	n8nDir(t)
	os.WriteFile("empty.json", nil, 0o600)
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no file", nil, "usage: wfx import n8n"},
		{"missing file", []string{"nope.json"}, "nope.json"},
		{"empty file", []string{"empty.json"}, "is empty"},
		{"unknown flag", []string{"export.json", "--frobnicate"}, "unknown flag --frobnicate"},
		{"two files", []string{"export.json", "other.json"}, "one n8n export at a time"},
		{"name without a value", []string{"export.json", "--name"}, "--name needs a value"},
		{"out without a value", []string{"export.json", "--out"}, "--out needs a value"},
		{"json to stdout twice", []string{"export.json", "--json", "--out", "-"}, "pick one"},
		{"json with apply", []string{"export.json", "--json", "--apply"}, "--apply"},
		{"project without apply", []string{"export.json", "--project", "p"}, "--project only applies with --apply"},
	} {
		out, _, err := runN8N(t, "", c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if out != "" {
			t.Errorf("%s: printed %q on a failure", c.name, out)
		}
	}
	if entries, _ := filepath.Glob("*.yaml"); len(entries) != 0 {
		t.Fatalf("a failed import left %v", entries)
	}

	f.err = errors.New("not an n8n workflow")
	if _, _, err := runN8N(t, "", "export.json"); err == nil || !strings.Contains(err.Error(), "converting export.json: not an n8n workflow") {
		t.Fatalf("converter error: %v", err)
	}
	if entries, _ := filepath.Glob("*.yaml"); len(entries) != 0 {
		t.Fatalf("a failed conversion left %v", entries)
	}
}

// --apply goes through `wfx apply`'s own code: the same PUT, the same body,
// the same --project handling and the same report.
func TestImportN8NApplyInstallsThroughApply(t *testing.T) {
	useFakeN8N(t)
	dir := n8nDir(t)
	tempContexts(t)
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotBody = r.Method, r.URL.RequestURI(), string(b)
		_, _ = io.WriteString(w, `{"ok":true,"path":"workflows/my-flow.yaml"}`)
	}))
	defer srv.Close()
	t.Setenv("WFX_API", srv.URL)

	var errOut bytes.Buffer
	out, err := captureStdout(t, func() error {
		return importN8NTo([]string{"export.json", "--apply", "--project", "team"}, strings.NewReader(""), os.Stdout, &errOut)
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != "PUT" || gotPath != "/api/workflows/my-flow?project=team" {
		t.Fatalf("sent %s %s", gotMethod, gotPath)
	}
	if !strings.Contains(gotBody, `"definition"`) || !strings.Contains(gotBody, `"my-flow"`) {
		t.Fatalf("body %s", gotBody)
	}
	if !strings.Contains(out, "installed my-flow") {
		t.Fatalf("stdout %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "my-flow.yaml")); err == nil {
		t.Fatal("--apply alone wrote a local file")
	}
}

// A conversion the loader would refuse is named here and never sent.
func TestImportN8NApplyChecksTheShapeBeforeSending(t *testing.T) {
	f := useFakeN8N(t)
	f.res = &n8nimport.Result{Name: "bad", YAML: []byte("name: bad\nsteps:\n  - id: nothing\n"), Nodes: 1, Steps: 1}
	n8nDir(t)
	old := applyN8NInstall
	sent := false
	applyN8NInstall = func([]string) error { sent = true; return nil }
	t.Cleanup(func() { applyN8NInstall = old })
	_, _, err := runN8N(t, "", "export.json", "--apply")
	if err == nil || !strings.Contains(err.Error(), "converted workflow bad is not valid") {
		t.Fatalf("err = %v", err)
	}
	if sent {
		t.Fatal("an invalid conversion was sent to the server")
	}
}

// `wfx import <repo>` is still the repository import.
func TestImportWithoutN8NStillImportsARepo(t *testing.T) {
	f := useFakeN8N(t)
	tempContexts(t)
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" { // the workflow list importRepo prints afterwards
			_, _ = io.WriteString(w, `[]`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.Method+" "+r.URL.Path, string(b)
		_, _ = io.WriteString(w, `{"name":"app","dir":"/srv/app"}`)
	}))
	defer srv.Close()
	t.Setenv("WFX_API", srv.URL)

	out, err := captureStdout(t, func() error {
		return importCmd([]string{"https://git.example.com/acme/app.git", "--as", "app"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /api/sources" || !strings.Contains(gotBody, "https://git.example.com/acme/app.git") || !strings.Contains(out, "imported app") {
		t.Fatalf("%s %s -> %q", gotPath, gotBody, out)
	}
	if f.data != nil {
		t.Fatal("a repository import reached the n8n converter")
	}
	if err := importCmd(nil); err == nil || !strings.Contains(err.Error(), "usage: wfx import <repo-url-or-path>") {
		t.Fatalf("bare import: %v", err)
	}
}

// The CLI dispatches `import n8n` to the converter, and a failure exits non-zero.
func TestImportN8NDispatch(t *testing.T) {
	useFakeN8N(t)
	n8nDir(t)
	out, err := captureStdout(t, func() error { return importCmd([]string{"n8n", "export.json", "--out", "-"}) })
	if err != nil || !strings.HasPrefix(out, "name: my-flow\n") {
		t.Fatalf("%v %q", err, out)
	}
	if err := importCmd([]string{"n8n"}); err == nil || !strings.Contains(err.Error(), importN8NUsage) {
		t.Fatalf("usage: %v", err)
	}
}
