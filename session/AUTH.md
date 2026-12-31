# Authentication and authorization

How the server authenticates a request or a connection, and what each credential may do. This is the reference. The background lives in these documents:

- [AUTHZ1.md](../AUTHZ1.md): the route audit, its fixes and the full route table.
- [sdk/AUTHZ-CLIENT.md](../../sdk/AUTHZ-CLIENT.md): which credential the SDK sends on each call.
- [REVOKE-OPERATIONS.md](REVOKE-OPERATIONS.md): tracked sessions and revocation.
- [EMBED1.md](../EMBED1.md): the Embed plan.

State as of 2026-11-18. What the sidecar's P0 auth fix adds (DESIGN.md §7.4) is marked below. M0 built it log-only behind `p0_enforce` (§8); since M1 it refuses in code, and the key is retired (owner decision 510). Sessions (§2, §3, §6 and §8) follow the owner's decisions of 2026-11-18 in [REVOKE-FINAL.md §15](REVOKE-FINAL.md).

## Terms

- **Network credential (admin).** The network's sign-in token, which is a `by_jwt` that names no client, or an API key. It administers the network and the account.
- **Client token.** The `by_jwt` of one client. It names `client_id` and `device_id`, and it is what an installation runs on. It acts for its own client. On an ordinary network it can still reach the app-admin routes until the hard gate lands (§4).
- **Embed network.** A network the team ever enabled Embed for, or one that has the Embed plan's client allowance. Its client tokens are in the hands of a third party's users, so none of them administers anything.
- **Marked client.** A client minted with `admin_refused` or `strict_exp` (§4). A sidecar's client has both. The marks are rows of `network_client_owner`, set at mint, immutable, and inherited by children.
- **Sidecar token.** The client token of a `strict_exp` client: the `strict_exp` claim, a 7-day `exp`, a route allowlist and a proof of its ClientKey (§4). Only sidecars hold one.

## 1. Credentials

| Credential | What it is | Where it comes from | Lifetime | Renewal | What ends it |
|---|---|---|---|---|---|
| Network token | JWT with no `client_id` | The sign-in routes (all Public), listed below | 30 days | `POST /auth/network-refresh` | Password reset; session revocation (tagged tokens); expiry, once `reject_expired` is on |
| Client token | JWT with `client_id`, `device_id`, `root_client_id`, and `session_id` when sessions are on | `POST /network/auth-client`; `POST /network/register-client-v1` | 30 days; 7 for a sidecar token | `GET /auth/refresh`; a sidecar token also proves its ClientKey | Removing or deactivating the client; for untagged tokens, any inactive ancestor; password reset, except a hosted proxy's (§6); session revocation |
| API key | `urn_…`, 56 characters, stored as its SHA-256 | `POST /account/api-key` | Never expires | None: both refresh routes refuse it | `POST /account/api-key/remove`. The key is looked up on every request, so removal takes effect on the next one |
| Auth code | A sign-in code | `POST /auth/code-create` (at most 24 h and 100 uses) | ≤ 24 h | None | Its expiry or uses; removing the API key it descends from |
| MCP OAuth identity | An unsigned request identity (`UnsignedIdentity`, `mcp/auth.go`) | `POST /oauth/authorize`, `POST /oauth/consent` | The OAuth access token's `expires_in` | The OAuth refresh grant (`oauth/grant.go`); both refresh routes refuse it | Expiry of its OAuth tokens |
| Lag guest token | A client token with the `lag_guest` claim: the one client of a lag.dev guest network | `POST /lag/session` (Public), limited per /24 (/48) of the caller | 30 days as a token; the guest network is removed 24 h after creation | None: lag.dev starts a new guest session | The lag sweep removing the guest network at its expiry |

**The sign-in routes** are `POST /auth/login` (SSO and user auth), `/auth/login-with-password`, `/auth/verify`, `/auth/network-create` and `/auth/code-login`.

**Notes on each credential:**

- **API keys.** An API key authenticates as its network. The request gets a network identity built for that request (`ApiKeyAuthenticated`, Pro false), and it never has a token to refresh.
- **Auth codes.** `/auth/code-login` returns a network token whose `CreateTime` is that of the root token that created the code. When session creation is on, a redemption starts an independent session. A code created by an API key, or by a credential that descends from one, carries the key's id in `auth_code.api_key_id`, and the token it mints carries it as the `api_key_id` claim. That token and everything derived from it (its renewal, a client it mints, a code it creates) end when the key is removed. A client token an API key mints directly carries no key: an embed backend's installations survive a rotation of the backend's key.
- **SSO.** Google and Apple id tokens are inputs to `/auth/login`, not credentials. Their audience must be one of our OAuth client ids: the `client_id` key of vault `google.yml` and `apple.yml`. An empty value skips the audience check (`session/sso_jwt.go`). The OAuth callbacks (`/auth/apple/callback`, `/auth/google/callback`) only hand the provider's answer back to the app; they mint nothing. One token gives one thing: a session, an account or a sign-in of an account. What it gives is recorded with it in one transaction (`sign_in_token_use`), and a token shown with a sign-in's secret is taken again only with that secret. A Google token without a nonce is taken again and counted, until `sign_in_google_without_nonce_once` in `settings.yml` is true.
- **Internal credentials.** Hosted proxy devices run on hosted session credentials (`MintHostedSession`) and never hold a network credential. When session creation is on, each hosted proxy has its own session. Internal probes (`SignInternalProbe`) carry no session and their real client root, with the normal lifetime.
- **Lag guests** ([lag.dev](../../mmm/lag.dev/PLAN.md) A1). A browser on lag.dev gets a guest network marked to expire after 24 h, with one client, and that client's token. The token carries `lag_guest`, which every credential derived from it and every renewal keeps. It works on the two routes the browser needs, `GET /lag/extenders` and `POST /lag/track`, and nowhere else:
  - every other route answers it 403, "A lag.dev guest token works only on the lag.dev routes.", before its handler runs, whatever its class (§4);
  - the connect transport refuses it as a refused credential, on h1 and h3 alike, so a guest is never a VPN client;
  - the guest network gets no automatic data grant: no daily free data, no initial balance and no referral data.

  So a guest administers nothing, buys nothing and connects nowhere. The lag sweep removes the network at its expiry, which ends the token while `reject_expired` is off (§8). Only networks marked as lag guests expire this way.

**No cookies.** Every credential above is sent by the caller in the `Authorization` header. No server reads a cookie, sets one or keeps state in one. This is enforced in code, not left to convention (`session/cookies.go`):

