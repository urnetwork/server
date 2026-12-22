# CPUOPT22: Main's CPU in round 4 (12-22)

**This is part 1.** Part 2 follows when tonight's nightly has run on every service.

This is round 4 of the CPU measurements that CPUOPT20 began and CPUOPT21 (12-21, "round 3") continued. The owner asked
for another analysis on evidence from Main, over all services: connect with its lb front (lb_alt), the proxies, the api,
the taskworker, mcp and gossip, and what they drive: PostgreSQL, Redis, the metrics stack and the hosts.

Nothing on Main was changed to make this paper.

## What is really deployed

The request says the latest services carry CPUOPT's findings. **That is only partly true today.** The builds were read
from the process metrics at 14:45Z on 12-22, the items in them from git:

| Service (processes) | Build | On Main since | CPUOPT21 items that act in it |
|---|---|---|---|
| connect (30), with the lb front | 2026.12.21-1130367660, a hotfix | 12-21 08:41–14:34Z | **none.** It is the 12-20 nightly round 3 measured, less the provider exemption |
| proxy (70), mcp (30), gossip (6) | 2026.12.20-1129941130 | 12-21 01:36–02:46Z | **none.** The build round 3 measured |
| api (30) | 2026.12.22-1131196780 | 12-22 06:38–07:29Z | none. It has the new loopback profile listener, larger message pools and some allocation fixes |
| taskworker (12) | 2026.12.22-1131497460 | 12-22 14:43–15:08Z | none. The same additions as the api |

- **Tonight's nightly** (build from about 01:15Z, on Main from about 07:00Z on 12-23) carries the first items that act.
  All of these were on main at 18:16Z:
  - in connect: the ACK timer fix behind the timer walks (item 4), the lazy queues (item 14), and allowance refreshes that
    reuse their goroutines (item 9);
  - in the api: the fix for this morning's step (see "The api's step");
  - in the proxies: GOGC 300 on the edges (item 2), and the spread of the hosted exits' pings;
  - in the api and the taskworker: the taskworker's GOGC 400 (item 15), and larger caches for score pages (item 16, also in
    the edge proxies) and client keys (item 20).
- So the paper has two parts. **Part 1** (this one): where the CPU goes, what changed since round 3, and new
  opportunities. **Part 2** follows when the nightly has run on every service for a few hours, and says what those items
  delivered.

**Terms.** A core is one CPU busy all the time; on the hyperthreaded hosts, one logical CPU. "Measured" means a counter
or a profile share. "Inferred" means a counted rate times a unit cost, or a model. Hosts are edge-0 to edge-8 and "proxy
host 1" and "proxy host 2". The services edges are edge-0, 1, 3, 4, 7 and 8.

## The short version

- **Main uses 466.6 busy cores over the day** (12-21 14:30Z to 12-22 14:30Z), against 434.8 in round 3. Without edge-6,
  where a backup copy ran until about 09:00Z, it is **404.4 against 381.4: +6%**. Most of that is load.
- **Per unit of work, connect is flat (−4% to +2%) and the proxies are 3% dearer than in round 3.** No CPUOPT21 item runs
  in either yet.
- **The api got dearer this morning: +10 cores**, on all 30 processes, exactly at its roll. The cause is known. It is the
  largest single item, and its fix comes with tonight's nightly.
- **The new opportunities**, none sized by an earlier round:
  1. the api's step back: about **10 cores**;
  2. three goroutine hops fewer for each frame connect forwards: **7–11** (inferred; the owner decides);
  3. the client-close key's Redis events, which go to all 30 connect processes and matter to one: **3.5–5** (inferred);
  4. exchange pings every 14 s instead of 10 s: **1–1.7** (inferred; the owner decides);
  5. closes of contracts that are already closed: **1–1.9** (inferred; count the callers first);
  6. five database jobs and statements that do more than they need: **3–6** on edge-2;
  7. a 5 s speed sample per client connection that is thrown away for 70% of them: **0.7–1.0**.
- **edge-2, the PostgreSQL host, is still the one nearest its limit:** 0.80 of its CPUs over the day, 0.86 in the worst
  half hour, 0.98 in the worst 5 minutes. The most likely reason for its dearer commits is **waiting, not work**: about 105
  database connections wait for page locks at any moment, against 0.7 in round 2. That is worth 4–9 cores (see "PostgreSQL").
