package engine

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	tn "github.com/muthuishere/toolnexus/golang"
	"github.com/muthuishere/toolnexus/golang/agents"

	"github.com/muthuishere/wfnexus/agentadapter"
	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// resolved is everything a step needs to reach its model.
//
// Transport is non-nil only for a local-process provider (`cli` / `acp`), where
// the "endpoint" is a program on this machine rather than a URL. Close releases
// it — an ACP provider holds a long-lived child process — and is never nil.
type resolved struct {
	LLM       *agents.LLMOptions
	Transport http.RoundTripper
	Label     string
	Close     func()
	// Price is the registry entry's per-million token price, and whether one
	// is known at all (ADR 0020). The zero value means unknown.
	Price pricing
	// Reported is what a local CLI itself counted (claude stream-json), nil
	// for a provider that reports nothing.
	Reported *cliUsage
}

func noClose() {}

// resolveLLM turns a step's `provider:` — a NAME in the registry (ADR 0011) —
// into the options the agent actually runs against.
//
// It exists because the name was previously validated at load time and then
// dropped on the floor: the engine read only `model:` and every step ran on the
// process-wide default. A step saying `provider: devin` was accepted, reported
// as accepted, and silently executed on Sonnet. That is the failure ADR 0004
// names in another domain — a parameter that expresses intent is not a control
// — and the fix is the same one: make the name select something, or refuse.
//
// The returned label is what the run log and the UI show, so an operator can
// see which provider a step actually used rather than which one it asked for.
// resolveLLM uses the step's own env block. Callers that have the whole
// cascade — the engine, about to run a step — use resolveLLMWithEnv instead.
func (e *Engine) resolveLLM(step *workflow.Step, workdir string) (resolved, error) {
	keys, err := e.keysFor(context.Background(), "")
	if err != nil {
		return resolved{}, err
	}
	return e.resolveLLMWithEnv(step, workdir, step.Env, keys, nil)
}

// UseProvider runs every agent step of every run on this engine on the named
// registry provider, whatever the step itself names — and drops the step's
// `model:`, which selects within the provider it was written for and means
// nothing inside another one.
//
// It is the seam an eval needs (ADR 0019): the SAME workflow, unchanged, run
// once per backend. Changing the YAML per backend would make the matrix
// compare N different workflows; the override keeps the workflow constant and
// varies only the model, which is the claim being tested. It is engine-wide on
// purpose — an eval builds one engine per provider — so no run-level state or
// API surface grows for it, and a server engine never calls it.
//
// A name that is not in the registry is refused by Require below, at the step,
// exactly as a misspelt `provider:` would be.
func (e *Engine) UseProvider(name string) { e.providerOverride = name }

