# CPUOPT20: Main's CPU after the CPUOPT updates of 12-14 to 12-17, what they delivered, and what could still be saved

This paper has two rounds. Round 2 comes first. Round 1, published on 12-17, follows it unchanged.

- **Round 1** measured the hour **N, 12-16 23:20Z to 12-17 00:20Z**, on the builds of 12-13 to 12-16. It sized round 1's
  items, and the owner approved most of them on 12-15.
- **Round 2** measures the hour **n2, 12-17 23:18Z to 12-18 00:18Z**, on the 12-17 nightly. With the 12-16 nightly
  before it, that build carries every round-1 item approved as code. n2 is N's clock hour one day later, so N to n2
  is the main comparison.

# Round 2: after the 12-16 and 12-17 nightlies

Nothing was changed on Main to make this report. The reads were:
- Mimir: instant reads at each window's end, through one shared lock;
- two 20 s `/proc` censuses of eleven hosts (no root), at 23:20Z and 23:51Z;
- one 300 s read-only sample of PostgreSQL's statistics, 23:21–23:26Z;
- **22 CPU profiles, none refused.** These are the first profiles since 12-03 for connect, the api, the taskworker and
  gossip, and since 12-13 for the proxies. Each was 30 s, taken while the SN25 validator was idle and the host was
  under 80% busy:
  - connect: 7 CPU profiles and 1 allocation snapshot;
  - proxy: 5 recordings;
  - api: 3;
  - taskworker: 2;
  - gossip: 1;
  - mcp: 1, with too few samples to use;
  - whole host: 2 (edge-0 and a proxy host).

**What runs in n2.** Every connect, api, taskworker, proxy, mcp and gossip process ran build 2026.12.17+1127213230
(server e536a1a2e, connect ac5bd6a5), and each had run it for at least 63 minutes before n2 began. No process started
inside n2. Two connect processes of the previous build were still waiting to be retired on one edge. They held no
clients and no connections. The two nightlies added these:

| Nightly | Live on Main | CPU items it carries |
|---|---|---|
| 12-16 (server 3b9b46cd7, connect e92fb15a) | 12-17 10:14Z (connect, proxy) to 14:55Z | round 1's approved code items:<br>• the stream-permission memory;<br>• connect's session hints, mint expiry, read deadline and census;<br>• removal notices build A (of 3);<br>• the score export by digest;<br>• the payout rule's draw cost and 15-minute group age;<br>• sharded hard exclusions (phase A);<br>• the window estimate's one ring read |
| 12-17 (server e536a1a2e, connect ac5bd6a5) | 12-17 22:03–22:12Z | • api GOGC 400 under a 10 GiB limit;<br>• a late Redis reply keeps its connection;<br>• connect's library: the cold hold for hosted devices, an opening contract per pair, the pacing ring's small frame |

**What else changed between N and n2.**
- **A sixth services edge, edge-8,** went live on 12-17 at 15:06Z. Every connect, api and mcp block now has six
  processes, so there are 30 of each; the taskworker has 12 and gossip 6. edge-8 runs no proxy and no Grafana stack.
- **PgBouncer pools went from 22 to 12** on 12-17 at 12:24Z.
- **Not live in n2:**
  - the warp units' poll fix: it is installed on the hosts, and the units pick it up only when they restart, after
    12-18 23:00Z;
  - removal notices builds B and C: not merged;
  - the cold hold in the proxies: the setting that turns it on missed the 12-17 nightly and ships with 12-18's.

**Hosts.** Hosts appear as short labels (edge-0 to edge-8). The two proxy-only hosts are "proxy host 1" and "proxy
host 2".

## The short version

- **Main ran on 310.2 busy cores in n2.** At the same clock hour a day earlier it was 339.0 (N), or 327.5 in N's first
  half, before a monitoring audit. That is 17–29 cores (5–8.5%) less, though the new edge-8 adds 16.6 busy cores.
  It is below 12-03's 322–330, the CPUOPT10 base, and far below the 413–440 of 12-13 and 12-14.
- **Per unit of work, the main services are cheaper than in N:**
  - connect: 4–7% (about 5–8 cores).
  - api: 6%. GC alone saves 0.94 cores.
  - proxy edges: 2% per device, and the 12-13 step is mostly gone (+8..+14% → +2..+5% at equal work). The proxy
    hosts cost 6% more per device, because each process now carries fewer devices.
  - taskworker: 5–10% per probe attempt.
  - edge-2: 9% less CPU per commit (1.26 → 1.15 ms). At the same clock hour a day apart it is 6%, from the
    smaller PgBouncer pools and the 12-16 items. The lock and buffer waits mostly went; the work per commit did not.
  - Redis: 9% fewer requests (the stream-permission and session-hint reads) and 1.7 cores less. The cost per
    request is flat.
- **Load also fell.** connect carries 10% fewer exchange connections for 3% fewer clients, and contract closes fell 11%.
  That fits the 12-17 connect library's cold hold and contract per pair: about 6 cores, inferred.
- **Round 1's approved items delivered:**

  | Item | Measured |
  |---|---|
  | Empty stream-permission reads | 11,804 a second → 0.26 |
  | Session hints (quiet hours) | revision reads 5.6k → 1.5k a second |
  | Mint expiry | 1,161 → 904 discarded `expire` events a process a second |
  | Read deadline, timer census | set once per socket read; census off |
  | Window estimate | 5.5% → 3.4% of edge proxy CPU |
  | Score export | EVAL 61.0k → 27.7k a second |
  | Hard-exclusion stage | proxy wall time −89%; api 29.4 → 7.8 ms a call |
  | api GOGC 400 | GC 1.63 → 0.44 cores |

  Two older items show in profiles for the first time: IpAssoc (6.5% → 0.6%) and the DoH chain cache (TLS dials 3.1%
  → 0.03%).
- **Not live, or not delivered:**
  - Removal notices to the holding process need builds B and C. B can merge now: build A runs on every process.
  - The warp units' poll goes live with the restarts after 12-18 23:00Z. It is now sized at 2.1–3.7 cores.
  - The payout groups' 15-minute age is **partly** delivered: reads fell 16%.
- **The largest new or open items:**
  - Keep connect's packet allowance 30 s instead of 5 s: **4.5–7 cores** (owner: how long a pair may forward after its
    last contract closes).
  - Host settings:
    - idle balancing: 3.5–5 (owner trial);
    - NUMA balancing: 3–4 (owner trial);
    - Mimir's processors: 2–3.
  - Removal notices B and C: 1.6–3.3 all-in (Redis, softirq and every reader).
  - connect's exchange deadlines with slack: 1–1.5.
  - The api's weighted selection, reading each weight once: 0.8–1.3.
  - gossip's runtime settings: 0.5–0.7.
  - The data tier:
    - the probe claim's hidden 15–17 ms a call: up to 1.0;
    - the `expire` events connect throws away: 0.9–1.8;
    - the proxies' network list: 0.5–0.9.
- **To build now, with no owner decision:** about 7–12 cores, plus 2–4 in each client-surge hour. The warp restarts
  (2.1–3.7) are already scheduled. Items for the owner to decide are worth about 15–22 cores. See "Recommendations".
- **The busy hour does not change the ranking.**
  - The 12-16 nightly's busy hour (12-17 17:30–19:30Z) ran within 1–3% of its afternoon hour per unit.
  - The packet allowance is the same size then.
  - The NUMA and idle-balancing items grow about 20% with busy.
  - The 12-17 nightly has not yet had a busy hour.

**A core** is one CPU core busy all the time. "Measured" means a counter or a profile share. "Inferred" means a model
or an estimate from a share.

## How it was measured

| Window | Hours (Z) | Builds | Use |
|---|---|---|---|
| N (round 1) | 12-16 23:20 – 12-17 00:20 | 12-13 to 12-16 lines; 25 connect, 25 api | round 1's outputs, not re-read |
| i16 | 12-16 19:50–20:50 | as N, no edge-8 | the same clock hour as i17 a day earlier |
| b16, b17 | 12-16 and 12-17, 17:30–19:30 | b17: 12-16 nightly, edge-8 live | the busy hours |
| i17 | 12-17 19:50–20:50 | 12-16 nightly, edge-8 live | splits the 12-16 nightly from the 12-17 one |
| **n2** | **12-17 23:18 – 12-18 00:18** | **12-17 nightly, everywhere** | round 2's measured hour |

- **The capture.** A waiter opened n2 by itself once every service had run the 12-17 build for an hour. It watched
  process start times every minute; a start inside n2 would have voided it, and none came. Its gates refused nothing.
  - Two fixes were needed first. Its readiness check expected five processes per block, but edge-8 made six. It also
    counted the two drained connect processes still waiting to be retired. Both were changed before n2 opened.
- **The reads.** The six service groups made about 190 Mimir queries in all, and no Loki query was needed. Every query
  went through one lock, and none ran while n2 was open.
- **The comparison.** Each group compares per unit of work, never raw cores across different hours:
  - connect: exchange connections, residents, clients, frames;
  - proxy: live devices, window clients, MB/s;
  - api: requests and a work index priced by route;
  - taskworker: probe attempts and commits;
  - edge-2: commits;
  - Redis: requests.

## Before and after

Busy cores by window (Mimir, `process_cpu_seconds_total` and `node_cpu_seconds_total`):
- "All hosts" adds every host Mimir reads.
- The edge-2, edge-5 + edge-6 and proxy-host columns are host busy.
- N's second half carried a monitoring audit on the Grafana hosts.

| Window | All hosts busy | connect | proxy | api | taskworker | gossip + mcp | edge-2 | edge-5 + edge-6 | proxy hosts | edge-8 host |
|---|---|---|---|---|---|---|---|---|---|---|
| N: 12-16 23:20 – 12-17 00:20 | 339.0 | 126.3 | 65.6 | 20.3 | 11.8 | 3.69 | 60.0 | 31.5 | 11.9 | – |
| N, first half | 327.5 | 124.4 | 65.1 | 19.8 | 11.6 | 2.25 | 57.2 | 29.6 | 11.9 | – |
| b16: 12-16 17:30–19:30 (busy) | 365.0 | 141.1 | 70.9 | 23.4 | 12.3 | 1.94 | 65.2 | 34.3 | 12.0 | – |
| b17: 12-17 17:30–19:30 (busy) | 360.8 | 137.2 | 70.4 | 24.5 | 12.4 | 1.92 | 63.4 | 33.0 | 10.9 | 11.8 |
| i16: 12-16 19:50–20:50 | 345.5 | 136.0 | 65.8 | 21.5 | 12.3 | 1.38 | 60.3 | 32.9 | 11.9 | – |
| i17: 12-17 19:50–20:50 | 344.4 | 131.4 | 68.7 | 23.7 | 12.3 | 1.59 | 59.1 | 31.4 | 11.1 | 14.2 |
| **n2: 12-17 23:18 – 12-18 00:18** | **310.2** | **113.6** | **62.8** | **18.8** | **11.4** | **2.65** | **55.8** | **29.2** | **10.5** | **16.6** |

**Per unit of work, N → n2:**

| Part | N | n2 | Unit | Change |
|---|---|---|---|---|
| connect | 126.3 cores | 113.6 | cost index against round 1's block models (S14 = 1.00) | 1.01–1.04 → 0.96–0.97 (−4 to −7%); without edge-8 0.98–0.99 |
| connect load | 1,057k exchange connections, 259k clients | 948k, 252k | exchange connections per client | 4.08 → 3.76 |
| proxy edges | 56.8 | 55.1 | cores per 1k live devices | 1.135 → 1.112 (−2.0%); equal-work step +8..+14% → +2..+5% |
| proxy hosts | 8.7 | 7.7 | cores per 1k live devices | 0.542 → 0.574 (+6%: fewer devices per process) |
| api | 20.25 | 18.77 | thousandths of a core per request a second; work index | 3.07 → 2.81; 1.01 → 0.94 |
| api GC | 1.33 | 0.44 | cores | GOGC 400 |
| taskworker | 11.84 (10 processes) | 11.45 (12) | cores per probe attempt a second (fit) | 0.126–0.129 → 0.119–0.123 |
| gossip | 3.64 | 2.59 | goroutine wake-ups per peer a second | 1.38 → 0.99 (bursty; see its section) |
| mcp | 0.050 (25) | 0.056 (30) | | nothing left to take |
| edge-2 | 60.0 | 55.8 | ms of CPU per commit (user + system) | 1.26 → 1.15 (−9%) at 44.0k → 44.7k commits a second; at the same clock hour a day apart (i16 → i17) −6% |
| Redis (48 nodes) | 26.9 cores, 200.3k requests a second | 25.2, 181.7k | µs of CPU a request | 134.5 → 138.7 (flat); pushes 76k → 84k a second |
| the hosts' own work (seven Grafana hosts) | 13.45 (first half) | 13.03 | residual: host busy minus the Go services | flat; edge-8 adds 0.78 |

**edge-8.** In n2 it carried:
- 12% of connect's exchange connections on 12.5 cores, the cheapest host per unit (index 0.80–0.83);
- 16% of api requests at 2.33 thousandths of a core per request a second (other edges 2.90).

Its fixed per-process cost is about 0.46 cores for a connect process and 0.02–0.06 for an api process. So the sixth
process per block costs about 2.7 cores in connect before any client, which its cheaper units more than pay back.

## What round 1's items delivered

| Round-1 item | Expected | Measured (N → i17 → n2) | Verdict |
|---|---|---|---|
| 1. Stop re-reading empty stream permissions | 1.4–2.3 | missing reads 11,804 → 0.25 → 0.26 a second; `AuthorizeStream` 1.75% of connect → 0.1%; connect's Redis pool hits 92.2k → 70.9k a second (with item 6) | **delivered** |
| 2. Removal notices only to the holding process | 1.5–3.0 (all three builds) | build A live everywhere at no visible cost; every proxy still reads 393 notices a second, connect 393 a process | **not yet**: B and C not merged |
| 3. The warp units' poll without `sudo` | 1.0–2.6 | installed, not restarted; edge-0 still spends 0.4–0.7 cores in `docker ps` and `sudo` | **not live**; re-sized 2.1–3.7 |
| 4. api GOGC 400 | 0.9–1.1 | GC 1.63 → 0.44 cores (i17 → n2); 0.94 at n2's load, 1.0–1.1 busy; 30 of 30 processes; +2.1 GB a process, at most 5.3 GB | **delivered** |
| 5. One timing read per window estimate | 0.8–0.95 | estimate 5.5% (12-03) → 3.4% of edge proxy CPU; −1% per device at the same clock hour | **delivered** |
| 6. connect: session hints, mint expiry, read deadline, timer census | 1.5–1.9 | revision reads 5.6k → 1.5k a second (12–19k at surge peaks); `expire` events per process 1,161 → 904; deadline set once per socket read; census 3.8M changes a second → 0 | **delivered**; hints only partly in surges |
| 7. The 12-13 step on the proxy edges | up to 5–8 | +8..+14% → +2..+5% at equal work: 1–3 cores left (n2's processes 2 h old, N's 40 h) | **mostly gone**; confirm at equal age |
| 11. Score export by digest | 0.1–0.2 | EVAL 61.0k → 27.7k a second, EVALSHA 57.3k → 92.4k, no fallbacks; Redis script command time 5.74 → 5.64 s a second (below noise) | **delivered** |
| 12. The payout rule's draw cost | 0.2–0.7 | the prune is gone from the profiles; the rule is 0.35 cores in the proxies | **delivered**, small |
| Payout groups fresh for 15 min | – | proxy database reads −16%; api skips 44% → 51% | **partly** |
| Hard exclusions sharded (phase A) | – | proxy stage 29.2 → 3.1 s of wall time a second; api 29.4 → 7.8 ms a call; its Redis node 1.10 → 0.58 cores | **delivered** |
| A late Redis reply keeps its connection | reliability | connect pool timeouts 1.6 → 0.0 a second; 1.3 late replies taken a second | **delivered** |
| CPUOPT10 #7 IpAssoc kept between passes (not measurable in round 1) | 1.2–2.2 | 6.5% → 0.6% of edge proxy CPU | **delivered**, more |
| CPUOPT10 #18 DoH through the chain cache | 0.6–0.8 | proxy TLS dials 3.1% → 0.03% | **delivered** |
| gossip processor cap (round 1 #9), taskworker GOGC 200 (#18) | 0.6–1.1, 0.3–0.45 | not built | open |

## Where the CPU goes now

| Part | Cores in n2 | Largest pieces (n2 profiles) |
|---|---|---|
| connect and its lb_alt front (30) | 113.6 | socket calls 26.5%, scheduler 20.3%, client goroutines 18.8%, exchange 17.7%, residents and forwards 15.8%, Redis client 8.6% (the packet allowance's lease read 2.3–2.7%), GC 3.2% |
| proxy (70) | 62.8 | edges: scheduler 24.7%, system calls 21.1%, hosted windows 14.2%, send loops 11.4%, TLS 11.3%, **NUMA hinting faults 5.3%**, find-providers2 4.1% |
| edge-2 (PostgreSQL and PgBouncer) | 55.8 | 21.9 s of statement time a second, about 19 backends on a CPU; contract close and create 4.4 s of it, network_client reads 1.55, the proxies' network list 1.0; PostgreSQL 38–46 and PgBouncer 7–8 cores in the censuses; a 9-minute index rebuild ran inside n2 |
| Redis (48 nodes) | 25.2 | 181.7k requests a second; command time 8.5 cores (EVALSHA 4.07, EVAL 1.57), the rest I/O that follows requests and 84k pushes a second (39k of them removal notices nobody needs, 27k `expire` events connect drops) |
| api (30) | 18.8 | `/connect/control` 26.7%, Redis client 17.4%, find-providers2 15.7% (its weighted selection 8.3%), scheduler and sysmon 22%, GC 2.3% |
| the hosts' own work | 13.0 on the seven Grafana hosts, 0.8 on edge-8 | Mimir 5–8, the warp units' `docker ps` 2.1–3.7, newidle balancing 3.5–4.5% of edge busy |
| taskworker (12) | 11.4 | probes 61–66% of a probing process (DoH handshakes 6–7%), score export 1.25–1.35 cores, debit flush 0.3 |
| gossip (6), mcp (30) | 2.59, 0.06 | gossip: scheduler 26%, GC 19%, yamux receive 21% |
| MinIO | 1.43 (N 0.86) | an operator's object-move batch, in hourly bursts of 2.3–2.7 cores |

## All opportunities, ranked (round 2)

This list joins the sections. An item that appears in two sections counts once, sized all-in. Effort: S, M or L (days,
a week or two, a month or more).

| # | Change | Cores saved at n2 (busy hour) | Sure? | Effort, risk | Status | Section |
|---|---|---|---|---|---|---|
| 1 | connect's packet allowance: keep a positive contract-hole lease 30 s, not 5 s | 4.5–7 (same) | connect measured (2.7% of it, 31k reads a second); Redis inferred | S as a setting, M with the closing process dropping its own cache; medium | **applied** (owner 12-18: 30 s + drop on close); rides the 12-19 nightly | connect 1, data 5 |
| 2 | Idle-balancing trial on one edge | 3.5–5 (4–6) | inferred from kernel shares (newidle 2.5–5.7% of edge service CPU) | S trial; wake-up latency | **owner**; open since CPUOPT10 | small 2 |
| 3 | NUMA balancing off, one-edge trial | 3–4 (2.7–3.2 measured in the api and edge proxies; connect not profiled for it) | measured shares, net effect unknown | S trial; remote-node memory | **owner**; open since CPUOPT10 | small 3, proxy 1, api 3 |
| 4 | Restart the warp units on the installed warpctl (no `sudo`, one engine listing a pass) | 2.1–3.7 | measured on edge-0, inferred elsewhere | S, low | **approved; restarts planned after 12-18 23:00Z** | small 1 |
| 5 | Removal notices only to the holding process: build B now, C a nightly later | 1.6–3.3 all-in (Redis 1.3, softirq 0.8, the proxies' and connect's reads 1.0) | counted pushes and shares | M (built), medium | **approved**; B can merge now: build A runs on every process | data 1, proxy 2, connect 4 |
| 6 | Mimir's processors: a core limit for the Grafana bundle, one edge first | 2–3 | inferred (Mimir follows CPU count, not pushes) | S trial; slower fan-out queries | open since round 1 | small 4 |
| 7 | connect surges: a larger key-event merge buffer; a new listener reuses its group's last revision | about 0 in a quiet hour; 2–4 in a surge hour | inferred | S, low | **built 12-20** (connect 2) | connect 2 |
| 8 | connect's exchange deadlines with slack (refresh at half the budget) | 1.0–1.5 | profile share 1.14% plus timer work | S, low–medium | **declined by the owner 12-18**: timings stay exact (CPUOPT-KEEPALIVE.md, 10-30) | connect 3 |
| 9 | api: the weighted selection reads each candidate's weight once | 0.8–1.3 (1.0–1.6) | measured share (3 recordings) | S, low: identical picks | new | api 1 |
| 10 | GOMAXPROCS 2 on one edge proxy block | 1–2.5 | inferred (scheduler 24.7% of edge proxy CPU) | S trial | **owner** | proxy 6 |
| 11 | The `expire` events connect throws away (27.1k a second): label them, then keep TTL refreshes off subscribed keys | 0.9–1.8 | counted pushes | S–M, low–medium | 12-18: label by pattern and the peer update's KEEPTTL built; the heartbeat cut waits for the labelled split (owner) | data 3 |
| 12 | gossip: GOMAXPROCS 8 and GOGC 400 in code, as the api | 0.5–0.7 (1–1.5 in a burst hour) | measured shares | S, low | open since round 1 (the cap) | twmg 1 |
| 13 | The probe claim's 15–17 ms a call outside execution (planning, most likely) | up to 1.0 (edge-2) | measured gap, cause inferred | S to name, M to fix | new | data 2 |
| 14 | Fewer api processes, 30 → 15–20 | 0.5–1.2 | inferred from sysmon | S | **owner** | api 2 |
| 15 | gossip: name what wakes it per peer | about 1 on the daily mean, 2–4 in a burst | cost measured, cause not | M | open since round 1 | twmg 3 |
| 16 | The proxy hosts' NIC link power state | about 1.0 | measured on one host | S | **owner**; only while they serve | small 6 |
| 17 | The proxies' network list answers an unchanged list without a read | 0.5–0.9 (edge-2) | statement measured, saving inferred | M, low | new (calls +60% since N) | data 4 |
| 18 | Score-page cache 64 → 256 MiB (edge proxies and the api) | 0.3–0.65 | cache full, measured; saving inferred | S, low; more memory | open since CPUOPT8 | proxy 3, api 4 |
| 19 | One window estimate per send-loop turn | 0.5–1.0 | inferred | M, medium | open (CPUOPT10 #11, second half) | proxy 5 |
| 20 | The contract-lease read without its prune (CPUOPT7 R1) | 0.7–1.1 (Redis), less after item 1 | inferred | M, medium; benchmark first | open | data 5 |
| 21 | Probe tunnels' DoH: offer no P-384; share session tickets within a pass | 0.35–0.55 | measured share | S–M, low | new | twmg 2 |
| 22 | taskworker GOGC 200 in code | 0.3–0.4 | inferred | S, low | open since round 1 | twmg 4 |
| 23 | find-providers2 holds a thin answer before asking again | 0.3–1 | inferred | M, medium | open since round 1 | proxy 7 |
| 24 | The blackhole detector's per-channel poll | 0.3–0.7 | inferred | M, medium | new | proxy 8 |
| 25 | Alert rules on two Grafanas, not seven | 0.3–0.7 | inferred | S, low | open since round 1 | small 5 |
| 26 | A fresh connect PGO profile from n2's profiles | 0–1.3 | inferred | S, low | open since CPUOPT10 #8 | connect 5 |
| 27 | Score export: plain SET where no newer value can be overwritten | up to 1 (Redis) | inferred | M, medium | open since round 1 | twmg 5 |
| 28 | Smaller: net-escrow partial passes (0.2–0.35); scripts still sent as text (0.1–0.3); api GOMAXPROCS 4 trial (0–0.5); client-key cache 128 MiB (0.1–0.15); the evidence retention's timeouts and pending_task's dead rows (checks); the rest of the PostgreSQL list (0.3–0.8) | 0.7–2.1 | mixed | S–M | open | data 6–10, api 5–6 |

**Shipping, nothing to decide:** the cold hold in the proxies, with the 12-18 nightly: 0.3–0.8 cores (inferred).

**Not approved (owner, 12-15), re-sized only:**
- Handling a forwarded frame at once when nothing waits: 1.6–2.5.
- Fewer, larger connect processes: 5–6 for 12 fewer (0.45 cores of fixed work a process).
- Fewer, larger proxy processes on the edges: not re-measured.

**Rejected by design (owner, 12-15):** one shared exchange link per pair of connect processes. It is not proposed again.

**Not proposed:**
- The probes' two contracts per attempt (about 0.7 cores plus PostgreSQL). They are how a provider admits probe
  traffic and is paid for it: a design question for the owner.
- A GOMAXPROCS cap for connect (the owner dropped it on 11-22).

**Dropped:** fewer pushed Mimir series. edge-4's pushed samples doubled with no CPU change, so it is worth under 0.1 core.

**Do not count twice:**
- Item 5 includes the Redis and softirq parts and the reads in the proxies and connect.
- Items 1 and 20 are the same Redis reads: item 1 removes 60–80% of them, which shrinks item 20.
- Items 2, 3 and 10 overlap in the edge proxies' scheduler and fault time: trial them one at a time.
- Items 12 and 15 overlap in gossip's GC.
- Item 7 counts only in surge hours. A surge comes every 70–80 minutes and lasts 20–30.

## Recommendations

**Build now: small, low risk, no owner decision.** About 7–12 cores, plus 2–4 in each surge hour. Each change gets a
test that fails before it, as connect/CODESTYLE.md asks.
1. **Merge removal notices build B now, and build C one nightly later** (item 5, 1.6–3.3). Build A has run on every
   connect and proxy process since the 12-16 nightly, which was B's gate.
2. **api: read each weight once in the weighted selection** (item 9, 0.8–1.3). The picks stay identical. The test is
   `TestWeightedSelectFuncReadsEachWeightOnce`.
3. **connect: a larger key-event merge buffer, and a new listener reuses its group's last revision** (item 7, 2–4 in
   each surge hour).
4. **Label connect's dropped `expire` events by keyspace pattern, then move the TTL refreshes off subscribed keys**
   (item 11, 0.9–1.8).
5. **Set the runtime in code:** gossip GOMAXPROCS 8 and GOGC 400 (item 12, 0.5–0.7), and taskworker GOGC 200 (item 22,
   0.3–0.4), as the api does since f58370d52.
6. **Mimir: a core limit for the Grafana bundle on one edge**, then the rest (item 6, 2–3). Alert rules on two
   Grafanas (item 25, 0.3–0.7).
7. **Score-page cache to 256 MiB** on the edge proxies and the api, one block first (item 18, 0.3–0.65).
8. **Probe tunnels' DoH:** no P-384, and shared tickets within a pass (item 21, 0.35–0.55).
9. **Name the probe claim's hidden time** with one `EXPLAIN (SUMMARY)`, then fix it (item 13, up to 1.0).
10. **Rebuild connect's PGO profile from n2's seven profiles** and A/B it on one block (item 26, 0–1.3).

**Already scheduled.** Re-measure each at the same clock hour after it lands.
- The warp unit restarts after 12-18 23:00Z (item 4, 2.1–3.7).
- The cold hold in the proxies, with the 12-18 nightly (0.3–0.8).

**Needs the owner.** About 15–22 cores.
- **The packet allowance** (item 1, 4.5–7, the largest item):
  - The question: how long may a pair keep forwarding, unpaid, after its last contract closes early? Today it is up
    to 5 s.
  - The proposal: 30 s, with the process that closes a contract dropping its own cached allowance at once.
- **Host trials, one edge at a time:**
  - NUMA balancing off (item 3, 3–4);
  - idle balancing (item 2, 3.5–5);
  - GOMAXPROCS 2 on one edge proxy block (item 10, 1–2.5);
  - the proxy hosts' NIC power state while they still serve (item 16, about 1).
- **connect's exchange deadlines with slack** (item 8, 1.0–1.5). An operation would be promised at least half its
  timeout instead of all of it.
- **Fewer api processes,** 30 → 15–20 (item 14, 0.5–1.2). The owner's "not now" on fewer connect processes does not
  cover the api.
- **Still not approved since 12-15,** re-sized only: the forwarded-frame fast path (1.6–2.5) and fewer, larger
  connect processes (5–6).

**Next measurements.**
- 12-18 19:50–20:50Z: the proxies' step at equal process age.
- The 12-18 busy hour: the first busy hour on the 12-17 build.
- The hour after the 12-18 nightly: the cold hold.
- A connect profile inside a client surge.

## What round 2 did not check

- **The busy hour on the 12-17 build.** The next one is 12-18 17:30–19:30Z. Busy-hour sizes come from b17 (12-16
  nightly) and scale with busy.
- **The proxies' 12-13 step at equal process age.** n2's proxies were 2 hours old, N's 40. The same clock hour on 12-18
  (19:50–20:50Z, processes about 22 h old) settles it.
- **The cold hold in the proxies.** It ships with the 12-18 nightly. Measure per device at the same clock hour after it.
- **A profile inside a client surge.** One surge comes every 70–80 minutes, never on edge-8. The surge's own work and the
  key-event cascade (connect item 2) are not separated.
- **Coverage.**
  - The profiles cover 7 of 30 connect processes, 3 of 30 api, 5 of 70 proxy, 2 of 12 taskworker and 1 of 6 gossip,
    30 s each.
  - mcp's recording caught 13 samples.
  - The whole-host recordings keep only their top 4,000 stacks.
  - Mimir's and Loki's frames are unresolved.
- **Review.** The sections were written by separate measurements and have not been checked by a second person.

## connect and its lb_alt front (round 2)

### 1. The short version

- **connect used 113.6 cores in n2, against 126.3 in N** (the same clock hour a day earlier), for 252k H1 clients, 449k residents, 948k exchange connections and 1.33M frames a second (N: 259k, 450k, 1,057k, 1.35M). **Per unit it is 4–7% cheaper** (cost index, S14 = 1.00, split-frame models: 1.01–1.04 → 0.96–0.97; 0.98–0.99 without edge-8), about 5–8 cores; the rest is load: 10% fewer exchange connections for 3% fewer clients, which fits the 12-17 cold hold (inferred).
- **Round 1's connect items delivered.** Stream permissions: reads that find nothing 11,804 a second → 0.26, `AuthorizeStream` 1.75% of connect → 0.1%, Redis pool hits −23% (92.2k → 70.9k a second). Session hints: revision reads 5.6k → 1.5k a second. Mint expiry: 904 discarded `expire` events a process a second, S14's 905 (981–1,053 in afternoon hours). The read deadline is set once per socket read (0.50% of connect); the census is off; removal-notice build A costs nothing visible.
- **The largest new item is the packet allowance.** `ReadContractHoleLease` is 2.7% of connect: one Redis script per forwarding pair every 2.5 s, 31k a second. A 30 s freshness would save about **4.5–7 cores** with Redis. It needs the owner's choice of how long a pair may keep forwarding after its last contract closes.
- **A client surge comes every 70–80 minutes** (+50k H1 clients, +250k exchange connections for 20–30 min, never on edge-8): connect runs 15–20 cores higher at its 5-minute peak, key-event epochs end up to once a second fleet-wide, each process restarts a full resync of every listener, and revision reads climb back to 12–19k a second. One ended just as n2 began (23:03–23:23Z, peak 0.44 resubscriptions a second); n2 itself was quiet.
- **edge-8 is the cheapest host per unit.** It carried 12% of the exchange connections on 12.5 cores, at an index of 0.80–0.83. A connect process costs about 0.45 cores before any client, so the 30 processes carry about 13.5 cores of fixed cost.

### 2. How it was measured

- **Windows:** N (round 1: 12-16 23:20Z–12-17 00:20Z, old builds, 25 processes); i17 (12-17 19:50–20:50Z) and b17 (17:30–18:30Z, the busy hour), the 12-16 nightly on all 30 processes; **n2: 12-17 23:18Z–12-18 00:18Z**, build 2026.12.17+1127213230 on every process for at least 67 min before it, marked clean by the waiter. No process started inside any of them.
- **Reads:** 22 Mimir queries (tag r2-connect), instant at each window's end over 60 minutes; five of them range reads at 5-minute steps for the surges' shape (12-16 15:00–21:00Z; 12-17 15:00–21:00Z twice and 17:30–19:40Z; 12-17 22:48Z–12-18 00:18Z).
- **Code:** server e536a1a2e, where the code sits under `v2026/` (file:line refers to that tree); connect ac5bd6a5; warp 9c94b3ef.
- **lb_alt** is connect's own TLS/h3 front. Warp's `services/lbalt.go` describes "the lb_alt service, which only connect may be", which binds an lb interface in place of nginx. It is not the "alt" api host retired on 11-20.
- **Profiles:** the waiter's 30 s CPU profiles, validator idle, host busy 0.45–0.60, none refused: edge-0 g2 23:18Z (7.0 cores; the only one holding a GC cycle), edge-7 g3 23:19Z (4.3), edge-1 g3 23:20Z (4.0), edge-1 g1 23:21Z (4.7), edge-3 g2 23:21Z (4.7), edge-0 beta 23:23Z (0.48), edge-4 g3 23:24Z (4.3); one allocation snapshot of edge-0 g2 (23:24Z). Shares are weighted by CPU over the six loaded blocks; the beta block is reported apart. They fall in the tail of the 23:03–23:23Z surge.
- **Units:** as in round 1: H1 clients, residents, exchange connections (both ends), and frames over sockets plus frames handed over in process. The index is the actual cores divided by the cores that round 1's S14 block models predict.

### 3. Before and after per unit of work

| | N | b17 (busy) | i17 | **n2** |
|---|---|---|---|---|
| build; processes | 12-14/12-15; 25 | 12-16 nightly; 30 | 12-16 nightly; 30 | **12-17 nightly; 30** |
| connect cores | 126.3 | 137.8 | 131.4 | **113.6** |
| H1 clients; residents | 259k; 450k | 270k; 486k | 269k; 478k | **252k; 449k** |
| exchange connections; per H1 client | 1,057k; 4.08 | 1,055k; 3.90 | 1,050k; 3.90 | **948k; 3.76** |
| frames (k/s); in-process share | 1,354; 0.47 | 1,587; 0.52 | 1,563; 0.52 | **1,326; 0.53** |
| contract closes /s | 1,368 | 1,525 | 1,503 | **1,219** |
| cores per 1k exchange connections | 0.120 | 0.131 | 0.125 | **0.120** |
| cores per 1k residents | 0.281 | 0.284 | 0.275 | **0.253** |
| thousandths of a core per H1 client | 0.488 | 0.510 | 0.488 | **0.451** |
| cores per million frames/s | 93.3 | 86.8 | 84.1 | **85.7** |
| **cost index, split-frame models: all; without edge-8** | 1.01–1.04 | 1.01; 1.00 | 0.98; 0.99 | **0.96–0.97; 0.98–0.99** |
| GC share; heap in use, RSS per process (GOGC 500) | 3.5%; 19.7, 27.9 GB | 3.3%; 16.6, 23.6 GB | 3.2%; 16.6, 23.5 GB | **3.2%; 14.3, 20.3 GB** |
| goroutines per resident | 38.7 | 37.3 | 37.6 | **35.8** |
| sched p99, worst block | 50 ms (edge-1 g3) | 41 ms (edge-1 g3) | 36 ms (edge-1 g3) | **29 ms (edge-1 g1)** |
| Redis pool hits /s; per resident | 92.2k; 0.205 | 106.0k; 0.218 | 80.7k; 0.169 | **70.9k; 0.158** |
| PostgreSQL checkouts per close | 9.0 | 9.2 | 9.3 | **11.1** |
| allocation GB/s; mallocs M/s | 1.41; 13.7 | 1.56; 15.4 | 1.49; 14.6 | **1.35; 13.1** |

- **N → n2, the same clock hour.** Per unit: −6.7% and −5.2% on the two split models; −4.3% and −3.3% without edge-8. The 12-16 nightly alone (N → i17) was −3 to −6%; the 12-17 nightly (i17 → n2) added −1 to −2%, a floor, since i17 is an afternoon hour and round 1 found those a few percent cheaper than night hours. Fewer exchange connections per client (4.08 → 3.76) and contract closes (−11%) are load the 12-17 connect library removed: at S14's 0.054 cores per 1k exchange connections about 6 cores (inferred; the cold hold d747fe34 and the opening contract per pair 73af21e6 cannot be separated).
- **edge-8** cost 0.80–0.83 of the model in n2 (no proxy, no Grafana stack, scheduler p99 0.1 ms). n2's own block fit puts the fixed cost at 0.46 cores a process (0.41 at S14; the beta blocks 0.33–0.55), so its six processes add about 2.7 cores of fixed work, more than paid back by its cheaper units.
- **edge-1** is still 12–14% over the fit. Its g1 and g4 blocks have a scheduler p99 of 27–29 ms (the hosts group's question).
- **The busy hour on the 12-16 nightly** (b17) ran at an index of 1.01–1.03 against i17's 0.98 at nearly the same load. The two surges in it explain that difference (section 6, item 2).

### 4. What round 1's items delivered (connect)

| Item | Round-1 expected | Measured: N → i17 → n2 | Verdict |
|---|---|---|---|
| Stop re-reading empty stream permissions (c8006b85d) | 1.4–2.3 | missing reads 11,804 → 0.25 → 0.26/s; all reads 12.4k → 0.68k → 0.55k/s; `AuthorizeStream` 1.75% of connect (12-03) → 0.1% | **delivered**, more than the 90% expected |
| Session hints every 5 min (a57e8a9e8) | 0.5–0.8 | revision reads 5.6k → 1.8k → 1.5k/s (51 a process); b17 8.2k/s; 12–19k in a surge's 5-min peaks; Redis time 9.4 → 1.2 s/s | **delivered** in quiet hours; **partly** in surges (item 2) |
| Removal notices, build A (35662bcc5) | nothing until build C | received per process 379 → 409 → 393/s, 99.5% ignored; `check_read` only around resubscriptions (2.7/s in n2, 0 in i17); reader 0.24% of connect | **live, no cost**; builds B and C not merged |
| Mint expiry hourly (b3bf81327) | about 0.35 | discarded `expire` events per process 1,161 → 1,053 → 904; S14 (sessions off) 905; b17 981 | **delivered** at night; afternoon hours carry 80–150 more a process |
| Read deadline at a socket read (3da8d9f22) | 0.3–0.45 | counter gone with the census. In n2 the read deadline is set only from `exchangeIOCountingReader.Read` (0.50%); no set per buffered frame | **delivered** (by profile; the old cost was not profiled) |
| Timer census off (7a88fabec) | about 0.3 | 3.8M changes/s → 0; census frames 0.07% of connect | **delivered** |
| REDISPOOL2's note (pool hits −12% after 12-16) | — | 92.2k → 80.7k → 70.9k/s; the stream and revision reads explain the first step | explained |
| 12-17: Redis late reply keeps its connection (27433ebc0) | reliability | 1.33 late replies taken a second; pool timeouts 1.6 → 0.0/s; wrapper 0.06% flat | **delivered**, negligible cost |
| 12-17 connect library: cold hold, opening contract per pair, pacing ring (697cc28e) | load and memory | exchange connections per client −8%; closes −11%; heap per process −14%; goroutines per resident 37.6 → 35.8 | **seen as load** (about 6 cores), not separable |

### 5. Where the CPU goes now

Shares of connect CPU in n2 (six loaded blocks, weighted by CPU) beside CPUOPT10's ten profiles of 12-03. A row counts a sample when its stack holds a matching function anywhere, so rows overlap.

| Part | 12-03 | n2 | n2 range | Largest pieces |
|---|---|---|---|---|
| scheduler (`findRunnable`) | 21.0 (18.8) | 20.3 (18.7) | 18.2–21.7 | `stealWork` 6.3; `futex` 3.9; beta block 30.4 |
| socket calls | 25.3 | 26.5 | 22.7–29.0 | |
| `select` | 8.4 | 8.0 | 7.6–8.6 | |
| client goroutines (H1) | 17.5 | 18.8 | 17.6–20.3 | worker pool 18.7; `writeConnectH1UserReadyBatch` 6.6 |
| exchange goroutines | 16.7 | 17.7 | 14.3–20.3 | `Framer.WriteBatchWithStorage` 11.4 (both sides) |
| residents and forwards | 18.2 | 15.8 | 14.2–17.4 | `runClientForwardIngress` 4.1; the resident's connect client 3.5 |
| front HTTP | 5.1 | 3.9 | | `net/http` serve 3.5 (10.2 counting the front's socket writes under client TLS) |
| TLS handshakes; writes; reads | 3.1 | 2.2; 6.5; 5.1 | | |
| Redis client | 9.4 | 8.6 | 6.7–10.6 | **contract-hole lease 2.3**; pool 6.4 (health checks 0.5); beta block 23 |
| PostgreSQL: pgx; with our code | 2.6; 3.8 | 2.4; 3.2 | | `CloseContract` 2.0 |
| QUIC | 3.2 | 1.8 | 1.2–2.0 | |
| GC; allocation | 3.3; 4.5 | 3.2; 3.9 | GC 0–13.4 | GOGC 500: one cycle every 122 s a process |
| gob | 1.12 | 0.0 | | typed records |
| `timers.check`; `timers.adjust` | 3.1; | 2.8; 1.3 | | |
| deadline sets (`exchangeDeadline.refresh`) | | 1.1 | | write 0.64, read 0.50 |

- **Top frames of our own code**, cumulative: `ReadContractHoleLease` 2.7, `CloseContract` 2.0, session lease checks 0.9, `GetResidentForClient` 0.8, the key-event subscriber 0.5, stream hop listeners 0.4, the removal-notice reader 0.24, `AuthorizeStream` 0.1.
- **Allocation** (edge-0 g2; bytes allocated and live heap): per-connection buffers, which follow connection churn: `addTransportWithEdge` 8.8% and 19%, `addForwardWithReceive` 7.0% and 16%, `bufio.NewReaderSize` 6.5% and 13%. `contractHoleKeys` (item 1's key text) is 1.3% of bytes.
- **The beta block** (0.48 cores, about 600 clients) shows the fixed cost of a process: Redis client 23%, pubsub receive 13%, key-event subscriber 3.1%, removal notices 2.6%, scheduler 30%.

### 6. New and remaining opportunities

| # | Change | Cores at n2 (busy hour) | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | Packet allowance: keep a positive contract-hole lease 30 s, not 5 s | 4.5–7 (same) | connect measured; Redis inferred | S (a setting), medium; M with invalidation | **applied** (owner 12-18: 30 s + drop on close) |
| 2 | Surges: a larger key-event merge buffer; a new listener reuses its group's last revision | about 0 (2–4 in a surge hour) | inferred | S, low; M to find the dispatcher's stall | new |
| 3 | Exchange deadlines with slack | 1.0–1.5 | profile share; saving inferred | S, low–medium | new; needs the connect owner's view |
| 4 | Removal notices, builds B and C (connect's part) | about 0.55 | inferred | M, low–medium | approved; not merged |
| 5 | A fresh PGO profile from n2's seven profiles | 0–1.3 | inferred | S, low | open since CPUOPT10 #8 |
| — | Forwarded frame handled at once (`runClientForwardIngress` 4.1%) | 1.6–2.5 | inferred | M, medium | not approved (owner 12-15) |
| — | Fewer, larger processes (fixed 0.45 a process, 30 now) | 5–6 for 12 fewer | fit | M, high | not approved (owner 12-15) |

Not re-proposed: a GOMAXPROCS cap for connect (the scheduler is 20%; dropped by the owner on 11-22, CPUOPT7 R17), and one shared exchange link per pair, which stays **rejected by design** (owner 12-15).

#### 1. Packet allowance: re-read the contract-hole lease less often (new)
- **What.** Every forward asks `HasActiveContract` (connect/resident_contract_manager.go:74). A positive answer is cached for `ContractManagerCheckTimeout`, 5 s (connect/resident.go:843), and refreshed in the background at half of that, so each forwarding pair in each resident runs `model.ReadContractHoleLease` (model/subscription_contract_hole.go:109) every 2.5 s: one EVALSHA of a script with GET, two PTTL, ZCARD, TIME, ZREMRANGEBYSCORE and ZREVRANGE. The lease already carries its own deadline (`validUntil`: the Redis TTL, capped by the last member contract's deadline); the 5 s only bounds how long a pair keeps forwarding after its last contract closed early.
- **Evidence.** n2: 31.0k reads a second (29.2k positive, 1.8k missing), plus 6.0k checks refused without a read; i17 35.9k reads. The profiles put the read at 2.7% of connect (3.1 cores, about 100 µs a read); it is 44% of connect's Redis pool hits.
- **Saving.** A 30 s freshness (refresh at 15 s) removes 60–80% of the reads: connect 1.8–2.4, Redis 2.5–3.4 at round 1's 134.5 µs a request (inferred; the script is heavier than the average request), softirq 0.4–1.0: **about 4.5–7 cores**, about the same in the busy hour (allowance checks 44.8k in b17, 44.4k in i17).
- **Risk.** Medium: a pair could keep forwarding, unpaid, up to 30 s instead of 5 s after its last contract closed early. The connect process that closes a contract already removes its hole member (2.3k removals a second come from connect); dropping the cached allowance there narrows the window for residents on that process, but a pair's other processes still need the timeout. The owner decides the window. Effort S for the setting, M with the invalidation.
- **First failing test.** A resident forwarding on one pair for 60 s against a counting fake reader makes 24 reads today, and at most 4 after. A pair whose member is removed stops within the chosen window.
- **Applied (12-18; owner: "30 s + drop on close").** `ContractManagerCheckTimeout` is 30 s, refreshed in the background at 15 s, and still capped by the lease's `validUntil`. The connect process that commits a close (or a dispute or invalidation) of a pair's contract drops that pair's cached allowance at once, in its own residents of both ends. The model calls a revocation listener carried on the resident controller's context, after the Redis event ran (`model.WithContractHoleRevocationListener`, `Exchange.dropContractAllowance`, `residentContractManager.DropContract`). The next packet re-reads at once, inside the pair's one-second read spacing. A read in flight at the drop answers its own packet and caches nothing. Another process's close is seen at the pair's next refresh, so the pair stops within 30 s. Tests: connect/resident_contract_lease_window_test.go (24 reads before, 4 after; a remote removal stops at the 15 s refresh; never past `validUntil`; drop, a drop during a read, the exchange and the controller context), connect/resident_contract_close_drop_db_test.go (a CloseContract control frame stops the next packet through the real controller, model and Redis), and model/subscription_contract_hole_revocation_test.go (the listener runs after the member left Redis, on both connect close paths). Merged after the 12-18 nightly cut; it ships in the 12-19 nightly.

#### 2. The surges' key-event epoch ends (new)
- **What.** All keyspace events of a process go through one merge channel of 1,024 messages (redis.go:752, :809). When the dispatcher falls behind, the drain drops an event and ends the epoch (:902). The resubscription runs `resyncAll` (connect/key_event_subscriber.go:243): it re-reads every peer, hop and close listener and rechecks every session lease (a PostgreSQL read each), spread over 30 s (connect/resident.go:814), and kicks every session group's revision read (connect/session_notifications.go:145); a new resubscription cancels the running resync and starts it again. Separately, every new listener kicks its group's revision read (:79), even when no event arrived since the last read.
- **Evidence.** 12-17 15:00–21:00Z had five surges, each +50k H1 clients and +250k exchange connections for 20–30 min, on every edge but edge-8. In each, merge drops and resubscriptions reached 0.7–1.1 a second fleet-wide: one per process every 30–40 s, shorter than the resync's spread, so the resync never finishes. Revision reads rose to 12–19k a second, Redis pool hits to 1.5–2 times the floor, and connect by 15–20 cores at the 5-minute peak. On 12-16, on round 1's builds, the same surges peaked at 0.2–0.3 resubscriptions a second; the one just before n2 (23:13Z) at 0.44; n2 averaged 0.005.
- **Saving.** The surge's own work and the cascade are not separated: no profile was taken inside a surge. The busy hour's per-unit excess (b17 1.01–1.03 against i17 0.98) bounds the cascade at about 2–4 cores in a surge hour. In n2 it was about 0.
- **Risk.** Low for a larger buffer (memory only; a drop still ends the epoch) and for reusing an unchanged revision. Effort S. Finding why the dispatcher stalls in a surge is M.
- **First failing test.** A 10k-a-second event burst into a merge whose consumer pauses for 200 ms ends the epoch at 1,024 and does not with the larger buffer.
- **Built (12-20).** From 12-20 02:15Z the cascade ran outside the surges too: resubscribes 0.07 → 1.39 a second over the fleet, lease rechecks 6.2k → 18.4k a second, past the revocation check's 250 ms Redis budget (counted unchecked, the bounded fail-open; no refusal). The build:
  - the merge holds 32 * 1024 messages (`RedisKeyEventSubscriptionSettings.MergeBufferSize`; the per-node buffer stays 1,024), and a drop still ends the epoch;
  - a resync never restarts one still running (connect/key_event_resync.go `keyEventResyncQueue`): what it has yet to reach keeps its place, only what it reached goes again;
  - a resync rechecks the leases of only the networks whose revocation event key exists. A revocation writes `{ns_<network>}rid` after its records refuse the sessions, and the key lives an hour, so one missed in a gap is still rechecked at once by the next epoch. A network whose read goes unanswered, and every network when the last completed sweep started more than 30 minutes before, is rechecked as before. The corrective poll follows the same rule;
  - a new hint listener reuses its group's last revision while no inventory event or resync came after that read.
  - Tests: `TestRedisKeyEventMergeHoldsABurstWhileItsConsumerPauses`, `TestKeyEventBurstWithAPausedDispatcherKeepsTheEpochAndRechecksNoLease`, `TestKeyEventRevocationMissedInAnOverflowIsEnforcedWithinTheSpread` and `TestSessionHintListenerReusesItsGroupsCurrentRevision` fail before and pass after.

#### 3. Exchange deadlines with slack (new)
- **Declined by the owner on 12-18.** Timings stay exact. The same slack (re-arm at two thirds) ran for a day in
  October (9976fe0f4) and was taken out for the owner's rule in CPUOPT-KEEPALIVE.md (d6aab314a, 10-30): a stalled
  operation stops on time, and a healthy one keeps its entire budget. Slack breaks one side or the other.
- **What.** `exchangeDeadline.refresh` (connect/resident.go:2923) reuses only an identical absolute deadline. So every `WriteMessage` (:3179, :3233) and every socket read (:3022) installs a new one: a `pollSetDeadline` and a runtime timer change each time.
- **Evidence.** 1.14% of connect (write side 0.64, read side 0.50), plus part of `timers.adjust` (1.3%).
- **Saving.** Refresh only when less than half the budget is left (WriteTimeout 30 s, ExchangeReadTimeout 15 s). Nearly every set goes: about 1.0–1.5 cores, inferred.
- **Risk.** Low–medium: an operation is promised at least half its budget instead of all of it, which the code's comment rules out today. Effort S.
- **First failing test.** 1,000 writes within 1 s on one socket set the deadline 1,000 times today, and once after.

#### 4, 5: approved and open items
- **Removal notices, builds B and C.** connect still reads 11.8k notices a second and ignores 99.5% of them. Round 1's 0.45 cores, scaled, is about 0.55 with Redis; it arrives with build C.
- **A fresh PGO profile.** `cli/connect/default.pgo` is still 12-04's. n2's seven profiles of the running build are the input: rebuild it with `cli/pgoprofile` and A/B one block.

### 7. Not checked

- **A profile inside a surge.** Who the surge's clients are: they never reach edge-8, the one services edge with no proxy, which points at the proxies' hosted clients (inferred; for the proxy group). Their period is 70–80 minutes.
- **The busy hour on the 12-17 nightly.** Only b17 was read, on the 12-16 nightly.
- **The Redis side of item 1,** the script's own cost per call. That needs the data group's command statistics.
- **edge-1's scheduler latency.**
- **PostgreSQL checkouts per close**, up from 9.0 to 11.1 (the db group).

## proxy (round 2)

### 1. The short version

- **The 70 proxies used 62.8 cores in n2** (edges 55.1, proxy hosts 7.7), against 65.6 in n (same clock hour) and 68.7
  in i17. Per 1k live devices: edges 1.135 (n) -> 1.121 (i17) -> 1.112 (n2), -2.0%; proxy hosts 0.542 -> 0.574, +5.9%
  (fewer devices per process).
- **The 12-13 step on the edges is mostly gone**: at equal work +8..+14% (n), +6..+12% (i17), +2..+5% (n2), now 1-3
  cores against round 1's 5-8. Caution: n2's processes were 2 h old (n 40 h).
- **The 12-16 nightly's proxy items saved 0.6-1.6 cores** (i16 -> i17, same clock hour; expected 1.0-1.65): the window
  estimate is 3.4% of edge own CPU (5.5% in CPUOPT10), and the hard-exclusion stage fell from 29.2 to 3.1 s/s of wall
  time. Two older items show delivered in the profiles: IpAssoc 6.5% -> 0.6%, TLS dials 3.1% -> 0.03%.
- **New: NUMA balancing costs the edge proxies 2.6 cores (3.0 busy hour)**: hinting page faults are 5.1-5.6% of edge own
  CPU, 0% on both single-node proxy hosts. Largest item here; an owner setting.
- **The cold hold (connect 44d306da) is not live in the proxies**: the proxy setting that turns it on (`UserTrafficCarried`,
  server 1d94183b8, merged 8918d0a6b 18:47Z 12-17) missed the 12-17 nightly (server e536a1a2e). It ships 12-18.
- **Every proxy still reads every removal notice** (393/s each, 1.1 cores over the 70). Build B (approved, not merged)
  sends the proxies' own retirements, 201 of the 393, to connect only.

### 2. How it was measured

- **Windows (Z):** i16 12-16 19:50-20:50 (SVC1215); b17 12-17 18:30-19:30, busy hour, and i17 19:50-20:50 (12-16
  nightly 2026.12.16+1126789500: server 3b9b46cd7, connect e92fb15a); **n2 12-17 23:18-12-18 00:18** (12-17 nightly
  2026.12.17+1127213230: server e536a1a2e, connect ac5bd6a5, proxy c5853b9f). n and q12n from round 1's outputs. Go
  1.27.5, GOMAXPROCS 4, GOGC 100 everywhere. Process age at the end: 2.1 h (n2), 10.4 h (i17), 40 h (n). No proxy on edge-8.
- **Mimir**: 31 instant reads at each window's end over 60 min, none while n2 ran; no Loki.
- **Profiles** (waiter lane B, 30 s perf at 99 Hz, validator idle, none refused): proxy host 1 g4 23:19Z (0.46 cores,
  host 25% busy), edge-7 g4 23:21Z (1.17, 56%), proxy host 2 g5 23:25Z (0.45, 23%), edge-3 g5 23:26Z (0.91, 56%), edge-1
  g3 23:31Z (1.24, 49%); a 20 s whole-host recording of proxy host 2. Shares are of own CPU (samples outside interrupt
  work, 88-94%). GC is bursty in 30 s, so it comes from the runtime counter. Censuses: proxy host 1 4.09/4.35 cores,
  proxy host 2 4.26/4.19 (23:20Z/23:51Z).
- **Units**: per 1k live devices first (the cold hold will change window clients (wc) per device); per 1k wc; per MB/s
  of user data; FindProviders2 (FP2) calls and candidates per call. Edges (5 x 10 blocks) apart from proxy hosts (2 x 10).

### 3. Before and after per unit of work

Edges / proxy hosts in each cell.

| Window | Cores (edges / hosts) | Devices | MB/s | Per 1k dev | Equal-work fit | Per 1k wc | Per MB/s | GC share | MB/s alloc per process | FP2 calls/s per process | Candidates per call | MB alloc per FP2 call | wc per device |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| q12n 12-12 (no step) | 64.0 (52.2 / 11.8) | 70.1k | 33.6 | 1.070 / 0.554 | -2..-3 / -1..+1% | 0.489 / 0.206 | 1.92 / 1.83 | 4.7 / 5.3% | 18.9 / 30.5 | 2.81 / 4.20 | 287 / 275 | 6.73 / 7.25 | 2.19 / 2.69 |
| n | 65.6 (56.8 / 8.7) | 66.2k | 26.1 | 1.135 / 0.542 | +8..+14 / -6..-14% | 0.589 / 0.193 | 2.65 / 1.88 | 5.6 / 7.9% | 27.9 / 37.2 | 4.61 / 5.45 | 596 / 838 | 6.06 / 6.81 | 1.92 / 2.81 |
| i16 | 65.8 (56.9 / 8.9) | 67.0k | 29.2 | 1.132 / 0.535 | +8..+12 / -8..-13% | 0.581 / 0.194 | 2.38 / 1.69 | 5.7 / 7.8% | 27.9 / 37.3 | 4.51 / 5.56 | 699 / 844 | 6.18 / 6.72 | 1.95 / 2.76 |
| b17 (busy) | 70.2 (62.2 / 8.0) | 68.7k | 44.4 | 1.147 / 0.557 | +6..+15 / -10..-15% | 0.579 / 0.200 | 1.62 / 1.35 | 6.2 / 7.6% | 31.7 / 33.5 | 5.09 / 5.09 | 746 / 835 | 6.23 / 6.58 | 1.98 / 2.78 |
| i17 | 68.7 (60.5 / 8.2) | 68.7k | 38.9 | 1.121 / 0.559 | +6..+12 / -8..-13% | 0.566 / 0.205 | 1.82 / 1.47 | 6.0 / 7.5% | 31.5 / 34.0 | 4.81 / 4.79 | 783 / 914 | 6.54 / 7.11 | 1.98 / 2.72 |
| **n2** | **62.8 (55.1 / 7.7)** | 63.0k | 34.6 | **1.112 / 0.574** | **+2..+5** / -10..-15% | 0.570 / 0.207 | 1.94 / 1.25 | 6.2 / 7.5% | 31.3 / 32.8 | 5.26 / 4.61 | 744 / 851 | 5.94 / 7.11 | 1.95 / 2.78 |

The fit is round 1's no-bridge fit (hourly cores on work, 12-12 13Z-12-13 07Z; work = MB/s and wc, MB/s and
devices, or wc alone), as actual over predicted.

- **12-16 nightly** (i16 -> i17, same clock hour): edges -1.0% per device, -2.6% per wc (0.6-1.6 cores); proxy hosts
  +4.5% per device (12% fewer devices with the DNS ramp, same fixed cost per process).
- **12-17 nightly** (i17 -> n2): edges -0.8% per device, +0.7% per wc, fit -4 to -7 points. RSS per edge process 5.69
  -> 4.60 GiB, heap 3.13 -> 2.55 GiB. Both are confounded by age (2 h against 10 h). FP2 calls per 1k devices on the
  edges rose from 4.46 to 5.31 without the cold hold.
- **Busy hour** (b17): within 2% of i17 per unit; the ranking holds.

### 4. What round 1's items delivered

| Item | Expected | Measured | Verdict |
|---|---|---|---|
| Window estimate reads the timing ring once (connect aea995c1) | 0.8-0.95 | estimate 5.5% of edge own CPU (CPUOPT10) -> 3.4%, ring 0.5%; 1.8 cores left | **delivered** (no same-build "before" profile) |
| Payout-rule draw cost (server a5f5eb63b) | 0.1-0.4 | rule 0.5% edges / 1.1-1.3% hosts, 0.35 cores; pool copy 0.0%; MB allocated per candidate -5.5% (i16 -> i17) | **delivered**, small as expected |
| Payout groups fresh 15 min (5983edfd8) | 0.1-0.3 | database reads 326 -> 274/s (i16 -> i17), 272 in n2 against 300 in n; fresh share 47% -> 59% | **partly**: a draw reads if any exit is stale |
| Hard exclusions sharded, phase A (18144aab1) | (api item) | stage wall time 29.2 -> 3.1 s/s; 274k candidates/s from the copy, 0.01/s from the database; CPU 0.0-0.4%; copy checks 12.9/s and loads 0.2/s over 70 processes | **delivered** |
| Cold hold (connect 44d306da) | "may cut a lot" | the proxy does not set it at e536a1a2e | **not live** (12-18 nightly) |
| Removal notices, build A (35662bcc5) | no saving yet | 379 (n) -> 393 notices/s per process | as expected |
| CPUOPT10 #7 IpAssoc (round 1: not measured) | 1.2-2.2 | 6.5% -> 0.6% edges; 4.2-4.5% -> 0.9-1.2% hosts | **delivered**, more |
| CPUOPT10 #18 DoH via the chain cache, with connect's 12-11 dial changes | 0.6-0.8 | platform + net/http TLS dials 3.1% -> 0.03% (edges); DoH 0.5% | **delivered** |
| The 12-13 step (owner approved a fix) | 5-8 | +2..+5%, 1-3 cores; FP2 costs 1-2 times as much per wc on an edge as on a host, while rows average 2.5 times | **mostly gone**; the rest unnamed |

### 5. Where the CPU goes now

n2 shares (3 edge captures: mean and range) beside CPUOPT10's 12-03; cores over the 70 from own CPU.

| Share of own CPU | CPUOPT10 edges | n2 edges | CPUOPT10 hosts | n2 proxy host 1 / 2 | Cores n2 |
|---|---|---|---|---|---|
| Go scheduler, outside goroutines | 24.3% | 24.7% (22.7-28.0) | 10.8 / 10.1% | 17.5 / 16.3% | 13.2 |
| ... futex; sysmon | 7.9%; 7.4% | 7.0%; 5.2% | 2.0 / 1.6%; 1.6 / 1.8% | 2.9 / 2.8%; 3.9 / 5.0% | 3.6; 2.9 |
| kernel entry (syscalls, all) | - | 21.1% (19.4-23.1) | - | 15.4 / 16.3% | 11.4 |
| hosted windows (connect multi client), all | - | 14.2% | - | 18.5 / 19.9% | 8.3 |
| send loops; window estimate; pacing | 13.4%; 5.5%; - | 11.4%; 3.4%; 2.0% | 12.1 / 10.6%; 3.5 / 3.2% | 14.8 / 9.4%; 3.2 / 2.4%; 1.9 / 1.5% | 6.4; 1.8; 1.1 |
| transports (H1/H3); TLS, all | 9.5%; 9.4% | 11.5%; 11.3% | 9.8 / 8.8%; 13.0 / 11.3% | 9.6 / 9.9%; 12.2 / 11.4% | 6.3; 6.4 |
| receive loops; device packet loops | 6.1%; 4.9% | 6.0%; 5.0% | 6.2 / 5.5%; 4.3 / 4.1% | 5.9 / 6.9%; 7.1 / 7.9% | 3.4; 3.0 |
| allocation (mallocgc); GC (runtime counter) | 5.1%; 2.6-3.3% | 5.6%; 6.2% | 5.6 / 5.5%; 8.2 / 9.6% | 5.5 / 4.9%; 7.5% | 3.1; 4.0 |
| **page faults (NUMA hinting)** | 3.6% | **5.3% (5.1-5.6)** | 0.2 / 0.1% | **0.0 / 0.0%** | **2.6** |
| Redis, all; PostgreSQL | 1.9% (other); 1.0% | 4.7%; 2.2% | 3.6 / 3.4%; 2.6% | 4.7 / 4.2%; 1.9 / 1.5% | 2.6; 1.2 |
| FindProviders2 | 1.1% | 4.1% (2.9-5.5) | 2.6 / 1.9% | 5.4 / 6.7% | 2.4 |
| ConnectControl; contract manager | 2.4%; - | 4.3%; 3.4% | 5.9 / 5.3% | 3.9 / 2.9%; 3.2 / 2.9% | 2.3; 1.9 |
| gVisor TCP; detectBlackhole | 6.2%; 1.3% | 3.4%; 2.5% | 4.8 / 4.0%; 2.5% | 4.4 / 5.7%; 3.9 / 2.9% | 2.0; 1.5 |
| removal notices; stack growth | 3.9%; - | 2.0%; 1.8% | 1.4 / 1.6% | 1.6 / 1.2%; 2.2 / 1.6% | 1.1; 1.0 |
| IpAssoc; platform + net/http TLS dials | 6.5%; 3.1% | 0.6%; 0.03% | 4.2 / 4.5%; 6.4 / 5.3% | 0.9 / 1.2%; 0.0 / 0.1% | 0.35; 0.04 |
| privacy NAT; log scrub | - | 0.4%; 0.0% | - | 1.0 / 0.8%; 0.0% | 0.26; 0 |

- **Inside FP2** (edges / hosts): score-page loads 1.6-2.0% / 1.4% (page decode 0.7-1.1%), native pool 0.5-1.0% / 0.6%,
  liveness 0.6-0.9% / 0.9-1.0%, payout rule 0.5% / 1.1-1.3%, hard exclusions 0.1% / 0.2-0.4%. The score-page cache
  answers 58% (1,668 hits, 1,226 misses a second) and evicts 1,215 a second: its 64 MiB per process is full.
- **Per wc** an edge block costs about 2.5 times a proxy-host block in nearly every row. Above that are futex (5-6
  times), the scheduler (3.5 times), syscalls (3 times), and page faults, which exist only on the edges. FP2 is 1-2 times.
- **Top self frames** (edge-7 g4): GC `tryDeferToSpanScan` 2.2%, `selectgo` 1.8%, kernel load balancing 1.7%, page
  fault entry 1.1%, `measureEvidenceWithLock` 1.1%. Proxy host 2 whole host: proxies 60%, softirq on idle cores 13%.

### 6. New and remaining opportunities

| # | Change | Cores at n2 (busy) | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | NUMA balancing off on the services edges, or each proxy block held to one node | 2.6 (3.0) in the edge proxies; more in other services | measured share | S setting / M pinning; low-medium | owner; open since CPUOPT10 |
| 2 | Removal notices build B: the proxies' own retirements to connect only | 0.5, plus about 14k Redis pushes/s | share measured; half by counter | S (built), medium | approved; c4967d966 not merged; build A live everywhere |
| 3 | Score-page cache 64 -> 256 MiB on the edge proxies | 0.2-0.4 of 0.5 decode, plus its allocation | cache full measured; saving inferred | S, low (+192 MiB a process) | new |
| 4 | The cold hold live (server 8918d0a6b) | 0.3-0.8 | inferred | none: ships 12-18 | measure per device after the roll |
| 5 | One window estimate per send-loop turn | 0.5-1.0 of 1.8 | inferred | M, medium | open (CPUOPT10 #11, second half) |
| 6 | GOMAXPROCS 2 trial on one edge block | 1-2.5 of 8.0 scheduler on the edges | inferred | S, low | owner |
| 7 | FP2: hold a thin answer before asking again | 0.3-1 of 2.4 | inferred | M, medium | open since round 1 |
| 8 | The blackhole detector's per-channel poll | 0.3-0.7 of 1.5 | inferred | M, medium | new; count passes first |
| 9 | Fewer, larger edge processes | not re-measured | - | M | owner: not now |

1. **NUMA balancing** (off only on the DB and Redis hosts, round 1). On the two-node edges the kernel unmaps pages
   (`task_numa_work` 0.1%) and the next touch faults (`do_numa_page` 2.2-2.4%; with the fault path 5.1-5.6%). The
   faulting frames are the heap clear (`memclrNoHeapPointers` 1.0-1.4%), `memmove` and GC scanning: the cost follows
   allocation, which the 12-13 nightly raised 48%. Risk: remote-node reads for unpinned 4-thread processes. Check on
   one edge: `numa_hint_faults` (/proc/vmstat) about 0, page faults under 0.5%, cores per device down at equal work.
2. **Build B.** Each proxy subscribes all 16 buckets (e536a1a2e `model/client_removed_notice.go:57`, `runReader` `:418`)
   and acts only on its own devices (`proxy/proxy_client_removed.go:146`). B (9814da5c5) sends a hosted proxy's own
   window-client retirement to connect alone: 201 of the 393 a second. Its test: that retirement reaches connect and no
   proxy; an api removal reaches both.
3. **Score-page cache** (`model/network_client_score_page_cache.go:32`). Evictions match misses, so it is full. Decode
   is 0.7-1.1% of edge own CPU and `decodeClientScorePageTyped` a top allocation caller. Edges only: RSS at most 5.5 of
   24 GiB (proxy host 2 reached 6.24 of 6.84 GiB at 40 h in round 1). Try one block for an hour first; test: a page
   read twice within the bound decodes once.
4. **Cold hold.** `coldHoldEnabled` (connect `ip_remote_multi_client_cold_hold.go:72`) needs `UserTrafficCarried`; at
   e536a1a2e the proxy sets only `UserActivitySince` (`proxy/proxy_device.go:1621`). Cold devices' full windows are
   about 8% of contracts (server 1d94183b8); FP2, ConnectControl and contracts are 6.7 cores. Verify per device at the
   same clock hour after the roll; first exit is 1.84 s mean (1.52 in i17).
5. **One estimate per turn** (connect `transfer.go:14638`, `:14656`; ring `:22197`, `transfer_rtt.go:446`). A repeat at
   the same send time is not a pure duplicate on shared H1 services (`PacingHeldByteRate`). Test: a seeded multi-turn
   run whose estimate fields and pacing state match old against new.
6. **GOMAXPROCS 2.** Scheduler 16.4% of edge own CPU against 10-11% on the hosts (futex 7.0%, sysmon 5.2%, waits
   127 µs). Compare one block per device with its neighbours for a day.
7. **FP2 per device.** Calls per 1k devices on the edges 4.60 (n) -> 5.31 (n2), 744 candidates a call. Hold a window's
   next refill after a short answer; test: a window short by k waits for the hold, a filled one keeps its schedule.
8. **detectBlackhole.** Each channel polls every 1.25 s (`ip_remote_multi_client.go:400`, loop `:22961`);
   `windowStatsInto` (`:24173`) is a third of it; idle channels park. 2.5% of edge own CPU (1.3% in CPUOPT10). Count
   parked against evaluating passes before a longer poll for channels without unacknowledged sends.

### 7. Not checked

- **The step on equal-age processes**: i17's clock hour on 12-18 (12-17 build, about 22 h old) separates the nightly
  from process age. **The cold hold**: not live until 12-18. **Same-build "before" profiles**: the estimate, payout and
  IpAssoc verdicts use CPUOPT10's 12-03 shares. **NUMA in other services**: the edge-0 whole-host recording keeps only
  its top 4,000 stacks. **Payout rows per read**: not counted (the data section's).

## api (round 2)

### 1. The short version

- **GOGC 400 delivered what round 1 expected.** GC fell from 1.63 cores in i17 to 0.44 in n2: 0.21 → 0.066
  thousandths of a core per request/s. That saves **0.94 cores at n2's load** (expected 0.9-1.1) and about 1.0-1.1 at
  the busy hour. GC cycles fell from 1.89 to 0.47 a second. All 30 processes report GOGC 400 and a 10 GiB limit.
  Memory rose 63 → 125 GB, about 2.1 GB a process (3.4-4.4 GB each, at most 5.3 GB).
- **6% cheaper per unit of work:** work index 0.94 in n2 (i17 1.00, n 1.01), 18.77 cores for 6,672 requests a second.
  GC explains 0.94 of the 1.28 cores saved; the other 0.34 came with quieter hosts and is not attributed.
- **find-providers2 is now 15.7% of the api's CPU (5.6% on 12-03).** The sharded hard exclusions cut its wall time
  from 93 to 58 ms a call, but not its CPU. The payout rule's draws take 9.2% (about 1.7 cores). Of that, 8.3% is
  `connect.weightedSelectFuncWithEntropy`, which looks up two maps per candidate at every step of its scan. Reading
  each weight once gives the same picks and saves **0.8-1.3 cores** (item 1, S, low).
- **edge-8** carries 16% of api requests at 2.33 mc/rps, against 2.90 on the other edges (host 23% busy against
  47-55%). Its 5 processes add a sixth to the api's per-process overhead.
- **Still open:** fewer api processes (owner; sysmon alone costs 0.05-0.075 cores in each busy process), NUMA
  balancing (owner; 2.8% of the api), a bigger score page cache (hits 35%, decodes 0.41 cores), and a bigger
  client-key cache.

### 2. How it was measured

| Window | Hours (Z) | api build (server) | Processes | Notes |
|---|---|---|---|---|
| n (round 1) | 12-16 23:20 - 12-17 00:20 | 2026.12.16-outerwerld+1126560550 (a62a68d0c) | 25 | GOGC 100; round 1's outputs, not re-read |
| b17 | 12-17 18:30-19:30 | 2026.12.16+1126789500 (3b9b46cd7) | 30 | the busy hour, edge-8 live |
| i17 | 12-17 19:50-20:50 | same | 30 | started 10:13-14:54Z; GOGC 100 |
| **n2** | **12-17 23:18 - 12-18 00:18** | **2026.12.17+1127213230 (e536a1a2e)** | **30** | started 22:01-22:10Z (68 min+ old at n2's start); window clean |

- **Reads:** 34 Mimir instant queries (i17 11, b17 6, n2 11 at 00:25Z, and 6 for a 25-minute preview after the roll,
  used only as a cross-check). Each is at its window's end over its length, aggregated in the query. No Loki. Cores
  are the sum of `process_cpu_seconds_total` and match the waiter's fleet table (18.77).
- **Profiles:** three 30 s perf recordings by the waiter, validator idle at each, none refused. edge-0 g4 at 23:21Z
  (1.10 cores, host 60% busy, 4,338 samples); edge-3 g3 at 23:26Z (0.55, 55%, 2,884); edge-4 g2 at 23:31Z (0.74,
  58%, 3,313). Shares are pooled over the 10,535 samples. No GC cycle fell inside a recording, so GC comes from Go's
  CPU classes in Mimir. The census lists every Go service as `exe` (no api figure); the DB sample gave pool waits.
- **Units:** requests a second (all routes); the work index, which prices each route at CPUOPT10's CPU per request
  (C10p = 1.00; it reproduces round 1's 1.013 for n); GC per request; allocation per request.

### 3. Before and after per unit of work

| Window | Cores | Req/s | mc/rps | Work index | GC cores (share) | GC mc/rps | GC cycles/s | KB a request | Heap / next GC / RSS, GB | Sched µs |
|---|---|---|---|---|---|---|---|---|---|---|
| n | 20.25 | 6,592 | 3.07 | 1.01 | 1.33 (6.6%) | 0.20 | 1.82 | 173 | 24 / 34 / 45 | 18.9 |
| b17 (busy) | 23.64 | 8,076 | 2.93 | 0.99 | 1.56 (6.6%) | 0.19 | 1.81 | 159 | 34 / 47 / 62 | 15.2 |
| i17 | 23.65 | 7,890 | 3.00 | 1.00 | 1.63 (6.9%) | 0.21 | 1.89 | 174 | 34 / 48 / 63 | 15.1 |
| **n2** | **18.77** | **6,672** | **2.81** | **0.94** | **0.44 (2.3%)** | **0.066** | **0.47** | 187 | 59 / 103 / 125 | 13.1 |

- **GC:** core-seconds per cycle went 0.86 → 0.93, about the same mark work at a fourth of the cycles. Marking is
  0.14 cores dedicated and 0.29 idle-time; assist is 0.002. The next-GC target is 3.1-3.7 GB a process, far below the
  limit, so the limit never acts. Today's busy hour is barely busier than i17 (8,076 requests/s against 7,890), so
  GOGC saves 1.0-1.1 cores there, not the 1.3-1.5 drawn from 12-16.
- **edge-8, separated:**

  | Window | edge-8 cores | Requests/s (share) | mc/rps | Host busy | Other edges' mc/rps | Their host busy |
  |---|---|---|---|---|---|---|
  | i17 | 2.40 | 1,181 (15%) | 2.03 | 20% | 3.17 | 55-70% |
  | n2 | 2.43 | 1,040 (16%) | 2.33 | 23% | 2.90 | 47-55% |

  Traffic is also more even: in n edge-3 and edge-4 carried 68%; in n2 edge-0 carries 25% and the others 13-16% each.
- **Per-process fit** (cores = a + b × requests/s): n a = 0.060, b = 2.85 (R² 0.98). n2, all 30: a = 0.023,
  b = 2.71 (R² 0.87). n2 without edge-8: a = 0.045, b = 2.70 (R² 0.90). The intercept is only a lower bound on a
  process's fixed cost (item 2).
- **Not CPU, for the DB section:** pool waits 24.1 s/s (n) → 4.0 (n2); empty-pool acquires 338 → 164 a second;
  /connect/control's wall time 61 → 35 ms. Allocation per request rose 174 → 187 KB on the 12-17 build. That is not
  attributed, and at GOGC 400 it costs little GC.

### 4. What round 1's items delivered (api)

| Item | Round-1 expected | Measured (n → i17 → n2) | Verdict |
|---|---|---|---|
| GOGC 400 + 10 GiB limit in code (f58370d52) | 0.9-1.1 (1.3-1.5 busy); +2 GB a process | GC 1.33 → 1.63 → 0.44 cores; 0.20 → 0.21 → 0.066 mc/rps; 30/30 at 400 and 10 GiB; RSS +2.1 GB a process | **delivered**: 0.94 at n2, 1.0-1.1 at the busy hour |
| Payout rule's draw cost (a5f5eb63b) | 0.1-0.3 | `select` 41 → 32 → 33 ms a call; the prune does not show in the recordings | **delivered**; the selection inside the draw is item 1 |
| Payout-group fresh age 15 min (5983edfd8) | api ~0.05 (DB side) | reads skipped 44% → 55% → 51% of 196-267 reads/s | **partly** |
| Hard exclusions sharded, phase A (18144aab1) | 0.16 (CPUOPT10) | stage 29.4 → 7.8 ms a call (9.6 → 2.3 ms an entry); 108k checks/s from the copy, 4.6/s from the database; provider-set code 0.1% of CPU | **delivered** |
| Redis late I/O keeps its connection (27433ebc0) | redial storms | api: 0.4 late replies/s; pool misses 5.7 → 5.4/s | not an api CPU item |
| Removal notices build A; no traffic logs | none for the api | no logging frames in the recordings | not api CPU items |
| Bigger score page cache (round-1 #4) | 0.2-0.4 | not built; hits 38% → 48% → 35%; decodes 604 → 891 → 824/s | open (item 4) |
| find-providers2 stages (round-1 #5) | unsized (1-2 if a third to a half of `select` is CPU) | draws 9.2% of CPU (1.7 cores), 48% of `select`'s wall time | sized (item 1) |
| Fewer api processes (owner) | 0.5-1.5 | 25 → 30 with edge-8 | open, owner (item 2) |

### 5. Where the CPU goes now

| Where the CPU goes | 12-03 (CPUOPT10, 18.5 cores) | n2 (3 recordings; cores at 18.77) |
|---|---|---|
| `/connect/control` | 25.3% | 26.7%, 5.0. Contract creates, escrow and Redis admission are 14.8%: 2.1 ms a create at 1,314/s, as on 12-03 |
| find-providers2 | 5.6% (12.9 ms a call) | **15.7%, 2.9 (about 27 ms a call)**. Payout draws 9.2%, of which weighted selection 8.3%; score page decodes 2.2%; hard exclusions 0.1% |
| Redis client | 15.0% | 17.4%, 3.3 (0.21 ms a round trip) |
| scheduler; sysmon | 14.6%; 7.2% | 13.8%; 8.2% (1.5 cores; 0.05-0.075 in each busy process) |
| PostgreSQL | 9.6% | 11.5% |
| interrupts; page faults (of them, NUMA hinting) | 11.1%; 5.1% (4.2%) | 13.5%; 5.2% (2.8%, 0.53 cores) |
| GC | 8.9% | **2.3% (Mimir)** |
| HTTP read and write; JSON; JWT | 7.0%; 3.8%; 4.3% | about 10%; 4.7%; 4.0% |
| allocation (`mallocgc`) | - | 7.8% |
| client-key records; search | 4.5%; 4.6% | 1.5%; 1.6% |
| ECDSA and P-384; SHA-256 | - | 3.4%; 1.9% |
| argon2 (password login, seedphrase sign-up) | - | 2.0% (security; not an item) |
| contract-origin messages; sessions | 6.7%; - | ~0 (1.6 deliveries/s); about 0.5% |

**Top functions (self, pooled):** map lookups by string key 2.2% and by id 1.8% (mostly inside the weighted
selection), return thunks 2.1%, kernel load balancing 1.8%, SHA-256 1.5%, the selection's weight closure 1.2%,
`weightedSelectFuncWithEntropy` 1.1%, P-384 0.9%. The draw's share differs between the processes (15.6%, 0.7%, 5.4%):
large pools come in bursts. The `select` stage's 3.59 s of wall time a second bounds it from above.

### 6. New and remaining opportunities

| # | Change | Cores at n2 (busy) | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | Weighted selection reads each candidate's weight once | **0.8-1.3 (1.0-1.6)** | measured share (3 recordings) | S, low (same picks) | **new** |
| 2 | Fewer api processes, 30 → 15-20 | 0.5-1.2 | inferred from measured sysmon | S, owner's choice | open since CPUOPT3 C#12, **owner** |
| 3 | NUMA balancing off on one services edge (host setting) | 0.25-0.5 in the api | measured share | S trial | open since CPUOPT10, **owner** |
| 4 | Score page cache 64 → 256 MiB a process | 0.1-0.25 (0.15-0.3) | inferred | S, low; +5.8 GB | open since CPUOPT8 §8.3 |
| 5 | GOMAXPROCS 8 → 4, trial on one block | 0-0.5 | inferred (scheduler 13.8%) | S, low | open since CPUOPT10 |
| 6 | Client-key record cache 32 → 128 MiB | 0.1-0.15 | inferred | S, low | open (round 1 #6) |

**1. Read each weight once in the weighted selection.**
- **What.** `selectClientScoresByWeight`'s weight function does two map lookups, `candidateClientScores[clientId]` and
  the string-keyed `ScaledWeights[mode]` (`model/network_client_selection_evidence.go:197-200`, server e536a1a2e).
  `weightedSelectFuncWithEntropy` (connect `util.go:633`, ac5bd6a5) calls it once per candidate for the sum, then at
  every step of a random scan, about half the pool per pick. The payout rule runs up to 4 draws a level
  (`model/egress_index.go:451`), each over the remaining pool.
- **Change.** Fill a `[]float32` once per call and swap it with the values. The random calls are unchanged, so the
  picks are identical.
- **Evidence and saving.** The selection is 8.3% of the api's samples, about three quarters of it weight evaluation
  (closure, map lookups, key compares). Saving: 0.8-1.3 cores at n2, 1.0-1.6 at the busy hour. The change also helps
  the two other callers (`network_client_location_model.go:7883`, `network_client_location_select.go:1172`); the
  proxies show only 0.1-0.35% here.
- **Risk** low (pure reads). **Test:** `TestWeightedSelectFuncReadsEachWeightOnce` (connect): a counting weight
  function, 2,000 values, n = 40, seeded source. It fails today (tens of thousands of calls) and must count 2,000. A
  seeded test against a copy of today's loop keeps the order. Later (owner, it changes picks): a prefix-sum
  selection would remove the O(n·m) scan.

**2. Fewer api processes (owner).** Sysmon is 6.7-10% of each recorded process, 0.055-0.075 cores in each busy one,
mostly its 20 µs sleeps: a busy process never lets it back off. With 30 processes now (edge-8 added 5), going to 15-20
saves 0.5-1.2 cores; the fit's intercept (0.02-0.06 a process) is a lower bound. Each process holds 3.4-4.4 GB. The
owner's "not now" on fewer connect processes does not cover this.

**3. NUMA balancing off (owner, a host setting).** NUMA hinting faults are 2.8% of the api, 0.53 cores. About half of
that would go in the api, and more across connect and proxy.

**4. A bigger score page cache.** 64 MiB (`model/network_client_score_page_cache.go:32`), full at about 274 pages a
process, 35% hits. Decodes are 2.2% of the api: 824 a second at about 0.5 ms, 0.41 cores. A larger cache removes only
capacity misses; a rewritten page has a new checksum and the export encodes 586 pages a second, so a quarter to a
half of the decode cost is counted. Test: hold 300 pages of 250 KB without an eviction (fails at 64 MiB).

**5. GOMAXPROCS 4 (trial).** The scheduler takes 13.8% (`findRunnable`, spinning idle Ps, `stopm`) in processes
doing 0.6-1.1 cores of work on 8 Ps. CPUOPT10 put it at 0-0.4. Measure one block's cores and `go_sched_latencies`.

**6. A bigger client-key record cache.** 32 MiB (`model/st_client_key_record_cache.go:49`), 70% hits, 241 evictions
a second. Its decodes are 1.5% of the api (4.5% on 12-03). 128 MiB saves 0.1-0.15 cores.

### 7. Not checked

- **Recording coverage:** 3 of 30 processes, 30 s each. Item 1's share varies 0.7-15.6% between them. No edge-8 or
  beta process was recorded, and no GC cycle fell in a recording.
- **Allocation by function:** there is no heap profile port, so the 174 → 187 KB rise is not attributed.
- **Per-route CPU:** Mimir has wall time only.
- **A busy hour on the 12-17 build:** none yet. Busy-hour sizes scale n2 by b17's requests.
- **0.34 cores of the work index's drop:** not attributed (lower host busy, or the 12-17 nightly's other items).
- **The payout-group skip:** why it stops at 51% at 15 minutes (30 per-process caches?) is not checked.

## taskworker, mcp and gossip (round 2)

### 1. The short version

- **taskworker: 11.45 cores for 12 processes in n2** (n: 11.84 for 10; i17: 12.28 for 12). A probe attempt costs
  0.119-0.123 cores per attempt a second, against 0.126-0.129 in n and 0.133 in i17 (5-10% less). edge-8's two
  processes cost 0.50 and run almost no probes.
- **These are the first taskworker recordings since 12-03.** Probes take 61-66% of a probing process: the path through
  the provider 36-42%, TLS handshakes 9-11%, the in-process contract control 6%. **DoH handshakes in the probe
  tunnels are 5.9-7.1%, of which P-384 arithmetic is 3.8-4.4%. That is about 0.7 cores; 0.35-0.55 can be saved.**
- **gossip: 2.59 cores at 3,986 peers** in the same clock hour as n (3.64 at 3,971). Its recording shows the cost of
  96 processors: scheduler 26% (stealing 9%), GC 19% (stack scans 14%, contention for GC work buffers 10%). **A
  processor cap with GOGC 400 would save about 0.5-0.7 cores on the daily mean (2.49).**
- **mcp: 0.056 cores for 30 processes** (n: 0.050 for 25). Its 30-s recording caught 13 samples.
- **Delivered:** the score export by script digest. EVAL fell from 61.0k to 27.7k a second, EVALSHA rose from 57.3k
  to 92.4k, with no text fallbacks; Redis time per script call moved little (48.5 → 46.9 µs). Nothing else in the two
  nightlies was a CPU item for these services.

### 2. How it was measured

- **Windows**, read at their ends over 60 min: n (round 1, old builds); i17 12-17 19:50-20:50Z (the 12-16 nightly
  +1126789500 on 12 taskworkers, 30 mcp, 6 gossip, edge-8 live); n2 12-17 23:18Z to 12-18 00:18Z (the 12-17 nightly
  +1127213230 everywhere, rolled 22:01-22:12Z; it contains 00:00Z, as n did).
- **Fits** at 5-minute steps: i17 over 16:50-20:50Z; n2 alone (156 process-steps) and 22:30Z-00:18Z (264). **Reads:**
  29 Mimir queries, no Loki (15 in stage A, 14 for n2 from 00:27Z), none while the hour was open.
- **Recordings** (the waiter's 30-s perf; validator idle; Mimir host busy 0.47-0.50): taskworker edge-0 g1 at 23:22Z
  (1.55 cores in the capture, 5,294 samples) and edge-7 g2 at 23:27Z (2.02, 6,463); gossip edge-0 g1 at 23:23Z (0.70,
  4,584); mcp edge-7 g1 at 23:28Z (13 samples, too few for shares).
- **Units:** taskworker attempts (scored successes and errors), score-export encode seconds, debit-flush commits and
  contract closes; gossip peers and goroutine wake-ups; mcp processes.

### 3. Before and after, per unit of work

| Window | tw cores (procs) | attempts/s (success) | tw cores per attempt/s (fit) | GC (cycles/s) | debit commits/s | tw closes/s | encode s/s | gossip cores | peers | wake-ups/peer/s | ms/wake-up | mcp (procs) |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| n 12-16 23:20Z | 11.84 (10) | 62.1 (70%) | 0.126-0.129 | 0.88 (0.61) | 480 | 369 | 0.233 | 3.64 | 3,971 | 1.38 | 0.67 | 0.050 (25) |
| i17 12-17 19:50Z | 12.28 (12) | 64.4 (69%) | 0.133 | 0.95 (0.57) | 585 | 357 | 0.230 | 1.52 | 4,148 | 0.54 | 0.61-0.68 | 0.063 (30) |
| **n2 12-17 23:18Z** | **11.45 (12)** | **63.4 (73%)** | **0.119-0.123** | **0.81 (0.70)** | **583** | **330** | **0.214** | **2.59** | **3,986** | **0.99** | **0.64-0.66** | **0.056 (30)** |

- **taskworker, whole service:** 0.191 cores per attempt a second in n and i17, 0.181 in n2, 0.173 without edge-8
  (−9%). Per scored outcome (n2 fits, R² 0.96-0.98): a success 0.130-0.144, an error 0.077-0.093 (i17: 0.158-0.165,
  0.067-0.078). The fall came with the 12-17 build, which carries connect ac5bd6a5 inside the probe client (the pacing
  ring's small frame among others) and has younger heaps (74M objects against 80M); the two cannot be separated.
- **edge-8's share** is a fixed per-process cost, not work: taskworker 0.50 (g1 held no probe and cost 0.16 for its
  share of the debit flush, about 50 commits a second, and the small tasks); gossip 0.40 at 594 peers, the same per
  peer as the others; mcp 0.011 for 5.
- **gossip at 5-minute steps:** n2 opens on the tail of a burst that began at 22:55Z (6.2 cores at 23:00Z). It is
  quiet from 23:33Z to 23:58Z (1.2-1.8 cores, 0.45-0.68 wake-ups per peer) and bursts at 00:03-00:18Z (3.1-3.8; n's
  same burst 5.1-7.3), when peers fell from 4,056 to 3,882. Both n2 bursts began within 5 minutes of an SN25 epoch
  boundary (22:51Z, 00:03Z), but i17's at 20:27Z brought none. From 11:45Z to 16:40Z on 12-17 it stayed at 2.9-5.8.
- **24-h means to n2's end:** taskworker 12.20, gossip 2.49, mcp 0.059. The busy hour does not change the order: the
  taskworker is flat (12.1 at 18:50Z), and gossip's bursts do not follow it.

### 4. What round 1's items delivered (taskworker, mcp, gossip)

| Item | Round-1 expected | Measured in n2 | Verdict |
|---|---|---|---|
| Score export by script digest (e994f6394; 12-16 nightly) | 0.1-0.2, mostly Redis | EVAL 61.0k → 27.7k/s, EVALSHA 57.3k → 92.4k/s, fallbacks 0; Redis script time per call 48.5 → 46.9 µs; all Redis command time 8.84 → 8.51 s/s | **delivered** on counters; the Redis CPU is in the data section |
| Debit journal flushed in deadline turns (13c5a06cd; 12-16) | not a CPU item | wall time per commit 12.9 → 8.8 ms; recordings: debit flush 1.9-2.9% (≈0.3 cores, ≈0.5 ms a commit; CPUOPT10: 1.3 ms) | cheaper, not targeted |
| Reaper SN hold (f7abf96a8; 12-17) | one extra read per batch | RemoveContractsPastHorizon 0.34 → 0.19 s/s; 24 h: 181 runs at 128 s (round 1: 152 at 314 s); rows deleted 9.1k/s (n 9.3k) | no cost seen |
| gossip's patched yamux (7a4055f61; 12-17) | not sized | same clock hour: 3.64 → 2.59 cores, 1.38 → 0.99 wake-ups per peer, midnight burst 5.1-7.3 → 3.1-3.8; the 22:55Z burst still reached 6.2; no counter of dropped connections | **not separable** |
| URL probe census ages out (9c5dbd1b7); fleet gauges retired (192db812b); probe mail ports (1abc3b8f4); shadow-close retry (37b9ecbad) | none | gauges and tests only; the retired producer had no caller | not CPU items |
| gossip processor cap (round-1 #9) | 0.6-1.1 | GOMAXPROCS still 72-96 (456 over six) | **not built** |
| taskworker GOGC 200 (round-1 #18) | 0.3-0.45 | GOGC 100 | **not built** |

### 5. Where the CPU goes now

| taskworker part | CPUOPT10 (6 recordings, 12-03) | n2: edge-0 g1 / edge-7 g2 | n2 fit |
|---|---|---|---|
| probes, all | 35-40% | 65.6% / 60.7% | 7.5-7.8 cores |
| · path through the provider (send 11/11, platform link 9/8, multi-client 8/6, receive 7/6, gVisor 6/6) | – | 41.5 / 36.0 | |
| · DoH TLS handshakes in the tunnels (P-384 part) | – | 5.9 (3.8) / 7.1 (4.4) | ≈0.7 |
| · in-process contract control (create 3.1-3.3, close 1.4-1.7) | – | 6.4 / 6.1 | ≈0.7 |
| · client set-up and other connect; URL-load handshakes | – | 8.2; 3.5 / 7.9; 3.6 | |
| score export | 0-38% | 0 / 0 (no run in either 30 s) | 1.25-1.35 |
| debit flush | 11.0% | 1.9 / 2.9 | ≈0.3 |
| scheduler; sysmon | 11.7%; 5.5% | 12.4; 5.4 / 10.1; 3.5 | |
| GC | 7.9% | 3.9 / 8.7 | 0.81 (Mimir, 7.1%) |
| PostgreSQL; Redis clients (inclusive) | 18.8%; 7.4% | 5.9; 3.0 / 7.8; 3.3 | |
| claiming tasks; metrics push | 3.2%; 0.6% | 0.1; 0.7 / 1.3; 0.3 | |

The probes' share is higher than on 12-03 because probes now complete their loads (on 12-03, 87% failed early at DNS).
The in-process control opens two paid contracts per attempt: 124-129 opens a second at 62-64 attempts in n and i17.

| gossip part | CPUOPT10 (one recording, 0.45 cores) | n2 recording (0.70 cores) |
|---|---|---|
| scheduler, sysmon | 37% with sleeps | scheduler 26.1% (stealWork 9.1%), sysmon 6.0% |
| GC | about 5% | 19.4%: stack scans 14.0%, work-buffer pops and pushes 10.2% (inclusive) |
| inbound reads (yamux receive loop, with noise and websocket under it) | 10% each way | yamux 25.6% (receive loop 20.8% inclusive) |
| pubsub | – | 14.5%: reading RPCs 11.4%, handling them 2.5%, validation 0.1%, heartbeat 0.2% |
| handshakes | 10% | security 2.8%, upgrades 3.6% |

mcp: 0.0019 cores a process, GC 0.0045 in all, 0.046 calls a second. There is nothing left to take.

### 6. New and remaining opportunities

| # | Change | Cores at n2 (busy or burst hour) | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | gossip: GOMAXPROCS 8 and GOGC 400 in code | 0.5-0.7 (1-1.5 in a burst hour) | measured shares, inferred effect | S, low | cap open since round 1; GOGC new |
| 2 | Probe tunnels' DoH: no P-384, session tickets shared within a pass | 0.35-0.55 | measured share, inferred effect | S-M, low | new |
| 3 | gossip: name what wakes it per peer (the bursts) | about 1 on the daily mean, 2-4 in a burst hour | cost measured, cause not | M | open since round 1 |
| 4 | taskworker GOGC 200 in code | 0.3-0.4 | inferred (GC 0.81, 0.70 cycles/s) | S, low; about +1.5-2 GB a process | open since round 1 |
| 5 | Score export: plain SET where no newer value can be overwritten | up to about 1 Redis core | inferred | M, medium | open since round 1 (data section) |

**1. gossip's runtime.** The hub runs with every processor of its host (72-96) and GOGC 100. Set GOMAXPROCS 8 (as mcp
runs) and GOGC 400 at start unless the service sets them, in `cli/gossip/main.go:15` at e536a1a2e, following the api's
ApplyRuntimeSettings (`api/runtime_settings.go:75`).
- *Evidence:* stealWork 9.1% and GC work-buffer contention 10.2%, both growing with the processor count. GC is 0.55 of
  2.59 cores at 1.46 cycles a second: 0.95 s per million heap objects, against the taskworker's 0.19 at 4 processors.
  Stack scans of 5-6k goroutines are 14%.
- *Saving and risk:* 20-28% of gossip, 0.5-0.7 cores, about +1 GB over six processes. Low risk: no process passed 1.3
  cores in any 5-minute step. *First test:* the gossip command applies both settings unless the environment sets them;
  it fails on today's main.

**2. The probe tunnels' DoH handshakes.** Every tunnel builds its own DoH cache and a "race" cache
(`qualityprobe/providertunnel/tunnel.go:740`; the DNS cache stays per probe on purpose), and each cache's HTTP client
keeps its own TLS session cache (connect ac5bd6a5 `net_http_doh.go:642`). So every attempt pays full handshakes, and
resolvers that settle on P-384 cost a P-384 key share, exchange and signature checks.
- *Evidence:* handshakes are 5.9-7.1% of a probing process: key shares and exchange 3.3-3.7%, ECDSA 1.6-2.2%, x509
  under 0.1% (the chain cache works).
- *Change:* the in-tunnel resolver settings (`tunnel.go:556`) offer no P-384, and one ticket store is shared within a
  pass; DNS answers stay per tunnel. A session cache supplied by the caller now bypasses the verified-chain cache, so
  the store belongs in connect's DohSettings. *Saving:* 0.35-0.55.
- *First test:* two tunnels of one pass against a fixture DoH server that prefers P-384; assert that the second
  handshake resumes and that no P-384 share is offered.

**3. What wakes gossip.** 0.64 ms per wake-up (R² 0.97). Inbound reads dominate (yamux receive loop 20.8%, pubsub RPC
reads 11.4%); handling is 2.5% and validation 0.1%. The quiet floor is 0.45-0.7 wake-ups per peer a second; bursts
reach 1.5-2.4 for 20 minutes to 5 hours. At the floor gossip would average about 1.5 cores, not 2.49.
- *Next step:* counters on the hub (RPCs received by kind, connections opened and closed per minute), then a burst
  recording. *Test:* a fixture of N members asserting RPCs handled per member a second.

**4. taskworker GOGC 200.** GC is 0.81 cores at 0.70 cycles a second; half the cycles saves 0.3-0.4. Set it in
`cli/taskworker/main.go:16` as the api does, with a main test as in item 1.

**5. Score export Lua.** The export still runs a script for each of 39.6k cache writes a second. A plain `SET … PXAT`
far from the deadline could replace it if nothing can then overwrite a newer value. The first test asserts that
ordering.

**Not proposed:** the probes' two contracts per attempt (6%, about 0.7 cores plus PostgreSQL; they are how a provider
admits and is paid for probe traffic, a design question for the owner), and the rest of round-1 #3 (per-tunnel set-up,
7-8%, which carries each probe's own identity by design).

### 7. Not checked

- mcp shares (13 samples); a gossip recording at a burst's start (the only one caught a burst's tail); the busy hour
  after the 12-17 nightly; the yamux patch's effect on dropped connections (no counter).
- Redis CPU per script, and the PostgreSQL side of the probes' contracts, the debit flush and the reaper (data
  section).

## Small services and the hosts' own work (round 2): lb units, warp units, monitoring, config-updater, web, app, kernel

### 1. The short version

- **The hosts' own work did not move.** On the seven Grafana hosts the residual (busy minus every Go service) was
  13.03 cores in n2. It was 13.45 in n's first half, 13.47 in i17 and 13.75 in i16. On the five edges, the part that
  does not follow packets was 7.0. It was 6.4-6.7 in n, i16 and i17, and n2's includes 0.45 from a one-off batch on
  edge-0. edge-8 adds 0.78.
- **Mimir's CPU does not follow the samples pushed into it.**
  - Since 15:20Z 12-17 edge-4's front also takes edge-8's pushes. Its samples a second doubled (11.4k to 22.9k), but
    neither its residual nor its Mimir rose: 0.96-0.98 cores in the n2 censuses, against 0.80-1.02 on the other edges.
  - Each edge's Mimir costs 4-5 times a proxy host's (0.20-0.21) for the same ingester and rule share. The edges have
    72-96 CPUs; the proxy hosts have 24.
  - So "fewer pushed series" is worth under 0.1 core. A GOMAXPROCS trial is the lever: 2-3 cores, inferred.
- **The warp unit poll costs more than round 1 thought, and the fix is not running yet.**
  - edge-0's recording puts the `sudo docker ps` processes at 0.4-0.7 cores on that edge, 2.1-3.7 on the seven hosts
    (round 1: 1.0-2.6).
  - warp 321f971 was installed at 12:10Z 12-17. Units pick it up only after the restarts planned after 12-18 23:00Z.
    Only edge-8's units run it now.
- **Host settings, re-sized from n2's recordings:**
  - idle (newidle) balancing: 3.5-4.5% of edge busy, 7-10 cores on the six edges, three quarters of it cgroup load updates;
  - NUMA hint faults: 2.5-3.3% of the api's and edge proxies' CPU, 2.7-3.2 cores;
  - proxy host 2's NIC driver: 0.85 of a core, 0.5 of it waiting in the receive interrupt.
- **edge-5's MinIO bursts are an operator batch, not monitoring (db section).** The hourly HEAD/GET/DELETE bursts
  (2.3-2.7 cores for about 40 minutes; base 0.3) come from an operator's batch that moves stored objects, run on edge-0. They add about
  1 core to MinIO's 6-hour mean (1.27), and they end when the move does.

### 2. How it was measured

- **Windows.**
  - n is round 1's hour.
  - i16 is 12-16 19:50-20:50Z, before edge-8.
  - b17 is 12-17 17:30-19:30Z, the busy hours.
  - i17 is 12-17 19:50-20:50Z, on the 12-16 nightly with the Grafana bundle at warp 7bf8d02.
  - **n2 is 12-17 23:18Z to 12-18 00:18Z**, on the 12-17 nightly. The Grafana bundle, at warp 9c94b3e, restarted at
    22:03-22:12Z with the Mimir recording rules and a 2-minute bucket sync.
- **Cores.**
  - Sources: the waiter's cores_nx1217_2318Z and the lead's cores_i16, b17 and i17 (60 minutes to each window's end).
  - Residual = host busy (every mode but idle and iowait) minus every Go service's process CPU.
  - Packet-free = the residual minus 0.92 cores per million physical packets a second (a fit over 40 edge host-windows,
    R² 0.13).
- **Units.**
  - Physical NIC packets a second.
  - Samples pushed a second into each front: pushes a second times the largest push.
  - Alert-rule queries a second, from the rule files at the running pin.
- **Censuses.** The waiter's: 11 hosts at 23:20Z and 23:51Z, 20 s each.
- **Recordings.**
  - Whole host, 20 s at 99 Hz: edge-0 at 23:29:59Z (47.0 busy cores, 96 CPUs) and proxy host 2 at 23:30:41Z (4.3 busy,
    24 CPUs).
  - perf's frequency mode samples a mostly idle CPU about as often as a busy one. Comm counts are therefore scaled to the
    host's busy (k 0.85 and 0.27). On edge-0 the non-service programs, scaled that way, still sum to 1.6 times the hour's
    residual, so each is given as a range: scaled, and then fitted to the residual.
  - The whole-host files keep only the top 4,000 stacks, which drops scattered kernel paths. The kernel shares come from
    the 12 n2 service captures instead (api, proxy, taskworker, gossip; full stacks).
  - Mimir's frames are unresolved.
- **Reads.** 45 Mimir reads (tag r2-small; 27 history, 18 after n2), no Loki. Code read at warp 9c94b3e and 7bf8d02 and
  server e536a1a2e; xops read only.

### 3. Before and after per unit of work

| Window | e0 | e1 | e3 | e4 | e7 | proxy host 1 | proxy host 2 | 7 hosts | 5 edges packet-free | edge-8 (packet-free) |
|---|---|---|---|---|---|---|---|---|---|---|
| n, first half | 2.63 | 1.79 | 1.78 | 2.20 | 2.10 | 1.51 | 1.43 | 13.45 | 6.4 | - |
| i16 (no edge-8) | 2.92 | 1.62 | 1.94 | 2.49 | 1.87 | 1.47 | 1.44 | 13.75 | 6.4 | - |
| b17 (busy, 2 h) | 2.73 | 1.87 | 1.95 | 2.45 | 1.87 | 1.46 | 1.38 | 13.71 | 6.3 | 0.56 (0.35) |
| i17 | 2.69 | 1.87 | 1.80 | 2.27 | 1.98 | 1.46 | 1.39 | 13.47 | 6.7 | 0.82 (0.43) |
| **n2** | **2.72** | **1.87** | **1.86** | **1.90** | **1.85** | **1.45** | **1.38** | **13.03** | **7.0** (6.5 without the batch) | **0.78 (0.31)** |

- **Per packet, n2 (n in brackets).**
  - Softirq: 6.5-6.9 µs a packet on edge-0, 3, 4 and 7 (6.5-6.8); 9.4 on edge-1 (9.0); 7.4-7.7 on the proxy hosts (6.7).
  - System time: 11.2-11.8 cores per million packets a second (10.0-10.9).
  - The rises are fixed work over fewer packets (the proxy hosts carried 18% fewer).
  - edge-8 costs 5.1 µs and 7.5 cores. It runs no proxy and has other NICs; every host runs a 6.8 kernel.
- **Pushes.** 67.1k samples a second, none refused (n 62.6k, i17 74.1k): 10.4-11.6k per edge, edge-4 18.0k, proxy hosts
  2.8k each.
- **Alert rules.** Queries per Grafana: 233 at n's pin, 271 at i17's, 278 at n2's. That is 4.04 a second each and 28.3
  on seven, plus n2's 10 recording rules (one ruler, each minute).
- **Fluent Bit re-point (21:30Z).** The proxy hosts' residual stayed at 1.45 and 1.38: they had carried almost nothing.
- **Busy hours.** b17 carried 13.71 cores at 20% more busy than n2. Settings sized as a share of busy grow with it.

### 4. What round 1's items delivered (this group)

| Item | Round-1 expected | Measured in n2 | Verdict |
|---|---|---|---|
| Warp unit poll without sudo, one Engine API listing a pass (warp 321f971) | 1.0-2.6 | installed 12:10Z, not restarted; edge-0 still runs docker CLI 0.33-0.52 and sudo 0.08-0.12; only edge-8's units run it | **not live**; re-sized 2.1-3.7 |
| Mimir GOMAXPROCS trial; Mimir's own metrics | 1-3.5 | not done; census Mimir 5.6 (n 8.0), hour residual flat: read 5-8 | open; 2-3 |
| Fewer pushed series | ~2, if Mimir followed samples | edge-4's samples doubled, its residual and Mimir did not rise | **not worth it** (<0.1) |
| Alert rules on two Grafanas | 0.5-1 | not done; queries 233 -> 278 per Grafana | open; 0.3-0.7 |
| One heavy reader at a time (practice) | 2-5 in bursts | only the waiter read in n2 (139 queries, 26 s); MinIO base 0.26-0.35 between bursts | holds |
| NUMA balancing off | 2.8-3.0 | not applied; fault frames 2.5-3.3% of api and edge-proxy CPU | open, owner; 2.7-3.2 |
| Idle-balancing trial | about 4.4 | not run; newidle 2.5-5.7% of service CPU on the edges | open, owner; 3.5-5 |
| Proxy hosts' NIC power state | 1.0-1.3 | not applied; driver 0.85 of a core, 0.5 in the receive interrupt | open, owner |

### 5. Where the CPU goes now

**Censuses in n2 (mean of two rounds; cores):**

| Host | Mimir | front | Grafana | Loki | docker | logging | warpctl (procs) | unlisted | residual (hour) |
|---|---|---|---|---|---|---|---|---|---|
| edge-0 | 0.96 | 0.21 | 0.06 | 0.07 | 0.09 | 0.08 | 0.03 (34) | 2.39 | 2.72 |
| edge-1 | 1.68 (2.34, 1.02) | 0.23 | 0.06 | 0.07 | 0.06 | 0.05 | 0.03 (28-34) | 1.93 | 1.87 |
| edge-3, 4, 7 | 0.81-0.97 | 0.19-0.27 | 0.05-0.06 | 0.08-0.12 | 0.06-0.13 | 0.05-0.13 | 0.02-0.03 (27-35) | 1.96-2.24 | 1.85-1.90 |
| proxy hosts 1, 2 | 0.20-0.21 | 0.03 | 0.02-0.03 | 0.02-0.03 | 0.01 | 0.02 | 0.00 (4-8) | 1.03-1.05 | 1.38-1.45 |
| **seven hosts (n)** | **5.6 (8.0)** | **1.17 (1.23)** | **0.34 (0.51)** | **0.47 (0.32)** | **0.43 (0.49)** | **0.40 (0.46)** | **0.14 (0.15)** | **12.8 (14.9)** | **13.03** |
| edge-8 | - | - | - | - | 0.03 | 0.02 | 0.01 (18-19) | 1.20 | 0.78 |

- **The lb units** are warpctl processes on lb_alt everywhere: no lb nginx. edge-8's one nginx (0.001 cores) is a
  static-site container. web, app, ur.io and config-updater are below the census floor (about 0.002 cores).
- **The data hosts' own programs:** fluent-bit 0.01 and kernel threads 0.05-0.52 (edge-2's disk encryption). The rest
  is the db section's.
- **On edge-0 (whole host, ranges as in section 2):**
  - Mimir 0.67-1.06, front 0.17-0.27, Grafana with Loki 0.10-0.17. CPUOPT10's edge-4: 0.84, 0.18, 0.10.
  - Poll children: docker CLI 0.33-0.52, sudo 0.08-0.12, dockerd, containerd and shims 0.08-0.13. CPUOPT10's edge-4:
    docker 0.37, sudo 0.09.
  - The object-move batch 0.42-0.66, logging 0.08-0.12, warpctl 0.03-0.05, lb commands 0.02-0.03.
- **Kernel shares, n2 service captures on the edges (CPUOPT10 in brackets):** newidle 2.5-5.7% (3.8%), NUMA faults
  2.5-3.3% (0.7-3%), conntrack/NAT 1.7-3.5% (4.2%), AppArmor 0.7-1.5% (1.45%). On the proxy hosts: newidle 0.6-0.75%,
  NUMA 0.

### 6. New and remaining opportunities

| # | Change | Cores at n2 (busy) | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | Restart the warp units on the installed warpctl (321f971) | 2.1-3.7 | measured on edge-0, inferred elsewhere | S, low | approved; restarts after 12-18 23:00Z |
| 2 | Idle-balancing trial on one edge | 3.5-5 (4-6) | inferred from shares | S trial | owner; open since CPUOPT10 |
| 3 | NUMA balancing off, one-edge trial | 2.7-3.2 direct (3.2-3.8) | measured shares, net unknown | S trial | owner; open since CPUOPT10 |
| 4 | Mimir GOMAXPROCS (Grafana block core limit), then its own metrics | 2-3 | inferred | S trial; M | open since round 1 |
| 5 | Alert rules on two Grafanas, not seven | 0.3-0.7 | inferred | S, low | open since round 1 |
| 6 | Proxy hosts' NIC link power state | about 1.0 | measured on one host | S | owner; only while they serve |
| 7 | Per-cgroup CPU and vmstat to Mimir; recordings on cpu-clock | 0 | - | S | open since round 1 |
| - | Fewer pushed series / conntrack bypass / AppArmor off | <0.1 / 4-6 / 1.5-3 | measured / shares | - | dropped / declined / declined |

1. **Warp unit poll.**
   - What changes: every unit wakes every 5 s (warp 9c94b3e warpctl/run.go:48), and old units then run `sudo docker
     ps`. The fix lists through the Engine API (run.go:661-690) and drops sudo as root (util.go:308).
   - Evidence: about 39 units, so 7.8 passes a second at 50-85 ms each. dockerd's listing stays.
   - Saving: 0.4-0.67 per edge and 0.06-0.2 per proxy host. edge-8 cannot confirm it: its packet-free residual is
     lower than the other edges' by less than their Grafana bundle.
   - Effort: host-by-host restarts outside freezes.
   - Test and check: TestRunLoopListsItsContainersOncePerPassWithoutStartingAProcess fails on the old code; afterwards
     a whole-host recording should show no sudo or docker comm.
2. **Idle balancing.**
   - What: newidle balance updates every cgroup's blocked load as a CPU goes idle (about 40 containers on 72-96 CPUs);
     `update_blocked_averages` is 70-77% of it.
   - Evidence: 2.9-5.7% of edge-0's whole host, 7-10 of the six edges' 212.6 busy cores.
   - Change: a trial raising the migration-cost threshold, so that short idles skip the balance, could save half.
   - Risk: wake-up latency (watch connect's p99).
   - Test: an xops playbook test that only the trial host gets the value.
3. **NUMA balancing.**
   - Evidence: hint faults are 2.5-3.3% of the api's and edge proxies' captured CPU and 0.7-2.5% of the taskworker's.
     Connect is counted at CPUOPT10's 0.7%. The whole-host top stacks miss them (0.01%).
   - Risk: remote memory after the change, so it needs a trial.
   - Change: `kernel.numa_balancing=0` on one edge through xops, with a playbook test for that host only.
4. **Mimir's processors.**
   - What: warp sets GOMAXPROCS only from a block's core limit (run.go:2434, config.go:3275), so Mimir sees every CPU.
   - Evidence: per-host Mimir follows CPU count (edges 0.80-1.02, 24-CPU proxy hosts 0.20-0.21), not pushes (edge-4).
   - Saving: halfway to the proxy hosts' level is 2-3 cores.
   - Risk: slower fan-out queries (watch rule evaluation time).
   - Test: a warp test that the bundle's children start with GOMAXPROCS under a core limit.
5. **Rule evaluation.**
   - What: every Grafana evaluates every rule (grafana/main.go:1857).
   - Saving: five sevenths of each host's rule share, at most the proxy hosts' whole Mimir: 0.3-0.7.
   - Choose edges, since the proxy hosts are retiring.
   - Test: the grafana.ini render sets `execute_alerts = false` on exactly the other hosts.
6. **NIC power state.** `rtl8127_rx_interrupt`'s own time (0.5 core) is reads waiting for the link to wake. About 1
   core for both proxy hosts, only while they keep clients (xops nic_pcie_l1).
7. **Measurement.** A textfile writer for per-cgroup CPU and /proc/vmstat, plus Mimir's /metrics, would size items
   1-5 from history. Recording on `-e cpu-clock` would avoid perf's frequency-mode bias.

### 7. Not checked

- Mimir's and Loki's internals: unresolved frames, and no metrics of their own.
- Whole-host recordings of edge-4 and edge-8.
- Why the censuses' Mimir fell from 8.0 to 5.6 while the hour's residual did not. A 20 s sample of a bursty program,
  the fresh bundle and the 2-minute bucket sync cannot be told apart.
- The object-move batch's schedule and MinIO's side of it (db section).
- The three other hosts Mimir reads, which run no Main service.

## Data tier (round 2): PostgreSQL and PgBouncer (edge-2), Redis (edge-5, edge-6), MinIO

### 1. The short version

- **edge-2: 1.15 ms of user+system CPU per commit in n2, against 1.26 in n (-9%)**; 1.25 busy cores per 1,000 commits/s
  (1.36), 55.8 cores at 44.7k commits/s (60.0 at 44.0k). Same clock hour a day apart: i16 1.17 -> i17 1.10 (-6%, about
  3.5-4 cores): pool 12 and the 12-16 items. n2 carries a 9.4-minute REINDEX build, n a network_client vacuum.
- **The waits went; the work per commit mostly did not.** Samples, n2 against n: buffer-content waits 4.17 -> 0.73
  backends, ProcArray group updates 2.06 -> 1.13, WAL insert 0.57 -> 0.18; contract create 1.33 -> 1.09 ms a call;
  buffer hits per commit 114 against 114; statements on a CPU 19.1 against 20.0 without the index build and a periodic read.
- **Redis 25.2 cores at 181.7k requests/s (n 26.9 at 200.3k), 138.7 µs a request (134.5).** Delivered: empty
  stream-permission reads 11.8k -> 0.26/s (MGET 20.1k -> 4.0k/s); the hard-exclusion SMISMEMBER 642 -> 12/s, its node
  1.10 -> 0.58 cores and 35.5 -> 4.1 MB/s in; session revision scripts 5.6k -> 1.5k/s; EVAL 61.0k -> 27.7k/s as
  EVALSHA 57.3k -> 92.4k/s. The fit's residual fell 2.15 -> 1.66. Pushes rose 76k -> 84k/s.
- **Largest open items:** removal notices every process reads and drops (39.3k/s, 69 used; 1.6-3.3 cores; builds B
  and C unmerged); the probe claim's 1.0 backend on a CPU outside its finished executions (15-17 ms a call); the
  `expire` events connect drops (27.1k/s, 0.9-1.8); the proxies' network list (55 calls/s at 8.5k hits, up to 0.9).
- **MinIO** 1.43 cores at 444 requests/s (n 0.86 at 204), 3.2 ms a request (4.2); the doubled requests are unattributed.

### 2. How it was measured

- Windows (Z): **n** 12-16 23:20-00:20 (round 1, reused); **i16** 12-16 19:50-20:50 (n's builds, pool 22, no edge-8);
  **i17** 12-17 19:50-20:50 (12-16 nightly, edge-8, pool 12); **n2** 12-17 23:18-00:18 (12-17 nightly; closed clean).
- 25 Mimir instant reads through the shared lock (i16 5, i17 10, n2 10 after it closed), no Loki; no PostgreSQL
  session, Redis command or perf on the data hosts. The waiter's 300 s PostgreSQL sample (23:21:16-23:26:26Z, 200
  activity samples) against n's (23:22-23:27Z) by statement class, offline; censuses of edge-2/5/6 at 23:20 and 23:51Z.
- Other database work in n2: the REINDEX walker rebuilt one provide_key index (123.7 -> 9.6 GiB) 23:23-23:32Z; the
  sample shows it as a statement with no text (2.0 working backends, 1.71 on a CPU). A periodic reliability read (5.6 s
  a call, 0.8 on a CPU) ran in n2's sample, not n's. The 01:00Z export is outside n2.
- Units: edge-2 per commit; statements per call and per commit; Redis per request, pushes = writes - reads, round 1's
  fit (85 µs a request, 45 µs a script, 32 µs a push); MinIO per request.

### 3. Before and after per unit of work

| edge-2 (96 CPUs) | busy cores | commits/s | cores per 1k tx/s | ms u+s per commit | active ms per commit | PgBouncer waiting mean / max | acquire ms api / connect / proxy / taskworker |
|---|---|---|---|---|---|---|---|
| n | 60.0 | 43,965 | 1.36 | 1.26 | 0.78 | 10.7 / 1,074 | 1.94 / 5.21 / 1.43 / 1.91 |
| i16 | 60.3 | 47,109 | 1.28 | 1.17 | 0.68 | 0.6 / 107 | 0.20 / 2.89 / 0.03 / 3.10 |
| i17 | 59.1 | 49,081 | 1.20 | 1.10 | 0.59 | 3.2 / 581 | 0.27 / 2.50 / 0.04 / 2.15 |
| **n2** | **55.8** | **44,715** | **1.25** | **1.15** | **0.60** | **4.1 / 967** | **0.33 / 2.15 / 0.35 / 1.78** |

- n2 by 5 minutes: 1.16-1.31 ms busy per commit to 00:00Z (index build included), 1.24-1.42 after. Censuses: PostgreSQL
  38.0 and 45.6 cores in 620-628 processes (n 39.5 in 920), PgBouncer 6.9 and 8.3 (6.6); idle in transaction 38.5 (57.1).

| Redis (48 nodes) | cores | requests/s | µs a request | pushes/s | EVAL / EVALSHA k/s | in / out MB/s | fit residual | hard-exclusion node |
|---|---|---|---|---|---|---|---|---|
| n | 26.9 | 200.3k | 134.5 | 76.1k | 61.0 / 57.3 | 178 / 183 | +2.15 | 1.10 |
| i16 | 28.9 | 216.3k | 133.6 | 82.3k | 61.9 / 60.7 | 189 / 202 | +2.36 | - |
| i17 | 27.3 | 198.8k | 137.1 | 90.6k | 28.8 / 92.4 | 141 / 230 | +2.01 | 0.61 |
| **n2** | **25.2** | **181.7k** | **138.7** | **83.9k** | **27.7 / 92.4** | **139 / 218** | **+1.66** | **0.58** |

- Host busy edge-5 10.6 (n 11.0), edge-6 18.6 (20.5); Redis 0.56 cores per 1,000 commits/s (0.61). Pushes: removal
  notices +3.3k/s, `expire` events -1.9k/s, +6k/s not named (writes - reads also counts replies written in parts).
- **edge-8's share:** 30 connect processes, not 25: removal notices to connect 9.5k -> 11.8k/s (379 -> 393 a process).
  Redis clients fell 169.5k -> 159.1k; nothing else in the data tier scales with the process count.

### 4. What round 1's items delivered (n -> n2 unless named)

| Item | Round-1 expected | Measured | Verdict |
|---|---|---|---|
| Stream permissions: remember "missing" 5 min, prune lapsed hops (c8006b85d) | 1.0-2.0 with connect | missing 11.8k -> 0.26/s; MGET 20.1k -> 4.0k/s; about 16k fewer requests/s, about 1.4 Redis cores by the fit | delivered |
| Hard exclusions as shards with a per-process copy (18144aab1) | 0.3-0.6 and the busiest node | SMISMEMBER 642 -> 12/s (0.28 -> 0.00 cores of command time); node 1.10 -> 0.58; copies answer 383k candidates/s for 18 checks/s | delivered (about 0.5) |
| Score export by digest (e994f6394) | 0.1-0.2 | EVAL 61.0k -> 27.7k/s, EVALSHA 57.3k -> 92.4k/s, 0 text fallbacks; input -39 MB/s, 31 of it the hard-exclusion node | delivered in calls; CPU below noise |
| Session hints every 5 min (a57e8a9e8) | part of connect's 1.5-1.9 | revision scripts 5.6k -> 1.5k/s (about 0.5 Redis cores by the fit) | delivered (Redis side) |
| Mint expiry hourly (b3bf81327) | some `expire` events | dropped `expire` events 29.0k -> 27.1k/s; PEXPIRE 46.1k -> 43.6k/s | not clearly seen (-7%) |
| Payout fresh age 5 -> 15 min (5983edfd8) | 0.1-0.25 | PostgreSQL reads 410 -> 372/s (fresh 385 -> 502/s); payout statements 768 -> 642 calls/s, 0.37 -> 0.28 s/s | partly (-0.09 s/s) |
| Removal notices build A (35662bcc5) | nothing yet | receipts 36.0k -> 39.3k/s (edge-8), 69 used | not live: B, C unmerged |
| Redis late reply keeps its connection (27433ebc0) | fewer redials | 3.8 late replies kept/s; dials i17 -> n2: connect 15.8 -> 10.4/s, proxy 51 -> 51; accepts 132 -> 125/s | partly; CPU negligible |
| PgBouncer pool 12 (12-17, not a CPUOPT item) | waits | waits above; acquire ms api 1.94 -> 0.33, connect 5.21 -> 2.15, proxy 1.43 -> 0.35 | delivered on waits; part of -6 to -9% |
| Escrow balance index dropped (12-17 00:22Z) | writes | escrow insert 0.40 -> 0.26 ms, its WAL 1,224 -> 685 KB/s; the settle reads more (72 -> 160 hits, 0.46 -> 0.66 ms) | delivered, small net |
| Round 1 item 7, the evidence retention's unexplained reads | check | its index 249.5k hits/s in n, under 20k in n2; but 2 runs ended on statement timeouts (0 in n), rows removed 2,408 -> 1,103/s | changed; timeouts new |

### 5. Where the CPU goes now

Statements by class, n2's sample against n's (same minutes of the hour; on CPU = client backends sampled with no wait):

| Class | calls/s n2 (n) | exec s/s n2 (n) | ms a call n2 (n) | on CPU n2 (n) |
|---|---|---|---|---|
| contract close (outcome update) | 1,881 (1,954) | 2.54 (2.89) | 1.35 (1.48) | 0.8 (0.7) |
| contract create | 1,723 (1,913) | 1.89 (2.55) | 1.09 (1.33) | 0.3 (0.5) |
| network_client reads | 13,972 (14,268) | 1.55 (1.68) | 0.11 (0.12) | 1.3 (1.1) |
| close: report evidence | 10,135 (10,606) | 1.15 (1.40) | 0.11 (0.13) | 0.6 (1.0) |
| debit admission | 4,932 (5,163) | 1.04 (1.11) | 0.21 (0.22) | 0.8 (0.9) |
| lists (proxies, roles, connections) | 134 (94) | 1.02 (1.10) | 7.6 (11.7) | 1.0 (0.9) |
| close: other contract reads | 29,659 (31,332) | 0.78 (0.98) | 0.03 (0.03) | 1.9 (1.9) |
| prober (with the probe claim) | 7,979 (8,353) | 0.76 (0.72) | 0.10 (0.09) | 2.0 (1.9) |
| escrow insert / settle | 1,723 / 629 (1,913 / 493) | 0.44 / 0.42 (0.77 / 0.22) | 0.26 / 0.66 (0.40 / 0.46) | 0.1 / 0.3 (0.2 / 0.6) |
| everything else (incl. connections, reaper, descendant walk, payout) | 34,868 (32,491) | 8.21 (6.88) | 0.24 (0.21) | 7.1 (5.9) |
| the index build (no text) | - | - | - | 1.7 (0) |
| **all** | **175,808 (172,920)** | **21.9 (22.6)** | | **21.6 (20.0)** |

- Without the reliability read (0.8) and the index build (1.7): 19.1 backends on a CPU against 20.0, at 3% more
  commits. Largest readers: network_client 977k hits/s (20%); the proxies' list (item 4); pending_task's heap 294k
  hits/s against 61k at the same index scans (dead rows 17.7k against 3.2k).
- Redis command time 8.5 of 25.2 cores (n 8.8 of 26.9): EVALSHA 4.07 (92.4k/s, 44.0 µs), EVAL 1.57 (27.7k/s, 56.6 µs),
  SET 0.59, ZMSCORE 0.44, PEXPIRE 0.17, EXEC 0.15, GET 0.13; the other about 16.7 cores are I/O and event handling,
  which follow requests and pushes. MinIO 2.2 cores at 23:20Z, 0.2 at 23:51Z (censuses).

### 6. New and remaining opportunities

| # | Change | Cores at n2 | Sure? | Effort, risk | Status |
|---|---|---|---|---|---|
| 1 | Removal notices only to the process that holds the client | 1.6-3.3 (Redis 1.3, softirq about 0.8, receivers) | counted pushes | M, medium | approved 12-15; build A live, B and C on branches |
| 2 | The probe claim's 15-17 ms a call outside execution | up to 1.0 (edge-2) | measured gap, cause inferred | S to name, M to fix | new |
| 3 | Keyspace `expire` events connect drops (27.1k/s) | 0.9-1.8 | counted pushes | S-M, low-medium | open since round 1 |
| 4 | The proxies' network list: answer unchanged lists without a read | up to 0.5-0.9 (edge-2) | statement measured, saving inferred | M, low | new (calls +60% since n) |
| 5 | Contract-lease read without its prune (R1; 29.2k positive reads/s) | 0.7-1.1 (Redis) | inferred | M, medium | open; benchmark first |
| 6 | Net-escrow partial passes read only the balances they test | 0.2-0.35 | round 1's counters | S, low | open (in neither sample) |
| 7 | Scripts still sent with their text (27.7k EVAL/s; sessions 2.9k/s, 2.4-5.3 KB each) | 0.1-0.3 | inferred | S, low | new; name the rest first |
| 8 | Checks: evidence retention runs ending in statement timeouts; pending_task heap reads x4.8 at the same scans | 0.05-0.3 | counted | S to check | new |
| 9 | The rest of the PostgreSQL list (descendant walk 0.68 s/s, probe-history aggregate 0.7 on a CPU, lazy BEGIN) | 0.3-0.8 | sample | M | open |

File references are at the running server pin e536a1a2e (paths under `v2026/` in that commit).

**1. Removal notices to holders.** Every connect and proxy process subscribes all 16 bucket channels
(`model/client_removed_notice.go:79`, sent at :232-268, read at :390-437); build A's process channel (:88) has no
sender yet. n2: proxies read 27.5k/s and used 15, connect 11.8k and 54. Saving 39.2k pushes/s: about 1.3 Redis cores,
0.8 softirq, and the receivers' reads (the connect and proxy sections hold the same item; count it once). Risk: a lost
notice leaves a device open until its idle timeout. Test: removing a client held by one process puts exactly one
message on that process's channel and none on any other subscriber's.

**2. The probe claim's hidden time.** Each claim is one statement of 1024/shards UNION ALL branches
(`model/provider_url_probe_due.go:357`, slots :53; 256 branches at the default 4 shards). Both samples put more
backends on a CPU than its finished executions explain: n2 1.30 against 0.26 s/s at 67.9 calls/s, n 1.11 against 0.16
at 57.2, a steady 15-17 ms a call. pg_stat_statements counts neither planning (not tracked on Main) nor failed calls:
most likely planning, else canceled claims. First check: one `EXPLAIN (SUMMARY)`, or the log for canceled claims. Then
one reused plan or fewer slots a claim: up to 1.0 core. Test: the claim for the production shard count holds at most
a fixed number of branches (or reuses one prepared plan).

**3. `expire` events nobody reads.** connect subscribes keyspace patterns for sessions
(`connect/session_notifications.go:34-36`), client close and recycle (`model/client_close_model.go:62`,
`model/client_recycle_model.go:40`), peers (`model/peer_model.go:158`) and stream hops (`model/stream_model.go:187`),
and drops `expire` events after Redis pushed them (`redis.go:753`, :883-884): 27.1k/s (n 29.0k). Saving about 0.9
Redis cores, softirq, connect's drain. First label the counter by pattern; then set TTLs once at creation or on a
companion key outside the patterns. Test: a TTL refresh of a subscribed key produces no message.
*12-18:* the ignored count is labelled by pattern (`pattern`, without the keyspace prefix), and a peer's metadata
update keeps its TTL with SET KEEPTTL instead of SET PX of its own remaining TTL. The likely largest source is the
peer heartbeat: every 75 s it moves each connected client peer's `{np_*}p:*` TTL, and that key's expiry is how peers
see a device go offline. So fewer events there move that timing. The owner decides once the labelled split is in.

**4. The proxies' network list.** `GET /network/proxies` (`model/network_client_model.go:2849`, query :2969) reads
307 rows a call: 54.6 calls/s (34.3 in n), 16.4 ms and 8,480 hits a call (24.5, 12.6k), 463k hits/s (9%), 0.89 on a
CPU. Answering an unchanged list from a per-network revision saves most of it if most calls repeat (the api section
sees the callers). Test: a second read with no change to the network's proxies reads no rows.

**5-9.** Lease read (R1): 29.2k positive reads/s; benchmark first. Net-escrow: `model/subscription_model.go:706`, as
round 1. Text EVALs: sessions send scripts as text (`session/session_model.go:326`), 3.0 MB/s of mint and 3.7 MB/s of
revision scripts; the other 24.8k EVAL/s are not named. Evidence retention: 2 statement-timeout stops in n2 (0 in n),
each throwing its work away. pending_task: 5.5x n's dead rows; check its vacuum first.

### 7. Not checked

- Planning time (not tracked on Main), the PostgreSQL log, perf on the data hosts, per-process autovacuum CPU; which
  scripts make the 24.8k non-session EVAL/s; the `expire` events by pattern; the 6k/s pushes not named; MinIO's requests.
- The busy hour after the 12-17 nightly. Items 1 and 3 grow with clients there; the ranking does not change.

# Round 1: Main's CPU after the 12-14 to 12-16 updates (N = 12-16 23:20Z to 12-17 00:20Z)

Published 12-17 and kept as it was. Round 2 above compares against it.

Measured on Main. The base is one quiet hour, **N: 12-16 23:20Z to 12-17 00:20Z**. Every service had run unchanged for at least an hour before it, and no process of connect, api, taskworker, proxy, mcp or gossip started inside it: a guard read the process start times every minute. The builds in N:

| Service | Build | From |
|---|---|---|
| api (25) | 2026.12.16-outerwerld+1126560550 | the 12-16 runtime-508 hotfix line |
| taskworker (10) | 2026.12.16-outerwerld+1126344680 | |
| proxy (70) | 2026.12.14-outerwerld+1124865920 | SVC1215, server 515bfba8c |
| mcp (25), gossip (5) | 2026.12.14-outerwerld+1124872480, +1124881300 | SVC1215 |
| connect (25), mixed | g2–g4 2026.12.13-outerwerld+1124253860; beta and g1 2026.12.14-outerwerld+1124854450 | SVC1214 (server c5cc04a75); SVC1215 |

Every CPUOPT finding marked implemented below is in all of these builds.

Nothing was changed on Main to make this report. The reads were:
- Mimir and Loki;
- 20 s `/proc` censuses of each host (no root);
- one 300 s read-only sample of PostgreSQL's statistics (23:22–23:27Z).

**No fresh CPU profiles.** Captures run only while the SN25 validator is idle. For all of N it was starting up after its swap to runtime 508, which takes about two hours, so every capture was refused and none was forced. Function shares therefore come from CPUOPT10's recordings of 12-03 and from three proxy recordings of 12-13. Where a cause needs a profile, the section says so.

The sections call the history reads (12-15, 16:35–17:05Z) "stage A" and N's reads "stage B". The history reads used the windows in the table below. Each section compares per unit of work (clients, frames, requests, window clients, transactions), never raw cores across different hours.

## The short version

- **The fleet is back to its 12-03 size: 339 busy cores in N** (327.5 in its first half hour, before a monitoring audit loaded the Grafana hosts). That compares with 322–330 on 12-03, and with 413–440 on 12-13 and 12-14 before this week's fixes.
- **The OpenVPN removal-scan fix delivered more than it promised.** The 70 proxies went from 129.9 cores to 65.6. At equal work that is 56–59 cores, against 45–53 expected. The proxies now cost what they cost before the bridge on 12-12. crisp and fireside cost 6–14% less than then.
- **The CPUOPT10 items (rolled 12-07) mostly delivered, but growth has eaten part of it:**
  - connect: 4–11% cheaper for the same work (central 7%, about 9 cores).
  - mcp: 0.48 → 0.05 cores and 97 → 4.6 GB.
  - api: memory 198 → 45 GB.
  - Redis: pushes 147k → 76k a second.
  - The api was 35% cheaper per unit of work on 12-06. It is back at 1.01 times 12-03: allocation per request nearly doubled, score-page decodes rose fivefold, and find-providers2 got slower.
- **Fell short:**
  - Remembering withdrawn stream permissions: 95% of the reads find nothing stored, a case the change did not cover.
  - The balance check's horizon: two thirds cheaper per call, not 95%.
  - The client-key caches: full at 32 MiB, 54–97% hits.
  - The payout-group cache: halved the reads, did not remove them.
  - The api's GOGC=400: approved on 12-07, never applied.
- **Approved on 12-15 and merged, but not yet deployed: about 6.5–11.5 cores.** N is their "before":
  - empty stream-permission re-reads: 1.4–2.3;
  - removal notices only to the process that holds the client: 1.5–3.0 with Redis;
  - the warp units' `sudo docker ps` poll: 1.0–2.6;
  - one timing read per window estimate: 0.8–0.95;
  - connect's session hints, mint expiry, read deadline and timer census: about 1.5–1.9;
  - the score export by script digest: 0.1–0.2;
  - the payout rule's draw cost: 0.2–0.7.
- **The largest new or open items:**
  - The 12-13 nightly's step on the proxy edges: 5–8 cores. The owner approved fixing it, but it needs one profile to name the frames.
  - gossip: up from 0.4 to 2–6 cores, in bursts.
  - The keyspace `expire` events connect throws away: 29k a second, 1–2 cores.
  - The api's GOGC: 0.9–1.1.
  - Mimir: now about 8 cores on the seven Grafana hosts.
- **Owner decisions (12-15):**
  - One shared exchange link per pair of connect processes is **rejected by design**: one socket per pair keeps backpressure per pair. It is not proposed again.
  - Not approved now: the forwarded-frame fast path, and fewer, larger connect processes.
- **The busy hour does not change the ranking.** The items' sizes grow 20–60% at 17:30–19:30Z: session hints double, GOGC is +40–60%, the hosts' residual is +1.3–2.2. The order holds, so no separate busy-hour addendum follows. The data tier improved most in the busy hour: edge-2 needs 1.27 ms of CPU per commit, against 1.56 on 12-13.

**A core** is one CPU core busy all the time. "Inferred" means a model or a share of an older profile; "measured" means a counter or a direct reading. "Owner" marks items nobody should build without the owner's answer.

## Before and after

Busy cores by window (Mimir, `process_cpu_seconds_total` and `node_cpu_seconds_total`). "All hosts" adds every host Mimir reads, and since 12-16 that includes a new archive host (2.1 cores in N). The 12-12 window carried a batch job on edge-6.

| Window | All hosts busy | connect | proxy | api | taskworker | gossip + mcp | edge-2 | edge-5 + edge-6 | crisp + fireside |
|---|---|---|---|---|---|---|---|---|---|
| 12-03 16:00–18:40Z (CPUOPT10 before) | 322.0 | 129.9 | 60.4 | 20.4 | 10.9 | 1.4 | 49.4 | 36.6 | 19.3 |
| 12-03 19:15–20:00Z (CPUOPT10 after) | 329.5 | 128.8 | 59.8 | 20.1 | 10.6 | 1.0 | 56.7 | 39.0 | 19.4 |
| 12-06 23:00–24:00Z | 302.4 | 118.9 | 65.8 | 11.7 | 10.4 | 0.4 | 40.4 | 41.2 | 25.4 |
| 12-08 23:00–24:00Z | 307.2 | 121.9 | 61.0 | 15.0 | 11.6 | 0.4 | 46.0 | 36.0 | 18.4 |
| 12-12 23:00–24:00Z | 358.7 | 125.6 | 61.2 | 16.7 | 13.1 | 0.5 | 53.1 | 72.5 | 15.2 |
| 12-13 17:30–18:30Z (busy) | 440.1 | 145.0 | 116.4 | 25.3 | 13.0 | 1.1 | 84.7 | 38.1 | 14.0 |
| 12-13 23:00–24:00Z | 380.6 | 122.5 | 114.2 | 21.4 | 13.8 | 0.7 | 60.9 | 31.5 | 33.3 |
| 12-14 02:50–03:50Z | 413.4 | 128.5 | 130.4 | 23.3 | 13.2 | 0.8 | 70.1 | 32.1 | 33.0 |
| 12-14 15:50–16:50Z | 426.7 | 139.6 | 129.9 | 25.7 | 13.0 | 1.2 | 67.7 | 33.4 | 34.2 |
| 12-14 22:05–23:05Z (SVC1214 builds) | 333.5 | 126.5 | 68.3 | 21.1 | 12.8 | 1.1 | 57.3 | 31.7 | 13.9 |
| **N: 12-16 23:20Z–12-17 00:20Z** | **339.0** | **126.3** | **65.6** | **20.3** | **11.8** | **3.7** | **60.0** | **31.5** | **11.9** |
| N, first half 23:20–23:50Z | 327.5 | 124.4 | 65.1 | 19.8 | 11.6 | 2.2 | 57.2 | 29.6 | 11.9 |

- **What happened between the windows:**
  - 12-07: the roll that carried most CPUOPT10 items.
  - 12-13: the nightly that added the payout-diversity rule.
  - 12-13: the OpenVPN bridge turned on, block by block. Every proxy process then scanned all its views on every client removal.
  - 12-14: SVC1214 rolled the scan's fix and the 12-13 database fixes (the payout-group cache, the list reads, the S1 drop without its lock storm, network_client fillfactor 90).
  - 12-15: sessions were switched on and checkpoints moved to 10 minutes.
- **Per unit of work in N, against 12-03:**
  - connect: 0.93 (4–11% cheaper).
  - api: 1.01.
  - proxy: about 1.0 against its pre-bridge cost on 12-12. The edges carry a 9–17% step, and crisp and fireside run 6–14% below.
  - taskworker: 11.8 cores against 10.7, but not dearer per attempt. The probes now succeed: on 12-03, 87% failed early during a DNS outage, and a completed attempt costs more than a failed one.
  - Redis: 134.5 µs a request, unchanged.
  - edge-2: 1.36 cores per 1,000 transactions a second, against 1.23. In the busy hour it is better than 12-13 by 19%.

## What the CPUOPT fixes delivered

Expected saving against what N measured. The full per-finding table, 298 rows from CPUOPT2 to CPUOPT10 and the 12-13 job reports, is summarized in the appendix.

| Finding | Expected | Measured | Verdict |
|---|---|---|---|
| OpenVPN removal index (12-13) | 45–53 cores | 56–59 at equal work; notice delivery 1.000, resubscriptions 0 | **delivered, more** |
| X1 Build B: origin notices only to waiters (CPUOPT10 #3) | 2.6–3.7 | origin deliveries 42,259/s → 1.5/s fleet-wide | **delivered** |
| Flat search index (#5) | 1.8–2.3, 150–190 GB | mcp 0.48 → 0.05 cores; api memory 198 → 45 GB, fixed price per process 0.21 → 0.06 | **delivered, more on memory** |
| One removal notice per removal, step one (#2) | 2.1–3.3 | Redis pushes from removals 77k → 36k/s; connect reads only the notices | **delivered** |
| Typed resident records and headers (#9) | 1.2–1.4 | gob decodes 0 | **delivered** (no profile to price it) |
| Heartbeat in one round trip (#17) | 0.6–0.7 + Redis | Redis round trips per resident −19 to −24% | **delivered** |
| Score encoded once per target (#19) | 0.5–0.7 | encoding 0.79 → 0.23 s/s | **delivered** |
| DoH through the chain cache (#18) | 0.6–0.8 | 0 misses; the proxies' 975 platform handshakes a second are gone | **delivered** |
| Unique-exit split (12-04) | | sweep wall time −85 to −95% | **delivered** |
| Lists read only listed clients; no parallel workers (12-13) | 1–2 + hits | statement time 3.41 → 1.10 s/s; /network/proxies 185 → 78 ms | **delivered** |
| network_client fillfactor 90 (12-14) | fewer index writes | HOT updates 2.1% → 37%; dead rows 13.8M → 0.19M | **delivered** |
| S1 drop without the lock storm (12-13) | the busy-hour pile-ups | relation-lock waits 3.21 → 0 backends; PgBouncer over 300 waiting 10.4% → 1.3% of the time | **delivered** |
| Checkpoints every 10 min (12-15) | less WAL | full-page images per commit −57% (sample −22%); CPU per commit unchanged | **delivered on WAL, not CPU** |
| Settlement in 4 round trips (#10) | 1.0–1.5 + PostgreSQL 0.6–0.9 | contract close 3.07 → 1.48 ms a call on the same CPU | **partly**: less waiting, CPU not separable |
| Remember a withdrawn permission (#4) | 1.5–3.5 (build: 0.4–1.0) | 0.1–0.4: 95% of reads find nothing stored, a case it did not cover | **fell short**; follow-up approved |
| Balance check of recent balances (#13) | 0.7–0.9 | per call 644k → 235k buffer hits, not −95%; runs still 1,160 s | **partly** |
| Remember checked client keys (#14) | 0.6–1.0 | hits 70% api, 54% taskworker, 97% proxy; full at 32 MiB | **partly** |
| Payout-group cache (12-13) | 1–1.5 + PgBouncer | PostgreSQL reads 1.38 → 0.37 s/s; proxy reads −55 to −62% | **partly** |
| CPUOPT10's api items together | about 3.5–4.5 api cores (19–24%) | −35% per unit of work on 12-06, used up by growth since: 1.01 of 12-03 now | **delivered, then eaten** |
| api GOGC=400 (owner go 12-07) | 0.9–1.1 | not applied: all 25 processes at GOGC 100 | **not shipped** |
| PGO, IpAssoc, day-bound SQL, lag guest gate, /hello (#8, #7, #15, #16) | 0.8–2.7, 1.2–2.2, 0.8–0.9, small | no profile in N; /hello delivered on wall time; PGO is inside connect's −7% | **not measurable** |
| Lease read as a MULTI (#12), route metric children (#16) | 0.7–1.2, 0.15–0.2 | measured on 12-04, reverted (a loss, and under 0.01) | **dropped** |

**Earlier findings that fell short, from the older papers:**

| Finding | Expected | Measured |
|---|---|---|
| D1 in-process delivery | 9–11% | −3.6% a frame (CPUOPT5) |
| The key-event storm fix | 15–17 Redis cores | −13 (CPUOPT7) |
| The PgBouncer direct path | | the hop's 5 cores went, but edge-2's cost per query did not move |
| CPUOPT2's timer hygiene | | the walk stayed at 7–8% until 12-02's DNS timer fix |
| Growable session queues | | allocation −29–33%, CPU flat |
| TLS resumption | | fell from 98% back to 62% |
| Pre-bound metric children | 0.15–0.2 | under 0.01, reverted |

## Where the CPU goes now

| Part | Cores in N | Largest pieces |
|---|---|---|
| connect and its lb_alt front (25 processes) | 126.3 | 259k clients, 1.06M exchange connections, 1.35M frames a second; no new profile, so the shares are 12-03's (sockets ~25%, scheduler ~21%, client and exchange goroutines ~34%, Redis client ~9%) |
| proxy (70) | 65.6 | edges 56.8, crisp 4.5, fireside 4.2; the edges' 12-13 step 5–8; every process still reads every removal (379/s each) |
| edge-2 (PostgreSQL and PgBouncer) | 60.0 | 20 backends on a CPU in the sample; the contract path about 6 of them; PgBouncer |
| Redis (48 nodes) | 26.9 | 200k requests/s at 134.5 µs; of 76k pushes/s, 36k are removal notices (77 used) and 29k are `expire` events connect throws away |
| api (25) | 20.3 | 6,592 requests/s; GC 1.33 (allocation 173 KB a request); score-page decodes 604/s |
| taskworker (10) | 11.8 | probes about 8.0 (62 attempts/s at 126–129 ms) |
| The hosts' own work (5 edges, crisp, fireside) | 13.5 (16.0 with the audit) | Mimir about 8 on the seven Grafana hosts; softirq and system time follow packets |
| gossip (5), mcp (25) | 3.64, 0.05 | gossip: wake-ups per peer up 5–8 times since 12-08, GC over 72–96 processors |
| MinIO | 0.86 | 204 requests/s (3.8 cores at 1,290/s while the audit read) |

## All opportunities, ranked

The list joins the sections; an item that shows in two sections counts once, sized all-in. Effort: S, M, L (days, a week or two, a month or more).

| # | Change | Cores saved | Sure? | Effort, risk | Status | Section |
|---|---|---|---|---|---|---|
| 1 | Stop re-reading stream permissions that find nothing (remember "missing" 5 min, prune lapsed hops) | 1.4–2.3 (connect, Redis, softirq) | counted | S, low | **approved, merged** (server c8006b85d), not deployed | connect 1, data 3 |
| 2 | Removal notices only to the process that holds the client | 1.5–3.0 (Redis and receivers) | inferred from counters | M, medium | **approved**; build A of 3 merged | data 1, connect 3, proxy 5 |
| 3 | The warp units' poll without `sudo` and with the engine API | 1.0–2.6 | inferred (12-03 recording) | S, low | **approved, merged** (warp 321f971); needs xops run-edges (owner schedules) | small 1 |
| 4 | api GOGC=400, in code | 0.9–1.1 (1.3–1.5 busy) | measured GC | S, low; +2 GB a process | owner go 12-07; not built | api 1 |
| 5 | One timing read per window estimate | 0.8–0.95 (1.6–1.9 with one estimate per turn) | 12-03 profile | S, low | **approved, merged** (connect ded096dc) | proxy 4 |
| 6 | connect's session hints every 5 min, mint expiry hourly, read deadline only when a read can wait, timer census off | 1.5–1.9 | counted / inferred | S, low | **approved, merged** | connect 2, 4–6 |
| 7 | Name and cut the 12-13 nightly's step on the proxy edges | up to 5–8 (named so far 1.5–3) | step measured, frames not | S to profile, M to fix | **owner approved the fix**; profile first | proxy 1 |
| 8 | Stop the keyspace `expire` events connect throws away (29k/s) | 1.0–2.0 | counted pushes | S–M, low–medium | open | data 2 |
| 9 | gossip: a processor cap (8, as mcp) | 0.6–1.1 (0.3–0.6 daily) | Go CPU classes | S, low (a service setting) | new | gossip 1 |
| 10 | gossip: what wakes it per peer (the 00:00Z bursts) | 1–1.5 daily, 3–6 in a burst hour | cost measured, cause not | M | new; needs counters and a burst profile | gossip 2 |
| 11 | Score export by script digest, then plain SETs where safe | 0.1–0.2, then 0.4–1.1 | inferred | S (merged e994f6394), then M | approved for the digest | twmg 4–5, data 4 |
| 12 | The payout rule's draw cost | 0.2–0.7 (proxy and api) | seeded benchmark | S, low | **approved, merged** (server a5f5eb63b) | proxy 2, api 2 |
| 13 | Probes: share per-tunnel setup within a pass | 1–3 | inferred | M; profile first | new | twmg 3 |
| 14 | Mimir: its own metrics, a GOMAXPROCS trial, fewer pushed series; alert rules on two Grafanas, not seven | 1–3.5, plus 0.5–1 | a guess; census | S–M | new | small 2–5 |
| 15 | api: a bigger score-page cache (after one check), find-providers2's select and hard-exclusion stages | 0.2–0.7; 1–2 | inferred | S; M with a profile | new | api 4–5 |
| 16 | Fewer find-providers2 calls per hosted device (hold a thin answer) | 0.3–1 | inferred | M, medium (fill speed) | new | proxy 3 |
| 17 | Hard-exclusion check off the one Redis node | 0.3–0.6, and the busiest node | measured node | M | open since CPUOPT3 | data 5 |
| 18 | taskworker GC target 200 | 0.3–0.45 | Go CPU classes | S; +2 GB a process | new | twmg 6 |
| 19 | Net-escrow partial passes read only the balances they test | 0.2–0.35 | counters | S | follow-up to CPUOPT10 #13 | data 6 |
| 20 | A fresh connect PGO profile | 0–1.3 | inferred | S; needs profiles | open | connect 7 |
| 21 | The rest of the PostgreSQL list (lazy BEGIN, descendant index, debit flush by shard, claim probes) | 0.3–0.8 now | 11-23 sizes, re-read | M | open | data 10 |

**Settings to try, owner's choice:**
- NUMA balancing off on the services edges: 2.8–3.0 cores.
- An idle-balancing trial on one edge: about 4.4.
- The proxy hosts' NIC power state: 1.0–1.3.
- Fewer api processes, 25 to 15: 0.5–1.5.
- GOMAXPROCS 2 on one edge proxy block: 1–2.5 (12-03 size).
- Already declined: conntrack bypass (9.6) and AppArmor off (3.4).

**Not approved now (owner, 12-15):**
- Handle a forwarded frame at once when nothing waits: 1.6–2.6.
- Fewer, larger connect processes: 4–5.
- Fewer, larger proxy processes on the edges.

**Rejected by design (owner, 12-15):** one shared exchange link per pair of connect processes. One socket per pair is intentional, to keep backpressure per pair. This was the top item of CPUOPT10 (and CPUOPT2 §3.3, CPUOPT3 #20, CPUOPT4 #21, CPUOPT5 A§5.6, CPUOPT6 A#7). It is not proposed again.

**Do not count twice:**
- Items 1 and 2 include their Redis and softirq parts. The data section lists the same items from Redis's side.
- Items 7 and 12 overlap by up to 0.4.
- Items 9 and 10 overlap in gossip's GC.

## What I did not check

- **CPU profiles.** None could be taken in N (see the top). The next quiet hour with the validator idle should take:
  - one edge proxy block and one crisp block, for item 7;
  - one api block;
  - one taskworker block;
  - one gossip block during a burst;
  - six connect blocks;
  - the whole-host recordings of edge-0 and fireside.

  The capture scripts are ready. Script names in the sections refer to this study's kit, which is kept outside the repository.
- **The busy hour after the deploys.** It was read only from history (12-16 17:30–19:30Z). That hour ran the same server code as N for the api and the database; connect and proxy were the same builds.
- **The second half of N.** A monitoring audit loaded the seven Grafana hosts and MinIO from 23:45Z. The Go services' cores were not affected; host-level numbers use the first half hour.
- **Approved and merged items.** None of them was live in N. Their sizes come from N's counters and the 12-03 profiles, not from running them.
- **Review.** The sections were written from separate measurements and have not been checked by a second person.
## connect and its lb_alt front

Stage A (history) on 12-15 and stage B (the N hour, 12-16 23:20Z to 12-17 00:20Z). Every number comes from Mimir
reads and from the code at the running pins. **No CPU profile could be taken in N** (the validator gate refused every
try, section 2), so the shares are still CPUOPT10's of 12-03 and every line that needed a profile says so.

### 1. The short version

- **connect costs 4–11% less than on 12-03 for the same work (central about 7%).** In N it used 126.3 cores for 259k
  clients, 450k residents, 1.06M exchange connections and 1.35M frames a second. The 12-07 roll, which carried the
  CPUOPT10 connect items, made the step; the builds since then changed the cost by less than the windows can tell.
- **N runs 1–4% above S14's cost at the same block loads** (the two models that price socket and in-process frames
  apart; 1–8% over all four). The g2–g4 blocks run the same build as at S14, so this is not a connect build. Sessions
  (on since 12-15 00:25Z; +0.2 to +2.4% at X15) and older processes (31.8 h against 1.9 h; GC 3.3% → 3.5%, goroutines
  per resident 36.5 → 38.7) explain it.
- **Mixed builds in N, no difference:** beta and g1 on SVC1215's build against g2–g4 on SVC1214's differ by no more
  than the same blocks did on one build at S14 (within ±1.5%).
- **The deployed items still show in their counters:** gob decodes 0 (typed 7.8k and 2.0k a second), Redis round
  trips per resident 0.205 a second (0.25–0.27 on 12-03), no script text fallbacks, one removal notice per removal.
  **The withdrawn-permission item still falls short:** 11.8k of 12.4k stream-permission reads a second (95%) find
  nothing stored; the memory of withdrawn streams saves 1.5k.
- **Six connect items were approved on 12-15 and merged to server main at 21:09Z that day; none is live in N**
  (connect has not been rolled since). Together about **3.3–4.7 cores** (connect, Redis and softirq): stop re-reading
  empty stream permissions (1.4–2.3), session hints every 5 minutes (0.5–0.8), removal notices only to the holding
  process (about 0.45 for connect, build A of 3), mint expiry once an hour (about 0.35), exchange read deadline only
  when a read can wait (0.3–0.45), timer census off (about 0.3). N is their "before".
- **Owner decisions:** one shared exchange link per pair of processes is **rejected by design** (one socket per pair
  keeps backpressure per pair); the forwarded-frame fast path (1.6–2.6) and fewer, larger processes (4–5) are not
  approved now. What stays open is a fresh PGO profile (0–1.3), which needs profiles first.
- **edge-1 costs 11–20% more per unit of work than the fleet fit** (10–11% at S14), and its g3 block has a scheduler
  latency p99 of 50 ms (at most 13 ms on every other block). Not a CPU item without profiles; for the hosts group.

### 2. How it was measured

- **Stage A:** instant Mimir reads at the end of each past window over its length (rate, avg_over_time), about 50
  reads through the shared lock (out/mimir_queries.log, tag connect). Code read at server c5cc04a75 (SVC1214's
  connect), 515bfba8ca22 (SVC1215's) and origin/main; every file:line below is the same at both running pins.
- **Stage B:** four instant reads at 00:21Z over N's 60 minutes (`a1_windows.py n`, two reads; `a3_blocks.py n`, one;
  `b_extra.py`, one: key-event drops and resyncs, stream reads by host, session operations by service, removal notices
  by service). All 25 processes were 31.8 h old or older and none restarted in N.
- **Profiles: none.** `pprof_connect.sh` was tried 16 times, every 3.5 minutes from 23:22Z to 00:16Z, in the planned
  order (edge-0 g2 first). Each try stopped at the validator gate: the SN25 validator, redeployed at 22:29Z, did not
  catch up during N, so the gate never read idle. The gate was not bypassed. No census or host command either.
- **Windows and connect builds** (all 25 processes, no restart inside any window):

| Window | Hours (Z) | connect build | youngest process |
|---|---|---|---|
| C10b | 12-03 16:00–18:40 | 2026.12.1-1113717100 | 17.3 h |
| C10 (c10p) | 12-03 20:00–21:00 (CPUOPT10's profile hour) | 2026.12.3-1115054630 | 2.0 h |
| E04 | 12-04 23:00–24:00 | 2026.12.3 | 21.2 h |
| D06 | 12-06 23:00–24:00 (Sunday) | 2026.12.3 | 69.2 h |
| D08 | 12-08 23:00–24:00 | 2026.12.6-1118133970 (the 12-07 roll) | 38.6 h |
| Q12 | 12-12 23:00–24:00 | 2026.12.8-1119934620 | 84.3 h |
| B13a, B13b | 12-13 17:30–18:30, 18:30–19:30 (busy) | 2026.12.12-1123250460 | 10.7 h |
| Q13 | 12-13 23:00–24:00 | 2026.12.12 | 16.2 h |
| Q14 | 12-14 02:50–03:50 | 2026.12.12 | 20.0 h |
| P14 | 12-14 15:50–16:50 | 2026.12.12; beta and g1 on the Redis hotfix 1124042330 | 12.6 h |
| S14 | 12-14 22:05–23:05 | SVC1214 2026.12.13-1124253860 (server c5cc04a75), sessions off | 1.9 h |
| X15 | 12-15 02:50–03:50 | the same build, sessions on since 00:25:14Z | 6.6 h |
| Y15 | 12-15 15:00–16:00 | beta and g1 on SVC1215 1124854450 (server 515bfba8c); g2–g4 on SVC1214's | 2.1 h |
| **N** | 12-16 23:20 – 12-17 00:20 | the same split as Y15: beta and g1 SVC1215, g2–g4 SVC1214 | 31.8 h |

- **Units.** Exchange connections are `urnetwork_connect_exchange_active_connections` (both ends counted, as cpu1214
  did). Frames are the frames sent over exchange sockets plus the frames handed over in process (each counted once).
  Clients are H1 clients (`connected_clients`).
- **The cost index.** Raw cores per unit move with the hour and the mix (a busy hour carries more frames per
  connection; small blocks carry a fixed cost; a frame handed over in process costs less than one over a socket). So
  each window's 25 blocks are also priced with models fitted on S14's 25 blocks (cores = a + slopes × load; R²
  0.979–0.983 on S14): `h1 + providers + frames`, `exchange + frames`,
  `residents + providers + socket frames + in-process frames`, `h1 + exchange + socket frames + in-process frames + TLS
  handshakes`. The index is the window's cores over the cores those models predict for its blocks: 1.00 is S14's cost
  at the same block loads. The last two models price socket and in-process frames apart; when the in-process share
  moves (0.53 at S14, 0.47 in N) the first two read high, so conclusions use the last two and show all four. Models
  without frames disagree between windows of one build by up to 18% and are not used.
- **N's clock hour** matches Q13, E04, D06, D08 and Q12 (23:00–24:00Z), not the busy hour.

### 3. Where the CPU goes now

**Load and cost per unit** (fleet, connect only; out/connect/b_a2_table.out):

| | C10 | E04 | D06 | D08 | Q12 | B13a | Q13 | Q14 | S14 | X15 | **N** |
|---|---|---|---|---|---|---|---|---|---|---|---|
| connect cores | 123.1 | 107.4 | 118.9 | 121.9 | 125.6 | 145.0 | 122.5 | 128.5 | 126.5 | 130.3 | **126.3** |
| H1 clients | 259k | 220k | 206k | 252k | 280k | 349k | 271k | 280k | 269k | 265k | **259k** |
| residents | 455k | 401k | 373k | 448k | 467k | 600k | 452k | 473k | 466k | 476k | **450k** |
| exchange connections | 848k | 824k | 769k | 947k | 1,024k | 1,389k | 982k | 1,052k | 996k | 1,041k | **1,057k** |
| frames, sockets + in process (k/s) | 1,301 | 1,062 | 1,261 | 1,378 | 1,427 | 1,933 | 1,402 | 1,567 | 1,499 | 1,514 | **1,354** |
| in-process share of frames | 0.55 | 0.50 | 0.50 | 0.51 | 0.50 | 0.51 | 0.51 | 0.52 | 0.53 | 0.51 | **0.47** |
| cores per million frames/s | 94.6 | 101.0 | 94.2 | 88.4 | 88.1 | 75.0 | 87.4 | 82.0 | 84.4 | 86.1 | **93.3** |
| cores per 1k exchange connections | 0.145 | 0.130 | 0.155 | 0.129 | 0.123 | 0.104 | 0.125 | 0.122 | 0.127 | 0.125 | **0.120** |
| thousandths of a core per client | 0.475 | 0.487 | 0.578 | 0.483 | 0.448 | 0.415 | 0.452 | 0.460 | 0.470 | 0.491 | **0.488** |
| **cost index, split-frame models** | 1.09–1.12 | 1.07–1.08 | 1.09–1.13 | 1.02 | 1.00–1.01 | 0.87–0.89 | 1.00–1.01 | 0.97 | 1.00 | 1.00–1.01 | **1.01–1.04** |
| cost index, all four models | 1.09–1.12 | 1.07–1.12 | 1.09–1.14 | 1.02–1.04 | 1.00–1.02 | 0.87–0.90 | 1.00–1.01 | 0.97 | 1.00 | 1.00–1.02 | **1.01–1.08** |
| GC share | 3.1% | 3.5% | 3.3% | 3.1% | 3.2% | 4.3% | 3.5% | 3.7% | 3.3% | 3.5% | **3.5%** |
| goroutines per resident | 34.3 | 36.0 | 36.2 | 36.9 | 38.1 | 37.9 | 38.2 | 38.2 | 36.5 | 37.3 | **38.7** |
| sched p99, worst host (ms) | 7.7 | 7.3 | 7.4 | 8.7 | 8.7 | 57 | 21.6 | 40.6 | 27.5 | 36.0 | **20.4** |
| front TLS handshakes /s | 2,727 | 2,681 | 2,566 | 2,504 | 2,481 | 1,880 | 1,606 | 1,689 | 1,679 | 1,795 | **1,775** |
| front requests to api /s | 7,222 | 6,442 | 9,681 | 7,259 | 7,811 | 10,605 | 7,967 | 8,554 | 8,726 | 8,746 | **7,865** |
| Redis round trips (pool hits) /s | 120.4k | 101.2k | 100.8k | 96.8k | 97.9k | 132.1k | 90.2k | 100.2k | 92.3k | 97.6k | **92.2k** |
| PostgreSQL checkouts /s | 13.1k | 11.0k | 11.0k | 11.8k | 12.6k | 13.8k | 12.2k | 13.0k | 12.7k | 13.0k | **12.3k** |
| contract closes /s | 1,209 | 1,184 | 1,151 | 1,378 | 1,450 | 1,715 | 1,345 | 1,409 | 1,370 | 1,464 | **1,368** |
| allocation (GB/s); mallocs (M/s) | 1.80; 18.4 | 1.58; 16.0 | 1.61; 16.5 | 1.44; 14.3 | 1.48; 14.7 | 1.76; 17.6 | 1.36; 13.5 | 1.45; 14.5 | 1.43; 14.3 | 1.50; 14.8 | **1.41; 13.7** |

- **What the index says.** The 12-03 build sits at 1.07–1.13 in all three of its windows; the 12-07 build at 1.02;
  the night hours since at 0.97–1.04 (the afternoon hours P14 and Y15 at 0.94–1.01). N against the 12-03 windows, model by model on the split-frame models: −4 to −11%,
  central −7%. N against S14: +1 to +4%; against Q13, the same clock hour on the 12-12 build: +0.4 to +2.7%. The busy
  hour (B13) runs at 0.87–0.91: a block that carries more frames per connection costs less per frame.
- **Why N is a little dearer than S14.** No connect build changed for g2–g4. Three things moved: sessions are on
  (X15 against S14 on one build: +0.2 to +2.4%); the processes are 31.8 h old instead of 1.9 h (GC 3.3% → 3.5% of
  connect, about 0.2 cores; goroutines per resident 36.5 → 38.7); and fewer frames are handed over in process (0.47
  against 0.53), which the split models account for but the raw "per million frames" row does not (84.4 → 93.3).
- **Per build in N** (out/connect/b_bybuild.out): beta and g1 (SVC1215) 1.02–1.06, g2–g4 (SVC1214) 1.00–1.09. On one
  build at S14 the same groups were 0.98–1.00 and 1.00–1.01, so the gap between them moved by −1.4% to +1.1% depending
  on the model: no CPU change from SVC1215's connect build. g1 alone ran 1–2% over g2–g4 at S14 already.
- **Per host in N:** edge-0 24.3 cores (index 0.97–0.98), edge-1 25.0 (1.11–1.20), edge-3 25.2 (0.97–1.08), edge-4
  28.9 (1.03–1.13), edge-7 22.9 (0.97–1.05). edge-1 was 1.10–1.11 at S14 and is the dearest host per unit in every
  window. edge-4 g1 is the busiest block (8.5 cores, 118k frames a second, about 1.7 times its neighbours' frames).
- **Per block** at S14: `cores = 0.41 + 0.054 per 1k exchange connections + 0.041 per 1k frames/s` (R² 0.983). The
  intercept, 0.35–0.45 cores, is what a connect process spends with almost no clients; the five beta blocks show it
  (0.51–0.59 cores each in N for 420–720 clients). Over 25 processes that is about 10 cores of fixed work: the
  broadcasts every process reads (below), the session hints' re-reads, timers, garbage collection and the metrics push.
- **What every connect process reads whatever its clients** (N, fleet): 9.5k removal notices a second (379 per
  process, 99.3% ignored, 66 a second used); 29.0k keyspace `expire` events a second discarded at the subscription
  drain (1,161 per process; 22.6k at S14 with sessions off); 5.6k session revision reads a second; 1.5k listener
  reconciles a second from the key-event subscriber's 5-minute corrective pass.
- **Exchange:** 948k socket calls a second (476.5k sent, 471.6k received), 1.52 frames per sent call (1.49 on 12-03);
  85k pings a second sent; 724k frames a second over sockets; of the dialing side's data frames 83k a second (16%)
  stay on the host. At CPUOPT10's 14.5 µs a call the socket calls alone are about 13.7 cores.
- **Front:** 1,775 TLS handshakes a second, 8.5k requests a second (7.9k to api, 611 to connect), 418 QUIC
  connections a second, 6.6k lb_alt upstream attempts a second. The handshakes fell by 35% between Q12 and Q13
  (2,481 → 1,606 a second) when the 12-12 build ended about 560 H1 handshakes a second that clients had given up on
  (`client_canceled` 563/s → 4/s); at CPUOPT10's 3.9 cores for 2,790 handshakes a second that is about 1.2 cores less,
  not a CPUOPT item.
- **Runtime:** GOMAXPROCS 20 on every process; GC 3.5% in N; 38.7 goroutines per resident (no leak: 36–39 in every
  window since 12-04); allocation 1.41 GB/s, down from 1.80 on 12-03 (−22%, typed records among others).
- **Scheduler latency on edge-1:** in N the p99 of edge-1 g3 was 50 ms, g1, g2 and g4 10–13 ms, every other block
  under 11 ms. At S14 and X15 it was g2–g4 on edge-1 (35–58 ms) with g1 at 7 ms; before 12-13 edge-1's blocks were mostly
  2–19 ms. Host busy does not explain it (edge-4 is busier and runs 8–10 ms). The planned profiles of edge-1 g3 and g1
  side by side did not happen; the hosts group may want edge-1's interrupt and NUMA layout.
- **Share table: not re-measured.** Without profiles the latest shares are CPUOPT10's (12-03 20:01–20:08Z, ten
  profiles): scheduler 21.0% (`findRunnable` 18.8%), socket calls 25.3%, `select` 8.4%, client goroutines 17.5%,
  exchange goroutines 16.7%, residents and forwards 18.2%, front HTTP 5.1%, TLS handshakes 3.1%, Redis client 9.4%,
  PostgreSQL 2.6% (pgx) / 3.8% (with our code), QUIC 3.2%, GC 3.3%, allocation 4.5%, gob 1.12%, `timers.check` 3.1%.
  The counters say which of these must have moved since: gob to about 0 (no gob decode runs), allocation down (−22%
  bytes, −26% mallocs), GC unchanged (3.3% → 3.5%), socket calls up with the calls (789k → 948k a second, +20%, frames
  per call unchanged). The analyser for the next profile set is ready (scripts/connect/b_shares.py, CPUOPT10's rows plus
  `CloseContract`, `server.Db` callers, `AuthorizeStream`, session notifications, the key-event and removal-notice
  readers, the timer census, `runClientForwardIngress`, deadlines and the exchange buffer).

### 4. What the deployed CPUOPT fixes did

The CPUOPT10 connect items rolled together on 12-07 (server merges of 12-04, build 2026.12.6). They show only as one
step in the index: C10/E04/D06 (1.07–1.14 over all four models) against D08 (1.02–1.04), **−3 to −11%, central −7%, about 10 cores at N's
load**. The connect parts of their expected savings add up to 4.9–8.5 cores, so the roll delivered as a whole, if
anything more than expected; the same roll also carried security and limit changes, so the step is not theirs alone.
N against the 12-03 windows gives the same −4 to −11%: nothing since gave it back. Each item's own counter:

| Finding | Expected (connect) | What the counters show (N in bold) | Verdict |
|---|---|---|---|
| CPUOPT10 #9 typed resident records and headers (ac7489094) | 1.2–1.4 | gob decodes 6.5–8.2k/s (records) and 1.7–2.3k/s (headers) before; 0 from D08; **N: typed 7.8k and 2.0k/s, gob 0, errors 0** | delivered (counter); the gob share (1.12% on 12-03) cannot remain with no gob decode, but no profile confirms it |
| CPUOPT10 #8 fresh PGO profile (2625611f3) | 0.8–2.7 | inside the 12-07 step; cannot be separated without an A/B block | partly visible, not separable |
| CPUOPT10 #10 settlement in 4 round trips (1e81f7862) | 1.0–1.5 | round trips sit inside one checkout, so checkouts per close barely move (9.3–9.6 → 8.6–8.7 at D08; **9.0 in N**) | not measurable without profiles (`CloseContract` and pgx shares); the statements are the db group's |
| CPUOPT10 #17 heartbeat in one round trip (150288204) | 0.6–0.7 | Redis round trips per resident 0.252–0.270/s on 12-03 → 0.216 at D08 → 0.198 at S14, **0.205 in N** (−19 to −24%); the heartbeat (≈6k/s) and the withdrawn memory explain part of it | delivered (counter) |
| CPUOPT10 #20 scripts by digest (4496df37c) | connect's part small | 0 text fallbacks a second on all seven scripts since 12-07, **0 in N** | delivered (counter); bytes are the db group's |
| CPUOPT10 #4 remember a withdrawn permission (b4a833ea1) | 0.7–1.5 (1.5–3.5 with Redis) | reads by outcome at S14: live 157, not bound 238, missing 13,012, withdrawn 9; remembered 670. **N: live 151, not bound 442, missing 11,804 (95%), withdrawn 9; remembered 1,528** | **fell short**: 0.1–0.4 cores. CPUOPT10's profile took the decode line for withdrawn reads; the reads find nothing stored. Item 1 below is the fix |
| CPUOPT10 #2 step 1 one removal notice (bdc9e561f, 05e2e391f) | 0.35 | connect receives one notice per removal per process instead of three key events; the old removal key events (8.6–10.1k/s dispatched) went to 0; **N: 9.5k notices/s received, 99.3% ignored** | delivered (counter); step 2 is item 3 below |
| CPUOPT10 #15 day-bound SQL text (ed9d27339) | small in connect | no counter | not measurable here |
| CPUOPT10 #3 origin notices (X1 Build B) | none in connect | connect reads no origin notices (all counters 0, **0 in N**) | n.a. |
| earlier: in-process delivery (CPUOPT2 3.3 step 2) | — | 46–55% of frames in process across the windows, **47% in N** | unchanged; the share moves with the mix |
| earlier: DNS timer fix, timer walks | — | timer census 3.5M changes/s at C10, 3.9M at S14, **3.8M in N**, no DNS site in it | walk share not re-measured (no profile) |
| SVC1214's connect build (c5cc04a75; Redis pools dial on demand, S1 detach is DB-side) | reliability, not CPU | index S14 1.00 against Q13 1.00–1.01 at the same clock hour; Redis pool timeouts 3.8/s at S14, **1.6/s in N** (47/s in B13a on the old build) | no CPU change seen (±2%) |
| SVC1215's connect build on beta and g1 (515bfba8c) | — | Y15 and **N**: the g1/g2–g4 gap moved by −1.4% to +1.1% against S14's on one build | no change seen (±1.5%) |
| Sessions on (12-15 00:25Z) | a new cost | X15 against S14, same build: index +0.2 to +2.4%. **N:** revision reads 5.6k/s (5.1k with sessions off), discarded `expire` events 29.0k/s (+6.4k), session checks 16/s and other operations 105/s in connect; api mints 137/s and checks 116/s, proxy mints 361/s and checks 409/s | a separate line, not a regression: 0.1–0.2 cores in connect, about 0.4 on the Redis hosts (inferred) |
| Later deploys between S14 and N (SVC1215's other services, SVC1216, the 12-15 nightly, checkpoint change) | — | connect's index +1 to +4% (split models), explained by sessions and process age above; PostgreSQL checkouts per close 9.3 → 9.0; token SQL 79 → 63/s | nothing that touches connect's CPU |
| PQ platform auth (12-09) | a new cost | proofs `no_key` 1.7–2.1/s until 12-15 00:25Z, then signed; **N: 2.6 signed/s, signing 0.004 CPU-seconds a second** | negligible |
| Admission 429 (12-10) | — | 11–21 refusals/s before; **N: 24.6 (h1) and 3.9 (h3) a second** | negligible |
| Unchecked-acceptance samples (FAILOPEN) | — | record checks unavailable 7–14/s of 7.2–8.3k/s (**8/s of 7.3k in N**); token SQL 285–306/s on 12-03, **63/s in N** | negligible; token SQL fell 79% since 12-03 |

**Approved on 12-15, merged at 21:09Z, not live in N.** The six connect-side items below (section 5, items 1–6) were
merged to server main after the 12-15 18:00Z nightly had cut its builds. In N connect runs SVC1214's and SVC1215's
builds, api runs the 12-16 hotfix line (cut from the running commit, without them) and proxy SVC1215's, so none of
the six is live. Their counters in N are the "before" to compare a post-roll hour with: missing stream reads 11.8k/s,
session revision reads 5.6k/s, removal notices 9.5k/s into connect, discarded `expire` events 29.0k/s, exchange read
deadlines 724k/s, timer census 3.8M changes/s.

### 5. Opportunities, ranked

Cores at the N load. "Inferred" means a model or CPUOPT10's profile cost per operation; none is measured by a profile
this time.

| # | Item | Cores saved | Effort | Risk | Status |
|---|---|---|---|---|---|
| 1 | Stop re-reading stream permissions that find nothing | 1.4–2.3 | S | low | approved 12-15; merged c8006b85d; not live in N |
| 2 | Session hints: re-read a network's revision every 5 minutes, not every 60 s | 0.5–0.8 | S | low | approved; merged a57e8a9e8; not live in N |
| 3 | Removal notices only to the process that holds the client (connect's part) | about 0.45 | M | low–medium | approved; build A of 3 merged 35662bcc5; builds B and C follow one nightly each |
| 4 | Session mints move the shared keys' expiry once an hour | about 0.35 | S | low | approved; merged b3bf81327 (session code in api and proxy); not live in N |
| 5 | Exchange read deadline only when a read can wait | 0.3–0.45 | S | low | approved; merged 3da8d9f22; not live in N |
| 6 | Timer census off | about 0.3 | S | none | approved; merged 7a88fabec; not live in N |
| 7 | A PGO profile from fresh profiles | 0–1.3 | S | low | open (refresh of CPUOPT10 #8); needs a profile set first |
| — | Handle a forwarded frame at once when nothing waits | 1.6–2.6 | M | medium; design | **not approved now** (owner 12-15); CPUOPT10 connect 2 |
| — | Fewer, larger connect processes | 4–5 | M | high | **not approved now** (owner 12-15); CPUOPT2 3.3 step 5 |
| — | One shared exchange link per pair of processes | — | — | — | **REJECTED BY DESIGN** (owner 12-15: "one socket per pair is intentional to put backpressure per pair"). Not proposed |

Items 1–6 together: **3.3–4.7 cores**. Each needs only the roll of a build from server main; the verify lines below
are what to read in the first clean hour after it.

#### 1. Stop re-reading stream permissions that find nothing (new in CPUOPT20; approved, merged c8006b85d)
- **What.** Every 30 s each resident reads the permission of every stream in its client's hop set
  (`runStreamAuthorizations`, connect/stream_authorization.go:56; `AuthorizeStream`, model/stream_authorization_model.go:118,
  one MGET of three keys). When none of the three records is stored (`case raw == "" && participants == ""`, line 149)
  the stream is refused, and read again 30 s later, for as long as the hop stays in the set. Hops stay because a stream
  whose own records lapsed before its last contract closed is skipped by `removeFromStreams`
  (model/stream_model.go:700: no stream record, so no hop removal), while the client's hop set lives on as long as any
  newer stream extends it (`publishStreamHops`, :353). The merged change does both: it remembers "missing" for 5
  minutes (`ExchangeSettings.StreamAuthorizationMissingRereadTimeout`) and removes the lapsed hop from the client's hop
  set (`model.RemoveLapsedStreamHop`: SREM, and the event-id INCR only when the hop was there).
- **Evidence.** N: 11,804 missing reads a second of 12,406 (95%); live 151, not bound 442, withdrawn 9. Every edge
  has them (edge-7 3.3k, edge-4 3.0k, edge-3 2.3k, edge-0 1.7k, edge-1 1.4k). They fall by themselves, 24.6k a second
  on 12-07, 13.0k at S14, 11.8k in N (about −4% a day lately), but are still 95% of the reads. CPUOPT10 measured
  `AuthorizeStream` at 1.75% of connect for 25–31k reads a second: 70–90 µs a read in connect; Redis spends about
  85 µs a request and about 20 µs of softirq on each end (CPUOPT10's fit).
- **Expected saving.** The 5-minute memory alone removes 90% of them, about 10.6k a second: connect 0.75–0.95, Redis
  0.9, softirq 0.2–0.45. **1.4–2.3 cores**; the hop removal takes most of the rest over time. Less if the reads keep
  falling on their own. The busy hour has about the same count (14.6k at B13a against 14.1k at Q13).
- **Risk and correctness.** A missing stream is already refused today; only a stream that comes back after its
  records lapsed waits up to 5 minutes to be allowed again (or until a new publication re-adds the hop). The merge's
  pure and DB root-cause tests fail before and pass after, and the generated old-against-new frame comparison keeps
  every frame.
- **Verify.** `urnetwork_connect_stream_authorization_reads_total{outcome="missing"}` falls to a tenth or less of
  N's 11.8k a second and `stream_authorization_remembered_total` rises by about the same.

#### 2. Session hints: re-read a network's revision less often (new; approved, merged a57e8a9e8)
- **What.** Each process keeps one group per network with connected listeners, and each group re-read the network's
  session revision every 60 s even when nothing changed (`runSessionNotifications`, connect/session_notifications.go:151,
  `time.NewTicker(60 * time.Second)` :153). A change already kicks the read at once through the `{ns_*}eid` key event,
  and a resubscription kicks every group. The merge re-reads once per corrective period (5 minutes) after the last read.
- **Evidence.** N: 5.6k revision reads a second (5.1k at S14 with sessions off, 13.1k in the B13a busy hour). Each is
  one Redis MGET of two keys. The risk the draft asked to count first: in N the subscriber dropped 0.05 events a
  second at the merge (each ends an epoch and forces a full resync) and resubscribed 0.05 times a second fleet-wide;
  startup drops (49.6 a second) end no epoch. So a hint lost without a resync is not seen.
- **Expected saving.** About 4.4k fewer reads a second: connect 0.3, Redis and softirq 0.4: **0.5–0.8 cores**
  (inferred); about twice that in the busy hour.
- **Risk** low: the read only produces hints, and no lease is rechecked by it. The merge's test reads 31 times in 30
  minutes before and 7 after; `eid` events, registrations and resyncs still read at once with the 5 s coalescing.
- **Verify.** `urnetwork_session_storage_seconds_count{job="connect",operation="revision"}` falls from 5.6k a second
  to about 1.2k.

#### 3. Removal notices only to the process that holds the client (connect's part of CPUOPT10 #2 step 2; approved)
- **Evidence.** N: connect receives 9.5k notices a second and ignores 9.4k of them (used 66 a second). The proxies
  receive 26.5k a second and ignore all but 11 (proxy group).
- **Expected saving** for connect's share: 9.4k fewer pushes a second, **about 0.45** (Redis 0.25, softirq 0.2,
  connect little). Build A (35662bcc5: each connect process also subscribes its own channel) is merged; build B (the
  senders route) merges after A has rolled to every connect process in a nightly, build C (connect leaves the bucket
  channels) one nightly after B. The saving arrives with C.
- **Verify.** After C: `urnetwork_client_removed_notices_total{job="connect",event="ignored"}` near 0.

#### 4. Session mints: move the shared keys' expiry once an hour (new; approved, merged b3bf81327)
- **What.** Each mint called `shared(retain)` with no headroom (session/session_model.go, `extend` :188–190, `shared`
  :206, mint :286 onward), so every mint whose retention reached past the keys' expiry ran PEXPIREAT on the 12 shared
  keys. On `{ns_*}eid` that is a keyspace `expire` event that reaches all 25 connect processes, which discard it. The
  merge gives mints the hour of headroom inventory reads already had.
- **Evidence.** Discarded `expire` events in connect: 22.6k a second at S14 (sessions off), 30.4k at X15, 29.0k in N
  (+6.4k, about 256 unique events a second × 25 processes) while api and proxy mint about 500 a second.
- **Expected saving.** About 6.4k fewer pushes a second: Redis 0.2, softirq 0.12, connect 0.03: **about 0.35**,
  inferred. Belongs to the session code; it shows once api and proxy run a build that carries it.
- **Verify.** `urnetwork_redis_key_event_ignored_total{job="connect"}` back near S14's 22.6k a second.

#### 5. Exchange read deadline only when a read can wait (CPUOPT10 8a; approved, merged 3da8d9f22)
- **What.** `ReadMessage` (connect/resident.go:3184) refreshed the read deadline before every frame (through
  `exchangeDeadline.refresh` :2828, which reuses only an identical deadline). The merge installs it at a message's
  first socket read.
- **Evidence.** N: 724k deadline sets a second for 724k frames received in 471.6k read calls, so at least 253k frames
  a second (35%) were already buffered (410k in the B13a busy hour).
- **Expected saving.** 253k × 1.4 µs plus the timer heap: **0.3–0.45 cores** (0.5–0.7 in the busy hour). Inferred.
- **Verify.** The census counter for `exchange_read_deadline` is the only per-site count, and item 6 turns the census
  off: verify by profile (`SetReadDeadline` under `ReadMessage`), or on one block with a positive `SamplePeriod`, where
  the deadline sets should fall from about the frames received to about the read calls (about 470k a second fleet).

#### 6. Timer census off (CPUOPT10 8c; approved, merged 7a88fabec)
- The census sampled 1 in 64 and counted 3.8M timer changes a second in N. Its question is answered. CPUOPT10 put
  its cost at 0.3 cores for 3.6M a second; **about 0.3**, not re-measured. The metric stays, at 0 by default.

#### 7. A fresh PGO profile (refresh of CPUOPT10 #8; open)
- `cli/connect/default.pgo` is still the 12-03 profile. The code it describes changed since (typed codecs, close round
  trips, session code, and items 1–6 once they roll). Take a profile set after items 1–6 roll, rebuild it with
  `cli/pgoprofile`, A/B on one block. **0–1.3 cores**, inferred; S, low risk. N gave no profiles to build it from.

#### Not proposed
- **One shared exchange link per pair of processes: REJECTED BY DESIGN** (owner, 12-15). One socket per pair of
  residents is intentional, to put backpressure per pair. For the record only: N has 948k socket calls a second at
  1.52 frames a call (about 13.7 cores at CPUOPT10's 14.5 µs a call), and earlier papers sized the change at 7–11
  cores. It is not an opportunity.
- **Handle a forwarded frame at once when nothing else waits** (CPUOPT10 connect 2; `handleClientForward`,
  connect/resident.go:5436, queues to `runClientForwardIngress`, :5089): 1.6–2.6 cores (CPUOPT10's 1.5–2.5 scaled by
  frames). Not approved now.
- **Fewer, larger connect processes** (CPUOPT2 3.3 step 5): the per-block fixed cost is 0.35–0.45 cores (S14 fit
  intercept); two g-blocks fewer per host is 10 processes, 4–5 cores with the frames that would stay in process.
  Not approved now.

### 6. Checked and not worth it; not checked

- **A bigger verified-token cache** (CPUOPT10 8b): N has 3,947 hits against 910 misses a second (81%; 24% on 11-15),
  603 evictions a second. At most about 0.1 core. Not worth 5 GB.
- **Stream permissions in one pipeline per node** (CPUOPT10 connect 6): item 1 removes 90% of those reads; the rest
  (about 600 a second) are not worth a pipeline.
- **The key-event subscriber's corrective pass**: 1.5k listener reconciles a second (every peer and hop listener once
  per 5 minutes, one shared peer read per network), about 0.2–0.3 cores with Redis. It is the convergence bound for
  lost events; not worth changing.
- **PQ platform auth, the admission 429, the unchecked-acceptance samples, idempotency:** each well under 0.05 cores
  (section 4).
- **Placement** (cpu1214 #3, mover off): moves load between hosts, not fleet cores. edge-1 is 11–20% dearer per unit
  than the fit; moving a third of its load to the other edges would save at most about 0.8 cores, and only if the
  reason is the host, which N cannot tell.
- **The Redis pool's connections** (about 1,670 per process at S14, 99% idle): their health checks were 0.4–0.5 cores
  in CPUOPT10 (R19); no new lever.
- **Not checked:** every share (no profile in N; the next clean hour with an idle validator should take the planned
  six: edge-0 g2, edge-7 g3, edge-1 g3 and g1, edge-3 or edge-4 g2 under 0.80, edge-0 beta); `CloseContract` and pgx
  after the 4-round-trip close; callers of `server.Db` (12.3k checkouts a second, 9.0 per close); the cause of edge-1's
  scheduler latency; heap; the busy hour on these builds (no clean busy window: the SVC1214 connect roll ran through
  12-14's, and the 12-15 and 12-16 busy hours had rolls of other services).

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## proxy: where the CPU goes now

### 1. The short version

- **The 70 proxy processes use 65.6 cores in N** (12-16 23:20Z to 12-17 00:20Z): edges 56.8, crisp 4.5, fireside 4.2.
  That is half of what they used before the OpenVPN fix (129.9 at P14, 130.4 at Q14) and about what they used on 12-12
  before the bridge (64.0 in the same clock hour, 12-12 23:20Z to 12-13 00:20Z).
- **The OpenVPN fix still delivers all it promised.** About 56-59 cores at P14's work, against 45-53 expected. In N,
  every host gets every removal notice (no resubscriptions, delivery 1.000).
- **crisp and fireside are cheaper than before the bridge.** In N they cost 0.193 cores per 1k window clients,
  against 0.206 in the same clock hour on 12-12. At equal work that is 6-14% below 12-12.
- **The edges still carry the 12-13 nightly's step.** At equal work they cost 8-16% more than on 12-12; the same clock
  hour on 12-12 was 1-3% below the fit, so the step is about 9-17%, 5-8 cores. Per live device it is smaller: +6%,
  about 3 cores.
- **No profile could name the step's frames in N.** The validator gate was BUSY at every check (23:22Z to 00:15Z); it
  was never bypassed. A stage-B profile is still owed.
- **The payout rule's draw cost (merged in server a5f5eb63b, not deployed) is real but small in the proxies**: about
  0.1-0.4 cores, inferred. It is not most of the step. Two reasons, both from counters:
  - crisp and fireside do more FindProviders2 work per process than the edges and show no step;
  - the extra allocation follows the extra FindProviders2 calls (more refills), not a dearer call.
- **What the counters do show on the edges since 12-12** (same clock hour):
  - FindProviders2 calls per process rose 64%, and candidates checked per call 2.1 times;
  - payout-group reads went from 0 to 7.7 a second per process;
  - allocation per process rose 48%, and GC by 0.7 cores.
  These, with more window churn (+17% candidates), explain perhaps 1.5-3 of the 5-8 cores. The rest is not named.
- **Every proxy still reads every removal notice**: 379 a second per process, 26.5k a second over the 70, to close
  about 11 devices a second. Retiring only the proxies' own window clients to connect (approved) is still the clearest
  small cut there.

**Words.** As in CPUOPT10:
- A *device* is one customer's hosted proxy.
- A *window client* (wc) is one connection from a device to one exit.
- A *candidate* is a window client being tried.
- *cf* means crisp and fireside together.

Units:
- *Per 1k wc*: cores per thousand window clients.
- *Per 1k dev*: cores per thousand live devices.
- *Per MB/s*: cores per MB a second of user data (session bytes, both directions).
- *FP2 call*: one FindProviders2 call made by a proxy process (`urnetwork_findproviders2_load_seconds_count`).

Admissions are a poor unit: they count refused and abandoned attempts.

### 2. How it was measured

- **N**: 12-16 23:20Z to 12-17 00:20Z.
  - Build: every proxy process on 2026.12.14-outerwerld+1124865920 (SVC1215: server 515bfba8ca22, connect e62dff0ee,
    sdk 2bbde7def, proxy fbc51b4da), Go 1.27.5 (`go_info`).
  - Every process was 40.3 h old at N's end. No proxy process started inside N, and N was not aborted.
- **Reference windows**:
  - y16: 12-15 23:20Z to 12-16 00:20Z (same build, same clock hour, one day earlier).
  - q12n: 12-12 23:20Z to 12-13 00:20Z (same clock hour, 12-08 build 2026.12.8+1119934620, Go 1.27.4, no bridge, before
    the 12-13 nightly).
  - Stage A's windows: C10p, D08, Q12, NB13, Q13, Q14, P14, S14, T15.
- **Mimir.** 22 instant reads at 00:23-00:24Z, at each window's end over 60 minutes, through mq.py's lock: per-host
  work, runtime, notices, per-block cores, caches, FindProviders2 and payout counters, and `go_info`.
- **Loki.** 2 reads of the proxy's log volume, edge-7 and crisp, 00:10-00:11Z.
- **Census.** One 20 s CPU census on edge-7 at 00:17Z: `bringyour-proxy` 11.6 cores over 10 processes (the hour's
  Mimir figure is 10.7). Neither this census nor the small-services group's fireside census shows a second, scrubbing
  process beside the proxies.
- **Profiles: none.** perf_capture.sh was planned for six blocks: crisp g4 and g1, fireside g5 and g2, edge-7 g4,
  edge-3 g5. The validator gate (vcheck.sh) was BUSY at all 14 checks from 23:22Z to 00:15Z: the validator's intent
  stayed at 26982 while the epoch moved from 26985 to 26986. The loop stopped at 00:18Z as briefed; the gate was never
  bypassed.
- **Instead of N profiles**, the share comparison uses cpu1213's three 12-13 captures. They were taken at 23:2xZ on the
  12-13 nightly's build (1123250460), bridge scan included, and keep inclusive top-45 and self top-30 lists:
  the three perf captures of 12-13 (edge-7 g4, edge-3 g5, crisp g4; outside the repository). They are compared with
  CPUOPT10's 12-03 table.
- **The code**: read-only at the running pins, and between the pre-nightly pins (server b7a9ba510, connect c2d73e5f,
  from build a3af4fb) and the 12-13 nightly's (server 618a2b7b3, connect 1d365c03, build 73d0d3c).
- **Equal-work comparison**: as in stage A. A least-squares fit of hourly per-host proxy cores on work over 12-12 13Z
  to 12-13 07Z (no bridge, old build), applied to each window's per-host work.
  - Work is MB/s with window clients, MB/s with devices, or window clients alone.
  - R² is 0.31-0.34 for the five edges, 0.46-0.48 for edge-3/4/7 and 0.71-0.84 for cf. So the residuals are ranges,
    not points.

### 3. Where the CPU goes now

| Window | Proxy cores (edges / cf) | Window clients | MB/s | Live devices | Per 1k wc (edges / cf) | Per 1k dev (edges / cf) | Per MB/s (edges / cf) | GC share (edges / cf) | MB/s allocated per process (edges / cf) |
|---|---|---|---|---|---|---|---|---|---|
| C10p 12-03 20-21Z | 59.0 (44.1 / 14.9) | 132.6k | 57.2 | 54.8k | 0.909 / 0.177 | 2.16 / 0.43 | 1.06 / 0.96 | 3.0 / 8.9% | 12.8 / 48.6 |
| D08 12-08 23-24Z | 61.0 (46.0 / 15.0) | 139.2k | 50.7 | 62.2k | 0.642 / 0.222 | 1.38 / 0.52 | 1.12 / 1.55 | 3.6 / 7.2% | 15.5 / 41.5 |
| Q12 12-12 23-24Z | 61.2 (49.2 / 12.0) | 162.2k | 31.8 | 69.6k | 0.481 / 0.200 | 1.04 / 0.54 | 1.95 / 1.83 | 4.7 / 5.4% | 17.5 / 31.1 |
| q12n 12-12 23:20Z-00:20Z | 64.0 (52.2 / 11.8) | 164.0k | 33.6 | 70.1k | 0.489 / 0.206 | 1.07 / 0.55 | 1.92 / 1.83 | 4.7 / 5.3% | 18.9 / 30.5 |
| NB13 12-13 10-12Z (edge-3/4/7; cf) | 38.9; 11.8 | 69.4k; 55.8k | 23.9; 7.7 | | 0.561 / 0.211 | 1.20 / 0.60 | 1.63 / 1.53 | 6.0 / 9.0% | 33.8 / 50.1 |
| Q13 12-13 23-24Z (bridge) | 114.2 (84.0 / 30.2) | 152.5k | 38.4 | 65.9k | 0.818 / 0.607 | 1.75 / 1.69 | 2.62 / 4.71 | 4.6 / 4.2% | 29.1 / 43.1 |
| Q14 12-14 02:50-03:50Z | 130.4 (100.4 / 29.9) | 165.0k | 43.2 | 70.8k | 0.839 / 0.661 | 1.85 / 1.81 | 2.70 / 4.98 | 4.9 / 3.8% | 35.6 / 39.7 |
| P14 12-14 15:50-16:50Z | 129.9 (98.9 / 31.0) | 155.1k | 47.3 | 68.1k | 0.904 / 0.679 | 1.93 / 1.84 | 2.68 / 2.99 | 4.7 / 4.5% | 32.6 / 46.8 |
| S14 12-14 22:05-23:05Z | 68.3 (57.5 / 10.8) | 147.2k | 38.6 | 65.4k | 0.557 / 0.245 | 1.16 / 0.68 | 1.77 / 1.75 | 5.8 / 7.4% | 27.9 / 41.8 |
| T15 12-15 15:50-16:50Z | 64.8 (56.1 / 8.7) | 149.9k | 37.5 | 66.7k | 0.562 / 0.174 | 1.12 / 0.52 | 1.87 / 1.17 | 5.8 / 8.3% | 27.5 / 37.7 |
| y16 12-15 23:20Z-00:20Z | 69.3 (61.0 / 8.3) | 156.1k | 38.4 | 70.8k | 0.547 / 0.186 | 1.11 / 0.52 | 1.89 / 1.36 | 6.4 / 8.0% | 32.6 / 35.8 |
| **N 12-16 23:20Z-00:20Z** | **65.6 (56.8 / 8.7)** | 141.6k | 26.1 | 66.2k | **0.589 / 0.193** | 1.14 / 0.54 | 2.65 / 1.88 | 5.6 / 7.9% | 27.9 / 37.2 |

- **N by host.**

  | Host | Cores | Per 1k wc | Host busy | Median process |
  |---|---|---|---|---|
  | edge-0 | 10.8 | 0.559 | 0.46 | 1.07 |
  | edge-1 | 12.3 | 0.654 | 0.62 | 1.17 |
  | edge-3 | 10.9 | 0.546 | 0.65 | 1.11 |
  | edge-4 | 12.1 | 0.631 | 0.75 | 1.20 |
  | edge-7 | 10.7 | 0.561 | 0.59 | 1.01 |
  | crisp | 4.5 | 0.194 | 0.25 | 0.45 |
  | fireside | 4.2 | 0.192 | 0.24 | 0.42 |

  Edge processes run at 0.95-1.70 cores each; crisp at 0.42-0.47 and fireside at 0.39-0.46. edge-1 is again the
  dearest edge per unit, as in every period since 12-12.
- **N against S14** (both after the OpenVPN fix):
  - Edges: +6% per 1k wc and −2% per device.
  - cf: −21% per 1k wc and −20% per device. That is SVC1215 and the drop in crisp's and fireside's refused admissions
    (about 2,500 to 1,000 a second; 1,576 in N).
- **N against y16** (same build and clock hour, one day apart): edges +8% per 1k wc and +2% per device; cf +4% per 1k
  wc and +4% per device. The day's work was lower: 26.1 MB/s against 38.4, and 141.6k window clients against 156.1k.
- **N against C10 (12-03).** The edges now cost 0.589 per 1k wc against 0.909, because each edge process carries more
  devices (1,000 against 390). crisp and fireside cost 0.193 against 0.177. Per MB/s both cost more (2.65 / 1.88
  against 1.06 / 0.96), because N's hour moved half of 12-03's evening data.
- **The edges cost 3.0 times what crisp and fireside cost per window client in N**, 2.1 times per device and 1.4 times
  per MB/s.
  - Go scheduling waits: mean 127 µs per wake on the edges against 77 µs on crisp and fireside (231 / 144 µs at
    q12n). The counter samples one wake in eight.
  - Wakes: about 18k a second per process on the edges and 21k on crisp and fireside.
- **Memory.**
  - Go heap: 3.35 GiB per edge process, 3.22 on crisp and fireside.
  - Largest RSS: 7.35 GiB on the edges (Go limit 24 GiB), 6.45 GiB on crisp (limit 8.79 GiB) and 6.24 GiB on fireside
    (limit 6.84 GiB). Fireside's headroom is down to 0.6 GiB, from 1.2 at S14; the host retires about 12-28.
  - GC: 0.74 collections a minute per edge process and 1.01 on crisp and fireside. GC took 3.89 cores in all (5.9%).
  - Goroutines: 77k per process on both.
  - Settings: GOMAXPROCS 4 and GOGC 100 everywhere.
- **Log volume is small.** About 66 lines a second per edge host and 72 per crisp, about 1.1 kB a second per process.
  So the in-process log scrubber, which hashes identifiers since the 12-13 nightly, costs next to nothing.
- **Shares.** There is no N profile. The latest captures are cpu1213's three, taken on the 12-13 nightly's build with
  the bridge scan inside. The table gives their shares of the samples outside the scan beside CPUOPT10's shares of own
  CPU. These are different bases: CPUOPT10 left interrupt work out, and these lists include it (13-17% on the edges).
  Read them as orders of magnitude.

  | Row | CPUOPT10 edges (own CPU) | 12-13 edge-7 g4 | 12-13 edge-3 g5 | CPUOPT10 crisp | 12-13 crisp g4 |
  |---|---|---|---|---|---|
  | send loops (`SendSequence.Run`) | 13.4% | 14.3% | 10.4% | 12.1% | 12.1% |
  | H1 transport loops | 9.5% (transports) | 11.0% | below floor | 9.8% | 10.0% |
  | scheduler (`runtime.schedule`; `findRunnable`) | 24.3% (outside goroutines) | 15.0%; 13.4% | 13.9%; 12.5% | 10.8% | 8.2%; 7.6% |
  | GC mark worker | 2.6-3.3% | below floor | 12.1% | 8.2% | 11.4% |
  | syscalls; softirq inside the process | (left out) | 19.1%; 17.1% | 15.7%; 12.8% | (left out) | 9.8%; 8.5% |
  | FindProviders2, payout rule, tunnel NAT | 1.1% (FP2) | each below floor | each below floor | 2.6% (FP2) | each below floor |
  | list floor (smallest listed frame) | | 10.3% | 9.6% | | 6.7% |

  The 12-13 GC share (12%) was swollen by the bridge's per-block view maps, which the fix later removed. GC by the
  runtime's own counter is 5.6% of the edges' CPU in N.

### The 12-13 step: frames

**What is measured (counters, N against the same clock hour on 12-12, q12n):**
- **Size.** Edges at equal work, against the no-bridge fit:

  | Fit | q12n | N |
  |---|---|---|
  | All five edges: MB/s with wc | −2% | +14% (56.8 cores against 49.9 predicted) |
  | All five edges: MB/s with devices | −2% | +10% |
  | All five edges: wc alone | −3% | +8% |
  | edge-3/4/7: MB/s with wc | −1% | +16% |
  | edge-3/4/7: MB/s with devices | −1% | +8% |
  | edge-3/4/7: wc alone | −1% | +15% |

  So the step is about 9-17%, 5-8 cores. Per live device it is +6% (1.135 against 1.070 cores per 1k), about 3 cores:
  in N the edges carry fewer window clients per device (1.92 against 2.19). crisp and fireside are 6-14% below the fit
  in N, and were 0-4% above it at NB13, when both host kinds already ran the new build unbridged.
- **Not the Go runtime.** Go 1.27.4 became 1.27.5 with the nightly, and GOMAXPROCS 4 and GOGC 100 did not change.
  - GC cores on the edges rose from 2.48 to 3.20 (+0.7).
  - Scheduling waits fell (231 to 127 µs), so the edges are not more crowded.
- **Allocation and FindProviders2, per process:**

  | Per process | Edges q12n | Edges N | cf q12n | cf N |
  |---|---|---|---|---|
  | FP2 calls a second | 2.8 | 4.6 (+64%) | 4.2 | 5.5 (+30%) |
  | Candidates checked per call (liveness verdicts) | 288 | 596 (2.1 times) | 276 | 838 (3.0 times) |
  | Candidates checked a second | 0.81k | 2.75k (3.4 times) | 1.16k | 4.57k (3.9 times) |
  | Payout-group reads a second | 0 | 7.7 | 0 | 10.8 |
  | Candidates the payout rule withheld a second | 0 | 39 | 0 | 62 |
  | MB/s allocated | 18.9 | 27.9 (+48%) | 30.5 | 37.2 (+22%) |
  | MB allocated per FP2 call | 6.7 | 6.1 | 7.3 | 6.8 |

  Allocation per FP2 call did not rise; FP2 calls per live device rose 60-71% on both host kinds. So the extra
  allocation follows more refills, not a dearer call.
- **Window churn on the edges.** Window candidates rose from 208 to 243 a second (+17%) and device builds from 45.5 to
  53.8 a second (+18%), with 3% more devices. crisp and fireside fell 13% and 18%.
- **The 12-13 captures** (cpu1213, the nightly's build): FindProviders2, the payout rule and the tunnel NAT are each
  below the top-45 floor. That bounds each below 10.3% (edge-7), 9.6% (edge-3) and 6.7% (crisp) of the samples outside
  the scan. It cannot exclude a single frame carrying the lower half of the step (7-14% of edge CPU). Their self lists
  hold nothing new against CPUOPT10's rows at 0.35% and up, except the GC's span scanning.

**What is inferred (code and arithmetic, no profile):**

| Candidate (what the 12-13 nightly brought) | Frames to look for in a profile | Estimate on the edges | Why |
|---|---|---|---|
| FindProviders2 path at 1.6 times the calls and 2-3 times the candidates per call: liveness and exclusion reads and their decoding, payout-group reads (pgx), the draws | `model.FindProviders2`, `readFindProviders2Liveness`, `getProviderLivenessExclusions`, `getProviderHardExclusions`, `(*findProviders2PayoutRule).read/draw/held`, `readProviderPayoutGroups`, `localclient.(*authority)` FP2 callers (`localclient/authority.go:454`, `:589`) | 0.5-1.5 cores | CPUOPT10 put FP2 at 1.1% of an edge process (about 0.5 cores on the edges); 3.4 times the candidate checks |
| ...of which the payout rule's prune and pool copy (server a5f5eb63b's target) | `(*findProviders2PayoutRule).draw.func2` (the prune), `server.Id.String`/`encodeUuid`, `runtime.concatstring2`, `slices.ContainsFunc` → `draw.func1`, `maps.Clone` (`model/provider_payout_diversity.go:786-860` at 515bfba8c) | 0.1-0.4 cores; the rule allocates about 1.7-2 MB/s per process | a5f5eb63b's own figures: 8,200 allocations and 1.09 MB a request on a 2,000-exit pool, 172 and 698 KB after. N's pools are 576-864 candidates and 4.6-5.5 calls a second per process |
| GC of the extra allocation | `runtime.gcBgMarkWorker`, `gcDrain`, `tryDeferToSpanScan`, `scanSpan` | 0.7 (measured by the runtime counter) | overlaps the rows above |
| More window churn: candidates and builds | `PlatformTransport` dials, `tlsVerifiedChain`, `ConnectControl`, `NewProxyDevice` | 0.4-0.6 cores | CPUOPT10: about 12-17 ms of CPU per candidate; +35 a second |
| Privacy NAT in every hosted tunnel (connect 870c4c18, f3842a8b; server b0cd10950) | `(*TunnelNat).Egress/Return/EgressPath/ReturnPath`, `(*tunnelNatPorts).egress`, `tunnelScrubEgress/Ingress`, `rewriteIpv4Addr` | under 0.1 by arithmetic (0.4 MB/s and about 1-2k packets a second per edge process); unknown if its flow upkeep is dear | per packet; edges carry 4 times the data per process of crisp |
| Platform post-quantum checks in log mode, h1 dial progress, silent-route hedges, DoH key exchange, carrier heartbeat evidence and exit timers (connect `platform_auth*.go`, `transport_h1_dial_progress.go`, `net_http_silent_route.go`, `net_http_doh_key_exchange.go`, `ip_remote_multi_client.go`) | the files' function names | unknown | in the nightly; per connection or per window client |
| Log identifier scrubbing (connect 34fbe73e, server scrub.go) | `server.ScrubLogLine`, `connect.ScrubLogIdsFunc` | about 0 | 7 lines and 1.1 kB a second per process (Loki); it runs in the process (no scrubbing parent on the census) |

- **Net.** The named rows give perhaps 1.5-3 of the 5-8 cores; most of the rest is not named.
- **Why FP2 is unlikely to be the main part.** crisp and fireside do more FindProviders2 work per process than the
  edges (5.5 calls and 4.6k candidates a second against 4.6 and 2.75k) and show no step. For FP2 to make 5 cores of
  the edges' step, while crisp and fireside show at most about half a core, each extra candidate check would have to
  cost about 7 times as much on an edge as on crisp. Everything else costs 1.4-3 times as much there, by unit.
- **For the proxy build.** The owner approved fixing the step once a profile names it. The frames are not named yet.
  - a5f5eb63b is worth deploying for its own saving: 0.1-0.4 cores, about 2,500 fewer allocations per FP2 call and
    about 0.6-0.7 MB/s less allocation per process. Expect no more than that.
  - The next step: one edge block and one crisp block, 30 s each with perf_capture.sh, as soon as the validator gate
    opens in a quiet hour. Run `scripts/proxy/sharesB.py <files> --detail` on them. It holds CPUOPT10's rows, the
    candidate frames above (FP2 and payout rule, tunnel NAT, maps.Clone) and the mallocgc callers.
  - Compare an edge profile against crisp's for frames that are larger per window client on the edges.

### 4. What the deployed CPUOPT fixes did

| Finding | Expected | Measured | Verdict |
|---|---|---|---|
| cpu1213: OpenVPN removal reads only its client's views (server 6869491ab, rolled 12-14 17:04-18:42Z) | 45-53 cores at 370 notices/s per process; 55-70 at 12-12 daytime | 56-59 cores at P14's work (408/s); 52-56 at Q14's; 45-47 against Q13. Per process: edges −36 to −45%, cf −65/−66%. T15: 129.9 to 64.8 cores. N: 65.6 cores, against 64.0 in the same clock hour before the bridge (q12n) | **delivered** |
| cpu1213: notice delivery on crisp and fireside | delivery 1.0, no resubscriptions | P14: delivery 0.72 / 0.74, 17.1k resubscriptions an hour per host. S14 and N: delivery 1.000, resubscriptions 0 on every host (per block, N) | **delivered** |
| CPUOPT10 #2 step 1 (CPUOPT7 R2): one notice per removal (server bdc9e561f, 05e2e391f; rolled 12-07) | 1.2-1.3 proxy cores of 1.9 | events read per process 1,190/s (12-03, three key events) to 380/s (D08), 405/s (S14) and 379/s (N), −66 to −68%. No N profile for the path's CPU; at CPUOPT10's 28.6 µs per event it is about 0.54 cores on the edges and 0.2 on cf | delivered by counter; CPU not measured |
| CPUOPT10 #7: IpAssoc keeps pairs and unchanged clusters (connect 06deaf1f, 500b7d3a) | 1.2-2.2 of 3.5 | not measured: no N profile. The 12-13 crisp capture still lists `splitIpAssocCluster` at 1.2% self | not measured |
| CPUOPT10 #14: remembered client-key decodes (server 8a8de765d) | about 0.3 in the proxy | 97.1% hits in N (928 hits, 28 misses a second); 96.8% at S14, 97.6% at D08 | **delivered** by counter |
| CPUOPT10 #18: DoH TLS through the verified-chain cache (connect 0e40d0b2) | 0.6-0.8 | DoH's own counters (connect `GetDohTlsHandshakeStats`) are still not exported by the server. The `[doh]tls` line is the proxy's most frequent log line (about 1.8 a second per process on edge-7 and 1.4 on crisp) | not measured |
| CPUOPT10 #3: X1 Build B, the proxy's part | 0.10 | not measured (no profile) | not measured |
| CPUOPT10 #15: day-bound SQL text once | small in the proxy | not measured (no profile) | not measured |
| cpu1213 #2: payout-group positive cache, 5 min (server c5cc04a75, with S14) | 1-1.5 PostgreSQL cores; −400k buffer hits/s | proxy payout reads 745-791/s (P14, Q14) to 334/s (S14), 336/s (T15), 351/s (y16) and 300/s (N); 50% of read() calls answered fresh in N. The PostgreSQL side is the DB section's | **partly**: reads −55 to −62% |
| CPUOPT10 measure-first: the ~975 platform TLS handshakes a second | count by cause | 820-1,131/s on 12-09 to 12-12 (2.5-2.8 per candidate); 322-352/s since the 12-13 nightly; N 347/s for 346 candidates a second (1.005 per candidate); misses 0.03/s | answered: most likely connect 50c2c35d and b9fa375d (12-11) |

- **Later deploys (S14 to N).**
  - SVC1215 (proxy rolled 12-15 02:47-08:06Z) left the edges where S14 had them per device (−2%), +6% per window
    client. It made crisp and fireside 20-21% cheaper per unit, with their refused admissions down.
  - The 12-15 18:00Z nightly did not change the proxy build: every N process ran SVC1215's.
  - The sessions switch and the checkpoint change act on PostgreSQL; nothing in the proxy's counters moved with them.
- **Owner-approved items, live in N or not:**

  | Item | Merge | Live in N |
  |---|---|---|
  | Payout-rule draw cost | server a5f5eb63b | no |
  | Window-estimate math | connect ded096dc | no: the running connect is e62dff0ee |
  | Own retirements only to connect (CPUOPT10 #2 step 2) | none found | no |
  | Fix the 12-13 step | waits on a profile | no |

  The score export EVALSHA (server e994f6394) is not the proxy's.
- **Against no bridge**, the stage A picture holds in N:
  - The bridge's whole cost is gone; N's 65.6 cores equal q12n's 64.0 on 14% less window-client work and 6% fewer
    devices.
  - What is left is the 12-13 nightly's step on the edges (§ above).
- **GC did not grow with the bridge's tombstones** (`removedClientTimes`, in since c5cc04a75). GC is 5.6% of the edges'
  CPU in N and 5.8% at S14, against 6.0% on the unbridged edges at NB13.
- **The handshake drop.** Proxy platform handshakes per window candidate:

  | 12-09 | 12-10 | 12-11 | 12-12 | Q14 | P14 | S14 | N |
  |---|---|---|---|---|---|---|---|
  | 2.97 | 2.70 | 2.83 | 2.72 | 1.01 | 1.01 | 1.01 | 1.005 |

  The 12-13 nightly brought connect's 12-11 dial changes: 50c2c35d (h3 carriers start from h1's dial progress) and
  b9fa375d (an h1 dial makes one attempt and a spare). Which of the two did most is not separated.

### 5. Opportunities

| # | Item | Cores saved | Effort | Risk | Earlier |
|---|---|---|---|---|---|
| 1 | Name and cut the 12-13 nightly's step on the edges: profile first | up to 5-8 (3 per device); named so far 1.5-3 | S to profile; fix M | low | new; owner approved the fix |
| 2 | Deploy the payout-rule draw fix (server a5f5eb63b, merged) | 0.1-0.4, and about 0.6-0.7 MB/s of allocation per process | S (it ships with the next proxy build) | low | follows cpu1213 #2; owner approved |
| 3 | Fewer FindProviders2 calls per device: hold a thin answer before asking again | 0.3-1 (the FP2 path's growth) | M | medium (fill speed) | new |
| 4 | Read the timing once per window estimate (connect ded096dc, merged), then one estimate per turn | 0.8-0.95 merged part; 1.6-1.9 with one estimate per turn (12-03 sizes) | S (deploy) / M | low / medium | CPUOPT10 #11; owner approved |
| 5 | The proxies' own window-client retirements only to connect | 0.3 (0.6 with a wider rule), and about 12-25k Redis pushes a second | M | low-medium | CPUOPT10 #2 step 2; owner approved |
| 6 | Payout groups: a longer fresh age, or one cache per host | about 0.1-0.3 in the proxy; the PostgreSQL part is the DB section's | S-M | low-medium | follows cpu1213 #2 |
| 7 | Fewer, larger edge processes, judged with the crisp/fireside retirement | 12-03: 1.6-2.4; not re-measured | M | owner | CPUOPT10 proxy 2; owner: not now |
| 8 | Trial: GOMAXPROCS 2 on one edge block | 1-2.5 on 12-03; not re-measured | S | owner | CPUOPT10 proxy 5 |
| 9 | NUMA balancing off on the services edges (host setting) | 0.8 in the proxy on 12-03; not re-measured | S | owner | CPUOPT10 proxy 6; not applied |
| 10 | Small exact changes | 0.3-0.5 | S each | low | CPUOPT10 proxy 8b-8d |

#### 1. The 12-13 nightly's step on the edges (new; the owner approved fixing it)
- **What.** At equal work the edges cost 9-17% more than in the same clock hour on 12-12 (5-8 cores), or 6% more per
  device (3 cores). The step came with the 12-13 nightly (2026.12.12-1123250460), before the bridge. crisp and fireside
  do not show it. The nightly carried 173 connect commits and the payout-diversity rule (server b0cd10950, which also
  sent hosted tunnels through the privacy NAT).
- **Evidence.** "The 12-13 step: frames" above.
  - Measured: the size, and that it is not the Go runtime.
  - Measured: the FP2 calls, candidates, payout reads and allocation per process, and that allocation per FP2 call is
    flat.
  - Inferred: the FindProviders2 path's growth 0.5-1.5 cores, of which the payout prune 0.1-0.4; GC 0.7 (measured);
    window churn 0.4-0.6. The rest, perhaps 2-5 cores, is not named.
- **Expected saving.** Up to the step. The named parts are 1.5-3 cores, most of which item 3 reaches, not a5f5eb63b.
- **Risk.** Depends on the frame. Low for a pure CPU fix with an unchanged-answer test, as a5f5eb63b's seeded 1,800
  request digest does.
- **Effort and next step.**
  1. One edge block and one crisp block, 30 s each with perf_capture.sh, as soon as the validator gate opens in a quiet
     hour.
  2. Run `scripts/proxy/sharesB.py` on both, with `--detail` for the mallocgc callers and the frames under
     FindProviders2.
  3. Rank the frames by their share per window client on the edges against crisp.
  4. The fix for the top frame then gets a deterministic test that fails before it, as the payout prune's
     `TestFindProviders2PayoutRulePruneAllocatesNothingPerCandidate` does.
- **Earlier status.** New.

#### 2. Deploy the payout-rule draw fix (server a5f5eb63b, merged 12-15, not in N's build)
- **What.** The prune at `model/provider_payout_diversity.go:818-833` (515bfba8c) visits every candidate of the pool
  on every draw after the first. For each candidate the rule has not read, it builds `"network:" + NetworkId.String()`
  and a one-element slice. The fix finds the full networks once from the held keys.
  - `maps.Clone(candidates)` at `:794` stays: one copy of the pool per draw.
- **Evidence.** a5f5eb63b's test: 8,200 to 172 allocations a request on a 2,000-exit pool, about half the rule's time.
  In N: 339.5 FP2 calls a second over the proxies, 576-864 candidates checked per call, 300 payout reads a second.
- **Expected saving.** Inferred: the prune's per-candidate part scales with the pool, about a third of the test's.
  - 0.1-0.4 cores over the 70 processes.
  - About 2,500 fewer allocations per FP2 call (11-14k a second per process).
  - About 0.6-0.7 MB/s less allocation per process, about 2%. The pool copy stays.
- **Risk.** Low: the seeded digest of every draw is unchanged.
- **Verify.** After the next proxy roll, at the same clock hour:
  - `go_memstats_mallocs_total` per FP2 call should fall by about 2,500.
  - MB allocated per FP2 call should fall by about 0.13.
  - GC cores should fall a little.
- **Earlier status.** Follows cpu1213 #2; owner approved.

#### 3. Fewer FindProviders2 calls per device (new)
- **What.** Since the 12-13 nightly, a proxy process makes 1.6 times (edges) to 1.3 times (cf) the FP2 calls, with
  more live devices on neither. Each call checks 2-3 times the candidates.
  - Window candidates per device rose only 14%, so many of the extra calls return thin or empty answers.
  - Under cap 1, cpu1213's diversity-cap measure found 19% empty and 37% 0-2-provider answers to hosted location
    requests.
  - The hosted window asks again on its refill timer, the payout rule withholds 39-62 candidates a second per
    process, and the window asks again.
  - The fix is to hold a window's next refill for a while after a short answer. For example, back off by the answer's
    shortfall and keep the hold already used for out-of-balance payers (CPUOPT4 B#1).
- **Evidence.** FP2 calls per 1k live devices: edges 2.87 to 4.60, cf 3.96 to 6.77. Candidates per call 288 / 276 to
  596 / 838. Allocation per process follows the calls (6-7 MB per call).
- **Expected saving.** 0.3-1 core (inferred), plus Redis and PostgreSQL reads on the other side: liveness, exclusions,
  payout groups.
- **Risk.** Medium: a window that waits longer fills slower where supply is thin. Owner call on the hold length.
- **Test.** A window whose answer is short by k does not ask again before the hold. A window whose answer filled asks
  on its normal schedule.
- **Earlier status.** New.

#### 4. Read the timing once per window estimate, one estimate per turn (CPUOPT10 #11)
- **What.** Merged in connect ded096dc (12-15): the estimate reads the receiver timing ring once, not 3 times. It is not
  in the running connect e62dff0ee.
  - At e62dff0ee the send loop asks for the estimate with the same `sendTime` at `transfer.go:10780` and `:10820`
    (and `:10785` with the resend grant).
  - Each estimate (`sendWindowEstimate` `:14013`, `estimateSendWindow` `:14031`) reads the receiver timing (`:14260`,
    `receiverWindowTiming` `:21447`) and the delivered-bytes interval twice (`:14296`, `:14357`).
  - One estimate per turn is not built.
- **Evidence.** 2.9 cores on 12-03 (5.5% of an edge process). The 12-13 captures list
  `RttWindow.receiverWindowEstimate` at 0.66% self on edge-7. No N profile.
- **Expected saving.** As CPUOPT10: 0.8-0.95 for the merged part, 1.6-1.9 with one estimate per turn (medium risk: the
  estimate also teaches state).
- **Verify.** A seeded test that compares every field of `SendWindowEstimate` old against new.
- **Earlier status.** CPUOPT10 #11; merged part owner approved.

#### 5. The proxies' own window-client retirements only to connect (CPUOPT10 #2 step 2; owner approved)
- **What.** Every connect and proxy process subscribes all 16 removal channels (`model/client_removed_notice.go:3-4`,
  `runReader` at `:346`).
  - A proxy acts on a removal only for clients it holds as devices or OpenVPN views
    (`proxy/proxy_client_removed.go:146`, `cancelClientDevices`; `proxy/openvpn_server.go:428`).
  - About half of all removals are window clients that the proxies retire through their local authority
    (`localclient/authority.go:354`). No proxy can hold those. Publish them on a channel family only connect
    subscribes.
- **Evidence.** In N:
  - 379 notices a second, received by every proxy process: 26.5k a second over the 70.
  - Device closes: 2.2 a second per edge host and none on crisp or fireside.
  - Proxy hosts sent 24-27 a second per edge host and 31-33 per crisp or fireside, about 190 of the 379.
- **Expected saving.** About half of 0.7 cores: 0.3 in the proxy (0.6 with the wider rule), and about 12k Redis pushes
  a second (up to 25k).
- **Risk.** Low-medium: the sender must mark only the local authority's retirements.
- **Test.** A window-client retirement reaches connect and no proxy; an api removal of a hosted proxy's client reaches
  both; `client_removed_device_closes` stays the same.
- **Earlier status.** Open.

#### 6. Payout groups: a longer fresh age, or one read per host (follows cpu1213 #2)
- **What.** A draw reads only its exits that this process did not read within `PayoutGroupFreshMaxAge` (5 min;
  `model/provider_payout_diversity.go:619`, the fresh check at `:644-658`). 70 processes each keep their own cache of
  the same exits. Payout coldkeys change about once per settled epoch. A longer fresh age (15-30 min, stale fallback
  unchanged) or one cache per host would cut the reads.
- **Evidence.** 300 reads and 299 fresh answers a second in N, down from 745-791 before the cache.
- **Expected saving.** About 0.1-0.3 proxy cores (pgx and decode), inferred; the PostgreSQL side is the DB section's.
- **Risk.** Low-medium: a payout-wallet change reaches the diversity rule up to the new age later.
- **Test.** An entry older than the age is read again; one inside it is not.

#### 7-9. Owner items: fewer, larger edge processes; GOMAXPROCS 2 trial; NUMA balancing
- **Fewer, larger edge processes.** The owner did not approve fewer or larger processes now. crisp and fireside retire
  about 12-28 (DNS ramp from 12-15). Their work is 45.2k window clients and 16.1k devices in N, which moves to the
  edges.
  - Cost of the move: about 0-5 cores at the edges' marginal cost and up to 19 at their average (stage A fits).
  - The edges cost 3.0 times crisp's per window client; the fixed part per process matters more after the move.
  - Not re-measured: no profile for sysmon and the notice path per process.
- **GOMAXPROCS 2.** Still 4 on every block. Edge scheduling waits are 127 µs mean (N) against 77 on crisp and
  fireside. Not re-measured.
- **NUMA balancing.** Still not applied on the services edges: `kernel.numa_balancing` is set only by
  `playbook-dbs.yml` and `tasks/redis-host-cpu.yml`. Page faults not re-measured.

#### 10. Small exact changes (open)
- Flow reaper visits only due flows (CPUOPT7 P4; 0.2-0.3 on 12-03).
- A stats pass's contract events built together (CPUOPT8 §8.1; 0.1-0.2).
- `localclient.convert` without the JSON round trip (still at `localclient/authority.go:287`; 0.1).
- Export the DoH clients' handshake counters (`connect.GetDohTlsHandshakeStats`) beside the platform chain cache's, so
  CPUOPT10 #18 can be judged by a counter. No CPU saving.

### 6. Checked and not worth it; not checked

- **The log identifier scrubber** (new with the 12-13 nightly). About 7 lines and 1.1 kB a second per proxy process.
  The proxies scrub in their own process: the edge-7 census shows no second process beside them.
- **The privacy NAT per packet.** At 0.4 MB/s per edge process (N) it is about 1-2k packets a second. Even at 1 µs a
  packet that is under 0.1 core over the 50 edge processes. Its flow upkeep was not checked.
- **The OpenVPN tombstones (`removedClientTimes`).** GC share did not move (5.6% in N against 6.0% unbridged at NB13).
  This is memory only. Watch fireside's 0.6 GiB of headroom until it retires.
- **More memory for crisp or fireside.** GC is 0.33-0.36 cores per host.
- **Admissions as a unit.** They swing with refused and abandoned attempts (crisp and fireside 2,280 a second on 12-12,
  1,576 in N).
- **Not checked:**
  - Any profile in N, so there is no share table for N. The approved items' CPU (#7 IpAssoc, #18 DoH, X1 Build B
    proxy part, #15 SQL) could not be judged.
  - The busy hours (17:30-19:30Z) after the fix.
  - Redis's side of the notices.
  - The privacy NAT's flow upkeep.

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## api (25 processes): where the CPU goes after the CPUOPT deploys, and what could still be saved

### 1. The short version

- **The api is back at 12-03's cost for the same work.** In N (12-16 23:20 to 12-17 00:20Z) it used **20.25 cores**
  for 6,592 requests a second: 3.07 thousandths of a core per request/s, against 2.96 on 12-03 and 1.97 right after the
  CPUOPT10 items rolled (12-06). Priced at 12-03's per-route costs, so that the route mix cancels out, N's work cost
  **1.01 times** what it cost on 12-03. On 12-06 it cost 0.65 times. Every steady window since 12-13 sits at 0.91-1.06
  of 12-03 (S14 0.93; today's busy hour, on N's own server code, 0.97). N is inside that band, not a new step.
- **What CPUOPT10 delivered is still there.** Contract-origin deliveries are still gone: 1.5 a second fleet-wide,
  against 42,259 on 12-03. The flat search index still holds: heap 24 GB and memory 45 GB, against 134 and 198 GB. The
  fixed price per process is 0.06 cores in N (0.21 on 12-03).
- **The savings were used up by growth since 12-06** (per request): memory allocation 93 → 173 KB, so GC went from
  0.70 to 1.33 cores; score page decodes 109 → 604 a second (the cache now answers 38% of lookups, 74% on 12-03);
  find-providers2 now holds 93 ms of wall time a call, against 20-24 ms; and edge-3/edge-4 are busier (Go scheduling
  latency 11 µs then, 19 µs now).
- **No recordings were taken in N.** The SN25 validator gate refused at all 15 checks from 23:21 to 00:14Z: the
  validator stayed at epoch 26982 while the chain moved from 26985 to 26986. So this section has no shares by function,
  and the causes above are measured as counters, not as CPU.
- **GOGC=400 never shipped.** The owner approved it on 12-07, for after the flat index. All 25 processes still run at
  GOGC 100. It is the largest sure saving: **0.9-1.1 cores** in N and 1.3-1.5 at the busy hour, for about 2 GB more
  memory a process.
- **Sessions cost about 0.1 cores** (137 mints, 116 checks and 14 frees a second, plus 233 revocation-record writes
  a second; 0.2 s/s of storage time). The cost per request did not step when they were switched on.
- **Best next steps:** GOGC in the api's code (0.9-1.1, S). Deploy the approved payout-rule draw fix, which is merged
  but not in the api's build (0.1-0.3, S). Fewer api processes (owner, 0.5-1.5). A bigger score page cache, after one
  check (0.2-0.7). One recording of find-providers2, whose select and hard-exclusion stages are the largest unsized
  item.

**Words.** As in CPUOPT10. *mc/rps*: thousandths of a core per request a second, all routes. *Work index*: cores
divided by the work at 12-03 prices. That work is each route's requests times its CPU per request in CPUOPT10's route
table: control 1.42 ms, /hello 0.13, /key 1.45, its history 2.54, auth-client 1.85, remove-client 1.04,
find-providers2 12.9, the three egress-probe routes 1.0 each, network-create 17.5. Every request adds 0.21 ms of HTTP
work. The index is shown relative to C10p (1.00 = 12-03's efficiency at today's mix). *Fixed price*: the intercept of
a fit of each process's cores against its requests a second. *Score page*: one encoded page of provider scores that the
taskworker exports and the api decodes for find-providers2.

### 2. How it was measured

- **Windows (Z)** and the api build in each (Mimir `urnetwork_build_info`, process start times):

| Window | Hours | api build | Steady? |
|---|---|---|---|
| C10a, C10p | 12-03 19:15-20:00, 20:00-21:00 | 2026.12.3 (CPUOPT10's) | yes |
| D06 | 12-06 23:00-24:00 | 2026.12.6 (the CPUOPT10 items, rolled 19:16-20:33Z) | yes, after the api's roll |
| D08 | 12-08 23:00-24:00 | 2026.12.8, rolled 23:38-23:39Z inside the window | no |
| Q12 | 12-12 23:00-24:00 | 2026.12.12 | yes |
| B13a, B13b | 12-13 17:30-19:30 | 12-13 build | yes (B13a: DB saturation hour) |
| Q13 | 12-13 23:00-24:00 | rolling 20:52-23:58Z | no |
| Q14 | 12-14 02:50-03:50 | 12-13 build, edges busy with the OpenVPN scan | yes |
| P14 | 12-14 15:50-16:50 | SVC1214 api rolled inside | no |
| S14 | 12-14 22:05-23:05 | SVC1214 (server 0f391bc78) | yes |
| Q15, M15 | 12-15 02:50-03:50, 14:50-15:50 | SVC1215 (server 515bfba8c), sessions on | yes |
| Y15 | 12-15 23:20 - 12-16 00:20 (N's clock hour a day before) | the 12-15 nightly's api, **rolled 23:35-23:43Z inside** | no |
| B16 | 12-16 18:30-19:30 (today's busy hour) | 2026.12.16-outerwerld+1126341820 (server a62a68d0c), 3.2 h+ old | yes |
| **N** | **12-16 23:20 - 12-17 00:20** | **2026.12.16-outerwerld+1126560550** (server a62a68d0c, sn source at the runtime-508 line), 25 processes started 21:54-22:01Z, 78 min+ old at N's start | yes |

  N's server code is the 12-15 morning tree (merge 394dcbc3c) plus the Solana reference fix; B16 runs the same server
  commit with the older sn source. Between the SVC1215 api (Q15, M15) and N, nothing changed on a busy route except a
  child check on GET /key/{id}/history (87 a second); the rest is payments, SN25 settlement, bringyourctl and Grafana
  code.
- **Reads:** 130 Mimir instant queries in all for this group (stage A 99, N 31: `b2_nreads.py` at 00:25-00:26Z and
  `b2x_sched.py`), at each window's end over its length and aggregated in the query. No Loki, no census, no SQL. Cores
  come from the study's fleet tables where present. For Q15, M15, Y15, B16 and N they are the sum of
  `process_cpu_seconds_total` per process.
- **Profiles: none.** `perf_capture.sh` was to record edge-4 g2, edge-3 g3, edge-7 g3 and edge-0 g4 (30 s each).
  edge-4 was under 0.80 (0.75 in N), so the edge-1 fallback was not needed. A retry loop (`scripts/api/b0_loop.sh`)
  ran the validator gate every 3.7 minutes from 23:21 to 00:14Z. It said BUSY all 15 times (intent 26982, epoch
  26985, then 26986), so no capture ran. The gate was never bypassed. Host busy in N: edge-0 0.46, edge-1 0.62, edge-3
  0.65, edge-4 0.75, edge-7 0.59.

### 3. Where the CPU goes now

#### Cores and cost per unit of work

| Window | api cores | requests/s | mc/rps | work index (C10p = 1) | marginal mc/rps | fixed price per process | GC cores (share) | GC cycles/s | heap | memory (RSS) |
|---|---|---|---|---|---|---|---|---|---|---|
| C10p | 19.33 | 6,517 | 2.97 | **1.00** | 2.16 | 0.21 | 1.66 (8.6%) | 0.25 | 134 GB | 198 GB |
| D06 | 11.66 | 5,926 | **1.97** | **0.65** | 1.62 | 0.08 | 0.70 (6.0%) | 0.95 | 21.5 GB | 40 GB |
| Q12 | 16.66 | 7,003 | 2.38 | 0.76 | 2.02 | 0.10 | 0.80 (4.8%) | 0.82 | 28.9 GB | 54 GB |
| B13a / B13b (busy) | 25.30 / 25.69 | 9,039 / 8,623 | 2.80 / 2.98 | 0.92 / 0.97 | - / 2.73 | - / 0.09 | 2.00 / 2.17 | 1.67 / 1.78 | 28.8 GB | 53 GB |
| Q14 | 23.30 | 7,247 | 3.22 | 1.06 | 2.80 | 0.12 | 1.62 (7.0%) | 1.73 | 25.9 GB | 47 GB |
| S14 | 21.13 | 7,713 | 2.74 | 0.93 | 2.28 | 0.14 | 1.34 (6.3%) | 1.61 | 26.9 GB | 50 GB |
| Q15 | 20.60 | 7,356 | 2.80 | 0.92 | 2.72 | 0.02 | 1.34 (6.5%) | 1.77 | 24.3 GB | 44 GB |
| M15 | 22.65 | 8,200 | 2.76 | 0.91 | 2.44 | 0.11 | 1.63 (7.2%) | 1.91 | 25.9 GB | 47 GB |
| B16 (busy) | 23.44 | 8,232 | 2.85 | 0.97 | 2.70 | 0.05 | 1.86 (7.9%) | 2.25 | 25.2 GB | 46 GB |
| **N** | **20.25** | **6,592** | **3.07** | **1.01** | 2.85 | 0.06 | **1.33 (6.6%)** | 1.82 | 24.3 GB | 45 GB |

- The per-process fits have R² 0.97-0.99 in every window (N 0.984).
- **N against S14 and the same clock hour:** mc/rps rose 12% (2.74 → 3.07), but requests fell 15% while the heavy
  routes fell less (/connect/control -15%, /hello -16%, contract creates -10%, find-providers2 -4%, auth-client -3%).
  With the mix taken out, N is 8% above S14 (1.01 against 0.93), inside the 0.91-1.06 spread of the steady windows
  since 12-13. The same clock hour a day before (Y15) holds a roll (0.96, not steady). At 23Z, D06 was 0.65 and Q12
  0.76. B16 runs N's server code at the busy hour and sits at 0.97.
- **Per host in N:** edge-3 and edge-4 carry 4,506 of 6,592 requests/s (68%) and 13.6 of 20.3 cores. edge-4's
  processes cost 3.14 mc/rps (2.57 in S14, at the same host busy 0.74-0.75), edge-3's 2.87, edge-7's 3.10, edge-0's
  2.87 and edge-1's 3.71. Go scheduling latency for the api: edge-4 23 µs (20 in S14), edge-1 20, edge-3 18, edge-0
  and edge-7 13.
- **Not CPU, flagged for the DB section:** in N the api waited **24 s a second** for PostgreSQL pool connections (338
  empty-pool acquires a second), the most of any window: S14 2.3, M15 19.7, B16 5.3. /connect/control's wall time
  went to 61 ms (40 in S14). Waiting costs the api little CPU, but it is why every DB-backed route is slower in N.

#### What grew since D06 (per request, from counters)

| | C10p | D06 | S14 | M15 | B16 | N |
|---|---|---|---|---|---|---|
| allocation, KB per request | 111 | 93 | 147 | 155 | 177 | **173** |
| mallocs per request | 804 | 581 | 859 | 902 | 969 | 965 |
| GC, mc/rps | 0.25 | 0.12 | 0.17 | 0.20 | 0.23 | 0.20 |
| score page decodes/s (= evictions) | 202 | 109 | 551 | 718 | 973 | 604 |
| score page held, KB; cache hit rate | 164; 74% | 133; 71% | 244; 48% | 245; 45% | 260; - | 249; **38%** |
| find-providers2 calls/s; wall ms each | 81; 24 | 56; 20 | 101; 84 | 125; 78 | 126; 81 | 97; **93** |
| … its `select` stage; `hard_exclusions` stage, s/s | 0.2; 0.8 | 0.1; 0.4 | 4.2; 2.2 | 3.6; 3.2 | - | 4.0; 2.9 |
| GET /key/{id}/s; with an ML-DSA key | 237; 0 | 188; 0 | 387; 92 | 493; 121 | 491; - | 299; 70 |
| GET /network/proxies/s; wall ms | 9; 18 | 12; 19 | 37; 63 | 40; 70 | 36; 68 | 34; 78 |
| Go scheduling latency, mean | 10.9 µs | 10.9 µs | 17.4 µs | 20.0 µs | 20.6 µs | 18.9 µs |

- Since 12-13 the round trips per request have stayed flat: Redis gets 2.35 per request in N (2.2-2.4 before),
  PostgreSQL acquires 1.83 (1.8-1.95). Contract creates are 1,347 a second, 40% of control requests, as on 12-03.
- Allocation per request rose again between M15 (155 KB, SVC1215) and B16/N (173-177 KB, server a62a68d0c), with no
  busy-route code change between them. For B16 about 9 KB of the 22 KB is more score page decodes; for N only 1 KB.
  The rest is not attributed: that needs a recording.

#### Shares (no recordings in N)
Without a recording, only the lines that counters can price are given. They are beside CPUOPT10's shares of 18.5
cores:

| Where the CPU goes | 12-03 (CPUOPT10, profiles) | N (20.25 cores, from counters) |
|---|---|---|
| GC (Mimir) | 8.9%, 1.65 | **6.6%, 1.33** (dedicated 0.43, idle-time 0.88, assist 0.01, pauses 0.007) |
| contract-origin messages | 6.7%, 1.24 | about 0 (1.5 deliveries a second fleet-wide) |
| score page decodes | about 0.5%, 0.10 | about 2%, **0.42** (604/s at about 0.69 ms), plus 13% of allocation |
| sessions (new) | - | about 0.5%, **0.1** (below) |
| client-key record checks | 4.5%, 0.83 | 237 decodes a second instead of all lookups: about 0.15-0.3 (inferred) |
| find-providers2 | 5.6%, 1.03 (12.9 ms CPU a call) | 97 calls/s; 93 ms of wall a call; CPU not measured |
| `/connect/control` | 25.3%, 4.67 (3,291/s) | 3,394/s, 1,347 creates/s: about 4.8 at 12-03's price; not measured |
| scheduler, sysmon, HTTP, interrupts, page faults, Redis, PostgreSQL, JWT, JSON | 14.6, 7.2, 7.0, 11.1, 5.1, 15.0, 9.6, 4.3, 3.8% | not measured |

**Sessions, the separate line.** Sessions have been on since 00:25Z 12-15. In N the api ran 136.7 session mints a
second (auth-client is 155 a second), 115.9 marker checks, 13.8 frees, 0.4 unavailable mints and checks, and 233 revocation-record
writes (139 projection, 94 client). Their storage time is 0.2 s a second in all. The credential record checks (1,880 a
second, 1,576 of them on control requests) date from 10-27, not from sessions. At CPUOPT10's Redis client cost (about
0.18 ms of CPU per round trip, 2.76 cores for about 15,000 a second), about 500 extra round trips a second cost about
**0.1 cores (0.05-0.2)**. The work index did not move at the switch (S14 0.93, Q15 0.92, M15 0.91). Every
session-tagged request reads Redis twice, for the marker (`session/session_state.go:55`, `CheckSession`) and for the
revocation record (`session/revocation_check.go`). Merging the two reads is not worth a key move (section 6).

### 4. What the deployed CPUOPT fixes did

| Finding | Expected (api) | Measured | Verdict |
|---|---|---|---|
| X1 Build B, origin notices only to waiting pairs (CPUOPT10 #3; CPUOPT3 C#4, CPUOPT4 C#6, CPUOPT7 X1) | 1.1-1.2 cores (CPUOPT10), 1.16-1.95 (ORIGIN-DELIVERY) | `received` 42,259/s fleet (1,690 a process) at C10p → 1.9/s D06 → **1.5/s N**; `unmatched` 42,251/s → 0. The 6.7% share is gone | **delivered** |
| Flat search index (CPUOPT10 #5; CPUOPT3 C#10, CPUOPT6 C#8, CPUOPT7 A2) | api GC 0.9-1.1 + search 0.5-0.8; 150-190 GB with mcp | heap 134 → 24.3 GB, objects 830M → 94M, RSS 198 → 45 GB (N); GC 1.66 → 0.70 at D06, fixed price 0.21 → 0.08. GC is back to 1.33 in N from allocation, not heap | **delivered** (GC regrown, below) |
| GOGC=400 after the flat index (owner go 12-07; CPUOPT2 §3.8a, CPUOPT4 C#7) | was 0.4-1 | `go_gc_gogc_percent` 100 on all 25 in N | **not shipped** (item 1) |
| Client-key records remembered (CPUOPT10 #14; CPUOPT7 A1) | 0.6-1.0 fleet, 0.4-0.6 api | hits 70% in N (559 of 796 lookups/s); the cache sits at its 32 MiB bound (8.1k entries a process) and evicts 234/s | **partly**: 70% of the decodes are gone; CPU not measured (item 6) |
| Day-bound SQL without a replacer (CPUOPT10 #15) | 0.26 api | in the code at the pin (`model/contract_id_bound.go`); not separable without a recording | **not measured** |
| /hello peer id derived once (CPUOPT10 #16a) | 0.15 | /hello wall 0.2 ms (12-03) → 0.1 ms since D06, at 2,039/s: the whole route holds at most 0.2 s of wall a second (CPU was 0.24 cores on 12-03) | **delivered** (wall bound) |
| Lag guest gate without a claims decode (CPUOPT10 #16b; CPUOPT4 C#5, CPUOPT6 C#5) | 0.2-0.25 | in the code; not separable without a recording | **not measured** |
| Payout-group cache (cpu1213 #2) | DB 1-1.5; api reads skipped | api payout-group reads 232/s, all read (Q14) → 110 read + 85 fresh (N): **44% skipped**, as in S14 and M15. Per process (25 caches), 5-minute age | **partly** (DB part in the DB section) |
| Lists read only listed clients; no parallel workers (cpu1213 #3, #4) | DB 1-2 | GET /network/proxies 185 ms (Q14) → 63-70 (S14-M15) → 78 ms in N (with N's pool waits) | **delivered** on wall time; CPU in the DB section |
| Route counters bound once (CPUOPT10 #16c) | 0.15-0.2 | reverted after a benchmark (0.2 µs a request) | declined, as recorded |

**Earlier items, already in C10's build, seen in N:** the verified-JWT cache answers 66.5% of lookups (1,449 of
2,180 a second; 66% on 12-03), and is full at 65,536 entries a process. Most misses now verify HS512 (460 a second;
ES384 147, ES256 105, RS512 20). Control refusal replays run at 205 a second (166 inactive destination, 38 missing
companion origin). They were 148 on 12-03, and the stuck-provider recycle keeps them flat. The typed score pages
(CPUOPT6 C#3) and page reads that copy only kept records (CPUOPT7 §4.4) are in, but the decode count grew (item 4).
EVALSHA (CPUOPT6 E#5), encodeUuid without fmt and R5's appearance deletes are not separable from counters.

**Since S14 (SVC1215, SVC1216, the nightly, sessions, the hotfixes):**
- **Sessions:** about 0.1 cores (section 3); no step in the work index.
- **Idempotency keys and the pepper fix:** 1.2 keyed requests a second. Nothing to see.
- **PQ:** sign-in tokens are HS512, GET /key answers with an ML-DSA-87 key run at 70 a second (92-121 before), and
  key-history attestations are signed per answer. Not separable without a recording.
- **find-providers2 rules** (modern-only, payout diversity, thin answers): 97 calls a second, 93 ms of wall each
  (12-06: 56 a second, 20 ms). `select` takes 4.0 s/s over 204 stage entries a second (2.1 a call, about 41 ms a call
  of wall), `hard_exclusions` 2.9 s/s over 298 entries (3.1 a call), load 1.5 s/s. Its CPU is not measured.
- **SVC1216, the nightly and the hotfixes (server a62a68d0c):** no busy-route change. The work index went from
  0.91-0.93 (S14, Q15, M15) to 0.97 (B16) and 1.01 (N), and allocation per request from 147-155 KB to 173-177 KB.
  Neither has an identified cause; both are within the window spread for cores, and both need a recording.
- **Approved since stage A, merged, not live in N:** the payout rule's draw cost (server a5f5eb63b, 12-15 15:56Z) is
  not in the api's pin a62a68d0c, so N does not show it (item 2). The score export EVALSHA (e994f6394) belongs to the
  taskworker. The other approved items (connect's low-risk set, removal notices to the holding process,
  stream-permission re-reads, warp polling, the proxy items, window-estimate math) are not api code. Fewer or larger
  **connect** processes was not approved; fewer **api** processes (item 3) is a separate, still-open owner item. One
  shared exchange link per pair is by design and not an api item.

### 5. Opportunities

| # | Item | Cores saved (N; busy hour) | Effort | Risk |
|---|---|---|---|---|
| 1 | GOGC=400 in the api's code (owner go 12-07, never shipped) | **0.9-1.1; 1.3-1.5** | S | low; about +2 GB a process |
| 2 | Deploy the payout rule's draw fix (approved, merged a5f5eb63b, not in the api) | 0.1-0.3; 0.15-0.4 (inferred) | S (a deploy) | low; same picks (seeded digest) |
| 3 | Fewer api processes, 25 → 15 (**owner**) | 0.5-1.5 | S | owner's choice |
| 4 | A bigger score page cache (64 → 256 MiB a process), after one check | 0.2-0.4; 0.4-0.7 (if capacity misses) | S | low; +4.8 GB |
| 5 | find-providers2's `select` and `hard_exclusions` stages | unsized: 1-2 if a third to a half of `select` is CPU (inferred) | M | medium (answers) |
| 6 | A bigger client-key record cache (32 → 128 MiB) | 0.1-0.2 (more in proxy, taskworker) | S | low |
| 7 | NUMA balancing off on one services edge (**owner**, host setting) | 0.3-0.5 in the api (12-03 shares) | S trial | owner |
| 8 | Payout groups kept longer (5 → 30-60 min) | api about 0.05; the DB side is the DB section's | S | low-medium |

#### 1. GOGC=400 in the api's code
- **What.** The api runs at GOGC 100. Each process has a live heap of about 0.7 GB and a GC target of 1.36 GB.
  Set the target to 400 when the api starts (`api/run.go:111`, `Run`, before the router is built), in code with a test
  (no hidden settings). Optionally add a memory limit of a few GiB a process as a backstop.
- **Evidence (N).** GC is 1.33 cores (6.6%): 1.82 cycles a second fleet-wide at 0.73 core-seconds each, two thirds of
  it idle-time marking (0.88) and dedicated workers 0.43. The cycles come from allocation (1.14 GB/s, 173 KB a
  request), not from the heap, which is a fifth of 12-03's. At the busy hour (B16) GC is 1.86 cores at 2.25 cycles a
  second.
- **Expected saving.** Mark work per cycle stays (same live heap); cycles fall about 4 times. That takes GC 1.33 →
  about 0.35 (**0.9-1.1 cores**), and 1.86 → 0.47 at the busy hour (1.3-1.5). Memory: `next_gc` sums to 34 GB (2 times
  the live heap) and would sum to about 85 GB (5 times). That is +35-50 GB fleet-wide, about 2 GB a process; the flat
  index freed about 150 GB. GOGC=200 is the half step: about 0.65 cores for +17 GB.
- **Risk.** Low. No behaviour change; pauses are 0.007 cores.
- **Effort** S. **Verify:** a test that fails today, in which the api's start leaves `debug.SetGCPercent` reading 400.
  Then compare `go_cpu_classes_gc_total_cpu_seconds_total` and `process_resident_memory_bytes` per block for a day.
  **Earlier status:** CPUOPT2 §3.8a / CPUOPT4 C#7. Owner go 12-07, not applied.

#### 2. Deploy the payout rule's draw fix
- **What.** Server a5f5eb63b (approved, merged 12-15) changes `findProviders2PayoutRule.draw`'s prune. It no longer
  builds a "network:" key string for every unread candidate of every prune
  (`model/provider_payout_diversity.go:786` at the api's pin). The api's build predates it.
- **Evidence.** The commit measured a 2,000-exit pool with three draws: 8,200 allocations and 1.09 MB a request
  before, 172 and 698 KB after. The api runs find-providers2 97 times a second (126 at the busy hour), with 2.1
  `select` entries a call. At the commit's numbers that is about 780,000 fewer allocations a second (12% of the api's
  6.4 million) and 38 MB/s less allocation.
- **Expected saving.** 0.1-0.3 cores (inferred: the allocations, their GC share and the key encoding). The api's pool
  sizes are not measured.
- **Risk.** Low: a seeded 1,800-request digest shows the same picks. **Effort** S: ship it with the next api build
  (it is already in server main). **Verify:** mallocs per find-providers2 call (`go_memstats_mallocs_total` against the
  route's requests) on the new build against N.

#### 3. Fewer api processes (owner)
- The fixed price per process is 0.06 cores in N. Since 12-06 the fits give 0.02-0.14 (0.21 on 12-03). Ten fewer
  processes would save **0.5-1.5 cores** and about 1.8 GB of memory each. The 13 processes under 150 requests a second
  cost 3.46 mc/rps in N, the 12 busier ones 2.96. **Earlier status:** CPUOPT3 C#12 / CPUOPT10 api 2, open, owner. The
  owner's "not now" on fewer connect processes does not cover this item.

#### 4. A bigger score page cache, after one check
- **What.** `clientScorePageCacheMaxBytes` is 64 MiB a process (`model/network_client_score_page_cache.go:32`). The
  cache is keyed by page checksum. It holds 269 pages a process of 249 KB (12-03: 409 of 164 KB) and answers 38% of
  lookups (48% in S14, 74% on 12-03). Every miss decodes a page and evicts one: 604 a second in N, 973 at the busy
  hour.
- **Evidence.** At CPUOPT10's 0.46 ms per 165 KB page, a decode now takes about 0.69 ms: **0.42 cores** in N and
  0.70 at the busy hour, plus 150-253 MB/s of allocation (13-17% of the api's, so part of GC).
- **The check first.** A changed page has a new checksum, so the counters cannot tell capacity misses from pages that
  the export rewrote. A bigger cache removes only capacity misses. Compare the export's
  `urnetwork_client_score_page_encodes_total` against N's decodes: if most decodes follow re-encodes (about 25 per
  changed page), the cache size is not the lever; the export's page churn is (the taskworker section). The hit rate
  fell with capacity in pages (74% at 409 pages a process, 48% at 275, 38% at 269), which points at capacity, but not
  only at capacity.
- **Expected saving.** 0.2-0.4 cores in N and 0.4-0.7 at the busy hour, if misses halve or better (inferred). Memory
  +192 MiB a process, 4.8 GB fleet-wide.
- **Risk** low (same pages, same answers). **Effort** S. **Verify:** a cache test that holds 300 pages of 250 KB
  without an eviction (fails at 64 MiB), then decodes a second and the hit rate. **Earlier status:** CPUOPT8 §8.3, open.

#### 5. find-providers2's select and hard-exclusion stages (size it first)
- **What and evidence.** Calls rose from 56 to 97-126 a second, and each holds 93 ms of wall time (20 on 12-06):
  `select` 4.0 s/s (the payout rule's draws, `model/network_client_location_model.go:7828-7876`; each draw clones its
  candidate pool, `model/provider_payout_diversity.go:795`) and `hard_exclusions` 2.9 s/s (exclusion and quality
  reads, `model/network_client_location_model.go:7360-7400`). CPUOPT10 had the whole route at 1.03 cores, 12.9 ms of
  CPU a call. At that CPU per call it would be 1.25 cores now. If a third to a half of `select` is CPU, it is about
  2-3 cores.
- **Next step.** One 30-second recording on edge-3 or edge-4 at a validator-idle time, which N did not have
  (`scripts/api/b3_shares.sh` holds the patterns). Then decide between a smaller draw pool, no clone per draw, and
  batched exclusion reads. Item 2 removes part of `select`'s allocations first. **Earlier status:** new since 12-09.
  The local copy of the hard exclusions (CPUOPT6 E small, open; CPUOPT10: 0.16 cores) belongs here.

#### 6. A bigger client-key record cache
- 32 MiB a process (`model/st_client_key_record_cache.go:49`), 8.1k entries, full. Hits are 70% and it evicts 234 a
  second, its miss rate. 128 MiB would likely lift hits past 85-90% (inferred): about 120-160 fewer decodes a second at
  0.5-1 ms each, **0.1-0.2 cores** in the api, with the same cache in proxy and taskworker. S, low. **Verify:** the hit
  rate and the `client_key` share in a recording.

#### 7. NUMA balancing off on one services edge (owner, host setting)
- On 12-03 page faults were 5.1% of the api, 83% of them NUMA hinting. At today's 20 cores that is about 0.85 cores of
  hinting faults. Turning it off might save half: **0.3-0.5** in the api, more across connect and proxy (their
  sections). Not re-measured in N (no recording). **Earlier status:** CPUOPT10 proxy 6 / api 7, owner.

#### 8. Payout groups kept longer
- `PayoutGroupFreshMaxAge` is 5 minutes, per process (`model/egress_index.go:450`); 44% of the api's reads are
  skipped. Coldkeys change once per settled epoch (cpu1213). 30-60 minutes would skip most of the remaining 110 reads a
  second. The saving is in PostgreSQL and PgBouncer (the DB section's); in the api it is about 0.05 cores.

**Still open, not re-sized in N:** CreateContract's 4-6 pool acquisitions before its transaction (CPUOPT3 C#11,
0.3-0.4 inferred then; acquires are 1.83 a request now, as before). The JWT claims cache keeping ended entries
(CPUOPT6 B#6b; memory only).

### 6. Checked and not worth it; not checked

- **Contract-origin messages:** 1.5 a second fleet-wide. Nothing left to take.
- **Idempotency and the pepper fix:** about 1 keyed request a second.
- **Merging the two Redis reads per session-tagged request** (marker and revocation record, different keys): about
  116 marker checks a second now, and about 2,000 at full adoption (0.05-0.1 cores). Merging them means moving keys.
  Not now.
- **JWT:** the verified-claims cache answers 66.5%; most misses verify HS512, which costs little.
- **GOMAXPROCS 8 → 4:** CPUOPT10 put it at 0-0.4 cores; not re-measured.
- **D08, P14, Q13 and Y15** hold api rolls. They are not used for costs.
- **Not checked:** everything that needs a recording (the shares by function; what grew allocation per request
  between M15 and N; find-providers2's CPU; the day-bound SQL, lag guest gate and ML-DSA costs; page faults). Also
  not checked: heap profiles (no profile port) and per-route CPU (Mimir has wall time only).

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## taskworker, mcp and gossip: where the CPU goes now

### 1. The short version

- **The ten taskworkers use 11.8 cores in N** (12-16 23:20Z to 12-17 00:20Z), 12.2 in the same clock hour a day
  before and 12.05 over the 24 h to 00:20Z. On 12-03 they used 10.7. The probes are about 8.0 of the 11.8: 62 attempts
  a second at 126-129 ms of CPU each.
- **The probes cost more per attempt because they now work, not because a path got dearer.** On 12-03 (CPUOPT10's
  baseline) the probes were inside the DoH outage of 12-02: their resolver sent no server name, so 87% of attempts
  failed early at DNS and an attempt cost about 99 ms. The fix rolled with the 12-06 19:01Z taskworker. Since then
  70% of attempts complete their measured loads (13% on 12-03), and a completed attempt costs 165-178 ms against 72 ms
  for a failed one (per-process fits). On 11-14, before the outage, an attempt cost 155-180 ms. Stage A's "12-07 rise"
  is this change; it is not a regression.
- **gossip grew the most: 3.64 cores in N and 6.43 in the same hour a day before**, against 0.36-0.48 from 12-03 to
  12-12 (daily mean 1.95 on 12-16). In N most of it is one burst after 00:00Z: about 2.0 cores from 23:20Z to 23:45Z,
  7.3 at 00:05Z, 2.9 at 00:20Z. Peers stayed at 3,900-4,100. CPU follows goroutine wake-ups (0.67 ms each, R² 0.97);
  wake-ups per peer were 1.38 a second in N, 0.17-0.28 from 12-03 to 12-08.
- **A third of gossip's CPU is garbage collection spread over 72-96 processors.** GC took 1.10 of 3.64 cores in N
  (1.72 of 6.43 a day before), 1.07 of it in mark workers. Each GC cycle costs gossip about 4 times what it costs a
  taskworker per heap object; the taskworker runs with 4 processors and mcp with 8, gossip with the whole host.
  **A processor cap for gossip is the cheapest cut here: about 0.6-1.1 cores in N's hour, S effort.**
- **mcp is done: 0.050 cores for 25 processes** (0.0017-0.0024 each), GC 0.004, 4.6 GB in all.
- **Delivered:** the score export's encode-once (#19: encoding 0.79 → 0.23 s/s), the flat search index (mcp
  0.48 → 0.05 cores and 97 → 4.6 GB), the unique-exit split, the DoH chain cache (64 lookups a second, 0 misses).
  **Partly:** remembered client-key records answer 54% of the taskworker's lookups. **Not seen at the task level:**
  the balance check's horizon (#13); the statement cost is in the DB section.
- **The approved score-export EVALSHA (server e994f6394) is not in N's taskworker build.** The export still sends
  35.9k scripts a second as text, 59% of the 61.0k EVAL a second that Redis receives.
- **No profiles in N.** The SN25 validator gate answered BUSY at every try, 23:21Z to 00:17Z (16 tries; the validator,
  redeployed at 22:29Z, stayed at intent 26982 while the chain moved from epoch 26985 to 26986). It was never bypassed.
  The shares below are CPUOPT10's and Go's own CPU classes from Mimir.

**Words.** As in CPUOPT10. *Attempt*: one probe of one provider: open a tunnel through the provider, load the
measured URLs, close. *Scored success / error*: the attempt's measured load passed or failed. *Wake-up*: a sleeping
goroutine made ready to run (`go_sched_latencies_seconds_count`). *Mark workers*: the GC's helpers that scan memory;
*dedicated* ones take a quarter of the processors during a cycle, *idle* ones run on processors that have nothing else
to do. *Processors* = GOMAXPROCS.

### 2. How it was measured

- **Stage A** (history; 12-15 16:43-16:56Z): 62 Mimir reads and one Loki read through `mq.py`. Windows C10 (12-03
  20:00-21:00Z), D06, D08, Q12, B13 (18:30-19:30Z), Q13, Q14, P14, S14, R15 (12-15 11:30Z), R16 (12-15 15:40Z); 6-h
  per-process fits on 12-03, 12-06, 12-08, 12-14 and 12-15; 24-h task views to 12-12, 12-14 and 12-15.
- **Stage B**: N = 12-16 23:20Z to 12-17 00:20Z, closed normally. 22 Mimir reads and one Loki read from 00:27Z,
  instant at 00:20Z over 60 min, plus:
  - Y16, the same clock hour a day before (12-15 23:20Z to 12-16 00:20Z), the matching comparison for gossip and the
    taskworker;
  - per-process fits over N and over 20:20-00:20Z (n4), with attempts, and with scored successes and errors
    separately, also refitted on 12-03 15-21Z, 12-06 19:30Z-12-07 01:30Z (e06) and 12-08 18-24Z;
  - probe outcomes, failure steps, blackhole checks and passes in N, Y16, C10, D06, D08, Q13, S14 and R16 (by offset);
  - Go's CPU classes (user, GC mark idle / dedicated / assist, pause, scavenge) in N, Y16, S14, D06 and C10;
  - gossip per process at 5-min steps, every 2 h over 12-16, and a 24-h task view to 00:20Z.
- **Builds in N.** taskworker 2026.12.16-outerwerld+1126344680 (10 processes, rolled 19:53-20:08Z; server a6d10e40e:
  SVC1216's taskworker code plus the 12-15 session-cleanup commits and the 12-16 Solana Pay hotfix, nothing on the
  paths in this section). mcp +1124872480 (25) and gossip +1124881300 (5), both SVC1215 (server 515bfba8c, connect
  e62dff0e), 42 h old. Code lines below are at those pins.
- **Profiles: none.** perf_capture.sh refused at the validator gate every 3-4 minutes from 23:21Z to 00:17Z
  (`out/twmg/gate_tries_N.txt`). I took no taskworker, gossip or mcp recording, ran nothing on a host and made no
  selection read.
- **Units.** taskworker: attempts per second, scored successes and errors, score-export phase seconds, debit commits.
  gossip: peers and wake-ups. mcp: processes and calls. Cores per process mean little for the taskworker: a process
  carries 0.68-1.87 cores in N in proportion to the probes it holds (33-130 in flight).
- **Caveat.** `process_network_*_bytes_total` of these services is the host's network, not the process's (mcp
  "receives" 7.2 GB/s): I use none of it.

### 3. Where the CPU goes now

| Window | taskworker cores | attempts/s | scored successes/s | GC | debit commits/s | encode s/s | mcp | gossip | gossip peers | gossip wake-ups/s |
|---|---|---|---|---|---|---|---|---|---|---|
| C10 12-03 20Z | 10.67 | 63.8 | 8.5 (13%) | 0.83 | 494 | 0.79 | 0.505 | 0.48 | 2,581 | 713 |
| D06 12-06 23Z | 10.44 | 62.4 | 32.0 (51%) | 0.70 | 471 | 0.12 | 0.043 | 0.36 | 2,550 | 421 |
| D08 12-08 23Z | 11.56 | 53.8 | 31.8 (59%) | 0.87 | 557 | 0.20 | 0.043 | 0.38 | 2,707 | 477 |
| Q12 12-12 23Z | 13.14 | 104.7 (36.6 quick tunnel failures) | – | 1.01 | 603 | 0.23 | 0.047 | 0.48 | 3,088 | – |
| B13 12-13 18:30Z | 14.08 | 65.4 | – | 1.08 | 435 | 0.25 | 0.053 | 0.88 | 3,503 | – |
| Q13 12-13 23Z | 13.76 | 69.1 | 47.2 (69%) | 1.00 | 531 | 0.21 | 0.050 | 0.70 | 3,447 | 1,014 |
| S14 12-14 22:05Z | 12.79 | 71.8 | 42.1 (59%) | 0.92 | 497 | 0.24 | 0.046 | 1.04 | 4,127 | 1,570 |
| R16 12-15 15:40Z | 11.90 | 59.5 | 43.8 (74%) | 0.82 | 523 | 0.25 | 0.048 | 1.50 | 4,199 | 2,226 |
| Y16 12-15 23:20Z | 12.24 | 62.3 | 41.0 (66%) | 0.90 | 516 | 0.23 | 0.048 | **6.43** | 4,003 | 9,827 |
| **N 12-16 23:20Z** | **11.84** | **62.1** | **43.3 (70%)** | **0.88** | **480** | **0.23** | **0.050** | **3.64** | **3,971** | **5,484** |

24-h means: taskworker 12.2 (12-12), 13.1 (to 12-14 14:50Z), 12.1 (to 12-15 14:45Z), 12.05 (to 12-17 00:20Z). gossip
0.74, 0.91, 2.28, 1.95. mcp 0.05 throughout.

#### taskworker (11.8 cores, 10 processes)

| Part (N; fit over 20:20-00:20Z and over N, R² 0.94-0.96) | Cores | On 12-03 (CPUOPT10) |
|---|---|---|
| probes: 0.126-0.129 cores per attempt a second × 62.1 (their GC and scheduling included) | **≈7.8-8.0** | about 6 (58/s × 99 ms) |
| score export (5.4 cores per encode-second × 0.233) | ≈1.25 | ≈1.1 |
| debit flush, about 1 ms a commit × 480 | ≈0.5 | 0.65-0.75 |
| the rest: 0.21-0.29 a process (scheduler, sysmon, the other ~120 tasks, claims, metrics push) | ≈2.1-2.9 | scheduler 1.2 + sysmon 0.6 + claims 0.33 + … |

- **What an attempt costs, by outcome** (per-process fits, cores per attempt a second, with the export's encoding):

  | Period | Build | Successes | Per attempt | Per scored success | Per scored error |
  |---|---|---|---|---|---|
  | 12-03 15-21Z | before the DoH fix | 14% | 0.099 | 0.103 | 0.099 |
  | 12-06 19:30Z-12-07 01:30Z | +1117745860 (the DoH name fix) | 61% | 0.133 | 0.178 | 0.072 |
  | 12-08 18-24Z | +1118209610 | 59% | 0.124 | 0.164 | 0.072 |
  | 12-16 20:20Z-12-17 00:20Z | +1126344680 | 69% | 0.129 | 0.133 * | 0.122 * |

  \* In n4 the success share hardly moves between processes, so the split is not separable there (the totals are).
  - At 12-06/12-08 prices, N's 43.3 successes and 18.7 errors a second cost 8.7 cores, close to the 8.0 measured.
    At 12-03 prices they would cost 6.3. The difference is the work: failures at the DNS step fell from 28.2 a second
    (D06; most of 55 failures on 12-03) to 11.3 in N. A completed measurement takes 3.0 s of wall time (2.7 at D06, 1.9
    at C10) and loads every leg the URL declares (HTTPS, HTTP/3, IPv6); HTTP/3-step failures rose from 0.65 to 5.0 a
    second, so more of those legs now run.
  - The DoH outage began on 12-02 (URL pass ~47% → 22-25%), the fix landed in server 3a9a2d452 / 259ebcd4c (12-05,
    "the tunnel resolver sends every DoH server a name") and rolled 12-06 19:01Z. CPUOPT10's 99 ms is therefore a
    low point, not a baseline; 11-14's 155-180 ms (CPUOPT10) is the comparison with working probes.
  - Blackhole checks: none in any window (the counter has no series). Extender probe passes 0.003 a second.
- **Go's CPU classes in N** (Mimir): GC 0.88 (mark dedicated 0.48, idle 0.34, assist 0.06; 0.61 cycles a second);
  scavenging 0.02. Processors: 4 a process. The share of GC (7.4%) is as on 12-03 (7.9%).
- **Other units, C10 → N:**
  - PostgreSQL checkouts 6,194 → 6,887 a second (+11%); waiting for a connection 13.1 → 13.2 s a second.
  - Redis gets 4,232 → 4,653 a second.
  - Goroutine wake-ups 19.7k → 22.7k a second; goroutines 59.5k → 61.0k.
  - Heap objects 75.5M → 77.4M; RSS 25.0 GB for the ten.
- **Tasks by wall time** (24 h to 00:20Z; busy s a second, mostly waiting):

  | Task | Busy s/s | Runs a day | Mean | Notes |
  |---|---|---|---|---|
  | ProviderEgressProbe | 7.80 | 1,212 | 556 s | 7.8-8.5 in every window since 12-03 |
  | FlushTransferDebits | 7.03 | 633,737 | 0.96 s | 6.2 in N |
  | RemoveProberShardGenerations | 0.88 | 324 | 235 s | |
  | CloseExpiredContracts | 0.87 | 10,381 | 7.3 s | |
  | UpdateClientScores | 0.71 | 744 | 82 s | |
  | UpdateClientLocations | 0.60 | 5,684 | 9.1 s | |
  | RemoveContractsPastHorizon | 0.55 | 152 | 314 s | 0.30 on 12-15 |
  | RemoveExpiredCloseEvidence | 0.52 | 91 | 488 s | |
  | RemoveRetiredHostedNetworkClients | 0.46 | 340 | 118 s | |
  | ExtenderProbe | 0.34 | 158 | 187 s | |
  | ReconcileNetEscrow | 0.26 | 19 | 1,160 s | 62 runs, 0.68 s/s on 12-15; none ended in N |

  Total busy time 21.4 s a second in N (19.9-28.7 in every window).
- **Settlement, payouts and chain tasks** (StSyncChain 0.10, CryptoPaymentScan 0.17, PaymentReconcile 0.06, GammaBiller
  0.08 s a second of wall time) are waiting, not computing, as on 12-03.

#### gossip (3.64 cores in N, 5 processes)

- **All five move together** (0.66-0.79 cores each in N; 702-831 peers each; GC 0.13-0.34 each).
- **N is one burst.** Fleet cores at 5-min steps: 2.2, 1.8, 2.0, 2.1, 2.0 (23:20-23:40Z), 2.7, 2.8, 3.3 (23:45-23:55Z),
  **5.1, 7.3, 5.8, 5.9** (00:00-00:15Z), 2.9 (00:20Z). Wake-ups follow (2,800-3,450 a second before 23:45Z, 11,100 at
  00:05Z), and GC (0.36-0.46, then 2.7). Peers stay at 3,900-4,115 (one step lacks a process). The same clock hour a
  day before was 6.43 cores.
  The burst starts with the UTC day and with an SN25 epoch boundary (about 00:01Z both days; an epoch is 72 min, so
  its boundaries recur at the same clock times each day). Which of the two drives it, the hub's counters cannot say.
- **Over 12-16** (1-h rates every 2 h): 1.8 (02:20Z), 1.3, 1.8, 2.0, 1.2, 1.7, 1.9, 1.8, 2.0 (18:20Z), 1.8, 1.1
  (22:20Z). So the floor is now about 1.1-2.0 cores at about 4,000 peers, with bursts to 5-7 (12-15 08:00Z 5.0;
  12-16 00:00Z and 12-17 00:00Z).
- **Cost per wake-up is unchanged** (0.67 ms, R² 0.966 over 65 process-steps in N; 0.6-0.85 from 12-03 on). What grew
  is wake-ups per peer: 0.17-0.28 a second (12-03 to 12-08), 0.38 (S14), 0.7-0.85 (N before the burst), 2.8 (00:05Z).
  Cost against peers² was 5.0-6.1 × 10⁻⁸ from D06 to S14; in N it is 1.2 × 10⁻⁷ before the burst and 2.3 × 10⁻⁷ over
  the hour (Y16 4.0 × 10⁻⁷).
- **Go's CPU classes in N:** user 2.96, GC 1.10 (mark idle 0.64, dedicated 0.43, assist 0.01, pause 0.02). In Y16 user
  5.63, GC 1.72. On 12-06 (D06) user 0.26 and GC 0.023. GC cycles went from 0.05-0.11 a second (12-03, 12-06) to 0.86
  (N) and 2.44 (Y16): the hub allocates 8-45 times as fast.
- **GC per cycle is dear because of the processors.** 1.24 CPU seconds a cycle for about 1.5M heap objects a process,
  0.81 s per million objects, against the taskworker's 0.19 (1.44 s a cycle, 7.7M objects, 4 processors). gossip runs
  with 72 or 96 processors (384 over the five); a quarter of them become dedicated mark workers every cycle and the
  idle ones run idle mark workers.
- **The hub's own publishing is not the cause** (stage A: 31-33k records a day, flat), and it registers no counter of
  received messages or accepted connections (547 metric names; none for traffic). Loki holds no gossip lines at the
  level read. Memory: 7.7M heap objects, 3.4 GB RSS in all; watermark 1,024 a process, not reached.

#### mcp (0.050 cores, 25 processes)

- 0.0017-0.0024 cores a process; GC 0.004 (0.21 collections a second fleet-wide, the forced one every two minutes); 5.3M
  heap objects and 4.6 GB in all; 8 processors each; 0.076 calls a second.

#### Shares (no recordings in N)

| taskworker part | CPUOPT10 recordings (12-03) | N, from Mimir |
|---|---|---|
| probes | 35-40% of six recordings; about 6 of 10.3 cores by fit | ≈66% by fit (7.8-8.0 of 11.8) |
| score export | 0-38% by window; ≈1.1 cores | ≈1.25 cores by fit; encode 0.23 s/s |
| debit flush | 11.0% | ≈0.5 cores by fit (4%) |
| GC | 7.9% | 7.4% (0.88) |
| scheduler; sysmon; PostgreSQL client; Redis client | 11.7%; 5.5%; 18.8%; 7.4% | not measured |

| gossip part | CPUOPT10 (one recording, 0.45 cores) | N, from Mimir (3.64 cores) |
|---|---|---|
| scheduler, sysmon, sleeps of an idle process | 37% | not measured |
| GC | about 5% (0.027 cores) | 30% (1.10) |
| handshakes; stream handling each way | 10%; 10% each | not measured |

### 4. What the deployed CPUOPT fixes did

| Finding | Expected | Measured | Verdict |
|---|---|---|---|
| CPUOPT10 #5 (CPUOPT3 C#10, CPUOPT6 C#8): search index as flat blocks; mcp part | mcp 0.35-0.4 cores; memory | At the 12-06 nightly mcp went 0.48 → 0.043 cores, GC 0.40 → 0.004, heap objects 401M → 4.7M, RSS 97.4 → 4.0 GB. N: 0.050 cores, GC 0.004, 5.3M objects, 4.6 GB. | **delivered**, more than expected (0.45 cores, 93 GB) |
| same, taskworker part | GC 0.05-0.1 | Heap objects 204M → 50M and RSS 58 → 20 GB at the same roll (the restart counts too); N 77M, 25 GB. GC share 7.9% → 7.4%. | memory **delivered**; CPU not separable |
| CPUOPT10 #19: score encoded once per target visit | 0.5-0.7 | Encode phase 0.79 s/s (C10) → 0.12-0.25 from D06; 0.233 in N (36 MB/s; 600 typed encodes a second). Export wall time unchanged (9.3 s/s in N). | **delivered** (0.55-0.67) |
| CPUOPT10 #16 api 8d (CPUOPT3 C#7, CPUOPT4 C#9): task-name pattern compiled once | 0.05 | No recording in N or since 12-03. | not measured (no profile) |
| CPUOPT10 #18 / CPUOPT6 C#4: DoH dials through the verified-chain cache | taskworker 0.2-0.25 (re-sized) | Chain-cache lookups 64 a second, 0.004 misses (200-270 a second until 12-12; the fall came with a 12-13 change). Per-attempt CPU rose at the same roll, but by the work the DoH name fix restored (section 3), not by verification. | **delivered** as far as counters show; CPU share unmeasured |
| CPUOPT10 #14 / CPUOPT6 small: client-key records remembered | 0.13 of taskworker | Lookups 129 a second in N, hits 54% (52-71% since D06). | **partly** (about 0.07) |
| CPUOPT10 #15: day-bound SQL text without a replacer | taskworker 0.09 | No recording. | not measured (no profile) |
| CPUOPT10 #13: balance check tests only recent balances | 0.7-0.9 PostgreSQL backends | Partial passes test balances ended since 12-14 01:12Z (stage A, Loki). The task: 19 runs in the 24 h to 00:20Z at 1,160 s each, 0.26 s/s (12-15: 62-95 runs, 764-998 s, 0.63-1.0 s/s); no run ended in N. The page statement's cost per call is the DB group's answer (sections/db.md). | **not seen at the task level**; statement cost: see sections/db.md |
| CPUOPT6 C#9 + unique-exit split (12-04/12-05) | sweep 0.2-0.35 | SweepProxyExits 0.67 s/s (C10) → 0.07 (24 h to N); RetryHeldProxyExits 0.5-1.0 → 0.02. | **delivered** (wall -85-95%; CPU inferred -0.2-0.3) |
| Reaper daily rescan (0f391bc78, 12-14) | not a CPU item | 129.2M contracts scanned and 788.8M rows deleted in the 24 h to N (135.3M and 823M on 12-15); RemoveContractsPastHorizon 0.55 s/s wall (0.30 on 12-15). | cost is in PostgreSQL (DB section) |
| S1 DETACH CONCURRENTLY (a5efdfdf9) | stalls, not taskworker CPU | Not among the taskworker's tasks by wall time. | DB section |
| Score export typed pages (CPUOPT6 C#3) | – | 600 typed encodes a second, gob 0, fallback 0 | holds |
| Score export EVALSHA (server e994f6394, merged 12-15, owner approved) | 0.1-0.2, mostly Redis | Not in N's build (a6d10e40e does not contain it): Redis EVAL 61.0k a second in N; the export's cache writes 35.9k. | **not live** |
| Later deploys S14 → N (SVC1215/1216, the session cleanup, the Solana hotfix) | none for these services | taskworker per attempt 0.131 (12-14 16-22Z fit) → 0.126-0.129; mcp 0.046 → 0.050; gossip changed by traffic, not by build (1124881300 since 12-14). | no change |

Shortfalls, as far as the evidence goes: the client-key records miss on 46% of lookups (stage A: keys of probe-derived
clients seen once); the balance check still pages every non-current balance (the horizon trims the expensive test,
not the paging), see the DB section.

### 5. Opportunities

Owner decisions since stage A that touch this section: the score export's EVALSHA was approved and merged (server
e994f6394) and is not in N's build; the shared exchange link per connect pair is rejected by design (not this section);
the other approved items are connect, proxy and warp items. Nothing below needs a decision already refused.

| # | Item | Cores saved | Sure? | Effort, risk |
|---|---|---|---|---|
| 1 | gossip: a processor cap (8, as mcp) | 0.6-1.1 in N's hour; 0.3-0.6 on the daily mean | inferred from Go's CPU classes | S, low; service setting |
| 2 | gossip: name what wakes it per peer (the 00:00Z burst, the rise since 12-14) | 1-5 at peaks, about 1-1.5 on the daily mean | cost measured, cause unknown | M; needs a burst profile and counters |
| 3 | probes: share per-tunnel setup within a pass | 1-3 | inferred; profile first | M, medium |
| 4 | score export: scripts by digest (deploy e994f6394) | 0.1-0.2, mostly Redis | inferred from counters | S, low (merged) |
| 5 | score export: fewer Lua calls | up to about 1 Redis core | inferred | M, medium (needs a design) |
| 6 | taskworker: a higher GC target (GOGC 200) | 0.3-0.45 | inferred | S, low; memory +about 2 GB a process |
| 7 | debit flush names its shard (CPUOPT7 D3) | taskworker ≈0.1; PostgreSQL part in the DB section | inferred | S-M, low |

#### 1. gossip: a processor cap (CPUOPT10's "fewer processors might save 0.03", now larger)

- **What.** gossip runs with GOMAXPROCS equal to the host (72 or 96). Give its block the same per-block core limit the
  others already run with (mcp 8, taskworker 4), which sets GOMAXPROCS; or set it in `gossip/run.go` (`Run`, :178).
- **Evidence.** GC 1.10 of 3.64 cores in N (1.72 of 6.43 in Y16), 1.07 of it mark workers (idle 0.64, dedicated
  0.43). Per cycle 1.24 CPU seconds for about 1.5M objects a process: 4.3 times the taskworker's cost per object at 4
  processors. CPUOPT10's recording had `stealWork` at 7% of an idle gossip at 0.45 cores.
- **Expected saving.** If a cycle cost what it costs the taskworker per object, GC would be about 0.25 cores in N, a
  saving of about 0.85; with the scheduler's spinning, 0.6-1.1 in N's hour, about 0.9-1.4 in Y16's, 0.3-0.6 on the
  daily mean (gossip averaged 1.95). Inferred: no recording.
- **Risk and correctness.** Low: the busiest 5-min step in N was 1.5 cores a process (7.3 over five), well under 8.
  Same code, same messages; only how many threads run Go code at once.
- **Effort** S. **Verify** go_cpu_classes_gc_mark_{idle,dedicated} and process CPU per GC cycle on one block for a day
  against the other four; a midnight burst on both sides.
- **Earlier status** CPUOPT10 gossip ("fewer processors might save 0.03").

#### 2. gossip: what wakes it per peer (new)

- **What.** The operator's hub (`gossip/run.go` `newNode` :152, connect `gossip/node.go` at e62dff0e: gossipsub with
  library default mesh parameters, `StrictSign`, flood publish, no peer exchange) now uses 10-18 times the CPU of 12-06
  at 1.6 times the peers.
- **Evidence.**
  - Cores follow wake-ups at a fixed 0.67 ms each; wake-ups per peer rose from 0.17-0.28 a second (12-03 to 12-08) to
    0.7-0.85 (N's quiet part) and 2.8 (00:05Z).
  - Allocation rose with it (GC cycles 0.05-0.11 → 0.86-2.44 a second); the hub's own publishes did not.
  - Two kinds of excess: a floor of 1.1-2.0 cores since 12-15 (0.36-0.48 to 12-12), and bursts of 5-7 cores (12-15
    08:00Z; 00:00-00:15Z on 12-16 and 12-17). The first rise came on the evening of 12-14 on the old gossip build.
  - The hub cannot say which: no counters of messages received by topic and kind, accepted connections, or rejects.
- **Expected saving.** Back at 12-08's 0.2-0.3 wake-ups a peer, the hub would use about 0.6-0.8 cores at 4,000 peers:
  1-1.5 cores less on the daily mean and 3-6 less in a burst hour. Unknown until the cause is named (members publishing or re-subscribing more, reconnect churn, larger
  messages).
- **Next step.** Counters on the hub (accepted and closed connections; pubsub messages received, validated, rejected
  and forwarded by topic; bytes); a 30-s recording during the 00:00Z burst once the validator gate allows. Test: a
  fixture with N members that publish at a fixed rate, asserting messages handled per member a second.
- **Risk** depends on the cause. **Effort** M.

#### 3. The probes: share per-tunnel setup within a pass (CPUOPT4 C#8 idea, re-sized)

- **What.** Every attempt opens its own tunnel (`qualityprobe/providertunnel/tunnel.go:636` `Open`, unchanged at
  a6d10e40e): its own control-plane client strategy (:675), its own multi-client generator and derived network client
  (auth and remove-client calls to the api), its own platform transport and its own gVisor TUN with a DoH cache (:737;
  the comment there keeps the TUN and DNS cache per probe on purpose). Share within one pass what carries no probe
  identity: the control-plane strategy and its keep-alive connections to the api, and TLS session resumption to the api
  and the platform.
- **Evidence.** About 8.0 of 11.8 cores. A failed attempt (mostly the tunnel and the failing load) costs about 72 ms, a
  completed one 165-178 ms: so the open-and-close part is at most about 70 ms of every attempt, about 4.5 cores at 62
  attempts a second.
- **Expected saving.** 1-3 cores if a third to two-thirds of the open-and-close is shared setup. Inferred; a profile
  must split an attempt into setup, URL loads, DoH, the post-quantum session and teardown first.
- **Risk and correctness.** The per-tunnel strategy is deliberate (a probe's identity and residency are its own;
  `ReuseFixedDestinationIdentities=false`). Sharing must keep each probe's own derived client and its retirement.
- **Effort** M. **Verify** a benchmark of one tunnel open-to-close; then ms per scored error from the per-process fit
  on one block before and after.
- **Earlier status** CPUOPT4 C#8 (superseded by CPUOPT6 C#4, which fixed only the x509 part). The "12-07 rise" stage A
  proposed to undo is the restored measurement, not a regression: nothing to undo.

#### 4. Score export: scripts by digest (approved; merged in server e994f6394, not deployed)

- **What.** Each export write is a pipelined `EVAL` with the script text (`model/network_client_location_model.go:707`,
  the 330-byte `clientScoreExportSetScript`; the modern publication's begin, set and commit,
  `model/network_client_score_modern_publication.go:64-102`, about 1 KB each). The merge sends them as EVALSHA with
  the text only after NOSCRIPT.
- **Evidence (N).** Export cache writes 35.9k a second; Redis EVAL 61.0k a second at 41 µs each (2.48 s a second),
  EVALSHA 57.3k at 57 µs; the export is 59% of the EVALs. Text sent: about 12-36 MB a second. Redis's own time by
  script is in the DB section (sections/db.md).
- **Expected saving.** 0.1-0.2 cores, mostly Redis's hash and parse of each body and network input.
- **Next step.** Deploy with the next taskworker; verify Redis EVAL falls by about 36k a second and
  `urnetwork_redis_script_text_fallbacks_total` for the four export scripts stays near 0.

#### 5. Score export: fewer Lua calls (new; needs a design)

- **What.** The export's 30-50k script calls a second guard against a value that expired in the queue. Plain value
  writes far from their deadline could be a plain `SET … PXAT`, if nothing can then overwrite a newer value.
- **Evidence.** EVAL averages 41 µs of Redis time, SET 9.3 µs (N). 35.9k calls a second × about 30 µs ≈ 1 Redis core.
- **Expected saving.** Up to about 1 Redis core; inferred (Redis time is not split by script).
- **Risk** medium: the guard exists for correctness. **Effort** M.

#### 6. taskworker: a higher GC target (new, small)

- **What.** GOGC is 100 in the taskworker (no memory limit). Each process holds about 7.7M heap objects and 2.5 GB.
  GOGC 200 (in code, as the default for the taskworker) halves GC cycles.
- **Evidence.** GC 0.88 cores in N (0.61 cycles a second; mark dedicated 0.48, idle 0.34), proportional to cycles.
- **Expected saving.** 0.3-0.45 cores; memory about +2 GB a process (20 GB over ten). Inferred.
- **Risk** low (memory only; hosts have room). **Effort** S. **Verify** GC cores and RSS on one block for a day.

#### 7. Debit flush: name the shard (CPUOPT7 D3, open)

- About 1 ms of taskworker CPU a commit at 435-603 commits a second (≈0.5 cores; 480 in N,
  `model/subscription_transfer_debit.go:255`). The saving is mostly in PostgreSQL: see the DB section.

**Still open, sized elsewhere:** CPUOPT6 D#9 (health-window aggregate once per export), D#10 (fewer claim probes),
D#11 (operator-block award) and CPUOPT3 D#10 (provider-census inputs) are PostgreSQL items (DB section); CPUOPT6 E#6
(publish full-rewrite sets only on change) is about 0.02; CPUOPT8 §8.2 (bake `typed_score_pages` into the code
default) is tidiness, not CPU.

### 6. Checked and not worth it; not checked

- **mcp.** 0.050 cores for 25 processes; merging them would save about 0.04.
- **Blackhole probes** run nowhere (no series in any window); extender probe passes 0.003 a second.
- **gossip's connection watermark** (1,024 a process; 702-831 peers): the manager does not trim; not the cause.
- **Taskworker series** (about 100k) and the metrics push: cheap.
- **The busy hour.** The taskworker is flat through the day (attempts 54-72 a second in every window but Q12's quick
  tunnel failures; B13 14.1 cores
  is mostly the debit flush's 8.4 s/s and 156 ms an attempt). gossip's bursts are not tied to the busy hour (17:20-18:20Z
  on 12-16: 2.0 cores; bursts at 08:00Z and 00:00Z).
- **Not checked:** any recording (validator gate, all of N); shares of the scheduler, sysmon, PostgreSQL and Redis
  clients; the task-name pattern (#16 8d) and day-bound SQL (#15) in the CPU; what the gossip burst carries; the DB side
  of the balance check, the reaper and the debit flush (DB section).

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## Small services and the hosts' own work (lb units, monitoring, config-updater, web, app, kernel)

### 1. The short version

- **The hosts' own work is the same size as before.** On the five services edges and the two proxy hosts, busy time
  minus every Go service (the "residual") was 13.45 cores in N's first half hour (23:20-23:50Z). That matches the
  24 hours before it (median 13.5), the same clock hour a day before (13.0) and S14 (13.0). It was 11.7-11.8 on 12-03.
  Over the whole of N it was 16.0, because a dashboard audit started at 23:45Z (next bullet).
- **Monitoring reads are the one thing that moved this group's numbers in N.** Seven agents audited 37 Grafana
  dashboards from 23:45Z. The seven Grafana hosts' residual rose from 13.5 to 17.9 cores (23:50-00:00Z) and 22.5
  (00:10-00:20Z). That is about +5 cores for half an hour, or +2.5 on N's hourly average. edge-5's MinIO went from 0.31
  cores (55 requests a second) to 3.8 cores (1,290 a second). The 12-14 health round did the same on a smaller scale.
- **Mimir is now the largest program outside the Go services.** The censuses put it at 0.9-3.3 cores per edge
  (1.1-2.1 on average over three rounds) and 0.26-0.41 per proxy host: 8.0 cores on the seven hosts. CPUOPT10 had 0.84
  on edge-4; edge-4 is now 1.28-1.56. The whole Grafana bundle (Mimir, the Go front, Grafana, Loki) is about 10 cores.
  Per host, Mimir follows the samples pushed into that host (about 0.13 cores per thousand a second, near zero at none),
  not the alert rules, which every host evaluates alike. Mimir's own metrics are not in Mimir.
- **The warp unit poll fix is built but not on the hosts.** Every warp unit runs `sudo docker ps` every 5 s, as root.
  The owner approved the fix on 12-15. It is merged as warp 321f971 (12-15 21:14Z), with root-cause tests. It reaches
  the hosts only through xops run-edges (warpctl install, then unit restarts). That has not happened, so N shows no
  saving. Its size: up to about 2.6 cores on the seven hosts (CPUOPT10's 12-03 recording, scaled by units). N's
  residual leaves less room than that on the edges unless Mimir's hourly average is below its census mean. **No
  whole-host recording could split it:** all 28 tries of perf_host.sh stopped at the validator gate.
- **Per unit of work, nothing moved.** Softirq costs 6.5-6.8 µs per physical packet on edge-0, 3, 4 and 7, and 9.0 on
  edge-1 (CPUOPT10: 6.3-6.8 and 8.5-8.9). System time is 10.0-10.8 cores per million packets a second (edge-1 13.9).
  The proxy hosts cost 6.7 µs and 4.1 cores. All of this matches C10 through S14 and the day before.
- **Logging, docker and the lb units are small now.** On each edge: journald, rsyslog and fluent-bit 0.05-0.11 cores;
  dockerd and its shims 0.06-0.12; the 23-37 warpctl unit processes with CPU 0.02-0.04 together. No nginx runs on any of the
  seven hosts, so lb_alt holds. web, app, ur.io and config-updater are below the census floor (about 0.002 cores).
- **Host settings, all owner items, sized at N's busy (inferred from CPUOPT10's shares):** NUMA balancing on the
  services edges 2.8-3.0 cores; the idle-balancing trial about 4.4 (half of 8.8); the proxy hosts' NIC power state
  about 1.0-1.3. Already declined: conntrack/NAT 9.6, AppArmor 3.4.

### 2. How it was measured

- **Stage A, history only.** Mimir instant reads at each window's end over the window's length, through mq.py (tag
  small, 63 reads). The code at its pins, read with `git show`:
  - warp 10500528e492: the Grafana bundle and warpctl. The lines cited are the same at warp main 11c5d1f.
  - warp 321f971: the merged unit poll fix.
  - config-updater: warp 594f1fd9723b. web: 4d33b87c.
  - xops 2f9fb74, playbooks only: no vault file and no services.yml.
- **Stage B, inside N (12-16 23:20Z to 12-17 00:20Z).** The lead's guard saw no Go-service process start inside N.
  - **census.sh** (20 s, by process name, as `by`, no root) ran on edge-0, 1, 3, 4, 7, crisp and fireside in three
    rounds: 23:21:24-48Z, 23:53:08-32Z and 00:05:08-31Z. Each round ran on all seven hosts at once.
    - Host busy in the censuses: edges 38.5-58.8 cores, proxy hosts 5.4-6.3.
    - Round 1 came before the dashboard audit. Rounds 2 and 3 fell inside it, but not at its peaks (MinIO was at
      0.55-0.67 cores then).
  - **No whole-host recording.** perf_host.sh on edge-0 and fireside was tried every 4 minutes from 23:21:54Z to
    00:16:00Z: 14 tries per host. Every try stopped at the validator-idle gate. The validator's intent stayed at epoch
    26982 while the chain went from 26985 to 26986. The gate was never bypassed.
    - So the split of `sudo` and `docker` and the kernel's shares in this section are inferred from CPUOPT10's 12-03
      recording of edge-4. They are not measured in N.
  - **Mimir from 00:29Z (tag small):**
    - N, and the same clock hour a day before (y15: 12-15 23:20Z to 12-16 00:20Z): cores, packets, conntrack, CPU
      modes and stats pushes.
    - MinIO's CPU and requests over N at 2-minute steps.
    - The seven hosts' residual at 10-minute steps over the 24 hours to 00:20Z.
    - 38 reads (101 for this group in all).
- **Builds in N** (the study's version list):
  - api 2026.12.16 (+1126560550, since 22:15Z) and taskworker 2026.12.16 (+1126344680).
  - proxy, mcp and gossip 2026.12.14.
  - connect mixed: g2-g4 on SVC1214, beta and g1 on SVC1215.
  - lb unchanged. The Grafana bundle reports no version to Mimir.
  - edge-8 appears in Mimir for the first time (72 CPUs, idle, no units).
- **Residual ("other")** is a host's busy cores (every CPU mode but idle and iowait) minus the
  `process_cpu_seconds_total` of every Go service on that host. It holds:
  - the Grafana bundle;
  - the lb units (warpctl);
  - web, app, ur.io and config-updater;
  - dockerd and containerd, journald, rsyslog and fluent-bit;
  - the processes the warp units start, and kernel threads;
  - softirq that runs on an otherwise idle CPU.

  Softirq that runs inside a service's own system calls is charged to that service.
- **Units.**
  - Hosts: physical NIC packets a second (rx+tx on en*/eth*), NIC Gbps, and conntrack entries.
  - Monitoring: samples pushed a second (pushes a second times the largest push, before replication 3), from the
    Grafana front's `urnetwork_stats_push_*`.
- **What Mimir cannot see.** fluent-bit exports only cpu, meminfo, diskstats, filesystem, uname, loadavg, netdev and a
  textfile directory. That leaves out:
  - per-process CPU for anything but the Go services;
  - /proc/vmstat (NUMA hint faults), schedstat (idle balancing) and softnet;
  - Mimir, Loki and Grafana themselves.

  For those, the censuses are the only source.
- **Limits of the census.**
  - It counts only processes alive at both ends of its 20 s, at 10 ms resolution.
  - Its busy and Go-service totals are 20 s samples. On the edges they disagree with Mimir's hour by 1-3 cores, more
    than the residual itself.
  - So I use the census for the named programs and Mimir for the residual's total.

### 3. Where the CPU goes now

**Residual by host and window (cores):**

| Window | edge-0 | edge-1 | edge-3 | edge-4 | edge-7 | crisp | fireside | 7 hosts | share of their busy |
|---|---|---|---|---|---|---|---|---|---|
| C10 before (12-03 16:00-18:40Z) | 2.18 | 1.55 | 1.63 | 1.91 | 1.47 | 1.57 | 1.54 | 11.8 | 5.0% |
| C10 profiles (20:00-21:00Z) | 2.54 | 1.52 | 1.55 | 1.59 | 1.50 | 1.45 | 1.58 | 11.7 | 5.2% |
| D06 | 2.63 | 1.53 | 1.49 | 1.37 | 1.68 | 1.54 | 1.57 | 11.8 | 5.4% |
| D08 | 2.68 | 1.73 | 1.96 | 1.94 | 2.12 | 1.76 | 1.72 | 13.9 | 6.2% |
| Q12 | 2.85 | 1.72 | 1.80 | 2.71 | 1.89 | 1.66 | 1.62 | 14.3 | 6.2% |
| Q13 | 2.67 | 1.85 | 2.09 | 2.01 | 1.81 | 1.54 | 1.53 | 13.5 | 4.7% |
| B13 (two hours) | 2.18-2.66 | 1.86-1.97 | 2.53-2.54 | 2.90-2.97 | 2.06-2.35 | 1.56-1.62 | 1.56-1.61 | 14.7-15.6 | 4.7-5.1% |
| Q14 | 2.24 | 1.77 | 2.06 | 2.24 | 1.97 | 1.54 | 1.54 | 13.4 | 4.3% |
| P14 | 2.45 | 1.71 | 2.32 | 2.77 | 1.74 | 1.56 | 1.60 | 14.2 | 4.4% |
| S14 | 2.73 | 1.59 | 1.64 | 2.20 | 1.66 | 1.57 | 1.58 | 13.0 | 5.3% |
| y15 (12-15 23:20Z to 12-16 00:20Z) | 2.64 | 1.86 | 1.88 | 2.21 | 1.65 | 1.41 | 1.38 | 13.0 | 5.2% |
| N, first half hour (23:20-23:50Z) | 2.63 | 1.79 | 1.78 | 2.20 | 2.10 | 1.51 | 1.43 | 13.45 | about 5.5% |
| **N, whole hour** | **3.02** | **2.17** | **2.13** | **2.84** | **2.63** | **1.60** | **1.58** | **16.0** | **6.6%** |

- **Before the audit, N is the steady state.** Over the 24 hours before N the seven hosts' residual (10-minute
  points) ran 12.5-14.4 (p10-p90), median 13.5, and never above 15.3. N's first half hour, 13.45, sits at that median.
  The last half hour averaged 18.5, peaking at 22.5 (00:10-00:20Z). It rose on all seven hosts at once.
- **Fit.** Over the 70 edge host-windows, residual = 1.20 + 0.95 × (million physical packets a second), R² 0.16.
  - With that slope, the fixed part per host is 1.0-1.2 cores on edge-1, 3, 4 and 7 and 1.8 on edge-0.
  - edge-0 is the operators' Grafana front and an RPC relay.
  - About 1 core per million packets a second fits the idle-CPU softirq part.
- **The proxy hosts' residual is flat:** 1.38-1.76 cores in every window, while their proxies ran 4.0 to 15.7 cores.
  - In the censuses, named programs come to 0.44-0.60 per proxy host. That is Mimir 0.26-0.41 plus 0.15 for
    everything else.
  - The other 0.8-1.1 is not in any process. That fits the single-queue NIC's softirq, which lands on CPU 10 while
    it is otherwise idle (softirq is 1.0-1.1 cores on each host).

**What the censuses show (three 20 s rounds in N; cores, mean and range over the rounds):**

| Host | Mimir | Grafana front | Grafana (with its plugin) | Loki | dockerd and shims | journald, rsyslog, fluent-bit | warpctl units (processes with CPU) | kernel threads | residual, N first half hour (Mimir) |
|---|---|---|---|---|---|---|---|---|---|
| edge-0 | 1.22 (0.91-1.69) | 0.26 | 0.08 | 0.06 | 0.10 | 0.08 | 0.03 (32-37) | 0.02 | 2.63 |
| edge-1 | 1.44 (1.25-1.58) | 0.25 | 0.08 | 0.08 | 0.10 | 0.09 | 0.04 (34-37) | 0.03 | 1.79 |
| edge-3 | 1.14 (0.90-1.36) | 0.22 | 0.08 | 0.05 | 0.10 | 0.09 | 0.02 (23-32) | 0.02 | 1.78 |
| edge-4 | 1.39 (1.28-1.56) | 0.22 | 0.08 | 0.05 | 0.09 | 0.08 | 0.03 (32-35) | 0.03 | 2.20 |
| edge-7 | 2.14 (1.45-3.28) | 0.22 | 0.14 | 0.05 | 0.08 | 0.09 | 0.02 (29-34) | 0.03 | 2.10 |
| crisp | 0.30 (0.27-0.33) | 0.03 | 0.03 | 0.02 | 0.02 | 0.02 | 0.00 (5-8) | 0.05 | 1.51 |
| fireside | 0.34 (0.26-0.41) | 0.03 | 0.03 | 0.02 | 0.01 | 0.02 | 0.00 (3-9) | 0.05 | 1.43 |
| **seven hosts** | **8.0 (7.3-8.6 per round)** | **1.2** | **0.5** | **0.3** | **0.5** | **0.45** | **0.15** | **0.2** | **13.45** |

- **No nginx** process shows on any of the seven hosts in any round. The census lists every name that used at least
  about 0.002 cores. web, app, ur.io and config-updater are also below that floor. openvpn (the management link)
  uses 0.01 per host.
- **Against CPUOPT10's edge-4 (12-03):**
  - Mimir 0.84 then, 1.28-1.56 now: up about 65%.
  - The front 0.18 then, 0.21-0.23 now. Loki 0.06, then and now.
  - Grafana 0.04 then, 0.07-0.08 now. journald 0.04 then, 0.03-0.06 now.
  - The pushed series are about the same (777-988k then, 951k now). The alert rules grew from 164 queries to 233.
- **What follows the pushes.** Mimir per host tracks the samples pushed into that host:
  - Edges: 10.9-12.1k samples a second and 1.1-2.1 cores of Mimir.
  - Proxy hosts: 2.8k and 0.3.
  - So about 0.13 cores per thousand samples a second, with an intercept near zero. The Grafana front follows the same
    way (0.01-0.02 cores per thousand).
  - The work every host does alike adds at most the proxy hosts' 0.3 cores per host. That work is the ingester
    share (replication 3 over seven), every Grafana's rule queries and the store-gateways.
  - The edges also have 3-4 times the CPUs (72-96 against 24). The bundle's children get no GOMAXPROCS unless
    services.yml gives grafana a core limit, which I cannot read (vault). So Go's garbage collector on idle
    processors fits the same per-host pattern. Without Mimir's own metrics or a recording, I cannot tell the two
    apart.
- **The census and the hour.** On the five edges, the census's named programs (round 1, before the audit) add up to
  10.7 cores. The hour's residual over the same 30 minutes was 10.5. That leaves no room for the warp units' `sudo` and
  `docker` children, or for softirq on idle CPUs, unless Mimir's hourly average sits below its census mean. A 20 s
  census of a bursty process can run high (edge-7: 1.45-3.28). I read Mimir as 6-8 cores on the seven hosts, and the
  poll's children plus idle-CPU softirq on the edges as at most about 2.5 together.

**Kernel and network per unit (N; every window's range from C10 to y15 in brackets):**

| Host | Physical packets a second | Softirq µs per packet | System cores per 1M packets/s | Conntrack entries | TCP opens a second |
|---|---|---|---|---|---|
| edge-0 | 0.86M | 6.81 (6.59-6.97) | 10.8 (9.9-11.6) | 343k (274-452k) | 1,046 |
| edge-1 | 0.71M | 8.96 (7.29-9.08) | 13.9 (10.9-13.8) | 286k (237-372k) | 941 |
| edge-3 | 0.93M | 6.51 (6.17-6.53) | 10.2 (8.9-10.6) | 360k (279-486k) | 1,332 |
| edge-4 | 1.13M | 6.54 (6.36-6.64) | 10.0 (8.7-10.6) | 369k (305-478k) | 1,469 |
| edge-7 | 0.82M | 6.56 (6.19-6.69) | 10.8 (9.4-11.0) | 304k (234-422k) | 1,070 |
| crisp, fireside | 0.16M each | 6.7 (5.6-8.3) | 4.1 (4.0-4.6) | 100k, 94k | 1,094, 995 |

- Softirq and system time per packet are where they have been since C10. They fall a little in busy hours, as fixed
  per-host work would make them. The only lever is still fewer packets.
- Conntrack follows clients, as before. The proxy hosts' conntrack (94-100k) and TCP opens (1.0-1.1k a second) move
  with their clients (S14: 130k and 1.5k; y15: 74-77k and 0.64-0.67k); their cost per packet does not move.

**The monitoring stack's load:**

| | D08 | Q13 | S14 | y15 | N |
|---|---|---|---|---|---|
| samples pushed a second (upper bound, before replication 3) | 62.8k | 58.4k | 62.5k | 65.8k | 62.6k |
| series per 15 s cycle | 960k | 888k | 949k | 1,006k | 951k |
| ... proxy | 30% | 33% | 31% | 30% | 32% |
| ... api | 28% | 22% | 24% | 24% | 21% |
| ... connect | 18% | 20% | 18% | 19% | 21% |
| ... taskworker | 14% | 15% | 18% | 18% | 17% |
| ... mcp and gossip | 9% | 10% | 10% | 9% | 10% |
| pushes refused | 0 | 0 | 0 | 0 | 0 |

- **Per host in N:** 10.9-12.1k samples a second into each edge's front, 2.8k into each proxy host's.
- **Alert rules (warp 10500528e492):** 48 files, 233 Mimir queries, 3.54 a second per Grafana. Every Grafana evaluates
  every rule (grafana/main.go:1727-1733), so the Mimirs serve 24.8 rule queries a second. 30 of the queries read a day
  or more of history (up to 8 days) on every evaluation. Every query also asks the store-gateways
  (`query_store_after` 0s, main.go:1276-1310). No query-results or chunks cache is configured, so those reads go to
  edge-5's MinIO.
- **MinIO (edge-5) in N:**
  - 23:20-23:42Z: 0.30-0.32 cores, 54-56 requests a second. That is the quiet base, the same as 12-14.
  - From 23:44Z, the dashboard audit: 0.37-0.63 cores (76-121 a second), then 1.16-1.47 (161-267 a second) at
    23:56-00:02Z, then 3.78-3.83 (1,283-1,291 a second) at 00:18-00:20Z.
  - No health round ran in N. The hourly HEAD/DELETE bursts seen on 12-14 did not show in its first 24 minutes.

### 4. What the deployed CPUOPT fixes did (this group's findings)

| Finding | Expected | Status | Measured | Verdict |
|---|---|---|---|---|
| CPUOPT2 §3.10 / CPUOPT3 §6.9 / CPUOPT4 A§5.5 / CPUOPT6 A#2: logging and observability off the services edges | 3-5 cores | partial: fewer log lines (warp ca2aed7/079bcd4, connect 61be5762) on 11-15; nginx and its access log gone with LBALT on 11-20. The Grafana stack never moved; it spread to the proxy hosts on 11-30. Containers still log to journald (warpctl/run.go:254). | Logging and observability were 2.9-4.2 cores per edge on 11-15 (13.6 on four edges). In N: journald, rsyslog and fluent-bit 0.05-0.11 per edge; dockerd and shims 0.06-0.12; the Grafana bundle 1.3-2.5 per edge (about 10 cores on seven hosts) | the log part delivered (about 0.2 per edge left of logging and docker together); the monitoring part grew (Mimir +65% on edge-4 since 12-03) |
| CPUOPT2 §3.6 and successors: H1 without nginx (LBALT) | nginx's 7-9 cores per edge | implemented 11-19/20 | no nginx process on any of the seven hosts in three census rounds; residual 1.4-3.0 per edge in every steady window since | delivered, holds |
| CPUOPT2 §3.7.1-2: retbleed=stuff, iommu=pt | 9-25 | applied 10-30 | system time per packet flat from C10 to N | holds, nothing new |
| CPUOPT10 proxy 6 / api 7: kernel.numa_balancing=0 on the services edges | 2.5-3 | not applied (no xops change; playbook-edges.yml sets none) | still on; at N's busy (231.8 cores on the five edges) 2.8-3.0, inferred | open, owner |
| CPUOPT10 data 4a: idle-balancing trial on one edge | 1-4 | not run | at CPUOPT10's 3.8% share of busy, `newidle balance` is 8.8 cores on the five edges at N, half of it 4.4 (inferred) | open, owner |
| CPUOPT2 §3.7.3 conntrack bypass; §3.7.4 AppArmor off | about 8 and 3 (CPUOPT10) | declined by the owner | at N's busy, inferred: conntrack/NAT 9.6 (4.2% of busy), AppArmor 3.4 (1.45%) | declined; sizes only |
| CPUOPT2 §3.7.6: proxy hosts' single-queue Realtek NIC | not sized | L1 power state off tried on crisp 12-03 and put back the same day | both hosts still "on"; 0.8-1.1 core each not in any process in the censuses, about 0.5-0.65 of it the NIC's power-state waits | open, owner; only while crisp and fireside run |
| CPUOPT10's lead: `docker` 0.37 + `sudo` 0.09 cores on edge-4 | (a lead) | found in stage A: the warp units' 5 s `sudo docker ps` poll. Approved 12-15; built and merged (warp 321f971, 12-15 21:14Z) | not on the hosts in N: no warpctl install with unit restarts is logged since the merge; not measured in N (every recording refused at the validator gate) | built, not deployed: no saving yet |
| SVC1214 (12-14) | none in this group (lb unchanged) | | residual S14 13.0 against 13.4-15.6 in Q12-P14, at lower load | no change expected or seen |
| SVC1215's Grafana redeploy, SVC1216, the 12-15 nightly, the 12-16 api roll | none expected | | residual 13.45 in N's steady half hour against 13.0 in S14 and y15; the 24 h median 13.5 | no change |

**Owner decisions since stage A, for this group:**
- **Approved: the warp units' polling** (no sudo when already root; a cheaper container listing).
  - Built as one Docker Engine API listing per pass, with `docker ps` only after an engine error. The 5 s cadence is
    kept, so a dead container is still redeployed on the next pass.
  - Merged as warp 321f971 (0bc481f). TestRunLoopListsItsContainersOncePerPassWithoutStartingAProcess,
    TestLbRoutingReconcileWritesNoRouteAlreadyInPlace and TestPrivilegedCommandsRunWithoutSudoAsRoot fail on the old
    code.
  - **Not live in N** (section 5, item 1).
- **Lighter hourly health rounds** (owner 12-15). No health round ran in N, so N cannot show it. The dashboard audit
  in N shows what a heavy parallel read still costs.
- **One shared exchange link per pair of connect processes is rejected by design** ("one socket per pair is
  intentional to put backpressure per pair"). It is not this group's item and is not proposed.
- The other approved builds belong to the connect, proxy, api and DB sections: the connect low-risk set, removal
  notices to the holder, stream-permission re-reads, the proxy's 12-13 step, window-estimate math, own retirements,
  the score export EVALSHA and the payout-rule draw cost.
- Not approved now: the forwarded-frame fast path; fewer or larger connect processes.

### 5. Opportunities (ranked by cores saved per unit of effort and risk)

**1. Put the built warp unit poll fix on the hosts (approved, built, merged; not deployed).**
- **What.**
  - Each warp unit's run loop wakes every 5 s (warp 10500528 warpctl/run.go:48 `WarpPollTimeout`, wait at
    run.go:458).
  - Every unit with a daemon lists its block's containers with `docker ps -f name=<prefix> --format {{.ID}}`
    (run.go:388, then 638 and 647). That is every service but config-updater (run.go:485).
  - On Linux, `docker()` is `sudo docker ...` (util.go:318-324). The units run as root (no `User=` in the unit
    template), so the sudo does nothing. Each pass still starts a sudo process (a PAM session and three syslog lines)
    and a docker CLI process, and dockerd answers a listing.
  - The lb units also write their seven policy routes with `sudo ip route replace` every 30 s (run.go:49, 1114).
  - The fix, warp 321f971:
    - lists through the Docker Engine API on the socket (warpctl/docker_engine.go; run.go:661-728 at 321f971);
    - runs root commands without sudo (util.go:318-345, `privilegedCommandForEuid`);
    - writes only the lb routes that are missing (run_policy_routes.go).
- **Evidence.**
  - About 40 polling units on each services edge: 18 Go-service blocks, 10 proxy blocks, Grafana, the web, app and
    ur.io blocks, and 2-3 lb units. The censuses show 23-37 warpctl processes with CPU in 20 s on each edge.
  - About 12 units on each proxy host.
  - That makes about 8 sudo and docker process pairs a second per edge, 2.4 per proxy host, and 45 on the seven
    hosts.
  - CPUOPT10's 20 s recording of edge-4 had `docker` at 0.37 cores and `sudo` at 0.09. That is about 57 ms per pair
    before dockerd's share.
  - In N the hour's residual caps the edges' poll children and idle-CPU softirq together at about 2.5 cores
    (section 3).
  - The censuses cannot see these processes, and the recordings that would have measured them were refused at the
    validator gate.
- **Expected saving.** 1.0-2.6 cores on the seven hosts. 2.6 is CPUOPT10's recording scaled by units; the low end
  allows for N's cap. There are also about 135 fewer journal lines a second. The first whole-host recording after the
  install measures the real figure.
- **Risk and correctness.** Low. Detection, drain, rollback and version paths are unchanged. Any engine error falls
  back to `docker ps`.
- **Effort.** S; it is built. The next step is xops run-edges, which installs warpctl and restarts the host's warp
  units. That is an owner-scheduled step outside freezes, one host at a time.
- **Verify.**
  - A whole-host recording shows no `sudo` or `docker` comm.
  - The journal's sudo lines fall to about zero a minute.
  - Each edge's residual falls against the same clock hour a day before.
- **Earlier status.** A lead in CPUOPT10 and CPUOPT3 §6.9. Approved 12-15; merged 12-15 21:14Z; not live in N.

**2. Mimir is the largest program outside the Go services: measure it, then trial fewer processors (new).**
- **What.** One Mimir runs on each Grafana host with every component in one Go process: distributor, ingester,
  querier, store-gateway and compactor (warp grafana/main.go).
  - warp gives a container GOMAXPROCS only when its block has a core limit (warpctl/run.go:2357, config.go:3273).
  - The bundle's children inherit the front's environment (warp supervise.go `Child`, no `cmd.Env`). Without a core
    limit for grafana in services.yml, Mimir sees every CPU of the host: 72-96 on the edges, 24 on the proxy hosts.
- **Evidence.**
  - Census: 7.3-8.6 cores per round on the seven hosts, 8.0 on average; 0.9-3.3 per edge in a single round. Against
    the hour's residual, 6-8 is the likely range.
  - Per host it follows the pushed samples (or the host's size), not the rules every host evaluates alike
    (section 3).
  - edge-4's Mimir is up about 65% since 12-03 at about the same series count.
- **Expected saving.** Not measurable from N.
  - If it is the collector on idle processors, a GOMAXPROCS of 8-16 on the edges' bundle could save a third to a
    half of the edges' Mimir: 2-3.5 cores.
  - If it is per pushed sample, item 3 applies instead.
  - Range 1-3.5 (a guess bounded by the census).
- **Risk and correctness.** A lower GOMAXPROCS slows a query that fans out over many blocks. Watch the rule
  evaluation duration and the push latency. Ingestion per host is light.
- **Effort.**
  - S for the trial on one edge: a grafana core limit for one host in services.yml, which warp turns into GOMAXPROCS.
    It also applies to Grafana and Loki.
  - M to scrape Mimir's own /metrics (cortex_*, go_*) into Mimir, so the split never needs a census again.
  - **Test:** a warp grafana test that the children start with GOMAXPROCS when the block has a core limit. It fails
    if the front builds their environment without it.
- **Next step.** One whole-host recording of edge-0 at the next validator-idle window, split with
  `folded.py --comm mimir`: garbage collection (`runtime.gcBgMarkWorker`) against distributor and ingester work.
- **Earlier status.** New. CPUOPT10 measured 0.84 cores on edge-4.

**3. Fewer pushed series (open idea since CPUOPT10's "mcp registers every metric").**
- **What.** Every Go process pushes its whole default registry every 15 s (server grafana.go:79 `PushInterval`, :433
  `DefaultGatherer`). In N that is 951k series a cycle and 62.6k samples a second before replication 3.
  - The 70 proxies push 4.2-4.4k series each, 32% of the total.
  - The 25 mcp processes push 3.0-3.1k each (8%) for about 0.1 cores of their own work.
- **Options.**
  - (a) Register only the families a binary uses. mcp, gossip and the proxy carry server-wide families they never
    touch.
  - (b) Push every 30 s from the proxy, mcp and gossip, which is 42% of the series. Alerts lose resolution, so it
    needs the owner.
- **Expected saving.** If Mimir's cost follows the local pushes (about 0.13 cores per thousand samples a second), a
  quarter fewer samples saves about 2 cores in Mimir and 0.3 in the fronts. Inferred, and only if item 2's recording
  shows the cost is per sample.
- **Risk.** Low for (a); for (b), alert timing. **Effort** M. **Test:** a server test that the mcp binary's gatherer
  holds no family it never uses.
- **Earlier status.** Open idea since CPUOPT10.

**4. Heavy parallel monitoring reads: stagger them, and give the queriers a results cache.**
- **What.**
  - Mimir and Loki read their history from edge-5's MinIO for every query: `query_store_after` 0s, no
    query-results or chunks cache, and every querier fans out to all seven hosts.
  - Seven agents auditing dashboards at once lifted the seven hosts' residual by about 5 cores for half an hour (peak
    +9) and MinIO from 0.31 to 3.8 cores.
  - The 12-14 health round did the same on a smaller scale (MinIO +0.7-1.0 cores for 20 minutes).
- **Expected saving.** No steady saving. It removes a recurring 2-5 core load whenever operators or agents read
  history in parallel. A results cache also serves the 30 alert queries that re-read 1-8 days every minute or five,
  on all seven Grafanas.
- **Effort.**
  - S as a practice: one reader at a time, or one shared fetch. The health-round note already says so.
  - M for a query-frontend results cache. That needs a cache backend, which the owner would have to choose.
- **Earlier status.** The health-round read load, stage A.

**5. Every Grafana evaluates every alert rule.**
- **What.** grafana/main.go:1727-1733 clusters the alertmanagers but lets all seven Grafanas evaluate all 233 rule
  queries (24.8 a second). The change: evaluate on two hosts only (`[unified_alerting] execute_alerts = false` on the
  other five, rendered per host).
- **Evidence.** The work every host does alike, rule queries included, is at most the proxy hosts' 0.3 cores of
  Mimir per host (section 3).
- **Expected saving.** At most 5/7 of 7 × 0.3, so 1.5 cores; more likely 0.5-1.
- **Risk and correctness.** Alerts depend on two Grafanas instead of seven, and the notification dedupe stays. Needs
  whoever runs monitoring.
- **Effort.** S. **Test:** the grafana.ini render gives `execute_alerts = false` on exactly the hosts not chosen.
- **Earlier status.** New in stage A.

**6. Host settings (owner; sizes at N's busy, inferred from CPUOPT10's 12-03 shares of edge-4).**
- NUMA balancing off on the services edges: 2.8-3.0 cores (1.2-1.3% of busy). Open since CPUOPT10.
- The idle-balancing trial on one edge: `newidle balance` is about 8.8 cores on the five edges; a trial could save
  about half, 4.4. To re-measure with the first recording.
- The proxy hosts' NIC link power state off: about 1.0-1.3 cores for both, with a longer A/B than the 10 minutes on
  12-03. Worth it only while crisp and fireside keep their clients.
- Declined, sizes only: conntrack/NAT 9.6, AppArmor 3.4.

**7. Measurement (no saving, S).** A textfile writer every 15 s for two things:
- per-cgroup CPU (the system.slice units and each container's cpu.stat);
- /proc/vmstat's numa_* counters.

fluent-bit's existing textfile input would ship it. Add Mimir's own /metrics, scraped by the front. Then Mimir, Loki,
Grafana, dockerd, the warp units' children and NUMA faults all show in Mimir without a census or a recording. Items
1, 2, 5 and 6 can then be sized from history.

**The busy hour (17:30-19:30Z).** The residual follows packets at about 0.95 cores per million packets a second. B13
had 14.7-15.6 cores on these seven hosts, 1.3-2.2 more than N's steady 13.45. The monitoring stack and the unit poll
do not depend on load. Host settings sized as a share of busy grow with it, by about 25% at B13's busy.

### 6. Checked and not worth it; not checked

- **config-updater** (warp 594f1fd9723b) does a one-shot copy per config version. Its unit reads the version every 5 s
  and runs no `docker ps`. It is below the census floor.
- **web** (4d33b87c) and **app**, nginx serving static sites from containers, are below the census floor on all seven
  hosts.
- **The warp units themselves** (warpctl, lb units included) are 0.02-0.04 cores per edge for 23-37 processes. Their cost is in their children (item 1).
- **Logging** (journald, rsyslog, fluent-bit) is 0.05-0.11 per edge. The rsyslog rotation checks every 5 minutes are
  invisible.
- **Moving the Grafana bundle off the edges** would move about 1.3-2.5 cores per edge. It needs hosts of its own and
  new rings, and items 2-5 are cheaper.
- **Softirq** follows packets, with no lever but fewer packets. It is unchanged.
- **This study's own reads** do not show in MinIO. Before the audit, with this study's window guard reading every minute, MinIO
  stayed at 0.30-0.32 cores. The groups' N reads began at 00:21Z, after MinIO's peak at 00:16-00:20Z.
- **Not checked:**
  - any whole-host recording in N: the `sudo`/`docker` split, NUMA, idle balancing, conntrack and AppArmor shares
    (validator gate);
  - Mimir's and Loki's internals;
  - snow, planetoid and passenger, which run no Main service (residual 1.3-2.1, 0.4);
  - edge-8 (not yet in service);
  - the hourly MinIO bursts (DB group).

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## Data tier: PostgreSQL and PgBouncer (edge-2), Redis (edge-5, edge-6), MinIO

### 1. The short version

- **edge-2 costs what it cost in the same clock hour on 12-13, and less in the busy hour.** N: 1.26 ms of user+system
  CPU per commit (1.36 busy cores per 1,000 transactions/s) at 44.0k commits/s, as in Q13 (1.26) and above S14 (1.15).
  N was not even: 1.27-1.36 busy cores per 1,000 commits/s until 23:40Z, a surge at 23:45-23:55Z (49k commits/s,
  PgBouncer waiting 1,074), then 1.43-1.47 from 00:05Z at the same commit rate. Today's busy hour (B16, 17:30-18:30Z):
  1.27 ms per commit at 49.3k commits/s against 1.56 at 50.6k in B13a (-19%), 68.3 cores against 84.7.
- **Statements take 39% less time per commit than in the same hour on 12-13, but use only about 18% less CPU.** The
  300 s sample (23:22-23:27Z): 0.605 ms of statement time per commit against 0.998; 20.0 backends on a CPU against
  24.3. Waits fell most: buffer-content locks 7.95 -> 4.17 backends, relation locks (the S1 storm) 3.21 -> 0, ProcArray
  group updates 4.25 -> 2.06, WAL insert 1.35 -> 0.57. The contract path is twice as fast per call (close 3.07 -> 1.48
  ms, create 3.23 -> 1.33 ms) on the same CPU (6.2 against 6.0 backends): less waiting, not less work.
- **Delivered (measured):** list reads 3.41 -> 1.10 s/s; payout reads 1,832 -> 768 calls/s (1.38 -> 0.37 s/s);
  network_client HOT updates 2.1% -> 37%, new-page updates 582 -> 38/s, dead rows 13.8M -> 0.19M; the S1 lock storm
  gone (PgBouncer over 300 waiting 10.4% of Q13, 1.3% of N, 0.4% of B16).
- **The taskworker group's questions.** (1) The net-escrow page statement: not caught inside N (the reconcile ran under
  0.19 s/s in N and made no call in the sample). Its counters over 12-13 to 12-16 give 235k buffer hits, 154 disk
  blocks and 190 ms a call at 1.9 calls/s (0.36 backends), against 644k hits and 471 ms in 12-13's full-pass sample:
  about two thirds fewer per call, not the 95% the horizon aims at. (2) EVAL against EVALSHA: Redis's command time
  (EVAL 40.7 µs, EVALSHA 56.9 µs) excludes the script text; by the one measured move (D06 -> D08) text costs about
  9 ns a byte, so the score export by digest saves about 0.1-0.2 Redis cores; its Lua calls as plain SETs would save
  up to about 1.1 more.
- **Redis:** 26.9 cores, 200k requests/s, 134.5 µs a request, as in S14 (27.6, 205k, 134.4). Of 76k pushes/s, 36k are
  removal notices (77 used) and 29k `expire` events connect throws away. The top four items are Redis pushes and reads
  that nobody uses (1-3 cores each); two of them are owner-approved and being built, none is in N's builds.
- **New in N:** the network_client vacuum reads its 12 indexes at 1.6 GB/s while it runs; two statements (the probe
  claim, the close-evidence retention) are on a CPU 1.6 backends more than their finished calls account for; one 91.6 s
  scheduled-close owner scan held an owner's lock.
- **MinIO** 0.86 cores at 204 requests/s (S14 1.49 at 439).

### 2. How it was measured

- **N = 12-16 23:20Z to 12-17 00:20Z**, the same clock hour as Q13, Q12, D06, D08 and cpu1213's w2312 sample. Builds:
  api 2026.12.16 (server a62a68d0c, the runtime-508 hotfix line), taskworker 2026.12.16 (server a6d10e40e), proxy, mcp
  and gossip on SVC1215, connect g2-g4 on SVC1214 and beta+g1 on SVC1215. No service process started inside N (the
  lead's guard did not abort). None of the changes the owner approved since stage A is in these builds (section 4).
- **Censuses** (census.sh, a 20 s /proc census, no root): edge-2 23:21:30Z, edge-5 23:21:53Z, edge-6 23:22:16Z.
- **The pg sampler** (sample1.py, 300 s, step 1.5 s): 23:22:42-23:27:42Z, 200 activity samples, 1,351 statements ran;
  493 normalized texts (texts.py) at 23:27:48Z. Compared with w2312 (12-13 23:11-23:16Z: 5-minute checkpoints, before
  SVC1214) by statement class (cmp_samples.py). One connection at a time; every statement READ ONLY, 15 s timeout.
- **A one-statement read** of pg_stat_statements for two query ids (no text; pss_ids.py) at 23:29:44Z. The reads
  planned for 23:50Z and 00:16Z failed: the study machine's PostgreSQL forward closed at about 23:51Z and did
  not come back before N ended. I did not reopen it (it is shared, and may be closed on purpose for local DB tests).
- **Mimir** 00:31-00:34Z (CPUOPT20_TAG=db; 19 reads in stage B, 84 in all, no Loki): N's composites (edge-2, pool,
  Redis, MinIO, service counters, Redis by command), Redis by node, EVAL/EVALSHA by node, a 5-minute shape of N, a
  1-minute EVAL series, the evidence retention's stops. Extra windows: D1 = 12-15 23:20Z to 12-16 00:20Z (the same
  clock hour a day before; the 507 api roll ran 23:33-23:48Z inside it) and B16 = 12-16 17:30-18:30Z (today's busy
  hour). Stage A's 64 history reads and one Loki read as before.
- **Units:** edge-2 per commit and per 1,000 commits/s; statements per call and per commit; Redis per request
  (`redis_total_reads_processed`), pushes = writes - reads, and the fit (85 µs a request, 45 µs a script, 32 µs a push);
  MinIO per request. Busy = every CPU mode but idle and iowait.
- No perf on edge-2, edge-5 or edge-6. The 01:00Z usage-archive export is outside N.

### 3. Where the CPU goes now

**edge-2 (96 CPUs) by window**

| Window | busy cores | user / sys / softirq | commits/s | cores per 1k tx/s | ms u+s per commit | active ms per commit | PgBouncer waiting mean / max / share > 300 |
|---|---|---|---|---|---|---|---|
| C10b | 49.4 | 35.6 / 9.7 / 4.1 | 42,980 | 1.15 | 1.05 | 0.50 | 1.3 / 594 / 0.2% |
| C10a | 56.7 | 40.3 / 11.8 / 4.6 | 44,929 | 1.26 | 1.16 | 0.65 | 0.2 / 37 / 0 |
| D06 | 40.4 | 29.4 / 7.6 / 3.4 | 39,694 | 1.02 | 0.93 | 0.40 | 0.3 / 50 / 0 |
| D08 | 46.0 | 33.8 / 8.4 / 3.8 | 43,710 | 1.05 | 0.97 | 0.43 | 0 / 0 / 0 |
| Q12 | 53.1 | 38.3 / 10.6 / 4.2 | 44,130 | 1.20 | 1.11 | 0.61 | 2.0 / 399 / 0.4% |
| B13a (busy) | 84.7 | 62.1 / 16.6 / 6.0 | 50,589 | 1.67 | 1.56 | 3.71 | 68.5 / 590 / 5.4% |
| Q13 | 60.9 | 44.2 / 12.1 / 4.5 | 44,857 | 1.36 | 1.26 | 0.88 | 86.0 / 1,130 / 10.4% |
| Q14 | 70.1 | 50.7 / 14.4 / 5.0 | 47,016 | 1.49 | 1.38 | 1.13 | 56.1 / 1,049 / 7.1% |
| S14 | 57.3 | 42.4 / 10.2 / 4.7 | 45,847 | 1.25 | 1.15 | 0.67 | 22.2 / 510 / 1.3% |
| H15a | 63.4 | 47.0 / 11.3 / 5.1 | 46,828 | 1.35 | 1.25 | 0.83 | 40.3 / 746 / 4.2% |
| B16 (busy) | 68.3 | 50.4 / 12.5 / 5.4 | 49,339 | 1.38 | 1.27 | 1.07 | 12.3 / 598 / 0.4% |
| D1 (api roll inside) | 65.9 | 49.1 / 11.8 / 5.0 | 46,352 | 1.42 | 1.32 | 0.95 | 35.0 / 1,120 / 3.3% |
| **N** | **60.0** | **44.6 / 10.7 / 4.7** | **43,965** | **1.36** | **1.26** | **0.78** | **10.7 / 1,074 / 1.3%** |

- **N by 5 minutes** (busy cores per 1,000 commits/s; `n_shape_n.out`): 23:20-23:40Z 1.27-1.36 at 40.5-44.1k commits/s
  (the sample ran here); 23:40-23:55Z a surge, 47.8-49.2k commits/s, statement time 50 s/s, PgBouncer waiting 416 and
  1,074, Redis 30 cores; 00:00-00:20Z 1.34-1.47 at 42.6-44.3k commits/s (00:05Z waiting 621). The sample's shares
  describe the cheaper part of the hour. Pool acquire waits over the hour: api 1.94 ms (S14 0.17), connect 5.2 (3.1),
  proxy 1.4 (0.03): the surge.
- Other per-commit readings, N against S14: buffer hits 119 (132); disk writes 3,796 B (4,123; Q13 4,765); disk reads
  161 MB/s (137; Q13 287); loopback packets 11.6 (11.3); connect's new PostgreSQL connections 0.2/s (37-56/s before the
  12-13 roll). D1, the same hour a day before, cost 1.32 ms with the api roll inside it.
- **What the cores do** (census 23:21:30Z, 20 s, busy 51.6): PostgreSQL processes 39.5 cores (920 of them), PgBouncer
  6.6 (32), the disk-encryption workers about 0.9; about 4.4 is interrupt and softirq time no process carries. On 12-13
  at 23:20Z cpu1213 counted backends about 41 and PgBouncer 7.1.
- **Statements by class**, N's sample against w2312 (the same clock hour on 12-13). On CPU = client backends sampled
  running a statement with no wait.

| Class | calls/s N (12-13) | exec s/s N (12-13) | ms a call N (12-13) | on CPU N (12-13) |
|---|---|---|---|---|
| contract close (outcome update) | 1,954 (2,034) | 2.89 (6.26) | 1.48 (3.07) | 0.7 (1.0) |
| contract create | 1,913 (1,854) | 2.55 (6.00) | 1.33 (3.23) | 0.5 (0.6) |
| network_client reads | 14,268 (13,985) | 1.68 (1.89) | 0.12 (0.14) | 1.1 (1.1) |
| close: report evidence | 10,606 (11,572) | 1.40 (1.66) | 0.13 (0.14) | 1.0 (0.8) |
| network_client_connection | 5,401 (6,788) | 1.34 (1.50) | 0.25 (0.22) | 1.0 (1.1) |
| debit admission | 5,163 (5,573) | 1.11 (1.62) | 0.22 (0.29) | 0.9 (0.9) |
| lists (proxies, roles, connections) | 94 (108) | 1.10 (3.41) | 11.7 (31.5) | 0.9 (1.5) |
| close: other contract reads | 31,332 (32,354) | 0.98 (1.49) | 0.03 (0.05) | 1.9 (1.9) |
| contract create: escrow insert | 1,913 (1,854) | 0.77 (1.22) | 0.40 (0.66) | 0.2 (0.2) |
| prober | 8,353 (8,198) | 0.72 (0.93) | 0.09 (0.11) | 1.9 (2.0) |
| reaper (horizon delete and scan) | 3 (4) | 0.69 (1.18) | 256 (291) | 0.6 (1.2) |
| descendant walk | 466 (513) | 0.60 (1.13) | 1.30 (2.21) | 0.5 (0.8) |
| debit journal | 3,932 (4,026) | 0.59 (0.91) | 0.15 (0.23) | 0.3 (0.3) |
| provide_key | 5,820 (6,175) | 0.51 (0.70) | 0.09 (0.11) | 0.4 (0.3) |
| transaction control (BEGIN, COMMIT, SET LOCAL, advisory) | 51,386 (51,478) | 0.37 (0.41) | 0.01 (0.01) | 1.1 (1.5) |
| close: escrow sweep insert | 1,288 (1,336) | 0.37 (1.09) | 0.28 (0.81) | 0.1 (0.1) |
| payout reads | 768 (1,832) | 0.37 (1.38) | 0.48 (0.75) | 0.2 (0.6) |
| network_client writes | 724 (775) | 0.32 (0.50) | 0.45 (0.65) | 0.1 (0.1) |
| close: escrow settle | 493 (497) | 0.22 (0.42) | 0.46 (0.85) | 0.6 (0.2) |
| balance check page (net escrow) | 0 (1.1) | 0 (0.53) | - (471) | 0 (0.5) |
| everything else | 25,850 (24,822) | 3.88 (4.55) | 0.15 (0.18) | 3.6 (3.4) |
| **all** | **172,920 (177,100)** | **22.6 (38.9)** | | **20.0 (24.3)** |

- **Totals.** Statement time per commit 0.605 ms against 0.998 (-39%); buffer hits per commit 114 against 143 (-20%);
  commits 42.4k/s against 43.8k/s. Backends idle inside a transaction 59 against 80; working 51 against 71.
- **The contract path** (create, close, the escrow rows, the evidence, its reads, debit admission and journal) is
  10.9 s/s against 20.7, still 48% of statement time, and 6.2 backends on a CPU against 6.0. What is left of its
  waiting is the right-hand edge of the day partitions' indexes: of contract create's 1.71 working backends 1.18 wait on
  buffer-content locks, the close 0.49, the escrow insert 0.40, the open-contract existence check 0.83 (contract ids
  grow with time, so every insert lands on the same last index pages). That is latency, not CPU.
- **The network list** (one statement, network_client with devices) is still the largest reader by buffer hits:
  34 calls/s, 12.6k hits a call (as on 12-13), 24.5 ms a call (70.7), 0.71 backends on a CPU.
- **New since 12-13:** the session-free check (`model/session_cap.go:324`, after each client deactivation) 328 calls/s,
  0.21 s/s, 230 hits a call: the sessions switch's only visible SQL cost. One owner-sibling scan of the scheduled close
  (`model/subscription_contract_scheduled_close_owner.go:66`) ran 91.6 s inside the sample (its mean over 3.2M calls is
  14.5 ms) while 4 lock-wait samples queued on owner advisory locks behind it: a stall, not CPU.
- **Time the statement counters do not explain.** Two statements are on a CPU far more than their finished calls
  account for, in both samples: the probe claim (`model/provider_url_probe_due.go:357`) 1.11 backends against 0.16 s/s
  of finished calls (12-13: 1.27 against 0.29), and the close-evidence retention batch
  (`db_contract_close_evidence_retention.go`) 0.52 against 0.055 (0.34 against 0.07). The retention's index,
  `contract_close_original_census`, took 249.5k buffer hits/s at 1.6 scans/s (136k on 12-13), while finished calls
  account for 13.4k/s. pg_stat_statements counts a call only when it finishes; but the retention's own counter shows no
  statement-timeout stops in N (1 pass done, 3 ended on budget, 2,408 rows/s removed), so this is not timeouts. Not
  resolved (item 7).
- **Tables.** network_client 1.01M buffer hits/s (21.5%), HOT updates 37% (2.1% on 12-13), updates moved to a new page
  38/s (582), dead rows 0.19M (13.8M): fillfactor 90 works; what stays non-HOT are updates of indexed columns
  (deactivation, 329/s), and 390 inserts and 390 deletes a second. The escrow day partition took 208k hits/s against
  979k on 12-13 (index scans 24k/s against 279k/s): most of 12-13's were the balance check's open-contract test.
- **Vacuum.** Autovacuum read 1.62 GB/s (197k blocks/s) in its vacuum ring, nearly all network_client (199k blocks/s)
  while it vacuumed its 12 indexes (6.2M dead entries, 1,120 s into the run at the sample's start, finished before its
  end; then contract_close_p20261201, 3.7M heap blocks). The hour's mean is 60k blocks/s from outside PostgreSQL's cache
  and 161 MB/s from disk, so most of the vacuum's reads came from the page cache. On 12-13 the same vacuum was 3,464 s
  in with 9.6M dead entries. Autovacuum workers active: 1.2 against 4.8.
- **WAL and checkpoints.** One size-forced checkpoint ended inside the sample (3.29M buffers, 514 s of write time). By
  the LSN, 79.1 MB/s, 1,864 B a commit (12-13: 81.9 MB/s, 1,871 B). pg_stat_wal read 117.7 MB/s because the network_client
  vacuum reported its WAL when it ended. The statements' own WAL: 1,094 B and 0.179 full-page images a commit against
  1,295 B and 0.230 (-16% and -22%: the 10-minute checkpoints). Waits on WAL insert 0.57 backends against 1.35. Mimir
  has no LSN series for an hourly figure (no replication slot or standby).

**Redis (48 nodes, 8.10.2)**

| Window | cores (edge-5 / edge-6) | requests/s | scripts/s (EVAL / EVALSHA) | pushes/s | µs per request | in / out MB/s | fit residual |
|---|---|---|---|---|---|---|---|
| C10a | 29.6 (10.1 / 19.5) | 218k | 108k / 7.5k | 156k | 136 | 227 / 101 | +0.9 |
| D06 | 25.0 (8.2 / 16.8) | 182k | 105k / 12.9k | 85k | 137 | 169 / 50 | +1.5 |
| D08 | 24.9 (8.0 / 16.9) | 190k | 71k / 48.4k | 73k | 132 | 132 / 46 | +1.1 |
| Q13 | 27.3 (9.2 / 18.1) | 197k | 74k / 56.8k | 68k | 139 | 182 / 249 | +2.5 |
| S14 | 27.6 (9.3 / 18.3) | 205k | 67k / 59.2k | 73k | 134 | 174 / 192 | +2.1 |
| B16 (busy) | 30.1 (10.1 / 20.1) | 228k | - | 86k | 132 | 192 / 220 | - |
| D1 | 28.7 (9.6 / 19.2) | 214k | 70k / 60.1k | 81k | 135 | 186 / 207 | +2.1 |
| **N** | **26.9 (9.0 / 18.0)** | **200k** | **61.0k / 57.3k** | **76k** | **134.5** | **178 / 183** | **+2.2** |

- **Census** (23:21-23:22Z): redis-server 8.1 cores on edge-5 (16 nodes), 19.8 on edge-6 (32 nodes); MinIO 0.18;
  edge-5 busy 9.2, edge-6 21.1. Hourly host busy: edge-5 11.0, edge-6 20.5.
- **Where the pushes go (N):** removal notices received 36.0k/s (connect 9.5k, of which 66/s used; proxies 26.5k, of
  which 11/s used); keyspace events connect throws away as `expire` 29.0k (22.6k in S14, before the sessions switch);
  the rest are used keyspace events and pair channels. Origin notices: api receives 1.5/s.
- **Commands' own time (N, 8.8 of 26.9 cores):** EVALSHA 3.26 (57.3k/s, 56.9 µs; mostly the contract-lease read,
  31.8k positive reads/s), EVAL 2.48 (61.0k/s, 40.7 µs), SET 0.58, ZMSCORE 0.35 (11.5k/s), SMISMEMBER 0.28 (642/s at
  434 µs), PEXPIRE 0.17, EXEC 0.15, GET 0.13. Script text fallbacks: 0.
- **Nodes:** median 0.54 cores; **6415 (edge-5) still the busiest at 1.10** (S14 1.20, D08 0.78): 35.5 MB/s in, 0.45
  cores of command time, the hard-exclusion SMISMEMBER. Output is concentrated (three nodes carry 49%; 6399 45 MB/s)
  at little CPU.
- **Sessions:** mint 562/s, check 542/s, free 14/s, other 109/s: 1.2k commands/s (0.6% of requests), plus 6.4k/s more
  discarded `expire` events than S14. Keys 280M, clients 170k.
- **The two questions, in detail.**
  - *EVAL against EVALSHA.* EVAL 40.7 µs and EVALSHA 56.9 µs of command time a call in N (37-41 and 56-57 in every
    window since D08). They run different scripts, and neither includes the text: Redis hashes an EVAL body before its
    command timer starts, so digests leave the Lua work unchanged and save the reading and hashing of the body. The one
    measured move, D06 to D08 (35k scripts/s from EVAL to EVALSHA, input -37 MB/s), lowered Redis CPU against the fit
    by about 0.34 cores: about 9 ns a byte of text (one step, noisy). The score export sends 330-byte (legacy set) to
    about 700-byte (modern) scripts beside 930-byte values; at 36k writes/s that is 12-25 MB/s of text, so **digests save
    about 0.1-0.2 Redis cores** (the taskworker group's estimate holds). **The Lua call is the bigger part:** at EVAL's
    mean 40.7 µs against SET's 9.3 µs, 36k calls/s as plain SETs would save up to 1.1 cores of command time (about 0.4
    if the export's two-call script runs near 20 µs). The export's share of EVAL is not confirmed: at 1-minute steps
    EVAL stayed 56.7-68.3k/s while the export's writes moved 26.6-42.9k/s, with no correlation at any lag up to
    6 minutes (|r| <= 0.45). Inferred, both.
  - *Blocks per call of the net-escrow page statement* (`model/subscription_model.go:706`). Not caught in N: no call
    in the sample's 300 s; ReconcileNetEscrow left the taskworker's top 12 tasks for the hour (under 0.19 s/s; 0.43-1.0
    in S14, H15a and D1); the follow-up reads failed with the forward. Measured from the statement's own counters,
    12-13 23:16Z to 12-16 23:22Z (3.0 days, 493,671 calls): **235k buffer hits, 154 disk blocks, 190 ms and 9,998 rows
    a call**, 1.9 calls/s, 0.36 backends, 447k hits/s (9% of all buffer hits). 12-13's sample, a full pass: 643.8k hits
    and 471 ms a call at 1.1 calls/s (0.53 backends); CPUOPT10: 615k hits, 5,200 disk blocks, 2.07 s (0.99 backends).
    If a daily full pass still costs 644k a page, partial pages average 140-230k hits (the range depends on when the
    first horizon was set). So the witness still runs on many balances, or on a few with long unsettled histories.

**MinIO (edge-5):** 0.86 cores at 204 requests/s over N (S14 1.49 at 439; C10a 5.2 with the file move); 0.18 in the
census. The request rate halved since S14, which fits the lighter health rounds the owner approved, but the request
types were not read in N.

### 4. What the deployed fixes did

| Finding | Expected | Measured | Verdict |
|---|---|---|---|
| CPUOPT10 #3 / X1 Build B (origin notices on pair channels) | api 1,650 deliveries/s per process -> few; Redis 1.3-2.4 | api 43.5k/s -> 1.8/s (C10a -> D06), 1.5/s in N; -47.7k pushes/s, about 1.5 Redis cores by the fit | delivered |
| CPUOPT10 #2 step 1 / R2 (one removal notice) | -38.5k pushes/s; Redis 1.0-2.0 | proxies' ignored key events 27.7k/s -> 0; notices 33-39k/s (36.0k in N); about -35k pushes/s, 1.1 Redis cores | delivered (count); step 2 open, approved |
| CPUOPT10 #4 (remember a withdrawn stream permission) | 10-20k fewer reads/s | MGET 34.5k/s -> 20.1k/s (N); withdrawn 8.5/s, remembered 1.5k/s; 11.8k/s find "missing" (95%) | delivered for withdrawn; missing open, approved |
| CPUOPT10 #20 / R3 (EVALSHA for the hot scripts) | -66 MB/s in; 0.4-0.8 | EVAL 105k -> 71k/s, EVALSHA 12.9k -> 48.4k/s (D06 -> D08), input -37 MB/s, about -0.34 cores; 0 fallbacks; N 61.0k / 57.3k | partly (about half the bytes) |
| CPUOPT10 #16 / R5 (HDEL of stale minutes only) | 0.3-0.4 | HDEL 10.3k/s at 30 µs -> 5.5k/s at 5.8 µs (N) | delivered (-0.28 command time) |
| CPUOPT10 #17 (heartbeat GETEX) | 0.6-0.7 connect + 0.35 Redis | GETEX 5.8k/s; EXEC 0.47 -> 0.15 cores | partly seen |
| CPUOPT10 #13 (balance check horizon) | 0.7-0.9 backends | 0.99 backends (12-03) -> 0.53 (12-13 sample) -> 0.36 (3-day mean to N); hits a call 615-644k -> 235k | partly: -64% backends, -63% hits a call; partial pages still 140-230k hits (inferred) |
| CPUOPT10 #10 (close round trips 12 -> 4) | PG 0.6-0.9 | close-path statements take half the time (waits); round trips per close are not separable in pg_stat_statements | not measured |
| cpu1213 #2 (payout fresh cache) | 1-1.5 + PgBouncer | payout statements 1,832 -> 768 calls/s, 1.38 -> 0.37 s/s, on CPU 0.6 -> 0.2; fresh hits 385/s of 410 reads | delivered (-1.0 backends) |
| cpu1213 #3/#4 (list reads; no parallel workers) | -300k hits/s; 1-2 cores | lists 3.41 -> 1.10 s/s, on CPU 1.5 -> 0.9; the network list 70.7 -> 24.5 ms; parallel-query waits (gather, worker shutdown) 2.0 -> 0.3 backends | delivered (about 2.3 backends of time, 0.6 of CPU) |
| cpu1213 #5 (network_client fillfactor 90) | non-HOT updates down | HOT 2.1% -> 37%; new-page updates 582 -> 38/s; dead rows 13.8M -> 0.19M | delivered |
| cpu1213 #1 (S1 drop without the lock storm) | removes 4 stalls/h | relation-lock waits 3.21 -> 0 backends; PgBouncer over 300: 10.4% (Q13) -> 1.3% (N), busy hour 5.4% -> 0.4% | delivered |
| cpu1213 #6 (checkpoint_timeout 10 min) | less WAL, fewer WALInsert waits | statements' WAL -16%, full-page images -22% per commit; WALInsert waits 1.35 -> 0.57; disk writes per commit -20% against Q13; CPU per commit unchanged | delivered for WAL and disk |
| CPUOPT6 E#4 (MinIO shards) + the move | 3-4.5 | MinIO 5.2 (C10a) -> 0.86 (N) | delivered |
| CPUOPT6 D#4 (connect connection churn) | 0.7-1.5 on edge-2 | new connections 37-56/s -> 0.2/s | delivered in count |
| Overall | | data hosts' busy: C10a 95.7 -> S14 89.0 -> N 91.5 (edge-2 60.0 at 44.0k commits/s; edge-5 11.0; edge-6 20.5); busy hour edge-2 84.7 -> 68.3 | |

- **Why edge-2's hour did not follow the statements.** The sample (the hour's cheaper first 20 minutes) shows 18% less
  backend CPU than 12-13; the hour as a whole cost the same per commit as Q13, with the surge after 23:40Z and the
  network_client vacuum's index passes in it. The busy hour shows the fixes clearly (-19% per commit).
- **Why Redis CPU did not fall with the pushes** (as in stage A): the pushes removed are worth about 2.6 cores by the
  fit, but the residual rose from +0.9-1.1 (C10a, D08) to +2.1-2.5 (Q13 on): node 6415's hard-exclusion check, ZMSCORE
  4.7k -> 11.5-14k/s, more scripts and clients.
- **Owner decisions since stage A, and whether N shows them:**

| Decision | Data-tier effect | Live in N? |
|---|---|---|
| Removal notices only to the holding process (approved to build) | about -26k notices/s to proxies (item 1) | no: not built yet |
| Stream-permission re-reads: remember "missing" 5 min, prune orphan hops (approved to build) | most of 11.8k MGET/s (item 3) | no: not built yet |
| Score export by digest (approved; merged server e994f6394) | text of up to 36k EVAL/s (item 4) | no: not in taskworker a6d10e40e |
| Payout-rule draw cost (approved; merged server a5f5eb63b) | proxy CPU only | no: not in proxy's SVC1215 server pin |
| Lighter hourly health rounds (approved) | fewer Mimir/Loki reads through edge-5's MinIO | possibly: MinIO requests 439 -> 204/s, not attributed |
| One shared exchange link per pair of connect processes | none here | rejected by design (one socket per pair puts backpressure per pair) |
| Forwarded-frame fast path; fewer or larger connect processes | none here | not approved now |

### 5. Opportunities

| # | Item | Cores saved | Effort | Risk | Status |
|---|---|---|---|---|---|
| 1 | Removal notices only to the processes that hold the client (step 2) | 1.5-3.0 | M | medium | approved, being built |
| 2 | Stop the keyspace `expire` events connect discards (29.0k/s) | 1.0-2.0 | S-M | low-medium | open |
| 3 | Stream-permission reads that find nothing (11.8k/s) | 1.0-2.0 | S-M | medium | approved, being built |
| 4 | Score export: scripts by digest; then plain SETs where safe | 0.1-0.2; then 0.4-1.1 | S (merged); M | low; medium | digest merged, not deployed |
| 5 | Hard-exclusion check off node 6415 | 0.3-0.6, and the busiest node | M | low-medium | open since CPUOPT3 E#4.7 |
| 6 | Net-escrow partial passes: read only the balances they test | 0.2-0.35 | S | low | follow-up to CPUOPT10 #13 |
| 7 | Statement time the counters do not explain (probe claim, evidence retention) | unknown, up to 1.6 | S to check | - | new; check first |
| 8 | Contract-lease read without its prune (R1) | 0.7-1.1 Redis | M | medium | waits for a benchmark |
| 9 | Payout cache: a longer fresh age | 0.1-0.25 | S | low | follow-up to cpu1213 #2 |
| 10 | The rest of the PostgreSQL list | 0.3-0.8 | M | as before | open |
| 11 | max_wal_size so 10-minute checkpoints hold in busy hours | WAL and disk, little CPU | S | owner | open |

**1. Removal notices only where they matter (CPUOPT10 #2 step 2; owner-approved, being built)**
- What: every connect and proxy process subscribes all 16 removal channels (`model/client_removed_notice.go:47-70`,
  published at :184-226) and reads every notice. Send each notice only to the process that holds the client.
- Evidence (N): proxies receive 26.5k notices/s and use 11; connect receives 9.5k and uses 66.
- Saving: 36k pushes/s, of which about 35.9k unused: 1.1 Redis cores (32 µs a push), 0.7 softirq, plus the
  receivers' read cost (proxy and connect agents): 1.5-3.0.
- Risk and test: a missed notice leaves a hosted device open until its idle timeout. Test: removing a client with and
  without a holder; only the holder's listener gets exactly one message. Effort M.

**2. Keyspace `expire` events nobody reads (open)**
- What: connect pattern-subscribes keyspace channels (sessions `connect/session_notifications.go:34-37`, peers, client
  close and recycle, stream hops) and drops `expire` events on arrival (`redis.go:743-752`, IgnoredKeyspaceEvents).
  Redis still pushes every one to every subscribed connect process.
- Evidence: 29.0k ignored/s in N (22.6k in S14; 40.8k on C10a). The sessions switch added about 6-8k/s.
- Saving: 0.9 Redis cores, 0.6 softirq, plus connect's drain: 1.0-2.0.
- How: count by pattern first, then set those keys' TTL once at creation (or refresh a companion key outside the
  pattern). Test: a TTL refresh of a subscribed key produces no push. Effort S-M.

**3. Stream-permission reads that find nothing (owner-approved: remember "missing" 5 min + prune orphan hops)**
- What: each resident reads each listed stream's permission every 30 s (`connect/stream_authorization.go:17`, :56;
  `model/stream_authorization_model.go:118`, MGET at :129). 95% of reads answer "missing".
- Evidence (N): missing 11.8k/s, live 150, not bound 442, withdrawn 8.5; remembered 1.5k/s; MGET 20.1k/s.
- Saving: about 1.0 Redis core and 0.25 softirq by the fit, plus connect's read cost: 1.0-2.0 if most stop.
- Test: a fixed-clock test where a missing stream is read once per 5 minutes and an unbound one every 30 s; MGET falls
  by about 10k/s. Effort S-M.

**4. Score export: digests, then fewer Lua calls (taskworker group's items 4-5)**
- What: each export write is a pipelined EVAL with its text (`model/network_client_location_model.go:707`, the modern
  scripts at `model/network_client_score_modern_publication.go:98-102`). Digests are merged (server e994f6394), not
  deployed. Then: plain `SET ... PXAT` where a write is far from its deadline and nothing can delete a newer value.
- Evidence: Redis command time excludes the text; text costs about 9 ns a byte (D06 -> D08); 12-25 MB/s of export
  text; EVAL 40.7 µs against SET 9.3 µs. The export's share of EVAL could not be confirmed per minute.
- Saving: 0.1-0.2 (digests, inferred); then 0.4-1.1 of command time (plain SETs, inferred).
- Verify after the deploy: `redis_commands_total{cmd="eval"}` falls by about the export's write rate and input bytes by
  12-25 MB/s; if EVAL does not fall by 30k/s, the export's share was smaller than counted and item 4's second step
  shrinks with it.

**5. The hard-exclusion check on one node (open since CPUOPT3 E#4.7)**
- What: every FindProviders2 candidate list is checked with one SMISMEMBER against `{provider_hard_exclusions}`
  (`model/egress_index.go:1325`, :1447), two members per candidate.
- Evidence (N): 642 calls/s at 434 µs (0.28 cores); node 6415 1.10 cores against a 0.54 median, 35.5 MB/s in.
- Saving: 0.3-0.6, and the busiest node's headroom. A process-local copy keyed by the publication generation (the set
  is published whole). Risk low-medium: an incomplete publication must still read as unknown.

**6. Net-escrow partial passes read every ended balance (follow-up to CPUOPT10 #13)**
- What: partial passes test only balances ended since the horizon but still page all non-current balances 10,000 at a
  time through `netEscrowNoncurrentOpenBalancePageSQL` (`model/subscription_model.go:706`, called at :604-607).
- Evidence: 3-day mean 235k hits and 190 ms a call at 1.9 calls/s: 0.36 backends, 447k hits/s.
- Saving: 0.2-0.35 backends if a partial pass reads only `end_time >= horizon` through an index on end_time and the full
  pass stays daily. First, two counter reads across one partial run to split partial from full pages (5 minutes with
  the forward up). Test: a partial pass reads no balance that ended before the horizon. Effort S.

**7. Statement time the counters do not explain (new; check first)**
- What: the probe claim (1.11 backends on a CPU against 0.16 s/s of finished calls) and the close-evidence retention
  batch (0.52 against 0.055; its index 249.5k hits/s against 13.4k from finished calls), in both samples. Not the
  retention's statement timeout (0 such stops in N).
- Next step: a per-backend look while it happens (pg_stat_activity's query start and state for these two query ids,
  aggregates only), and the PostgreSQL log's error counts for them. If the time is real and wasted, up to 1.6 backends.

**8-11.** R1 (the contract-lease read without its prune): 31.8k positive reads/s, EVALSHA 56.9 µs a call; 0.7-1.1 Redis
after a benchmark. Payout fresh age 5 min (`model/egress_index.go:450`) -> 15 min: the payout statements are now
0.37 s/s, so 0.1-0.25. The rest of the PostgreSQL list at N's sizes: the descendant walk 0.60 s/s (466 calls/s, 582
hits a call; an index for it 0.3-0.45), the probe-history aggregate 0.20 s/s (1.29M hits a call), debit journal 0.59
s/s, BEGIN already shares its round trip with `set local lock_timeout` (`db.go:1157`), so lazy BEGIN is smaller than
CPUOPT10's 1.0-1.4. max_wal_size: the owner's call (edge-2's disk is tight).

### 6. Checked and not worth it; not checked

- **Redis output bytes** (x4 since 12-13, a few nodes): little CPU on those nodes.
- **Sessions:** Redis 1.2k commands/s and part of item 2's events; PostgreSQL 0.21 s/s (the session-free check).
- **network_client's rarely scanned indexes** (child reap, idle top-level, inactive reap, retired child, top-level
  contract time: 0.0-0.1 scans/s each) serve periodic reapers; dropping one moves its reaper to a scan.
- **The reaper** 0.69 s/s (1.18 on 12-13), at the rate contracts come due.
- **WAL:** the 10-minute checkpoints cut the statements' WAL and full-page images; CPU per commit did not move.
- **Already declined:** PgBouncer over a Unix socket, edge-2 reboot options, Redis io-threads, connection-tracking
  bypass. Rejected by design: one shared exchange link per pair of connect processes (connect's).
- **Not checked:** the net-escrow page in N (forward closed); the export's share of EVAL; the PostgreSQL log (ssh to
  edge-2 is outside this study); MinIO's request types in N; the surge at 23:45-23:55Z (its source is the service
  groups'); per-process autovacuum CPU (no perf on edge-2); the 01:00Z export.

### 7. Raw outputs

Raw outputs and scripts are kept outside the repository, as in CPUOPT10.
## Appendix: every earlier CPUOPT finding, at a glance

Before this report, a table was built of every finding in CPUOPT2 to CPUOPT8, CPUOPT-KEEPALIVE, CPUOPT7-ORIGIN-DELIVERY, LBALTOPT1 and LBALTOPT2, CPUOPT10 and the 12-13 job reports. That is 298 rows. For each finding it records:
- its status;
- the commit that implemented it;
- whether that commit is in the running builds;
- what a later paper measured against what was expected.

It was built from git alone, read-only, on 12-14. Every commit marked implemented is an ancestor of the builds running in N.

| Papers | Rows | Implemented | Partly | Open | Declined by the owner | Superseded or obsolete | Other |
|---|---|---|---|---|---|---|---|
| CPUOPT2, CPUOPT-KEEPALIVE, CPUOPT3 | 90 | 36 | 12 | 18 | 6 | 10 | 8 |
| CPUOPT4, CPUOPT5, LBALTOPT1, LBALTOPT2 | 93 | 41 | 12 | 17 | 8 | 6 | 9 |
| CPUOPT6, CPUOPT7, CPUOPT7-ORIGIN-DELIVERY, CPUOPT8 | 63 | 31 | 5 | 19 | 2 | 4 | 2 |
| CPUOPT10 and the 12-13/12-14 reports | 52 | 25 | 1 | 18 | 2 | 0 | 6 |

"Other" covers host settings (applied or not), measurement-only items and code that shipped dark. A finding carried from paper to paper is one row under its first id. CPUOPT10 renumbered some CPUOPT7 items, so its part and CPUOPT7's overlap.

**Changed since the table was built (12-15):**
- One shared exchange link per pair of processes is **rejected by design**. That covers CPUOPT2 §3.3 step 4, CPUOPT3 #20, CPUOPT4 A§5.7, CPUOPT5 A§5.6, CPUOPT6 A#7 and CPUOPT10 #1.
- **Approved and merged, not yet deployed in N:**
  - CPUOPT10 connect 8a and 8c (the read deadline, the timer census);
  - #11 (the window estimate, connect ded096dc);
  - #2 step two (build A of 3);
  - the score export by digest (e994f6394);
  - the payout rule's draw cost (a5f5eb63b);
  - the warp units' poll (warp 321f971);
  - three new connect items: missing stream permissions, session hints, mint expiry.
- **Not approved now:** CPUOPT10 #6 (the forwarded-frame fast path) and CPUOPT2 §3.3 step 5 (fewer, larger connect processes).

**Still open from the older papers, with their latest size:**
- **From the older PostgreSQL list** (lazy BEGIN 1.0–1.4 on 11-23; now 0.3–0.8 with the rest):
  - the descendant partial index;
  - the debit flush naming its shard;
  - the health aggregate once per export;
  - fewer claim probes;
  - JIT off at its named sites;
  - the queue tables' analyze thresholds.
- **From Redis:**
  - the contract-lease read without its prune (CPUOPT7 R1, 0.7–1.1, waiting for a Redis benchmark);
  - the hard-exclusion set on one node (CPUOPT3 E§4.7);
  - backstop TTLs re-armed on every write (CPUOPT3 E§4.8);
  - publishing the shared sets only on change (CPUOPT7 R6).
- **From the proxy:**
  - the flow reaper visiting only due flows (CPUOPT7 P4, 0.2–0.3);
  - a pass's contract events built together (CPUOPT8 §8.1, 0.1–0.2);
  - `localclient.convert` without its JSON round trip (0.1).
- **Owner or host items:**
  - NUMA balancing off on the services edges;
  - the idle-balancing trial;
  - GOMAXPROCS trials;
  - fewer api processes;
  - the SRSO and `iommu=pt` host options on the Redis hosts.
