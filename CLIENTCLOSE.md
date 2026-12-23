# Client close and prompt contract settlement (CLIENTCLOSE)

**Status, 2026-10-28.**
- **Hotfix 1, deployed 07:45–12:45Z:** the removal path, close requests, and settling at the sender's final after a receiver checkpoint. Its services run 2026.10.28-outerwerld builds on top of release 1083160450; the deploy record is under Rollout below.
- **Hotfix 2, ready to deploy:** settling unused contracts at the sender's zero final.
- **Library and SDK:** the `CloseSequences` handler is on connect main and reaches providers with the next SDK release.

## Summary

Transfer contracts reserve grant balance in Redis when they are created and release it when they settle. Most contracts did not settle until the expiry sweep, hours after their 60-minute deadline, because:

- **Unused contracts never settle on reports.** 81% of contracts past their deadline had a zero-byte final from the sender and no report from the receiver, which never saw them.
- **The receiver only checkpoints the contract it is on.** When the receiver checkpoints before the sender's final, the reports alone never settle the contract.
- **The sweep runs one payer at a time.** It closes about 30 ms per contract for a payer, so a large payer falls behind.

The reservations piled up until the hot proxy network's grants filled, which caused the Redis storms of 10-24, 10-26 and 10-27/28. Raising its grants to 256 is the last step that remains, because the grant selection reads at most 256 grants.

This design settles both kinds of contract on the report path, the moment the sender's final arrives, using the same amounts the sweep would. It also adds the owner's close mechanism:

- **A client removed through the API is closed promptly everywhere:** its transports, its proxy devices, and the contracts its peers still hold with it. Its resident ends at its idle ttl (see the forward lookup flood under Rollout).
- **The platform can ask any client to close contracts now,** with a `CloseSequences` message.

## Background

- **Lifecycle.** A source client (the sender) creates a contract with a destination (the provider, or receiver).
  - The contract carries a sealed deadline (`model.DefaultContractExpiration`, 60 minutes). The deadline only stops new debits; neither client closes a contract when it passes.
  - Each party reports `CloseContract`, either as a checkpoint or as a final.
  - The contract settles when both parties have reported a final (`contractClosesMaySettle`), or under owner decision B (2026-10-10) when a receiver report arrives after the sender's final and covers it.
  - Otherwise the expiry sweep settles the contract after its deadline, using the counts on hand: the mean of two counts, or the sole count present.
- **Reservations.**
  - A contract's escrow reserves its transfer byte count in Redis for a 24 h lease (`model/subscription_redis_admission.go`).
  - Settlement on reports leaves the grant debit to the debit worker.
  - The sweep's deadline close instead locks the payer's grant, at about 30 ms per close, so one payer's closes run one at a time (`subscription_close_turns.go`).
- **The connect library.**
  - A receive sequence that exits (120 s idle, a gap, cancel or shutdown) sends finals for the contracts it has moved past, but only a checkpoint for its current contract, because the sender may resume it.
  - A send sequence that exits (300 s idle, close or cancel) sends finals for every contract it holds, including a zero final for each contract it fetched ahead but never used.
  - There was no message that could tell a peer to close.
- **Client removal (`RemoveNetworkClient`, about 30–70 per second on main).** It wrote revocation records and nothing else:
  - the client's transports closed at the next authorization recheck, within 60 s, with close code 4005;
  - its resident stayed until its idle watcher cancelled it, 5–20 minutes later;
  - a proxy device kept serving until its 90-minute idle timeout;
  - its contracts waited for the sweep.

  Most removals are hosted window identities that a multi-client retires right after `CloseAndWait`.

## What the data showed (main, 2026-10-28)

The sample was 20,000 contracts still open about 95 minutes after creation, created within a single minute:

| Sender's report | Receiver's report | Contracts | Share | Reserved | Used |
|---|---|---|---|---|---|
| final, 0 bytes | none | 16,164 | 81% | 277 GiB | 0 |
| final, over 0 bytes | none | 487 | 2% | 5.8 GiB | 313 MiB |
| final | checkpoint | 2,892 | 14% | | |
| none | checkpoint | 293 | 1.5% | | |
| none | none | 236 | 1.2% | | |