// scrub, when not nil, removes the run's sensitive values from a local
// agent's rejected reply before the adapter shortens it for the turn's error
// (agentadapter Options.Scrub); nil outside a run.
//
// keys is where the provider key comes from (byok.go): the platform's stored
// env, then — for a default-tenant project only — this process's. Never
// stepEnv, which carries the workflow's and the step's own `env:`.
func (e *Engine) resolveLLMWithEnv(step *workflow.Step, workdir string, stepEnv map[string]string, keys providerKeys, scrub func(string) string) (resolved, error) {
	if e.providerOverride != "" {
		s := *step
		s.Provider, s.Model = e.providerOverride, ""
		step = &s
	}
	// No provider named, but the operator named a default one: the step runs
	// on it exactly as if it had said so — `model:` selects within it, and a
	// default that does not resolve is refused, never quietly swapped for the
	// endpoint below.
	if step.Provider == "" && e.cfg.DefaultProvider != "" {
		s := *step
		s.Provider = e.cfg.DefaultProvider
		step = &s
	}
	// No provider named: the process-wide default, with `model:` as an override
	// of the model id only. This is the path every workflow used before
	// providers existed and it keeps working unchanged.
	if step.Provider == "" && e.cfg.AutoProvider {
		return resolved{}, e.errNoAgentCLI()
	}
	if step.Provider == "" {
		model := step.Model
		if model == "" {
			model = e.cfg.Model
		}
		base := e.cfg.LLMBaseURL
		if v := keys.ownEndpoint("WFX_LLM_BASE_URL", e.cfg.LLMAPIKeyEnv); v != "" {
			base = v // the project's own endpoint, with its own key (byok.go)
		}
		key := keys.lookup(e.cfg.LLMAPIKeyEnv)
		// No key variable configured means none is needed (a self-hosted
		// endpoint), exactly as for a provider without apiKeyEnv.
		if keys.isolated && key == "" && e.cfg.LLMAPIKeyEnv != "" {
			return resolved{}, keys.missingKey("the default model", e.cfg.LLMAPIKeyEnv)
		}
		return resolved{LLM: &agents.LLMOptions{
			BaseURL: base,
			Style:   tn.ClientStyle(e.cfg.LLMStyle),
			Model:   model,
			APIKey:  key,
		}, Label: model, Close: noClose,
			Price: priceOf(catalog.Provider{Kind: catalog.KindHTTP, BaseURL: base}, model, e.prices())}, nil
	}

	p, err := e.Catalog().Providers.Require(step.Provider)
	if err != nil {
		return resolved{}, err
	}

	switch p.Kind {
	case catalog.KindMock:
		// An in-process endpoint on loopback. It speaks the openai wire shape
		// because that is what the agent loop already sends, so the mock exercises
		// the SAME code path a paid provider does — including the tool-call
		// plumbing that submit_output rides on. A mock wired in further up would
		// skip exactly the part worth testing.
		url, err := e.mock.URL()
		if err != nil {
			return resolved{}, err
		}
		return resolved{LLM: &agents.LLMOptions{
			BaseURL: url,
			Style:   tn.ClientStyle("openai"),
			Model:   "mock",
			APIKey:  e.mock.Token(),
			// A KNOWN zero, not an unknown: the mock calls nothing and bills
			// nothing, and an eval matrix should say $0.00 for it, not "?".
		}, Label: "mock", Close: noClose, Price: pricing{Known: true, Source: "mock"}}, nil
	case catalog.KindHTTP:
		model := p.Model
		// `model:` beside a provider selects a model WITHIN that provider — a
		// step may want haiku's endpoint with a different model id — and does
		// not reach past it to the default endpoint.
		if step.Model != "" {
			model = step.Model
		}
		// NO apiKeyEnv MEANS NO KEY IS NEEDED, and that is the self-hosted
		// case, not an oversight: an Ollama, vLLM, LM Studio or llama.cpp
		// endpoint on your own network authenticates nobody. `apiKeyEnv` is
		// already `omitempty` in the catalog, so an entry that omits it is
		// well-formed — requiring one anyway failed those providers at boot
		// with "needs  and it is not set", naming nothing, and took the
		// bring-your-own-model path down with it. That path is the whole
		// enterprise argument: the model is theirs and the data never leaves.
		var key string
		if p.APIKeyEnv != "" {
			// The key comes from the platform's env store (a system-scope
			// entry is how an operator supplies one without putting it in
			// the unit file), then — for a default-tenant project only — this
			// process's environment. Never the workflow's or the step's own
			// `env:`: a workflow does not choose whose key it spends (byok.go).
			key = keys.lookup(p.APIKeyEnv)
		}
		if p.APIKeyEnv != "" && key == "" {
			// Named, not held. Said plainly here rather than discovered as a
			// 401 twenty turns in. The variable's NAME is safe to print; its
			// value never appears anywhere.
			return resolved{}, keys.missingKey(fmt.Sprintf("provider %q", p.Name), p.APIKeyEnv)
		}
		return resolved{LLM: &agents.LLMOptions{
			BaseURL: p.BaseURL,
			Style:   tn.ClientStyle(p.Style),
			Model:   model,
			APIKey:  key,
		}, Label: p.Name + "/" + model, Close: noClose, Price: priceOf(p, model, e.prices())}, nil

	case catalog.KindCLI, catalog.KindACP:
		// The step's env reaches the CLI as well. An agent CLI is a program on
		// this machine, and a skill that tells it to call an API needs that
		// API's token in the process that actually makes the call.
		//
		// The provider key variables are the exception: they come from the
		// platform (keys), never the workflow's or the step's `env:`, and an
		// organization's step gets its project's own or none — never this
		// process's (byok.go).
		if p.APIKeyEnv != "" && keys.isolated && keys.platform[p.APIKeyEnv] == "" {
			return resolved{}, keys.missingKey(fmt.Sprintf("provider %q", p.Name), p.APIKeyEnv)
		}
		// An organization's agent process runs as the step user, or not at
		// all (stepuid.go).
		var org *orgExec
		if keys.isolated {
			var err error
			if org, err = e.orgExecFor(workdir); err != nil {
				return resolved{}, fmt.Errorf("step %s: %w", step.ID, err)
			}
		}
		names := e.providerKeyNames()
		own := make(map[string]string, len(stepEnv))
		for k, v := range stepEnv {
			own[k] = v
		}
		for _, n := range names {
			delete(own, n)
			if v := keys.lookup(n); v != "" && !keys.isolated {
				own[n] = v
			}
		}
		env, err := resolveStepEnv(own, keys.isolated)
		if err != nil {
			return resolved{}, fmt.Errorf("step %s: %w", step.ID, err)
		}
		if keys.isolated {
			// The program's whole environment: the allowlist, then the
			// step's. It reaches the program through the helper's env file;
			// the helper process itself gets the masked environment
			// (wrapCommandAgent, wrapACP).
			env = append(orgBaseEnv(workdir), env...)
		}
		env = append(env, e.isolationEnv(keys)...)
		// Devin discovers skills natively from <workdir>/.devin/skills, so the
		// step's skills are put where it looks, not only described in the soul.
		// That is the server writing into the workspace, and devin's prompt
		// file is the server's (0600): not for an organization's step.
		if org != nil && agentadapter.IsDevin(p.Preset, p.Command) {
			return resolved{}, fmt.Errorf("step %s: provider %q (devin) is not available to an organization's steps yet", step.ID, p.Name)
		}
		if agentadapter.IsDevin(p.Preset, p.Command) {
			if err := agentadapter.MaterializeSkills(workdir, e.skillDirs(step)); err != nil {
				return resolved{}, fmt.Errorf("step %s: %w", step.ID, err)
			}
		}
		return localProvider(p, step.Model, workdir, env, scrub, org)
	}
	return resolved{}, fmt.Errorf("provider %q has unknown kind %q", p.Name, p.Kind)
}

