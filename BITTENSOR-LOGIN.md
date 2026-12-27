BITTENSOR LOGIN

The contract for signing in, creating a network, and adding or removing a sign-in method with a Bittensor (TAO) wallet. The server side is complete; the client must sign the exact message the server issues. Re-verified against the code on 2026-10-07: `model/wallet_auth_challenge_model.go`, `model/auth_bittensor.go`, `model/auth_model.go` (`handleLoginWallet`), `model/network_model.go` (`NetworkCreate`, wallet path), `model/network_user_model.go` (`AddAuth`, `RemoveAuth`).

WHY THE CURRENT CLIENT IS DENIED

A WalletConnect sign-message flow that signs a random string fails with `400 invalid message format`. The server only accepts a signature over the message it issued for that login attempt; the parser (`parseWalletAuthChallengeMessage`) requires exactly three lines — the header, a `Challenge:` line and a `Timestamp:` line — and then checks the challenge against the database: it must exist, be issued for the same blockchain (and address, when one was given), carry the same timestamp, be unexpired and unused. This is the anti-replay rule; it is the same for Solana and Bittensor.

THE FLOW (three calls)

1. Request a challenge (no auth):

   POST /auth/wallet-challenge
   {"blockchain": "tao", "wallet_address": "<ss58 address>"}

   Response:
   {
     "challenge": "<32 random bytes, base64url>",
     "timestamp": 1757340000,
     "expires_in": 300,
     "message_template": "Sign in to URnetwork\nChallenge: <challenge>\nTimestamp: 1757340000"
   }

   `wallet_address` is optional but recommended: when given, the challenge is bound to that address and any other address is rejected with `400 challenge wallet address mismatch`. The challenge lives 5 minutes (`expires_in`, honoured end to end) and is single use. Failed requests are rate limited per client address (`429` after too many).

   `purpose` (added 2026-12-18) says what the challenge is for. `"add"` asks for a challenge that adds the wallet as a sign-in method to the signed-in network (POST /auth/add-auth), and `"connect"` for one that sets the network's subnet payout wallet (POST /sn/wallet). Each is issued only with the network's bearer (`Authorization: Bearer <by_jwt>`; a request without one is refused `403`), is bound to that network, and is used only by it, only for its purpose: add-auth and the payout wallet set refuse any other challenge, and a sign-in or network create refuses both. Any other `purpose`, or none, is a sign-in challenge, issued without a bearer as before.

   `operator` (added 2026-12-09) binds the challenge to this operator, so a key that signs in to several operators, such as a miner's hotkey, cannot have one operator's challenge passed on and signed for another. It names the operator the client means to sign in to: its domain (`bringyour.com`) or the API host it reached (`api.bringyour.com`). A domain outside this operator's is refused with `400 this operator is bringyour.com, not …`; an address or `localhost` says nothing and is bound like the rest. The challenge line then names the operator, the response carries `"operator": "bringyour.com"`, and the message stays three lines:

   "message_template": "Sign in to URnetwork\nChallenge: <challenge> for bringyour.com\nTimestamp: 1757340000"

   `challenge` is the whole challenge line's value, `<challenge> for bringyour.com`. The operator's domain is the server's `WARP_DOMAIN`. A request without `operator` gets the unbound form above until 2027-01-12 00:00 UTC; from then on every challenge is bound, and a signed challenge that names no operator is refused. The apps, the web app and the sdk read the challenge line as any non-empty value, so they take the bound form unchanged.

