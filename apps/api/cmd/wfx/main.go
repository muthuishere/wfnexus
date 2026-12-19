// Command wfx drives the workflow platform from a terminal.
//
// It is a thin client over the same REST API the UI uses, so anything the CLI
// can do the UI can do and vice versa — there is no second code path and no
// second source of truth.
//
//	wfx workflows                      list workflows
//	wfx workflows show bug-fix         the full harness of every step
//	wfx apply workflows/bug-fix.yaml   validate and install a workflow
//	wfx validate workflows/x.yaml      validate without installing
//	wfx run bug-fix -i title=… -f      start a run and follow it
//	wfx runs                           recent runs
//	wfx show <run>                     a run, step by step
//	wfx logs <run> [-f]                the activity log
//	wfx approve <run> | reject <run> -m … | answer <run> -m …
//	wfx retry <run> [--step id] | cancel <run>
//	wfx registry [skills|tools|providers|classifiers|mcp]
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		if len(args) > 1 && args[1] == "all" {
			usage()
		} else {
			shortUsage()
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "workflows":
		if len(rest) > 1 && rest[0] == "show" {
			return showWorkflow(rest[1])
		}
		return listWorkflows()
	case "workflow":
		return workflowCmd(rest)
	case "apply":
		if len(rest) >= 2 && rest[0] == "--from-run" {
			return applyFromRun(rest[1], flagOf(rest, "--as", ""))
		}
		return apply(rest, true)
	case "validate":
		return apply(rest, false)
	case "judge":
		return cmdJudge(rest)
	case "run":
		return startRun(rest)
	case "runs":
		return listRuns(rest...)
	case "show":
		return showRun(first(rest))
	case "logs":
		return logs(rest)
	case "approve":
		return act(first(rest), "approve", resolveBody(rest, nil))
	case "reject":
		return act(first(rest), "reject", resolveBody(rest, map[string]any{"reason": flagOf(rest, "-m", "rejected")}))
	case "answer":
		return act(first(rest), "answer", resolveBody(rest, map[string]any{"answer": flagOf(rest, "-m", "")}))
	case "retry":
		return act(first(rest), "retry", map[string]any{"stepId": flagOf(rest, "--step", "")})
	case "cancel":
		return act(first(rest), "cancel", nil)
	case "send":
		return sendCmd(rest)
	case "messages":
		return messagesCmd(rest)
	case "channels", "channel":
		return channelsCmd(rest)
	case "registry":
		return registry(first(rest))
	case "skills":
		return skillsCmd(rest)
	case "module", "modules":
		return moduleCmd(rest)
	case "skill":
		return skillCmd(rest)
	case "mcp":
		return mcpCmd(rest)
	case "profile", "profiles":
		return profileCmd(rest)
	case "doctor":
		return doctor()
	case "adapters":
		return adapters()
	case "models":
		return providerModels(rest)
	case "lint":
		return lintCmd(rest)
	case "dryrun":
		return dryRun(rest)
	case "eval":
		return cmdEval(rest)
	case "import":
		return importCmd(rest)
	case "projects", "project":
		return projects(rest)
	case "sources":
		return sources(rest)
	case "workers", "worker":
		return workers(rest)
	case "login":
		return login(rest)
	case "logout":
		return logout(rest)
	case "user", "users":
		return userCmd(rest)
	case "role", "roles":
		return roleCmd(rest)
	case "member", "members":
		return memberCmd(rest)
	case "ui", "open":
		return uiCmd(rest)
	case "context", "contexts":
		return contextCmd(rest)
	case "status":
		return statusCmd(rest)
	case "tunnel":
		return tunnelCmd(rest)
	case "server":
		return serverCmd(rest)
	case "team":
		return teamCmd(rest)
	case "version", "--version", "-v":
		return printVersion(rest)
	case "publish":
		return publish(rest)
	case "pull":
		return pull(rest)
	case "install":
		return installCmd(rest)
	case "env":
		return envCmd(rest)
	case "tool", "tools":
		return toolCmd(rest)
	case "config":
		return configCmd(rest)
	case "sync":
		return syncCmd(rest)
	case "state":
		return stateCmd(rest)
	case "memory":
		return memoryCmd(rest)
	case "expose":
		return exposeCmd(rest)
	case "approvals", "approval":
		return approvals(rest)
	case "results", "result":
		return results(rest)
	case "prices":
		return pricesCmd(rest)
	case "templates", "template":
		return templates(rest)
	case "new":
		return newFromTemplate(rest)
	default:
		// Name the verb and point at help, rather than printing the whole of it.
		// A typo answered with forty lines buries the one line that matters, and
		// `wfx repl` made that obvious: in a session it happens every few
		// minutes. `wfx help` is one keystroke away when it is actually wanted.
		return fmt.Errorf("unknown command %q — `wfx help` lists the verbs", cmd)
	}
}

// shortUsage is the handful of verbs people actually reach for; `wfx help all`
// is every verb.
func shortUsage() {
	fmt.Print(`wfx — run agent workflows over a repository

  wfx projects                     projects, their workflows and run activity
  wfx workflows                    list workflows
  wfx run <workflow> -i k=v -f     start a run and follow it (-v: every tool call)
  wfx runs                         recent runs
  wfx show <run-id>                a run, step by step
  wfx logs <run-id> [-f] [-v]      what a run did
  wfx approve | reject | answer <run-id>   a run waiting on you
  wfx send [--channel c] text      send a message on a channel (default if omitted)
  wfx apply <file.yaml>            install a workflow
  wfx doctor                       what is wired on this machine
  wfx login --url <host>           sign in to a host
  wfx workflow new|validate|dry-run|publish   author a workflow (wfx help all)
  wfx approvals                    runs waiting on you
  wfx results <run-id>             what a run produced
  wfx profile create <name> --install <where>  get a server running and switch to it
  wfx server deploy <host> [--version vX]      install/upgrade a server over ssh (systemd --user, no sudo; auto-rollback)
  wfx server status|rollback <host>            what runs there / go back one release

wfx help all   every command
`)
}

