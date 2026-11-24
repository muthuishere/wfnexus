package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/api"
	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// Supplied first-admin credentials (#37).

const bootValue = "supplied-admin-pass-4b81"

// bootRun is a start with env set: the one-off supplied-credentials step
// (bootstrapSupplied) and, when that did not end the process, the identity
// check on a non-loopback bind — main's order. It returns the error and
// everything written to stdout and the log; done says the process would have
// exited 0 after creating the admin.
func bootRun(t *testing.T, st *store.Store, env map[string]string) (error, string) {
	err, out, _ := bootRunDone(t, st, env)
	return err, out
}

func bootRunDone(t *testing.T, st *store.Store, env map[string]string) (error, string, bool) {
	t.Helper()
	for _, k := range []string{envBootstrapUser, envBootstrapPasswordFile, envBootstrapPassword} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	done, err := bootstrapSupplied(context.Background(), st)
	if err == nil && !done {
		err = bootstrapIdentity(context.Background(), ":8090", st)
	}
	os.Stdout = old
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return err, string(out) + logs.String(), done
}

func bootFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "admin-password")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// bootSignIn signs in through the real router with the pair; it returns the
// status and body.
func bootSignIn(t *testing.T, st *store.Store, user, pw string) (int, string) {
	t.Helper()
	const addr = ":8090"
	eng := engine.New(config.Config{Addr: addr, WorkDir: t.TempDir()}, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	h := api.New(eng, st, nil, addr, "", nil)
	raw, _ := json.Marshal(map[string]string{"username": user, "password": pw})
	req := httptest.NewRequest("POST", "/api/auth/password", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestBootstrapFromAFileCreatesTheAdminAndEnds(t *testing.T) {
	st := bootStore(t)
	err, out, done := bootRunDone(t, st, map[string]string{envBootstrapPasswordFile: bootFile(t, bootValue+"\n")})
	if err != nil || !done {
		t.Fatalf("the one-off run: done %v, err %v", done, err)
	}
	if strings.Contains(out, bootValue) || strings.Contains(out, "password:") {
		t.Errorf("the boot printed the password: %s", out)
	}
	if !strings.Contains(out, "admin created from the supplied bootstrap credentials (user admin); restart to serve") {
		t.Errorf("no creation line: %s", out)
	}
	code, body := bootSignIn(t, st, "admin", bootValue)
	if code != 200 || strings.Contains(body, `"mustChange":true`) {
		t.Errorf("sign-in with the supplied pair: %d %s", code, body)
	}
	// The step environment: none of the variables are left in the process.
	for _, k := range []string{envBootstrapUser, envBootstrapPasswordFile, envBootstrapPassword} {
		if _, ok := os.LookupEnv(k); ok {
			t.Errorf("%s is still in the process environment", k)
		}
	}
	for _, kv := range os.Environ() {
		if strings.Contains(kv, bootValue) {
			t.Errorf("the password is in the process environment")
		}
	}
}

func TestBootstrapFromTheEnvWithAUserName(t *testing.T) {
	st := bootStore(t)
	err, out := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue, envBootstrapUser: "owner"})
	if err != nil || strings.Contains(out, bootValue) {
		t.Fatalf("env bootstrap: %v %s", err, out)
	}
	if code, body := bootSignIn(t, st, "owner", bootValue); code != 200 || strings.Contains(body, `"mustChange":true`) {
		t.Errorf("sign-in as owner: %d %s", code, body)
	}
	if _, ok := os.LookupEnv(envBootstrapPassword); ok {
		t.Errorf("the password variable is still set")
	}
}

func TestBootstrapFileWinsOverTheEnv(t *testing.T) {
	st := bootStore(t)
	if err, _ := bootRun(t, st, map[string]string{envBootstrapPasswordFile: bootFile(t, bootValue), envBootstrapPassword: "the-env-value-loses-77"}); err != nil {
		t.Fatal(err)
	}
	if code, _ := bootSignIn(t, st, "admin", bootValue); code != 200 {
		t.Errorf("the file's value does not sign in: %d", code)
	}
	if code, _ := bootSignIn(t, st, "admin", "the-env-value-loses-77"); code == 200 {
		t.Errorf("the env value signs in")
	}
}

// Short is accepted with a warning that says nothing about it; empty is
// refused; neither value ever appears.
func TestBootstrapShortIsWarnedAndEmptyIsRefused(t *testing.T) {
	const short = "sh0rt-9"
	st := bootStore(t)
	err, out := bootRun(t, st, map[string]string{envBootstrapPassword: short, envBootstrapUser: "boss"})
	if err != nil {
		t.Fatalf("a short supplied password failed the boot: %v", err)
	}
	if !strings.Contains(out, "WARN bootstrap password below policy (user boss)") || strings.Contains(out, short) {
		t.Errorf("the warning: %s", out)
	}
	if code, body := bootSignIn(t, st, "boss", short); code != 200 || strings.Contains(body, `"mustChange":true`) {
		t.Errorf("the short password signs in as any other: %d %s", code, body)
	}
	for _, env := range []map[string]string{{envBootstrapPassword: ""}, {envBootstrapPasswordFile: bootFile(t, "\n")}} {
		st := bootStore(t)
		err, out := bootRun(t, st, env)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("an empty supplied password: %v", err)
		}
		if n, _ := st.CountUsers(context.Background()); n != 0 {
			t.Errorf("an empty password created %d users", n)
		}
		_ = out
	}
}

