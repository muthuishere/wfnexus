// Package n8nimport turns an n8n workflow export (the JSON n8n downloads) into a WFNexus workflow YAML.
//
// The conversion is honest rather than complete: what maps exactly is carried,
// and everything else becomes a line in Result.Warnings. Every document Convert
// returns loads through the real WFNexus loader (workflow.Check); a step that
// would not load is degraded to a placeholder agent step, with a warning.
package n8nimport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// Options steer a conversion.
type Options struct {
	// Name is the WFNexus workflow name; empty derives one from the n8n workflow's name.
	Name string
}

// Result is a converted workflow.
type Result struct {
	Name     string   `json:"name"`     // the WFNexus workflow name (a valid workflow name)
	YAML     []byte   `json:"-"`        // the workflow file, ready to validate and save
	Warnings []string `json:"warnings"` // what could not be carried over exactly, one line each
	Nodes    int      `json:"nodes"`    // n8n nodes read
	Steps    int      `json:"steps"`    // WFNexus steps written
}

// --- the n8n document -------------------------------------------------------

type n8nDoc struct {
	Name        string                               `json:"name"`
	Nodes       []n8nNode                            `json:"nodes"`
	Connections map[string]map[string][][]n8nConnEnd `json:"connections"`
	Settings    map[string]any                       `json:"settings"`
}

type n8nNode struct {
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	TypeVersion any            `json:"typeVersion"`
	Parameters  map[string]any `json:"parameters"`
	Disabled    bool           `json:"disabled"`
	Credentials map[string]any `json:"credentials"`
}

type n8nConnEnd struct {
	Node  string `json:"node"`
	Type  string `json:"type"`
	Index int    `json:"index"`
}

// --- the WFNexus document (only the fields the importer writes) --------------

type outDoc struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	On          map[string]any `yaml:"on"`
	InputSchema map[string]any `yaml:"input_schema,omitempty"`
	Steps       []*outStep     `yaml:"steps"`
}

type outGuard struct {
	Path   string `yaml:"path"`
	Equals any    `yaml:"equals"`
}

type outStep struct {
	ID               string         `yaml:"id"`
	Name             string         `yaml:"name,omitempty"`
	Needs            []string       `yaml:"needs,omitempty"`
	When             []outGuard     `yaml:"when,omitempty"`
	RequiresApproval bool           `yaml:"requires_approval,omitempty"`
	Run              string         `yaml:"run,omitempty"`
	Prompt           string         `yaml:"prompt,omitempty"`
	OutputSchema     map[string]any `yaml:"output_schema,omitempty"`
}

// --- conversion --------------------------------------------------------------

// edge is one "this step waits for that step" link, with the branch guard an
// if/switch/filter put on it.
type edge struct {
	from  string // n8n node name
	guard *outGuard
}

type conv struct {
	doc      n8nDoc
	warnings []string
	byName   map[string]*n8nNode
	kind     map[string]string // node name -> step | skip | absorbed
	stepID   map[string]string // node name -> step id
	parents  map[string][]edge // node name -> incoming main edges (raw)
	aiInto   map[string][]string
	steps    map[string]*outStep
	isRun    map[string]bool
	exprN    int
}

func (c *conv) warnf(format string, a ...any) {
	w := strings.Join(strings.Fields(fmt.Sprintf(format, a...)), " ")
	for _, have := range c.warnings {
		if have == w {
			return
		}
	}
	c.warnings = append(c.warnings, w)
}

// Convert reads one n8n workflow export and writes the WFNexus workflow for it.
func Convert(data []byte, opts Options) (*Result, error) {
	data = bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\xef\xbb\xbf"))
	if len(data) == 0 {
		return nil, errors.New("n8nimport: the file is empty")
	}
	var probe any
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("n8nimport: not valid JSON: %w", err)
	}
	// n8n's API and some exports wrap one workflow in a list.
	if list, ok := probe.([]any); ok {
		if len(list) != 1 {
			return nil, fmt.Errorf("n8nimport: the file holds %d workflows; import one workflow at a time", len(list))
		}
		data, _ = json.Marshal(list[0])
		probe = list[0]
	}
	obj, ok := probe.(map[string]any)
	if !ok {
		return nil, errors.New("n8nimport: not an n8n workflow: expected a JSON object with `nodes` and `connections`")
	}
	if _, has := obj["nodes"]; !has {
		return nil, errors.New("n8nimport: not an n8n workflow: the document has no `nodes`")
	}
	c := &conv{}
	if err := json.Unmarshal(data, &c.doc); err != nil {
		return nil, fmt.Errorf("n8nimport: not an n8n workflow: %w", err)
	}
	if len(c.doc.Nodes) == 0 {
		return nil, errors.New("n8nimport: the n8n workflow has no nodes")
	}
	for i, n := range c.doc.Nodes {
		if n.Type == "" {
			return nil, fmt.Errorf("n8nimport: not an n8n workflow: node %d has no `type`", i)
		}
		if n.Name == "" {
			c.doc.Nodes[i].Name = fmt.Sprintf("node %d", i+1)
		}
	}

	name := opts.Name
	if name == "" {
		name = slug(c.doc.Name, "-")
		if len(name) > 64 {
			name = strings.Trim(name[:64], "-")
		}
		if len(name) < 2 {
			name = "n8n-import"
		}
	}
	if err := workflow.ValidName(name); err != nil {
		return nil, fmt.Errorf("n8nimport: %w", err)
	}

	out := c.build(name)
	raw, err := c.finish(out)
	if err != nil {
		return nil, err
	}
	return &Result{Name: name, YAML: raw, Warnings: c.warnings, Nodes: len(c.doc.Nodes), Steps: len(out.Steps)}, nil
}

