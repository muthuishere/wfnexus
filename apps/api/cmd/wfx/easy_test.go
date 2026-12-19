package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSchedule(t *testing.T) {
	for in, want := range map[string]string{
		"every weekday 9am":           "0 9 * * 1-5",
		"every weekday":               "0 9 * * 1-5",
		"daily at 18:30":              "30 18 * * *",
		"every day 6pm":               "0 18 * * *",
		"every monday 9:30":           "30 9 * * 1",
		"every Friday at 5pm":         "0 17 * * 5",
		"every hour":                  "0 * * * *",
		"every 15 minutes":            "*/15 * * * *",
		"monthly on the 1st":          "0 9 1 * *",
		"every month on the 15th 8am": "0 8 15 * *",
		"12am daily":                  "0 0 * * *",
		"0 7 * * 1-5":                 "0 7 * * 1-5",
	} {
		got, err := parseSchedule(in)
		if err != nil || got != want {
			t.Errorf("%q -> %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "whenever", "every weekday 25:00", "61 * * * *"} {
		if got, err := parseSchedule(bad); err == nil {
			t.Errorf("%q should be refused, got %q", bad, got)
		}
	}
}

func TestClosestTemplatePicksByWordsAndRefusesAWeakMatch(t *testing.T) {
	list := []tmplRow{
		{Name: "price-watch", Title: "Price watch", Category: "research", Summary: "Search and read five pages about a competitor's pricing"},
		{Name: "daily-brief", Title: "Daily brief", Category: "reporting", Summary: "Collect news and send a morning summary every day"},
	}
	m := closestTemplates("watch competitor pricing pages for me", list)
	if len(m) == 0 || m[0].Name != "price-watch" || m[0].Score < 2 {
		t.Fatalf("got %+v", m)
	}
	// A word in the name beats a word in a summary: "pricing" meets price-watch, not a template that only mentions prices.
	tie := append([]tmplRow{{Name: "competitor-research", Title: "Competitor research", Summary: "Research a competitor: pages, pricing and positioning"}}, list...)
	if m := closestTemplates("watch competitor pricing pages every week", tie); len(m) == 0 || m[0].Name != "price-watch" {
		t.Fatalf("name words must outweigh summary words: %+v", m)
	}
	if weak := closestTemplates("bake a cake", list); len(weak) != 0 {
		t.Fatalf("a sentence that shares nothing must match nothing: %+v", weak)
	}
}

const tplJSON = `{"name":"price-watch","template":{"is":true,"title":"Price watch"},"input_schema":{"type":"object"},"steps":[{"id":"one","prompt":"hi","output_schema":{"type":"object"}}]}`

func templateServer(t *testing.T) (*[]seen, string) {
	t.Helper()
	return recorder(t, func(r *http.Request) (int, string) {
		switch {
		case r.URL.Path == "/api/templates":
			return 200, `[{"name":"price-watch","title":"Price watch","category":"research","summary":"Search and read five pages about competitor pricing","fill":["query: the pricing question"]}]`
		case r.URL.Path == "/api/templates/price-watch":
			return 200, tplJSON
		}
		return 404, `{"error":"nope"}`
	})
}

func TestNewFromSentenceWritesAnOwnedDraftAndNeverOverwrites(t *testing.T) {
	tempContexts(t)
	_, url := templateServer(t)
	t.Setenv("WFX_API", url)
	dir := t.TempDir()
	out, err := captureStdout(t, func() error {
		return workflowNew([]string{"competitor-prices", "--from", "watch competitor pricing pages", "--dir", dir, "--json"})
	})
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var got map[string]any
	if json.Unmarshal([]byte(out), &got) != nil || got["ok"] != true || got["template"] != "price-watch" {
		t.Fatalf("json: %q", out)
	}
	path := filepath.Join(dir, "competitor-prices.yaml")
	_, def, err := readDefinition(path)
	if err != nil || def.Name != "competitor-prices" || def.Template.Is {
		t.Fatalf("draft must be the author's, not a template: %v %+v", err, def.Template)
	}
	if _, err := captureStdout(t, func() error {
		return workflowNew([]string{"competitor-prices", "--template", "price-watch", "--dir", dir})
	}); err == nil {
		t.Fatal("overwrote an existing draft")
	}
}

func TestNewFromAnUnmatchedSentenceWritesNothingAndSaysWhatToDo(t *testing.T) {
	tempContexts(t)
	_, url := templateServer(t)
	t.Setenv("WFX_API", url)
	dir := t.TempDir()
	out, err := captureStdout(t, func() error {
		return workflowNew([]string{"cake", "--from", "bake a cake", "--dir", dir})
	})
	if err == nil || !strings.Contains(out, "wfx workflow new <name>") {
		t.Fatalf("want a refusal with the way forward: %v %q", err, out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("wrote files for a non-match: %v", entries)
	}
}

const publishWf = "name: pub\non:\n  schedule: []\nsteps:\n  - id: one\n    prompt: hi\n    output_schema:\n      type: object\n"

func TestPublishGatesOnTheDryRunThenInstallsSchedulesAndVerifies(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(r *http.Request) (int, string) {
		switch {
		case r.URL.Path == "/api/dryrun":
			return 200, dryAnswer
		case r.Method == "PUT" && r.URL.Path == "/api/workflows/pub":
			return 200, `{"path":"/data/pub.yaml"}`
		case r.Method == "GET" && r.URL.Path == "/api/workflows/pub":
			return 200, `{"name":"pub","on":{"schedule":[{"cron":"0 9 * * 1-5"}]},"steps":[{"id":"one","prompt":"hi"}]}`
		}
		return 404, `{}`
	})
	t.Setenv("WFX_API", url)
	wf := workflowFile(t, t.TempDir(), publishWf)
	out, err := captureStdout(t, func() error {
		return workflowPublish([]string{wf, "--schedule", "every weekday 9am", "--json"})
	})
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var got map[string]any
	if json.Unmarshal([]byte(out), &got) != nil || got["ok"] != true || got["installed"] != true {
		t.Fatalf("json: %q", out)
	}
	sched, _ := got["schedule"].([]any)
	if len(sched) != 1 || sched[0].(map[string]any)["cron"] != "0 9 * * 1-5" || sched[0].(map[string]any)["nextUTC"] == nil {
		t.Fatalf("schedule: %v", got["schedule"])
	}
	// Order: dry run first, then the save, then the read-back.
	var order []string
	for _, s := range *log {
		order = append(order, s.method+" "+strings.SplitN(s.uri, "?", 2)[0])
	}
	if strings.Join(order, ",") != "POST /api/dryrun,PUT /api/workflows/pub,GET /api/workflows/pub" {
		t.Fatalf("order: %v", order)
	}
	if !strings.Contains((*log)[1].body, "0 9 * * 1-5") {
		t.Fatalf("the schedule was not sent: %s", (*log)[1].body)
	}
}

func TestPublishInstallsNothingWhenTheDryRunSaysItWouldNotRun(t *testing.T) {
	tempContexts(t)
	log, url := recorder(t, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/dryrun" {
			return 200, `{"workflow":"pub","ok":false,"shape":"linear","waves":[["one"]],"steps":[{"id":"one","kind":"agent","model":"m"}],"problems":[{"step":"one","message":"no such skill","fatal":true}],"cost":{}}`
		}
		return 500, `{}`
	})
	t.Setenv("WFX_API", url)
	wf := workflowFile(t, t.TempDir(), publishWf)
	if _, err := captureStdout(t, func() error { return workflowPublish([]string{wf, "--json"}) }); err == nil {
		t.Fatal("published a workflow that would not run")
	}
	for _, s := range *log {
		if s.method == "PUT" {
			t.Fatalf("installed despite the failed dry run: %+v", *log)
		}
	}
}