- **Two trials did not save anything.** Lower idle balancing and NUMA balancing off, both on edge-4, were expected to save
  3.5–5 and 3–4 cores fleet-wide. No saving shows. The owner decided on 12-22 to undo both.

## Windows, and what is distorted

12-22 was not a normal day, so the windows avoid its events:

| Window | Hours (Z) | Use |
|---|---|---|
| the day | 12-21 14:30 – 12-22 14:30 | hosts, services, units. connect's hotfix roll ended at 14:34Z |
| E0 | 12-22 05:00–06:30 | the last clean hours before the api's roll; close to round 3's D0 (12-21 05:10–07:10) |
| L4 | 12-22 12:30–14:30 | the last clean hours before the taskworker's roll |
| 1 h to 14:30Z | 12-22 | rates of errors, retries and events |
| profiles | 12-22 17:08–17:13 | 30 s each: api edge-3 g3; taskworker edge-0 g1 and edge-8 g1; connect edge-0 g2 and edge-1 g1 |

- **The subnet validator was down** from the evening of 12-21 until 14:30Z. Its requests to the api are missing; they are
  few.
- **The api rolled** at 06:38–07:29Z and **the taskworker** at 14:43–15:08Z. Only "the day" contains a roll, the api's.
- **A backup copy on edge-6** ran until about 09:00Z. It took about 50 cores and slowed that host's Redis.
- **An export and two index drops** ran on edge-2 on 12-21 and 12-22.
- **Process age.** connect's goroutines and exchange connections per resident rise with uptime (36.7 goroutines a resident
  at 3 h, 39.4 at 27 h). Compare builds at equal age, by exchange connections and frames.

## Before and after since round 3

| | Round 3, the day | Now, the day | E0 | L4 |
|---|---|---|---|---|
| all hosts, busy cores | 434.8 | 466.6 | 481.7 | 455.8 |
| without edge-6 | 381.4 | 404.4 | 411.0 | 426.6 |
| connect (its GC) | 150.8 (5.58) | 158.3 (5.71) | 164.4 | 163.7 |
| proxy (its GC) | 92.3 (7.75) | 100.1 (8.01) | 103.5 | 104.1 |
| api | 23.8 | 26.0 | 23.0 | **33.6** |
| taskworker | 11.4 | 12.9 | 12.9 | 13.4 |
| gossip; mcp | 2.0; 0.06 | 1.6; 0.06 | 0.9; 0.06 | 2.1; 0.06 |
| edge-2 (PostgreSQL, PgBouncer) | 73.5 | 77.0 | 76.9 | 80.6 |
| Redis, 48 nodes | 31.4 | 29.5 | 29.7 | 31.1 |
| MinIO | 0.42 | 0.38 | 0.38 | 0.36 |

**Per unit of work:**

| | Round 3 | Now, the day | Change |
|---|---|---|---|
| connect, cores per 1,000 H1 clients | 0.465 | 0.455 | −2% |
| connect, cores per 1,000 exchange connections | 0.113 | 0.115 | +2% |
| connect, cores per million frames | 86.5 | 83.0 | −4% |
| proxy, cores per 1,000 devices | 1.049 | 1.081 | +3% |
| api, thousandths of a core per request a second | 2.94 | 2.86 in E0; after the roll see below | −3% |
| edge-2, ms of CPU per commit | 1.37 | 1.36 | flat |
| Redis, µs per command | 24.6 | 23.5 | −5% |

**What grew:** H1 clients +7%, residents +3%, exchange connections +3%, frames +9%, devices +5%, commits +5%, and
PostgreSQL's active time +16% (84 to 97.5 s a second).

### The api's step

- 22.8 cores before it (2 h to 06:30Z), 32.8 after it (2 h to 13:30Z). It is not load.
- It starts with the roll and holds. All 30 processes show it. edge-0 pays 3.4 cores of it, edge-1 1.9, the others
  1.2–1.6.
- Garbage collection and allocations are flat, so it is not the runtime.
- **The cause is known: a check added on 12-20 got dearer.** A 30 s profile of one process (edge-3, 17:08Z) confirms it.
- A cheaper version is on main and comes with tonight's nightly. It gives the same answers but looks names up instead of
  reading all of them. The details follow once it is live.