func (c *conv) build(name string) *outDoc {
	c.byName = map[string]*n8nNode{}
	c.kind = map[string]string{}
	c.stepID = map[string]string{}
	c.parents = map[string][]edge{}
	c.aiInto = map[string][]string{}
	c.steps = map[string]*outStep{}
	c.isRun = map[string]bool{}

	for i := range c.doc.Nodes {
		n := &c.doc.Nodes[i]
		if _, dup := c.byName[n.Name]; dup {
			c.warnf("two n8n nodes are named %q; connections to that name are ambiguous, review the `needs` of the imported steps", n.Name)
			continue
		}
		c.byName[n.Name] = n
	}

	on := map[string]any{"workflow_dispatch": nil}
	var schedules []any

	// 1. classify every node
	usedIDs := map[string]bool{}
	for i := range c.doc.Nodes {
		n := &c.doc.Nodes[i]
		if c.byName[n.Name] != n {
			c.kind[n.Name] = "skip"
			continue
		}
		t := shortType(n.Type)
		switch {
		case t == "stickynote":
			c.kind[n.Name] = "skip"
		case n.Disabled:
			c.kind[n.Name] = "skip"
			c.warnf("node %q (%s) is disabled in n8n and was skipped; its neighbours were connected directly", n.Name, n.Type)
		case isTrigger(t):
			c.kind[n.Name] = "skip"
			c.trigger(n, t, name, on, &schedules)
		case t == "noop":
			c.kind[n.Name] = "skip"
		case t == "merge":
			c.kind[n.Name] = "skip"
			c.warnf("node %q (merge) was dropped: the steps after it wait for all of its inputs through `needs`, but n8n's merge mode (%v) is not reproduced", n.Name, paramOr(n.Parameters, "mode", "append"))
		case t == "set" || t == "editfields":
			c.kind[n.Name] = "skip"
			c.warnf("node %q (%s) was dropped: it only reshaped data (%s); have the next step read the fields it needs from the earlier step's output", n.Name, t, compact(n.Parameters, 300))
		case isAISub(t):
			c.kind[n.Name] = "absorbed"
		default:
			c.kind[n.Name] = "step"
			id := slug(n.Name, "_")
			if id == "" {
				id = "step"
			}
			if id[0] >= '0' && id[0] <= '9' {
				id = "s_" + id
			}
			base := id
			for k := 2; usedIDs[id]; k++ {
				id = base + "_" + strconv.Itoa(k)
			}
			usedIDs[id] = true
			c.stepID[n.Name] = id
		}
		c.credentials(n)
	}
	if len(schedules) > 0 {
		on["schedule"] = schedules
	}

	// 2. read the connections (sorted for determinism)
	froms := make([]string, 0, len(c.doc.Connections))
	for from := range c.doc.Connections {
		froms = append(froms, from)
	}
	sort.Strings(froms)
	for _, from := range froms {
		kinds := make([]string, 0, len(c.doc.Connections[from]))
		for k := range c.doc.Connections[from] {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, k := range kinds {
			for outIdx, ends := range c.doc.Connections[from][k] {
				for _, e := range ends {
					if _, ok := c.byName[e.Node]; !ok {
						c.warnf("a connection from %q points at %q, which is not a node in the export; ignored", from, e.Node)
						continue
					}
					if _, ok := c.byName[from]; !ok {
						continue
					}
					if k != "main" {
						c.aiInto[e.Node] = append(c.aiInto[e.Node], from)
						continue
					}
					c.parents[e.Node] = append(c.parents[e.Node], edge{from: from, guard: c.branchGuard(from, outIdx)})
				}
			}
		}
	}

	// 3. topological order over the step nodes (document order breaks ties)
	var order []string
	done := map[string]bool{}
	resolved := map[string][]edge{}
	var stepNames []string
	for i := range c.doc.Nodes {
		n := &c.doc.Nodes[i]
		if c.byName[n.Name] == n && c.kind[n.Name] == "step" {
			stepNames = append(stepNames, n.Name)
			resolved[n.Name] = c.resolveParents(n.Name, map[string]bool{})
		}
	}
	for len(order) < len(stepNames) {
		progressed := false
		for _, nm := range stepNames {
			if done[nm] {
				continue
			}
			ready := true
			for _, e := range resolved[nm] {
				if !done[e.from] && e.from != nm {
					ready = false
					break
				}
			}
			if ready {
				done[nm] = true
				order = append(order, nm)
				progressed = true
				break
			}
		}
		if !progressed {
			// a loop in the n8n graph: place the first remaining node and cut its back edges
			for _, nm := range stepNames {
				if !done[nm] {
					c.warnf("node %q is part of a loop in the n8n workflow; WFNexus steps run once in order, so the loop-back connection was cut. Use a step loop (`until:`) if the repeat matters", nm)
					done[nm] = true
					order = append(order, nm)
					break
				}
			}
		}
	}

	// 4. write the steps
	out := &outDoc{
		Name:        name,
		Description: fmt.Sprintf("Imported from n8n workflow %q. Review each step before running it: see the import warnings.", oneLine(orDefault(c.doc.Name, "(unnamed)"))),
		On:          on,
		InputSchema: map[string]any{"type": "object"},
	}
	placed := map[string]bool{}
	pos := map[string]int{} // step id -> position, so `needs` reads in step order
	for _, nm := range order {
		n := c.byName[nm]
		st := &outStep{ID: c.stepID[nm], Name: oneLine(nm)}
		seenNeed := map[string]bool{}
		var guards []outGuard
		var parentIDs []string
		for _, e := range resolved[nm] {
			if !placed[e.from] {
				continue // a cut loop edge, or a self reference
			}
			pid := c.stepID[e.from]
			if !seenNeed[pid] {
				seenNeed[pid] = true
				parentIDs = append(parentIDs, pid)
			}
			if e.guard != nil {
				dup := false
				for _, g := range guards {
					if g == *e.guard {
						dup = true
					}
				}
				if !dup {
					guards = append(guards, *e.guard)
				}
			}
		}
		sort.SliceStable(parentIDs, func(a, b int) bool { return pos[parentIDs[a]] < pos[parentIDs[b]] })
		st.Needs = parentIDs
		// A node fed by several branches of one decision runs for any of them;
		// `when` guards are ANDed, so only an unambiguous single guard is carried.
		if len(guards) == 1 {
			st.When = guards
		} else if len(guards) > 1 {
			c.warnf("step %q is reached from several n8n branches; `when` cannot express \"either branch\", so it runs unconditionally. Review it", st.ID)
		}
		c.fill(n, st, parentIDs)
		c.steps[nm] = st
		placed[nm] = true
		pos[st.ID] = len(out.Steps)
		out.Steps = append(out.Steps, st)
	}
	if len(out.Steps) == 0 {
		c.warnf("the n8n workflow has no node that does work (only triggers, notes or disabled nodes); a placeholder step was written")
		out.Steps = append(out.Steps, &outStep{
			ID: "placeholder", Name: "Placeholder",
			Prompt:       "This workflow was imported from an n8n workflow that had no working nodes. Say so in `output`.",
			OutputSchema: textSchema(),
		})
	}
	return out
}

// resolveParents walks back through skipped nodes to the steps that really precede a node.
func (c *conv) resolveParents(name string, seen map[string]bool) []edge {
	var out []edge
	if seen[name] {
		return nil
	}
	seen[name] = true
	for _, e := range c.parents[name] {
		switch c.kind[e.from] {
		case "step":
			out = append(out, e)
		case "skip":
			for _, up := range c.resolveParents(e.from, seen) {
				if up.guard == nil {
					up.guard = e.guard
				}
				out = append(out, up)
			}
		}
	}
	return out
}

// branchGuard is the `when` an if/filter/switch output puts on what follows it.
func (c *conv) branchGuard(from string, outIdx int) *outGuard {
	n := c.byName[from]
	if n == nil || c.kind[from] != "step" {
		return nil
	}
	id := c.stepID[from]
	switch shortType(n.Type) {
	case "if":
		return &outGuard{Path: id + ".result", Equals: outIdx == 0}
	case "filter":
		return &outGuard{Path: id + ".result", Equals: true}
	case "switch":
		return &outGuard{Path: id + ".branch", Equals: strconv.Itoa(outIdx)}
	}
	return nil
}

func (c *conv) trigger(n *n8nNode, t, wfName string, on map[string]any, schedules *[]any) {
	switch t {
	case "manualtrigger", "start", "executeworkflowtrigger":
		// workflow_dispatch already covers it
	case "scheduletrigger", "cron", "interval":
		exprs, problems := scheduleCrons(n, t)
		for _, e := range exprs {
			if err := workflow.ValidateCron(e); err != nil {
				c.warnf("trigger %q: the schedule %q is not a cron WFNexus accepts (%v); add `on.schedule` by hand", n.Name, e, err)
				continue
			}
			*schedules = append(*schedules, map[string]any{"cron": e})
		}
		for _, p := range problems {
			if strings.Contains(p, "was dropped") {
				c.warnf("trigger %q: %s", n.Name, p)
				continue
			}
			c.warnf("trigger %q: %s; add `on.schedule` by hand", n.Name, p)
		}
		if len(exprs) > 0 {
			c.warnf("trigger %q: the schedule was carried as cron in UTC; n8n runs schedules in the workflow's timezone (%v), so shift the hours if that is not UTC", n.Name, paramOr(c.doc.Settings, "timezone", "the instance default"))
		}
	case "webhook", "formtrigger", "chattrigger":
		on["repository_dispatch"] = map[string]any{"types": []any{wfName}}
		c.warnf("trigger %q (%s, path %v) has no listening URL in WFNexus: the workflow accepts an authenticated dispatch instead (`on.repository_dispatch`, event type %q). Point the caller at the WFNexus API, and read the payload from the run input; the n8n webhook path, method and response mode were not carried", n.Name, t, paramOr(n.Parameters, "path", "?"), wfName)
	default:
		c.warnf("trigger %q (type %s) has no direct equivalent; the workflow starts by hand or by API (`workflow_dispatch`). Add `on.schedule` or `on.repository_dispatch` to start it another way", n.Name, n.Type)
	}
}

func (c *conv) credentials(n *n8nNode) {
	if len(n.Credentials) == 0 || c.kind[n.Name] == "skip" && n.Disabled {
		return
	}
	keys := make([]string, 0, len(n.Credentials))
	for k := range n.Credentials {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		label := ""
		if m, ok := n.Credentials[k].(map[string]any); ok {
			label, _ = m["name"].(string)
		}
		env := strings.ToUpper(slug(k, "_"))
		c.warnf("node %q used the n8n credential %s (%q). Credentials are not part of an n8n export and are never written to a workflow file: provide the secret to the step as an environment variable (for example %s) or connect the service in WFNexus", n.Name, k, label, env)
	}
}

// fill writes the body of one step from its n8n node.
func (c *conv) fill(n *n8nNode, st *outStep, parents []string) {
	t := shortType(n.Type)
	p := n.Parameters
	switch {
	case t == "httprequest":
		c.httpStep(n, st, parents)
	case t == "executecommand":
		cmd, _ := p["command"].(string)
		sh := &shellText{c: c, node: n.Name, parents: parents}
		body := sh.raw(cmd)
		if strings.TrimSpace(body) == "" {
			c.placeholder(n, st, parents, "it has no command")
			return
		}
		st.Run = sh.wrap(body)
		st.RequiresApproval = true
		c.warnf("node %q runs a shell command; it is approval-gated because the importer cannot tell whether it reaches outside the workspace. Remove `requires_approval` if it only reads", n.Name)
	case t == "code" || t == "function" || t == "functionitem":
		c.codeStep(n, st, parents)
	case t == "if" || t == "filter":
		st.Prompt = c.promptText(n, "Decide one condition. This step replaces the n8n "+t+" node "+strconv.Quote(n.Name)+".\n\nThe condition, as n8n stored it:\n"+indent(compact(conditionParams(p), 1500))+"\n\nEvaluate it against the data below and submit `result`: true when the condition holds, false when it does not. Do nothing else.", parents)
		st.OutputSchema = map[string]any{
			"type": "object", "additionalProperties": false, "required": []any{"result"},
			"properties": map[string]any{"result": map[string]any{"type": "boolean", "description": "true when the condition holds"}},
		}
		c.warnf("node %q (%s) became an agent step that evaluates the condition and submits `result`; the steps after it carry `when` on %s.result. For a cheap exact check, replace it with a `run:` step and route on its exit code", n.Name, t, st.ID)
	case t == "switch":
		st.Prompt = c.promptText(n, "Pick one branch. This step replaces the n8n switch node "+strconv.Quote(n.Name)+".\n\nThe rules, as n8n stored them (outputs are numbered from 0 in rule order):\n"+indent(compact(p, 2000))+"\n\nEvaluate them against the data below and submit `branch`: the number of the first matching output, as a string. Do nothing else.", parents)
		st.OutputSchema = map[string]any{
			"type": "object", "additionalProperties": false, "required": []any{"branch"},
			"properties": map[string]any{"branch": map[string]any{"type": "string", "description": "the number of the matching output, from 0"}},
		}
		c.warnf("node %q (switch) became an agent step that picks a branch and submits `branch`; the steps after it carry `when` on %s.branch. Review the rules", n.Name, st.ID)
	case isAI(n.Type):
		c.aiStep(n, st, parents)
	default:
		c.placeholder(n, st, parents, "")
	}
}

func (c *conv) httpStep(n *n8nNode, st *outStep, parents []string) {
	p := n.Parameters
	sh := &shellText{c: c, node: n.Name, parents: parents}
	method := strings.ToUpper(firstString(p, "method", "requestMethod"))
	if method == "" {
		method = "GET"
	}
	if !regexp.MustCompile(`^[A-Z]+$`).MatchString(method) {
		c.warnf("node %q: the HTTP method %q is an expression; GET was written, review it", n.Name, method)
		method = "GET"
	}
	url, _ := p["url"].(string)
	if strings.TrimSpace(url) == "" {
		c.placeholder(n, st, parents, "it has no URL")
		return
	}
	args := []string{"curl", "--fail-with-body", "--silent", "--show-error", "--location", "-X", method}
	var lines []string
	for _, kv := range pairs(p, "headerParameters", "headerParametersUi") {
		val := kv[1]
		if secretName(kv[0]) {
			env := "N8N_HEADER_" + strings.ToUpper(slug(kv[0], "_"))
			c.warnf("node %q: the value of header %q was not copied (secrets stay out of workflow files); the step reads it from the environment variable %s", n.Name, kv[0], env)
			lines = append(lines, fmt.Sprintf(`  -H "%s: ${%s}"`, dq(kv[0]), env))
			continue
		}
		lines = append(lines, fmt.Sprintf(`  -H "%s: %s"`, dq(kv[0]), sh.dq(val)))
	}
	q := pairs(p, "queryParameters", "queryParametersUi")
	if len(q) > 0 {
		args = append(args, "--get")
		if method != "GET" {
			c.warnf("node %q: query parameters on a %s request were written with curl --get/--data-urlencode, which only suits GET; move them into the URL", n.Name, method)
		}
		for _, kv := range q {
			if secretName(kv[0]) {
				env := "N8N_QUERY_" + strings.ToUpper(slug(kv[0], "_"))
				c.warnf("node %q: the value of query parameter %q was not copied (secrets stay out of workflow files); the step reads it from the environment variable %s", n.Name, kv[0], env)
				lines = append(lines, fmt.Sprintf(`  --data-urlencode "%s=${%s}"`, dq(kv[0]), env))
				continue
			}
			lines = append(lines, fmt.Sprintf(`  --data-urlencode "%s=%s"`, dq(kv[0]), sh.dq(kv[1])))
		}
	}
	// body
	hasBody := p["sendBody"] == true || p["jsonParameters"] == true || p["bodyParametersJson"] != nil || p["bodyParametersUi"] != nil
	if hasBody && len(q) == 0 {
		body := ""
		switch {
		case isString(p["jsonBody"]):
			body = p["jsonBody"].(string)
		case isString(p["bodyParametersJson"]):
			body = p["bodyParametersJson"].(string)
		case isString(p["body"]):
			body = p["body"].(string)
		default:
			bp := pairs(p, "bodyParameters", "bodyParametersUi")
			if len(bp) > 0 {
				// name/value pairs: build the JSON object in the shell text, values as strings
				parts := make([]string, 0, len(bp))
				exprBody := false
				for _, kv := range bp {
					if strings.HasPrefix(kv[1], "=") {
						exprBody = true
					}
					k, _ := json.Marshal(kv[0])
					v, _ := json.Marshal(strings.TrimPrefix(kv[1], "="))
					parts = append(parts, string(k)+": "+string(v))
				}
				body = "{" + strings.Join(parts, ", ") + "}"
				if exprBody {
					body = "=" + body
					c.warnf("node %q: body fields hold n8n expressions; they were substituted as text inside a JSON string, so a value with quotes or newlines breaks the JSON. Review the body", n.Name)
				}
			}
		}
		if obj, ok := p["jsonBody"].(map[string]any); ok {
			b, _ := json.Marshal(obj)
			body = string(b)
		}
		if strings.TrimSpace(body) != "" {
			ct := false
			for _, kv := range pairs(p, "headerParameters", "headerParametersUi") {
				if strings.EqualFold(kv[0], "content-type") {
					ct = true
				}
			}
			if !ct {
				lines = append(lines, `  -H "Content-Type: application/json"`)
			}
			lines = append(lines, fmt.Sprintf(`  --data "%s"`, sh.dq(body)))
		} else {
			c.warnf("node %q: the request body (%v) could not be carried; add it to the curl command", n.Name, paramOr(p, "contentType", "unknown form"))
		}
	} else if hasBody {
		c.warnf("node %q: the request has both query parameters and a body; only the query parameters were written, add the body by hand", n.Name)
	}
	if a := firstString(p, "authentication"); a != "" && a != "none" {
		c.warnf("node %q: n8n authenticated this request with %q; add the header yourself from an environment variable, for example -H \"Authorization: Bearer ${API_TOKEN}\"", n.Name, a)
	}
	cmd := strings.Join(args, " ")
	for _, l := range lines {
		cmd += " \\\n" + l
	}
	cmd += " \\\n" + fmt.Sprintf(`  "%s"`, sh.dq(url))
	st.Run = sh.wrap(cmd)
	c.isRun[n.Name] = true
	if method != "GET" && method != "HEAD" && method != "OPTIONS" {
		st.RequiresApproval = true
	}
}

func (c *conv) codeStep(n *n8nNode, st *outStep, parents []string) {
	p := n.Parameters
	lang := firstString(p, "language")
	code := firstString(p, "jsCode", "functionCode")
	if lang == "python" || lang == "pythonNative" {
		code = firstString(p, "pythonCode")
	}
	if strings.TrimSpace(code) == "" {
		c.placeholder(n, st, parents, "it has no code")
		return
	}
	file, interp := "n8n_"+st.ID+".js", "node"
	if strings.HasPrefix(lang, "python") {
		file, interp = "n8n_"+st.ID+".py", "python3"
	}
	script := ""
	if len(parents) == 1 {
		script += fmt.Sprintf("export N8N_INPUT=\"{{ .Steps.%s }}\"\n", parents[0])
	}
	script += "cat > " + file + " <<'N8N_CODE_EOF'\n" + strings.TrimRight(code, "\n") + "\nN8N_CODE_EOF\n" + interp + " " + file
	if !strings.Contains(code, "N8N_CODE_EOF") && workflow.CheckRunText(script, "") == nil {
		st.Run = script
		c.isRun[n.Name] = true
		c.warnf("node %q (code) runs as a plain %s script: n8n's runtime ($input, $json, items, the returned items) does not exist there. The previous step's output is in the environment variable N8N_INPUT (JSON) when there is exactly one; print the result to stdout and adapt the script", n.Name, interp)
		return
	}
	st.Prompt = c.promptText(n, "This step replaces the n8n code node "+strconv.Quote(n.Name)+". Apply the logic of this code to the data below and submit the result as `output` (JSON as text when it is structured). Do not run the code; follow what it does.\n\n"+indent(code), parents)
	st.OutputSchema = textSchema()
	c.warnf("node %q (code) could not be written as a safe `run:` step, so an agent step carries the code as a description; review the step, or move the code into a script file beside the workflow", n.Name)
}

func (c *conv) aiStep(n *n8nNode, st *outStep, parents []string) {
	p := n.Parameters
	var system, user []string
	if opt, ok := p["options"].(map[string]any); ok {
		if s, ok := opt["systemMessage"].(string); ok && strings.TrimSpace(s) != "" {
			system = append(system, s)
		}
	}
	for _, k := range []string{"text", "prompt"} {
		if s, ok := p[k].(string); ok && strings.TrimSpace(s) != "" {
			user = append(user, s)
		}
	}
	if m, ok := p["messages"].(map[string]any); ok {
		for _, key := range []string{"values", "messageValues"} {
			list, _ := m[key].([]any)
			for _, item := range list {
				im, _ := item.(map[string]any)
				txt := firstString(im, "content", "message")
				if strings.TrimSpace(txt) == "" {
					continue
				}
				role := strings.ToLower(firstString(im, "role", "type"))
				if strings.Contains(role, "system") {
					system = append(system, txt)
				} else {
					user = append(user, txt)
				}
			}
		}
	}
	var b strings.Builder
	if len(system) > 0 {
		b.WriteString(strings.Join(system, "\n\n") + "\n\n")
	}
	if len(user) > 0 {
		b.WriteString(strings.Join(user, "\n\n"))
	} else {
		b.WriteString("Do the task of the n8n node " + strconv.Quote(n.Name) + " (" + n.Type + ") with the data below.")
		c.warnf("node %q (%s) has no prompt text in the export; a generic prompt was written, replace it", n.Name, n.Type)
	}
	b.WriteString("\n\nSubmit your answer as `output`.")
	st.Prompt = c.promptText(n, b.String(), parents)
	st.OutputSchema = textSchema()
	subs := append([]string(nil), c.aiInto[n.Name]...)
	sort.Strings(subs)
	for _, s := range subs {
		sub := c.byName[s]
		if sub == nil {
			continue
		}
		st2 := shortType(sub.Type)
		switch {
		case strings.HasPrefix(st2, "lm") || strings.Contains(st2, "model"):
			c.warnf("node %q: the n8n model node %q (%s, model %v) was not carried; the step uses the WFNexus default model. Set `model:` on the step to choose one", n.Name, s, sub.Type, modelName(sub.Parameters))
		case strings.Contains(st2, "memory"):
			c.warnf("node %q: the n8n memory node %q (%s) was not carried; the step starts without conversation memory", n.Name, s, sub.Type)
		default:
			c.warnf("node %q: the attached n8n node %q (%s) was not carried; the step has no tools. List the skills, tools or MCP servers it needs on the step", n.Name, s, sub.Type)
		}
	}
	if len(subs) == 0 && p["model"] != nil {
		c.warnf("node %q: the n8n model setting (%v) was not carried; the step uses the WFNexus default model", n.Name, modelName(p))
	}
}

// placeholder writes an agent step that says what the n8n node did.
func (c *conv) placeholder(n *n8nNode, st *outStep, parents []string, why string) {
	st.Run = ""
	delete(c.isRun, n.Name)
	text := "This step stands in for the n8n node " + strconv.Quote(n.Name) + " (type " + n.Type + "), which has no direct WFNexus equivalent yet. It has no tools: describe in `output` exactly what the node would have done with the data below, so a person can do it or wire the step up.\n\nThe node's parameters, as n8n stored them:\n" + indent(compact(redact(n.Parameters), 3000))
	st.Prompt = c.promptText(n, text, parents)
	st.OutputSchema = textSchema()
	if outward(n) {
		st.RequiresApproval = true
	}
	if why != "" {
		c.warnf("node %q (type %s) could not be converted (%s); a placeholder agent step was written, review the step", n.Name, n.Type, why)
		return
	}
	c.warnf("node %q (type %s) has no direct equivalent; review the step: it is a placeholder agent step that describes the node and does not perform it", n.Name, n.Type)
}

// promptText finishes a prompt: n8n expressions become readable notes, no `{{`
// survives (a prompt is a Go template), and the earlier steps' output is attached.
func (c *conv) promptText(n *n8nNode, text string, parents []string) string {
	text = exprRe.ReplaceAllStringFunc(text, func(m string) string {
		e := strings.TrimSpace(exprRe.FindStringSubmatch(m)[1])
		c.warnf("node %q: the n8n expression %s was left in the prompt as a note; the earlier steps' output is attached to the prompt instead", n.Name, braces(e))
		return "[n8n expression: " + e + "]"
	})
	text = noTemplate(text)
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		lines = append(lines, strings.TrimRight(strings.TrimPrefix(l, "="), " \t\r"))
	}
	text = strings.TrimSpace(strings.Join(lines, "\n"))
	if len(parents) > 0 {
		text += "\n\nData from the earlier steps:"
		for _, pid := range parents {
			text += "\n" + pid + ": {{ .Steps." + pid + " }}"
		}
	}
	return text + "\n"
}