- The router drops `Cookie` and the obsolete `Cookie2` from every request before any route runs. `NewClientSessionFromRequest` drops them again, so neither a handler nor `ClientSession.Header` sees one.
- The router's response writer drops `Set-Cookie` and `Set-Cookie2`, in any letter case, before the header is sent. That includes the header of an informational (1xx) response.

The reason is the shared domain. Any host under `bringyour.com` can set a cookie for the whole domain and receives every cookie scoped to it, and hosts the operator does not run may be named under it (the planned extender names). A browser's login lives in storage on the ur.io origin ([IDP.md §1](../IDP.md)). A feature that seems to need a cookie needs a different design.

## 2. The token (`by_jwt`)

**Signing.** The keys are the files the vault `jwt.yml` `tls_key_paths` lists, in that order, each path's versions newest first, and the shared secrets its `hs512_keys` lists ([TOKEN-HS512.md](TOKEN-HS512.md), PQ plan G3). A path may be a key made for tokens alone or a domain TLS key. A path that names one version's file (`tls/<version>/…`) lists that version only, so newer certificates do not enter the token keys through it. A shared secret signs HS512 from its `sign_from`; of several, the one whose `sign_from` is latest at or before now. Without one, tokens are signed with the first ECDSA key in that order whose file was written to the vault at least 2 hours ago (`byJwtKeySigningDelay`), else the first such RSA key. With no key that old, the first key signs. The header names the signing key's `kid`; a secret's is a one-way function of it. So a key listed second is accepted but does not sign, and so is a secret without `sign_from`.

**Pair keys.** The keys for `admin_refused` credentials are listed under `pair_key_paths` in the same `jwt.yml`. Each pair file contains two PKCS #8 private keys in PEM form, RSA-3072 with exponent 65537 followed by ML-DSA-65. Provision these keys independently of the OAuth key sets in `auth.yml`. For a pair token the protected algorithm is `PS256+ML-DSA-65` and the signature contains both signatures in that order. The verifier requires both signatures and checks that the signing algorithm agrees with the `admin_refused` claim. An `admin_refused` token is signed by the first pair in `pair_key_paths` order, each path's versions newest first, whose file was written to the vault at least two hours ago (`byJwtKeySigningDelay`), else the first pair; a pair never signs another token, and a pair is no classical key, so the classical stop never refuses its tokens. Verification uses the pair the `kid` names, or for a missing or unknown `kid` the held pairs.

**Verification.** Each key verifies one algorithm: a secret HS512, a P-256 key ES256, P-384 ES384, P-521 ES512, an RSA key RS512; no other algorithm is accepted. A `kid` that names a held key selects that key alone, and a token whose algorithm is not that key's is refused, so an HS512 token never verifies against a public key and an ECDSA or RSA token never against a secret. An HS512 token must name its secret. An ECDSA or RSA token that names no held key is tried against the held key files of its algorithm.

**Who uses which key.** `urnetwork_auth_jwt_key_verifications_total{algorithm,key,kind,kid}` counts each token verified in full, about once per 10 minutes for a token a process sees often. `key` is `signing` (the key this process signs with), `listed` (another listed key), `retired` (no longer listed, accepted until this process restarts) or `unnamed` (the token names no held key), and `kid` is the verifying key's. Before a key is taken out of `jwt.yml`, its counts show who its removal signs out: a removed key is refused only once each verifying process has restarted, and then the holder of an old token signs in again. `urnetwork_auth_jwt_app_verifications_total{algorithm,age,kind,version,platform}` counts the same verifications by the app that presented the token, so the owner can count the apps that do not swap a classical token for HS512 before the classical stop date ([TOKEN-HS512.md §6, §7](TOKEN-HS512.md)).

**Key rotation.** A certificate rotation adds a key version to the vault, and a delivery of `jwt.yml` can add a shared secret. A running process reads the vault again when a token names a `kid` it does not hold, or names none and fails every held key of its algorithm, at most once per 10 seconds, so it verifies the new key without a restart. The signing delay lets the vault push reach every host before any host signs with the version. Keys are only added while a process runs: a version removed from the vault keeps verifying until restart, and stops signing. Before 2026-10-12 a process read its keys once, and verifiers started before a rotation refused every token signed with the new version until they restarted (`session/by_jwt_keyring.go`).

**Registered claims:**

| Claim | Value |
|---|---|
| `iss` | `urnetwork:byjwt` |
| `sub` | The user id |
| `aud` | `urnetwork:api` and `urnetwork:connect` |
| `exp` | Mint time + 30 days; + 7 days for a sidecar token |
| `nbf`, `iat` | Mint time |
| `jti` | Fresh for every mint |

**URnetwork claims:**

- `network_id`, `network_name`, `user_id`.
- `create_time`: the lineage time (§5). It is not the mint time.
- `client_id`, `device_id`: client tokens only.
- `session_id`: the session, when sessions are on. A sign-in, an auth-code redemption, a hosted proxy, a client created with an API key and an adopted device each start their own. A credential minted from another credential carries its `session_id`, so a network token and the client tokens it creates share it. A mint that cannot reach Redis carries none (§3).
- `root_client_id`: the topmost client row, on client tokens.
- `pro`: re-derived at every mint.
- `roles`, `principal`: assigned at client or auth code creation. They mean nothing to the network.
- `lag_guest`: a lag.dev guest's credential (§1). Limits the token to the lag routes and keeps it off the connect transport.
- `limited`: a limited sign-in (§4). Set by `POST /auth/network-refresh` when the caller asks for it; every renewal, sign-in code, switch of network and derived credential keeps it. A sign-in first made before `sidecar.yml`'s `full_sign_ins_since` (§8) counts as one without the claim.
- `strict_exp`: a sidecar token. Every renewal and derived credential keeps it, and a mint reads it from the client's owner row, whoever asks.
- `admin_refused`: the client's owner row marks it admin_refused (§4). A mint reads it from the row, whoever asks, never from the caller's token; every renewal and derived credential keeps it; a client with no mark carries none. The admin check reads the row, not this claim: a daemon's `Pair`, handed a child's token it did not mint, requires it beside `strict_exp` (owner decision 291).
- `api_key_id`: the API key this credential descends from through an auth code (§1). Every renewal and derived credential keeps it.
- `guest_mode`: deprecated, and false on new tokens.

## 3. Verification

Every API request (`ClientSession.Auth`) and every connect transport (`connect/transport.go`) verifies its token in this order. The connect transport requires the audience `urnetwork:connect` and a client token.

