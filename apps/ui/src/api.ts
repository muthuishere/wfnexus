
// ── the step harness ────────────────────────────────────────────────────────
// A step is a whole agent. These mirror apps/api/internal/workflow types.
// Fields marked optional are either genuinely optional in the YAML or are still
// landing in the API — every consumer must read them defensively.
export type Budget = {
  maxTurns?: number; maxTokens?: number; maxToolCalls?: number; maxWallSec?: number
  maxChildren?: number; maxConcurrent?: number; maxDepth?: number
}
export type Guardrail = { deny: string; argsContain?: string[]; reason: string }
export type TeamMember = {
  id: string; does: string; soul?: string; skills?: string[]; tools?: string[]; model?: string; budget?: Budget
}
export type QuestionType = 'noul' | 'choice' | 'score' | string
export type Question = {
  type: QuestionType; instructions: string
  options?: Record<string, string>   // choice: id → description-by-consequence
  levels?: string[]                  // score: ordered rubric, low → high
  true?: string; false?: string      // noul: what each pole means
}
export type DecideGate = {
  question: string; below?: number; atLeast?: number; is?: string
  action: string; skipTo?: string; message?: string
}
export type Decide = { state: string; questions: Record<string, Question>; gates?: DecideGate[] }
export type Gate = { field: string; equals: unknown; action: string; skipTo?: string; message?: string }

export type JSONSchema = {
  type?: string; title?: string; description?: string; format?: string; default?: unknown
  enum?: string[]; required?: string[]; properties?: Record<string, JSONSchema>
  items?: JSONSchema; additionalProperties?: boolean | JSONSchema
}

export type Step = {
  id: string; name: string; description?: string; prompt?: string; system?: string
  /** names a provider registry entry; empty ⇒ the process default */
  provider?: string
  /** a `run` step's shell: bash | sh | pwsh | powershell | cmd. empty ⇒ this machine's best */
  shell?: string
  /** the runner label this step is placed on; empty ⇒ the platform itself */
  runsOn?: string
  /** environment for this step, layered over its job's and the workflow's.
   *  A value may NAME a variable (`${GITHUB_PAT}`) instead of holding one —
   *  that is how a credential reaches a step without entering the file. */
  env?: Record<string, string>
  /** deterministic node: a shell command instead of an agent */
  run?: string
  /** a message node: text handed to a channel adapter (ADR 0023) */
  send?: { channel?: string; text: string; attachment?: string; target?: string; dedup?: { key: string; window?: string }; dryRun?: boolean }
  /** DAG edges — a step runs once every id here is done */
  needs?: string[]
  /** derived planning (ADR 0014): facts consumed and established */
  consumes?: string[]; produces?: string[]
  skills: string[]; tools: string[]; mcp?: string[]
  outputSchema: JSONSchema; requiresApproval?: boolean; gates?: Gate[]
  /** who may answer this step's pauses: user names and `role:<name>` (ADR 0021) */
  approvers?: string[]; preventSelfApproval?: boolean
  maxTurns?: number; maxAttempts?: number; timeoutSec?: number; model?: string
  // added by the agent-harness work — may be absent on an older API
  soul?: string; budget?: Budget; guardrails?: Guardrail[]; team?: TeamMember[]
  decide?: Decide; askHuman?: boolean
  /** applicability guard — the step runs only when every guard holds */
  when?: Guard[]
  // ── loops (workflow/loop.go) ──
  /** repeat once per item: a path (`input.files`, `list.items`) or a literal list */
  foreach?: string | unknown[]
  /** cap on concurrent foreach iterations; 0/1 ⇒ one at a time */
  parallel?: number
  /** repeat until every guard holds / while every guard holds (checked after each iteration) */
  until?: Guard[]; while?: Guard[]
  /** required for until/while; for foreach, a ceiling on the list */
  maxIterations?: number
  /** the loop body: run in order once per iteration */
  steps?: Step[]
}
/** A condition over the facts so far: `path` is `<step>.<field>` or `input.<key>`. */
export type Guard = { path: string; equals?: unknown; exists?: boolean }
/** `on:` — what may start a workflow. Actions' own block (see triggers.go). */
export type Triggers = {
  dispatch?: boolean
  schedule?: Array<{ cron: string; input?: Record<string, unknown> }>
  repositoryDispatch?: { types?: string[] } | null
  workflowCall?: boolean
  /** a received channel message starts it (ADR 0023) */
  message?: Array<{ channel?: string; contains?: string; match?: string }>
}
export type Workflow = {
  name: string; description: string; inputSchema: JSONSchema; steps: Step[]; path: string
  /** Workflow-level env. It cascades into every step, which is why the builder
   *  shows it beside the step's own — the two are one table with an order. */
  env?: Record<string, string>
  /** Attached folders, one line each: HOST[:AT][:ro]. */
  mount?: string[]
  /** The files that sit beside this workflow on disk. Read-only here for now:
   *  the Builder lists them so a save cannot silently drop them. */
  files?: Array<{ path: string; size: number; mode?: number; body?: string }>
  on?: Triggers
  goal?: string
  maxParallel?: number
  /** which source this came from — "local", or a repository imported with `wfx import` */
  source?: string
  repoDir?: string
}
/** What the builder edits and PUTs — `path` is assigned by the API, not authored. */
export type WorkflowDraft = Omit<Workflow, 'path'> & { path?: string }

