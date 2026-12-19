// Package workflow loads declarative workflow definitions (YAML) and renders step prompts.
//
// A workflow is an ordered list of steps. Each step is ONE toolnexus agent run:
// a prompt, a scoped set of agent skills + tools, and a JSON-schema output
// contract the agent must satisfy by calling `submit_output`.
package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/muthuishere/wfnexus/apps/api/internal/shell"
)

type Gate struct {
	// Field is a top-level key of the step output; when it equals Equals the Action fires.
	Field  string `yaml:"field" json:"field"`
	Equals any    `yaml:"equals" json:"equals"`
	// Action: "needs_input" (pause, ask the human for more), "fail" (stop the run), "skip_to" (jump to step SkipTo).
	Action string `yaml:"action" json:"action"`
	SkipTo string `yaml:"skip_to,omitempty" json:"skipTo,omitempty"`
	// Message is shown to the human; may reference {{ .Output.<field> }}.
	Message string `yaml:"message,omitempty" json:"message,omitempty"`
}

// Budget caps one step's agent subtree. Every limit stop is loud.
type Budget struct {
	MaxTurns      int   `yaml:"max_turns,omitempty" json:"maxTurns,omitempty"`
	MaxTokens     int64 `yaml:"max_tokens,omitempty" json:"maxTokens,omitempty"`
	MaxToolCalls  int64 `yaml:"max_tool_calls,omitempty" json:"maxToolCalls,omitempty"`
	MaxWallSec    int   `yaml:"max_wall_sec,omitempty" json:"maxWallSec,omitempty"`
	MaxChildren   int   `yaml:"max_children,omitempty" json:"maxChildren,omitempty"`
	MaxConcurrent int   `yaml:"max_concurrent,omitempty" json:"maxConcurrent,omitempty"`
	MaxDepth      int   `yaml:"max_depth,omitempty" json:"maxDepth,omitempty"`
	// CompactAtTokens turns on context compaction for this step: once the
	// working transcript's estimate passes this many tokens, the older head is
	// summarized and a recent tail is kept (toolnexus agents.Compactor). 0 ⇒
	// off, which is the default and is byte-identical to no compaction.
	CompactAtTokens int64 `yaml:"compact_at_tokens,omitempty" json:"compactAtTokens,omitempty"`
}

// Guardrail is a POLICY check on a tool call — "may it?", never "is it right?".
// First deny wins; the model sees the denial as the tool result and reacts.
type Guardrail struct {
	// Deny names the tool this rule governs; "*" matches any tool.
	Deny string `yaml:"deny" json:"deny"`
	// ArgsContain denies only when any argument's text contains one of these.
	// Empty ⇒ the tool is denied outright.
	ArgsContain []string `yaml:"args_contain,omitempty" json:"argsContain,omitempty"`
	Reason      string   `yaml:"reason" json:"reason"`
}

// TeamMember is a sub-agent this step may delegate to via the built-in `task`
// tool. Delegation is opt-in: no team ⇒ no task tool.
type TeamMember struct {
	ID string `yaml:"id" json:"id"`
	// Does is the routing description the delegating model reads.
	Does   string   `yaml:"does" json:"does"`
	Soul   string   `yaml:"soul,omitempty" json:"soul,omitempty"`
	Skills []string `yaml:"skills,omitempty" json:"skills,omitempty"`
	Tools  []string `yaml:"tools,omitempty" json:"tools,omitempty"`
	Model  string   `yaml:"model,omitempty" json:"model,omitempty"`
	Budget *Budget  `yaml:"budget,omitempty" json:"budget,omitempty"`
}

// Question is one typed classifier question asked before the step's agent runs.
// Cheap, fast, calibrated — a judgment that steers, never an action.
type Question struct {
	// Type is "noul" (0..1 truth), "choice" (one of your options) or "score"
	// (a level on an ordered rubric).
	Type         string `yaml:"type" json:"type"`
	Instructions string `yaml:"instructions" json:"instructions"`
	// Options maps option id -> what PICKING IT WOULD MEAN (choice only).
	// Describing options by consequence is what makes the answer meaningful.
	Options map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
	// Levels is the ordered rubric, 2-10 entries (score only). Level 0 is first.
	Levels []string `yaml:"levels,omitempty" json:"levels,omitempty"`
	// True/False describe the two cases (noul only, optional).
	True  string `yaml:"true,omitempty" json:"true,omitempty"`
	False string `yaml:"false,omitempty" json:"false,omitempty"`
}

// DecideGate branches on a classifier answer before the expensive agent runs.
type DecideGate struct {
	Question string `yaml:"question" json:"question"`
	// Exactly one of Below / AtLeast / Is applies.
	Below   *float64 `yaml:"below,omitempty" json:"below,omitempty"`
	AtLeast *float64 `yaml:"at_least,omitempty" json:"atLeast,omitempty"`
	Is      string   `yaml:"is,omitempty" json:"is,omitempty"`
	Action  string   `yaml:"action" json:"action"`
	SkipTo  string   `yaml:"skip_to,omitempty" json:"skipTo,omitempty"`
	Message string   `yaml:"message,omitempty" json:"message,omitempty"`
}

// Guard is a condition over the facts produced so far. Path is dotted
// (`triage.valid`); exactly one of Equals / Exists applies.
type Guard struct {
	Path   string `yaml:"path" json:"path"`
	Equals any    `yaml:"equals,omitempty" json:"equals,omitempty"`
	Exists *bool  `yaml:"exists,omitempty" json:"exists,omitempty"`
}

// Retry re-runs a whole step that failed. It is distinct from the completion
// gate's max_attempts, which retries the MODEL inside one step: this retries
// the step itself, including its tools and its workspace side effects — so a
// step with a retry policy must be idempotent in effect.
type Retry struct {
	MaxAttempts int `yaml:"max_attempts" json:"maxAttempts"`
	BackoffSec  int `yaml:"backoff_sec,omitempty" json:"backoffSec,omitempty"`
}

// Decide is the step's classifier pass: typed questions answered by a small
// model before the agent starts, with gates that can route or halt cheaply.
type Decide struct {
	// State is the text handed to the classifier (templated like a prompt).
	State     string              `yaml:"state" json:"state"`
	Questions map[string]Question `yaml:"questions" json:"questions"`
	Gates     []DecideGate        `yaml:"gates,omitempty" json:"gates,omitempty"`
}

