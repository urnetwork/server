# DB-GROWTH-1217: why the contract days grow, and the levers (2026-12-17)

The owner asked whether Main's database disk is stabilizing. It is not. This note covers four things:
why the daily contract partitions keep growing, which tables scale with what, why the usage archive
grows about 65 GiB a day, and which levers would slow the growth, with their sizes.

**Sources.** Read-only measurements of Main taken on 12-17 between 06:00Z and 06:40Z:
- the 06:00Z health round's disk figures;
- the catalog and `pg_stats` of the 12-16 day leaves;
- a 0.005% page sample (TABLESAMPLE SYSTEM, 10,138 contracts) of the 12-16 `transfer_contract` leaf,
  joined by key to its close, report and sweep leaves and to `network_client`;
- a sample of 45,831 rows of a weekly usage-archive leaf;
- Mimir rates at 12:00Z on 11-20, 11-30, 12-07, 12-12 and 12-16;
- the server and connect sources at today's main.

Nothing was changed in production.

Conventions:
- Sizes are GiB (2^30).
- "Day" means a contract day partition: the six leaves of one UTC day of contract ids.
- Sample percentages carry about ±1 point at 10k rows and about ±8 points at 100 rows.

## 1. Summary

- **Free space falls about 19 GiB an hour**, roughly 456 GiB a day gross, against about 299 GiB a day
  of returns. Returns are the day retirement (S1) and the midnight drops. The net is about −157 GiB a
  day. At 06:00Z there were 3,500 GiB free (75% of 14,077 GiB used).
  - The 500 GiB floor arrives between 01-05 and 01-18, depending on the exports and on S1 timing.
  - With no returns at all it arrives in 6.6 days.
- **Bytes per contract are flat; the contract count grows.**
  - A day costs about 1,898 bytes per contract across the six contract tables (1,847 on 12-07). Bloat
    is not the driver.
  - Contracts per day went from 140M (11-30) to 164M (12-07) to 187M (12-16), up 34% in 16 days. So
    the day size went from 282 to 331 GiB.
  - With an 18-day horizon, each extra GiB of day size adds 18 GiB to the steady state. That is why
    the returns from dropping old, smaller days never catch up.
- **The hosted proxy drives the growth.**
  - Its contract opens rose from 446/s (11-20) to 568/s (11-30) to 1,035/s (12-16). Over the same
    period the api's opens went from 923/s to 1,086/s, and the taskworker's stayed at 89–145/s.
  - Hosted contracts per MB of proxy traffic doubled, from 12.1 (11-30) to 26.7 (12-16).
  - In the sample, hosted window clients and the providers' return contracts to them are **64% of all
    contracts**. The egress prober and its returns are 15%, and app-to-app traffic is 21%.
- **Most contracts carry almost nothing.**
  - 39% carry zero bytes, and 72% carry 4 KB or less; that 72% carries 1.05% of the bytes.
  - 2.5% of contracts carry more than 64 KB, and they carry 87% of the bytes.
  - The median contract lives 300 s, which is the sender's 5-minute idle timeout.
- **The close, report, sweep and escrow tables scale with contracts,** at 2.00, 1.70, 0.66 and 1.00
  rows per contract. Together they are 62% of a day.
