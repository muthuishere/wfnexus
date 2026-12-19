package n8nimport

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata/")

// convertFixture converts testdata/<name>.json, proves the result loads through
// the real loader, checks it is deterministic, and compares it with its golden file.
func convertFixture(t *testing.T, name string) (*Result, *workflow.Definition) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := Convert(raw, Options{})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	def := mustLoad(t, res)
	again, err := Convert(raw, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(res.YAML, again.YAML) || strings.Join(res.Warnings, "\n") != strings.Join(again.Warnings, "\n") {
		t.Fatalf("%s: two conversions of the same file differ", name)
	}
	got := string(res.YAML) + "\n# --- warnings ---\n"
	for _, w := range res.Warnings {
		got += "# " + w + "\n"
	}
	golden := filepath.Join("testdata", name+".golden.yaml")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("golden file: %v (run with -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s: output differs from %s (run with -update and review the diff)\n--- got ---\n%s", name, golden, got)
	}
	if res.Nodes == 0 || res.Steps != len(def.Steps) {
		t.Errorf("%s: Nodes=%d Steps=%d, loaded steps=%d", name, res.Nodes, res.Steps, len(def.Steps))
	}
	return res, def
}

// mustLoad runs the YAML through the real loader: strict decode, validation and
// the save round trip, exactly what the server does before it writes a workflow.
func mustLoad(t *testing.T, res *Result) *workflow.Definition {
	t.Helper()
	def, err := workflow.ParseYAML(res.YAML)
	if err != nil {
		t.Fatalf("the converted YAML does not parse: %v\n%s", err, res.YAML)
	}
	if err := workflow.Check(def, nil); err != nil {
		t.Fatalf("the converted YAML does not load: %v\n%s", err, res.YAML)
	}
	if def.Name != res.Name {
		t.Fatalf("name: definition %q, result %q", def.Name, res.Name)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, res.Name+".yaml"), res.YAML, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := workflow.LoadDir(dir, nil)
	if err != nil {
		t.Fatalf("LoadDir refuses the converted file: %v\n%s", err, res.YAML)
	}
	if loaded[res.Name] == nil {
		t.Fatalf("LoadDir did not load %q", res.Name)
	}
	return loaded[res.Name]
}

func step(t *testing.T, d *workflow.Definition, id string) workflow.Step {
	t.Helper()
	for _, s := range d.Steps {
		if s.ID == id {
			return s
		}
	}
	var ids []string
	for _, s := range d.Steps {
		ids = append(ids, s.ID)
	}
	t.Fatalf("no step %q; have %v", id, ids)
	return workflow.Step{}
}

func ids(d *workflow.Definition) string {
	var out []string
	for _, s := range d.Steps {
		out = append(out, s.ID)
	}
	return strings.Join(out, ",")
}

func wantWarning(t *testing.T, res *Result, parts ...string) {
	t.Helper()
	for _, w := range res.Warnings {
		ok := true
		for _, p := range parts {
			if !strings.Contains(w, p) {
				ok = false
			}
		}
		if ok {
			return
		}
	}
	t.Errorf("no warning containing %q; warnings:\n%s", parts, strings.Join(res.Warnings, "\n"))
}

func noLeak(t *testing.T, res *Result, secrets ...string) {
	t.Helper()
	all := string(res.YAML) + strings.Join(res.Warnings, "\n")
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Errorf("the secret %q leaked into the output", s)
		}
	}
}

