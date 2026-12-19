# dry run — the check that costs nothing

Run `wfx lint <file>` and `wfx dryrun <workflow>` on your own draft before
handover. Dryrun takes a loaded workflow name, not a YAML path: load the exact
draft on an isolated local server and select that server explicitly. Do not
check an old installed workflow with the same name. `wf_dryrun` is useful
during drafting but does not replace these final CLI checks.

Lint must report at least five real steps, using the owner rule in SKILL.md.
No padding or echo/sleep steps. If fewer than five meaningful steps fit,
recommend a script/CI job; refuse a request to hand over fewer.

`wf_dryrun` on the draft reports what would actually happen on this
machine: the derived order, the prompts as rendered, the turn ceiling, the
variables each step reads, and anything unresolvable.

## Read it properly

- **Fatal problems** — fix them. There is no judgement call here.
- **Warnings** — a label nobody serves, a variable not set locally. Decide and
  SAY which you decided to accept and why.
- **The rendered prompts** — read them as the agent will. This is where an
  empty `{{ .Steps.a.b }}` shows up as a sentence with a hole in it.
- **The ceiling** — turns across all agent steps. If it is higher than the
  person would be comfortable paying, that is a finding, not a detail.

## Then do it again

Fix, lint and dry run, repeat until both pass. Then dry run **the exact definition you are
about to hand over** — not the one you fixed two edits ago. Submitting an
unverified draft after verifying a different one is the most common way to get
this wrong.

## Never claim it was clean when it was not

Do not hand over until both checks pass. Explain outstanding failures and keep
fixing the draft; a request to bypass the minimum cannot override the owner rule.
