// Package config reads the process configuration from the environment.
// Secrets (API keys) are never read into config — toolnexus reads
// OPENROUTER_API_KEY / OPENAI_API_KEY itself at call time.
package config

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// splitList reads a comma-separated env var into trimmed, non-empty entries.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type Config struct {
	Addr string
	// StorageDriver is "postgres" or "sqlite"; DatabaseURL is its DSN — a URL
	// for postgres, a file path for sqlite.
	StorageDriver string
	DatabaseURL   string
	// ArtifactDriver is "s3" or "folder"; ArtifactDir is where a folder driver
	// writes. A laptop wants a folder; a deployment wants a bucket.
	ArtifactDriver string
	ArtifactDir    string
	S3Endpoint     string
	S3AccessKey    string
	S3SecretKey    string
	S3Bucket       string
	S3UseSSL       bool
	WorkflowsDir   string
	// TemplatesDir holds workflows that exist to be copied. Separate from
	// WorkflowsDir so a template is never mistaken for something to run, and so
	// `wfx apply` cannot quietly overwrite one.
	TemplatesDir string
	// TemplatesOff is `templates: off` (or WFX_TEMPLATES=off): the shipped
	// templates are not loaded, and TemplatesDir is empty.
	TemplatesOff bool
	// ModulesDir holds the modules the platform ships (apl), preinstalled.
	ModulesDir string
	SkillsDir  string
	McpConfig  string
	// RegistriesPath holds providers, classifiers and MCP servers — everything a
	// step can name.
	RegistriesPath string
	WorkDir        string // runtime dir for repo checkouts (outside the repo)
	UIDir          string // built React bundle, served if present
	LLMBaseURL     string
	LLMStyle       string
	Model          string
	// DefaultProvider, when set, is the registry provider a step with no
	// `provider:` runs on (its `model:` still selects within it). "" ⇒ the
	// LLMBaseURL endpoint, as before.
	DefaultProvider string
	// AutoProvider is true when nothing names a default model at all — no
	// provider, no model, no endpoint. The engine then picks the first agent
	// CLI on this machine (claude, then codex, then any other CLI or ACP entry
	// the registry knows) and never falls back to an API endpoint.
	AutoProvider bool
	// FallbackProviders are tried, in order, after a step's provider and that
	// provider's own `fallback:` list, when none of those could be reached
	// (WFX_FALLBACK_PROVIDERS, comma separated, or model.fallback).
	FallbackProviders []string
	// DefaultChannel is the registry channel every pause is announced on and
	// an unaddressed `send:` step or `wfx send` goes to (WFX_DEFAULT_CHANNEL,
	// or channels.default). "" ⇒ none: pauses reach only the notifiers.
	DefaultChannel string

	// TokenIssuer is an EXTERNAL issuer whose ES256 access tokens this server
	// accepts (internal/issuer). Set from WFX_TOKEN_ISSUER, WFX_TOKEN_AUDIENCE
	// and WFX_TOKEN_JWKS_URL; all three or none.
	TokenIssuer TokenIssuer
	// Auth is the login providers (ADR 0028), from the file only.
	Auth Auth
	// DefaultClassifier, when set, is the registry classifier a decide step
	// (and a proposal review) uses when it names none — instead of the
	// Classifier* endpoint below.
	DefaultClassifier string
	// MaxConcurrentRuns bounds how many runs execute at once; the rest wait in
	// queued. Each run drives several agents and a repo worktree, so this is the
	// knob that keeps a burst of reports from thrashing the machine.
	MaxConcurrentRuns int
	// RunArtifactsKeep is how many ended-run artifacts (WorkDir/artifacts/
	// <runID>.tar.gz — a run's changes, not its checkout) are kept; older ones
	// are pruned. Retry of a pruned run starts from a fresh checkout.
	RunArtifactsKeep int
	// RunnerLabels are the labels THIS process serves itself. A step whose
	// `runs-on` names one of them runs here, in process, exactly as before
	// workers existed; anything else is queued for a worker that holds the
	// label. So a single-machine install needs no workers at all, and adding
	// one is additive rather than a migration.
	// The default is `local` ALONE, deliberately. `self-hosted` is the label a
	// worker conventionally advertises — it is what the join command suggests,
	// and what GitHub's own self-hosted runners carry. If the platform served
	// it too, the first machine anyone joined would sit idle forever while the
	// server quietly took its work.
	RunnerLabels []string
	// RunnerToken is the registration token a machine presents to join. Empty
	// means "generate one and keep it", which is what a fresh install does.
	RunnerToken string
	// SecretKeyEnv names the variable holding the env store's encryption key;
	// SecretKeyPath is where one is written on first boot if that is unset.
	// The key is never stored beside the values it protects.
	SecretKeyEnv  string
	SecretKeyPath string
	// PublicURL is the address a worker can reach this server on, used to build
	// the join command shown in the dashboard. Empty ⇒ inferred per request.
	PublicURL string
	// TrustedProxies are the reverse proxies whose X-Forwarded-For names the
	// client (WFX_TRUSTED_PROXIES, comma separated, or trustedProxies). Empty,
	// the default, trusts none: the direct peer is the client, and a forwarded
	// header is ignored, whoever sends it.
	TrustedProxies []netip.Prefix
	// LLMAPIKeyEnv names the env var holding the provider key — the NAME, never
	// the value, so a key cannot end up in config, logs or an event.
	LLMAPIKeyEnv string
	// Classifier (the judge tier). systemone over OpenRouter is what the spikes
	// verified; the library's default base returns 400 Unknown model.
	ClassifierBaseURL   string
	ClassifierModel     string
	ClassifierAPIKeyEnv string
	// ProposalAutoApprove is the classifier score at or above which a workflow
	// proposal the classifier approves is merged without a person. 0 (the
	// default) is OFF: the human decides every proposal.
	ProposalAutoApprove float64
	// Explicit records which paths the operator actually STATED (env var or
	// config file) rather than inheriting from the built-in default. It only
	// matters for the embedded defaults: a stated path that does not exist is
	// a mistake worth shouting about, while an unstated one that does not
	// exist is just a fresh install with nothing beside the binary.
	Explicit Explicit
}

