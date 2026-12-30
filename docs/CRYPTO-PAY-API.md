# Crypto payments: the server's API, as built

The hand-off from the server to the OpenAPI spec (`connect/api/bringyour.yml`) and the SDKs. It lists every
endpoint of the crypto payment rail with the exact JSON the server reads and writes. The Go types are in
`controller/crypto_pay_controller.go` and `controller/crypto_pay_quote.go` and keep these names;
`api/spec_conformance_test.go` maps each route to them. The contract is `mmm/ZCASH-CONTRACT.md` §2 for USDC, Zcash
and Monero and `mmm/BTCPAY.md` §17 for TAO, Bitcoin, ETH and SOL; where this file is more precise, it describes what
the server does.

Every coin can be paid end to end through this API alone, with the API's normal auth and no app: list the coins
(`GET /pay/crypto/assets`), price an item (`POST /pay/crypto/quote`), make the invoice (`POST /pay/crypto/intent`
with a client token, or `POST /pay/data/crypto-intent` without one), send the coin to `address` (or open `uri`),
and poll `POST /pay/crypto/status` until `paid`, reading top-ups (`seen`, `remaining`), confirmations, overpayments
(`excess`) and review states on the way.

Conventions:

- Every body is JSON. A refusal is HTTP 200 with an `error` object `{"code", "message"}`; clients pick a localized
  message by `code` and fall back to `message`. The codes are the `PurchaseErrorCode*` values.
- Atomic amounts are decimal strings (`"72386000000"`). Display amounts are exact decimal strings in coin units with
  no trailing zeros and at most the coin's quote decimals (8 for Bitcoin, 6 for every other coin: `"0.072386"`,
  `"0.00054622"`, `"0"`). Never floats.
- Times are RFC 3339 strings (Go `time.Time`); a time that does not apply is `null`.
- `status_token` is the invoice's bearer secret. Keep it in memory, device storage, request bodies and URL fragments;
  never in a query string or a log. The server stores only its SHA-256.
- `refund_code` is the invoice's other secret: the value its buyer presents to claim a refund once it is paid, which
  names no account (`REFUND-` and 32 base32 characters, A to Z and 2 to 7, in eight groups of four:
  `REFUND-K7Q4-M2XD-3PLF-Z6WN-5RTB-2HJV-YC4A-QE5G`). Only a client that shows it to its buyer asks for one, with
  `shows_refund_code: true` on the call that starts the invoice; the invoice then answers it to that call, and its
  status repeats it while the invoice is open, to the `status_token` that call got only: an open invoice handed out
  again (`/pay/crypto/intent`) comes with a new `status_token` and without the code, which neither that token's status
  nor its requote shows. Show it with the invoice and keep it with the receipt, as the status token is kept,
  and never email it. Once the payment is credited and final, the server unlinks it from the account it paid for and
  keeps only the code's keyed hash, so it cannot show the code again (The unlink once final, below). Without the flag
  an invoice has no code, and its payment stays linked for 30 days, as before refund codes.

## The coins

| `asset` | Coin | `network` | Decimals | Quote decimals | Buffer | Link (`uri`) | Credited at | Detected through |
|---|---|---|---|---|---|---|---|---|
| `usdc_solana` | USDC on Solana | `solana` | 6 | 6 | none (a unique sub-cent suffix) | Solana Pay with `spl-token` | Helius's confirmed transfer | the Helius webhook; the hourly reconcile reads the chain for each open reference |
| `zec` | Zcash (shielded) | `zcash` | 8 | 6 | 0.5% | ZIP-321 | 10 confirmations | our zecd (watch-only) |
| `xmr` | Monero | `monero` | 12 | 6 | 0.5% | `monero:` | 1 confirmation | our monero-wallet-rpc (view-only) |
| `tao` | TAO | `bittensor` | 9 | 6 | 1% | none: address and amount | finalized | snow's Finney node (finalized blocks) |
| `btc` | Bitcoin | `bitcoin` | 8 | 8 | 0.5% | BIP 21 | 1 confirmation, final at 6 | Alchemy's JSON-RPC, free tier (every block, scanned) |
| `eth` | ETH | `ethereum` (mainnet) | 18 | 6 | 0.5% | EIP-681 | finalized (about 15 minutes) | Alchemy (incoming transfers, finalized tag) |
| `sol` | native SOL | `solana` | 9 | 6 | 0.5% | Solana Pay, no `spl-token` | finalized | Helius RPC (signatures of the address) |

TAO, Bitcoin, ETH and SOL are received into our Coinbase account: every invoice of these coins has a Coinbase deposit
address of its own (BTCPAY.md §17.2), made ahead by the taskworker and named with the id of the invoice it will
serve. A top-up to the same address counts toward the invoice; a shortfall at expiry goes to review. Credit comes
from the chain alone, never from Coinbase's account view, and no balance is read (Coinbase moves funds out of its
deposit addresses at any time).

Every coin sells the yearly plan, the welcome offer, the data packs and balance codes, at the card price in USD;
monthly is card only.

### Bitcoin's confirmation grace

A quote's `expires_at` is the end of the window to send the payment in, for every coin (`quote_ttl_seconds`: 30
minutes, an hour for USDC). Bitcoin's scanner sees a payment only once it is mined (no mempool read, BTCPAY.md
§16.7), and a payment sent at the end of the window can take hours to be mined. So a Bitcoin payment counts as sent
within its quote, and is credited at the quoted price, while its block is at most **3 hours** past `expires_at`: the
confirmation grace, `confirmation_grace_seconds` (10800) on the coin list, the quote, the invoice and its status.
Through the grace a Bitcoin invoice stays open: `pending` while nothing is mined, `seen` while what is mined is
short (a top-up mined in the grace still completes it at the price). A payment mined later is late, and judged as
every coin's late payment is (valued at its first-seen rate). Every other coin has no grace: the field is left out,
and its quote ends at `expires_at` as before. The 3 hours, and the price exposure they add, are worked out in
BTCPAY.md §16.8 and `controller/crypto_pay_bitcoin.go` (`cryptoBitcoinConfirmationGrace`): under 1e-4 of the
payments sent at the very end of the window miss it when their fee confirms them within 3 blocks while blocks run
a fifth slow.

## GET /pay/crypto/assets

No auth. Limited per client address (60 a minute); over the limit the answer is HTTP 429.

Response `CryptoPaymentAssetsResult`:

```json
{"assets": [
  {"asset": "usdc_solana", "network": "solana", "decimals": 6, "quote_decimals": 6, "payment_link": true,
   "plans": ["yearly", "yearly_onboarding"], "items": ["data_1tib", "data_10tib"],
   "confirmations_required": 1, "quote_ttl_seconds": 3600, "available": true},
  {"asset": "btc", "network": "bitcoin", "decimals": 8, "quote_decimals": 8, "payment_link": true,
   "plans": ["yearly", "yearly_onboarding"], "items": ["data_1tib", "data_10tib"],
   "confirmations_required": 1, "quote_ttl_seconds": 1800, "confirmation_grace_seconds": 10800, "available": true}
 ],
 "unavailable_assets": [
  {"asset": "tao", "network": "bittensor", "decimals": 9, "quote_decimals": 6, "payment_link": false,
   "plans": ["yearly", "yearly_onboarding"], "items": ["data_1tib", "data_10tib"],
   "confirmations_required": 1, "quote_ttl_seconds": 1800, "available": false, "unavailable_reason": "address_pool_empty"},
  {"asset": "eth", "network": "ethereum", "decimals": 18, "quote_decimals": 6, "payment_link": true,
   "plans": ["yearly", "yearly_onboarding"], "items": ["data_1tib", "data_10tib"],
   "confirmations_required": 1, "quote_ttl_seconds": 1800, "available": false, "unavailable_reason": "not_configured"}
]}
```