func usage() {
	fmt.Print(`wfx — run agent workflows over a repository

  wfx workflows                    list workflows
  wfx workflows show <name>        every step's harness: skills, tools, team, budget, gates
  wfx workflow proposals [--project p] [--workflow w]  pending workflow changes (git branches/PRs)
  wfx workflow approve <id>        merge a proposal; the project's checkout pulls
  wfx workflow reject <id> --reason "why"  close its PR and delete its branch
  wfx workflow drift [--project p] workflows changed on disk but never committed
  wfx workflow drift --propose <w> [--project p]  open a proposal from that on-disk change
  wfx apply <file.yaml> [--project p]  validate and install a workflow; a git-backed project gets a proposal
  wfx apply --from-run <id>        install the workflow a run authored (validated first)
  wfx validate <file.yaml>         validate only; writes nothing
  wfx run <workflow> -i k=v [-f] [-v]  start a run (-f follows it; -v every tool call)
  wfx runs [--project p] [--workflow w]  recent runs, newest first
  wfx login --url <host>           sign in to a host (prints a code; no browser needed here)
  wfx login --url <host> --user N [--provider ldap-name]  sign in with a password (WFX_PASSWORD, prompt or stdin)
  wfx login --approve <code>       approve a sign-in code shown elsewhere (e.g. the web UI)
  wfx logout [--url <host>]        revoke this host's token and forget it locally
  wfx projects create <name> | use <name>  start a project / remember one for workflow push and publish
  wfx workflow new <name> [--template t | --from "what it should do"]  write a draft: a skeleton, a template, or the closest template to a sentence
  wfx workflow validate <file>     check a draft; writes nothing
  wfx workflow dry-run <file> [-i k=v]  would the draft run here? nothing is saved, no model is called
  wfx workflow push <file> [--project p]  install the file (default: the project chosen by wfx projects use)
  wfx workflow publish <file> [--schedule "every weekday 9am"] [-i k=v] [--project p] [--json]  dry-run gate, install, schedule, verify
  wfx approvals [list] | approve|reject|answer <run-id>  what waits on you, and your reply
  wfx results <run-id> [--step s] [--artifact name] [--json]  what a run produced
  wfx user ls | add NAME --role R | disable NAME | passwd [NAME] | role NAME R   users (admin)
  wfx member add|rm|ls USER --project P | --workflow W [--role R]   scoped roles
  wfx role ls                      the four roles
  wfx ui [--url <host>] [--print] open the web UI signed in (one-time link, 60s)
  wfx profile create <name> --url U [--via ssh://user@host [--key k] [--accept-host-key]]
                                   register a server you can already reach (kubectl-style)
  wfx profile create <name> --install local|ssh://user@host|k8s [--compose|--image] [--version v] [--dry-run]
                                   provision the server (install.sh, docker compose, GHCR image or helm),
                                   register it, log in
  wfx profile ls | use|switch <name> | current | rm <name>   * marks the current one
  wfx context add|use|ls|rm …      the same profiles under their older name, kept as an alias
  wfx status                       current context; for a via context, its tunnel
  wfx tunnel stop [context]        close a context's tunnel now (else 15 min idle)
  wfx team add <name> <pubkey> | remove <name> | list   on the server: who may tunnel in
  wfx publish <file.yaml> --version v  push a workflow and its skills to the host
  wfx publish <file.yaml> --version v --to <git remote>  publish to a git repo instead (no login)
  wfx pull <digest>                materialise a published bundle on the host
  wfx install --skills             install every agent skill into ~/.claude and ~/.agents
  wfx worker install --to local|ssh://user@host|k8s [--image] [--version v] [--dry-run]
                                   put a runner on a machine; then "wfx workers" for its join line
  wfx skill add <name|git-url|path> [--ref r]  agent skills onto the current profile's server; also rm, ls
  wfx mcp add <name> --set command="npx -y pkg" | --set url=U [--env NAME]…  an MCP server; also rm, ls
                                   --env names an env-store key; its value is injected at run time, never stored here
  wfx tool add <name>[@v] [--on worker]   install a tool through the server's carry; also rm, ls
  wfx config put <abs-path> <file> [--on worker] [--to ctx]  place a config file; also get, ls, rm
  wfx config env set K=V | unset K | ls   non-secret env defaults (names only are ever shown)
  wfx config log | rollback <n> | status  carry history, roll back, is carry on
  wfx sync --from <ctx|local:DIR> --to <ctx|local:DIR> [--only files,env] [--dry-run]
                                   move config files and env defaults between places
  wfx version [--json]             which binary this is, and where it came from
  wfx install --list               what this platform ships
  wfx env [--project p]            the platform's env store (values are never shown)
  wfx env set NAME [--plain]       read a value without echoing it, store it encrypted
  wfx state list --workflow        what this workflow remembers between runs
  wfx state set --workflow k v     remember it (also --step, --project, --global)
  wfx state get --step k           one value; empty when never written
  wfx memory show W               memory: MEMORY.md index, notes, dream log (read|write|rm|forget|dream)
  wfx expose hook|mcp <wf>         a token-protected hook URL / MCP endpoint for one workflow (--rotate, --revoke)
  wfx expose mcp --project p       one MCP token for every opted-in workflow of a project
  wfx prices                       what each model costs per 1M tokens (approx until set)
  wfx prices set MODEL IN OUT      set it, e.g. claude-sonnet 3 15; MODEL * is the fallback
  wfx prices rm MODEL              drop it; a built-in family returns to its default
  wfx templates [name]             starting points to copy — the shape, minus your skills
  wfx new <template> --as <name>   copy one into a workflow of your own
  wfx adapters                     agents wfnexus drives over ACP (devin, opencode, codex) and whether each is installed
  wfx models <provider> [--free]   the models an acp provider's agent offers, asked live
  wfx worker stop [id|name]        stop THIS machine's runner and remove it from the pool
  wfx workers                      machines in the pool, and the line that adds another
  wfx workers rm <id>              forget a machine
  wfx workers rotate               new join token; machines already joined keep working
  wfx show <run-id>                a run, step by step
  wfx logs <run-id> [-f] [-v]      the activity log (-v: full transcript)
  wfx approve <run-id> [--as who] approve the step waiting on a human
  wfx reject <run-id> -m "why"     reject it
  wfx answer <run-id> -m "text"    answer an agent's question
  wfx send [--channel c] [--file f | --url u] [--target t] text
                                   send on a channel (the server default if omitted); same path as a send: step
  wfx messages [--channel c] [--run id]  messages received on channels, newest first, with what each did
  wfx channels                     channels, which is the default, inbound or not, allow-list size, last receive error
  wfx channels receive <name>      poll an inbound channel now instead of waiting for its interval
  wfx lint [path...]             validate local workflows; requires >= 5 real steps
  wfx dryrun <workflow> [-i k=v]   would it run here? no model, no repo, no writes
  wfx eval <workflow> --corpus f.yaml --providers a,b [--json]  the portability matrix: same workflow, N backends, pass/tokens/$
  wfx import n8n <file.json|-> [--name <workflow-name>] [--out <file.yaml>] [--apply] [--json]  convert an n8n workflow export into a workflow file (--out - prints it; --force overwrites; --apply installs it)
  wfx judge -q q.yaml --items f.jsonl  calibrated typed questions per item (JEV); bands no|uncertain|yes
  wfx projects                     every project: workflows and run activity
  wfx project add <repo> [--as n] [--category c]  add a repo that has .wfx/workflows/
  wfx project new <name> [--dir path] [--category c]  start an empty project
  wfx project set <name> --category c  what kind of work it does (wfx project categories)
  wfx project rm <name>            forget one (the clone stays on disk)
  wfx sources [forget <name>]      where workflows are loaded from
  wfx doctor                       what is wired: default model, providers, classifiers, skills
  wfx retry <run-id> [--step id]   re-run from a step
  wfx cancel <run-id>
  wfx registry [skills|tools|providers|classifiers|mcp]
  wfx skills import <git-url> [--ref r] [--path skills/] [--name n]  import a git repo of skills; r is a branch, tag or commit (--branch = --ref)
  wfx module ls | install <git-url> [--ref r] | sync <source> | config <module>   modules: task + module.yaml from the registry (ADR 0028)
  wfx skills sources               skill sources: url, ref, commit, skill count and names
  wfx skills ref <source> <ref>    switch a source to another branch, tag or commit (alias: branch)
  wfx skills refresh <source>      pull a branch source again; a tag or commit is pinned
  wfx skills remove <source>       unload its skills and delete the checkout
  wfx skills show <source>         a source's skills

The API is --url, then $WFX_API, then the current context, then
http://127.0.0.1:8090. Contexts live in ~/.config/wfx/contexts.json (0600).
Add --json to any listing for machine-readable output.
`)
}

// ---- transport -------------------------------------------------------------

// base is the host a command talks to. WFX_API is kept as a tier above the
// contexts file, so every existing script keeps working unchanged; see
// resolveContext for the full order.
func base() string {
	r, err := resolveContext("")
	if err != nil {
		// A contexts file that cannot be read is reported by the command that
		// needs a credential, not by every URL we build.
		if v := os.Getenv("WFX_API"); v != "" {
			return strings.TrimRight(v, "/")
		}
		return "http://127.0.0.1:8090"
	}
	return r.url
}

func call(method, path string, body any, out any) error {
	target, err := resolveContext("")
	if err != nil {
		return err
	}
	return callWith(target, method, path, body, out)
}