// --- shell text ---------------------------------------------------------------

// shellText builds the text of one `run:` step. It never lets an n8n
// expression through: the loader refuses anything but a plain value reference.
type shellText struct {
	c       *conv
	node    string
	parents []string
	prev    bool     // the step reads the previous step's stdout
	todo    []string // placeholder variables the user must set
}

var exprRe = regexp.MustCompile(`(?s)\{\{(.*?)\}\}`)
var jsonPath = regexp.MustCompile(`^\$json((?:\.[A-Za-z_][A-Za-z0-9_]*)+)$`)
var envPath = regexp.MustCompile(`^\$env\.([A-Za-z_][A-Za-z0-9_]*)$`)

// dq renders an n8n value as the INSIDE of a double-quoted shell string.
func (s *shellText) dq(v string) string {
	if !strings.HasPrefix(v, "=") {
		return dq(noTemplate(v))
	}
	v = v[1:]
	var b strings.Builder
	last := 0
	for _, loc := range exprRe.FindAllStringSubmatchIndex(v, -1) {
		b.WriteString(dq(v[last:loc[0]]))
		b.WriteString(s.expr(strings.TrimSpace(v[loc[2]:loc[3]])))
		last = loc[1]
	}
	b.WriteString(dq(noTemplate(v[last:])))
	return b.String()
}

