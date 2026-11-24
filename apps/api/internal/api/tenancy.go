package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/model"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// ORGANIZATION SCOPING OF THE BROWSER API (#189, ADR 0035).
//
// A person signed in through an organization provider is bound to one tenant
// (Subject.Tenant, from user_tenants). Everything of another tenant — its
// projects, their workflows, runs, state, memory, proposals, bundles,
// conversations — is answered exactly as a thing that does not exist: 404,
// the same body, nothing changed.
//
// ONE decision: tenantVisible(r, project). Every tenant question is first
// turned into "which project is this?" (a workflow's is the project it was
// loaded from, a run's is the run's project, state's is its workflow's or its
// project's) and then asked here. The callers are:
//
//   - authorize, through tenantGate, for everything a request names in its
//     path or in ?project= — BEFORE the role check, so another tenant's thing
//     is a 404 and never a 403;
//   - the role checks (roles.go): a grant counts only inside the caller's
//     tenant, and an org-admin administers the tenant's projects;
//   - inScope (authz.go), which the handlers already call for what a body
//     names (a copy's destination, a drift proposal, a bundle's project);
//   - the listings, which filter on it (or, for runs and metrics, push the
//     same rule into SQL through callerTenant).
//
// Who sees what:
//
//	superadmin, worker, loopback   every tenant (no filter)
//	person in an organization      that tenant only
//	person in no organization      the default tenant: every project not
//	                               bound to a tenant — on an install without
//	                               organizations, everything, as before
//
// The shipped templates (engine.TemplatesSource) belong to no tenant: every
// signed-in person may read and copy them, like the rest of the shared
// registry.

// callerTenant is the tenant the caller is confined to. confined is false for
// a caller that sees every tenant: no subject (only reachable on a loopback
// bind), a worker, a superadmin.
func (s *Server) callerTenant(r *http.Request) (tenant string, confined bool) {
	sub, ok := SubjectFrom(r.Context())
	if !ok {
		return "", false
	}
	if sub.Kind == SubjectWorker || sub.Role == RoleSuperadmin {
		return "", false
	}
	if sub.Tenant == "" {
		return store.DefaultTenant, true
	}
	return sub.Tenant, true
}

// tenantVisible is THE tenant decision: may the caller see what belongs to
// this project? A project name that names nothing is the default tenant's,
// which is why a never-existed thing and another tenant's thing answer an
// organization's person the same way. A store error is "no".
func (s *Server) tenantVisible(r *http.Request, project string) bool {
	tenant, confined := s.callerTenant(r)
	if !confined || project == engine.TemplatesSource {
		return true
	}
	owner, err := s.projectTenant(r, project)
	return err == nil && owner == tenant
}

// tenantWritable is tenantVisible for the role checks, which decide what a
// caller may CHANGE: the shipped templates are readable by every tenant and
// so changeable by none — their env, state and memory would otherwise be a
// channel between organizations. A person in no organization keeps what
// they had.
func (s *Server) tenantWritable(r *http.Request, project string) bool {
	return s.tenantVisible(r, project) && (project != engine.TemplatesSource || orgPerson(r) == nil)
}

// projectTenant names a project's tenant from the bindings, read once per
// request.
func (s *Server) projectTenant(r *http.Request, project string) (string, error) {
	if s.store == nil {
		return store.DefaultTenant, nil
	}
	sub, ok := SubjectFrom(r.Context())
	if !ok {
		return s.store.ProjectTenant(r.Context(), project)
	}
	if !sub.projectTenantsLoaded {
		sub.projectTenants, sub.projectTenantsErr = s.store.ProjectTenants(r.Context())
		sub.projectTenantsLoaded = true
	}
	if sub.projectTenantsErr != nil {
		return "", sub.projectTenantsErr
	}
	if t, ok := sub.projectTenants[project]; ok {
		return t, nil
	}
	return store.DefaultTenant, nil
}

// orgPerson is the caller when it is a person in an organization, else nil.
func orgPerson(r *http.Request) *Subject {
	sub, ok := SubjectFrom(r.Context())
	if !ok || sub.Kind != SubjectUser || sub.Tenant == "" {
		return nil
	}
	return sub
}