`CryptoPaymentAsset`: `asset` (string: `usdc_solana` | `zec` | `xmr` | `tao` | `btc` | `eth` | `sol`), `network`
(string, above), `decimals` (integer: `amount_atomic` = `amount` × 10^decimals), `quote_decimals` (integer: the
most decimals an amount has), `payment_link` (boolean: false for `tao`), `plans` (string array, never `monthly`),
`items` (string array), `confirmations_required` (integer), `quote_ttl_seconds` (integer: the window to send in),
`confirmation_grace_seconds` (integer: how long past the quote's expiry a payment sent within it may be mined and
still be credited at the quoted price; 10800 for `btc`, left out for every other coin, which has none),
`available` (boolean), `unavailable_reason` (string, left out when `available`). `plans` and `items` are always
arrays, `[]` when the coin sells none, never `null`; a coin that sells neither is not listed. The order means
nothing.

`assets` lists only the coins that can be paid with now: a coin that is on and whose quote the server would make.
A client offers every coin it names and no other. A coin that is on but cannot be paid with now is in
`unavailable_assets` instead, with `available: false` and the quote path's reason, for a page that shows it as
temporarily unavailable:

| `unavailable_reason` | When |
|---|---|
| `not_configured` | the coin is switched on but the vault does not name everything selling it needs: its chain source (Alchemy for Bitcoin and ETH, Helius for SOL, snow's Finney node for TAO, the wallet daemon for Zcash and Monero) or, for TAO, Bitcoin, ETH and SOL, the Coinbase key |
| `scanner_lagging` | the coin's scanner has not succeeded within three of its scan intervals (or never), or lags the network by more than `max_lag_blocks` |
| `network_height_unknown` | the scanner knows no network height or no wallet height (a stalled source reports none), so the lag cannot be judged |
| `address_pool_empty` | the coin has no free receive address (for TAO, Bitcoin, ETH and SOL: Coinbase made none yet, for example while our Coinbase account has no wallet for the coin) |
| `rates_unavailable` | the coin's rate sources were asked within `rate_stale_after` and left fewer than two fresh answers that agree |

Every coin of `assets` has `available: true`. A coin switched off is in neither list. Both lists are arrays, `[]`
when empty. The decision is the quote path's own, cached for 10 seconds per process, so the list, the balance, a new
invoice and a re-quote agree; the rate part is judged from the cached answers alone, so the list never waits on a
rate source. A coin that is listed can still be refused at the intent for a reason the list does not judge (rates
nobody asked lately, too many open invoices): clients keep handling `asset_unavailable` there.

TAO, Bitcoin, ETH and SOL are switched on by their entry in `config/<env>/crypto_pay.yml`, as Zcash and Monero
are. Until the file names a coin, the coin is dormant whatever the vault holds: it is in neither list (nor the
balance's), a quote or an invoice is refused, and its scanner, address refill and reconcile legs return before any
chain, Coinbase or Finney call. The entry needs only what the coin sells; the coin's own defaults do the rest:

```yaml
crypto_pay:
  assets:
    btc:
      enabled: true
      plans: [yearly, yearly_onboarding]
      items: [data_1tib, data_10tib]
```

Then the coin is sold once its backend is configured and healthy (the reasons above). `enabled: false` is the kill
switch: it stops new invoices and re-quotes, while the coin's open invoices are still scanned and credited. A
process reads crypto_pay.yml when it starts, so api, alt and taskworker are restarted after the config release.
The order of a coin's launch: ur.io's widget update first, then the config release with the coin's entry, and for
TAO the first scan only while the SN25 validator's deploy gate allows it. Bitcoin's scanner keeps its recent chain
in `crypto_scan_cursor.recent_blocks`, a column the migration of `db_crypto_scan_chain.go` adds: that migration is
applied before a taskworker that scans Bitcoin is deployed.

## Additions to GET /subscription/balance (`SubscriptionBalanceResult`)

- `crypto_assets`: `[CryptoPaymentAsset]`, the `assets` list above: only the coins that can be paid with now. Left
  out when there is none.
- `crypto_unavailable_assets`: `[CryptoPaymentAsset]`, the `unavailable_assets` list above, each with `available:
  false` and its reason, for an app that shows a coin greyed out (the "More coins" tab while all four of its coins
  are unavailable). Never offered. Left out when there is none.
- `crypto_term`: `CryptoTerm`, left out when the network has no one-time crypto credit (markets `solana`, `monero`,
  `zcash`, `bittensor`, `bitcoin`, `ethereum`) whose grace has not ended:

  ```json
  {"market": "solana", "asset": "sol", "term_end_time": "2027-10-20T18:00:00Z", "grace_end_time": "2027-11-19T18:00:00Z"}
  ```

  `term_end_time` = `grace_end_time` − 30 days. Show the renewal notice while `term_end_time <= now <
  grace_end_time`, never before. `asset` is the coin the term was paid with (`usdc_solana`, `sol`, `xmr`, `zec`,
  `tao`, `btc`, `eth`): native SOL credits under `solana`, as USDC does, and `asset` tells them apart for the whole
  term, though the payment is unlinked from the renewal once final.
- `crypto_other_plan`: another plan that renewed when a crypto plan was credited, turned off by the server or for the
  customer to cancel (its fields are below, with a plan's term). Left out when there is nothing to say.
  `card_other_plan` and `gamma_other_plan` say the same after a card plan and after a Gamma plan.
- `paid_time_end`: when a plan bought now by card, with a coin or with Gamma starts, while Pro already paid for pushes
  it back. Left out when it starts at the payment.

  `crypto_unavailable_assets` (above) is its final name and shape: an array of `CryptoPaymentAsset`, each with
  `available: false` and its `unavailable_reason`, left out when empty.

## Additions to GET /subscription/details (`SubscriptionDetail`)

- `store` takes the new markets `bittensor`, `bitcoin` and `ethereum`; a SOL year's store is `solana`, as USDC's.
- `crypto_asset`: a one-time crypto year's coin (`usdc_solana`, `sol`, `xmr`, `zec`, `tao`, `btc`, `eth`), left out
  for the other stores. Manage subscription names the coin from it ("Paid with SOL", not "USDC on Solana"). It is
  read from the renewal: a SOL year's transaction id is its invoice's id while linked, and once unlinked its unlink
  pointer with the `sol/` prefix, so the coin outlives the link.

## POST /pay/crypto/quote

What a plan or a data pack costs in a coin now, without an invoice: no receive address is drawn and nothing is
written. The bearer token is optional: with one, the price is the network's (its tier, and the welcome offer when
the network may redeem it); without one, a plan is quoted at the caller's tier and `yearly_onboarding` is refused.
Limited per client address (60 a minute); over the limit the answer is HTTP 429. The invoice quotes again when it
is made, by the same rules; its amount is the one to pay.

Request `CryptoPaymentQuoteArgs`:

```json
{"asset": "btc", "plan": "yearly", "item_id": "", "storefront_country": "US"}
```

Response `CryptoPaymentQuoteResult`:

```json
{"asset": "btc", "plan": "yearly", "item_id": "", "tier": "standard", "offer_applied": false,
 "price_usd": 40, "regular_price_usd": 40, "rate_usd": 73596.9,
 "amount": "0.00054622", "amount_atomic": "54622",
 "network": "bitcoin", "decimals": 8, "quote_decimals": 8, "payment_link": true,
 "quote_ttl_seconds": 1800, "confirmation_grace_seconds": 10800, "confirmations_required": 1,
 "quoted_at": "2026-11-10T18:00:00Z"}
```

`tier` is `""` for a data pack. USDC is quoted at its price (`rate_usd` 1); its invoice adds a unique sub-cent
suffix. `confirmation_grace_seconds` is the coin list's (left out for every coin but `btc`). Refusals: as for
`/pay/crypto/intent` (`invalid_request`, `asset_unavailable`, `plan_unavailable`, `item_unavailable`,
`offer_unavailable`), with every other field empty.

## POST /pay/crypto/intent

Bearer auth (any client token of the network). Request `CreateCryptoPaymentIntentArgs`:

```json
{"asset": "xmr", "plan": "yearly", "item_id": "", "storefront_country": "US"}
```

| Field | Type | |
|---|---|---|
| `asset` | string | `usdc_solana`, `zec`, `xmr`, `tao`, `btc`, `eth` or `sol` |
| `plan` | string, optional | `yearly` or `yearly_onboarding` |
| `item_id` | string, optional | `data_1tib`, `data_10tib` or `compute_credits` |
| `quantity` | integer, optional | with `compute_credits` alone: the number of $5 steps, 1 to 20 |
| `storefront_country` | string, optional | the store's storefront country (price tier) |
| `shows_refund_code` | boolean, optional | `true` only from a client that shows its buyer the refund code: the invoice gets one, answered as `refund_code`, and its payment is unlinked once final (The unlink once final). Absent or `false`: no code, and the payment stays linked for 30 days, as before refund codes |

Exactly one of `plan` and `item_id`. Delivery is `account`: the plan, the data or the compute credits land on the
caller's network. Refusals, in the order they are checked:

| `error.code` | When |
|---|---|
| `invalid_request` | unknown `asset`; neither or both of `plan` and `item_id`; a `quantity` beside any item but `compute_credits` |
| `asset_unavailable` | the coin is off, or not configured |
| `plan_unavailable` | a `plan` or `item_id` naming a compute tier (`compute…` but `compute_credits`): crypto buys compute credits only |
| `plan_unavailable` | the coin does not sell the plan (`monthly` included), or no price is configured |
| `item_unavailable` | the coin does not sell the item; no price is configured; the price is over the per-invoice cap |
| `guest_sign_in_required` | compute credits only: the network has no sign-in method |
| `offer_unavailable` | `yearly_onboarding` while the welcome offer is not redeemable |
| `rate_limited` | more than 10 intents a minute for this network (shared with `/solana/payment-intent`) |
| `asset_unavailable` | the coin cannot be quoted now: fewer than two fresh rates, rates more than 3% apart, the scanner or its source lagging (such a coin is in `unavailable_assets`, not `assets`), the address pool empty, too many open invoices |
| `start_failed` | a database failure; a retry may work |

### Compute credits (`compute_credits`)

DESIGN-SECOND-PASS.md entry 23 §48.8 (D-TIER-14, Q-TIER-4): crypto buys compute credits, one credit one dollar of
compute, never a compute tier, which renews by itself as an invoice can't. Every coin the rail takes pays; the asset
needs no item listed in `crypto_pay.yml`. `price_usd` is `quantity` × $5, $5 to $100, and the invoice answers
`item_id` `compute_credits` with its `quantity`. After the asset, the checks are, in order:

| `error.code` | When |
|---|---|
| `guest_sign_in_required` | the network has no sign-in method |
| `rate_limited` | as above |
| `invalid_request` | `quantity` outside 1 to 20, naming the steps and the $100 an invoice |
| `item_unavailable` | this binary links no compute ledger (MG-C1) |
| `sales_closed` | nothing the network may use can spend credits yet (DESIGN-COMPUTE Q-BAL-13) |
| `balance_cap` | the invoice would take the network's compute balance past $10,000 (§9.11) |
| `daily_limit` | the invoice would pass the network's $1,500 of compute purchases this UTC day (§9.11) |
| `start_failed` | the ledger's limits could not be read |

For a new compute invoice, set `shows_refund_code` to `true` only if the client shows the code to the buyer.
Omit it or send `false` to create an invoice without a code. Only the creator receives the code and can
recover it with the original `status_token` while the invoice is open. Reuse keeps the original choice,
even if two requests race to create the invoice. The reused invoice and its nested status both omit the code.
The separate device route `POST /compute/credits/crypto` never returns a refund code, status token or payment credential.

A crypto purchase has no chargeback, so §9.11's new-account limits, which bound stolen cards, don't bind it; it names
no payer and counts to its network alone, as a Play purchase does, the daily load and the cap kept (entry 23 item
24). The limits are read when the invoice starts; one credited past them (several invoices paid at once) is credited
and flagged for review. Once the rail credits the payment, the compute ledger writes one purchase lot, market `crypto`
(6), its `market_ref` the invoice's `intent_id`, before the invoice's one-shot, so a payment is never marked credited
without its lot and a second credit of the invoice (the scanner, the reconciler, an operator) credits nothing more.
The value credited is the invoice's: its price on time, what arrived capped at the price when late. A void that wins
the one-shot reverses the lot. A payment the reconciler finds gone at its coin's final depth reverses the lot as a
store's refund does, what it paid for staying charged, for every coin, Bitcoin included (its Pro credits stand over a
reorg; a compute lot does not, TIER-6); the invoice reads `review`/`orphaned`, and an operator who finds the payment on
the chain after all credits it with a manual lot, since the invoice's own reference stays reversed.

The payment reconciliation run keeps one PostgreSQL session, and its run lock, for its whole run, and the compute
ledger takes connections of its own, so the run never writes a lot: a credit it makes marks the invoice credited, and
its orphan leg takes the credit back. `CryptoComputeLotSweep` then derives the lots from the invoices' state, after the
run releases its lock and after every scan: each credited invoice with no lot is credited one at the value credited, and
the lot of a voided invoice, or of one whose receipt is held as `review`/`orphaned` and whose credit was taken back, is
reversed. Each step is idempotent, so a crash between them leaves only what the next sweep finishes. A refund is
compute credit, never coins, but where the law requires one (Terms §16), paid as below.

An open invoice of this network for the same asset, item and delivery (not credited, not expired, nothing in
review) is returned again, with the same address and quote and a new `status_token` (every token handed out stays
valid). For `compute_credits` an invoice can only be reused for the same quantity. Only this route, whose caller holds the network's credential, does so: `/pay/data/crypto-intent` naming a
network takes no credential, and never returns an open invoice, the network's signed-in one or one an earlier caller
started there. A client token of an Embed network (one that hands its client tokens to the users of its operator's
app) gets a new invoice on every call, and its invoice is never returned to anyone else, another user of the app or
the network's own credential: the network's open invoice may be another user's. The network's root token, its API
keys and an ordinary network's client tokens get the network's open invoice back as above.


A coin switched off (`asset_unavailable`) still credits the invoices it already handed out: the kill switch stops
new invoices and re-quotes only.

A plan is sold beside any other plan of the network, whether it renews or not.

A plan's term starts where the Pro the network has already paid for ends, in whatever way it was paid (a card period,
an earlier coin year, a gift year), and at the payment when there is none, so it adds its days after those. A free trial, a
free grant and the grace after a paid period delay nothing. When the plan it waits for ends early (a refund), the term
moves up within the hour. `crypto_term` in `/subscription/balance` shows its end at once; `/subscription/details`
lists it once it starts.