type Step struct {
	// Module is the installed module whose command this step came from
	// (task.go); the engine gives such a step that module's token.
	Module string `yaml:"-" json:"module,omitempty"`
	// BrowserWeb marks read-only web commands from the browser module.
	BrowserWeb bool `yaml:"-" json:"browserWeb,omitempty"`
	// WriteEffect marks a step expanded from a module command marked
	// `effect: write`; WriteEntry marks that command's first step, which
	// always requires approval. Set only by expansion, never by a file, and
	// not overridable (task.go).
	WriteEffect bool `yaml:"-" json:"writeEffect,omitempty"`
	WriteEntry  bool `yaml:"-" json:"writeEntry,omitempty"`
	// CallHead is the expanded id of the first step of the call this step
	// came from, and CallSelf this step's own expanded id. The engine reads
	// the head's row (relative to this step's row, so loop iterations work)
	// before running any other step of the call: a skipped head skips the
	// call, and a write step runs only after an approved, finished head.
	CallHead string `yaml:"-" json:"callHead,omitempty"`
	CallSelf string `yaml:"-" json:"callSelf,omitempty"`
	// CallProfile is the `profile` input a module command was called with
	// (possibly a template; empty means the module's default profile), on
	// each step of a command that declares one. nil: the command has no
	// profile input. The engine resolves it and hands the step the resolved
	// profile, so a step never looks the default up for itself.
	CallProfile *string `yaml:"-" json:"callProfile,omitempty"`
	// JobID is the job this step was flattened out of, when the workflow used
	// the jobs form. Empty for a flat step list.
	JobID string `yaml:"-" json:"jobId,omitempty"`

	ID string `yaml:"id" json:"id"`
	// Uses / With make this step a MODULE CALL (GitHub Actions shape):
	// `uses: load-context@1` with typed values under `with:`. Expanded at
	// load time into the task's steps (stepuse.go); never seen downstream.
	Uses        string         `yaml:"uses,omitempty" json:"uses,omitempty"`
	With        map[string]any `yaml:"with,omitempty" json:"with,omitempty"`
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	Prompt      string         `yaml:"prompt" json:"prompt"`
	System      string         `yaml:"system,omitempty" json:"system,omitempty"`
	// Skills is the per-step allowlist of agent skills (SKILL.md names).
	Skills []string `yaml:"skills" json:"skills"`
	// Tools is the per-step allowlist of toolnexus built-in tools (bash, read, write, edit, grep, glob, apply_patch, webfetch, todowrite, question).
	Tools []string `yaml:"tools" json:"tools"`
	// MCP lists mcp.json server names exposed to this step (empty ⇒ none).
	MCP          []string       `yaml:"mcp,omitempty" json:"mcp,omitempty"`
	OutputSchema map[string]any `yaml:"output_schema" json:"outputSchema"`
	Model        string         `yaml:"model,omitempty" json:"model,omitempty"`
	MaxTurns     int            `yaml:"max_turns,omitempty" json:"maxTurns,omitempty"`
	MaxAttempts  int            `yaml:"max_attempts,omitempty" json:"maxAttempts,omitempty"`
	TimeoutSec   int            `yaml:"timeout_sec,omitempty" json:"timeoutSec,omitempty"`
	// RequiresApproval pauses the run BEFORE this step until a human approves.
	RequiresApproval bool `yaml:"requires_approval,omitempty" json:"requiresApproval,omitempty"`
	// MinConfidence is the confidence (0-1) an agent step's output must report
	// to continue on its own; below it the run waits for approval. nil ⇒ 0.6.
	MinConfidence *float64 `yaml:"min_confidence,omitempty" json:"minConfidence,omitempty"`
	Gates         []Gate   `yaml:"gates,omitempty" json:"gates,omitempty"`
	// Approvers names who may answer ANY pause this step raises — its approval
	// gate, a needs_input gate, an ask_human question (ADR 0021). An entry is a
	// user name or `role:<name>` (ADR 0017's roles). Empty ⇒ anyone the API
	// already lets resolve — at one scale the author is the only person there.
	// Enforced at resolve time against the AUTHENTICATED subject; the
	// unauthenticated loopback has no identity to check and is recorded as a
	// claim, as before.
	Approvers []string `yaml:"approvers,omitempty" json:"approvers,omitempty"`
	// PreventSelfApproval is segregation of duties — GitHub environments'
	// "prevent self-review": whoever started the run may not answer this
	// step's pauses. Opt-in, because at one scale the author is the only
	// person there. Enforced for authenticated actors, like Approvers.
	PreventSelfApproval bool `yaml:"prevent_self_approval,omitempty" json:"preventSelfApproval,omitempty"`

	// Judge makes this step a pure DECISION NODE: typed classifier questions on
	// a small model, no agent, no tools. It produces its answers as facts, so a
	// later step's `when` guard or a gate branches on `route.desk` exactly as it
	// would on an agent's output.
	//
	// It is the same machinery as a step's `decide` block, promoted to a node of
	// its own — because routing is often the WHOLE of what a step should do, and
	// paying for an agent to make one decision is the waste this tier exists to
	// remove.
	Judge *Decide `yaml:"judge,omitempty" json:"judge,omitempty"`
	// Send makes this step a MESSAGE: it renders a text and hands it to a
	// channel adapter (ADR 0023). No model, no shell — and dedup by key, so
	// a schedule saying the same thing twice says it once.
	Send *SendStep `yaml:"send,omitempty" json:"send,omitempty"`
	// Start makes this step START OTHER WORKFLOWS as independent runs of their
	// own, with this run recorded as their parent (ADR 0026, start.go).
	Start *StartStep `yaml:"start,omitempty" json:"start,omitempty"`
	// Run makes this step a DETERMINISTIC NODE rather than an agent: the shell
	// command is executed in the run's workspace, no model is called, and it
	// costs nothing. Exactly GitHub Actions' `run:`. A step has `run` or
	// `prompt`, never both.
	//
	// Its output is fixed — {ok, exitCode, stdout, stderr} — so a `when` guard
	// or a gate can branch on `tests.ok` the same way it branches on an agent's
	// output. Use it for the parts of a workflow that do not need judgment:
	// running a suite, a linter, a git operation.
	Run string `yaml:"run,omitempty" json:"run,omitempty"`
	// RunConst are literal inputs a task or module was given, placed into Run
	// as {{ .Const.<name> }} references (inputs.go) so they too reach the
	// script as data.
	RunConst map[string]string `yaml:"run_const,omitempty" json:"runConst,omitempty"`
	// Env is this step's environment, layered over its job's and the
	// workflow's. A value may NAME a variable rather than hold one — see
	// env.go, which is what keeps a credential out of the file.
	Env map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	// RunsOn places THIS step on a particular runner, overriding its job's.
	// Actions has no step-level `runs-on`; this is the one place we go past it,
	// because a task-level worker is the whole point of being able to put work
	// anywhere — and it is the same field name and the same label semantics,
	// so there is nothing new to learn.
	RunsOn string `yaml:"runs-on,omitempty" json:"runsOn,omitempty"`
	// Shell names the interpreter a `run:` step executes through — bash, sh,
	// pwsh, powershell or cmd — exactly as GitHub Actions spells it. Empty
	// means the best one this machine has, which keeps a workflow portable
	// across Linux, WSL, macOS and Windows without naming any of them.
	Shell string `yaml:"shell,omitempty" json:"shell,omitempty"`
	// ContinueOnError lets a `run:` step that exits non-zero finish as done —
	// GitHub Actions' `continue-on-error`. Without it a non-zero exit fails
	// the step and the run, unless one of the step's gates matched the output
	// (a gate is the workflow saying what that exit means). Set it on a step
	// whose exit code is an ANSWER a later step routes on, e.g. "3 = findings".
	ContinueOnError bool `yaml:"continue-on-error,omitempty" json:"continueOnError,omitempty"`
	// ExitCodes names the exit codes of a `run:` step that are ANSWERS, not
	// crashes: `exit-codes: {0: ok, 3: findings}`. A declared code finishes the
	// step as done (ok=true) and puts the name on the output as `outcome`, so a
	// later step routes with `when: [{path: check.outcome, equals: findings}]`.
	// An undeclared non-zero exit still fails the step.
	ExitCodes map[int]string `yaml:"exit-codes,omitempty" json:"exitCodes,omitempty"`
	// Soul is the agent's identity for this step (its system prompt).
	Soul string `yaml:"soul,omitempty" json:"soul,omitempty"`
	// Budget caps this step's agent subtree.
	Budget *Budget `yaml:"budget,omitempty" json:"budget,omitempty"`
	// Guardrails are policy checks on this step's tool calls.
	Guardrails []Guardrail `yaml:"guardrails,omitempty" json:"guardrails,omitempty"`
	// Team are sub-agents this step may delegate to.
	Team []TeamMember `yaml:"team,omitempty" json:"team,omitempty"`
	// Decide is the classifier pass that runs before the agent.
	Decide *Decide `yaml:"decide,omitempty" json:"decide,omitempty"`
	// Consumes are the FACTS this step needs before it can run; Produces are
	// the facts it establishes. Declaring these instead of `needs` lets the
	// planner derive the order and re-derive it after every step, so the plan
	// responds to what the agents actually found (see internal/planner).
	Consumes []string `yaml:"consumes,omitempty" json:"consumes,omitempty"`
	Produces []string `yaml:"produces,omitempty" json:"produces,omitempty"`
	// When is an extra guard on applicability, evaluated against the values
	// produced so far — the same field/equals shape as a gate.
	When []Guard `yaml:"when,omitempty" json:"when,omitempty"`
	// Needs lists the steps that must finish before this one may start. Declaring
	// it anywhere turns the workflow into a DAG: every step whose dependencies
	// are satisfied runs CONCURRENTLY. Empty everywhere ⇒ strictly sequential,
	// exactly as before.
	Needs []string `yaml:"needs,omitempty" json:"needs,omitempty"`
	// Provider names an entry in the provider registry; empty ⇒ the default.
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	// Classifier names an entry in the classifier registry, for `decide`.
	Classifier string `yaml:"classifier,omitempty" json:"classifier,omitempty"`
	// Retry re-runs the whole step on failure.
	Retry *Retry `yaml:"retry,omitempty" json:"retry,omitempty"`
	// State is how a step WRITES what should survive the run: a scope, then
	// the keys to persist and the template each one's value comes from. The
	// engine renders them against this step's own output once it is accepted,
	// so the write is deterministic and visible in the file — no new tool, and
	// nothing depending on a model choosing to call one.
	//
	//	state:
	//	  workflow:
	//	    last_id: "{{ .Output.last_id }}"
	//
	// Scopes are `step`, `workflow`, `project`, `global`. A step never names
	// WHICH workflow or project: that comes from the run, or one workflow could
	// write another repository's state.
	State map[string]map[string]string `yaml:"state,omitempty" json:"state,omitempty"`
	// Memory narrows or disables the workflow's memory for this step (memory.go).
	Memory *Memory `yaml:"memory,omitempty" json:"memory,omitempty"`
	// AskHuman is DEPRECATED (ADR 0021): name `ask_human` in `tools:` instead,
	// so the capability passes the same per-step allowlist as every other tool
	// (ADR 0004). It is still honoured — shipped workflows use it and failing
	// their load would break a running installation on upgrade — and the engine
	// logs a deprecation on the run when a step arrives with the boolean only.
	AskHuman bool `yaml:"ask_human,omitempty" json:"askHuman,omitempty"`

	// ---- loops (see loop.go) ----
	//
	// Foreach repeats this step — or its `steps:` group — once per item of a
	// list: a path (`input.files`, `list.items`) or a literal YAML list. The
	// item and its position are `{{ .Item }}` and `{{ .Index }}`.
	Foreach any `yaml:"foreach,omitempty" json:"foreach,omitempty"`
	// Parallel caps how many foreach iterations run at once. 0 or 1 ⇒ one at
	// a time, in order.
	Parallel int `yaml:"parallel,omitempty" json:"parallel,omitempty"`
	// Until repeats the step until every guard holds, checked after each
	// iteration. While repeats it as long as every guard holds, also checked
	// after each iteration (do…while). Both need MaxIterations.
	Until []Guard `yaml:"until,omitempty" json:"until,omitempty"`
	While []Guard `yaml:"while,omitempty" json:"while,omitempty"`
	// MaxIterations bounds a loop. Required for until/while; for foreach it
	// refuses a list longer than this rather than run a surprise.
	MaxIterations int `yaml:"max_iterations,omitempty" json:"maxIterations,omitempty"`
	// Steps is the loop BODY: a group of steps run in order once per
	// iteration. Only valid on a loop step, which then has no prompt/run of
	// its own.
	Steps []Step `yaml:"steps,omitempty" json:"steps,omitempty"`
}

