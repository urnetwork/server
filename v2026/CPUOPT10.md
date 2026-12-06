# CPUOPT10: where Main's CPU goes after the 2026-12-03 update, and what could be saved

Measured on Main on 2026-12-03, after the update to 2026.12.3-1115054630 (18:46Z to 19:01Z). The recordings and the database snapshots are from 20:00Z to 21:20Z. The load tables also use the hours before the update. Nothing was changed on Main to make this report: profiles, Mimir, Loki and read-only SQL only. The code is server 50d2157cd, connect 40c26674, sdk 6d43bdc9.

## The short version

- **The update changed CPU very little.** Main used 322 cores before it and 330 after. The two windows are different hours, so a small difference is not a change. No section found a service that clearly became more expensive per unit of work.
- **There is no big, cheap win left.** The largest single idea (one link for each pair of connect processes) saves 7–10 cores but is a large, risky redesign. The rest are many small, safe savings.
- **Code changes that need no owner decision: about 16–27 cores** (5–8% of the fleet) for items 2 to 11 in the list below, and about 7–10 more for the smaller items 12 to 20. Nearly all of this is inferred from models and profiles. Only the typed records (1.2–1.4) is measured.
- **The best next things to build**, all safe: one notice per client removal (3.7–5.7), origin notices only to the processes that wait (2.6–3.7, already built), a flat search index (1.8–2.3, and 150–190 GB less memory), cheaper IP clustering in the proxy (1.2–2.2), a fresh compiler profile for connect (0.8–2.7).
- **Settings to try, owner's choice:** fewer api processes (1.5–2.0), fewer and larger proxy processes on the edges (1.6–2.4), a trial with NUMA balancing off (2.5–3 for all services), the idle balancing trial (1–4).
- **New since the last reports:** the database re-reads millions of balances that ended long ago in every run of the balance check, which takes 14–44 minutes, and finds nothing (0.99 backends); checking only the recent ones would save 0.7–0.9. Two new costs since December 1 (building the day-bound SQL text, encoding provider scores) and several small items are in the sections.

**A core** is one CPU core, busy all the time. "Inferred" means the saving comes from a model or a share of a profile. "Measured" means a counter or a profile shows the cost directly. Where a line says "owner", nobody should build it without the owner's answer.

## Before and after the update

| | Before: 16:00–18:40Z (old builds) | After: 19:15–20:00Z (new builds) |
|---|---|---|
| **All hosts, busy cores** | **322.0** | **329.5** |
| connect | 129.9 | 128.8 |
| proxy | 60.4 | 59.8 |
| api | 20.4 | 20.1 |
| taskworker | 11.0 | 10.6 |
| mcp, gossip | 0.5, 0.9 | 0.5, 0.5 |
| edge-2 (PostgreSQL and PgBouncer) | 49.4 | 56.7 (53.8 at 19:40–20:50Z) |
| edge-5, edge-6 (Redis, MinIO) | 16.1, 20.5 | 17.5, 21.5 |

- The api averaged 20.5 cores and the taskworker 10.9 over the six hours to 21:00Z. A service's line for one window is not a saving or a loss.
- The database host varies by hour. At 1.23 cores per thousand transactions a second it is where it was on 12-01 evening and after the 12-01 fix (2.5 at the worst hour before it).
- The api's cost per request did not change today: 2.95 thousandths of a core before and after. It was 2.70 on 11-23.

## Where the CPU goes

| Part | Cores | Largest pieces |
|---|---|---|
| connect and its lb_alt front (25 processes) | 126.4 | sockets and the kernel 32; the Go scheduler 26.5 plus 10 in `select`; serving clients 22; exchange links 21 |
| proxy (70 processes) | 58.0 | edges 43.4, the two proxy hosts 14.6; scheduler 12.1; send loops 7.5; transports 5.5; IP clustering 3.5 |
| PostgreSQL host (edge-2) | 53.8 | 38 backends at work, PgBouncer 7–8 (11-23), disk and WAL the rest |
| Redis (48 nodes) | 29.0 | half of it moving bytes; 77 thousand of the 147 thousand pushes a second come from client removals |
| api (25 processes) | 18.5 | contract creation 2.7, client-key checks and JWT, GC 1.65, network interrupts 2.1 |
| taskworker (10 processes) | 10.3 | probes about 6, GC 0.8, score export about 1.1 |
| MinIO | 1.0–1.3 (3–5 today, a one-time file move) | |
| kernel network work (softirq), ten hosts | 41.9 | follows the number of packets; nothing to cut but packets |
| mcp, gossip | 0.5, 0.45 | mcp: 83% of it is garbage collection of one index |

## All opportunities, ranked

This list joins the sections, so an item that appears in two of them counts once. "S / M / L" is effort (days, a week or two, a month or more).

| # | Change | Cores saved | Sure? | Effort, risk | Owner | Section |
|---|---|---|---|---|---|---|
| 1 | One shared link per pair of connect processes | 7–10 | inferred | L, high | **yes**, design first | connect 1 |
| 2 | Client removal: one notice instead of three, then only to the processes that need it | 3.7–5.7 (first step 2.1–3.3) | from counters | M, low–medium | no; step two needs a design | data 1, proxy 3 |
| 3 | Origin notices only to processes that wait (X1 Build B) | 2.6–3.7 | counters measured | S–M, built | to finish: the version guard's statement | data 2, api 3 |
| 4 | Remember that a stream's permission was withdrawn | 1.5–3.5 | inferred; count first | S, low–medium | no | data 3, connect 6 |
| 5 | Search index as flat arrays | 1.8–2.3, and 150–190 GB of memory | inferred | M, low | no | api 1 |
| 6 | Handle a forwarded frame at once when nothing else waits | 1.5–2.5 | inferred | M, medium | design | connect 2 |
| 7 | Cheaper IP clustering in the proxy, same result | 1.2–2.2 | inferred | M, low–medium | no | proxy 1 |
| 8 | A fresh compiler profile for connect | 0.8–2.7 | inferred, try on one block | S, low | no | connect 3 |
| 9 | Turn on the typed resident records and headers | 1.2–1.4 | **measured** | S, low | **when** | connect 4 |
| 10 | Fewer round trips when a contract closes | 1.0–1.5 in connect and 0.6–0.9 in PostgreSQL | inferred | M, medium | no | connect 5, data 7 |
| 11 | Window estimate: read the timing once | 0.8–1.9 | inferred | S–M, low–medium | no | proxy 4 |
| 12 | The contract lease read without its write | 0.7–1.2 | inferred | M, medium | no | data 5 |
| 13 | Balance check: stop re-reading old ended balances | 0.7–0.9 | inferred | S–M, low | no | data 9 |
| 14 | Remember checked client-key records | 0.6–1.0 | inferred; count hits first | S, low | no | api 4 |
| 15 | Build the day-bound SQL text once | 0.8–0.9 | measured share | S, low | no | api 5 |
| 16 | Small exact changes in connect, proxy, api and Redis | 0.9–1.3, 0.6–0.8, 0.5–0.65 and 0.3–0.4 | inferred | S each, low | no | connect 8, proxy 8, api 8, data 8 |
| 17 | One Redis command fewer in the resident heartbeat | 0.6–0.7, and about 0.35 in Redis | inferred | S, low | no | connect 7 |
| 18 | DNS-over-HTTPS connections through the certificate cache | 0.6–0.8 | inferred | M, low–medium | no | proxy 7 |
| 19 | Encode each provider's score once per export | 0.5–0.7 | measured counter | M, low–medium | no | api 6 |
| 20 | Script hashes instead of script text | 0.4–0.8 | inferred | M, low | no | data 6 |