### The trials since round 3

| Trial | Expected, fleet | Result | Verdict |
|---|---|---|---|
| Idle balancing (migration cost 500 → 100 µs), edge-4 | 3.5–5 | 1.44 cores **more** than edge-3 predicts; 0.78 less than the mean of the five other edges predicts | **no saving shown** |
| NUMA balancing off, edge-4 | 3–4 | 2.01 cores **more** against edge-3; 0.40 more against the five | **no saving shown** |
| Performance governor, edge-1 | – | busy 0.753 against 0.688–0.715 on the days before; connect's scheduler p99 54 ms against 10–38 | **worse** |

- One edge measured against others can't see less than about 2–3 cores. In the same windows the five other edges moved
  between 0 and +9% from one day to the next. A trial for 1–2 cores needs several days, or on, off and on again.
- The owner decided on 12-22 to undo both settings on edge-4.
- The governor setting is still in edge-1's inventory. Undoing it is an open decision.

## Where the CPU goes now

### By service

| Service | Cores, the day | Share | Where in it |
|---|---|---|---|
| connect, 30 processes | 158.3 | 34% | the next table |
| proxy, 70 (50 on the edges) | 100.1 | 21% | no profile of this build. GC 8.0; device rebuilds 10–25 across all services (inferred) |
| edge-2: PostgreSQL and PgBouncer | 77.0 | 17% | see "PostgreSQL"; the split between the two is not measured |
| Redis, 48 nodes on two hosts | 29.5 | 6% | about 2.3 of it for the client-close events (inferred) |
| api, 30 | 26.0 (33.6 since the roll) | 6% | without that check: contract requests 25%, provider searches 15%, probe reports 5%, background work 8%, waiting and the scheduler 22% |
| taskworker, 12 | 12.9 | 3% | the provider probes about 70%, GC 6%, the tasks themselves 3%. A process without a probe used 0.2 cores, one with probes 2.2 |
| the services edges' own work: metrics stack, containers, units, kernel | 12.1 (1.9–2.8 an edge, edge-8 0.9) | 3% | not split |
| gossip, mcp, MinIO | 2.0 | under 1% | – |

The rest is mostly edge-6: its backup copy took about 50 cores while it ran.

### connect and the lb front

Shares are the mean of this round's two profiles (edge-0 g2 and edge-1 g1), scaled to the day. The scheduler's 19% is
spread by who goes to sleep, which is good to about a quarter of each part.

| Part | Cores |
|---|---|
| **The lb front (lb_alt):** public listeners, TLS, HTTP/2, forwarding to the api and gossip | 13.0, and QUIC 3.2 |
| Client transports: the H1 readers and writers, session work, H3 loops | 41.8 |
| The exchange between connect processes | 44.4 |
| Residents: client loops, forwarding, contracts, allowance reads | 39.6 |
| In-process links, one direction | 3.1 |
| Shared: Redis and PostgreSQL calls, sweeps, metrics | 7.5 |
| GC | 5.7 |

- **The split is the same as in round 3**, each part within about 1.5 cores.
- **The front** serves 9.8k requests and 1,926 TLS handshakes a second (57% resumed). That is about 0.9 ms of CPU a
  request and 1.1–2.4 ms a handshake. No large item is left in it.
- **A forwarded frame passes 11 goroutines and wakes about 10 of them.** Wake-ups, not bytes, are the cost.
- **Heartbeats cost about 10 cores.** 115k exchange pings a second are about 6 of them, H1 pings to clients about 3.8
  with the reads they cause.
- **One block runs hot:** edge-7 g1 uses 11.0 cores where its three siblings use 5.4–5.6. It carries 2.6 times their
  exchange frames, real user data, on and off since 12-21. That is why edge-7 has the highest connect cost per connection.
  It is load, not a regression.
- **Timer heap walks are still 3.6–4.5% of connect,** 5.5–7 cores. In round 2 they were 1.1–1.5%. Tonight's timer fix
  (row 8) aims at them.
- connect holds 24.1M goroutines, 39.4 for each resident; 92% of them are named by loop.

### The services edges