- **The usage archive grows by one row of about 380 bytes for every settled contract the reaper deletes.**
  - 53% of those rows are zero-byte snapshots that credit nothing.
  - Its growth follows contract creation with an 18-day lag, so it will keep rising toward about
    66 GiB a day (today's day size) and beyond.

**Levers** (§7). "GiB/day" is the reduction in gross growth at today's volume. 1% of contracts is about
3.3 GiB a day in the day partitions, plus about 0.7 GiB a day in the archive once reaped.

| # | Lever | GiB/day | Kind | Owner decision |
|---|---|---|---|---|
| L1 | Hosted proxy: no full window for a device until it relays user traffic | ~40–60 (+8–12 archive); ~17 (+~4) as measured 12-17 | server code, ships with the proxy | built 12-17 on the owner's go (§7) |
| L2 | One opening contract per (window client, provider) pair across parallel send sequences | up to ~50, overlaps L1 | connect design | yes: design + throughput/cellular tests |
| L3 | Halve the egress prober's contracts (reuse per provider, or a lower cadence) | ~24 (+5 archive) | taskworker code | yes: probe cadence |
| L4 | Do not archive zero-byte settled contracts | ~17–22 of the archive's 55–65 | trigger migration | built with §10 (owner 12-17) |
| L5 | Zero-byte usage snapshots without the provider list | ~10 (+~12 archive unless L4) | settlement code | mostly moot after §10: ~2 left, not built |
| L6 | Reaper horizon 18 → 16 (or 14) days | one-time +660 (+1,300); slope −11% (−22%) | control value | yes: SN25 epoch slack |
| L7 | Sweep payment indexes made partial (`payment_id IS NOT NULL`) | ~7 | operator DDL + migration | yes: a lock window on 25 leaves |
| L8 | HOT settle on `transfer_escrow` (unsettled set out of the partial predicate) | ~8–11 | structural | design first |
| L9 | The REINDEX kit (18 leaves) | one-time ~870 | operator | already planned |

None of these is both large and free of a decision, so this round implemented no code. §8 lists the
ideas that looked like levers and are not.

**What stabilizes the disk.**
- The contract families stop growing once the day size stops growing. The returns then match the
  inflow, so the net is the plain tables: about +11 GiB a day, by difference (gross growth minus the
  live day, the archive and the returns).
- The archive stops growing only if its exports keep pace. That needs SN25 epochs recorded on time,
  since unrecorded epochs pin its floor (§6).
- So the first goal is to bend the hosted contract count (L1–L2). L4 is the archive's biggest lever,
  and L6 or L9 buy time.

## 2. Disk state (06:00Z)

| | |
|---|---|
| Free | 3,500 GiB; 75% of 14,077 GiB used |
| Gross slope | −19.0 GiB/h over 24 h; −18.9 since the 00:20Z drop; −17.1 in the 6 h before it |
| Returns, last 24 h | 299 GiB: S1 250 and the midnight drops 49 |
| Net, last 24 h | about −157 GiB a day, excluding one-off drops |
| WAL | 64 GiB, flat |
| REINDEX | 0 of 18 leaves, about 870 GiB to gain |
| Floor of 500 GiB | 01-18 as planned (3 export nights, S1 on time, flat days); 01-11 with no exports; 01-05 if the day size keeps rising +5 GiB a day; 6.6 days with no returns |

Families at 06:00Z (GiB): transfer_contract 2,065; usage archive 1,292; contract_close 951;
transfer_escrow_sweep 810; contract_close_report 773; transfer_escrow 637; client_reliability 477.

The big plain tables are not growing today:
- close evidence: 795 GiB;
- network_client: 536 GiB;
- provide_key: 336 GiB.

In a 230 s window at 06:35Z their deletes matched or exceeded their inserts (close evidence 291M
inserts against 355M deletes a day), and plain tables reuse freed space in place.

## 3. A contract day: rows and bytes

The 12-16 day leaves, after their day: 187.08M contracts. "B/row" is heap or index pages over live
rows.

| Table | Rows per contract | Heap GiB | Index GiB | Heap B/row | Index B/row | B per contract |
|---|---|---|---|---|---|---|
| transfer_contract | 1.00 | 76.8 | 49.1 | 441 | 282 | 723 |
| contract_close | 2.00 | 38.0 | 21.6 | 109 | 62 | 342 |
| contract_close_report | 1.70 | 28.7 | 24.3 | 97 | 82 | 304 |
| transfer_escrow_sweep | 0.66 | 28.7 | 23.6 | 250 | 206 | 300 |
| transfer_escrow | 1.00 | 19.7 | 19.9 | 113 | 114 | 228 |
| contract_extender | 0.003 | 0.1 | 0.0 | | | 1 |
| **Day** | | **192** | **139** | | | **1,898** |

**Trend.** transfer_contract cost 736 B per contract on 11-30 (counting inserted rows), 735 on 12-07
and 723 on 12-16. The day as a whole cost 1,847 B per contract on 12-07 and 1,898 on 12-16. The
leaves' dead tuples are near zero after their day, and fillfactor is the default. The day grew from
282 to 331 GiB because it held 23M more contracts, not because rows got wider.

**Where the bytes are in transfer_contract:**
- **`provider_usage` (the SN25 usage snapshot, jsonb)** averages 223 bytes of the 441-byte heap row,
  about 39 GiB a day. A snapshot stores each provider's client and network id as 36-character
  strings, and zero-byte snapshots still list their providers (215 bytes).
- **Indexes per day:**
  - (destination_id, create_time) 13.0 GiB; (destination_id, close_time) 12.8; primary key 10.8;
  - closed usage (close_time, contract_id) 7.2; the two unresolved pair indexes 3.9; payer 0.6;
    the rest 0.8.
  - The close-column indexes are the HOT-close redesign's scope (design/hot-contract-close-1216). The
    12-17 index review found all of them needed.
- **Updates:** 213M a day (1.14 per contract), of which 4.7% are HOT and 59% go to a new page.

## 4. Who opens the contracts

### 4.1 By service

`urnetwork_contract_opened_total`, per-second rates over the hour before 12:00Z:

| Day | api | proxy | taskworker | total |
|---|---|---|---|---|
| 11-20 | 923 | 446 | 145 | 1,514 |
| 11-30 | 959 | 568 | 127 | 1,654 |
| 12-07 | 925 | 681 | 89 | 1,695 |
| 12-12 | 1,266 | 1,027 | 121 | 2,414 |
| 12-16 | 1,086 | 1,035 | 128 | 2,249 |

The api count includes the providers' return (companion) contracts, which provider apps request over
their control channel.

**Hosted proxy at the same hours:**

| | 11-20 | 11-30 | 12-07 | 12-16 |
|---|---|---|---|---|
| Active devices | 12.4k | 19.0k | 24.1k | 32.1k |
| Device builds/s | 18 | 36 | 51 | 81 |
| Session MB/s | 23.6 | 47.0 | 56.8 | 38.7 |
| Window candidates/s (all outcomes) | | ~240 | | ~375 |
| Contracts per MB | 18.9 | 12.1 | 12.0 | 26.7 |

The 12-16 window candidates were 276 admitted, 55 failed ping, 19 surplus, 16 declined by the strict
cap, 6 handovers and 3 canceled. Removals were 147 closed, 76 verdict, 47 idle trim, 11 unhealthy and
6 handover.

### 4.2 By origin, in the sample

Contracts are classified by the source and destination clients' registration: the hosted device
description, the egress prober's, or any other. A source whose registration is gone is counted apart.

| Origin → destination | Share of contracts | Zero-byte | ≤ 4 KB | Share of bytes | Median life |
|---|---|---|---|---|---|
| Hosted window client → provider | 37.6% | 20% | 71% | 4.9% | 360 s |
| (registration gone) → provider, same pattern as hosted | 8.5% | 27% | 78% | 1.1% | 360 s |
| Provider → hosted window client (return) | 14.7% + 3.5% gone | 51% | 68% | 48.4% | 495 s |
| Egress prober → provider | 7.6% | 40% | 66% | 2.1% | 19 s |
| Provider → prober (return) | 7.0% | 49% | 57% | 16.5% | 169 s |
| App → app | 14.7% | 65% | 87% | 4.5% | 30 s |
| App → app (return) | 6.5% | 59% | 80% | 22.4% | 175 s |

The hosted proxy accounts for about 64% of contracts and 54% of bytes.

### 4.3 What a contract carries

| Bytes carried (usage snapshot) | Originals | Returns | All | Share of bytes |
|---|---|---|---|---|
| 0 | 22.4% | 16.6% | 39.0% | 0 |
| 1–400, of which n×60+1 (1–5 bare 60-byte packets) | 16.3% (5.9%) | 1.2% | 17.5% | 0.04% |
| 401 B–4 KB | 12.2% | 3.7% | 15.9% | 1.0% |
| 4–64 KB | 17.0% | 8.0% | 25.0% | 12.4% |
| > 64 KB | 0.4% | 2.1% | 2.5% | 86.6% |

- 76.6% of contracts are 1 MiB grants: the first contract of a send sequence (connect's ramp
  1 → 32.75 → 64.5 → 96.25 → 128 MiB).
- Grants of 32 MiB and more are 14.6% of contracts, and 97–100% of them are zero-byte. About 42% of
  them are prober contracts and their returns, and 32% are returns to hosted clients. Their sizes
  (44 and 42.75 MiB) match the ramps of other provider builds.
- connect's own successor prefetch is already lazy. It needs 64 KiB used and an expected run-out
  within 30 s, so these zero-byte grants are not today's client prefetches.

### 4.4 Hosted window clients

- **48% of hosted-sourced contracts open within a minute of their window client's registration.**
  31% of those carry zero bytes, and their window clients live a median of 13 minutes. Window-client
  creation is the largest single driver. It comes from device builds (81/s) times the window size
  (Pro 5 + 1, free 2 + 1), plus candidate churn (failed ping, surplus, verdict removals).
- **Siblings.** For 100 sampled hosted pairs:
  - 24% had another contract to the same provider created **under a second** earlier;
  - 11% had one 1–60 s earlier, 25% 1–5 minutes earlier, 4% 5–15 minutes earlier;
  - 36% had none within 15 minutes.

  So a window client often opens two or more sequences to one provider at once, each with its own
  1 MiB opening contract. The send sequence identity includes the logical lane, force-stream and
  encryption role; which of these opens the siblings is not established.
- **Idle reopens are not the driver.** Only 4% of hosted pairs reopened 5–15 minutes after the
  previous contract (§8).

## 5. Close, report, sweep and escrow tables

All four scale with contracts, with their row counts per contract fixed (§3).

- **contract_close: 2 rows per contract (source, destination).**
  - The heap is 109 B per row, for about 55 bytes of data.
  - 76% of its 121M daily updates are HOT.
  - `legacy_checkpoint_byte_count` is 99.9% NULL and `settlement_completion_checkpoint_byte_count`
    82% NULL; NULLs cost only bitmap bits.
- **contract_close_report: 1.70 rows per contract.**
  - 37% of reports are checkpoints and the rest are finals. The receive side's idle timeout is 120 s
    and the send side's 300 s.
  - Each report also writes one close-evidence row (291M a day), but that table is plain and steady
    (§2).
- **transfer_escrow_sweep: 0.66 rows per contract.** Zero-payout contracts get no sweep (34% of
  escrows pay out zero).
  - `provider_payouts` (jsonb) averages 135 of the 250-byte heap row.
  - **`payment_id` is NULL in every row** of the 11-30, 12-07 and 12-16 leaves. They have taken no
    update at all (n_tup_upd 0), the 11-30 leaf across two Sunday payouts. That fits the payout
    cutover, under which payments no longer stamp sweeps; confirm it before L7. Yet
    (payment_id, contract_id) costs 6.0 GiB a day and (network_id, payment_id, payout_byte_count)
    1.7 GiB a day, all NULL entries (L7).
  - `payout_net_revenue_nano_cents` is always 0.
- **transfer_escrow: 1 row per contract, updated once at settle.**
  - **None of its 187M daily updates is HOT.** The settle update changes `settled`, a column in the
    unsettled partial index's predicate, and a predicate column blocks HOT.
  - So the primary key holds two entries per row: 97 B per row against about 50 compact. That is
    about 8 GiB a day, plus about 3 GiB of heap bloat (L8).

## 6. The usage archive

- **What it is.** The reaper's capture trigger copies (contract_id, outcome, close_time,
  provider_usage) of every settled contract it deletes into a weekly leaf by close time.
