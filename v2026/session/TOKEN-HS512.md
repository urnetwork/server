# Sign-in tokens on a shared secret (HS512)

The design of PQ plan item G3: sign-in tokens (`by_jwt`) move from ECDSA to HMAC-SHA-512 under a secret in the vault, so a quantum computer that breaks P-256 or P-384 cannot forge one. Owner decisions, 2026-12-09:

- "Shared secret, HS512": new tokens use HS512 at once; old ECDSA tokens keep working while the apps swap them silently; ECDSA tokens then stop on a date the owner sets after counting the apps that cannot swap.
- D1, "Remove as planned": the old P-256 token key leaves `jwt.yml`, and the ES256 tokens without a `kid` sign in again. It was planned for 2026-12-24; since 2026-12-17 it has no fixed day, and waits until the apps have moved to new tokens and the owner says go. The RS512 tokens without a `kid` keep verifying until the classical stop date.

Code: `session/by_jwt_keyring.go`, `session/by_jwt.go`, `session/by_jwt_app_verifications.go`. Tests: `session/by_jwt_shared_secret_test.go`, `api/auth_refresh_hs512_db_test.go`, `grafana/sign_in_token_dashboard_test.go`. The rules of every credential are in [AUTH.md](AUTH.md).

## 1. Why a shared secret

- A token signed with ECDSA or RSA is forged by whoever has the private key, and a quantum computer derives the private key from the public one. The token keys' public halves are easy to get: the old P-256 key is also the bringyour.com web certificate's key.
- HMAC-SHA-512 with a 512-bit key has no public half. A quantum search at best halves its strength, which leaves 256 bits.
- Every process that checks tokens (api, connect, proxy, taskworker) already holds the private keys, so a shared secret puts nothing in a new place.
- OAuth and MCP tokens stay asymmetric: third parties verify them through our JWKS (`oauth/keys.go`).

## 2. The secret in `jwt.yml`

```yaml
tls_key_paths:
  - jwt/by_jwt.key
  - tls/bringyour.com/bringyour.com.key
hs512_keys:
  - secret: <unpadded base64url of 64 random bytes>
    sign_from: 2026-12-10T20:00:00Z
```

- **`secret`**: at least 64 bytes (512 bits) from a cryptographic random source, written as unpadded base64url. The vault tool generates it and never prints it. An entry that does not decode, holds fewer than 64 bytes or has a malformed `sign_from` is skipped, and the log names its position and the reason, never its value.
- **`kid`**: derived, not written: the unpadded base64url of the first 16 bytes of HMAC-SHA-256 keyed by the secret over `urnetwork-jwt-kid-v1` (`jwtSecretKid`). It is a one-way function of the secret, so the header and the metrics can carry it. It has 22 characters and a public key's `kid` has 43, so the two never collide.
- **`sign_from`**: when the secret starts to sign. Absent, it only verifies. The key files settle by their file's modification time (2 hours, `byJwtKeySigningDelay`), but `jwt.yml` is rewritten in place, so its time dates every later edit and not the secret. The vault tool writes `sign_from` 2 hours after the secret is generated, and refuses to deliver a file whose `sign_from` is less than 90 minutes away.
- **Rotation**: list a second secret with a later `sign_from`. The latest `sign_from` at or before now signs; every listed secret verifies.

## 3. Verification: one algorithm per key

| Key | Algorithm it signs and verifies |
|---|---|
| Shared secret (`hs512_keys`) | HS512 |
| P-256 key file | ES256 |
| P-384 key file | ES384 |
| P-521 key file | ES512 |
| RSA key file | RS512 |

1. The parser accepts only HS512, ES256, ES384, ES512 and RS512. `none`, HS256, HS384, RS256, RS384, PS*, EdDSA and any unknown name are refused before a key is chosen.
2. A `kid` that names a held key selects that key alone, and the key verifies only its own algorithm. A token whose algorithm is not its key's is refused at once, with no other key tried and no vault reread: a `kid` names one exact key, so a mismatch is a forgery, not a rotation.
3. An HS512 token must name a held secret. With no `kid` it is refused; with a `kid` the process does not hold, the vault is read again (at most once per 10 seconds) in case the secret was just delivered.
4. An ECDSA or RSA token that names no held key is tried against the held key files of its own algorithm, never a secret and never a key of another curve. If none verifies it, the vault is read again, as before.
5. A shared secret is never in that fallback, and a public key is never handed to the HMAC check: the HMAC check takes only a secret's bytes, and the ECDSA and RSA checks take only a key object. So the classic confusion, an HS512 token whose HMAC key is a public key's bytes, fails in every encoding (DER, PEM, the raw point) under every `kid` or none, and an ECDSA or RSA token never verifies under a secret's `kid`.