1. **Signature and method** (§2), then the classical stop: from the date the owner sets in code (`classicalKeyStopTime`, unset today), a token signed with an ECDSA or RSA key is refused while the process signs with a shared secret, counted as `classical_key`.
2. **Registered claims.**
   - A wrong `iss`, `aud` or `sub`, or a future `nbf` or `iat`, is always refused.
   - A token with no `exp` (or other missing claims) is accepted only while vault `auth.yml` `reject_missing_expiration` is false.
   - An expired token is accepted only while `reject_expired` is false, with 30 s of leeway.
   - Each such acceptance counts in `urnetwork_auth_jwt_legacy_accepts_total{cause,kind}`, where `kind` is `network` or `client`. It is before the checks below, and at every parse. A sidecar token is never one: the session horizon refuses it at `exp` first. M0's log-only days counted it under the cause `strict_expired`.
   - What the token's client check answers is in `urnetwork_auth_old_tokens_total{condition,kind,place,outcome}` (session/old_tokens.go), once per request and per connection sign-in. A gate decides about `outcome="accepted"` and about `place="verify"`; `refused` is the client check's own.
3. **Session horizon.** A token that carries `session_id` or `root_client_id` must have `exp`. It is refused from `exp + 60 days + 30 s`, whatever the gates say. A sidecar token must have `exp`, `client_id` and `root_client_id`, and it is refused from `exp` itself, with no leeway, whatever `reject_expired`, the 60 days or `sidecar.yml` say. The check runs wherever a credential is accepted, so an authorization lease retires a sidecar's transport at `exp`.
4. **Session marker.** A `session_id` is checked against its Redis revocation marker. If Redis cannot be reached, the token is accepted unchecked and counted in `urnetwork_session_check_unavailable_total{path,credential}`, and an alert fires on the rate (owner decision 3, 2026-11-18). The check never answers 503 for that reason, so a session revoked meanwhile keeps working until Redis answers again.
5. **Account state, in one database read** (`ValidateByJwtState`).
   - The network exists and the user is its admin.
   - `create_time` is not before `network_user.credential_change_time`.
   - A client token is also checked against its client:
     - the client is active in the network;
     - the device matches;
     - its lineage holds. A token with `root_client_id` requires that root to be active in the same network. A token with neither `session_id` nor `root_client_id` requires every ancestor to be active, in the same network, reaching a top-level client within 1,024 levels.
   - A token with `api_key_id` also requires that key to exist in the network. No Redis record holds this, so such a token stays on this query with the revocation record on.

**Failures.**

- A failure answers 401. A failed state check reads "Signed token is no longer active."
- Rejections count in `urnetwork_auth_jwt_rejections_total{cause}`, with causes such as `signature`, `expired`, `missing_claims`, `no_active_row` and `credential_rotated`.
- A token that a **revoked key** signed answers the same 401 and counts as `revoked_key` instead of `signature`, so the two are told apart (alert RevokedKeyTokens). The vault `jwt.yml` `revoked_public_keys` lists the public halves of these keys (PEM `PUBLIC KEY`).
  - The list accepts nothing. It is read only after every held key refused the token.
  - A refused token is checked against one revoked key at most, and a process makes at most 20 checks a second (`revokedKeyMaxChecksPerSecond`). Tokens past that count as `signature` and in `urnetwork_auth_jwt_revoked_key_checks_total{result="limited"}`.
  - To revoke a key, take it out of `tls_key_paths` as [TOKEN-HS512.md](TOKEN-HS512.md) §8 describes, and list its public half.
  - The proxies and the MCP host take no sign-in token from a caller. They refuse these tokens like any other, without this count.
- An API key skips steps 1–5: its hash lookup is the check.

**Tokens that are no sign-in tokens.** The SN25 validator class, the onboarding and feedback links and the unsubscribe links are signed with HMAC keys derived from the token keys (`session/derived_key.go`). Which of them count depends on the token:

| | Signed with | A replaced key's tokens verify for | A web certificate's key |
|---|---|---|---|
| Validator class (`X-UR-Validator-Class`, ≤ 5 min) | The token key file that signs | 1 hour | Never |
| Onboarding and feedback links (30 days) | The same | 45 days | The first listed one, until 2027-01-15, so keep their order until then: it signed the links before `jwt.yml` listed a token key |
| Unsubscribe links (no end) | The same | 1 year | Never |

- A web certificate's key is one that `tls_key_paths` lists under `tls/`. A deployment that lists no other key signs with it, and the same rules hold among its versions.
- A key counts as replaced once the key before it in the order has settled (its file is 2 hours old). It verifies for at least 1 hour after a process first read that key, so a key made long before its delivery refuses nobody.
- A key taken out of `jwt.yml` counts for none of them from the next read on, at most a minute later. A class token that is already accepted lasts until it ends.
- Keys derived from a shared secret (`hs512_keys`) that signs, or will, verify already. Nothing signs with one yet.
- `urnetwork_auth_derived_token_checks_total{purpose,key}` counts every check. `key="not_allowed"` is a refused token that a held key signed (alert DerivedTokenKeyNotAllowed for the validator class). `urnetwork_auth_derived_token_key_checks_total` names the key by `kid`.
- Roll-out and roll-back: tokens and links pass between a process with these rules and one of the release before in both directions, so services roll, and roll back, in any order, with no configuration or migration. The rules hold once every api and connect process runs them. Replace the token key only after that, and not while one of them is rolled back.

**Connect transports.** These register before their final check. After admission, an authorization lease checks each connection again every 60 s. Only a definitive answer retires a connection: revoked (close 4003), expired (4004) or invalid (4005). A recheck that gets no answer keeps the connection, unverified, and tries again on a 5 to 60 s backoff (owner decision, 2026-10-11). So while Redis and the database answer, a revoked session or a removed client loses its connections within about 90 s. During an outage that happens at the first recheck that gets an answer.

**Redis revocation authority (owner decision, 2026-10-26; REVOKE-FINAL.md §14).** With vault `auth.yml` `revocation_record_enabled: true`, a tagged credential skips steps 4 and 5.
- It reads one Redis revocation record, keyed by its root client or its session in one of 64 shards of its network. The record holds the session, own-client, root, admin and credential-cutoff state. A team member's credential, which carries `member_id`, stays on steps 4 and 5, since the record keeps no membership.
- If the record cannot answer, the SQL state query does, after the session marker and the session journal, and its valid answer is projected into the record.
- If Redis cannot be reached, the credential is accepted unchecked and counted, as in step 4 (owner decision 3, 2026-11-18, REVOKE-FINAL.md §15). Until then it was refused with 503. A missing field still falls back to SQL; only an unreachable Redis changes.
- Untagged credentials keep steps 4 and 5 unchanged.