func TestFirstArgMayComeBeforeOrAfterFlags(t *testing.T) {
	for args, want := range map[string]string{
		"--template t myname":             "myname",
		"myname --template t":             "myname",
		"--from sentence name":            "name",
		"name --from sentence":            "name",
		"--schedule x file.yaml":          "file.yaml",
		"file.yaml --schedule x":          "file.yaml",
		"-i k=v file.yaml":                "file.yaml",
		"file.yaml -i k=v --json":         "file.yaml",
		"--json --project p file.yaml":    "file.yaml",
		"--schedule=every.hour file.yaml": "file.yaml",
		"--json":                          "",
		"--template t":                    "",
	} {
		if got := firstArg(strings.Fields(args)); got != want {
			t.Errorf("%q -> %q, want %q", args, got, want)
		}
	}
}

func TestNewAndPublishAcceptFlagsBeforeTheName(t *testing.T) {
	tempContexts(t)
	_, url := templateServer(t)
	t.Setenv("WFX_API", url)
	dir := t.TempDir()
	if _, err := captureStdout(t, func() error {
		return workflowNew([]string{"--dir", dir, "--template", "price-watch", "mine"})
	}); err != nil {
		t.Fatal(err)
	}
	if _, def, err := readDefinition(filepath.Join(dir, "mine.yaml")); err != nil || def.Name != "mine" {
		t.Fatalf("flags before the name made the wrong workflow: %v %+v", err, def.Name)
	}
	log, url2 := recorder(t, func(r *http.Request) (int, string) {
		switch {
		case r.URL.Path == "/api/dryrun":
			return 200, dryAnswer
		case r.Method == "PUT":
			return 200, `{"path":"/data/pub.yaml"}`
		}
		return 200, `{"name":"pub","on":{"schedule":[{"cron":"0 9 * * 1-5"}]}}`
	})
	t.Setenv("WFX_API", url2)
	wf := workflowFile(t, t.TempDir(), publishWf)
	if _, err := captureStdout(t, func() error {
		return workflowPublish([]string{"--schedule", "every weekday 9am", "--json", wf})
	}); err != nil || len(*log) != 3 {
		t.Fatalf("publish with the flags first: %v %d calls", err, len(*log))
	}
}