func TestScheduleHTTPSlack(t *testing.T) {
	res, d := convertFixture(t, "schedule_http_slack")
	if res.Name != "daily-status-slack" {
		t.Errorf("name = %q", res.Name)
	}
	if !strings.Contains(d.Description, `Imported from n8n workflow "Daily Status -> Slack"`) {
		t.Errorf("description = %q", d.Description)
	}
	if len(d.On.Schedule) != 1 || d.On.Schedule[0].Cron != "30 9 * * *" {
		t.Errorf("schedule = %+v", d.On.Schedule)
	}
	if !d.On.Dispatch {
		t.Error("the workflow should still start by hand")
	}
	if got := ids(d); got != "fetch_status,post_to_slack" {
		t.Fatalf("steps = %s", got)
	}
	fetch, post := step(t, d, "fetch_status"), step(t, d, "post_to_slack")
	if fetch.Run == "" || !strings.Contains(fetch.Run, "curl") || !strings.Contains(fetch.Run, `"https://status.example.com/api/v2/summary.json"`) {
		t.Errorf("fetch run = %q", fetch.Run)
	}
	if fetch.RequiresApproval {
		t.Error("a GET does not need approval")
	}
	if !strings.Contains(fetch.Run, "${N8N_HEADER_AUTHORIZATION}") {
		t.Errorf("the Authorization header should come from the environment: %q", fetch.Run)
	}
	if len(post.Needs) != 1 || post.Needs[0] != "fetch_status" {
		t.Errorf("post needs = %v", post.Needs)
	}
	if !post.RequiresApproval {
		t.Error("the Slack step must be approval-gated")
	}
	noLeak(t, res, "SUPERSECRET123", "sk-live")
	wantWarning(t, res, "Post to Slack", "no direct equivalent")
	wantWarning(t, res, "slackApi", "Ops Slack bot")
	wantWarning(t, res, "Authorization", "not copied")
	wantWarning(t, res, "UTC", "Europe/Berlin")
	wantWarning(t, res, "$json.status.description")
}

func TestWebhookIfSetPost(t *testing.T) {
	res, d := convertFixture(t, "webhook_if_set_post")
	if got := ids(d); got != "load_order,is_large_order,notify_crm,log_small_order" {
		t.Fatalf("steps = %s", got)
	}
	if d.On.RepositoryDispatch == nil {
		t.Error("a webhook workflow should accept a dispatch")
	}
	wantWarning(t, res, "Webhook", "repository_dispatch")
	cond := step(t, d, "is_large_order")
	if cond.Prompt == "" || cond.OutputSchema == nil || len(cond.Needs) != 1 || cond.Needs[0] != "load_order" {
		t.Errorf("if step = %+v", cond)
	}
	crm := step(t, d, "notify_crm")
	if len(crm.Needs) != 1 || crm.Needs[0] != "is_large_order" {
		t.Errorf("the set node should be bridged: needs = %v", crm.Needs)
	}
	if len(crm.When) != 1 || crm.When[0].Path != "is_large_order.result" || crm.When[0].Equals != true {
		t.Errorf("true branch when = %+v", crm.When)
	}
	if !crm.RequiresApproval {
		t.Error("a POST must be approval-gated")
	}
	if !strings.Contains(crm.Run, "-X POST") || !strings.Contains(crm.Run, "--data") {
		t.Errorf("crm run = %q", crm.Run)
	}
	small := step(t, d, "log_small_order")
	if len(small.When) != 1 || small.When[0].Path != "is_large_order.result" || small.When[0].Equals != false {
		t.Errorf("false branch when = %+v", small.When)
	}
	if !strings.Contains(small.Run, `echo "small order" >> orders.log`) {
		t.Errorf("command = %q", small.Run)
	}
	for _, s := range d.Steps {
		if strings.Contains(s.Run, "$json") || strings.Contains(s.Run, "$node") {
			t.Errorf("step %s: an n8n expression reached the shell: %q", s.ID, s.Run)
		}
	}
	noLeak(t, res, "crm-key-DO-NOT-LEAK")
	wantWarning(t, res, "Shape payload", "dropped")
	wantWarning(t, res, "$json.body.orderId", "could not be translated")
	wantWarning(t, res, `$node["Webhook"].json.body.owner`)
	wantWarning(t, res, "X-Api-Key", "N8N_HEADER_X_API_KEY")
}

