package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"os"
	"regexp"
	"strings"

	"github.com/muthuishere/wfnexus/apps/api/internal/api"
	"github.com/muthuishere/wfnexus/apps/api/internal/auth"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
)

// bootstrapIdentity decides, before anything is served, whether this process is
// allowed to serve at all (ADR 0017, design §4.6).
//
// The failure mode it exists to prevent, named: an operator sets WFX_ADDR=:8090
// in a container — the manifests already do — no users exist, and the server
// serves an unauthenticated API to the network. A config mistake must not be
// able to produce that, so a non-loopback bind with zero users REFUSES to
// serve and prints the one credential needed to claim the install.
//
// Two honest gaps this cannot see, documented rather than defended:
//   - a reverse proxy in front of a loopback bind re-exposes an unauthenticated
//     API; that is the operator's own tunnel and no bind-address rule can see it.
//   - 127.0.0.1 is shared by every local user and process, so "loopback" means
//     "this machine is the trust boundary". That is the single-machine premise,
//     stated rather than assumed.
func bootstrapIdentity(ctx context.Context, addr string, st *store.Store) error {
	if api.LoopbackOnly(addr) {
		// Absent, not permissive: no user row, no default credential, nothing
		// to log into.
		log.Printf("auth: ABSENT — bound to %s, so this machine is the trust boundary (ADR 0017)", addr)
		return nil
	}
	n, err := st.CountUsers(ctx)
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	if n > 0 {
		log.Printf("auth: REQUIRED — bound to %s, %d user(s) configured; every /api request resolves a subject", addr, n)
		return nil
	}
	return refuseAndBootstrap(ctx, addr, st)
}

// refuseAndBootstrap mints the first administrator and stops. The value is
// printed to stdout — the operator's own terminal — exactly once and is stored
// only as a hash; there is no route that can read it back. The next boot sees a
// user and serves with authentication required.
func refuseAndBootstrap(ctx context.Context, addr string, st *store.Store) error {
	// Roles are ROWS, editable, never a set baked into the binary (ADR 0017).
	// The vocabulary is named from the routes that exist (api/authz.go); this
	// seeds it once, and the table is the authority from then on.
	for name, perms := range api.DefaultRoles() {
		if err := st.UpsertRole(ctx, name, perms); err != nil {
			return fmt.Errorf("identity: seeding role %s: %w", name, err)
		}
	}
	admin := &store.User{Name: "admin", DisplayName: "admin", Role: api.RoleSuperadmin}
	if err := st.CreateUser(ctx, admin); err != nil {
		return fmt.Errorf("identity: creating the first admin: %w", err)
	}
	// ADR 0025: the first admin signs in with a username and a one-time
	// password, and that first sign-in must set a new one. Only the argon2id
	// hash is stored.
	password := auth.NewPassword()
	hash, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("identity: hashing the bootstrap password: %w", err)
	}
	if err := st.SetPassword(ctx, admin.Name, hash, true); err != nil {
		return fmt.Errorf("identity: storing the bootstrap password: %w", err)
	}
	// stdout, not the log: a log line is shipped somewhere, and this is the one
	// moment the value exists outside a client.
	fmt.Fprintf(os.Stdout, `
REFUSING TO SERVE — %s is not a loopback address and this install has no users.

An unauthenticated API on a reachable address is the one thing this server will
not do. An administrator has been created and this is the only time its
one-time password is shown:

    username: %s
    password: %s

Start the server again: it will serve with authentication required. Then open
http://%s in a browser and sign in — the first sign-in asks for a new password.
Terminals sign in with `+"`wfx login --url http://%s`"+`, approved from that browser.

`, addr, admin.Name, password, addr, addr)
	return errors.New("refusing to serve: non-loopback bind with no users (an admin has just been created; restart to serve)")
}

