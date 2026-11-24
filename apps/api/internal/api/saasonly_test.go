package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// SaaS-only sign-in (auth.passwordSignIn, saasonly.go). Every rule is proved
// for both modes: `visible` must be exactly today's behaviour, `breakglass`
// the SaaS-only one.

var signInModes = []string{config.PasswordSignInVisible, config.PasswordSignInBreakglass}

// saasServer is a server bound off loopback, roles seeded as at boot, with an
// OIDC provider (sso, through op) and a password-checking provider (corp,
// mock-ldap) configured, in the given password sign-in mode.
func saasServer(t *testing.T, mode string, op *mockOP) (http.Handler, *store.Store) {
	t.Helper()
	t.Setenv("TEST_SSO_SECRET", "s3cret-value")
	a := ssoConfig(op)
	a.Providers = append(a.Providers, config.AuthProvider{Name: "corp", Type: "mock-ldap", File: mockDir(t), Force: true})
	a.PasswordSignIn = mode
	path := filepath.Join(t.TempDir(), "wfnexus.db")
	if err := store.Migrate("sqlite", path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	for name, perms := range DefaultRoles() {
		if err := st.UpsertRole(context.Background(), name, perms); err != nil {
			t.Fatal(err)
		}
	}
	eng := engine.New(config.Config{Addr: remoteAddr, Auth: a, PublicURL: testPublicURL}, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	return New(eng, st, nil, remoteAddr, "", nil), st
}

func countUsers(t *testing.T, st *store.Store) int {
	t.Helper()
	n, err := st.CountUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// Point 1: the providers list. Under breakglass the sign-in page is offered
// the identity provider only — no local password, no password-checking one.
func TestSaaSOnlyProvidersList(t *testing.T) {
	want := map[string][]string{
		config.PasswordSignInVisible:    {"password", "corp", "sso"},
		config.PasswordSignInBreakglass: {"sso"},
	}
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, _ := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			res := do(h, "GET", "/api/auth/providers", "", nil)
			if res.Code != 200 {
				t.Fatalf("providers: %d %s", res.Code, res.Body)
			}
			var list []map[string]string
			if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, p := range list {
				names = append(names, p["name"])
			}
			if strings.Join(names, ",") != strings.Join(want[mode], ",") {
				t.Fatalf("providers = %v, want %v", names, want[mode])
			}
		})
	}
}

// Point 2: password sign-in still works, for a superadmin only under
// breakglass; anyone else gets exactly the bad-credentials answer, through the
// browser form and the CLI (`wfx login --user`) alike.
func TestSaaSOnlyPasswordSignIn(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			pwUser(t, st, "admin", RoleSuperadmin, "admin-password-123", false)
			pwUser(t, st, "ana", "", "ana-password-1234", false)

			if res := signIn(h, "192.0.2.1", "admin", "admin-password-123"); res.Code != 200 {
				t.Fatalf("the superadmin's break-glass sign-in: %d %s", res.Code, res.Body)
			}
			if res := providerSignIn(h, "", "admin", "admin-password-123"); res.Code != 200 || !strings.Contains(res.Body.String(), "access_token") {
				t.Fatalf("the superadmin's CLI sign-in: %d %s", res.Code, res.Body)
			}

			unknown := signIn(h, "192.0.2.2", "nobody", "whatever-password-1")
			wrong := signIn(h, "192.0.2.3", "ana", "not-her-password-1")
			if unknown.Code != 401 || wrong.Code != 401 || unknown.Body.String() != wrong.Body.String() {
				t.Fatalf("baseline refusals differ: %d %q / %d %q", unknown.Code, unknown.Body, wrong.Code, wrong.Body)
			}
			ana := signIn(h, "192.0.2.4", "ana", "ana-password-1234")
			anaCLI := providerSignIn(h, "password", "ana", "ana-password-1234")
			switch mode {
			case config.PasswordSignInVisible:
				if ana.Code != 200 || anaCLI.Code != 200 {
					t.Fatalf("visible: a local user's sign-in changed: %d %s / %d %s", ana.Code, ana.Body, anaCLI.Code, anaCLI.Body)
				}
			case config.PasswordSignInBreakglass:
				for _, res := range []string{ana.Body.String(), anaCLI.Body.String()} {
					if res != unknown.Body.String() {
						t.Fatalf("breakglass: a local user's refusal %q is not the bad-credentials answer %q", res, unknown.Body)
					}
				}
				if ana.Code != 401 || anaCLI.Code != 401 {
					t.Fatalf("breakglass: a local user signed in by password: %d / %d", ana.Code, anaCLI.Code)
				}
				for _, c := range ana.Result().Cookies() {
					if c.Name == sessionCookieName && c.Value != "" {
						t.Fatal("breakglass: a refused sign-in set a session cookie")
					}
				}
			}
		})
	}
}

