package workflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodeDefinitionRefusesUnknownKeys(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"runs-on", `{"name":"w","runs-on":"mac","steps":[]}`, `"runs-on": the API field is "runsOn"`},
		{"step runs-on", `{"name":"w","steps":[{"id":"a","run":"x","runs-on":"mac"}]}`, `"runs-on": the API field is "runsOn"`},
		{"a typo", `{"name":"w","stepz":[]}`, `"stepz": not a field`},
		{"nested", `{"name":"w","steps":[{"id":"a","prompt":"p","budget":{"maxTurnz":3}}]}`, `"maxTurnz"`},
	} {
		_, err := DecodeDefinition([]byte(c.src))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %s", c.name, err, c.want)
		}
	}
}

func TestDecodeDefinitionStillTakesEveryKnownKey(t *testing.T) {
	d, err := DecodeDefinition([]byte(`{"name":"w","runsOn":"mac","max_parallel":2,"steps":[{"id":"a","run":"x","continue_on_error":true,"output_schema":{"type":"object","properties":{"any_name":{}}}}],"files":[{"path":"a.js","size":3,"body":"YWJj"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if d.RunsOn != "mac" || d.MaxParallel != 2 || !d.Steps[0].ContinueOnError || len(d.Files) != 1 || string(d.Files[0].Body) != "abc" {
		t.Fatalf("known keys not read: %+v", d)
	}
}

// What the API serves must be accepted when it is sent back, which is what the
// builder does: open a workflow, press Save.
func TestADefinitionSurvivesItsOwnJSON(t *testing.T) {
	d, err := DecodeYAMLStrict([]byte("name: w\nruns-on: mac\nsteps:\n  - id: a\n    run: echo\n"))
	if err != nil {
		t.Fatal(err)
	}
	d.Files = []File{{Path: "x.sh", Body: []byte("echo")}}
	normalize(d)
	b, _ := json.Marshal(d)
	if _, err := DecodeDefinition(b); err != nil {
		t.Fatalf("the API's own output was refused: %v", err)
	}
}

func TestParseYAMLRefusesUnknownKeys(t *testing.T) {
	_, err := ParseYAML([]byte("name: w\nruns_on: mac\nsteps:\n  - id: a\n    run: echo\n"))
	if err == nil || !strings.Contains(err.Error(), "runs_on") {
		t.Fatalf("want an error naming runs_on, got %v", err)
	}
}

// Every workflow and template the repository ships must still load.
func TestShippedWorkflowsDecodeStrictly(t *testing.T) {
	var n int
	for _, root := range []string{"../../../../workflows", "../../../../templates", "../../../../../config/workflows"} {
		_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || filepath.Base(filepath.Dir(p)) == "archive" {
				return nil
			}
			base := filepath.Base(p)
			top := filepath.Dir(p) == root
			if !(top && (strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".yml")) || base == DefinitionFile && filepath.Dir(filepath.Dir(p)) == root) {
				return nil
			}
			raw, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Error(rerr)
				return nil
			}
			n++
			d, derr := DecodeYAMLStrict(raw)
			if derr != nil {
				t.Errorf("%s: %v", p, derr)
				return nil
			}
			if j, _ := json.Marshal(d); true {
				if _, err := DecodeDefinition(j); err != nil {
					t.Errorf("%s: its JSON is refused: %v", p, err)
				}
			}
			return nil
		})
	}
	if n < 20 {
		t.Fatalf("only %d shipped workflows found; the paths are wrong", n)
	}
}