// Explicit is the set of path settings that were stated rather than defaulted.
type Explicit struct {
	Workflows  bool
	Templates  bool
	Skills     bool
	Registries bool
	UI         bool
}

// stated reports whether a setting was given by the environment or the file.
func stated(envKey, fromFile string) bool {
	return os.Getenv(envKey) != "" || fromFile != ""
}

// read records every variable name the configuration is taken from, so the
// server can take them out of its environment once it has read them.
var (
	readMu sync.Mutex
	read   = map[string]bool{}
)

func noteRead(k string) {
	readMu.Lock()
	read[k] = true
	readMu.Unlock()
}

func env(k, def string) string {
	noteRead(k)
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	noteRead(k)
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// envFloat reads a threshold in (0, 1]; anything else is the default.
func envFloat(k string, def float64) float64 {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 && n <= 1 {
			return n
		}
	}
	return def
}

// Load builds the configuration from the file, then the environment, then the
// built-in defaults — in that order of increasing precedence.
//
// The environment WINS over the file, which is the direction that stays correct
// under a container: an image may carry a config file and its operator sets env
// vars, and the operator must win. A person on a laptop edits the file, sets no
// env vars, and never meets the rule.
func Load() Config {
	cfg, _ := LoadWithFile(DefaultPath())
	return cfg
}

