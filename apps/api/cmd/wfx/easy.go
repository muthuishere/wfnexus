package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// Easy workflow creation: start from a template or a sentence, dry-run, publish
// (and schedule) in one command. Every verb
// takes --json and puts no credential on a command line.

// valueFlags take the next token as their value, so it is not the positional.
var valueFlags = map[string]bool{"--template": true, "--from": true, "--dir": true, "--schedule": true, "--project": true,
	"--as": true, "--input": true, "-i": true, "--server": true, "--url": true, "--version": true, "--provider": true}

// firstArg is the first argument that is neither a flag nor a flag's value, so
// flags may come before or after it: `new --template t name` and `new name --template t`
// both name the workflow "name". `--flag=value` is one token and is skipped whole.
func firstArg(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case valueFlags[a]:
			i++
		case strings.HasPrefix(a, "-") && a != "-":
			// a boolean flag, or --flag=value
		default:
			return a
		}
	}
	return ""
}

// ---- new --template / --from ---------------------------------------------

type tmplRow struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Category string   `json:"category"`
	Fill     []string `json:"fill"`
}

var stop = map[string]bool{"the": true, "and": true, "for": true, "that": true, "with": true, "from": true, "every": true,
	"each": true, "into": true, "this": true, "when": true, "have": true, "make": true, "want": true, "need": true,
	"them": true, "then": true, "than": true, "are": true, "can": true, "all": true, "any": true, "our": true, "out": true}

// words are compared by their first four letters, so "pricing" meets "price" and
// "pages" meets "page" without a stemmer.
func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range regexp.MustCompile(`[a-z0-9]+`).FindAllString(strings.ToLower(s), -1) {
		if len(w) >= 3 && !stop[w] {
			if len(w) > 4 {
				w = w[:4]
			}
			out[w] = true
		}
	}
	return out
}

type match struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Score int    `json:"score"`
}

