# Design note: a SaaS platform superadmin claim becomes the WFNexus superadmin

Status: proposed, not implemented. Date: 2026-11-24. Builds on ADR 0035 and
`auth.passwordSignIn: breakglass` (docs/deployment-auth.md).

## The conflict

The next step maps a SaaS **platform** superadmin (someone who runs the SaaS
itself) to the WFNexus superadmin, so day-to-day operator login is SaaS too
and the password stays break-glass only. ADR 0035 forbids exactly that today:
"No superadmin through an organization provider, ever." A superadmin signing
in through a provider that sets `orgClaim` is refused (401), and a session
such an account holds stops being served. The SaaS provider is an
organization provider, so the operator cannot sign in through it.

The rule exists because an organization's identity provider must not control
operator login: anyone who can edit a tenant's roles in the IdP would become
superadmin of the whole server. Relaxing it in general would reopen that.

## Proposal: an explicit, operator-declared `superadminClaim`

```yaml
providers:
  - name: deemwar
    type: oidc
    orgClaim: tenant_id
    roleClaim: roles
    roleMap: { tenant_admin: org-admin, member: member }
    superadminClaim:          # absent = today's rule, unchanged
      claim: platform_role    # a claim name
      value: platform-superadmin   # the exact value; no list, no prefix, no glob
```

1. **Off unless declared.** Without `superadminClaim`, ADR 0035's refusal
   stands word for word. Declaring it is the operator saying "this IdP speaks
   for operator login", in config, re-read at every sign-in.
2. **Verified id_token only.** The claim is read from the verified id_token,
   like `orgClaim`, never from userinfo, the request or an access token.
3. **Exact match.** A string claim equal to `value`, or an array containing it
   as an element. Case-sensitive, no trimming. Any other shape (number, object,
   empty) is "not superadmin".
4. **Superadmin replaces the organization, never adds to it.** A matching
   sign-in is unscoped (`Tenant ""`, `OrgRole ""`, as ADR 0035 already makes
   every superadmin), has no `user_tenants` row, and does not need `orgClaim`
   or `allowedOrgs` to pass. It is a separate account from the same person's
   org account (a separate subject key or name suffix), so losing the claim
   never leaves an unscoped session behind on the org account.
5. **Recorded at sign-in, checked on every request.** ADR 0035 refuses an
   org-provider superadmin on every request, where there is no id_token. So
   the sign-in that matched the claim records it server side (a row or column
   naming the provider and the claim it matched, written with the role), and
   the per-request check serves a superadmin from an org provider only with
   that record. A superadmin role set any other way (`wfx user role`, a direct
   update) on an org-provider account is still refused per request.
6. **Granted per sign-in, revoked per sign-in.** The role is set when the
   claim matches and removed at the next sign-in where it does not, with the
   same "never remove the last superadmin" lock as role sync. A session whose
   account lost the claim is refused on the next request that re-reads it.
7. **Logged.** Every grant, every refusal (claim present with the wrong value
   or shape) and every revoke writes an `auth: AUDIT` line with the provider,
   subject, claim name and value quoted. Never the token.
8. **Refused at load when unsafe:** `superadminClaim` on a provider without an
   id_token (github, ldap); an empty `claim` or `value`; `claim` equal to
   `orgClaim` or `roleClaim` (one claim must not mean both "your organization
   role" and "operator"); `defaultRole`/`groupRoles` granting superadmin beside
   it.
9. **Break-glass is unchanged.** The first-boot `admin` keeps its password at
   `/login?breakglass=1` and `wfx login --user admin`.

ADR 0035's consequence would read: "No superadmin through an organization
provider, unless that provider declares `superadminClaim`; then only an
id_token carrying that exact claim value signs in as superadmin, unscoped."

## Tests it would need

- No `superadminClaim`: a superadmin through an org provider is still refused
  (the existing `TestASuperadminThroughAnOrgProviderIsRefused` stays green).
- Matching claim (string, and array element) signs in unscoped superadmin:
  whoami role `superadmin`, tenant `""`, no `user_tenants` row, sees every tenant.
- The claim in **userinfo only** (not the id_token) does not grant.
- Wrong value, different case, a prefix/superstring, a number, an object, an
  empty string: no grant, an audit line, an ordinary org sign-in (or refusal).
- Per request: an org-provider account given superadmin without the sign-in
  record (`wfx user role`, a direct update) is still refused (401) on its
  existing session, refresh and CLI token; with the record it is served.
- Claim removed in the IdP: the next sign-in revokes superadmin; an existing
  session/refresh token of that account stops being served.
- Revoking the last superadmin through a lost claim is refused (the lock), and
  logged.
- The same person's org account and superadmin account are distinct; the org
  account never becomes unscoped.
- Config refusals at load: provider without id_token, empty claim/value,
  claim equal to `orgClaim`/`roleClaim`, `groupRoles`/`defaultRole` granting
  superadmin beside it.
- Audit: grant, refusal and revoke lines name provider, subject, claim and
  value, and never contain the id_token.
- Under `passwordSignIn: breakglass` the break-glass password sign-in still
  works for `admin` with `superadminClaim` set.
- Mutation checks: reading the claim from userinfo, a substring match, and
  skipping the unscoping each fail at least one test above.