func TestBootstrapMissingFileFails(t *testing.T) {
	st := bootStore(t)
	err, _ := bootRun(t, st, map[string]string{envBootstrapPasswordFile: filepath.Join(t.TempDir(), "nope")})
	if err == nil || !strings.Contains(err.Error(), envBootstrapPasswordFile) {
		t.Errorf("a missing file: %v", err)
	}
	if n, _ := st.CountUsers(context.Background()); n != 0 {
		t.Errorf("a missing file created %d users", n)
	}
}

// On a database that has users the variables are ignored, with one line, and
// no password changes.
func TestBootstrapIgnoredOnAnExistingDatabase(t *testing.T) {
	st := bootStore(t)
	if err, _ := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue}); err != nil {
		t.Fatal(err)
	}
	err, out := bootRun(t, st, map[string]string{envBootstrapPassword: "another-value-entirely-3"})
	if err != nil || !strings.Contains(out, "bootstrap admin credentials ignored") {
		t.Errorf("a second boot: %v %s", err, out)
	}
	if code, _ := bootSignIn(t, st, "admin", "another-value-entirely-3"); code == 200 {
		t.Errorf("the second boot changed the password")
	}
	if code, _ := bootSignIn(t, st, "admin", bootValue); code != 200 {
		t.Errorf("the first password no longer signs in")
	}
}

// Without any variable: today's behaviour (print a one-time password, force
// a change, refuse to serve until restarted).
func TestBootstrapDefaultPathUnchanged(t *testing.T) {
	st := bootStore(t)
	err, out := bootRun(t, st, nil)
	if err == nil || !strings.Contains(out, "password: ") || !strings.Contains(out, "REFUSING TO SERVE") {
		t.Errorf("the default first boot: %v %.300s", err, out)
	}
	users, _ := st.ListUsers(context.Background())
	if len(users) != 1 || !users[0].MustChange {
		t.Errorf("the default admin: %+v", users)
	}
}

func TestBootstrapUserNameIsValidated(t *testing.T) {
	st := bootStore(t)
	err, _ := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue, envBootstrapUser: "bob@sso"})
	if err == nil || strings.Contains(err.Error(), bootValue) {
		t.Errorf("an illegal user name: %v", err)
	}
}

// The one-off run is the real binary: with supplied credentials on a fresh
// database it creates the admin and exits 0, serving nothing.
func TestBootstrapOneOffRunExitsZero(t *testing.T) {
	if os.Getenv("WFX_TEST_RUN_MAIN") == "1" {
		main()
		return
	}
	home := t.TempDir()
	db := filepath.Join(home, "wfnexus.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestBootstrapOneOffRunExitsZero$")
	cmd.Env = append(os.Environ(),
		"WFX_TEST_RUN_MAIN=1", "HOME="+home, "WFX_ROOT="+home,
		"WFX_STORAGE_DRIVER=sqlite", "DATABASE_URL="+db, "WFX_ADDR=:8090",
		envBootstrapPassword+"="+bootValue, envBootstrapUser+"=ops")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the one-off run did not exit 0: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "admin created from the supplied bootstrap credentials (user ops); restart to serve") ||
		strings.Contains(string(out), bootValue) {
		t.Errorf("the one-off run's output: %s", out)
	}
	st, err := store.Open(context.Background(), "sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if u, err := st.UserByName(context.Background(), "ops"); err != nil || u.Role != api.RoleSuperadmin || u.MustChange {
		t.Errorf("the admin the one-off run made: %+v %v", u, err)
	}
}