// TemplateInfo describes a workflow that exists to be copied.
//
// A template is not a second kind of file: it is a workflow that loads,
// validates and dry-runs like any other, so a template that would not run is
// caught by the same loader rather than discovered by the first person to use
// it. The only difference is that it refuses to BE run, because the point is
// the copy.
type TemplateInfo struct {
	Is      bool   `json:"is"`
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Fill is what the author must supply to make it theirs — the skills on
	// each step, usually. Shown beside the copy so the work is visible before
	// it is started rather than found step by step.
	Fill []string `json:"fill,omitempty"`
	// Category is the kind of work it serves (categories.go) — what lets a
	// Finance project be offered Finance templates first.
	Category string `json:"category,omitempty"`
}

// UnmarshalYAML accepts both `template: true` and the mapping form. The bool
// came first and files use it; breaking them to add a title would be a poor
// trade for a field nobody is required to write.
func (t *TemplateInfo) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var b bool
		if err := n.Decode(&b); err != nil {
			return fmt.Errorf("template: want true/false or a mapping: %w", err)
		}
		t.Is = b
		return nil
	}
	var raw struct {
		Title    string   `yaml:"title"`
		Summary  string   `yaml:"summary"`
		Fill     []string `yaml:"fill"`
		Category string   `yaml:"category"`
	}
	if err := n.Decode(&raw); err != nil {
		return fmt.Errorf("template: %w", err)
	}
	if err := ValidCategory(raw.Category); err != nil {
		return fmt.Errorf("template: %w", err)
	}
	t.Is, t.Title, t.Summary, t.Fill, t.Category = true, raw.Title, raw.Summary, raw.Fill, raw.Category
	return nil
}

// MarshalYAML writes back the shortest form that carries the same meaning.
func (t TemplateInfo) MarshalYAML() (any, error) {
	if !t.Is {
		return nil, nil
	}
	if t.Title == "" && t.Summary == "" && len(t.Fill) == 0 && t.Category == "" {
		return true, nil
	}
	out := map[string]any{"title": t.Title, "summary": t.Summary, "fill": t.Fill}
	if t.Category != "" {
		out["category"] = t.Category
	}
	return out, nil
}

type Definition struct {
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"description" json:"description"`
	InputSchema map[string]any `yaml:"input_schema" json:"inputSchema"`
	// On says what may START this workflow — Actions' own `on:` block, with
	// its own trigger names (see triggers.go). Absent ⇒ workflow_dispatch
	// only, so nothing begins firing on a timer because a file gained a field.
	On Triggers `yaml:"on,omitempty" json:"on"`
	// RunsOn is the default runner label for every job that does not set its
	// own — Actions' `runs-on`, which is how work is placed on a particular
	// worker. Empty ⇒ this process.
	RunsOn string `yaml:"runs-on,omitempty" json:"runsOn,omitempty"`
	// Env is the default environment for every step — Actions' `env:`, with
	// the same cascade. A value may name a variable (`${GITHUB_PAT}`) rather
	// than hold one, which is how a credential reaches a step without being
	// written into the file.
	Env map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	// Mount attaches folders from the machine that runs the step, one line
	// each: HOST[:AT][:ro]. See mount.go — read-only is the default, and a
	// relative HOST resolves against the platform's data dir.
	Mount []Mount `yaml:"mount,omitempty" json:"mount,omitempty"`
	// Files are the files that sit BESIDE this workflow on disk, when it is
	// written as a directory (workflow.yaml + run.js + …). They are staged
	// into the run's workspace before the first step, so `run: node run.js`
	// works. Never written into the YAML — the directory is the declaration
	// (files.go) — hence `yaml:"-"`, and carried in JSON so they can travel to
	// a worker that cannot see this machine's disk.
	Files []File `yaml:"-" json:"files,omitempty"`
	Steps []Step `yaml:"steps" json:"steps"`
	// Jobs are the GitHub-Actions-shaped form: jobs run in parallel, `needs`
	// orders them, and each holds an ordered list of steps. Flattened into
	// Steps at load time (see jobs.go), so nothing downstream knows about them.
	Jobs map[string]*Job `yaml:"jobs,omitempty" json:"jobs,omitempty"`
	// Uses expand reusable TASKS into steps at load time (see task.go).
	Uses []Use `yaml:"uses,omitempty" json:"uses,omitempty"`
	// RemotePins is what every REMOTE `use:` resolved to — the reference as
	// authored, the remote, the commit and the bundle digest. Filled at load
	// time and recorded on each run, so a moved tag cannot change what a past
	// run did. Never written back into the YAML: the reference is what was
	// authored, the commit is what ran.
	RemotePins []RemotePin `yaml:"-" json:"remotePins,omitempty"`
	// Template marks a workflow as a starting point to copy rather than run.
	// `template: true` is enough; a mapping adds what the gallery shows and
	// what the author still has to supply.
	Template TemplateInfo `yaml:"template,omitempty" json:"template,omitempty"`
	// authoredNeeds records whether the AUTHOR wrote any dependency, as opposed
	// to the synthetic edges job flattening creates to chain a job's own steps.
	// Only authored edges conflict with a derived plan; a job's internal
	// chaining is an implementation detail of the job.
	authoredNeeds bool
	// Version, Inputs and Outputs make a `workflow_call` workflow a typed
	// module (inputs.go): a caller pins `name@<major>` and passes values.
	Version string                `yaml:"version,omitempty" json:"version,omitempty"`
	Inputs  map[string]InputSpec  `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Outputs map[string]OutputSpec `yaml:"outputs,omitempty" json:"outputs,omitempty"`
	// useLabel names the job a scratch definition expands for, for errors.
	useLabel string
	// Goal is the fact the workflow must establish. Declaring it turns execution
	// over to the planner: the order is derived from what each step consumes and
	// produces, and re-derived after every step.
	Goal string `yaml:"goal,omitempty" json:"goal,omitempty"`
	// MaxParallel caps how many of this workflow's steps run at once when it is
	// a DAG or a plan. 0 ⇒ 4.
	MaxParallel int `yaml:"max_parallel,omitempty" json:"maxParallel,omitempty"`
	// Concurrency keeps two runs of one group from overlapping (GitHub Actions'
	// `concurrency:`). Nil means no limit.
	Concurrency *Concurrency `yaml:"concurrency,omitempty" json:"concurrency,omitempty"`
	// Memory is workflow memory (memory.go): on unless `memory: false`.
	Memory *Memory `yaml:"memory,omitempty" json:"memory,omitempty"`
	Path   string  `yaml:"-" json:"path"`
	// Source names where this workflow was loaded from — "local" for the
	// platform's own directory, or the name a repository was imported as.
	Source string `yaml:"-" json:"source,omitempty"`
	// RepoDir is the working copy this workflow travelled with, and the default
	// repo a run of it acts on. Empty for the platform's own workflows.
	RepoDir string `yaml:"-" json:"repoDir,omitempty"`
}

