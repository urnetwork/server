# Profile-guided optimization (PGO)

The Go compiler reads `default.pgo` in a command's directory: `go build` uses `-pgo=auto` unless told otherwise, and so do the Makefiles and the release build. From that CPU profile it inlines hot calls and turns hot interface calls into direct calls, in our code, the standard library and the other modules. Only the compiled code changes. The program does the same.

connect has one, `cli/connect/default.pgo`. No other service has one yet (see "Other services").

## The current file

- Made from ten 30-second CPU profiles of connect, two processes on each of five edges, 2026-12-03 20:01–20:08Z (CPUOPT10). The build was 2026.12.3-1115054630 (server 50d2157cd, connect 40c26674), with 266k clients connected.
- 1.7 MB and 79,448 samples. Of the call-edge weight the compiler reads, 57.6% is outside our modules, and each of the three namespaces of our code (below) has 14.1%.
- It replaces the file of 2024-04-04. That one was a profile of a test, made on a Mac with the race detector on, and its names (`bringyour.com/...`) matched none of today's code.

## Measured

On this Mac (Apple M1 Max, arm64) on 2026-12-04, with the benchmarks of the connect package built three times: with no profile, with the old file and with the new one.

Wall time on a shared machine is too noisy for a few percent. Twelve interleaved rounds gave a geometric mean of -3.2% against no profile, with nearly every single result inside the noise. So the cost was counted as work instead: each benchmark ran N and then 2N iterations at GOMAXPROCS=1, and the difference in the process's retired instructions (`/usr/bin/time -l`) is the cost of N iterations. The table gives the median of four runs.

| Path (benchmark) | Instructions per operation, new file against none |
|---|---|
| exchange header gob decode, encode (`ExchangeHeaderDecodeGob`, `ExchangeHeaderEncodeGob`) | -8.7%, -11.1% |
| pooled send and receive (`SendPooledReceiveReadyReliable`) | -6.2% |
| resident transport send (`ResidentTransportSendReceivedReadyReliable`) | -6.3% |
| channel handoff (`ChannelHandoff`) | -6.1% |
| front TLS handshake (`FrontWhodisHandshakeTrace`) | -2.3% |
| payload accounting (`ResidentPayloadAccounting`) | -1.5% |
| H1 over TLS on loopback, production batching and single frames | -1.1%, -0.9% |
| exchange socket writes and reads (`ExchangeTcpWriteReadyBatch`, `ExchangeIOCallsBurst16Packet`) | -1.1%, -0.2% |
| message queue handoff (`MessageQueueHandoff`) | +0.7% (cycles -8.7%) |
| geometric mean of these 12 | -3.8% (-4.1% against the old file) |

- Seven more benchmarks are left out. Their counts vary from 6% up to 2.6 times between runs, because timing decides how much they batch or wait.
- The old file did almost nothing for today's code. 82% of its call-edge weight is race-detector and macOS code. On these benchmarks it counts the same as no profile.
- This Mac cannot show two things. The Linux runtime's waits (futex, epoll) match only on Linux, and the scheduler is a quarter of connect's CPU. Only amd64 gets the compiler's alignment of hot loops.
- Inferred for Main: 1-3% of connect, which is 1.3-3.8 of its 126.4 cores (CPUOPT10 estimated 0.8-2.7). The paths above gain 1-11%, and a quarter of connect is kernel time that no compiler change reaches. A trial on one block measures it.