// ── the judge tier ──────────────────────────────────────────────────────────
// tn.Classifier output, attached to a step record once the API persists it.
export type DecisionAnswer = {
  noul?: number; choice?: string; score?: string | number
  probabilities?: Record<string, number>; confidence?: number; reasoning?: string
}
export type Decision = {
  answers?: Record<string, DecisionAnswer>; calibrated?: boolean; model?: string
}

export type Run = { id: string; project: string; workflow: string; status: string; input: any; currentStep: string; error: string; startedAt?: string | null; /** who started it (ADR 0021): a user, a claimed actor, or trigger:<kind> */ triggeredBy?: string; /** headline verdict `ok|incident|waiting|failed: text` (engine/story.go) */ outcome?: string; /** the run whose `start:` step started this one (ADR 0026) */ parentRunId?: string; parentStepId?: string; parentMode?: string; /** conversation key `<channel>:<chat>` */ conversation?: string; createdAt: string; updatedAt: string }
export type StepRun = {
  id: string; runId: string; stepId: string; position: number; status: string; attempts: number; turns: number
  prompt: string; output: any; rawText: string; error: string; usage: any; startedAt?: string; finishedAt?: string
  decision?: Decision
  /** who answered this step's pause, when, and what they decided (ADR 0021) —
   *  the audit fact itself, not the prose log line that echoes it. */
  resolvedBy?: string; resolvedAt?: string | null; resolution?: string; resolutionReason?: string
  /** why a skipped step did not run, in the engine's words (engine/plan.go guardWhy) */
  skipReason?: string
}
export type Artifact = { id: string; runId: string; stepId: string; name: string; contentType: string; sizeBytes: number; createdAt: string }
export type RunDetail = { run: Run; steps: StepRun[]; artifacts: Artifact[]; definition: Workflow; /** runs this run's `start:` steps started */ children?: Run[] }
export type Event = { id: number; runId: string; stepId: string; kind: string; payload: any; createdAt: string }

// ── the registries a step draws from ────────────────────────────────────────
export type SkillSource = 'project' | 'claude' | 'agents' | string
export type Skill = {
  name: string; description: string; root: string; location: string
  source: SkillSource
  /** locations of same-named skills lower in precedence that this one hides */
  shadowed?: string[]
}
export type SkippedSkill = { location: string; reason: string }
/** roots are in precedence order: earlier wins, later is shadowed */
export type SkillRegistry = { roots: string[]; skills: Skill[]; skipped: SkippedSkill[] }
export type BuiltinTool = { name: string; description: string }

// ── skill sources: git repositories of skills, pinned to a ref ─────────────
export type RefKind = 'branch' | 'tag' | 'commit'
export type SkillSourceInfo = {
  name: string; url: string; ref: string; refKind: RefKind; branch?: string
  path: string; commit: string; syncedAt: string
  skills: string[]; count: number
  clashes?: { skill: string; ownedBy: string; location: string }[]
}
export type SkillSourceReport = {
  source: SkillSourceInfo; added: string[]; removed: string[]; updated: string[]
  pinned?: boolean; message: string
}
export type SkillFile = { name: string; description: string; path: string; content: string; loaded: boolean }
export type RemoteRefs = { branches: string[]; tags: string[]; current: string }

// ── the provider / classifier / mcp registries ─────────────────────────────
// Every entry is a NAME a step can use (ADR 0011). `apiKeyEnv` is the name of
// an environment variable and NEVER a value — the UI must never render or
// collect a secret into it.
export type ProviderKind = 'http' | 'cli' | 'acp'
export type Provider = {
  name: string; kind: ProviderKind; description?: string
  baseUrl?: string; style?: string; model?: string; apiKeyEnv?: string
  preset?: string; command?: string[]; args?: string[]; repairs?: number; timeoutSec?: number
  /** USD per million tokens (ADR 0020): an override for THIS endpoint. Empty
   *  means the model is priced from the model_prices table. */
  pricePerMIn?: number; pricePerMOut?: number
}
/** A classifier registry entry — toolnexus ClassifierOptions, field for field.
 *  `backend` may be empty when `baseUrl` is given: the JEV wire at that URL. */
