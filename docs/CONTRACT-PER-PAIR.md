# One opening contract per pair (DB growth lever 2)

The owner chose "Design + build with tests" for lever L2 of docs/DB-GROWTH-1217.md on
2026-12-17. This document covers what opens the parallel contracts, the change, how sends
keep moving, why billing, escrow and closes stay as they are, the edge cases, and the tests.

Conventions:
- A **pair** is one sending client and one destination client.
- An **opening contract** is the first contract of a send sequence: the 1 MiB grant at the
  bottom of connect's ramp (1 → 32.75 → 64.5 → 96.25 → 128 MiB).
- Sizes are GiB (2^30). "Day" means a contract day partition, as in DB-GROWTH-1217.

## 1. What opens the parallel contracts

### 1.1 What Main shows

Read-only samples of the 12-16 and 12-17 contract leaves, joined to the client registrations
and to both parties' closes (12-17, 07:14–07:36Z):

| Origin → destination | Contracts with a same-pair sibling within 50 ms | Mean contracts per 50 ms | Within 2 s |
|---|---|---|---|
| Hosted window client → provider | 36% | 1.96 | 49% |
| (registration gone, same pattern) → provider | 35% | 1.91 | 51% |
| App → app | 12% | 1.35 | 25% |
| Egress prober → provider | 67% | 1.69 | 92% |
| Returns (provider → client) | 5–11% | 1.05–1.12 | 57–90% |

- A hosted window client opens **3 to 6 opening contracts to its provider in the same
  millisecond**, usually a fraction of a second after its first contract. A burst averages
  3.7 contracts.
- **Every contract of a burst carries data, and both parties report the same bytes.** Several
  carry exactly 61 bytes, one 60-byte TCP SYN each. Others carry one TLS exchange, 2 to 11 KB.
  So several send sequences of one client were delivering to one provider at once, one or a
  few flows each.
- **The provider answers on one return contract** per burst, not one per sibling.
- Bursts come from one live connection of the window client, not from several instances of
  the same identity: the burst clients had at most one platform connection.
- 13% of hosted burst contracts carry zero bytes; L1 (no full window before first use) removes
  windows that carry nothing, so the two levers barely overlap (§6).

### 1.2 Why: data lanes

connect hashes each IP flow (five-tuple) onto one of up to eight **logical data lanes**
(`SendBufferSettings.LogicalDataLaneCount`, transfer_logical_lane.go). A lane is its own send
sequence, so a lost Pack on one lane does not hold another flow's Packs behind it. Lanes open
once the receiver's acknowledgement on lane zero says it reads lanes.

Each send sequence takes contracts from its own queue (`ContractKey.LogicalLane`), and each
requests its first contract as it starts (`PrewarmOpeningContract`). So every lane a pair
uses costs one more opening contract, however little it carries.

Who runs with lanes:
- **Hosted devices, always.** The proxy builds every device from the low-memory profile and
  pins its window clients to H1, and the sdk turns lanes on for a low-memory window client on
  H1 (sdk `applyMobileH1PerformanceClientSettingsForPlatform`). Eight lanes.
- **Mobile apps on explicit H1.** Auto and H3 keep lanes off.
- A provider's returns take the provider's own lanes (connect `providerReplyTransferKey`),
  and almost no provider runs any, hence the one return per burst. A provider that does
  (a mobile provider on explicit H1) is held the same way on its return contracts.

A page that opens six connections through an exit therefore opens up to seven contracts to
that exit at once, each 1 MiB, each with its escrow, its two close rows, its close reports and
its archive row.

### 1.3 What it is not

- **Not retries.** A sequence coalesces its own requests (prewarm and acquisition share one
  in flight; the server answers a repeated request id with the same contract).
- **Not successor prefetch.** Successors are lazy (64 KiB used, 30 s lead) and larger than
  1 MiB; burst siblings are all 1 MiB.
- **Not no-ack advances.** A no-ack Pack advances its own sequence's contract
  (no-ack-advances-contracts); it never opens a contract on another sequence.
- **Not the 1–5 minute reopens.** A pair that sends every minute or two with a new 1 MiB
  contract each time (25% of hosted pairs reopen 1–5 minutes later) is a device rebuilt after
  its idle close, restoring the same window identity in a new client. That is L1's domain.