// localProvider resolves a provider whose model is a PROGRAM ON THIS MACHINE:
// a coding-agent CLI (`kind: cli`) or one speaking the Agent Client Protocol
// (`kind: acp`).
//
// The agent still runs toolnexus's own loop — the tools, the skills, the
// guardrails, the completion gate and the typed hand-off are all unchanged and
// none of them know the difference. Only the turn is produced differently: the
// assembled request goes to the process and its reply comes back as the
// assistant message, through toolnexus's in-process round tripper
// (v0.19.0 exports it; before that this needed a hand-copied shadow of an
// unexported upstream file).
//
// A step therefore runs on Devin or a local `claude` by naming it, with no API
// key: the credential is the one the CLI already holds.
func localProvider(p catalog.Provider, stepModel, workdir string, env []string, scrub func(string) string, org *orgExec) (resolved, error) {
	model := p.Model
	if stepModel != "" {
		model = stepModel
	}

	agent, closeAgent, err := localAgent(p, model, workdir, env, org)
	if err != nil {
		return resolved{}, err
	}
	// An organization's workspace is not the server's to write: the
	// adapter's own files (the rendered prompt) go to a private scratch dir
	// of the server's; the agent itself still works in the workspace (the
	// helper's --workdir, an ACP session's cwd).
	adapterDir := workdir
	if org != nil {
		scratch, err := os.MkdirTemp("", "wfx-agent-")
		if err != nil {
			closeAgent()
			return resolved{}, err
		}
		adapterDir = scratch
		inner := closeAgent
		closeAgent = func() { inner(); os.RemoveAll(scratch) }
	}
	var reported *cliUsage
	if cs, ok := agent.(*agentadapter.ClaudeStream); ok {
		reported = &cliUsage{source: p.Name}
		cs.OnUsage = reported.add
	}
	ad := agentadapter.New(agentadapter.Options{
		Agent:          agent,
		Model:          model,
		Workdir:        adapterDir,
		Timeout:        time.Duration(p.TimeoutSec) * time.Second,
		AttemptTimeout: time.Duration(p.AttemptTimeoutSec) * time.Second,
		Repairs:        p.Repairs,
		Scrub:          scrub,
	})

	// The base URL is a sentinel and is never dialled; the round tripper
	// answers before the network is reached. The key is a sentinel too, because
	// the client resolves one from the environment and fails when it finds
	// none — there is no endpoint here to authenticate to.
	baseURL, apiKey, label := ad.AgentsLLM()
	return resolved{
		LLM:       &agents.LLMOptions{BaseURL: baseURL, APIKey: apiKey, Model: label, Style: tn.StyleOpenAI},
		Transport: ad.Transport(),
		Label:     p.Name + "/" + label,
		Close:     closeAgent,
		Price:     priceOf(p, model, nil), // cli/acp: always a known $0.00
		Reported:  reported,
	}, nil
}