export type Classifier = {
  name: string; description?: string; backend?: string
  baseUrl?: string; model?: string; apiKeyEnv?: string
  headers?: Record<string, string>; timeoutSec?: number; retries?: number
  retryableStatuses?: number[]; requestParams?: Record<string, unknown>
}
export type McpServer = { name: string; description?: string; command?: string; args?: string[]; url?: string }
export type Skipped = { location: string; reason: string }
/** Every registry endpoint answers this shape. `skipped` is what the loader refused. */
export type Registry<T> = { entries: T[] | null; skipped: Skipped[] | null }

/** A PROJECT is a repository the platform knows about, and it owns its
 *  workflows and their runs: project → workflow → runs, the same hierarchy
 *  GitHub Actions has. `local` is the platform's own workflows directory. */
/** One file that travels with a workflow, as a LISTING shows it: where it is
 *  and how big, with no body. Nothing decides which files count — a README and
 *  a fixture are listed exactly like the run.js, because reuse means copying
 *  all of it and the reader is the one who knows what matters. */
export type FileInfo = { path: string; size: number; mode?: number }

/** A workflow as a project or source listing shows it: the WHOLE thing —
 *  its definition and every file sitting with it. */
export type WorkflowContents = {
  name: string; description?: string; path: string
  template?: boolean
  files?: FileInfo[]
}

export type Project = {
  name: string; dir: string; repo?: string; url?: string; local: boolean
  workflows: string[]
  /** The same list with what each workflow actually consists of. */
  contents?: WorkflowContents[]
  runs: number
  lastRun?: string
  lastRunAt?: string
  problems?: Skipped[]
  /** The kind of work it does — one of the categories list; absent when unset. */
  category?: string
}

/** The closed list a project and a template choose from (GET /api/categories). */
export type Category = { id: string; label: string; description: string }

/** What is actually wired on THIS machine, as opposed to what is declared. */
export type Doctor = {
  default: { model: string; baseUrl: string; style: string; apiKeyEnv: string; keySet: boolean; provider?: string }
  providers: DoctorEntry[]
  classifiers: DoctorEntry[]
  storage: { driver: string; artifacts: string }
  skills: { count: number; skipped?: string[] }
  mcp: { count: number }
  workflows: { count: number }
  models: string[]
  shell: { os: string; arch: string; using: string; path: string; problem?: string; available?: string[] }
  problems: string[]
}
export type DoctorEntry = {
  name: string; kind: string; model?: string; detail?: string; ready: boolean; problem?: string
}

/** WHO the server says we are (GET /api/whoami). Three shapes, one type:
 *  - {authenticated:false, loopback:true}  — the solo install. Auth is ABSENT,
 *    not merely satisfied, so the UI shows no login chrome at all.
 *  - {authenticated:false, loopback:false} — off loopback, no credential.
 *  - {authenticated:true, kind, name, role, project} — a resolved subject. */
/** The browser's half of a device grant: the code to show, and how to pace. */
export type SignInStart = { device_code: string; user_code: string; interval: number; expires_in: number }

export type WhoAmI = {
  authenticated: boolean
  loopback?: boolean
  kind?: string; name?: string; role?: string; project?: string
  /** true off loopback: the password form and the admin pages apply (ADR 0025) */
  authRequired?: boolean
  /** the signed-in person must set a new password before anything else */
  mustChange?: boolean
}

/** A person (GET /api/users). The password hash never leaves the server;
 *  only whether one is set. */
export type User = {
  id: string; name: string; displayName: string; role: string; project: string
  disabled: boolean; mustChange: boolean; hasPassword: boolean; createdAt: string
}
/** A role is a row: a name and its permission strings ("*" is everything). */
export type Role = { name: string; permissions: string[] }

const send = (method: string, url: string, body?: unknown) =>
  fetch(url, { method, headers: { 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) })

// A 401 is handled ONCE, here, rather than by every page: any call that comes
// back unauthenticated notifies the listeners, and the shell explains that
// login is approved from the terminal (ADR 0017, 0022). The browser never
// collects a credential: it shows a code, or it is opened signed in by `wfx ui`.
type Unauthenticated = (message: string) => void
const unauthListeners = new Set<Unauthenticated>()
/** Subscribe to "the server said 401". Returns an unsubscribe. */
export function onUnauthenticated(fn: Unauthenticated): () => void {
  unauthListeners.add(fn)
  return () => { unauthListeners.delete(fn) }
}

/** POST /api/dryrun (engine/dryrun.go DryRun). */
export type DryRunReport = {
  workflow: string; ok: boolean; shape?: string
  steps?: Array<{ id: string; kind: string; shell?: string }>
  problems?: Array<{ step?: string; field?: string; message: string; fatal?: boolean }>
  cost?: { agentSteps?: number; freeSteps?: number }
}

