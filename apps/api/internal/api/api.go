// Package api exposes the REST + SSE surface consumed by the React UI.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/google/uuid"
	tn "github.com/muthuishere/toolnexus/golang"

	"github.com/muthuishere/wfnexus/apps/api/internal/auth"
	"github.com/muthuishere/wfnexus/apps/api/internal/blob"
	"github.com/muthuishere/wfnexus/apps/api/internal/buildinfo"
	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/issuer"
	"github.com/muthuishere/wfnexus/apps/api/internal/login"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

type Server struct {
	eng   *engine.Engine
	store *store.Store
	blob  blob.Store
	// bindLocks serialises binds of one project (tenants.go).
	bindLocks sync.Map // project -> *sync.Mutex
	// uiDir is a built bundle ON DISK; uiFS is the copy compiled into the
	// binary. The directory WINS whenever it holds an index.html — a developer
	// who just ran `npm run build`, and the tarball that ships a `ui/` folder,
	// must both see their own files rather than a bundle baked in at release
	// time. The embedded copy exists only so a downloaded binary with nothing
	// beside it still serves the app.
	uiDir string
	uiFS  fs.FS

	// The bind address, and what it decides. Computed once at construction so
	// no request path can reach a different answer.
	addr         string
	loopbackOnly bool

	// serviceRuns lets a service principal START a workflow it is allowed
	// (tenants.go). It is false and nothing in configuration sets it: it
	// stays off until write steps always pause for approval and the engine
	// hands over write inputs (#146, #148). Only tests set it, through
	// serviceRunsForTest.
	serviceRuns bool
	// customerAPI turns on the customer routes (customer.go). Off, and only
	// tests set it, through customerAPIForTest.
	customerAPI bool

	// issuer verifies an external issuer's access tokens (issuer.go); nil
	// when none is configured, and then no such token resolves.
	issuer *issuer.Verifier

	// The RFC 8628 §5.2 rate limit on the verification endpoint.
	verify *verifyLimiter
	// Password sign-in attempts, per source and per username (ADR 0025).
	pwLimit *passwordLimiter

	// authn answers "which person is this" for subject resolution and device
	// approval (ADR 0017). Local users are the only implementation; the field
	// exists so the next one is a constructor change, not a handler rewrite.
	authn auth.Authenticator

	// exposeLimit rate-limits the public hook and MCP endpoints (expose.go).
	exposeLimit *rateLimiter

	// jwtKey signs and verifies access tokens (ADR 0028), derived from the
	// env-store key.
	jwtKey []byte

	// providers are the configured login providers (ADR 0028), by name.
	providers map[string]*login.Provider

	// events delivers signed run events to each project's URL (events.go).
	events *eventLoop
}