After a plan is credited, the server turns off the renewal of the network's other plans where it can (a card plan or
trial at the end of its period, Google Play, Gamma). An App Store plan can only be canceled by the customer. The
balance's `crypto_other_plan` says what became of it:

| field | meaning |
|---|---|
| `store` | `stripe`, `apple`, `google` or `gamma` |
| `trial` | the other plan is a free trial |
| `renewal_off` | `true`: the server turned its renewal off for this payment. `false`: it still renews, and the customer has to cancel it at `manage_url` |
| `credit_time` | when the crypto payment was credited; the same for every answer about it, so an app can remember that a notice was closed |
| `end_time` | when the other plan's paid time or trial ends, and its next charge while it renews |
| `manage_url` | where the customer manages the other plan |

It is left out before the credit, when no other plan renewed, and when the customer had canceled the other plan
already. With several plans it names one that still renews first. `renewal_off` `true` is sent for 30 days, `false` for
as long as the plan renews. A renewal the customer turns on again stays on.

### Device invoices for compute credits (`POST /compute/credits/crypto`)

A signed member device with current billing rights can request an invoice for its own verified network
(QD-1957). Send exactly `{"asset":"btc","quantity":2}` for $10 in Bitcoin, or another supported asset
and 1 through 20 steps of $5. The route fixes the item to `compute_credits`. No payer, network, item,
duplicate field or general payment instruction is accepted. The response contains the payment instructions
and invoice id. The status token remains private. No wallet spends money when creating this invoice.
The device still cannot use the general purchase route, and a broker purchase still requires its
matching one-use approval.