| Edge (CPUs) | Busy, the day | Worst 30 min | connect | proxy | api | connect per 1k exchange connections | proxy per 1k devices |
|---|---|---|---|---|---|---|---|
| edge-0 (96) | 63.7 (0.66) | 0.73 | 33.6 | 18.2 | 6.6 | 0.110 | 1.16 |
| **edge-1** (72) | 53.0 (**0.74**) | 0.77 | 24.7 | 20.3 | 4.1 | 0.118 | **1.30** |
| edge-3 (72) | 50.9 (0.71) | 0.75 | 24.9 | 17.9 | 4.0 | 0.113 | 1.14 |
| edge-4 (72) | 51.7 (0.72) | 0.79 | 25.1 | 17.6 | 3.8 | 0.114 | 1.13 |
| **edge-7** (72) | 53.2 (**0.74**) | 0.79 | 26.5 | 18.1 | 4.0 | **0.123** | 1.16 |
| edge-8 (72) | 30.7 (0.43) | 0.46 | 23.6 | – | 3.5 | 0.116 | – |

- In L4, after the api's step, edge-7 ran at 0.78 and edge-4 at 0.77.
- **edge-1 is still the dearest per unit.** Before the api's roll a request cost 28% more there than on edge-3, and a
  device costs 12–15% more than on the other edges. connect's scheduler latency p99 is 61 ms, against 9–18 on edge-0, 3, 4
  and 7. No cause is shown: edge-1's connect profile splits like edge-0's.
- **edge-8 has the only spare CPU,** about 40 CPUs. A request to the api cost 10–15% less there. connect is not cheaper.
- Memory is not short: at the day's lowest point the edges kept 495–832 GiB available.

### The proxies: what a device costs, and where

| Cores per 1,000 devices | Round 2 | Now |
|---|---|---|
| edges | 1.11 | 1.18 (edge-1 1.30) |
| proxy hosts | 0.57 | 0.55 |

- **The proxy hosts do the same work for half the CPU.** Per device they even do more: 33% more allocations, 40% more
  goroutine wake-ups, 2.4 times the sessions. This is known since CPUOPT10: they have faster cores, and the edges share
  slower server processors with connect and the api.
- **Round 2's recordings show what is dearer on an edge.** Per device, Go code costs 1.5 times as much. The kernel's network
  calls cost 2.4 times and its scheduling and wake-ups 3 times. Page and NUMA faults appear only on the edges.
- **Two uses for this:**
  - Fewer system calls and wake-ups pay two to three times as much on the edges as on the proxy hosts.
  - When the proxy hosts retire, their 14.4k devices move from about 8 cores to about 17 on the edges, 1.8 more on each of
    the five. Plan for that before the move, or place them on hardware with faster cores.
- **Rebuilds.** 104 hosted devices a second are built, and 80% of them reopen a device that was closed for being idle. All
  services together spend about 0.15–0.25 core-seconds on each: 10–25 cores (inferred, the upper part unsure). Holding
  devices longer would cost more than it saves. A cheaper rebuild would pay: the provider search is almost half of it.

### PostgreSQL (edge-2)

One 306 s sample of the statistics views, 14:55–15:00Z on 12-22, against round 2's sample (12-17, 23:21Z).

| | Round 2 | Now |
|---|---|---|
| Commits a second in the sample | 43.7k | 55.1k |
| Statement time per commit | 0.50 ms | **3.2 ms** |
| Connections waiting for a page lock | 0.7 | **104.9** |
| Pages read, WAL written per commit | 114; 1.32 KB | 106; 1.08 KB |
| Connections per PgBouncer pool | 12 (a trial) | 22 |

- **Why a commit costs 1.37 ms instead of 1.15.** Round 3 left this open. The most likely answer: writers queue on the
  newest pages of today's contract partition, and waiting itself costs CPU, about 0.12 cores for each second of waiting.
  - A commit reads fewer pages and writes less WAL than in round 2, so it isn't more work.
  - The waits follow the clock. They peak in seconds 1–5 of every 10 s, when all hosted exits ping. In round 2 that burst
    drained in 2 s; now it does not drain before the next one.
  - **Size: 8–9 cores** if waiting returned to round 2's level. That comes from a fit, which can't prove the direction.