// isLoopback reports whether a bind address is reachable only from this
// machine. An empty host (":8090", the form the container manifests use) binds
// every interface and is therefore NOT loopback — treating it as one is the
// config mistake the whole rule exists to catch.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// New wires the routes. uiDir may be empty and uiFS may be nil; if both are,
// the UI routes 404 and the API still serves, which is what a headless
// deployment wants.
//
// addr is the bind address the server will listen on. The handler needs it
// because how it is reachable is the only thing that decides whether
// authentication applies: bound to loopback the machine is the trust boundary,
// bound anywhere else it is not. That is a property of the code rather than a
// setting, so there is nothing to switch off.
func New(eng *engine.Engine, st *store.Store, bl blob.Store, addr, uiDir string, uiFS fs.FS) http.Handler {
	s := &Server{eng: eng, store: st, blob: bl, addr: addr, loopbackOnly: isLoopback(addr), uiDir: uiDir, uiFS: uiFS, verify: newVerifyLimiter(), pwLimit: newPasswordLimiter(),
		authn: auth.Local{Store: st}, exposeLimit: newRateLimiter(exposeRatePerMin, exposeRateBurst),
		jwtKey: jwtKeyFor(eng.Secrets())}
	if fixedJWTKey != nil {
		s.jwtKey = fixedJWTKey
	}
	s.serviceRuns = serviceRunsForTest
	s.customerAPI = customerAPIForTest
	s.issuer = newIssuerVerifier(eng.TokenIssuerConfig())
	if issuerForTest != nil {
		s.issuer = issuerForTest
	}
	buildProviders(s)
	// Every execution asks the tenant's organization policy first (#189).
	eng.SetRunGuard(s.tenantRunGuard)
	if w := proxyWarning(s.loopbackOnly, eng.TrustedProxies()); w != "" {
		log.Print(w)
	}
	// State a bound project's workflows kept under bare names from before
	// the binding (or before #189) moves to their qualified names.
	if st != nil {
		if bound, err := st.ProjectTenants(context.Background()); err == nil {
			for p := range bound {
				if _, err := eng.RekeyBoundState(context.Background(), p); err != nil {
					log.Printf("state: moving the state of %s to its bound keys: %v", p, err)
				}
			}
		}
	}
	s.events = newEventLoop()
	if st != nil {
		eng.OnRunStatus(s.recordRunEvent)
		// Events still owed from before a restart are delivered now.
		if due, err := st.DueEvents(context.Background(), 1); err == nil && len(due) > 0 {
			s.kickEvents()
		}
	}
	r := chi.NewRouter()
	// clientIP, not chi's RealIP: RealIP believes forwarding headers from
	// anyone, which let any caller choose its own rate-limit key (clientip.go).
	r.Use(middleware.RequestID, withRequestID, clientIP(eng.TrustedProxies()), middleware.Logger, middleware.Recoverer)
	// Route on the ESCAPED path so an encoded slash survives routing.
	//
	// A workflow from an imported source is addressed as `source/name`, and chi
	// unescapes before matching — so `demo%2Fchecks` became the path segments
	// `demo` and `checks`, matched nothing, and answered "workflow not found"
	// for a workflow that was loaded. Handlers take the name through
	// urlName(), which unescapes it again.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if rctx := chi.RouteContext(req.Context()); rctx != nil {
				rctx.RoutePath = req.URL.EscapedPath()
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Use(cors.Handler(cors.Options{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET", "POST", "PUT", "DELETE"}, AllowedHeaders: []string{"*"}}))
	// Compress text answers. Over a remote link (the wfx SSH tunnel, ~150ms+
	// RTT) the bytes are the cost: the UI bundle is 413KB raw and 120KB
	// gzipped, a run list 63KB vs 5KB. Only text types are compressed, so the
	// SSE stream (text/event-stream) and bundle downloads stream untouched.
	r.Use(middleware.Compress(5))

	r.Route("/api", func(r chi.Router) {
		// Installed UNCONDITIONALLY — there is no branch that omits it and no
		// setting that disables it. What varies is only what it does when
		// nothing resolves: see requireSubject in auth.go.
		r.Use(s.requireSubject)
		// ...and then WHAT it may do, out of the local roles table. Also
		// unconditional: a route with no named permission is refused rather
		// than allowed (authz.go).
		r.Use(s.authorize)

		// The device grant (RFC 8628). /code and /token are how a subject is
		// obtained, so they cannot require one; /verify is the human's
		// approval and does.
		r.Post("/device/code", s.deviceAuthorize)
		r.Post("/device/token", s.deviceToken)
		r.Post("/device/verify", s.deviceVerify)
		r.Get("/whoami", s.whoami)
		r.Delete("/tokens/self", s.revokeSelf)
		// Browser sessions (session.go): the UI's own device-grant poll, and
		// the one-time sign-in link `wfx ui` asks for.
		r.Post("/auth/session", s.browserSession)
		r.Post("/auth/link", s.browserLink)
		// Username and password (ADR 0025): the same session cookie.
		r.Post("/auth/password", s.passwordSignIn)
		r.Post("/auth/password/change", s.changeOwnPassword)
		r.Post("/auth/refresh", s.refresh)
		r.Get("/auth/providers", s.listLoginProviders)
		r.Get("/auth/oauth/{provider}/start", s.oauthStart)
		r.Get("/auth/oauth/{provider}/callback", s.oauthCallback)

		// Administration: users and roles are ROWS, created, edited and
		// deleted here rather than fixed in the binary (ADR 0017).
		r.Get("/users", s.listUsers)
		r.Post("/users", s.createUser)
		r.Put("/users/{name}", s.updateUser)
		r.Post("/users/{name}/password", s.setUserPassword)
		r.Delete("/users/{name}", s.deleteUser)
		// Account links pending an admin's confirmation (providers.go).
		r.Get("/users/links", s.listPendingLinks)
		r.Post("/users/{name}/link/confirm", s.confirmLink)
		r.Post("/users/{name}/link/reject", s.rejectLink)
		// The PUBLISH direction (ADR 0018). Mounted only where a publish can
		// be attributed and stored — see publishingEnabled. On a default
		// single-machine install these paths 404, which is what "absent, not
		// degraded" means.
		if s.publishingEnabled() {
			r.Post("/bundles", s.publishBundle)
			r.Get("/bundles", s.listBundles)
			r.Put("/bundles/tags/{tag}", s.setBundleTag)
			r.Get("/bundles/{digest}", s.getBundle)
			r.Get("/bundles/{digest}/tar", s.getBundleTar)
			r.Post("/bundles/{digest}/install", s.installBundle)
		}

		r.Get("/roles", s.listRoles)
		r.Put("/roles/{name}", s.saveRole)
		r.Delete("/roles/{name}", s.deleteRole)

		// Tenants, service principals and the tenant routes (tenants.go).
		s.tenantRoutes(r)

		// Public and cheap, and it says WHICH build answered: a deployment
		// must be able to prove the release it runs.
		r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
			bi := buildinfo.Get()
			writeJSON(w, 200, map[string]any{"ok": true, "version": bi.Version, "commit": bi.Commit})
		})
		r.Get("/skills", s.listSkills)
		s.skillSourceRoutes(r)
		r.Get("/tools", s.listTools)
		r.Get("/workflows", s.listWorkflows)
		r.Post("/workflows/reload", s.reloadWorkflows)
		r.Get("/workflows/{name}", s.getWorkflow)
		// Templates — workflows that exist to be copied.
		r.Get("/templates", s.listTemplates)
		r.Get("/templates/{name}", s.getTemplate)
		r.Post("/templates/{name}/copy", s.copyTemplate)
		r.Post("/workflows/{name}/copy", s.copyWorkflow)
		r.Post("/workflows/validate", s.validateWorkflow)
		r.Get("/mcp", s.listMcp)
		r.Get("/providers", s.listProviders)
		r.Get("/providers/{name}/models", s.providerModels)
		r.Get("/adapters", s.listAdapters)
		r.Get("/classifiers", s.listClassifiers)
		r.Post("/judge", s.judgeItems)
		r.Get("/registries", s.listRegistries)
		r.Get("/models", s.listModels)
		r.Get("/doctor", s.doctor)
		r.Get("/doctor/wfx", s.wfxInfo)
		// Tools, config files and env defaults on the server or a worker,
		// through the server's own carry (carry.go).
		s.carryRoutes(r)
		// `wfx skill` and `wfx mcp`: installs on this server, versioned in carry.
		s.packageRoutes(r)
		r.Get("/projects", s.listProjects)
		r.Post("/projects", s.createProject)
		r.Get("/projects/{name}", s.getProject)
		r.Patch("/projects/{name}", s.patchProject)
		r.Get("/categories", s.listCategories)
		// The env store: system-wide, and per project.
		r.Get("/env", s.listSystemEnv)
		r.Put("/env", s.setSystemEnv)
		r.Delete("/env/{key}", s.deleteSystemEnv)
		r.Get("/projects/{name}/env", s.listProjectEnv)
		r.Put("/projects/{name}/env", s.setProjectEnv)
		r.Delete("/projects/{name}/env/{key}", s.deleteProjectEnv)
		r.Delete("/projects/{name}", s.deleteProject)
		r.Get("/projects/{name}/events", s.getProjectEvents)
		r.Put("/projects/{name}/events", s.setProjectEvents)
		r.Delete("/projects/{name}/events", s.deleteProjectEvents)
		// The state store: the operator's door names the scope's owner, a
		// running step's door (below, under /runs/{id}) never can.
		r.Get("/state", s.listState)
		r.Put("/state", s.setState)
		r.Delete("/state/{key}", s.deleteState)
		r.Get("/workflows/{name}/state", s.workflowState)
		r.Get("/workflows/{name}/schedule", s.workflowSchedule)
		// Workflow memory: toolnexus memory homes (engine/memory.go).
		r.Get("/workflows/{name}/memory", s.workflowMemory)
		r.Delete("/workflows/{name}/memory", s.forgetWorkflowMemory)
		r.Get("/workflows/{name}/memory/file", s.readMemoryFile)
		r.Put("/workflows/{name}/memory/file", s.writeMemoryFile)
		r.Delete("/workflows/{name}/memory/file", s.deleteMemoryFile)
		r.Post("/workflows/{name}/memory/dream", s.dreamWorkflowMemory)
		// The price table: what each model family costs (ADR 0020).
		r.Get("/prices", s.listPrices)
		// The server's own operational picture (metrics.go).
		r.Get("/metrics", s.metrics)
		r.Put("/prices", s.setPrice)
		r.Delete("/prices", s.deletePrice)
		r.Get("/sources", s.listSources)

		// Workers — the machines that have joined the pool.
		r.Get("/workers", s.listWorkers)
		r.Post("/workers/token/rotate", s.rotateToken)
		r.Delete("/workers/{id}", s.removeWorker)
		// ...and what a worker itself calls. These four are the whole protocol.
		r.Post("/workers/join", s.joinWorker)
		r.Post("/workers/claim", s.claimJob)
		r.Post("/workers/heartbeat", s.heartbeat)
		// Service modules this worker supervises, and their heartbeats (#103).
		r.Get("/workers/services", s.workerServices)
		r.Post("/workers/services/heartbeat", s.serviceHeartbeat)
		r.Get("/workers/providers", s.workerProviders)
		// Built-in tools (aos, ctx-optimize, jevx, tmvp, gh): desired versions and reports.
		r.Get("/workers/builtins", s.workerBuiltins)
		r.Post("/workers/builtins", s.workerBuiltinsReport)
		r.Get("/builtins", s.listBuiltins)
		r.Post("/builtins/{name}/update", s.updateBuiltin)
		r.Post("/workers/jobs/{jobId}/events", s.workerEvents)
		r.Post("/workers/jobs/{jobId}/result", s.finishJob)
		r.Post("/sources", s.importSource)
		r.Delete("/sources/{name}", s.forgetSource)
		r.Put("/providers/{name}", s.saveProvider)
		r.Delete("/providers/{name}", s.deleteProvider)
		r.Put("/classifiers/{name}", s.saveClassifier)
		r.Delete("/classifiers/{name}", s.deleteClassifier)
		r.Put("/workflows/{name}", s.saveWorkflow)
		r.Delete("/workflows/{name}", s.deleteWorkflow)
		// Git-native workflows: a save on a git-backed project is a proposal.
		s.proposalRoutes(r)
		r.Post("/workflows/{name}/runs", s.createRun)
		// Inbound exposure (ADR 0027): issue, rotate and revoke the tokens.
		r.Get("/projects/{name}/members", s.listMembers)
		r.Put("/projects/{name}/members/{user}", s.setMember)
		r.Delete("/projects/{name}/members/{user}", s.removeMember)
		r.Get("/workflows/{name}/members", s.listMembers)
		r.Put("/workflows/{name}/members/{user}", s.setMember)
		r.Delete("/workflows/{name}/members/{user}", s.removeMember)
		r.Get("/workflows/{name}/expose", s.getExpose)
		r.Post("/workflows/{name}/expose/{kind}", s.issueExpose)
		r.Delete("/workflows/{name}/expose/{kind}", s.revokeExpose)
		r.Get("/projects/{name}/expose", s.getProjectExpose)
		r.Post("/projects/{name}/expose/{kind}", s.issueProjectExpose)
		r.Delete("/projects/{name}/expose/{kind}", s.revokeProjectExpose)
		r.Post("/workflows/{name}/dispatches", s.repositoryDispatch)
		s.channelRoutes(r)
		s.conversationRoutes(r)
		r.Post("/workflows/{name}/dryrun", s.dryRun)
		r.Post("/dryrun", s.dryRunDraft)
		r.Get("/runs", s.listRuns)
		r.Get("/runs/{id}", s.getRun)
		r.Get("/runs/{id}/events", s.runEvents)
		r.Post("/runs/{id}/approve", s.approve)
		r.Post("/runs/{id}/reject", s.reject)
		r.Post("/runs/{id}/input", s.provideInput)
		r.Post("/runs/{id}/answer", s.answer)
		r.Post("/runs/{id}/retry", s.retry)
		r.Post("/runs/{id}/cancel", s.cancel)
		r.Get("/runs/{id}/artifacts/{artifactId}", s.artifact)
		r.Get("/runs/{id}/state", s.listRunState)
		r.Post("/runs/{id}/state", s.setRunState)
		r.Delete("/runs/{id}/state/{key}", s.deleteRunState)
	})
	// The verification page, registered BEFORE the SPA fallback so chi's more
	// specific route wins. It is served by the API rather than the UI bundle
	// because a login must work on a host where the UI was never built.
	r.Get("/device", s.devicePage)
	// Where a one-time link from `wfx ui` lands: it becomes a cookie and a
	// redirect to /, never a page that shows anything.
	r.Get("/auth/browser", s.browserRedeem)
	// Prometheus text exposition, behind the same subject and permission as
	// /api/metrics: a scraper sends a bearer token like any other client.
	r.With(s.requireSubject, s.authorize).Get("/metrics", s.prometheus)
	// The public doors (ADR 0027): outside /api, authenticated ONLY by a
	// per-workflow (or per-project) token, never a user session.
	r.Post("/hooks/{project}/{workflow}", s.hook)
	r.HandleFunc("/mcp/{project}", s.mcpEndpoint)
	r.HandleFunc("/mcp/{project}/{workflow}", s.mcpEndpoint)
	r.Get("/*", s.ui)
	return r
}

// urlName reads a path parameter that may carry an encoded slash, which every
// qualified workflow name (`source/name`) does.
func urlName(r *http.Request, key string) string {
	v := chi.URLParam(r, key)
	if decoded, err := url.PathUnescape(v); err == nil {
		return decoded
	}
	return v
}

// definitionFromBody reads {"definition": {...}} from a request.
func definitionFromBody(r *http.Request) (*workflow.Definition, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return definitionFrom(raw)
}

func definitionFrom(raw []byte) (*workflow.Definition, error) {
	var envelope struct {
		Definition json.RawMessage `json:"definition"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Definition) == 0 {
		return nil, fmt.Errorf("body needs a `definition`")
	}
	return workflow.DecodeDefinition(envelope.Definition)
}

// writeJSON encodes BEFORE it commits to a status code.
//
// It used to do the opposite — WriteHeader(200), then stream the encoder
// straight at the socket and discard its error. An encoding failure then
// produced a 200 with a ZERO-BYTE body and no log line anywhere: the client saw
// a successful request it could not parse, and the server had no record that
// anything had gone wrong. That is exactly the failure this codebase refuses
// elsewhere (never silently succeed), so the order is now: marshal, and only if
// that worked answer with the status asked for. If it did not, the request is a
// 500 that says so and is logged.
func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("api: encoding a %d response failed: %v", code, err)
		b, _ = json.Marshal(map[string]any{"error": "response could not be encoded: " + err.Error()})
		code = http.StatusInternalServerError
	}
	b = append(b, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	if _, err := w.Write(b); err != nil {
		// The client went away mid-response. Worth a line: without one, a
		// truncated answer is invisible on this side.
		log.Printf("api: writing a %d response failed after %d bytes: %v", code, len(b), err)
	}
}

func writeErr(w http.ResponseWriter, code int, err error) {
	if code >= 500 {
		writeInternal(w, code, err) // never the error's own text (errors5xx.go)
		return
	}
	writeJSON(w, code, map[string]any{"error": err.Error()})
}

// listSkills is the skill registry the workflow author picks from.
func (s *Server) listSkills(w http.ResponseWriter, _ *http.Request) {
	reg := s.eng.Skills()
	writeJSON(w, 200, map[string]any{"roots": reg.Roots(), "skills": reg.List(), "skipped": reg.Skipped()})
}

// listTools is the built-in (Claude-style shell/file/search) tool catalog.
func (s *Server) listTools(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, skills.Builtins())
}

// listWorkflows is what can be RUN. Templates are excluded: they refuse to run
// by design, so listing them here only offers a Run button that cannot work.
// They have their own endpoint and their own page.
func (s *Server) listWorkflows(w http.ResponseWriter, r *http.Request) {
	all := workflow.Sorted(s.eng.Definitions())
	out := make([]*workflow.Definition, 0, len(all))
	for _, d := range all {
		if d.Template.Is || s.eng.IsModuleCommand(d) {
			continue
		}
		// FILTERED, not merely checked on fetch: a scoped subject must not
		// learn another project's workflow names from a listing it is then
		// refused access to.
		if !s.inScope(r, s.eng.ProjectFor(d.Name)) {
			continue
		}
		out = append(out, d)
	}
	writeJSON(w, 200, out)
}

func (s *Server) reloadWorkflows(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.ReloadDefinitions(); err != nil {
		writeErr(w, 400, err)
		return
	}
	// The answer is the caller's tenant's definitions only (#189).
	out := []*workflow.Definition{}
	for _, d := range workflow.Sorted(s.eng.Definitions()) {
		if s.tenantVisible(r, sourceProject(d)) {
			out = append(out, d)
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) getWorkflow(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	if !s.workflowInScope(w, r, name) {
		return
	}
	d := s.eng.Definitions()[name]
	if d == nil {
		writeErr(w, 404, fmt.Errorf("workflow not found"))
		return
	}
	writeJSON(w, 200, d)
}

// validateWorkflow is the authoritative verdict with no side effect, so the
// builder never has to write a file to find out whether it is legal.
func (s *Server) validateWorkflow(w http.ResponseWriter, r *http.Request) {
	def, err := definitionFromBody(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.eng.CheckWorkflow(def); err != nil {
		writeJSON(w, 200, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	// A draft the organization's guard would refuse to save is not valid
	// for this person (#189).
	if err := s.orgGuardSave(r, def); err != nil {
		writeJSON(w, 200, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	if err := s.saveRunnerPolicy(r, "", def); err != nil {
		writeJSON(w, 200, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"valid": true, "definition": def})
}

func (s *Server) listMcp(w http.ResponseWriter, _ *http.Request) {
	c := s.eng.Catalog()
	writeJSON(w, 200, map[string]any{"entries": c.Mcp.List(), "skipped": c.Mcp.Skips()})
}

func (s *Server) listProviders(w http.ResponseWriter, _ *http.Request) {
	c := s.eng.Catalog()
	writeJSON(w, 200, map[string]any{"entries": c.Providers.List(), "skipped": c.Providers.Skips()})
}

// providerModels asks an acp provider's agent, live, which models it offers.
func (s *Server) providerModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	m, err := s.eng.ProviderModels(ctx, urlName(r, "name"))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, m)
}

// listAdapters is every agent wfnexus can drive over ACP, and whether it is
// installed here.
func (s *Server) listAdapters(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.eng.Adapters())
}

func (s *Server) listClassifiers(w http.ResponseWriter, _ *http.Request) {
	c := s.eng.Catalog()
	writeJSON(w, 200, map[string]any{"entries": c.Classifiers.List(), "skipped": c.Classifiers.Skips()})
}

// listRegistries is every registry in one call — what an authoring UI needs to
// populate every picker on a step.
func (s *Server) listRegistries(w http.ResponseWriter, _ *http.Request) {
	c := s.eng.Catalog()
	reg := s.eng.Skills()
	writeJSON(w, 200, map[string]any{
		"skills":      map[string]any{"entries": reg.List(), "skipped": reg.Skipped(), "roots": reg.Roots()},
		"tools":       map[string]any{"entries": skills.Builtins()},
		"providers":   map[string]any{"entries": c.Providers.List(), "skipped": c.Providers.Skips()},
		"classifiers": map[string]any{"entries": c.Classifiers.List(), "skipped": c.Classifiers.Skips()},
		"mcp":         map[string]any{"entries": c.Mcp.List(), "skipped": c.Mcp.Skips()},
	})
}

// saveProvider and saveClassifier write one registry entry through the loader's
// own validation and reload, so the UI cannot create something that silently
// never loads. The name in the URL is authoritative: the body cannot rename an
// entry out from under the caller.
func (s *Server) saveProvider(w http.ResponseWriter, r *http.Request) {
	var p catalog.Provider
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, err)
		return
	}
	p.Name = urlName(r, "name")
	if err := s.eng.SaveProvider(p); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.DeleteProvider(urlName(r, "name")); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) saveClassifier(w http.ResponseWriter, r *http.Request) {
	var c catalog.Classifier
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeErr(w, 400, err)
		return
	}
	c.Name = urlName(r, "name")
	if err := s.eng.SaveClassifier(c); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) deleteClassifier(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.DeleteClassifier(urlName(r, "name")); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// dryRun answers "would this workflow actually work here?" without calling a
// model, cloning a repository or writing a file.
func (s *Server) dryRun(w http.ResponseWriter, r *http.Request) {
	var input map[string]any
	_ = json.NewDecoder(r.Body).Decode(&input)
	if !s.workflowInScope(w, r, urlName(r, "name")) {
		return
	}
	if err := s.orgGuardRun(r, s.eng.Definitions()[urlName(r, "name")]); err != nil {
		writeErr(w, 400, err)
		return
	}
	out, err := s.eng.DryRunWorkflow(urlName(r, "name"), input)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, out)
}

// dryRunDraft checks a definition that is not saved anywhere — which is how the
// builder, and the authoring agent, check work before proposing it.
func (s *Server) dryRunDraft(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var envelope struct {
		Input map[string]any `json:"input"`
	}
	_ = json.Unmarshal(raw, &envelope)
	def, err := definitionFrom(raw)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.orgGuardRun(r, def); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, s.eng.DryRunDraft(def, envelope.Input))
}

// A project is a repository the platform knows about, and it owns its
// workflows and their runs: project → workflow → runs, the same hierarchy
// GitHub Actions has.
func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	all, err := s.eng.Projects(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	// The caller's tenant's projects, by the names it knows them by (#189).
	out := make([]engine.Project, 0, len(all))
	for _, p := range all {
		if s.tenantVisible(r, p.Name) {
			p.Name, p.Problems = shortProjectName(r, p.Name), s.tenantSkips(r, p.Problems)
			out = append(out, p)
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.eng.Project(r.Context(), urlName(r, "name"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	p.Name, p.Problems = shortProjectName(r, p.Name), s.tenantSkips(r, p.Problems)
	writeJSON(w, 200, p)
}

// createProject does one of two things:
//
//   - `create: true` STARTS a project: a fresh directory, or `repo` as an
//     existing folder with no workflows yet (Engine.CreateProject).
//   - otherwise it ADDS one that already has workflows: clones a repository,
//     or points at a local checkout used in place.
func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Repo     string `json:"repo"`
		Branch   string `json:"branch"`
		Create   bool   `json:"create"`
		Category string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	// Checked BEFORE anything is cloned or created: a bad category must not
	// leave a project behind that the request then reports as failed.
	if err := workflow.ValidCategory(body.Category); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !s.noOrgSeparator(w, r, body.Name) {
		return
	}
	// A person in an organization starts an empty project, bound to the
	// tenant and stored under the tenant's namespace (#189). A repository —
	// a URL to clone or a folder on this server — is the operator's to add.
	org := orgPerson(r)
	if org != nil {
		// "--" joins a tenant to a short name (orgProjectSep): a name that
		// carries it could pose as another tenant's stored name. Refused
		// whatever the request would do with it — create, clone or import.
		if strings.Contains(body.Name, orgProjectSep) {
			writeErr(w, 400, fmt.Errorf("a project name may not contain %q", orgProjectSep))
			return
		}
		if !body.Create || body.Repo != "" {
			writeErr(w, http.StatusForbidden, errors.New("forbidden: in an organization, start an empty project (`create: true`, no `repo`)"))
			return
		}
		if body.Name == "" {
			writeErr(w, 400, errors.New("a new project needs a name"))
			return
		}
		body.Name = storedProjectName(org.Tenant, body.Name)
	}
	// An organization's project is made and bound as one act: the caller
	// going away must not cut it short half way, leaving it unbound.
	ctx := r.Context()
	if org != nil {
		ctx = context.WithoutCancel(ctx)
	}
	var src workflow.Source
	var err error
	if body.Create {
		src, err = s.eng.CreateProject(ctx, body.Name, body.Repo)
	} else if body.Repo == "" {
		writeErr(w, 400, fmt.Errorf("`repo` is required — a URL to clone, or a local path to use in place; "+
			"to start an empty project, send `create: true`"))
		return
	} else {
		src, err = s.eng.ImportRepo(r.Context(), body.Name, body.Repo, body.Branch)
	}
	if err != nil && org != nil {
		// One answer for every refusal of an organization's create (#189):
		// the engine's names the STORED name ("acme--y"), and "already
		// exists" would say a project of that name is there — perhaps one
		// an operator made before organizations (operators rename those).
		log.Printf("projects: %s creating %q refused: %v", org.Name, body.Name, err)
		writeErr(w, 400, errors.New("this project name cannot be used"))
		return
	}
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if org != nil {
		if err := s.store.BindProject(ctx, org.Tenant, src.Name); err != nil {
			// Not bound is not kept: an unbound project is the default
			// tenant's, never the organization's.
			_ = s.eng.ForgetRepo(src.Name)
			writeErr(w, 500, err)
			return
		}
		// Whoever starts a project administers it.
		if !orgAdmin(r) && org.User != nil {
			if err := s.store.SetMember(ctx, store.MemberProject, src.Name, org.User.ID, store.ProjectAdmin); err != nil {
				writeErr(w, 500, err)
				return
			}
		}
	}
	if body.Category != "" {
		if err := s.eng.SetProjectCategory(src.Name, body.Category); err != nil {
			writeErr(w, 500, err)
			return
		}
	}
	p, err := s.eng.Project(ctx, src.Name)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	p.Name, p.Problems = shortProjectName(r, p.Name), s.tenantSkips(r, p.Problems)
	writeJSON(w, 201, p)
}

// patchProject changes what can be changed about a project after the fact —
// its category.
func (s *Server) patchProject(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	if !s.inScope(r, name) {
		notFound(w)
		return
	}
	var body struct {
		Category *string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if body.Category != nil {
		if err := s.eng.SetProjectCategory(name, *body.Category); err != nil {
			writeErr(w, 400, err)
			return
		}
	}
	p, err := s.eng.Project(r.Context(), name)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	p.Name, p.Problems = shortProjectName(r, p.Name), s.tenantSkips(r, p.Problems)
	writeJSON(w, 200, p)
}

// listCategories is the closed list a project and a template choose from.
func (s *Server) listCategories(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, workflow.Categories)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.ForgetRepo(urlName(r, "name")); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// listSources returns every place workflows are loaded from, and anything that
// failed to load — a broken file in one imported repository is recorded rather
// than fatal, so it needs somewhere to be seen.
func (s *Server) listSources(w http.ResponseWriter, r *http.Request) {
	// The caller's tenant's sources only (#189).
	sources := []workflow.Source{}
	for _, src := range workflow.SortedSources(s.eng.Sources()) {
		if s.tenantVisible(r, src.Name) {
			sources = append(sources, src)
		}
	}
	contents := map[string][]engine.WorkflowContents{}
	for name, c := range s.eng.SourceContents() {
		if s.tenantVisible(r, name) {
			contents[name] = c
		}
	}
	skipped := s.tenantSkips(r, s.eng.SourceSkips())
	writeJSON(w, 200, map[string]any{
		"sources": sources,
		"skipped": skipped,
		// The whole of each workflow, not just its name: a source is listed so
		// somebody can reuse from it, and a name alone does not say that the
		// thing they are about to copy ships a run.js.
		"contents": contents,
	})
}

// importSource clones (or points at) a repository and loads the workflows in
// its `.wfx/workflows/` directory.
func (s *Server) importSource(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if body.Repo == "" {
		writeErr(w, 400, fmt.Errorf("`repo` is required — a URL to clone or a local path to use in place"))
		return
	}
	src, err := s.eng.ImportRepo(r.Context(), body.Name, body.Repo, body.Branch)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 201, src)
}

func (s *Server) forgetSource(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.ForgetRepo(urlName(r, "name")); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// doctor reports what is actually wired on this machine: the default model,
// every provider and classifier, and whether each could run right now.
// With ?probe=1 it also makes ONE real tiny call to the default provider and
// reports a refusal as a problem — a PATH hit is not an answer.
func (s *Server) doctor(w http.ResponseWriter, r *http.Request) {
	d := s.eng.Doctor()
	if v := r.URL.Query().Get("probe"); v == "1" || v == "true" {
		p := s.eng.ProbeDefault(r.Context())
		d.Probe = &p
		if !p.OK {
			d.Problems = append(d.Problems, "the default provider "+p.Provider+" failed a real call: "+p.Error)
		}
	}
	writeJSON(w, 200, d)
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.eng.Models())
}

// saveWorkflow validates an authored definition and writes it only if it
// survives a round trip through the real loader.
func (s *Server) saveWorkflow(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	// `?project=` names the project the workflow is saved into
	// (Engine.SaveWorkflowIn); without it, the workflow's own. The scope gate
	// checks whichever of the two decides the directory.
	project := r.URL.Query().Get("project")
	if project == "" {
		if !s.workflowInScope(w, r, name) {
			return
		}
	} else if !s.inScope(r, project) {
		notFound(w)
		return
	}
	// Decoded in a dialect-tolerant way: a definition written as a FILE says
	// `output_schema`, while the UI says `outputSchema`, and dropping the one
	// we did not expect reported the step as missing a field it had (decode.go).
	def, err := definitionFromBody(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if def.Name == "" {
		def.Name = name
	}
	if def.Name != name {
		writeErr(w, 400, fmt.Errorf("definition name %q does not match the url %q", def.Name, name))
		return
	}
	if !s.noOrgSeparator(w, r, def.Name) {
		return
	}
	if err := s.orgGuardSave(r, def); err != nil {
		writeErr(w, 400, err)
		return
	}
	target := project
	if target == "" {
		target = s.eng.ProjectFor(name)
	}
	if err := s.saveRunnerPolicy(r, target, def); err != nil {
		writeErr(w, 400, err)
		return
	}
	// A git-backed project gets a PROPOSAL (branch + commit, and a PR when
	// there is a remote), answered 202; a plain directory is written directly.
	if s.proposeSave(w, r, project, def) {
		return
	}
	path, err := s.eng.SaveWorkflowIn(project, def)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": path, "definition": s.savedDefinition(r, project, name)})
}

func (s *Server) deleteWorkflow(w http.ResponseWriter, r *http.Request) {
	if !s.workflowInScope(w, r, urlName(r, "name")) {
		return
	}
	if s.proposeDelete(w, r, urlName(r, "name")) {
		return
	}
	if err := s.eng.DeleteWorkflow(urlName(r, "name")); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	if !s.workflowInScope(w, r, name) {
		return
	}
	if s.eng.Definitions()[name] == nil {
		writeErr(w, 404, fmt.Errorf("workflow not found"))
		return
	}
	if err := s.orgGuardRun(r, s.eng.Definitions()[name]); err != nil {
		writeErr(w, 400, err)
		return
	}
	var input json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeErr(w, 400, err)
		return
	}
	// Fill declared defaults and check the input against input_schema BEFORE a
	// run exists. A bad input used to become a run that failed several turns in,
	// and a declared default was never applied at all.
	input, err := s.eng.PrepareInput(name, input)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	// `concurrency:` is honoured here too; ?force=1 is a person overriding it.
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	run, err := s.eng.CreateRunAdmitted(r.Context(), name, input, force)
	if errors.Is(err, engine.ErrConcurrencyBusy) {
		writeErr(w, 409, fmt.Errorf("%v — wait for it, or start anyway with --force", err))
		return
	}
	if errors.Is(err, engine.ErrRunRefused) {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	// Who started it, for segregation of duties (ADR 0021). The subject when
	// there is one; on the loopback, whatever X-WFX-Actor claims, which may be
	// nothing — a run is not refused for lacking an author.
	by := actorOf(r, stepBody{Actor: r.Header.Get("X-WFX-Actor")})
	if err := s.store.SetTriggeredBy(r.Context(), run.ID, by.ID); err != nil {
		writeErr(w, 500, err)
		return
	}
	run.TriggeredBy = by.ID
	s.eng.Start(run.ID)
	// The SAME envelope GET /api/runs/{id} answers with. POST used to return the
	// run FLAT, so a client had to know that `createRun().id` and
	// `getRun().run.id` were the same field spelled two ways — which misled a
	// client author in this repo. One shape for a run, everywhere. The lists are
	// empty by construction: the run was created a microsecond ago.
	writeJSON(w, 201, map[string]any{
		"run":        run,
		"steps":      []*store.StepRun{},
		"artifacts":  []*store.Artifact{},
		"definition": s.eng.Definitions()[name],
	})
}

// repositoryDispatch is the inbound trigger: another system POSTs and a run
// starts. The body is Actions' own shape, so a caller that already knows how to
// fire a repository_dispatch needs nothing new:
//
//	POST /api/workflows/{name}/dispatches
//	{"event_type": "bug_reported", "client_payload": {...}}
//
// The payload becomes the run's input. A workflow that does not declare
// `on: repository_dispatch` is refused, and one that declares `types:` is
// refused for an event type it does not list — both by PrepareRun, so the
// check cannot be skipped by adding another caller.
//
// This endpoint is UNAUTHENTICATED, like every other endpoint here. That is a
// blocking problem for exposing this server anywhere but localhost, and it is
// the one hard gate in docs/not-now.md — recorded there rather than papered
// over with a per-workflow secret field Actions does not have.
func (s *Server) repositoryDispatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EventType     string         `json:"event_type"`
		ClientPayload map[string]any `json:"client_payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	name := urlName(r, "name")
	if !s.workflowInScope(w, r, name) {
		return
	}
	def := s.eng.Definitions()[name]
	if def == nil {
		writeErr(w, 404, fmt.Errorf("workflow not found"))
		return
	}
	if err := s.orgGuardRun(r, def); err != nil {
		writeErr(w, 400, err)
		return
	}
	if def.On.RepositoryDispatch != nil && !def.On.RepositoryDispatch.Accepts(body.EventType) {
		writeErr(w, 400, fmt.Errorf("%s does not answer event_type %q; it lists %v",
			name, body.EventType, def.On.RepositoryDispatch.Types))
		return
	}
	if err := s.eng.StartTriggered(r.Context(), name, workflow.TriggerRepositoryDispatch, body.ClientPayload); err != nil {
		if errors.Is(err, engine.ErrConcurrencyBusy) {
			log.Printf("dispatch: %s: %v", name, err)
			writeErr(w, 409, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 202, map[string]any{"ok": true, "workflow": name, "eventType": body.EventType})
}

// listRuns narrows by project and workflow — the two axes of the hierarchy.
func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	// A scoped subject's listing is filtered to its own project, whatever the
	// query string asked for.
	if scope := s.scopeOf(r); scope != "" {
		project = scope
	}
	var status []string
	for _, st := range strings.Split(r.URL.Query().Get("status"), ",") {
		if st = strings.TrimSpace(st); st != "" {
			status = append(status, st)
		}
	}
	f := store.RunFilter{
		Project:  project,
		Workflow: r.URL.Query().Get("workflow"),
		Status:   status,
		Limit:    100,
	}
	// ADR 0028: anyone but a superadmin sees the runs it started and the
	// runs of what it holds a role on.
	f.Visible = s.visibility(r)
	runs, err := s.store.FindRuns(r.Context(), f)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if runs == nil {
		runs = []*store.Run{}
	}
	writeJSON(w, 200, runs)
}

func (s *Server) runID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, 400, fmt.Errorf("bad run id"))
		return id, false
	}
	// Every run-addressed route comes through here — read, cancel, and each
	// pause resolution — so the scope check is in ONE place and a later route
	// cannot be added without it. Out of scope answers exactly as a run that
	// does not exist does.
	if scope := s.scopeOf(r); scope != "" {
		run, err := s.store.GetRun(r.Context(), id)
		if err != nil || run.Project != scope {
			notFound(w)
			return id, false
		}
	}
	// ADR 0028: anyone but a superadmin reaches only the runs it may see.
	if !s.isSuper(r) {
		run, err := s.store.GetRun(r.Context(), id)
		if err != nil || !s.runVisible(r, run) {
			notFound(w)
			return id, false
		}
	}
	return id, true
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id, ok := s.runID(w, r)
	if !ok {
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		// Never the store's text: any signed-in reader can ask for any id.
		writeFixed(w, 404, "run not found", err)
		return
	}
	// A store error here used to be discarded, and the run was then answered
	// 200 with "steps":[] — a run that HAS steps reported as having none, with
	// nothing in the log to say a query had failed. Say it instead.
	steps, err := s.store.ListSteps(r.Context(), id)
	if err != nil {
		writeErr(w, 500, fmt.Errorf("reading the steps of run %s: %w", id, err))
		return
	}
	arts, err := s.store.ListArtifacts(r.Context(), id)
	if err != nil {
		writeErr(w, 500, fmt.Errorf("reading the artifacts of run %s: %w", id, err))
		return
	}
	if steps == nil {
		steps = []*store.StepRun{}
	}
	if arts == nil {
		arts = []*store.Artifact{}
	}
	def := s.eng.Definitions()[run.Workflow]
	if def == nil {
		// The workflow FILE is gone — renamed, deleted, or never on this
		// machine — but the run is a historical fact and must stay readable.
		// Rebuilt from the step records the run itself wrote, so every run ever
		// stored answers with a definition rather than `null`.
		def = definitionFromSteps(run, steps)
	}
	// The runs this run's `start:` steps started (ADR 0026); the parent is
	// on the run itself (parentRunId).
	children, err := s.store.ChildRuns(r.Context(), id)
	if err != nil {
		writeErr(w, 500, fmt.Errorf("reading the child runs of run %s: %w", id, err))
		return
	}
	// A child in another tenant is not shown (#189): the engine never
	// starts one, and a run from before that rule says nothing of it.
	visible := []*store.Run{}
	for _, c := range children {
		if s.tenantVisible(r, c.Project) {
			visible = append(visible, c)
		}
	}
	children = visible
	writeJSON(w, 200, map[string]any{"run": run, "steps": steps, "artifacts": arts, "definition": def, "children": children})
}