- **Not the prober's pairs of contracts.** The egress prober does not run with lanes; its
  siblings are L3's.

## 2. The change: data lanes open behind the opening contract

A pair's data lanes wait until the pair needs them. Until then every flow rides lane zero,
on the one opening contract.

**The rule** (connect `SendBuffer.logicalLaneOpeningHolds`):
1. When lane zero takes its first contract, it places a hold on its class (destination,
   companion, force-stream, encryption role and companion: the lane-zero
   `sendSequenceId`).
2. While the hold stands, the lane gate sends every new Pack of the class on lane zero, and no
   data lane sequence is created for it.
3. The hold lifts once, for the rest of lane zero's life, at the first of:
   - **its flows have offered a transfer's worth**: 64 KiB of messages routed to lane zero
     under the hold (`SendBufferSettings.LogicalLaneOpenByteCount`, the same mark at which a
     sequence's successor prefetch treats it as a transfer rather than a ping or a short
     exchange). The lane gate counts at admission, so the Pack that reaches the mark already
     takes its own lane and no backlog builds on lane zero. A pair past the mark carries
     enough for its lanes to earn their contracts;
   - **it writes a Pack again because the receiver did not get it**: a timeout resend, a
     proven gap or a carrier change. That is when head-of-line blocking starts, which is what
     lanes exist for;
   - **it rolls off its opening contract**. The mark counts only what the gate routes under
     the hold, not what lane zero carried before the receiver's lane capability arrived, so a
     pair that filled most of its opening contract in its first round trip can roll first.
4. A pair that takes no contract (a no-contract peer, or contracts off) never holds: its lanes
   cost nothing and open as before.
5. The hold lives and dies with its lane-zero sequence, like the lane capability itself. A
   new lane-zero sequence after an idle close starts held again.

Nothing changes on the wire, at the receiver or on the server. The mark is a tunable in the
send buffer's settings like every other (connect CODESTYLE "Tunables live in settings"); it
is on by default, and non-positive restores the previous behaviour, which the throughput
tests use as their control arm. Lanes still open only when the receiver supports them.

**Per-pair backpressure is unchanged.** Each pair keeps its own send sequences and its own
exchange socket (connect-exchange-socket-per-pair); the hold only chooses which of the pair's
own sequences a Pack rides. Nothing is shared between pairs, and a pair's lane zero applies
the same window and send-buffer limits to held flows as it does to its own.

### 2.1 How sends keep moving

- **No send waits for a contract it would not have waited for.** A held flow's Pack goes to
  lane zero, whose contract is already open (or already being acquired by the first Pack of
  the pair). It never waits for a lane's own opening contract, which today costs every new
  lane a control round trip unless its prewarm has landed.
- **The opening contract rolls as before.** Lane zero requests its successor when it is due
  and announces it ahead (THROUGHPUTFIX §39.1), so a bulk pair moves to its successor
  without a gap. A bulk flow reaches the 64 KiB mark within its first round trips, long before
  that, so its lanes are open by then.
- **No-ack Packs ride the same contract.** They take lane zero's contract and its headroom
  (FILLFRACTION.md) like any other, and lane zero advances it itself.
- **Flows already on lane zero move when the lanes open**, as they already do today at the
  moment the receiver's lane capability arrives. Both are one move per flow at a
  well-defined point, and the receiver delivers each lane in order.
- **Pure TCP acknowledgements are not held behind a gap.** They ask for immediate delivery
  (`DeliverImmediately`), so a held flow's ACKs pass a gap on lane zero; its SYNs and data
  wait in order, as every flow did before lanes.

### 2.2 What it trades

Before the hold lifts, flows share lane zero's order. A Pack lost there holds the other flows
of the pair until its resend, as it did for every client before lanes; the resend then opens
the lanes, so later losses are isolated. On a clean link nothing waits, and a pair that
carries a transfer gets its lanes after its first 64 KiB.

On an h1 stream (hosted devices), every lane shares one TCP connection, so lanes never
isolated a TCP-level loss there. A transfer-level resend on a very poor link is often a TCP
retransmit's delay, yet it still lifts the hold: such a pair opens more contracts than it
needs (§7: 24 instead of 144 over 16 page loads on the very poor profile, against 16 on poor
LTE), but it loses no time. Over poor LTE, a 4×32 KiB transfer under the hold showed more
transfer resends than without it (about 200 against 140 over 16 rounds) with the same median
time (§7).