// SourceDir is the directory this workflow was loaded from — what a `./` mount
// is relative to. Derived from Path in ONE place, because a second derivation
// would eventually disagree with this one about which folder a workflow's own
// fixtures live in.
func (d *Definition) SourceDir() string {
	if d.Path == "" {
		return ""
	}
	return filepath.Dir(d.Path)
}

func (d *Definition) Step(id string) (int, *Step) {
	for i := range d.Steps {
		if d.Steps[i].ID == id {
			return i, &d.Steps[i]
		}
	}
	return -1, nil
}

// Catalog is what a workflow is validated against: the skill registry and the
// built-in tool set. An interface, so the loader stays testable without one.
type Catalog interface {
	Missing(names []string) []string         // skills not in the registry
	MissingBuiltins(names []string) []string // tool names that are not built-ins
	MissingProviders(names []string) []string
	MissingClassifiers(names []string) []string
	MissingMcp(names []string) []string
}

// ProjectMcp is implemented by a catalog that resolves mcp names per project
// (a tenant's connections, ADR 0034). ForProject scopes a catalog to one.
type ProjectMcp interface {
	MissingMcpIn(project string, names []string) []string
}

type projectScoped struct {
	Catalog
	pm      ProjectMcp
	project string
}

func (p projectScoped) MissingMcp(names []string) []string {
	return p.pm.MissingMcpIn(p.project, names)
}

// ForProject returns cat with its mcp check scoped to project, when cat can
// resolve per project; otherwise cat unchanged.
func ForProject(cat Catalog, project string) Catalog {
	if cat == nil {
		return nil
	}
	pm, ok := cat.(ProjectMcp)
	if !ok {
		return cat
	}
	p := projectScoped{Catalog: cat, pm: pm, project: project}
	// Keep every other capability the catalog has: a validator that also
	// resolves `uses:` (Callables) must still do so when scoped.
	if c, ok := cat.(Callables); ok {
		return projectScopedCallables{p, c}
	}
	return p
}

type projectScopedCallables struct {
	projectScoped
	c Callables
}

func (p projectScopedCallables) Callable(name string) *Definition { return p.c.Callable(name) }

func (d *Definition) validate(cat Catalog) error {
	if err := checkSpecs(d.Name, d.Inputs); err != nil {
		return err
	}
	if d.Name == "" {
		return fmt.Errorf("workflow name is required")
	}
	// A file with no `on:` is dispatch-only. Made explicit here so the loaded
	// definition the UI and CLI read says so, rather than leaving them to infer
	// it; Triggers.Allows defaults the same way for a definition built in code.
	if d.On.none() {
		d.On.Dispatch = true
	}
	if err := validateTriggers(d.Name, &d.On); err != nil {
		return err
	}
	// runs-on is a literal label: it is never rendered, so a template there
	// would queue the work for a label no worker holds.
	if strings.Contains(d.RunsOn, "{{") {
		return fmt.Errorf("%s: runs-on %q is a template, but runs-on is a literal runner label", d.Name, d.RunsOn)
	}
	for _, s := range d.Steps {
		// One exception: a `run:` step's runs-on may name the label from the
		// run input (`{{ .Input.machine }}` — a module command called with its
		// inputs); the engine renders it when the step runs (nodes.go).
		if strings.Contains(s.RunsOn, "{{") && !(s.Run != "" && strings.Contains(s.RunsOn, ".Input.")) {
			return fmt.Errorf("%s: step %s: runs-on %q is a template, but runs-on is a literal runner label", d.Name, s.ID, s.RunsOn)
		}
	}
	// The approval of a write command's first step is derived, never
	// overridden: whatever an override said, it holds here. Where the
	// workflow already says who may approve (approvers, or no self-approval,
	// on any step), a write's pause follows the stricter half of that policy:
	// whoever started the run may not approve its own write. With no policy
	// at all (one person, one install) the starter approves, as before.
	policy := false
	for _, s := range d.Steps {
		policy = policy || len(s.Approvers) > 0 || s.PreventSelfApproval
	}
	for i := range d.Steps {
		if d.Steps[i].WriteEntry {
			d.Steps[i].RequiresApproval = true
			if policy {
				d.Steps[i].PreventSelfApproval = true
			}
		}
	}
	// WFX_* names belong to the platform (run facts, module and data
	// variables) and to the env store; a workflow may not set one.
	if err := reservedEnv(d.Name, d.Env); err != nil {
		return err
	}
	for _, s := range d.Steps {
		if err := reservedEnv(d.Name+"/"+s.ID, s.Env); err != nil {
			return err
		}
		if s.BrowserWeb {
			if err := webStepEnvRefused(d.Name+"/"+s.ID, s.Env); err != nil {
				return err
			}
		}
	}
	// Mounts and sidecar files are checked BEFORE the steps, because they
	// decide what the steps can reach. A workflow that could not attach its
	// folders safely must not load at all, let alone run.
	if err := CheckMounts(d.Name, d.Mount); err != nil {
		return err
	}
	if err := CheckFiles(d.Name, d.Files, d.Mount); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, s := range d.Steps {
		if s.ID == "" {
			return fmt.Errorf("%s: step %d needs an id", d.Name, i)
		}
		kinds := 0
		for _, set := range []bool{s.Prompt != "", s.Run != "", s.Judge != nil, s.Send != nil, s.Start != nil} {
			if set {
				kinds++
			}
		}
		if strings.Contains(s.ID, "[") || strings.Contains(s.ID, "]") {
			return fmt.Errorf("%s/%s: a step id may not contain '[' or ']' — they name loop iterations", d.Name, s.ID)
		}
		if kinds == 0 && s.IsGroup() {
			// A loop over a `steps:` body: the body is the work, checked below.
		} else if kinds == 0 {
			return fmt.Errorf("%s/%s: a step needs one of `prompt` (an agent), `run` (a command), `judge` (a decision), `send` (a message) or `start` (other workflows)", d.Name, s.ID)
		}
		if s.Run != "" {
			if err := checkRunText(s.Run, s.Shell); err != nil {
				return fmt.Errorf("%s/%s: run: %w", d.Name, s.ID, err)
			}
		}
		if kinds > 1 {
			return fmt.Errorf("%s/%s: a step is exactly one of an agent, a command, a decision, a message or a start — `prompt`, `run`, `judge`, `send` and `start` are mutually exclusive", d.Name, s.ID)
		}
		if s.Start != nil {
			if len(s.Skills) > 0 || len(s.Tools) > 0 || len(s.Team) > 0 || s.Decide != nil {
				return fmt.Errorf("%s/%s: a `start` step calls no model, so skills, tools, team and decide have no meaning on it", d.Name, s.ID)
			}
			if err := s.Start.validate(); err != nil {
				return fmt.Errorf("%s/%s: start: %w", d.Name, s.ID, err)
			}
		}
		if s.Send != nil {
			if len(s.Skills) > 0 || len(s.Tools) > 0 || len(s.Team) > 0 || s.Decide != nil {
				return fmt.Errorf("%s/%s: a `send` step calls no model, so skills, tools, team and decide have no meaning on it", d.Name, s.ID)
			}
			if err := s.Send.validate(); err != nil {
				return fmt.Errorf("%s/%s: send: %w", d.Name, s.ID, err)
			}
		}
		if s.Judge != nil {
			if len(s.Skills) > 0 || len(s.Tools) > 0 || len(s.Team) > 0 {
				return fmt.Errorf("%s/%s: a `judge` step calls no agent, so skills, tools and team have no meaning on it", d.Name, s.ID)
			}
			if err := validateQuestions(d.Name, s.ID, s.Judge); err != nil {
				return err
			}
		}
		if len(s.ExitCodes) > 0 && s.Run == "" {
			return fmt.Errorf("%s/%s: exit-codes only has meaning on a `run` step", d.Name, s.ID)
		}
		if s.Run != "" {
			if len(s.Skills) > 0 || len(s.Team) > 0 || s.Decide != nil {
				return fmt.Errorf("%s/%s: a `run` step calls no model, so skills, team and decide have no meaning on it", d.Name, s.ID)
			}
			// The NAME is checked at load time; whether that shell is installed
			// is deliberately not, because a workflow is authored on one
			// platform and run on another. Availability is reported by
			// `wfx doctor` and enforced when the step runs.
			for code, name := range s.ExitCodes {
				if code < 0 || code > 255 {
					return fmt.Errorf("%s/%s: exit-codes: %d is not an exit code (0-255)", d.Name, s.ID, code)
				}
				if strings.TrimSpace(name) == "" {
					return fmt.Errorf("%s/%s: exit-codes: code %d needs a non-empty outcome name", d.Name, s.ID, code)
				}
			}
			if s.Shell != "" && !isKnownShell(s.Shell) {
				return fmt.Errorf("%s/%s: unknown shell %q — one of %s", d.Name, s.ID, s.Shell,
					strings.Join(shell.Known(), ", "))
			}
		}
		if s.Shell != "" && s.Run == "" {
			return fmt.Errorf("%s/%s: `shell` only applies to a `run` step", d.Name, s.ID)
		}
		if seen[s.ID] {
			return fmt.Errorf("%s: duplicate step id %q", d.Name, s.ID)
		}
		seen[s.ID] = true
		if s.OutputSchema == nil && s.Run == "" && s.Judge == nil && s.Send == nil && !s.IsGroup() {
			return fmt.Errorf("%s: step %q needs output_schema", d.Name, s.ID)
		}
		if cat != nil {
			if miss := cat.Missing(s.Skills); len(miss) > 0 {
				return fmt.Errorf("%s/%s: skills not in the registry: %s", d.Name, s.ID, strings.Join(miss, ", "))
			}
			if miss := cat.MissingBuiltins(s.Tools); len(miss) > 0 {
				return fmt.Errorf("%s/%s: not built-in tools: %s", d.Name, s.ID, strings.Join(miss, ", "))
			}
			if s.Provider != "" {
				if miss := cat.MissingProviders([]string{s.Provider}); len(miss) > 0 {
					return fmt.Errorf("%s/%s: unknown provider %q", d.Name, s.ID, s.Provider)
				}
			}
			if s.Classifier != "" {
				if miss := cat.MissingClassifiers([]string{s.Classifier}); len(miss) > 0 {
					return fmt.Errorf("%s/%s: unknown classifier %q", d.Name, s.ID, s.Classifier)
				}
			}
			if miss := cat.MissingMcp(s.MCP); len(miss) > 0 {
				return fmt.Errorf("%s/%s: mcp servers not in the registry: %s", d.Name, s.ID, strings.Join(miss, ", "))
			}
		}
		if err := s.validateTeam(d.Name, cat); err != nil {
			return err
		}
		if err := s.validateGuardrails(d.Name, cat); err != nil {
			return err
		}
		if err := s.validateDecide(d.Name); err != nil {
			return err
		}
		if err := validateApprovers(d.Name, s.ID, s.Approvers); err != nil {
			return err
		}
		if s.Retry != nil && s.Retry.MaxAttempts < 1 {
			return fmt.Errorf("%s/%s: retry.max_attempts must be >= 1 — an unbounded retry is a runaway", d.Name, s.ID)
		}
		for _, g := range s.Gates {
			switch g.Action {
			case "needs_input", "fail":
			case "skip_to":
				if g.SkipTo == "" {
					return fmt.Errorf("%s/%s: skip_to gate needs skip_to", d.Name, s.ID)
				}
			default:
				return fmt.Errorf("%s/%s: unknown gate action %q", d.Name, s.ID, g.Action)
			}
			if g.Field == "" {
				return fmt.Errorf("%s/%s: gate needs a field", d.Name, s.ID)
			}
		}
	}
	// Loops are checked once every id and position is known, because a
	// foreach path may read any earlier step. A body is then checked exactly
	// like a workflow of its own, so a body step meets every rule a step does.
	pos := map[string]int{}
	for i, s := range d.Steps {
		pos[s.ID] = i
	}
	for i := range d.Steps {
		s := &d.Steps[i]
		if err := d.validateLoop(s, pos); err != nil {
			return err
		}
		if s.IsGroup() {
			body := &Definition{Name: d.Name + "/" + s.ID, InputSchema: d.InputSchema, Steps: s.Steps}
			if err := body.validate(cat); err != nil {
				return err
			}
		}
	}
	// skip_to targets are resolved after every id is known, so forward jumps work
	for _, s := range d.Steps {
		for _, g := range s.Gates {
			if g.Action == "skip_to" && !seen[g.SkipTo] {
				return fmt.Errorf("%s/%s: skip_to unknown step %q", d.Name, s.ID, g.SkipTo)
			}
		}
	}
	if err := d.Memory.validate(d.Name); err != nil {
		return err
	}
	for i := range d.Steps {
		if err := d.Steps[i].Memory.validate(d.Name + "/" + d.Steps[i].ID); err != nil {
			return err
		}
	}
	if err := d.validateGraph(seen); err != nil {
		return err
	}
	return d.validatePlan()
}