- **Size per row.** About 380 bytes: 289 bytes of heap (277 of tuple), then 38 bytes in the primary
  key and 53 in (close_time, contract_id).
- **Why it grows 55–65 GiB a day.** Its inflow is the contracts the reaper deletes, and the reaper
  runs in bursts: 155M rows a day from 06:26 to 06:32Z, 9M a day from 06:32 to 06:36Z.
  - At a steady 18-day horizon, each day's inflow is the cohort created 18 days earlier: 140M
    contracts for 11-30 and 187M for 12-16, about 50 to 66 GiB a day.
  - So the archive follows contract creation with an 18-day lag. The 24-hour mean of about 65 GiB
    includes catch-up.
  - It reaches today's cohort size around 01-03 and keeps growing with contracts.
- **What is in it** (sample of 45,831 rows from the week of 11-16):
  - 53.1% are zero-byte snapshots, which credit nothing;
  - 14.9% are unconfirmed expiry snapshots;
  - none are NULL;
  - `provider_usage` averages 221 bytes, and 215 bytes even when zero, because providers are listed
    with 0 bytes.
- **What pins it.** A weekly leaf leaves Main only through an export, and only once it lies entirely
  below the SN floor: the earliest unrecorded epoch window minus 7 days.
  - With epochs 7, 9 and 10 unrecorded, the floor is 11-13.
  - Seven weekly leaves (10-19 to 11-30) are on Main. Three of them are below the floor and wait for
    export nights.