// orgAdmin: an organization's org-admin, who administers every project of
// the tenant without member rows.
func orgAdmin(r *http.Request) bool {
	sub := orgPerson(r)
	return sub != nil && sub.OrgRole == config.OrgRoleAdmin
}

// orgMember: any person in an organization (org-admin or member). A member
// may create projects in the tenant, and run and save its workflows.
func orgMember(r *http.Request) bool { return orgPerson(r) != nil }

// ---- the gate in authorize ----

// tenantGate is authorize's tenant question, asked before the role question.
// It turns what the request names in its path (a project, a workflow, a
// template, a run, a proposal, a bundle, a state namespace) and in ?project=
// into a project and asks tenantVisible. false: answer 404.
//
// Something the path names that does not exist is let through for a person
// in no organization, whose handlers answer it as they always have; for a
// person in an organization it is a 404 here, the same as another tenant's.
func (s *Server) tenantGate(r *http.Request) bool {
	if _, confined := s.callerTenant(r); !confined {
		return true
	}
	org := orgMember(r)
	q := r.URL.Query()
	// ?project= names the project a request reads (runs, proposals, drift,
	// bundles, memory) or writes into (a save).
	if p := q.Get("project"); p != "" && !s.tenantVisible(r, p) {
		return false
	}
	path, method := r.URL.EscapedPath(), r.Method
	name, sub := "", ""
	at := func(prefix string) bool {
		if !strings.HasPrefix(path, prefix) {
			return false
		}
		parts := strings.SplitN(strings.TrimPrefix(path, prefix), "/", 3)
		name, _ = url.PathUnescape(parts[0])
		sub = ""
		if len(parts) > 1 {
			sub = parts[1]
		}
		return true
	}
	switch {
	case at("/api/projects/"):
		return s.tenantVisible(r, name)
	case at("/api/workflows/"):
		if method == http.MethodPost && sub == "" && (name == "reload" || name == "validate") {
			return true
		}
		// A save into ?project= writes into that project, checked above.
		// Whether the name is held elsewhere — by another tenant — does
		// not matter and must not show (orgWorkflow).
		if method == http.MethodPut && sub == "" && q.Get("project") != "" {
			return true
		}
		// A write to a workflow that does not exist — other than a save,
		// which creates one — is a 404 on an install with tenants, as one
		// of another tenant's is: a person without a role must not tell
		// the two apart by a 404 against a 403 (#189).
		write := method != http.MethodGet && method != http.MethodHead
		if write && !(method == http.MethodPut && sub == "") && s.eng.Definitions()[name] == nil && s.installHasTenants(r.Context()) {
			return false
		}
		return s.tenantVisible(r, s.eng.ProjectFor(name))
	case at("/api/templates/"):
		def, err := s.eng.Template(name)
		if err != nil {
			return !org
		}
		return s.tenantVisible(r, sourceProject(def))
	case at("/api/runs/"):
		id, err := uuid.Parse(name)
		if err != nil {
			return true // the handler answers 400
		}
		run, err := s.store.GetRun(r.Context(), id)
		if err != nil {
			return !org
		}
		return s.tenantVisible(r, run.Project)
	case at("/api/proposals/"):
		if name == "drift" {
			return true // ?project= above; the body's project in proposeDrift
		}
		id, err := uuid.Parse(name)
		if err != nil {
			return true
		}
		p, err := s.store.GetProposal(r.Context(), id)
		if err != nil {
			return !org
		}
		return s.tenantVisible(r, p.Project)
	case at("/api/bundles/"):
		if name == "tags" {
			return true // the body's project, in setBundleTag
		}
		b, err := s.store.BundleByDigest(r.Context(), name)
		if err != nil {
			return !org
		}
		return s.tenantVisible(r, b.Project)
	case path == "/api/state" && method == http.MethodPut:
		return true // the body names the namespace: setState (orgStateWrite)
	case path == "/api/state" || strings.HasPrefix(path, "/api/state/"):
		// A list or a delete names its namespace in the query. No scope, or
		// the global one, is the server's (stateProject "").
		return s.tenantVisible(r, s.requestStateProject(r, q.Get("scope"), q.Get("name")))
	}
	return true
}