Rule 2 is stricter than before for one case. An ES384 header signed over SHA-384 by the P-256 private key used to verify under the P-256 key's `kid`. We never minted such a token, and making one needs that private key, so no real token is refused by the change.

## 4. Signing order

1. The listed secret whose `sign_from` is the latest at or before now.
2. Without one, the classical order, unchanged: the first settled ECDSA key in `jwt.yml` order, else the first settled RSA key; with none settled, the newest.

A process reads `jwt.yml` at its first use and again on a reread. So after the delivery:

- a signer holds the secret once it restarts (the nightly roll), or once an HS512 token from another process makes it reread, and from `sign_from` it signs HS512;
- a verifier that read its keys before the delivery rereads on the first HS512 token it sees, as it does for a rotated certificate key (`TestByJwtVerifierStartedBeforeTheSecretAcceptsIt`).

So `jwt.yml` must be on every host before `sign_from`, and every process that checks tokens must run this code (§9); no restart order is needed. Before 2026-10-12, when the keyring did not reread, a verifier started before a key change refused the new tokens until it restarted.

The keys behind onboarding links, email unsubscribe links and SN25 validator class tokens (`session/derived_key.go`, AUTH.md) stay on the token key file that signs and do not change when a secret is listed. They are HMAC keys derived from a private key file, so a quantum computer that derives that private key can derive them too. Every process already accepts tokens signed with a key derived from a secret that signs or will. Signing moves to the secret in a later release, once every process runs this one, and before the classical stop removes the key files.

## 5. The silent swap

Nothing new is needed on the clients. Every refresh signs with the keyring's current key (`session.RenewSessionCredential` → `RegisterAndSignInTx` → `sign`), so once HS512 signs, every refresh returns an HS512 token of the same identity, lineage time and session (`TestRefreshSwapsAClassicalTokenForHs512`). The apps parse tokens without checking the algorithm (golang-jwt's unverified parse in the SDK and the Linux sidecar accept HS512).

| Holder | Refreshes | So the swap |
|---|---|---|
| App builds before v2025.12.27 (every stable release up to v2025.12.13) | Never | Never happens |
| App builds v2025.12.27 to v2026.1.4 (stable v2025.12.30) | A client token 14 days before its `exp`, or at the next start once past that point. Never a token without `exp`, never the network token | Within 16 days for a client token with `exp`; never for one without |
| App builds v2026.1.5 to v2026.8.14 (stable v2026.3.23) | A client token 14 days before its `exp`; a token without `exp` about every 8 days (189 hours) | Within 16 days |
| App builds from v2026.8.15 (stable from v2026.11.19) | A client token at its half-life, between 40% and 50% of its lifetime from v2026.11.13; a token without `exp` every 7 days; the network token at `POST /auth/network-refresh` when a LocalState backs it (from v2026.10.9) | Within 15 days |
| ur.io | Renews its own token | Follows the signer |
| SN25 miners (urfoundation/sn) | Client tokens through the SDK; the network token between 40% and 50% of its lifetime | Within 15 days |
| Hosted proxies | Minted by our servers | Follow the signer |
| A network token held without a LocalState (headless and API users), or by an app build before v2026.10.9 | Never, unless the holder calls `POST /auth/network-refresh` | Never happens |

An app that is not running at its refresh point refreshes at its next start. The versions come from the SDK's token manager at each build's SDK pin in the build repo: the first refresh (sdk 28c27953, from build v2025.12.27-820597650, 14 days before `exp` since sdk 1198f0f4), the refresh of tokens without `exp` (sdk fe85aaf2, v2026.1.5-828023250), the half-life (sdk 851dcaca, v2026.8.15-1020621320), the network renewal (sdk f5f7b43f, v2026.10.9-1067932340) and the 40–50% window (sdk 4a41ee4a, v2026.11.13-1097815580). A token without `exp` predates the claims hardening. The RS512 tokens without a `kid` are probably from before the web certificate moved to P-256; the `kid` label (§6) shows which key version verifies them.

A response that tells a client to refresh at once is not built: the apps that would read it already refresh within 15 days, and the ones that never refresh would not read it.

## 6. Metrics

