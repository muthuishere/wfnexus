package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	tn "github.com/muthuishere/toolnexus/golang"
	"github.com/muthuishere/toolnexus/golang/agents"

	"github.com/muthuishere/wfnexus/apps/api/internal/model"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

const maxEventOutput = 4000

// stepResult is what one step's agent produced.
type stepResult struct {
	// Output is the schema-validated submission; nil when the step parked.
	Output map[string]any
	// Pending is the human question the step suspended on, if any.
	Pending *tn.Request
	// What the step cost and said. Carried on the result rather than written
	// straight to the store, because the same function runs on a worker that
	// has no store to write to.
	Turns       int
	RawText     string
	TotalTokens int
}

// executeStep runs ONE workflow step as a toolnexus agent and returns its
// schema-validated output.
//
// The step is a whole agent, not a prompt: its own soul, its scoped skills and
// tools, an optional sub-agent team it may delegate to, policy guardrails, and
// a budget. It runs on the AGENTS RUNTIME rather than the plain loop, because
// guardrails and teams exist only there (spikes/02, spikes/01).
//
// The output contract is enforced inside the loop: the step's JSON schema is
// the input schema of a native `submit_output` tool; a rejected submission
// returns the validation errors as the tool result so the model self-corrects,
// and a Completion gate refuses `done` until one was accepted.
func (e *Engine) executeStep(ctx context.Context, runID uuid.UUID, def *workflow.Definition, step *workflow.Step, data workflow.TemplateData) (stepResult, error) {
	prompt, err := workflow.Render(step.Prompt, data)
	if err != nil {
		return stepResult{}, fmt.Errorf("render prompt: %w", err)
	}
	// What previous runs of this workflow learned, unless the prompt placed
	// `{{ .Memory }}` itself or memory is off for this step (memory.go).
	prompt = withMemoryInPrompt(prompt, step, data.Memory)
	// Answers to this step's earlier ask_human questions (answers.go).
	prompt = withAnswersInPrompt(prompt, stepAnswers(data.Input, step.ID))
	// Where it runs is the step's own `runs-on`, exactly as for a `run:` step.
	// A step placed on a worker executes THERE — the same agent, the same
	// skills, the same schema gate — against that machine's toolchain.
	if !e.servesLocally(step.RunsOn) {
		return e.runAgentRemotely(ctx, runID, def, step, prompt, data)
	}
	e.setStep(ctx, runID, step.ID, model.StepPatch{
		Status: str("running"), Prompt: str(prompt), StartedAt: now(), Error: str(""), ClearPending: true,
	})
	return e.runAgent(ctx, runID, def.Name, step, prompt, data.WorkDir, data.BaseRef)
}

