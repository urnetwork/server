# CPUOPT21: Main's CPU in round 3 (12-21): the lb edges, Go's non-blocking I/O, and memory for CPU

This is round 3 of the CPU measurements that CPUOPT20 began (round 1 on 12-17, round 2 on 12-18). The owner asked for
it because the lb edges are still CPU-bound. The request had three parts:
- measure the CPU of the key services again: connect, the api, the proxies, mcp, the taskworker, and the services and
  dependencies around them;
- look closer at Go's non-blocking I/O on Linux;
- find out whether a little more memory, or a trade like it, buys lower CPU.

Nothing on Main was changed to make this paper. The reads were:
- **Mimir:** 51 queries from four separate measurements, sequential through one shared lock, about a second apart. The
  longest were 26 h ranges at 5-minute steps.
- **One 30 s CPU profile** of one connect process, edge-0 g2 at 07:15:53Z, through connect's loopback pprof listener.
  - Its allocation snapshot was refused by the roll gate: a hotfix roll took the deploy lock 1 s after the CPU profile
    ended.
  - The api, the proxies, the taskworker, gossip and mcp have no profile endpoint, and perf was not used this round.
    Their shares come from round 2's recordings of the 12-17 build, and say so.
- **One lb edge's host counters:** read-only `/proc`, sysfs, cgroup, sysctl and `ethtool` reads on edge-3, 07:21-07:29Z,
  with no root.
- **A local benchmark** of P-256 against P-384 ECDSA signing (Go 1.27.5, arm64).
- **Code:** server 3d6fa338e (a85d95a9a for the running build), connect 059ca46b, the quic-go fork, warp and the xops
  playbooks.

Nothing was read on edge-2 or edge-6, and no Loki query was made.

**What runs.** Every service runs the 12-20 nightly, build 2026.12.20-1129941130 (server a85d95a9a, connect 059ca46b).
It rolled 12-21 01:36-04:09Z: the connect processes started 02:56-04:06Z, the others 01:36-02:46Z. The nightlies since
round 2 carried these CPU items:

| Nightly | On Main by | CPU items it carries |
|---|---|---|
| 12-18 | 12-19 05:10Z | the proxies' cold hold (CPUOPT20) |
| 12-19 | 12-20 02:15Z | • connect's packet allowance keeps a positive lease 30 s (CPUOPT20 item 1);<br>• the Redis `expire` change (item 11);<br>• Mimir's processors (item 6);<br>• removal notices build B (item 5) |
| 12-20 | 12-21 04:09Z | • the api's weighted selection reads each weight once (item 9);<br>• removal notices build C;<br>• connect's key-event merge and resync (item 7);<br>• gossip's runtime settings (item 12);<br>• the proxies' network list by known ids (item 17);<br>• the debit flush in pages;<br>• the provider exemption: about 31k more provider connections on connect |

**What else is running.**
- Two host trials run on lb edges, and their results are their own reports' to give:
  - the CPU trials on edge-4: idle balancing from 12-19 23:04Z to 12-20 23:04Z, and NUMA balancing off since 12-21
    00:23Z;
  - the performance governor on edge-1 since 12-20 00:15Z.
- A PostgreSQL backup copy runs on edge-6 from about 12-20 17:30Z, adding 45-50 system cores while it runs.
- A hotfix roll began at 07:16Z. It may revert the provider exemption today.

**Hosts** appear as short labels (edge-0 to edge-8). The two proxy-only hosts are "proxy host 1" and "proxy host 2".
The six services edges (edge-0, 1, 3, 4, 7 and 8) are the lb edges: each runs the lb, which is connect's lb_alt front
inside the connect processes. No nginx runs on Main's lb edges.

**A core** is one CPU busy all the time; on the hyperthreaded hosts, one logical CPU. "Measured" means a counter or a
profile share. "Inferred" means a model, or an estimate from a share.

## The short version

- **Main ran on 434.8 busy cores over the day** (12-20 07:10Z to 12-21 07:10Z), against 310.2 in round 2's hour n2.
  - Without edge-6 and its backup copy, it is 381.4 cores against 291.6: **+31%**.
  - Almost all of that is load. H1 clients rose 29% (252k → 325k), exchange connections 40%, proxy devices 40%, api
    requests 21% and PostgreSQL commits 11%.
- **Per unit of work, the main services are flat since round 2.**
  - connect: +3% per H1 client, −6% per exchange connection, +1% per frame.
  - proxy: +5% per device, −5% per window client.
  - api: +5% per request.
  - **edge-2 is not flat.** It spends 1.37 ms of CPU per commit against 1.15 (+19%), and PostgreSQL's active time went
    from 27 to 84 s a second. It is not an lb edge, but it is the host nearest its limit: 0.77 of its CPUs over the day,
    with a 5-minute peak of 0.93.
- **The lb edges are CPU-bound, as the owner said.**
  - The five older ones (edge-0, 1, 3, 4, 7) run at **0.63-0.70 of their logical CPUs over the day**, 0.60-0.75 in
    every hour, with 5-minute peaks of 0.75-0.78. edge-8 runs at 0.37.
  - They are hyperthreaded. At these shares a physical core is occupied about 90% of the time (inferred).
  - The symptoms are measured. On edge-3, 17.6 threads wait for a CPU on average, and CPU pressure ("some") is 15.7%.
    connect's scheduler latency p99 is 9-10 ms on most lb edges, and 53 ms on edge-1.
  - Nothing is quota-limited or throttled.
- **The busiest lb edge is edge-1.** It runs at 0.70 over the day and never under 0.67 in any hour. It has the longest
  waits, the highest cost per unit and the least memory. edge-0 carries the most cores (60.1 of 96).
- **What uses an lb edge's CPU.**
  - connect, with the lb front inside it, is about half of the busy time; the edge proxies are a third or more.
  - A third of all busy time is in the kernel (system and softirq), most of it on those processes' sockets and wake-ups.
  - The kernel's packet path has slack: no drops, no squeeze. What is short is CPU itself.
- **Since round 2:**
  - The 12-20 nightly ended a key-event cascade that the 12-19 build ran. The cascade cost about 5 connect and 4 Redis
    cores on the day's mean, and 18 in its peak hour.
  - The api's weighted selection and the proxies' network list saved **1.9 api cores** (−8% per request).
  - The 30 s packet allowance delivered about half of its estimate. Lease reads fell 28%, against 60-80% expected. That
    is worth about 1.8 connect and 1.5 Redis cores, against 4.5-7.
  - gossip's runtime settings cut its GC from 0.24 to 0.03 cores.
  - The warp unit poll fix is live.
  - One cost grew: **connect's timer heap walk tripled** on the profiled block (1.3% → 4.1%).
- **Go's non-blocking I/O, the owner's question.** The cost comes **per wake-up, not per byte.**
  - 43% of connect is the runtime coordinating goroutines: channels and `select` 11.8%, the scheduler 10.3%, timers
    7.5%, plus futex, epoll and sync.
  - 23% is socket system calls.
  - The bytes themselves cost little: AES-GCM is 0.9% and copying 1%. A socket call moves 450-720 bytes.
  - What cuts it is fewer or cheaper wake-ups: the timer walks (2.5-5.4 cores), NIC interrupt moderation (2.5-6) and
    fewer processors in the proxies (1.5-3.5).
  - UDP GSO and GRO, and splice, were checked: nothing to gain.
  - An event loop or io_uring for the exchange could save up to 5-9 cores in theory. It is a large, risky rewrite. It is
    not proposed; if the owner wants it, a benchmark comes first.
- **Memory for CPU.**
  - The lb edges keep 509-835 GiB available at their daily minimum, so memory is the cheap resource there.
  - GC is 13.9 cores in the hour.
  - The best trades: the edge proxies at GOGC 300 (**4.3 cores**, +45 GB an edge), and connect without the forced GC
    cycle (**3.5**, +45-80 GB an edge).
  - **A correction to CPUOPT20:** connect runs GOGC 100, not 500. Its GC is the runtime's forced two-minute cycle, so
    no GOGC value changes it.
  - Bigger socket or copy buffers do not cut I/O CPU here.
- **Recommendations** (see "Recommendations" for the detail):
  - **Do now:** about **8-12 cores** fleet-wide, 1.6-2.2 on edge-1.
  - **Trials,** one edge or block at a time: about **8-14 more**, 1.5-2.5 on edge-1.
  - **The owner's decisions:**
    - a plaintext internal hop for our own proxies (3-6);
    - FP2 liveness verdicts kept 10 s (0.8-1.5);
    - a short cache of the revocation check (0.6-1.4);
    - shared ticket keys before any P-384 web certificate;
    - kernel mitigations (8-14), which this paper does not recommend turning off.
  - The do-now and trial items together would take edge-1 from 0.70 to about 0.64-0.66 of its CPUs. Moving part of its
    load to edge-8 would take it lower.

## How it was measured

| Window | Hours (Z) | Build | Use |
|---|---|---|---|
| n2 (CPUOPT20 round 2) | 12-17 23:18 – 12-18 00:18 | 12-17 nightly | the baseline, from round 2's outputs, not re-read |
| D2 | 12-19 05:10–07:10 | 12-18 nightly | before the 12-19 nightly; the same clock hours as D1 and D0 |
| D1 | 12-20 05:10–07:10 | 12-19 nightly | before the 12-20 nightly |
| B | 12-20 17:30–19:30 | 12-19 nightly | the old busy hours |
| D0 | 12-21 05:10–07:10 | 12-20 nightly | after the 12-20 nightly; processes 1-3.5 h old |
| **the day** | **12-20 07:10 – 12-21 07:10** | both (the roll inside) | hosts, services and work units |
| **r3** | **12-21 06:20–07:20** | 12-20 nightly | GC, memory, caches and pools; no process started inside it |
| the profile | 12-21 07:15:53–07:16:23 | 12-20 nightly | connect edge-0 g2: 30 s, 7.3 cores, 219 s of samples, no GC cycle in it |

**Four measurements** made this paper. Each wrote its own part, and this paper joins them:
- **the fleet:** host CPU by mode, services per host, work units, per-unit cost, hourly peaks, memory headroom, the
  edge-3 host reads;
- **the profile:** connect's CPU by bucket and code path, against round 2's profile of the same block; the other
  services from round 2's recordings;
- **the I/O review:** Go's I/O paths in code and config, socket call and frame counts, the lb front's TLS and upstream
  counters, the kernel and NIC on edge-3;
- **the memory trades:** GC, heaps and settings per process; host memory; caches and pools by result.

**Per unit of work.** Raw cores across different hours are never compared. Each service is priced by its own work:
- connect by H1 clients, residents, exchange connections and frames;
- the proxies by live devices, window clients and user bytes;
- the api by requests;
- edge-2 by commits;
- Redis by commands.

**From shares to cores.**
- A profile share becomes cores by scaling one block's share to the fleet's connect CPU. That is inferred: one block
  stands for 30.
- **The busiest lb edge here is edge-1.** Where a part sized an item on edge-0, this paper rescales it to edge-1 by
  edge-1's share of the work the item follows:
  - connect: 23.8 of 150.8 cores;
  - the edge proxies: 19.4 of 84.3 cores;
  - NIC packets: 0.72 of 5.19 Mpps.

### Where the parts disagree, and what this paper uses