## 4. Route authorization: admin, client, Embed

Every route has a class in `api/route_authz.go`: 241 routes as of 2026-10-13.

- `TestEveryRouteIsClassified` fails for any route without a class.
- At runtime, an unclassified route refuses client tokens.
- The router enforces the class before the handler runs, whatever wrapper the handler uses (`router/client_credential.go`).

| Class | Routes | Network credential | Client token, ordinary network | Client token, Embed network |
|---|---|---|---|---|
| Public | 115 | Not needed | Not needed | Not needed |
| Client | 47 | Yes | Yes | Yes |
| OwnClient | 5 | Yes, any client | Its own client and children | Its own client and children |
| OwnClientPayout | 4 | Yes | Its own client | **403** |
| AppAdmin | 27 | Yes | Yes, until the hard gate | **403** |
| Network | 43 | Yes | **403** | **403** |

- **Public.** These routes need no credential, or a credential of their own kind: sign-in, network check and create, webhooks, signed objects, operator secrets, the OAuth protocol. A `by_jwt` grants nothing more.
- **Client.** The call acts for the caller's own client, reads what every installation shows, or buys something the caller pays for. Examples: `GET /auth/refresh`, provider discovery, balances, payment intents.
- **OwnClient.** `POST /network/auth-client`, `POST /network/remove-client`, `POST /device/set-name`, `GET /network/client-data-cap` and `GET /network/client-acl-group`. The model limits a client token as follows (`model/network_client_model.go`):
  - it creates only children of its own client ("A client token cannot create a top-level client.");
  - it reissues only its own client and its children;
  - it removes only itself and its children;
  - it renames only its own device.

  Any other client's id answers "Client does not exist."
- **OwnClientPayout.** `GET /sn/wallet`, `POST /sn/wallet`, `POST /sn/wallet/consent` and `POST /sn/head/binding`. These are a provider's own payout. What an Embed network's clients provide is the network's to be paid for.
- **AppAdmin.** The 27 account and network administration routes that the shipped apps still call with their client token: account deletion, auth codes, sign-in methods, seed phrases, the client list, the network user, preferences, wallets and payouts, referrals and names. The list is in `route_authz.go` and AUTHZ1.md §7.
- **Network.** Every other administration route:
  - API keys and OAuth consent;
  - the Embed APIs (data caps, ACL groups, `GET /network/embed`);
  - sessions and revocation;
  - device sharing, subscriptions, Circle wallets and provider stats;
  - `register-client-v1`, `remove-clients`, `/network/user/update` and `/auth/network-refresh`.

**The gate.**

- The router reads the bearer token's claims unverified. Network tokens and API keys pass at no cost.
- A token that names a client is verified before it is refused. A token that fails verification goes to the handler, whose authentication answers 401 as usual.
- The refusal is **403** with "A client token cannot administer the network. Use the network's root token or an API key." It is 403, not 401, because clients read a 401 as a dead token: the SDK signs the app out when its client-token refresh gets one. A 403 only refuses the call.

**The lag guest gate.** Separate from the classes, every route except `GET /lag/extenders` and `POST /lag/track` (`lagGuestRoutes`) refuses a lag guest's token (§1) with **403**, "A lag.dev guest token works only on the lag.dev routes.". This includes the Public routes. The gate reads the `lag_guest` claim unverified, so any other credential costs one decode of its claims. It verifies a token that claims to be a guest's before refusing it; a token that fails verification goes to the handler, as above. `TestLagGuestTokenServesOnlyTheLagRoutes` keeps every route but the two gated.

**The limited sign-in gate.** A person's sign-in is full or limited (`session/limited_sign_in.go`). A limited one serves everyday use and is refused the acts that ask for a recent sign-in: setting up a device, approving a program, making a key, a credential or an invitation, changing how the person signs in, deleting the account or a team, moving money or changing where it is paid, and changing where names and mail lead.

- **How it becomes limited.** `POST /auth/network-refresh` with `{"limited": true}` answers a limited one of the same session and leaves the presented one as it is. A sign-in first made before `full_sign_ins_since` is limited too. Only a sign-in makes a full one again; `POST /auth/verify` with a code is one.
- **The rule refuses by default.** Every Network, AppAdmin and OwnClientPayout route is refused unless `limitedSignInRoutes` (`api/route_limited.go`) opens it with a reason, and `limitedSignInRefusedRoutes` adds the Client routes that set up a device or write the network's signed record. `TestEveryAdminRouteStandsOnOneSideForALimitedSignIn` holds both sides.
- **Decided further in.** The model refuses a limited sign-in a sidecar's client on `POST /network/auth-client`, a new one and one the network has. `POST /oauth/authorize` refuses `ur-cli`'s command, an approval the application does not have yet, and a site's charge the person has not accepted there. A code of `POST /auth/code-create` signs in with a limited sign-in.
- **The answer** is **403** with `{"error": "Sign in again to do this.", "code": "sign_in_again"}`, before the handler and before the record of an idempotency key, so the same request may be sent again. It is counted in `urnetwork_auth_limited_sign_in_refusals_total{route,cause}` where the gate gives it.
- **Never limited:** an API key, a sidecar token, an admin token and an OAuth client's token.
- **An account with no way to sign in** (a legacy guest network) may add its first one with a limited sign-in.

**A sign-in of a team's IdP** (`team_sso`, `session/team_sign_in.go`) is the person's in that team alone, since an IdP answers for its own team's people there and never for their accounts. It stays so once the team removed the IdP (`ByJwt.GivenByTeamIdp`), when it no longer meets a team's rule that takes its IdP alone (`ByJwt.AuthenticatedWithTeamIdp`).

