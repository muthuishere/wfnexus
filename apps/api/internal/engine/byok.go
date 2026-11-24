package engine

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"

	"github.com/muthuishere/wfnexus/apps/api/internal/store"
)

// BRING YOUR OWN KEY (owner directive, wfnexus-hosted #33).
//
// A project of an organization brings its OWN model-provider keys and its own
// decision-model (jev) endpoint and key, kept in the project's sealed env
// store. There is no shared company key for it:
//
//   - A provider key comes from the PLATFORM's stored env only — never from a
//     workflow's or a step's `env:`, which could otherwise supply or replace
//     it.
//   - A project in a tenant other than the default one (an organization's,
//     the rule runTenant uses) reads its keys from its OWN project env: not
//     the system scope (the operator's), and never this process's
//     environment. With no key, the step is refused with what to do.
//   - A project of the default tenant — every project of a single-owner
//     install — keeps today's behaviour: system scope, then project scope,
//     then this process's environment.
//
// The key slot is provider-agnostic: an env entry named by the provider's
// `apiKeyEnv` (for the classifier, its key variable), sealed with the
// server's key, beside an optional endpoint override (WFX_LLM_BASE_URL,
// WFX_CLASSIFIER_BASE_URL). A key provisioned by a reseller later lands in
// the same entry, unchanged.

// providerKeys is where a run's provider and classifier keys come from.
type providerKeys struct {
	// platform is the platform's stored env for the project: system then
	// project for the default tenant, the project's own for an organization.
	platform map[string]string
	// isolated: an organization's project — never this process's
	// environment.
	isolated bool
}

// lookup reads one key by name.
func (k providerKeys) lookup(name string) string {
	if name == "" {
		return ""
	}
	if v := k.platform[name]; v != "" {
		return v
	}
	if k.isolated {
		return ""
	}
	return os.Getenv(name)
}

// missingKey is the refusal for a provider or classifier key that is not
// there. Only the variable's NAME is ever said.
func (k providerKeys) missingKey(what, name string) error {
	if k.isolated {
		return fmt.Errorf("%s needs a model key: add your model key in the project's settings (env: %s)", what, name)
	}
	return fmt.Errorf("%s needs %s and it is not set in this process's environment", what, name)
}

// projectIsolated says whether a project is an organization's: its tenant is
// not the default one. A store that names no tenants (a worker, a test
// double) has only the default tenant; a tenant that cannot be read is
// isolated — a lookup failure must never hand a project the company's keys.
func (e *Engine) projectIsolated(ctx context.Context, project string) bool {
	ps, ok := e.store.(interface {
		ProjectTenant(ctx context.Context, project string) (string, error)
	})
	if !ok {
		return false
	}
	if project == "" {
		project = "local"
	}
	t, err := ps.ProjectTenant(ctx, project)
	return err != nil || t != store.DefaultTenant
}

// keysFor is where a run of project reads its keys from.
func (e *Engine) keysFor(ctx context.Context, project string) (providerKeys, error) {
	env, err := e.platformEnv(ctx, project)
	if err != nil {
		return providerKeys{}, err
	}
	return providerKeys{platform: env, isolated: e.projectIsolated(ctx, project)}, nil
}

// knownProviderKeyEnvs are the provider key variables an agent CLI reads by
// itself. With the provider registry's own `apiKeyEnv` names and the
// configured defaults they are the names an organization's step never
// inherits from this process (providerKeyNames).
var knownProviderKeyEnvs = []string{
	"OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY",
	"GOOGLE_API_KEY", "GROQ_API_KEY", "DEEPSEEK_API_KEY", "MISTRAL_API_KEY", "TYPESAFE_API_KEY",
}

// providerKeyNames is every variable name that carries a model or classifier
// key on this server, sorted.
func (e *Engine) providerKeyNames() []string {
	seen := map[string]bool{}
	add := func(n string) {
		if n != "" {
			seen[n] = true
		}
	}
	for _, n := range knownProviderKeyEnvs {
		add(n)
	}
	add(e.cfg.LLMAPIKeyEnv)
	add(e.cfg.ClassifierAPIKeyEnv)
	if c := e.Catalog(); c != nil {
		for _, p := range c.Providers.List() {
			add(p.APIKeyEnv)
		}
		for _, cl := range c.Classifiers.List() {
			add(cl.APIKeyEnv)
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// isolationEnv is what a program run for an organization's step gets for the
// provider key variables, appended AFTER the inherited environment and the
// step's env so it wins: each name set to the project's own value, or to
// nothing — never this process's key, never a value a workflow's `env:`
// supplied. nil for a default-tenant project, which keeps today's behaviour.
func (e *Engine) isolationEnv(keys providerKeys) []string {
	if !keys.isolated {
		return nil
	}
	var out []string
	for _, n := range e.providerKeyNames() {
		out = append(out, n+"="+keys.platform[n])
	}
	return out
}

// keyedTransport puts one request's credential on it, whatever else set
// one: the classifier client reads its key by NAME from this process's
// environment, which is process-wide, so the run's own key is given here,
// per call, instead. An empty key removes any Authorization header the
// client added from the process environment.
type keyedTransport struct {
	key  string
	base http.RoundTripper
}

func (t keyedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if t.key != "" {
		r.Header.Set("Authorization", "Bearer "+t.key)
	} else {
		r.Header.Del("Authorization")
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}