async function j<T>(r: Promise<Response>): Promise<T> {
  const res = await r
  if (!res.ok) {
    const message = (await res.json().catch(() => ({}))).error || res.statusText
    if (res.status === 401) for (const fn of unauthListeners) fn(message)
    throw new Error(message)
  }
  return res.json()
}
const memFile = (name: string, target: string, project: string) =>
  `/api/workflows/${encodeURIComponent(name)}/memory/file?target=${encodeURIComponent(target)}${project ? `&project=${encodeURIComponent(project)}` : ''}`
const post = (url: string, body?: any) =>
  fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body ?? {}) })

/** A machine that has joined the pool. It is known by its LABELS; the platform
 *  never holds its address, because the worker connects out. */
export type Worker = {
  id: string; name: string; labels: string[]; os: string; arch: string
  version: string; status: 'online' | 'offline' | string; lastSeen: string; createdAt: string
}
export type Pool = {
  workers: Worker[]
  /** Labels the platform serves in its own process — these need no machine. */
  localLabels: string[]
  joinCommand: string
  url: string
}

/** A workflow that exists to be copied. Not a second kind of file: it loads,
 *  validates and dry-runs like any other, so a template that would not run is
 *  caught by the loader rather than by the first person who uses it. */
export type TemplatePhase = {
  id: string; name?: string; kind: string; description?: string
  skills?: string[]; tools?: string[]; approval?: boolean
}
export type Template = {
  name: string; title: string; summary: string; description?: string
  fill?: string[]; source?: string; phases: TemplatePhase[]
  /** The kind of work it serves; a project of the same category sees it first. */
  category?: string
  /** true when a phase has no skills yet — the normal state of a template. */
  needsSkills: boolean
  /** Everything that comes with it — a run.js, a fixture, a README. Shown
   *  because it is part of what copying gives you. */
  files?: FileInfo[]
  path?: string
}

/** One row of the price table: a model FAMILY (a prefix of the model id) and
 *  what it costs per million tokens. `*` is the fallback for unmatched models. */
/** A channel (ADR 0023): an adapter command the server sends through and,
 *  when inbound, receives from. */
export type Channel = {
  name: string; description?: string; kind: string; default: boolean; inbound: boolean
  receiveEvery?: string; allow: string[]; cursor?: string; lastReceive?: string; lastError?: string
  /** the adapter succeeded but flagged something — e.g. a lost cursor it reset */
  lastNotice?: string
}
/** A message received on a channel, and what it did. */
export type ChannelMessage = {
  id: number; channel: string; msgId: string; from: string; name?: string; text: string
  attachments?: Array<{ url?: string; filename?: string; mime?: string }>
  at?: string; runId?: string; outcome?: string; receivedAt: string; handled?: boolean
}
export type ModelPrice = { model: string; in: number; out: number; seeded: boolean; updatedAt?: string }

/** One entry of the platform's env store. A secret arrives with NO value: the
 *  only path a value takes out of the database is into the process that runs a
 *  step. A non-secret is ordinary configuration and is shown. */
export type EnvVar = {
  scope: string; scopeName?: string; key: string; secret: boolean
  value?: string; updatedAt: string
}
export type EnvList = {
  scope: string; scopeName: string; vars: EnvVar[]
  /** where the encryption key came from — a variable name or a path, never the key */
  keySource: string
}

/** One entry of the state store — what a workflow REMEMBERS between runs.
 *
 *  Four scopes, narrowest first: step, workflow, project, global. They are four
 *  separate namespaces, NOT a cascade: `.Step.x` never falls back to
 *  `.Workflow.x`.
 *
 *  Unlike an env var, the value is always here. State is PLAINTEXT by design —
 *  it is not a secret store. */
export type StateVar = {
  scope: string; scopeName?: string; key: string; value: string; updatedAt: string
}
export type StateList = { scope: string; scopeName: string; vars: StateVar[] }

/** A workflow's toolnexus memory home (engine/memory.go): MEMORY.md is the
 *  index every agent step loads; notes are memory/<slug>.md, read on demand;
 *  log is memory/log.md, what each dream changed. */
export type MemoryNote = { slug: string; bytes: number; mtime: string }
export type MemoryView = {
  workflow: string; project: string; dir: string; enabled: boolean
  index: string; dream: string; log: string; notes: MemoryNote[]; loaded: string
}
export type DreamResult = { workflow: string; project: string; changed: boolean; reply: string; runs: number }

// actor is WHO is resolving a pause (ADR 0021). There is no sign-in yet, so
// the browser asks once and remembers the claim; when ADR 0017's identity lands
// the server takes it from the session and stops reading this.
function actor(): string {
  let a = localStorage.getItem('wfx.actor') || ''
  if (!a) {
    a = window.prompt('Who is approving? (recorded on the run)') || ''
    if (a) localStorage.setItem('wfx.actor', a)
  }
  return a
}

/** What converting an n8n export answers with. `warnings` is what could not be
 *  carried over exactly, one line each. */
