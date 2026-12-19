package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// The lifecycle verbs an agent walks in order: pick a project, author a
// workflow, check it, ship it, answer what a run waits on, read what it made.
// Each one reuses the transport and printers the older verbs already have.

const workflowSkeleton = `name: %s
description: TODO — one sentence on what this does and when to run it.

input_schema:
  type: object
  properties:
    greeting:
      type: string
      default: hello

steps:
  - id: say
    run: echo "{{ .Input.greeting }} from %s"
`

// workflowNew writes a runnable skeleton to <name>.yaml (or --dir/<name>.yaml).
// It never overwrites: an existing file is the author's work.
func workflowNew(args []string) error {
	if done, err := newFromChoice(args); done {
		return err
	}
	name := firstArg(args)
	if name == "" {
		return fmt.Errorf("usage: wfx workflow new <name> [--dir d]")
	}
	if err := workflow.ValidName(name); err != nil {
		return err
	}
	dir := flagOf(args, "--dir", ".")
	path := filepath.Join(dir, name+".yaml")
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists — not overwriting it", path)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(workflowSkeleton, name, name)), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", path)
	fmt.Printf("next:  wfx workflow validate %s  |  wfx workflow dry-run %s  |  wfx workflow push %s\n", path, path, path)
	return nil
}

// workflowDryRun checks a DRAFT file on the server — nothing is saved and no
// model is called — and prints the same report `wfx dryrun <name>` prints for
// an installed workflow.
func workflowDryRun(args []string) error {
	path := firstArg(args)
	if path == "" {
		return fmt.Errorf("usage: wfx workflow dry-run <file.yaml> [-i key=value]")
	}
	_, def, err := readDefinition(path)
	if err != nil {
		return err
	}
	input, err := inputsFrom(args)
	if err != nil {
		return err
	}
	var d dryReport
	if err := call("POST", "/api/dryrun", map[string]any{"definition": def, "input": input}, &d); err != nil {
		return err
	}
	return printDryRun(d)
}

// workflowPush installs the file. With no --project it goes to the project
// chosen by `wfx projects use`, when there is one.
func workflowPush(args []string) error {
	if flagOf(args, "--project", "") == "" {
		if p := currentProject(); p != "" {
			args = append(append([]string{}, args...), "--project", p)
		}
	}
	return apply(args, true)
}

// currentProject is the project `wfx projects use` chose for the resolved host.
func currentProject() string {
	target, err := resolveContext("")
	if err != nil {
		return ""
	}
	c, err := loadContexts()
	if err != nil {
		return ""
	}
	if ctx := c.Contexts[target.name]; ctx != nil {
		return ctx.Project
	}
	return ""
}

// projectUse remembers a project for this host. The project must exist and be
// visible to the signed-in user: the server's answer decides, not a local list.
func projectUse(args []string) error {
	name := first(args)
	if name == "" {
		if p := currentProject(); p != "" {
			fmt.Println(p)
			return nil
		}
		return fmt.Errorf("usage: wfx projects use <name>   (wfx projects lists them)")
	}
	target, err := resolveContext("")
	if err != nil {
		return err
	}
	var p struct{ Name string }
	if err := callWith(target, "GET", "/api/projects/"+url.PathEscape(name), nil, &p); err != nil {
		return err
	}
	c, err := loadContexts()
	if err != nil {
		return err
	}
	ctx := c.Contexts[target.name]
	if ctx == nil {
		return fmt.Errorf("no saved sign-in for %s to remember a project in — run `wfx login --server %s`", target.name, target.url)
	}
	ctx.Project = or(p.Name, name)
	if err := saveContexts(c); err != nil {
		return err
	}
	fmt.Printf("using project %s on %s\n", ctx.Project, target.name)
	return nil
}

