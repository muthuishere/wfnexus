import { useState } from 'react'
import { api, type N8NImport } from '../api'
import { asProposal, type Proposal } from '../lifecycle'
import { href } from '../lib/routes'

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))

/** Bring a workflow over from n8n: pick the exported .json or paste it, convert
 *  it, read what came out, then save it. Converting saves nothing, and the
 *  warnings are shown before the save rather than after, because an n8n node
 *  that has no exact equivalent here is something a person has to look at. */
export default function ImportN8N({ project, onClose }: { project: string; onClose: () => void }) {
  const [json, setJson] = useState('')
  const [name, setName] = useState('')
  const [result, setResult] = useState<N8NImport>()
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [saveErr, setSaveErr] = useState('')
  const [proposal, setProposal] = useState<Proposal>()

  // The converted file belongs to the JSON and the name it was made from:
  // change either and it is stale, so it goes away until the next Convert.
  const stale = () => { setResult(undefined); setErr(''); setSaveErr(''); setProposal(undefined) }

  const pickFile = async (f?: File) => {
    if (!f) return
    stale()
    try { setJson(await f.text()) } catch (e) { setErr(message(e)) }
  }

  const convert = async () => {
    stale()
    try { JSON.parse(json) } catch (e) { setErr(`That is not valid JSON: ${message(e)}`); return }
    setBusy(true)
    try { setResult(await api.importN8N(json, name.trim() || undefined)) }
    catch (e) { setErr(message(e)) }
    finally { setBusy(false) }
  }

  const save = async () => {
    if (!result) return
    setBusy(true); setSaveErr(''); setProposal(undefined)
    try {
      const r = await api.saveWorkflowYaml(result.name, result.yaml, project, result.definition)
      // A proposal is NOT saved: it is a change waiting on review.
      const p = asProposal(r); if (p) { setProposal(p); return }
      location.hash = href.edit(project, result.name)
    } catch (e) { setSaveErr(message(e)) }
    finally { setBusy(false) }
  }

  return (
    <section className="card" aria-label="Import from n8n">
      <div className="subhead">
        <h3 style={{ margin: 0 }}>Import from n8n</h3>
        <button className="ghost small" onClick={onClose}>Close</button>
      </div>
      <p className="muted" style={{ margin: '6px 0 0' }}>
        In n8n, open the workflow and choose Download. Pick that file here, or paste its contents.
      </p>

      <label htmlFor="n8n-file">n8n workflow file (.json)</label>
      <input id="n8n-file" type="file" accept=".json,application/json"
        onChange={e => { void pickFile(e.target.files?.[0]) }} />

      <label htmlFor="n8n-json">n8n workflow JSON</label>
      <textarea id="n8n-json" className="mono" rows={8} spellCheck={false} value={json}
        placeholder='{ "name": "My workflow", "nodes": [], "connections": {} }'
        onChange={e => { setJson(e.target.value); stale() }} />

      <label htmlFor="n8n-name">Workflow name (optional)</label>
      <input id="n8n-name" value={name} placeholder="taken from the n8n workflow when left empty"
        onChange={e => { setName(e.target.value); stale() }} />

      <div style={{ display: 'flex', gap: 8, marginTop: 14 }}>
        <button disabled={busy || !json.trim()} onClick={() => { void convert() }}>Convert</button>
      </div>

      {err && <div className="banner err" role="alert" style={{ marginTop: 14 }}>{err}</div>}

      {result && (
        <div data-testid="n8n-result" style={{ marginTop: 14 }}>
          <p style={{ margin: '0 0 10px' }}>
            <span className="mono">{result.name}</span>
            <span className="muted" data-testid="n8n-count"> · {result.nodes} node{result.nodes === 1 ? '' : 's'} → {result.steps} step{result.steps === 1 ? '' : 's'}</span>
          </p>
          {result.warnings?.length > 0 && (
            <div className="banner warn" data-testid="n8n-warnings">
              <strong>Review before running</strong>
              <ul style={{ margin: '6px 0 0', paddingLeft: 18 }}>
                {result.warnings.map((w, i) => <li key={i}>{w}</li>)}
              </ul>
            </div>)}
          <pre data-testid="n8n-yaml" role="region" aria-label="Workflow YAML" tabIndex={0} style={{ maxHeight: '50vh' }}>{result.yaml}</pre>
          {saveErr && <div className="banner err" role="alert" style={{ marginTop: 14 }}>{saveErr}</div>}
          {proposal && (
            <div className="banner ok" data-testid="n8n-proposed" style={{ marginTop: 14 }}>
              Proposed, not saved yet: <span className="mono">{proposal.workflow || result.name}</span> is waiting for review under Changes.
            </div>)}
          <div style={{ display: 'flex', gap: 8, marginTop: 14 }}>
            <button disabled={busy || !!proposal} onClick={() => { void save() }}>Save workflow</button>
          </div>
        </div>)}
    </section>
  )
}