// Point 2: a password-checking provider (ldap) would make accounts from a
// password, so under breakglass it signs nobody in and makes nothing.
func TestSaaSOnlyPasswordProviderSignsNobodyIn(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			pwUser(t, st, "admin", RoleSuperadmin, "admin-password-123", false)
			before := countUsers(t, st)
			res := providerSignIn(h, "corp", "ana", "ana-long-password")
			bad := providerSignIn(h, "corp", "ana", "wrong-password-12")
			switch mode {
			case config.PasswordSignInVisible:
				if res.Code != 200 || countUsers(t, st) != before+1 {
					t.Fatalf("visible: the ldap sign-in changed: %d %s", res.Code, res.Body)
				}
			case config.PasswordSignInBreakglass:
				if res.Code != 401 || res.Body.String() != bad.Body.String() {
					t.Fatalf("breakglass: ldap signed someone in: %d %s (bad credentials: %s)", res.Code, res.Body, bad.Body)
				}
				if n := countUsers(t, st); n != before {
					t.Fatalf("breakglass: an ldap sign-in made an account (%d -> %d)", before, n)
				}
			}
		})
	}
}

// Point 3: no local users. POST /api/users (the Users page and `wfx user
// add`) is refused with a message that says where users come from, and no
// password is set on anyone but a superadmin.
func TestSaaSOnlyNoLocalUsers(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			boss := user(t, st, "boss", RoleSuperadmin, "")
			user(t, st, "ana", "", "")
			user(t, st, "root2", RoleSuperadmin, "")
			before := countUsers(t, st)

			res := do(h, "POST", "/api/users", boss, map[string]any{"name": "newbie"})
			reset := do(h, "POST", "/api/users/ana/password", boss, nil)
			resetAdmin := do(h, "POST", "/api/users/root2/password", boss, nil)
			if resetAdmin.Code != 200 {
				t.Fatalf("%s: a superadmin's password reset: %d %s", mode, resetAdmin.Code, resetAdmin.Body)
			}
			switch mode {
			case config.PasswordSignInVisible:
				if res.Code != 201 || countUsers(t, st) != before+1 {
					t.Fatalf("visible: creating a user changed: %d %s", res.Code, res.Body)
				}
				if reset.Code != 200 {
					t.Fatalf("visible: a password reset changed: %d %s", reset.Code, reset.Body)
				}
			case config.PasswordSignInBreakglass:
				if res.Code != 403 || !strings.Contains(res.Body.String(), "users come from the identity provider") {
					t.Fatalf("breakglass: creating a user: %d %s", res.Code, res.Body)
				}
				if n := countUsers(t, st); n != before {
					t.Fatalf("breakglass: a local user was created (%d -> %d)", before, n)
				}
				if reset.Code != 403 || !strings.Contains(reset.Body.String(), "only a superadmin may hold a password") {
					t.Fatalf("breakglass: a password was set on a non-superadmin: %d %s", reset.Code, reset.Body)
				}
			}
		})
	}
}

// Points 1 and 4: the identity provider is the way in, in both modes: an OIDC
// sign-in makes the person's account.
func TestSaaSOnlyOIDCSignInMakesTheAccount(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			before := countUsers(t, st)
			w, _ := oauthFlow(t, h, "sso", nil)
			if w.Code != 303 {
				t.Fatalf("OIDC sign-in: %d %s", w.Code, w.Body)
			}
			if who := whoami(t, h, w); who["name"] != "bob@sso" {
				t.Fatalf("whoami: %v", who)
			}
			if n := countUsers(t, st); n != before+1 {
				t.Fatalf("the OIDC sign-in made %d account(s)", n-before)
			}
		})
	}
}