// definitionFromSteps reconstructs the MINIMUM a reader needs — the workflow's
// name and its steps, in the order they ran. It is not the authored file and
// does not pretend to be: prompts, schemas and gates were never persisted with
// the run, so they are absent rather than guessed. `path` stays empty, which is
// how a caller can tell a reconstruction from a loaded file.
func definitionFromSteps(run *store.Run, steps []*store.StepRun) *workflow.Definition {
	def := &workflow.Definition{
		Name:        run.Workflow,
		Description: "reconstructed from this run's step records; the workflow definition is no longer on disk",
	}
	for _, st := range steps {
		// Empty slices, never nil: `"skills": null` is what took the run page
		// down once already (app.test.tsx), and a reconstruction should not be
		// the thing that reintroduces it.
		def.Steps = append(def.Steps, workflow.Step{
			ID: st.StepID, Name: st.StepID,
			Skills: []string{}, Tools: []string{},
		})
	}
	return def
}

// runEvents replays persisted events from ?after=<id> then streams live ones (SSE).
func (s *Server) runEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := s.runID(w, r)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, fmt.Errorf("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(200)

	send := func(ev *store.Event) {
		if !s.eventVisible(r, ev) {
			return
		}
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Kind, b)
		flusher.Flush()
	}
	live, unsub := s.eng.Subscribe(id)
	defer unsub()

	// replay backlog
	last := after
	for {
		batch, err := s.store.ListEvents(r.Context(), id, last, 500)
		if err != nil || len(batch) == 0 {
			break
		}
		for _, ev := range batch {
			send(ev)
			last = ev.ID
		}
	}
	// once=1 is the backlog as a finite response: a script or an agent reading
	// what a run did must get an answer, not a stream that never ends.
	if r.URL.Query().Get("once") == "1" {
		return
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-live:
			if ev.ID <= last {
				continue
			}
			last = ev.ID
			send(ev)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

type stepBody struct {
	StepID string         `json:"stepId"`
	Reason string         `json:"reason"`
	Answer string         `json:"answer"`
	Input  map[string]any `json:"input"`
	// Actor is WHO is resolving this pause (ADR 0021). It is read ONLY when
	// there is no authenticated subject — the loopback, one-person case, where
	// it is an unverified claim and is recorded as one. With a subject it is
	// IGNORED: a request body must never be able to name somebody else as the
	// approver. It may also arrive as the X-WFX-Actor header, which is what a
	// curl finds easier.
	Actor string `json:"actor"`
	// ActorInferred says the client FILLED THE ACTOR IN ITSELF rather than being
	// told one — `wfx` falling back to `$USER@hostname` when no `--as` was given.
	// Recorded so the audit line can say the name was not asserted by a person,
	// which is the difference between a decision and a guess that looks like one.
	ActorInferred bool `json:"actorInferred"`
	// Ok distinguishes an ANSWER from a decline; Reason says which kind of
	// non-answer it was — declined | cancelled | expired. Absent means Ok,
	// because the overwhelmingly common call is somebody answering.
	Ok *bool `json:"ok"`
}

func (s *Server) decodeStep(w http.ResponseWriter, r *http.Request) (uuid.UUID, stepBody, bool) {
	id, ok := s.runID(w, r)
	if !ok {
		return id, stepBody{}, false
	}
	var b stepBody
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&b)
	}
	if b.Actor == "" {
		b.Actor = r.Header.Get("X-WFX-Actor")
	}
	if b.StepID == "" {
		if run, err := s.store.GetRun(r.Context(), id); err == nil {
			b.StepID = run.CurrentStep
		}
	}
	return id, b, true
}