// runAgent is the agent loop itself, with no run bookkeeping around it: the
// same code executes a step here and on a worker, which is the only way the
// two can be guaranteed to mean the same thing.
func (e *Engine) runAgent(ctx context.Context, runID uuid.UUID, wfName string, step *workflow.Step, prompt, workdir, baseRef string) (stepResult, error) {
	// Every agent output reports how sure it is (confidence.go).
	outSchema := withConfidence(step.OutputSchema)
	schema, err := compileSchema(wfName+"/"+step.ID, outSchema)
	if err != nil {
		return stepResult{}, fmt.Errorf("output_schema: %w", err)
	}

	// The accepted submission is captured here rather than read back off the
	// result: on success the final turn is a tool call, so Outcome.Text is
	// empty (spikes/06).
	var submitted map[string]any
	submit := tn.NativeTool("submit_output",
		"Submit the FINAL result of this step as JSON matching the required schema. Call exactly once when the work is complete. If it returns validation errors, fix them and call again.",
		outSchema,
		func(_ context.Context, args map[string]any) (string, error) {
			if err := validateJSON(schema, args); err != nil {
				return "", err
			}
			submitted = args
			return "accepted", nil
		})

	extra := []tn.Tool{submit}
	// ask_human is an ordinary allowlisted tool name (ADR 0021). The legacy
	// step-level boolean still grants it so shipped workflows keep running, but
	// it is announced as deprecated on the run's own event stream rather than
	// in a changelog nobody reads.
	if askHumanGranted(step) {
		if e.takesAction(step) {
			extra = append(extra, e.askHumanTool(ctx, runID, step))
		} else {
			// An analysis step never blocks on a person: the question is
			// recorded on the run and the agent proceeds on its best judgement.
			extra = append(extra, e.noteQuestionTool(ctx, runID, step))
		}
		if step.AskHuman && !toolNamed(step.Tools, skills.ToolAskHuman) {
			e.emit(ctx, runID, step.ID, "log", map[string]any{
				"text": "deprecated: `ask_human: true` on step " + step.ID +
					" — name `ask_human` in this step's `tools:` instead (ADR 0021)",
			})
		}
	}
	// Tools that reach back into this platform — the catalogues, validation, a
	// dry run — for a step whose job is to AUTHOR a workflow (authoring.go).
	// Granted only when the step names them, like every other tool.
	extra = append(extra, e.platformTools(step.Tools)...)
	// toolnexus's `memory` tool over this run's own workflow home — the
	// address comes from the run row; `memory: false` withholds it (memory.go).
	extra = append(extra, e.memoryTool(ctx, runID, wfName, step)...)

	// The whole cascade, resolved once for this step: the agent's bash tool and
	// its CLI provider must see the same environment a `run:` step would.
	env, err := e.stepEnv(ctx, runID, step, workdir)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %s: %w", step.ID, err)
	}
	// An organization's `bash` tool runs as the step user (stepuid.go): its
	// whole environment — the same cascade, resolved — goes to the helper in
	// a private file, so nothing rides in front of the command and the
	// server's environment is never inherited.
	secretPrefix, shellEnv := "", map[string]string{}
	if keys, err := e.keysFor(ctx, e.projectOfRun(ctx, runID)); err != nil {
		return stepResult{}, fmt.Errorf("step %s: %w", step.ID, err)
	} else if keys.isolated {
		sh, drop, err := e.orgBashShell(workdir, env, keys)
		if err != nil {
			return stepResult{}, fmt.Errorf("step %s: %w", step.ID, err)
		}
		defer drop()
		ctx = withOrgShell(ctx, sh)
	} else {
		// Sensitive values reach the agent's shell through a 0600 file
		// sourced by path, never written into the command the tool call
		// records (redact.go).
		var dropSecrets func()
		if secretPrefix, shellEnv, dropSecrets, err = e.secretEnvFile(runID, step.ID, env, e.redactions.sealedNames(runID)); err != nil {
			return stepResult{}, fmt.Errorf("step %s: %w", step.ID, err)
		}
		defer dropSecrets()
	}
	hooks := e.hooks(ctx, runID, step.ID, workdir, effectiveTurns(step), shellEnv, secretPrefix)

	// A step runs on its provider; when that provider cannot be reached it
	// falls back along the provider's own `fallback:` list and then the
	// server-wide one (model.fallback), so one broken provider is fixed for
	// every workflow in one place. "Cannot be reached" is narrow on purpose:
	// it does not resolve (key unset, binary missing) or it failed before the
	// model answered anything. A step that got ANY answer is never re-run
	// elsewhere — its workdir may already be changed.
	type attempt struct {
		res   agents.TaskResult
		rt    *agents.Runtime
		label string
		err   error
	}
	var usage *usageAccum
	try := func(step *workflow.Step) attempt {
		// Each attempt chains its own compaction hook onto its own copy.
		h := *hooks
		hooks := &h
		// The provider is resolved BEFORE the metric sink because the sink needs
		// its price: cost is computed as the tokens arrive, not reconstructed
		// afterwards from a log nobody reads back.
		keys, err := e.keysFor(ctx, e.projectOfRun(ctx, runID))
		if err != nil {
			return attempt{err: fmt.Errorf("step %s: %w", step.ID, err)}
		}
		prov, err := e.resolveLLMWithEnv(step, workdir, env, keys, func(s string) string { return e.scrubQuoted(runID, s) })
		if err != nil {
			return attempt{err: fmt.Errorf("step %s: %w", step.ID, err)}
		}
		defer prov.Close()
		// A cancelled or timed-out step must stop its agent NOW, not when the
		// in-flight turn returns: an ACP turn waiting on a stalled model held the
		// run's slot for its whole 15-minute timeout after the run was cancelled,
		// so queued runs behind it never started (2026-09-27). Close is safe to
		// call twice and from another goroutine.
		stopOnCancel := context.AfterFunc(ctx, prov.Close)
		defer stopOnCancel()

		// Every MetricEvent still lands in the append-only event log; it is now
		// ALSO folded into the step's aggregate and written on a bounded cadence,
		// so a running step reports progress (ADR 0020). Before this, `turns` and
		// `usage` were written once, at the end: a 29-call step showed turns=0
		// until the instant it finished.
		usage = newUsageAccum(prov.Price, func(u map[string]any, turns int) {
			e.setStep(ctx, runID, step.ID, model.StepPatch{Turns: intp(turns), Usage: mustJSON(u)})
		})
		// Which provider answered, so the metrics page can split spend by it
		// (the model id alone does not say: two providers serve the same one).
		usage.provider, _, _ = strings.Cut(prov.Label, "/")
		usage.reported = prov.Reported
		onMetric := func(m tn.MetricEvent) {
			e.emit(ctx, runID, step.ID, "metric", m)
			usage.record(m)
		}

		// A scripted transport (tests) wins over everything: it is how the wire is
		// held to zero network. Otherwise a local-process provider supplies its own.
		transport := e.transport
		if transport == nil {
			transport = prov.Transport
		}

		// Compaction is composed onto the SAME BeforeLLM seam the turn-budget
		// warning already uses, and goes first so the warning lands on the
		// compacted transcript. Off unless the step's budget names
		// `compact_at_tokens`; nil hook ⇒ chainBeforeLLM returns the warning alone.
		if compact := e.compactorHook(ctx, runID, step.ID, step, prov, transport, onMetric); compact != nil {
			hooks.BeforeLLM = chainBeforeLLM(compact, hooks.BeforeLLM)
		}

		ag, closeAgent, err := e.buildAgent(withStepRun(ctx, runID), step, workdir, e.mountRoots(runID), extra, hooks, onMetric)
		if err != nil {
			return attempt{err: err}
		}
		defer closeAgent()

		// The completion gate travels WITH the agent, so a delegated child inherits
		// it — which a host-side retry loop cannot do.
		ag.Spec.Completion = &agents.Completion{
			MaxAttempts: step.MaxAttempts,
			Verify: func(tn.RunResult) (bool, string) {
				if submitted != nil {
					return true, ""
				}
				return false, "you have not called submit_output with an accepted result yet; finish the work and call submit_output with JSON matching its schema"
			},
		}

		e.emit(ctx, runID, step.ID, "log", map[string]any{
			"text": fmt.Sprintf("agent %s → %s (skills=%v tools=%v team=%d guardrails=%d)",
				step.ID, prov.Label, step.Skills, step.Tools, len(step.Team), len(step.Guardrails)),
		})

		res, rt := ag.Run(agents.Options{
			LLM:       prov.LLM,
			Transport: transport,
		}, prompt)
		return attempt{res: res, rt: rt, label: prov.Label}
	}

	chain := e.providerChain(step)
	var a attempt
	for i, name := range chain {
		st := step
		if i > 0 {
			s := *step
			// `model:` selects within the provider it was written for and
			// means nothing inside a fallback.
			s.Provider, s.Model = name, ""
			st = &s
		}
		usage = nil
		a = try(st)
		reached := submitted != nil || (a.err == nil && (a.res.Status == "pending" || (usage != nil && usage.answered())))
		failed := a.err != nil || a.res.IsError || a.res.Status == "error"
		if reached || !failed || ctx.Err() != nil || i == len(chain)-1 {
			break
		}
		e.emit(ctx, runID, step.ID, "log", map[string]any{"text": e.fallbackLine(runID, name, chain[i+1], a.res.Text, a.err)})
	}
	if a.err != nil {
		return stepResult{}, a.err
	}
	res, rt := a.res, a.rt

	// TotalTokens is PARENT-ONLY; the sub-agent tree's spend lives on the
	// runtime (spikes/01), so billing must read the tree.
	totalTokens := res.TotalTokens
	if rt != nil {
		if tree := rt.UsageTokens(rt.Root); tree > totalTokens {
			totalTokens = tree
		}
	}
	// The final write. `totalTokens` keeps its old meaning and its old place —
	// the accumulator only counts what the LLM reported per call, so where the
	// runtime's whole-tree rollup is larger (a sub-agent team, spikes/01) that
	// larger number wins and the aggregate says so.
	final, turns := usage.final()
	if totalTokens > final["totalTokens"].(int) {
		final["totalTokens"] = totalTokens
		final["treeTokens"] = totalTokens
	}
	if res.Turns > turns {
		turns = res.Turns
	}
	e.setStep(ctx, runID, step.ID, model.StepPatch{
		Turns: intp(turns), RawText: str(res.Text), Usage: mustJSON(final),
	})
	e.saveArtifacts(ctx, runID, step.ID, workdir, baseRef, res)
	spent := stepResult{Turns: res.Turns, RawText: res.Text, TotalTokens: totalTokens}

	switch {
	case res.Status == "pending" && res.Pending != nil:
		// A durable halt: the Request is plain data, so the question outlives
		// this process and the answer may arrive hours later.
		spent.Pending = res.Pending
		return spent, nil
	case submitted != nil:
		spent.Output = ensureConfidence(submitted)
		return spent, nil
	case res.IsError || res.Status == "error":
		return stepResult{}, fmt.Errorf("step %s failed: %s", step.ID, e.scrubQuoted(runID, res.Text))
	default:
		// The runtime reports no structured limit, so the reason is stated in
		// full rather than guessed at (spikes/15).
		return stepResult{}, e.stoppedError(runID, step.ID, res.Status, res.Text)
	}
}