// callWith is the one transport. The only thing identity adds to it is the
// Authorization header: a resolved context with a token presents it, and the
// tokenless WFX_API path sends none, which is exactly right against a loopback
// server that has no authentication to satisfy.
func callWith(target resolved, method, path string, body any, out any) error {
	raw, err := rawWith(target, method, path, body)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// apiError is a 4xx/5xx answer. The status is kept so a caller can tell "not
// signed in" from "refused" without matching on text.
type apiError struct {
	Status int
	Msg    string
	// Hint is what to do next; shown after the message.
	Hint string
}

func (e *apiError) Error() string {
	if e.Hint != "" {
		return e.Msg + " — " + e.Hint
	}
	return e.Msg
}

// signInHint is what a 401 means for this target: no credential at all, or one
// the server no longer accepts (expired, or signed out elsewhere).
func signInHint(target resolved) string {
	login := "run `wfx login --url " + target.url + "`"
	if target.token == "" {
		return "not signed in to " + target.name + ": " + login
	}
	return "the sign-in for " + target.name + " was rejected (expired or signed out): " + login
}

// rawWith is the transport under callWith: the answer's body, or an error.
func rawWith(target resolved, method, path string, body any) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, target.url+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// The CHANNEL a state change arrived through, recorded beside the actor so
	// an audit can tell a CLI approval from one made in the UI (ADR 0021).
	req.Header.Set("X-WFX-Via", "cli")
	if target.token != "" {
		req.Header.Set("Authorization", "Bearer "+target.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s — is the API running? (%s)", err, target.url)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		e := &apiError{Status: res.StatusCode}
		var m struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Error != "" {
			e.Msg = m.Error
		} else {
			e.Msg = fmt.Sprintf("%s: %s", res.Status, strings.TrimSpace(string(raw)))
		}
		if res.StatusCode == http.StatusUnauthorized {
			e.Hint = signInHint(target)
		}
		return nil, e
	}
	return raw, nil
}

// ---- workflows -------------------------------------------------------------

type step struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Skills      []string `json:"skills"`
	Tools       []string `json:"tools"`
	MCP         []string `json:"mcp"`
	Needs       []string `json:"needs"`
	Provider    string   `json:"provider"`
	Classifier  string   `json:"classifier"`
	RequiresApp bool     `json:"requiresApproval"`
	AskHuman    bool     `json:"askHuman"`
	Team        []struct {
		ID   string `json:"id"`
		Does string `json:"does"`
	} `json:"team"`
	Guardrails []struct {
		Deny   string `json:"deny"`
		Reason string `json:"reason"`
	} `json:"guardrails"`
	Decide *struct {
		Questions map[string]any `json:"questions"`
	} `json:"decide"`
	OutputSchema map[string]any `json:"outputSchema"`
}

type wf struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	MaxParallel int    `json:"maxParallel"`
	Steps       []step `json:"steps"`
	Path        string `json:"path"`
	On          struct {
		Schedule []workflow.Schedule `json:"schedule"`
	} `json:"on"`
}

// scheduleLines is what a server will fire this workflow on, with the next
// time each entry fires: "is it scheduled" answered from the server's own copy,
// not from the file on your disk. Cron is UTC by definition (triggers.go).
func scheduleLines(s []workflow.Schedule, now time.Time) []string {
	var out []string
	for _, e := range s {
		c, err := workflow.ParseCron(e.Cron)
		if err != nil {
			out = append(out, fmt.Sprintf("schedule   %s  (invalid: %v)", e.Cron, err))
			continue
		}
		next := c.Next(now.UTC())
		out = append(out, fmt.Sprintf("schedule   %s  next %s", e.Cron, next.Format("Mon 2006-01-02 15:04 UTC")))
	}
	return out
}

func listWorkflows() error {
	var out []wf
	if err := call("GET", "/api/workflows", nil, &out); err != nil {
		return err
	}
	if len(out) == 0 {
		fmt.Println("no workflows — add one under workflows/ or `wfx apply <file>`")
		return nil
	}
	for _, w := range out {
		mode := "sequential"
		for _, s := range w.Steps {
			if len(s.Needs) > 0 {
				mode = fmt.Sprintf("parallel (max %d)", w.MaxParallel)
				break
			}
		}
		fmt.Printf("%-16s %d steps  %-20s %s\n", w.Name, len(w.Steps), mode, firstLine(w.Description))
	}
	printBroken()
	return nil
}

// printBroken lists the workflows that did not load. One broken file no longer
// unloads its whole project, so it must be shown somewhere it will be seen —
// a schedule that quietly stopped is the failure this exists to prevent.
func printBroken() {
	var d struct {
		Skipped []struct {
			Source   string `json:"source"`
			Workflow string `json:"workflow"`
			Location string `json:"location"`
			Reason   string `json:"reason"`
		} `json:"skipped"`
	}
	if err := call("GET", "/api/sources", nil, &d); err != nil {
		return
	}
	for _, s := range d.Skipped {
		name := s.Workflow
		if name == "" {
			name = s.Location
		}
		fmt.Printf("BROKEN %s/%s  %s\n", s.Source, name, firstLine(s.Reason))
	}
}

func showWorkflow(name string) error {
	var w wf
	if err := call("GET", "/api/workflows/"+url.PathEscape(name), nil, &w); err != nil {
		return err
	}
	fmt.Printf("%s — %s\n%s\n", w.Name, firstLine(w.Description), w.Path)
	for _, l := range scheduleLines(w.On.Schedule, time.Now()) {
		fmt.Println(l)
	}
	fmt.Println()
	for i, s := range w.Steps {
		marks := []string{}
		if s.RequiresApp {
			marks = append(marks, "approval gate")
		}
		if s.AskHuman {
			marks = append(marks, "may ask a human")
		}
		if s.Decide != nil {
			marks = append(marks, fmt.Sprintf("judge (%d questions)", len(s.Decide.Questions)))
		}
		suffix := ""
		if len(marks) > 0 {
			suffix = "  [" + strings.Join(marks, ", ") + "]"
		}
		fmt.Printf("%d. %s%s\n", i+1, or(s.Name, s.ID), suffix)
		if len(s.Needs) > 0 {
			fmt.Printf("     needs      %s\n", strings.Join(s.Needs, ", "))
		}
		line("skills", s.Skills)
		line("tools", s.Tools)
		line("mcp", s.MCP)
		if s.Provider != "" {
			fmt.Printf("     provider   %s\n", s.Provider)
		}
		if s.Classifier != "" {
			fmt.Printf("     classifier %s\n", s.Classifier)
		}
		for _, m := range s.Team {
			fmt.Printf("     sub-agent  %s — %s\n", m.ID, firstLine(m.Does))
		}
		for _, g := range s.Guardrails {
			fmt.Printf("     denies     %-12s %s\n", g.Deny, firstLine(g.Reason))
		}
		if req, ok := s.OutputSchema["required"].([]any); ok && len(req) > 0 {
			fmt.Printf("     must emit  %s\n", strings.Join(toStrings(req), ", "))
		}
		fmt.Println()
	}
	return nil
}

func line(label string, vs []string) {
	if len(vs) > 0 {
		fmt.Printf("     %-10s %s\n", label, strings.Join(vs, ", "))
	}
}