// sourceProject is the project a definition was loaded from.
func sourceProject(d *workflow.Definition) string {
	if d.Source == "" {
		return "local"
	}
	return d.Source
}

// stateProject names the project a STORED state namespace belongs to, read
// from the stored name itself — never from which workflows happen to be
// loaded, because a row outlives its workflow (#189):
//
//	project  <project>                   that project
//	workflow <project>/<workflow>        that project (engine.StateWorkflow
//	step     <project>/<workflow>/<step>   keys a bound project's this way)
//	workflow <workflow>, step <workflow>/<step>
//	                                     a bare key: an unbound project's
//	                                     (the default tenant's), the only
//	                                     kind StateWorkflow leaves bare
//	global, anything else                "": the default tenant's
//
// tenantVisible then asks the project's binding, so a stored org project
// name ("acme--x") is acme's whether or not anything of it is loaded.
// A name from a REQUEST is turned into its stored name first
// (stateStoreName).
func stateProject(scope, key string) string {
	switch scope {
	case model.StateScopeProject:
		return key
	case model.StateScopeStep:
		i := strings.LastIndexByte(key, '/')
		if i <= 0 {
			return ""
		}
		key = key[:i]
		fallthrough
	case model.StateScopeWorkflow:
		if p, _, ok := strings.Cut(key, "/"); ok {
			return p
		}
	}
	return ""
}

// requestStateProject is stateProject for a namespace named in a request.
func (s *Server) requestStateProject(r *http.Request, scope, name string) string {
	return stateProject(scope, s.stateStoreName(r, scope, name))
}

// operatorOnly names the routes that are the server's and not any tenant's,
// which a person in an organization is refused (403) even where any
// signed-in person may otherwise read them (#189): the channel adapters and
// sending or receiving on them, module commands and module service watches,
// the server's classifier, and the server's health report.
func operatorOnly(r *http.Request) bool {
	path := r.URL.EscapedPath()
	switch {
	case path == "/api/channels", path == "/api/channels/send",
		strings.HasPrefix(path, "/api/channels/") && strings.HasSuffix(path, "/receive"):
		return true
	case path == "/api/judge", path == "/api/doctor", strings.HasPrefix(path, "/api/doctor/"):
		return true
	case strings.HasPrefix(path, "/api/modules/") && (strings.HasSuffix(path, "/call") || strings.Contains(path, "/watches")):
		return true
	}
	return false
}

// ---- project names inside an organization ----

// orgProjectSep joins a tenant and the short name its people gave a project.
// Two organizations may each have a project called "app"; on disk and in the
// store they are "acme--app" and "globex--app", and each is shown, and
// addressed, as "app" inside its own tenant.
const orgProjectSep = "--"

// storedProjectName is the name a project created by a person in tenant is
// stored under.
func storedProjectName(tenant, short string) string { return tenant + orgProjectSep + short }

// shortProjectName is how a stored project name is shown inside its tenant.
func shortProjectName(r *http.Request, stored string) string {
	if sub := orgPerson(r); sub != nil {
		return strings.TrimPrefix(stored, sub.Tenant+orgProjectSep)
	}
	return stored
}

// resolveProject turns the name a person in an organization addressed a
// project by into the stored one: the name itself when it is the tenant's,
// else the tenant's namespaced project of that short name, else unchanged
// (and then tenantVisible refuses it).
func (s *Server) resolveProject(r *http.Request, name string) string {
	sub := orgPerson(r)
	if sub == nil || name == "" || s.tenantVisible(r, name) {
		return name
	}
	if stored := storedProjectName(sub.Tenant, name); s.tenantVisible(r, stored) {
		return stored
	}
	return name
}

// orgWorkflow resolves the workflow name a person in an organization
// addressed INSIDE their tenant (#189): the name itself when it is one of
// the tenant's, else the tenant's own project/name of that bare name, else
// unchanged — and then another tenant's workflow of that name answers as one
// that never existed. Only the in-memory definitions and the request's
// already-loaded bindings are read, so a name another tenant holds costs
// exactly what a name nobody holds costs.
func (s *Server) orgWorkflow(r *http.Request, name string) string {
	if orgPerson(r) == nil || name == "" {
		return name
	}
	defs := s.eng.Definitions()
	if d := defs[name]; d != nil && s.tenantVisible(r, sourceProject(d)) {
		return name
	}
	if strings.Contains(name, "/") {
		return name // qualified: tenantGate decides
	}
	for _, src := range s.eng.Sources() {
		if src.Name != engine.TemplatesSource && defs[src.Name+"/"+name] != nil && s.tenantVisible(r, src.Name) {
			return src.Name + "/" + name
		}
	}
	return name
}