- **Narrowing options:**
  - The snapshot values are below the TOAST threshold, so they are never compressed. Forcing
    compression gains little, because the payload is mostly hex ids (§8).
  - The real levers are fewer rows (L4: 53% of rows are zero-byte, 33% exactly zero-byte with no
    expiry or exclusion, §10.3) and shorter zero-byte snapshots (L5).
  - A binary snapshot format would also work, but it changes the SN25 proof readers and the export
    format.

## 7. The levers

### L1: hosted devices build a full window only after user traffic

- **Why.** Window-client creation drives the hosted contracts (48% open at registration, §4.4). In
  the measurement of 12-07, about 70% of device builds relayed nothing (proxy_device_unused_reopen.go);
  this was not re-measured today.
- **The change.** A device starts with one exit and grows its windows on its first user traffic. The
  idle trim already holds a window at one exit after 10 idle minutes and refills it at once on
  traffic.
- **Saves** about 40–60 GiB a day, plus 8–12 in the archive. That counts the opening contracts and
  their returns, at a 50–70% unused share.
- **Ships** with the server deploy, since the proxy builds connect from source.
- **Risk.** A cold device's first request waits for its window to grow, which matters given the
  owner's focus on proxy speed. **Owner decision.**

**Measured and built, 12-17 (owner: "Yes, measure then build").**
- **Measured** (Mimir 1-hour rates at 07:10Z and 6, 12 and 18 hours before; a 5-minute count of
  the build lines; a page sample of 4,405 of the 12-17 contracts):
  - The hosted proxy built 70–80 devices a second, 99% of them for an HTTP request. 15–17 a second
    closed idle having carried no user traffic: about 22% of builds, not the 70% of 12-07, since the
    unused-reopen hold and the 2-minute unused hold of 12-07 now stop most repeated cold opens.
  - 40% of all contracts open within 150 s of their hosted window client's registration: about 3.2
    contracts per window client (2.0 originals, 1.2 returns), and about 11 per device build.
  - So devices that never carry traffic open about 8% of all contracts. One exit per such device
    saves about two thirds of that: about 5% of contracts, **about 17 GiB a day** of contract
    leaves plus about 4 in the archive once reaped. The 40–60 above assumed the 12-07 unused share.
  - Time to the first request: a device is built for its first request (99%), whose first byte took
    a median 1.6 s (cold) to 2.1 s (reopen) and a 90th percentile of 4.5–6.7 s.
