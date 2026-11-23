package config

import (
	"os"
	"path/filepath"
	"testing"
)

// auth.passwordSignIn (WFX_PASSWORD_SIGNIN): visible unless stated, read from
// the file and the environment (which wins), and a wrong value refuses to start
// rather than meaning visible.
func TestPasswordSignInDefaultsToVisible(t *testing.T) {
	t.Setenv("WFX_PASSWORD_SIGNIN", "")
	cfg, err := LoadWithFile(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.PasswordSignIn != PasswordSignInVisible || cfg.Auth.Breakglass() {
		t.Fatalf("passwordSignIn = %q, want visible", cfg.Auth.PasswordSignIn)
	}
}

func TestPasswordSignInFromTheFileAndTheEnvironment(t *testing.T) {
	t.Setenv("WFX_PASSWORD_SIGNIN", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("auth:\n  passwordSignIn: breakglass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Auth.Breakglass() {
		t.Fatalf("from the file: %q", cfg.Auth.PasswordSignIn)
	}
	t.Setenv("WFX_PASSWORD_SIGNIN", "Visible")
	if cfg, err = LoadWithFile(path); err != nil || cfg.Auth.Breakglass() {
		t.Fatalf("the environment did not win: %q %v", cfg.Auth.PasswordSignIn, err)
	}
	t.Setenv("WFX_PASSWORD_SIGNIN", " BREAKGLASS ")
	if cfg, err = LoadWithFile(filepath.Join(t.TempDir(), "absent.yaml")); err != nil || !cfg.Auth.Breakglass() {
		t.Fatalf("from the environment: %q %v", cfg.Auth.PasswordSignIn, err)
	}
}

func TestAWrongPasswordSignInIsRefused(t *testing.T) {
	for _, v := range []string{"hidden", "break-glass", "off"} {
		t.Setenv("WFX_PASSWORD_SIGNIN", v)
		if _, err := LoadWithFile(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
			t.Errorf("WFX_PASSWORD_SIGNIN=%s was accepted", v)
		}
	}
}