- **Part of the rise was a low starting point.** Round 2 measured during a 21 h trial with 12 connections in each PgBouncer
  pool. That trial used 0.08–0.11 ms less per commit than the days before and after it: **4–5 cores, measured**. It was
  undone because the api's p95 doubled one morning. Over its whole day the p95 was normal.
- **What is already coming for this:** the spread of the exits' pings, one read less when a contract is created, and the new
  contract table layout. Their gains and the 8–9 cores are the same cores.

### Redis

- 31.3 cores at 1.32M commands a second in the hour to 15:04Z, 23.7 µs each (round 3: 29.2, 1.25M, 23.4). It grew with its
  commands.
- Commands themselves are 11.6 of the 31.3 cores. The rest is socket work: 220k reads and 88k pushes a second. The largest
  group of pushes is the client-close events below.
- Lease reads that fail rose from 35 to 204 a second. That is nothing for CPU, but the cause should be found.

### Work on a clock

- **The hosted exits' pings** still fire at the same moment in all 70 proxies: 22.9k a second on average, all in one burst
  every 10 s. The burst holds about 1.2 proxy and 0.5 connect cores on average (measured, wide error). Spreading it removes
  the peak and its waits, not the work.
- **One sibling was found:** old client versions send an audit every 10 s on the clock, which the api discards, 2.2k a second
  (about 0.5 cores). It ends as those clients update.
- Nothing else fires together at 5, 10, 30 or 60 s in connect, the proxies or the api. The taskworker and gossip are too
  uneven to tell.

### Retries and errors

- 126 token requests a second are answered 401, up from 17 in the morning: clients with an expired token that retry every
  15 s without end. Only about 0.05 cores, but a client fix is due: use the long backoff for a 401, as for a 429.
- 28% of contract requests to the api are refused (477 a second), most because the destination is inactive: about 0.6 cores.
- Empty database pools are up 70–80% since round 3 in connect and the api. They are short waits, not new connections, and
  cost no CPU.

## New opportunities

Each has its evidence, its size, how sure it is, how to test it and who decides. "Build" means no owner decision is needed:
build it with a test that fails before the change. All sizes are inferred unless the text says measured.

### N1. The api's step back (about 10 cores; edge-1 1.9)

- **Evidence:** measured; see "The api's step".
- **Change:** a cheaper form of one check, with the same answers. It is on main and rolls tonight.
- **Test:** the new form answers as the old one does on a large random set. **Risk:** low. **Who:** build.
- **Part 2 checks it** on 12-23 at about 13:30Z, the hour of the high reading above.

### N2. Fewer goroutine hops for a forwarded frame (7–11 cores; edge-1 1.1–1.7)

- **Where:** three hand-offs in `connect/resident.go` and `connect/resident_local_transport.go`:
  - the pumps of in-process links: 3–5;
  - the relay between a forward's queue and its connection's queue: 2–3.5;
  - the forwarder on the accepting side: 2–3.
- **Evidence:** connect wakes 6.4M goroutines a second for 627k forwarded frames, about 10 a frame, at about 5.6 µs each.
  The own cost of each hop is measured in the profile, the scheduler's part is estimated three ways.
- **Change:** hand the frame on directly only when the queue is empty and its reader is parked. Otherwise queue it as today.
  Bounds, order, drops, deadlines and the back-pressure of each pair stay.
- **Not the item refused on 12-15.** That was a fourth hop (1.6–2.5 cores), where one wait can hold up all of a client's
  destinations. These three can't do that. The relay needs the least code, so it goes first.
- **Not known:** how often a frame finds an empty queue. A counter answers it before anything is built.
- **Test:** with the reader parked, one frame reaches the next queue without the hop running; with a frame waiting, order,
  bound, drops and the 15 s deadline are the old ones. **Risk:** medium. **Who:** owner.

### N3. Client-close events go to every connect process (3.5–5 cores; edge-1 0.3)

- **Where:** `model/client_close_model.go` and `connect/key_event_subscriber.go`.
- **What happens:** a request to close a client's contract writes a Redis key. Redis tells all 30 connect processes about
  every change of that key, though one of them holds the client: about 137k messages a second.