- **Built** (connect `MultiClientSettings.UserTrafficCarried`, the cold hold,
  ip_remote_multi_client_cold_hold.go; sdk `DeviceLocalSettings.UserTrafficCarried`; the proxy's
  `setProxyDeviceWindowActivity`):
  - A hosted device's windows hold one exit between them until its first user traffic (a relayed
    byte, a WireGuard packet, an attached device-rpc session; an open is not traffic). The lead
    window builds it, and its enumerator mints nothing ahead.
  - If the device still holds no exit a second after its windows start (`ColdHoldHedgeTimeout`),
    the other window builds one: a hedge for a lead candidate that is slow or fails.
  - The first traffic wakes the windows (the proxy signals it at once, not only after its 1 s gap),
    and they expand to their targets within one expansion.
  - Fixed destinations, among them unique-exit pins, and apps are unchanged. The client limits are
    untouched.
- **Taken back,** 12-31: hosted devices' windows form in full from the start again. With the hold, a
  device's first connection had one exit to go over. connect keeps the hold for a host that asks for it.
- **First-request cost,** in connect's cellular link model (16 seeds per profile, the device's
  window clients reaching their providers over the link): the first exit came a median 30 ms later
  on poor LTE (340 against 310 ms, at most 390 ms) and 40 ms later on very poor (920 against
  880 ms, at most 2.25 s against 1.03 s, where the hedge carried the slow seeds).

### L2: one opening contract per pair across parallel sequences

- **Why.** 24% of hosted contracts have a sibling to the same provider opened within a second
  (§4.4).
- **The change.** Find which sequence identities open the siblings (logical lanes, force-stream,
  encryption roles). Then either let sibling sequences take contracts from one shared opening grant,
  or keep hosted window clients to one data sequence until a contract fills.
- **Saves** up to about 50 GiB a day, overlapping L1.
- **Ships** in connect. The hosted proxy gets it with the server; apps and providers need releases.
- **Risk.** Throughput and head-of-line blocking; it must pass the cellular regression suite.
  **Design and decision.**

### L3: the egress prober's contracts

- **Why.** The prober and its returns are 15% of contracts, 40–49% of them zero-byte.
- **The change.** Halve them, either by reusing a probe client's contract per provider across probes
  or by probing less often.
- **Saves** about 24 GiB a day, plus 5 in the archive.
- **Risk.** Probe freshness and the zero-carry judge. **Owner decision on cadence.**

### L4: archive only credit-bearing snapshots

- **The change.** The capture trigger skips a settled contract whose snapshot is exactly zero-byte:
  byte_count 0, with no expiry, exclusion or legacy exclusion.
- **Why it is safe for credit.** Every reader of the archive sums bytes, and the owner's zero-byte
  rule of 11-21 states that such contracts add nothing any reader sums, pays, awards or bills.
- **Saves** about 17–22 GiB a day of archive growth: the 33% of rows that are exactly zero-byte with no
  expiry or exclusion (§10.3). The other zero-byte rows are expiry snapshots, which stay.
- **The work.** A trigger-body migration with its monitor contract, and a check of every archive
  reader: the epoch census, the extender pool, close originals, export verification and restore.
- **Risk.** A change to SN25 proof coverage. **Owner decision.**

### L5: zero-byte snapshots without providers

- **The change.** The snapshot format already allows an empty provider list for a zero-byte
  contract. Write it that way, at about 60 bytes instead of 215.
