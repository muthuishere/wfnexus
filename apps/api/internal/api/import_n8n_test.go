package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/config"
	"github.com/muthuishere/wfnexus/apps/api/internal/engine"
	"github.com/muthuishere/wfnexus/apps/api/internal/n8nimport"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/store"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

const n8nImportPath = "/api/workflows/import/n8n"

const n8nExport = `{"name":"My n8n Flow","nodes":[{"name":"Start","type":"n8n-nodes-base.manualTrigger"},{"name":"HTTP","type":"n8n-nodes-base.httpRequest"}],"connections":{}}`

const n8nYAML = `name: my-n8n-flow
description: Imported from n8n
input_schema:
  type: object
  properties:
    topic:
      type: string
steps:
  - id: http
    name: HTTP
    prompt: "Call the API about {{ .Input.topic }}"
    output_schema:
      type: object
      properties:
        text:
          type: string
`

// stubN8N replaces the converter for one test and records what it was given.
type n8nStub struct {
	calls int
	data  []byte
	opts  n8nimport.Options
}

func stubN8N(t *testing.T, fn func(data []byte, opts n8nimport.Options) (*n8nimport.Result, error)) *n8nStub {
	t.Helper()
	st := &n8nStub{}
	old := convertN8N
	convertN8N = func(data []byte, opts n8nimport.Options) (*n8nimport.Result, error) {
		st.calls++
		st.data, st.opts = append([]byte(nil), data...), opts
		return fn(data, opts)
	}
	t.Cleanup(func() { convertN8N = old })
	return st
}

func n8nOK(name string, warnings []string) func([]byte, n8nimport.Options) (*n8nimport.Result, error) {
	return func(_ []byte, opts n8nimport.Options) (*n8nimport.Result, error) {
		n := name
		if opts.Name != "" {
			n = opts.Name
		}
		return &n8nimport.Result{Name: n, YAML: []byte(n8nYAML), Warnings: warnings, Nodes: 2, Steps: 1}, nil
	}
}

// postRaw sends body exactly as given: the route takes the n8n file itself,
// not a JSON envelope around it.
func postRaw(h http.Handler, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || b.Error == "" {
		t.Fatalf("not the standard error shape {\"error\": ...}: %d %q", w.Code, w.Body)
	}
	return b.Error
}

func TestImportN8NAnswersTheConvertedWorkflow(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stub := stubN8N(t, n8nOK("my-n8n-flow", []string{"node \"Start\": a manual trigger has no equivalent"}))

	w := postRaw(h, n8nImportPath, "", n8nExport)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type %q", ct)
	}
	// Exactly these six keys, with these types.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 6 {
		t.Fatalf("the answer has %d keys, want name, yaml, definition, warnings, nodes, steps: %s", len(raw), w.Body)
	}
	var got struct {
		Name string `json:"name"`
		YAML string `json:"yaml"`
		Def  struct {
			Name  string `json:"name"`
			Steps []struct {
				ID           string         `json:"id"`
				Prompt       string         `json:"prompt"`
				OutputSchema map[string]any `json:"outputSchema"`
			} `json:"steps"`
		} `json:"definition"`
		Warnings []string `json:"warnings"`
		Nodes    int      `json:"nodes"`
		Steps    int      `json:"steps"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if got.Name != "my-n8n-flow" || got.YAML != n8nYAML || got.Nodes != 2 || got.Steps != 1 ||
		len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "manual trigger") {
		t.Fatalf("got %+v", got)
	}
	if got.Def.Name != "my-n8n-flow" || len(got.Def.Steps) != 1 || got.Def.Steps[0].ID != "http" ||
		!strings.Contains(got.Def.Steps[0].Prompt, "Call the API") || got.Def.Steps[0].OutputSchema["type"] != "object" {
		t.Fatalf("definition is not the YAML decoded: %s", raw["definition"])
	}
	// The converter was given the body as sent, and no name.
	if stub.calls != 1 || string(stub.data) != n8nExport || stub.opts.Name != "" {
		t.Fatalf("converter saw %d calls, name %q, body %q", stub.calls, stub.opts.Name, stub.data)
	}
}

func TestImportN8NPassesTheNameOverride(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stub := stubN8N(t, n8nOK("my-n8n-flow", nil))
	w := postRaw(h, n8nImportPath+"?name=price-watch", "", n8nExport)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if stub.opts.Name != "price-watch" {
		t.Fatalf("the converter was given name %q, want price-watch", stub.opts.Name)
	}
	if !strings.HasPrefix(w.Body.String(), `{"definition":`) || !strings.Contains(w.Body.String(), `"name":"price-watch","nodes"`) {
		t.Fatalf("the answer does not carry the name: %s", w.Body)
	}
}

func TestImportN8NWarningsAreAlwaysAnArray(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stubN8N(t, n8nOK("my-n8n-flow", nil)) // the converter had nothing to warn about
	w := postRaw(h, n8nImportPath, "", n8nExport)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"warnings":[]`) {
		t.Fatalf("nil warnings must answer as []: %d %s", w.Code, w.Body)
	}
}