- **Refused:** every route of `model.RolePermissionAccount`, and `POST /auth/network-switch`, `POST /network/team-create` and `POST /network/member-invite-accept` (`api/route_team_sign_in.go`): **403** with the code `own_sign_in`, before the handler. `GET /account/networks` answers that team alone, and at the TLS edge it signs in to the sites of that team alone (`oauth/edge_login.go`'s `refuseEdgeTeamSignIn`).
- **Kept** by every renewal and by every credential made from it. `TestATeamsProviderSignsInToTheTeamAlone` walks every route.

**A terminal's sign-in** (`terminal`, `session/terminal_sign_in.go`) is the person's own sign-in for one command of `ur`, whichever way they sign in: a terminal can't show Google's or Apple's page, nor ask a wallet.

- **How it is given.** `POST /auth/terminal-sign-in {minutes}` takes `ur`'s one-command admin token of that command alone (scope `sign_in`, `oauth/urcli_sign_in.go`): allowed on the consent page by a person who signed in there minutes ago and compared the code of their terminal, bound to that terminal's key, spent once. Its answer is stored nowhere, so a replay gets none.
- **It ends** at its `exp`, at most an hour later (`ur` asks for 15 minutes), with no grace: neither `reject_expired` nor the clock leeway extends it. `ur` ends its session with the command.
- **It is as old as the sign-in that allowed it** (`sign_in_time` in the admin token, `create_time` in the sign-in): a password reset or a sign-out everywhere between the approval and the mint refuses it, `signed_out`.
- **It reaches what `ur`'s own commands ask for and nothing else** (`sidecar.TerminalSignInRoutes`, `api/route_terminal_sign_in.go`): every other route answers 403 with the code `terminal_sign_in` before its handler, a new one too until it is named there. So it is not renewed, makes no sign-in code and no client, joins no team by an invitation, answers nothing on the consent page, changes no way to sign in, shares no device and says nowhere that money goes. What it may make that lasts are the API key and the auth key that the person asks `ur` for; both the consent page and `ur approve login` say so before the yes.
- **A team that takes its IdP alone** gives one only where the consent came through that IdP. The server stores that at the approval (scope `sign_in_team`); no request can ask for it.

**An Owner whom the team's IdP keeps out** (`model/network_team_repair_model.go`; owner decision 1442). The team takes its IdP alone, or the seven days since their last sign-in through it ended, and the IdP may be what is broken. Their own sign-in, by password, code, provider, wallet or seed phrase, is refused as everybody's is, **403** `team_sso_required`, and the answer holds a `repair` beside the refusal; an Owner in another network of theirs gets it by `POST /auth/network-switch {repair}`, with a full sign-in.

- **No credential.** A repair is a random word that `POST /auth/team-repair` reads in its body. It is no JWT and no session, so nothing else can take it: `TestATeamsRepairIsACredentialOnNoRoute` walks every route.
- **What it does:** read the team's IdPs, give one a new secret, remove one, end the requirement; each change once, for ten minutes. It answers nothing of the team's people.
- **Removing and ending the requirement** only while no other Owner can sign in to the team (owner decision 1453), checked in the change's transaction: an Owner who was let go is deactivated at the provider, and must not come back by removing it. Another counts with a live row, a window still ahead (or none, where nothing is required) and nothing open about them in the log. Else the refusal is `other_owner`.
- **Whose:** a live Owner's by their membership row and by the log's tip (`ConfigState.OwnerStands`: no open proposal would remove, demote or suspend them), checked when it is given and at each use. A log that does not read gives none.
- **Told:** an admin event and the network authority notice, for the repair and for each change.

**The P0 auth fix (DESIGN.md §7.4, stage 1 and D-TEAM-14).** Each of the three `refusal` values below refuses the call and is counted in `urnetwork_auth_child_admin_calls_total{route,refusal,result}` with `result="refused"`. M0 ran them log-only behind `p0_enforce` (§8), counting `result="logged"` and letting the call through, for stage 1's 14 days in production; since M1 they refuse in code, whatever `sidecar.yml` says or whether it is there, and the key is retired (§8). None of this changes what a network credential does.

- **Marks.** `POST /network/auth-client` takes `admin_refused: true` and `strict_exp: true` and confirms them in its reply. `strict_exp` implies `admin_refused`. A new client keeps them for life, its children inherit both, and a re-auth may repeat them but never add one. A binary that does not link migration group MG0 refuses a request for a mark rather than dropping it.
- **`refusal="client_admin"`.** On the 27 AppAdmin and 10 OwnClientPayout routes, a child's token or an `admin_refused` client's token is refused with the client token message (`model.ClientRefusesAdmin`). So is one whose client cannot be read; those count in `urnetwork_auth_client_admin_lookup_errors_total` too. A top-level client with no owner row is a legacy client and keeps the routes until the hard gate. Both facts are immutable, so each process caches the answer.
- **`refusal="strict_exp_route"`.** A sidecar token reaches only the routes `strictExpRoutes` lists, and every other route, a Public one or an unclassified one included, answers **403**, "A sidecar token cannot call this route.", before its handler. `TestSidecarTokenRoutes` keeps the list exact. The route's own class still applies.
- **`refusal="strict_exp_proof"`.** On `GET /auth/refresh` and `POST /network/auth-client` a sidecar token also carries a `DPoP` header (RFC 9449, `session/dpop_proof.go`) signed by the client's bound key, or the call is refused with **403**, so the sdk does not sign out. The key lookup (`model.ClientProofPublicKey`) reads tables migration group MG1 creates, so until then no client has a bound key and every proof fails, which is §7.4's rule for a client with none.
- **Preview.** Until stage 2, a mint that ends in a sidecar token is refused outside `preview_networks` (§8), "This network cannot hold sidecar clients yet." (`model.SidecarPreviewAllowed`). An absent or unreadable `sidecar.yml` lists no network, so it refuses. `POST /network/enroll` asks the same when it lands.
- **Account and Team deletion.** Every build requires the network sign-in credential for `POST /auth/network-delete` and `POST /network/team-delete` (QD-2014). An empty request closes only the person's own account. A Team has its own route, live Owner check and explicit confirmation. Device, API key and delegated credentials cannot authorize either operation. A pre-conversion credential is checked against the adopted membership.
- **Stage 2.** The `sidecar_stage2` tag, with a `full_sign_ins_since` that has passed (§8), controls the preview gate (`model.SidecarStage2Live`). The network-only gate on `/auth/code-create`, `/auth/add-auth`, `/auth/remove-auth`, both seedphrase routes and account deletion already applies in every build. See AUTHZ1 G5 and G6.
- **Admin tokens.** `ur login`'s one-command admin token (§7.8, `oauth/admin_token.go`) is sent as `Authorization: DPoP <token>` with a `DPoP` proof by the key its `cnf.jkt` names. The session takes it only on a route whose model spends its jti in the command's transaction (`session.RegisterAdminCommandRoute`; today `POST /network/auth-keys`), only for the request whose method, path and body hash to its `cmd`, and as an unsigned identity of its network and member, so no route signs it back into a by_jwt.
- **Payment.** A sidecar token is refused `X-PAYMENT` on `POST /network/auth-client`. It never had log-only days: no client held one when it landed.

**Embed.**

- **Definition.** A network counts as Embed when Embed was ever enabled for it (a `network_embed` row, even a disabled one) or it has the Embed plan's client allowance (`model.NetworkRefusesClientAdmin`). A disable never reopens the admin routes: the client tokens handed out while Embed was on are still valid.
- **Control.** `bringyourctl network embed --enable [--client-limit n] | --disable`.
- **The Embed APIs follow the current flag.** These are the data caps and the ACL groups. A network without the flag gets "Embed isn't enabled for this network." Caps and groups already stored stay enforced after a disable, because escrow admission and peer isolation read their own tables.
- **How a customer runs it.** The customer's backend holds the network credential. An API key is the recommended choice, because it can be revoked on its own. The backend mints one client token per installation with `POST /network/auth-client`. Installations administer nothing.

**The hard gate (pending, by owner decision: wait until clients have updated).** The 27 AppAdmin routes become Network for every network once both of these hold:

1. The apps ship an SDK at or after `bc72b109`, which sends the network credential on admin calls.
2. Old app builds have aged out. A counter on the gate can show this, or a minimum app version enforced through `upgrade_required`.

To flip a route, change `routeAccessAppAdmin` to `routeAccessNetwork`. The SDK's copy of the class (`apiAdminRouteAccess`) must change with it; `TestApiAdminRoutesMatchTheServer` keeps the two equal. Flip auth codes, sign-in methods, seed phrases and account deletion first.

## 5. Minting, refresh and renewal

**The `CreateTime` rule.** Every credential minted from a presented credential keeps that credential's `create_time`. Only the registered claims are fresh. This covers both refresh routes, auth codes, client creation and client registration. Only a real sign-in stamps a new `create_time`.

The reason: a password reset sets `credential_change_time = now()`, and in Postgres that is the reset transaction's *start*. A refresh minted while a reset was committing would get a fresh time and outlive the reset. With the time carried forward, a token minted from a revoked credential is revoked with it. Both refreshes also check state again inside the mint transaction, under the session lifecycle lock (`session.RenewSessionCredential`).

**`GET /auth/refresh` (Client class).**

- Client tokens only. A network token gets `{"error": {"message": "Client ID is required for token refresh."}}`.
- It needs the device and an active client in the same network.
- It re-reads the network name and Pro.
- It keeps identity, `create_time`, session, roles, principal and the client's topology.

**`POST /auth/network-refresh` (Network class).**

- Network tokens only. A client token gets 403 at the router, and the handler refuses one again. An API key gets a result error.
- A network that is gone, or a user who is no longer its admin, gets 401.
- It re-reads the name and Pro, and keeps guest mode, roles, principal and `create_time`.
- While the gates are off, it renews expired and legacy no-`exp` tokens too, which moves the installed base onto renewable tokens.
- Outcomes count in `urnetwork_auth_network_refreshes_total{outcome}`.
- If Redis does not register a tagged token's renewal within the mint budget, the refresh still answers: the new token carries the same session, is not extended, and expires no later than the presented token (owner decision 9, 2026-11-18, REVOKE-FINAL.md §15). It counts in `urnetwork_session_mint_unextended_total{kind}`. A presented token already past its `exp` gets nothing from that and answers 503.

**Answers.** A refresh answers 200 with `{"by_jwt": …}` or `{"error": {"message": …}}` for a refusal of the request's kind; 401 when the credential is rejected; 403 for a client token on a Network route.

## 6. Revocation

- **Password reset.** Every credential whose `create_time` is before the reset is rejected: the network token and every client token minted from it.
  - A password reset, sign-out-all and "sign out other sessions" retire every session except hosted-proxy sessions (owner decision 4, 2026-11-18).
  - That includes sign-in and auth-code sessions, API-key clients' and adopted devices' sessions, and per-client legacy lineages. An API-key client is minted again with the key.
  - A hosted proxy stops only when it is deleted or its own session is revoked.
- **Removing a device by a signed statement**, on a network that keeps its own storage (`model/network_client_remove_signed.go`). A person's removal of another device, as lost or as used by somebody else, ends the sign-in for good (`model/network_client_remove_sign_in.go`): the sidecar's client and the app's own client are deactivated, and the session is ended by an operation of the action `removal`, journaled in the same transaction (`JournalSessionRemovalInTx`) and finished by recovery where the process dies.
  - The sidecar's binding names the app's client and the session, so this holds for a device whose Sidecar rested so long that its client is reaped.
  - It stays signed in where another device lives on the same sign-in that the signer's verified log admits, whose ids the request brings; without them it ends, and after compromise always.
  - A sidecar that removes itself leaves the app signed in, as does the tidying away of a browser's old devices (reason `removed`), and the signer's own session is never ended by its own removal.
  - A signer whose client came by an auth key removes itself alone (`caller_auth_key`).
- **Removing a device where our servers hold the log.** The same rule, run with the entry's effects (`model/config_log_effects.go`), for an entry that was appended here and only once (`model/network_log_removal.go`). An old entry that a restart or a base reads again, or that came with a log from another store, signs nobody out. The log judges the signer there, so one that came by an auth key and was approved counts.
- **After the database was restored from a backup** the clients and sessions that were removed since the backup would work again. The marker of an ended session is in Redis, and is gone with it.
  - Where our servers hold the log, the restore's own step applies the removals from after the backup as new ones (`model/config_log_restore.go`). It counts from five minutes before the backup's time, since the clocks differ, and takes those that the backup itself still owes. A removal ends its session also where Redis doesn't list it.
  - Where the network keeps its own log, `restored_since` in `sidecar.yml` holds the backup's time (§8). `GET /sidecar/limits`, which every device asks as it starts and each quarter of an hour, then answers it as `restored_since_ms`, and the device sends the removals that it signed since then once more. Each is judged as a new one and carried out once. One that the restored rows know already ends its session again, since the dump that holds the sessions' ends may be the older one. One that api refuses goes again after an hour. A removal whose signer is gone isn't sent again: somebody has to remove the device once more.
- **What a removal signs out, asked beforehand.** `POST /sidecar/removal-preview` runs the removal's rule for a device and carries nothing out, so that an app says "it's also signed out of URnetwork" only where that comes true.
- **Removing a client.** Its tokens stop working at once. For untagged tokens, so do its descendants'. Connections close at the next answered lease recheck (§3), within about 90 s.
  - When session creation is on, a removal also frees the sessions the client alone owns: a hosted proxy's, an API-key client's, an adopted device's, or a per-client legacy lineage.
  - This holds on every removal path, the 30-day idle reap included.
  - A removal never ends a sign-in or auth-code session, which other clients may share.
- **Sessions.** These routes are Network class: `GET /network/sessions`, `POST /network/revoke-session`, `POST /network/revoke-other-sessions` and `GET /network/session-operations/…`. Revoking writes a Redis marker that every check reads. See REVOKE-OPERATIONS.md.
- **Session limit.** A network holds at most 5,000 live sessions, set in config `all/pro.yml`. A top-level client's own session does not count while the concurrent-client limit exempts the client: it declared provide intent, its qualification (a registered Public provide key, a passing egress probe and the 12-hour reliability floor) is pending or qualified, and its intent connection is live; a provider install also counts out for its first six minutes. Both limits use one rule (`intent_exempt_until`). An app with only a Stream key, a hosted proxy, and a network-only or friends-and-family provider count.
  - `all/pro.yml` `enforce_session_cap` was true from 2026-12-03 (config 66239cd) to 2026-12-08; it shipped false, and config main sets it false again from 2026-12-08, so the limit only counts while sessions start. While it is true, a new session over the limit gets 409 `session_limit_reached`, with a message that points to Account → Sessions, the apps' path.
  - While it is false, nothing is refused. Each would-be refusal is counted in `urnetwork_session_cap_would_refuse_total`.
  - Refreshing a tagged session is never refused, and no session is evicted.
  - A legacy token's first renewal is never refused and never counted (Flag 4, owner decision 2026-11-20: "Renew it uncounted"). That is the renewal of a top-level token (a network token or a top-level client's) that carries no session, which starts the session its lineage derives. It is admitted at any count, live or retained, and the limit does not count that session while it is live. A child client's legacy token carries its root's lineage and is counted.
