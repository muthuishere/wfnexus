package main

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/api"
	"github.com/muthuishere/wfnexus/apps/api/internal/auth"
	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// The CLI against a real server in each password sign-in mode: `wfx login
// --user` is the break-glass path for a superadmin, and refuses anyone else
// under breakglass; `wfx user add` is refused there with the server's reason.
func saasCLIServer(t *testing.T, mode string) (*store.Store, string) {
	t.Helper()
	tempContexts(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wfnexus.db")
	if err := store.Migrate("sqlite", path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	for name, perms := range api.DefaultRoles() {
		if err := st.UpsertRole(ctx, name, perms); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []struct{ name, role, pw string }{
		{"admin", api.RoleSuperadmin, "admin-password-123"},
		{"ana", "", "ana-password-1234"},
	} {
		if err := st.CreateUser(ctx, &store.User{Name: u.name, Role: u.role}); err != nil {
			t.Fatal(err)
		}
		h, err := auth.HashPassword(u.pw)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetPassword(ctx, u.name, h, false); err != nil {
			t.Fatal(err)
		}
	}
	addr := "10.0.0.5:8090" // off loopback: authentication is required
	eng := engine.New(config.Config{Addr: addr, Auth: config.Auth{PasswordSignIn: mode}}, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	srv := httptest.NewServer(api.New(eng, st, nil, addr, "", nil))
	t.Cleanup(srv.Close)
	return st, srv.URL
}

func TestSaaSOnlyCLI(t *testing.T) {
	for _, mode := range []string{config.PasswordSignInVisible, config.PasswordSignInBreakglass} {
		t.Run(mode, func(t *testing.T) {
			st, url := saasCLIServer(t, mode)

			t.Setenv("WFX_PASSWORD", "ana-password-1234")
			err := login([]string{"--url", url, "--user", "ana"})
			if mode == config.PasswordSignInVisible && err != nil {
				t.Fatalf("visible: a local user's CLI sign-in: %v", err)
			}
			if mode == config.PasswordSignInBreakglass && (err == nil || !strings.Contains(err.Error(), "invalid username or password")) {
				t.Fatalf("breakglass: a local user's CLI sign-in: %v", err)
			}

			t.Setenv("WFX_PASSWORD", "admin-password-123")
			if err := login([]string{"--url", url, "--user", "admin"}); err != nil {
				t.Fatalf("the superadmin's break-glass CLI sign-in: %v", err)
			}
			n, _ := st.CountUsers(context.Background())
			err = userCmd([]string{"add", "newbie"})
			switch mode {
			case config.PasswordSignInVisible:
				// Created, then the one-time password step reads stdin; the
				// account is what matters here.
				if m, _ := st.CountUsers(context.Background()); m != n+1 {
					t.Fatalf("visible: wfx user add made %d account(s): %v", m-n, err)
				}
			case config.PasswordSignInBreakglass:
				if err == nil || !strings.Contains(err.Error(), "users come from the identity provider") {
					t.Fatalf("breakglass: wfx user add: %v", err)
				}
				if m, _ := st.CountUsers(context.Background()); m != n {
					t.Fatalf("breakglass: wfx user add made an account")
				}
			}
		})
	}
}
