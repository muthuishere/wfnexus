package api

import (
	"errors"
	"log"

	"github.com/muthuishere/wfnexus/apps/api/internal/login"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
)

// SaaS-only sign-in: auth.passwordSignIn (WFX_PASSWORD_SIGNIN).
//
// `visible`, the default, changes nothing. `breakglass` makes the identity
// provider the only way in for people:
//   - GET /api/auth/providers lists the redirect providers (oidc, google,
//     github) only: no local password, no password-checking provider (ldap,
//     mock-ldap), so the sign-in page offers the provider's button and nothing
//     else;
//   - POST /api/auth/password still answers, for break-glass, but a local
//     account signs in only if it is a superadmin, and a password-checking
//     provider never signs anyone in (it would make accounts from a password).
//     Every refusal is the same answer as bad credentials;
//   - no local user is created (POST /api/users, so `wfx user add` and the
//     Users page too), and no password is set on a non-superadmin: people
//     come from the identity provider.
//
// What still makes an account in this mode: a sign-in through a configured
// redirect provider, and the first boot (identity_boot.go). See
// docs/deployment-auth.md.

// errUsersFromIdP is the refusal of a local user on a SaaS-only install.
var errUsersFromIdP = errors.New("users come from the identity provider: this server is SaaS-only (auth.passwordSignIn: breakglass), so local users cannot be created; the person signs in through the identity provider, then roles are granted to that account")

// errPasswordOnlySuperadmin refuses a password for anyone but a superadmin.
var errPasswordOnlySuperadmin = errors.New("only a superadmin may hold a password on a SaaS-only server (auth.passwordSignIn: breakglass); everyone else signs in through the identity provider")

// breakglass reports whether this server is SaaS-only.
func (s *Server) breakglass() bool { return s.eng.AuthConfig().Breakglass() }

// providerListed reports whether the sign-in page offers p.
func (s *Server) providerListed(p *login.Provider) bool {
	return !s.breakglass() || p.Redirect != nil
}

// passwordAccountAllowed reports whether u, whose password was just verified,
// may sign in with it.
func (s *Server) passwordAccountAllowed(u *store.User) bool {
	return !s.breakglass() || (u != nil && u.Role == RoleSuperadmin)
}

// warnBreakglass says at startup what the mode leaves, and warns when it
// leaves people no way in at all.
func (s *Server) warnBreakglass() {
	if !s.breakglass() {
		return
	}
	n := 0
	for _, p := range s.providers {
		if p.Redirect != nil {
			n++
		}
	}
	if n == 0 {
		log.Printf("auth: WARNING passwordSignIn is breakglass but no sign-in provider is enabled: only a superadmin can sign in, by password")
		return
	}
	log.Printf("auth: passwordSignIn breakglass — people sign in through %d provider(s); a password signs in a superadmin only", n)
}