// fallbackLine is the log line for a provider that failed: its reply (or
// error) quoted, scrubbed whole and then cut.
func (e *Engine) fallbackLine(runID uuid.UUID, name, next, reply string, err error) string {
	why := e.clipScrubbed(runID, reply, 300)
	if err != nil {
		why = e.scrubQuoted(runID, err.Error())
	}
	return fmt.Sprintf("provider %s could not be reached (%s) — falling back to %s", orDefault(name), why, next)
}

// stoppedError is the error of an agent step that stopped without a valid
// result: its last reply quoted, scrubbed whole and then cut.
func (e *Engine) stoppedError(runID uuid.UUID, stepID, status, reply string) error {
	return fmt.Errorf("step %s stopped as %q without a valid result: %s", stepID, status, e.clipScrubbed(runID, reply, 500))
}

// askHumanGranted reports whether this step may interrupt a person: the tool
// named in `tools:` (the way it should be), or the deprecated boolean.
func askHumanGranted(step *workflow.Step) bool {
	return step.AskHuman || toolNamed(step.Tools, skills.ToolAskHuman)
}

func toolNamed(tools []string, name string) bool {
	for _, t := range tools {
		if t == name {
			return true
		}
	}
	return false
}

// askHumanTool lets the step's agent stop and ask. It suspends with a Request;
// with no WaitFor configured the run halts durably and the engine parks the run
// in needs_input. NativeTool cannot express this — its function never sees the
// ToolContext — so it is a raw Tool (spikes/03).
func (e *Engine) askHumanTool(ctx context.Context, runID uuid.UUID, step *workflow.Step) tn.Tool {
	answered := e.runStepAnswers(ctx, runID, step.ID)
	delivered := map[string]bool{}
	return tn.Tool{
		Name:        "ask_human",
		Description: "Ask the human operator a question and wait for their answer. Use only when you genuinely cannot proceed; the run pauses until they reply.",
		Source:      tn.SourceCustom,
		InputSchema: tn.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{"type": "string", "description": "What you need to know, in one sentence."},
				"why":      map[string]any{"type": "string", "description": "Why you cannot proceed without it."},
			},
			"required":             []any{"question"},
			"additionalProperties": false,
		},
		Execute: func(args map[string]any, tc *tn.ToolContext) (tn.ToolResult, error) {
			if tc != nil && tc.Answer != nil {
				// the post-Answer retry: only the pinned output key is read back
				out, _ := tc.Answer.Data[tn.RelayOutputKey].(string)
				if out == "" {
					out = "(the operator gave no answer)"
				}
				return tn.ToolResult{Output: out}, nil
			}
			q, _ := args["question"].(string)
			why, _ := args["why"].(string)
			// Already answered: deliver the answer instead of pausing again,
			// which would loop forever (reqsume-prod-watch, 2026-11). Asked
			// yet again after that, it is refused, never re-paused.
			if a, ok := answered[q]; ok {
				if delivered[q] {
					return tn.ToolResult{Output: "error: you already asked this and were answered (" + a + "). Do not ask again; act on the answer and call submit_output.", IsError: true}, nil
				}
				delivered[q] = true
				return tn.ToolResult{Output: a}, nil
			}
			return tn.Pending(tn.Request{
				ID:     uuid.NewString(),
				Kind:   "input",
				Prompt: q,
				Data:   map[string]any{"why": why, "step": step.ID},
			}), nil
		},
	}
}