### 2.3 Tried and not taken: sending before a new lane has its contract

A data lane that opens after the hold sends nothing until it has its own contract, a round trip
to the platform. Lane zero has a contract all that time. On 2026-12-24 four forms were built in
which lane zero carries a new lane's first messages. All were measured against connect 15ae3fb65
in its simulated client-provider pair, with the same seeds. None was taken, because each made
something else later:

| Lane zero carries | What it gained | Why it was not taken |
|---|---|---|
| all that a flow sends, until its first pause | 8 to 128 KiB on a kept connection, sent as TCP does, without loss: no row later | 8 requests of 1 KiB sent as an upload of 512 KiB starts after a pause: median +80 % and slowest tenth +38 % on poor LTE, +133 % and +126 % on the very poor link |
| up to 16 KiB of a flow at once | first 8 KiB after a pause: -24 to -91 % | 40 KiB on a kept connection after a pause: +99 % (540 to 1077 ms) |
| up to 8 KiB of a flow at once | the same | the same 40 KiB: +45 % (540 to 782 ms) |
| only a TCP connection's SYN | requests on new connections: median 61 ms and slowest tenth 82 ms sooner in the middle one of 48 rows | many new connections at once on a path with loss, below |

The 40 KiB were sent over a path of 300 ms with a contract after 50 ms, from a source that sends
like TCP.

With the last form all SYNs share lane zero. A lost one holds those behind it until it is sent
again; on their own lanes they are spread over up to eight. Two rows of new connections failed
(300 ms path, contract after 50 ms, 64 seeds, time until each request arrives, main then new):

| Row | Median | Slowest tenth | Mean |
|---|---|---|---|
| 32 connections at once, 3 % loss | 839 to 1056 ms (+26 %) | 1434 to 1383 ms (-4 %) | 1013 to 1022 ms (+1 %) |
| 8 connections at once, 1 % loss | 817 to 765 ms (-6 %) | 820 to 1054 ms (+29 %) | 906 to 850 ms (-6 %) |

The first was the same in both halves of the seeds; the second failed in one half only.

**What a later attempt has to pass:** both rows above, the 8 requests beside the upload, and the
40 KiB on a kept connection. Beyond the figures, tests of the SYN form showed what it has to keep:

- **The order of a connection's packets.** A repeated SYN and a reset follow the SYN on the lane
  that carried it, and what comes back is delivered in the order it was sent.
- **The first request waits for the lane's contract, wherever the SYN went.** An answer to the
  SYN alone does not make the connection ready: with two exits to choose from and one contract
  0.5 s late, the median first request came after 572 ms instead of 297 ms on main, and after
  237 ms when the answer counted only once the lane had its contract.
- **Other flows on the same lane.** A kept connection does not wait for another one's SYN.
- **A lane zero that is still in use.** After minutes of silence the receiver may have to ask for
  lane zero's contract again, and a SYN there can then arrive later than on its own lane.

## 3. Billing, escrow and closes stay identical

- **One contract, one sender sequence, one receiver sequence**, as before. A contract never
  spans lanes, so the receiver's per-sequence contract accounting, the close reports from both
  parties, the one-sided-close billing at the sender's count (one-sided-closes-billing) and
  the force-close deadline are unchanged.
- **Bytes are billed per byte.** There is no per-contract minimum, so moving a flow's bytes
  from a lane's contract to lane zero's does not change what the payer pays or what the
  provider earns.
- **Escrow holds less.** Each opening contract escrows its 1 MiB grant until it settles. A
  burst of six held 6 MiB of a payer's balance for 2 to 13 minutes; one held contract holds
  1 MiB. Nothing escrowed changes for a contract that is opened.
- **SN25** credits confirmed bytes per contract; fewer, fuller contracts credit the same
  bytes. The usage snapshot and archive formats are unchanged.
- **One contract size** (one-contract-size): the ramp and the 128 MiB standard are unchanged.
  Data lanes that open take the same ramp from 1 MiB.

## 4. Edge cases