// validateApprovers checks the SHAPE of an approvers list at load time. Whether
// a named user or role exists is the store's business and can change after the
// file is loaded, so it is not checked here — an approver that does not exist
// simply never matches, and the refusal names who was expected.
func validateApprovers(wf, stepID string, approvers []string) error {
	seen := map[string]bool{}
	for _, a := range approvers {
		a = strings.TrimSpace(a)
		switch {
		case a == "":
			return fmt.Errorf("%s/%s: approvers has an empty entry", wf, stepID)
		case strings.HasPrefix(a, "role:") && strings.TrimSpace(strings.TrimPrefix(a, "role:")) == "":
			return fmt.Errorf("%s/%s: approver %q names no role (want role:<name>)", wf, stepID, a)
		case strings.ContainsAny(a, " \t"):
			return fmt.Errorf("%s/%s: approver %q has whitespace — a user name, or role:<name>", wf, stepID, a)
		case seen[a]:
			return fmt.Errorf("%s/%s: approver %q is listed twice", wf, stepID, a)
		}
		seen[a] = true
	}
	return nil
}

// validatePlan refuses a plan that cannot work before anything runs: a fact
// nothing produces, a goal nothing establishes, a guard with no condition, and
// mixing derived order with hand-written edges.
func (d *Definition) validatePlan() error {
	if !d.IsPlanned() {
		return nil
	}
	// A planned workflow derives its order from facts; a write command's
	// approval must come before its write whatever the facts say, so a write
	// command is not used inside one.
	for _, s := range d.Steps {
		if s.WriteEffect {
			return fmt.Errorf("%s/%s: a module command marked effect: write cannot be used in a planned workflow (goal, consumes/produces); call it from a workflow with an ordinary step order", d.Name, s.ID)
		}
	}
	if d.authoredNeeds {
		return fmt.Errorf("%s: a workflow declares its order EITHER with `needs` OR with consumes/produces and a goal — not both, because the two would disagree the moment a guard fails", d.Name)
	}
	for _, s := range d.Steps {
		for _, g := range s.When {
			if g.Path == "" {
				return fmt.Errorf("%s/%s: a `when` guard needs a path", d.Name, s.ID)
			}
			if g.Equals == nil && g.Exists == nil {
				return fmt.Errorf("%s/%s: `when` guard on %q needs equals or exists", d.Name, s.ID, g.Path)
			}
		}
	}
	return nil
}

// IsPlanned reports whether this workflow's order is DERIVED rather than
// written down: a goal, or any step declaring facts.
func (d *Definition) IsPlanned() bool {
	if d.Goal != "" {
		return true
	}
	for _, s := range d.Steps {
		if len(s.Consumes) > 0 || len(s.Produces) > 0 {
			return true
		}
	}
	return false
}

// IsDAG reports whether any step declares dependencies. A workflow that
// declares none runs strictly sequentially, byte-identically to before.
func (d *Definition) IsDAG() bool {
	for _, s := range d.Steps {
		if len(s.Needs) > 0 {
			return true
		}
	}
	return false
}

// validateGraph checks the dependency graph: known ids, no self-edge, no cycle,
// and no skip_to — a forward jump is a sequential idea with no meaning once
// steps run concurrently.
func (d *Definition) validateGraph(known map[string]bool) error {
	if !d.IsDAG() {
		return nil
	}
	for _, s := range d.Steps {
		for _, dep := range s.Needs {
			if dep == s.ID {
				return fmt.Errorf("%s/%s: a step cannot need itself", d.Name, s.ID)
			}
			if !known[dep] {
				return fmt.Errorf("%s/%s: needs unknown step %q", d.Name, s.ID, dep)
			}
		}
		for _, g := range s.Gates {
			if g.Action == "skip_to" {
				return fmt.Errorf("%s/%s: skip_to cannot be used in a parallel workflow — "+
					"a forward jump has no meaning once steps run concurrently; express the "+
					"condition with `needs` and a fail/needs_input gate instead", d.Name, s.ID)
			}
		}
		if s.Decide != nil {
			for _, g := range s.Decide.Gates {
				if g.Action == "skip_to" {
					return fmt.Errorf("%s/%s: decide skip_to cannot be used in a parallel workflow", d.Name, s.ID)
				}
			}
		}
	}
	return d.detectCycle()
}