- **API keys.** Removing a key stops it at its next request.
- **No per-token deny list.** Apart from session markers, a JWT stays valid until expiry, a password reset, or its client's removal.

- **Removing an API key** deletes the auth codes that descend from it, and `/auth/code-login` refuses any that survive a race with the delete. The network token such a code minted names the key, so it stops at its next state check, with everything derived from it.

**Known gap, until MG0 registers.** A network credential can create an auth code, and that includes an API key. Logging in with the code yields a network token that does not end when the key is removed, in a build that does not link migration group MG0, which holds `auth_code.api_key_id`. Revoke such a token with a password reset, or with session revocation once sessions are on. A code created before MG0 applied names no key, so this holds for it too, for its 24 hours.

## 7. Clients of these rules

**SDK** (sdk/AUTHZ-CLIENT.md):

- An `Api` keeps the network credential (the sign-in token or an API key) beside the device's client token.
- The request seam picks the credential by route class. It is a copy of `route_authz.go`'s AppAdmin and Network classes.
- An admin call with no network credential fails locally with `ErrNetworkCredentialRequired`, and nothing is sent. The SDK never falls back to the client token. `Api.HasNetworkCredential()` reports which case applies.
- Client tokens refresh at a point between 40% and 50% of their lifetime, never later than the half-life. The kept sign-in token renews in the same window at `/auth/network-refresh` and is saved to `LocalState` with a compare-and-swap.
- The app signs out only when the server rejects the client-token refresh, with a 401 or a result error. A 401 on an admin call only drops the network credential from memory.

