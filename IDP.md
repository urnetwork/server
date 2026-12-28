# URnetwork as an OAuth 2.1 / OpenID Connect identity provider

URnetwork becomes an identity provider. The immediate driver is the MCP server:
the Claude Connectors Directory requires OAuth 2.0 for authenticated services,
and the MCP specification requires an MCP server to act as an OAuth 2.1
resource server. The same authorization server makes every other first-party
surface (ur.io, the apps) able to authenticate against one issuer instead of
against the ad-hoc auth-code flow.

Today URnetwork is only an OAuth *client* — it consumes Apple and Google SSO via
`AuthLoginArgs.AuthJwt`. It has never been an issuer. This document is the design
for becoming one.

## 1. Roles

| Role | Who | Where |
|---|---|---|
| Authorization server | URnetwork | `https://auth.bringyour.com` |
| Authorization endpoint (user-facing) | ur.io web app | `https://ur.io/authorize` |
| Resource server | the MCP server | `https://mcp.bringyour.com` |
| Client | Claude, and any other MCP client | — |

The authorization endpoint deliberately lives on a **different origin** from the
issuer. The consent page must reuse the logged-in session, and that session is
held in browser storage on the ur.io origin. Browser storage is origin-scoped
and the two are different apex domains, so neither `localStorage` nor cookies
can cross from `auth.bringyour.com` to `ur.io`. RFC 8414 lets the metadata
declare an `authorization_endpoint` on any origin, so the issuer identity stays
`auth.bringyour.com` while the user-facing page stays where the session is.

## 2. Identity model

A token represents **a user, acting on one network**.

- `sub` is the user id.
- `network_id` is a separate claim, bound at authorization time.

The network is bound at authorization rather than resolved per request. A token
must never silently follow the user to a different network — for example if the
user later administers a second one. `getNetworkIdForUser` selects on
`network.admin_user_id` and returns the first row, so per-request resolution
would be ambiguous as soon as that happens.

`principal` carries through from the authorizing session and identifies the
user. `roles` carries through as well, but in practice is empty: roles are only
assigned at client or auth-code creation, and an ordinary ur.io login carries
none. Guest networks cannot authorize at all — a guest must upgrade first,
because every scope that matters bills a network.

## 3. Signing keys: the hard security boundary

**OAuth tokens are signed with keys that are disjoint from the ByJwt keys.**
This is a security boundary, not a convention.

`jwt.ParseByJwt` parses with `gojwt.WithoutClaimsValidation()` and verifies
against the entire key set. It validates no registered claims — not `aud`, not
`iss`, and **not `exp`**. If an OAuth access token were signed with a ByJwt key,
then a token scoped to `mcp:read` would verify as a full, unscoped, effectively
non-expiring platform credential on every API route. Disjoint key sets make that
impossible rather than merely disallowed.

Consequences that must hold:

- An OAuth signer key must **never** appear in `jwt.yml` `tls_key_paths`.
- OAuth signer keys are purpose-generated EC P-256 keys, not domain TLS keys.
  Reusing a TLS key would be cross-protocol key reuse and would couple token
  signing to the ACME renewal pipeline.
- `oauth.VerifyAccessToken` requires an expected audience. There is no
  audience-free entry point, so a resource server cannot accidentally accept
  another resource's token.
- Unlike `ParseByJwt`, OAuth verification validates every registered claim:
  issuer, audience, and a required expiry.

`server/oauth/token_test.go:TestAccessTokenIsNotAByJwt` asserts the boundary
directly: the ByJwt key set must fail to verify an OAuth token.

### Key management

Keys live in the shared vault alongside TLS, under a dated version directory:

```
vault/all/oauth/<Y.M.D>/<kid>.key           # active
vault/all/oauth.pending/<Y.M.D>/<kid>.key   # staged, not yet signing
```