- **Unused contracts dominate.** The client fetches contracts ahead and discards them unused. At about 17.6 MiB reserved apiece, one minute of them held 277 GiB of grant balance until the sweep reached them.
- **Grant fill.**
  - About 935 contracts were created per second, at an average of 8.6 MiB each.
  - The sweep closed about 808 per second, below the rate of creation.
  - The hot network built up 15.2M open contracts.
  - Its grants filled in about 8 h at 64 and began filling again 5 h after the step to 128.

## Owner decisions, 2026-10-28

- "The expiration time of a contract should be 60 minutes. I think the root issue is that we don't have a close message that a client can send the provider to close the sequence now, so each client waits for the provider to close on a read sequence time out. The close message could be automatically generated by server/connect when a client is removed, for any client where there exists an open contract. I think that might help cycle balance faster. We could have a general client_close_model that follows the redis notification of for example stream_model"
- "The resident should also close immediately when the client is removed". Withdrawn the same day ("Hotfix connect"), after canceling residents at removal flooded redis with forward lookups.
- "server/proxy should also close devices when the client is removed"
- Removal means any client removal, through the API or an internal cleanup: "any client remove should trigger the removal events". A disconnect is not a removal: "A disconnected client will unfortunately have to be time outs."
- A sender's final that arrives after the receiver's checkpoint settles the contract immediately, with the same mean the sweep uses ("Settle immediately").
- A sender's zero-byte final, with no report from the receiver, settles the unused contract immediately ("Settle at once").
- The rule extends to legacy reports that clients send ("Extend to legacy"), including the egress probe's cleanup of a contract it never used ("Ship it, probe change too").

## Design

### 1. Settling on the sender's final (server only)

Both rules run in the sender's report, under the contract lock, and settle through the ordinary path. The `contractCheckpointCompletion` value from `applyLockedContractCloseReportInTx` selects them:

| On the sender's final, the receiver has | Result |
|---|---|
| A final | Settles on two finals (unchanged). |
| A checkpoint, within 16 MiB of the sender's count either way (`contractSenderFinalAfterCheckpoint`) | The checkpoint is completed as a zero final, so the receiver's count stands, and the contract settles. Payment is the mean of the two counts, as in the sweep. |
| A checkpoint that differs by more than 16 MiB | Left open for the sweep (unchanged). |
| No report, and the sender used 0 bytes (`contractSenderZeroFinalUnreported`) | A zero final is recorded for the receiver, the contract settles with 0, and the reservation is freed. The sweep would also settle a sender-only contract with the sender's count, here 0. |
| No report, and the sender used some bytes | Left open. The receiver is asked for its final (section 3), and the sweep remains the backstop. |

- **Shared guards:** no outcome yet, no dispute, expiry not started (`usage_unverified`), a sender count that is not a legacy lower bound, and an unscoped settlement.
- **Failure:** if settlement fails, the completed receiver final rolls back with it (`contractCoveredCheckpointAbort`).
- **Retry:** admission retains its completion decision in `contract_close.settlement_completion` in the same transaction as the count. Decision A also retains the receiver's aggregate count in `settlement_completion_checkpoint_byte_count`. Fresh settlement and exact retries reread that proof under the contract lock: a later retained receiver decision B takes precedence, and a changed receiver count invalidates A even when an older writer did not stamp a new decision. The count witness binds A to its accepted counts; it does not record every later report. Report ids and timestamps do not establish cross-party order. The additive migration must precede deployment. Older rows and older writers default to no retained decision.
- **Late reports:** a receiver report that arrives after either settlement gets the benign "already settled" error that late reports already get once the sweep has settled their contract.
- **Scope of the zero rule:** it covers both report paths. Hotfix 2 first applied it to identified reports only (those with a `report_id`).
  - Measured right after hotfix 2, most unused contracts left open came from older app versions on the legacy id-less path: about 100 per second, from about 2,300 senders on 790 networks.
  - The owner then extended the rule to legacy reports that clients send (hotfix 3). Connect control passes a client's report without an id to `model.CloseClientContractUsage`, which applies the rule.
  - The taskworker's egress probe cleans up a contract that committed after its probe was canceled with the requester's zero final through the same control path. That final now settles the contract with a zero provider side, so the provider's own close is the benign duplicate.
  - Internal callers of `model.CloseContract` keep the two-final rule. This leaves `bringyourctl` and the many test fixtures that use it to stand in for a client unchanged: applying the rule to every legacy call broke 24 of them, because they rely on a sender's zero final leaving the contract open.