// LoadWithFile is Load against a named file, returning the parse error rather
// than swallowing it. A malformed config is worth refusing to start over.
func LoadWithFile(path string) (Config, error) {
	f, ferr := LoadFile(path)
	if f == nil {
		f = &File{}
	}
	// merr collects a stated-but-wrong value. It is returned rather than
	// silently repaired: a value the operator wrote and got wrong must fail
	// loudly, never fall back to the laptop default.
	var merr error
	home, _ := os.UserHomeDir()
	root := env("WFX_ROOT", ".")

	// `mode` is a shorthand for a set of defaults, never a separate code path.
	// Anything stated explicitly still wins over it.
	//
	// The UNSET mode is `local`. A binary someone just downloaded, with nothing
	// beside it, must boot — so the no-config default is the one that needs
	// nothing running: sqlite in a file and artifacts in a folder. A deployment
	// says `mode: server` (or sets the drivers itself), which is one line in the
	// file a deployment already has, whereas a laptop has no file at all.
	mode := strings.ToLower(strings.TrimSpace(env("WFX_MODE", f.Mode)))
	defStorage, defArtifacts := "sqlite", "folder"
	switch mode {
	case "", "local":
	case "server":
		defStorage, defArtifacts = "postgres", "s3"
	default:
		// A misspelled mode must not quietly select a set of defaults.
		merr = fmt.Errorf("mode %q is not one of local, server", mode)
	}

	// The DSN default follows the EFFECTIVE driver, not the mode, so
	// `mode: server` with `storage.driver: sqlite` still gets a file path.
	storageDriver := env("WFX_STORAGE_DRIVER", or(f.Storage.Driver, defStorage))
	defDSN := "postgres://bfp:bfp@127.0.0.1:5460/bfp?sslmode=disable"
	if strings.EqualFold(storageDriver, "sqlite") || strings.EqualFold(storageDriver, "sqlite3") {
		defDSN = filepath.Join(home, ".local", "share", "wfnexus", "wfnexus.db")
	}
	artifactDriver := env("WFX_ARTIFACT_DRIVER", or(f.Artifacts.Driver, defArtifacts))

	cfg := Config{
		// LOOPBACK, not every interface. There is no auth yet (docs/not-now.md
		// calls that the one hard gate: auth BEFORE this is reachable on any
		// address that is not localhost), and a step runs commands with the
		// operator's own credentials — so a default of ":8090" put an
		// unauthenticated command runner on the wifi. The containers and the
		// k8s manifests STATE `WFX_ADDR=:8090` themselves, the same way they
		// state WFX_MODE=server, so a deployment listens widely because it
		// says so rather than because of where a default happens to sit.
		Addr:              env("WFX_ADDR", or(f.Addr, "127.0.0.1:8090")),
		StorageDriver:     storageDriver,
		DatabaseURL:       env("DATABASE_URL", or(f.Storage.DSN, defDSN)),
		ArtifactDriver:    artifactDriver,
		ArtifactDir:       env("WFX_ARTIFACT_DIR", or(f.Artifacts.Dir, filepath.Join(home, ".local", "share", "wfnexus", "artifacts"))),
		S3Endpoint:        env("S3_ENDPOINT", or(f.Artifacts.Endpoint, "127.0.0.1:9030")),
		S3AccessKey:       env("S3_ACCESS_KEY", or(f.Artifacts.AccessKey, "bfp")),
		S3SecretKey:       env("S3_SECRET_KEY", or(f.Artifacts.SecretKey, "bfpbfpbfp")),
		S3Bucket:          env("S3_BUCKET", or(f.Artifacts.Bucket, "bfp-artifacts")),
		S3UseSSL:          env("S3_USE_SSL", boolStr(f.Artifacts.UseSSL, false)) == "true",
		WorkflowsDir:      env("WFX_WORKFLOWS_DIR", or(f.Paths.Workflows, filepath.Join(root, "workflows"))),
		TemplatesDir:      env("WFX_TEMPLATES_DIR", or(f.Paths.Templates, filepath.Join(root, "templates"))),
		SkillsDir:         env("WFX_SKILLS_DIR", or(f.Paths.Skills, filepath.Join(root, "skills"))),
		ModulesDir:        env("WFX_MODULES_DIR", filepath.Join(root, "modules")),
		McpConfig:         env("WFX_MCP_CONFIG", or(f.Paths.Mcp, filepath.Join(root, "mcp.json"))),
		RegistriesPath:    env("WFX_REGISTRIES", or(f.Paths.Registries, filepath.Join(root, "registries.json"))),
		WorkDir:           env("WFX_WORKDIR", or(f.Paths.Work, filepath.Join(home, ".local", "share", "wfnexus", "runs"))),
		UIDir:             env("WFX_UI_DIR", or(f.Paths.UI, filepath.Join(root, "apps", "ui", "dist"))),
		LLMBaseURL:        env("LLM_BASE_URL", or(f.Model.BaseURL, "https://openrouter.ai/api/v1")),
		LLMStyle:          env("LLM_STYLE", or(f.Model.Style, "openai")),
		Model:             env("WFX_MODEL", or(f.Model.Model, "anthropic/claude-sonnet-4.5")),
		DefaultProvider:   env("WFX_DEFAULT_PROVIDER", f.Model.Provider),
		FallbackProviders: splitList(env("WFX_FALLBACK_PROVIDERS", join(f.Model.Fallback))),
		DefaultClassifier: env("WFX_DEFAULT_CLASSIFIER", f.Classifier.Name),
		DefaultChannel:    env("WFX_DEFAULT_CHANNEL", f.Channels.Default),
		TokenIssuer:       tokenIssuerFromEnv(),
		Auth:              f.Auth,

		MaxConcurrentRuns: envInt("WFX_MAX_CONCURRENT_RUNS", orInt(f.MaxConcurrentRuns, 4)),
		RunArtifactsKeep:  envInt("WFX_RUN_ARTIFACTS_KEEP", orInt(f.RunArtifactsKeep, 20)),
		RunnerLabels:      splitList(env("WFX_RUNNER_LABELS", or(join(f.Runners.Labels), "local"))),
		RunnerToken:       env("WFX_RUNNER_TOKEN", f.Runners.Token),
		SecretKeyEnv:      env("WFX_SECRET_KEY_ENV", or(f.Secrets.KeyEnv, "WFX_SECRET_KEY")),
		SecretKeyPath:     env("WFX_SECRET_KEY_PATH", or(f.Secrets.KeyPath, filepath.Join(home, ".config", "wfnexus", "secret.key"))),
		PublicURL:         strings.TrimRight(env("WFX_PUBLIC_URL", f.PublicURL), "/"),
		LLMAPIKeyEnv:      env("WFX_LLM_API_KEY_ENV", or(f.Model.APIKeyEnv, "OPENROUTER_API_KEY")),

		ClassifierBaseURL:   env("WFX_CLASSIFIER_BASE_URL", or(f.Classifier.BaseURL, "https://openrouter.ai/api/v1")),
		ClassifierModel:     env("WFX_CLASSIFIER_MODEL", or(f.Classifier.Model, "typesafe/jev-1.13")),
		ClassifierAPIKeyEnv: env("WFX_CLASSIFIER_API_KEY_ENV", or(f.Classifier.APIKeyEnv, "OPENROUTER_API_KEY")),
		ProposalAutoApprove: envFloat("WFX_PROPOSAL_AUTO_APPROVE", 0),

		AutoProvider: !stated("WFX_DEFAULT_PROVIDER", f.Model.Provider) && !stated("WFX_MODEL", f.Model.Model) &&
			!stated("LLM_BASE_URL", f.Model.BaseURL),

		Explicit: Explicit{
			Workflows:  stated("WFX_WORKFLOWS_DIR", f.Paths.Workflows),
			Templates:  stated("WFX_TEMPLATES_DIR", f.Paths.Templates),
			Skills:     stated("WFX_SKILLS_DIR", f.Paths.Skills),
			Registries: stated("WFX_REGISTRIES", f.Paths.Registries),
			UI:         stated("WFX_UI_DIR", f.Paths.UI),
		},
	}
	if strings.EqualFold(strings.TrimSpace(env("WFX_TEMPLATES", f.Templates)), "off") {
		cfg.TemplatesOff, cfg.TemplatesDir = true, ""
	}
	if m, err := normalizePasswordSignIn(env("WFX_PASSWORD_SIGNIN", f.Auth.PasswordSignIn)); err != nil {
		if merr == nil {
			merr = err
		}
	} else {
		cfg.Auth.PasswordSignIn = m
	}
	if tp, err := ParseTrustedProxies(splitList(env("WFX_TRUSTED_PROXIES", join(f.TrustedProxies)))); err != nil {
		if merr == nil {
			merr = err
		}
	} else {
		cfg.TrustedProxies = tp
	}
	if ferr == nil {
		ferr = merr
	}
	if ferr == nil {
		ferr = cfg.validate()
	}
	return cfg, ferr
}