### Compute credits over x402 (`POST /x402/purchase`, sku `compute_credits`)

An agent can buy credits for its own network from its wallet in $5 steps (QD-1892, QD-1904, QD-1940).
Send `{"quantity":1}` to the device gateway's `POST /v1/ur/compute/credits` under the agent's grant.
An unsigned request returns the 402 terms for the requested number of steps. Retry with the v2
`Payment-Signature` header. The signed resource stays `/x402/purchase`.

The gateway requests a budget debit at `POST /v1/budget/topup` using a payment-derived id. A refusal names
the budget line. Kind 8 counts to the same limits as calls and is excluded from balance and spend.
The device presents the payment to `POST /compute/credits/x402`. Its credential cannot use general
payment routes. Only the exact fields `sku_id` (`compute_credits`) and `quantity` (1 to 20) are accepted.
Before verification the payee consumes one unused approval for the payment, client, network, UTC day and
amount. A replay or mismatch returns 403. A confirmed refusal before settlement releases the debit.
Once settlement has been attempted the debit stands, even when the outcome is uncertain.

The sku is in `/x402/skus` and sold only when `x402.yml` lists `compute_credits` under `skus` (its `price_usd` is not
read: the price is the steps') and the binary links the compute ledger (MG-C1). The catalog quotes one step, with
`quantity` 1 and `quantity_max` 20. `POST /x402/purchase` takes `{"sku_id": "compute_credits", "quantity": n}`, n of
the ledger's $5 steps, 1 to 20 as an invoice's (0 or absent is 1), so $5 to $100 a payment; the terms quote n × $5 in
USDC. Every other sku is sold one at a time. Before the terms are quoted, and again before a payment is verified, so no
money moves for a refused purchase, the purchase is checked, each refusal a plain answer with no terms:

| Status | When |
|---|---|
| 400 | `quantity` outside 1 to 20, naming the steps and the $100 a payment; or `x402.yml` does not list the sku |
| 503 | this binary links no compute ledger (MG-C1) |
| 403 | sales closed (Q-BAL-13); the payment would take the balance past $10,000; or it would pass the network's $1,500 of compute purchases this UTC day |
| 502 | the ledger's limits could not be read |

Like a crypto invoice, an x402 payment has no chargeback: no new-account limit binds it and it names no payer, the
daily load and the cap kept. The network credited is always the caller's own, the network whose credential presented
the payment; the purchase names no other. Once the facilitator settles, the compute ledger writes one purchase lot,
market `x402` (7), its `market_ref` the settlement's transaction, so the agent's retry of the same payment, which the
facilitator settles to the same transaction, credits nothing more. A grant that fails after settlement is recorded as
`settled_not_granted`, with the payment's `quantity`, as every x402 grant's is; the payment reconciliation run leaves
compute events to `X402ComputeLotSweep`, which credits them after the run releases its lock (the ledger takes
connections of its own, which the run's pinned session may not) and records each `credited`. No receipt is mailed for
compute credits. Refunds are credits, never coins.

Response `CryptoPaymentIntentResult`:

```json
{
  "intent_id": "0b6f2f7e-4f1c-4a8e-9d1a-1f6a2b3c4d5e", "status_token": "kq3…43 chars…",
  "asset": "btc", "plan": "yearly", "item_id": "",
  "delivery": "account", "network_name": "",
  "tier": "standard", "offer_applied": false,
  "price_usd": 40, "regular_price_usd": 40, "rate_usd": 73596.9,
  "address": "bc1q…", "amount": "0.00054622", "amount_atomic": "54622",
  "memo": "",
  "uri": "bitcoin:bc1q…?amount=0.00054622&label=URnetwork&message=URnetwork%20Pro%20yearly",
  "uri_note": "",
  "network": "bitcoin",
  "network_warning": "Send BTC on the Bitcoin network to this address, exactly the amount, before the quote expires. BTC on another network (Lightning, Base, Ethereum, Solana) is not credited. A payment needs 1 confirmation, which can take a while: one sent before the quote expires is credited at the quoted price if it confirms within 3 hours of the expiry.",
  "quoted_at": "2026-11-10T18:00:00Z", "expires_at": "2026-11-10T18:30:00Z",
  "confirmation_grace_seconds": 10800, "confirmations_required": 1,
  "status": { /* CryptoPaymentStatusResult */ }
}
```

| Field | Type | |
|---|---|---|
| `intent_id` | string (uuid) | for TAO, Bitcoin, ETH and SOL also the name of the invoice's Coinbase deposit address |
| `status_token` | string | 32 random bytes, base64url without padding (43 characters) |
| `refund_code` | string | the buyer's refund code (`REFUND-` and 20 random bytes in base32, in groups of four): the value presented to claim a refund once the invoice is paid. Only for an invoice made with `shows_refund_code`, and only in the answer of the call that made it; left out of an open invoice handed out again (one credential may serve many people, such as an Embed network's users), and for any other invoice. Never kept in the call's idempotency record: a repeat of the call answers without it, and the invoice's status shows it while the invoice is open |
| `asset`, `plan`, `item_id` | string | `plan` is `""` for a data pack or compute credits, `item_id` is `""` for a plan |
| `quantity` | integer | `compute_credits`: the invoice's $5 steps; left out for anything else |

| `delivery` | string | `account`, `network` or `code` |
| `network_name` | string | the named network (delivery `network`), else `""` |
| `tier` | string | the price tier of a plan; `""` for a data pack |
| `offer_applied` | boolean | the welcome offer's price |
| `price_usd` | number | what the buyer pays |
| `regular_price_usd` | number | the item's regular price (the full yearly price under the offer) |
| `rate_usd` | number | the coin's USD rate the amount was quoted at; `1` for USDC |
| `address` | string | where to pay: a Monero subaddress, a Zcash unified address, the Solana merchant address (USDC), or the invoice's own Coinbase deposit address (TAO as SS58 with prefix 42, Bitcoin, ETH in EIP-55 case, SOL) |
| `amount`, `amount_atomic` | string | exactly what to send: price × (1 + the coin's buffer) ÷ rate, rounded up to the coin's quote decimals ($40 at $555.36 is `0.072386` XMR; mmm/ZCASH-CONTRACT.md §2.3's example `0.072387` is off by one). USDC: the price plus a unique sub-cent suffix |
| `memo` | string | USDC only: the Solana Pay reference, the memo of a transfer sent by hand. `""` for every other coin, SOL included: a SOL invoice's own deposit address identifies it, and its Solana Pay reference is in `uri` only. Show a memo only when it is not empty |
| `uri` | string | the payment URI to show as a QR and to open. Never built by a client. `""` for TAO |
| `uri_note` | string | when `uri` is `""`, why: TAO has no payment link standard (the invoice shows the address and the amount with Copy, and a QR of the address only); else `""` |
| `network` | string | the chain the payment must be sent on (as in the coin list) |
| `network_warning` | string | what to send and on which network, in English, for a person or an agent paying by hand: a coin sent on another network or a token instead of the coin is not credited |
| `quoted_at`, `expires_at` | string (time) | `expires_at` ends the window to send the payment in |
| `confirmation_grace_seconds` | integer | Bitcoin's confirmation grace, 10800: a payment sent before `expires_at` is credited at this quote's price while it is mined within this long after it. Left out for every other coin |
| `confirmations_required` | integer | |
| `status` | `CryptoPaymentStatusResult` | the invoice's current status; left out on a refusal |
| `error` | `CryptoPaymentError` | left out on success |

On a refusal every other field is empty (`""`, `0`, `false`, `null`) and `status` is left out.

URIs, exactly as the server builds them (the sdk's `CheckCryptoPaymentUri` passes each, and the address in the link
is byte for byte `address`):

- XMR: `monero:<address>?tx_amount=<amount>&tx_description=<description>`
- ZEC (ZIP-321): `zcash:<address>?amount=<amount>&message=<description>` (no memo)
- USDC (Solana Pay): `solana:<recipient>?amount=<amount>&spl-token=<mint>&reference=<reference>&label=URnetwork&message=<description>`
- SOL (Solana Pay, native): `solana:<address>?amount=<amount>&reference=<reference>&label=URnetwork&message=<description>`, never `spl-token`
- Bitcoin (BIP 21): `bitcoin:<address>?amount=<amount>&label=URnetwork&message=<description>`, nothing else
- ETH (EIP-681): `ethereum:<address>@1?value=<amount_atomic>` (wei, Ethereum mainnet), nothing else
- TAO: no URI

`description` is one of `URnetwork Pro yearly`, `URnetwork Pro yearly (welcome offer)`, `URnetwork 1 TiB data`,
`URnetwork 10 TiB data`, `URnetwork compute credits`, percent-encoded with spaces as `%20`.

## POST /pay/data/crypto-intent

No auth. Limited per client address (10 a minute). Request `CreateDataCryptoPaymentIntentArgs`:

```json
{"asset": "zec", "item_id": "data_1tib", "network_name": "alice", "email": ""}
```

| Field | Type | |
|---|---|---|
| `asset` | string | |
| `item_id` | string | `data_1tib` or `data_10tib` |
| `network_name` | string, optional | set: delivery `network`; empty: delivery `code` |
| `email` | string, optional | delivery `code`: where the code is also emailed once paid |
| `plan` | string, optional | never accepted here: a plan is `invalid_request` (the field exists only so that refusal is explicit) |
| `shows_refund_code` | boolean, optional | as for `/pay/crypto/intent` |

Refusals: as for `/pay/crypto/intent` without the plan rules, plus `invalid_email` (an email that does not look
like one) and `network_not_found` (no network has that name). Every call is a new invoice, delivery `network` as
delivery `code`: a network's name is no credential, so an open invoice, its `status_token` and its `refund_code` stay
with the caller that started it, which reads it again with `/pay/crypto/status`. The response is
`CryptoPaymentIntentResult`.

Delivery `network` is limited per client address too: `rate_limited` past a few invoices an hour from one address
(counted as for delivery `code`, in a budget of its own).

Delivery `code` (no network named) has limits of its own, so anonymous invoices cannot take every receive address:

- `asset_unavailable` when the coin does not deliver codes. USDC on Solana does not until every server runs the
  build with migration 853 (`code_delivery: false` in the server config); the coin's network delivery is unaffected.
- `rate_limited` past a few code invoices an hour from one client address (counted in memory by a hash of the
  address; no address is stored).
- `asset_unavailable` while the coin has its maximum of open code invoices (100; for TAO, Bitcoin, ETH and SOL, half
  their pool of 40 Coinbase addresses).

## POST /pay/crypto/status

No auth; the token is the credential. Limited per client address (60 a minute); over the limit the answer is HTTP
429 (keep the last state and poll again later). Poll every few seconds while waiting. Request
`CryptoPaymentStatusArgs`:

```json
{"intent_id": "0b6f2f7e-…", "status_token": "kq3…"}
```

Response `CryptoPaymentStatusResult`:

```json
{
  "intent_id": "0b6f2f7e-…", "asset": "btc", "plan": "yearly", "item_id": "",
  "delivery": "account", "network_name": "",
  "status": "confirming", "review_reason": "",
  "amount": "0.00054622", "amount_atomic": "54622",
  "received": "0.0006", "received_atomic": "60000",
  "remaining": "0", "remaining_atomic": "0",
  "excess": "0.00005378", "excess_atomic": "5378",
  "network": "bitcoin",
  "confirmations": 0, "confirmations_required": 1,
  "expires_at": "2026-11-10T18:30:00Z", "confirmation_grace_seconds": 10800, "credited_at": null,
  "balance_code": ""
}
```

| Field | Type | |
|---|---|---|
| `quantity` | integer | `compute_credits`: the invoice's $5 steps; left out for anything else |
| `status` | string | below |
| `review_reason` | string | with `review`: `underpaid`, `late_underpaid`, `extra`, `orphaned`, `voided`, `credit_failed`, `screening`, `transfer_shape`, `amount_unmatched` or `unlinked`; else `""`. Show the review copy for any value |
| `amount(_atomic)`, `received(_atomic)`, `remaining(_atomic)` | string | `received` counts mempool and mined receipts (a top-up to the same address included), but not a mempool payment the wallet flags as a double spend (it counts once mined) |
| `excess(_atomic)` | string | what arrived beyond the amount, `"0"` when nothing did. An overpayment is credited as paid; the surplus is returned on request to support, in the same coin, with the owner's go |
| `network` | string | the chain the payment is sent on |
| `confirmations` | integer | the lowest among the receipts that make up the payment (0 in the mempool; for TAO, ETH and SOL, 1 once final) |
| `confirmations_required` | integer | |
| `expires_at` | string (time) | the end of the window to send in; `null` for `unknown` |
| `confirmation_grace_seconds` | integer | as the invoice's: 10800 for Bitcoin, left out for every other coin |
| `credited_at` | string (time) or `null` | |
| `balance_code` | string | delivery `code`, once paid: the code to redeem, until it is redeemed or 30 days pass; else `""` |
| `refund_code` | string | the invoice's refund code while it is open, for an invoice made with `shows_refund_code`, to the `status_token` the invoice was made with only; left out for a token handed out with the invoice again, for any other invoice, and once credited or voided: the server keeps only its keyed hash once the payment is final |
| `error` | `CryptoPaymentError` | `quote_expired` with `expired`; `underpaid` with `review`/`underpaid` and `review`/`late_underpaid`; else left out |

`status`:

| status | when |
|---|---|
| `unknown` | no such invoice, or the token does not match. Nothing else is filled in |
| `paid` | credited. A credited invoice that later received a second payment stays `paid` (the second payment is held, `extra`, for an operator) |
| `review` | needs an operator: `underpaid` (short at expiry; Bitcoin: at the end of its grace), `late_underpaid` (arrived after expiry, Bitcoin after its grace, worth less than the price at its first-seen rate), `orphaned` (a credited payment left the chain while still linked, before its final depth or within its 30 days without a refund code: its entitlement was ended and its credit taken back, `credited_at` is `null` again, until an operator grants it again; the credit of a payment already unlinked stands, and its status stays `paid`), `voided` (a payment to an invoice an operator closed), `credit_failed` (the payment is there but its credit kept failing; an operator credits it by hand), `screening` (the payment is held by the sanctions screen; it is credited once it clears), `transfer_shape` (a TAO transfer sent as a batch, a proxy or multisig call, an EVM precompile send or a stake transfer: an operator confirms it reached Coinbase, then credits it), `amount_unmatched` (reserved for a coin whose deposit address is shared, matched by amount; not produced while every invoice has its own address), `unlinked` (a late payment worth the price to an invoice older than the retention window, 30 days: the invoice no longer knows the account it was for, so an operator matches the payment to its buyer; a `code` invoice is still credited; a gift order's invoice that received a payment within its 30 days stays linked until the payment is resolved, so it reads `unlinked` only for a payment first seen after its unlink) |
| `confirming` | received the amount, less at most the shortfall allowed (below) (or, after expiry, a late payment worth the price, less the same shortfall, at its first-seen rate), not yet at `confirmations_required` |
| `seen` | something arrived, short of the amount by more than the shortfall allowed; `remaining` says how much more to send to the same address |
| `expired` | past `expires_at` with nothing received; for Bitcoin, past `expires_at` and its 3-hour confirmation grace |
| `pending` | nothing received yet; for Bitcoin also through the grace after `expires_at`, since a payment sent in time may not be mined yet |

The shortfall allowed is the larger of 1% of the price and 5 US cents, and never more than 5% of the price: a
wallet's rounding or an exchange's fee does not hold a payment. The cents are converted at the invoice's own quote.
Such a payment is credited as paid in full, and `remaining` is `"0"`. The rule is one for every coin, for USDC paid
with its reference, and for late payments (`quote.shortfall` in crypto_pay.yml; the server's defaults are these
numbers). A client shows the status and `remaining` as they come, and applies no rule of its own.

`usdc_solana` reports only `pending`, `paid` and `expired` (Helius reports confirmed transfers only); a voided USDC
invoice is `expired`, and a payment to it is held for an operator. A late payment that covers the price is
credited.

On time is judged by the chain's time: a payment counts as made when its block was (or when it reached the
mempool), not when the server noticed, so a payment made before `expires_at` is on time even if the server sees it
later. Bitcoin is seen only in its block, so a Bitcoin payment is on time while its block is within the 3-hour
confirmation grace after `expires_at` (above).

## POST /pay/crypto/requote

No auth; the token is the credential. Limited per client address (10 a minute; `rate_limited`). Request
`CryptoPaymentRequoteArgs`: `CryptoPaymentStatusArgs` and `shows_refund_code`, which a client that shows the code
sends as it did to start the invoice, and which changes nothing: the invoice keeps the choice it was made with.
Response `CryptoPaymentIntentResult`, carrying the caller's own `status_token`, and the invoice's `refund_code` when
it has one and that token is the one the invoice was made with.

- Allowed only while nothing was received (`pending` or `expired`) and the invoice is not closed; otherwise
  `invalid_request`. An unknown invoice or token is `invalid_request`.
- Every coin but USDC: a new rate, amount and expiry for the **same address**; the old quote is kept in the
  history. A coin that cannot be quoted now is `asset_unavailable`: the same refusal, from the same cached decision,
  as a new invoice's, and the coin is in `unavailable_assets` of `/pay/crypto/assets` meanwhile.
- Bitcoin, past `expires_at` and within its 3-hour confirmation grace: `invalid_request`, with the time it can be
  re-quoted. A payment sent within the quote may not be mined yet, and a new amount would be judged against it. To
  pay meanwhile, start a new invoice: the open-invoice reuse ends at `expires_at`, so the new one has an address of
  its own, and a payment of the old quote still credits the old invoice. Before `expires_at`, and once the grace is
  over, a Bitcoin invoice is re-quoted as every coin's is.
- USDC: the amount is already in dollars, so only `expires_at` moves.

## POST /pay/alchemy (internal)

ETH's Address Activity webhook delivers here; Bitcoin has none (its scanner reads every block; BTCPAY.md §16.7). A
delivery is verified with its own webhook's signing key (`X-Alchemy-Signature`, the hex HMAC-SHA256 of the raw body)
before anything is read; an unknown webhook id or a bad signature is refused, and with no webhook configured every
delivery is refused with 503. A verified delivery only brings ETH's next chain read forward: the invoice addresses it
names as recipients are read on the next ETH scan, whatever their age. Polling the chain is the source of truth, so
ETH's availability does not depend on the webhook.

## Error codes added to `PurchaseErrorCode*`

- `asset_unavailable`: the coin is off or not configured, or cannot be quoted right now (rates, the scanner or its
  source lagging or not knowing the network's height, the address pool, too many open invoices), or does not
  deliver balance codes yet. UI: "Temporarily unavailable".
- `quote_expired`: the quote ran out with nothing received (Bitcoin: and its confirmation grace). UI offers "Refresh
  quote".
- `underpaid`: the invoice ended short. UI shows the review copy.

`CryptoPaymentError` is `{"code": string, "message": string}`.

## Unchanged

`/solana/payment-intent`, `/solana/payment-transaction`, `/pay/data/solana-intent` and `/pay/data/solana-status`
keep their shapes and behavior, but for one field each way: `/solana/payment-intent` and `/pay/data/solana-intent`
take `shows_refund_code`, and with it answer the payment's `refund_code` and unlink the payment once final as an
invoice's is; without it (every older client) the payment stays linked for 30 days, as before. `/solana/payment-intent` now has the per-network limit (10 a minute, `rate_limited`),
shared with `/pay/crypto/intent`. `/pay/data/solana-status` answers `unknown` for a reference of a USDC invoice made
through `/pay/crypto/intent` or `/pay/data/crypto-intent`: such a reference is on the chain, and must not name the
network it paid for. Those invoices are read through `/pay/crypto/status`.

## The rail behind the API (operations)

### Receiving: Coinbase deposit addresses (TAO, Bitcoin, ETH, SOL)

- The address refill, a taskworker task of every coin run each minute, keeps 40 free addresses per coin. Each is made with
  `POST /v2/accounts/<account_id>/addresses` (`{"name": <invoice id>, "network": <network>}`) with the CDP key of
  `vault/<env>/coinbase.yml` (`api.host`, `api.key_name`, `api.private_key`; the view and receive scopes), signed
  per request by the CDP SDK's JWT. The coin's wallet is looked up by its currency code (`GET /v2/accounts/TAO`,
  `BTC`, `ETH`, `SOL`): `api.account_id` is none of these wallets. The networks are `bittensor` (TAO: from Coinbase
  Exchange's public currency data, confirmed by live address requests on 2026-11-11), `bitcoin`, `ethereum` and
  `solana`.
- The invoice id the address is named with is reserved on its pool row, and the invoice that draws the address takes
  that id.
- Coinbase answering an address the pool already holds stops the refill with an error
  (`urnetwork_crypto_pay_coinbase_addresses_total{result="reused"}`): no address is ever given to a second invoice.
  If Coinbase turns out to give one static address for a coin, the coin's pool drains and it shows
  `address_pool_empty`; matching invoices on one shared address by unique amounts is designed (BTCPAY.md §17,
  `amount_unmatched`) but needs a schema change to the invoice's address uniqueness and is not built.
- Our Coinbase account's TAO wallet exists since 2026-11-11 07:08Z (on 2026-11-10 `GET /v2/accounts/TAO` still
  answered 404). Checked live that day with the rail's own `NewNamedAddress`: each per-invoice request on network
  `bittensor` returns a new address, and so does each on `solana` for SOL. Coinbase issued a P2SH address (`3…`)
  for BTC; the Bitcoin scanner matches every address type by the output's address.
- Coinbase's own crediting of deposits is not on the path: trackers listed seven Coinbase TAO send and receive delays
  in 2026, one of 4.5 days on Prime, and a credit here comes from the chain, so such a delay does not keep a customer
  waiting.

### Detection, coin by coin

- **Bitcoin** (Alchemy's JSON-RPC alone, on the free tier, `vault/<env>/alchemy.yml`; BTCPAY.md §16.7): a block
  scanner. Each scan (every minute) reads the tip (`getblockchaininfo`); each new block is read once
  (`getblockhash`, then `getblock` at verbosity 2), and every address its outputs pay is matched against every
  address an invoice was ever given (open or closed, credited, voided or past the retention unlink) in one indexed
  lookup per block, never one made more than 3 hours after the block. Only outputs
  count, summed per transaction and address, every script type (P2PKH, P2SH, P2WPKH, P2WSH, P2TR). Confirmations count
  from the block's height. The recent blocks read (24), with their hashes and what each paid, are kept with the cursor
  (`crypto_scan_cursor.recent_blocks`, written only when a scan completes): a block that is not a child of the kept tip
  is a reorg, and the scan compares the kept hashes with the chain's back to the fork point and reads the blocks
  after it again. A payment of a replaced block that the new chain does not hold is looked up
  (`getrawtransaction` at verbosity 2): mined elsewhere it is reported there, back in the mempool it is seen again,
  gone it is left to the scanner's vanished-receipt check (an invoice not yet credited only); a credited payment is
  never taken back, and the reconciler reports one the chain no longer shows as an error instead of ending it. A
  source behind the kept tip, or a chain changed below every kept block, fails the scan
  (`crypto_scan_cursor.last_error`, the scanner-stalled page after 15 minutes). At most 10 blocks a scan and never
  more than a week behind the tip (older blocks are passed over and counted in
  `urnetwork_crypto_pay_scan_blocks_skipped_total`). The screen reads each payment's senders from its inputs'
  prevouts (`getrawtransaction` at verbosity 2). No mempool read: an invoice goes from pending to confirming or paid
  when its payment is mined, and a payment is first seen at its block's time. One mined within 3 hours of its
  quote's expiry counts as sent within the quote, at the quoted price (the confirmation grace, above); only one
  mined later is valued as late, at its block's time. About 1 million compute units a month of the free tier's 30
  million (every method costs 10):
  the tip, read by each scan and by each address refill's network check, once a minute each, and each block once.
- **ETH** (Alchemy only): each invoice address's incoming transfers (`alchemy_getAssetTransfers`, `toAddress`, the
  external and internal categories), polled every 30 seconds, in exact wei; each paying transaction's receipt status
  (a reverted one moved nothing); credited once its block is at the `finalized` tag. Every other address an invoice
  was ever given is read by the scan's sweep, once a day from its own cursor through the `finalized` block (hourly
  when the webhook is off). The Address Activity webhook is
  a fast path, on when alchemy.yml names `eth_webhook_id`, `eth_webhook_signing_key` and `notify_auth_token`: the
  refill adds each new address to it through the Notify API. The webhook is made once by the owner at deploy time:
  `bringyourctl crypto alchemy-webhook [--signing-key-file=<path>]` finds the webhook for
  `https://api.bringyour.com/pay/alchemy` before it makes one, prints its id, and writes its signing key only to
  the named file.
- **SOL** (Helius RPC, `vault/<env>/helius.yml`): each invoice address's finalized signatures and their transactions
  (`getSignaturesForAddress`, `getTransaction` jsonParsed); system transfers to the address count, the sources are the
  senders. Every other address an invoice was ever given is read by the scan's sweep, hourly, from the newest
  signature it examined. The Helius webhook's native branch only brings a read forward. The hourly Solana reconcile also reads the
  chain for every open USDC Solana Pay reference and credits a payment whose webhook delivery was lost.
- **TAO** (snow's Finney node, through `st.yml`): every finalized block once a TAO invoice address has been issued
  (none before), at most 100 a scan and never more than 300 behind the finalized head, its transfers matched against
  every address an invoice was ever given in one lookup a scan; the reader's requests to the node are paced (at most
  20 a second), budgeted (500 a scan) and counted by method (`urnetwork_crypto_pay_tao_node_requests_total`); each
  block decoded with its own runtime's metadata (`System.LastRuntimeUpgrade`), never
  replaying history across runtime upgrades. Only top-level `Balances.transfer_keep_alive`, `transfer_allow_death`
  and `transfer_all` calls to the invoice address are credited by themselves; every other shape (batches, proxy,
  multisig, the EVM precompile, stake transfers) is held as `transfer_shape`. An undecodable extrinsic is skipped and
  counted; a runtime the reader cannot read pauses it (`urnetwork_crypto_pay_tao_reader_paused`) without
  crash-looping. **The TAO scanner's first run on mainnet must pass the SN25 validator's deploy gate**: snow's node is
  shared with the validator.
- **Watch windows** (ETH, SOL): an open invoice's address is read every scan; one that expired, was credited or
  was voided in the last 24 hours once every ten scan intervals; an address a webhook names, at the next scan
  whatever its age; every other address an invoice was ever given by the sweep (above). Bitcoin and TAO match every
  issued address in every block they read. A payment to an old invoice is judged by the late-payment rules: credited
  where they credit (valued at its first-seen rate), else held for an operator (`late_underpaid`, `extra`, `voided`,
  `unlinked`).

### Rates

Kraken (`XMRUSD`, `ZECUSD`, `TAOUSD`, `XBTUSD`, `ETHUSD`, `SOLUSD`) and Coinbase's exchange rates for every coin
they list; at least two fresh answers within 3%, quoted at their median. CoinGecko is dropped for every coin but
Monero, which Coinbase does not list. CoinPaprika, the planned second source for Monero, was checked on 2026-11-10:
its keyless tier is "Personal use only. Commercial use starts with Starter" ($99 a month), and showing the data to
customers needs Enterprise (coinpaprika.com/api/pricing and its API FAQ; the API terms of February 2026 require
attribution). It is not used: Monero keeps Kraken and CoinGecko until the owner names its second source, since one
source alone never quotes. `config/main/crypto_pay.yml` still names `coingecko` for Zcash; the server drops it and
logs that it did.

### Sanctions screening

Before a TAO, Bitcoin, ETH or SOL credit, every sender the chain names is screened with `cryptosanctions.Match`
against the newest `config/all/crypto/<release>/` table (refreshed by `cryptoctl` on every release build): a match
holds the payment (`sanctions_hold`, shown to the buyer as `screening`) for the owner and counsel; a sender that
cannot be screened, or a missing table, holds it too (`screening_unavailable`), and the scanner screens it again
each scan, never crediting it unscreened. Every refund destination is screened, in every coin
(`bringyourctl crypto refund` refuses a match or an address the table cannot read). An operator credits a cleared
sanctions hold only with `bringyourctl crypto credit --sanctions-cleared`. USDC on Solana keeps its own credit path
and is not screened at credit.

### Refunds

A refund is sent by hand from Coinbase, each with the owner's go, to an address taken from the customer's own message
and screened. The destination is never the observed sender, which may be an EVM mirror, a multisig, a proxy or an
exchange (address poisoning is a known scam). TAO refunds take an SS58 address under any prefix, written with
prefix 42.

The operator tools only record a return the owner made (owner decision 3, 2026-12-10); a return starts only when the
customer asks for one. Each is a dry run that prints a digest, then a commit of that digest:

- `bringyourctl crypto refund --refund-code=<code>` refunds a credited payment by the refund code its buyer presents,
  whether what it bought still runs or is over: the code's keyed hash finds the invoice (or a payment of the old
  Solana Pay endpoints), and the pointers it derives find what it bought. What runs ends (a plan's renewal, its Pro
  balance and its running Pro cycle grant; a data pack's balance; a data code, voided or its balance ended; a gift
  order's unredeemed codes), and each renewal window and data balance it covers is marked refunded, so the
  subscriptions dashboard's revenue and data-pack fulfilment stop counting it. `refunded_at` is the invoice's
  one-shot, and a refunded invoice is never credited again (nor uncredited by a payment that then seems to leave the
  chain). It is the only way to what a payment unlinked with its code bought: nothing the server keeps derives it.
- `bringyourctl crypto refund --intent=<id>` and `--reference=<reference>` refund a payment made without a refund
  code (before refund codes, or by a client that does not show it) the same way, linked or unlinked, through its old
  pointer keyed by its id or reference. A payment that keeps a refund hash is refused there: its refund needs its
  code.
- `bringyourctl crypto return` records coins sent back for a payment that bought nothing: a receipt held for review
  (any reason but `orphaned`) or ignored moves to the receipt state `returned`, an unfulfilled USDC payment to the
  reason `returned`, with the outgoing transaction. Neither counts as uncredited, alerts, holds a gift invoice from
  its unlink, nor can be credited.
- `bringyourctl crypto not-a-payment` closes the record of an unfulfilled USDC transfer that is not a customer's payment,
  one signature at a time, with the same effect and a `not_a_payment` event.

### Alerts and metrics

The monitor's payment failures signal (SIGNALS.md §2.22) pages on `crypto-sanctions-hold`,
`crypto-screening-unavailable` and `crypto-scanner-stalled` (a scanner that succeeded before and has not for 15
minutes, including a paused TAO reader) and warns on `crypto-payment-held` (`transfer_shape`, `amount_unmatched`).
The dashboard "urnetwork / crypto payments" charts every `urnetwork_crypto_pay_*` metric.

### The unlink once final

A crypto payment whose client shows its buyer the refund code stops being linked to the account it paid for once it is
credited and its chain is final (owner, 2026-12-10; decision 30, 2026-12-11: as clients update; decision 31: once
final), for every coin and for the old Solana Pay endpoints, and only a refund hash is kept. The client says it shows
the code with `shows_refund_code: true` on the call that starts the invoice or intent (`/pay/crypto/intent`,
`/pay/data/crypto-intent`, `/pay/gift/crypto-intent`, `/solana/payment-intent`, `/pay/data/solana-intent`; a
`/pay/crypto/requote` takes it too, and changes nothing: an invoice keeps the choice it was made with, as does an
open invoice handed out again, and a status never makes a code). Only a UI that displays the code may set it.

The credit is as fast as before, and keeps the link: until the payment is final, one that leaves the chain still loses
what it bought, as it did before refund codes, since the reconcile follows the link to end its grant and take the
credit back. Final is each chain's finality rule, `model.CryptoPaymentFinality`, to which `final_confirmations`
defaults:

| coin | final at | about | rule |
|---|---|---|---|
| `xmr` | 10 blocks | 20 minutes | an output is spendable 10 blocks deep (`CRYPTONOTE_DEFAULT_TX_SPENDABLE_AGE`) |
| `zec` | 24 blocks (72 from NU7) | 30 minutes | proof of work with no finality gadget; the rail's final depth |
| `btc` | 6 blocks | an hour | the whitepaper's attacker analysis; deposits are held at Coinbase |
| `eth` | the finalized checkpoint | 13 minutes | Casper FFG, two epochs; the scanner reads the `finalized` tag, so a credit is final |
| `sol` | the finalized commitment | 13 seconds | 32 slots rooted by a supermajority; the scanner reads it, so a credit is final |
| `tao` | the finalized head | a minute | GRANDPA finality; the scanner reads it, so a credit is final |
| `usdc_solana`, Solana Pay | a minute after the credit | | Helius delivers at the confirmed commitment, finalized about 13 seconds later |

The scanner unlinks a coin's invoices in the scan that marks their receipts final
(`model.UnlinkFinalCryptoPaymentIntents`); the unlink job takes any it missed, and the USDC and Solana Pay payments.
The unlink:

- the invoice forgets its network, email and grant handles (but a data code's while it is not redeemed: no account
  holds it yet, and its buyer reads it with the status token; the redemption drops it in its own transaction), and
  the evidence of its price tier; every exact time of the invoice, its receipts and its pool address (a Coinbase
  deposit address included) becomes the day, and its quotes are deleted;
- what it bought takes ids derived from its refund secret: the renewal's transaction id (`sol/` and the pointer for
  a SOL year, so the term and Manage subscription still name SOL), a data pack's purchase token, a data code's
  purchase event, a gift order's code base (the order forgets the invoice, and keeps its codes, its cards and its
  buyer's address, which its cards are owed to). Each is an HMAC-SHA256 of the secret under the server's pepper;
- the invoice keeps the refund hash, another HMAC of the secret, and forgets the secret. From then on the server holds
  no value that ties the payment, its address or its transactions to what it bought: the pepper derives neither the
  pointers nor the hash without the buyer's code;
- the messages the credit owes are keyed by what the network holds (the balance, the code), never by the payment;
  the reconcile's audit rows of the crypto stores name no network, and their times become days; the sales channel's
  notice names no network, and holds none for a payment whose client showed the code;
- every time written later on a row that names it is a day: a receipt's update, state, confirmation and final mark, a
  data code's made time (its redeem window stays), and the final quote's rate answers lose the times they were
  fetched at; a USDC invoice's recorded payments (an underpayment of its quote, a memo-less payment whose note names
  it) lose their network, as an old endpoint's do;
- the idempotency record of the calls that start an invoice or an intent, and of a requote, keeps their answers
  without `refund_code`: a client whose first answer was lost reads the code from the invoice's status, which shows
  it while the invoice is open.

Kept for accounting, with no account link: the coin, the amount quoted and received, the USD value it was credited at,
the price and tier, the rate sources, the transaction ids and addresses (the scanner still knows every address an
invoice was given), and the day. A payment of the old Solana Pay endpoints records its revenue in whole cents, without
the sub-cent suffix that makes its quote unique, so its renewal's or balance's revenue is the plan's price, never the
payment's own amount; an overpayment's cents stay revenue, and can still be matched against the chain. Every accounting window (the pay-in sweep's weeks, the dashboards' days) is
day-aligned, so the days lose nothing. Someone with database access could still correlate an amount and a day with
a subscription record; the launch notes say so. The transaction ids and block heights, which the reconcile and the
ledger check need, carry the chain's own times, and a credit lands within the scanner's delay of its payment reaching
credit depth, so a reader who also reads the chain narrows that to minutes. A Coinbase address keeps the invoice id it was named with, which names
no network. The sanctions screen keeps no record of its own: a hold is its receipts' state and reason (which stay, for
the owner and counsel), and the senders it read are never stored.