**ur.io** stores the network token. It refreshes the token at `POST /auth/network-refresh` on load, after purchases and when the SDK reports stale claims. A 401 or 403 there signs out.

**sn miner** (`sn/clientauth`, `sn/miner`):

- Each `provide` process renews its `<state>/jwt` at a point between 40% and 50% of its lifetime, never later than the half-life.
- A `<jwt>.lineage` file keeps revoked clients blocked across renewals.
- Explicit sign-ins write under the same lock (`WriteNetworkTokenWithContext`).
- Under `--all-operators --auto-register`, a token the server rejects is set aside and the supervisor signs in again with the hotkey, with a rate limit.
- The validator does not renew; it reads the token only for explicit registrations.

## 8. Gates and rollout state

| vault `auth.yml` | main, 2026-11-18 | Read | Effect |
|---|---|---|---|
| `reject_missing_expiration` | false | Once per process | Tokens without `exp` (pre-hardening) are accepted |
| `reject_expired` | false | Once per process | Expired tokens are accepted (except a tagged token past its horizon) |
| `revocation_record_enabled` | true, since 2026-10-27 | Once per process | Tagged credentials are checked against the Redis revocation record (§3). Writers write the record either way |
| `session_creation_enabled` | absent (false) | At most every 5 s | New mints carry no `session_id`. Tagged tokens are still enforced |

The three flags read once per process need a restart to flip. `session_creation_enabled` is read at most every 5 s, and a failed read keeps the last value, so it flips on each host within 5 s of the vault delivery reaching it, with no restart. The fleet follows the delivery, with no per-block canary.

Config `all/pro.yml` holds the session limit beside the concurrent-client limit: `max_sessions` (5,000) and `enforce_session_cap` (false: it shipped false, was true from 2026-12-03 to 2026-12-08, and is false again from 2026-12-08 while sessions start). Both are read once per process, like `enforce_concurrent_clients`, so the switch reaches each service at its next restart after the config release. A network on an Embed plan has the larger of `max_sessions` and its client allowance (owner decision 2026-12-08, model/session_cap.go), so each installation its API key creates keeps a session up to the allowance.

| config `sidecar.yml` | main, 2026-11-06 | Effect |
|---|---|---|
| `p0_enforce: {enabled: …}` | retired | M0's switch: the P0 auth fix (§4) and the sidecar token's `exp` refused only while it was on. Since M1 they refuse in code, and the key is retired (DESIGN.md owner decision 510): the reader has no field for it, a file that still holds the line reads as one without it, and `config/<env>/sidecar.yml` no longer carries it |
| `preview_networks: […]` | absent (empty) | The networks that may hold sidecar tokens before stage 2 |
| `full_sign_ins_since: <RFC 3339 time>` | absent | A sign-in first made before it is a limited one (§4). Set once every api host keeps the `limited` claim and ur.io asks for it. Absent or still to come, it limits nobody, and a `sidecar_stage2` build keeps enrollment to `preview_networks` |
| `restored_since: <RFC 3339 time>` | absent | The database was restored from a backup of this time (§6). Set in the restore's runbook, whose step waits for it, and left there until the next restore. At the next one an earlier time may stay, which covers a device that was away through both, since the device that signed a removal may be away for long |