export type N8NImport = {
  name: string; yaml: string; warnings: string[]; nodes: number; steps: number
  /** the same workflow as a definition, when the server sends it */
  definition?: WorkflowDraft
}

export const api = {
  /** Asked once on load. It never 401s on a loopback install with no users —
   *  it answers {authenticated:false, loopback:true} instead. */
  whoami: () => j<WhoAmI>(fetch('/api/whoami')),
  /** Start the browser's device grant (ADR 0022): a code the person approves
   *  from a signed-in terminal with `wfx login --approve <code>`. */
  startSignIn: () => j<SignInStart>(post('/api/device/code', { client_id: 'wfx-ui', hostname: 'browser' })),
  /** One poll of that grant. 200 means the server set the session cookie;
   *  a 400 carries the RFC 8628 state (authorization_pending, slow_down, …). */
  pollSignIn: async (deviceCode: string): Promise<string> => {
    const res = await post('/api/auth/session', { device_code: deviceCode })
    if (res.ok) return 'signed_in'
    return (await res.json().catch(() => ({}))).error || 'error'
  },
  /** Revoke this browser's token and clear its cookie. */
  signOut: () => j(fetch('/api/tokens/self', { method: 'DELETE' })),
  /** Username and password (ADR 0025). Answered with the same session cookie
   *  as the device grant. A failure is NOT a 401 broadcast: the form shows it. */
  passwordSignIn: async (username: string, password: string): Promise<{ ok: boolean; mustChange?: boolean; error?: string }> => {
    const res = await post('/api/auth/password', { username, password })
    const body = await res.json().catch(() => ({}))
    return res.ok ? { ok: true, mustChange: !!body.mustChange } : { ok: false, error: body.error || res.statusText }
  },
  changePassword: (current: string, next: string) =>
    j<{ changed: boolean }>(post('/api/auth/password/change', { current, new: next })),
  users: () => j<User[]>(fetch('/api/users')),
  createUser: (u: { name: string; role: string; project?: string; displayName?: string }) =>
    j<{ user: User }>(post('/api/users', u)),
  updateUser: (u: User) =>
    j<User>(send('PUT', `/api/users/${encodeURIComponent(u.name)}`,
      { displayName: u.displayName, role: u.role, project: u.project, disabled: u.disabled })),
  /** An admin reset. With no password the server generates one, returned once. */
  resetPassword: (name: string, password?: string) =>
    j<{ password?: string; mustChange: boolean }>(post(`/api/users/${encodeURIComponent(name)}/password`, password ? { password } : {})),
  roles: () => j<Role[]>(fetch('/api/roles')),
  saveRole: (name: string, permissions: string[]) =>
    j<Role>(send('PUT', `/api/roles/${encodeURIComponent(name)}`, { permissions })),
  workflows: () => j<Workflow[]>(fetch('/api/workflows')),
  workflow: (name: string) => j<Workflow>(fetch(`/api/workflows/${name}`)),
  reload: () => j<Workflow[]>(post('/api/workflows/reload')),
  /** The authoritative verdict, with no side effect: the loader, the catalog
   *  and the JSON-schema compiler, all of which live on the server. The
   *  builder mirrors what it can in TypeScript; this is the truth. */
  /** The server's dry run of a draft (POST /api/dryrun): what would run, and why not. No model is called. */
  dryRun: (definition: WorkflowDraft, input: Record<string, unknown> = {}) =>
    j<DryRunReport>(post('/api/dryrun', { definition, input })),
  validateWorkflow: (definition: WorkflowDraft) =>
    j<{ valid: boolean; error?: string }>(post('/api/workflows/validate', { definition })),
  /** Create or replace a workflow. The API validates and 400s with {error} on
   *  rejection. `project` is where it is saved; without it, its own project. */
  saveWorkflow: (name: string, definition: WorkflowDraft, project?: string) =>
    // With the lifecycle API a save is a PROPOSAL on a branch; an older server
    // still answers with the written workflow. Callers tell them apart with
    // asProposal (lifecycle.ts).
    j<Workflow | { ok: boolean; proposal: unknown }>(fetch(`/api/workflows/${encodeURIComponent(name)}${project ? `?project=${encodeURIComponent(project)}` : ''}`, {
      method: 'PUT', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ definition }),
    })),
  /** Convert an n8n workflow export into a WFNexus workflow file (POST
   *  /api/workflows/import/n8n). The body is the n8n export as it was
   *  downloaded. Only converts: nothing is saved until saveWorkflowYaml. */
  importN8N: (json: string, name?: string) =>
    j<N8NImport>(fetch(`/api/workflows/import/n8n${name ? `?name=${encodeURIComponent(name)}` : ''}`, {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: json,
    })),
  /** Save a workflow that exists as a YAML file rather than as a builder draft
   *  (an import). Same call as saveWorkflow, and the same two answers; the
   *  body carries the file as `yaml`, and the `definition` too when the
   *  converter returned one. */
  saveWorkflowYaml: (name: string, yaml: string, project?: string, definition?: WorkflowDraft) =>
    j<Workflow | { ok: boolean; proposal: unknown }>(fetch(`/api/workflows/${encodeURIComponent(name)}${project ? `?project=${encodeURIComponent(project)}` : ''}`, {
      method: 'PUT', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(definition ? { definition, yaml } : { yaml }),
    })),
  skills: () => j<SkillRegistry>(fetch('/api/skills')),
  skillSources: () => j<SkillSourceInfo[]>(fetch('/api/skill-sources')),
  importSkillSource: (body: { url: string; ref?: string; path?: string; name?: string }) =>
    j<SkillSourceReport>(post('/api/skill-sources', body)),
  setSkillSourceRef: (name: string, ref: string) =>
    j<SkillSourceReport>(fetch(`/api/skill-sources/${encodeURIComponent(name)}/ref`, {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ref }),
    })),
  refreshSkillSource: (name: string) =>
    j<SkillSourceReport>(post(`/api/skill-sources/${encodeURIComponent(name)}/refresh`)),
  removeSkillSource: (name: string) =>
    j<SkillSourceReport>(fetch(`/api/skill-sources/${encodeURIComponent(name)}`, { method: 'DELETE' })),
  skillSourceSkills: (name: string) => j<SkillFile[]>(fetch(`/api/skill-sources/${encodeURIComponent(name)}/skills`)),
  skillSourceRefs: (name: string) => j<RemoteRefs>(fetch(`/api/skill-sources/${encodeURIComponent(name)}/refs`)),

  /** The env store: system-wide, and per project. Values go in; only names
   *  come back for anything marked secret. */
  env: (project?: string) => j<EnvList>(fetch(project ? `/api/projects/${encodeURIComponent(project)}/env` : '/api/env')),
  setEnv: (v: { key: string; value: string; secret: boolean }, project?: string) =>
    j<{ ok: boolean }>(fetch(project ? `/api/projects/${encodeURIComponent(project)}/env` : '/api/env', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(v),
    })),
  deleteEnv: (key: string, project?: string) =>
    j(fetch(project
      ? `/api/projects/${encodeURIComponent(project)}/env/${encodeURIComponent(key)}`
      : `/api/env/${encodeURIComponent(key)}`, { method: 'DELETE' })),

  /** The price table (ADR 0020): USD per million tokens by model family.
   *  Seeded with approximate list prices; `seeded` means nobody set it yet. */
  prices: () => j<{ prices: ModelPrice[]; fallbackKey: string }>(fetch('/api/prices')),
  channels: () => j<{ default: string; channels: Channel[] }>(fetch('/api/channels')),
  channelMessages: (q: { channel?: string; run?: string; limit?: number } = {}) => {
    const p = new URLSearchParams()
    if (q.channel) p.set('channel', q.channel)
    if (q.run) p.set('run', q.run)
    if (q.limit) p.set('limit', String(q.limit))
    return j<ChannelMessage[]>(fetch('/api/channels/messages?' + p.toString()))
  },
  setPrice: (p: { model: string; in: number; out: number }) =>
    j<{ ok: boolean }>(fetch('/api/prices', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p),
    })),
  deletePrice: (model: string) =>
    j(fetch(`/api/prices?model=${encodeURIComponent(model)}`, { method: 'DELETE' })),

  /** The state store. `workflowState` is the workflow page's view: this
   *  workflow's memory, each of its steps', and the global namespace. */
  workflowState: (name: string) =>
    j<{ vars: StateVar[] }>(fetch(`/api/workflows/${encodeURIComponent(name)}/state`)),
  /** Workflow memory home: index, notes, dream log. target = index | dream | note:<slug>. */
  workflowMemory: (name: string, project = '') =>
    j<MemoryView>(fetch(`/api/workflows/${encodeURIComponent(name)}/memory${project ? `?project=${encodeURIComponent(project)}` : ''}`)),
  readMemory: (name: string, target: string, project = '') =>
    j<{ body: string }>(fetch(memFile(name, target, project))),
  writeMemory: (name: string, target: string, body: string, project = '') =>
    j(fetch(memFile(name, target, project), { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ body }) })),
  deleteMemory: (name: string, target: string, project = '') =>
    j(fetch(memFile(name, target, project), { method: 'DELETE' })),
  dreamMemory: (name: string, project = '') =>
    j<DreamResult>(post(`/api/workflows/${encodeURIComponent(name)}/memory/dream${project ? `?project=${encodeURIComponent(project)}` : ''}`)),
  /** Inbound exposure (ADR 0027): the hook URL and MCP endpoint, never a token. */
  workflowExpose: (name: string) =>
    j<ExposeView>(fetch(`/api/workflows/${encodeURIComponent(name)}/expose`)),
  /** Issue (or rotate) a token. The answer is the ONLY time the token is shown. */
  issueExpose: (name: string, kind: ExposeKind, rotate = false) =>
    j<ExposeIssued>(post(`/api/workflows/${encodeURIComponent(name)}/expose/${kind}`, { rotate })),
  revokeExpose: (name: string, kind: ExposeKind) =>
    j<{ ok: boolean; revoked: number }>(fetch(`/api/workflows/${encodeURIComponent(name)}/expose/${kind}`, { method: 'DELETE' })),
  /** When the workflow's cron fires next (UTC instant), or null when unscheduled. */
  workflowSchedule: (name: string) =>
    j<{ nextRunAt: string | null; crons: string[] }>(fetch(`/api/workflows/${encodeURIComponent(name)}/schedule`)),
  state: (scope: string, name = '') =>
    j<StateList>(fetch(`/api/state?scope=${encodeURIComponent(scope)}&name=${encodeURIComponent(name)}`)),
  setState: (v: { scope: string; name?: string; key: string; value: string }) =>
    j<{ ok: boolean }>(fetch('/api/state', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(v),
    })),
  deleteState: (scope: string, name: string, key: string) =>
    j(fetch(`/api/state/${encodeURIComponent(key)}?scope=${encodeURIComponent(scope)}&name=${encodeURIComponent(name)}`,
      { method: 'DELETE' })),

  /** The template gallery, and copying one into a workflow of your own. */
  templates: () => j<Template[]>(fetch('/api/templates')),
  template: (name: string) => j<Workflow>(fetch(`/api/templates/${encodeURIComponent(name)}`)),
  copyTemplate: (name: string, as: string, project?: string) =>
    j<{ name: string; path: string } | { ok: boolean; proposal: unknown }>(post(`/api/templates/${encodeURIComponent(name)}/copy`, { as, project })),
  /** Copying ANY workflow — one in an imported repository, not only a
   *  template — into your own, with every file beside it. */
  copyWorkflow: (name: string, as: string) =>
    j<{ name: string; path: string }>(post(`/api/workflows/${encodeURIComponent(name)}/copy`, { as })),

  /** The worker pool, and the one command that adds a machine to it. */
  workers: () => j<Pool>(fetch('/api/workers')),
  rotateWorkerToken: () => j<{ token: string; joinCommand: string }>(post('/api/workers/token/rotate')),
  removeWorker: (id: string) => j(fetch(`/api/workers/${encodeURIComponent(id)}`, { method: 'DELETE' })),
  deleteWorkflow: (name: string) =>
    j(fetch(`/api/workflows/${encodeURIComponent(name)}`, { method: 'DELETE' })),

  /** What is wired on this machine — the default model, every provider and
   *  classifier, the shell, and whether each could run right now. */
  doctor: () => j<Doctor>(fetch('/api/doctor')),
  /** The server's own metrics over a window, aggregated server-side. */
  metrics: (window: MetricsWindow) => j<Metrics>(fetch(`/api/metrics?window=${window}`)),
  models: () => j<string[]>(fetch('/api/models')),
  // These endpoints answer {entries, skipped} — a skipped entry is one the
  // loader REFUSED, and it is the more interesting half: it is why a name a
  // workflow uses is not available.
  providers: () => j<Registry<Provider>>(fetch('/api/providers')),
  /** Asked LIVE of an acp provider's agent: every model it offers. Slow (it
   *  starts the agent), so callers cache it. */
  providerModels: (name: string) =>
    j<ProviderModels>(fetch(`/api/providers/${encodeURIComponent(name)}/models`)),
  /** The agents this server can drive over ACP, and whether each is installed. */
  adapters: () => j<AcpAdapter[]>(fetch('/api/adapters')),
  classifiers: () => j<Registry<Classifier>>(fetch('/api/classifiers')),
  mcp: () => j<Registry<McpServer>>(fetch('/api/mcp')),
  saveProvider: (p: Provider) =>
    j<Provider>(fetch(`/api/providers/${encodeURIComponent(p.name)}`, {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p),
    })),
  deleteProvider: (name: string) =>
    j(fetch(`/api/providers/${encodeURIComponent(name)}`, { method: 'DELETE' })),
  saveClassifier: (c: Classifier) =>
    j<Classifier>(fetch(`/api/classifiers/${encodeURIComponent(c.name)}`, {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(c),
    })),
  deleteClassifier: (name: string) =>
    j(fetch(`/api/classifiers/${encodeURIComponent(name)}`, { method: 'DELETE' })),
  tools: () => j<BuiltinTool[]>(fetch('/api/tools')),
  projects: () => j<Project[]>(fetch('/api/projects')),
  project: (name: string) => j<Project>(fetch(`/api/projects/${encodeURIComponent(name)}`)),
  /** `create: true` STARTS a project (empty; `repo` is then an optional
   *  existing folder). Without it, ADDS one that already has workflows. */
  categories: () => j<Category[]>(fetch('/api/categories')),
  setProjectCategory: (name: string, category: string) =>
    j<Project>(fetch(`/api/projects/${encodeURIComponent(name)}`, {
      method: 'PATCH', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ category }),
    })),
  addProject: (body: { repo?: string; name?: string; branch?: string; create?: boolean; category?: string }) =>
    j<Project>(post('/api/projects', body)),
  removeProject: (name: string) =>
    j(fetch(`/api/projects/${encodeURIComponent(name)}`, { method: 'DELETE' })),

  /** Runs, narrowed by the two axes of the hierarchy. */
  runs: (q?: { project?: string; workflow?: string; status?: string[] }) => {
    const p = new URLSearchParams()
    if (q?.project) p.set('project', q.project)
    if (q?.workflow) p.set('workflow', q.workflow)
    if (q?.status?.length) p.set('status', q.status.join(','))
    return j<Run[]>(fetch('/api/runs' + (p.toString() ? `?${p}` : '')))
  },
  run: (id: string) => j<RunDetail>(fetch(`/api/runs/${id}`)),
  /** POST answers with the same envelope as GET /api/runs/{id} — the run under
   *  `run` — so it is unwrapped here and callers still receive a Run. */
  createRun: (wf: string, input: any) =>
    j<RunDetail>(post(`/api/workflows/${wf}/runs`, input)).then((d) => d.run),
  approve: (id: string, stepId: string) => j(post(`/api/runs/${id}/approve`, { stepId, actor: actor() })),
  reject: (id: string, stepId: string, reason: string) => j(post(`/api/runs/${id}/reject`, { stepId, reason, actor: actor() })),
  input: (id: string, input: any) => j(post(`/api/runs/${id}/input`, { input, actor: actor() })),
  retry: (id: string, stepId: string) => j(post(`/api/runs/${id}/retry`, { stepId })),
  cancel: (id: string) => j(post(`/api/runs/${id}/cancel`)),
  events: (id: string, after: number, onEvent: (e: Event) => void) => {
    const es = new EventSource(`/api/runs/${id}/events?after=${after}`)
    es.onmessage = (m) => onEvent(JSON.parse(m.data))
    for (const k of ['run.status', 'step.status', 'llm', 'tool_call', 'tool_result', 'log', 'error', 'metric', 'artifact', 'decision'])
      es.addEventListener(k, (m: any) => onEvent(JSON.parse(m.data)))
    return () => es.close()
  },
}