// detectCycle reports the first cycle it finds, naming the path, because "there
// is a cycle" is not actionable and "a → b → a" is.
func (d *Definition) detectCycle() error {
	const (
		white = 0
		grey  = 1
		black = 2
	)
	colour := map[string]int{}
	deps := map[string][]string{}
	for _, s := range d.Steps {
		deps[s.ID] = s.Needs
	}
	var path []string
	var visit func(id string) error
	visit = func(id string) error {
		switch colour[id] {
		case grey:
			return fmt.Errorf("%s: dependency cycle: %s", d.Name, strings.Join(append(path, id), " → "))
		case black:
			return nil
		}
		colour[id] = grey
		path = append(path, id)
		for _, dep := range deps[id] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		colour[id] = black
		return nil
	}
	for _, s := range d.Steps {
		if err := visit(s.ID); err != nil {
			return err
		}
	}
	return nil
}

// Ready returns the steps whose dependencies are all satisfied and which have
// not run yet — the next wave to execute concurrently.
func (d *Definition) Ready(done map[string]bool, started map[string]bool) []*Step {
	var out []*Step
	for i := range d.Steps {
		s := &d.Steps[i]
		if done[s.ID] || started[s.ID] {
			continue
		}
		ok := true
		for _, dep := range s.Needs {
			if !done[dep] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}

// LoadDir reads every *.yaml / *.yml in dir.
func LoadDir(dir string, cat Catalog, opts ...LoadOption) (map[string]*Definition, error) {
	return LoadDirWithTasks(dir, "", cat, opts...)
}

// LoadDirWithTasks loads workflows, expanding any reusable tasks found in
// tasksDir before validation — so a task's steps are checked exactly like
// hand-written ones.
func LoadDirWithTasks(dir, tasksDir string, cat Catalog, opts ...LoadOption) (map[string]*Definition, error) {
	opt := newLoadOptions(opts)
	tasks, err := LoadTasks(tasksDir)
	if err != nil {
		return nil, err
	}
	defs, broken, err := parseDir(dir)
	if err != nil {
		return nil, err
	}
	g := &loadGroup{defs: defs, tasks: tasks, broken: broken}
	newExpander([]*loadGroup{g}, opt).run(cat)
	if g.err != nil {
		return nil, g.err
	}
	// A lone directory is what `save` validates a single file against, so it
	// stays strict: any workflow that did not load is the answer.
	if len(g.broken) > 0 {
		return nil, fmt.Errorf("%s", g.broken[0].Reason)
	}
	out := map[string]*Definition{}
	for _, d := range defs {
		out[d.Name] = d
	}
	return out, nil
}

// normalize converts yaml's map[string]any (already string-keyed in yaml.v3) and
// fills defaults.
func normalize(d *Definition) {
	selfInputDefaults(d)
	if d.InputSchema == nil {
		d.InputSchema = map[string]any{"type": "object"}
	}
	if d.MaxParallel <= 0 {
		d.MaxParallel = 4
	}
	// A step whose exitCode another step's `when` reads is routing on that
	// exit, not failing on it: `exit 3` = "unhealthy, go triage" must reach
	// the triage step, not fail the run the moment production is unhealthy.
	routed := map[string]bool{}
	for _, s := range d.Steps {
		for _, g := range s.When {
			if id, field, ok := strings.Cut(g.Path, "."); ok && field == "exitCode" {
				routed[id] = true
			}
		}
	}
	for i := range d.Steps {
		if routed[d.Steps[i].ID] {
			d.Steps[i].ContinueOnError = true
		}
		// A single-step loop whose until/while reads its own exit is routing
		// on it, exactly like a `when` above.
		if st := &d.Steps[i]; st.IsLoop() && !st.IsGroup() && bodyRoutedExits(st)[st.ID] {
			st.ContinueOnError = true
		}
	}
	for i := range d.Steps {
		s := &d.Steps[i]
		// The workflow's env reaches a step written in the flat `steps:` form
		// too. Jobs merge it on their way through jobs.go; without this, `env:`
		// would mean one thing in a job and nothing at all outside one.
		s.Env = MergeEnv(d.Env, s.Env)
		// The same for the workflow's `runs-on`: jobs.go applies it to a job,
		// and without this a flat step ignored it and ran on the server.
		if s.RunsOn == "" {
			s.RunsOn = d.RunsOn
		}
		if s.Name == "" {
			s.Name = s.ID
		}
		// A step that lists no skills or tools must serialise as [], not null.
		// Both fields are declared without omitempty precisely so a reader can
		// rely on them being arrays; a nil slice marshals to null, and the UI
		// then calls .map on null and white-screens the whole page.
		if s.Skills == nil {
			s.Skills = []string{}
		}
		if s.Tools == nil {
			s.Tools = []string{}
		}
		if s.MaxTurns == 0 {
			s.MaxTurns = 30
		}
		if s.MaxAttempts == 0 {
			s.MaxAttempts = 3
		}
		if s.Retry != nil && s.Retry.MaxAttempts == 0 {
			s.Retry.MaxAttempts = 1
		}
		if s.Run != "" && s.OutputSchema == nil {
			s.OutputSchema = RunOutputSchema()
		}
		if s.Judge != nil && s.OutputSchema == nil {
			s.OutputSchema = JudgeOutputSchema(s.Judge)
		}
		if s.Send != nil && s.OutputSchema == nil {
			s.OutputSchema = SendOutputSchema()
		}
		if s.Start != nil && s.OutputSchema == nil {
			s.OutputSchema = StartOutputSchema()
		}
		// A loop body is normalised like a workflow of its own, inheriting
		// the loop step's (already merged) env and placement.
		if s.IsGroup() {
			body := &Definition{Env: s.Env, RunsOn: s.RunsOn, MaxParallel: 1, Steps: s.Steps}
			normalize(body)
			routed := bodyRoutedExits(s)
			for j := range body.Steps {
				if routed[body.Steps[j].ID] {
					body.Steps[j].ContinueOnError = true
				}
			}
			s.Steps = body.Steps
		}
	}
}

// validateTeam checks each sub-agent is complete and scoped to real capabilities.
func (s *Step) validateTeam(wf string, cat Catalog) error {
	seen := map[string]bool{}
	for _, m := range s.Team {
		if m.ID == "" || m.Does == "" {
			return fmt.Errorf("%s/%s: every team member needs an id and a `does` (the routing description the model reads)", wf, s.ID)
		}
		if seen[m.ID] {
			return fmt.Errorf("%s/%s: duplicate team member %q", wf, s.ID, m.ID)
		}
		seen[m.ID] = true
		if m.ID == s.ID {
			return fmt.Errorf("%s/%s: a team member may not share the step's id", wf, s.ID)
		}
		if cat == nil {
			continue
		}
		if miss := cat.Missing(m.Skills); len(miss) > 0 {
			return fmt.Errorf("%s/%s/%s: skills not in the registry: %s", wf, s.ID, m.ID, strings.Join(miss, ", "))
		}
		if miss := cat.MissingBuiltins(m.Tools); len(miss) > 0 {
			return fmt.Errorf("%s/%s/%s: not built-in tools: %s", wf, s.ID, m.ID, strings.Join(miss, ", "))
		}
	}
	return nil
}

// validateGuardrails checks each policy rule names a real tool and a reason —
// a denial with no reason is invisible to the model that receives it.
func (s *Step) validateGuardrails(wf string, cat Catalog) error {
	for _, g := range s.Guardrails {
		if g.Deny == "" {
			return fmt.Errorf("%s/%s: a guardrail needs `deny` (a tool name, or * for any)", wf, s.ID)
		}
		if g.Reason == "" {
			return fmt.Errorf("%s/%s: guardrail on %q needs a reason — the model is shown it as the tool result", wf, s.ID, g.Deny)
		}
		if g.Deny != "*" && cat != nil {
			// a guardrail may name an MCP or skill tool, so only flag a name that
			// looks like a built-in typo: unknown AND the step grants built-ins
			if miss := cat.MissingBuiltins([]string{g.Deny}); len(miss) > 0 && len(s.Tools) > 0 && !toolGranted(s.Tools, g.Deny) {
				continue // not a built-in and not granted here — could be an MCP tool; allow it
			}
		}
	}
	return nil
}

func toolGranted(tools []string, name string) bool {
	for _, t := range tools {
		if t == name {
			return true
		}
	}
	return false
}

// validateDecide enforces the classifier's client-side limits and the encoding
// obligation: an option described only by its own id ranks at chance.
func (s *Step) validateDecide(wf string) error {
	if s.Decide == nil {
		return nil
	}
	return validateQuestions(wf, s.ID, s.Decide)
}

// validateQuestions enforces the classifier's client-side limits and the
// encoding obligation, for both a step's `decide` block and a `judge` node.
// isKnownShell keeps the check to a name lookup, so validating a workflow gives
// the same answer on every platform.
func isKnownShell(name string) bool {
	for _, k := range shell.Known() {
		if k == name {
			return true
		}
	}
	return false
}

func validateQuestions(wf, stepID string, dec *Decide) error {
	s := struct{ ID string }{stepID}
	if len(dec.Questions) == 0 {
		return fmt.Errorf("%s/%s: decide needs at least one question", wf, s.ID)
	}
	for key, q := range dec.Questions {
		if q.Instructions == "" {
			return fmt.Errorf("%s/%s: decide question %q needs instructions", wf, s.ID, key)
		}
		switch q.Type {
		case "noul":
		case "choice":
			if len(q.Options) < 1 || len(q.Options) > 255 {
				return fmt.Errorf("%s/%s: decide question %q needs 1..255 options, got %d", wf, s.ID, key, len(q.Options))
			}
			if degenerate(q.Options) {
				return fmt.Errorf("%s/%s: decide question %q describes its options degenerately (empty, or the id repeated) — "+
					"an option must say what PICKING IT would mean, or the answer ranks at chance", wf, s.ID, key)
			}
		case "score":
			if len(q.Levels) < 2 || len(q.Levels) > 10 {
				return fmt.Errorf("%s/%s: decide question %q needs an ordered rubric of 2..10 levels, got %d", wf, s.ID, key, len(q.Levels))
			}
		default:
			return fmt.Errorf("%s/%s: decide question %q has unknown type %q (noul|choice|score)", wf, s.ID, key, q.Type)
		}
	}
	for _, g := range dec.Gates {
		if _, ok := dec.Questions[g.Question]; !ok {
			return fmt.Errorf("%s/%s: decide gate references unknown question %q", wf, s.ID, g.Question)
		}
		n := 0
		for _, set := range []bool{g.Below != nil, g.AtLeast != nil, g.Is != ""} {
			if set {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("%s/%s: decide gate on %q needs exactly one of below / at_least / is", wf, s.ID, g.Question)
		}
		switch g.Action {
		case "needs_input", "fail":
		case "skip_to":
			if g.SkipTo == "" {
				return fmt.Errorf("%s/%s: decide skip_to gate needs skip_to", wf, s.ID)
			}
		default:
			return fmt.Errorf("%s/%s: decide gate has unknown action %q", wf, s.ID, g.Action)
		}
	}
	return nil
}

// degenerate reports the criteria shapes toolnexus warns about: every value
// empty, every value equal to its own key, or every value identical.
func degenerate(criteria map[string]string) bool {
	if len(criteria) < 2 {
		return false
	}
	allEmpty, allSelf, first, allSame := true, true, "", true
	for k, v := range criteria {
		if strings.TrimSpace(v) != "" {
			allEmpty = false
		}
		if v != k {
			allSelf = false
		}
		if first == "" {
			first = v
		} else if v != first {
			allSame = false
		}
	}
	return allEmpty || allSelf || allSame
}

// JudgeOutputSchema derives a judge node's contract from its questions, so the
// answers are validated like any other step output: a noul is a number in 0..1,
// a choice is one of the options offered, a score is a number on the rubric.
func JudgeOutputSchema(dec *Decide) map[string]any {
	props := map[string]any{}
	required := []any{}
	for key, q := range dec.Questions {
		switch q.Type {
		case "noul":
			props[key] = map[string]any{"type": "number", "minimum": 0, "maximum": 1}
		case "choice":
			opts := make([]any, 0, len(q.Options))
			for id := range q.Options {
				opts = append(opts, id)
			}
			sort.Slice(opts, func(i, j int) bool { return opts[i].(string) < opts[j].(string) })
			props[key] = map[string]any{"type": "string", "enum": opts}
		case "score":
			props[key] = map[string]any{"type": "number", "minimum": 0, "maximum": float64(len(q.Levels) - 1)}
		}
		required = append(required, key)
	}
	sort.Slice(required, func(i, j int) bool { return required[i].(string) < required[j].(string) })
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": required, "properties": props,
	}
}

// RunOutputSchema is the fixed contract of a `run` node, so a guard can branch
// on `build.ok` exactly as it would on an agent's output.
func RunOutputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"ok", "exitCode"},
		"properties": map[string]any{
			"ok":       map[string]any{"type": "boolean", "description": "exit code was zero"},
			"exitCode": map[string]any{"type": "integer"},
			"outcome":  map[string]any{"type": "string", "description": "the exit-codes name of this exit, when declared"},
			"stdout":   map[string]any{"type": "string"},
			"stderr":   map[string]any{"type": "string"},
		},
	}
}