// addressInTenant rewrites a request from a person in an organization so
// that every name in it means the tenant's own thing, before tenantGate and
// every handler see it:
//
//   - a project named by its short name — /api/projects/{name}… or
//     ?project= — becomes the stored name (resolveProject);
//   - a workflow named by a bare name — /api/workflows/{name}…, and the
//     workflow (or step) namespace of /api/state?name= — becomes the
//     tenant's own (orgWorkflow). A save (PUT) keeps the bare name, which
//     is the definition's, and names the project in ?project= instead.
//
// The URL and the router's path are both rewritten, so the router, the
// checks and the handlers agree on what was asked for.
func (s *Server) addressInTenant(r *http.Request) {
	if orgPerson(r) == nil {
		return
	}
	q := r.URL.Query()
	if p := q.Get("project"); p != "" {
		if stored := s.resolveProject(r, p); stored != p {
			q.Set("project", stored)
			r.URL.RawQuery = q.Encode()
		}
	}
	path := r.URL.EscapedPath()
	if (path == "/api/state" || strings.HasPrefix(path, "/api/state/")) && q.Get("name") != "" {
		if n := s.tenantStateName(r, q.Get("scope"), q.Get("name")); n != q.Get("name") {
			q.Set("name", n)
			r.URL.RawQuery = q.Encode()
		}
	}
	if name, ok := pathSegment(path, "/api/projects/"); ok {
		if stored := s.resolveProject(r, name); stored != name {
			rewriteSegment(r, "/api/projects/", stored)
		}
		return
	}
	if name, ok := pathSegment(path, "/api/workflows/"); ok {
		key := s.orgWorkflow(r, name)
		if key == name {
			return
		}
		project, bare, _ := strings.Cut(key, "/")
		if r.Method == http.MethodPut && strings.TrimPrefix(path, "/api/workflows/"+url.PathEscape(name)) == "" {
			if q.Get("project") == "" {
				q.Set("project", project)
				r.URL.RawQuery = q.Encode()
			}
			if bare == name {
				return
			}
		}
		rewriteSegment(r, "/api/workflows/", key)
	}
}

// tenantStateName is orgWorkflow for a state namespace's name: a
// workflow's, or a step's (<workflow>/<step>).
func (s *Server) tenantStateName(r *http.Request, scope, name string) string {
	switch scope {
	case model.StateScopeWorkflow:
		return s.orgWorkflow(r, name)
	case model.StateScopeStep:
		if i := strings.LastIndexByte(name, '/'); i > 0 {
			return s.orgWorkflow(r, name[:i]) + name[i:]
		}
	}
	return name
}

// stateStoreName is the name a namespace is STORED under: a workflow's (or
// its steps') as engine.StateWorkflow keys it, anything else as named.
func (s *Server) stateStoreName(r *http.Request, scope, name string) string {
	switch scope {
	case model.StateScopeWorkflow:
		return s.eng.StateWorkflow(r.Context(), name, "")
	case model.StateScopeStep:
		if i := strings.LastIndexByte(name, '/'); i > 0 {
			return s.eng.StateWorkflow(r.Context(), name[:i], "") + name[i:]
		}
	}
	return name
}

// pathSegment is the first path segment after prefix, unescaped.
func pathSegment(path, prefix string) (string, bool) {
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, prefix), "/")
	name, err := url.PathUnescape(seg)
	return name, err == nil && name != ""
}