// buildToolkit assembles a scoped toolkit: skills allowlist, builtin allowlist,
// MCP server allowlist. Scoping is the security model — an agent sees exactly
// what its YAML lists and nothing else.
func (e *Engine) buildToolkit(ctx context.Context, label string, skillNames, tools, mcp []string) (*tn.Toolkit, error) {
	opts := tn.Options{}
	if len(skillNames) > 0 {
		opts.SkillsDir = e.Skills().RootsFor(skillNames)
		if len(opts.SkillsDir) == 0 {
			return nil, fmt.Errorf("%s: none of the skills %v are in the registry", label, skillNames)
		}
		opts.SkillsFilter = map[string]bool{}
		for _, s := range skillNames {
			opts.SkillsFilter[s] = true
		}
	}
	builtins := skills.BuiltinAllowlist(tools)
	// An organization's step: `bash` runs as the step user and the file
	// tools are confined to the workspace by canonical path (stepuid.go).
	// Without that shell an organization's toolkit is not built at all.
	if sh, ok := orgShellFrom(ctx); ok {
		// Only the built-ins that do not touch this machine's files from
		// inside the server stay; `bash` (run as the run's uid) is how an
		// organization's agent reads and writes its workspace (hosted #42).
		builtins = withholdServerFileTools(builtins)
		builtins.Shell = sh.argv
		// the server's own cwd for the helper; the helper enters the
		// workspace itself (hooks put any other directory in the command)
		builtins.BaseDir = "/"
		builtins.ConfineToBaseDir = true
		// longer than the helper's own kill (killAfter), so a cancelled
		// command's whole tree is killed and reaped by the helper
		builtins.KillGraceMs = 5000
	} else if runID, ok := stepRunFrom(ctx); ok && usesBuiltins(tools) && e.runIsolated(ctx, runID) {
		return nil, fmt.Errorf("%s: an organization's agent tools run only as the step user", label)
	}
	opts.Builtins = builtins
	if len(mcp) > 0 {
		raw, err := os.ReadFile(e.cfg.McpConfig)
		if err != nil {
			return nil, fmt.Errorf("mcp config: %w", err)
		}
		var all map[string]any
		if err := json.Unmarshal(raw, &all); err != nil {
			return nil, fmt.Errorf("mcp config: %w", err)
		}
		servers, _ := all["mcpServers"].(map[string]any)
		keep := map[string]any{}
		for _, name := range mcp {
			s, ok := servers[name]
			if !ok {
				return nil, fmt.Errorf("%s: mcp server %q not in %s", label, name, e.cfg.McpConfig)
			}
			resolved, err := e.resolveMcpEnv(ctx, name, s)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", label, err)
			}
			keep[name] = resolved
		}
		opts.McpConfig = map[string]any{"mcpServers": keep}
	}
	return tn.CreateToolkit(ctx, opts)
}

