# Deployment note — where authentication comes from (ADR 0017)

The server decides whether authentication applies from **its own bind address**,
once, at construction. There is no setting that changes it, and the absence of
that setting is itself the requirement.

| bind | users | behaviour |
|---|---|---|
| `127.0.0.1:8090` (the default) | any | **auth ABSENT.** No identity on the request, no anonymous user row, no default password. |
| anything else | zero | **REFUSES TO SERVE.** Prints a one-time admin credential and exits; start it again and it serves. |
| anything else | one or more | **auth REQUIRED.** Every `/api` request resolves a user or a worker subject, or is refused. |

One line in the boot log states which of the three it is (`auth: ABSENT …` /
`auth: REQUIRED …`), and the refusal is printed to stdout, not to the log.

The default bind is already `127.0.0.1:8090`
(`apps/api/internal/config/config.go:190`). The container and k8s manifests
state `WFX_ADDR=:8090` themselves — a deployment listens widely because it says
so, and it must therefore have an administrator.

## Two honest gaps

1. **A reverse proxy in front of a loopback bind re-exposes an unauthenticated
   API.** No bind-address rule can see that tunnel; it is the operator's own.
   If you put a proxy in front of wfx, bind wfx off loopback and let it require
   a subject — do not proxy to a loopback bind and rely on the proxy for auth.
2. **`127.0.0.1` is shared by every local user and every process on the box.**
   "Loopback" therefore means "this machine is the trust boundary". That is the
   single-machine premise, stated rather than assumed.

## Behind a reverse proxy: trusted proxies

The per-address sign-in limit keys on the connecting address. Behind a proxy
that is the proxy, so every client would share one limit, and one person failing
logins would lock everyone out of password sign-in. Name the proxies with
`trustedProxies` (config file) or `WFX_TRUSTED_PROXIES` (comma separated CIDRs or
addresses); only then is `X-Forwarded-For` read, from the right, skipping trusted
hops. The default trusts none, and a catch-all (`0.0.0.0/0`, `::/0`) is refused.
A server bound off loopback with none set logs a warning at startup.

- **Kamal / kamal-proxy:** trust the Docker network the proxy reaches the
  container on (`WFX_TRUSTED_PROXIES=<the kamal network's subnet>`, read with
  `docker network inspect kamal --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'`),
  plus the CDN's published ranges if a CDN is in front of kamal-proxy, e.g.
  `WFX_TRUSTED_PROXIES=<kamal subnet>,198.51.100.0/24`.
- **Kubernetes:** the ingress controller's pod CIDR (`server.trustedProxies`
  in the Helm chart).

## Logging in

`wfx login --url <host>` uses the OAuth 2.0 Device Authorization Grant
(RFC 8628): it prints a code and polls, binds no port and opens no browser, so
it works over SSH, inside a container and inside another agent's session. The
human approves at `<host>/device`. Credentials live in
`~/.config/wfx/contexts.json`, mode `0600`; a group- or world-readable one is
refused, not warned about. `wfx logout` revokes at the host and removes the
local entry — and removes it even when the host is unreachable.

## SaaS-only sign-in: `auth.passwordSignIn: breakglass`

The hosted install signs people in through our SaaS identity provider only,
the same rule as our other products. One setting does it:

```yaml
auth:
  passwordSignIn: breakglass   # or WFX_PASSWORD_SIGNIN=breakglass; default: visible
  providers:
    - name: deemwar            # the SaaS OIDC provider, orgClaim/roleClaim/roleMap (ADR 0035)
      type: oidc
      ...
```

`visible` (the default) is the behaviour every install had before: the
password form is offered beside any provider. Any other value refuses to
start, so a typo never silently means `visible`.

Under `breakglass`:

| what | behaviour |
|---|---|
| `GET /api/auth/providers` | lists the redirect providers (oidc, google, github) only. No `password`, and no password-checking provider (ldap, mock-ldap). |
| the sign-in page | one "Sign in with &lt;provider&gt;" button per provider; no username/password form and no terminal sign-in. |
| `POST /api/auth/password` | still answers, but signs in a **superadmin only**. Any other local account, and any ldap / mock-ldap sign-in, gets exactly the bad-credentials answer (same status, same body) and makes no account. |
| `POST /api/users` (Users page, `wfx user add`) | 403: "users come from the identity provider". |
| `POST /api/users/{name}/password` | 403 for anyone but a superadmin: only a superadmin may hold a password. |
| `wfx login` (device grant) | unchanged: approved from a browser signed in through the provider, or by the break-glass superadmin. |