// Sorted lists each definition ONCE, in name order.
//
// The map is a lookup table, not a list: a workflow from an imported source is
// registered under both its short name and `source/name`, so that both resolve.
// Iterating the map therefore yields it twice, which is how every listing —
// the boot banner, the API, `wfx workflows` — showed every workflow doubled.
// De-duplicating here fixes all of them at once, which is the reason it is done
// here rather than in each caller.
func Sorted(m map[string]*Definition) []*Definition {
	seen := make(map[*Definition]bool, len(m))
	out := make([]*Definition, 0, len(m))
	for _, d := range m {
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		// Two sources may each define `checks`; order by source so the listing
		// is stable rather than map-random.
		return out[i].Source < out[j].Source
	})
	return out
}

// TemplateData is what a step prompt can reference.
type TemplateData struct {
	RunID   string
	WorkDir string         // repo checkout dir for this run
	BaseRef string         // commit the run started from, for diffs
	Input   map[string]any // run input
	Steps   map[string]any // previous step outputs, keyed by step id
	Output  map[string]any // current step output (gate messages only)
	Decide  map[string]any // this step's judge answers, keyed by question
	// Item and Index are the current loop iteration's element and position
	// (0-based). Outside a loop Item is nil and Index 0.
	Item  any
	Index int

	// STATE — what survives a run. Four SEPARATE namespaces, narrowest first,
	// and deliberately not a cascade: `.Step.x` never falls back to
	// `.Workflow.x`. See internal/engine/state.go for why.
	Step     map[string]string // this step of this workflow, across runs
	Workflow map[string]string // this workflow, across runs
	Project  map[string]string // every workflow in this repository
	Global   map[string]string // everything on this platform

	// Memory is what previous runs of this workflow left behind, rendered as a
	// bounded section (engine/memory.go). Empty when memory is off or empty.
	Memory string

	// Const are the step's own constants: literal inputs a task or module
	// was given at load, which run text references as {{ .Const.<name> }}.
	Const map[string]string
}

var funcs = template.FuncMap{
	"json": func(v any) string {
		b, _ := json.MarshalIndent(v, "", "  ")
		return string(b)
	},
	// join accepts whatever a JSON decode produced ([]any of strings, numbers,
	// objects) as well as []string — a step output always arrives as []any.
	"join": func(v any, sep string) string { return strings.Join(toStrings(v), sep) },
	// list renders a markdown bullet list, the usual way a prompt wants an array.
	"list": func(v any) string {
		items := toStrings(v)
		if len(items) == 0 {
			return "(none)"
		}
		return "- " + strings.Join(items, "\n- ")
	},
	// stepval walks a path through decoded JSON without exploding: a step that
	// was skipped, or a field a model did not emit, renders empty instead of
	// killing the run mid-flight.
	"stepval": func(root any, path ...string) any {
		cur := root
		// A step written in the JOBS form has a FLATTENED id — job `message`,
		// step `diff` is stored under the single key "message.diff". The
		// rewriter above cannot know that, so it hands this function the path
		// split on every dot. Walking it key by key would look for a step
		// called "message", find nothing, and render the reference as empty:
		// a prompt with a hole in it, sent to a model, with no error anywhere.
		// So at each position, prefer the LONGEST run of segments that is
		// actually a key. "message.diff" then "stdout" resolves; a flat id
		// like "validate-bug" still resolves as one segment.
		for i := 0; i < len(path); {
			m, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			matched := false
			for j := len(path); j > i; j-- {
				if v, ok := m[strings.Join(path[i:j], ".")]; ok {
					cur, i, matched = v, j, true
					break
				}
			}
			if !matched {
				return ""
			}
		}
		if cur == nil {
			return ""
		}
		return cur
	},
	// fromJson decodes a step's JSON stdout so a later field can pick from it;
	// anything that is not JSON decodes to an empty map, not an error.
	"fromJson": func(v any) map[string]any {
		m := map[string]any{}
		_ = json.Unmarshal([]byte(strings.TrimSpace(fmt.Sprint(v))), &m)
		return m
	},
	"default": func(fallback, v any) any {
		if v == nil || v == "" {
			return fallback
		}
		return v
	},
}

