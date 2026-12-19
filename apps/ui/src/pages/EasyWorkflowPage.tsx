import { useEffect, useMemo, useState } from 'react'
import { api, type DryRunReport, type Template, type WorkflowDraft } from '../api'
import { asProposal } from '../lifecycle'
import { href } from '../lib/routes'
import { shortSlug, closestTemplates, MATCH_MIN, nextRun, parseSchedule, SCHEDULE_PRESETS, slugName, type TemplateMatch } from '../lib/easy'

// New workflow in three steps, for someone who never writes YAML:
//   1. start from a sentence or a template  2. dry run the draft  3. publish (and schedule).
// Matching a sentence is done here, over GET /api/templates, by the same rule
// as `wfx workflow new --from` (lib/easy.ts): no model is asked.

type Published = { proposal?: string; next?: string; schedule?: string; error?: string }

const fmtNext = (n?: Date) => (n ? n.toISOString().replace('T', ' ').slice(0, 16) + ' UTC' : 'unknown')

const msg = (e: unknown) => (e instanceof Error ? e.message : String(e))

function stepWords(s: Record<string, unknown>): string {
  if (s.run || s.shell) return 'runs a command'
  if (s.judge) return 'makes a yes/no call'
  if (s.send) return 'sends a message'
  if (s.start) return 'starts another workflow'
  if (s.requires_approval || s.approval) return 'waits for your OK'
  return 'uses your model'
}