// raw renders a whole command: literal text stays shell, expressions are replaced.
func (s *shellText) raw(v string) string {
	if !strings.HasPrefix(v, "=") {
		return noTemplate(v)
	}
	v = v[1:]
	var b strings.Builder
	last := 0
	for _, loc := range exprRe.FindAllStringSubmatchIndex(v, -1) {
		b.WriteString(v[last:loc[0]])
		b.WriteString(`"` + s.expr(strings.TrimSpace(v[loc[2]:loc[3]])) + `"`)
		last = loc[1]
	}
	b.WriteString(noTemplate(v[last:]))
	return b.String()
}

func (s *shellText) expr(e string) string {
	if m := envPath.FindStringSubmatch(e); m != nil {
		return "${" + m[1] + "}"
	}
	if m := jsonPath.FindStringSubmatch(e); m != nil && len(s.parents) == 1 && s.parentIsRun() {
		s.prev = true
		s.c.warnf("node %q: the n8n expression %s was translated to a jq read of the previous step's stdout (%s); that is right only when that step prints JSON, and it needs jq on the runner", s.node, braces(e), m[1])
		return `$(printf '%s' "$prev" | jq -r '` + m[1] + `')`
	}
	s.c.exprN++
	name := "N8N_EXPR_" + strconv.Itoa(s.c.exprN)
	s.todo = append(s.todo, name)
	s.c.warnf("node %q: the n8n expression %s could not be translated; the command reads the shell variable %s instead, and stops until you set it or rewrite the command", s.node, braces(e), name)
	return "${" + name + "}"
}