The oauth runtime config (issuer, authorization endpoint, signer keys) lives in
the `oauth` block of the env vault `auth.yml`, beside the byjwt gates. It
references a key as `oauth/<kid>.key`; the vault resolver's `versionLookup`
expands the version directory, so the reference never names one.

The `kid` is the RFC 7638 JWK thumbprint of the public key. It is derived from
the key rather than assigned, so the file name, the `auth.yml` entry, the
JWT header, and the JWKS entry cannot drift apart. The loader recomputes the
thumbprint at startup and refuses to start on a mismatch — a mismatch would
publish a JWKS that cannot verify the tokens actually being signed.

Generate with:

```
warpctl oauth keygen <env>
```

which writes to `oauth.pending`.

**Rollout order matters more than for TLS.** A host told to sign with a key it
does not have cannot serve, and a host missing a key another host is already
signing with cannot verify those tokens. So:

1. deploy (xops edges) so every host has the pending key —
   `playbook-edges.yml` merges `oauth.pending` into `oauth` during vault staging,
   mirroring `tls.pending`
2. run `warpctl oauth promote <env>`, which moves `all/oauth.pending/...` into
   `all/oauth/...` and adds the key to the **top** of `oauth.signer_keys` in the
   env vault `auth.yml`
3. deploy again so hosts begin signing with it
4. keep the previous key listed until every token it signed has expired

`signer_keys` is newest-first: the first entry signs, and every entry is
published in the JWKS so tokens signed before a rotation keep verifying. Because
access tokens live one hour, a rotated key can be dropped the day after.

## 4. Tokens

| Token | Lifetime | Format | Audience |
|---|---|---|---|
| Access token | 1 hour | signed JWT (ES256) | the resource, e.g. `https://mcp.bringyour.com` |
| Refresh token | 90 days, sliding | opaque, hashed at rest | — |
| ID token | 1 hour | signed JWT (ES256) | the `client_id` |
| Authorization code | 1 minute | opaque, single use | — |

Access tokens are short so that revoking a refresh token takes effect quickly.
Refresh tokens are the long-lived, revocable half: opaque random values stored
hashed in Postgres, so revocation and the sliding window actually work. A JWT
refresh token could not be revoked, given there is no deny list.

Access-token verification is a signature, issuer, audience, and expiry check
with no database read, which keeps the stateless MCP hot path free of a lookup.

Refresh tokens **rotate**: each use issues a new one and retires the old. Reuse
of a retired token is treated as theft — the entire token family is revoked.
This is the OAuth 2.1 recommendation for public clients, which Claude Desktop
and the CLI are. A rotation writes the successor and signs its tokens in the
transaction that retires the old token, so a refresh that fails, or whose
client hangs up, before it commits leaves the old token usable, and one that
commits keeps its answer for the client's exact resend.

An authorization code is **single use**: a second presentation is refused with
`invalid_grant`. The one exception is an exact resend of the exchange that
redeemed it, as a client sends when the answer was lost: the same client,
redirect URI, resource and PKCE verifier, from the same /29 (IPv4) or /56
(IPv6) network, within 60 seconds, while the account's credentials are
unchanged and the refresh token in the answer is unused. That resend gets the
first answer again, the same tokens, never new ones (`oauth/code_replay.go`).
A code minted without a PKCE challenge is never answered twice. The tokens are
issued in the transaction that redeems the code, so an exchange that fails
before it commits leaves the code redeemable.