- **Saves** about 10 GiB a day of contract heap (39% of contracts), plus about 12 GiB in the archive
  unless L4 is taken.
- **Risk.** Readers that count providers, such as the epoch census, would stop seeing zero-byte
  participants. **Owner decision.**

### L6: the reaper horizon

- **The change.** Lower the reaper horizon from 18 days to 16, or to the 14-day floor.
- **Saves** one-time about 660 GiB at 16 days and about 1,300 at 14. The growth slope (horizon times
  day-size growth) drops 11% or 22%.
- **Risk.** It shrinks the slack of the SN25 amended epochs, which fail on an archived contract with
  bytes. **Owner decision.**
- **Decided** (owner, 12-17 ~07:35Z): "16 days, after epoch 10".
  - The horizon alone had kept those epochs' contracts; nothing in the reaper read the SN floor.
  - The reaper now holds its horizon to the SN floor (§6), up to 18 days
    (`model.ContractHorizonSnHold`), before every batch, and the contract days' retirement follows.
    So `horizonDays 16` can be set at any time: it applies by itself once epochs 9 and 10 are
    recorded (root 10, about 12-20), and again after any missed epoch's covering root.
  - The first return is days 12-03 and 12-04, about 450 GiB. It grows to about 660 GiB as the larger
    December days reach the horizon.

### L7: sweep payment indexes

- **The change.** Make the two payment-keyed sweep indexes partial (`payment_id IS NOT NULL`) once
  every reader is checked; the weekly plan's unpaid arm and the operator-block read filter on NULL.
- **Saves** about 7 GiB a day.
- **The work.** A partitioned index can only be dropped with ACCESS EXCLUSIVE on all 25 leaves, so
  this needs an operator window, a migration and its monitor contract. **Owner go for the window.**
- **Status (12-17, owner "Prep now, drop after epoch 10").** Only (payment_id, contract_id) goes
  partial. The network index stays full, since the provider payout stats read a network's unpaid
  sweeps through it.
  - PostgreSQL clones a partitioned index into every partition attached later, so a new day cannot
    leave the full index off while the parent has it.
  - `bringyourctl db prepare-sweep-payment-index` builds `transfer_escrow_sweep_payment_paid`
    partition by partition, concurrently. Migration 1074 records it.
  - The full index's drop (`bringyourctl db drop-sweep-payment-index`) is a separate owner-gated
    step after epoch 10. It refuses until the partial index is valid on every partition.
  - See `db_sweep_payment_paid_index.go`.
- **Status (12-19, owner "Yes, drop it today").** Main's full index dropped at 06:50 UTC: 27 leaves,
  104 GB. The first try's LOCK TABLE ran out of its 500 ms bound and rolled back; the second took
  the locks. The tool printed a hold of 5.1 s, LOCK TABLE to the commit's return, which includes
  removing the files. Sampled `pg_stat_activity` showed the table's queue at 380 waiting backends,
  the oldest 0.41 s, and 6 a second later. Migration 1075, the index diet's
  `IndexDietSweepPaymentContractIndexDrop`, records the drop, and the monitor's v597 artifact ends
  there.

### L8: HOT settles on transfer_escrow

- **The change.** Take `settled` out of the unsettled partial predicate, for instance by keeping the
  unsettled set in its own small table, and give new leaves room for HOT.
- **Saves** about 8 GiB a day of primary key and about 3 GiB of heap.
- **The work.** Structural; design first.

### L9: REINDEX

The kit's 18 leaves give about 870 GiB once. It is already planned.

## 8. What is not a lever

- **A longer send idle timeout for hosted window clients.** Only 4% of sampled hosted pairs reopened
  5–15 minutes after the previous contract, so reopens after the 5-minute idle are a small share.
- **connect's successor prefetch.** It is lazy already (64 KiB used, 30 s lead), and the ahead
  announcement never creates a contract.
- **Reaping zero-byte contracts early (the 8-day zero-byte pass).** Deleting rows in a day's leaves
  returns no disk, because a closed day takes no inserts. Its space comes back only with S1's
  CLUSTER and drop at the horizon. Early deletes add WAL and move archive rows earlier. The pass is
  not deleting today, as the empty archive leaf of the week of 12-07 shows. For disk purposes it
  should stay that way.
- **Inline compression of `provider_usage`.** About 220-byte values are below the TOAST threshold.
  Forcing compression (toast_tuple_target 128 with STORAGE MAIN) would save little, since most of
  the bytes are hex ids.
- **Narrowing NULL-heavy columns.** reap_time, stream_id, payment_id, destination_id on sweeps and
  the legacy checkpoint columns are almost all NULL and already cost only bitmap bits. Dropping
  `priority` or `open` saves at most 8 bytes a row, about 1.4 GiB a day, for wide reader churn.