- **Unchanged:** two finals settle, decision B still applies, and the sweep handles the rest.

### 2. `CloseSequences`, the platform's request that a client close now

- **Message:** connect message type 36, `CloseSequences { repeated bytes contract_ids = 1; repeated bytes peer_ids = 2; }`. Only the platform sends it (source `ControlId`), so it needs no contract or peer session. Older clients ignore the unknown type.
- **Handler:** the client handler (`transfer_close_sequences.go`) records the ids on the control goroutine and applies them on one worker, contracts before peers.

| The listed contract is | The client |
|---|---|
| A live receive sequence's earlier contract | Sends a final with that sequence's counts. The sequence continues. |
| A live receive sequence's current contract | Ends the sequence. Its exit sends a final, not a checkpoint. |
| Held by a live send sequence, or queued for one | Cancels that send sequence. Its exit sends the finals, and a queued contract closes with (0, 0). |
| Not held by any sequence, with counted reports in flight or a checkpoint it reported and remembers | Sends a final of (0, 0) after any in-flight counted reports finish. Repeated requests coalesce while those reports are pending; an existing final satisfies the request. The server turns an earlier checkpoint into a final with the same count. |
| Not held, and the client has no record of it | Sends `ContractsNoRecord` (connect message type 38, `{ repeated bytes contract_ids = 1; }`), never a count. |

**No record (owner, 2026-11-11).** A provider that lost a contract's state before its first checkpoint (a hard kill, an OOM, a crash, a power loss) answered with a final of (0, 0) until connect 2026-11-11. That settled at the mean of the two counts, half the sender's, or disputed them past 16 MiB. `ContractsNoRecord` carries no count, and the server writes nothing for it (`controller/connect_control_no_record.go`): the client stays a silent party, and the sweep settles on the other party's count with the usage `expired_unconfirmed`, so SN25 credits none of the unconfirmed bytes. A server that predates the message refuses its unknown type, which is the same. The server reads the frame by its number, so it builds with a connect that does or does not know the message. A client remembers up to 1024 acknowledged checkpoints for an hour (`ContractManagerSettings.CloseRequestCheckpointRecordCount`); past that, a checkpointed contract is answered with no record too, and the sweep finalizes the checkpoint on its count.

For each listed peer, the client ends every receive sequence from that peer (finalizing their current contracts too), cancels every send sequence to it, and closes the contracts queued for it.

Receive sequences retain close-request ownership until all exit reports have been handed to the contract manager. The manager registers counted report ownership before removing a send contract's open entry, and keeps it through native delivery acknowledgment or out-of-band cleanup. A generated zero final cannot overtake that ownership. Shutdown or failed cleanup drops the synthetic zero obligation, retaining the existing counted cleanup and expiry backstop. Native acknowledgments confirm delivery, not database commit. Pending-delivery capacity waits also observe close requests: a current-contract close ends the receiver, while closing an earlier held contract leaves the current sequence running.

This is the owner's close message, with one change: the platform sends it, not the sender. When the sender's sequence ends at 300 s, the receiver's sequence has usually exited at 120 s, so a message on the sender's own sequence would find nothing to close. The sender's final close report already tells the platform the sender is done.

### 3. `client_close_model`: Redis keys and keyspace notifications

The model follows the stream hop set (`{clientId}s2_c_hops`). Main enables the keyspace event classes `Kg$sx`.

- **`{clientId}c_removed`**
  - A string with a 2 h TTL, set after an API removal commits. Its notice, below, follows it.
  - A process that may have missed the notice reads it. Nothing reads its key events any more.