A code used twice **revokes** what it issued (RFC 6749 §4.1.2): a second
presentation that proves what the first proved (the same client, redirect URI
and resource, and the PKCE verifier, or for a code minted without a challenge
the confidential client's secret) but is not an exact resend revokes the
refresh token family the exchange issued, so the first answer's refresh token
and its successors stop working. The exact-resend check comes first, so an
exact resend is never revoked. A presentation that does not prove as much,
such as a code taken without its verifier, is refused and revokes nothing. The
code records its family in `oauth_authorization_code.refresh_family_id`; a
code whose exchange issued no refresh token has nothing to revoke. While the
store of kept answers cannot be read, whether a presentation is the client's
exact resend is unknown, so one that proves the verifier is refused and
revokes nothing.

ID tokens are addressed to the client and are never presented to a resource
server. They carry `at_hash` binding them to the access token issued alongside
(OpenID Connect Core 3.1.3.6).

## 5. Scopes

Deliberately minimal. One scope for reads, a separate one for the egress tool
because that provisions billed clients, and one for the enclave's tools because
they bill the network or bind it — so a caller can be granted lookups without
being granted spend.

| Scope | Grants |
|---|---|
| `mcp:read` | `providerLocations` |
| `mcp:fetch` | `fetch` — provisions a billed egress client; retired at the Bot launch |
| `mcp:enclave` | `enclave_create`, `enclave_stop`, `disclosure_ack` — start, stop and acknowledge for the network's MCP enclave |
| `openid` | an ID token |
| `offline_access` | a refresh token |

`mcp:fetch` goes with the `fetch` tool at the Bot launch (mmm/outbound/PLAN.md
Q-OB-23; QD-1498), behind one setting, `oauth.McpScopeSettings.FetchEnabled`,
on until then (`oauth/mcp_scopes.go`). With it off, neither metadata document
lists the scope, a request's `mcp:fetch` is dropped as an unknown scope is, every
token issued leaves it out, an earlier grant's refreshes included, and the MCP
server reads a token's `mcp:fetch` as absent.

The protected resource metadata names the scopes of the tools the server lists
and no other, since a client asks its user for every one of them. The enclave's
tools are listed with the catalog, so `mcp:enclave` is there unless `mcp.yml`'s
`catalog: false` stops the list (`oauth/mcp_catalog.go`). The authorization
server accepts it either way.

`offline_access` is **never** advertised in the protected resource metadata or
in a `WWW-Authenticate` challenge: per the MCP spec it is not a resource
requirement.

## 6. Discovery documents

| Document | Host | Spec |
|---|---|---|
| `/.well-known/oauth-protected-resource` | `mcp.bringyour.com` | RFC 9728 — **MUST** for MCP servers |
| `/.well-known/oauth-authorization-server` | `auth.bringyour.com` | RFC 8414 |
| `/.well-known/openid-configuration` | `auth.bringyour.com` | OpenID Connect Discovery 1.0 |
| `/.well-known/jwks.json` | `auth.bringyour.com` | the signer public keys |

The MCP spec requires *at least one* of RFC 8414 or OIDC Discovery, but requires
clients to support both. We publish both.

The authorization server metadata must set
`authorization_response_iss_parameter_supported: true` and the authorization
response must actually include `iss` (RFC 9207), including on error responses.

The issuer must not end in a slash: clients compare it verbatim, and RFC 9207
forbids normalizing before comparison. `oauth.Config()` rejects a trailing slash
at startup.

## 7. Endpoints

| Endpoint | Host | Purpose |
|---|---|---|
| `GET /authorize` | ur.io | consent UI; mints the authorization code |
| `POST /oauth/token` | auth | code → tokens; refresh → tokens |
| `POST /oauth/register` | auth | dynamic client registration (RFC 7591) |
| `POST /oauth/revoke` | auth | token revocation (RFC 7009) |
| `GET /oauth/userinfo` | auth | OIDC UserInfo |

## 8. Client registration

Three mechanisms, in the priority the spec defines:

1. **Client ID Metadata Documents** (preferred). The `client_id` is an HTTPS
   URL; the authorization server fetches the metadata from it. Deprecates DCR.
2. **Dynamic Client Registration** (RFC 7591). Supported for backwards
   compatibility; deprecated by the spec.
3. **Pre-registered** clients.

CIMD means the authorization server fetches an arbitrary attacker-supplied
HTTPS URL. That is an SSRF vector *inside the API* and gets the same treatment
as the MCP `fetch` tool: refuse private, loopback, and link-local targets;
bound redirects, response size, and time; and cache by URL so a `client_id` is
not refetched on every authorization. DCR's open registration endpoint is rate
limited.

Native clients (Claude Desktop, the CLI, other MCP apps) use loopback redirect
URIs, or any well formed private-use scheme (RFC 8252 §7.1, RFC 3986 §3.1),
with or without a dot, so a new client's scheme needs no server change. The
authorization server accepts `http://127.0.0.1:<port>/...` and those schemes
for clients whose `application_type` is native, and requires HTTPS otherwise.
The consent page sends the browser to the redirect URI, so the schemes a
browser handles itself (`javascript:`, `data:`, ...), schemes that load another
URL, operating system action schemes (`intent:`, `ms-*`, `tel:`, `mailto:`,
...), URnetwork's own app schemes and scheme-less forms are refused, at
registration and again on every authorization and token request
(`oauth/redirect_uri.go` lists them, with the reasons). PKCE S256 keeps a code
that reaches another app with the same scheme from being exchanged.

## 9. Authorization flow

1. The client requests the MCP server without a token.
2. The MCP server answers `401` with
   `WWW-Authenticate: Bearer resource_metadata="https://mcp.bringyour.com/.well-known/oauth-protected-resource", scope="..."`.
3. The client reads the protected resource metadata, finds the authorization
   server, and reads its metadata.
4. The client resolves a `client_id` (CIMD / DCR / pre-registered), generates
   PKCE parameters, and records the expected issuer.
5. The client opens `https://ur.io/authorize?...` with `code_challenge`,
   `resource`, `scope`, and `state`.
6. ur.io reuses the logged-in session if there is one, otherwise renders the
   existing login options (email/phone, SSO, wallet, password). **Consent is
   always shown for a client that has not been approved for these scopes**, even
   when the user is already signed in — silent approval of a third party is a
   confused-deputy risk and would fail directory review.
7. On approval, ur.io posts to the authorization server, which mints a single-use
   authorization code bound to `client_id`, `redirect_uri`, `code_challenge`,
   `resource`, `scope`, user, and network.
8. The user agent is redirected back with `code`, `state`, and `iss`.
9. The client exchanges the code at `/oauth/token` with `code_verifier` and
   `resource`, receiving an access token (audience = `resource`), a refresh
   token if `offline_access` was granted, and an ID token if `openid` was.

Consent is remembered per (user, client, scope set) so re-authorization is
silent when nothing new is being requested. A credential rotation (a password
reset, a sign-out-all) ends every grant of the user: the remembered consents,
unredeemed codes and refresh tokens (`oauth/grant_revoke.go`). A "connected
apps" screen in ur.io that lists grants and revokes them is still to come.

## 10. The MCP server as a resource server

The MCP server wraps its handler in the SDK's `auth.RequireBearerToken`, which
emits the correct `401` and `WWW-Authenticate` challenge, and serves the RFC
9728 document with `auth.ProtectedResourceMetadataHandler`. The verifier checks
signature, issuer, expiry, and that `aud` is exactly
`https://mcp.bringyour.com`.

Scopes map to tools: `providerLocations` requires `mcp:read`, `fetch` requires
`mcp:fetch`. An insufficient scope returns `403` with
`WWW-Authenticate: Bearer error="insufficient_scope", scope="...", resource_metadata="..."`.

Internally the verified token is turned into an in-memory `ByJwt` carrying the
token's user and network, so the model layer (`AuthNetworkClient`,
`FindProviderLocations`) is untouched. That synthesized value is never signed
and never leaves the process.