// acpConfig is the one place an acp registry entry becomes an adapter config,
// shared by a step's turns and by `wfx models`. An explicit command is run
// exactly as written, with the model chosen over the protocol; the devin
// preset keeps devin's own --model flag and implicit acp subcommand.
func acpConfig(p catalog.Provider, model, workdir string, env []string) (agentadapter.ACP, error) {
	cfg := agentadapter.ACP{
		Model: model, Cwd: workdir, Env: env, SessionPerTurn: !p.KeepSession,
		StartTimeout: time.Duration(p.TimeoutSec) * time.Second,
	}
	if len(p.Command) > 0 {
		cfg.Bin = p.Command[0]
		cfg.Argv = append(append([]string{}, p.Command[1:]...), p.Args...)
		return cfg, nil
	}
	cfg.ExtraArgs = append([]string{}, p.Args...)
	name := p.Preset
	if name == "" {
		name = "devin"
	}
	pr, ok := agentadapter.ACPPresets[name]
	if !ok {
		// Refused rather than guessed, the same rule cli follows. Running an
		// unknown name as `<name> acp` meant a typo'd preset started some other
		// binary — or none — and failed as a protocol error far from its cause.
		// The catalog refuses this at load too; this is the backstop for an
		// entry assembled in code.
		return cfg, fmt.Errorf("provider %q: no acp preset named %q — presets are %s; "+
			"for any other ACP agent give an explicit `command` in the registry",
			p.Name, name, strings.Join(agentadapter.ACPPresetNames(), ", "))
	}
	cfg.Bin, cfg.Argv, cfg.ModelFlag, cfg.Mode = pr.Bin, pr.Argv, pr.ModelFlag, pr.Mode
	if p.PermissionMode != "" {
		cfg.Mode = p.PermissionMode
	}
	// The adapter's env first, the step's after, so a step can still override.
	cfg.Env = append(append([]string{}, pr.Env...), cfg.Env...)
	return cfg, nil
}

// localAgent builds the backend that executes one turn: a persistent ACP
// process, or a fresh one-shot command per turn.
//
// org, when set, is an organization's step: the process runs as the step
// user through the helper (stepuid.go).
func localAgent(p catalog.Provider, model, workdir string, env []string, org *orgExec) (agentadapter.Agent, func(), error) {
	a, closeAgent, err := buildLocalAgent(p, model, workdir, env, org)
	if err != nil || org == nil {
		return a, closeAgent, err
	}
	ca, ok := a.(*agentadapter.CommandAgent)
	if !ok {
		if _, isACP := a.(*agentadapter.ACPAgent); isACP {
			return a, closeAgent, nil // wrapped before it was made
		}
		closeAgent()
		return nil, nil, fmt.Errorf("provider %q: this agent cannot run as an organization's step user", p.Name)
	}
	drop, err := org.wrapCommandAgent(ca, workdir)
	if err != nil {
		closeAgent()
		return nil, nil, err
	}
	return ca, func() { closeAgent(); drop() }, nil
}