- **Evidence:** 34.3k ignored events a second for this key alone, 84% of all ignored key events (measured). Round 2's item 11
  aimed at another key, which is 5% of them.
- **Size:** Redis about 2.3, connect 1–1.6, network interrupts about 1.
- **Change:** send one message to the process that holds the client, on the channel the removal notices already use.
- **Test:** a close request for a client on process 1 puts one message on process 1 and none on process 2; a request written
  while the subscription is down is taken at the next resync. **Risk:** low to medium. **Who:** build.

### N4. Database writers that wait (4–9 cores on edge-2, partly measured)

- **Change:** a second, small PgBouncer pool only for creating, closing and debiting contracts, 3–5 connections a process.
  The queue then stands in PgBouncer, where waiting is free. All other work keeps its 22 connections.
- **Size:** 4–5 cores measured in the trial of 12-17; up to 8–9 together with the ping spread and the new contract tables.
- **Test:** 500 writers on one partition: with the small pool the commit rate doesn't fall and CPU per commit does.
- **Risk:** medium; a contract could wait longer in a burst. **Who:** owner, as a trial with automatic undo.
- **First read the ping spread's effect.** If active time falls and CPU per commit stays above 1.3 ms, this finding is wrong.

### N5. Database work that does more than it needs (3–6 cores on edge-2)

| | What | Cores | Where | Change | Who |
|---|---|---|---|---|---|
| a | 9,300 contract statements a second don't name the contract's day, so each is planned over all partitions | 1.5–2 | `model/subscription_transfer_debit.go`, `subscription_model.go`, `contract_usage_expiry.go` and others | name the day, as the other statements do | build |
| b | all 12 taskworkers compute the same public statistics every 5 minutes | 0.6–1.4 | `controller/stats_collector.go` | one computes, the others read the result | build |
| c | the claim of due probes: round 2's fix is live and saved nothing visible; planning takes most of it | 1–1.5 | `model/provider_url_probe_due.go` | claim 8–16 at a time | build |
| d | each page of the retired hosted clients' cleanup hashes two whole tables, 10.5 s a page | 0.6 | `model/network_client_retired_hosted.go` | ask row by row; the plan was checked | build |
| e | provider locations are published every 22 s, though the result lives 30 minutes | 0.8 | `taskworker/work/network_client_location_work.go` | once a minute; a new provider shows up to 40 s later | owner |

- The database host is full enough that these overlap. Together they are 4.5–6 cores at today's cost and 3–4 at round 2's.

### N6. Timers and heartbeats in connect

| | What | Cores | edge-1 | Change | Risk | Who |
|---|---|---|---|---|---|---|
| a | A 5 s speed sample on each of 383k client connections; 70% of the samples are thrown away (`transport_announce.go`, `runMeasurementPublisher`) | 0.7–1.0 | 0.1 | arm the timer only while the client provides | low | build |
| b | Exchange pings every 10 s, 115k a second, about 6 cores in all | 1–1.7 | 0.2 | every 14 s; the 30 s read and 15 s write deadlines stay. A healthy link then tolerates 16 s of delay, not 20, and a dead host is found about 4 s later by the keepalive | low to medium | owner |
| c | Provide-key checks of connections that never provide: most of 11.7k a second | 0.8 | 0.1 | a longer period for them; first check that no other path changes the key | low to medium | build |
| d | The clock read and shared store at four hops of each frame (`Resident.UpdateActivity`) | 0.3–0.6 | 0.1 | once a batch | low | build |
| e | A 30 s stream-permission tick in every resident; 2% of them have a stream | 0.2–0.3 | – | run it only while there is a stream | low | build |
| f | 4.6M goroutines that only wait | 0.4, and 30 GB | 0.1 | callbacks in place of parked goroutines | low | build, for memory |

### N7. Contracts that are closed twice (1–1.9 cores)

- 657 closes a second fail because the contract is already closed. Each still takes a row lock in a transaction
  (`model/subscription_model.go`).
- **First** count who asks. Then answer from a plain read, or from a small memory of closed contracts; a closed contract
  never opens again.
- **Test:** the second close takes no row lock and gives the same answer. **Risk:** low. **Who:** build, after the count.

### N8. Exits of idle devices (0.2–1.4 cores)