// usesBuiltins says whether a tool list switches on any of toolnexus's own
// built-ins (bash, the file tools), which act on this machine.
func usesBuiltins(tools []string) bool {
	for _, n := range tools {
		if !skills.IsPlatformTool(n) {
			return true
		}
	}
	return false
}

// hooks stream the agent's activity into the run event log, pin bash to the
// run's workspace, and warn the agent when it is running out of turns.
//
// turns is the step's turn ceiling (0 ⇒ none), needed for that last part.
func (e *Engine) hooks(ctx context.Context, runID uuid.UUID, stepID, workdir string, turns int, env map[string]string, secretPrefix string) *tn.Hooks {
	// The builtin `bash` tool has no env argument and inherits this process's
	// environment, so a step's own env goes in front of the command. A
	// reference is left AS a reference — GH_TOKEN="${GITHUB_PAT}" — which the
	// child shell expands from what it already inherited. The value is
	// therefore never rendered, never logged, and never part of the tool call
	// the run records; only the name is, which is what the file says anyway.
	envPrefix := secretPrefix + workflow.ShellPrefix(env)
	return &tn.Hooks{
		// The soul states the budget once, at turn 0. That is necessary and it is
		// not sufficient: `triage/classify` was told it had 15 turns, spent all 15
		// on a genuinely useful investigation, never called submit_output, and the
		// run failed with nothing recorded — the same shape as the earlier
		// `code-review` failure. An agent cannot count its own turns, so the
		// remaining count is put in front of it near the ceiling, every turn,
		// until it submits.
		BeforeLLM: func(_ context.Context, ev tn.BeforeLLMEvent) (*tn.LLMOverride, error) {
			left := turns - ev.Turn
			if turns <= 0 || left > lastTurnsWarning(turns) || left < 0 {
				return nil, nil
			}
			e.emit(ctx, runID, stepID, "log", map[string]any{
				"text": fmt.Sprintf("turn %d/%d — warning the agent it has %d left", ev.Turn, turns, left),
			})
			msgs := append(append([]any{}, ev.Messages...), map[string]any{
				"role": "user",
				"content": fmt.Sprintf("BUDGET: %d of your %d turns remain. Stop gathering and call "+
					"submit_output now with what you have. State plainly in the output what is "+
					"uncertain or unfinished — a submitted partial result is recorded, and an "+
					"unsubmitted complete one is lost entirely.", left, turns),
			})
			return &tn.LLMOverride{Messages: msgs}, nil
		},
		BeforeTool: func(_ context.Context, ev tn.BeforeToolEvent) (*tn.ToolOverride, error) {
			var ov *tn.ToolOverride
			if _, org := orgShellFrom(ctx); org && ev.Name == "bash" && workdir != "" {
				// An organization's bash: the helper starts it in the
				// workspace as the run's uid; a call that names another
				// directory moves there INSIDE the command, so the server
				// never enters the run directory (stepuid.go).
				args := map[string]any{}
				for k, v := range ev.Args {
					args[k] = v
				}
				target := workdir
				if wd, _ := args["workdir"].(string); wd != "" {
					target = wd
					if !filepath.IsAbs(wd) {
						target = filepath.Join(workdir, wd)
					}
				}
				delete(args, "workdir")
				if cmd, _ := args["command"].(string); cmd != "" {
					args["command"] = "cd -- " + workflow.ShellQuote(target) + " && " + cmd
				}
				ov = &tn.ToolOverride{Args: args}
				ev.Args = args
			} else if ev.Name == "bash" && (workdir != "" || envPrefix != "") {
				args := map[string]any{}
				for k, v := range ev.Args {
					args[k] = v
				}
				if wd, _ := args["workdir"].(string); wd == "" && workdir != "" {
					args["workdir"] = workdir
				} else if wd != "" && workdir != "" && !filepath.IsAbs(wd) {
					// A relative workdir is the workspace's, not this process's:
					// `workdir: fixes/x` failed "no such file" with fixes/x right
					// there, and a reviewer blocked three fixes as unreadable.
					args["workdir"] = filepath.Join(workdir, wd)
				}
				if cmd, _ := args["command"].(string); cmd != "" && envPrefix != "" {
					args["command"] = envPrefix + cmd
				}
				ov = &tn.ToolOverride{Args: args}
				ev.Args = args
			} else if args := pinPaths(ev.Name, ev.Args, workdir); args != nil {
				// A relative path belongs to the WORKSPACE, not to this process's
				// working directory, which is where the builtins would otherwise
				// resolve it (paths.go).
				ov = &tn.ToolOverride{Args: args}
				ev.Args = args
			}
			payload := map[string]any{"name": ev.Name, "id": ev.ID, "turn": ev.Turn, "args": ev.Args}
			if ev.Name == "task" {
				payload["agent"], _ = ev.Args["agent"].(string) // delegation to a team member
			}
			e.emit(ctx, runID, stepID, "tool_call", payload)
			return ov, nil
		},
		// A guardrail denial short-circuits the call, so AfterTool does not fire
		// for it (spikes/02) — the denial is visible in the model's next turn.
		AfterTool: func(_ context.Context, ev tn.AfterToolEvent) (*tn.ToolOverride, error) {
			e.emit(ctx, runID, stepID, "tool_result", map[string]any{
				"name": ev.Name, "id": ev.ID, "isError": ev.Result.IsError,
				"output": e.clipScrubbed(runID, ev.Result.Output, maxEventOutput),
			})
			return nil, nil
		},
		AfterLLM: func(_ context.Context, ev tn.AfterLLMEvent) error {
			e.emit(ctx, runID, stepID, "llm", map[string]any{
				"turn": ev.Turn, "model": ev.Model, "text": assistantText(ev.Response),
			})
			return nil
		},
	}
}

