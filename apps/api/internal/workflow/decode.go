package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// A definition arrives in two dialects and both are legitimate.
//
//	a file:  output_schema, max_turns, requires_approval, input_schema
//	the API: outputSchema,  maxTurns,  requiresApproval,  inputSchema
//
// The struct carries a yaml tag and a json tag for every field, so which
// dialect is understood depends entirely on which decoder runs — and that made
// the platform quietly inconsistent: the authoring tools read the file dialect,
// while `PUT /api/workflows/{name}` and `POST /api/dryrun` read the API's.
//
// The cost was a whole class of confusing failure. An agent wrote a perfectly
// correct step with `output_schema`, the JSON decoder dropped the key because
// it wanted `outputSchema`, and the platform reported the step as having no
// output schema at all — blaming the author for a field they had written
// correctly. It survived three live authoring runs before being understood.
//
// So: accept both, everywhere. Keys are normalised to the API dialect and
// decoded once. Nothing has to know which dialect its caller used.

// DecodeDefinition reads a definition in either dialect and REFUSES a key the
// definition does not have, naming it. `runs-on` is the file's spelling of
// `runsOn`; it used to be dropped without a word and the workflow ran on the
// default label instead of the one it named.
func DecodeDefinition(raw []byte) (*Definition, error) {
	var loose map[string]any
	if err := json.Unmarshal(raw, &loose); err != nil {
		return nil, err
	}
	normalised, err := json.Marshal(camelKeys(loose))
	if err != nil {
		return nil, err
	}
	var def Definition
	dec := json.NewDecoder(bytes.NewReader(normalised))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&def); err != nil {
		if key, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			key = strings.Trim(key, `"`)
			return nil, unknownKeyError(originalKey(loose, key))
		}
		return nil, err
	}
	return &def, nil
}

// unknownKeyError names the key and, when the key is a file-dialect spelling of
// a field (`runs-on` for `runsOn`), the field it was meant to be.
func unknownKeyError(key string) error {
	if want := camel(strings.ReplaceAll(key, "-", "_")); want != key && jsonFieldNames()[want] {
		return fmt.Errorf("unknown key %q: the API field is %q", key, want)
	}
	return fmt.Errorf("unknown key %q: not a field of a workflow definition", key)
}

// originalKey is the key as the caller wrote it: camelKeys has already turned
// `foo_bar` into `fooBar`, and the error should name what is in their file.
func originalKey(v any, key string) string {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if camel(k) == key {
				return k
			}
			if got := originalKey(val, key); got != key {
				return got
			}
		}
	case []any:
		for _, item := range t {
			if got := originalKey(item, key); got != key {
				return got
			}
		}
	}
	return key
}

var jsonNames map[string]bool

// jsonFieldNames is every JSON field name a definition, step or job can carry.
func jsonFieldNames() map[string]bool {
	if jsonNames != nil {
		return jsonNames
	}
	names := map[string]bool{}
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return
		}
		seen[t] = true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if name := strings.Split(f.Tag.Get("json"), ",")[0]; name != "" && name != "-" {
				names[name] = true
			}
			walk(f.Type)
		}
	}
	walk(reflect.TypeOf(Definition{}))
	jsonNames = names
	return names
}

// camelKeys rewrites snake_case keys to camelCase, leaving everything else
// alone.
//
// It deliberately does NOT descend into a value that is a JSON Schema —
// `output_schema`, `input_schema` and a schema's `properties` hold USER data,
// where a key named `max_turns` is a field the workflow author meant to have
// exactly that name. Renaming it would corrupt the contract the schema
// describes.
func camelKeys(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			key := camel(k)
			if isSchemaKey(key) {
				out[key] = val // opaque: user data, never rewritten
				continue
			}
			out[key] = camelKeys(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = camelKeys(item)
		}
		return out
	}
	return v
}

// isSchemaKey marks a value whose KEYS are user data rather than field names.
//
// Getting this list wrong is not a cosmetic bug: renaming a key inside one of
// these corrupts the author's own vocabulary. The first version missed
// `questions`, and a judge question the author had called `is_security` was
// rewritten to `isSecurity` — so the gate that referenced it by its real name
// stopped resolving and `bug-fix` no longer loaded. Everything here is opaque.
func isSchemaKey(key string) bool {
	switch key {
	// JSON Schema: every property name belongs to the workflow author.
	case "outputSchema", "inputSchema", "properties", "definitions", "$defs":
		return true
	// The judge's vocabulary: question ids, and a choice question's option ids.
	case "questions", "options":
		return true
	// Free-form payloads: a task's overrides, a run's input, an inbound event,
	// environment and headers. All of these hold names chosen elsewhere.
	case "with", "input", "clientPayload", "env", "headers", "mcpServers":
		return true
	// A step's `state:` block: the inner keys are STATE KEY NAMES the author
	// chose, and `last_id` must not become `lastId` — the template that reads
	// it back says `.Workflow.last_id`.
	case "state":
		return true
	}
	return false
}

func camel(s string) string {
	if !strings.Contains(s, "_") || strings.HasPrefix(s, "_") {
		return s
	}
	parts := strings.Split(s, "_")
	var b strings.Builder
	b.WriteString(parts[0])
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		b.WriteString(p[1:])
	}
	return b.String()
}
