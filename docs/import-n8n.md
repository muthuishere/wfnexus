# Import a workflow from n8n

`wfx import n8n` converts an n8n workflow export (the JSON you get from n8n's
**Download** or **Export**) into a wfnexus workflow in YAML. It is a starting
draft to review, not a guaranteed 1:1 migration: every node is mapped to the
closest wfnexus step, and whatever does not map is said in a warning.

The conversion is the same code in all three places: the CLI, the UI and the
HTTP API. Every converted workflow is checked by the normal loader, the one
that checks a workflow you wrote by hand.

A sample export to try it on: [`examples/n8n/`](../examples/n8n/).

## From the CLI

```bash
wfx import n8n <file.json|-> [--name <workflow-name>] [--out <file.yaml>|-] [--apply [--project p]] [--json] [--force]
```

```bash
wfx import n8n daily-report.n8n.json                  # writes <name>.yaml in the current directory
wfx import n8n daily-report.n8n.json --name daily-report --out daily-report.yaml
wfx import n8n daily-report.n8n.json --out -          # print the YAML, write nothing
cat daily-report.n8n.json | wfx import n8n -          # read the export from stdin
wfx import n8n daily-report.n8n.json --json           # the result as JSON
wfx import n8n daily-report.n8n.json --apply          # convert, then send it to the signed-in server
```

| flag | what it does |
|---|---|
| `--name <workflow-name>` | the workflow's name; without it the name comes from the export |
| `--out <file.yaml>` | where to write the YAML; `-` prints it. Default: `<name>.yaml` in the current directory |
| `--apply` | send the converted workflow to the signed-in server, like `wfx apply` |
| `--json` | print the result as JSON |
| `--force` | overwrite an existing file |
| `--project p` | with `--apply`: the project to install into |

The conversion runs locally: no server and no sign-in are needed unless you
pass `--apply`. Warnings go to stderr, so `--out -` gives clean YAML on stdout.

## From the UI

1. Open the workflows page and choose **Import from n8n**.
2. Pick the export file, or paste the JSON.
3. Press **Convert**.
4. Review the YAML and the warnings.
5. Press **Save workflow**.

Nothing is saved before step 5.

## From the API

```bash
curl -sS -X POST "$WFX_API/api/workflows/import/n8n?name=daily-report" \
  -H "Authorization: Bearer $WFX_TOKEN" \
  -H "Content-Type: application/json" \
  --data-binary @daily-report.n8n.json
```

The body is the n8n export JSON. `?name=` is optional. The answer:

```json
{
  "name": "daily-report",
  "yaml": "name: daily-report\n...",
  "warnings": ["..."],
  "nodes": 4,
  "steps": 3
}
```

`nodes` is how many n8n nodes were read and `steps` is how many wfnexus steps
came out. The endpoint only converts. To save the workflow, send the `yaml` to
the usual `PUT /api/workflows/{name}`.

## How nodes are mapped

| n8n | wfnexus |
|---|---|
| connections between nodes | `needs:` on the step |
| HTTP Request | a `run:` step with `curl` |
| Execute Command | a `run:` step |
| Code / Function | a `run:` step with `node`, or a `prompt:` step to review |
| AI / LLM nodes | a `prompt:` step |
| If / Switch / Filter | `when:` on the following steps, where the condition is simple |
| Schedule trigger | the workflow's schedule, where it converts |
| Manual trigger | dropped (any workflow can be started by hand) |
| Webhook trigger | not converted; a warning tells you to expose the workflow instead |
| Sticky note | dropped |
| a disabled node | skipped, with a warning |
| an unknown node type | a placeholder `prompt:` step to review, with a warning |

Outward-facing nodes get `requires_approval: true`: Slack, email, Telegram,
Discord, GitHub, an HTTP request that is not a GET, and the like. The run stops
before such a step until a person approves it. Remove a gate only when you have
decided that step may act on its own.

## What is not carried over

- **Credentials.** An n8n export carries only the names of credentials, never
  their values, and the import never reads or stores a credential. A warning
  lists the secrets and environment variables to set.
- **Complex expressions.** An n8n expression such as `={{ $json.x }}` is
  translated only when it is simple. Anything else is replaced by a placeholder,
  with a warning that names the step.
- **Webhook triggers.** Expose the workflow instead.
- **Branching that is not simple.** If / Switch / Filter become `when:` only
  where the condition is simple; review the rest.
- **Disabled nodes and sticky notes.**
- **Unknown node types.** Each becomes a placeholder `prompt:` step that says
  what the node was. Rewrite it.

## After importing

1. Read every warning. Each one is something the import did not do for you.
2. Read the YAML step by step. Rewrite each placeholder step and placeholder
   expression.
3. Set the secrets and environment variables the warnings list.
4. Check each `requires_approval: true` gate is where you want a person to decide.
5. Validate it: `wfx validate <name>.yaml`.
6. Dry-run it: `wfx dryrun <name>`. No model is called.
7. Run it, and read the results of the first run before you schedule it.