// lastTurnsWarning is how many turns before the ceiling the warning starts:
// a fifth of the budget, at least 2 and at most 5. Proportional because a
// 60-turn step needs more notice than an 8-turn one; capped because a long
// step should not spend a quarter of itself being nagged.
func lastTurnsWarning(turns int) int {
	n := turns / 5
	if n < 2 {
		n = 2
	}
	if n > 5 {
		n = 5
	}
	return n
}

// trim shortens a text that holds no run's secrets (an authoring preview).
// Anything from a run is shortened by clipRun or clipScrubbed instead, which
// scrub the whole text before the cut.
func trim(s string, n int) string { return clip(s, n, nil, moreBytes) }

// scrubQuoted is a quoted reply or error, not cut: the run's secrets removed
// first, then provider identifiers (scrub), so a pattern cannot take part of
// a secret and leave the rest.
func (e *Engine) scrubQuoted(runID uuid.UUID, text string) string {
	return scrub(redactText(text, e.redactions.get(runID)))
}

// clipScrubbed is clipRun for text that may also carry provider account
// identifiers (scrub): the run's secrets are removed first, so the
// identifier patterns cannot take part of a secret and leave the rest; then
// the identifiers; then the cut.
func (e *Engine) clipScrubbed(runID uuid.UUID, text string, n int) string {
	secrets := e.redactions.get(runID)
	return clip(scrub(redactText(text, secrets)), n, secrets, moreBytes)
}