- 56% of the live hosted devices had no user traffic within 2 minutes. Their exits ping every 10 s all the same.
- At 60 s for those, about 47% of the pings go. A dead exit of an idle device would be found up to 50 s later.
- **Test:** an idle device pings once a minute per exit, and its first user packet restores 10 s. **Who:** owner (a timing).

### N9. Removal notices to the proxies (up to 0.7 cores)

- Each of the 70 proxies reads every notice: 15.3k a second arrive and 19.5 are used.
- Nothing marks a removed client as a hosted device's. With such a mark, the other notices need not go to the proxies.
- **Test:** the removal of a client that is not a hosted one sends nothing to the proxies. **Risk:** low to medium. **Who:**
  build.

## All opportunities, ranked

The order is roughly by the middle of each range. "Tonight" is on main and rolls with the nightly; part 2 measures it.
"R3" marks a round 3 item with its number there.

| # | Change | Fleet cores | edge-1 | Sure? | Class |
|---|---|---|---|---|---|
| 1 | N1: the api's step back | about 10 | 1.9 | measured | **tonight** |
| 2 | N2: three goroutine hops fewer per frame | 7–11 | 1.1–1.7 | inferred | **owner** |
| 3 | N4: a small pool for contract writes | 4–5, up to 8–9 with 4 and the new tables | edge-2 | part measured | **owner**, trial |
| 4 | The spread of the exits' pings | the peak and its waits, part of 3 | under 0.1 | the burst measured | **tonight** |
| 5 | R3-2: edge proxies at GOGC 300 | 4.3 | 0.9 | modelled | **tonight** |
| 6 | N3: client-close events to one process | 3.5–5 | 0.3 | rate measured | **build** |
| 7 | R3-3: NIC interrupt moderation | 2.5–6 | 0.35–0.8 | inferred | **owner**, trial |
| 8 | R3-4: the ACK timer fix | 2.5–5 | 0.4–0.8 | share measured | **tonight** |
| 9 | N5: five database items | 3–6 | edge-2 | plans and counts measured | **build**; e **owner** |
| 10 | R3-5: connect without the forced GC cycle | 3.5 | 0.7 | modelled | trial |
| 11 | R3-6: 2 instead of 4 processors on an edge proxy block | 1.5–3.5 | 0.35–0.8 | inferred | **owner**, trial |
| 12 | R3-8: `GOAMD64=v3` builds | 0–5 | 0–1 | unmeasured | trial, one connect block |
| 13 | N7: closes of closed contracts | 1–1.9 | 0.1 | inferred | **build**, count first |
| 14 | R3-10: provider liveness kept 10 s, not 3 s | 1.0–1.9 | 0.1 | reads measured, +25% since round 3 | **owner** |
| 15 | N6b: exchange pings every 14 s | 1–1.7 | 0.2 | inferred | **owner** |
| 16 | R3-11: revocation answers kept 5 s | 0.6–1.4 | 0.05 | round 3's | **owner** |
| 17 | N6a: the unused speed sample | 0.7–1.0 | 0.1 | rate measured | **build** |
| 18 | N8: slower pings for idle devices' exits | 0.2–1.4 | 0.1 | inferred | **owner** |
| 19 | N6c: provide-key checks | 0.8 | 0.1 | inferred | **build**, one check first |
| 20 | R3-12: larger conntrack table | 0.5–1.0 | 0.1–0.15 | inferred | **owner**, trial |
| 21 | R3-13: a fresh PGO profile for connect | 0–1.3 | 0–0.2 | inferred | build, after tonight's changes |
| 22 | R3-14: connect's lazy queues | 0.3–0.9, −100 GB | 0.05–0.15 | modelled | **tonight** |
| 23 | R3-9: allowance refreshes reuse goroutines | 0.5–0.6 | 0.1 | measured share | **tonight** |
| 24 | R3-15: taskworker at GOGC 400 | 0.57 | 0.09 | modelled | **tonight** |
| 25 | R3-16: score-page cache 256 MiB | 0.3–0.6 | 0.06–0.1 | misses +26% since round 3 | **tonight** |
| 26 | N6d, e, f; N9 | 0.9–2.0 together | 0.2 | inferred | **build** |

