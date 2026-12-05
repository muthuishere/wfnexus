package api

import (
	"errors"
	"fmt"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"net/http"
	"strings"
)

// What a subject may do (ADR 0017).
//
// AUTHORIZATION IS NEVER DELEGATED. A request may carry any provider assertion
// it likes — an OIDC id_token, a group claim, an `X-` header naming a role —
// and none of it is read here. Authentication says WHO; this file says WHAT,
// out of the local `roles` table, and a role revoked locally stops working on
// the next request whatever the provider still asserts. (ADR 0035: an
// organization's role claim may only SELECT, at sign-in, among the roles the
// operator's roleMap declares; it is never a role itself, and never read here.)

// The permission vocabulary. It is named from the routes that EXIST rather
// than invented, and it is stored in roles.permissions — the role set is rows,
// never a set baked into the binary.
const (
	PermPublic = "public" // how a subject is obtained, or a liveness check

	PermWorkflowsRead  = "workflows:read"
	PermWorkflowsWrite = "workflows:write"
	PermRunsRead       = "runs:read"
	PermRunsWrite      = "runs:write"
	PermRegistryRead   = "registry:read"
	PermRegistryWrite  = "registry:write"
	PermProjectsRead   = "projects:read"
	PermProjectsWrite  = "projects:write"
	PermEnvRead        = "env:read"
	PermEnvWrite       = "env:write"
	PermStateRead      = "state:read"
	PermStateWrite     = "state:write"
	PermWorkersRead    = "workers:read"
	PermWorkersWrite   = "workers:write"
	PermBundlesRead    = "bundles:read"
	PermPublish        = "publish"
	PermAdminRead      = "admin:read"
	PermAdminWrite     = "admin:write"
)

// DefaultRoles is the role vocabulary, written to the roles table at first
// boot so the Roles page has rows to show (ADR 0028). It is NOT consulted for
// authorization: the four roles are fixed and their reach is code (roles.go).
func DefaultRoles() map[string][]string {
	return map[string][]string{
		RoleSuperadmin:       {"*"},
		store.ProjectAdmin:   {"one project: its workflows, members and settings"},
		store.WorkflowAdmin:  {"one workflow: edit, publish, expose, approve, members"},
		store.WorkflowRunner: {"one workflow: run it, see its runs, answer its approvals"},
	}
}

// RoleSuperadmin is the one global role; users.role is it or "".
const RoleSuperadmin = "superadmin"

// resourcePerms maps the first path segment under /api to its read and write
// permission. Two permissions per resource, read on GET and write on anything
// else, is the whole rule — a per-route vocabulary would be a list nobody
// keeps current, and a route that fell off it would silently be unguarded.
var resourcePerms = map[string][2]string{
	"workflows": {PermWorkflowsRead, PermWorkflowsWrite},
	"dryrun":    {PermWorkflowsRead, PermWorkflowsRead},
	"proposals": {PermWorkflowsRead, PermWorkflowsWrite},
	"templates": {PermWorkflowsRead, PermWorkflowsWrite},
	"runs":      {PermRunsRead, PermRunsWrite},
	// Sending on a channel is what a `send:` step does; reading one is
	// reading what runs were told (ADR 0023).
	"channels": {PermRunsRead, PermRunsWrite},
	// A conversation is the runs of one chat (ADR 0026).
	"conversations": {PermRunsRead, PermRunsWrite},
	"skills":        {PermRegistryRead, PermRegistryWrite},
	// Git repositories of skills: importing one changes the registry.
	"skill-sources": {PermRegistryRead, PermRegistryWrite},
	// Modules ride skill sources (ADR 0028); listing them is a registry read.
	"modules":     {PermRegistryRead, PermRegistryWrite},
	"tools":       {PermRegistryRead, PermRegistryWrite},
	"mcp":         {PermRegistryRead, PermRegistryWrite},
	"providers":   {PermRegistryRead, PermRegistryWrite},
	"classifiers": {PermRegistryRead, PermRegistryWrite},
	// Asking the server's classifier spends its key, so it is a run-level
	// action, not a registry read.
	"judge":      {PermRunsWrite, PermRunsWrite},
	"adapters":   {PermRegistryRead, PermRegistryWrite},
	"registries": {PermRegistryRead, PermRegistryWrite},
	"models":     {PermRegistryRead, PermRegistryWrite},
	// What each model costs: configuration next to the providers it prices.
	"prices": {PermRegistryRead, PermRegistryWrite},
	// How runs went, what they cost, what is waiting: reading runs, in sum.
	"metrics":  {PermRunsRead, PermRunsRead},
	"doctor":   {PermRegistryRead, PermRegistryWrite},
	"sources":  {PermProjectsRead, PermProjectsWrite},
	"projects": {PermProjectsRead, PermProjectsWrite},
	// The closed list projects and templates choose from: reading it is
	// reading projects; it has no write route.
	"categories": {PermProjectsRead, PermProjectsWrite},
	"env":        {PermEnvRead, PermEnvWrite},
	"state":      {PermStateRead, PermStateWrite},
	// Workflow memory is the implicit half of state: the same permissions.
	"memory":  {PermStateRead, PermStateWrite},
	"workers": {PermWorkersRead, PermWorkersWrite},
	"bundles": {PermBundlesRead, PermPublish},
	"users":   {PermAdminRead, PermAdminWrite},
	// Tenants and their service principals: an operator's permission.
	"tenants": {PermAdminRead, PermAdminWrite},
	// The tenant routes a service principal calls. They are reachable ONLY by
	// a service subject; the handlers refuse anything else (tenants.go).
	"svc":   {PermPublic, PermPublic},
	"roles": {PermAdminRead, PermAdminWrite},
	// carry installs binaries and config on the server and workers: what
	// runs on the machine, so it is an operator's permission.
	"carry": {PermAdminRead, PermAdminWrite},
	// How a subject is obtained, and what it may always ask about itself.
	"device": {PermPublic, PermPublic},
	"health": {PermPublic, PermPublic},
	"whoami": {PermPublic, PermPublic},
	"tokens": {PermPublic, PermPublic},
	// Browser sessions (session.go). The link handler demands a user subject
	// itself; /auth/session is how a subject is obtained.
	"auth":    {PermPublic, PermPublic},
	"install": {PermRegistryRead, PermRegistryWrite},
}