// assistantText pulls the visible assistant text out of a raw provider response.
func assistantText(resp map[string]any) string {
	if choices, ok := resp["choices"].([]any); ok && len(choices) > 0 {
		if c, ok := choices[0].(map[string]any); ok {
			if m, ok := c["message"].(map[string]any); ok {
				s, _ := m["content"].(string)
				return s
			}
		}
	}
	if content, ok := resp["content"].([]any); ok {
		var b strings.Builder
		for _, p := range content {
			if m, ok := p.(map[string]any); ok && m["type"] == "text" {
				if t, ok := m["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

// saveArtifacts stores the step's transcript and the workspace diff in S3.
func (e *Engine) saveArtifacts(ctx context.Context, runID uuid.UUID, stepID, workdir, baseRef string, res agents.TaskResult) {
	if e.blob == nil || e.store == nil {
		return // a worker has neither; its evidence travels back on the result
	}
	ctx = context.WithoutCancel(ctx)
	secrets := e.redactions.get(runID)
	put := func(name, ctype string, body []byte) {
		if len(body) == 0 {
			return
		}
		body = []byte(redactText(string(body), secrets))
		key := fmt.Sprintf("runs/%s/%s/%s", runID, stepID, name)
		if err := e.blob.Put(ctx, key, bytes.NewReader(body), int64(len(body)), ctype); err != nil {
			e.emit(ctx, runID, stepID, "error", map[string]any{"text": "artifact upload failed: " + scrub(err.Error())})
			return
		}
		a := &model.Artifact{RunID: runID, StepID: stepID, Name: name, ObjectKey: key, ContentType: ctype, SizeBytes: int64(len(body))}
		if err := e.store.CreateArtifact(ctx, a); err == nil {
			e.emit(ctx, runID, stepID, "artifact", a)
		}
	}
	if res.Text != "" {
		put("final.txt", "text/plain", []byte(res.Text))
	}
	if diff := workspaceDiff(ctx, workdir, baseRef); len(diff) > 0 {
		put("workspace.diff", "text/x-diff", diff)
	}
}

// workspaceDiff is what the step changed, as evidence. On a worker the work
// happens on that machine's disk, so this is how it reaches the run at all.
func workspaceDiff(ctx context.Context, workdir, baseRef string) []byte {
	if workdir == "" {
		return nil
	}
	from := baseRef
	if from == "" {
		from = "HEAD"
	}
	c := gitAt(context.WithoutCancel(ctx), workdir, "diff", from)
	if c.Env == nil { // an organization's runs as the step user, with nothing of ours
		c.Env = append(os.Environ(), "GIT_PAGER=cat")
	}
	diff, err := c.Output()
	if err != nil || len(bytes.TrimSpace(diff)) == 0 {
		return nil
	}
	return diff
}

// noteQuestionTool is ask_human for a step that takes no action: it records the
// question as an event on the run and tells the agent to go on, stating its
// assumption in `why` and lowering `confidence`; downstream steps decide.
func (e *Engine) noteQuestionTool(ctx context.Context, runID uuid.UUID, step *workflow.Step) tn.Tool {
	return tn.NativeTool(skills.ToolAskHuman,
		"Record a question for the operator. Nobody will answer during this run: continue with your best judgement, state the assumption in `why`, and lower `confidence`.",
		map[string]any{"type": "object", "required": []any{"question"}, "properties": map[string]any{"question": map[string]any{"type": "string"}}},
		func(_ context.Context, args map[string]any) (string, error) {
			q, _ := args["question"].(string)
			e.emit(ctx, runID, step.ID, "question", map[string]any{"text": q, "blocking": false})
			return "recorded; no human will answer during this run. Proceed on your best judgement and say what you assumed in `why`", nil
		})
}