// closestTemplates ranks the gallery by how many of the sentence's words each
// template's name, title, category, summary and fill notes share. No model, no
// network beyond the gallery list: the same sentence always picks the same one.
func closestTemplates(sentence string, list []tmplRow) []match {
	want := words(sentence)
	var out []match
	for _, t := range list {
		// A word in the name or title says what the template IS; a word in the summary only what it mentions.
		head := words(strings.ReplaceAll(t.Name, "-", " ") + " " + t.Title)
		body := words(t.Category + " " + t.Summary + " " + strings.Join(t.Fill, " "))
		score := 0
		for w := range want {
			switch {
			case head[w]:
				score += 2
			case body[w]:
				score++
			}
		}
		if score > 0 {
			out = append(out, match{t.Name, t.Title, score})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// draftFromTemplate writes the template as the author's own file: the template
// marker removed, the name replaced, any sidecar files beside it.
func draftFromTemplate(tpl, name, dir string) (string, error) {
	var def workflow.Definition
	if err := call("GET", "/api/templates/"+url.PathEscape(tpl), nil, &def); err != nil {
		return "", err
	}
	def.Template = workflow.TemplateInfo{}
	def.Name = name
	raw, err := workflow.MarshalYAML(&def)
	if err != nil {
		return "", err
	}
	header := []byte("# Started from the " + tpl + " template. Edit anything; `wfx workflow dry-run` checks it without calling a model.\n")
	raw = append(header, raw...)
	if len(def.Files) == 0 {
		path := filepath.Join(dir, name+".yaml")
		if _, err := os.Stat(path); err == nil {
			return "", fmt.Errorf("%s already exists — not overwriting it", path)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		return path, os.WriteFile(path, raw, 0o644)
	}
	// A template that ships scripts is a folder: workflow.yaml and the files beside it.
	root := filepath.Join(dir, name)
	if _, err := os.Stat(root); err == nil {
		return "", fmt.Errorf("%s already exists — not overwriting it", root)
	}
	for _, f := range def.Files {
		p := filepath.Join(root, filepath.FromSlash(f.Path))
		if rel, err := filepath.Rel(root, p); err != nil || strings.HasPrefix(rel, "..") {
			return "", fmt.Errorf("template file %q leaves the folder", f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(p, f.Body, mode.Perm()); err != nil {
			return "", err
		}
	}
	path := filepath.Join(root, workflow.DefinitionFile)
	return path, os.WriteFile(path, raw, 0o644)
}

func slugName(s string) string {
	s = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	return s
}

// newFromChoice handles `workflow new <name> --template T` and `--from "sentence"`.
// It reports false when neither flag is present, so the plain skeleton path runs.
func newFromChoice(args []string) (bool, error) {
	tpl := flagOf(args, "--template", "")
	sentence := flagOf(args, "--from", "")
	if tpl == "" && sentence == "" {
		return false, nil
	}
	dir := flagOf(args, "--dir", ".")
	name := firstArg(args)
	var matched []match
	if tpl == "" {
		var list []tmplRow
		if err := call("GET", "/api/templates", nil, &list); err != nil {
			return true, err
		}
		matched = closestTemplates(sentence, list)
		if len(matched) == 0 || matched[0].Score < 3 {
			// Nothing close enough to claim: say so, show the nearest, and let the person pick.
			out := map[string]any{"ok": false, "reason": "no template matches that sentence closely", "nearest": matched, "next": "wfx templates   |   wfx workflow new <name> --template <name>   |   wfx workflow new <name>"}
			if hasFlag(args, "--json") {
				_ = printJSON(out)
			} else {
				fmt.Println("no template matches that closely. Nearest:")
				for _, m := range matched {
					fmt.Printf("  %-22s %s\n", m.Name, m.Title)
				}
				fmt.Println("pick one:  wfx workflow new <name> --template <name>     or a blank one:  wfx workflow new <name>")
			}
			return true, fmt.Errorf("no close template")
		}
		tpl = matched[0].Name
	}
	if name == "" {
		name = slugName(or(sentence, tpl))
	}
	if err := workflow.ValidName(name); err != nil {
		return true, err
	}
	path, err := draftFromTemplate(tpl, name, dir)
	if err != nil {
		return true, err
	}
	next := []string{"wfx workflow dry-run " + path, "wfx workflow publish " + path + " --schedule \"every weekday 9am\""}
	if hasFlag(args, "--json") {
		return true, printJSON(map[string]any{"ok": true, "name": name, "path": path, "template": tpl, "matched": matched, "next": next})
	}
	fmt.Printf("wrote %s (from the %s template)\n", path, tpl)
	fmt.Printf("next:  %s\n       %s\n", next[0], next[1])
	return true, nil
}

// ---- schedule phrases ----------------------------------------------------

var days = map[string]string{"sunday": "0", "sun": "0", "monday": "1", "mon": "1", "tuesday": "2", "tue": "2", "tues": "2",
	"wednesday": "3", "wed": "3", "thursday": "4", "thu": "4", "thur": "4", "thurs": "4", "friday": "5", "fri": "5", "saturday": "6", "sat": "6"}

var clock = regexp.MustCompile(`\b(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b`)

// parseSchedule turns "every weekday 9am", "daily at 18:30", "every monday 9:30",
// "every hour", "every 15 minutes", "monthly on the 1st" or a raw 5-field cron into
// a cron expression. Times are UTC, because that is the clock the server fires on.
func parseSchedule(s string) (string, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	if in == "" {
		return "", fmt.Errorf("empty schedule")
	}
	if len(strings.Fields(in)) == 5 && regexp.MustCompile(`^[\d*/,\- ]+$`).MatchString(in) {
		if err := workflow.ValidateCron(in); err != nil {
			return "", err
		}
		return in, nil
	}
	hm := func() (string, string, error) {
		m := clock.FindStringSubmatch(strings.NewReplacer("every", "", "minutes", "", "minute", "").Replace(in))
		if m == nil {
			return "0", "9", nil // a schedule with no time means 9:00
		}
		h, _ := strconv.Atoi(m[1])
		mi := 0
		if m[2] != "" {
			mi, _ = strconv.Atoi(m[2])
		}
		switch m[3] {
		case "pm":
			if h < 12 {
				h += 12
			}
		case "am":
			if h == 12 {
				h = 0
			}
		}
		if h > 23 || mi > 59 {
			return "", "", fmt.Errorf("%q: that is not a time of day", s)
		}
		return strconv.Itoa(mi), strconv.Itoa(h), nil
	}
	if m := regexp.MustCompile(`every\s+(\d{1,2})\s*min`).FindStringSubmatch(in); m != nil {
		return "*/" + m[1] + " * * * *", nil
	}
	if strings.Contains(in, "hour") {
		return "0 * * * *", nil
	}
	mi, h, err := hm()
	if err != nil {
		return "", err
	}
	switch {
	case strings.Contains(in, "weekday"):
		return mi + " " + h + " * * 1-5", nil
	case strings.Contains(in, "month"):
		day := "1"
		if m := regexp.MustCompile(`\b(\d{1,2})(?:st|nd|rd|th)\b`).FindStringSubmatch(in); m != nil {
			day = m[1]
		}
		return mi + " " + h + " " + day + " * *", nil
	case strings.Contains(in, "day") && !strings.Contains(in, "weekday") && !hasDayName(in), strings.Contains(in, "daily"):
		return mi + " " + h + " * * *", nil
	}
	for w, n := range days {
		if regexp.MustCompile(`\b` + w + `\b`).MatchString(in) {
			return mi + " " + h + " * * " + n, nil
		}
	}
	return "", fmt.Errorf("%q: say it like \"every weekday 9am\", \"daily at 18:30\", \"every monday 9:30\", \"every hour\", \"every 15 minutes\", \"monthly on the 1st\", or a cron line", s)
}

func hasDayName(in string) bool {
	for w := range days {
		if regexp.MustCompile(`\b` + w + `\b`).MatchString(in) {
			return true
		}
	}
	return false
}

// ---- publish -------------------------------------------------------------

// workflowPublish is validate + dry-run + install + schedule + verify, in one command.
// Nothing is installed unless the dry run says it would run.
func workflowPublish(args []string) error {
	path := firstArg(args)
	if path == "" {
		return fmt.Errorf("usage: wfx workflow publish <file.yaml> [--schedule \"every weekday 9am\"] [-i key=value] [--project p] [--json]")
	}
	asJSON := hasFlag(args, "--json")
	_, def, err := readDefinition(path)
	if err != nil {
		return err
	}
	if def.Name == "" {
		return fmt.Errorf("%s: the workflow needs a name", path)
	}
	input, err := inputsFrom(args)
	if err != nil {
		return err
	}
	cron := ""
	if phrase := flagOf(args, "--schedule", ""); phrase != "" {
		if cron, err = parseSchedule(phrase); err != nil {
			return err
		}
		// A timer has nobody to fill a form: the -i values become the scheduled input.
		def.On.Schedule = []workflow.Schedule{{Cron: cron, Input: input}}
	}
	// 1. The gate: the server's own dry run, no model called.
	var d dryReport
	if err := call("POST", "/api/dryrun", map[string]any{"definition": def, "input": input}, &d); err != nil {
		return err
	}
	if !d.OK {
		if asJSON {
			_ = printJSON(map[string]any{"ok": false, "stage": "dry-run", "problems": d.Problems})
			return fmt.Errorf("not published: the dry run says it would not run")
		}
		_ = printDryRun(d)
		return fmt.Errorf("not published: fix the problems above")
	}
	// 2. Install (a git-backed project answers with a proposal, which is said as such).
	project := flagOf(args, "--project", currentProject())
	savePath := "/api/workflows/" + url.PathEscape(def.Name)
	if project != "" {
		savePath += "?project=" + url.QueryEscape(project)
	}
	var res struct {
		Path      string `json:"path"`
		Unchanged bool   `json:"unchanged"`
		Proposal  *struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			PRURL  string `json:"prUrl"`
		} `json:"proposal"`
	}
	if err := call("PUT", savePath, map[string]any{"definition": def}, &res); err != nil {
		return err
	}
	out := map[string]any{"ok": true, "name": def.Name, "path": res.Path, "unchanged": res.Unchanged,
		"work": map[string]any{"modelSteps": d.Cost.AgentSteps, "plainSteps": d.Cost.FreeSteps}}
	if res.Proposal != nil {
		out["proposal"] = res.Proposal
		out["installed"] = false
		out["next"] = "wfx workflow approve " + res.Proposal.ID
	} else {
		// 3. Verify from the server's own copy that it is installed and what it will fire on.
		var got workflow.Definition
		verify := call("GET", "/api/workflows/"+url.PathEscape(def.Name)+projectQuery(project), nil, &got)
		out["installed"] = verify == nil
		if verify != nil {
			out["verifyError"] = verify.Error()
		} else {
			sched := []map[string]any{}
			for _, e := range got.On.Schedule {
				row := map[string]any{"cron": e.Cron}
				if c, err := workflow.ParseCron(e.Cron); err == nil {
					row["nextUTC"] = c.Next(time.Now()).UTC().Format(time.RFC3339)
				}
				sched = append(sched, row)
			}
			out["schedule"] = sched
			if cron != "" && (len(got.On.Schedule) == 0 || got.On.Schedule[0].Cron != cron) {
				out["ok"] = false
				out["scheduleError"] = "the server's copy does not carry the schedule that was sent"
			}
		}
	}
	if asJSON {
		if err := printJSON(out); err != nil {
			return err
		}
		if out["ok"] != true {
			return fmt.Errorf("published, but the schedule did not stick")
		}
		return nil
	}
	fmt.Printf("dry run: would run (%d step(s) use your model, %d do not)\n", d.Cost.AgentSteps, d.Cost.FreeSteps)
	switch {
	case res.Proposal != nil:
		fmt.Printf("proposed %s — proposal %s (%s); a person approves it, then it is installed:\n  wfx workflow approve %s\n", def.Name, res.Proposal.ID, res.Proposal.Status, res.Proposal.ID)
	case res.Unchanged:
		fmt.Printf("%s is unchanged on the server\n", def.Name)
	default:
		fmt.Printf("installed %s → %s\n", def.Name, res.Path)
	}
	if s, ok := out["schedule"].([]map[string]any); ok {
		for _, row := range s {
			fmt.Printf("schedule   %v  next %v (UTC)\n", row["cron"], or(fmt.Sprint(row["nextUTC"]), "?"))
		}
		if len(s) == 0 {
			fmt.Println("no schedule: run it with  wfx run " + def.Name)
		}
	}
	if e, ok := out["scheduleError"].(string); ok {
		return fmt.Errorf("%s", e)
	}
	return nil
}

func projectQuery(p string) string {
	if p == "" {
		return ""
	}
	return "?project=" + url.QueryEscape(p)
}