// approvals lists the runs waiting on a person; approve, reject and answer
// act on one.
func approvals(args []string) error {
	switch first(args) {
	case "approve", "reject", "answer":
		verb, rest := args[0], args[1:]
		id := first(rest)
		switch verb {
		case "approve":
			return act(id, verb, resolveBody(rest, nil))
		case "reject":
			return act(id, verb, resolveBody(rest, map[string]any{"reason": flagOf(rest, "-m", "rejected")}))
		}
		return act(id, verb, resolveBody(rest, map[string]any{"answer": flagOf(rest, "-m", "")}))
	case "", "list", "ls":
	default:
		return fmt.Errorf("usage: wfx approvals [list] [--project p] | approve <run-id> | reject <run-id> -m \"why\" | answer <run-id> -m \"…\"")
	}
	q := url.Values{"status": {"awaiting_approval,needs_input"}}
	if p := flagOf(args, "--project", ""); p != "" {
		q.Set("project", p)
	}
	var rows []runRow
	if err := call("GET", "/api/runs?"+q.Encode(), nil, &rows); err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if len(rows) == 0 {
		fmt.Println("nothing is waiting on you")
		return nil
	}
	fmt.Printf("%-36s %-12s %-14s %-18s %-12s %s\n", "RUN", "PROJECT", "WORKFLOW", "WAITING", "STEP", "REPLY WITH")
	for _, r := range rows {
		reply := "wfx approvals approve " + r.ID
		if r.Status == "needs_input" {
			reply = "wfx approvals answer " + r.ID + " -m \"…\""
		}
		fmt.Printf("%-36s %-12s %-14s %-18s %-12s %s\n", r.ID, r.Project, r.Workflow, r.Status, r.CurrentStep, reply)
	}
	return nil
}

// results prints what a run produced: each step's output, then its artifacts.
// --artifact <name> prints one artifact's content instead.
func results(args []string) error {
	id := first(args)
	if id == "" {
		return fmt.Errorf("usage: wfx results <run-id> [--step s] [--artifact name] [--json]")
	}
	target, err := resolveContext("")
	if err != nil {
		return err
	}
	var d struct {
		Run   runRow `json:"run"`
		Steps []struct {
			StepID string `json:"stepId"`
			Status string `json:"status"`
			Error  string `json:"error"`
			Output any    `json:"output"`
		} `json:"steps"`
		Artifacts []struct {
			ID     string `json:"id"`
			StepID string `json:"stepId"`
			Name   string `json:"name"`
			Size   int64  `json:"sizeBytes"`
		} `json:"artifacts"`
	}
	if err := callWith(target, "GET", "/api/runs/"+url.PathEscape(id), nil, &d); err != nil {
		return err
	}
	if want := flagOf(args, "--artifact", ""); want != "" {
		for _, a := range d.Artifacts {
			if a.Name == want || a.StepID+"/"+a.Name == want {
				raw, err := rawWith(target, "GET", "/api/runs/"+url.PathEscape(id)+"/artifacts/"+url.PathEscape(a.ID)+"?inline=1", nil)
				if err != nil {
					return err
				}
				_, err = os.Stdout.Write(raw)
				return err
			}
		}
		return fmt.Errorf("run %s has no artifact %q — `wfx results %s` lists them", id, want, id)
	}
	step := flagOf(args, "--step", "")
	if hasFlag(args, "--json") {
		out := map[string]any{"run": d.Run.ID, "workflow": d.Run.Workflow, "status": d.Run.Status, "error": d.Run.Error}
		outputs := map[string]any{}
		for _, s := range d.Steps {
			if step == "" || s.StepID == step {
				outputs[s.StepID] = s.Output
			}
		}
		out["steps"], out["artifacts"] = outputs, d.Artifacts
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Printf("%s  %s  [%s]\n", d.Run.ID, d.Run.Workflow, d.Run.Status)
	if d.Run.Error != "" {
		fmt.Printf("error: %s\n", d.Run.Error)
	}
	for _, s := range d.Steps {
		if step != "" && s.StepID != step {
			continue
		}
		fmt.Printf("\n== %s [%s]\n", s.StepID, s.Status)
		if s.Error != "" {
			fmt.Printf("error: %s\n", s.Error)
		}
		switch o := s.Output.(type) {
		case nil:
			fmt.Println("(no output)")
		case string:
			fmt.Println(strings.TrimRight(o, "\n"))
		default:
			b, _ := json.MarshalIndent(o, "", "  ")
			fmt.Println(string(b))
		}
	}
	if len(d.Artifacts) > 0 {
		fmt.Println("\nartifacts:")
		for _, a := range d.Artifacts {
			fmt.Printf("  %s/%s  %.1f KB   wfx results %s --artifact %s/%s\n", a.StepID, a.Name, float64(a.Size)/1024, id, a.StepID, a.Name)
		}
	}
	return nil
}