- **The removal notice** (`model/client_removed_notice.go`, 2026-12-04)
  - **Why:** until then every connect and proxy process read the flag's key events, three per removal (`set`, `expire`, and `expired` two hours later), and used only `set`. The notice is one message.
  - **What:** after the flag is written, the removing process runs `SPUBLISH client-removed:v1:{tag} <client id>` once. The last byte of the client id picks one of 16 channels. The 16 tags are fixed, and their slots are spread evenly over the cluster.
  - **Who reads it:** every connect and proxy process subscribes to all 16 channels, each on its own socket (`server.RunRedisShardSubscription`).
  - **The order matters.** The flag is written first. A process whose subscription was down when the notice went out reads the flags of the clients it holds when the subscription starts again, and finds it. Either the notice arrives, or that read finds the flag.
  - **A notice is sent at most once.** Only a notice that a moved channel refused (`MOVED`, so nobody got it) is sent again.
  - **Nothing closes twice.** A process may hear of one removal several times (notice, flag reads). Each transport and each device remembers that a removal closed it.
- **`{clientId}c_close`**
  - A set of pending close items, `c:<contractId>` and `p:<peerId>`. Each add renews its 15-minute TTL.
  - Only the process hosting the client's resident consumes it, through a per-resident listener.
  - The listener reads on each wake (below), on each `sadd` event, once when it registers, and once more after each resubscribe. Each read pops up to `ExchangeSettings.ClientCloseBatchSize` items (512 by default; SPOP gives each item exactly one taker) and sends them as one `CloseSequences`. It continues until the set is drained. The listener reduces the configured batch if its encoded control carrier would exceed either the exchange's limit or the minimum supported client limit. The size check includes the larger legacy envelope and maximum sequence and RTT tags. A configured exchange limit below 4 KiB leaves requests pending: the shared control sender can coalesce other frames into that envelope, even when this listener sends smaller batches. Default transports retain their 16 KiB limit.
- **The close request wake** (`model/client_close_wake.go`, 2026-12-22)
  - **Why:** the `sadd` event of every client's set goes to every connect process, and all but one of them drop it. The wake is one message to the process that holds the client.
  - **What:** the sender adds the requests to the set, then reads the client's resident record, and then runs `SPUBLISH client-close:v1:{<host>.<service>.<block>} <client id>` on the channel of the process the record names. Without a record there is no message.
  - **Who reads it:** each connect process subscribes its own channel alone, on one socket, from its first resident on (`clientWakes`, which the webrtc extender offers use too).
  - **The order matters.** A resident registers its record, then its listener, and then takes the set once. So requests whose sender read no record, or the record of a process the client has just left, are already in the set when the new resident takes it.
  - **It has its own channel.** On `client-removed:v2` a plain client id says that the client was removed.
- **Subscription readiness:** every subscribed Redis master must acknowledge all patterns before the subscription returns and recovery reads begin. Messages arriving during this wait remain buffered. A timeout, cancellation, overflow, reconnect, or subscription failure ends that generation so the caller retries and reconciles.
- **Producers:**
  - The report path adds `c:<contract>` to the receiver's set when a used sender's final commits and the receiver has not reported.
  - A removal adds its contracts (section 4).
- **Best effort:**
  - A lost write, event or notice leaves its contract to the sweep.
  - Transports keep the 60 s authorization recheck as their backstop.
  - Residents and devices keep their idle timeouts.
  - After each (re)subscribe to a notice channel, connect and the proxy re-check the flags of the clients they hold on that channel.

### 4. API removal

`deactivateLockedNetworkClientsInTx` handles every client removal path: API single and batch removals, and the task, prober, guest and session cleanups. Every one of them triggers the removal events (owner, 2026-10-28). After the transaction commits, it:

1. Sets `{X}c_removed` for each removed client X, and then sends X's removal notice.
2. Queues a bounded background read of X's open contracts, up to 4096 in each direction, using the unresolved-pair indexes. Each counterparty P gets `c:<contract>` items plus `p:<X>` in `{P}c_close`. A full queue drops the read and leaves those contracts to the sweep.

