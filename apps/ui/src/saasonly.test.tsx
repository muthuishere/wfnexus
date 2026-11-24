import { afterEach, describe, expect, test } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import Identity from './components/Identity'

// SaaS-only sign-in (auth.passwordSignIn: breakglass). The server leaves the
// password provider out of GET /api/auth/providers; the card then offers the
// identity provider's button and nothing else, except at the unlinked
// break-glass address (?breakglass=1). The server-side rules are Go tests
// (internal/api/saasonly_test.go); this is the page's half.

type Call = { method: string; url: string }
const restore = globalThis.fetch
afterEach(() => {
  globalThis.fetch = restore
  history.replaceState(null, '', '/')
  cleanup()
})

const sso = { name: 'sso', type: 'oidc', kind: 'redirect' }
// Two identity providers: the card shows buttons. (With exactly one it goes
// straight through it instead, signinreturn.test.tsx.)
const corp = { name: 'corp', type: 'oidc', kind: 'redirect' }
const password = { name: 'password', type: 'password', kind: 'password' }

function fake(providers: unknown[]): Call[] {
  const calls: Call[] = []
  globalThis.fetch = ((url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    calls.push({ method, url })
    const routes: Record<string, [number, unknown]> = {
      'GET /api/whoami': [200, { authenticated: false, loopback: false, authRequired: true }],
      'GET /api/auth/providers': [200, providers],
      'POST /api/device/code': [200, { device_code: 'dc', user_code: 'BCDF-GHJK', interval: 60, expires_in: 900 }],
    }
    const [status, out] = routes[`${method} ${url}`] ?? [400, { error: 'authorization_pending' }]
    return Promise.resolve(new Response(JSON.stringify(out), { status, headers: { 'Content-Type': 'application/json' } }))
  }) as unknown as typeof fetch
  return calls
}

describe('SaaS-only sign-in', () => {
  test('breakglass: only the identity provider buttons, no password form, no terminal sign-in', async () => {
    const calls = fake([corp, sso])
    render(<Identity />)
    await screen.findByRole('button', { name: 'Sign in with sso' })
    expect(screen.queryByRole('form', { name: 'Sign in with a password' })).toBeNull()
    expect(document.querySelector('input[type=password]')).toBeNull()
    expect(document.body.textContent).not.toContain('wfx login --approve')
    expect(screen.getAllByRole('button').map(b => b.textContent)).toEqual(['Sign in with corp', 'Sign in with sso'])
    expect(calls.some(c => c.url === '/api/device/code')).toBe(false)
  })

  test('breakglass at /login?breakglass=1: the password form is there for the superadmin', async () => {
    history.replaceState(null, '', '/login?breakglass=1')
    fake([sso])
    render(<Identity />)
    await screen.findByRole('form', { name: 'Sign in with a password' })
    expect(screen.getByRole('button', { name: 'Sign in with sso' })).toBeTruthy()
    await waitFor(() => expect(document.body.textContent).toContain('wfx login --approve BCDF-GHJK'))
  })

  test('visible: the password form as before, beside the provider button', async () => {
    fake([password, sso])
    render(<Identity />)
    await screen.findByRole('form', { name: 'Sign in with a password' })
    expect(screen.getByRole('button', { name: 'Sign in with sso' })).toBeTruthy()
    await waitFor(() => expect(document.body.textContent).toContain('wfx login --approve BCDF-GHJK'))
  })

  test('nothing is shown before the server says which ways in it has', async () => {
    const noAnswer = () => {}
    let answer: (r: Response) => void = noAnswer
    globalThis.fetch = ((url: string) => {
      if (url === '/api/auth/providers') return new Promise<Response>(r => { answer = r })
      return Promise.resolve(new Response(JSON.stringify({ authenticated: false, loopback: false, authRequired: true }), { status: 200 }))
    }) as unknown as typeof fetch
    render(<Identity />)
    await waitFor(() => expect(answer).not.toBe(noAnswer))
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByRole('form', { name: 'Sign in with a password' })).toBeNull()
    answer(new Response(JSON.stringify([corp, sso]), { status: 200 }))
    await screen.findByRole('button', { name: 'Sign in with sso' })
    expect(screen.queryByRole('form', { name: 'Sign in with a password' })).toBeNull()
  })
})