| Number | The parts say | This paper uses | Why |
|---|---|---|---|
| The busiest lb edge | fleet and memory: edge-1. I/O: edge-0. Profile: edge-4 at 07:15Z | **edge-1** | edge-1 has the highest share over the day (0.70), the highest or equal-highest in every hour, the longest scheduler waits and the least memory. edge-0 has the most cores (60.1 of 96), and edge-4 led one 5-minute read |
| The edge proxies' GC trade | fleet: GOGC 400, 5.0-5.4 cores, +100 GiB an edge. Memory: GOGC 300, 4.3 cores, +45 GB | **GOGC 300, 4.3** | At GOGC 300 the GC interval already meets the forced two-minute cycle, so 400 adds memory and saves nothing more. The fleet's figure scaled the api's −73%, which ignores that floor |
| The taskworker's GC | CPUOPT20: GOGC 200, 0.3-0.4. Fleet: 0.4-0.55. Memory: GOGC 400, 0.57 | **GOGC 400, 0.57** | the memory part's per-process model |
| NIC queues and interrupts on edge-3 | fleet: 72 queues at 8.8k interrupts a second each; 631k interrupts for 491k received packets. I/O: 216 queues; 610k interrupts for 413k received and 406k sent | **216 queues** (three ports of 72), about 2.9k interrupts a second each; **0.7-0.8 received packets per interrupt**, about 0.75 interrupts a packet both ways | The raw read shows three ports of 72 queues; the fleet part counted one port's. The interrupt rates are two reads two minutes apart, and the packet counts come from different counters (softnet, IP, NIC) |
| NIC interrupt moderation | fleet: 3-6 cores (0.5-1 an edge). I/O: 2.5-6 (edge-0 0.5-1.2) | **2.5-6; edge-1 0.35-0.8** | The I/O part sized it; edge-1's figure is scaled by packets |
| The timer heap walks | profile: 2.5-5.4 (edge-0 0.5-1.1). I/O: 2.5-5 (edge-0 0.6-1.0) | **2.5-5.4, counted once; edge-1 0.4-0.85** | They are the same item |
| What P-384 web certificates would add | I/O: +1.3-2.3 cores (the profile's signing share, 0.17%, × 6-10). Memory: +0.3-0.9 (887 full handshakes a second × several hundred µs) | **+0.3-2.3**, and the check that narrows it | The profile's signing samples (0.38 s in 30 s, all in TLS 1.3 server handshakes) are about 8 times what the handshake count and the benchmark predict. Either the profiled block signed far above its share in those 30 s, or signing on the edges costs more than on arm64. A benchmark on an edge-class CPU settles it. The recommendation is the same either way |
| connect's GC | profile 5.35 (30 min), memory 5.36 (r3), fleet 5.58 (the day) | **5.4-5.6** | different windows |
| The proxies' GC | memory: 7.26 in r3 (edges 6.72). Fleet: 7.75 over the day | r3's for the trade's model, the day's for shares | different windows |
| What the 30 s allowance delivered | profile: "1-2 of 4.5-7" (reads −28%). Fleet: 1.8 connect and 1.5 Redis, net of the cascade (fit) | **about 1.8 connect + 1.5 Redis, about half** of the 4.5-7 expected | The profile set connect's part against the all-in estimate. Round 2 split it: connect 1.8-2.4, Redis 2.5-3.4, softirq 0.4-1.0. So connect's part landed at its low end, and Redis's at under half |
| Context switches and IPIs on edge-3 | fleet: 789k and 53k a second. I/O: 892k and 58k | **0.79-0.89M and 53-58k** | two reads two minutes apart |
| The fleet's growth "without the backup copy" | fleet: "about 381, +31%" | **381.4** (all hosts less edge-6) against n2's 291.6 less edge-6: +31% | This states what the fleet part compared |
| Socket system calls in connect | profile 23.3% (exclusive buckets). I/O 24.2% (all socket calls, cumulative) | both, labelled | different methods |
| Memory headroom | fleet: the day's minimum (edge-1 509 GiB). Memory: the busy hours' minimum (513) | **the day's minimum** | the lower, safer figure |

## Before and after since round 2

Busy cores by window (Mimir, `node_cpu_seconds_total` and `process_cpu_seconds_total`):

| Window | All hosts | connect | proxy | api | taskworker | gossip | mcp | edge-2 | Redis |
|---|---|---|---|---|---|---|---|---|---|
| n2: 12-17 23:18 – 12-18 00:18 | 310.2 | 113.6 | 62.8 | 18.8 | 11.4 | 2.59 | 0.06 | 55.8 | 25.2 |
| D2: 12-19 05:10–07:10 (12-18 build) | 377.0 | 135.9 | 75.6 | 20.3 | 11.7 | 1.78 | 0.06 | 64.0 | 27.4 |
| D1: 12-20 05:10–07:10 (12-19 build) | 432.5 | 154.6 | 95.8 | 25.3 | 11.4 | 1.74 | 0.07 | 72.4 | 33.9 |
| B: 12-20 17:30–19:30 (12-19 build, busy) | – | 154.5 | 93.4 | 25.5 | 11.4 | 1.67 | 0.06 | 71.8 | 31.3 |
| D0: 12-21 05:10–07:10 (12-20 build) | 448.4 | 148.6 | 95.3 | 21.9 | 11.2 | 1.84 | 0.06 | 76.0 | 29.3 |
| **the day** | **434.8** | **150.8** | **92.3** | **23.8** | **11.4** | **2.03** | **0.06** | **73.5** | **31.4** |

The all-hosts column includes edge-6's backup copy from about 12-20 17:30Z (edge-6: 18.6 cores in n2, 53.4 over the
day).

**Per unit of work:**

| Part | n2 | D1 (12-19) | D0 (12-20) | the day | Unit |
|---|---|---|---|---|---|
| connect load | 252k; 449k; 948k | 337k; 599k; 1,404k | 352k; 603k; 1,333k | 325k; 574k; 1,330k | H1 clients; residents; exchange connections |
| connect | 0.451 | 0.459 | 0.422 | **0.465 (+3%)** | thousandths of a core per H1 client |
| connect | 0.120 | 0.110 | 0.111 | **0.113 (−6%)** | cores per 1k exchange connections |
| connect | 85.7 | 87.7 | 85.0 | **86.5 (+1%)** | cores per million frames a second |
| connect's Redis reads | 0.158 | 0.231 | 0.123 | 0.194 | per resident a second |
| key-event resubscribes | 0.005 | 1.14 | 0.00 | 0.70 | a second |
| proxy load | 63.0k; 134k | 93.8k; 222k | 89.3k; 208k | 88.0k; 207k | live devices; window clients |
| proxy | 0.997; 0.469 | 1.022; 0.431 | 1.066; 0.459 | **1.049; 0.445 (+5%; −5%)** | cores per 1k devices; per 1k window clients |
| api | 2.81 at 6,672 a second | 3.04 at 8,335 | 2.76 at 7,961 | **2.94 at 8,097 (+5%)** | thousandths of a core per request a second |
| edge-2 | 1.15 at 44.7k a second | 1.32 at 50.7k | 1.39 at 50.4k | **1.37 at 49.6k (+19%)** | ms of CPU (user + system) per commit |
| PostgreSQL active time | 26.7 | 87.9 | 87.1 | 84.3 | seconds a second |
| Redis | 23.1 at 1,090k a second | 25.1 at 1,350k | 23.4 at 1,250k | 24.6 at 1,276k | µs of CPU per command |

- **n2 to now:** the fleet grew 23-40% in every load unit. Per unit, connect moved −6..+4%, the proxies −5..+5% and
  the api +5%. GC grew with the heaps: connect's from 3.7 to 5.6 cores.
- **edge-2:** +19% per commit, and PostgreSQL's active time is 3.2 times n2's. PgBouncer's waiting clients averaged 33
  over the day and 190 in the 10:00Z hour. Across the 12-20 nightly, at the same clock hours, active time was flat
  (87.9 → 87.1 s a second) and CPU per commit rose 5%. The database's own review owns the cause.
- **The 12-19 nightly ran a key-event cascade** from 12-20 02:15Z. Resubscribes rose from 0.005 to 1.14 a second, and
  connect's Redis reads per resident from 0.166 to 0.231.
  - A load model of the 12-19 build (5-minute points, 12-20 05:10Z to 12-21 01:30Z) prices it. connect follows
    exchange connections, frames and resubscribes (R² 0.97): **5.1 cores at the mean**, 10.5 in the 10:00Z hour.
  - Redis follows residents and resubscribes (R² 0.94): **3.9 cores at the mean**.
  - The 12-20 nightly ended it: 0.00 resubscribes since the roll.

### What round 2's items delivered

| Round-2 item | Expected | Measured | Verdict |
|---|---|---|---|
| 1. Packet allowance: a positive lease kept 30 s (12-19) | 4.5–7 | positive lease reads 33.7k → 24.2k a second (−28%) at the same clock hour; `ReadContractHoleLease` 2.63% → 2.26% of the block; about 1.8 connect and 1.5 Redis cores net of the cascade (fit; the profile says 1–2 connect) | **partly**: about half. The cache is held until the lease's own validity ends, so how long the writers make leases valid caps it (see the ranked list, item 9) |
| 2, 3. Idle balancing and NUMA balancing trials | 3.5–5; 3–4 | running on edge-4 | the trials' own reports |
| 4. The warp unit restarts (poll without `sudo`) | 2.1–3.7 | no `docker` or `sudo` children in edge-3's census; all warpctl units 0.024 cores for 32 processes. The packet-free residual on the five Grafana edges fell from about 7.0 to 5.7 cores (inferred) | **delivered** |
| 5. Removal notices builds B (12-19) and C (12-20) | 1.6–3.3 | live; Redis fell 33.9 → 29.3 cores (−14%) from D1 to D0 at −7% commands, but that includes the cascade's end | **live, not split** |
| 6. Mimir's processors (12-19) | 2–3 | one 20 s census read Mimir at 1.33 cores on edge-3 (n2: 0.81–0.97); the residual fell (item 4) | **not measured** separately |
| 7. connect's key-event merge and resync (12-20) | 2–4 in a surge hour | resubscribes 1.14 → 0.00 a second; Redis reads per resident −47%; the cascade's 5.1 connect and 3.9 Redis cores at the mean are gone | **delivered** |
| 8. Exchange deadlines with slack | 1.0–1.5 | – | **declined** by the owner (12-18) |
| 9 and 17. The weighted selection; the proxies' network list (12-20) | 0.8–1.3 api; 0.5–0.9 edge-2 | api −1.9 cores (−8%) against its request model (R² 0.60); edge-2's part not split | **delivered** in the api |
| 10. GOMAXPROCS 2 on one edge proxy block | 1–2.5 | not run | owner; re-sized below |
| 11. connect's dropped `expire` events (12-19) | 0.9–1.8 | not measured this round | open |
| 12. gossip's runtime settings (12-20) | 0.5–0.7 | GC 0.24 → 0.03 cores; the total (1.74 → 1.84) is burst noise | **delivered** for GC |
| 18. Score-page cache 256 MiB | 0.3–0.65 | still 64 MiB, full | open; re-sized below |
| 21. Probe tunnels' DoH without P-384 | 0.35–0.55 | not built | open |
| 22. taskworker GOGC 200 | 0.3–0.4 | not built: GOGC 100 | open; re-sized below at GOGC 400 |
| 26. A fresh connect PGO profile | 0–1.3 | `cli/connect/default.pgo` is still the 12-04 profile | open |
| The provider exemption (12-20, new) | – | +30.7k provider connections and +15k H1 clients; 0–3 connect cores (inferred, about 0.1 thousandths of a core per provider connection against 0.46 for an average H1 client) | small; a hotfix may revert it |

## Where the CPU goes now

### By service