// apply validates a YAML workflow and, when install is true, installs it.
func apply(args []string, install bool) error {
	path := first(args)
	if path == "" {
		return fmt.Errorf("usage: wfx %s <file.yaml>", map[bool]string{true: "apply", false: "validate"}[install])
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// Decode through the REAL definition type rather than a generic map: the
	// YAML keys are snake_case and the API speaks the JSON names, so a map
	// round trip silently drops every multi-word field (output_schema,
	// requires_approval, max_turns…). Going through the struct means the two
	// spellings are the same field by construction.
	// Strict: a key the definition does not have (`runs_on:` for `runs-on:`)
	// is an error naming its line, not a field silently dropped.
	dp, err := workflow.DecodeYAMLStrict(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	def := *dp
	// A folder-form workflow is the YAML AND the files beside it: sending only
	// the YAML saved a workflow whose scripts were gone.
	if base := filepath.Base(path); base == workflow.DefinitionFile || base == "workflow.yml" {
		_, files, err := workflow.ReadWorkflowDir(filepath.Dir(path))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		def.Files = files
	}
	name := def.Name
	if name == "" {
		return fmt.Errorf("%s: the workflow needs a name", path)
	}
	if !install {
		// The shape is checked HERE, with the same code the engine loader
		// runs (workflow.Check), so `wfx validate` agrees with what the server
		// will load even when the server it talks to is an older build. Only
		// what this machine cannot know — which skills, providers, tools and
		// classifiers the server holds — is left to the server below.
		local, err := workflow.DecodeYAMLStrict(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		local.Files = def.Files
		if err := workflow.Check(local, localCatalog(path)); err != nil {
			return err
		}
		var res struct {
			Valid bool   `json:"valid"`
			Error string `json:"error"`
		}
		if err := call("POST", "/api/workflows/validate", map[string]any{"definition": def}, &res); err != nil {
			return err
		}
		if !res.Valid {
			// The shape already passed here, so this is the server's catalog
			// (or an older server's rules) speaking — say whose verdict it is.
			return fmt.Errorf("the server rejected it: %s", res.Error)
		}
		fmt.Printf("%s is valid\n", name)
		return nil
	}
	// --project saves into that project. A git-backed project answers with a
	// PROPOSAL (a branch and a commit, a PR when the repo has a remote)
	// instead of a write, and that is what gets printed: saying "installed"
	// for a change still waiting on review would be the one lie this verb
	// must not tell.
	var res struct {
		Path      string `json:"path"`
		Unchanged bool   `json:"unchanged"`
		Proposal  *struct {
			ID            string   `json:"id"`
			Project       string   `json:"project"`
			Kind          string   `json:"kind"`
			Branch        string   `json:"branch"`
			PRURL         string   `json:"prUrl"`
			ReviewVerdict string   `json:"reviewVerdict"`
			ReviewScore   *float64 `json:"reviewScore"`
			Status        string   `json:"status"`
		} `json:"proposal"`
	}
	savePath := "/api/workflows/" + url.PathEscape(name)
	if p := flagOf(args, "--project", ""); p != "" {
		savePath += "?project=" + url.QueryEscape(p)
	}
	if err := call("PUT", savePath, map[string]any{"definition": def}, &res); err != nil {
		return err
	}
	switch {
	case res.Proposal != nil:
		p := res.Proposal
		fmt.Printf("proposed %s %s in %s — proposal %s on branch %s (%s)\n", p.Kind, name, p.Project, p.ID, p.Branch, p.Status)
		if p.PRURL != "" {
			fmt.Printf("  pull request %s\n", p.PRURL)
		}
		if p.ReviewVerdict != "" && p.ReviewVerdict != "unreviewed" {
			score := ""
			if p.ReviewScore != nil {
				score = fmt.Sprintf(" (%.2f)", *p.ReviewScore)
			}
			fmt.Printf("  classifier review: %s%s\n", p.ReviewVerdict, score)
		}
		if p.Status == "pending" {
			fmt.Printf("  approve: wfx workflow approve %s\n", p.ID)
		}
	case res.Unchanged:
		fmt.Printf("%s is unchanged — nothing to propose\n", name)
	default:
		fmt.Printf("installed %s → %s\n", name, res.Path)
	}
	return nil
}

// ---- runs ------------------------------------------------------------------

type runRow struct {
	ID          string         `json:"id"`
	Project     string         `json:"project"`
	Workflow    string         `json:"workflow"`
	Status      string         `json:"status"`
	CurrentStep string         `json:"currentStep"`
	Error       string         `json:"error"`
	Input       map[string]any `json:"input"`
	CreatedAt   time.Time      `json:"createdAt"`
}

// inputsFrom parses repeated `-i key=value`, shared by `run` and `dryrun` so
// the two cannot drift in how they read a command line.
func inputsFrom(args []string) (map[string]any, error) {
	input := map[string]any{}
	for i := 0; i < len(args); i++ {
		if (args[i] == "-i" || args[i] == "--input") && i+1 < len(args) {
			k, v, ok := strings.Cut(args[i+1], "=")
			if !ok {
				return nil, fmt.Errorf("input must be key=value, got %q", args[i+1])
			}
			input[k] = v
			i++
		}
	}
	return input, nil
}

// typedInputs converts `-i key=value` strings to the type the workflow's
// input_schema declares. A shell has only strings, and the server — rightly —
// validates types, so without this no workflow with an integer or boolean
// input could be started from the command line at all.
func typedInputs(workflow string, in map[string]any) (map[string]any, error) {
	var def struct {
		InputSchema struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		} `json:"inputSchema"`
	}
	if err := call("GET", "/api/workflows/"+url.PathEscape(workflow), nil, &def); err != nil {
		return in, nil // the run request will report a missing workflow itself
	}
	out := map[string]any{}
	for k, v := range in {
		s, _ := v.(string)
		typ := ""
		if p, ok := def.InputSchema.Properties[k]; ok {
			switch t := p.Type.(type) {
			case string:
				typ = t
			case []any:
				for _, x := range t {
					if xs, _ := x.(string); xs != "" && xs != "null" {
						typ = xs
						break
					}
				}
			}
		}
		switch typ {
		case "integer":
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("input %s wants an integer, got %q", k, s)
			}
			out[k] = n
		case "number":
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, fmt.Errorf("input %s wants a number, got %q", k, s)
			}
			out[k] = f
		case "boolean":
			b, err := strconv.ParseBool(s)
			if err != nil {
				return nil, fmt.Errorf("input %s wants true or false, got %q", k, s)
			}
			out[k] = b
		case "array", "object":
			var j any
			if err := json.Unmarshal([]byte(s), &j); err != nil {
				return nil, fmt.Errorf("input %s wants JSON (%s), got %q", k, typ, s)
			}
			out[k] = j
		default:
			out[k] = v
		}
	}
	return out, nil
}

func startRun(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wfx run <workflow> -i key=value [-f] [--force]")
	}
	name := args[0]
	input, err := inputsFrom(args[1:])
	if err != nil {
		return err
	}
	if input, err = typedInputs(name, input); err != nil {
		return err
	}
	// POST answers with the same envelope as GET /api/runs/{id}: the run under
	// `run`, not flat.
	var created struct {
		Run runRow `json:"run"`
	}
	path := "/api/workflows/" + url.PathEscape(name) + "/runs"
	if has(args, "--force") {
		path += "?force=1" // past the workflow's `concurrency:`
	}
	if err := call("POST", path, input, &created); err != nil {
		return err
	}
	r := created.Run
	fmt.Printf("run %s started (%s)\n", r.ID, name)
	if has(args, "-f") || has(args, "--follow") {
		return follow(r.ID, false, verbose(args))
	}
	fmt.Printf("follow it with:  wfx logs %s -f\n", r.ID)
	return nil
}

func listRuns(args ...string) error {
	// Narrowed by project and workflow, the two axes of project → workflow →
	// runs. A flat global list stops meaning anything with a second repository.
	q := url.Values{}
	if p := flagOf(args, "--project", ""); p != "" {
		q.Set("project", p)
	}
	if w := flagOf(args, "--workflow", ""); w != "" {
		q.Set("workflow", w)
	}
	path := "/api/runs"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var rows []runRow
	if err := call("GET", path, nil, &rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Println("no runs yet")
		return nil
	}
	fmt.Printf("%-36s %-12s %-14s %-16s %-12s %s\n", "RUN", "PROJECT", "WORKFLOW", "STATUS", "STEP", "WHAT")
	for _, r := range rows {
		title, _ := r.Input["title"].(string)
		if title == "" {
			title = r.ID[:8]
		}
		fmt.Printf("%-36s %-12s %-14s %-16s %-12s %s\n",
			r.ID, r.Project, r.Workflow, r.Status, r.CurrentStep, firstLine(title))
	}
	return nil
}