func TestAIAgentChain(t *testing.T) {
	res, d := convertFixture(t, "ai_agent_chain")
	if got := ids(d); got != "get_tickets,summarize,triage_agent" {
		t.Fatalf("steps = %s (model, memory and tool nodes must not become steps)", got)
	}
	sum, agent := step(t, d, "summarize"), step(t, d, "triage_agent")
	if !strings.Contains(sum.Prompt, "You are a terse support lead.") || !strings.Contains(sum.Prompt, "Summarize these tickets in five bullets") {
		t.Errorf("summarize prompt = %q", sum.Prompt)
	}
	if !strings.Contains(sum.Prompt, "{{ .Steps.get_tickets }}") {
		t.Errorf("the prompt should receive the earlier step: %q", sum.Prompt)
	}
	if strings.Contains(sum.Prompt, "$json.tickets }}") {
		t.Errorf("an n8n expression survived as a template: %q", sum.Prompt)
	}
	if !strings.Contains(agent.Prompt, "on-call triage agent") || !strings.Contains(agent.Prompt, "need an engineer today") {
		t.Errorf("agent prompt = %q", agent.Prompt)
	}
	if sum.OutputSchema == nil || agent.OutputSchema == nil || sum.Run != "" {
		t.Error("AI nodes become prompt steps with an output_schema")
	}
	if len(agent.Needs) != 1 || agent.Needs[0] != "summarize" {
		t.Errorf("agent needs = %v", agent.Needs)
	}
	wantWarning(t, res, "OpenAI Chat Model", "gpt-4o-mini")
	wantWarning(t, res, "Window Buffer Memory", "memory")
	wantWarning(t, res, "Calculator", "no tools")
	wantWarning(t, res, "openAiApi")
}

func TestCodeNodes(t *testing.T) {
	res, d := convertFixture(t, "code_node")
	if got := ids(d); got != "fetch_rows,total_amounts,template_code,py" {
		t.Fatalf("steps = %s", got)
	}
	total := step(t, d, "total_amounts")
	if !strings.Contains(total.Run, "<<'N8N_CODE_EOF'") || !strings.Contains(total.Run, "node n8n_total_amounts.js") ||
		!strings.Contains(total.Run, "console.log(`total: ${total} \"quoted\" $HOME`);") {
		t.Errorf("the code should be carried byte for byte in a quoted heredoc: %q", total.Run)
	}
	if !strings.Contains(total.Run, `export N8N_INPUT="{{ .Steps.fetch_rows }}"`) {
		t.Errorf("the code step should receive its input: %q", total.Run)
	}
	// code holding `{{` cannot sit in run text: it degrades to an agent step
	tpl := step(t, d, "template_code")
	if tpl.Run != "" || tpl.Prompt == "" || tpl.OutputSchema == nil {
		t.Errorf("template_code should be a prompt step: %+v", tpl)
	}
	py := step(t, d, "py")
	if !strings.Contains(py.Run, "python3 n8n_py.py") {
		t.Errorf("py run = %q", py.Run)
	}
	if strings.Join(py.Needs, ",") != "total_amounts,template_code" {
		t.Errorf("py needs = %v", py.Needs)
	}
	wantWarning(t, res, "Total amounts", "$input")
	wantWarning(t, res, "Template code", "could not be written as a safe `run:` step")
}

func TestUnknownNodes(t *testing.T) {
	res, d := convertFixture(t, "unknown_nodes")
	if got := ids(d); got != "read_feed,append_row,send_welcome_mail,route,page_sales,some_custom_thing" {
		t.Fatalf("steps = %s", got)
	}
	if step(t, d, "read_feed").RequiresApproval {
		t.Error("reading a feed is not outward-facing")
	}
	for _, id := range []string{"append_row", "send_welcome_mail", "page_sales", "some_custom_thing"} {
		s := step(t, d, id)
		if !s.RequiresApproval {
			t.Errorf("%s must be approval-gated", id)
		}
		if s.Prompt == "" || s.OutputSchema == nil {
			t.Errorf("%s should be a placeholder prompt step", id)
		}
	}
	page, custom := step(t, d, "page_sales"), step(t, d, "some_custom_thing")
	if len(page.When) != 1 || page.When[0].Path != "route.branch" || page.When[0].Equals != "0" {
		t.Errorf("switch output 0 when = %+v", page.When)
	}
	if len(custom.When) != 1 || custom.When[0].Equals != "1" {
		t.Errorf("switch output 1 when = %+v", custom.When)
	}
	if !strings.Contains(step(t, d, "append_row").Prompt, "n8n-nodes-base.googleSheets") {
		t.Error("the placeholder should name the n8n node type")
	}
	noLeak(t, res, "smtp-pass-PLAINTEXT")
	wantWarning(t, res, "Append row", "n8n-nodes-base.googleSheets", "no direct equivalent; review the step")
	wantWarning(t, res, "Some Custom Thing", "n8n-nodes-community.frobnicate", "no direct equivalent")
	wantWarning(t, res, "Poll CRM", "trigger")
	wantWarning(t, res, "smtp", "SMTP relay")
}

