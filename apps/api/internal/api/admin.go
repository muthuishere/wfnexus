package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/muthuishere/wfnexus/apps/api/internal/store"
)

// Administration: users and roles as ROWS (ADR 0017).
//
// The one invariant these handlers defend is that the host keeps an
// administrator. Everything else here is CRUD.

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, users)
}

// listPendingLinks is GET /api/users/links: accounts linked on their first
// sign-in after the upgrade that held roles, waiting for confirmation.
func (s *Server) listPendingLinks(w http.ResponseWriter, r *http.Request) {
	links, err := s.store.PendingLinks(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, links)
}

// confirmLink is POST /api/users/{name}/link/confirm and rejectLink POST
// /api/users/{name}/link/reject (a superadmin; the server-side `wfx-server
// link confirm|reject NAME` does the same with no sign-in).
func (s *Server) confirmLink(w http.ResponseWriter, r *http.Request) {
	s.reviewLink(w, r, s.store.ConfirmLink, "confirmed")
}

func (s *Server) rejectLink(w http.ResponseWriter, r *http.Request) {
	s.reviewLink(w, r, s.store.RejectLink, "rejected")
}

func (s *Server) reviewLink(w http.ResponseWriter, r *http.Request, do func(context.Context, string) error, verb string) {
	name := urlName(r, "name")
	if err := do(r.Context(), name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			notFound(w)
			return
		}
		writeErr(w, 500, err)
		return
	}
	log.Printf("auth: AUDIT account link for %s %s by %s", name, verb, actorOf(r, stepBody{}).ID)
	writeJSON(w, 200, map[string]any{"ok": true})
}

type userBody struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	Project     string `json:"project"`
	Disabled    bool   `json:"disabled"`
}

// createUser mints the new subject's first credential and returns it ONCE.
// There is no route that reads it back: only the hash is stored.
func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	if s.breakglass() {
		writeErr(w, http.StatusForbidden, errUsersFromIdP)
		return
	}
	var b userBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		writeErr(w, 400, err)
		return
	}
	if b.Name == "" {
		writeErr(w, 400, errors.New("`name` is required"))
		return
	}
	if !globalRoleOK(b.Role) {
		writeErr(w, 400, fmt.Errorf("role %q: the only global role is superadmin (or none); grant the others with `wfx member add`", b.Role))
		return
	}
	u := &store.User{Name: b.Name, DisplayName: b.DisplayName, Role: b.Role, Project: b.Project}
	if err := s.store.CreateUser(r.Context(), u); err != nil {
		// The store's text names tables and constraints; the likely cause is
		// a taken name, and the log has the rest.
		writeFixed(w, 400, "the user could not be created: the name may already be taken", err)
		return
	}
	// No credential is minted here: the person signs in (password reset,
	// a login provider, or the device grant) and gets a JWT (ADR 0028).
	writeJSON(w, 201, map[string]any{"user": u})
}

// updateUser refuses the change that would leave the host with no
// administrator. Demotion and disabling are both that change.
func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	var b userBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !globalRoleOK(b.Role) {
		writeErr(w, 400, fmt.Errorf("role %q: the only global role is superadmin (or none)", b.Role))
		return
	}
	cur, err := s.store.UserByName(r.Context(), name)
	if err != nil {
		notFound(w)
		return
	}
	// The last-administrator rule is checked and applied in one locked
	// transaction (store.withAdminLock), never as a count and then a change.
	u, err := s.store.UpdateUserUnlessLastAdmin(r.Context(), name, b.DisplayName, b.Role, b.Project, b.Disabled)
	if errors.Is(err, store.ErrLastAdmin) {
		writeErr(w, 409, err)
		return
	}
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if cur.Role == RoleSuperadmin && (u.Role != RoleSuperadmin || u.Disabled) {
		s.warnIfNoAdminCanSignIn(r.Context())
	}
	writeJSON(w, 200, u)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	name := urlName(r, "name")
	cur, err := s.store.UserByName(r.Context(), name)
	if err != nil {
		notFound(w)
		return
	}
	err = s.store.DeleteUserUnlessLastAdmin(r.Context(), name)
	if errors.Is(err, store.ErrLastAdmin) {
		writeErr(w, 409, err)
		return
	}
	if err != nil {
		notFound(w)
		return
	}
	if cur.Role == RoleSuperadmin {
		s.warnIfNoAdminCanSignIn(r.Context())
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// warnIfNoAdminCanSignIn logs when, after an administrator was removed, every
// remaining superadmin's account waits on a link (pending confirmation or a
// legacy account not yet bound): the rule kept one, but nobody can use it
// until a link is confirmed with `wfx-server link confirm NAME`.
func (s *Server) warnIfNoAdminCanSignIn(ctx context.Context) {
	if n, err := s.store.SuperadminsAbleToSignIn(ctx); err == nil && n == 0 {
		log.Printf("auth: WARNING no remaining superadmin can sign in: each waits on an account link; confirm one with `wfx-server link confirm NAME`")
	}
}

// globalRoleOK: users.role is superadmin or nothing (ADR 0028).
func globalRoleOK(role string) bool { return role == "" || role == RoleSuperadmin }

// listRoles names the four fixed roles. They are not editable.
func (s *Server) listRoles(w http.ResponseWriter, r *http.Request) {
	out := []*store.Role{}
	for _, n := range []string{RoleSuperadmin, store.ProjectAdmin, store.WorkflowAdmin, store.WorkflowRunner} {
		out = append(out, &store.Role{Name: n, Permissions: DefaultRoles()[n]})
	}
	writeJSON(w, 200, out)
}

// saveRole and deleteRole: the roles are fixed (ADR 0028).
func (s *Server) saveRole(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusGone, errors.New("roles are fixed: superadmin, project_admin, workflow_admin, workflow_runner"))
}

func (s *Server) deleteRole(w http.ResponseWriter, r *http.Request) { s.saveRole(w, r) }
