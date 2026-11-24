package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// A hook's signing secret supplied by its sender (hooksecret.go).

// supplied is a value no generated secret looks like (no wfxs_ prefix).
const supplied = "liveconv-whsec-0123456789abcdefABCDEF!#$%&*+-./:;<=>?@^_~"

const hookExpose = "/api/workflows/demo%2Fecho/expose/hook"

// remoteExposeServer is exposeServer bound off loopback, roles seeded, so who
// is asking matters.
func remoteExposeServer(t *testing.T) (exposeFixture, *store.Store) {
	t.Helper()
	t.Setenv("OPENROUTER_API_KEY", "")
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
	repo := t.TempDir()
	wf := filepath.Join(repo, ".wfx", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "echo.yaml"), []byte(exposeEcho), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Addr: remoteAddr, WorkDir: t.TempDir(), WorkflowsDir: t.TempDir(),
		SecretKeyEnv: "WFX_EXPOSE_TEST_NO_SUCH_KEY", SecretKeyPath: filepath.Join(t.TempDir(), "secret.key")}
	eng := engine.New(cfg, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	if _, err := eng.ImportRepo(context.Background(), "demo", repo, ""); err != nil {
		t.Fatal(err)
	}
	return exposeFixture{h: New(eng, st, nil, remoteAddr, "", nil), st: st, eng: eng}, st
}