func TestDisabledStickyCredentials(t *testing.T) {
	res, d := convertFixture(t, "disabled_sticky_credentials")
	if res.Name != "nightly-backup-2-0" {
		t.Errorf("name = %q", res.Name)
	}
	if got := ids(d); got != "dump_db,upload_to_s3,tell_github" {
		t.Fatalf("steps = %s", got)
	}
	if len(d.On.Schedule) != 1 || d.On.Schedule[0].Cron != "15 2 * * 1-5" {
		t.Errorf("schedule = %+v", d.On.Schedule)
	}
	s3 := step(t, d, "upload_to_s3")
	if strings.Join(s3.Needs, ",") != "dump_db" {
		t.Errorf("the disabled node and the no-op should be bridged: needs = %v", s3.Needs)
	}
	dump := step(t, d, "dump_db")
	if !strings.Contains(dump.Run, `pg_dump "${DATABASE_URL}"`) || strings.Contains(dump.Run, "$now") {
		t.Errorf("dump run = %q", dump.Run)
	}
	for _, id := range []string{"dump_db", "upload_to_s3", "tell_github"} {
		if !step(t, d, id).RequiresApproval {
			t.Errorf("%s must be approval-gated", id)
		}
	}
	if strings.Contains(string(res.YAML), "ask Dana") {
		t.Error("a sticky note is not part of the workflow")
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "Sticky Note") {
			t.Errorf("sticky notes are skipped silently: %q", w)
		}
	}
	noLeak(t, res, "AKIAEXAMPLEKEY", "wJalrXUtnFEMI", "NEVER-COPY")
	wantWarning(t, res, "Old upload", "disabled")
	wantWarning(t, res, "seconds field")
	wantWarning(t, res, "aws", "AWS backup role")
	wantWarning(t, res, "githubApi", "GitHub bot")
	wantWarning(t, res, "$now.toFormat", "could not be translated")
}