- **Build items still to do:** about **10–15 cores** fleet-wide, a third of it on edge-2.
- **R3-7, moving load from edge-1 to edge-8,** is relief for edge-1 rather than a saving: connect is not cheaper on edge-8,
  and the api only 10–15%. It stays the quickest way to take edge-1 below 0.70.
- **R3-1, a plaintext internal hop for our own proxies** (3–6), stays with the owner and is not proposed.

**Do not count twice:**
- Rows 3 and 4 and the new contract tables are the same waiting.
- Row 15 and row 18 share frames with row 2. Rows 5, 11 and 18 share the proxies' scheduler time.
- Rows 9, 13 and 19 all free edge-2, where the first gains make the rest smaller.

## What delivered less than promised, and what to drop

| Item | Promised | What happened | Now |
|---|---|---|---|
| Idle balancing, NUMA balancing off (R2-2, R2-3) | 3.5–5; 3–4 | no saving shown on edge-4 | **drop**; being undone |
| Performance governor on edge-1 | – | waits and CPU both worse | **drop** |
| R2-13: planning fix of the probe claim | up to 1.0 | live; the statement costs as much as before | redo as N5c |
| R2-17: the proxies' client list by known ids | 0.5–0.9 on edge-2 | live; 9% fewer pages, no less CPU | find who asks for the long list |
| R2-11: dropped `expire` events | 0.9–1.8 | aimed at a key with 5% of the events | replaced by N3 |
| R2-1: the 30 s packet allowance | 4.5–7 | about half (round 3) | closed |
| R3-17: the probes' DNS queries | 0.35–0.55 | dropped for reasons outside CPU | **drop** |
| R3-18: Redis's socket check window | 0.2–0.4 | re-sized at 0.05 | **drop** |

**Checked this round and worth nothing:** longer holds for idle devices (they cost more than a rebuild); JIT and parallel
queries (at most 0.5–1); the api's 401s; gossip and mcp; dead rows of the task table, which are gone since round 2; larger
readers on the exchange.

## The owner's decisions

Each is one question. The recommended answer is in brackets.

1. May we build the three direct hand-offs in connect, one at a time, each on one block first? (Yes. First a counter that
   shows how often they would apply.)
2. May we try a small separate database pool for contract writes, for one day with automatic undo? (Yes, after the ping
   spread has run for a day.)
3. May connect processes ping each other every 14 s instead of 10 s? (Yes.)
4. May idle hosted devices check their exits once a minute? (Not yet. First measure the ping spread.)
5. May provider locations be published once a minute instead of every 22 s? (Yes.)
6. May we put edge-1's processor setting back to normal? (Yes. The trial made it worse.)
7. May we turn on PostgreSQL's planning counters for one hour? (Yes. It settles N5a and N5c.)

Still open from round 3: interrupt moderation on one edge's network ports, two processors on one proxy block, liveness kept
10 s, the larger conntrack table.

## What part 1 did not check

- **No profile of the proxies, gossip or mcp.** Their builds have no profile endpoint. The nightly brings one for the
  proxies.
- **No profile of the busy connect block on edge-7.** That host stayed at 77–86% busy from 17:08 to 17:31Z, and this study
  takes no profile above 80%. So the cost of one forwarded frame, hop by hop (row 2), stays inferred. Part 2 tries again.
- **edge-2 has no profile.** It ran at 0.84 of its CPUs, above this study's limit of 0.80 for a capture. So planning, lock
  spinning, commits and PgBouncer's own share are not measured.
- **One database sample per round,** at different hours: now a busy hour, round 2 an evening.
- **The services edges' own work** (12 cores: metrics stack, containers, units, kernel) was not split.
- **Why edge-1 is dearer per unit** than its twins.
- **Who** sends the double closes, the 30.7k text scripts a second to Redis, and the long client lists.
- Nothing proposed here was built or benchmarked.

## Part 2, after the nightly

- When every service has run on the nightly for at least 3 h: the same tables, at equal process age.
- What rows 1, 4, 5, 8 and 22 to 25 delivered. Expected: the api about −10 cores, connect −3.5 to −7, the edge
  proxies about −4, the taskworker about −0.6.
- The first profile of an edge proxy.
- The two connect profiles of edge-7 that part 1 is missing.
- The new ranking.

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