### Cut-over

The MCP endpoint **stops accepting** network JWTs and `urn_` API keys. The MCP
spec is explicit: a server must only accept tokens issued by its own
authorization server, and must not accept or transit any other tokens. This is a
hard cut, not a migration — the MCP server is `0.0.1-beta.1`.

`docs/mcp/SKILL.md` must be rewritten: it currently instructs agents through the
auth-code → JWT → `Authorization: Bearer` flow, which will stop working.

## 11. Schema

| Table | Purpose |
|---|---|
| `oauth_client` | registered clients: CIMD-resolved, DCR-registered, or pre-registered; a confidential client's secret hash |
| `oauth_authorization_code` | single-use codes bound to PKCE, redirect, resource, scope, user, network |
| `oauth_refresh_token` | hashed opaque refresh tokens, with family id for rotation and reuse detection |
| `oauth_consent` | remembered (user, client, scope set) approvals |

## 12. Deployment prerequisites

- DNS for `auth.bringyour.com`: in place since 2026-11-29, a CNAME to
  `api.bringyour.com`
- a TLS certificate covering it: the current certificate's SAN list names
  `auth.bringyour.com`
- a load-balancer route to whichever service serves the authorization endpoints:
  the load balancers send `auth.bringyour.com` to the api, which answers the
  authorization server metadata with 200 and issuer `https://auth.bringyour.com`
  on each IPv4 load balancer