export type AcpModel = { id: string; name?: string; free: boolean }
export type ProviderModels = { provider: string; current: string; models: AcpModel[]; configured?: string; offered: boolean }
export type AcpAdapter = { name: string; bin: string; argv: string[]; modelFlag?: string; mode: string; install: string; installed: boolean; path?: string; providers: string[] }

export type MetricsWindow = '24h' | '7d' | '30d'
export type Counts = Record<string, number>
export type Metrics = {
  window: MetricsWindow; since: string; generatedAt: string; bucketSeconds: number
  runs: { total: number; byStatus: Counts; byWorkflow: Array<{ project: string; workflow: string; total: number; byStatus: Counts; p50Ms: number; p95Ms: number; durations: number }> | null }
  timeline: Array<{ start: string; byStatus: Counts }>
  steps: { total: number; finished: number; failed: number; retried: number; failureRate: number; retryRate: number; toolCalls: number; toolErrors: number
    slowest: Array<{ project: string; workflow: string; step: string; count: number; p50Ms: number; p95Ms: number }> | null }
  approvals: { waiting: number; oldestWaiting: string | null; resolved: number; byResolution: Counts; p50Ms: number; p95Ms: number }
  llm: { calls: number; errors: number; promptTokens: number; completionTokens: number; costUsd: number; unpricedSteps: number; fallbacks: number
    models: Array<{ provider: string; model: string; calls: number; errors: number; promptTokens: number; completionTokens: number; costUsd: number; costKnown: boolean }> | null }
  workers: { total: number; online: number; workers: Array<{ name: string; labels: string[]; status: string; lastSeen: string; version: string }> }
  queue: { runsQueued: number; runsRunning: number; jobsQueued: number; jobsLeased: number; oldestQueued: string | null }
}

export type ExposeKind = 'hook' | 'mcp'
export interface ExposeKindView {
  enabled: boolean
  path: string
  url: string
  prefix?: string
  createdAt?: string
  lastUsedAt?: string
}
export interface ExposeView {
  workflow: string
  project: string
  tool: string
  hook: ExposeKindView
  mcp: ExposeKindView
  projectMcp: { path: string; url: string }
}
export interface ExposeIssued extends ExposeView {
  token: string
  snippet: unknown
  /** hook only: the HMAC signing secret, shown once */
  signingSecret?: string
  signingNote?: string
}