func TestNameOption(t *testing.T) {
	raw, _ := os.ReadFile(filepath.Join("testdata", "schedule_http_slack.json"))
	res, err := Convert(raw, Options{Name: "my-import"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "my-import" || !strings.HasPrefix(string(res.YAML), "name: my-import\n") {
		t.Errorf("name = %q\n%s", res.Name, res.YAML)
	}
	mustLoad(t, res)
	if _, err := Convert(raw, Options{Name: "Not A Valid Name"}); err == nil {
		t.Error("an invalid workflow name must be refused")
	}
}

func TestOddInputsStillLoad(t *testing.T) {
	cases := map[string]string{
		"only a trigger":  `{"name":"x","nodes":[{"name":"T","type":"n8n-nodes-base.manualTrigger","parameters":{}}],"connections":{}}`,
		"unnamed":         `{"nodes":[{"name":"A","type":"n8n-nodes-base.noOp"},{"name":"B","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com"}}],"connections":{"A":{"main":[[{"node":"B","type":"main","index":0}]]}}}`,
		"loop":            `{"name":"Loop","nodes":[{"name":"A","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com/a"}},{"name":"B","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com/b"}}],"connections":{"A":{"main":[[{"node":"B","type":"main","index":0}]]},"B":{"main":[[{"node":"A","type":"main","index":0}]]}}}`,
		"same slug twice": `{"name":"Dup ids","nodes":[{"name":"Get data","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com/1"}},{"name":"get-data","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com/2"}},{"name":"1st","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com/3"}}],"connections":{}}`,
		"hostile text":    `{"name":"{{ .Evil }} $(rm -rf /)","nodes":[{"name":"{{ .X }} \"q\" 'z'","type":"n8n-nodes-base.httpRequest","parameters":{"method":"DELETE","url":"https://example.com/$(id)/` + "`id`" + `/{{ .Input.x }}","sendHeaders":true,"headerParameters":{"parameters":[{"name":"X-Note","value":"a \"b\" $c {{ if }}"}]}}},{"name":"cmd","type":"n8n-nodes-base.executeCommand","parameters":{"command":"echo {{ .Input.x }} && eval \"$(( 1 + 1 ))\""}},{"name":"ai","type":"@n8n/n8n-nodes-langchain.agent","parameters":{"text":"{{ range . }}broken"}}],"connections":{}}`,
		"wrapped in list": `[{"name":"Listed","nodes":[{"name":"B","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com"}}],"connections":{}}]`,
		"dangling edge":   `{"name":"Dangling","nodes":[{"name":"B","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://example.com"}}],"connections":{"B":{"main":[[{"node":"Gone","type":"main","index":0}]]},"Ghost":{"main":[[{"node":"B","type":"main","index":0}]]}}}`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := Convert([]byte(doc), Options{})
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			d := mustLoad(t, res)
			if len(d.Steps) == 0 {
				t.Error("a workflow needs at least one step")
			}
			if name == "hostile text" {
				del := step(t, d, d.Steps[0].ID)
				if !del.RequiresApproval {
					t.Error("a DELETE must be approval-gated")
				}
				if strings.Contains(del.Run, `/$(id)/`) || !strings.Contains(del.Run, `\$(id)`) {
					t.Errorf("shell syntax in a URL must stay literal text: %q", del.Run)
				}
			}
			if name == "loop" {
				wantWarning(t, res, "loop")
			}
		})
	}
}

func TestErrors(t *testing.T) {
	cases := map[string]struct{ doc, want string }{
		"empty":         {"", "empty"},
		"not json":      {"name: hello\nsteps: []", "not valid JSON"},
		"not an object": {`"hello"`, "not an n8n workflow"},
		"no nodes key":  {`{"name":"x","steps":[]}`, "no `nodes`"},
		"empty nodes":   {`{"name":"x","nodes":[],"connections":{}}`, "no nodes"},
		"nodes no type": {`{"name":"x","nodes":[{"id":"1","label":"a"}]}`, "no `type`"},
		"nodes a map":   {`{"name":"x","nodes":{"a":1}}`, "not an n8n workflow"},
		"two workflows": {`[{"nodes":[]},{"nodes":[]}]`, "one workflow at a time"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := Convert([]byte(c.doc), Options{})
			if err == nil {
				t.Fatalf("expected an error, got %s", res.YAML)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q should mention %q", err, c.want)
			}
		})
	}
}

// A simple `$json.field` read of a preceding command step becomes a jq read of
// that step's stdout, through a plain value reference the loader accepts.
func TestSimpleExpressionBecomesAReference(t *testing.T) {
	doc := `{"name":"Chain","nodes":[
	 {"name":"Get user","type":"n8n-nodes-base.httpRequest","parameters":{"url":"https://api.example.com/me"}},
	 {"name":"Get repos","type":"n8n-nodes-base.httpRequest","parameters":{"url":"=https://api.example.com/users/{{ $json.profile.login }}/repos"}}],
	 "connections":{"Get user":{"main":[[{"node":"Get repos","type":"main","index":0}]]}}}`
	res, err := Convert([]byte(doc), Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := mustLoad(t, res)
	run := step(t, d, "get_repos").Run
	if !strings.Contains(run, `prev="{{ .Steps.get_user.stdout }}"`) || !strings.Contains(run, `jq -r '.profile.login'`) {
		t.Errorf("run = %q", run)
	}
	if err := workflow.CheckRunText(run, ""); err != nil {
		t.Errorf("the loader's shell check refuses it: %v", err)
	}
	wantWarning(t, res, "$json.profile.login", "jq")
}
