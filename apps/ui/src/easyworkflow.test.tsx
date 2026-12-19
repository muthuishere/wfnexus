import { afterEach, describe, expect, test } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import EasyWorkflowPage from './pages/EasyWorkflowPage'
import { closestTemplates, nextRun, parseSchedule, slugName } from './lib/easy'

const origFetch = globalThis.fetch
afterEach(() => { globalThis.fetch = origFetch; cleanup() })

const gallery = [
  { name: 'price-watch', title: 'Price watch', summary: 'Check competitor pages daily', category: 'ops', fill: [], phases: [], needsSkills: false },
  { name: 'issue-triage', title: 'Issue triage', summary: 'Label new issues and reply', category: 'eng', fill: [], phases: [], needsSkills: false },
  { name: 'docs-drift', title: 'Docs drift', summary: 'Find stale docs pages', category: 'eng', fill: [], phases: [], needsSkills: false },
]

describe('sentence matching (same rule as wfx)', () => {
  test('a clear sentence picks its template', () => {
    expect(closestTemplates('watch competitor pricing', gallery)[0]).toMatchObject({ name: 'price-watch' })
  })
  test('a weak match (best score under 3) is not a match', () => {
    const m = closestTemplates('stale things', gallery)
    expect(m[0].score).toBeLessThan(3)
  })
  test('a name/title word outweighs a summary word; ties break by name', () => {
    // "pages": summary of price-watch and docs-drift (1 each) → tie, docs-drift first by name.
    expect(closestTemplates('pages', gallery).map(m => m.name)).toEqual(['docs-drift', 'price-watch'])
    // "docs pages": docs-drift gets 2 (title) + 1 (summary).
    expect(closestTemplates('docs pages', gallery)[0]).toMatchObject({ name: 'docs-drift', score: 3 })
  })
  test('slug and schedule phrases', () => {
    expect(slugName('Watch competitor pricing!')).toBe('watch-competitor-pricing')
    expect(parseSchedule('every weekday 9am')).toBe('0 9 * * 1-5')
    expect(parseSchedule('daily at 18:30')).toBe('30 18 * * *')
    expect(parseSchedule('every monday 9:30')).toBe('30 9 * * 1')
    expect(parseSchedule('every hour')).toBe('0 * * * *')
    expect(parseSchedule('every 15 minutes')).toBe('*/15 * * * *')
    expect(parseSchedule('monthly on the 1st')).toBe('0 9 1 * *')
    expect(() => parseSchedule('whenever')).toThrow()
    expect(nextRun('0 9 * * 1-5', new Date('2026-12-05T10:00:00Z'))?.toISOString()).toBe('2026-12-07T09:00:00.000Z')
  })
})

type Call = { method: string; url: string; body?: unknown }
function mockApi(saveAnswer: unknown, saved?: unknown) {
  const calls: Call[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input); const method = init?.method || 'GET'
    calls.push({ method, url, body: init?.body ? JSON.parse(String(init.body)) : undefined })
    const ok = (b: unknown) => new Response(JSON.stringify(b), { status: 200, headers: { 'Content-Type': 'application/json' } })
    if (url === '/api/templates') return ok(gallery)
    if (url.startsWith('/api/templates/')) return ok({ name: 'price-watch', description: 'd', inputSchema: {}, template: { title: 'x' }, path: 'p',
      steps: [{ id: 'fetch', run: 'curl x' }, { id: 'compare', prompt: 'compare' }] })
    if (url === '/api/dryrun') return ok({ workflow: 'w', ok: true, steps: [{ id: 'fetch' }, { id: 'compare' }], problems: [], cost: { agentSteps: 1, freeSteps: 1 } })
    if (method === 'PUT') return ok(saveAnswer)
    if (url.startsWith('/api/workflows/')) return ok(saved)
    return new Response('{}', { status: 404 })
  }) as typeof fetch
  return calls
}

async function toDraft() {
  render(<EasyWorkflowPage project="acme" />)
  await waitFor(() => expect(screen.getByTestId('gallery').textContent).toContain('Price watch'))
  fireEvent.change(screen.getByLabelText('What should it do?'), { target: { value: 'watch competitor pricing' } })
  fireEvent.click(screen.getByText('Find a starting point'))
  await waitFor(() => expect(screen.getByTestId('draft')).toBeTruthy())
}