**Each connect process** that hears of X's removal:
- Closes X's transports on that process with the typed authorization close (code 4005), which is what the lease recheck would send.
- Leaves X's resident to end at its idle ttl: five minutes without activity. A transport that registers later fails its lease's final admission check.
- Hotfix 1 also canceled the resident at once. Peers still sending to X then kept a packet in a forward that retried the resident lookup every second until the forward idled out, up to 15 minutes. Kept alive, the resident takes those forwards' traffic until the peers stop.

**Each proxy process** that hears of X's removal:
- Closes every device of client X, using a client → device index kept under the manager's lock.
- After each resubscribe to a notice channel, re-checks the flags of that channel's devices' clients, because a device has no prompt backstop of its own.
- Reopening a device for X fails, because `MintHostedSession` requires an active client.

### What does not change

- **Disconnected clients still rely on timeouts.** A client that disconnects without sending its finals waits for the deadline and the sweep.
- **The reservation lease stays 24 h.** A 60–75 minute lease would expire tokens that PostgreSQL still counts as `redis_reserved` on contracts the sweep has not closed yet, and settling or releasing a missing token does nothing, so the grant would over-admit. Revisit this once settlement keeps up.

## Metrics

- **Settlement:**
  - `urnetwork_contract_covered_checkpoint_total`: receiver checkpoints completed on the report path, under decision B or section 1.
  - `urnetwork_contract_zero_final_settled_total`: unused contracts settled at the sender's zero final.
  - `urnetwork_contract_closed_total` versus `urnetwork_contract_opened_total`, by service. The sweep's share, the taskworker's, should fall.
- **No record:** `urnetwork_contract_close_no_record_total{party,report}`, each contract id a client answered with no record, by its party and what the server holds of its reports. `report="none"` is lost contract state; `checkpoint`, `final`, `closed` and `unknown` change nothing either. One log line per answer naming a lost contract: `[contract]no record client=… lost=… first_lost=…`.
- **Close requests:**
  - `urnetwork_client_close_sequences_sent_total`
  - `urnetwork_client_close_requests_sent_total{kind="contract|peer"}`
  - `urnetwork_key_events_dispatched_client_close_total`: kicks of a listener by the set's `sadd` event.
  - `urnetwork_client_close_wakes_dispatched_total`: kicks of a listener by a wake.
  - `urnetwork_client_close_wakes_total{event}`: the senders' wakes. `sent`, `send_failed`, or `no_resident` (the client has no resident record, or it could not be read).
- **Removal:**
  - `urnetwork_client_removed_closes_total{kind="transport"}` (`kind="resident"` until hotfix 4)
  - `urnetwork_proxy_client_removed_{device_closes,read_failures}_total`
  - `urnetwork_client_removed_notices_total{event}`. Sending: `sent`, `send_failed`, `resent`. Reading: `received`, and for each one `used` (it closed something here), `ignored` (nothing of the client is here) or `duplicate` (another report of the same removal came first). `subscribed` and `resubscribed` start a channel's subscription. `check_read`, `check_used` and `check_failed` count the flag reads after a subscription starts.
  - `urnetwork_client_removed_notice_deliveries_total`: the listening sockets Redis gave the notices to.
- **Grant health:**
  - `urnetwork_redis_contract_reservation_total{operation="reserve-pending",result="skipped"}`: warn above 15k/s.
  - `urnetwork_connect_contract_rejections_total{cause="insufficient_balance"}`

## Rollout

**Hotfix 1.** Branch `hotfix/client-close-2026-10-28`:
- Server: release source 2fcfc0617, the client close commits, and golang.org/x/net v0.62.0, which the govulncheck gate requires for GO-2026-6860.
- Connect: f24220de plus the `CloseSequences` commits.

| Service | Version | Deployed (UTC) |
|---|---|---|
| taskworker | 1083721510 | 07:45 |
| api | 1083726780 | 07:49 |
| connect | 1083729550 | beta 07:54; g1 and g2 08:00; g3 and g4 10:09 |
| proxy | 1083735070 | blocks g1–g10, 10:13–10:59 |
| alt | 1083736580 | crisp 12:39, fireside 12:44 |

