package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// Store, driver and path text never reaches a client, in a 4xx either: each
// answer here is a fixed message and a request id, and the log has the real
// error under that id.

// leaks is text that must never be in a body: driver words, table and
// constraint names, server paths.
var leaks = []string{"sql", "no rows", "no such table", "UNIQUE", "constraint", "users.name", "worker_jobs",
	"workflow_runs", "leased job", "/var/", "/tmp", "/private/", "not a directory", "mkdir"}

type errTextFixture struct {
	h    http.Handler
	st   *store.Store
	eng  *engine.Engine
	logs *bytes.Buffer
}

func errTextServer(t *testing.T, cfg config.Config) *errTextFixture {
	t.Helper()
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
	cfg.Addr = remoteAddr
	if cfg.ArtifactDir == "" {
		cfg.ArtifactDir = filepath.Join(t.TempDir(), "artifacts")
	}
	eng := engine.New(cfg, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &errTextFixture{h: New(eng, st, nil, remoteAddr, "", nil), st: st, eng: eng, logs: &logs}
}

// fixed checks one answer: the status, exactly the fixed message, a request id
// matching the header, nothing from leaks, and a log line for that id that
// carries want (the real error).
func (f *errTextFixture) fixed(t *testing.T, what string, res *httptest.ResponseRecorder, code int, msg, want string) {
	t.Helper()
	if res.Code != code {
		t.Fatalf("%s: status %d, want %d: %s", what, res.Code, code, res.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v %s", what, err, res.Body)
	}
	id, _ := body["requestId"].(string)
	if body["error"] != msg || id == "" || res.Header().Get(requestIDHeader) != id {
		t.Fatalf("%s: body %s (header id %q)", what, res.Body, res.Header().Get(requestIDHeader))
	}
	for _, l := range leaks {
		if strings.Contains(res.Body.String(), l) {
			t.Fatalf("%s: the body leaks %q: %s", what, l, res.Body)
		}
	}
	for _, line := range strings.Split(f.logs.String(), "\n") {
		if strings.Contains(line, "request "+id+":") && strings.Contains(line, want) {
			return
		}
	}
	t.Fatalf("%s: no log line for request %s with %q:\n%s", what, id, want, f.logs.String())
}

func TestGetRunNotFoundIsAFixedMessage(t *testing.T) {
	// A superadmin sees every tenant, so authorize lets the request reach the
	// handler's own lookup (another caller is answered by authorize first).
	f := errTextServer(t, config.Config{})
	boss := user(t, f.st, "boss", RoleSuperadmin, "")
	f.fixed(t, "unknown run", do(f.h, "GET", "/api/runs/"+uuid.NewString(), boss, nil), 404, "run not found", "no rows")
	execSQL(t, f.st, "DROP TABLE workflow_runs")
	f.fixed(t, "store error", do(f.h, "GET", "/api/runs/"+uuid.NewString(), boss, nil), 404, "run not found", "no such table")
}

func TestCreateUserStoreErrorIsAFixedMessage(t *testing.T) {
	f := errTextServer(t, config.Config{})
	boss := user(t, f.st, "boss", RoleSuperadmin, "")
	f.fixed(t, "a taken name", do(f.h, "POST", "/api/users", boss, map[string]any{"name": "boss"}), 400,
		"the user could not be created: the name may already be taken", "UNIQUE")
}

func TestWorkerJobErrorsAreFixedMessages(t *testing.T) {
	f := errTextServer(t, config.Config{})
	ctx := context.Background()
	tok, err := f.eng.RegistrationToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	join := func(name string) map[string]string {
		res := do(f.h, "POST", "/api/workers/join", "", map[string]any{"token": tok, "name": name, "labels": []string{"box"}})
		var out map[string]any
		_ = json.Unmarshal(res.Body.Bytes(), &out)
		wt, _ := out["token"].(string)
		if wt == "" {
			t.Fatalf("join: %d %s", res.Code, res.Body)
		}
		return map[string]string{"Authorization": "Bearer " + wt}
	}
	a := join("worker-a")
	post := func(path string, hdr map[string]string, body any) *httptest.ResponseRecorder {
		return doWithHeaders(f.h, "POST", path, "", body, hdr)
	}
	missing := uuid.NewString()
	f.fixed(t, "events for an unknown job", post("/api/workers/jobs/"+missing+"/events", a, []any{}), 404, "job not found", "no rows")
	f.fixed(t, "result for an unknown job", post("/api/workers/jobs/"+missing+"/result", a, map[string]any{}), 404, "job not found", "no rows")

	// A job that exists but is leased to nobody: finishing it is a conflict.
	run, err := f.st.CreateRun(ctx, "local", "wf", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	job, err := f.st.EnqueueJob(ctx, run.ID, "step", "box", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	f.fixed(t, "finishing a job not leased to this worker", post("/api/workers/jobs/"+job.ID.String()+"/result", a, map[string]any{}), 409,
		"the job could not be finished: it is not leased to this worker, or already finished", "leased job")
}

// Dream: every error but the model's own failure is the server's (store text,
// the memory directory's path, provider setup) and goes out generic.
func TestDreamServerErrorsAreGeneric(t *testing.T) {
	t.Run("memory directory", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WFX_MEMORY_DIR", file)
		f := errTextServer(t, config.Config{})
		boss := user(t, f.st, "boss", RoleSuperadmin, "")
		f.fixed(t, "dream", do(f.h, "POST", "/api/workflows/wf/memory/dream", boss, nil), 502, errInternal, "not a directory")
	})
	t.Run("store", func(t *testing.T) {
		t.Setenv("WFX_MEMORY_DIR", t.TempDir())
		f := errTextServer(t, config.Config{})
		boss := user(t, f.st, "boss", RoleSuperadmin, "")
		execSQL(t, f.st, "DROP TABLE workflow_runs")
		f.fixed(t, "dream", do(f.h, "POST", "/api/workflows/wf/memory/dream", boss, nil), 502, errInternal, "no such table")
	})
}

// Provider setup is the server's: generic, detail logged.
func TestDreamProviderErrorIsGeneric(t *testing.T) {
	t.Setenv("WFX_MEMORY_DIR", t.TempDir())
	f := errTextServer(t, config.Config{DefaultProvider: "no-such-provider-xyz", LLMBaseURL: "http://127.0.0.1:1", LLMStyle: "openai", Model: "m"})
	boss := user(t, f.st, "boss", RoleSuperadmin, "")
	f.fixed(t, "dream", do(f.h, "POST", "/api/workflows/wf/memory/dream", boss, nil), 502, errInternal, `unknown provider "no-such-provider-xyz"`)
}

// The model's own failure is the one dream error meant for the caller: its
// reply is kept, with the result.
func TestDreamFailedKeepsTheModelsReply(t *testing.T) {
	t.Setenv("WFX_MEMORY_DIR", t.TempDir())
	t.Setenv("ERRTEXT_TEST_KEY", "k")
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"message":"the model refused: quota exhausted"}}`))
	}))
	t.Cleanup(llm.Close)
	f := errTextServer(t, config.Config{LLMBaseURL: llm.URL, LLMStyle: "openai", Model: "m", LLMAPIKeyEnv: "ERRTEXT_TEST_KEY"})
	boss := user(t, f.st, "boss", RoleSuperadmin, "")
	res := do(f.h, "POST", "/api/workflows/wf/memory/dream", boss, nil)
	var body struct {
		Error  string         `json:"error"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if res.Code != 502 || !strings.HasPrefix(body.Error, "dream failed: ") || !strings.Contains(body.Error, "quota exhausted") ||
		body.Result["workflow"] != "wf" {
		t.Fatalf("the model's failure was not passed on: %d %s", res.Code, res.Body)
	}
}
