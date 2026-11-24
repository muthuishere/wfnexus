// Signing in through the identity provider and coming back to the same page.
//
// A signed-out deep link, and a session that expires under a page (a 401 from
// any call, api.ts), both land on the sign-in card. When the server offers
// exactly one identity provider and no password form (SaaS-only), the card
// does not wait for a click: it sends the browser through that provider with
// return=<this page>, and the server brings it back there (signinreturn.go
// checks it is a same-origin path).
//
// It never loops: the redirect is remembered for RETRY_WINDOW_MS, and a second
// one inside that window shows the card instead. It never leaves the unlinked
// break-glass page (?breakglass=1).
import type { LoginProvider } from '../api'

export const RETRY_WINDOW_MS = 60_000
const MARKER = 'wfx.signin.redirectedAt'

/** Navigation, a seam so a test can see where the page would go. */
export const nav = { assign: (url: string) => location.assign(url) }

/** This page as the server's return= wants it: path, query and the hash route. */
export function currentReturn(): string {
  return location.pathname + location.search + location.hash
}

/** Where a provider's button (or the automatic redirect) sends the browser. */
export function oauthStartURL(name: string, ret: string = currentReturn()): string {
  return `/api/auth/oauth/${encodeURIComponent(name)}/start?return=${encodeURIComponent(ret)}`
}

/** The unlinked break-glass address: ?breakglass=1 on any page. */
export function breakglassRequested(): boolean {
  return new URLSearchParams(location.search).get('breakglass') === '1'
}

/** The one provider to go through without asking: only when the server lists
 *  no password form and exactly one identity provider. */
export function autoProvider(providers: LoginProvider[]): string | null {
  if (providers.some(p => p.name === 'password')) return null
  const redirects = providers.filter(p => p.kind === 'redirect')
  return redirects.length === 1 ? redirects[0].name : null
}

function readMarker(): number {
  try { return Number(sessionStorage.getItem(MARKER)) || 0 } catch { return 0 }
}
function writeMarker(now: number) {
  try { sessionStorage.setItem(MARKER, String(now)) } catch { /* no storage: the window check then never holds, see below */ }
}

/** Sends the browser through provider and back to this page, unless that
 *  already happened within the window or this is the break-glass page.
 *  Reports whether it redirected. Without storage it never redirects: a
 *  redirect it could not remember is one it could repeat forever. */
export function redirectToSignIn(provider: string, now: number = Date.now()): boolean {
  if (breakglassRequested()) return false
  const at = readMarker()
  if (at && now - at >= 0 && now - at < RETRY_WINDOW_MS) return false
  writeMarker(now)
  if (readMarker() !== now) return false
  nav.assign(oauthStartURL(provider))
  return true
}