// actorOf is the one place a resolve endpoint learns who is acting.
//
// The authenticated subject WINS. A body (or header) actor is read only when
// there is none — the loopback era, where it is an unverified claim — so a
// forged `"actor"` cannot attribute an approval to somebody else. The channel
// is recorded alongside it, which is what makes the unauthenticated era and the
// authenticated era distinguishable to a later audit.
func actorOf(r *http.Request, b stepBody) engine.Actor {
	via := r.Header.Get("X-WFX-Via")
	switch via {
	case "api", "ui", "cli":
	default:
		via = "api"
	}
	if sub, ok := SubjectFrom(r.Context()); ok {
		// A subject is never inferred: somebody authenticated as them.
		return engine.Actor{ID: sub.Name, Via: via, Authenticated: true, Role: sub.Role}
	}
	// Unauthenticated: the claim is the client's, and so is its honesty about
	// whether a person typed it. Trusting the flag is fine precisely because the
	// ID beside it is already untrusted — a client that lied here would be
	// lowering its own credibility, not raising it.
	return engine.Actor{ID: b.Actor, Via: via, Inferred: b.ActorInferred}
}

// requireActor refuses a resolution that would record nobody. An empty actor is
// refused rather than defaulted: a decision with no decider is worse than no
// decision, because it looks like one afterwards.
func requireActor(w http.ResponseWriter, by engine.Actor) bool {
	if by.ID != "" {
		return true
	}
	writeErr(w, http.StatusBadRequest, errors.New("no actor: sign in, or say who is acting (`actor` or X-WFX-Actor)"))
	return false
}