func (s *shellText) parentIsRun() bool {
	for nm, id := range s.c.stepID {
		if id == s.parents[0] {
			return s.c.isRun[nm]
		}
	}
	return false
}

func (s *shellText) wrap(cmd string) string {
	var pre []string
	if s.prev {
		pre = append(pre, fmt.Sprintf(`prev="{{ .Steps.%s.stdout }}"`, s.parents[0]))
	}
	for _, v := range s.todo {
		pre = append(pre, fmt.Sprintf(`: "${%s:?%s stands for an n8n expression the importer could not translate, see the import warnings}"`, v, v))
	}
	if len(pre) > 0 {
		return strings.Join(pre, "\n") + "\n" + cmd
	}
	return cmd
}

// dq escapes text for the inside of a double-quoted shell string.
func dq(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(s)
}

// noTemplate makes sure no template action survives in text the loader parses.
func noTemplate(s string) string {
	return strings.NewReplacer("{{", "{ {", "}}", "} }").Replace(s)
}

func braces(e string) string { return "{ { " + e + " } }" }

// --- finish: marshal, then prove it loads --------------------------------------

func (c *conv) finish(out *outDoc) ([]byte, error) {
	// each run step must pass the loader's shell checks; one that does not is degraded
	for i, st := range out.Steps {
		if st.Run == "" {
			continue
		}
		if err := workflow.CheckRunText(st.Run, ""); err != nil {
			c.degrade(out.Steps[i], fmt.Sprintf("its command did not pass the loader's shell checks: %v", err))
		}
	}
	raw, err := marshal(out)
	if err != nil {
		return nil, fmt.Errorf("n8nimport: %w", err)
	}
	if err := check(raw); err == nil {
		return raw, nil
	}
	// Something still does not load: find the steps at fault one by one.
	for i := range out.Steps {
		if err := check(raw); err == nil {
			break
		}
		probe := *out
		probe.Steps = nil
		for j, st := range out.Steps {
			cp := *st
			if j != i {
				cp.Run, cp.When = "", nil
				cp.Prompt, cp.OutputSchema = "placeholder\n", textSchema()
			}
			probe.Steps = append(probe.Steps, &cp)
		}
		praw, _ := marshal(&probe)
		if perr := check(praw); perr != nil {
			c.degrade(out.Steps[i], fmt.Sprintf("the loader refused it: %v", perr))
			out.Steps[i].When = nil
			if raw, err = marshal(out); err != nil {
				return nil, fmt.Errorf("n8nimport: %w", err)
			}
		}
	}
	if err := check(raw); err != nil {
		return nil, fmt.Errorf("n8nimport: the converted workflow does not load, which is a bug in the importer: %w", err)
	}
	return raw, nil
}