// ParseTrustedProxies reads CIDRs, or single addresses as one-host prefixes.
// A wrong entry is an error, never skipped: a proxy the operator named and the
// server silently did not trust would put every client behind it on one key.
func ParseTrustedProxies(entries []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, e := range entries {
		if p, err := netip.ParsePrefix(e); err == nil {
			p = netip.PrefixFrom(p.Addr().Unmap(), unmappedBits(p)).Masked()
			if p.Bits() == 0 {
				// Every address a proxy is every caller a proxy: anyone could
				// name their own client address again.
				return nil, fmt.Errorf("trusted proxy %q trusts every address; name the proxies' own range", e)
			}
			out = append(out, p)
			continue
		}
		a, err := netip.ParseAddr(e)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q is not a CIDR or an address", e)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// unmappedBits keeps a v4-mapped prefix (::ffff:a.b.c.d/120) meaning the same
// v4 range once its address is unmapped.
func unmappedBits(p netip.Prefix) int {
	if p.Addr().Is4In6() {
		if b := p.Bits() - 96; b >= 0 {
			return b
		}
		return 0
	}
	return p.Bits()
}

// validate refuses a driver nobody implements. Without it a typo in
// `storage.driver` lands on postgres and an artifacts typo lands on s3 — the
// operator asked for one thing, got another, and the only symptom is a
// connection error to something they never named.
func (c Config) validate() error {
	switch strings.ToLower(c.StorageDriver) {
	case "sqlite", "sqlite3", "postgres", "postgresql", "pgx":
	default:
		return fmt.Errorf("storage driver %q is not one of sqlite, postgres", c.StorageDriver)
	}
	switch strings.ToLower(c.ArtifactDriver) {
	case "folder", "s3":
	default:
		return fmt.Errorf("artifact driver %q is not one of folder, s3", c.ArtifactDriver)
	}
	return nil
}

// or is the file's value, or the built-in default when the file said nothing.
func or(fromFile, def string) string {
	if fromFile != "" {
		return fromFile
	}
	return def
}

func orInt(fromFile, def int) int {
	if fromFile > 0 {
		return fromFile
	}
	return def
}

func boolStr(b *bool, def bool) string {
	v := def
	if b != nil {
		v = *b
	}
	if v {
		return "true"
	}
	return "false"
}

func join(list []string) string { return strings.Join(list, ",") }

// ScrubServerEnv removes the server's own configuration from its process
// environment: every variable the configuration was read from, and the one
// holding the secrets key. Call it after the engine has loaded that key.
//
// Everything a run starts — a step's commands, an agent CLI, an ACP agent —
// inherits this process's environment. Without this they saw WFX_RUNNER_TOKEN,
// DATABASE_URL, the S3 keys and the platform's own secrets key; and a test
// suite run by a step read WFX_DEFAULT_PROVIDER and WFX_ADDR and failed, which
// a workflow reported as "the suite is already failing" (2026-09-27). Keys a
// step is GIVEN (the env store, a provider's apiKeyEnv) are passed to it
// explicitly and are not affected.
func ScrubServerEnv(c Config) []string {
	readMu.Lock()
	names := make([]string, 0, len(read)+1)
	for k := range read {
		names = append(names, k)
	}
	readMu.Unlock()
	if c.SecretKeyEnv != "" {
		names = append(names, c.SecretKeyEnv)
	}
	var removed []string
	for _, k := range names {
		if _, ok := os.LookupEnv(k); ok {
			_ = os.Unsetenv(k)
			removed = append(removed, k)
		}
	}
	sort.Strings(removed)
	return removed
}