**Settings to try (owner's choice; none is a code change):** fewer api processes, 25 to 15 (1.5–2.0); fewer and larger proxy processes on the edges (1.6–2.4); fewer processors for one edge block (a trial, 1–2.5); NUMA balancing off on the services edges (2.5–3 for all services, and 0.9–1.1 of it in the api and taskworker); idle balancing (1–4); the open PostgreSQL list (2.9–4.4, sizes from 11-23).

**Do not count twice:** items 2, 3 and 4 include the proxy, api and connect parts of their work; the NUMA settings are in proxy and api, not additive; items 10 and 6 of connect and the withdrawn-permission item overlap.

## What I did not check

- Evening peak hours, heap profiles, and the busy bot hours. Each service section says which moments were recorded.
- The sections were written from separate measurements and **have not been checked by a second person**. The figures in the tables come from them.
- The database statements are the 160 largest by time over one 11-minute window. Their per-statement WAL and lock waits are not here.
- No change here has been built for this report. Every estimate needs a benchmark or a trial before it is merged.

## connect and its lb_alt front: where the CPU goes now

**The short version.** connect uses 126 cores. Four things take most of it:
- talking to the kernel through sockets: 25% (32 cores);
- the Go scheduler, which pauses and wakes goroutines: 21% (26.5 cores), plus 8% in `select` statements;
- the goroutines that serve clients: 17.5% (22 cores);
- the exchange links that carry frames between connect processes: 17% (21 cores), about 27 with their part of the scheduler.

The timer problem on blocks g2 and g4 is gone: every block now spends 1.3–2.3% of its time on it, and before the fix g2 spent up to 13.8%. I found no big cheap win in the busiest code. The best changes are either a large redesign of the exchange links, or small and exact.

**Words.** A *frame* is one piece of client data. The *exchange* is the set of links between connect processes. *In-process* means a frame is handed over inside one process with no socket. A *resident* is the server's copy of a client. A *round trip* is one request to Redis or PostgreSQL and its answer. A *park* is a goroutine stopping to wait.

**How it was measured.**
- Ten CPU profiles of 30 s each, two per edge, one process at a time, 20:01–20:08Z on 2026-12-03. Each process used 4.8–9.2 cores; together 60 cores. They are the new builds.
- "Share" is the part of a process's samples that have the function anywhere in the call chain. "Cores" is the share times 126.4, the fleet total in Mimir (30 min up to 20:10Z).
- A range in brackets shows the lowest and highest of the ten processes.
- Load numbers are 10-minute averages to 20:10Z.
- This is one moment (266k clients connected). Evening peaks and heap profiles are not covered, so timer counts and who allocates memory are not re-measured.
- Mimir shows 25 connect processes: five blocks on each of five edges. The brief says 29. The five beta blocks serve 440–640 clients each and use 3.2 cores together.

| Load (Mimir) | Value |
|---|---|
| clients connected; residents | 266.6k; 474.8k |
| H1 messages; H1 writes; front requests (2xx) | 391k/s; 259k/s; 7.5k/s |
| TLS handshakes | 2,790/s; 62% reuse an old session, 1,069/s start from nothing |
| frames between processes over sockets | 522k/s each way, about 1.5 frames per socket call (800k calls/s) |
| frames handed over in-process | 730k/s, 58% of all frames |
| exchange links | 414k forward sockets and 21.7k transport sockets; 72k pings/s each way |
| goroutines; wake-ups | 16.1M; 4.65M/s (Go counts one in eight) |
| timer changes | 3.6M/s counted; the front and the H1 code count the same deadlines twice |
| Redis round trips; PostgreSQL checkouts | 121.7k/s; 14.3k/s |
| cost per unit | 0.47 thousandths of a core per client; 101 cores per million frames/s |

A hint about the update: the cost per million frames was 107 at 18:00Z with the old build and 101 at 20:10Z with the new one (−6%). The hours and the mix differ, so this is not proof.

| Where the CPU goes (share of 126.4) | Share | Cores |
|---|---|---|
| Go scheduler, outside goroutines (`findRunnable` is 18.8%) | 21.0% (17.5–22.4) | 26.5 |
| … looking for work on other processors (`stealWork`) | 6.4% | 8.1 |
| … checking timers (`timers.check`; the walk `adjust` is 1.7%) | 3.1% | 3.9 |
| … sleeping and waking threads (`futex`); waiting for sockets (epoll) | 3.6%; 2.9% | 4.6; 3.6 |
| all socket calls | 25.3% (24.1–27.6) | 32.0 |
| `select` statements (`selectgo`) | 8.4% | 10.6 |
| client goroutines: reader, writer, dispatcher | 17.5% (14.8–19.5) | 22.1 |
| exchange goroutines, both ends | 16.7% (15.4–17.8) | 21.1 |
| … reading and writing frames on the sockets | 13.8% | 17.5 |
| residents and forwards, with the Redis and database calls inside | 18.2% | 23.1 |
| TLS writing / reading (the front is 5.9 of the 7.2; socket calls inside) | 5.7% / 4.3% | 7.2 / 5.4 |
| TLS handshakes (all; 3.4 of it in the front) | 3.1% (2.3–4.4) | 3.9 |
| front HTTP, handshakes included | 5.1% (3.9–6.3) | 6.5 |
| Redis client | 9.4% (7.1–11.5) | 11.9 |
| PostgreSQL: pgx only / with our transaction code | 2.6% / 3.8% | 3.3 / 4.8 |
| QUIC; DNS translation | 3.2%; 0.8% | 4.0; 1.1 |
| garbage collection; memory allocation | 3.3%; 4.5% | 4.1; 5.6 |

(Rows overlap: a socket call inside TLS is in both rows.)

**Compared with CPUOPT7 (11-23), old value in brackets.**
- `findRunnable`: 18.8% (19.4–25.7%); each process 15.6–20.2%.
- Timer walks (`adjust`): 1.3–2.3% in all ten processes (g2 was 7.4–13.8%, others 2.1–2.3%). The DNS timer fix (connect 503586e7) worked.
- `selectgo`: 7.6–8.9% (same). Exchange goroutines: 15.4–17.8% (15–19%). Client workers: 15.5–19.8% (15.8–18.8%).
- TLS written 4.8–6.6%, read 3.7–4.8% (4.3–5.8, 3.9–4.7). Handshakes 2.3–4.4% (1.8–2.8%): inside one, X25519 is 25%, ML-KEM 22%, hashing 16%, ECDSA signing 6%, RSA 0.4%.
- Redis client 7.1–11.5% (6.5–8.2%; I count every Redis frame, the old table may not). Database 2.1–3.1% (2.6–3.3%). Front HTTP 3.9–6.3% (5.7–6.8%).

**Done, and seen to work:** the DNS timer fix, in-process delivery (58% of frames, and its pump is 2.2% of CPU), the batched announce work, the earlier pgx and quic-go timer fixes. **Still the same cost:** one socket per client pair, the scheduler's search for work, the contract-lease reads from Redis, the gob decode of the resident record.

**Who wakes up the most.** Go does not count parks per kind of goroutine. I used the share of samples inside `runtime.gopark`; it follows the number of parks. The scheduler cost is that share of 26.5 cores (an estimate: every park is counted as equal).

| Goroutine | Share of parks | Scheduler cost | Its own CPU |
|---|---|---|---|
| exchange, accepting side, forward reader | 11.5% | 3.1 cores | 7.2 |
| H1 reader (one per client) | 11.1% | 2.9 | 8.2 |
| exchange, dialing side | 9.8% | 2.6 | 11.0 |
| H1 writer | 5.9% | 1.6 | 11.5 |
| client loop in a resident (`Client.run`) | 4.4% | 1.2 | 4.6 |
| forward ingress shard (`runClientForwardIngress`) | 4.2% | 1.1 | 4.8 |
| H1 dispatcher | 4.0% | 1.1 | 2.4 |
| forward sequence, worker and reader, together | 9.3% | 2.5 | 7.8 |
| local pump; exchange transport links | 2.7%; 2.8% | 0.7; 0.7 | 1.3; 2.3 |

Together they are 66% of the parks. By my reading of the code, a frame that crosses two processes passes through about ten goroutines. The `select`s that cost most are the H1 writer's (1.7 cores, seven channels), the exchange writer's (1.1), `MultiRouteSelector`'s (0.7) and the local pump's (0.7).

**Answers to the questions.**
- (a) Frames between processes: about 27 cores (21 in exchange goroutines, about 6 scheduler). Of the frames sent by the dialing side, 19% stay on the same host (88k of 470k/s) and 81% go to another host. In-process frames (730k/s) cost about 2.8 cores in the local pump.
- (b) TLS in the front: 16.5 cores (write 7.2, read 5.4, handshakes 3.9). The encryption itself (AES-GCM) is 1.0; the rest is socket calls, copying and key exchange.
- (c) H1+ framing and upgrade: the H1 goroutines are 22 cores. Reading costs 6.7 and writing 8.0 of it, with TLS and socket calls inside. Our own framing code is 0.9, and starting a connection is 0.9.
- (d) See the table above.
- (e) Redis: 70–100 µs of CPU per round trip. Largest users (they overlap): contract-lease reads 2.8 cores (27.6k/s), resident lookup and heartbeat 2.3, stream authorization 2.2 (25–31k reads/s), pub/sub 2.6, sessions and revocation 1.7, pipelines 1.4.
- (f) PostgreSQL: 4.8 cores. Contract closes are the largest user: 3.0 cores, of which 1.9 are in pgx.
- (g) Timers: `timers.check` 3.9 cores (`adjust` 2.1), setting socket deadlines 1.2, starting and stopping other timers 0.7. The exchange read deadline is set most often (596k/s).
- (h) QUIC 4.0 cores, DNS translation 1.1, the DNS-carried link 0.4.
- (i) Prometheus counters 0.8, exchange counters 0.3, the timer census 0.3, reading the clock 1.9.
- (j) The message pool (take, return, copy) 1.8 cores at 1.23M takes/s.

## connect: opportunities

Ranked by cores at today's load. "Inferred" means a model; "measured" means a profile or counter shows the cost. Savings in the scheduler are always inferred.

| # | Item | Cores saved | Effort | Risk |
|---|---|---|---|---|
| 1 | One shared exchange link for each pair of processes | 7–10 inferred | L | high; owner and design needed |
| 2 | Handle a forwarded frame at once when nothing else is waiting | 1.5–2.5 inferred | M | medium; design needed |
| 3 | A fresh compiler profile (PGO) | 0.8–2.7 inferred | S | low |
| 4 | Turn on the typed records and headers | 1.2–1.4 measured | S | low; owner chooses when |
| 5 | Fewer round trips when a contract closes | 1.0–1.5 inferred | M | medium |
| 6 | Read a resident's stream permissions together | 0.9–1.4 inferred | M | low to medium |
| 7 | One Redis command fewer in the resident heartbeat | 0.6–0.7, and about 0.35 in Redis | S | low |
| 8 | Three small exact changes | 0.9–1.3 together | S each | low |

### 1. One shared exchange link per pair of processes (open since CPUOPT2; size updated)
- **What.** Today each client pair has its own socket: 435k of them (`connect/resident.go`, `ExchangeConnection`, `handleExchangeConnection`). One link for each pair of processes would be about 600.
- **Evidence.** Exchange goroutines cost 21.1 cores. Of that, 11.6 are socket calls: 800k a second at about 1.5 frames a call, 14.5 µs each. Pings are 72k/s each way. An average forward link carries 0.94 frames a second, so most links are almost idle.
- **Expected saving.** 7–10 cores: about 575k fewer calls (8.3 cores at 14.5 µs), plus 1–2 cores of pings, timers and goroutines, minus the cost of sorting frames and a lock. The 60–75% of calls removed is an estimate.
- **Risk and correctness.** High. Today a slow client blocks only its own socket; on a shared link it could delay others. The order of each client's frames, the generation check, the drop rules and the activity clock would all need proof. The detection limits must not move. **Needs the owner**, and a design.
- **Effort** L. **Verify** a test that one slow client never delays another, and the bound tests; frames per call, goroutines. **Earlier status** CPUOPT7 §10.6: sized, not proposed. The mover (code live, switched off) attacks the same cost.

### 2. Handle a forwarded frame at once when nothing else is waiting (new)
- **What.** A client's forwarded frame goes into a queue, and a worker (`runClientForwardIngress`, resident.go 4956) takes it out. The caller, `handleClientForward` (5303), runs on the client's own loop. When the queue is empty and the worker is idle, the frame could be handled right there. It may only do so if the contract permission is already cached and the forward already exists, so there is no Redis read and no waiting. Everything else goes to the worker as today.
- **Evidence.** The shard goroutines use 3.8% (4.8 cores) and make 4.2% of the parks; the call itself is 0.75%. About 400k frames a second pass here.
- **Expected saving.** 1.5–2.5 cores: one channel send, one `select`, one wake-up and one scheduling turn fewer, for the 60–80% of frames that find the queue empty (my assumption).
- **Risk and correctness.** Medium. Frames to one destination must stay in order: allowed only if the queue is empty *and* the worker is not working on that shard. Refusals, drops, admission and cancellation must be the same. The quick path must never read Redis or block.
- **Effort** M. **Verify** a fixed test of order (frames sent while the worker is slow), the drop count with a full queue, a permission that expires at that instant; watch `forward_dropped_messages`. **Earlier status** an older idea, never built (CPUOPT3 A§6.10e).

### 3. A fresh compiler profile (PGO) (open since LBALTOPT1 Appendix C; never sized)
- **What.** The Go compiler reads `cli/connect/default.pgo` to decide which calls to inline (copy into the caller). That file is from 2024-04-04, made on a Mac with the race detector on, from a test of an old module. None of today's functions are in it: its names begin with `bringyour.com`. No other service has such a file.
- **Evidence.** `go tool pprof -top cli/connect/default.pgo` shows 25% in the race detector and 23% in a macOS wait. Zero names match today's packages.
- **Expected saving.** PGO can speed up our Go code and the standard library, about a third of connect (system calls and the Go runtime are 69%). Go's documentation reports 2–14% for whole programs; I use 2–7% of that third: 0.6–2.1% of connect, **0.8–2.7 cores**. Not measured: try it on one block.
- **Risk and correctness.** Low. Only the compiler changes; the program behaves the same. A profile gets old, so refresh it after big changes. The build takes longer.
- **Effort** S: merge the ten profiles, commit the file, and consider it for the other services. **Verify** one block against its neighbours in the same hours: cores per client and per frame. The normal tests run unchanged. **Earlier status** open.

### 4. Turn on the typed resident records and headers (open since CPUOPT7 C2; measured today)
- **What.** The new compact formats replace `gob` in two records (`model/network_client_resident_codec.go`, `connect/exchange_header_codec.go`). Every process can read both formats already. The two switches that start *writing* them are off, and the configuration repository has no file that turns them on.
- **Evidence.** `gob` is 1.12% = 1.42 cores: reading a resident record 0.98, reading a header 0.30, writing 0.12.
- **Expected saving.** 1.2–1.4 cores, once both switches are on and no old process reads the old format.
- **Risk and correctness.** Low: the same answers. The safe order is in CPUOPT7 §12.5 (readers first) and §12.6 (how far back a rollback may go). **The owner chooses** when.
- **Effort** S, a configuration change. **Verify** `urnetwork_connect_exchange_header_decodes_total` by format, and the `gob` share in the next profile. **Earlier status** open since 11-23.

### 5. Fewer round trips when a contract closes (open since CPUOPT7 D4)
- **What.** Closing a contract (`controller.CloseContract`, 2.4% of connect) sends its SQL statements one by one inside a transaction (`model/contract_close_report.go`, `model/subscription_model.go`). Statements that do not need each other's answer could go together in one batch, inside the same transaction.
- **Evidence.** CloseContract is 3.0 cores, 1.9 of them in pgx. CPUOPT7 counted 11 statements per close and 1.7k closes a second. I did not count either again. So most of this CPU is round trips.
- **Expected saving.** 1.0–1.5 cores in connect if a third to a half of the statements are batched, and 0.6–0.9 in PostgreSQL (CPUOPT7's estimate). Inferred.
- **Risk and correctness.** Medium. The transaction, its lock order and the checks on each answer must stay exactly the same; a statement that needs an earlier answer stays alone.
- **Effort** M. **Verify** a test that counts the statements of a close, PgBouncer's statistics, and close times. **Earlier status** open.

### 6. Read a resident's stream permissions together (new)
- **What.** Every 30 s each resident renews each of its streams' permissions with one Redis read (`AuthorizeStream`, `model/stream_authorization_model.go`, called from `connect/stream_authorization.go`). Those reads start on one shared 100 ms timer. Streams due in the same tick could be sent in one pipeline per Redis node.
- **Evidence.** `AuthorizeStream` is 1.75% (2.2 cores), in `runStreamAuthorizations` (2.05%, 2.6 cores). That is about 25–31k reads a second; the Redis exporter shows 34.9k `MGET` a second from all services. In one process that is 1.2k a second: 120 in a tick, 2–3 on each Redis node.
- **Expected saving.** 0.9–1.4 cores (about 60% fewer round trips). Inferred.
- **Risk and correctness.** Low to medium. The reads start on the same tick, so no permission is renewed later. The 2 s limit, the errors for one stream, and the path for ended streams must stay the same. Write down the order.
- **Effort** M. **Verify** a fixed-clock test that each stream's permission is sent on the same tick, and a test where one read in the group fails; watch the Redis pool hits. **Earlier status** new.

### 7. One Redis command fewer in the resident heartbeat (open since CPUOPT4 / CPUOPT7 R4)
- **What.** `GetResidentForClient` (network_client_resident_model.go 54) does GET, then EXPIRE: two round trips. `GETEX` does both in one command (Redis 6.2 or later; the running version was not checked). Only the heartbeat needs it, every 75 s for each resident; forward lookups pass no expiry.
- **Evidence.** The heartbeat is 1.36 cores for about 6.3k a second (474.8k residents every 75 s): 215 µs each, 107 µs per round trip.
- **Expected saving.** 0.6–0.7 cores in connect and one Redis command per heartbeat (CPUOPT7 put Redis at 0.35; not re-measured).
- **Risk and correctness.** Low: the same value and expiry. One detail: today a record that cannot be decoded gets no EXPIRE; keep that by treating it as missing, with a test.
- **Effort** S. **Verify** a test with a present, a missing and an unreadable record (same value, same expiry), and the rates of `getex` and `expire` in the Redis exporter. **Earlier status** open since CPUOPT4.

### 8. Three small exact changes
- **Set the exchange read deadline only when a read can wait** (new form of CPUOPT3 A§6.10b; 0.2–0.4 cores). It is set for every frame (596k/s, 1.4 µs each), yet about 35% of frames are already in the read buffer, and those cannot wait. Set it at the first socket read of a frame, in the counting reader. Every read that can wait still gets its full time. Test: a frame that comes in two pieces keeps one time budget, and a buffered frame does not change the next one's.
- **A bigger cache for checked tokens** (CPUOPT6-C§8; 0.4–0.6 cores). Checking a token costs 0.69 cores in total. The cache holds 65,536 tokens per process and answered 24% of checks on 11-15. A bigger cache costs memory: about 5 GB over all processes at 256k entries. The owner decides.
- **Switch off the timer counters** (0.3 cores). They found the DNS timer; the question is answered. The setting exists (`TimerCensusSettings`). It is a measurement, so it changes no behaviour.

## connect: checked and not worth it

- **Faster sockets between blocks on the same host.** Only 19% of dialing-side frames stay on one host, so at most about 1 core. Unix sockets were declined in CPUOPT3.
- **The scheduler's search for work (23.8 cores).** Most of it is idle processors stealing work: each process has 20 but uses 5–9. Some of them sleep 3 µs before each try (2.2 cores, all in `runqgrab`). The only lever is fewer processors, and the owner keeps 20 (R17). Nothing new to reopen it.
- **Encryption and certificates.** AES-GCM is 1.0 core, done in hardware. The certificate signature is ECDSA (RSA is 0.4% of handshake time). Dropping ML-KEM is declined. Resuming more handshakes would save little, because the key exchange is done in both cases.
- **The Redis client's socket check** (0.4–0.5 cores, `checkSyscallConn`). It is already skipped for connections used within a second (R19). The rest is idle connections, and I see no safe cut.
- **Counters, message pool, garbage collection, allocation.** 0.8, 1.8, 4.1 and 5.6 cores, each spread over many places. Earlier studies found no lever, and nothing new showed up.
- **Announce loop and permission checks** (2.6 and 1.1 cores). Already batched; the rest is steady work for each connection.
- **Redis pub/sub** (2.6 cores). Fewer events are the lever (X1 Build B, CPUOPT7 R2), not faster code in connect.

## proxy: where the CPU goes now

**The short version.** The 70 proxy processes use 58 cores. The old problem, garbage collection (GC, Go cleaning up unused memory), is solved: it took 29 cores on 11-23 and takes 2.5 now. What is left:
- **Waiting and waking.** The Go scheduler, which pauses and wakes goroutines, is 24% of an edge process and 10–11% on crisp and fireside.
- **Moving the packets.** Send loops, receive loops, transports, the TCP stack and the relays make up most of the rest.
- **Three jobs that do the same work again and again.** The window estimate (2.9 cores), the IP clustering (3.5) and the removal notices (1.9). All three can be cut without changing any answer.
- **A fixed price per process on the edges.** Each of the 50 edge processes costs about 0.10–0.13 cores even when it does nothing.

**Words.** A *device* is one customer's hosted proxy. A *window client* is one connection from a device to one exit. A *candidate* is a window client being tried. *Crisp* and *fireside* are the old proxy hosts (Ryzen machines); the *edges* are the five services hosts (slower cores, each shared with connect and api). *sysmon* is a thread that the Go runtime runs in every process to watch the others. *NUMA* means memory is split between the CPU sockets of one machine. *Own CPU* means samples with the kernel's interrupt work and the recorder's own cost left out (11–14% of the samples on the edges, 6–9% on crisp and fireside).

**How it was measured.** All evidence is read-only.
- Twelve recordings of one process each, 30 s at 99 Hz, 20:37–21:05Z on 12-03, build 2026.12.3-1115054630: crisp g1, g4, g8; fireside g2, g5, g9; edge-0 g7; edge-1 g2; edge-3 g1 and g5; edge-4 g3; edge-7 g4. Each process used 0.68–1.11 cores. One 20 s recording covers the whole fireside host.
- Mimir, 30 min to 21:06Z: the cores, the Go memory figures and the load. History from 11-22 to now.
- "Cores" below are the share of own CPU times Mimir's cores: edges 43.4, crisp 7.38, fireside 7.22. A range in brackets is the lowest and highest of the twelve processes.
- The perf recorder took slightly more samples than 99 a second of CPU time: 4–21% more. Shares are safer than absolute counts.
- This is one evening hour. Peak hours, memory profiles and the busy bot hours are not covered.

| Where | Cores | Processes | Live devices | Window clients | Flows/s | User data MB/s |
|---|---|---|---|---|---|---|
| edge-0, 1, 3, 4, 7 | 43.4 (8.2–9.4 each) | 50 | 19.6k | 46.0k | 1,195 | 41.0 |
| crisp | 7.4 | 10 | 20.0k | 49.8k | 635 | 8.8 |
| fireside | 7.2 | 10 | 18.8k | 46.9k | 615 | 6.7 |
| all | 58.0 | 70 | 58.4k | 142.8k | 2,445 | 56.5 |

Also: 20.9k sessions, 673 WireGuard sessions, 334 candidates a second, 632 contracts created a second. Per device, the edges cost six times what crisp costs. Per MB/s of user data they cost about the same (edges 0.93–1.19 cores per MB/s, crisp 0.84, fireside 1.08). The edge processes have few devices that each move a lot of data, and their cores are slower.

| Share of own CPU | Edges | crisp | fireside | Cores, all 70 |
|---|---|---|---|---|
| Go scheduler, outside goroutines | 24.3% | 10.8% | 10.1% | **12.1** |
| … sysmon | 7.4% | 1.6% | 1.8% | 3.5 |
| … threads sleeping and waking (futex) | 7.9% | 2.0% | 1.6% | 3.7 |
| … waiting for sockets (epoll); timers; looking for work | 3.9; 1.7; 3.1% | 1.8; 3.6; 2.0% | 1.9; 3.5; 1.9% | 2.0; 1.3; 1.6 |
| send loops | 13.4% | 12.1% | 10.6% | **7.5** (10.5–15.4%) |
| … the window estimate inside them | 5.5% | 3.5% | 3.2% | 2.9 |
| transports (H1), read and write loops | 9.5% | 9.8% | 8.8% | 5.5 |
| TLS, all (overlaps the row above) | 9.4% | 13.0% | 11.3% | 5.8 |
| IP clustering (`IpAssoc`) | 6.5% | 4.2% | 4.5% | **3.5** (3.9–9.3%) |
| receive loops; client loops | 6.1%; 4.5% | 6.2%; 4.6% | 5.5%; 4.2% | 3.5; 2.6 |
| TCP stack (gVisor); SOCKS and HTTP relay | 6.2%; 4.4% | 4.8%; 2.7% | 4.0%; 2.0% | 3.3; 2.3 |
| device packet loops | 4.9% | 4.3% | 4.1% | 2.8 |
| removal notices from Redis | 3.9% | 1.4% | 1.6% | **1.9** |
| contract control, in process (`ConnectControl`) | 2.4% | 5.9% | 5.3% | 1.9 |
| other Redis; PostgreSQL client | 1.9%; 1.0% | 3.6%; 2.6% | 3.4%; 2.6% | 1.3; 0.8 |
| dials to the platform with TLS | 1.4% | 3.7% | 3.0% | 1.1 |
| net/http TLS dials | 1.7% | 2.7% | 2.3% | 1.1 |
| `detectBlackhole`; flow reaper | 1.3%; 0.6% | 2.5%; 0.8% | 2.5%; 0.9% | 1.0; 0.4 |
| `FindProviders2` | 1.1% | 2.6% | 1.9% | 0.8 |
| GC, by the Go runtime's own counter | 2.6–3.3% | 8.2% | 9.6% | 2.5 |
| allocation; page faults (edges only) | 5.1%; 3.6% | 5.6%; 0.2% | 5.5%; 0.1% | 3.0; 1.6 |

(Rows overlap: for example the window estimate sits inside the send loops.)

**What changed since CPUOPT7 (11-22 and 11-23).**

| | 11-23 08Z, crisp and fireside | 12-03 21Z, all 70 |
|---|---|---|
| proxy cores | 45.4 | 58.0 |
| GC cores (the runtime's counter) | 29.2 (64%) | 2.5 (4.4%) |
| collections a minute per process | 4.5–7.0 (11-22: 7.1–10.6) | 1.16 crisp, 1.35 fireside, 0.83 edges |
| MB allocated a second per process | 45–55 (11-22: 71–85) | 50 crisp, 48 fireside, 12 edges |

- **Why GC fell.** Two steps in Mimir: 22 cores on 11-30 at 21Z, 4.8 on 12-01 at 03Z, 2.4 from 12-02 at 15Z. The memory limits went up on 12-01 and much of the load moved to the edges from 11-30, where a process may use 24 GiB. I cannot separate the two. fireside peaked at 18 GC cores (78% of its CPU) on 11-30 at 16Z.
- **The other work per unit is unchanged.** On crisp, all work except GC was 0.75 cores per MB/s on 11-23 and is 0.77 now; 0.143 and 0.136 thousandths of a core per window client.
- **Fixes that are visible.** Donor scan: 0.02 cores (4–14% of a process before P1). Contract stats: 0.6–1.3% of a process, 0.5 cores; the sdk tracker alone was 2.7–4.4% on 11-22 and is 0.3 cores now. Score page decoding: 0.10 cores (1.5–1.8% of a process on 11-22, before the typed pages). Sending a header: 0.06 cores of allocation (1.2% before P3). FindProviders2: 1.1–2.6% (2.5–4.0%).
- **Fixes that made other costs small.** The network-quality list is 0.2–0.5% (1.0–2.9%), and the TLS read buffer allocation is 0.1–0.3% (1.7–2.0%). Both were dear only because GC multiplied them.
- **crisp and fireside are not GC-bound now.** crisp holds 8.7 GB of its 9.4 GB limit and fireside 7.3 GB of 7.3 GB, but both collect about once a minute.
- **The edges are dearer than planned.** UNIFYPROXY.md (§3.4) expected 0.25 cores per process, 0.4 at peak. The middle edge process uses 0.85 (0.64–1.36).

**The whole fireside host** (42% busy by the host's own count): about 74% of all samples are the proxies, 8% network card and packet work outside them, 4% other interrupts, 5% other programs (the Grafana stack and logging), 6% idle. The Realtek network card's driver alone is 5% of the samples. Its power fix (xops f5742fd) was still not applied on 12-03 per the INVENTORY; I did not look at the host.

**The price of replacing window clients** (INVENTORY open item, "never investigated"). All candidate work (generating, dialing, TLS, adding, removing) is 3.9 cores, and the contract control calls add up to 1.9 (mostly caused by new clients; I count all of it, so this is an upper bound). That is at most 17 ms of CPU per candidate at 334 a second. 34% of the candidates are thrown away: 73/s fail their first ping, 41/s come too late because the window is full. At the average price that is up to 1.9 cores. Cutting it means trying fewer candidates at once, which changes how fast windows fill: **owner**.

## proxy: opportunities

Ranked by expected cores. Items 1, 3, 4, 7 and 8 change no answer; together 4.4–7.6 cores. Items 2, 5 and 6 need the owner, and 2 and 5 overlap. "Inferred" means a model or a share of a share.

| # | Item | Cores saved | Effort | Risk |
|---|---|---|---|---|
| 1 | Cheaper IP clustering, same result | 1.2–2.2 inferred | M | low–medium |
| 2 | Fewer, larger proxy processes on the edges (owner) | 1.6–2.4 inferred | M | owner |
| 3 | One removal notice, or only the notices a process needs | 1.2–1.9, plus Redis and connect | M | low–medium |
| 4 | Read the timing once per window estimate, one estimate per turn | 0.8–1.9 | S–M | low to medium |
| 5 | Trial: fewer processors for one edge block (owner) | 1–2.5 inferred | S | owner |
| 6 | NUMA balancing off on the services edges (owner) | 0.8 here, 2.5–3 for all services | S | owner |
| 7 | DoH TLS dials through the verified-certificate cache | 0.6–0.8 | M | low–medium |
| 8 | Small exact changes | 0.6–0.8 | S each | low |

### 1. Cheaper IP clustering, same result (new)
- **What.** Each active device runs a clustering pass at most once a second (`connect/ip_assoc.go`, `updateClusters` 528, `coalesceIpAssocPairs` 694, `splitIpAssocCluster` 1079). It groups exit addresses that are used together, and new flows use the groups to stay on one exit. Every pass re-reads all eight 5-minute blocks, re-sorts every pair and re-splits every group. Two exact shortcuts:
  - keep the old blocks' pairs already summed and sorted. A block never changes after its 5 minutes end, so only the newest block needs sorting, and a linear merge adds the rest;
  - keep the split result of a group whose members, counts and links did not change since the last pass. `addActivity` knows which addresses changed.
- **Evidence.** 3.5 cores, 3.9–9.3% of each process: splitting 1.5, sorting 1.1, reading the pairs under the lock 0.5. Edges 6.5%, crisp 4.2%, fireside 4.5%. It was 1.7–2.7% on 11-23.
- **Expected saving.** 60–75% of the sort and read part (0.9–1.2) plus 25–65% of the split part (0.4–1.0): 1.2–2.2. Inferred. I did not measure how many blocks a typical device fills; devices that live less than 40 minutes have fewer.
- **Risk and correctness.** Low to medium. The result must be the same bits: the order of addresses, the first-lowest choice in a tie, and the version number that readers compare. The sorted list is unique after summing, so sorting in pieces gives the same list. A block rotation, a shed under memory pressure and a late-learned name must each drop the cached parts. No timing moves: still at most one pass a second.
- **Effort** M. **Verify** a seeded test that compares the old and the new pass on many generated histories (rotations, name merges, ties) and fails on any difference; a benchmark at 8 blocks of 16,384 pairs. Watch the share of `IpAssoc` in a recording, and the proxy allocation. **Earlier status** CPUOPT7 measured it and proposed nothing.
- A bigger idea, **needs the owner**: run the pass only when a flow asks for a group. It would save most of the 3.5 cores, but an answer could be older or a flow could wait for a pass.

### 2. Fewer, larger proxy processes on the edges (open; a decision is already planned)
- **What.** Each edge runs ten proxy processes of 0.85 cores. Five processes of twice the size would do the same work with half the fixed cost. UNIFYPROXY.md says to keep ten while crisp and fireside still run the proxy and to look again after they retire. The 24 GiB limit leaves room: an edge process holds 2.4 GB now.
- **Evidence.** A fit of 710 half-hour windows over three days gives host cores = 1.1 + 0.058 × MB/s + 0.018 × flows/s + 0.0017 × devices (R² 0.94). Fits on flows or devices alone give 1.0–1.3. So 1.0–1.3 cores per host, 0.10–0.13 per process, does not depend on the load. The poorest fit, on MB/s alone, gives 2.3. Directly seen inside the fixed part: sysmon 0.064 cores per edge process (Go's own source: it sleeps 20 µs at a time while a processor is busy) and the removal notices 0.034.
- **Expected saving.** 25 fewer processes × 0.10–0.13 = 2.5–3.3 cores, minus the notices' part (0.9, item 3): **1.6–2.4**. Some of the wake-up cost (futex, epoll and stealing work are 6.5 cores on the edges) should fall too, but I did not count it. Inferred.
- **Risk and correctness.** **Needs the owner:** it changes which block serves a new client and how many clients one restart touches. Existing WireGuard clients are stored by host and block. The device limits per process must be re-checked.
- **Effort** M. **Verify** one edge at five blocks against the other four for a day: cores per MB/s and per flow, setup times, refusals, memory. **Earlier status** "fewer processes" was declined in CPUOPT5 §4.1 because of memory, on the old full hosts. The edges have the memory.

### 3. One removal notice, or only the notices a process needs (open since CPUOPT7 R2; size grown)
- **What.** When a client is removed, the api writes a flag with a lifetime (`SetClientsRemoved`, `model/client_close_model.go:103`). Redis turns that into three notices: set, expire and, two hours later, expired. Every proxy process listens to all of them (`proxy/proxy_client_removed.go:80`) but acts only on "set", and only for the few clients it holds.
  - Cheaper form (R2): publish one explicit notice per removal and ignore the flag's own notices. This removes two thirds.
  - Better form: a proxy process subscribes to one channel per client it holds (52 device builds a second over the whole fleet) instead of all clients. Both keep the flag and the checks on subscribe, on reconnect and after a device is installed.
- **Evidence.** Measured: each proxy process reads 402 "expire" notices a second and drops them; connect acts on 395 "set" notices a second per process. "Expired" adds about the same (inferred). So about 1,190 a second per process and 83k a second for the 70 proxies, to close 3.7 devices a second. It costs 1.9 proxy cores: 0.034 per edge process and 0.011 on crisp and fireside, for the same notices. On 11-23, 40 processes listened; now 95 do.
- **Expected saving.** Cheaper form: 1.2–1.3 proxy cores. Better form: 1.7–1.9. The pushes that Redis sends fall by 55–83k a second for the proxies. CPUOPT7's fit (33k pushes = 0.6–0.9 cores) would give 1.0–2.0 Redis host cores, plus a part of connect's 2.6 pub/sub cores. Inferred, not re-measured.
- **Risk and correctness.** Low to medium. A removal must still reach every process that holds the client; today nothing is lost because the flag is read when a device is installed and after every reconnect. Keep those. The order must stay: subscribe, then read the flag, then act. A slot move must re-subscribe (the shard helper in `redis_shard_subscription.go` does that for contract notices). No detection time moves.
- **Effort** M. **Verify** a test where a removal lands between subscribe and install, one where the connection drops, one for a slot move; the count of `client_removed_device_closes` stays the same; notices per process fall to about 0. **Earlier status** open since 11-23.

### 4. Read the timing once per window estimate, one estimate per turn (new)
- **What.** The send loop asks for the window estimate twice in each turn, with the same time (`transfer.go` 10686 and 10726; a third call at 10691 is rare). Inside one estimate the code scans the round-trip samples three times at the same time: `receiverWindowTiming` (14140) and twice in `deliveredBytesSampleIntervalAt` (14176, 14237). The scan (`transfer_rtt.go:446`) goes over up to 128 samples and divides for each one (`% len(self.window)`, line 452).
  - Do one scan per estimate and pass the answer along.
  - Step around the ring in two plain loops instead of dividing (the order stays the same).
  - Give the second call the first call's result.
- **Evidence.** The estimate is 2.9 cores: 5.5% of an edge process, 3.2–3.5% on crisp and fireside. The scan is 1.2 of that and measuring the shared rate 0.7. All but 0.1 core of it comes from the two calls in the send loop.
- **Expected saving.** One scan per estimate and no division: 0.8–0.95 cores. With one estimate per turn as well: 1.6–1.9. Range 0.8–1.9.
- **Risk and correctness.** The first two steps are low risk: same time, same samples, one answer instead of three equal ones (today two of them could differ by a reply that arrives in between). The last step is medium: an estimate also teaches state (learned window size, path latency, pacing hold), so a test must prove that a second call at the same time changes nothing. If it does, keep the second call. No window, limit or timer value moves.
- **Effort** S for the first two, M for the third. **Verify** a seeded test that runs the old and the new estimate on the same states and compares every field of `SendWindowEstimate`; a test that calls the estimate twice at one time and compares the state after each. Watch `sendWindowEstimate` in a recording and the send throughput. **Earlier status** new.

### 5. Trial: fewer processors for one edge block (new evidence on an idea declined for the old hosts)
- **What.** Each proxy process has GOMAXPROCS 4 (four processors) and uses 0.85. Run one edge block with 2, through the per-block `cores` override and an auto-revert watcher.
- **Evidence.** On the edges the Go scheduler is 24% of own CPU against 10–11% on crisp and fireside, which run the same setting. Threads sleeping and waking cost 3.4 cores there, looking for work 1.3, epoll 1.7. The kernel's load balancing is 2.5 cores on the edges, inside sysmon (1.1), thread sleeps (1.0) and epoll (0.4); crisp and fireside have 0.05. A goroutine wake-up costs 15 µs of scheduler time on an edge and 2.3 µs on crisp (sysmon included; about 137k wakes a second per edge host and 343k on crisp, from the counter that Go keeps for one wake in eight).
- **Expected saving.** 15–30% fewer thread wake-ups: 1–2.5 cores. Inferred; only a trial can tell.
- **Risk and correctness.** **Needs the owner.** Bursts and a GC cycle have fewer processors, so packet delay could rise. The trial must watch first-byte and setup times, not only cores.
- **Effort** S. **Verify** one block against its nine neighbours for a day: cores per MB/s, setup p50/p90/p99, queueing delay from `go_sched_latencies_seconds`. Revert on any loss. **Earlier status** GOMAXPROCS 3 was declined in CPUOPT5 and 6 because the hosts were full; the edges are not. If item 2 is done, judge this again.

### 6. NUMA balancing off on the services edges (open; done on other hosts)
- **What.** The kernel moves memory between CPU sockets by itself (`kernel.numa_balancing=1`) and makes page faults to watch who uses it. It is off on edge-2, edge-5 and edge-6 (xops playbooks, CPUOPT5 and 6; I did not look at the hosts). It is on for the five services edges: the recordings show its page faults.
- **Evidence.** In edge processes 1.8% of own CPU is this work: 0.8 cores (0.97–2.65% of a process in hint faults). All page faults are 3.6% on the edges and 0.1–0.2% on crisp and fireside. Over the whole host (recordings of edge-0 and edge-4) it is 1.2–1.3% of all non-idle samples, about 0.5–0.65 cores per edge and **2.5–3 cores over the five edges** for all services.
- **Expected saving.** 0.8 cores in the proxy, up to 2.5–3 in all. Measured share; the saving assumes that all of it goes away.
- **Risk and correctness.** **Needs the owner.** No answer changes. The risk is slower memory for programs that stay on the far socket. On edge-6 the switch cut slow Redis entries from 34.9k to 12.9k an hour (CPUOPT6) and no loss was recorded.
- **Effort** S: one playbook line for the services hosts, live. **Verify** one edge for a day against the others: cores per client and per MB/s, setup times, then the rest. **Earlier status** CPUOPT3–6 did it for the Redis and database hosts; never for the services edges.

### 7. DoH TLS dials through the verified-certificate cache (open since CPUOPT6; T1 in CPUOPT7)
- **What.** The DNS-over-HTTPS clients (`connect/net_http_doh.go:536`, `httpClientWithDialer`) use Go's own TLS and check the whole certificate chain on every handshake. The platform dials already remember the chains they checked (D4(b), 975 hits a second and 0.1 misses).
- **Evidence.** `persistConn.addTLS` is 1.1 cores, certificate checking 0.8 of it (1.2% edges, 1.8–2.2% crisp and fireside; x509 was 0.8–1.1% on 11-23).
- **Expected saving.** 0.6–0.8 proxy cores (and about 0.9 in the taskworkers in the 11-23 sizing). The first step is a handshake counter, because the number of handshakes is not known.
- **Risk and correctness.** Low to medium. The cache key must hold the exact certificate bytes, the server name and the root set; host name, dates and key possession are checked on every handshake; errors are never cached. No handshake changes: the same ones are full or resumed as today.
- **Effort** M. **Verify** a test that a changed byte, a wrong name, an expired chain and a missing root all fail as today; watch `addTLS` in a recording. **Earlier status** open.

### 8. Small exact changes (0.6–0.8 cores together)
- **Remember decoded client keys** (CPUOPT7 A1): 0.30 cores in the proxies (0.4–1.0% of a process). Same cache for the api (0.6–0.8) and taskworker. A decode is a pure function of its bytes; every per-call check stays. S–M.
- **Flow reaper visits only due flows** (CPUOPT7 P4): the reaper is 0.39 cores, its scan 0.26. Saves 0.2–0.3 if every wake and every end time stays the same; that needs the two-reaper test of CPUOPT7. M.
- **Build a pass's contract events together** (CPUOPT8 §8.1): connect's contract event build is 0.30 cores and the sdk's tracker 0.26. Saves 0.1–0.2. S.
- **The JSON round trip in `localclient.convert`**: 0.11 cores, so 0.1. S. Open since CPUOPT3.

**Measure first.** The proxies make about 975 TLS handshakes a second to the platform (from the chain cache), but only about 334 new window clients and 52 new devices a second need one. Nobody has said where the other 590 come from (several dials per connect, or connections that live only minutes). It costs 1.1 proxy cores and is about 36% of the front's 2,685 handshakes a second. Count the handshakes by cause (new client, reconnect, lost race) before any change.

## proxy: checked and not worth it

- **More memory for fireside or crisp.** GC is 0.6–0.7 cores on each host. Going from 7,000 to 8,000 MiB would save about 0.2 cores. The lever that was the largest open item (INVENTORY #2) is used up; keep it for the busy hours.
- **The network-quality list without copying (CPUOPT7 P2, 0.8–1.4 cores then).** It is 0.13 cores now, because GC no longer multiplies it.
- **Smaller allocations in TLS reads (the 11-23 lead on `readFromUntil`).** 0.08 cores of allocation. The rest of that function is the socket read itself.
- **Score pages, donor scan, typed page flag, X1 Build B in the proxy.** 0.10, 0.02, 0.10 and 0.10 cores. `typed_score_pages` can become the default and the old decoder can go, but for tidiness, not CPU.
- **Moving the packets.** gVisor 3.3 cores, SOCKS and HTTP relay 2.3, device loops 2.8, transports 5.5, TLS 5.8: spread over many small steps with no repeated work that I could find. WireGuard is 0.04 cores and QUIC none. Ingress TLS handshakes are 0.2 cores.
- **`detectBlackhole` (1.0 core).** It is the detection rule itself, with bounds that the owner protects.
- **Socket calls (11 cores in system calls, 24% of an edge process against 11% on crisp).** Writing more frames per call could help, but the proxy has no counter of frames per call. Conntrack and nftables are 0.6 cores; that choice was already declined.
- **Idle Redis connections.** 90.5k in the 70 processes, 99.99% idle. They cost memory in Redis, no CPU that I could see.
- **Not checked:** the evening peak, the bot hours, an allocation profile of the proxy (it has no profile listener), whether crisp's and fireside's CPU settings were changed, and the Redis side of item 3.

## api, taskworker, gossip and mcp: where the CPU goes now

**The short version.** Together these four services use about 30 cores: api 18.5, taskworker 10.3, mcp 0.5, gossip 0.45. Three facts matter most:
- One data structure, the location search index, is behind the biggest single saving. It makes the api's and mcp's memory cleaning expensive, and it is slow to search. mcp answers 0.08 requests a second, yet 83% of its CPU is memory cleaning.
- Each api process costs about 0.2 cores even before it serves requests. There are 25 of them.
- Today's update did not change the api's cost per request (2.95 thousandths of a core before and after).

**Words.** *GC* (garbage collection) is Go's memory cleaning. It must look at every object that holds a pointer. The *heap* is the memory a program has in use. *Goroutine*: one of Go's light threads. *Wake-up*: a sleeping goroutine becomes ready to run. *Edge*: one of our servers. *Block* (beta, g1 to g4): one of the five api processes on an edge. *sysmon* is a Go background thread that polls all the time. *Round trip*: one request to Redis or PostgreSQL and its answer. *Alias*: one prefix of a place name that the search knows.

**How it was measured.**
- Recordings of 30 s (`perf`, 99 Hz), one process at a time, 20:37–20:50Z on 2026-12-03, on the new builds. Six of the 25 api processes (5.0 of 18.5 cores), six of the ten taskworkers (6.4 of 10.3), one gossip, one mcp.
- Two 20 s recordings of whole edges (edge-0, edge-4) as a second look.
- *Cores* = a function's share of a process's samples × that process's CPU in Mimir (14 min to 20:51Z). Each api recording stands for all five api processes of its edge. Sample counts themselves run high, so I use shares only. Over the last six hours the api averaged 20.5 cores and the taskworker 10.9.
- A range in brackets shows the lowest and highest process.
- Not covered: the evening peak, a heap profile (these processes have no profile port), and work that comes in bursts. GC, search and the score export vary a lot from one 30 s window to the next, so for those I use Mimir's counters where they exist.

### api (18.5 cores, 25 processes)

| Where the CPU goes (share of 18.5) | Share | Cores |
|---|---|---|
| `/connect/control` handler (3,291 requests/s) | 25.3% (19–31) | 4.67 |
| … making contracts (1,343/s) | 14.5% (10–19) | 2.68 |
| Go scheduler, outside goroutines | 14.6% (12.8–17.8) | 2.70 |
| … `findRunnable` | 13.5% | 2.49 |
| `sysmon` | 7.2% (4–12) | 1.33 |
| HTTP reading, writing and routing, outside handlers | 7.0% | 1.30 |
| contract-origin messages from Redis | 6.7% (3–11) | 1.24 |
| `find-providers2` (80/s) | 5.6% (3–8) | 1.03 |
| GC, from Mimir (the recordings show 9.5%) | 8.9% | 1.65 |
| … sweeping, not in that counter | 1.0% | 0.19 |
| fuzzy name search | 4.6% (0–11); 6.6–8.3% on two whole edges | 0.84 |
| interrupts that the kernel charged to the api | 11.1% (7–15) | 2.05 |
| page faults | 5.1% (2–7) | 0.94 |
| Redis client; PostgreSQL client | 15.0%; 9.6% | 2.76; 1.77 |
| signed-in user checks (JWT); JSON; memory allocation | 4.3%; 3.8%; 6.7% | 0.79; 0.71; 1.23 |
| checking client-key records | 4.5% (3.0–5.5) | 0.83 |
| Prometheus counters; password hashing | 2.0%; 1.1% | 0.36; 0.20 |

(Rows overlap: Redis calls are also inside the handlers.) The interrupts are the host's network work, not the api's: an edge's busy CPU is only 1.4–2.8 cores more than its services' CPU, while its interrupt work is 3.9–7.1 cores, so most of that is inside the services' numbers.

| Route | Requests/s | Cores | ms each |
|---|---|---|---|
| `/connect/control`, all | 3,291 | 4.67 | 1.4 |
| … audits answered before any check | 1,458 | | |
| … create contract | 1,343 | 2.68 | 2.0 |
| … close contract | 240 | 0.39 | 1.6 |
| … provide; client key | 152; 52 | 0.21; 0.25 | 1.4; 4.7 |
| `/hello` | 1,905 | 0.24 | 0.13 |
| `/key/{id}`; its history | 228; 67 | 0.33; 0.17 | 1.4; 2.4 |
| `auth-client`; `remove-client` | 168; 115 | 0.31; 0.12 | 1.9; 1.1 |
| `find-providers2` | 80 | 1.03 | 12.9 |
| three egress-probe routes | 180 | 0.18 | 1.0 |
| `network-create` (1.2/s accepted) | 20 | 0.15, plus 0.20 hashing | |
| every request: HTTP outside the handler | 6,200 | 1.30 | 0.21 |

### taskworker (10.3 cores, 10 processes)

| Part | Share of six recordings | Cores, fleet |
|---|---|---|
| probes (their client, tunnels, TLS) | 35–40% | about 6: 58 attempts/s at about 100 ms each (a fit over two hours; it was 155–180 ms on 11-14) |
| score export (`UpdateClientScores`) | 0 to 38% by window | about 1.1: time spent encoding is 0.80 s a second (24 h mean 0.63; it is computing, not waiting), and that is 74% of the export |
| debit flush (499 commits/s) | 11.0% | 0.65–0.75, about 1.3 ms a commit |
| Go scheduler; sysmon | 11.7%; 5.5% | 1.2; 0.6 |
| GC (Mimir) | 7.9% | 0.82 |
| claiming tasks | 3.2% | 0.33 |
| expired contracts; location counts; reliability stats | 4.3%; 2.5%; 1.9% | 0.44; 0.26; 0.20 |
| unique-exit sweep | 11.5% on edge-4's whole-edge recording | about 0.25–0.35 |
| metrics push | 0.6% | 0.06 |
| PostgreSQL; Redis clients | 18.8%; 7.4% | 1.9; 0.8 |
| cleanup tasks (reapers) | 5.4% of one recording, 1.7% of the six | together 3.8 s of wall time a second, nearly all of it waiting for PostgreSQL; only `RemoveProberShardGenerations` is visible (0.1) |
| payouts, settlement and SN25 chain tasks | none visible | together 0.36 s of wall time a second, mostly waiting on the network |

### gossip (0.45 cores, 5 processes) and mcp (0.50 cores, 25 processes)

- **gossip.** 2,530 peers. 37% of the one recording is the scheduler, sysmon and thread sleeps of an idle process; new peer handshakes are 10%, stream handling 10% each way. Its Go runtime may use all 72–96 CPUs of the host, which costs `stealWork` 7% of 0.45. It was 0.48–0.56 on 12-02 and reached 0.9–1.3 on the morning of 12-03 with the old build, so today's lower number is the old normal, not the update.
- **mcp.** 0.08 requests/s. Of 0.50 cores, 0.42 is GC. Most of the rest is the metrics push. The 25 processes hold 97 GB of memory. CPUOPT7 wrote "nothing to take" here; see item 1.

### What today's update changed

- **api cost per request: no change.** 2.95 cores per 1,000 requests/s at 18:00–18:40Z (old build) and 2.95 at 20:30–21:10Z (new build). It was 2.70 on 11-23.
- **The checkout ping fix (fe98c8c0c).** In 25,006 api samples, none is in a ping. Creation of pool connections was 1.4/s before and 1.2/s after, so the api never had the storm. In the taskworker the only pings left are in the maintenance pool (0.05 cores).
- **The provider-stats floor (aa208ef00).** The route runs 0.18 times a second and is not visible in api CPU. Its saving is in PostgreSQL.
- **The bounded per-extender counters (b03ded3a3).** Taskworker series fell from 374,000 (12-02) to 114,000. The push now costs 0.06 cores for all ten.

### Two taskworkers with 4–11 GB of memory

- **edge-0 g1** is the only process that ran the task `IndexSearchLocations` since the deploy (Mimir counts two runs). That task loads the whole location index and never lets go. Between its collections it keeps 19 million objects and 3.6 GB; its neighbours keep 0.5–0.7 GB. The difference, 17 million objects and 3 GB, is the index (15.9 million and 2.84 GB in mcp). Before the deploy three taskworkers held it, one of them the one that had run the task; I did not trace the other two. GC here is 0.12 cores.
- **edge-3 g1** rises and falls (0.7–4.5 GB) with probe passes: it has 100 to 20,000 goroutines. Its GC is 0.07 cores. Neither is a CPU problem.

### Answers to the questions

- **Signing in (0.79 cores):** asking Redis whether a token is still valid 0.29, the "is this a lag.dev guest?" check 0.27, verifying tokens 0.22. The token cache answers 66% (1,441 of 2,184 lookups/s).
- **Score pages:** 218 decodes/s, 0.10 cores, all in the typed format; the page cache answers 73% (597 of 815 lookups/s).
- **Database:** 11.1k checkouts/s; BEGIN is 0.13 cores, COMMIT 0.10, the rest is the statements. Lazy BEGIN would save this client-side 0.13, plus 0.14 in the taskworker; the bigger part is in PostgreSQL.
- **TLS and x509 in the api:** 0.
- **GC:** 1.65 cores. 17 of the 25 processes collect only because Go forces a collection every two minutes; they pay for the size of the heap (4.0 GB, 24 million objects), not for their work.
- **GOMAXPROCS 8 to 4** (approved 11-13, never run): expect 0–0.4 cores, not the 1–2 the old papers say. At the same wake-up rate (11–14k/s), a 4-processor taskworker pays 17.2 µs a wake-up and an 8-processor api 17.4. The steal loop that it would shorten costs 0.34 cores in all. These are two different programs, so it is a hint, not a test; nobody has measured it directly.

### Open items of the old papers, re-measured today

| Item | Then | Now |
|---|---|---|
| fuzzy search (CPUOPT6 C#8, CPUOPT7 A2) | 0.3–0.45, then 1–2 | 0.84–1.5 measured: still there |
| pointer-free index (CPUOPT3 C#10a) | 0.4–0.6 inferred | 1.8–2.3 with search and mcp (item 1) |
| contract-origin messages (X1) | 4.5–4.9% of an api process | 6.7%: grew |
| client-key records (A1) | 2.5–3.4% of an api process | 4.5%: grew |
| lag.dev guest check (A5) | 1.4–1.6% | 1.5%: the same |
| fewer processes (C#12) | 0.1–0.15 each | 0.15–0.2 each |
| GOMAXPROCS 8 to 4 (A4) | 1–2 inferred | 0–0.4 |
| stock TLS through the chain cache (T1) | 1.3 inferred, 8.2% of a probe process | 3.0%: 0.2–0.25 |
| counters bound once (C#8) | 0.2 | 0.25 |
| legacy tokens (CPUOPT6 C#6) | 0.2–0.45 | 68 accepts/s, about 0.01 |
| egress probes; unique-exit sweep | 44%; 15% of a probe process | about 6 cores (100 ms an attempt, was 155–180); 0.25–0.35 |
| score export | 1.075 s/s with gob (11-15) | 0.80 s/s with typed pages |

## api, taskworker, gossip and mcp: opportunities

Ranked by cores saved over the whole fleet. *Inferred* means a model; *measured* means a profile or counter shows the cost.

| # | Item | Cores saved | Effort | Risk |
|---|---|---|---|---|
| 1 | Store the search index as flat arrays | 1.8–2.3, and about 150–190 GB of memory | M | low |
| 2 | Fewer api processes (25 to 15) | 1.5–2.0 now; about 1 after items 1 and 3 | S | owner's choice |
| 3 | Send contract-origin messages only to waiters (X1 Build B) | 1.1–1.2 in the api, more elsewhere | S, built | gate now met |
| 4 | Remember checked client-key records | 0.6–1.0 | S | low |
| 5 | Build the day-bound SQL text once, not per call | 0.8–0.9 | S | low |
| 6 | Encode each provider's score once per export | 0.5–0.7 | M | low to medium |
| 7 | Try `kernel.numa_balancing=0` on one edge | 0.9–1.1 of direct cost in these services; net effect unknown | S, trial | owner, host |
| 8 | Four small exact changes | 0.5–0.65 together | S each | low |

### 1. Store the search index as flat arrays (open since CPUOPT3 C#10a and CPUOPT6 C#8 / CPUOPT7 A2, now measured)
- **What.** The index keeps, for every place name and every length, a Go map from alias to a letter count (`search/search_local.go:46-52` `localProjection.lenValueHistos`, `index` 154). Each alias costs about 3 objects and 570 bytes, I estimate from the code (5 million aliases would give 15.9 million objects and 2.84 GB, which is what mcp has). Replace the two inner maps, per name, by one slice of aliases sorted by length, with the letter counts packed in one byte array. Searching then walks an array, and there are 20–25 times fewer objects. `aroundIdsRawN` (259) and the 15 s update poll keep their structure.
- **Evidence.**
  - *mcp is the test.* It loads the location index and almost nothing else: every one of the 25 processes has 15.9 million objects and 2.84 GB, and GC is 0.416 of 0.502 cores. The other things it loads are mapped files or small maps, so the index is nearly all of it. No heap profile was taken.
  - The api holds the same index, plus names and caches: 23.7 million objects and 4.0 GB. The index is 67–71% of it.
  - Of the search's own CPU, 52% is starting map iterations, 27% is map lookups, and only 9–14% is comparing letters.
  - The index is also loaded in the taskworker that runs the deploy's re-index task (0.12 cores of GC, see above).
- **Expected saving.** GC in the api: 17 low-traffic processes (0.79 cores of GC) fall by about 70%, 8 busy ones (0.89 cores) by about 42%, because a smaller heap is collected more often: 0.9–1.1. mcp: 0.35–0.4. Taskworker: 0.05–0.1. Searching: 0.84 cores measured over six processes (1.2–1.5 if the two whole-edge recordings were typical), and 60–75% of it is map work: 0.5–0.8. **Together 1.8–2.3.** Memory: 199 GB in the api and 97 GB in mcp now; about 150–190 GB less (inferred).
- **Risk and correctness.** Low. The answer is the same set: for each name, the alias with the smallest distance. Today the winner among equal aliases depends on random map order, so any fixed order is one of today's possible answers. The test must also cover names added, changed and removed by the poll, and a search during a change.
- **Effort** M. **Verify** a test that runs thousands of random queries against the old code and the new one (distances equal, result sets equal when nothing ties), and watch `go_cpu_classes_gc_total` and `process_resident_memory_bytes` of mcp first (it has no other load). **Earlier status** open; never measured like this.

### 2. Fewer api processes (open since CPUOPT3 C#12; re-measured; **needs the owner**)
- **What.** 25 api processes run: five on each of five edges. The count went the other way since CPUOPT3: from 20 to 25, when edge-7 joined.
- **Evidence.** Over all 25 processes (110 min to 21:10Z), cores = 0.21 + 2.16 thousandths × requests/s fits with R² 0.976. Comparing the beta block with its neighbours gives 0.18–0.35 for each edge. So 4.5–5.3 of the 19 cores is a fixed price. Known parts per process: sysmon 0.04–0.08, GC of the fixed heap 0.04–0.06, the contract-origin messages 0.05.
- **Expected saving.** 10 fewer processes × 0.15–0.2 = 1.5–2.0. After items 1 and 3 the price is about 0.1 each, so then about 1.0. Also about 40–80 GB of memory.
- **Risk and correctness.** The code does not change. Trade: less room when a process is being replaced or crashes, and higher load per process. The owner decides.
- **Effort** S (a service-unit change). **Verify** request latency at the 95th percentile and rejected requests on the edges that lose a block, for 24 h. **Earlier status** open.

### 3. Send contract-origin messages only to processes that wait (X1 Build B, built; not merged)
- **What.** Every api process receives every contract-origin message: 35k/s fleet-wide over 24 h, 38–43k/s in the last hours. 99.98% match nobody. Build B keeps only the pair channels (`model/contract_origin_notification.go:847` `runBucketSocket` goes away).
- **Evidence.** 1.24 cores in the six recordings (0.05 per process), plus 0.05 in another goroutine of the same part. The gate that blocked the merge is met: over 24 h to 21:15Z `v1_for_acknowledged_pair` and `v2_received` are equal (146,682 each). Build A is on every service since 11-29.
- **Expected saving.** 1.1–1.2 cores in the api. The proxy and Redis parts belong to their sections (1.9–3.2 cores were predicted in total).
- **Risk and correctness.** The design document covers it. What remains is the version guard's statement that no pre-A build comes back.
- **Effort** S (merge). **Verify** the `received` and `unmatched` counters fall to near zero, and the wait-wake counts do not move. **Earlier status** open since 11-23.

### 4. Remember checked client-key records (open since CPUOPT6, CPUOPT7 A1; it grew)
- **What.** `decodeStClientKeyHistoryRecord` (`model/st_client_key_history.go:71`) decodes a stored record and recovers two secp256k1 signatures. It is a pure function of its three inputs (hash, record bytes, record hash). Keep a small in-process table keyed by SHA-256 of those three inputs, holding successful results only (copies, as now). The database row is still read every time, so nothing can become stale.
- **Evidence.** api 0.83 cores (4.5% of a process; 0.5% on 11-15, 2.5–3.4% on 11-23). Also proxy 0.30, taskworker 0.13, connect 0.03: 1.28 in all. 67% is recovering public keys. 0.44 of the 0.83 is in contract creation, 0.27 in `GET /key/{id}`.
- **Expected saving.** 50–80% of 1.28 = 0.6–1.0. The hit rate is **not measured**: the same provider's key is read again and again, but the number of different keys per process is unknown. Add a hit counter first (S).
- **Risk and correctness.** Low: same bytes in, same record out; failures are never remembered. Memory about 10–20 MB a process at 32k entries.
- **Effort** S. **Verify** a test that alters one byte of each input and must be refused even when a good copy is cached, and the CPU share of the function. **Earlier status** open.

### 5. Build the day-bound SQL text once (new; arrived with the 12-01 day bounds)
- **What.** Every contract statement is made by filling two dates into an SQL text. `renderContractIdDays` (`model/contract_id_day_bound.go:143`) and `contractDays.render` (`model/contract_id_bound.go:193`) build a new `strings.Replacer` and run it on each call. The dates change once a day, so a small table of finished texts (statement, first day, last day) gives the same string. Or split each statement at start-up and join the pieces.
- **Evidence.** connect 0.52 cores (0.41% in ten profiles), api 0.26, proxy 0.11, taskworker 0.09: 0.98 in all, 25 calls of `renderContractIdDays` plus direct ones. Nearly all of it is `(*Replacer).Replace`.
- **Expected saving.** 0.8–0.9 (the lookup costs about 5% of today's).
- **Risk and correctness.** Low: byte-for-byte the same text. The statement cache in the database driver also finds the same string.
- **Effort** S. **Verify** a test that compares old and new text for ids at day borders, the ends of the range and several days; the function's share in the next profile. **Earlier status** new.

### 6. Encode each provider's score once per export (new)
- **What.** The export writes every provider's record into many pages (its city, region, country, the modes and the IP versions). Each page encodes the record again (`model/network_client_score_page_codec.go:299` `appendScore`). Keep the encoded piece of each record for the run and copy it into every page. Records with a list of failed names are left as they are.
- **Evidence.** Time spent encoding, from the export's own phase counter, is 0.80 s a second in the last hour (24 h mean 0.63): 533 pages/s, 27.8 MB/s, at most 200 records a page. In one whole-edge recording the export is 38% of two taskworkers, and encoding is 74% of it; 38% is one function that walks a small map, sorts the keys and looks them up again (`appendClientScorePageStringMap`, 465).
- **Expected saving.** 0.5–0.7 (about 85% of the encode counter). A cheaper first step: loop over the fixed list of modes instead of the map, which gives 0.15–0.2. The number of pages per record is my estimate (25–60), not counted.
- **Risk and correctness.** Low to medium. Each page has its own list of strings, so the copied piece only fits if every page starts with the same fixed list. Pages must decode to equal values with today's readers. By my reading the records are already shared, read-only, by 48 workers.
- **Effort** M. **Verify** a round-trip test (every score equal, old and new pages, also across a page that has failed names), a counter of copies, and the phase counter. **Earlier status** new.

### 7. Try turning off NUMA balancing on one services edge (new for the services edges; **needs the owner**, host setting)
- **What.** The kernel marks memory pages to see which CPU reads them; each touch of a marked page is a page fault. It is off on the Redis hosts (edge-5 since 11-01, edge-6 since 11-13). Set `kernel.numa_balancing=0` on one edge for 24 h, through the playbook.
- **Evidence.** In the api, page faults are 5.1% (0.94 cores) and 83% of the handled ones are this kind (`do_numa_page`); the marking scan adds 0.4%. That is 0.75–0.85 cores. In the taskworker about 0.15–0.2. On the two whole-edge recordings the fault frames alone are 0.7% of connect, 1.5% of the proxy, 2.3–3.0% of the api, 0.6–1.5% of the taskworker.
- **Expected saving.** The direct cost in these two services is 0.9–1.1. For connect and the proxy I estimate another 2–3 from those shares, but with more doubt.
- **Risk and correctness.** No behaviour changes. Balancing moves memory closer to the CPU that uses it; without it, memory may stay far away. This can cost more than it saves. Only a trial can tell.
- **Effort** S. **Verify** cores per request and per client on that edge against its neighbours in the same hours, not against another day. **Earlier status** new for these hosts (done on the Redis hosts).

### 8. Four small exact changes
- **`/hello` derives a key on every call** (new; 0.15 cores). `GossipPeerId` (`controller/extender_config.go:368`, called by `hello_controller.go:24`) computes an Ed25519 key and an id 1,905 times a second from settings that are read once per process. Compute it once. Test: the same answer, one derivation.
- **The lag.dev guest check without decoding the whole token** (open since CPUOPT4 C5; 0.2–0.25 of 0.27 cores). `session/by_jwt.go:848` decodes all claims when the token is not in the cache. First look, ignoring case, for the claim's name in the decoded bytes; decode fully if it is there, or if the text has a backslash or a non-ASCII byte (JSON can spell a name in those ways). Test: tokens with the claim, without it, in other case, and with escaped letters.
- **Counters bound once** (open since CPUOPT3 C#8; 0.15–0.2 of 0.25 cores). `router/metrics.go:150-153` and the origin counters look up label values on every call; Build B removes 0.06 of it.
- **The task-name pattern compiled once** (open since CPUOPT3 C#7; 0.05 cores). `task/task.go:1318` compiles it on each call. In quiet taskworkers it is 4–5%.

## api, taskworker, gossip and mcp: checked and not worth it

- **GOMAXPROCS 8 to 4 for the api (0–0.4 cores) and stock TLS through the chain cache (CPUOPT7 T1, 0.2–0.25 cores):** both are much smaller than the old papers said (1–2 and 1.3). See the table above.
- **A bigger token cache:** the api stores 27 tokens a second per process, so ten minutes need 16,000 places and it has 65,536. It evicts entries older than ten minutes. A longer life is a rule for the owner.
- **`find-providers2` (12.9 ms each):** the cost is spread over about 40 functions; the largest are the weighted choice (0.17) and the liveness reads (0.13).
- **Interrupts (2.0 cores) and password hashing (0.20):** the first is the host's network work charged to the api, the second is the price of hashing.
- **A burst and an idle service.** Receive-queue sorting in a probe (`AscendingItems` in the connect library) was 9.4% of one taskworker in one recording but 0.00–0.08% in all 12 proxies. gossip is 0.45 cores over 2,500 peers; fewer processors might save 0.03.

## Data tier and hosts: where the CPU goes now

**The short version.**
- **edge-2 (PostgreSQL and PgBouncer)** is the busiest host: 53.8 of 96 cores, 1.2 cores for every 1,000 transactions a second. On 12-01 it was 2.5 at the worst hour. The 12-01 fix still holds.
- **Redis** uses 29.0 cores, spread evenly over its 48 nodes. About three quarters of the messages it pushes are thrown away by whoever gets them. This is the best target in this section.
- **MinIO** uses 3 to 5 cores today only because a one-time job is moving old files. Without it: 1.0 to 1.3.
- **The kernel's network work** (softirq) is 41.9 cores on ten hosts. It follows the number of packets almost exactly. The only lever is fewer packets.
- **Monitoring** (Grafana, Mimir, Loki) and all other non-service work is at most 10.6 cores on seven hosts. Not worth much.
- **Today's update** made nothing here clearly worse.

**Words.**
- *core*: one CPU core, busy all the time.
- *push*: a message Redis sends on its own to a program that listens.
- *key event*: the push Redis makes when a key changes.
- *softirq*: the kernel's work on network packets.
- *round trip*: one request and its answer.
- *backend*: a PostgreSQL process that serves one connection.

**How it was measured.**
- Mimir only: no ssh, no SQL, no Redis commands. Three recordings made for this study are used too: connect's ten profiles (20:01–20:08Z), the api and proxy recordings, and one 20 s recording of the whole of edge-4 (20:42–20:51Z).
- "Before" is 12-03 17:40–18:40Z (old builds). "After" is 12-03 20:10–20:50Z, unless the table says otherwise.
- Redis prices per unit come from a straight-line fit over 1,124 ten-minute windows (11-26 to 12-03). It fits well for Redis (R² 0.955) and less well for softirq (0.66). It is a model.
- Not measured: PostgreSQL statements, WAL, PgBouncer's CPU, and recordings of any host but edge-4. Mimir has no CPU data for PgBouncer, Mimir, Loki or Grafana. It also has no data for 12-03 00:00–01:30Z.

| Part | Cores | Where the number comes from |
|---|---|---|
| edge-2 (96 CPUs) | 53.8 (19:40–20:50Z) | host exporter |
| Redis (48 nodes) | 29.0 | Redis exporter |
| MinIO | 3.2 (1.0–1.3 without the file-move job) | MinIO exporter |
| Softirq, ten hosts | 41.9 | host exporter |
| System time, ten hosts | 70.5 | host exporter |
| Everything that is not one of our services, on the five edges and two proxy hosts | 10.6 at most | busy time minus the services' CPU |
| mcp (25 processes), gossip (5) | 0.51, 0.48 | process CPU |

### PostgreSQL and PgBouncer (edge-2)

| Reading | 12-02 19:50–20:50Z | 12-03 before | 12-03 19:40–20:50Z |
|---|---|---|---|
| busy cores (user / system / softirq) | 48.2 (34.6 / 10.0 / 3.6) | 48.8 (34.9 / 9.8 / 4.0) | 53.8 (38.3 / 11.1 / 4.3) |
| transactions a second | 38.2k | 42.9k | 43.9k |
| **cores per 1,000 transactions/s** | **1.27** | **1.14** | **1.23** |
| database checkouts a second by connect | 10.6k | 12.0k | 13.8k |
| backends on a CPU or ready to run (sampled) | 41.6 | 33.1 | 38.0 |
| backends idle inside a transaction | 65.4 | 32.6 | 36.5 |
| 8 KiB blocks not in PostgreSQL's own cache, a second | 51k | 56k | 99k |
| rows deleted a second | 29.4k | 28.7k | 29.6k |

- **Cost per transaction over time** (cores per 1,000 transactions/s): 1.03 on the 11-22 night, 1.13 on 11-23 08:00Z, 1.65 on the 11-26 night, 2.49 on 12-01 17:00Z, 1.61 on 12-01 23:30Z, 1.20 on the 12-03 night. A night is 02:00–04:00Z. The fix of 12-01 works. The older night numbers in the review (0.75, 1.28, 1.43) count user time only; mine count all busy time.
- **After the update the cost moves between 1.17 and 1.34 in ten-minute steps. Before, it was 1.05 to 1.21.** But the same hour on 12-02 was 1.27. It changes a lot by hour, so I cannot say the update made it worse.
- **What the cores do.** About 38 are backends working. PgBouncer was 7.4–8.4 on 11-23. Softirq is 4.3. The rest is disk reading, WAL, checkpoints and exporters.
- **What backends wait for** (average number): disk 1.8; small internal locks 1.5; row and table locks 0.16; partners in parallel queries 0.9. Locks are not a problem. Of 10 autovacuum workers 4.5 are busy, and 3.1 of those sleep on purpose to go slowly; 1.0 is on a CPU. (The exporter reads the state and the wait at slightly different moments, so one row can mix two moments. Each column alone is right.)
- **Packets.** Each transaction sends 11.3 packets over the host's own loopback (PgBouncer to PostgreSQL) and 7.8 over the network card. That is four to six round trips per transaction.
- **Deletes.** The contract reaper removes 3.1k contracts a second. That is 16.9k rows a second, 57% of all deleted rows. Its two workers are always busy: 1.93 seconds of batch time every second (0.62 ms per contract, work and waiting together). It is slowly catching up: 169 hours behind on 12-01, 32 hours at 18:00Z, 14.5 hours now.
- **Disk.** 263 MB/s read, 260 MB/s written. WAL bytes and checkpoint times are not exported. The WAL folder holds 61 GB; its limit is 69 GB.
- **PgBouncer.** 697 of 704 server connections are open, as on 11-23. Waiting clients average 4.5. Nothing to gain.

**PG statements.** Two snapshots of `pg_stat_statements`, 21:06:28Z and 21:17:43Z (675 s apart). They hold the 160 statements with the most time so far, so a statement that is new and small is not here.

| Statement | Backends | Calls/s | ms a call | What it is |
|---|---|---|---|---|
| close `UPDATE transfer_contract SET outcome` | 2.07 | 1,669 | 1.24 | closing a contract (1.30 on 11-23) |
| `DELETE FROM transfer_contract` (reaper) | 1.37 | 1.7 | 791 | deleting old contracts, in blocks |
| **`SELECT transfer_balance.balance_id … EXISTS`** | **0.99** | **0.5** | **2,074** | **the balance check (new, see item 9)** |
| contract insert `WITH creation_clock` (two forms) | 1.54 | 1,627 | 0.95 | making a contract |
| `WITH chunk AS MATERIALIZED` (reaper) | 0.87 | 20 | 43 | picking old contracts to delete |
| debit admission `WITH prior AS MATERIALIZED` | 0.85 | 4,092 | 0.21 | charging a balance |
| descendant check `SELECT device_client.client_id` | 0.64 | 394 | 1.63 | finding a client's children (0.86 on 11-23) |
| close report `INSERT contract_close_report_evidence` | 0.54 | 2,448 | 0.22 | recording a close (1.19 on 11-23) |
| escrow insert | 0.43 | 1,627 | 0.26 | reserving an amount (0.62 on 11-23) |
| escrow sweep | 0.32 | 1,012 | 0.31 | settling an amount |

- **All 160 together:** 16.4 backends (processes running a statement), 85 thousand calls a second. The 11-23 list had 20.8 backends at 168 thousand calls a second, but it covered every statement, so the two do not compare directly.
- **Three things stand out.** (1) The reaper (both its statements, the delete, the chunk and the scan) is 2.6 backends, 16% of the time, for about 3,100 contracts a second: 0.8 ms each, as on 11-23. (2) Contract closing is 3.6 backends for the four statements above plus the journal. (3) The balance check is new to this list: 0.99 backends, and it reads the most blocks from disk of all (2,473 a second).
- **What the statements read.** Together they read about 73 MB/s from disk. Mimir shows about 99 thousand 8 KiB blocks a second not in PostgreSQL's own cache, so most of those reads come from other work (vacuum and statements outside this list). I did not find which.
- **Not measured:** WAL bytes per statement, `BEGIN`, `COMMIT` and `set local` calls (they are in the tail of the list), lock waits per statement.

### Redis (48 nodes: 32 on edge-6, 16 on edge-5)

| Reading | 12-02 17:40–18:40Z | 12-03 before | 12-03 after |
|---|---|---|---|
| Redis cores (main threads only) | 25.0 (12.8) | 28.4 (14.4) | 29.0 (14.8) |
| requests a second | 184k | 210k | 215k |
| pushes a second (writes minus reads) | 134k | 142k | 147k |
| scripts (`EVAL`) a second (their own time) | 98k (4.3 cores) | 102k (4.8) | 107k (4.9) |
| bytes in / out | 185 / 53 MB/s | 224 / 110 MB/s | 225 / 98 MB/s |

- **Is the load on fewer nodes? No.** Nodes use 0.50 to 0.93 cores, with a median of 0.59. Only three are above 0.7. The busiest is 6415 (main thread 0.45). Half of Redis's CPU is the second thread that only moves bytes.
- **What a unit costs** (the fit): 85 µs of Redis CPU per request, 45 µs more for a script, 32 µs per push. Softirq adds 20 µs per request and 20 µs per push. This explains 28.9 of the 29.0 cores: requests 18.3, scripts 5.1, pushes 4.6. CPUOPT7 had 78–88, 64–67 and 14–20.
- **Where the 147k pushes a second come from** (the parts add up to 150k):
  - *Client removals: 77k.* 405 clients are removed a second. Each sends three messages (`set` and `expire` together, `expired` two hours later) to all 25 connect and 70 proxy processes. Only `set` is used.
  - *Contract origins: 48k.* 1.65k notices a second go to every api process (41k deliveries) and to 37 proxies (6.5k). Only 7 a second are useful: 99.98% is read and thrown away.
  - *Session timers: 25k.* connect reads `expire` events and throws them away.
- **Why it grew.** There are now 70 proxy processes instead of 20. Thrown-away key events rose from 37k to 64k a second. The removals themselves did not (420 then, 405 now).
- **The most expensive request** is the contract-lease read: 27.5k scripts a second (24.7k found, 2.8k missing). By the fit it costs 3.6 cores in Redis and 0.7 of softirq. It also sends 1,301 bytes of script text each time.
- **New: almost every stream-permission read answers "no".** connect reads each stream's permission every 30 s (`AuthorizeStream`, 25–29k reads a second, 2.2 cores in connect). By the line numbers in the profiles, 10–20k a second find a permission that was already withdrawn. Less than 1% are for streams still in use. See item 3.
- **Commands' own time** is about 8.5 cores of the 29. After scripts: `SET` 0.75 (12 µs each, big values), `EXEC` 0.5, `EVALSHA` 0.46, `HDEL` 0.31 (30 µs each, 70 names a call), `SMISMEMBER` 0.16 (294 µs each, one shared set on node 6415), `ZMSCORE` 0.16.
- **Keys:** 246.6 million; 80% expire by themselves. 145k client connections, 90k of them from proxies.

### MinIO (edge-5)

- Normally 1.0–1.3 cores (80 writes and 100–160 reads a second).
- The job `evidence move-flat` (a planned move of old files) ran 12-02 21:30–24:00Z and has run since 12-03 08:30Z. While it works, MinIO uses 3.7–4.9 cores and moves 60–145 files a second (hourly means). Each file costs about 25 ms of MinIO CPU: two `HEAD`, one `COPY`, one `GET`, one `DELETE`. Half of the `HEAD` requests (102 a second) answer "not found"; the mover asks first whether the new file exists.
- It ends by itself. An older note says about 12-15; I could not see how much is left. Then 2–3 cores come back. The MinIO scanner is off until then; turning it on will use some CPU again, and I have no number for it.

### Kernel and network

| Host | Busy | System | Softirq | Packets a second | µs of softirq per packet |
|---|---|---|---|---|---|
| edge-4 | 52.3 | 11.7 | 7.3 | 1.11M | 6.5 |
| edge-3 | 44.0 | 9.6 | 6.0 | 0.93M | 6.5 |
| edge-0 | 39.6 | 8.4 | 4.9 | 0.75M | 6.6 |
| edge-1 | 38.0 | 8.8 | 5.7 | 0.64M | 8.9 |
| edge-7 | 32.7 | 7.2 | 4.2 | 0.67M | 6.3 |
| edge-2 | 53.6 | 10.8 | 4.3 | 0.30M, plus 0.48M loopback | not comparable |
| edge-6 | 21.0 | 6.9 | 3.9 | 0.65M | 6.0 |
| edge-5 | 14.8 | 5.3 | 3.0 | 0.40M | 7.3 |
| crisp, fireside | 9.1, 8.7 | 0.9 each | 1.4 each | 0.23M, 0.22M | 6.0, 6.3 |

- **Softirq is a straight line against packets** on edge-0, 3, 4 and 7: 6.3–6.8 µs per packet (correlation 0.98–1.00 over 64 half-hours). edge-1 pays 8.5–8.9 because its CPUs are older and slower (CPUOPT3). Nothing is broken.
- Packets are small (390–470 bytes), so larger network frames would not help.
- **Recording of edge-4** (72 CPUs, 55.3 busy): softirq 7.0 cores. Inside it: receiving TCP 2.7, acknowledgements 1.4, connection tracking with NAT and firewall rules 2.3, waking threads 1.3, timers 1.1, AppArmor 0.8. System calls 14.7 cores, sending TCP 3.9, receiving TCP 1.7. The kernel's search for work when a CPU goes idle (`newidle balance`) 2.1, of which 1.5 is walking control-group counters. These overlap: do not add them.

### Monitoring (Grafana, Mimir, Loki) and small services

- On edge-4: Mimir 0.84 cores, warp-grafana 0.18, Loki 0.06, Grafana 0.04, journald 0.04.
- All non-service time on the five edges is 1.2–2.2 cores a host (8.5 in all before the update, 7.6 after), and 1.5 on each proxy host.
- **Series in Mimir:** 988k at 18:30Z, 777k at 20:40Z, 522k on 11-23. taskworker fell from 239k (430k on 12-02) to 98k, so the new per-extender counters work (b03ded3a3, warp 0ed45fc). The rest of the fall is the restart.
- **Most series:** proxy 267k, api 158k, connect 133k, taskworker 98k, mcp 69k. mcp does half a core of work; it registers every metric of the server whether it uses it or not.
- mcp 0.51 cores; gossip 0.48 (0.81 before the update, 0.53 the day before). web, app, ur.io and config-updater have no process data in Mimir. The validator host has none either.
- A lead, not a finding: the `docker` command used 0.37 cores and `sudo` 0.09 on edge-4 during the 20 s recording. Something starts them over and over. The recording does not show who.

### What changed with today's update

- **Better:** Mimir series −21%; gossip −0.3 cores; Redis cost per request the same (135 µs).
- **Watch:** connect's database checkouts +15% (12.0k to 13.8k a second) and its new connections 20 to 36 a second. Both were still settling after the restart. Proxies now read 6.5k origin notices a second (2.4k before), which costs 0.02% of a process.
- **Same:** PgBouncer's limit, Redis's spread, softirq per packet.

## Data tier and hosts: opportunities

Ranked by cores at today's load. "Inferred" is a model or a line count in a profile. "Measured" is a counter or a direct share. In a range, the low end uses CPUOPT7's price per push and the high end uses today's fit.

| # | Item | Cores saved | Effort | Risk |
|---|---|---|---|---|
| 1 | Client removal: one notice instead of three, then only to the processes that need it | 2.1–3.3 (step one), 3.7–5.7 (both steps) | M | low to medium; step two needs a design |
| 2 | X1 Build B: origin notices only to those who wait | 2.6–3.7 | S–M (already built) | medium; the counter part of its gate holds |
| 3 | Remember that a stream's permission was withdrawn | 1.5–3.5 inferred | S | low to medium; count first |
| 4 | Two host trials (idle balancing; NUMA on edge-6) | 1–4 and 1–2 inferred | S for a trial | needs the owner |
| 5 | Contract-lease read without its write | 0.7–1.2 inferred | M | medium |
| 6 | Send script hashes instead of script text | 0.4–0.8 inferred | M | low |
| 7 | The open PostgreSQL list | 2.9–4.4 (11-23 sizes) | M–L | as before |
| 8 | Two small exact Redis changes | 0.3–0.4 | S each | low |
| 9 | Balance check: stop re-reading balances that ended long ago | 0.7–0.9 (inferred), and the largest disk reader in the list | S–M | low |

### 1. One notice per client removal, sent only where it matters (R2, open since CPUOPT7; 3 times bigger now; step two is new)
- **What.** Removing a client sets the key `{client}c_removed` for 2 hours (`SetClientsRemoved`, `model/client_close_model.go:103`). Redis then sends three key events to every connect and proxy process (`connect/key_event_subscriber.go:358`, `proxy/proxy_client_removed.go`). *Step one:* send one explicit notice (`SPUBLISH`) instead, and stop listening to this key. *Step two:* send it to the proxies only when the client has a hosted device (table `proxy_client`, unique index on `client_id`).
- **Evidence.** 405 removals a second. Proxies throw away 28.9k `expire` events a second (70 × 405 = 28.4k). Only 1.5% of removals close a device on a proxy: 22k an hour out of 1.46M. Reading these events costs the proxies 1.5–1.9 cores (2.4–4.3% of each of six recorded processes) and connect about 0.7 (my estimate).
- **Expected saving.** Removals cause 77k push writes a second. Step one removes 38.5k: 1.0–2.0 cores on the Redis hosts, 0.75–0.95 in proxies, 0.35 in connect. **2.1–3.3.** Step two removes 28k of the rest: 1.8–3.4, 1.5–1.9, 0.35. **3.7–5.7** for both steps.
- **Risk and correctness.** Removal notices are best effort today, and stay so. A proxy still closes the devices of a removed client; connect still closes its transports. The flag stays for the check after a resubscribe. Roll out as X1 did: read both, then send both, then drop the old. Step two can miss a hosted device whose `proxy_client` row was deleted first, so the row must be read in the same transaction before any delete. That needs a design review.
- **Effort** M. **Verify** each listener gets exactly one message per removal (today three); pushes fall by 38k a second; the proxies' ignored key events go to near zero; device closes stay at 22k an hour. **Earlier status** open since CPUOPT7 (then 0.6–0.9 cores with 40 listeners).

### 2. X1 Build B: origin notices only to processes that wait (open; built, not merged)
- **What.** Today every api process reads every committed origin from a shared channel (`model/contract_origin_notification.go`). Build B uses only a per-pair channel, which a process reads only while it waits.
- **Evidence.** 41.3k deliveries a second to 25 api processes (1,650 each) and 6.5k to 37 proxies; only 7 a second match a wait. Six recorded api processes spend 3.1–11.1% of their CPU on it: 0.055 cores each, 1.36 in all. Over 24 hours to 18:40Z the two shadow counters were equal (147,888 and 147,888, and no process differed). `subscribe_failed` was 3 and `pair_cap` 0. `publish_failed` (10.9k) and `subscription_failed` (14.8k) come almost entirely from 12-03 around 00:00–01:30Z, where Mimir has a gap; at other hours they are near zero.
- **Expected saving.** api 1.36, Redis hosts 48k × 27–51 µs = 1.3–2.4: **2.6–3.7** (CPUOPT7 said 1.9–3.2).
- **Risk and correctness.** Medium. It is the last step of a design the owner approved on 11-23. Left to check: no process older than Build A runs anywhere, no older build may be deployed later, and the timing signals of its §4.4. Waits do not change.
- **Effort** S–M: merge `perf/cpuopt7-x1-build-b-1123`, roll in the document's order. **Verify** `received` per api process falls from 1,650 to a few a second; waits stay the same. **Earlier status** open since CPUOPT7-ORIGIN §1.

### 3. Remember that a stream's permission is withdrawn (new)
- **What.** Each stream's permission is read every 30 s (`AuthorizeStream`, `model/stream_authorization_model.go:85`, from `connect/stream_authorization.go`). The code says that losing an endpoint "retires this binding permanently". So after the first "withdrawn" answer, the resident can keep it for that stream id, and stop asking until the stream leaves its list.
- **Evidence.** In the ten connect profiles the read costs 1.73 cores. Decoding a stored permission costs 0.05 (line 112), which is 10–20k a second of the 25–29k reads. The step only a live stream reaches (line 172) costs 0.03, so live streams are under 1%. So most decoded ones are withdrawn. I did not count outcomes directly; that comes first.
- **Expected saving.** 10–20k fewer reads a second: 0.7–1.5 cores in connect, 0.9–1.7 in Redis, 0.2–0.4 softirq. **1.5–3.5**, inferred. It also removes many of the reads that connect's item 6 wants to batch.
- **Risk and correctness.** Low to medium. A withdrawn stream stays withdrawn: the fence key lives at least as long as the permission (`storeStreamParticipantsUntil` extends both). One difference: if Redis lost only the fence, today's code would allow the stream again and this change would not, until the stream leaves the list. That is the safer answer, but it must be written down. Streams not bound yet must still be read every 30 s.
- **Effort** S. **Verify** first add a counter by outcome (withdrawn, not bound, missing, live). Then a fixed-clock test: a withdrawn stream is asked once, an unbound one every 30 s. Watch `MGET` a second. **Earlier status** new.

### 4. Two host trials — needs the owner (NUMA open since CPUOPT3; idle balancing new for the edges)
- **What.** (a) On one edge, make the kernel's search for work on an idle CPU cheaper. (b) On one Redis node of edge-6, bind the process to one NUMA node.
- **Evidence.** (a) `newidle balance` is 2.1 of 55.3 busy cores on edge-4 (3.8%), 1.5 of it walking control-group counters. At that share the five edges pay about 8 cores. (b) edge-6 pays 13% more per request than edge-5 (140 against 123 µs), but its CPUs are older, so I cannot tell how much is NUMA.
- **Expected saving.** (a) about half, 1–4 cores; (b) 1–2 cores. Both inferred.
- **Risk and correctness.** No answer changes, but threads may start to run later, so watch tail latency. The owner decides. Settings go in the playbooks.
- **Effort** S for a trial on one host with an automatic revert. **Verify** one host against its neighbours in the same hours: cores per packet, run-queue delay, api p99, Redis slow entries. **Earlier status** (a) CPUOPT4 saw 8.5% on a median Redis node. (b) open.

### 5. Contract-lease read without its write (R1, open since CPUOPT7; measured again)
- **What.** `ReadContractHoleLease` (`model/subscription_contract_hole.go:106`) runs a script that also deletes expired members. One `MULTI` of plain reads, checked in Go, would do.
- **Evidence.** 27.5k a second (24.3k on 11-23), 25% of all scripts. By the fit 3.6 cores in Redis and 0.7 softirq, plus 2.8 in connect.
- **Expected saving.** 25–45 µs a read (CPUOPT7's estimate): **0.7–1.2**. Benchmark first.
- **Risk and correctness.** Medium: it decides who may send. Deleting old members never removes the last one, so the answer is the same; a test over many made-up states must prove it.
- **Effort** M. **Verify** old and new agree on every state; the read changes no key. **Earlier status** open.

### 6. Script hashes instead of script text (R3, open since CPUOPT2)
- **What.** Hot scripts are sent whole (`client.Eval`). `EVALSHA` sends a short hash and repeats with the text only if Redis does not know it. `model/verify_egress_refresh_model.go:182` already does this.
- **Evidence.** Script sizes from the code times the counters: lease read 36 MB/s, lease events 11, reservation 20 (5,849 bytes, 3.5k a second), others about 5. At least 70 of the 225 MB/s Redis receives.
- **Expected saving.** **0.4–0.8** cores over Redis, network and senders, inferred (CPUOPT7 0.35–0.7).
- **Risk and correctness.** Low: the same answer, one extra round trip if a script is unknown.
- **Effort** M (many callers). **Verify** an "unknown script" reply, alone and in a pipeline, is retried with the text and never returned; bytes received. **Earlier status** open.

### 7. The open PostgreSQL list (11-23 sizes; waits for the statements snapshot)
- **What.** Lazy BEGIN (1.0–1.4), fewer round trips in a contract close (0.6–0.9; also in connect's item 5, so do not count it twice), an index for the descendant check (0.6–0.75), the debit flush names its shard (0.3–0.4), health aggregate once per export (0.2–0.5), fewer claim probes (0.2–0.4).
- **Evidence.** 44–46k transactions a second, four to six loopback round trips each, 37 connections idle inside a transaction. The 11-23 sizes are the last per-statement ones. The 12-01 fix made statements cheaper, so measure again before choosing.
- **Expected saving.** 2.9–4.4 cores if all were built, less the double count.
- **Risk, effort, verify.** As in CPUOPT7 §10.5. **Earlier status** open, all.

### 8. Two small exact Redis changes
- **Provider appearances delete only what became stale since the last write** (R5; `model/provider_appearance_model.go:275`). `HDEL` of 70 names, 10.3k a second, 30 µs each: 0.31 cores (0.12 on 12-02; the count rose 70%). Saving **0.3–0.4** with parsing and bytes (was 0.15–0.2). Test: extend `TestProviderAppearanceHashStaysBounded`.
- **Publish the shared sets only when they change** (R6; `model/egress_index.go:1187`). Little CPU, but it ends a pause of about 115 ms on node 6415 (not measured again). `SMISMEMBER` against that set costs 0.16 cores; nothing to change there.

### 9. Stop re-reading balances that ended long ago (new)
- **What.** `ReconcileNetEscrow` compares the Redis reservation counters with PostgreSQL. After the current balances it reads every ended balance, 10,000 at a time, and asks for each one whether it still has an open contract. It runs again about 5 minutes after it ends.
- **Evidence.** 324 of these reads in 675 s: 0.99 backends, 2.07 s each, 615 thousand cache hits and 5,200 disk blocks each. One run took 14 to 44 minutes on 12-03, and every run found 0 networks with a wrong counter. The table `transfer_balance` holds about 17 million rows; 2.4 million are current.
- **Expected saving.** A balance that ended has no new contracts, and once it has no open contract it never gets one again. So ended balances only need the check for a while, for example until 30 days after they end, or only those whose end fell after the previous full pass. **0.7–0.9** backends, inferred from the cost of the statement.
- **Risk and correctness.** Low if the check keeps every balance that can still have an open contract. The longest time a contract can stay open must be known first; until then, the cut-off must be longer than that. A full pass once a day keeps today's guarantee.
- **Effort** S–M. **Verify** with a test: a balance that ended 1 day ago and has an open contract is still found; one that ended a year ago and has none is not read. Watch the statement's calls and blocks read. **Earlier status** new to the statement list since 11-23; the query is from 10-05 (d6b451573).

## Data tier and hosts: checked and not worth it

- **MinIO.** The extra 2–3 cores are the file-move job and end by themselves.
- **The reaper.** It is still catching up, so slowing it saves nothing. When it is done its work should fall to the rate of new contracts (1.65k a second), about 0.9 seconds of batch time less.
- **Already declined by the owner; only new numbers:** PgBouncer over a Unix socket, a bigger pool, edge-2's reboot, skipping connection tracking (2.3 cores on edge-4 with NAT and firewall rules, about 8 on the five edges), AppArmor off (0.8 on edge-4, about 3 on the five edges).
- **Redis with one thread (`io-threads 1`).** Drops the second thread (14 of 29 cores). CPUOPT3 guessed 15–30% less; nobody measured it. It also halves the spare room: the busiest node would run at about 0.65–0.8 of a core. I agree with the earlier advice not to.
- **Fewer Redis connections** (145k, 90k of them proxies'): at most 0.2 cores.
- **Monitoring.** About one core per host at most. Dropping always-zero series would break alerts that need a series to exist.
- **edge-1's softirq** (older CPU) and **bigger network frames** (packets are 400 bytes).
- **Key-event bookkeeping in Redis.** I could not separate it from the commands' own time, and removing it would need a new way to see expired keys.