func signedHeaders(key, id string, b []byte) map[string]string {
	ts := time.Now().Unix()
	return map[string]string{hookSignatureName: SignPayload(key, ts, id, b),
		hookTimestampName: strconv.FormatInt(ts, 10), hookEventIDName: id}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func issueWith(t *testing.T, f exposeFixture, path string, body map[string]any, hdr map[string]string) (int, map[string]any, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func TestASuppliedSigningSecretVerifiesDeliveriesAndIsNeverEchoed(t *testing.T) {
	f := exposeServer(t)
	logs := captureLog(t)
	body := []byte(`{"who":"ana"}`)

	// A generated secret first, then rotate to the supplied one.
	_, first := f.issueFull(t, hookExpose, false)
	generated, _ := first["signingSecret"].(string)
	if !strings.HasPrefix(generated, "wfxs_") {
		t.Fatalf("no generated secret: %v", first)
	}
	if code, _, _ := f.call(t, "POST", "/hooks/demo/echo", body, signedHeaders(generated, "g1", body)); code != 202 {
		t.Fatalf("generated secret before rotate = %d", code)
	}

	code, out, raw := issueWith(t, f, hookExpose, map[string]any{"rotate": true, "signingSecret": supplied}, nil)
	if code != 201 || out["signingSecretSupplied"] != true || out["signingSecret"] != nil {
		t.Fatalf("issue with a supplied secret = %d %s", code, raw)
	}
	if strings.Contains(raw, supplied) {
		t.Fatalf("the response echoes the supplied secret: %s", raw)
	}
	if code, _, _ := f.call(t, "POST", "/hooks/demo/echo", body, signedHeaders(supplied, "s1", body)); code != 202 {
		t.Fatalf("a delivery signed with the supplied secret = %d, want 202", code)
	}
	if code, _, _ := f.call(t, "POST", "/hooks/demo/echo", body, signedHeaders(generated, "g2", body)); code != 401 {
		t.Fatalf("a delivery signed with the old generated secret after rotate = %d, want 401", code)
	}
	// Stored sealed, never as given.
	var plain, stored int
	if err := f.st.DB().QueryRow(`SELECT count(*), coalesce(sum(CASE WHEN signing_sealed LIKE ? THEN 1 ELSE 0 END), 0) FROM expose_tokens WHERE signing_sealed IS NOT NULL AND signing_sealed <> ''`,
		"%"+supplied+"%").Scan(&stored, &plain); err != nil {
		t.Fatal(err)
	}
	if stored == 0 || plain != 0 {
		t.Fatalf("signing secrets stored: %d, in plain text: %d", stored, plain)
	}
	if strings.Contains(logs.String(), supplied) {
		t.Fatalf("the supplied secret is in the log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `auth: AUDIT hook secret set from supplied value: actor`) ||
		!strings.Contains(logs.String(), `project "demo"`) || !strings.Contains(logs.String(), `workflow "demo/echo"`) {
		t.Fatalf("no audit line naming the project and workflow:\n%s", logs.String())
	}
}

func TestAnInvalidSuppliedSecretIsRefusedWithoutTheValue(t *testing.T) {
	f := exposeServer(t)
	logs := captureLog(t)
	tok, first := f.issueFull(t, hookExpose, false)
	generated := first["signingSecret"].(string)
	for _, v := range []string{
		strings.Repeat("a", 31), strings.Repeat("b", 257), "with a space-0123456789abcdefghijklmnop",
		"tab\t0123456789abcdefghijklmnopqrstuvwxyz", "nl\n0123456789abcdefghijklmnopqrstuvwxyz",
		"non-ascii-é-0123456789abcdefghijklmnopqrstuv", "del\x7f-0123456789abcdefghijklmnopqrstuvwx", "",
	} {
		code, _, raw := issueWith(t, f, hookExpose, map[string]any{"rotate": true, "signingSecret": v}, nil)
		if code != 400 {
			t.Fatalf("%q: %d %s", v, code, raw)
		}
		if v != "" && strings.Contains(raw, v) || strings.Contains(raw, strings.TrimSpace(v)) && len(strings.TrimSpace(v)) > 8 {
			t.Fatalf("the refusal echoes the value: %s", raw)
		}
	}
	// Nothing was rotated: the original token and secret still work.
	body := []byte(`{}`)
	if code, _, _ := f.call(t, "POST", "/hooks/demo/echo", body, signedHeaders(generated, "k1", body)); code != 202 {
		t.Fatalf("a refused supply rotated the secret: %d", code)
	}
	if code, _, _ := f.call(t, "POST", "/hooks/demo/echo", body, map[string]string{"Authorization": "Bearer " + tok}); code != 202 {
		t.Fatalf("a refused supply rotated the token: %d", code)
	}
	if strings.Contains(logs.String(), "0123456789abcdefghijklmnop") || strings.Contains(logs.String(), "supplied value") {
		t.Fatalf("a refused supply reached the log:\n%s", logs.String())
	}
}

func TestMCPRefusesASuppliedSecret(t *testing.T) {
	f := exposeServer(t)
	code, _, raw := issueWith(t, f, "/api/workflows/demo%2Fecho/expose/mcp", map[string]any{"signingSecret": supplied}, nil)
	if code != 400 || strings.Contains(raw, supplied) || !strings.Contains(raw, "only") && !strings.Contains(raw, "not signed") {
		t.Fatalf("mcp with a signingSecret = %d %s", code, raw)
	}
}

func TestANonAdminCannotSupplyASigningSecret(t *testing.T) {
	f, st := remoteExposeServer(t)
	logs := captureLog(t)
	ana := user(t, st, "ana", "", "")
	code, _, raw := issueWith(t, f, hookExpose, map[string]any{"signingSecret": supplied}, map[string]string{"Authorization": "Bearer " + ana})
	if code != 403 && code != 404 {
		t.Fatalf("a non-admin set a hook secret: %d %s", code, raw)
	}
	if strings.Contains(raw, supplied) || strings.Contains(logs.String(), "supplied value") {
		t.Fatalf("a refused caller reached the secret path: %s\n%s", raw, logs.String())
	}
	boss := user(t, st, "boss", RoleSuperadmin, "")
	code, out, raw := issueWith(t, f, hookExpose, map[string]any{"signingSecret": supplied}, map[string]string{"Authorization": "Bearer " + boss})
	if code != 201 || out["signingSecretSupplied"] != true {
		t.Fatalf("an admin's supply = %d %s", code, raw)
	}
	if !strings.Contains(logs.String(), `actor "boss"`) {
		t.Fatalf("the audit line does not name the actor:\n%s", logs.String())
	}
}

// No signingSecret: exactly today's answer, a generated wfxs_ secret shown once.
func TestNoSuppliedSecretIsUnchanged(t *testing.T) {
	f := exposeServer(t)
	logs := captureLog(t)
	_, out := f.issueFull(t, hookExpose, false)
	if s, _ := out["signingSecret"].(string); !strings.HasPrefix(s, "wfxs_") || out["signingSecretSupplied"] != nil {
		t.Fatalf("issue without a supplied secret: %v", out)
	}
	if strings.Contains(logs.String(), "supplied value") {
		t.Fatal("an audit line for a secret nobody supplied")
	}
}