func (c *conv) degrade(st *outStep, why string) {
	was := st.Run
	if was == "" {
		was = st.Prompt
	}
	st.Run = ""
	st.Prompt = "This step stands in for the n8n node " + strconv.Quote(st.Name) + ". The importer could not write it in a form WFNexus loads. It has no tools: describe in `output` what the step below was meant to do, so a person can rewrite it.\n\n" + indent(noTemplate(was)) + "\n"
	st.OutputSchema = textSchema()
	st.RequiresApproval = true
	c.warnf("step %q was replaced by a placeholder agent step because %s; review the step", st.ID, noTemplate(why))
}

func marshal(out *outDoc) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

// check runs the document through the real loader: strict decode, then the
// same validation and round trip a saved workflow gets.
func check(raw []byte) error {
	d, err := workflow.ParseYAML(raw)
	if err != nil {
		return err
	}
	return workflow.Check(d, nil)
}

// --- small helpers --------------------------------------------------------------

func textSchema() map[string]any {
	return map[string]any{
		"type": "object", "required": []any{"output"},
		"properties": map[string]any{"output": map[string]any{"type": "string", "description": "the result of this step"}},
	}
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s, sep string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), sep), sep)
}

// shortType is the node type without its package: "n8n-nodes-base.httpRequest" -> "httprequest".
func shortType(t string) string {
	if i := strings.LastIndex(t, "."); i >= 0 {
		t = t[i+1:]
	}
	return strings.ToLower(t)
}