What still ties a credited payment to a person, and for how long:

- a data code bought with an email, until it is redeemed or 30 days pass: its invoice keeps the code for the status
  token, and the email that carries the code (its buyer's address and the code) stays in the outbox for its week
  (`accountMessageRetention`). Neither names a network;
- a refund by refund code: its event names the payment and its markers what it ended, written together, so a
  refunded payment is tied again to what it bought, by its buyer's own claim;
- backups and the write-ahead log keep the rows as they were before the credit, for their own retention.

A payment that leaves the chain once it is final, which its chain's rule says does not happen, keeps its credit:
nothing the server holds finds what an unlinked payment bought. The reconcile records it once for an operator and
marks its receipt orphaned. The Solana reconcile leg re-verifies only a Solana Pay payment still linked: it finds
what a payment bought only through the link.

An invoice or Solana Pay intent made without `shows_refund_code`, by an older client or before refund codes (an
invoice still open at the deploy included), has no secret and gets none later: it stays linked as before refund codes,
is unlinked 30 days after its credit with the old pointers keyed by its id or reference, which the server derives, and
is refunded by `--intent` or `--reference`, linked or not.

The unlink job (`CryptoPaymentUnlinkFinal`, under the RunOnce key `crypto_payment_unlink_final`, which an older
build does not know, hourly and a minute after a taskworker starts; a pending `crypto_payment_unlink` task of an
older build hands the job over) unlinks: every credited invoice and paid Solana Pay intent with a refund secret once
final (one the scanner missed, one an older api or taskworker credited during a deploy, and every USDC and Solana Pay
payment); every one without, 30 days after its credit; every invoice never credited, 30 days after it was made (until
then a late payment still credits the account it was for; a gift order's invoice holding a payment stays linked until
the payment is resolved, owner 2026-11-16; and a credit that read such an invoice before its unlink is refused); the
code of every unlinked data code invoice redeemed, or credited 30 days ago; and the network of every unfulfilled
Solana payment, and of every crypto store's event, older than 30 days.

### Database

The reserved invoice id of a Coinbase address lives in `crypto_payment_address.intent_id` (migration 853), which a
free row did not use, and a SOL renewal's coin in its transaction id. The unlink once final adds
`crypto_payment_refund_schema.go`: `refund_secret` and `refund_hash` on `crypto_payment_intent` and
`solana_payment_intent` (nullable, no default, no rewrite), a unique partial index on each `refund_hash`, and a
partial index on `crypto_payment_intent.balance_code_id`. Apply it before the api and taskworker that use it.