- **Provider change.** A window client has one destination; a new provider is a new window
  client and a new pair, held from its own first contract. A route promotion on the same pair
  (a direct sequence adopting a multihop route) retires the contract and takes a new one on
  lane zero; the hold stands.
- **Contract expiry.** A contract retired within its margin of its signed deadline is
  replaced on lane zero without counting as a roll: the pair is still light, so the hold
  stands. A queued opening contract that expires unused is closed as before and lane zero asks
  again on its next Pack.
- **Out of balance.** Lane zero's request is refused and held as before
  (`OutOfBalanceHoldMin`); the out-of-balance alert and notification are unchanged and the
  client does not disconnect (no-auto-disconnect). Held flows queue on lane zero instead of
  each lane asking the platform on its own, so a payer that runs dry sends one refused request
  per hold step, not one per lane.
- **Rate limits.** A hosted owner's contract admission bound (localclient
  `ContractAdmission`) sees one opening request per pair instead of up to nine, so bursts of
  new flows no longer fill it.
- **Lane zero closes** (idle 300 s, cancel, or a capability withdrawal): its data lanes close
  with it as before, and the hold goes with the generation.
- **A receiver without lanes** never advertises the capability, so lanes never open,
  hold or no hold.
- **Provider returns** follow the provider's own lane gate, so a provider with lanes holds its
  returns behind its own opening (companion) contract, and one without stays on lane zero.
- **Same-network peers** take contracts with no escrow but the same rows, so they are held
  too; a no-contract peer is not (§2, rule 4).

## 5. Rollout

- **connect** carries the whole change (transfer.go, transfer_recovery_selection.go), merged
  to connect main on 2026-12-17 as 4f9cdf05 (branch feat/contract-per-pair-1217) after the
  throughput and cellular comparisons of §7 held.
- **Hosted proxy:** ships with the server deploy, since the proxy builds connect from main.
  That is where the bursts are.
- **Apps on explicit H1:** with their next release, through the sdk's connect.
- **Providers:** no change needed; nothing on the wire changes.
- **Server and database:** no change. No migration, no setting, no deploy order.
- **Watch after the deploy:** `urnetwork_contract_opened_total{service="proxy"}` and hosted
  contracts per MB of proxy traffic (12-16: 26.7); the share of hosted window contracts with a
  same-pair sibling within 50 ms (36% before, expected near 0); the proxy's p90 time to first
  byte and throughput dashboards (P90SPEED).

## 6. What it saves

At 12-16 volume (187M contracts a day, 1% ≈ 3.3 GiB a day of day partitions and ≈ 0.7 GiB a
day of archive once reaped):

- Hosted window contracts (with the gone registrations) are 46% of contracts.
- 36% of them open inside a 50 ms burst of 3.7 on average, so collapsing the bursts alone
  removes about 26% of them. 46% of them follow another contract of the same pair within a
  minute, and in nearly all of those (45 of the 46 points) the pair's earlier contracts had
  carried under 64 KiB in all, so the hold would have kept them on lane zero. Some of that
  minute is device rebuilds, which the hold cannot merge, so take 26–45%.
- That is **12–21% of all contracts: about 40–68 GiB a day of day partitions, plus 8–14 GiB a
  day of archive.**
- Apps on explicit H1 add about 1% more once released.

**Overlap with L1.** L1 (12-17) keeps a cold hosted device to one exit until it
relays user traffic; it measures about 8% of contracts on devices that never carry traffic.
A lane burst needs user flows, so it never happens on those devices: 87% of burst contracts
carry bytes. The two levers remove different contracts, and L2's saving holds after L1.

**Not covered here:** reopens by restored identities after a device rebuild (L1), the
egress prober's sibling pairs (L3), older provider builds that still request a 44 MiB
successor at take (fixed in connect; needs provider releases), and the per-session
encryption carrier sequences of apps with post-quantum encryption on, each of which takes its
own opening contract to the same peer (a carrier must open before the data it protects, so
sharing a contract with it is a protocol change; a follow-up).

## 7. Tests

connect, feat/contract-per-pair-1217 (transfer_logical_lane_opening_contract_test.go): a sender
with eight lanes and a receiver that reads lanes, contracts required from time zero and signed
by an in-memory control service that counts every request (50 ms answers), in virtual time.
The link is either a datagram carrier's fixed 60 ms round trip that can drop chosen Packs, or
the cellular suite's link model (cellular_link_model_test.go) carrying the frames as an h1
stream.