func isTrigger(t string) bool {
	switch t {
	case "start", "cron", "interval", "webhook":
		return true
	}
	return strings.HasSuffix(t, "trigger")
}

func isAI(full string) bool {
	t := shortType(full)
	return strings.Contains(full, "langchain") || t == "openai" || strings.HasPrefix(t, "chain") || t == "agent"
}

// isAISub: langchain nodes that only plug into an agent/chain (model, memory, tool, parser...).
func isAISub(t string) bool {
	for _, p := range []string{"lmchat", "lmopenai", "lmollama", "lmcohere", "memory", "tool", "outputparser", "embeddings", "vectorstore", "textsplitter", "documentdefaultdataloader", "retriever"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return strings.HasPrefix(t, "lm")
}

var outwardWords = []string{"slack", "gmail", "email", "mail", "telegram", "discord", "github", "gitlab", "bitbucket", "twilio", "sms", "whatsapp", "twitter", "linkedin", "facebook", "mattermost", "teams", "notion", "airtable", "sheets", "drive", "hubspot", "salesforce", "jira", "trello", "asana", "linear", "postgres", "mysql", "mongo", "redis", "s3", "ftp", "ssh", "webhook", "respond", "calendar", "stripe", "shopify", "zendesk", "pagerduty", "matrix", "pushover", "sql", "supabase", "clickup", "todoist", "dropbox", "outlook", "onedrive", "kafka", "rabbitmq", "mqtt", "aws", "graphql", "executeworkflow", "writebinaryfile", "readwritefile"}

var inwardTypes = map[string]bool{"rssfeedread": true, "datetime": true, "crypto": true, "html": true, "htmlextract": true, "xml": true, "markdown": true, "itemlists": true, "splitinbatches": true, "splitout": true, "aggregate": true, "sort": true, "limit": true, "removeduplicates": true, "wait": true, "comparedatasets": true, "summarize": true, "renamekeys": true, "extractfromfile": true, "converttofile": true, "stopanderror": true}

// outward reports whether a node may act outside the run. Unknown nodes are
// treated as outward: a missing gate is the costly mistake, an extra one is a click.
func outward(n *n8nNode) bool {
	t := shortType(n.Type)
	if inwardTypes[t] {
		return false
	}
	for _, w := range outwardWords {
		if strings.Contains(t, w) {
			return true
		}
	}
	return true
}

var secretish = regexp.MustCompile(`(?i)(authorization|api[-_]?key|token|secret|password|passwd|cookie|credential|private[-_]?key|access[-_]?key|bearer)`)

func secretName(k string) bool { return secretish.MatchString(k) }

// redact removes values under secret-looking keys before parameters are shown in a prompt.
func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			if secretName(k) {
				if _, isStr := val.(string); isStr {
					out[k] = "[not copied: secret]"
					continue
				}
			}
			out[k] = redact(val)
		}
		// n8n name/value rows: {name: "Authorization", value: "..."}
		if nm, ok := t["name"].(string); ok && secretName(nm) {
			if _, has := t["value"]; has {
				out["value"] = "[not copied: secret]"
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = redact(t[i])
		}
		return out
	}
	return v
}

// compact renders parameters as indented JSON (sorted keys), cut at max bytes.
func compact(v any, max int) string {
	if v == nil {
		return "{}"
	}
	b, err := json.MarshalIndent(redact(v), "", "  ")
	if err != nil {
		return "{}"
	}
	s := string(b)
	if len(s) > max {
		s = s[:max] + "\n… (cut)"
	}
	return s
}

func conditionParams(p map[string]any) any {
	if c, ok := p["conditions"]; ok {
		out := map[string]any{"conditions": c}
		if cb, ok := p["combineOperation"]; ok {
			out["combineOperation"] = cb
		}
		return out
	}
	return p
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("    "+l, " \t\r")
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string) string { return noTemplate(strings.Join(strings.Fields(s), " ")) }

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}

func isString(v any) bool { _, ok := v.(string); return ok }