`config/<env>/sidecar.yml` is optional and inert when absent. Services reread it every 60 seconds, so a flip needs no restart or deploy (`sidecar_config.go`). A file that does not parse, or is there but cannot be read (a dangling link, a directory, an inaccessible config home), keeps the last good read and is logged at each reread; on a process's first read it previews nothing and opens nothing, as an absent file does. Removing the file keeps the last read until a restart; to turn a gate off, edit it.

**Migration group MG0** (`network_client_owner` and the altered `account_api_key` and `auth_code`) stays pending under the `sidecar_pending` build tag, in `db_migrations_sidecar_pending.go`, until its Gn-out moves it into the migrations slice. A build with the tag panics at start outside `local`, `canary` and tests. Code reads the group only where `server.SidecarMg0Linked()` says the binary links it, and then the group is part of the head the binary requires, so without the tables the binary never reports ready.

**Before turning on `reject_expired`:**

- The apps must ship the SDK with network-token renewal (`679a836a` or later), and ur.io must deploy its switch to `/auth/network-refresh`.
- `urnetwork_auth_jwt_legacy_accepts_total{cause="expired",kind="network"}` must fall to near zero.

After the flip, a network token that expired unrenewed needs a new sign-in.

**What either gate decides about** is on the signals dashboard, "old tokens by place and outcome / s", as the accepted series and the series of `place="verify"`: `condition="expired"` for `reject_expired`, `missing_expiration` and `missing_claims` for `reject_missing_expiration`. `/auth/verify` serves signed-out callers and reads the token they carry itself, so a gate refuses nothing there: it takes the caller as signed out. The legacy accepts also hold what connect's front reads for its rate limit and tokens whose client is gone. `urnetwork_auth_old_token_connections{condition}` is the open connections with such a token.

**Turning on `session_creation_enabled`** starts sessions, the Sessions list and revocation for everyone at once (owner decision 5, 2026-11-18). There are no cohorts and no separate management switch. The flip needs the owner's go; the order is in REVOKE-OPERATIONS.md. Sessions are turned on with the session limit counting only (`all/pro.yml` `enforce_session_cap: false`). The limit is enforced only after the would-refuse counts have been reviewed and Flag 4 (§6) is deployed; enforcing is one config change.

## 9. Where it lives

| Concern | Code | Tests |
|---|---|---|
| Claims, parsing, the gates, state validation | `session/by_jwt.go`, `session/session_state.go` | `session/*_test.go` |
| Signing and verification keys, rereads, the signing delay, shared secrets (HS512), revoked keys | `session/by_jwt_keyring.go`, `session/by_jwt_revoked_key.go`, `session/by_jwt_app_verifications.go`, [TOKEN-HS512.md](TOKEN-HS512.md) | `session/by_jwt_keyring_test.go`, `session/by_jwt_rotation_test.go`, `session/by_jwt_shared_secret_test.go`, `api/auth_refresh_hs512_db_test.go` |
| API authentication, API keys, the unsigned and API-key markers | `session/client_session.go`, `apikey/apikey.go`, `mcp/auth.go` | `session/client_session_*_test.go` |
| Session mint, renewal, revocation | `session/session_mint.go`, `session/session_operation.go` | `session/session_*_test.go` |
| Route classes and the gate | `api/route_authz.go`, `router/client_credential.go` | `api/route_authz_test.go`, `api/route_authz_db_test.go` |
| The P0 auth fix: marks, the client admin check, the allowlist, the proof, the preview gate | `model/network_client_owner_model.go`, `model/sidecar_preview_model.go`, `api/route_authz.go`, `router/strict_exp_credential.go`, `session/dpop_proof.go`, `session/session_state.go`, `sidecar_config.go` | `model/network_client_owner*_test.go`, `api/route_authz_sidecar*_test.go`, `router/strict_exp_credential_test.go`, `session/strict_exp_test.go`, `session/dpop_proof_test.go`, `connect/transport_strict_exp_test.go`, `sidecar_config_test.go` |
| Pending migration groups | `db_migrations_sidecar*.go` | `db_migrations_sidecar*_test.go` |
| Embed rules | `model/network_client_admin_model.go`, `model/network_embed_model.go` | `model/network_client_authz_test.go` |
| Client creation and own-client limits | `model/network_client_model.go` | `model/network_client_authz_test.go` |
| Refresh routes | `controller/auth_controller.go` | `api/auth_refresh_db_test.go` |
| Connect transport auth and leases | `connect/transport.go`, `connect/transport_authentication.go`, `session/authorization_lease.go` | `connect/*_test.go` |
| Session and credential-check panels and alerts | `grafana/dashboards/signals.json` (the sessions rows), warp `grafana/alerting/session-auth.yml` and `session-authority.yml` | `grafana/session_rollout_dashboard_test.go`, `grafana/session_authority_dashboard_test.go`, `grafana/revocation_record_dashboard_test.go`, warp `grafana/session_auth_alerts_test.go` and `session_authority_alerts_test.go` |
| SSO id tokens | `session/sso_jwt.go`, `session/google_jwt.go`, `session/apple_jwt.go` | `session/*_jwt_test.go` |
| One use of an SSO id token, and its secret | `session/sign_in_token.go`, `model/sign_in_token_use.go`, `sign_in_token_use_schema.go` | `session/sign_in_token_test.go`, `model/sign_in_token_use_test.go`, `model/sign_in_token_use_db_test.go` |
| No cookies: dropped from requests and responses | `session/cookies.go`, `router/router.go`, `router/metrics.go` | `session/cookies_test.go`, `router/router_cookies_test.go` |
| Limited sign-ins: the claim, the age, the two sides, the refusal | `session/limited_sign_in.go`, `router/limited_credential.go`, `api/route_limited.go`, `oauth/limited_sign_in.go`, `model/network_client_owner_model.go` (`refuseLimitedSignInMarks`), `sidecar_config.go` | `session/limited_sign_in_test.go`, `router/limited_credential_test.go`, `api/route_limited_test.go`, `model/auth_model_test.go` |
| Lag guests: the claim, the route gate, the connect refusal, no grants | `session/by_jwt.go`, `router/lag_guest_credential.go`, `api/route_authz.go` (`lagGuestRoutes`), `connect/transport_authentication.go`, `controller/lag_session_controller.go`, `model/lag_guest_model.go` | `session/lag_guest_jwt_test.go`, `router/lag_guest_credential_test.go`, `api/lag_route_test.go`, `connect/transport_lag_guest_test.go`, `model/lag_grant_test.go` |

Keep this document current when a class, a credential or a gate changes.