| Part | Cores, the day (n2) | Largest pieces |
|---|---|---|
| connect and its lb_alt front (30) | **150.8** (113.6) | the runtime coordinating goroutines 43% (channels and `select` 11.8%, the scheduler 10.3%, timers 7.5%, futex, epoll, sync); socket system calls 23%; application code 15%; crypto 4.5%; GC 3.6%. All-in: Redis client 7.9% (the packet allowance's lease read 2.3%), the lb front 9.4%. 34% of connect's CPU is in the kernel |
| proxy (70: 50 on the edges, 20 on the proxy hosts) | **92.3** (62.8) | round 2's recordings: the scheduler about 25%, system calls 21–25%, TLS 11.3%, NUMA hinting faults 5.3%. This round's counters: GC 7.8–8.4% |
| edge-2: PostgreSQL and PgBouncer | **73.5** (55.8) | PostgreSQL about 64 and PgBouncer about 8–9 (inferred from round 2's censuses); 1.37 ms per commit |
| Redis (48 nodes on edge-5 and edge-6) | **31.4** (25.2) | 1.28M commands a second at 24.6 µs each. HMGET 32.7k a second, 13.4k of them revocation checks; ZMSCORE 24.3k a second for the FP2 liveness reads (0.80 cores of command time) |
| api (30) | **23.8** (18.8) | round 2's recordings: `/connect/control`, find-providers2 (its weighted selection has since shipped), the Redis client, Go maps 12.7%. GC 2.1% |
| taskworker (12) | **11.4** (11.4) | round 2's recordings: the probes; P-384 in the probes' DoH handshakes 6.4%. GC 6.6% |
| the hosts' own work on the lb edges | 1.7–2.3 an edge (edge-8 0.9) | the monitoring stack, warp, dockerd and softirq not charged to a process; edge-3's census: Mimir 1.33, Grafana and its warp unit 0.30, dockerd 0.06 |
| gossip (6), mcp (30) | 2.03, 0.06 (2.59, 0.06) | gossip's GC 19% → 1.7% since its runtime change |
| MinIO | 0.42 (1.43) | round 2's object-move batch has ended |

### The lb edges

The day, per host (cores; shares of logical CPUs):

| Host | CPUs | Busy (share) | Peak hour; 5-min max | connect | proxy | api | taskworker, gossip, mcp | the rest | system + softirq share | connect p99 wait | MemAvailable min, GiB |
|---|---|---|---|---|---|---|---|---|---|---|---|
| edge-0 | 96 | 60.1 (0.63) | 0.69; 0.72 | 32.7 | 16.7 | 5.9 | 2.6 | 2.3 | 34% | 8.7 ms | 687 |
| **edge-1** | 72 | **50.7 (0.70)** | **0.75; 0.77** | 23.8 | **19.4** | 3.8 | 1.9 | 1.7 | 34% | **53.4 ms** | **509** |
| edge-3 | 72 | 49.4 (0.69) | 0.73; 0.78 | 25.5 | 16.2 | 3.8 | 2.2 | 1.8 | 33% | 9.7–9.8 ms | 753 |
| edge-4 | 72 | 48.5 (0.67) | 0.73; 0.76 | 24.5 | 15.9 | 3.6 | 2.2 | 2.2 | 32% | 9.7–9.8 ms | 691 |
| edge-7 | 72 | 47.4 (0.66) | 0.72; 0.75 | 23.7 | 16.1 | 3.6 | 2.2 | 1.8 | 33% | 9.7–9.8 ms | 750 |
| edge-8 | 72 | 27.0 (0.37) | 0.43; 0.47 | 20.5 | – | 3.1 | 2.5 | 0.9 | 38% | 0.3 ms | 835 |

The p99 wait is Go's runnable-to-running latency, the hourly p99's median over the day. The edge proxies wait 34-42 ms
at p99 on edge-0, 3, 4 and 7, 58 ms on edge-1, and 2 ms on the proxy hosts.

**Why 0.66-0.70 of the logical CPUs is CPU-bound.**
- **Hyperthreading.** edge-3 has two 18-core Xeon Gold 6154 (72 logical CPUs, two NUMA nodes). Over 13.8 s, every
  logical CPU was 62-83% busy and none over 90%. A physical core was occupied 74-100% of the time, about 90% if its two
  siblings' busy times are independent (inferred). The idle third of the logical CPUs is hyperthreading capacity,
  worth a fraction of a core each.
- **Waits.** On edge-3:
  - the run queue held 17.6 waiting threads on average (443k time slices a second, about 40 µs each);
  - CPU pressure "some" was 15.7%, "full" 0;
  - connect's cgroups showed "some" 4-5% and "full" 3%, the proxies' 0.4-0.7%;
  - every service has `cpu.max` "max", and `nr_throttled` is 0.
- **The day is flat.** The five older edges never fell under 0.56 in any hour, and edge-1 never under 0.67. The highest
  hour, 12-20 10:00Z, carried the day's load peak (351k H1 clients, 1.49M exchange connections, 97.5k proxy devices)
  and the cascade's peak. The old 17:30-19:30Z busy hours are no longer the top.

**edge-1 is the busiest and the dearest.**
- It is the dearest per unit of work:
  - connect: 0.121 cores per 1k exchange connections, against 0.110-0.117 elsewhere;
  - the proxies: 1.31 cores per 1k devices, against 1.07-1.12;
  - the kernel: 8.7 µs of softirq a packet against 6.7-7.2, and 14.8 system cores per Mpps against 11.1-11.8.
- It was as dear in n2, so its NIC or platform likely differs. That was not read.
- **connect's p99 wait on edge-1 is 53 ms, five times the other edges'.** It was about 10 ms there on 12-17. The
  performance governor has run on edge-1 since 12-20 00:15Z. Whether the two are related is for that trial to check.
- edge-0, with 96 CPUs, is as cheap per unit as edge-8, so busy alone does not set the price. edge-1 is the outlier.

**The kernel's share** (the day; physical NIC packets in and out):

| Host | Mpps | Gb/s | conntrack entries | softirq µs a packet (n2) | system cores per Mpps (n2) | busy cores per Gb/s |
|---|---|---|---|---|---|---|
| edge-0 | 1.110 | 4.00 | 440k | 7.19 (6.88) | 11.1 (11.3) | 15.0 |
| edge-1 | 0.724 | 2.71 | 312k | **8.72 (9.42)** | **14.8 (15.6)** | **18.7** |
| edge-3 | 0.898 | 3.29 | 344k | 6.79 (6.76) | 11.5 (11.6) | 15.0 |
| edge-4 | 0.875 | 3.25 | 338k | 6.75 (6.63) | 11.2 (11.2) | 14.9 |
| edge-7 | 0.831 | 3.08 | 332k | 6.74 (6.47) | 11.8 (11.8) | 15.4 |
| edge-8 | 0.748 | 2.37 | 267k | 5.49 (5.14) | 8.1 (7.5) | 11.4 |

- **The mode split.** The lb edges spend 32-34% of busy time in system and softirq (edge-8 38%): 95 of 283 cores. The
  five older edges are 66-68% user, 20-21% system and 12-13% softirq, the same shares as in n2. Per packet the kernel
  is flat since n2.
- **Inside the processes.** connect spends 34% of its CPU in the kernel (28-37% a process), the proxies 18-29% and the
  api 28-31%. Here, system time includes softirq run in the process's context.
- **edge-3's counters,** two reads at 07:21Z and 07:23Z:

  | Counter | Rate |
  |---|---|
  | packets | 413-491k received and 406-464k sent a second, by counter |
  | softnet | no drops, 0.1 squeezes a second; ksoftirqd idle |
  | NIC interrupts | 610-631k a second on 216 queues |
  | context switches | 0.79-0.89M a second; the Go services' share is about 434k |
  | function-call IPIs | 53-58k a second, mostly cross-CPU wake-ups (inferred) |
  | local timer interrupts | 215-230k a second |
  | TCP | retransmits 0.12-0.18% of segments |
- **The lb process or the kernel?** The lb process. connect, with lb_alt, is 52% of edge-3's busy time and the proxies
  33%. The kernel's packet path has slack. Two kernel costs follow the Go runtime rather than the packets: the context
  switches and the IPIs. The services' processors add up to about 236 on a 72-CPU edge:

  | Service | Processes on an edge | Processors each |
  |---|---|---|
  | connect | 5 | 20 |
  | proxy | 10 | 4 |
  | api | 5 | 8 |
  | mcp | 5 | 8 |
  | taskworker | 2 | 4 |
  | gossip | 1 | 8 |
- **The lb front's own work.** Over the day, the lb edges' fronts served:
  - 1.3-2.5k requests a second per edge (10.2k fleet-wide, 9.4k of them to the api);
  - 243-418 TLS handshakes a second per edge;
  - 52-104 QUIC connections a second per edge.

  The front's CPU is inside connect. In the profile, stacks through the front's code are 9.4% of connect, including the
  TLS reads of H1 clients. Its own code alone is 0.7%.

### connect, from today's profile

Exclusive buckets: each sample counts once, in the first bucket that matches walking up from the leaf. Shares are of
non-GC CPU. Fleet and edge-1 cores scale the block's shares (inferred).

| Group | Bucket | Share | Fleet cores | edge-1 cores |
|---|---|---|---|---|
| **Socket system calls and the netpoller (33.1%)** | write (TLS and plain socket writes, writev) | 14.5% | 20.9 | 3.3 |
| | read | 7.4% | 10.7 | 1.7 |
| | futex (threads sleeping and waking) | 3.3% | 4.7 | 0.7 |
| | epoll_wait | 2.8% | 4.1 | 0.6 |
| | netpoller park and ready, `net/poll` | 2.4% | 3.4 | 0.5 |
| | usleep and osyield (spinning threads, sysmon) | 1.6% | 2.3 | 0.4 |
| | sendmsg (QUIC), recvfrom, connect, accept, close, epoll_ctl | 1.4% | 2.0 | 0.3 |
| | clock reads | 1.1% | 1.5 | 0.2 |
| **Scheduler, timers, channels, sync (22.9%)** | channels and `select` | 11.8% | 17.1 | 2.7 |
| | scheduler code (`findRunnable`, `stealWork`, `runqgrab`, its lock) | 10.3% | 14.9 | 2.3 |
| | timers (the heap walk 4.1%, checks, runs) | 7.5% | 10.8 | 1.7 |
| | sync (mutex, pool) | 3.3% | 4.8 | 0.8 |
| | context (`cancelCtx.Done`, `Err`) | 1.7% | 2.5 | 0.4 |
| **Application and the standard library (30.4%)** | server connect | 5.7% | 8.3 | 1.3 |
| | the connect library | 4.7% | 6.8 | 1.1 |
| | Go maps | 2.5% | 3.6 | 0.6 |
| | io, bufio, bytes, strings | 2.0% | 2.9 | 0.5 |
| | server model, session and other | 1.1% | 1.6 | 0.3 |
| | the lb front's own code | 0.7% | 1.0 | 0.2 |
| **Crypto (4.5%)** | TLS record layer | 1.3% | 1.8 | 0.3 |
| | AES-GCM | 0.9% | 1.4 | 0.2 |
| | quic-go | 0.9% | 1.3 | 0.2 |
| | X25519 and P-256 key exchange; ML-KEM | 0.8% | 1.1 | 0.2 |
| | hashes; ChaCha20-Poly1305; signatures | 0.7% | 0.9 | 0.1 |
| **Memory (5.1%, plus GC)** | GC (runtime counter, 30 min) | 3.6% of the fleet's connect | **5.35 measured** | 0.9 |
| | malloc | 2.0% | 2.9 | 0.5 |
| | stack growth | 1.4% | 2.0 | 0.3 |
| | memmove; memclr | 1.7% | 2.4 | 0.4 |
| **Dependencies' own code (3.7%)** | go-redis 1.5%, Prometheus 0.7%, pgx 0.7%, net/http and h2 0.7%, glog 0.1% | 3.7% | 5.3 | 0.8 |
| **Encoding (0.4%)** | binary, JSON, protobuf | 0.4% | 0.6 | 0.1 |

- **All-in shares** overlap: a sample counts for every pattern in its stack.
  - The H1 client handler 20.5%, the exchange 19.7%, the residents 16.2%, TLS 14.8%, the lb front 9.4%, Redis 7.9%,
    PostgreSQL 3.2%, `SetDeadline` 2.5%, QUIC 2.0%.
  - The runtime: `findRunnable` 20.5%, `stealWork` 7.0%, `timers.check` 5.75%, `timers.adjust` (the heap walk) 4.1%,
    `netpoll` 3.2%, `mallocgc` 3.5%.
- **The code behind the biggest buckets** (server a85d95a9a and connect 059ca46b, both `v2026/`):
  - **Socket writes, 14.5%.**
    - TLS writes to H1 clients, 6.0%: the H1 writer loop in `connect/transport.go` → `writeConnectH1UserReadyBatch` →
      `crypto/tls.(*Conn).Write` → write(2). Each `tls.Conn.Write` is one record and one write call.
    - Exchange writes, 6.3%: the exchange writer in `connect/resident.go` → `ExchangeBuffer.WriteMessage(s)` →
      write(2), or `writevFrames` → writev(2).
    - Redis 1.4%; PostgreSQL 0.5%.
  - **Socket reads, 7.4%:** the exchange reader (`ExchangeBuffer.ReadMessage` through a 64 KiB bufio) 3.2%, TLS from H1
    clients 2.7%, Redis 1.1%.
  - **Channels and `select`, 11.8%.** The blocking selects of the hot loops make most of it: the H1 writer, the exchange
    writer, the connect library's `ForwardSequence.Run`, `MultiRouteSelector`, the local transport pump and the
    residents' forward handling. 42% of `chansend` is reaching a parked receiver (`waitq.dequeue`): a cache miss on
    every hand-off.
  - **Redis all-in, 7.9%:** the packet allowance's `ReadContractHoleLease` 2.0%, pipelines and pub/sub 2.4%,
    `GetResidentForClient` 1.0%, session authority 0.7%. Building EVALSHA arguments alone is 0.5%.
  - **PostgreSQL all-in, 3.2%:** `contractExpiryContinuationTx` 1.2%, `admitContractCloseReport` 0.9%.
- **Changes since round 2, on the same block** (edge-0 g2, 12-17 build → 12-20 build; round 2's shares without its GC
  cycle):

  | Path | Round 2 | Now |
  |---|---|---|
  | `timers.adjust` (the heap walk) | 1.47% | **4.14%** |
  | `timers.check` | 3.28% | **5.75%** |
  | `findRunnable` | 19.5% | 20.5% |
  | `selectgo` | 9.1% | 9.3% |
  | `ReadContractHoleLease` | 2.63% | 2.26% |
  | `GetResidentForClient` | 0.76% | 0.99% |
  | `contractExpiryContinuationTx` | 0.99% | 1.23% |

  The hours differ: round 2 was in a surge's tail, today's capture a quiet morning hour. So only large moves count.
  The heap walk is the one large move (see "Timers and socket deadlines").
- **What drives connect's GC** (round 2's allocation snapshot, the same block; today's was refused):
  - The residents' 4096-slot channel buffers are **35% of the sampled live heap**, and all of it is pointer-bearing:
    `addTransportWithEdge` makes two per transport and `addForwardWithReceive` one per forward. They are 16% of
    allocated bytes.
  - Then: the exchange's bufio readers (12.7% of the live heap), TLS handshakes (12.5% of allocated bytes), database
    transactions 8.5%, Redis 7.8%, and contexts and timers with deadlines about 7%.

### The proxies, the api, the taskworker, gossip and mcp

None of them has a profile endpoint. Round 2's 30 s recordings of the 12-17 build are the newest shares. They predate
the weighted selection, gossip's runtime change, the proxies' network list, removal notices B and C, the 30 s lease and
the provider exemption.

| Group (exclusive) | api, edge-0 g4 | proxy, edge-7 g4 | taskworker, edge-0 g1 | gossip, edge-0 g1 |
|---|---|---|---|---|
| system calls and the netpoller | 25.0% (futex 6.6, write 5.5, usleep 4.8) | 24.7% (futex 6.7, write 5.5, usleep 4.5) | 21.6% | 33.2% (read 10.3) |
| crypto | 4.3% | 3.9% | **10.7%** (P-384 in the probes' DoH 6.4) | 6.1% |
| GC and memory | 13.4% | 15.9% (GC 8.1) | 15.1% | **26.8%** (GC 19.0, before its change) |
| scheduler, timers, channels, sync | 8.5% | 11.2% | 9.7% | 18.7% |
| encoding | 3.5% (JSON 2.8) | 1.2% | 1.2% | 1.5% (protobuf) |
| application and libraries | 45.4% (Go maps 12.7, the weighted selection) | 43.1% (the connect library 20.9) | 41.8% (the connect library 18.5) | 13.6% |

**This round's counters for them:**
- the proxies' GC is 7.8% of the edge proxies (8.4% in the busy hour);
- the taskworker's GC is 6.6%, the api's 2.1%;
- gossip's GC went from 12.9% (12-20 busy hour) to 1.7% after its change;
- mcp uses 0.06 cores for 30 processes. Its recording had 13 samples, so there is nothing to rank.

## Go's non-blocking I/O on Linux

This section answers the owner's question: **where Go's I/O model spends our CPU, and what would cut it.**

### How a socket read and write work in Go

- Go's `net` puts every socket in non-blocking mode. It registers each with one edge-triggered epoll set per process:
  the netpoller.
- **A `Read` tries `read()` first.** If the socket is empty (EAGAIN), the goroutine parks. Then:
  - a thread that has run out of work, or sysmon every 10 ms, calls `epoll_wait` and readies the goroutine;
  - if a processor is idle and no thread is spinning, the runtime wakes a thread with a futex, and that thread steals
    the goroutine or looks for work and sleeps again;
  - the goroutine reads again.
- **So a socket that carries one message per wake-up pays** two `read()` calls (one of them EAGAIN), a share of an
  `epoll_wait`, one or two futex calls, a search for work across 20 processors, and, in most of our loops, a `select`.
- **Writes are cheaper:** one `write()` or `writev()`. A writer parks only when the socket buffer is full.

### What it costs here: per wake-up, not per byte

connect edge-0 g2, 07:15Z. All-in shares; fleet cores at 150.4 for the hour:

| Part | Share | Fleet cores | Detail |
|---|---|---|---|
| socket system calls, all | 24.2% | 36 | the kernel's TCP path, netfilter, fq/BBR and the NIC driver are inside them |
| … H1 client writes (TLS); reads | 6.3%; 3.3% | 9.5; 5.0 | 382k write calls a second fleet-wide: **about 25 µs a write call**, 1.51 messages a write |
| … exchange writes (with writev); reads | 6.5%; 3.9% | 9.8; 5.9 | 559k write and 552k read calls a second for 827k frames each way (447 bytes a frame): **about 14 µs a call**, 1.48 frames a write call and 1.50 a read call |
| … Redis; PostgreSQL | 2.9%; 1.0% | 4.4; 1.5 | |
| the scheduler looking for work (`findRunnable`) | 20.5% | 31 | stealing 7.0%, netpoll 3.2% (`epoll_wait` 2.6%), the scheduler lock 2.1%, thread sleep and wake (futex) 3.3%, `usleep` while stealing 1.4% |
| `select` | 9.3% | 14 | the H1 writer's seven channels, the exchange writers, the pumps |
| timers; the heap walk alone | 5.75%; 4.1% | 8.6; 6.2 | 2.8% and 1.3% on the same block in n2 |
| socket deadline sets | 2.6% | 3.9 | write deadlines 51%, read 42% |
| QUIC, all | 2.0% | 3.0 | recvmmsg 0.17%, sendmsg with GSO 0.37% |
| TLS handshakes; AES-GCM | 1.7%; 1.3% | 2.5; 1.9 | key exchange 0.8%, ECDSA P-256 signing 0.17% |

**What this says.**
- **Bytes are cheap; wake-ups are dear.** A socket call carries 450-720 bytes, less than one 1.5 KB packet.
  - The exchange already reads through a 64 KiB buffer, batches the ready frames into one `writev`, and sets
    `TCP_NODELAY`.
  - The H1 writer already batches the ready messages.
  - So a bigger buffer cannot cut calls. It would matter only for bulk flows, and they are few. The proxies' relay
    copies, with deliberately small 2 KiB buffers, are 0.1% of a proxy.
- **The EAGAIN tax.** Read calls are 9.1% of connect: the exchange 3.9, TLS 3.3, Redis 1.5, PostgreSQL 0.4. An EAGAIN
  read costs perhaps a quarter to a third of a successful one. So about 2% of connect, **2.5-3.5 cores (inferred)**, is
  Go's "try first" read. No setting or wrapper removes it. Only a read that runs after readiness, as in an event loop or
  io_uring, would.
- **The proxies show the same shape** (round 2's recordings, full kernel stacks):
  - Go's own system calls are 11-14% of an edge proxy: futex 5.2-6.5%, nanosleep 3.3-4.4% (sysmon and stealing) and
    `epoll_pwait` 2.5-2.8%. Data reads and writes are only 7.4-9.5%.
  - 72-78% of the writes are the hosted devices' transports to connect.
  - Interrupt work in the process's context is 5.4-6.8%, a quarter of it entry and exit.
  - netfilter is 3.0-4.1%. WireGuard's sendmmsg and recvmmsg are 0.2% or less.

### The netpoller and the scheduler

- **`epoll_wait` itself is small** (2.6-2.8%), and so is the netpoller's park and ready (1-2.4%). The cost is what each
  ready socket sets in motion: waking a goroutine on another processor, often waking an idle thread, and the idle
  threads' search for work.
- **`findRunnable` is 20.5% of connect.** One block holds 1.23M goroutines on 20 processors, so most hand-offs wake a
  parked goroutine on another processor. Inside `findRunnable`:

  | Part | Share of connect |
  |---|---|
  | `stealWork` (checking other processors' timers is 3.3%) | 7.0% |
  | `netpoll` | 3.15% |
  | the local processor's timers | 2.5% |
  | the scheduler lock | 2.05% |
  | `stopm`, the futex sleep | 1.7% |
  | `injectglist`, waking threads for ready goroutines | 1.6% |
- **Spinning follows processors, not load.**
  - A connect process uses 5-9 of its 20 processors, and an edge has about 236 processors on 72 CPUs.
  - Go's cgroup-aware default (1.25+) never engages: warp passes a block's `cores` only as the `GOMAXPROCS` environment
    variable, and the containers have no CPU quota.
  - This is the right setup, since a quota would add throttling and save nothing.
  - A connect processor cap was dropped by the owner on 11-22 (CPUOPT7 R17) and is not re-proposed. The proxies' cap
    (4 → 2) is a trial below.
- **The runtime build.** Go 1.27.5 everywhere, with `GOEXPERIMENT=greenteagc` (the default since 1.26). No `GODEBUG`
  is set, and none would cut netpoll or spinning cost. Every service builds for `GOAMD64=v1`, Go's default. Only
  connect has a PGO profile, and it dates from 12-04.

### Timers and socket deadlines

- **How a walk starts.** Since Go 1.23 each processor keeps a timer heap. It walks the whole heap
  (`(*timers).adjust`) in two cases:
  - when a timer that was moved comes due;
  - when stopped timers pass a quarter of the heap. These "zombies" include every channel timer whose waiter woke.
- **Each walk touches every armed timer,** and every armed socket deadline is one. So the cost grows with sockets times
  short resets, and the sockets grew about 40% since n2.
- **On the profiled block the walk went from 1.27% to 4.14% of connect.**
  - Heap growth explains about 1.4 times of that, so walks also became about twice as frequent.
  - The flat top-4 function in the profile, `atomic.(*Uint8).Load` at 3.2%, is the walk loading each timer.
- **The lead: the connect library's ACK compression timer.**
  - It is re-armed with a 10 ms horizon: `armAckCompressTimer` in `v2026/transfer.go`, connect 059ca46b, with
    `defaultAckCompressTimeout`.
  - CPUOPT7 §11.5's local runs found it was the one frequent move under 10 ms.
  - CPUOPT7 §11.6 proposed `armBy`, which `sequenceDeadlineTimer` already uses: stop and insert for an earlier
    deadline, keep the pending timer for a later one. It was never built.
- **What is not known.**
  - The production timer census is off, so the mover is not measured.
  - Round 3 profiled one block, and g2 walked more than other blocks before (CPUOPT10). So the saving is a range: if the
    walks fell back to about 0.5%, **2.5 cores** if only g2-like blocks walk at 4%, **5.4** if all do.
- **Already fixed:** pgx's slow-write timer (11-04) and quic-go's run-loop timer.
- **Socket deadlines** are 2.6% of connect. Exact deadlines are the owner's rule (CPUOPT-KEEPALIVE.md), and slack was
  declined on 12-18. This paper does not re-propose it.

### UDP: GSO, GRO and batching

- **Reads are batched.** The quic-go fork reads with recvmmsg, 8 packets a call, without allocating addresses.
- **Sends use GSO.** It sends through `sendmsg` with `UDP_SEGMENT`. The kernel supports it, and the NIC has
  `tx-udp-segmentation` on. ECN and the DF bit are on.
- **One transport per socket group.** One `ConnGroup` feeds one transport per SO_REUSEPORT group, so there is no
  goroutine per packet.
- **WireGuard** in the proxies already uses sendmmsg and recvmmsg.
- **GRO.** quic-go does not set `UDP_GRO`. An edge sees about 4.3-4.5k UDP packets a second each way on IPv4, plus
  about 1k on IPv6, and QUIC is 2.0% of connect. GRO is worth **under 0.2 cores.**
- **Buffers.** `rmem_max` and `wmem_max` are 7.5 MiB (xops, since 11-20), so quic-go's 7 MiB request is met. The UDP
  buffer error counters did not move during the read.

**Verdict: nothing to gain in UDP.**

### TCP: splice, buffers and coalescing

- **splice cannot apply: there is no socket-to-socket copy on our hosts.**
  - The front ends TLS in user space (`crypto/tls`).
  - The proxies' relays have gVisor's netstack on one side.
  - The exchange is framed.
  - lb_alt's 3,967 WebSocket tunnels (gossip) copy TLS to TCP in 32 KiB buffers, at 0.1-1.2% of connect. With TLS in
    user space, splice cannot take that copy either.
- **Buffers.** `tcp_rmem` and `tcp_wmem` are 8K/85K/1M, and autocorking is on. Calls are per message, so bigger
  buffers change nothing.
- **`TCP_NODELAY`** is on: set on exchange sockets explicitly, and by Go's default elsewhere. That is right for our
  latency rules.
- **Holding writes to coalesce more** would trade latency for CPU. It is not sized, because no histogram of frames per
  writev exists. Adding that histogram is a small first step if the owner wants the question answered.
- **Keepalives** stay as CPUOPT-KEEPALIVE.md set them, and the kernel's probes are rare.
- **kTLS** does not exist in Go, and the i40e NICs have no TLS offload. AES-GCM is 1.3% of connect anyway.

### The lb front

- **Sockets.** Each connect process binds the public TCP and UDP ports with SO_REUSEPORT (5-6 an edge, 30 in all), so
  there is no accept lock.
- **TLS.** TLS 1.3, except the api's TLS 1.2 carve-out (5.6 handshakes a second). X25519MLKEM768 is the first group, and
  the certificates are ECDSA P-256.
- **Session tickets** are per process (D6c in LBALT.md), so a client that reconnects to another of the 30 processes
  cannot resume. Measured over the hour:

  | Handshakes a second | Full | Resumed | Resumed share |
  |---|---|---|---|
  | TCP, TLS 1.3 | 878 | 940 | **51.7%** |
  | TCP, TLS 1.2 | 5.6 | – | – |
  | QUIC | 80.5 | 6.1 | **7%** |

  This matters only if the certificates move to P-384 (see the owner's decisions).
- **Upstreams.** HTTP/1.1 keepalive pools reuse **99.3%** of connections to the api: about 8,000 reused against 58
  dialed a second. gossip's 43 dials a second are WebSocket upgrades.
- **Small costs.** gzip at level 1 is 0% of the profile, access logging under 0.1%, and the bounded body store with
  spill too small to show. Clients get HTTP/2 through net/http.

**Verdict: nothing to tune in the front's I/O.** Its cost is the TLS records and handshakes of its clients.

### The kernel and the NIC on an lb edge

- **Kernel and mitigations.** edge-3 runs kernel 6.8 with `retbleed=stuff iommu=pt`. PTI and MDS, TAA and MMIO buffer
  clearing are on.
- **NIC.** Three i40e 10 GbE ports, each with **72 combined queues** and 512-descriptor rings (the maximum is 8,160).
  - Adaptive rx/tx coalescing starts at 50 µs.
  - GRO, TSO, GSO and UDP segmentation are on. There is no hardware GRO and no TLS offload.
  - RPS and RFS are off. Interrupts land on the 36 CPUs of the NIC's node.
- **Interrupts.** About **0.75 NIC interrupts a packet.**
  - The load is spread over 216 queues, so a queue sees a packet every 100-250 µs.
  - A 50 µs window rarely holds two packets, and adaptive mode stays in its latency setting.
  - In the proxies' recordings, interrupt entry and exit (with PTI, buffer clearing and return stuffing) are a quarter
    of the interrupt-context samples. Most of the rest is the packets' own trip up the stack, which moderation does not
    remove.
- **conntrack.** edge-3 holds 346,731 entries in 262,144 buckets. Each entry is hashed twice, so a bucket holds 2.65
  tuples; edge-0 holds 3.4.
  - In edge-0's whole-host recording, `__nf_conntrack_find_get` is the top leaf of the Go services' `write()` time, and
    netfilter is 24% of that time.
  - `nf_conntrack_max` is 2,097,152, which is not set by xops. That is drift under the host-settings rule.
- **Sysctls:**
  - `netdev_budget` 300 / 2,000 µs and `netdev_max_backlog` 65,535;
  - fq with BBR, and `tcp_slow_start_after_idle` 1;
  - THP madvise, and `numa_balancing` 1;
  - `busy_poll` and `busy_read` 0.
- **What xops holds:** `rmem_max` and `wmem_max`, `tcp_rmem` and `tcp_wmem`, the backlog, somaxconn, fq, BBR and the
  boot options. It holds no conntrack, NIC queue or coalescing setting.

### An event loop or io_uring

- **What it would remove.** The exchange is the one hot path in plain TCP: about 1.9M sockets fleet-wide, each near one
  frame a second.
  - A reactor would read only after readiness: one epoll loop per processor, or io_uring with multishot receive and
    provided buffers (kernel 6.8 has both).
  - That removes the EAGAIN read, the reader goroutines' park and wake, and the readers' share of the scheduler. The
    readers make about 21% of connect's parks (CPUOPT10).
  - The upper bound is about 3-6% of connect from the scheduler plus about 1% from EAGAIN reads: **5-9 cores
    (inferred)**, 0.8-1.4 on edge-1.
- **What it costs.**
  - Per-pair backpressure must stay (memory connect-exchange-socket-per-pair). The reactor would turn EPOLLIN off per
    socket when its queue is full, and that is a system call too.
  - Read deadlines must stay exact. That needs the reactor's own timer wheel, outside the runtime deadlines that
    CPUOPT-KEEPALIVE asked for.
  - The H1 side cannot move, because `crypto/tls` is blocking.
  - Libraries such as gnet and cloudwego/netpoll replace `net.Conn`. The framer and every exchange path would be
    rewritten.
  - io_uring also needs a seccomp change (Docker's default profile blocks it since 25.0), has a long CVE record, and has
    no Go runtime integration. Its completions still wake goroutines unless frames are handled inside the loop.
- **Verdict.** It is L effort (6-10 weeks with soak) and high risk, and its saving is inferred from a scheduler model,
  not measured. **Not proposed.**
- **If the owner wants a number first:** a 2-3 day Linux benchmark.
  - Take 100k socket pairs at one 450-byte frame a second.
  - Compare today's framer (a goroutine per socket) with a per-processor epoll reader, as CPU per frame.
  - Go further only if it saves more than 30% per frame.

### The answer

**Go's non-blocking I/O is not slow per byte; it is costly per wake-up,** and our traffic is many small messages on
many sockets: 1.9M exchange sockets at about one frame a second, and 325k TLS clients. The netpoller itself is cheap.
What costs is everything around a wake-up: the futex wake of an idle thread, the search for work on 20 processors, the
`select` in our loops, the timers each socket arms, and the empty read. Four kinds of change follow:
- **Fewer timer walks:** 2.5-5.4 cores, do now.
- **Fewer interrupts per packet:** 2.5-6, a host trial.
- **Fewer idle processors where a process uses far fewer than it has:** the proxies, 1.5-3.5, a trial.
- **A different I/O model for the exchange:** up to 5-9, not proposed.

These change nothing: bigger buffers, UDP GRO, splice, kTLS, busy polling and Redis auto-pipelining (about 50 commands
a second per process and node pair, so under 1% would share a round trip).

## Memory for CPU

### Headroom

The lb edges have the memory, and the proxy hosts do not:

| Host | MemTotal, GiB | MemAvailable, the day's minimum | Available share | The Go services' RSS, GiB |
|---|---|---|---|---|
| edge-0 | 1,007 | 687 | 0.68 | 273 |
| **edge-1** | **756** | **509** | 0.67 | 213 |
| edge-3 | 1,007 | 753 | 0.75 | 223 |
| edge-4 | 944 | 691 | 0.73 | 217 |
| edge-7 | 1,007 | 750 | 0.74 | 219 |
| edge-8 | 1,007 | 835 | 0.83 | 138 |
| proxy host 1 / 2 | 125 / 94 | 59 / 30 | 0.47 / 0.32 | 47 / 46 |

- **The roll did not cut deeper.** The connect roll runs old and new processes side by side, yet it did not push
  available memory below the busy hours' minimum.
- **The proxy hosts stay out.** They have 30-59 GiB available and are retiring, so they stay out of every memory trade
  below.

### GC per service, against headroom

| Service | Processes | GOGC; Go memory limit; processors | Set where | GC cores (share), r3 | Cycle every | Paced by | Allocation | RSS, fleet |
|---|---|---|---|---|---|---|---|---|
| connect | 30 | **100**; none; 20 | Go's default; warp `cores` | **5.36 (3.6%)** | **120–129 s** | **the forced two-minute cycle** | 1.51 GB/s | 775 GB |
| proxy, edges | 50 | 100; 24 GiB; 4 | env, raised per host from the proxy host sizing (`proxy/host_go_memory_limit.go`); container cap 28 GiB | **6.72 (7.8%)** | 45–47 s | GOGC | 2.86 GB/s | 369 GB |
| proxy, proxy hosts | 20 | 100; 7000–9000 MiB; 4 | as above; container cap 10 GiB | 0.54 (6.8%) | 53–58 s | GOGC | 0.62 GB/s | 100 GB |
| taskworker | 12 | 100; none; 4 | Go's default | 0.76 (6.6%) | 11–28 s | GOGC | 0.51 GB/s | 28 GB |
| api | 30 | 400; 10 GiB; 8 | code (`api/runtime_settings.go`) | 0.46 (2.1%) | 49–90 s | GOGC | 1.24 GB/s | 140 GB |
| gossip | 6 | 400; 4 GiB; 8 | code (`gossip/runtime_settings.go`, 12-20) | 0.03 (1.7%) | 25 s | GOGC | 0.09 GB/s | 3 GB |
| mcp | 30 | 100; none; 8 | Go's default | 0.005 | 120 s | forced | 0.01 GB/s | 5 GB |

- **GC totals.** GC is **13.9 cores in r3** and 15.1 in the 12-20 busy hour. Per lb edge it is 2.1-2.7 cores (edge-8
  0.8). The standard `GOGC` and `GOMEMLIMIT` environment variables win over the code everywhere
  (`ApplyRuntimeSettings`).
- **connect.** 95% of its GC is dedicated mark workers. A big process marks about 20 GB of live heap, 97M heap objects
  and 1.25M goroutine stacks a cycle: about 37 core-seconds, every two minutes, whatever it allocates.
- **The edge proxies are paced by GOGC.**
  - They allocate about 2.6 GB a cycle against a goal of 6.1-6.7 GB.
  - Their 24 GiB limit is far away: RSS is 7.2-7.8 GB.
  - Half their GC (3.3 cores) is idle-time marking, which burns real cores on these busy hosts.
- **GC CPU per GB allocated:** connect 3.5 core-seconds, gossip 2.7, the proxies 2.1, the taskworker 1.6, and the api
  (GOGC 400) 0.38.

### connect's GC is the forced two-minute cycle: a correction to CPUOPT20

- **What CPUOPT20 said.** Round 2's connect tables labelled connect "GOGC 500" and read its 122 s cadence as GOGC's.
- **What Mimir shows.** `go_gc_gogc_percent` is 100 on every connect process, on 12-18 and today.
- **Where the 122 s comes from.** Every connect process collects every 120-129 s, from the 0.5-core beta blocks to the
  8-core edge-0 blocks. That is the runtime's forced cycle (`forcegcperiod`, two minutes). It fires because no process
  allocates its GOGC headroom in two minutes: an edge-0 block allocates about 10 GB a cycle against a headroom of about
  27 GB.
- **So raising connect's GOGC saves nothing,** at 200, 500 or any value.
- **Only two things move connect's GC:**
  - GOGC off under a memory limit. That turns the forced cycle off (`gcTrigger.test` returns false for the time trigger
    when GOGC is off; Go 1.27.5 `runtime/mgc.go`). See the trades table, item 2.
  - Less to mark each cycle: the lazy queues (item 6), or fewer goroutines and objects per resident.

### The trades, ranked

Cores are r3's, with the busy hour in brackets. Memory is the added heap at peak; fragmentation adds 10-15%. The model
ignores any CPU a larger heap gives back (page faults while it grows, cache and TLB misses), so treat the low ends as
10% lower.

| # | Change | Fleet (busy) | edge-1 | Memory | Risk | Effort | Where |
|---|---|---|---|---|---|---|---|
| 1 | **Edge proxies at GOGC 300**, in code, only where the process's Go limit is at least 16 GiB | **4.3 (4.7)** | 0.90 | +45 GB an edge, +225 GB fleet (RSS about 7.5 → 12 GB, under the 24 GiB limit) | low | S | `cli/proxy/main.go`, after `ApplyHostGoMemoryLimit` |
| 1a | the same at GOGC 200 | 3.4 (3.7) | 0.72 | +26 GB an edge | low | S | |
| 2 | **connect without the forced cycle:** GOGC off, and a memory limit reset after each cycle to 2.5 times the live set (GOGC 150's goal), under an 80 GiB ceiling | **3.5 (3.7)** | 0.73 | +56 GB on edge-1, +80 GB on edge-0, +350 GB fleet | medium | M | connect's start, as `api/runtime_settings.go` |
| 2a | the same at 2 times the live set | 2.5 (2.7) | 0.55 | +29–40 GB an edge | medium | M | |
| 3 | FP2 liveness verdicts fresh 10 s instead of 3 s, refreshed past 5 s instead of 1 s (a precision trade) | 0.8–1.5, two thirds of it Redis | about 0.1 | none | low–medium | S | `model/provider_liveness_lease_read.go` |
| 4 | **taskworker GOGC 400** under an 8 GiB limit | 0.57 (0.58) | 0.09 | +5 GB an edge | low | S | `cli/taskworker/main.go`, as the api |
| 5 | **Score-page cache 64 → 256 MiB** (edge proxies, api) | 0.3–0.6 | 0.06–0.1 | +2 GB an edge, +19 GB fleet | low | S | `model/network_client_score_page_cache.go` (`clientScorePageCacheMaxBytes`) |
| 6 | **connect's transport and forward queues made lazy**, with the same 4096 bound | 0.3–0.9 | 0.05–0.15 | **about −100 GB** fleet | medium | M | `connect/resident.go` (`addTransportWithEdge`, `addForwardWithReceive`), as `connect/message_queue.go` |
| 7 | A per-process positive answer of the revocation check, kept at most 5 s and dropped on the network's revocation event | 0.6–1.4 (Redis 0.4–1.1) | 0.05 | under 1 GB | medium–high: correctness | M | session's revocation record check; **owner** |
| 8 | Redis's socket check skipped for connections back within 5 s (1 s today), on pools that retry | 0.2–0.4 | 0.05 | none | low | S | `redis.go`, `redisSkipConnCheckWindow` |
| 9 | Client-key record cache 32 → 128 MiB (api, taskworker) | 0.06–0.1 | 0.01 | +4 GB fleet | low | S | `model/st_client_key_record_cache.go` |
| – | Go memory-limit guards: connect 80 GiB, taskworker 8 GiB, mcp 1 GiB | 0 | 0 | caps a runaway; none today | lowers risk | S | with 2 and 4 |
| – | api GOGC 800 | 0.19 | 0.02 | +62 GB | low | S | **not worth it** |

- **Items 1, 2, 4 and 5 together** save about **8.8 cores fleet** (9.5 in the busy hour) and **1.8 on edge-1**. They
  cost about +620 GB fleet and +105 GB on edge-1, leaving it about 400 GiB available at its minimum. Item 6 gives back
  about 100 GB.
- **Item 1, the edge proxies at GOGC 300.**
  - Cycles go from every 45 s to about every 120-125 s. GOGC 300's interval (about 135 s) meets the forced cycle, so
    300 takes all there is and 400 would add nothing.
  - Below a 16 GiB limit the proxies keep 100. The proxy hosts run 7000-9000 MiB limits, had OOM kills in October, and
    keep 30-59 GiB available.
  - The monitor's proxy heap signals read heap, next-GC and GOGC, and one action text says not to raise GOGC (it was
    written for the proxy hosts). Their baselines move, so tell the monitor's owner first.
  - Check that NUMA hinting faults per device do not rise.
- **Item 2, connect without the forced cycle.**
  - After each completed cycle, a small loop sets `debug.SetMemoryLimit` to:
    - the non-heap memory;
    - plus 2.5 times the live heap (`/gc/heap/live:bytes`);
    - plus 1.5 times the stacks and globals;
    - never above the ceiling.
  - That is GOGC 150's goal without the forced cycle, and the ceiling is the guard connect lacks today.
  - Cycles would come every 280-390 s instead of 120 s. The model assumes the proxies' measured slack (0.75), which is
    not measured for connect, so it carries ±20%.
  - If the loop stops, the limit stays where it was and GC tightens as the live heap grows. That is safe for memory,
    and costs CPU up to the runtime's 50% GC cap. An alert on heap over limit at 0.9 covers it.
  - `go_gc_gogc_percent` reads −1, which the dashboards and the monitor must accept.
  - Fewer cycles also mean fewer 4-9 s mark phases that hold 5 of 20 processors, so latency improves too.
- **Item 6, the lazy queues.**
  - Three 4096-slot `chan []byte` per transport-and-forward are 96 KiB each. They are allocated and zeroed up front, and
    scanned in full every cycle because each slot holds a pointer.
  - The exchange's own queues already use `messageQueue`, which holds a one-slot head channel and grows to its bound.
  - With the bound unchanged, per-pair backpressure is the same.
  - It frees about 35% of connect's live heap, which is also what makes item 2 cheaper.
  - Items 2 and 6 overlap in connect's mark work: together they save 3.8-4.2 cores, not 3.8-4.4.
- **Item 3, FP2 liveness.**
  - Candidates judged a second: the proxies 348k from the cache and 243k read; the api 55k and 66k.
  - The lease itself admits a provider for 150 s after its last refresh. A 10 s verdict means a few more dials to a
    provider that just left, inside that window.
- **Item 7, the revocation check.**
  - Credential checks read the Redis revocation record on every authenticated request: **13.4k a second**, 41% of
    Redis's HMGET. connect makes 7.7k of them, the proxies 3.0k, the api 2.2k and the taskworker 0.4k.
  - 6.3k a second of connect's come from a caller without a label, most likely the residents' lease rechecks.
  - Name that caller first (`session.WithStateQuerySource`), whatever the owner decides.

### Caches and pools: nothing to trade

| Area | Measured | Verdict |
|---|---|---|
| connect GOGC, any value | every process collects every 120–129 s | **no effect**; only item 2 moves it |
| JWT verified-claims cache | hits 68–83% by service; 2,780 full verifications a second, 2,460 of them HS512 | about 0.1 core of signatures in all; a longer entry age saves under 0.1 |
| The front's TLS resumption | 51.7% of TCP handshakes, 7% of QUIC | about 0.03–0.26 cores of P-256 signing today; matters only before a P-384 move |
| lb_alt keepalive to the api | 99.3% reuse | nothing |
| Redis pools | 118k checkouts a second, 74 dials (99.94% reuse); 0.05 timeouts a second | nothing for CPU. mcp holds 8,012 connections for 0.1 commands a second: its idle floor could be 1 a node |
| PostgreSQL pools | 2.5 new connections a second; BEGIN and `SET LOCAL lock_timeout` already one round trip | nothing for CPU; the waits for a free connection (connect 11%, taskworker 29%) are latency |
| Message pools | connect 1.64M takes a second, 59 new buffers; proxy 656k, 34 | nothing |
| Verified-chain cache | proxy 399 hits, 0.02 misses a second | nothing |
| Metrics pushes; hot-path regexes | every 15 s; regex compiles only in debug or maintenance code | nothing |

### Memory per client

| | Fleet | Per unit |
|---|---|---|
| connect RSS | 775 GB | **1.28 MB a resident** (606k), 2.13 MB an H1 client, 566 KB an exchange connection |
| connect goroutines; heap objects | 22.2M; 1.51B | **36.7 goroutines and 2,490 heap objects a resident** (61 goroutines an H1 client) |
| connect GC | 5.36 cores | 0.88 cores per 100k residents: each forced cycle marks every object and stack |
| proxy RSS | 470 GB | **5.0 MB a live device**, 2.15 MB a window client; 74 goroutines and 13.1k heap objects a device |

- **Growth costs.** Every 100k more residents add about 128 GB of connect memory and about 0.9 GC cores at today's
  settings.
- **The larger structural lever is 36.7 goroutines a resident.** It drives the scheduler and the stack scans. It was
  not sized here.

## All opportunities, ranked (round 3)

This list joins the four parts. An item found by two parts counts once. The rank is the midpoint of the fleet range;
"up to" items rank at half their upper bound.
- **Effort:** S is days, M a week or two, L a month or more.
- **Class:**
  - **do now** means build with a test that fails before the change (connect/CODESTYLE.md), with no owner decision;
  - **trial** means one block or one edge first;
  - **owner** means a decision is needed.

| # | Change | Fleet cores (busy hour) | edge-1 | Sure? | Risk, effort | Where | Class |
|---|---|---|---|---|---|---|---|
| 1 | A plaintext internal H1 hop for the hosted proxies' window clients: a private-interface listener on connect that refuses public sources; the JWT checks unchanged | 3–6 | 0.5–1.0 | inferred | medium; M–L | `proxy/proxy_device.go` (`sdk.NewPlatformNetworkSpace`), the connect front | **owner**; not proposed now |
| 2 | Edge proxies at GOGC 300 where the Go limit is at least 16 GiB | **4.3 (4.7)** | **0.90** | GC measured; saving modelled | low; S | `cli/proxy/main.go` | **do now** |
| 3 | NIC interrupt moderation on one services edge: (a) 72 → 18–24 combined queues a port with rings 512 → 2048 at the same 50 µs, or (b) adaptive off at rx-usecs 64–100 on the public ports only | 2.5–6 | 0.35–0.8 | counts measured; saving inferred | low–medium: up to 50–100 µs a packet; a queue change resets the port briefly; S | a new xops task in `playbook-edges.yml`, per-host vars | **trial** (host setting, owner's go) |
| 4 | Timer heap walks back to n2's level: `armBy` for the connect library's ACK compression timer; the timer census on one block for 10–15 minutes to name any other mover | 2.5–5.4 | 0.4–0.85 | the walk measured (one block); the mover inferred | low; S to name, M to fix | connect `v2026/transfer.go` (`armAckCompressTimer`); `internal/timersweep` for others | **do now** |
| 5 | connect without the forced GC cycle (GOGC off under a self-adjusting limit, 80 GiB ceiling) | 3.5 (3.7) | 0.73 | GC measured; saving modelled, ±20% | medium; M | connect's start | **trial**, then code |
| 6 | GOMAXPROCS 4 → 2 on one edge proxy block (round 2 item 10, re-sized) | 1.5–3.5 | 0.35–0.8 | shares measured; saving inferred | low; S | the block's `cores` in warp | **trial** (owner, since round 2) |
| 7 | Move part of edge-1's load to edge-8 (0.37 busy, about 45 idle logical CPUs, the cheapest per unit) | up to 3–5 | up to 3–5 | inferred upper bound: edge-1's excess per unit (proxy 3.1, connect 1.6) | low; S | DNS and lb weights; edge-8 has no proxy | **trial** (owner's go) |
| 8 | `GOAMD64=v3` builds, A/B on one connect block | 0–5 | 0–1 | unmeasured | low if every host has AVX2 and BMI2; S | `cli/*/Makefile` | **trial** |
| 9 | The packet allowance's remainder: read how long the lease writers make leases valid, then size what is left | 0–3.3, plus Redis | 0–0.5 | 3.3 connect cores remain in the read (measured); the cut unknown | low; S to read | `connect/resident_contract_allowance.go`, the lease writers | **do now** (measure) |
| 10 | FP2 liveness verdicts fresh 10 s, refreshed past 5 s | 0.8–1.5 | about 0.1 | counted reads; saving inferred | low–medium (precision); S | `model/provider_liveness_lease_read.go` | **owner** |
| 11 | A 5 s per-process positive answer of the revocation check, dropped on the revocation event | 0.6–1.4 | 0.05 | counted reads | medium–high (correctness); M | the session state checks | **owner** |
| 12 | Conntrack buckets 262,144 → 1,048,576 (+6 MiB a host); `nf_conntrack_max` into xops | 0.5–1.0 | 0.1–0.15 | inferred from shares | low (one rehash, off-peak); S | xops: modprobe.d `hashsize` and the live parameter | **trial** (host setting, owner's go) |
| 13 | A fresh connect PGO profile from this round's and round 2's profiles (round 2 item 26) | 0–1.3 | 0–0.2 | inferred | low; S | `cli/connect/default.pgo` (12-04) | **do now**, A/B one block |
| 14 | connect's transport and forward queues made lazy, the same bound | 0.3–0.9, and −100 GB | 0.05–0.15 | live-heap share measured (12-17) | medium; M | `connect/resident.go` | **do now** |
| 15 | taskworker GOGC 400 under an 8 GiB limit | 0.57 (0.58) | 0.09 | modelled | low; S | `cli/taskworker/main.go` | **do now** |
| 16 | Score-page cache 64 → 256 MiB, edge proxies and api | 0.3–0.6 | 0.06–0.1 | cache full, measured | low; S | `model/network_client_score_page_cache.go` | **do now** |
| 17 | The probes' DoH: offer no P-384, share tickets within a pass (round 2 item 21) | 0.35–0.55 | 0.05 | round 2's shares | low; S–M | the probe tunnels' DoH client | **do now** |
| 18 | Redis socket check window 1 s → 5 s on retrying pools | about 0.05, at most 0.2 (12-22) | – | measured by pool | low; S | `redis.go` | dropped 12-22 |
| 19 | Shared session-ticket keys (`SessionTicketSecrets`, built, off by D6c) before any P-384 web certificate | 0.02–0.2 now; avoids 0.15–1.8 of P-384's +0.3–2.3 | under 0.05 now | resumption measured; P-384 cost measured on arm64 only | D6c's risk; S (a vault secret) | `nginx/tls_ticket.go`, `nginx/tls_settings.go`; warp's certificate key type | **owner** |
| 20 | Client-key record cache 32 → 128 MiB | 0.06–0.1 | 0.01 | cache full, measured | low; S | `model/st_client_key_record_cache.go` | **do now** |

**Still open from round 2, not re-measured here** (round 2's sizes):
- Mimir's core limit for the Grafana bundle: 2-3. Its processor change shipped on 12-19, and its effect was not
  measured.
- One window estimate per send-loop turn: 0.5-1.0.
- Alert rules on two Grafanas: 0.3-0.7.
- The blackhole detector's poll: 0.3-0.7.
- find-providers2 holding a thin answer: 0.3-1.
- Plain SET in the score export: up to 1 (Redis).
- Fewer api processes: 0.5-1.2 (owner).
- Not approved on 12-15: the forwarded-frame fast path (1.6-2.5), and fewer, larger connect processes (5-6).

**Sized, not proposed:**

| Change | Fleet cores | edge-1 | Why not |
|---|---|---|---|
| Kernel mitigations off (`mitigations=off`) | 8–14 (inferred: system-call and interrupt entry and exit, with return-thunk stuffing, are 3.5–4% of an edge proxy) | 1.5–2.5 | a security decision against the hardening direction; listed for the owner, not recommended |
| An event loop or io_uring for the exchange reads | up to 5–9 | 0.8–1.4 | L effort, high risk, inferred saving; a benchmark first if wanted |
| Conntrack bypass (NOTRACK) and AppArmor off | netfilter is 24% of the Go services' `write()` time on edge-0; `nf_hook_slow` 3–4% of a proxy | – | declined before; sizes only |
| A connect processor cap | – | – | dropped by the owner on 11-22 (R17) |
| Exchange deadlines with slack | 1.0–1.5 | – | declined by the owner on 12-18 |
| One shared exchange link per pair of connect processes | – | – | rejected by design (owner, 12-15); never proposed |
| connect GOGC at any value; api GOGC 800 | 0; 0.19 | 0; 0.02 | no effect; +62 GB for 0.19 |
| UDP GRO in quic-go; Redis auto-pipelining; bigger relay or socket buffers; busy polling, RFS, `tcp_notsent_lowat` | under 0.2; under 1% of round trips; about 0; negative | – | nothing to gain, or they raise CPU |

**Do not count twice.**
- The timer walks (item 4) were found by the profile and the I/O review: counted once.
- NIC moderation (item 3) is the fleet part's interrupt item too: counted once.
- The proxies' GC (item 2) is the fleet part's GOGC 400 item: counted once, at GOGC 300.
- Items 5 and 14 overlap in connect's mark work: 3.8-4.2 together.
- Items 3, 6 and 12 touch the same kernel and scheduler time on an edge, and so do the CPU trials now running on
  edge-4. Trial them one at a time.
- Item 7 overlaps every per-edge item: a quieter host makes each unit cheaper.
- Items 10 and 11 are different Redis commands (ZMSCORE and HMGET).
- Items 9 and round 2's lease read without its prune are the same Redis reads.

## Recommendations

### Do now: build, no owner decision

**About 8-12 cores fleet-wide, 1.6-2.2 on edge-1** (items 2, 4, 14, 15, 16, 18 and 20). Items 13 and 17, by A/B, add
0.35-1.85. Each change gets a test that fails before it and passes after, as connect/CODESTYLE.md asks.
1. **The edge proxies at GOGC 300** (item 2: 4.3, edge-1 0.90).
   - Set it in `cli/proxy/main.go` after `ApplyHostGoMemoryLimit`, only where the effective limit is at least 16 GiB,
     and only when the environment sets no GOGC.
   - Tell the monitor's owner first: its proxy heap baselines move.
   - The test: a start under a 24 GiB limit reads 300, under 9000 MiB it reads 100, and a GOGC in the environment wins.
2. **The timer heap walks** (item 4: 2.5-5.4, edge-1 0.4-0.85).
   - Build `armBy` for the ACK compression timer in the connect library, as CPUOPT7 §11.6 designed it.
   - Turn the timer census on for one block for 10-15 minutes to name any other short mover, and move those to
     `internal/timersweep`.
   - Profile one non-g2 block to see whether every block walks like g2.
3. **taskworker GOGC 400** under an 8 GiB limit, in code as the api and gossip (item 15: 0.57).
4. **The score-page cache to 256 MiB** on the edge proxies and the api (item 16: 0.3-0.6). It has been open since
   CPUOPT8.
5. **connect's lazy transport and forward queues**, with the same 4096 bound (item 14: 0.3-0.9, and about −100 GB).
   The test: a resident with 1,000 idle transports holds under 1/20 of today's queue bytes, and a queue still refuses
   past 4096 exactly as the channel does.
6. **Redis's socket check at 5 s** on pools that retry (item 18: 0.2-0.4), and the **client-key cache at 128 MiB**
   (item 20: 0.06-0.1).
7. **Measure before building:**
   - read how long the lease writers make contract-hole leases valid (item 9: up to 3.3 connect cores plus Redis remain
     in that read);
   - name the 6.3k unlabelled revocation checks a second in connect. The owner's item 11 needs it.
8. **Carry over from round 2:**
   - rebuild connect's PGO profile from this round's and round 2's profiles, and A/B it on one block (item 13: 0-1.3);
   - the probes' DoH without P-384, with shared tickets within a pass (item 17: 0.35-0.55).

### Trials: one block or one edge first

**About 8-14 cores fleet-wide, 1.5-2.5 on edge-1** (items 3, 5, 6 and 12). The load move and `GOAMD64=v3` (items 7
and 8) come on top. These rules apply to every trial:
- Run one at a time, after the CPU trials on edge-4 and the governor on edge-1 end.
- Host settings go through the xops playbooks with the owner's go, prepared with `--check`.
- Judge each on cost per unit of work against a twin edge or block at the same clock hour.

1. **connect without the forced GC cycle** (item 5: 3.5, edge-1 0.73, +45-80 GB an edge).
   - First, one hour on one edge-0 block with GOGC off and a fixed memory limit at about 2.5 times its live heap (about
     55-60 GiB), set through the block's environment. Measure cores per resident and page faults.
   - Then build the self-adjusting limit in code, with the 80 GiB ceiling.
2. **NIC interrupt moderation** on one services edge (item 3: 2.5-6, edge-1 0.35-0.8).
   - Start with variant (a), fewer queues at the same 50 µs, or (b), fixed coalescing on the public ports only. The LAN
     port carries about 70% of the packets (exchange, Redis, PostgreSQL), and its round trips would grow.
   - Use a quiet window, since a queue change resets the port.
   - Watch interrupts a packet, softirq and system time a packet, `rx_missed`, retransmits, connect's scheduler p99 and
     the Redis pools' timeouts. Revert on any loss.
3. **GOMAXPROCS 2 on one edge proxy block** for a day (item 6: 1.5-3.5, edge-1 0.35-0.8).
4. **Conntrack buckets to 1,048,576,** with `nf_conntrack_max` brought into the playbook (item 12: 0.5-1.0). Apply it
   off-peak, since the resize rehashes the live table once.
5. **`GOAMD64=v3`** on one connect block (item 8: 0-5). Check `/proc/cpuinfo` on every host first, edge-8 and the proxy
   hosts included.
6. **Move part of edge-1's load to edge-8** (item 7: up to 3-5 on edge-1). This is the largest lever for the busiest
   edge. Part of edge-1's excess cost may be its hardware, so it is an upper bound.

### The owner's decisions

1. **The revocation check cache** (item 11: 0.6-1.4, mostly Redis).
   - Decision 3 (11-18) put a Redis check on every authentication.
   - A positive answer kept at most 5 s, and dropped at once on the network's revocation event, would let a revoked
     credential through for up to 5 s if an event is lost. A refusal or a miss would never be kept.
   - Name the unlabelled checks first (do now 7).
2. **A plaintext internal hop for our own proxies** (item 1: 3-6, edge-1 0.5-1.0).
   - About half of connect's H1 clients are our hosted proxies' window clients, and they reach connect through the
     public TLS front.
   - A private-interface listener would save the front's records and handshakes for them, and most of the proxies'
     transport TLS (11.3% of an edge proxy).
   - What it costs:
     - JWTs and metadata cross the colo LAN in plaintext, as Redis, PostgreSQL and exchange traffic already do;
     - the listener must never be reachable from outside;
     - it bypasses the front's per-address caps for that source;
     - it runs against the post-quantum hardening in spirit, if not in risk.
   - This paper lists it for a ruling and does not recommend it now.
3. **Kernel mitigations** (8-14 cores, 1.5-2.5 on edge-1, inferred). Sized because the owner asked for trades. This
   paper does not recommend turning them off.
4. **P-384 web certificates against shared ticket keys** (item 19).
   - The post-quantum hardening plan moves the web certificates from P-256 to P-384. That assumed 98-99.9% resumption,
     but the front resumes 52% of TCP handshakes and 7% of QUIC ones, because ticket keys are per process.
   - P-384 signing costs 6.2 times P-256 on arm64; amd64 has assembly only for P-256, so the ratio is likely higher on
     the edges. The switch would add **0.3-2.3 cores**, and the two methods disagree (see the reconciliation table).
     Our proxies and the taskworker would also verify a P-384 chain on every full handshake.
   - Shared keys (`SessionTicketSecrets`, built and tested; LBALTOPT2 R22 proposed them too) could bring resumption to
     about 75-90% (inferred) and avoid 50-80% of the signing.
   - The risk is the one D6c weighed:
     - a leaked secret lets an active attacker resume as the server to clients holding tickets from those 24-48 h;
     - recorded TLS 1.3 sessions stay forward secret;
     - TLS 1.2 clients get no ticket while the keys are shared.
   - **Recommendation:** if P-384 goes ahead, turn on shared keys first, or keep the web leaf on P-256.
5. **FP2 liveness verdicts kept 10 s instead of 3 s** (item 10: 0.8-1.5). It is a precision trade inside the lease's
   existing 150 s window. This paper recommends it, but the owner keeps timings exact elsewhere, so it is the owner's.
6. **Still open from earlier rounds:** fewer api processes (0.5-1.2), and the not-approved connect items (the
   forwarded-frame fast path, fewer and larger processes).

**If all the do-now and trial items land,** the fleet saves about 16-26 cores, 4-6% of its busy CPU and 6-9% of the lb
edges'. edge-1 would go from 50.7 to about 46-47.6 cores (0.70 → 0.64-0.66 of its CPUs). Moving part of its load to
edge-8 would take it further.

### Next measurements

- **12-22 05:10-07:10Z** against D2 and D0: the 12-20 build on day-old processes, and the 30 s lease without the
  cascade.
- **connect per unit at the same clock hour after the provider exemption's revert,** if the hotfix reverts it.
- **A connect profile of a non-g2 block, and the allocation snapshot this round lost,** taken outside a roll.
- **The CPU trials on edge-4 and the governor on edge-1,** from their own reports. edge-1's connect p99 wait (53 ms
  against about 10 ms on 12-17) belongs in the governor's review.
- **P-256 and P-384 signing on an edge-class amd64 CPU,** to narrow the P-384 range.
- **A histogram of frames per writev,** if the owner wants write coalescing sized.

### Do now 1, built: the edge proxies at GOGC 300 (owner go 12-21)

- **What it does.** At start, after the host's Go memory limit (`proxy/host_go_memory_limit.go`), the proxy sets GOGC
  300 when the smaller of its Go limit and its container's cap is at least 16 GiB (`proxy/host_gc_percent.go`). There
  is no new setting: the limit decides. The edges (24 GiB in 28 GiB) take 300. The proxy hosts (9000 and 7000 MiB in
  10 GiB) keep 100, and so does a process with no Go limit. A GOGC in the service's environment still wins, and the
  Go limit is not changed: it stays the guard. It ships with the next nightly.
- **Expected GC CPU** (r3's figures):
  - Today the 50 edge processes spend 6.72 cores on GC (7.8%), with a cycle every 45-47 s and a heap goal of 6.1-6.7 GB.
    That is a live heap plus stacks of about 3.2 GB.
  - A cycle's mark work follows the live heap, not the goal, so GC CPU follows the number of cycles.
  - At 300 the headroom triples, so the heap would allow a cycle every ~135 s. The runtime's forced cycle at 120 s
    comes first, so cycles come every 120-125 s, 0.37-0.38 times as often as now.
  - GC falls to about 2.5 cores: **4.2-4.3 saved (4.7 in the busy hour), 0.8-0.9 an edge**. Allow −10% for what a larger
    heap costs back (page faults while the heap grows, cache, TLB and NUMA misses).
  - Memory: the goal grows to about 12-13 GB a process, +4.5 GB, about +45 GB an edge. That is half the 24 GiB limit.
    A live heap past about 6 GB would bring the goal to the limit, and the limit would pace the collector from there, as
    it does today.
- **Measure after the roll.** Use day-old processes, so that no proxy process starts inside the window. Compare
  06:20-07:20Z (against r3) and 17:30-19:30Z (against B). Read each figure per edge from `job="proxy"`, by `host`.
  - **Check the setting.** `go_gc_gogc_percent` should read 300 on every edge process and 100 on both proxy hosts.
    `go_gc_gomemlimit_bytes` should be unchanged (24 GiB, 9000 and 7000 MiB).
  - **GC CPU.** Watch `rate(go_cpu_classes_gc_total_cpu_seconds_total)` and its share of
    `rate(process_cpu_seconds_total)`. Expected: about 0.85 cores less an edge (edge-1 0.90), and a share falling from
    7.8% to about 3%.
  - **Cycles.** `rate(go_gc_duration_seconds_count)` per process should go from a cycle every 45-47 s to one every
    120-125 s.
  - **Proxy CPU per live device.** Divide `process_cpu_seconds_total` by `urnetwork_proxy_devices_live` at the same
    clock hour. It must fall by about the GC saving.
  - **Memory.** Read `process_resident_memory_bytes` (sum and max per process) and `go_memstats_next_gc_bytes`.
    Expected: RSS from about 7.5 to about 12 GB a process, about +45 GB an edge. Host `node_memory_MemAvailable_bytes`
    at its daily minimum should drop by about that much (edge-1 from 509 to about 465 GiB).
  - **What it costs back.** NUMA hinting faults and page faults per live device must not rise by more than the GC
    saving. Mimir has no `node_vmstat` series, so read `numa_hint_faults` and `pgfault` from `/proc/vmstat` on edge-1,
    twice an hour apart: once before the roll reaches the proxies, and again in the after window.
  - **Back to 100.** Set `GOGC=100` in the proxy service's env_vars; it applies at each block's next start. Do this if
    proxy CPU per device does not fall, if any process's heap plus stacks holds above 0.8 of its limit, or if an edge
    proxy is OOM-killed.
- **The monitor's owner** is told first: the proxy live-set signal (14.7b) counts HeapAlloc, which now runs up to the
  larger goal, and the action text that says not to raise GOGC was written for the proxy hosts. The heap-limit signal
  (26.13, 0.95 of the limit) should read about 0.5 at the edges.

### Do now 3, built 12-22: taskworker GOGC 400 under an 8 GiB limit (item 15)

- **What it does.** The taskworker service sets both at start, in code as the api and gossip do
  (`taskworker/runtime_settings.go`). A GOGC or GOMEMLIMIT in the service's environment wins. `init-tasks`,
  `platform-auth-issue` and `cli/all` keep the runtime's defaults.
- **The limit, checked on 12-22.** Heap goals at GOGC 100 were 1.5-2.0 GiB in a typical process and 7-8.6 GiB at the
  largest (score export, export nights, an epoch's close), so the live heap peaks near 4.3 GiB. At those peaks the
  limit paces the collector about as often as GOGC 100 did; goals over 5.3 GiB were 0.1-0.7% of the process-minutes.
  The limit also keeps the allocated heap under the 8 GiB of the monitor's worker-memory signal (2.12), so a larger
  limit would need that signal changed first.
- **Expected:** 0.57 of the 0.78 GC cores (12-22 06:00Z), and about +2.5 GB a process.
- **Measure after the roll,** on day-old processes at the same clock hour, `job="taskworker"`:
  - `go_gc_gogc_percent` reads 400 and `go_gc_gomemlimit_bytes` 8589934592 on all 12;
  - `rate(go_cpu_classes_gc_total_cpu_seconds_total)` summed: from 0.78 to about 0.2 cores;
  - `rate(go_gc_duration_seconds_count)`: from a cycle every 11-28 s to one every 50-110 s;
  - `process_resident_memory_bytes`: at most about 9 GB a process.
- **Back:** set `GOGC=100` in the service's env_vars if a process's GC share of its CPU rises above today's 6.6%. That
  would mean the limit paces it (`go_memstats_next_gc_bytes` holding at 7-8 GiB).

### Do now 4, built 12-22: the score-page cache at 256 MiB on the api and the edge proxies (item 16)

- **What it does.** The api sizes the cache at start (`cli/api/main.go`). A proxy does so only where its memory limit
  is at least 16 GiB (`proxy/host_score_page_cache.go`, the rule of GOGC 300). So the proxy hosts (9000 and 7000 MiB)
  keep 64 MiB and don't grow, and so do mcp and the taskworker, which rarely search.
- **Before it, 12-22 06:00Z.** The cache was full everywhere at 250-370 pages. The edge proxies missed 2,345 lookups a
  second (39% hits), the api 690 (38%), and every miss evicted a page, so a page stayed about 5 s in an edge proxy.
- **Expected:** 0.3-0.6 cores less decoding. Two corrections to the table above:
  - An edge proxy at GOGC 300 collects on the forced two-minute cycle, so 192 MiB more to mark costs up to about 0.15
    cores over the 50 processes. The api is paced by GOGC, where a larger live heap costs no GC CPU.
  - The heap goal grows by the extra pages times 1 + GOGC/100: about +0.8 GB an edge proxy process and +1 GB an api
    process, 13 GB an edge, not 2. Both stay far under their limits (24 and 10 GiB).
- Requests get faster, not slower: a page the cache holds is not read from Redis either.
- **Measure after the roll,** at the same clock hour, by `job` and `host`:
  - `urnetwork_client_score_page_cache_bytes` above 64 MiB on the api and the five edges, and at most 64 MiB on both
    proxy hosts;
  - `rate(urnetwork_client_score_page_cache_lookups_total{result="miss"}[10m])` against `hit`: the misses are the
    decodes. A republished page is a miss at any size, so the hit rate can't reach 100%;
  - `clientScorePageDecoder` and `decodeClientScorePageBytes` in the loopback pprof of one api and one edge proxy
    process: 1.8-2.4% and 0.6-1.1% before.
- **Back:** the sizes are one constant (`model.ServiceClientScorePageCacheMaxBytes`). If the misses don't fall by a
  quarter, the pages are rewritten faster than they are read again, and 64 MiB is enough.

### Do now 6, built 12-22: the client-key record cache at 128 MiB on the api and the taskworker (item 20)

- **What it does.** Both services size the cache at start (`model.ResizeStClientKeyRecordCache`). connect and the
  proxies keep 32 MiB: the proxies hit 95% already, and the proxy hosts must not grow.
- **Before it, 12-22 06:00Z.** Full at 8,100 records in both. The api decoded 248 of 845 lookups a second, the
  taskworker 58 of 68, and each decode evicted a record.
- **Expected:** 0.06-0.1 cores, nearly all in the api. The taskworker's 15% hit rate may be one pass over all clients'
  rows, which no size below the whole set helps. Heap goals grow by about 0.5 GB a process (GOGC 400), 20 GB fleet-wide.
- **Measure after the roll,** by `job`:
  - `urnetwork_client_key_record_cache_bytes` above 32 MiB on the api and the taskworker only;
  - `rate(urnetwork_client_key_record_cache_lookups_total{result="miss"}[10m])` and the evictions beside it;
  - `decodeRecord` in an api process's loopback pprof: 1.4-2.1% before.
- **Back:** if the taskworker's misses don't move, take its line out of `cli/taskworker/main.go`.

### Do now 6, dropped 12-22: Redis's socket check at 5 s (item 18)

The saving is not there. The 0.2-0.4 cores were the whole remaining check, but nearly all of it is in the pools that
do **not** retry, and those must keep checking: a closed connection there would fail its caller.
- **connect,** four 30 s CPU profiles (12-17 and 12-21): the check is 0.40-0.47% of the process. `RedisWithDeadline`
  makes 59-73% of it, `RedisAuth` 18-33% and `RedisDoOnce` 4-7%. The pool that retries makes 0-2%, under 0.02 cores
  fleet-wide.
- **api, proxies and taskworker,** ten recordings (12-17): the check is 0.2-0.8%. Of the samples whose stack
  names the pool, the retrying pool has none in the api and the taskworker and 4 of 30 in the proxies. A pipeline's
  goroutine doesn't name its pool; if all of those were the retrying pool's, the ceiling would be about 0.2 cores
  fleet-wide. The likely figure is about 0.05, and a longer window takes only a part of it.
- **Why (inferred).** go-redis hands out the connection put back last, so in a busy pool it was put back well under a
  second ago. The 1 s window already covers nearly every checkout.
- The window stays 1 s. What is left, about 0.6 cores in connect, needs another design: a pool without retries that can
  tell a connection closed before its command from one closed during it.

## What round 3 did not check

- **One connect profile.** It covers 1 of 30 blocks for 30 s, in a quiet hour with no GC cycle in it, and g2 is known
  to walk timers more than other blocks. Fleet sizes scale its shares.
- **No allocation snapshot.** The roll gate refused it, so the allocation shares are round 2's (12-17).
- **No profile of the api, the proxies, the taskworker, gossip or mcp.** They have no profile endpoint, and perf was not
  used. Their shares are the 12-17 build's.
- **The timer walk's trigger.** It is inferred, because the census is off in production.
- **Host reads.** Only edge-3 was read.
  - No CPU model or NIC for edge-1 or edge-8, so why edge-1's kernel time per packet is 25-30% higher is not known.
  - No connect kernel stacks: pprof folds the kernel's time into the system call.
  - edge-0's whole-host recording keeps only its top 4,000 stacks.
  - Which port carries which traffic is inferred from packet counts.
  - Hard interrupt time is not accounted separately.
- **Softirq charged to no thread.** It is in host totals, not in any profile.
- **The P-384 to P-256 ratio** was measured on arm64, not on the edges.
- **The edge-2 cause.** PostgreSQL's tripled active time and +19% per commit, and the PgBouncer and PostgreSQL split,
  are the database review's.
- **Mimir's own CPU** across hosts: one 20 s census read it on edge-3 only.
- **edge-6's Redis cost per command against edge-5's** while the backup copy runs (25.0 against 20.5 µs in D0).
- **The CPU a larger heap gives back** (page faults, cache and TLB misses). A one-block trial of the GC items settles
  it.
- **connect's GC slack under a memory-limit trigger** (item 5 assumes 0.75).
- **Coverage of the surge hours.** No profile fell inside a client surge.
- **Review.** The four parts were written by separate measurements. This paper reconciles their numbers, but no second
  person has checked them.

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