func firstString(p map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := p[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func paramOr(p map[string]any, key string, d any) any {
	if v, ok := p[key]; ok && v != nil && v != "" {
		return v
	}
	return d
}

func modelName(p map[string]any) any {
	switch m := p["model"].(type) {
	case string:
		return m
	case map[string]any:
		if v, ok := m["value"]; ok {
			return v
		}
	}
	return "unspecified"
}

// pairs reads n8n's name/value lists: {parameters:[{name,value}]} (v3+) or {parameter:[...]} (v1).
func pairs(p map[string]any, keys ...string) [][2]string {
	var out [][2]string
	for _, k := range keys {
		m, _ := p[k].(map[string]any)
		for _, lk := range []string{"parameters", "parameter"} {
			list, _ := m[lk].([]any)
			for _, item := range list {
				im, _ := item.(map[string]any)
				name, _ := im["name"].(string)
				if name == "" {
					continue
				}
				val := ""
				switch v := im["value"].(type) {
				case string:
					val = v
				case nil:
				default:
					b, _ := json.Marshal(v)
					val = string(b)
				}
				out = append(out, [2]string{name, val})
			}
		}
	}
	return out
}

// scheduleCrons turns an n8n schedule into five-field cron expressions.
func scheduleCrons(n *n8nNode, t string) (exprs []string, problems []string) {
	p := n.Parameters
	num := func(m map[string]any, k string, d int) int {
		switch v := m[k].(type) {
		case float64:
			return int(v)
		case string:
			if i, err := strconv.Atoi(v); err == nil {
				return i
			}
		}
		return d
	}
	custom := func(e string) {
		f := strings.Fields(e)
		if len(f) == 6 {
			problems = append(problems, fmt.Sprintf("the cron %q has a seconds field, which was dropped (the schedule is %q)", e, strings.Join(f[1:], " ")))
			f = f[1:]
			exprs = append(exprs, strings.Join(f, " "))
			return
		}
		if len(f) != 5 || strings.Contains(e, "{{") {
			problems = append(problems, fmt.Sprintf("the cron %q is not a five-field expression", noTemplate(e)))
			return
		}
		exprs = append(exprs, strings.Join(f, " "))
	}
	switch t {
	case "scheduletrigger":
		rule, _ := p["rule"].(map[string]any)
		list, _ := rule["interval"].([]any)
		if len(list) == 0 {
			// n8n's default rule: every day at midnight
			exprs = append(exprs, "0 0 * * *")
			return
		}
		for _, item := range list {
			m, _ := item.(map[string]any)
			field, _ := m["field"].(string)
			if field == "" {
				field = "days"
			}
			h, mi := num(m, "triggerAtHour", 0), num(m, "triggerAtMinute", 0)
			switch field {
			case "cronExpression":
				e, _ := m["expression"].(string)
				custom(e)
			case "minutes":
				k := num(m, "minutesInterval", 5)
				if k < 1 || k > 59 {
					problems = append(problems, fmt.Sprintf("an interval of %d minutes is not a cron", k))
				} else if k == 1 {
					exprs = append(exprs, "* * * * *")
				} else {
					exprs = append(exprs, fmt.Sprintf("*/%d * * * *", k))
				}
			case "hours":
				k := num(m, "hoursInterval", 1)
				if k < 1 || k > 23 {
					problems = append(problems, fmt.Sprintf("an interval of %d hours is not a cron", k))
				} else if k == 1 {
					exprs = append(exprs, fmt.Sprintf("%d * * * *", mi))
				} else {
					exprs = append(exprs, fmt.Sprintf("%d */%d * * *", mi, k))
				}
			case "days":
				k := num(m, "daysInterval", 1)
				if k == 1 {
					exprs = append(exprs, fmt.Sprintf("%d %d * * *", mi, h))
				} else {
					problems = append(problems, fmt.Sprintf("\"every %d days\" has no exact cron", k))
				}
			case "weeks":
				if k := num(m, "weeksInterval", 1); k != 1 {
					problems = append(problems, fmt.Sprintf("\"every %d weeks\" has no exact cron", k))
					continue
				}
				var days []string
				dl, _ := m["triggerAtDay"].([]any)
				for _, d := range dl {
					if f, ok := d.(float64); ok {
						days = append(days, strconv.Itoa(int(f)%7))
					}
				}
				if len(days) == 0 {
					days = []string{"0"}
				}
				exprs = append(exprs, fmt.Sprintf("%d %d * * %s", mi, h, strings.Join(days, ",")))
			case "months":
				if k := num(m, "monthsInterval", 1); k != 1 {
					problems = append(problems, fmt.Sprintf("\"every %d months\" has no exact cron", k))
					continue
				}
				exprs = append(exprs, fmt.Sprintf("%d %d %d * *", mi, h, num(m, "triggerAtDayOfMonth", 1)))
			default:
				problems = append(problems, fmt.Sprintf("the schedule unit %q (seconds or unknown) has no cron", field))
			}
		}
	case "cron":
		tt, _ := p["triggerTimes"].(map[string]any)
		list, _ := tt["item"].([]any)
		if len(list) == 0 {
			problems = append(problems, "the cron node has no trigger times")
		}
		for _, item := range list {
			m, _ := item.(map[string]any)
			mode, _ := m["mode"].(string)
			h, mi := num(m, "hour", 0), num(m, "minute", 0)
			switch mode {
			case "", "everyDay":
				exprs = append(exprs, fmt.Sprintf("%d %d * * *", mi, h))
			case "everyHour":
				exprs = append(exprs, fmt.Sprintf("%d * * * *", mi))
			case "everyWeek":
				exprs = append(exprs, fmt.Sprintf("%d %d * * %d", mi, h, num(m, "weekday", 1)%7))
			case "everyMonth":
				exprs = append(exprs, fmt.Sprintf("%d %d %d * *", mi, h, num(m, "dayOfMonth", 1)))
			case "everyMinute":
				exprs = append(exprs, "* * * * *")
			case "custom":
				e, _ := m["cronExpression"].(string)
				custom(e)
			default:
				problems = append(problems, fmt.Sprintf("the trigger mode %q has no cron", mode))
			}
		}
	default:
		problems = append(problems, "an n8n interval trigger has no exact cron")
	}
	return exprs, problems
}