- **`urnetwork_auth_jwt_key_verifications_total{algorithm,key,kind,kid}`** gains `kid`: the verifying key's, also for a token that names none (`key="unnamed"`), so the RS512 and ES256 groups without a `kid` show which key version verifies them. The values are the held keys' kids, so the label is bounded. A key's series is who its removal signs out.
- **`urnetwork_auth_jwt_app_verifications_total{algorithm,age,kind,version,platform}`** (new) counts each token verified in full by the app that presented it. `age` is `fresh` (before half its lifetime), `past_half` (past it, not expired: its app did not refresh at its point), `expired` or `no_expiry`. `version` is the app's release day for the newest 62 days, else its month (`server.AppVersionLabel`); `platform` is the declared device type. The app comes from the request's `X-UR-ClientInfo` (api, the lb front, the router gates) or the connect auth's client info. A process holds at most 400 label sets; past that, version and platform read `other`.
- **Who has not swapped**, long after HS512 signs: `sum by (algorithm, age, version, platform) (rate(urnetwork_auth_jwt_app_verifications_total{algorithm!="HS512",age!="fresh"}[1h]))`. Expired and no-expiry tokens are never cached, so they count on every request; the others about once per 10 minutes per process.
- **`urnetwork_auth_jwt_rejections_total{cause="classical_key"}`**: refusals by the classical stop.
- Panels: the signals dashboard's "sign-in token keys" row.

## 7. The classical stop date

- `byJwtKeyringSettings.classicalKeyStopTime`, set in `defaultByJwtKeyringSettings`, zero today. From that time, a token signed with an ECDSA or RSA key is refused. Setting it is a one-line code change the owner approves after the count, shipped in a release: code that is on by default, gated by a date, with no vault setting to remember.
- The check runs on every verification, the verified claims cache's answers included (`ByJwt.verifiedAlgorithm`), so a remembered classical token stops at the date too.
- It refuses only while the process signs with a secret, so it never refuses what the process itself would sign. A process whose secret is missing keeps accepting classical tokens rather than signing everyone out.
- After the stop, the key files leave `jwt.yml` and the verifiers restart (the step-C mechanism). The stop makes that removal routine rather than urgent.

## 8. Removing the old P-256 key (D1)

- `tls/bringyour.com/bringyour.com.key` resolves to every version of the web certificate's key: the P-256 versions and the older RSA versions. Removing that path removes both.
- To keep the RSA key verify-only (D1), list its versions by exact path (`tls/<version>/bringyour.com/bringyour.com.key`): a path that names a version holds that version alone. The `kid` label on `key="unnamed", algorithm="RS512"` names which RSA versions still verify tokens, so only those need listing. An RSA key never signs while a secret or an ECDSA key is listed.
- A removed key verifies until the process restarts, so every verifier (api, connect, proxy, taskworker) restarts after the delivery.
- What to expect: `signature` rejections rise as the ES256 group signs in again, which the JWT rejection signal (monitor 18.2a) reports. Onboarding links signed with the P-256 key's derived key (mailed before 2026-12-08, when the token key took over) stop verifying. No unsubscribe link was: the first was mailed on 2026-12-09.

## 9. Rollout and undo

1. The code ships in a nightly. Until `jwt.yml` lists a secret it changes no decision: the new counter, the `kid` label and the bounded reread for an HS512 token naming an unknown `kid` are all it adds.
2. **Every process that checks tokens runs it before any secret is delivered.** A build without this code refuses HS512 as an invalid method, so an HS512 token reaching such a process would sign its holder out. Check `urnetwork_build_info{job=~"api|connect|proxy|taskworker"}`: every version must be a build that contains the merge. The vault tool's `ready` step makes this check.
3. With the owner's go, the vault tool adds the secret to `jwt.yml` with `sign_from` 2 hours out, and `jwt.yml` is delivered to every host that checks tokens (the `edges` inventory group: the api, connect, taskworker and proxy hosts), checksum first. The services mount the vault directory, so a running process sees the new file at its next read.
4. From `sign_from`, each signer signs HS512 once it holds the secret: at its next restart (the nightly roll, or an api roll for an earlier switch), or at its first reread. No restart order is needed, since a verifier rereads on the first HS512 token it sees.
5. The classical series fall as the apps refresh, over about 15 days.
6. The owner sets the classical stop date after the count (§7).

**Never deploy a build without this code once HS512 signs:** it would refuse every HS512 token, and every app that has swapped would be signed out.

**Undo:** remove the secret's `sign_from` line and restart the signers. The secret keeps verifying the HS512 tokens already issued, and the token key signs again. Removing the secret itself signs out every HS512 holder once the verifiers restart.
