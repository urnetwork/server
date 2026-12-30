# Subnet evidence readers: deploying sign-in on the evidence routes

Written 2026-12-12 for the provider-side privacy sweep. Each section is one
evidence route family that leaves public reads: what it answers now, the check
before deploying, and what to watch after.

The readers are the ones the verification evidence indexes admit
(`api/handlers/verify_handlers.go`, `verifyEvidenceReaderOf`):

- **the operator's monitor**, with the operator secret (`X-UR-Operator-Secret`,
  `provider_egress.yml` `ingest_secret`);
- **an admitted validator**, with its bearer and the validator class token minted
  for that client at `POST /sn/validator-class` (`X-UR-Validator-Class`).

Everyone else is answered 401. A bearer that cannot be checked while a dependency
is down is answered 503, never 401.

## Wallet consent histories (owner decision 53)

The owner chose "Sign-in like Q1 now (Recommended)" on 2026-12-12.

**What changes.** These four routes now answer only the two readers above:

- `POST /sn/wallet/consent/history`
- `POST /sn/wallet/network-consent/history`
- `POST /sn/wallet/hotkey-consent/history`
- `POST /sn/wallet/hotkey-delegation/history`

Every answer is `Cache-Control: private, no-store`. There is no switch.

Why: a consent names its account's user and network, the client for a client
consent, and the payout wallet. A history answer is the whole chain from its
first generation.

**Who reads them today: nobody anonymously.**

- Validators do not read consent chains (sn `VERSION2-FINAL.md`, "The validator
  does not verify wallet consent chains in phase A").
- The sn economic monitor (`sn-mainnet observe-economic-conservation`) reads them
  only under a provider-measurement policy, and only after a whole-work roster.
- No roster exists: the vault has never held `provider_work.yml`.
- The payout roster runbook (sn `mainnet/PAYOUT-ROSTER.md`) has no roster to serve.
- Miners, the apps and the server's monitor do not call them.

**Before deploying.** Check 30 days of API requests to the four paths. The API's
request metric counts them by route and status:

```promql
sum by (route, status) (
  increase(urnetwork_http_requests_total{route=~"POST .*/sn/wallet/.*/history.*"}[30d])
)
```

If the metrics store keeps less than 30 days, check what it keeps and say how
many days the check covered. Expect no requests. If any appear, hold the deploy
and report the counts to the owner: something reads these routes without sign-in, and the release would refuse
it. The fallback is a switch, open by default, that keeps reads open until that
reader signs in.

**After deploying.** `urnetwork_sn_wallet_history_requests_total` counts each request
by `route` (`consent`, `network-consent`, `hotkey-consent`, `hotkey-delegation`) and
`reader`:

- `operator` and `validator` are served;
- `none` is refused 401;
- `unchecked` is refused 503, because the bearer could not be checked.

A steady rise in `none` is a caller that lost its reads: find it before it
retries forever. `unchecked` should follow auth dependency incidents only.

**When a roster or the monitor's provider measurements are turned on later.**

- The roster operator's history requests carry the operator secret
  (sn `mainnet/PAYOUT-ROSTER.md`).
- The economic monitor reads with its operator-secret option, from the sn-mainnet
  release that carries it (sn branch `docs/wallet-history-sign-in-1212`). The policy's
  `provider_measurements.wallet_operator_secret` names a file owned by the
  `sn-mainnet-monitor` account, with one link and mode 0600, holding the secret.
  xops provisions that file only when provider measurements are turned on.