// rewriteSegment replaces the first path segment after prefix with name, in
// the URL and in the router's path.
func rewriteSegment(r *http.Request, prefix, name string) {
	path := r.URL.EscapedPath()
	_, rest, slash := strings.Cut(strings.TrimPrefix(path, prefix), "/")
	escaped := prefix + url.PathEscape(name)
	if slash {
		escaped += "/" + rest
	}
	if rctx := chi.RouteContext(r.Context()); rctx != nil && strings.HasSuffix(rctx.RoutePath, strings.TrimPrefix(path, "/api")) {
		rctx.RoutePath = strings.TrimSuffix(rctx.RoutePath, strings.TrimPrefix(path, "/api")) + strings.TrimPrefix(escaped, "/api")
	}
	r.URL.RawPath = escaped
	if p, err := url.PathUnescape(escaped); err == nil {
		r.URL.Path = p
	}
}

// ---- the authoring guard for organizations (orgPolicy: guarded) ----

// orgGuardSave refuses, for a person whose organization policy is guarded
// (orgGuarded), a definition the customer authoring guard refuses: no `run:`
// shell step, no tools (file writes among them), no mount, env, jobs, uses,
// runs-on — and no triggers, since a saved schedule or hook is a run the
// scheduler starts later with no person in front of it. nil for everyone
// else.
func (s *Server) orgGuardSave(r *http.Request, d *workflow.Definition) error {
	if d == nil || !s.orgGuarded(r) {
		return nil
	}
	if err := customerWorkflowGuard(d); err != nil {
		return fmt.Errorf("refused by your organization's policy (guarded): %w", err)
	}
	return nil
}

// orgGuardRun is orgGuardSave for a run, a dispatch or a dry run of what is
// already on disk: the same checks, triggers aside — this request is the
// person starting the run, and a trigger in the file does not start it.
func (s *Server) orgGuardRun(r *http.Request, d *workflow.Definition) error {
	if d == nil || !s.orgGuarded(r) {
		return nil
	}
	if err := customerRunGuard(d); err != nil {
		return fmt.Errorf("refused by your organization's policy (guarded): %w", err)
	}
	return nil
}

// tenantSkips is the caller's tenant's load problems. A problem of a
// tenant's own workflow can still name another tenant's project — "the name
// "deploy" is already used by source "globex-app"" (#163) — and such a
// reason is replaced with one that names nobody.
func (s *Server) tenantSkips(r *http.Request, skips []workflow.Skip) []workflow.Skip {
	out := []workflow.Skip{}
	for _, sk := range skips {
		if !s.tenantVisible(r, sk.Source) {
			continue
		}
		for _, src := range s.eng.Sources() {
			if !s.tenantVisible(r, src.Name) && strings.Contains(sk.Reason, `"`+src.Name) {
				sk.Reason = "the name is already used by a workflow this account cannot see"
				break
			}
		}
		out = append(out, sk)
	}
	return out
}

// tenantRunGuard is the engine's run guard (engine.SetRunGuard): asked before
// every execution, whoever or whatever starts it — a person, a schedule, a
// message, a hook, an MCP call, a retry, a run continuing after an approval.
// A workflow of a tenant whose policy is guarded (tenantGuarded) must pass
// customerRunGuard. The default tenant, and a tenant with no people, are not
// guarded.
func (s *Server) tenantRunGuard(ctx context.Context, project string, def *workflow.Definition) error {
	if s.store == nil {
		return nil
	}
	tenant, err := s.store.ProjectTenant(ctx, project)
	if err != nil {
		return fmt.Errorf("refused: the tenant of project %q cannot be read: %w", project, err)
	}
	if err := orgMayUseRunner(tenant, runnerLabels(def)); err != nil {
		return err
	}
	if tenant == store.DefaultTenant || !s.tenantGuarded(ctx, tenant) {
		return nil
	}
	if err := customerRunGuard(def); err != nil {
		return fmt.Errorf("refused by the organization's policy (guarded): %w", err)
	}
	return nil
}

// tenantGuarded: a tenant's policy is guarded when any person in it signs in
// through a provider that does not say orgPolicy "full" (orgGuarded's rule,
// for the tenant). It fails closed: a lookup that fails, or a provider no
// longer configured, is guarded.
func (s *Server) tenantGuarded(ctx context.Context, tenant string) bool {
	provs, err := s.store.TenantPeopleProviders(ctx, tenant)
	if err != nil {
		return true
	}
	for _, name := range provs {
		if p := s.providers[name]; p == nil || p.Config.OrgPolicy != config.OrgPolicyFull {
			return true
		}
	}
	return false
}