// PermissionFor names the permission a request needs. An empty string means no
// permission is defined for that route, which the route table test treats as a
// failure — a route nobody named is a route nobody guarded.
func PermissionFor(method, path string) string {
	// Public because the caller may hold only a registration token, which
	// is not a subject. The handler refuses a missing or wrong token; this
	// line only stops the middleware refusing it first.
	if method == http.MethodGet && path == "/api/workers/providers" {
		return PermPublic
	}
	// The same for join: the registration token is in the body and
	// Engine.Join checks it.
	if method == http.MethodPost && path == "/api/workers/join" {
		return PermPublic
	}
	// A service module's own token, checked in the handler (skillsources.go).
	if strings.HasPrefix(path, "/api/service-self/") || strings.HasPrefix(path, "/api/module-self/") {
		return PermPublic
	}
	// Built-in tools: reading is a workers read; updating installs binaries
	// on every runner — an operator's permission.
	if strings.HasPrefix(path, "/api/builtins") {
		if method == http.MethodGet {
			return PermWorkersRead
		}
		return PermAdminWrite
	}
	// Calling a module command starts a run (#109).
	if method == http.MethodPost && strings.HasPrefix(path, "/api/modules/") && strings.HasSuffix(path, "/call") {
		return PermRunsWrite
	}
	// Installing a module's CLI runs a command on the server; configuring it
	// writes the system env store.
	if method == http.MethodPost && strings.HasPrefix(path, "/api/modules/") && strings.HasSuffix(path, "/install") {
		return PermAdminWrite
	}
	if method == http.MethodPut && strings.HasPrefix(path, "/api/modules/") && strings.HasSuffix(path, "/config") {
		return PermEnvWrite
	}
	// Installing a skill or an MCP server puts code the server will RUN on the
	// machine — the same reach as carry — so it is an operator's permission,
	// not a registry editor's.
	if method != http.MethodGet && method != http.MethodHead &&
		(strings.HasPrefix(path, "/api/skills/installed") || strings.HasPrefix(path, "/api/mcp/")) {
		return PermAdminWrite
	}
	// Starting a run of a workflow is a run, not an edit of it (ADR 0028):
	// a `user` may run what it can see.
	if method == http.MethodPost && strings.HasPrefix(path, "/api/workflows/") &&
		(strings.HasSuffix(path, "/runs") || strings.HasSuffix(path, "/dispatches")) {
		return PermRunsWrite
	}
	// A project's env holds its settings and secrets: env, not project, perms.
	if strings.HasPrefix(path, "/api/projects/") && strings.Contains(path, "/env") {
		if method == http.MethodGet || method == http.MethodHead {
			return PermEnvRead
		}
		return PermEnvWrite
	}
	seg := strings.Trim(strings.TrimPrefix(path, "/api"), "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	p, ok := resourcePerms[seg]
	if !ok {
		return ""
	}
	if method == http.MethodGet || method == http.MethodHead {
		return p[0]
	}
	return p[1]
}

// can answers whether a subject holds a permission. A NIL subject is only
// reachable on a loopback bind, where there is no identity to authorize and the
// machine is the trust boundary — so the check is not reached rather than
// waived for a principal.
func (s *Server) can(r *http.Request, perm string) bool {
	if perm == PermPublic {
		return true
	}
	sub, ok := SubjectFrom(r.Context())
	if !ok {
		return s.loopbackOnly
	}
	// A service principal holds no permission in this table: it is confined
	// to /api/svc/ by authorize, and this is the second wall.
	if sub.Kind == SubjectService || sub.Kind == SubjectAccount {
		return false
	}
	// A worker is a machine claiming jobs; authWorker on the four worker routes
	// is its authorization and this table is not about it.
	if sub.Kind == SubjectWorker {
		return true
	}
	if sub.Role == RoleSuperadmin {
		return true
	}
	// Everyone signed in may READ the catalogue (runs are then filtered to
	// what they may see). Every write, and the sensitive reads, is a scoped
	// check in roles.go.
	return signedInReads[perm]
}

// authorize is the middleware half: it refuses before the handler runs.
func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A service principal reaches the tenant routes and nothing else. Its
		// tenant comes from its credential, so no route outside /api/svc/
		// (none of which filter by tenant) may serve it.
		if sub, ok := SubjectFrom(r.Context()); ok && (sub.Kind == SubjectService || sub.Kind == SubjectAccount) {
			// The escaped path, because that is what the router matches on.
			if !strings.HasPrefix(r.URL.EscapedPath(), "/api/svc/") {
				writeErr(w, http.StatusForbidden, errors.New("forbidden"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		perm := PermissionFor(r.Method, r.URL.Path)
		if perm == "" {
			// A route with no named permission is refused, not allowed. The
			// table test exists so this never fires in practice; if it does,
			// the fail-closed direction is the only defensible one.
			writeErr(w, http.StatusForbidden, errors.New("forbidden"))
			return
		}
		if passwordChangeRequired(r) {
			writeErr(w, http.StatusForbidden, errors.New("password change required: set a new password first"))
			return
		}
		// #189: another tenant's thing is a 404, asked BEFORE the role
		// question so it is never a 403 (tenancy.go). A person in an
		// organization addresses the tenant's projects and workflows by
		// short and bare names; those become the tenant's own first.
		s.addressInTenant(r)
		if !s.tenantGate(r) {
			notFound(w)
			return
		}
		if orgMember(r) && operatorOnly(r) {
			writeErr(w, http.StatusForbidden, errors.New("forbidden: this is the operator's"))
			return
		}
		// A grant at the addressed scope (ADR 0028) allows what reading
		// alone does not.
		if !s.can(r, perm) && !s.scopedAllows(r) {
			writeErr(w, http.StatusForbidden, fmt.Errorf("forbidden: this subject does not hold %s", perm))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- project scope ----

// errNotFound is the ONE answer a request outside scope gets. A scoped subject
// must not be able to learn that project B's workflow exists by the difference
// between "forbidden" and "not found" — so out-of-scope and absent are the same
// status and the same body, here, in one place.
var errNotFound = errors.New("not found")

func notFound(w http.ResponseWriter) { writeErr(w, http.StatusNotFound, errNotFound) }

// scopeOf is the project a subject is confined to. Empty means every project
// the role allows, which is what an unscoped token and a loopback request both
// resolve to.
func (s *Server) scopeOf(r *http.Request) string {
	sub, ok := SubjectFrom(r.Context())
	if !ok {
		return ""
	}
	return sub.Project
}

// inScope reports whether a resource's project is within the caller's scope:
// the project a scoped token is confined to, and the caller's tenant
// (tenantVisible, #189).
func (s *Server) inScope(r *http.Request, project string) bool {
	scope := s.scopeOf(r)
	return (scope == "" || scope == project) && s.tenantVisible(r, project)
}

// workflowInScope is the gate every workflow-addressed route goes through. It
// returns false having ALREADY answered, so a caller cannot forget to.
func (s *Server) workflowInScope(w http.ResponseWriter, r *http.Request, name string) bool {
	if s.inScope(r, s.eng.ProjectFor(name)) {
		return true
	}
	notFound(w)
	return false
}