Every step passed its gates: no storm alarm, PgBouncer waiting at 0, no stuck proxy calls, no OOM kills.

At 60% connect, the removal path closed about 54 transports and 11 residents per second at removal, and sent about 138 `CloseSequences` per second.

**Hotfix 2.** The zero-final rule for identified reports (section 1), built the same way.

| Service | Version | Deployed (UTC) |
|---|---|---|
| taskworker | 1083920300 | 12:58 |
| api | 1083922290 | 13:00 |
| connect | 1083923480 | 13:03, 13:07, 13:11 |
| proxy | 1083924700 | blocks g1–g10, 13:13–14:00 |
| alt | 1083925940 | crisp 14:01–14:04, fireside 14:05–14:09 |

Within minutes the rule settled about 124 unused contracts per second.

**Hotfix 4.** Connect only: keep a removed client's resident (see the forward lookup flood below). Connect 1084011980, deployed 15:29–15:41.

**Hotfix 3.** The zero-final rule on clients' legacy reports, through `CloseClientContractUsage`. It was built on hotfix 4, so its connect and alt images keep removed residents too. The hotfix branches are server `hotfix/client-close-2026-10-28` (`0b8fcc72f`) and connect (`ea79e1f1`).

| Service | Version | Deployed (UTC) |
|---|---|---|
| taskworker | 1084050840 | 16:36–16:39 |
| api | 1084052700 | 16:40–16:43 |
| connect | 1084054010 | 16:45, 16:50, 17:06, 17:17 (20/60/80/100%) |
| proxy | 1084055340 | blocks g1–g10, 17:24–18:13 |
| alt | 1084056600 | crisp 18:17–18:22, fireside 18:23–18:27 |

- **Effect:** unused-contract settlements at the zero final rose from about 150 to 300–460 per second. Contract closes outran opens (1,203 against 926 per second at 17:24).
- **Gates:** clean at every step. Reservation errors stayed at or below 0.2 per second, and the busiest redis shard stayed at or below 0.9.
- **Peak-hour restarts:** each connect wave briefly raised resident lookups (to 74,000 per second at the 60% step, back to baseline within 4 minutes) and dipped exchange connections while clients reconnected. The 80% step was added to halve the last two waves.
- **Connected clients:** they dipped as after every connect and proxy rollout this day (about 186,000 to 140,000), mostly hosted proxy devices and idle apps reconnecting over the following hours.

**Main.** server `44a61ebf6` (client close, rule 1a, x/net) and connect `71d176c6`. The zero-final rule followed in `50a0cc506`. Hotfix 4 is in `b98cd928f` and hotfix 3 in `3027b1ec6`.

**SDK.** The connect library's `CloseSequences` handler takes effect as providers update.

**Forward lookup flood, 2026-10-28.** Canceling a removed client's resident (hotfix 1) left peers' forwards retrying the resident lookup every second.

| | Before hotfix 1 | 15:00 UTC |
|---|---|---|
| Removals per second (API about 67), estimated from event dispatches | — | 300–400 |
| Residents canceled per second | 0 | 377 |
| Resident forward lookups per second | 3,000–5,000 | 260,000 |
| Redis GETs per second | about 75,000 | 333,000 |

- The busiest redis shards reached 100% of a core at 14:50 UTC. Contract reservation errors followed, reaching 79 per second at 15:24.
- The lookups tracked the removal rate, which climbed through the morning: each canceled resident left about one spinning forward for up to 15 minutes.
- **Hotfix 4** (connect, owner "Hotfix connect"): a removal closes the transports and keeps the resident until its idle ttl.

**Rollback.** Redeploy 2026.10.27+1083160450. The keys expire on their own, and older binaries ignore them.

**Removal notices (2026-12-04), in two builds.**

| Build | What it does | State |
|---|---|---|
| A, both ways | Every removal still sets the flag, and also sends its notice. Connect and the proxy read both. | `perf/removal-1204` |
| B, the notices only | Connect and the proxy stop reading the flag's key events. The flag and the notice stay. | this build; it may merge only when its gate holds |