describe('EasyWorkflowPage', () => {
  test('sentence → draft → dry run → publish with a schedule', async () => {
    const calls = mockApi({ name: 'watch-competitor-pricing', path: 'x.yaml' },
      { name: 'watch-competitor-pricing', on: { schedule: [{ cron: '0 9 * * 1-5' }] } })
    await toDraft()
    expect(screen.getByTestId('will-do').textContent).toBe('Will be installed now.')
    expect(screen.getByTestId('steps').textContent).toContain('fetch: runs a command')
    fireEvent.click(screen.getByText('Dry run'))
    await waitFor(() => expect(screen.getByTestId('dry-result').textContent).toContain('It would run: 2 steps (1 use your model, 1 do not)'))
    fireEvent.change(screen.getByLabelText('Run it every'), { target: { value: 'every weekday 9am' } })
    expect(screen.getByTestId('will-do').textContent).toMatch(/^Will go live on 0 9 \* \* 1-5 UTC \(next run \d{4}-\d\d-\d\d 09:00 UTC\)\.$/)
    fireEvent.click(screen.getByText('Publish'))
    await waitFor(() => expect(screen.getByTestId('published').textContent).toMatch(/Scheduled: next run \d{4}-\d\d-\d\d \d\d:00 UTC/))
    const put = calls.find(c => c.method === 'PUT')!
    expect(put.url).toBe('/api/workflows/watch-competitor-pricing?project=acme')
    expect((put.body as { definition: { on: unknown; template?: unknown } }).definition.on).toEqual({ schedule: [{ cron: '0 9 * * 1-5' }] })
    expect((put.body as { definition: { template?: unknown } }).definition.template).toBeUndefined()
  })

  test('a weak sentence shows the nearest templates instead of guessing', async () => {
    mockApi({})
    render(<EasyWorkflowPage project="acme" />)
    await waitFor(() => expect(screen.getByTestId('gallery').textContent).toContain('Price watch'))
    fireEvent.change(screen.getByLabelText('What should it do?'), { target: { value: 'stale things' } })
    fireEvent.click(screen.getByText('Find a starting point'))
    await waitFor(() => expect(screen.getByTestId('no-match').textContent).toContain('Nothing matches that closely'))
    expect(screen.queryByTestId('draft')).toBeNull()
  })

  test('a weak match asks for a short name first, prefilled from the first three words', async () => {
    const calls = mockApi({})
    render(<EasyWorkflowPage project="acme" />)
    await waitFor(() => expect(screen.getByTestId('gallery').textContent).toContain('Price watch'))
    fireEvent.change(screen.getByLabelText('What should it do?'), { target: { value: 'please check the stale wiki things weekly and tell the whole team about it' } })
    fireEvent.click(screen.getByText('Find a starting point'))
    await waitFor(() => expect(screen.getByTestId('no-match')).toBeTruthy())
    fireEvent.click(screen.getAllByRole('button', { name: 'Docs drift' })[0])
    const box = screen.getByLabelText('Short name') as HTMLInputElement
    expect(box.value).toBe('please-check-stale')
    expect(screen.queryByTestId('draft')).toBeNull()
    expect(calls.some(c => c.url.startsWith('/api/templates/'))).toBe(false)
    fireEvent.change(box, { target: { value: 'price check' } })
    fireEvent.click(screen.getByText('Use this name'))
    await waitFor(() => expect((screen.getByTestId('draft').querySelector('input') as HTMLInputElement).value).toBe('price-check'))
  })

  test('a git-backed project says "sent for approval" with the proposal id', async () => {
    mockApi({ ok: true, proposal: { id: 'prop-42', branch: 'wfx/x', status: 'pending', project: 'acme', workflow: 'w', kind: 'create' } })
    await toDraft()
    fireEvent.click(screen.getByText('Publish'))
    await waitFor(() => expect(screen.getByTestId('published').textContent).toContain('Sent for approval (proposal prop-42)'))
    expect(screen.getByTestId('will-do').textContent).toBe('Will be sent for approval.')
    expect(screen.getByTestId('published').textContent).not.toMatch(/installed|Published/)
  })
})