2. Sign `message_template` with the wallet, byte for byte, as UTF-8. Do not add, reorder or trim anything; the three lines are separated by `\n` (LF) only. It is the finished text, not a template with holes — the challenge and the timestamp are already interpolated into it, and `challenge`/`timestamp` are returned alongside only so a client can display or check them. Never rebuild the message from those two fields.

   There is no QR payload in this response, by design. A WalletConnect pairing QR encodes a relay topic and a symmetric key and structurally cannot carry an application payload; the challenge and timestamp reach the wallet after pairing, as the `polkadot_signMessage` request built from `message_template`. So a pairing QR legitimately contains neither value.

   Bittensor keys are substrate keys: sr25519 by default, ed25519 for accounts created with that scheme. Both are accepted; the server tells them apart from the signature itself (an sr25519 signature carries schnorrkel's marker bit, an ed25519 one cannot). Wallets differ on wrapping: polkadot-js, SubWallet and Nova wrap the payload in `<Bytes>…</Bytes>` before signing, while Reown's reference wallet and some mobile wallets sign the raw bytes (observed live). The server accepts both the wrapped and the raw form, so use whatever the wallet does — but always submit the unwrapped `message_template` text as `wallet_message`.

   Signature encoding: the 64-byte sr25519 or ed25519 signature as hex, with or without the `0x` prefix (WalletConnect returns `0x…`).

3. Submit the signed challenge. All three endpoints take the same `wallet_auth` object:

   {
     "wallet_auth": {
       "blockchain": "tao",
       "wallet_address": "<ss58 address>",
       "wallet_message": "<message_template exactly as issued>",
       "wallet_signature": "0x<128 hex chars>"
     }
   }

   - `POST /auth/login` with `{"wallet_auth": …}` → `{"network": {"by_jwt": …}}` when the wallet is bound to a network; `{"wallet_auth": …}` (echo, no network) when it is not yet bound, meaning the client should continue to network creation.
   - `POST /auth/network-create` with `{"network_name": …, "terms": true, "wallet_auth": …}` (a fresh challenge; the login one was consumed) → creates the network and the user with auth type `bittensor` and returns `by_jwt`.
   - `POST /auth/add-auth` (bearer JWT) with `{"wallet_auth": …}` → binds the wallet as an additional sign-in method of the calling user. Since 2026-09-09 this also requires the issued challenge; a signature over any other text is rejected (`400 invalid message format`). Since 2026-12-18 the challenge must be an add challenge (`purpose: "add"`, asked for with the same network's bearer); a sign-in challenge or another network's is refused with "Update the app to add a wallet sign-in" and left unused.
   - `POST /auth/remove-auth` (bearer JWT) with `{"auth_type": "bittensor"}` removes the wallet method (the last remaining method cannot be removed: `cannot remove your last auth method`). Accepted values: `email`, `phone`, `apple`, `google`, `solana`, `bittensor`, `seedphrase`.

   `blockchain` accepts `tao` or `bittensor` (case-insensitive; the server canonicalizes to `TAO`). Solana uses `solana`/`sol` with a base64 ed25519 signature; the challenge and message format are identical.

   A chain wallet signs with a 256-bit curve alone. A wallet can register a double key too (Ed25519 and ML-DSA-65), and from then on every use of it needs both signatures. The challenge's answer then says `"double_key": true`, and `wallet_auth` carries two more fields, base64: `double_public_key` (1,984 bytes) and `double_signature` (3,373 bytes), over the same challenge. `POST /auth/network-create` and `POST /auth/add-auth` register the key with the wallet; no wallet signature changes or removes it. `ur signup --agent` always sends one. A wallet that registered none signs in as above and rests on its chain's key. The key's derivation and the signed bytes are in sidecar DESIGN-MCP.md §51.5.

ADDRESS FORMAT

An ss58 address of the 32-byte public key. The checksum is verified and the network prefix is pinned to 42 (Bittensor and generic substrate). Re-encoding the same public key under another prefix is rejected with `400 invalid wallet address` — one key therefore has exactly one accepted address string, which is what the account uniqueness checks rely on. One wallet address can be bound to one user; binding it elsewhere fails with `This wallet is already linked to another account.` A user holds at most one wallet per chain — one Solana and one Bittensor wallet, both usable for sign-in, so a Bittensor wallet can be added to an account that already has a Solana wallet and the reverse. Binding a *second, different* wallet of a chain the user already has fails with `A different wallet is already linked to this account. Remove that Bittensor wallet first; …` (naming the chain) — the previous behaviour silently replaced it. Rotating a wallet is therefore remove-then-add via `/auth/remove-auth`, which removes only the named chain's wallet; note the last remaining sign-in method cannot be removed (`cannot remove your last auth method`), so a wallet-only account first adds an email, phone, seedphrase, or the other chain's wallet.

ERRORS (message text, prefixed with the HTTP-style code)

- `400 invalid message format` — the signed text is not the issued template (random string, CRLF, `<Bytes>` wrapper submitted as the message, extra lines).
- `400 the challenge is for the operator …, not this operator …` — the signed challenge names another operator: another operator issued it, or someone changed the operator in it.
- `400 the challenge names no operator; sign-in challenges name their operator since 2027-01-12` — an unbound challenge after the unbound form ended.
- `400 invalid wallet address` — not a valid ss58 address (bad base58, bad checksum, or a network prefix other than 42).
- `400 challenge timestamp too old` / `too far in the future` — the message timestamp is outside the challenge lifetime (5 minutes back, plus a minute of slack) or more than a minute ahead of now. In practice the binding deadline is `403 challenge expired` at 5 minutes.
- `400 challenge timestamp mismatch` / `challenge blockchain mismatch` / `challenge wallet address mismatch` — the message or address does not match the issued challenge.
- `400 invalid signature encoding` — the signature could not be decoded at all: not hex, not 64 bytes, or 64 bytes carrying the sr25519 marker that are not a well formed sr25519 signature.
- `401 invalid signature` — the signature decoded but does not verify over the message (wrong key, wrong text, wrong context, or 64 bytes that verify under neither sr25519 nor ed25519).
- `401 This wallet signs in with two signatures …` — the wallet registered a double key and the request carries no `double_public_key` and `double_signature`. Answered only once the wallet's own signature verified.
- `401 The double signature is not this wallet's double key's over this challenge.` — another key, another challenge or address, or either half wrong.
- `409 This wallet's network holds no double key …` — a double key sent for a wallet that registered none.
- `401 challenge not found` — unknown challenge value.
- `403 challenge already used` / `403 challenge expired` — request a new challenge.

NOTES FOR THE APPS

- The Solana add-wallet flows on Apple (`AddAuthSheet.swift`) and Android (`AddAuthMethodSheet.kt` via `requestAndSignSolanaChallenge`) already fetch the challenge and sign `message_template`; the Bittensor path should mirror them with `blockchain: "tao"`, the sr25519 signature in hex, and the WalletConnect `polkadot_signMessage` request carrying the template text.
- The SDK already exposes `Api.AuthWalletChallenge` and the `TAO` blockchain constant; no SDK change was needed for this contract.
- Never re-sign or re-use a challenge: login, network create and add-auth each consume one.
- The legacy `wallet_nonce` field on `wallet_auth` is unused by the server; ignore it.
