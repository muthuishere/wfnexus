package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type seen struct{ method, uri, body string }

func recorder(t *testing.T, answer func(r *http.Request) (int, string)) (*[]seen, string) {
	t.Helper()
	var log []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		log = append(log, seen{r.Method, r.URL.RequestURI(), string(b)})
		code, body := answer(r)
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &log, srv.URL
}

func TestWorkflowNewWritesAValidSkeletonAndNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	out, err := captureStdout(t, func() error { return workflowNew([]string{"hello-flow", "--dir", dir}) })
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hello-flow.yaml")
	if !strings.Contains(out, path) || !strings.Contains(out, "wfx workflow dry-run") {
		t.Fatalf("output: %s", out)
	}
	if _, def, err := readDefinition(path); err != nil || def.Name != "hello-flow" {
		t.Fatalf("skeleton does not decode: %v %+v", err, def)
	}
	if err := workflowNew([]string{"hello-flow", "--dir", dir}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrote: %v", err)
	}
	if err := workflowNew([]string{"x", "--dir", dir}); err == nil {
		t.Fatal("accepted a bad name")
	}
	if err := workflowNew(nil); err == nil {
		t.Fatal("accepted no name")
	}
}

func TestWorkflowValidateChecksTheFileAndAsksTheServer(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(*http.Request) (int, string) { return 200, `{"valid":true}` })
	t.Setenv("WFX_API", url)
	wf := workflowFile(t, t.TempDir(), wf2)
	out, err := captureStdout(t, func() error { return workflowCmd([]string{"validate", wf}) })
	if err != nil || !strings.Contains(out, "ww is valid") {
		t.Fatalf("%v %q", err, out)
	}
	if len(*log) != 1 || (*log)[0].uri != "/api/workflows/validate" {
		t.Fatalf("calls: %+v", *log)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	_ = os.WriteFile(bad, []byte("name: bad\nsteps:\n  - id: nothing\n"), 0o644)
	if err := workflowCmd([]string{"validate", bad}); err == nil {
		t.Fatal("a step with no kind validated")
	}
}

const wf2 = "name: ww\nsteps:\n  - id: one\n    prompt: hi\n    output_schema:\n      type: object\n"

const dryAnswer = `{"workflow":"w","ok":true,"shape":"linear","waves":[["one"]],"steps":[{"id":"one","kind":"agent","model":"m","maxTurns":3}],"cost":{"maxTurns":3,"agentSteps":1}}`

func TestWorkflowDryRunSendsTheDraftAndTheInput(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(*http.Request) (int, string) { return 200, dryAnswer })
	t.Setenv("WFX_API", url)
	wf := workflowFile(t, t.TempDir(), wf2)
	out, err := captureStdout(t, func() error { return workflowCmd([]string{"dry-run", wf, "-i", "k=v"}) })
	if err != nil || !strings.Contains(out, "would run.") {
		t.Fatalf("%v %q", err, out)
	}
	c := (*log)[0]
	var body struct {
		Definition struct{ Name string } `json:"definition"`
		Input      map[string]any        `json:"input"`
	}
	if c.uri != "/api/dryrun" || json.Unmarshal([]byte(c.body), &body) != nil || body.Definition.Name != "ww" || body.Input["k"] != "v" {
		t.Fatalf("call: %+v", c)
	}
}

func TestWorkflowDryRunFailureIsAnError(t *testing.T) {
	tempContexts(t)
	_, url := recorder(t, func(*http.Request) (int, string) {
		return 200, `{"workflow":"w","ok":false,"problems":[{"step":"one","field":"model","message":"no such model","fatal":true}]}`
	})
	t.Setenv("WFX_API", url)
	wf := workflowFile(t, t.TempDir(), wf2)
	out, err := captureStdout(t, func() error { return workflowCmd([]string{"dry-run", wf}) })
	if err == nil || !strings.Contains(out, "no such model") {
		t.Fatalf("%v %q", err, out)
	}
}

func TestWorkflowPushUsesTheCurrentProject(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/projects/team" {
			return 200, `{"name":"team"}`
		}
		return 200, `{"ok":true,"path":"/data/w.yaml"}`
	})
	if err := putSession(url, "tok", "", "muthu"); err != nil {
		t.Fatal(err)
	}
	wf := workflowFile(t, t.TempDir(), wf2)
	if _, err := captureStdout(t, func() error { return projects([]string{"use", "team"}) }); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return workflowCmd([]string{"push", wf}) })
	if err != nil || !strings.Contains(out, "installed ww") {
		t.Fatalf("%v %q", err, out)
	}
	last := (*log)[len(*log)-1]
	if last.method != "PUT" || last.uri != "/api/workflows/ww?project=team" {
		t.Fatalf("push went to %s %s", last.method, last.uri)
	}
	// An explicit --project beats the remembered one.
	if _, err := captureStdout(t, func() error { return workflowCmd([]string{"push", wf, "--project", "other"}) }); err != nil {
		t.Fatal(err)
	}
	if last := (*log)[len(*log)-1]; last.uri != "/api/workflows/ww?project=other" {
		t.Fatalf("push went to %s", last.uri)
	}
}