export default function EasyWorkflowPage({ project }: { project: string }) {
  const [list, setList] = useState<Template[]>([])
  const [sentence, setSentence] = useState('')
  const [asked, setAsked] = useState('')
  const [draft, setDraft] = useState<WorkflowDraft | null>(null)
  const [from, setFrom] = useState('')
  const [dry, setDry] = useState<DryRunReport | null>(null)
  const [gitBacked, setGitBacked] = useState(false)
  const [lastProposal, setLastProposal] = useState(false)
  // A weak match asks for a short name before opening the draft.
  const [naming, setNaming] = useState<{ template: string; name: string } | null>(null)
  const [every, setEvery] = useState('')
  const [custom, setCustom] = useState('')
  const [busy, setBusy] = useState('')
  const [err, setErr] = useState('')
  const [done, setDone] = useState<Published | null>(null)

  useEffect(() => { api.project(project).then(p => setGitBacked(!!(p.repo || p.url))).catch(() => {}) }, [project])
  useEffect(() => { api.templates().then(setList).catch(e => setErr(msg(e))) }, [])

  const matches: TemplateMatch[] = useMemo(() => (asked ? closestTemplates(asked, list) : []), [asked, list])
  const weak = !!asked && (!matches.length || matches[0].score < MATCH_MIN)

  async function open(name: string, label: string) {
    setBusy('open'); setErr(''); setDry(null); setDone(null)
    try {
      const def = await api.template(name) as WorkflowDraft & { template?: unknown }
      delete def.template
      delete def.path
      setDraft({ ...def, name: slugName(label) || name })
      setFrom(name)
    } catch (e) { setErr(msg(e)) } finally { setBusy('') }
  }

  function findIt() {
    const s = sentence.trim()
    setAsked(s)
    const m = closestTemplates(s, list)
    if (m.length && m[0].score >= MATCH_MIN) open(m[0].name, s)
  }

  const phrase = every === 'custom' ? custom : every
  let cron = ''; let cronErr = ''
  if (phrase) { try { cron = parseSchedule(phrase) } catch (e) { cronErr = msg(e) } }

  async function dryRun() {
    if (!draft) return
    setBusy('dry'); setErr('')
    try { setDry(await api.dryRun(draft)) } catch (e) { setErr(msg(e)) } finally { setBusy('') }
  }

  async function publish() {
    if (!draft) return
    setBusy('publish'); setErr('')
    const def: WorkflowDraft = { ...draft, on: { ...(draft.on || {}), schedule: cron ? [{ cron }] : draft.on?.schedule } }
    try {
      const res = await api.saveWorkflow(def.name, def, project)
      const p = asProposal(res) || ((res as { proposal?: { id?: string } }).proposal?.id ? { id: (res as { proposal: { id: string } }).proposal.id } : undefined)
      if (p) { setDone({ proposal: p.id }); setLastProposal(true); return }
      // Read the server's own copy back: that is what will fire.
      const got = await api.workflow(`${encodeURIComponent(def.name)}?project=${encodeURIComponent(project)}`)
      const c = got.on?.schedule?.[0]?.cron
      const n = c ? nextRun(c) : undefined
      setDone({
        schedule: c,
        next: n ? fmtNext(n) : undefined,
        error: cron && c !== cron ? 'the server did not keep the schedule' : undefined,
      })
    } catch (e) { setErr(msg(e)) } finally { setBusy('') }
  }

  const steps = (draft?.steps || []) as unknown as Array<Record<string, unknown>>

  return (
    <div>
      <div className="subhead"><h1>New workflow</h1>
        <p className="muted">Three steps: say what it should do, try it, publish it. <a href={href.newWorkflow(project)}>Start blank instead</a></p>
      </div>
      {err && <div className="err" role="alert">{err}</div>}

      <section className="card" style={{ marginBottom: 16 }}>
        <h2>1. Start from a sentence or a template</h2>
        <form onSubmit={e => { e.preventDefault(); findIt() }} style={{ display: 'flex', gap: 8 }}>
          <input aria-label="What should it do?" placeholder="What should it do?" value={sentence}
            onChange={e => setSentence(e.target.value)} style={{ flex: 1 }} />
          <button type="submit" disabled={!sentence.trim() || busy === 'open'}>Find a starting point</button>
        </form>
        {weak && (
          <div data-testid="no-match" style={{ marginTop: 8 }}>
            <p>Nothing matches that closely. {matches.length ? 'The nearest ones:' : 'Pick one below.'}</p>
            <ul>{matches.slice(0, 3).map(m => (
              <li key={m.name}><button className="ghost" onClick={() => setNaming({ template: m.name, name: shortSlug(asked) })}>{m.title || m.name}</button></li>))}</ul>
          </div>)}
        {naming && (
          <form data-testid="short-name" onSubmit={e => { e.preventDefault(); const n = naming; setNaming(null); open(n.template, n.name) }}
            style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <label>Give it a short name{' '}
              <input aria-label="Short name" className="mono" value={naming.name}
                onChange={e => setNaming({ ...naming, name: e.target.value })} />
            </label>
            <button type="submit" disabled={!slugName(naming.name)}>Use this name</button>
          </form>)}
        <details style={{ marginTop: 8 }}>
          <summary>Or pick a template</summary>
          <ul data-testid="gallery">{list.map(t => (
            <li key={t.name}><button className="ghost" onClick={() => open(t.name, t.name)}>{t.title || t.name}</button>
              <span className="muted"> {t.summary}</span></li>))}</ul>
        </details>
      </section>

      {draft && (
        <section className="card" style={{ marginBottom: 16 }} data-testid="draft">
          <h2>2. Your draft: <span className="mono">{draft.name}</span></h2>
          <p className="muted">Started from the {from} template, with its defaults filled in.</p>
          <label>Name <input className="mono" value={draft.name} onChange={e => setDraft({ ...draft, name: slugName(e.target.value) })} /></label>
          <ol data-testid="steps">{steps.map((s, i) => (
            <li key={String(s.id ?? i)}><b>{String(s.id ?? `step ${i + 1}`)}</b>: {stepWords(s)}</li>))}</ol>
          <button onClick={dryRun} disabled={busy === 'dry'}>{busy === 'dry' ? 'Trying…' : 'Dry run'}</button>
          <span className="muted" style={{ marginLeft: 8 }}>No model is called.</span>
          {dry && (
            <div data-testid="dry-result" style={{ marginTop: 8 }}>
              {dry.ok
                ? <p>It would run: {dry.steps?.length ?? steps.length} steps ({dry.cost?.agentSteps ?? 0} use your model, {dry.cost?.freeSteps ?? 0} do not).</p>
                : <p>It would not run yet:</p>}
              {!!dry.problems?.length && <ul>{dry.problems.map((p, i) => (
                <li key={i}>{p.step ? `Step ${p.step}: ` : ''}{p.message}</li>))}</ul>}
            </div>)}
        </section>)}

      {draft && (
        <section className="card" data-testid="publish">
          <h2>3. Publish</h2>
          <label>Run it every…{' '}
            <select aria-label="Run it every" value={every} onChange={e => setEvery(e.target.value)}>
              <option value="">Only when I start it</option>
              {SCHEDULE_PRESETS.map(([label, p]) => <option key={p} value={p}>{label}</option>)}
              <option value="custom">Something else…</option>
            </select>
          </label>
          {every === 'custom' && <input aria-label="Custom schedule" placeholder='e.g. "daily at 18:30"' value={custom} onChange={e => setCustom(e.target.value)} />}
          {phrase && <p className="muted">{cronErr || 'Times are UTC (the server\'s clock).'}</p>}
          <p data-testid="will-do">
            {lastProposal ? 'Will be sent for approval.'
              : cron ? `Will go live on ${cron} UTC (next run ${fmtNext(nextRun(cron))}).`
              : gitBacked ? 'Will be installed now, or may be sent for approval.'
              : 'Will be installed now.'}
          </p>
          <button onClick={publish} disabled={busy === 'publish' || !!cronErr || !draft.name}>{busy === 'publish' ? 'Publishing…' : 'Publish'}</button>
          {done && (
            <div data-testid="published" style={{ marginTop: 8 }}>
              {done.proposal
                ? <p>Sent for approval (proposal <span className="mono">{done.proposal}</span>). A person approves it, then it is live.</p>
                : <>
                    <p>Published. <a href={href.workflow(project, draft.name)}>Open it</a></p>
                    {done.error ? <p className="err">{done.error}</p>
                      : done.schedule ? <p>Scheduled: next run {done.next || 'unknown'}</p>
                      : <p>No schedule: start it whenever you like.</p>}
                  </>}
            </div>)}
        </section>)}
    </div>
  )
}