func TestImportN8NRefusesWhatIsNotAnExport(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stub := stubN8N(t, n8nOK("x", nil))
	for _, c := range []struct{ what, body string }{
		{"an empty body", ""},
		{"whitespace", "  \n\t "},
		{"broken JSON", `{"name": "x", "nodes": [`},
		{"not JSON at all", "name: x\nsteps: []\n"},
		{"a JSON array", `[{"name":"x"}]`},
		{"a JSON string", `"hello"`},
	} {
		w := postRaw(h, n8nImportPath, "", c.body)
		if w.Code != 400 {
			t.Errorf("%s: %d %s, want 400", c.what, w.Code, w.Body)
			continue
		}
		errorOf(t, w)
	}
	if stub.calls != 0 {
		t.Fatalf("the converter was called %d times with a body that is not a JSON object", stub.calls)
	}
}

func TestImportN8NConverterErrorIsA400(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stubN8N(t, func([]byte, n8nimport.Options) (*n8nimport.Result, error) {
		return nil, errors.New("n8nimport: not an n8n workflow: no nodes")
	})
	w := postRaw(h, n8nImportPath, "", `{"hello":"world"}`)
	if w.Code != 400 {
		t.Fatalf("%d %s, want 400", w.Code, w.Body)
	}
	if msg := errorOf(t, w); !strings.Contains(msg, "not an n8n workflow") {
		t.Fatalf("the converter's reason is lost: %q", msg)
	}
	// A converter that answers nothing is refused too, never a 200 with no YAML.
	stubN8N(t, func([]byte, n8nimport.Options) (*n8nimport.Result, error) { return nil, nil })
	if w := postRaw(h, n8nImportPath, "", n8nExport); w.Code != 400 {
		t.Fatalf("a nil result answered %d %s", w.Code, w.Body)
	}
}

func TestImportN8NOversizeIsA413(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	stub := stubN8N(t, n8nOK("x", nil))
	big := `{"name":"` + strings.Repeat("a", maxN8NImportBody) + `"}`
	w := postRaw(h, n8nImportPath, "", big)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d %.200s, want 413", w.Code, w.Body)
	}
	errorOf(t, w)
	if stub.calls != 0 {
		t.Fatal("the converter was given an oversize body")
	}
	// Just under the cap is served.
	ok := `{"name":"` + strings.Repeat("a", maxN8NImportBody-64) + `"}`
	if w := postRaw(h, n8nImportPath, "", ok); w.Code != 200 {
		t.Fatalf("a body under the cap answered %d %.200s", w.Code, w.Body)
	}
}

// The route is authorized exactly as POST /api/workflows/validate is: refused
// without a subject, refused for a person who administers nothing, allowed
// for one who administers something and for a superadmin.
func TestImportN8NIsAuthorizedLikeValidate(t *testing.T) {
	h, st := testServer(t, ":8090") // off loopback: a subject is required
	stub := stubN8N(t, n8nOK("my-n8n-flow", nil))
	nobody := user(t, st, "ana", "", "")
	wfAdmin := user(t, st, "wanda", "", "")
	boss := user(t, st, "boss", RoleSuperadmin, "")
	u, err := st.UserByName(context.Background(), "wanda")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMember(context.Background(), store.MemberWorkflow, "w1", u.ID, store.WorkflowAdmin); err != nil {
		t.Fatal(err)
	}
	draft := map[string]any{"definition": hello("draft-x")}
	for _, c := range []struct {
		who, token string
		want       int
	}{
		{"no credentials", "", 401},
		{"a bad token", "not-a-token", 401},
		{"a person with no role", nobody, 403},
		{"a workflow admin", wfAdmin, 200},
		{"a superadmin", boss, 200},
	} {
		before := stub.calls
		got := postRaw(h, n8nImportPath, c.token, n8nExport)
		val := do(h, "POST", "/api/workflows/validate", c.token, draft)
		if got.Code != c.want {
			t.Errorf("%s: import answered %d %s, want %d", c.who, got.Code, got.Body, c.want)
		}
		if got.Code != val.Code {
			t.Errorf("%s: import answered %d, validate %d: they must be authorized alike", c.who, got.Code, val.Code)
		}
		if c.want != 200 {
			if got.Body.String() != val.Body.String() {
				t.Errorf("%s: refused differently from validate: %q vs %q", c.who, got.Body, val.Body)
			}
			if stub.calls != before {
				t.Errorf("%s: the converter ran for a refused request", c.who)
			}
		}
	}
}

