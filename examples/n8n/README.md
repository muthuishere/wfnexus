# Import an n8n workflow

`daily-report.n8n.json` is a small n8n export: a schedule trigger, an HTTP
Request (GET), an AI node that summarises, and a Slack post. It carries
credential names only, as every n8n export does, and no credential values.

Convert it:

```bash
wfx import n8n examples/n8n/daily-report.n8n.json --name daily-report
```

That writes `daily-report.yaml` in the current directory and prints the
warnings on stderr. To look at the YAML without writing a file:

```bash
wfx import n8n examples/n8n/daily-report.n8n.json --name daily-report --out -
```

What to expect:

| n8n node | becomes |
|---|---|
| Every weekday at 9 (Schedule trigger) | the workflow's schedule, where it converts |
| Fetch incidents (HTTP Request, GET) | a `run:` step with `curl` |
| Summarise incidents (AI node) | a `prompt:` step that `needs:` the fetch |
| Post to Slack | a step with `requires_approval: true`, because it posts outside |

The credentials are not imported; a warning lists the secrets and environment
variables to set. Then check the draft before you run it:

```bash
wfx validate daily-report.yaml
wfx dryrun daily-report
```

The import is a starting draft to review, not a 1:1 migration. The full
reference is [`docs/import-n8n.md`](../../docs/import-n8n.md).