func buildLocalAgent(p catalog.Provider, model, workdir string, env []string, org *orgExec) (agentadapter.Agent, func(), error) {
	// KIND FIRST, then command. `kind: acp` says the process speaks the Agent
	// Client Protocol; the command only says which binary to start. Testing
	// the command first meant an `acp` entry that named its binary was run as
	// a one-shot `bin <prompt>` and never spoke ACP at all — the wrong backend,
	// silently, with the entry's own `kind` ignored. An acp command is
	// therefore argv (bin + args), never a prompt template.
	if p.Kind == catalog.KindACP {
		// One ACP process is one conversation, so it is per-step, not shared:
		// two steps on one session would interleave into the same transcript.
		cfg, err := acpConfig(p, model, workdir, env)
		if err != nil {
			return nil, nil, err
		}
		drop := func() {}
		if org != nil {
			if drop, err = org.wrapACP(&cfg, workdir); err != nil {
				return nil, nil, err
			}
		}
		a := agentadapter.NewACP(cfg)
		return a, func() { _ = a.Close(); drop() }, nil
	}

	// An explicit command in the registry wins over a preset: presets are
	// conveniences, and the generic argv template is what makes any agent CLI
	// usable without this package learning its name.
	if len(p.Command) > 0 {
		return &agentadapter.CommandAgent{
			Label: p.Name,
			Env:   env,
			Bin:   p.Command[0],
			Args:  append(append([]string{}, p.Command[1:]...), p.Args...),
			// Without this the model the step asked for never reaches the CLI,
			// and a CLI whose own default is broken fails for a reason that
			// looks nothing like the cause: `opencode run` with no -m returns
			// "Unexpected server error".
			ModelFlag: p.ModelFlag,
		}, noClose, nil
	}

	cli := agentadapter.CLI{Model: model, PermissionMode: p.PermissionMode}
	// A preset builds its own CommandAgent, so the step's env is layered on
	// after: the preset decides the argv, the step decides the environment.
	withEnv := func(a *agentadapter.CommandAgent) (agentadapter.Agent, func(), error) {
		a.Env = append(append([]string{}, a.Env...), env...)
		return a, noClose, nil
	}
	switch p.Preset {
	case "devin", "":
		return withEnv(agentadapter.Devin(cli))
	case "claude":
		// An organization's step gets the one-shot `claude -p` instead: the
		// kept-warm process builds its own argv, which the helper cannot be
		// put in front of.
		if org != nil {
			return withEnv(agentadapter.Claude(cli))
		}
		// Kept-warm stream-json claude with its own tools, MCP, settings and
		// slash commands off: toolnexus runs the loop and the tools, claude only
		// answers. It runs in an empty scratch dir, never the step's checkout,
		// and Close kills the process (a cancelled run cancels the turn's ctx).
		dir, err := os.MkdirTemp("", "wfx-claude-")
		if err != nil {
			return nil, nil, err
		}
		a := &agentadapter.ClaudeStream{Model: model, Env: env, Workdir: dir}
		return a, func() { _ = a.Close(); _ = os.RemoveAll(dir) }, nil
	case "copilot":
		return withEnv(agentadapter.Copilot(cli))
	case "opencode":
		return withEnv(agentadapter.OpenCode(cli))
	}
	// Refused rather than guessed. A wrong argv template fails as a parse error
	// twenty turns in, which is the worst place to learn the name was unknown.
	return nil, nil, fmt.Errorf("provider %q: no preset named %q — presets are devin, claude, copilot and opencode; "+
		"for any other CLI give an explicit `command` in the registry", p.Name, p.Preset)
}

// skillDirs maps each skill the step (or a team member) names to its
// directory, for agents that load skills from disk themselves. A name the
// registry does not know is left out; the toolkit already refuses it.
func (e *Engine) skillDirs(step *workflow.Step) map[string]string {
	out := map[string]string{}
	if e.Skills() == nil {
		return out
	}
	names := append([]string{}, step.Skills...)
	for _, m := range step.Team {
		names = append(names, m.Skills...)
	}
	for _, n := range names {
		if s, ok := e.Skills().Get(n); ok {
			out[n] = filepath.Dir(s.Location)
		}
	}
	return out
}

// providerChain is the order a step's providers are tried in: its own (or the
// server default), that provider's `fallback:` list, then the server-wide
// model.fallback list — each name once. An eval's provider override pins the
// provider, so it never falls back: the matrix measures that one backend.
func (e *Engine) providerChain(step *workflow.Step) []string {
	first := step.Provider
	if first == "" {
		first = e.cfg.DefaultProvider
	}
	if e.providerOverride != "" {
		return []string{e.providerOverride}
	}
	chain := []string{first}
	seen := map[string]bool{first: true}
	add := func(names []string) {
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" || seen[n] {
				continue
			}
			if _, ok := e.Catalog().Providers.Get(n); !ok {
				continue // named but not configured: nothing to fall back to
			}
			seen[n] = true
			chain = append(chain, n)
		}
	}
	if first != "" {
		if p, ok := e.Catalog().Providers.Get(first); ok {
			add(p.Fallback)
		}
	}
	add(e.cfg.FallbackProviders)
	return chain
}

// orDefault names the built-in endpoint in a log line, where "" says nothing.
func orDefault(name string) string {
	if name == "" {
		return "the default endpoint"
	}
	return name
}