// resolveErr answers a failed resolution: 403 when the actor is not one of the
// step's approvers (a refusal on WHO), 400 for anything wrong with the request.
func resolveErr(w http.ResponseWriter, err error) {
	if errors.Is(err, engine.ErrNotApprover) {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	writeErr(w, 400, err)
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.decodeStep(w, r)
	if !ok || !s.resumeAllowed(w, r, id) {
		return
	}
	by := actorOf(r, b)
	if !requireActor(w, by) {
		return
	}
	if err := s.eng.Approve(r.Context(), id, b.StepID, by); err != nil {
		resolveErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) reject(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.decodeStep(w, r)
	if !ok {
		return
	}
	by := actorOf(r, b)
	if !requireActor(w, by) {
		return
	}
	if err := s.eng.Reject(r.Context(), id, b.StepID, b.Reason, by); err != nil {
		resolveErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) provideInput(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.decodeStep(w, r)
	if !ok || !s.resumeAllowed(w, r, id) {
		return
	}
	by := actorOf(r, b)
	if !requireActor(w, by) {
		return
	}
	if err := s.eng.ProvideInput(r.Context(), id, b.Input, by); err != nil {
		resolveErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// answer resolves an ask_human suspension.
func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.decodeStep(w, r)
	if !ok || !s.resumeAllowed(w, r, id) {
		return
	}
	ans := tn.Answer{Ok: b.Ok == nil || *b.Ok, Reason: b.Reason,
		Data: map[string]any{tn.RelayOutputKey: b.Answer}}
	by := actorOf(r, b)
	if !requireActor(w, by) {
		return
	}
	if err := s.eng.AnswerQuestion(r.Context(), id, b.StepID, ans, by); err != nil {
		resolveErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// resumeAllowed refuses, up front, to continue a run its workflow could not
// be started for (#189): a guarded organization's person approving,
// answering, filling in or retrying a run of a workflow with a shell step or
// a file-writing tool — say one a superadmin started. The engine asks its run
// guard again when the run resumes; this says so before anything changes.
func (s *Server) resumeAllowed(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	if !orgMember(r) {
		return true
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		notFound(w)
		return false
	}
	if err := s.orgGuardRun(r, s.eng.Definitions()[run.Workflow]); err != nil {
		writeErr(w, 400, err)
		return false
	}
	return true
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.decodeStep(w, r)
	if !ok || !s.resumeAllowed(w, r, id) {
		return
	}
	if err := s.eng.Retry(r.Context(), id, b.StepID); err != nil {
		code := 400
		if errors.Is(err, engine.ErrRunRefused) {
			code = http.StatusForbidden
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	id, ok := s.runID(w, r)
	if !ok {
		return
	}
	s.eng.Cancel(r.Context(), id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// artifact redirects to a short-lived presigned S3 URL, or streams the object when ?inline=1.
func (s *Server) artifact(w http.ResponseWriter, r *http.Request) {
	id, ok := s.runID(w, r)
	if !ok {
		return
	}
	arts, err := s.store.ListArtifacts(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	want := chi.URLParam(r, "artifactId")
	for _, a := range arts {
		if a.ID.String() != want {
			continue
		}
		// A store that cannot presign — a folder on this machine — is served
		// from here instead. The caller never has to know which driver runs.
		if _, err := s.blob.PresignedGet(r.Context(), a.ObjectKey, time.Minute); errors.Is(err, blob.ErrNoPresign) {
			rc, err := s.blob.Get(r.Context(), a.ObjectKey)
			if err != nil {
				writeErr(w, 500, err)
				return
			}
			defer rc.Close()
			w.Header().Set("Content-Type", a.ContentType)
			_, _ = io.Copy(w, rc)
			return
		}
		if r.URL.Query().Get("inline") == "1" {
			rc, err := s.blob.Get(r.Context(), a.ObjectKey)
			if err != nil {
				writeErr(w, 500, err)
				return
			}
			defer rc.Close()
			w.Header().Set("Content-Type", a.ContentType)
			buf := make([]byte, 32*1024)
			for {
				n, err := rc.Read(buf)
				if n > 0 {
					_, _ = w.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}
		url, err := s.blob.PresignedGet(r.Context(), a.ObjectKey, 15*time.Minute)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		http.Redirect(w, r, url, http.StatusFound)
		return
	}
	writeErr(w, 404, fmt.Errorf("artifact not found"))
}

// ui serves the built React app with SPA fallback (dev uses Vite's proxy
// instead). Disk first, embedded second — see the field comments on Server.
func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	clean := filepath.Clean("/" + r.URL.Path)
	setUICache(w, clean)
	if s.uiDir != "" {
		if _, err := os.Stat(filepath.Join(s.uiDir, "index.html")); err == nil {
			p := filepath.Join(s.uiDir, clean)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				http.ServeFile(w, r, p)
				return
			}
			w.Header().Set("Cache-Control", "no-cache") // the fallback is never immutable
			http.ServeFile(w, r, filepath.Join(s.uiDir, "index.html"))
			return
		}
	}
	if s.uiFS == nil {
		http.NotFound(w, r)
		return
	}
	s.serveEmbeddedUI(w, r, clean)
}

// setUICache: Vite names everything under /assets/ by content hash, so it can
// be cached forever; anything else (index.html, the SPA fallback) must be
// revalidated so a new build is picked up. The embedded FS has no mod times,
// so without this the browser re-downloaded the whole bundle on every load.
func setUICache(w http.ResponseWriter, clean string) {
	if strings.HasPrefix(filepath.ToSlash(clean), "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
}

// serveEmbeddedUI answers from the compiled-in bundle, with the same SPA
// fallback: anything that is not a real file is index.html, because the router
// lives in the browser.
func (s *Server) serveEmbeddedUI(w http.ResponseWriter, r *http.Request, clean string) {
	name := strings.TrimPrefix(filepath.ToSlash(clean), "/")
	if name != "" {
		if f, err := s.uiFS.Open(name); err == nil {
			defer f.Close()
			if st, err := f.Stat(); err == nil && !st.IsDir() {
				if rs, ok := f.(io.ReadSeeker); ok {
					http.ServeContent(w, r, name, st.ModTime(), rs)
					return
				}
			}
		}
	}
	index, err := fs.ReadFile(s.uiFS, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(index)
}

var _ = context.Background