func TestProjectsUseChecksTheProjectAndRemembersIt(t *testing.T) {
	tempContexts(t)
	_, url := recorder(t, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/projects/team" {
			return 200, `{"name":"team"}`
		}
		return 404, `{"error":"project not found"}`
	})
	if err := putSession(url, "tok", "", "muthu"); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return projects([]string{"use", "team"}) })
	if err != nil || !strings.Contains(out, "using project team") {
		t.Fatalf("%v %q", err, out)
	}
	if got, _ := captureStdout(t, func() error { return projects([]string{"use"}) }); strings.TrimSpace(got) != "team" {
		t.Fatalf("current project: %q", got)
	}
	if err := projects([]string{"use", "nope"}); err == nil || !strings.Contains(err.Error(), "project not found") {
		t.Fatalf("unknown project: %v", err)
	}
	if currentProject() != "team" {
		t.Fatal("a failed `use` replaced the remembered project")
	}
}

func TestProjectsCreateIsNew(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(*http.Request) (int, string) { return 200, `{"name":"fresh","dir":"/data/fresh"}` })
	t.Setenv("WFX_API", url)
	out, err := captureStdout(t, func() error { return projects([]string{"create", "fresh", "--category", "ops"}) })
	if err != nil || !strings.Contains(out, "created fresh") {
		t.Fatalf("%v %q", err, out)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*log)[0].body), &body)
	if (*log)[0].uri != "/api/projects" || body["create"] != true || body["name"] != "fresh" || body["category"] != "ops" {
		t.Fatalf("call: %+v", (*log)[0])
	}
}

func TestApprovalsListsWhatWaitsOnYouAndAnswers(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(r *http.Request) (int, string) {
		if r.Method == "GET" {
			return 200, `[{"id":"r-1","project":"team","workflow":"deploy","status":"awaiting_approval","currentStep":"gate"},
			             {"id":"r-2","project":"team","workflow":"triage","status":"needs_input","currentStep":"ask"}]`
		}
		return 200, `{"ok":true}`
	})
	t.Setenv("WFX_API", url)
	out, err := captureStdout(t, func() error { return approvals(nil) })
	if err != nil {
		t.Fatal(err)
	}
	if (*log)[0].uri != "/api/runs?status=awaiting_approval%2Cneeds_input" {
		t.Fatalf("query: %s", (*log)[0].uri)
	}
	for _, want := range []string{"r-1", "wfx approvals approve r-1", "r-2", `wfx approvals answer r-2 -m`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if _, err := captureStdout(t, func() error { return approvals([]string{"approve", "r-1"}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdout(t, func() error { return approvals([]string{"answer", "r-2", "-m", "blue"}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdout(t, func() error { return approvals([]string{"reject", "r-1", "-m", "no"}) }); err != nil {
		t.Fatal(err)
	}
	calls := (*log)[1:]
	if calls[0].uri != "/api/runs/r-1/approve" || calls[1].uri != "/api/runs/r-2/answer" || !strings.Contains(calls[1].body, `"answer":"blue"`) ||
		calls[2].uri != "/api/runs/r-1/reject" || !strings.Contains(calls[2].body, `"reason":"no"`) {
		t.Fatalf("calls: %+v", calls)
	}
}

func TestApprovalsWhenNothingWaits(t *testing.T) {
	tempContexts(t)
	_, url := recorder(t, func(*http.Request) (int, string) { return 200, `[]` })
	t.Setenv("WFX_API", url)
	out, err := captureStdout(t, func() error { return approvals([]string{"list", "--project", "team"}) })
	if err != nil || !strings.Contains(out, "nothing is waiting on you") {
		t.Fatalf("%v %q", err, out)
	}
}

const runAnswer = `{"run":{"id":"r-9","workflow":"w","status":"done"},
 "steps":[{"stepId":"one","status":"done","output":{"stdout":"hi\n","ok":true}},{"stepId":"two","status":"failed","error":"boom"}],
 "artifacts":[{"id":"a1","stepId":"one","name":"report.md","sizeBytes":2048}]}`

func TestResultsPrintsOutputsAndArtifacts(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(r *http.Request) (int, string) {
		if strings.Contains(r.URL.Path, "/artifacts/") {
			return 200, "# the report\n"
		}
		return 200, runAnswer
	})
	t.Setenv("WFX_API", url)

	out, err := captureStdout(t, func() error { return results([]string{"r-9"}) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"r-9  w  [done]", "== one [done]", `"stdout": "hi\n"`, "== two [failed]", "error: boom", "one/report.md", "wfx results r-9 --artifact one/report.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	only, _ := captureStdout(t, func() error { return results([]string{"r-9", "--step", "two"}) })
	if strings.Contains(only, "== one") || !strings.Contains(only, "== two") {
		t.Fatalf("--step: %s", only)
	}
	js, err := captureStdout(t, func() error { return results([]string{"r-9", "--json"}) })
	var m struct {
		Status string
		Steps  map[string]any
	}
	if err != nil || json.Unmarshal([]byte(js), &m) != nil || m.Status != "done" || len(m.Steps) != 2 {
		t.Fatalf("--json: %v %s", err, js)
	}
	art, err := captureStdout(t, func() error { return results([]string{"r-9", "--artifact", "one/report.md"}) })
	if err != nil || art != "# the report\n" {
		t.Fatalf("artifact: %v %q", err, art)
	}
	if last := (*log)[len(*log)-1]; last.uri != "/api/runs/r-9/artifacts/a1?inline=1" {
		t.Fatalf("artifact fetched from %s", last.uri)
	}
	if err := results([]string{"r-9", "--artifact", "missing"}); err == nil || !strings.Contains(err.Error(), "no artifact") {
		t.Fatalf("missing artifact: %v", err)
	}
	if err := results(nil); err == nil {
		t.Fatal("no run id accepted")
	}
}