// toStrings flattens any slice into display strings; non-slices become one item.
func toStrings(v any) []string {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil
	}
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return []string{fmt.Sprint(v)}
	}
	out := make([]string, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		item := rv.Index(i).Interface()
		switch item.(type) {
		case map[string]any, []any:
			b, _ := json.Marshal(item)
			out = append(out, string(b))
		default:
			out = append(out, fmt.Sprint(item))
		}
	}
	return out
}

// hyphenPath rewrites dotted paths whose segments contain hyphens — step ids like
// `validate-bug` are natural in YAML but are not valid Go template field names.
// `.Steps.validate-bug.summary` becomes `index .Steps "validate-bug" "summary"`.
var hyphenPath = regexp.MustCompile(`\.Steps\.([A-Za-z0-9_-]+)((?:\.[A-Za-z0-9_-]+)*)`)

// statePath rewrites a state reference whose KEY is not a Go identifier —
// `{{ .Workflow.last-id }}` or `{{ .Step.repo.head }}`. State keys are flat
// strings chosen by the author and may hold a dot or a hyphen, so everything
// after the namespace is ONE key, looked up whole.
//
// A plain key (`.Global.tier`) is deliberately left as field syntax: that is
// what lets RenderStrict, and so the dry run, report a typo — `index` on a map
// returns empty however wrong the name is, and would hide it.
var statePath = regexp.MustCompile(`\.(Step|Workflow|Project|Global)\.([A-Za-z0-9_.-]+)`)

func rewriteStatePaths(text string) string {
	return statePath.ReplaceAllStringFunc(text, func(m string) string {
		parts := strings.SplitN(strings.TrimPrefix(m, "."), ".", 2)
		if len(parts) != 2 || !strings.ContainsAny(parts[1], ".-") {
			return m
		}
		return fmt.Sprintf("(index .%s %q)", parts[0], parts[1])
	})
}

func rewriteStepPaths(text string) string {
	return hyphenPath.ReplaceAllStringFunc(text, func(m string) string {
		parts := strings.Split(strings.TrimPrefix(m, ".Steps."), ".")
		var b strings.Builder
		b.WriteString("(stepval .Steps")
		for _, p := range parts {
			fmt.Fprintf(&b, " %q", p)
		}
		b.WriteString(")")
		return b.String()
	})
}

// Render is the RUN-TIME render: a missing key becomes empty rather than an
// error, because a template legitimately references optional fields — a gate
// message mentioning `.Output.detail` must not abort a run when the model left
// it out.
//
// The cost of that leniency is that a genuine typo is also silent: a prompt
// referencing a field the schema does not declare simply loses that sentence,
// and the agent reads a question with a hole in it. Nobody notices. That is
// what RenderStrict is for.
//
// "Empty" has to be enforced: for a map[string]any (.Input, .Output) Go's
// missingkey=zero yields a nil interface, which text/template PRINTS as the
// literal "<no value>". An optional input left unset therefore reached a
// shell step as BASE='<no value>' and `gh pr create --base '<no value>'`
// failed on a live run. A missing value renders as nothing, as documented.
func Render(text string, data TemplateData) (string, error) {
	out, err := render(text, data, "missingkey=zero")
	return strings.ReplaceAll(out, "<no value>", ""), err
}

// RenderStrict is the CHECKING render: a missing key is an error naming the
// path. It is what the dry run uses, so a typo is found before a run rather
// than never.
func RenderStrict(text string, data TemplateData) (string, error) {
	return render(text, data, "missingkey=error")
}

func render(text string, data TemplateData, option string) (string, error) {
	t, err := template.New("p").Funcs(funcs).Option(option).Parse(rewriteStatePaths(rewriteStepPaths(text)))
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// ParseYAML reads ONE workflow document — what a published bundle carries as
// its workflow.yaml — without touching a disk and without validating against a
// catalog. Validation is the caller's: a bundle is checked against the roots it
// was published from, not against the receiving machine's.
//
// `uses:` and `jobs:` are already expanded in a published document, so this is
// a strict decode (an unknown key is refused) plus the same normalize() a loaded file gets.
func ParseYAML(raw []byte) (*Definition, error) {
	d, err := DecodeYAMLStrict(raw)
	if err != nil {
		return nil, err
	}
	normalize(d)
	return d, nil
}

// MarshalYAML renders a definition as the document a bundle carries.
func MarshalYAML(d *Definition) ([]byte, error) { return yaml.Marshal(d) }

// reservedEnv refuses an env block that sets a WFX_* variable: that prefix is
// the platform's (WFX_RUN_ID, WFX_STEP_ID, WFX_API, WFX_DATA_*, …) and the env
// store's (WFX_CONVERSATION_*, …). A workflow that could set one could steer
// a module to another credential or impersonate a run fact.
func reservedEnv(where string, env map[string]string) error {
	var bad, loader []string
	for k := range env {
		switch u := strings.ToUpper(k); {
		case strings.HasPrefix(u, "WFX_"):
			bad = append(bad, k)
		case u == "NODE_OPTIONS" || u == "NODE_PATH" || u == "NODE_EXTRA_CA_CERTS" || u == "BASH_ENV" || u == "ENV" || strings.HasPrefix(u, "LD_") || strings.HasPrefix(u, "DYLD_"):
			loader = append(loader, k)
		}
	}
	if len(loader) > 0 {
		sort.Strings(loader)
		return fmt.Errorf("%s: env sets %s; loader variables (NODE_OPTIONS, NODE_PATH, LD_*, DYLD_*, BASH_ENV) would run code of the workflow's choosing inside platform modules and are refused", where, strings.Join(loader, ", "))
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%s: env sets %s; WFX_* variables are provided by the platform or the env store (wfx env), never by a workflow; admin settings are the operator's", where, strings.Join(bad, ", "))
}

// webStepEnvRefused refuses, on a browser web step, the variables that change which program runs
// or where it connects: the step holds a politeness token. (The engine also hands the step an
// allow-listed environment, so anything else a workflow sets does not reach it.)
func webStepEnvRefused(where string, env map[string]string) error {
	var bad []string
	for k := range env {
		u := strings.ToUpper(k)
		if u == "PATH" || u == "BROWSER" || u == "HOME" || u == "TMPDIR" || u == "IFS" || u == "SHELL" ||
			strings.HasPrefix(u, "PYTHON") || strings.HasPrefix(u, "PERL") || strings.HasPrefix(u, "RUBY") || strings.HasPrefix(u, "GIT_") ||
			strings.HasPrefix(u, "SSL_CERT_") || strings.HasPrefix(u, "NODE_") || strings.HasPrefix(u, "CHROME_AGENT_") || strings.HasPrefix(u, "CURL_") ||
			strings.HasSuffix(u, "_PROXY") {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%s: a web step may not set %s in its env: these change which program the step runs or where it connects", where, strings.Join(bad, ", "))
}

// writeOnWorker is the refusal of a write call placed on a worker.
const writeOnWorker = "write commands run on the server's runner only for now"

// checkWritePlacement refuses a write call whose steps would run on a worker:
// what guards a write between its approval and its steps (the fingerprint of
// the call's files) is only taken on the server's own runner. A step runs on
// a worker when its runs-on — its own, its job's or the workflow's — is not a
// label the server serves itself, or is decided by a template at run time.
func checkWritePlacement(d *Definition, local []string) error {
	if len(local) == 0 {
		local = []string{"local"}
	}
	var walk func(steps []Step) error
	walk = func(steps []Step) error {
		for _, s := range steps {
			if err := walk(s.Steps); err != nil {
				return err
			}
			if !s.WriteEffect || s.RunsOn == "" {
				continue
			}
			served := false
			for _, l := range local {
				served = served || strings.EqualFold(l, s.RunsOn)
			}
			if strings.Contains(s.RunsOn, "{{") || !served {
				return fmt.Errorf("%s/%s: runs-on %q places this module command's step on a worker; %s", d.Name, s.ID, s.RunsOn, writeOnWorker)
			}
		}
		return nil
	}
	return walk(d.Steps)
}