// bootstrapSupplied is the one-off first-admin run (#37): ops runs the server
// once, with no network, with the credentials supplied, before deploying it.
// It reads them (and removes them from this process's environment, so no
// step ever inherits them), creates the administrator on a database with no
// users, and reports that the process is done — main exits 0 there, before
// anything that could reach a network (catalog, providers, built-in tools)
// has started; the next start serves. No credentials: false, nothing done.
// A database that has users: the credentials are ignored and the server
// starts as usual.
func bootstrapSupplied(ctx context.Context, st *store.Store) (bool, error) {
	supplied, creds, credErr := prepareBootstrap()
	return finishBootstrap(ctx, st, supplied, creds, credErr)
}

// prepareBootstrap takes the variables out of the environment and checks
// them — the user name's form, the password file's presence, readability
// and content — touching no database. main runs it BEFORE the database is
// opened or migrated, so a bad value on a fresh install leaves nothing
// behind (no database file). supplied is nil when no password was given.
func prepareBootstrap() (*suppliedBootstrap, *bootstrapCredentials, error) {
	supplied := takeBootstrapEnv()
	if supplied == nil {
		return nil, nil, nil
	}
	creds, err := supplied.read()
	return supplied, creds, err
}

// finishBootstrap acts on what prepareBootstrap found, against the database:
// the user count FIRST — on an install that has users the credentials mean
// nothing, and a bad or leftover value (a _FILE naming a file that is gone)
// must not stop it booting — then, on one with none (fresh, or migrated with
// no users), the credentials' error or the administrator.
func finishBootstrap(ctx context.Context, st *store.Store, supplied *suppliedBootstrap, creds *bootstrapCredentials, credErr error) (bool, error) {
	if supplied == nil {
		return false, nil
	}
	n, err := st.CountUsers(ctx)
	if err != nil {
		return false, fmt.Errorf("identity: %w", err)
	}
	if n > 0 {
		log.Printf("auth: bootstrap admin credentials ignored: this install already has users")
		return false, nil
	}
	if credErr != nil {
		return false, credErr
	}
	return createSuppliedAdmin(ctx, st, creds)
}

// bootstrapDatabaseIsFresh says whether the install has no users yet, WITHOUT
// creating or migrating anything: a SQLite file that does not exist is
// fresh (and is not opened, which would create it); otherwise the database
// is opened as it is and its users counted, a missing users table counting
// as none. Any doubt is "fresh", so a bad value stops the boot.
func bootstrapDatabaseIsFresh(ctx context.Context, driver, dsn string) bool {
	if plainPath(driver, dsn) {
		if _, err := os.Stat(dsn); err != nil {
			return true
		}
	}
	st, err := openDB(ctx, driver, dsn)
	if err != nil {
		return true
	}
	defer st.Close()
	n, err := st.CountUsers(ctx)
	return err != nil || n == 0
}

// The supplied first-admin credentials (#37). The password comes from a file
// (preferred: 0600, on tmpfs) or, failing that, from the environment; the
// file wins when both are set.
const (
	envBootstrapUser         = "WFX_BOOTSTRAP_ADMIN_USER"
	envBootstrapPasswordFile = "WFX_BOOTSTRAP_ADMIN_PASSWORD_FILE"
	envBootstrapPassword     = "WFX_BOOTSTRAP_ADMIN_PASSWORD"
)

type bootstrapCredentials struct {
	user     string
	password string
}

// bootstrapUserName is a legal plain administrator name: a letter or digit,
// then letters, digits, dot, dash or underscore, at most 64.
var bootstrapUserName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// bootstrapEmail is the bare-address shape an administrator may also be
// named by (the owner's accounts are email addresses): no spaces, quotes,
// angle brackets or comments, one "@", at most 254 characters.
var bootstrapEmail = regexp.MustCompile(`^[^\s"<>(),;:@\\]+@[^\s"<>(),;:@\\]+$`)

// legalBootstrapUser: a plain name, or a valid bare email address. An email
// name is a LOCAL account with a password; it is never taken for an
// external identity, which is matched by (provider, subject) and never by
// name, and whose generated name "<username>@<provider>" cannot take a name
// that is already in use.
func legalBootstrapUser(name string) bool {
	if bootstrapUserName.MatchString(name) {
		return true
	}
	if len(name) > 254 || !bootstrapEmail.MatchString(name) {
		return false
	}
	a, err := mail.ParseAddress(name)
	return err == nil && a.Name == "" && a.Address == name
}