// eventVisible: a run.child event names the run it started; one in a tenant
// the caller cannot see is left out of the stream (#189).
func (s *Server) eventVisible(r *http.Request, ev *store.Event) bool {
	if ev.Kind != "run.child" {
		return true
	}
	var p struct {
		RunID string `json:"runId"`
	}
	if json.Unmarshal(ev.Payload, &p) != nil {
		return false
	}
	id, err := uuid.Parse(p.RunID)
	if err != nil {
		return false
	}
	child, err := s.store.GetRun(r.Context(), id)
	return err == nil && s.tenantVisible(r, child.Project)
}

// installHasTenants: some tenant other than the default one exists — an
// install with organizations (or service tenants). A store error is "yes".
func (s *Server) installHasTenants(ctx context.Context) bool {
	if s.store == nil {
		return false
	}
	ts, err := s.store.ListTenants(ctx)
	if err != nil {
		return true
	}
	for _, t := range ts {
		if t.ID != store.DefaultTenant {
			return true
		}
	}
	return false
}

// noOrgSeparator refuses a project or workflow name that carries "--" from
// anyone not creating inside an organization's own namespace, on an install
// with tenants (#189): "<tenant>--<name>" is how an organization's projects
// are stored, and a default-tenant workflow or project named like one is a
// squat on its name. A superadmin, the operator, may. The answer is 400 to
// a person who may create there; a person who may not (no role on the
// project, or a project create, which needs a superadmin) is refused 403 by
// authorize first, as for any create they may not make. It answers itself;
// true means go on.
func (s *Server) noOrgSeparator(w http.ResponseWriter, r *http.Request, name string) bool {
	if !strings.Contains(name, orgProjectSep) || orgPerson(r) != nil || s.isSuper(r) || !s.installHasTenants(r.Context()) {
		return true
	}
	writeErr(w, http.StatusBadRequest, fmt.Errorf("a name may not contain %q on an install with organizations", orgProjectSep))
	return false
}

// orgMayUseRunner is THE policy for remote runners (`runs-on`) of a tenant's
// workflows, asked at save, at validation and before every execution (the
// engine's run guard). A runner holds the server's environment, not a
// project's: it cannot receive an organization's own model keys (byok), so
// an organization's project may use none today. The default tenant uses
// runners as before.
//
// "Bring your own runner" plugs in HERE and nowhere else: a runner an
// organization registered itself, holding its own keys, would be allowed
// when every label names one of that tenant's runners.
func orgMayUseRunner(tenant string, labels []string) error {
	if tenant == "" || tenant == store.DefaultTenant || len(labels) == 0 {
		return nil
	}
	return fmt.Errorf("runs-on %q is not available to an organization's project: the shared runners cannot use the project's own model keys", labels[0])
}

// runnerLabels is every runner label a definition names: its own default,
// each job's and each step's (nested steps included).
func runnerLabels(d *workflow.Definition) []string {
	if d == nil {
		return nil
	}
	var out []string
	add := func(l string) {
		if l != "" {
			out = append(out, l)
		}
	}
	add(d.RunsOn)
	for _, j := range d.Jobs {
		if j != nil {
			add(j.RunsOn)
		}
	}
	var walk func([]workflow.Step)
	walk = func(steps []workflow.Step) {
		for _, st := range steps {
			add(st.RunsOn)
			walk(st.Steps)
		}
	}
	walk(d.Steps)
	for _, j := range d.Jobs {
		if j != nil {
			walk(j.Steps)
		}
	}
	return out
}

// saveRunnerPolicy is orgMayUseRunner for a definition saved into project
// (or, with no project, by the caller's organization).
func (s *Server) saveRunnerPolicy(r *http.Request, project string, def *workflow.Definition) error {
	tenant := store.DefaultTenant
	if sub := orgPerson(r); sub != nil {
		tenant = sub.Tenant
	}
	if project != "" && s.store != nil {
		t, err := s.store.ProjectTenant(r.Context(), project)
		if err != nil {
			return fmt.Errorf("refused: the tenant of project %q cannot be read", project)
		}
		tenant = t
	}
	return orgMayUseRunner(tenant, runnerLabels(def))
}