func showRun(id string) error {
	if id == "" {
		return fmt.Errorf("usage: wfx show <run-id>")
	}
	var d struct {
		Run   runRow `json:"run"`
		Steps []struct {
			StepID   string `json:"stepId"`
			Status   string `json:"status"`
			Turns    int    `json:"turns"`
			Attempts int    `json:"attempts"`
			Error    string `json:"error"`
			Output   any    `json:"output"`
		} `json:"steps"`
		Artifacts []struct {
			StepID string `json:"stepId"`
			Name   string `json:"name"`
			Size   int64  `json:"sizeBytes"`
		} `json:"artifacts"`
	}
	if err := call("GET", "/api/runs/"+id, nil, &d); err != nil {
		return err
	}
	fmt.Printf("%s  %s  [%s]\n", d.Run.ID, d.Run.Workflow, d.Run.Status)
	if d.Run.Error != "" {
		fmt.Printf("  %s\n", d.Run.Error)
	}
	fmt.Println()
	for _, s := range d.Steps {
		mark := map[string]string{"done": "✓", "failed": "✗", "running": "▸", "skipped": "–"}[s.Status]
		if mark == "" {
			mark = "·"
		}
		fmt.Printf(" %s %-16s %-18s turns=%-3d %s\n", mark, s.StepID, s.Status, s.Turns, firstLine(s.Error))
		if o, ok := s.Output.(map[string]any); ok {
			if c, ok := o["confidence"].(float64); ok {
				why, _ := o["why"].(string)
				fmt.Printf("     confidence %.2f  %s\n", c, firstLine(why))
			}
		}
	}
	if len(d.Artifacts) > 0 {
		fmt.Println("\nartifacts:")
		for _, a := range d.Artifacts {
			fmt.Printf("  %s/%s  %.1f KB\n", a.StepID, a.Name, float64(a.Size)/1024)
		}
	}
	switch d.Run.Status {
	case "awaiting_approval":
		fmt.Printf("\nwaiting for you:  wfx approve %s   (or reject -m \"why\")\n", id)
	case "needs_input":
		fmt.Printf("\nwaiting for you:  wfx answer %s -m \"…\"\n", id)
	}
	return nil
}

func logs(args []string) error {
	id := first(args)
	if id == "" {
		return fmt.Errorf("usage: wfx logs <run-id> [-f]")
	}
	if has(args, "-f") || has(args, "--follow") {
		return follow(id, false, verbose(args))
	}
	return follow(id, true, verbose(args)) // what happened so far, then exit — even while the run is still going
}