// Point 4: no self-signup. Every POST, PUT and PATCH route of the real router
// is called, anonymously, as an ordinary signed-in person and as a superadmin, with a body that
// names a new account; under breakglass not one makes a user. (The OIDC
// callback is a GET and is the one way in, proved above.)
func TestSaaSOnlyNoRouteCreatesAnAccount(t *testing.T) {
	// The superadmin leg really runs every write route (carry, package and
	// builtin installs, source imports), so it gets a HOME of its own.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	h, st := saasServer(t, config.PasswordSignInBreakglass, newMockOP(t, "s3cret-value"))
	pwUser(t, st, "admin", RoleSuperadmin, "admin-password-123", false)
	person := user(t, st, "ana", "", "")
	boss := user(t, st, "boss", RoleSuperadmin, "")
	before := countUsers(t, st)
	r, ok := h.(chi.Routes)
	if !ok {
		t.Fatal("the handler is not a chi router")
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	body := map[string]any{"name": "intruder", "username": "intruder", "password": "intruder-password-1",
		"provider": "corp", "client": "cli", "role": RoleSuperadmin}
	var called int
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// dream runs a model over a workflow's memory: slow, and nothing to
		// do with accounts.
		if (method != "POST" && method != "PUT" && method != "PATCH") || strings.HasSuffix(route, "/memory/dream") {
			return nil
		}
		path := strings.TrimSuffix(param.ReplaceAllString(route, "intruder"), "/*")
		for _, tok := range []string{"", person, boss} {
			do(h, method, path, tok, body)
			called++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if called < 40 {
		t.Fatalf("only %d calls: the walk did not reach the routes", called)
	}
	if n := countUsers(t, st); n != before {
		users, _ := st.ListUsers(context.Background())
		t.Fatalf("a route made an account (%d -> %d): %+v", before, n, users)
	}
}

// Point 4, at the source: the places that can create a user row are exactly
// these. A new one (a signup route, an invite) fails here until it is added
// with its own breakglass rule and test.
func TestSaaSOnlyTheAccountCreatorsAreKnown(t *testing.T) {
	want := []string{
		"identity_boot.go: CreateUser",                    // the first boot's admin
		"identity_boot.go: CreateFirstUserWithPassword",   // the first boot's admin from supplied credentials (#37): fresh database only, exits after
		"internal/api/admin.go: CreateUser",               // POST /api/users, refused under breakglass
		"internal/api/providers.go: CreateUser",           // a provider's first sign-in
		"internal/auth/authenticator.go: CreateFirstUser", // a loopback install's first account
	}
	root := filepath.Join("..", "..")
	call := regexp.MustCompile(`\.(CreateUser|CreateFirstUser|CreateFirstUserWithPassword)\(`)
	var got []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") ||
			strings.Contains(filepath.ToSlash(p), "/internal/store/") {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		for _, m := range call.FindAllStringSubmatch(string(raw), -1) {
			got = append(got, filepath.ToSlash(rel)+": "+m[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the places that create a user changed:\n got: %v\nwant: %v", got, want)
	}
}

// The setting itself: empty and visible are visible.
func TestSaaSOnlyBreakglassHelper(t *testing.T) {
	if (config.Auth{}).Breakglass() || (config.Auth{PasswordSignIn: config.PasswordSignInVisible}).Breakglass() {
		t.Fatal("the default is not visible")
	}
	if !(config.Auth{PasswordSignIn: config.PasswordSignInBreakglass}).Breakglass() {
		t.Fatal("breakglass is not breakglass")
	}
}

// Point 2: `wfx login` by device grant keeps working in both modes, approved
// from a browser signed in through the identity provider, or by the
// break-glass superadmin.
func TestSaaSOnlyDeviceGrant(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			pwUser(t, st, "admin", RoleSuperadmin, "admin-password-123", false)
			w, _ := oauthFlow(t, h, "sso", nil)
			if w.Code != 303 {
				t.Fatalf("OIDC sign-in: %d %s", w.Code, w.Body)
			}
			admin := pwSession(t, signIn(h, "192.0.2.1", "admin", "admin-password-123"))
			for who, cookie := range map[string]string{"bob@sso": oauthSession(w), "admin": admin} {
				start := decode(t, do(h, "POST", "/api/device/code", "", map[string]string{"client_id": "wfx-cli"}))
				code := start["user_code"].(string)
				if res := withCookie(h, "POST", "/api/device/verify", cookie, map[string]string{"user_code": code}); res.Code != 200 {
					t.Fatalf("%s approving a CLI sign-in: %d %s", who, res.Code, res.Body)
				}
				if _, err := st.TouchDevicePoll(context.Background(), normalizeUserCode(code), 0); err != nil {
					t.Fatal(err)
				}
				issued := decode(t, do(h, "POST", "/api/device/token", "", map[string]string{
					"grant_type": deviceGrantType, "device_code": start["device_code"].(string)}))
				tok, _ := issued["access_token"].(string)
				if r := do(h, "GET", "/api/whoami", tok, nil); r.Code != 200 || decode(t, r)["name"] != who {
					t.Fatalf("the CLI token approved by %s: %d %s", who, r.Code, r.Body)
				}
			}
		})
	}
}

// M5: the full-cost verify runs for a non-superadmin too, against that
// account's real hash, before the refusal. Checking the role first would skip
// it and make that account's refusal measurably faster (a timing oracle).
func TestSaaSOnlyRefusedAccountIsStillVerified(t *testing.T) {
	h, st := saasServer(t, config.PasswordSignInBreakglass, newMockOP(t, "s3cret-value"))
	pwUser(t, st, "ana", "", "ana-password-1234", false)
	type call struct {
		hash string
		ok   bool
	}
	var calls []call
	real := verifyPassword
	verifyPassword = func(hash, pw string) bool {
		ok := real(hash, pw)
		calls = append(calls, call{hash, ok})
		return ok
	}
	t.Cleanup(func() { verifyPassword = real })

	if res := signIn(h, "192.0.2.10", "ana", "ana-password-1234"); res.Code != 401 {
		t.Fatalf("a non-superadmin signed in: %d %s", res.Code, res.Body)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0].hash, "$argon2id$") || !calls[0].ok {
		t.Fatalf("the refused account's password was not verified against its hash: %+v", calls)
	}
}

// M8: a non-superadmin presenting the RIGHT password is refused and counted
// by the per-username limiter exactly like a wrong password; otherwise the
// limiter (429 or not) would tell an attacker which guess was right.
func TestSaaSOnlyRightPasswordOfARefusedAccountIsCounted(t *testing.T) {
	h, st := saasServer(t, config.PasswordSignInBreakglass, newMockOP(t, "s3cret-value"))
	pwUser(t, st, "ana", "", "ana-password-1234", false)
	pwUser(t, st, "bo", "", "bo-password-12345", false)
	for _, c := range []struct{ user, pw string }{{"ana", "ana-password-1234"}, {"bo", "wrong-password-12"}} {
		for i := 0; i < verifyPerMinute; i++ {
			if res := signIn(h, fmt.Sprintf("198.51.100.%d", 10+i), c.user, c.pw); res.Code != 401 {
				t.Fatalf("%s attempt %d: %d %s", c.user, i, res.Code, res.Body)
			}
		}
		if res := signIn(h, "198.51.100.200", c.user, c.pw); res.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: after %d refusals the next attempt got %d, want 429", c.user, verifyPerMinute, res.Code)
		}
	}
}