- **Build A may roll in any order.** Suggested: connect, proxy (canary block, 30 minutes), api, taskworker. No migration. It costs a little more while it lasts: one more message per removal and listener (about 38k a second).
- **Build B rolls only connect and the proxy,** and only when all of these hold:
  1. Every process of api, taskworker, proxy and connect runs build A or later, and so does any `bringyourctl` run by hand that removes clients. Check: the processes that export `urnetwork_client_removed_notices_total` are as many as the processes of each job.
  2. Over 24 hours each connect and proxy process read as many notices (`received`) as flag events (`key_event_received`), and `send_failed` stayed near 0.
  3. From then on no build before A is deployed for these services. A removal of such a sender would reach no listener of build B at once.
- **Rollback:** B to A at any time. A to an older build only while no process runs B.
- **After B, watch:** the proxies' device closes (about 6 a second) and connect's transport closes (about 25 a second) stay; `urnetwork_redis_key_event_ignored_total` of the proxy goes to 0; Redis pushes fall.

**Removal notices to the connect process that holds the client (CPUOPT20 connect 6, 2026-12-15), in three builds.** At S14 every connect process read about 400 notices a second and used about 3 (the fleet: 10.1k received, 58 used); the proxies read 28.3k and used about 9, and about half of all removals were the window clients a hosted proxy retires through its local authority, which no proxy holds.

| Build | What it does | Branch |
|---|---|---|
| A, connect listens | Each connect process also subscribes its own channel, `client-removed:v2:{<host>.<service>.<block>}` (`model.ClientRemovedProcessChannel`), named by the identity its transports' connection rows record (`WARP_HOST`, `WARP_SERVICE`, `WARP_BLOCK`), and checks the flags of every client it holds when that subscription starts. Senders are unchanged. | `perf/client-removed-notices-to-holders-1215` |
| B, senders route | The removal transaction reads, after the revocation records, the processes its clients are connected to (`network_client_connection`, `connected`), and after commit sends each client's notice on each of those processes' channels. A hosted proxy's own window-client retirement (`localclient.Authority.RemoveNetworkClient`, `model.WithClientRemovedOwnRetirement`) no longer goes on the bucket channels; every other removal still does, for the proxies. | `perf/client-removed-notices-routed-1215` |
| C, connect leaves the buckets | Connect reads only its own channel (`exchangeClientRemovedNoticeSettings`). The proxies keep the bucket channels. | `perf/client-removed-notices-connect-only-1215` |

- **One nightly each, in this order.** A listener must read a channel before any sender relies on it alone: B rolls only after every connect process runs A, and C only after every process that removes clients (api, taskworker, proxy, connect, and any `bringyourctl` run by hand) runs B. Check before each: the running versions of those jobs.
- **Rollback:** C to B at any time; B to A at any time (connect still reads the buckets); A to an older build only while no sender runs B.
- **What a missed notice costs is unchanged:** the flag stays, the checks after a subscription starts stay, and a transport that passed its final admission check just before the removal's revocation records, and records its connection only after the removal read the connection rows, is closed by its lease's recheck within a minute, as after any lost notice.
- **After B, watch:** the proxies' `received` falls by about half and their device closes stay; connect's transport closes stay. **After C:** connect's `received` falls from about 10k a second to about its `used`, and Redis pushes fall by about 10k a second.

**Close request wakes to the connect process that holds the client (2026-12-22), in two builds.**

| Build | What it does | State |
|---|---|---|
| 1, both ways | Every sender adds the requests and also wakes the client's process. Connect reads its wakes and the sets' key events. | this build |
| 2, the wakes only | Connect stops subscribing the sets' key events. The set and the wake stay. | not written; it may merge only when its gate holds |