// follow streams the run's activity. The SSE endpoint replays everything that
// already happened before live events, so a late follower sees the whole run.
//
// By default it prints the quiet view (quiet.go); verbose prints every event.
func follow(id string, once, verbose bool) error {
	q := "?after=0"
	if once {
		q += "&once=1"
	}
	// Through the resolved context, with its credential: a bare GET was a 401
	// on every authenticated server, and the empty body read as "no activity"
	// with exit 0, so `wfx logs` and `wfx run -f` showed nothing at all.
	target, err := resolveContext("")
	if err != nil {
		return err
	}
	req, err := http.NewRequest("GET", target.url+"/api/runs/"+url.PathEscape(id)+"/events"+q, nil)
	if err != nil {
		return err
	}
	if target.token != "" {
		req.Header.Set("Authorization", "Bearer "+target.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		raw, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(raw)))
	}
	view := &quietView{runID: id, base: target.url, lookup: runStepLookup(id)}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, 1024*1024), 8*1024*1024)
	for sc.Scan() {
		payload, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev struct {
			StepID  string         `json:"stepId"`
			Kind    string         `json:"kind"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if verbose {
			if s := render(ev.StepID, ev.Kind, ev.Payload); s != "" {
				fmt.Println(s)
			}
		} else {
			for _, l := range view.line(ev.StepID, ev.Kind, ev.Payload) {
				fmt.Println(l)
			}
		}
		// Following, the first terminal status ends it. Reading the whole
		// history (once), keep going: a retried run has events after its
		// first failure, and stopping there hid the retry entirely.
		if ev.Kind == "run.status" && !once {
			switch ev.Payload["status"] {
			case "done", "failed", "cancelled", "awaiting_approval", "needs_input":
				return nil
			}
		}
	}
	return sc.Err()
}

func render(stepID, kind string, p map[string]any) string {
	at := fmt.Sprintf("%-14s", stepID)
	str := func(k string) string { s, _ := p[k].(string); return s }
	switch kind {
	case "run.status":
		return fmt.Sprintf("%s run → %s %s", at, str("status"), str("error"))
	case "step.status":
		return fmt.Sprintf("%s step → %s %s", at, str("status"), str("error"))
	case "tool_call":
		args, _ := json.Marshal(p["args"])
		return fmt.Sprintf("%s → %s %s", at, str("name"), clip(string(args), 140))
	case "tool_result":
		flag := ""
		if b, _ := p["isError"].(bool); b {
			flag = " (error)"
		}
		return fmt.Sprintf("%s ← %s%s %s", at, str("name"), flag, clip(str("output"), 200))
	case "llm":
		if t := str("text"); t != "" {
			return fmt.Sprintf("%s   %s", at, clip(t, 300))
		}
	case "decision":
		raw, _ := json.Marshal(p["answers"])
		return fmt.Sprintf("%s judge %s", at, clip(string(raw), 200))
	case "log", "error":
		return fmt.Sprintf("%s   %s", at, clip(str("text"), 300))
	case "artifact":
		return fmt.Sprintf("%s artifact %s", at, str("name"))
	}
	return ""
}

// actorOf is WHO is resolving the pause (ADR 0021): `--as someone`, or this
// machine's user. It is a claim, not an authenticated identity — there is no
// auth yet — but it is recorded, which is the whole point.
func actorOf(args []string) string {
	id, _ := actorClaim(args)
	return id
}

// actorClaim is WHO is resolving the pause (ADR 0021), and whether anybody
// actually said so.
//
// The fallback to `$USER@hostname` is right for a person at their own terminal
// and wrong for an agent running the same command on that person's machine: the
// approval is then recorded against a human who never saw it. So the guess is
// still made — it is usually correct and demanding `--as` every time would be
// noise — but it is REPORTED as a guess, and the server records it as one.
func actorClaim(args []string) (id string, inferred bool) {
	if a := flagOf(args, "--as", ""); a != "" {
		return a, false
	}
	if u := os.Getenv("USER"); u != "" {
		return u + "@" + hostName(), true
	}
	return "unknown", true
}

// resolveBody is the body every resolve verb sends: the caller's own fields plus
// the actor claim and whether a person asserted it. One place, so a new verb
// cannot forget the second half and silently record a guess as a decision.
func resolveBody(args []string, extra map[string]any) map[string]any {
	id, inferred := actorClaim(args)
	body := map[string]any{"actor": id, "actorInferred": inferred}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func hostName() string {
	h, err := os.Hostname()
	if err != nil {
		return "localhost"
	}
	return h
}

func act(id, verb string, body map[string]any) error {
	if id == "" {
		return fmt.Errorf("usage: wfx %s <run-id>", verb)
	}
	if body == nil {
		body = map[string]any{}
	}
	if err := call("POST", "/api/runs/"+id+"/"+verb, body, nil); err != nil {
		return err
	}
	fmt.Printf("%s ok\n", verb)
	return nil
}

// ---- registries ------------------------------------------------------------

// doctor prints what is actually wired on this machine, as opposed to what the
// registries declare. Every entry is a name (ADR 0011), and a name resolves
// against this machine: an env var that may not be set, a CLI that may not be
// installed. That used to be discoverable only by starting a run.
//
// It prints the NAME of a key variable and whether it is set. Never a value.
// projects is the top of the hierarchy: project → workflow → runs, the same
// shape GitHub Actions has. A run belongs to the repository it acted on, and
// "which repo was that" is the first question anyone asks about a run.
func projects(args []string) error {
	switch {
	case len(args) >= 2 && (args[0] == "add" || args[0] == "import"):
		return addProject(args[1:], false)
	case len(args) >= 2 && (args[0] == "new" || args[0] == "create"):
		return addProject(args[1:], true)
	case len(args) >= 1 && (args[0] == "use" || args[0] == "current"):
		return projectUse(args[1:])
	case len(args) >= 2 && args[0] == "set":
		cat := flagOf(args, "--category", "\x00")
		if cat == "\x00" {
			return fmt.Errorf("usage: wfx project set <name> --category <id>   (wfx project categories)")
		}
		var p struct{ Name, Category string }
		if err := call("PATCH", "/api/projects/"+url.PathEscape(args[1]), map[string]any{"category": cat}, &p); err != nil {
			return err
		}
		fmt.Printf("%s: category %s\n", p.Name, orDash(p.Category))
		return nil
	case len(args) >= 1 && args[0] == "categories":
		var cats []struct{ ID, Label, Description string }
		if err := call("GET", "/api/categories", nil, &cats); err != nil {
			return err
		}
		for _, c := range cats {
			fmt.Printf("%-15s %-28s %s\n", c.ID, c.Label, c.Description)
		}
		return nil
	case len(args) >= 2 && (args[0] == "rm" || args[0] == "remove" || args[0] == "forget"):
		if err := call("DELETE", "/api/projects/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		fmt.Printf("forgot %s (the clone is left on disk)\n", args[1])
		return nil
	}

	var list []struct {
		Name, Dir, Repo, URL, LastRun, LastRunAt, Category string
		Local                                              bool
		Workflows                                          []string
		Runs                                               int
		Problems                                           []struct{ Location, Reason string }
	}
	if err := call("GET", "/api/projects", nil, &list); err != nil {
		return err
	}
	fmt.Printf("%-16s %-15s %-9s %-6s %-12s %s\n", "PROJECT", "CATEGORY", "WORKFLOWS", "RUNS", "LAST RUN", "WHERE")
	for _, p := range list {
		where := p.Repo
		if p.URL != "" {
			where = p.URL
		}
		if p.Local {
			where = p.Dir + "  (this platform's own)"
		}
		last := p.LastRun
		if last == "" {
			last = "—"
		}
		fmt.Printf("%-16s %-15s %-9d %-6d %-12s %s\n", p.Name, orDash(p.Category), len(p.Workflows), p.Runs, last, where)
		for _, pr := range p.Problems {
			fmt.Printf("  ✗ %s: %s\n", pr.Location, pr.Reason)
		}
	}
	return nil
}

// dryRun answers "would this actually work here?" before anything is spent.
// Validation asks whether the FILE is well formed; this asks whether THIS
// MACHINE can run it, which is the question almost every real failure turned
// out to be.
func dryRun(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wfx dryrun <workflow> [-i key=value]")
	}
	input, err := inputsFrom(args[1:])
	if err != nil {
		return err
	}
	var d struct {
		Workflow string
		OK       bool
		Shape    string
		Waves    [][]string
		Steps    []struct {
			ID, Kind, Provider, Model, Shell, Prompt, RunsOn string
			Skills, Tools                                    []string
			MaxTurns, Wave, Workers                          int
		}
		Problems []struct {
			Step, Field, Message string
			Fatal                bool
		}
		Cost struct {
			MaxTurns, MaxWallSec, AgentSteps, FreeSteps int
			MaxToolCalls                                int64
		}
	}
	if err := call("POST", "/api/workflows/"+url.PathEscape(args[0])+"/dryrun", input, &d); err != nil {
		return err
	}

	fmt.Printf("%s — %s, %d steps\n\n", d.Workflow, d.Shape, len(d.Steps))
	for i, wave := range d.Waves {
		lead := fmt.Sprintf("wave %d", i+1)
		if len(wave) > 1 {
			lead += fmt.Sprintf(" (%d at once)", len(wave))
		}
		fmt.Printf("%-16s %s\n", lead, strings.Join(wave, ", "))
	}

	fmt.Printf("\n%-16s %-7s %-28s %s\n", "STEP", "KIND", "RUNS ON", "BUDGET")
	for _, s := range d.Steps {
		on := s.Model
		if s.Kind == "run" {
			// Where it runs is the label when it is placed on a machine, and
			// the interpreter when it runs here. Both answer the same question.
			on = s.Shell
			if s.RunsOn != "" {
				on = s.RunsOn + " (" + plural(s.Workers, "machine") + ")"
			}
		}
		budget := "—"
		if s.MaxTurns > 0 {
			budget = fmt.Sprintf("%d turns", s.MaxTurns)
		}
		fmt.Printf("%-16s %-7s %-28s %s\n", s.ID, s.Kind, on, budget)
	}

	fmt.Printf("\nceiling: %d model turns across %d agent step(s)", d.Cost.MaxTurns, d.Cost.AgentSteps)
	if d.Cost.FreeSteps > 0 {
		fmt.Printf("; %d step(s) call no model", d.Cost.FreeSteps)
	}
	fmt.Println()

	if len(d.Problems) > 0 {
		fmt.Printf("\n%d problem(s):\n", len(d.Problems))
		for _, p := range d.Problems {
			mark, where := "warning", p.Step
			if p.Fatal {
				mark = "FATAL  "
			}
			if where != "" && p.Field != "" {
				where += "." + p.Field
			}
			fmt.Printf("  %s %-22s %s\n", mark, where, p.Message)
		}
	}
	if !d.OK {
		return fmt.Errorf("this workflow would not run here")
	}
	fmt.Println("\nwould run.")
	return nil
}

// importRepo registers a repository as a workflow source. A workflow lives in
// the repository it acts on — the same arrangement as .github/workflows — so
// this is how one arrives from outside.
// addProject ADDS a repository that already has workflows (create=false), or
// STARTS a new, empty project (create=true: a fresh folder, or --dir, an
// existing checkout given .wfx/workflows/). --category files it under the kind
// of work it does, so it is offered that category's templates first.
func addProject(args []string, create bool) error {
	body := map[string]any{
		"name":     flagOf(args, "--as", ""),
		"branch":   flagOf(args, "--branch", ""),
		"category": flagOf(args, "--category", ""),
		"create":   create,
	}
	if create {
		body["name"] = args[0]
		body["repo"] = flagOf(args, "--dir", "")
	} else {
		body["repo"] = args[0]
	}
	var p struct{ Name, Dir, Category string }
	if err := call("POST", "/api/projects", body, &p); err != nil {
		return err
	}
	verb := "added"
	if create {
		verb = "created"
	}
	fmt.Printf("%s %s (%s) at %s\n", verb, p.Name, orDash(p.Category), p.Dir)
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func importRepo(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wfx import <repo-url-or-path> [--as name] [--branch b]")
	}
	body := map[string]any{
		"repo":   args[0],
		"name":   flagOf(args, "--as", ""),
		"branch": flagOf(args, "--branch", ""),
	}
	var src struct{ Name, Dir, Repo, URL string }
	if err := call("POST", "/api/sources", body, &src); err != nil {
		return err
	}
	fmt.Printf("imported %s from %s\n", src.Name, src.Dir)
	return listWorkflows()
}

func sources(args []string) error {
	if len(args) >= 2 && args[0] == "forget" {
		if err := call("DELETE", "/api/sources/"+args[1], nil, nil); err != nil {
			return err
		}
		fmt.Printf("forgot %s (the clone is left on disk)\n", args[1])
		return nil
	}
	var d struct {
		Sources []struct{ Name, Dir, Repo, URL string }
		Skipped []struct{ Source, Location, Reason string }
	}
	if err := call("GET", "/api/sources", nil, &d); err != nil {
		return err
	}
	for _, s := range d.Sources {
		where := s.Dir
		if s.URL != "" {
			where = s.URL + "  → " + s.Dir
		}
		fmt.Printf("%-16s %s\n", s.Name, where)
	}
	for _, sk := range d.Skipped {
		fmt.Printf("  ✗ %s: %s\n", sk.Location, sk.Reason)
	}
	return nil
}

// applyFromRun installs a workflow that `author-workflow` produced.
//
// It exists because an agent's own account of having checked its work is not
// evidence. A live authoring run reported `dry_run_clean: true` and submitted a
// definition that the loader refused — not because the dry run was wrong, but
// because the definition submitted was not the one last dry-run. The platform
// therefore re-checks here, against the same validation every saved workflow
// passes, and the agent's boolean is treated as a claim rather than a fact.
func applyFromRun(runID, as string) error {
	var d struct {
		Steps []struct {
			StepID string         `json:"stepId"`
			Output map[string]any `json:"output"`
		} `json:"steps"`
	}
	if err := call("GET", "/api/runs/"+runID, nil, &d); err != nil {
		return err
	}
	var def map[string]any
	for _, s := range d.Steps {
		if v, ok := s.Output["definition"].(map[string]any); ok {
			def = v
		}
	}
	if def == nil {
		return fmt.Errorf("run %s produced no `definition` — is it an author-workflow run, and did it finish?", runID)
	}
	name, _ := def["name"].(string)
	if as != "" {
		name, def["name"] = as, as
	}
	if name == "" {
		return fmt.Errorf("the definition has no name; pass --as <name>")
	}

	// Checked BEFORE saving, and the result is reported whether or not it
	// passes — the point is that this verdict comes from the platform.
	var dry struct {
		OK       bool
		Problems []struct {
			Step, Field, Message string
			Fatal                bool
		}
	}
	if err := call("POST", "/api/dryrun", map[string]any{"definition": def}, &dry); err != nil {
		return err
	}
	if !dry.OK {
		fmt.Printf("%s was NOT installed — the dry run found:\n", name)
		for _, p := range dry.Problems {
			if p.Fatal {
				fmt.Printf("  FATAL %s %s: %s\n", p.Step, p.Field, p.Message)
			}
		}
		return fmt.Errorf("fix the workflow, or re-run author-workflow saying what to change")
	}

	var saved struct{ Path string }
	if err := call("PUT", "/api/workflows/"+url.PathEscape(name), map[string]any{"definition": def}, &saved); err != nil {
		return err
	}
	fmt.Printf("installed %s → %s\n", name, saved.Path)
	fmt.Printf("dry run clean. try it with:  wfx dryrun %s\n", name)
	return nil
}

func doctor() error {
	var d struct {
		Default struct {
			Model, BaseURL, Style, APIKeyEnv, Provider string
			KeySet                                     bool
			Auto                                       bool `json:"auto"`
		} `json:"default"`
		Providers   []doctorEntry `json:"providers"`
		Classifiers []doctorEntry `json:"classifiers"`
		Skills      doctorCount   `json:"skills"`
		Mcp         doctorCount   `json:"mcp"`
		Workflows   doctorCount   `json:"workflows"`
		Models      []string      `json:"models"`
		Shell       struct {
			OS, Arch, Using, Path, Problem string
			Available                      []string
		} `json:"shell"`
		Carry   bool `json:"carry"`
		Browser struct {
			Path, Error string
			Profiles    []struct {
				Name, Command, Folder, Proxy, Problem string
				Default, Usable                       bool
				ReadActions                           []string
			}
		} `json:"browser"`
		Problems []string `json:"problems"`
		Probe    *struct {
			Provider, Model, Reply, Error string
			OK                            bool
			Ms                            int64
		} `json:"probe"`
	}
	if err := call("GET", "/api/doctor?probe=1", nil, &d); err != nil {
		return err
	}
	if p := d.Probe; p != nil {
		// One real call, not a PATH lookup: the line that says whether a
		// step on the default would get past turn one.
		if p.OK {
			fmt.Printf("default call     ✓ %s/%s answered in %dms: %q\n", p.Provider, p.Model, p.Ms, p.Reply)
		} else {
			fmt.Printf("default call     FAIL %s/%s (%dms): %s\n", p.Provider, p.Model, p.Ms, p.Error)
		}
	}

	if d.Default.Provider != "" && d.Default.Auto {
		fmt.Printf("default provider %s  (auto-detected agent CLI: claude, then codex, then any other on PATH)\n", d.Default.Provider)
	} else if d.Default.Auto {
		fmt.Printf("default provider NOT READY — no agent CLI (claude, codex, …) on PATH; never falls back to an API\n")
	} else if d.Default.Provider != "" {
		// The endpoint below is not used by anything then, so it is not shown.
		fmt.Printf("default provider %s  (WFX_DEFAULT_PROVIDER: steps without their own provider run here)\n", d.Default.Provider)
	} else {
		fmt.Printf("default model    %s\n", d.Default.Model)
		fmt.Printf("                 %s (%s)\n", d.Default.BaseURL, d.Default.Style)
		fmt.Printf("                 %s %s\n", d.Default.APIKeyEnv, tick(d.Default.KeySet, "set", "NOT SET"))
	}
	if len(d.Models) > 1 {
		fmt.Printf("offered models   %s\n", strings.Join(d.Models, ", "))
	}

	fmt.Printf("\nplatform         %s/%s\n", d.Shell.OS, d.Shell.Arch)
	if d.Shell.Problem != "" {
		fmt.Printf("shell            ✗ %s\n", d.Shell.Problem)
	} else {
		fmt.Printf("shell            %s  (%s)\n", d.Shell.Using, d.Shell.Path)
		if len(d.Shell.Available) > 1 {
			fmt.Printf("                 also available: %s — a step may name one with `shell:`\n",
				strings.Join(d.Shell.Available[1:], ", "))
		}
	}

	fmt.Printf("carry            %s\n", tick(d.Carry, "configured (CARRY_REPO set)", "not configured (CARRY_REPO unset)"))
	if len(d.Browser.Profiles) == 0 {
		msg := "no browser profiles configured"
		if d.Browser.Error != "" && d.Browser.Error != msg {
			msg = d.Browser.Error
		}
		fmt.Printf("browser          %s  (%s)\n", msg, d.Browser.Path)
	} else {
		fmt.Printf("browser          %d profile(s)  (%s)\n", len(d.Browser.Profiles), d.Browser.Path)
		for _, p := range d.Browser.Profiles {
			name := p.Name
			if p.Default {
				name += " (default)"
			}
			detail := p.Command + "  " + p.Folder
			if p.Proxy != "" {
				detail += "  via " + p.Proxy
			}
			if len(p.ReadActions) > 0 {
				detail += "  reads: " + strings.Join(p.ReadActions, ",")
			} else {
				detail += "  reads: none"
			}
			printEntry(doctorEntry{Name: name, Kind: "", Detail: detail, Problem: p.Problem, Ready: p.Usable})
		}
	}

	fmt.Printf("\nproviders (%d)\n", len(d.Providers))
	for _, p := range d.Providers {
		printEntry(p)
	}
	fmt.Printf("\nclassifiers (%d)\n", len(d.Classifiers))
	for _, c := range d.Classifiers {
		printEntry(c)
	}

	fmt.Printf("\nskills %d   mcp servers %d   workflows %d\n", d.Skills.Count, d.Mcp.Count, d.Workflows.Count)
	// Capped: a machine with a big skills directory has dozens of duplicate
	// names, and a page of them buries the problems underneath.
	for i, sk := range d.Skills.Skipped {
		if i == 5 {
			fmt.Printf("  … and %d more skipped skills (wfx registry skills)\n", len(d.Skills.Skipped)-5)
			break
		}
		fmt.Printf("  skipped skill %s\n", sk)
	}

	if len(d.Problems) == 0 {
		fmt.Printf("\neverything named is resolvable on this machine.\n")
		return nil
	}
	fmt.Printf("\n%d problem(s) — a step naming one of these fails when it runs:\n", len(d.Problems))
	for _, p := range d.Problems {
		fmt.Printf("  ✗ %s\n", p)
	}
	return nil
}

type doctorEntry struct {
	Name, Kind, Model, Detail, Problem string
	Ready                              bool
}

type doctorCount struct {
	Count   int
	Skipped []string
}

func printEntry(e doctorEntry) {
	mark := "✓"
	if !e.Ready {
		mark = "✗"
	}
	detail := e.Detail
	if e.Model != "" {
		detail = e.Model + "  " + detail
	}
	fmt.Printf("  %s %-14s %-6s %s\n", mark, e.Name, e.Kind, detail)
	if e.Problem != "" {
		fmt.Printf("      %s\n", e.Problem)
	}
}

func tick(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

func registry(kind string) error {
	if kind == "" {
		kind = "all"
	}
	if kind == "tools" {
		var tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if err := call("GET", "/api/tools", nil, &tools); err != nil {
			return err
		}
		for _, t := range tools {
			fmt.Printf("%-14s %s\n", t.Name, firstLine(t.Description))
		}
		return nil
	}
	if kind == "skills" {
		var d struct {
			Skills []struct {
				Name, Description, Source string
			} `json:"skills"`
			Skipped []struct{ Location, Reason string } `json:"skipped"`
		}
		if err := call("GET", "/api/skills", nil, &d); err != nil {
			return err
		}
		sort.Slice(d.Skills, func(i, j int) bool { return d.Skills[i].Name < d.Skills[j].Name })
		for _, s := range d.Skills {
			fmt.Printf("%-22s %-8s %s\n", s.Name, s.Source, firstLine(s.Description))
		}
		if n := len(d.Skipped); n > 0 {
			fmt.Printf("\n%d skipped (a skill that does not parse is invisible — `wfx registry skills --json` for the list)\n", n)
		}
		return nil
	}
	path := map[string]string{"providers": "/api/providers", "classifiers": "/api/classifiers", "mcp": "/api/mcp", "all": "/api/registries"}[kind]
	if path == "" {
		return fmt.Errorf("unknown registry %q (skills, tools, providers, classifiers, mcp)", kind)
	}
	var raw json.RawMessage
	if err := call("GET", path, nil, &raw); err != nil {
		return err
	}
	var pretty bytes.Buffer
	_ = json.Indent(&pretty, raw, "", "  ")
	fmt.Println(pretty.String())
	return nil
}

// ---- helpers ---------------------------------------------------------------

func first(a []string) string {
	for _, s := range a {
		if !strings.HasPrefix(s, "-") {
			return s
		}
	}
	return ""
}

// verbose is -v/--verbose on a run or logs: the full transcript.
func verbose(args []string) bool { return has(args, "-v") || has(args, "--verbose") }

func has(a []string, flag string) bool {
	for _, s := range a {
		if s == flag {
			return true
		}
	}
	return false
}

func flagOf(a []string, flag, def string) string {
	for i, s := range a {
		if s == flag && i+1 < len(a) {
			return a[i+1]
		}
	}
	return def
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return clip(s, 90)
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ⏎ ")
	if len(s) > n {
		// cut on a rune boundary: slicing bytes split a multi-byte character
		// (a ⏎ or —) and made the whole log invalid UTF-8 for any reader
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		return s[:n] + "…"
	}
	return s
}

func toStrings(v []any) []string {
	out := make([]string, 0, len(v))
	for _, x := range v {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

// plural is for counts a person reads: "1 machine", "2 machines", "no machine".
func plural(n int, noun string) string {
	switch n {
	case 0:
		return "no " + noun
	case 1:
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// anyCatalog holds every skill, tool, provider, classifier and MCP server: the
// local shape check in `wfx validate` leaves those questions to the server.
// The workflows a `uses:` may call are the ones beside the file being
// validated — the folder a workflows repo keeps them in.
type anyCatalog struct {
	callables map[string]*workflow.Definition
}

func (c anyCatalog) Callable(name string) *workflow.Definition { return c.callables[name] }

// localCatalog reads the workflows beside path (folder form or flat files),
// unvalidated: the loader decides whether each is callable.
func localCatalog(path string) anyCatalog {
	dir := filepath.Dir(path)
	if base := filepath.Base(path); base == workflow.DefinitionFile || base == "workflow.yml" {
		dir = filepath.Dir(dir)
	}
	c := anyCatalog{callables: map[string]*workflow.Definition{}}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		candidates := []string{filepath.Join(dir, e.Name())}
		if e.IsDir() {
			candidates = []string{filepath.Join(dir, e.Name(), workflow.DefinitionFile), filepath.Join(dir, e.Name(), "workflow.yml")}
		} else if ext := filepath.Ext(e.Name()); ext != ".yaml" && ext != ".yml" {
			continue
		}
		for _, f := range candidates {
			raw, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			d, err := workflow.DecodeYAMLStrict(raw)
			if err != nil || d.Name == "" {
				continue
			}
			if e.IsDir() {
				if _, files, err := workflow.ReadWorkflowDir(filepath.Dir(f)); err == nil {
					d.Files = files
				}
			}
			c.callables[d.Name] = d
			break
		}
	}
	return c
}

func (anyCatalog) Missing([]string) []string            { return nil }
func (anyCatalog) MissingBuiltins([]string) []string    { return nil }
func (anyCatalog) MissingProviders([]string) []string   { return nil }
func (anyCatalog) MissingClassifiers([]string) []string { return nil }
func (anyCatalog) MissingMcp([]string) []string         { return nil }

// apply validates a YAML workflow and, when install is true, installs it.
// readDefinition decodes a workflow file through the real definition type and
// attaches the files beside a folder-form workflow. Shared by apply, validate
// and the draft dry-run so the three read a file the same way.
func readDefinition(path string) ([]byte, workflow.Definition, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, workflow.Definition{}, err
	}
	// Decode through the REAL definition type rather than a generic map: the
	// YAML keys are snake_case and the API speaks the JSON names, so a map
	// round trip silently drops every multi-word field (output_schema,
	// requires_approval, max_turns…). Going through the struct means the two
	// spellings are the same field by construction.
	// Strict: a key the definition does not have (`runs_on:` for `runs-on:`)
	// is an error naming its line, not a field silently dropped.
	dp, err := workflow.DecodeYAMLStrict(raw)
	if err != nil {
		return nil, workflow.Definition{}, fmt.Errorf("%s: %w", path, err)
	}
	def := *dp
	// A folder-form workflow is the YAML AND the files beside it: sending only
	// the YAML saved a workflow whose scripts were gone.
	if base := filepath.Base(path); base == workflow.DefinitionFile || base == "workflow.yml" {
		_, files, err := workflow.ReadWorkflowDir(filepath.Dir(path))
		if err != nil {
			return nil, workflow.Definition{}, fmt.Errorf("%s: %w", path, err)
		}
		def.Files = files
	}
	return raw, def, nil
}

type dryReport struct {
	Workflow string
	OK       bool
	Shape    string
	Waves    [][]string
	Steps    []struct {
		ID, Kind, Provider, Model, Shell, Prompt, RunsOn string
		Skills, Tools, Apps                              []string
		MaxTurns, Wave, Workers                          int
	}
	Problems []struct {
		Step, Field, Message string
		Fatal                bool
	}
	Cost struct {
		MaxTurns, MaxWallSec, AgentSteps, FreeSteps int
		MaxToolCalls                                int64
	}
}

func printDryRun(d dryReport) error {
	fmt.Printf("%s — %s, %d steps\n\n", d.Workflow, d.Shape, len(d.Steps))
	for i, wave := range d.Waves {
		lead := fmt.Sprintf("wave %d", i+1)
		if len(wave) > 1 {
			lead += fmt.Sprintf(" (%d at once)", len(wave))
		}
		fmt.Printf("%-16s %s\n", lead, strings.Join(wave, ", "))
	}

	fmt.Printf("\n%-16s %-7s %-28s %s\n", "STEP", "KIND", "RUNS ON", "BUDGET")
	for _, s := range d.Steps {
		on := s.Model
		if s.Kind == "run" {
			// Where it runs is the label when it is placed on a machine, and
			// the interpreter when it runs here. Both answer the same question.
			on = s.Shell
			if s.RunsOn != "" {
				on = s.RunsOn + " (" + plural(s.Workers, "machine") + ")"
			}
		}
		budget := "—"
		if s.MaxTurns > 0 {
			budget = fmt.Sprintf("%d turns", s.MaxTurns)
		}
		fmt.Printf("%-16s %-7s %-28s %s\n", s.ID, s.Kind, on, budget)
		if len(s.Apps) > 0 {
			fmt.Printf("%-16s %-7s uses %s with the logins of whoever starts the run\n", "", "", strings.Join(s.Apps, ", "))
		}
	}

	fmt.Printf("\nceiling: %d model turns across %d agent step(s)", d.Cost.MaxTurns, d.Cost.AgentSteps)
	if d.Cost.FreeSteps > 0 {
		fmt.Printf("; %d step(s) call no model", d.Cost.FreeSteps)
	}
	fmt.Println()

	if len(d.Problems) > 0 {
		fmt.Printf("\n%d problem(s):\n", len(d.Problems))
		for _, p := range d.Problems {
			mark, where := "warning", p.Step
			if p.Fatal {
				mark = "FATAL  "
			}
			if where != "" && p.Field != "" {
				where += "." + p.Field
			}
			fmt.Printf("  %s %-22s %s\n", mark, where, p.Message)
		}
	}
	if !d.OK {
		return fmt.Errorf("this workflow would not run here")
	}
	fmt.Println("\nwould run.")
	return nil
}
