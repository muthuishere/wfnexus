package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/store/pgtest"
)

// The package's Postgres database (pgtest), for the bootstrap on both stores.
func TestMain(m *testing.M) { pgtest.Main(m) }

// bootStores runs check on a fresh SQLite file and on the package's Postgres
// database emptied of users.
func bootStores(t *testing.T, check func(t *testing.T, st *store.Store)) {
	t.Run("sqlite", func(t *testing.T) { check(t, bootStore(t)) })
	t.Run("pg", func(t *testing.T) {
		dsn, err := pgtest.DSN()
		if err != nil {
			pgtest.Unavailable(t, err)
		}
		if err := store.Migrate("postgres", dsn); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(context.Background(), "postgres", dsn)
		if err != nil {
			pgtest.Unavailable(t, err)
		}
		t.Cleanup(st.Close)
		empty := func() {
			_, _ = st.DB().Exec(`DELETE FROM user_tokens`)
			_, _ = st.DB().Exec(`DELETE FROM users`)
		}
		empty()
		t.Cleanup(empty)
		check(t, st)
	})
}

// First boots racing make exactly one administrator, and it has a password.
func TestBootstrapConcurrentFirstBootsMakeOneAdminWithAPassword(t *testing.T) {
	bootStores(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		const n = 8
		var wg sync.WaitGroup
		oks := make([]bool, n)
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				oks[i], errs[i] = createSuppliedAdmin(ctx, st, &bootstrapCredentials{user: fmt.Sprintf("admin-%d", i), password: bootValue})
			}(i)
		}
		wg.Wait()
		won := 0
		for i := range oks {
			if errs[i] != nil {
				t.Fatalf("boot %d: %v", i, errs[i])
			}
			if oks[i] {
				won++
			}
		}
		users, err := st.ListUsers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if won != 1 || len(users) != 1 || users[0].Role != "superadmin" || !users[0].HasPassword || users[0].MustChange {
			t.Fatalf("%d boots won, users %+v; want one superadmin with a password", won, users)
		}
	})
}

// A populated install boots normally with a leftover _FILE naming a file
// that is gone: the variables are not read at all.
func TestBootstrapPopulatedDatabaseIgnoresAMissingFile(t *testing.T) {
	st := bootStore(t)
	if err, _ := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue}); err != nil {
		t.Fatal(err)
	}
	err, out := bootRun(t, st, map[string]string{envBootstrapPasswordFile: filepath.Join(t.TempDir(), "gone")})
	if err != nil || !strings.Contains(out, "bootstrap admin credentials ignored") {
		t.Errorf("a populated install with a leftover missing file: %v %s", err, out)
	}
}

// A create that fails says so without the password.
func TestBootstrapCreateFailureCarriesNoPassword(t *testing.T) {
	st := bootStore(t)
	if _, err := st.DB().Exec("CREATE TRIGGER refuse_users BEFORE INSERT ON users BEGIN SELECT RAISE(ABORT, 'refused'); END"); err != nil {
		t.Fatal(err)
	}
	err, out := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue})
	if err == nil {
		t.Fatal("a failed create booted")
	}
	if strings.Contains(err.Error(), bootValue) || strings.Contains(out, bootValue) {
		t.Errorf("the password is in the error or the log: %v", err)
	}
}

// An illegal user name is refused without echoing it (it may hold a pasted
// password).
func TestBootstrapIllegalUserNameIsNotEchoed(t *testing.T) {
	st := bootStore(t)
	const pasted = "pasted secret-6c2e"
	err, out := bootRun(t, st, map[string]string{envBootstrapPassword: bootValue, envBootstrapUser: pasted})
	if err == nil || !strings.Contains(err.Error(), envBootstrapUser+" is not a legal user name") {
		t.Fatalf("an illegal user name: %v", err)
	}
	if strings.Contains(err.Error(), pasted) || strings.Contains(out, pasted) {
		t.Errorf("the rejected user name is echoed: %v", err)
	}
}