- **The large plain tables** (close evidence, network_client, provide_key). They are steady in place
  today (§2).

## 9. Method and caveats

- Day-leaf sizes come from `relpages` and `reltuples` after each leaf's autovacuum and analyze. The
  12-16 leaves were analyzed at about 00:00Z on 12-17.
- The sample is page-based, so rows close in time cluster. The classes in §4.2 come from client
  registrations: a window client whose registration was deleted shows as "gone".
- The sibling and reopen gaps (§4.4) come from 100 hosted pairs, about ±8 points. A gap is measured
  creation to creation, because a contract's `close_time` is its settlement time, which lags the
  sender's close.
- Mimir rates are one hour around 12:00Z of each day, not daily means.
- All reads were READ ONLY with statement timeouts of 15–30 s. Nothing held a snapshot for long.

## 10. Zero-usage contracts are deleted at close (owner, 2026-12-17)

The owner, 12-17: "i believe zero usage contracts are not used and can be immediately dropped. if they
are used, we should evaluate why we use them and consider a change", then "i think the rule for zero
usage contracts can be just delete on close. we don't need anything more complex than that".

### 10.1 What zero usage is

A contract is deleted in the transaction that settles it when nobody counted a byte on it
(`model/contract_zero_usage_close.go`):

- it settled ordinarily: outcome `settled`, never disputed, not an expiry's unverified settlement, and
  its usage snapshot is exactly zero-byte with no expiry, exclusion or legacy exclusion;
- both closes are finals of zero acknowledged bytes, neither a checkpoint nor a legacy lower bound;
- its sender's own final report says it sent nothing, acknowledged or not, and no report of it counts
  a byte. This is the zero-carry judge's idle session, which the judge never counts;
- no sweep, no extender party, no provider-work reservation, and every escrow is a Redis reservation
  that pays out nothing.

It goes with its two closes, its close reports and its escrow. Its close evidence stays (immutable,
its own window). The usage archive keeps no copy (L4, below).

Kept, by design:

- **One-sided closes** (an expiry's unconfirmed settlement) and anything disputed.
- **Unacknowledged bytes:** a sender's zero final that reports bytes sent and never acknowledged. That
  is what a provider that carries nothing leaves behind, and the zero-carry judge counts it.
- A legacy report that left no evidence, and an extender party.

**On Main** (0.005% page sample of the 12-16 day, 8,968 contracts; 3,120 zero-snapshot contracts for the
evidence):

- 25.8% of contracts settled on the sender's zero final with the receiver silent.
  - The receiver had reported on 2 of 3,120 of them: it never saw the contract.
  - 71% of their senders report nothing unacknowledged. 24% report 1–64 bytes unacknowledged, 3%
    65–1,024 bytes, 1.5% 1–64 KB, 0.03% more.
- Two finals of zero from both parties: about 0%.
- Expiry or unverified zero snapshots: 7.5% (kept).

So about **18% of contracts** (about 34M a day) are deleted at close.

### 10.2 Readers

Three read-only inventories of server main 5efc58163 and sn main.

**Unchanged.** Every reader that sums, pays, bills, awards or proves:

- payouts, plans, attribution review and block points read sweeps, which these contracts never have;
- the audit rollup, the clock, provider byte sums and the transfer rollup read bytes;
- the SN25 epoch usage reader: a zero-byte snapshot adds only zero-byte rows of its providers, which
  the v2 rows leave out ("a row has settled bytes"), and nothing to the extender pool. The rows with
  bytes and the pool are the same with or without zero-usage contracts
  (`TestStEpochUsageWithBytesIsIdenticalWithoutZeroUsageContracts`). The wallet resolutions the close
  retains no longer include a provider seen only on zero-byte contracts;
- billing reads the debit journal, whose zero row still releases the reservation.

**Changed or needing a decision:**

| Reader | Needs zero-byte rows? | Effect, and the change |
|---|---|---|
| Zero-carry judge (`provider_zero_carry.go`) | Yes, the ones with unacknowledged bytes | Those are kept; the idle ones it never counts are deleted. Same verdicts on the same counts (`TestZeroCarryJudgesAlikeWithoutZeroUsageContracts`). Dropping the unacknowledged ones too would need a narrow per-contract log for its 24 h window: owner decision |
| Degradation valve (`network_degradation_model.go`) | No | Deleted contracts leave both its creations and its closes. The ratio goes from about 0.98 to about 0.96 at today's share, and at least 0.80 even if every deleted contract stayed open the whole window; the 0.7 threshold is not reached |
| Provider stats contract and client counts; `urnetwork_stats_contracts_24h`; dispute share panel | No | About 18% fewer contracts counted, from day 0 instead of day 9; clients seen only through idle contracts drop. Bytes unchanged. Owner decision: accept, or count contracts with bytes |
| Expiry sweep | No | A contract a live report settles and deletes after the sweep selected it now counts as settled (it used to raise "contract disappeared"): fixed, `TestExpirySweepCountsAContractDeletedAtCloseAsSettled` |
| Late or duplicate reports | No | A late report of a deleted contract is refused as not found instead of already closed. Both are definitive; connect does not retry either. An exact retry is still answered from the evidence |
| Companion origins | Rarely | In the sample, 0.08% of companions were created after their origin closed idle. Such a request falls back to another origin of the pair, or fails as without an origin |
| Monitor: pg/stale-contracts (§2.20), pg/contracts-collapse | No | Contracts to inactive destinations that close idle within 5 minutes leave the stale count. The per-minute creation count drops by the share closed within a minute, a few percent. For the monitor's developer |
| SN25 census, whole-work inventory | No on Main | The v1 census holds no records past 32,768 rows. The whole-work inventory runs only with a provider-work roster, whose contracts are excluded |

### 10.3 Partitions, and what it saves

A row deleted on a day's live partitions is reused by that day's inserts once vacuum has passed (the
leaves vacuum every 5–25M dead rows). The same delete after the day returns nothing until S1 retires
the day (§8).

- **Day partitions, about 25 GiB a day.**
  - Per deleted contract: about 870 bytes of heap across the contract, two closes, the report and the
    escrow, and about 600 bytes of index.
  - The heaps are reused within the day, less the deletes after the day's last vacuum. About half of
    the two destination-keyed indexes is reused; the time-ordered keys come back only at S1.
- **Usage archive, about 17–22 GiB a day, from the migration.** The capture no longer copies an exactly
  zero-byte snapshot from any delete: at close, at the zero-byte horizon or at the horizon (L4).
  - In the archive leaf of the week of 11-23 (a 0.002% sample of 17,195 rows, 12-17 08:46Z), 46.8% of
    rows are zero-byte and 33.3% are exactly zero-byte with no expiry, exclusion or legacy exclusion.
    Only those are skipped. About 279 bytes of heap and about 100 of index per row.
  - The inflow is the cohort created 18 days earlier: about 140M contracts a day now (17 GiB a day
    skipped), about 187M from 01-03 (22 GiB a day).
  - The reapers' archived counts (`urnetwork_contract_horizon_archived_contracts_total`, the zero-byte
    pass's, `urnetwork_prober_retention_archived_contracts_total`) count with the capture's own
    condition (`server.ProviderUsageArchiveKeepsSql`), so they still count what was archived.
- **Together, about 42–47 GiB a day** of the ~456 GiB a day of gross growth.
- **S1:** for 18 days S1 returns full-size days. From then on each returned day is about 25 GiB
  smaller, and the contract families hold about 450 GiB less at the horizon. S1's reaper has about 18%
  fewer rows to delete.
- **Churn:** about 170M row deletes a day move from the horizon to close time, so total delete work is
  unchanged. Autovacuum runs more often on today's leaves: transfer_contract about +30% dead tuples, and
  contract_close_report leaves, insert-only until now, take vacuums.
- **HOT close (docs/HOT-CONTRACT-CLOSE.md):** its capture on delete removes the close-set row the claim
  inserted in the same transaction. Phase 3's close set grows about 18% less.

### 10.4 Rollout

- Branch `feat/zero-usage-delete-at-close-1217`. Migration: CREATE OR REPLACE of the capture function,
  with no lock on any table; its monitor contract is versioned.
- It touches what the epoch close reads, so it is merged after the 12-17 18:00Z nightly cut and ships
  with the 12-18 nightly, which deploys after epoch 10's close (freeze 12-18 14:00–23:00Z). It then
  applies to contracts that settle, and to reaps that run, after that deploy: epoch 11 on.
- SN25 (the owner's L4 condition, "check SN25 impact first"): settlement and the epoch close read no
  zero-usage contract for anything but zero rows. The epoch usage reader (live contracts and the
  archive) gets only zero-byte provider rows from them, which the v2 rows leave out, and nothing for the
  extender pool; payouts, plans and block points read sweeps, which they never have; the epoch's user
  count reads `network_client.contract_time`, not the contract tables; the close originals start from
  the usage rows; the whole-work inventory keeps its reserved contracts (kept and archived).
- L5 (zero-byte snapshots without the provider list) is not built: the owner asked for nothing more
  than delete on close.
- No setting. Rollback: revert the merge; a later migration can restore the original capture body.