- `TestParallelFlowsHoldOneOpeningContractPerPair` (root cause): after lane zero opens the
  pair, eight new flows, one per lane, at once. On connect main before the change (0674d34c):
  **nine** opening contract requests for the pair, failing. With the change: one, and every
  flow arrives on lane zero.
- `TestLogicalLanesOpenOnceLaneZeroCarriesATransfer`: a flow that offers 64 KiB takes its own
  lane from the Pack that reaches the mark, and later flows take theirs.
- `TestLogicalLanesOpenOnLaneZeroLossResend`: a Pack lost on lane zero opens the lanes.
- `TestLogicalLanesOpenAtOnceWithoutContracts`: a no-contract pair keeps today's behaviour.
- `TestLogicalLaneOpeningHoldKeepsBulkThroughput`, `TestLogicalLaneOpeningHoldKeepsLightFlowLatency`
  and `TestCellularLogicalLaneOpeningHoldKeepsThroughputAndLatency`: the hold against the
  previous behaviour (`LogicalLaneOpenByteCount` 0) in the same binary, the arms alternating
  over 8 to 24 rounds. One round says little: completion times jump by the 300 ms resend
  interval in both arms (single clean bulk rounds ranged from 171 ms to 1.31 s with the hold
  and from 230 ms to 1.13 s without it). A comparison fails when the hold's mean exceeds no
  hold's by more than 5% plus a round trip (two one-way delays on the datagram link) and two
  standard errors of the difference. A page under the hold must open one contract in every
  round without a resend, and fewer in all than without the hold.

Results on the merge of the branch into connect main (three runs each, all passing; means,
virtual time):

| Link | Workload | Hold | No hold | Opening contracts, hold / no hold |
|---|---|---|---|---|
| Datagram, clean | page, 8 flows × 3 × 1 KB | 60 ms | 120 ms | 1 / 9 per page |
| Datagram, 1 in 10 lost | page | 360 ms | 2.30–2.42 s | 1 / 9 per page |
| h1 broadband (60 ms, 20 Mbit/s up) | page | 79–82 ms | 133–135 ms | 1 / 9 per page |
| Poor LTE | page | 805–809 ms | 1.22–1.24 s | 16 / 144 over 16 pages |
| Very poor | page | 2.83–3.00 s | 3.17–3.57 s | 24 / 144 over 16 pages |
| Datagram, clean | bulk, 4 × 512 KiB | 621–684 ms | 656–723 ms | 5 / 5 |
| Datagram, 1 in 25 lost | bulk | 668–776 ms | 661–836 ms | 5 / 5 |
| h1 broadband | bulk | 1.08–1.28 s (median 0.99–1.00 s) | 1.07–1.24 s (median 1.02 s) | 5 / 5 |
| Poor LTE | transfer, 4 × 32 KiB | 13.05–13.06 s ± 2.0 (median 8.40–8.51 s) | 12.12–13.06 s ± 1.6 (median 8.60–15.86 s) | 64–66 / 80 over 16 |
| Very poor | transfer | 5.54–5.61 s | 5.68–5.93 s | 65–67 / 80 over 16 |

- Pages finish 35–85% sooner and open one contract instead of nine. Transfers and bulk flows
  finish in the same time within the rounds' noise.
- The cellular link model puts every segment on the air at once, with no congestion window, so a
  transfer far past its radio queue collapses into retransmission backoff in both arms
  (4 × 128 KiB on poor LTE: ack lifetimes expired in every round, with the hold and without
  it). The cellular comparison therefore uses 4 × 32 KiB, which crosses the 64 KiB mark.
- **The slow-cellular suite passes:** the 20 `TestCellular…` tests, with 631 lane, contract,
  no-ack, window-path and throughput tests of connect (`TestWindowPath…`,
  `TestWindowOpeningQualification…`, `TestP2pLegacy…`, `TestTunTCPThroughput` and the files
  that set `LogicalDataLaneCount`), all on the merged tree; one is skipped by its own gate
  (`TestWindowPathPerformanceMatrix`). The cellular suite's harness runs without contracts and
  without lanes, so the hold never engages there; the cellular comparison above is the hold's
  own cellular case.