// The reset guard fails closed: a lookup error refuses (500, generic body)
// and sets nothing; an unknown account is 404. Visible never consults it.
func TestSaaSOnlyPasswordResetGuardFailsClosed(t *testing.T) {
	for _, mode := range signInModes {
		t.Run(mode, func(t *testing.T) {
			h, st := saasServer(t, mode, newMockOP(t, "s3cret-value"))
			boss := user(t, st, "boss", RoleSuperadmin, "")
			user(t, st, "ana", "", "")
			real := userByName
			userByName = func(context.Context, *store.Store, string) (*store.User, error) {
				return nil, errors.New(`pq: relation "users" does not exist`)
			}
			t.Cleanup(func() { userByName = real })

			res := do(h, "POST", "/api/users/ana/password", boss, nil)
			u, err := st.UserByName(context.Background(), "ana")
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case config.PasswordSignInVisible:
				if res.Code != 200 || !u.HasPassword {
					t.Fatalf("visible: the reset changed: %d %s", res.Code, res.Body)
				}
			case config.PasswordSignInBreakglass:
				if res.Code != 500 || u.HasPassword || strings.Contains(res.Body.String(), "relation") {
					t.Fatalf("breakglass: a failed lookup let the reset through: %d %s (hasPassword %v)", res.Code, res.Body, u.HasPassword)
				}
				userByName = real
				if res := do(h, "POST", "/api/users/nobody/password", boss, nil); res.Code != 404 {
					t.Fatalf("breakglass: an unknown account: %d %s", res.Code, res.Body)
				}
			}
		})
	}
}