// The literal path does not take anything from the {name} routes, and they do
// not take it: an ordinary workflow is still read, and so is one named
// "import".
func TestImportN8NDoesNotShadowWorkflowRoutes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wfnexus.db")
	if err := store.Migrate("sqlite", path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	const addr = "127.0.0.1:8090"
	defs := map[string]*workflow.Definition{
		"ordinary": {Name: "ordinary", Description: "an ordinary workflow"},
		"import":   {Name: "import", Description: "a workflow named import"},
	}
	eng := engine.New(config.Config{Addr: addr}, st, nil, defs, skills.Load(), nil)
	h := New(eng, st, nil, addr, "", nil)
	stub := stubN8N(t, n8nOK("my-n8n-flow", nil))

	for _, name := range []string{"ordinary", "import"} {
		w := do(h, "GET", "/api/workflows/"+name, "", nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"name":"`+name+`"`) {
			t.Fatalf("GET /api/workflows/%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := do(h, "GET", "/api/workflows/no-such", "", nil); w.Code != 404 {
		t.Fatalf("an unknown workflow answered %d", w.Code)
	}
	// The import path is a POST and nothing else; a GET of it converts nothing.
	if w := do(h, "GET", n8nImportPath, "", nil); w.Code/100 == 2 || stub.calls != 0 {
		t.Fatalf("GET %s: %d %s (converter calls: %d)", n8nImportPath, w.Code, w.Body, stub.calls)
	}
	// And the POST reaches the importer, not a {name} route.
	if w := postRaw(h, n8nImportPath, "", n8nExport); w.Code != 200 || stub.calls != 1 || !strings.Contains(w.Body.String(), `"yaml":`) {
		t.Fatalf("POST %s: %d %s (converter calls: %d)", n8nImportPath, w.Code, w.Body, stub.calls)
	}
	// Nothing was saved: the importer only converts.
	if eng.Definitions()["my-n8n-flow"] != nil {
		t.Fatal("the import saved a workflow")
	}
}

// The `definition` in the answer is what PUT /api/workflows/{name} takes: a
// client with no YAML parser converts, then saves, and the workflow is there.
func TestImportN8NDefinitionSavesAsIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wfnexus.db")
	if err := store.Migrate("sqlite", path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	const addr = "127.0.0.1:8090"
	dir := t.TempDir()
	cfg := config.Config{Addr: addr, WorkDir: filepath.Join(dir, "work"), WorkflowsDir: filepath.Join(dir, "workflows")}
	if err := os.MkdirAll(cfg.WorkflowsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(cfg, st, nil, map[string]*workflow.Definition{}, skills.Load(), nil)
	h := New(eng, st, nil, addr, "", nil)
	stubN8N(t, n8nOK("my-n8n-flow", []string{"one thing was approximated"}))

	w := postRaw(h, n8nImportPath, "", n8nExport)
	if w.Code != 200 {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	var res struct {
		Name       string          `json:"name"`
		YAML       string          `json:"yaml"`
		Definition json.RawMessage `json:"definition"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || len(res.Definition) == 0 {
		t.Fatalf("no definition in the answer: %v %s", err, w.Body)
	}
	if eng.Definitions()[res.Name] != nil {
		t.Fatal("the import saved the workflow by itself")
	}
	// What the UI sends: the import's yaml and definition, untouched.
	body := map[string]any{"yaml": res.YAML, "definition": res.Definition}
	if v := do(h, "POST", "/api/workflows/validate", "", body); v.Code != 200 || !strings.Contains(v.Body.String(), `"valid":true`) {
		t.Fatalf("validate of the imported definition: %d %s", v.Code, v.Body)
	}
	if s := do(h, "PUT", "/api/workflows/"+res.Name, "", body); s.Code != 200 {
		t.Fatalf("save of the imported definition: %d %s", s.Code, s.Body)
	}
	saved := eng.Definitions()[res.Name]
	if saved == nil || len(saved.Steps) != 1 || saved.Steps[0].ID != "http" || !strings.Contains(saved.Steps[0].Prompt, "Call the API") {
		t.Fatalf("the saved workflow is not the imported one: %+v", saved)
	}
	if g := do(h, "GET", "/api/workflows/"+res.Name, "", nil); g.Code != 200 || !strings.Contains(g.Body.String(), `"name":"my-n8n-flow"`) {
		t.Fatalf("GET of the saved workflow: %d %s", g.Code, g.Body)
	}
}

// YAML the workflow loader cannot read is a 400 with the reason, never a 200
// without `definition`.
func TestImportN8NUnreadableYAMLIsA400(t *testing.T) {
	h, _ := testServer(t, "127.0.0.1:8090")
	for _, y := range []string{"name: x\nsteps: [\n", "name: x\nno_such_key: 1\nsteps: []\n"} {
		stubN8N(t, func([]byte, n8nimport.Options) (*n8nimport.Result, error) {
			return &n8nimport.Result{Name: "x", YAML: []byte(y), Nodes: 1, Steps: 0}, nil
		})
		w := postRaw(h, n8nImportPath, "", n8nExport)
		if w.Code != 400 {
			t.Fatalf("%q answered %d %s, want 400", y, w.Code, w.Body)
		}
		if msg := errorOf(t, w); !strings.Contains(msg, "could not be read") {
			t.Fatalf("%q: %q", y, msg)
		}
	}
}