What can still create an account: a sign-in through a configured provider,
and the first boot (`identity_boot.go`; and on a loopback install, which this
is not, the first device approval). There is no self-signup route; the test
`TestSaaSOnlyTheAccountCreatorsAreKnown` fails if a new place that creates a
user appears, and `TestSaaSOnlyNoRouteCreatesAnAccount` calls every write
route of the real router and checks that none makes one.

The server logs one line at start saying how many providers people sign in
through, and a WARNING if `breakglass` is set with no provider enabled (then
only the superadmin can get in, by password).

### Day-to-day administration comes from SaaS

People, their organization and their role (org-admin or member) come from the
identity provider on every sign-in (ADR 0035): add, remove or change a person
in SaaS (`dsaas`), not here. There are no local users to manage. Project and
workflow roles inside a person's organization (`wfx member add`) are still
granted here.

Do **not** make a SaaS-signed-in account superadmin (`wfx user role NAME
superadmin`): the SaaS provider sets `orgClaim`, and ADR 0035 refuses a
superadmin through an organization provider (401, and its sessions stop being
served), so that command locks the person out. Until a `superadminClaim` is
built (docs/proposals/saas-superadmin-claim.md), the break-glass `admin` is
the only superadmin, and superadmin-only work (global state, module installs,
channel adapters, operator routes) goes through break-glass.

### Break-glass: when SaaS sign-in is down

The first-boot account `admin` is the install's superadmin and the only
account with a password. Its password is kept in sec as
`wfnexus-hosted@production:WFNEXUS_ADMIN_PASSWORD`; the server never reads that
variable, it is where the operator keeps the value. Only the operators with
access to that sec project have it.

- **Browser:** open `https://<host>/login?breakglass=1`. The page is not linked
  from anywhere; it shows the password form (and the terminal sign-in) beside
  the provider button. Sign in as `admin`.
- **CLI:** the password goes in through the environment, never an argument:

  ```sh
  sec run wfnexus-hosted@production:WFNEXUS_ADMIN_PASSWORD=WFX_PASSWORD -- \
    wfx login --url https://<host> --user admin
  ```

After using it: fix what was broken, sign out (`wfx logout`), and rotate the
password (`wfx user passwd`, then store the new value under the same sec name)
if it was used anywhere but an operator's own machine. Each sign-in is in the
request log.

## Sign-in returns to the page it started from

`GET /api/auth/oauth/{provider}/start?return=<path>` brings a successful
sign-in back to that path (`internal/api/signinreturn.go`). Only a same-origin
path is accepted: it must start with a single `/`, and no decoding of it may
contain `//`, `/\`, a backslash, a scheme or a control character (`%2F%2F`,
`%5C`, `%0d%0a`, double-encoded forms); it is normalised (`/a/../b` is `/b`)
and capped at 2048 bytes. Anything else becomes `/`, never an error. The value
travels inside the signed sign-in ticket, so nothing between start and
callback can change it; a failed callback answers as before. The device grant,
the CLI and the password break-glass are unchanged.

The UI (`apps/ui/src/lib/signin.ts`): signed out with exactly one identity
provider and no password form (SaaS-only), the page goes straight through that
provider with `return=` set to the current path, query and hash route; with
several providers, or the password form, each button carries the return. A 401
from any call does the same, once: the redirect is remembered in
sessionStorage for 60 seconds, and a second 401 inside that window shows the
sign-in card instead of looping (no storage: the card, never a redirect).
`/login?breakglass=1` never redirects.

### What `task e2e` should cover once wfnexus is registered with SaaS

Against the real SaaS provider (staging tenant, a test member and a test
org-admin; credentials through `sec`, never in the repo):

1. Signed out, open `https://<host>/#/projects/<p>/workflows/<w>?tab=runs`:
   the browser lands on SaaS sign-in, and after it on exactly that URL,
   signed in, with whoami showing the org tenant and role from `roleMap`.
2. Expire the session (revoke the token server side): the next API call's
   401 goes through SaaS once and returns to the same page; with SaaS sign-in
   made to fail, the second 401 shows the card, no redirect loop.
3. `start?return=//evil.example` and `start?return=%2F%2Fevil.example`
   complete sign-in and land on `/`.
4. `/login?breakglass=1` shows the password form and does not redirect; the
   break-glass `admin` signs in there and with `wfx login --user admin`.
5. `wfx login` (device grant) approved from the SaaS-signed-in browser.

A scripted HTTP client must send its own `User-Agent`: Cloudflare in front of
SaaS blocks Python urllib's default one (`Python-urllib/3.x`), which shows up
as a 403 that looks like an auth failure.