// suppliedBootstrap is what the variables said, before anything is read.
type suppliedBootstrap struct {
	user, file, value string
	fileSet, valueSet bool
}

// takeBootstrapEnv takes the three variables out of this process's
// environment — always, so no step ever inherits them — and returns what
// they said; nil when no password was supplied (today's behaviour).
func takeBootstrapEnv() *suppliedBootstrap {
	b := &suppliedBootstrap{user: os.Getenv(envBootstrapUser)}
	b.file, b.fileSet = os.LookupEnv(envBootstrapPasswordFile)
	b.value, b.valueSet = os.LookupEnv(envBootstrapPassword)
	for _, k := range []string{envBootstrapUser, envBootstrapPasswordFile, envBootstrapPassword} {
		_ = os.Unsetenv(k)
	}
	if !(b.fileSet && b.file != "") && !b.valueSet {
		if b.user != "" {
			log.Printf("auth: %s is set but no bootstrap password was supplied: ignored", envBootstrapUser)
		}
		return nil
	}
	return b
}

// read reads and checks the supplied credentials. Every error names the
// variable, never a value — not the password, and not the user name either,
// which somebody may have pasted the password into.
func (b *suppliedBootstrap) read() (*bootstrapCredentials, error) {
	password := b.value
	if b.fileSet && b.file != "" {
		raw, err := os.ReadFile(b.file)
		if err != nil {
			return nil, fmt.Errorf("identity: %s cannot be read: %w", envBootstrapPasswordFile, err)
		}
		password = strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	}
	if password == "" {
		return nil, fmt.Errorf("identity: the bootstrap admin password supplied is empty")
	}
	user := b.user
	if user == "" {
		user = "admin"
	}
	if !legalBootstrapUser(user) {
		return nil, fmt.Errorf("identity: %s is not a legal user name (letters, digits, dot, dash, underscore, at most 64; or an email address)", envBootstrapUser)
	}
	return &bootstrapCredentials{user: user, password: password}, nil
}

// createSuppliedAdmin creates the first administrator from supplied
// credentials on a database with no users, and reports whether it did. On a
// database that has users the credentials are ignored, with one line, and no
// existing password changes. Nothing about the password is ever printed or
// logged — not the value, not its length.
func createSuppliedAdmin(ctx context.Context, st *store.Store, c *bootstrapCredentials) (bool, error) {
	for name, perms := range api.DefaultRoles() {
		if err := st.UpsertRole(ctx, name, perms); err != nil {
			return false, fmt.Errorf("identity: seeding role %s: %w", name, err)
		}
	}
	// The operator's own choice is taken as given: a value under the
	// password-change policy is accepted (the owner's chosen default may be
	// shorter), with a warning that says nothing about it.
	if auth.ValidatePassword(c.password) != nil {
		log.Printf("auth: WARN bootstrap password below policy (user %s)", c.user)
	}
	hash, err := auth.HashPassword(c.password)
	if err != nil {
		return false, errors.New("identity: hashing the bootstrap password failed")
	}
	// One transaction: the lock and the count, the user, and its password
	// (no forced change: the operator chose it). Two first boots racing make
	// one administrator, and none is ever left without a password.
	admin := &store.User{Name: c.user, DisplayName: c.user, Role: api.RoleSuperadmin}
	ok, err := st.CreateFirstUserWithPassword(ctx, admin, hash, false)
	if err != nil {
		return false, fmt.Errorf("identity: creating the first admin: %w", err)
	}
	if !ok {
		log.Printf("auth: bootstrap admin credentials ignored: this install already has users")
		return false, nil
	}
	log.Printf("auth: admin created from the supplied bootstrap credentials (user %s); restart to serve", c.user)
	return true, nil
}