The build (linux/amd64, the Makefile's command, an empty build cache, 8 jobs on this Mac):
- A cold build takes 52 s with the old file and 52 s with the new one. A rebuild after a one-line change in the connect package takes 5 s with either.
- The binary grows 0.56 MB (0.4%), and its code (`.text`) grows 0.8 MB (1.9%).
- It is reproducible. Two builds from two directories, each with its own empty cache, gave the same bytes and the same build info, with `-pgo=default.pgo`.
- api, taskworker, proxy, gossip and mcp, built from main and from this change without VCS stamps, are identical.

How:

```
go test -c -pgo=off -o off.test ./connect
go test -c -pgo=$PWD/cli/connect/default.pgo -o new.test ./connect
cd connect
# WARP_ENV=local without an attestation: the test environment refuses every PostgreSQL and Redis dial
WARP_ENV=local /usr/bin/time -l ../new.test -test.run '^$' -test.bench '^BenchmarkExchangeHeaderDecodeGob$' -test.benchtime 40000x -test.cpu 1
```

Run each benchmark with N and 2N iterations, alternate the binaries, and compare the instructions retired.

## One file for checkouts and for the nightly

The compiler matches a profile to code by function name. The nightly release build moves our modules to a year path: `github.com/urnetwork/server` becomes `github.com/urnetwork/server/v2026`, and so do connect, glog, quic-go, goidenticons, proxy, userwireguard, sdk and sn. A build from a checkout keeps the plain paths. A profile in one form gives the other build nothing for our code.

So `cli/pgoprofile` names our code in three namespaces:
- `source`, the plain names. These samples are the merged captures. Year paths in their names are removed.
- `v<year>` for the year of the newest capture and the next. These samples are copies of the call edges the compiler counts that touch our code, one sample per edge, renamed into that year's path.

A build has its names in exactly one namespace and finds nothing in the others. It reads the same edges with the same weights as a profile in its own names alone. Only the total weight grows, and the compiler uses the total to cut off its hot edges (the top 99% of the weight). Against a profile in one namespace, every hot edge stays hot. A few hundred more edges with one sample each also become hot (on 2026-12-03, 1,007 for a checkout and 495 for the nightly), because the cut falls inside the tie of one-sample edges. `internal/pgoprofile` checks the equivalence on 200 generated profiles, and checks its reading of a profile against the toolchain's own (`go tool preprofile`).

The compiler reads only the two leaf-most stack frames of each sample, with their inlined lines (Go 1.27). The file keeps the full stacks anyway, so a later toolchain that reads more finds them there.

## When to refresh

- After a change that moves where connect spends its CPU, such as a new exchange link or a new frame path. Otherwise every three months.
- Before the newest year the file names ends (2027 for the current file). The first nightly of the next year uses a year path the file does not have. A build from a checkout still matches, so no test notices.
- When `go test ./cli/connect` fails in `TestDefaultPgoNamesThisBuild`.

An old profile does no harm. Its call sites that moved simply stop matching, and the gain fades.

## How to refresh

1. **Capture.** Take ten 30-second CPU profiles of connect: two blocks on each of five edges, at an ordinary or busy hour, from the build that runs everywhere. On Main, follow the operations notes for captures there (one process at a time).
   - connect serves pprof on the host's loopback only (`internal/loopbackpprof/listener.go`). Read the block's port from `urnetwork_connect_pprof_port{host="<host>", block="<block>"}`. On the host: `curl -s 'http://127.0.0.1:<port>/debug/pprof/profile?seconds=30' -o /tmp/connect-<host>-<block>.cpu`.
   - Copy the files off the host and delete them there.
2. **Build the file.** `go run ./cli/pgoprofile -out cli/connect/default.pgo <files>`. It prints each input and the share of each namespace. It refuses an input that is not a CPU profile or has no function start lines. `-years` names other years.
   - Do not merge with `go tool pprof -proto`. It rewrites the names of generic functions (`hmac.New[go.shape.interface { BlockSize() int; ...}]` loses its parentheses), so the compiler no longer matches them.
3. **Check.** Run `go test ./internal/pgoprofile` and `go test -run 'DefaultPgo|MakefileKeepsDefaultPgo' ./cli/connect`.
4. **Measure.** Run the connect benchmarks with the old file and the new one, as "Measured" says.
5. **Check that the build is reproducible.** Build twice with the Makefile's command, from two directories with two empty build caches. The binaries must be identical, and `go version -m` must show `-pgo=default.pgo`. With `-trimpath` the build records only the file's name, not its path.
6. **Commit** the file alone, with the capture time, the build and the processes in the message.

To look at the file: `go tool pprof -tagfocus=pgo_namespace=source -top cli/connect/default.pgo` shows the merged captures alone. Its names of generic functions are shortened on screen only.

## Rolling out a new file

- A merged file reaches every connect block with the next nightly. Nothing else changes: no other service reads it, and none links the profile code.
- To see the gain before that, build connect from the branch, run it on one block, and compare its cores per client and per million frames with its neighbours' over the same hours.
- To undo, deploy the previous build, and revert the file so the next nightly does not bring it back.

## Other services

api, taskworker, proxy, gossip and mcp have no profile. The CPUOPT10 recordings of them are `perf` stacks: function names without lines or start lines, which the compiler cannot use. None of these services serves pprof.
- The cheapest way to get profiles: the same loopback pprof listener as connect's, in each service, taken like step 1.
- Then `go run ./cli/pgoprofile -out cli/<service>/default.pgo <files>`, and a guard test like `cli/connect/pgo_test.go`.
- proxy is the one worth it first: 58 cores on 2026-12-03, against api's 18.5, taskworker's 10.3, and gossip's and mcp's 0.5 each.
