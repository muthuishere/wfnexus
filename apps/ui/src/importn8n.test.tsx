import { afterEach, describe, expect, test } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import ImportN8N from './components/ImportN8N'

const origFetch = globalThis.fetch
afterEach(() => { globalThis.fetch = origFetch; location.hash = ''; cleanup() })

const n8n = JSON.stringify({ name: 'Order sync', nodes: [{ name: 'Webhook' }, { name: 'HTTP Request' }, { name: 'Slack' }], connections: {} })
const yaml = 'name: order-sync\nsteps:\n  - id: http-request\n    run: curl https://example.test\n'
const converted = { name: 'order-sync', yaml, nodes: 3, steps: 2, warnings: ['Slack: no equivalent step, written as a prompt', 'Webhook: add a trigger by hand'] }

type Call = { method: string; url: string; contentType?: string; raw?: string }
/** convert and save each answer with [status, body]. */
function mockApi(convert: [number, unknown], save: [number, unknown] = [200, { name: 'order-sync', path: 'x.yaml' }]) {
  const calls: Call[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input); const method = init?.method || 'GET'
    calls.push({ method, url, contentType: (init?.headers as Record<string, string> | undefined)?.['Content-Type'], raw: init?.body ? String(init.body) : undefined })
    const answer = ([status, body]: [number, unknown]) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
    if (method === 'POST' && url.startsWith('/api/workflows/import/n8n')) return answer(convert)
    if (method === 'PUT' && url.startsWith('/api/workflows/')) return answer(save)
    return new Response('{}', { status: 404 })
  }) as typeof fetch
  return calls
}

async function convertPasted(name?: string) {
  render(<ImportN8N project="acme" onClose={() => {}} />)
  fireEvent.change(screen.getByLabelText('n8n workflow JSON'), { target: { value: n8n } })
  if (name) fireEvent.change(screen.getByLabelText('Workflow name (optional)'), { target: { value: name } })
  fireEvent.click(screen.getByText('Convert'))
}

describe('Import from n8n', () => {
  test('convert shows the YAML, the count and the warnings, and saves nothing', async () => {
    const calls = mockApi([200, converted])
    await convertPasted('order-sync')
    await waitFor(() => expect(screen.getByTestId('n8n-yaml').textContent).toBe(yaml))
    expect(screen.getByTestId('n8n-count').textContent).toContain('3 nodes → 2 steps')
    const warnings = screen.getByTestId('n8n-warnings')
    expect(warnings.textContent).toContain('Review before running')
    expect([...warnings.querySelectorAll('li')].map(li => li.textContent)).toEqual(converted.warnings)
    // the n8n export goes up as it is, with the name in the query
    expect(calls).toEqual([{ method: 'POST', url: '/api/workflows/import/n8n?name=order-sync', contentType: 'application/json', raw: n8n }])
  })

  test('no name sends no query, and no warnings shows no warning list', async () => {
    const calls = mockApi([200, { ...converted, warnings: [], nodes: 1, steps: 1 }])
    await convertPasted()
    await waitFor(() => expect(screen.getByTestId('n8n-count').textContent).toContain('1 node → 1 step'))
    expect(screen.queryByTestId('n8n-warnings')).toBeNull()
    expect(calls[0].url).toBe('/api/workflows/import/n8n')
  })

  test('a picked .json file fills the JSON field', async () => {
    mockApi([200, converted])
    render(<ImportN8N project="acme" onClose={() => {}} />)
    const file = new File([n8n], 'order-sync.json', { type: 'application/json' })
    fireEvent.change(screen.getByLabelText('n8n workflow file (.json)'), { target: { files: [file] } })
    await waitFor(() => expect((screen.getByLabelText('n8n workflow JSON') as HTMLTextAreaElement).value).toBe(n8n))
  })

  test('a server error on convert is shown, with no result', async () => {
    mockApi([400, { error: 'not an n8n workflow export: no nodes' }])
    await convertPasted()
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('not an n8n workflow export: no nodes'))
    expect(screen.queryByTestId('n8n-result')).toBeNull()
    expect(screen.queryByText('Save workflow')).toBeNull()
  })

  test('text that is not JSON is refused before any request', async () => {
    const calls = mockApi([200, converted])
    render(<ImportN8N project="acme" onClose={() => {}} />)
    fireEvent.change(screen.getByLabelText('n8n workflow JSON'), { target: { value: '{ nope' } })
    fireEvent.click(screen.getByText('Convert'))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('That is not valid JSON'))
    expect(calls).toEqual([])
  })

  test('save puts the YAML under the converted name, in the project, then opens the workflow', async () => {
    const calls = mockApi([200, converted])
    await convertPasted()
    await waitFor(() => expect(screen.getByText('Save workflow')).toBeTruthy())
    fireEvent.click(screen.getByText('Save workflow'))
    await waitFor(() => expect(location.hash).toBe('#/projects/acme/order-sync/edit'))
    const put = calls.find(c => c.method === 'PUT')!
    expect(put.url).toBe('/api/workflows/order-sync?project=acme')
    expect(JSON.parse(put.raw!)).toEqual({ yaml })
  })

  test('a definition from the converter is sent with the YAML', async () => {
    const definition = { name: 'order-sync', steps: [{ id: 'http-request', run: 'curl https://example.test' }] }
    const calls = mockApi([200, { ...converted, definition }])
    await convertPasted()
    await waitFor(() => expect(screen.getByText('Save workflow')).toBeTruthy())
    fireEvent.click(screen.getByText('Save workflow'))
    await waitFor(() => expect(calls.some(c => c.method === 'PUT')).toBe(true))
    expect(JSON.parse(calls.find(c => c.method === 'PUT')!.raw!)).toEqual({ definition, yaml })
  })

  test('a save the server refuses is shown, and the page stays put', async () => {
    mockApi([200, converted], [409, { error: 'workflow "order-sync" already exists' }])
    await convertPasted()
    await waitFor(() => expect(screen.getByText('Save workflow')).toBeTruthy())
    fireEvent.click(screen.getByText('Save workflow'))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('workflow "order-sync" already exists'))
    expect(location.hash).toBe('')
    expect(screen.getByTestId('n8n-yaml').textContent).toBe(yaml)
  })

  test('editing the JSON after converting drops the stale result', async () => {
    mockApi([200, converted])
    await convertPasted()
    await waitFor(() => expect(screen.getByTestId('n8n-result')).toBeTruthy())
    fireEvent.change(screen.getByLabelText('n8n workflow JSON'), { target: { value: n8n + ' ' } })
    expect(screen.queryByTestId('n8n-result')).toBeNull()
  })
})