- **Build 1 may roll in any order.** No migration. A sender from before it reaches every listener by the event. A listener from before it doesn't subscribe the wakes' channel, and has the event too. While it lasts it costs a little more and saves nothing: for each client asked, one read of its resident record, one message, and mostly one take that finds the set empty.
- **Build 2 rolls only connect,** and only when all of these hold:
  1. Every connect, proxy and api process runs build 1 or later, and so does every other process that closes contracts or removes clients: taskworker, and any `bringyourctl` run by hand.
  2. Over 24 hours `urnetwork_client_close_wakes_dispatched_total` followed `urnetwork_key_events_dispatched_client_close_total`, and `send_failed` stayed near 0.
  3. From then on no sender before build 1 is deployed. Its requests would reach no listener of build 2 until the client's next request, its next resident, or the next start of the process's subscription.
- **Rollback:** build 1 to an older build at any time. Build 2 to build 1 at any time.

## Testing

Integration tests run against Redis and PostgreSQL on the local test gate. Subscription startup and library concurrency regressions use deterministic barriers and virtual time without external services.

- **Model:**
  - key and event parsing, and take-once semantics;
  - the receiver request on a used sender final, but not on a retried final, a sender checkpoint, or a receiver that already sent its final;
  - settlement at the sender's final after a checkpoint, and not when the counts disagree beyond the tolerance;
  - unused contracts settled, with their reservations freed, on identified reports and on clients' legacy reports, but not on internal legacy closes, and nothing settled once expiry has started;
  - removal setting flags and asking counterparties.
  - exact settlement retries after interrupted admission or rollback, with durable ordering, legacy writers, signed reports, and racing receiver counts checked under the contract lock.
  - Existing close-report, decision B, checkpoint and expiry-repair suites were updated where they relied on the old order. A test that needs an open contract with both reports now applies the reports without settling.
- **Connect:** close requests reach a live client as `CloseSequences`. A removed client's transport receives the 4005 typed close well inside the 60 s recheck, and the exchange keeps its resident (the test fails if the removal cancels it). Both tests fail without the new subscription patterns.
- **Proxy:** the device index, closes on the removal event, resubscribe re-checks, and races, all under `-race`.
- **Subscription readiness:** every pattern and master must acknowledge before return; startup events remain buffered, and timeout, cancellation, overflow and reconnect invalidate the generation.
- **Close batches:** mixed contract and peer backlogs drain through both wire encodings within the configured carrier size; unsupported smaller carriers leave Redis requests untouched.
- **Connect library:**
  - each row of the section 2 table, the peer case, and the non-control source case;
  - an idle exit that still checkpoints;
  - teardown and queue-handoff races, coalesced closes behind counted delivery, cleanup callback ownership, and current or earlier contract closes during delivery backpressure;
  - nine mutations of the handler, each caught by at least one test;
  - all under `-race`.

## Risks

- **A sender that reports zero after sending bytes leaves the provider unpaid for them.** Zero acknowledged bytes do not prove nothing was sent: lost acknowledgments can produce the same report, and the rule does not use `UnackedByteCount`. The receiver's later report is refused. Without the rule, the sweep would settle such a contract with only the sender's count unless the receiver reported first. The senders here are mostly the platform's own hosted windows and, with hotfix 3, older apps and the egress probe's cleanup.
- **The `CloseSequences` handler has two remaining edge cases:**
  - A close for an old contract that arrives before the first pack of its successor ends the live sequence. The existing recovery restarts it.
  - Removing a peer waits for its sequence exits without a deadline.

  Queue removal and recording a send contract as open now share the contract manager lock, closing the previously documented handoff gap.
- **Load:**
  - one SADD per used sender final whose receiver has not reported;
  - one SET per removed client, plus the read of its open contracts;
  - one keyspace event per write, delivered to every subscribed process.

  The connect dispatch only routes events; it never blocks.
- **A burst** that overflows the subscriber's 1024-event buffer forces a resubscribe and a resync.

## Follow-ups


- **Fewer prefetched contracts.** Stop the client from creating contracts it never uses: the source of the 81% and of most reservation churn.
- **The sweep's per-payer serialization.**
- **Reservation lease.** Align the lease with the deadline once settlement keeps up.
- **Flaky expiry-repair test.** `TestContractExpiryRepairPreviewApplyAccounting32` failed 2 of 8 runs under heavy local load and passed every run when the machine was idle.
