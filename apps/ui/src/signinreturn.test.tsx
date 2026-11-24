import { afterEach, beforeEach, describe, expect, test } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import Identity from './components/Identity'
import { api } from './api'
import { nav, RETRY_WINDOW_MS } from './lib/signin'

// Sign-in comes back to the same page (lib/signin.ts, server: signinreturn.go).
// A signed-out deep link with exactly one identity provider goes straight
// through it with return=<this page>; so does a session that expires under the
// page (a 401). Once: a second 401 inside the window shows the card. Never from
// the break-glass page.

const restore = globalThis.fetch
const realAssign = nav.assign
let went: string[] = []
beforeEach(() => {
  went = []
  nav.assign = (url: string) => { went.push(url) }
  sessionStorage.clear()
})
afterEach(() => {
  globalThis.fetch = restore
  nav.assign = realAssign
  history.replaceState(null, '', '/')
  sessionStorage.clear()
  cleanup()
})

const sso = { name: 'sso', type: 'oidc', kind: 'redirect' }
const corp = { name: 'corp', type: 'oidc', kind: 'redirect' }
const password = { name: 'password', type: 'password', kind: 'password' }
const start = (name: string, ret: string) => `/api/auth/oauth/${name}/start?return=${encodeURIComponent(ret)}`

function fake(providers: unknown[], whoami: unknown = { authenticated: false, loopback: false, authRequired: true }) {
  globalThis.fetch = ((url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    const routes: Record<string, [number, unknown]> = {
      'GET /api/whoami': [200, whoami],
      'GET /api/auth/providers': [200, providers],
      'GET /api/users': [401, { error: 'session expired' }],
      'POST /api/device/code': [200, { device_code: 'dc', user_code: 'BCDF-GHJK', interval: 60, expires_in: 900 }],
    }
    const [status, out] = routes[`${method} ${url}`] ?? [400, { error: 'authorization_pending' }]
    return Promise.resolve(new Response(JSON.stringify(out), { status, headers: { 'Content-Type': 'application/json' } }))
  }) as unknown as typeof fetch
}

describe('sign-in returns to the same page', () => {
  test('a signed-out deep link with one identity provider goes through it, with the page as return', async () => {
    history.replaceState(null, '', '/?tab=runs#/projects/acme/workflows/demo%2Fchecks')
    fake([sso])
    render(<Identity />)
    await waitFor(() => expect(went).toEqual([start('sso', '/?tab=runs#/projects/acme/workflows/demo%2Fchecks')]))
    expect(screen.queryByRole('alert')).toBeNull()
  })

  test('several providers, or the password form: buttons, each carrying the return', async () => {
    history.replaceState(null, '', '/#/runs/abc')
    fake([corp, sso])
    render(<Identity />)
    fireEvent.click(await screen.findByRole('button', { name: 'Sign in with corp' }))
    expect(went).toEqual([start('corp', '/#/runs/abc')])
    cleanup(); went = []
    fake([password, sso])
    render(<Identity />)
    fireEvent.click(await screen.findByRole('button', { name: 'Sign in with sso' }))
    expect(went).toEqual([start('sso', '/#/runs/abc')])
  })

  test('the break-glass page never redirects', async () => {
    history.replaceState(null, '', '/login?breakglass=1')
    fake([sso])
    render(<Identity />)
    await screen.findByRole('form', { name: 'Sign in with a password' })
    expect(went).toEqual([])
  })

  test('a 401 redirects once; a second 401 inside the window shows the card instead of looping', async () => {
    history.replaceState(null, '', '/#/projects/acme')
    fake([sso], { authenticated: true, kind: 'user', name: 'ana', authRequired: true })
    const first = render(<Identity />)
    await screen.findByText('ana')
    await act(async () => { await api.users().catch(() => {}) })
    await waitFor(() => expect(went).toEqual([start('sso', '/#/projects/acme')]))

    // Back from the provider, the session is still refused: the page loads
    // again and the next 401 is inside the window.
    first.unmount()
    render(<Identity />)
    await screen.findByText('ana')
    await act(async () => { await api.users().catch(() => {}) })
    await screen.findByRole('button', { name: 'Sign in with sso' })
    expect(went).toHaveLength(1)
  })

  test('after the window a 401 redirects again', async () => {
    sessionStorage.setItem('wfx.signin.redirectedAt', String(Date.now() - RETRY_WINDOW_MS - 1000))
    history.replaceState(null, '', '/#/x')
    fake([sso])
    render(<Identity />)
    await waitFor(() => expect(went).toEqual([start('sso', '/#/x')]))
  })

  test('without storage it shows the card rather than risk a loop', async () => {
    const real = Storage.prototype.setItem
    Storage.prototype.setItem = () => { throw new Error('denied') }
    try {
      fake([sso])
      render(<Identity />)
      await screen.findByRole('button', { name: 'Sign in with sso' })
      expect(went).toEqual([])
    } finally {
      Storage.prototype.setItem = real
    }
  })
})