- at least one signer key generated, staged through `oauth.pending`, and listed
  in the env vault `auth.yml` (`warpctl oauth keygen` + `warpctl oauth promote`)

The issuer is baked into every issued token and published in the discovery
documents. Changing it later invalidates every outstanding token, so it is
settled before the first token is issued.

## 13. Security considerations

- **Key-set disjointness** (§3) is the load-bearing property. Guard it with the
  test, and never add an OAuth key to `jwt.yml`.
- **Audience binding** — a resource server accepts only tokens minted for it
  (RFC 8707). Verification requires naming the audience.
- **PKCE is mandatory for public clients** (OAuth 2.1). No implicit grant.
  A confidential client (registered with `token_endpoint_auth_method`
  `client_secret_basic` or `client_secret_post`, web redirects only) is checked
  against its PKCE challenge when it sends one; a code it gets without one is
  redeemable only with its secret. Integration platforms such as Zapier
  register this way. The secret is returned once at registration and stored
  only as its SHA-256 hash (`oauth_client.client_secret_hash`).
- **Defaults for generic clients** — a request without `resource` is for the
  MCP resource, and one without `scope` gets the client's registered scope,
  else the scopes the MCP resource names (section 5) and `offline_access`.
- **Issuer validation** — emit `iss` on authorization responses and advertise
  it, so clients can defend against mix-up attacks.
- **CIMD fetching is SSRF-exposed** (§8) and hardened accordingly.
- **Refresh reuse is treated as theft** — the family is revoked.
- **A code is single use** — only an exact resend of the exchange that
  redeemed it, which proves the same PKCE verifier from the same network within
  a minute, is answered, and with the tokens already issued (§4). Any other
  presentation that proves the verifier revokes the grant the code issued. A
  code taken without its verifier is refused and revokes nothing; the answer
  kept for the resend is sealed under the code and the verifier, which no store
  keeps.
- **Consent is never silently granted** to a client that has not been approved
  for the requested scopes.
- **A client's name proves nothing** — a DCR or CIMD client names itself, so
  the consent page labels every client URnetwork did not pre-register as an
  unverified third party and names where approving sends the user. Its
  `client_uri` and `logo_uri` are shown only on its redirect's site, and a
  name that reads as URnetwork's own is refused (`oauth/client_trust.go`).
- **Only a sign-in approves** — the consent endpoints refuse an API key and a
  client token.
- **A credential rotation ends grants** — and a grant approved before the
  user's latest rotation is refused at code exchange and refresh.
- **Secrets never travel in prompts or tool results.** The MCP `fetch` tool's
  sealed cookie jar and the OAuth tokens are separate concerns, but the same
  rule applies to both.
