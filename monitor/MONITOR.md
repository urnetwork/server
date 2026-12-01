# MONITOR.md — monitor service design

A service that runs in a loop and executes automated analysis against a
production environment to detect issues affecting product reliability. It
**detects**; it does not diagnose root causes and it does not fix. Its output
is an issue "ticket": a detailed textual summary of what was observed vs the
baseline that was expected, pinpointed with real table names, key names,
index names, service names, host names, program names, and observed values.
Tickets are handed to a separate specialized system that diagnoses and
iterates on the production environment until the issue is fixed.

The signal catalog — WHAT to measure, HOW, healthy/broken bands — lives in
SIGNALS.md (this directory). This document is the architecture of the program
that encodes those signals as automated probes.

Related: RUN-MAIN.md (continuous root-cause agent harness), ../FOLLOWUP.md
(historical deferred work), SIGNALS.md §7 (the alert emission spec this service
implements). Current open items and their corrections belong to the chained
run ledger described in RUN-MAIN.md; the historical checklist is not live
authorization to execute its operational or architectural proposals.

Root-cause agents can use [DEBUG.md](DEBUG.md) as the debugging technique
catalog, including synchronous reproductions of asynchronous production work.

The current CLI emits active Alerts, not ticket lifecycle events. It renders
each eligible alert batch as Markdown or JSONL on stdout; stderr carries
diagnostics. In continuous mode it can also post one Slack message per alert
transition (§3.6). The private legacy ticket manager and console emitter remain in
the package but are not wired into this CLI. Healthy findings are filtered
before alert emission. The current CLI does not emit an all-probes heartbeat.
Silence is not recovery. Confirm recovery from direct healthy observations and
the applicable verification window, and record that evidence in the run ledger.

---

## 1. Principles

1. **Detect, don't diagnose.** A ticket says *that* something is wrong and
   *exactly what was observed*; the causal chain is the downstream system's
   job. The monitor still runs the cheap evidence-collection steps from the
   SIGNALS.md playbooks (§5) when a signal trips, because evidence gathered
   at detection time (a 30s idx_scan delta, the error text of a failing
   task) is often gone by diagnosis time.
2. **Deterministic probes.** Every signal is coded Go: a query/command, a
   band, an evaluator. No LLM in the detection loop — reproducible, cheap at
   60s cadence, and its own load on prod is bounded and predictable.
   (An LLM enrichment stage over collected evidence is a possible later
   addition, outside the loop.)
3. **First, do no harm.** The monitor observes an environment that is
   sometimes melting down. Every pg session sets `statement_timeout` and
   `default_transaction_read_only = on`; every ssh command has a hard
   timeout; per-resource concurrency is capped (max 1 in-flight diagnostic
   battery per host); a probe that times out is *recorded as an observation*
   (often the strongest signal — e.g. a hung redis PING), never retried hot.
   The monitor never mutates the monitored systems.
   Durable task identifiers are correlation material, not alert content: a
   probe may use an exact identifier in memory to join PostgreSQL and log
   lifecycle records, but `Alert`/Markdown emits only a correlation boolean,
   task family, duration, lifecycle timestamps, executor, and bounded error
   class. The identifier must be obtained separately through a protected
   operator lookup before any authorized mutation.
4. **Baseline over threshold.** Static bands from SIGNALS.md are the floor,
   but the strongest detections are deviations from *learned normal* ("a ton
   of table-scan queries when normally we don't have that"). The monitor
   keeps its own local history to compute trailing medians and same-hour
   bands. Its state store must be independent of everything it monitors.
5. **Measure directly from the source of truth.** Deployment state comes
   from the warp logs (journalctl) and docker container status on the edge
   hosts themselves — not from a side-channel feed or a dashboard. The same
   rule everywhere: pg state from pg_stat_* on the primary, redis state from
   the nodes' own INFO/CLUSTER NODES, host state from the host. Dashboards and
   inferred aggregates are not probe inputs. The narrow exceptions are §2.12,
   §11.20 and §11.6a:
   Go runtime counters are emitted by the process itself and queried from
   Mimir with host/block/instance identity plus a 90-second freshness bound,
   because `/proc` RSS cannot distinguish allocated Go heap from retained
   pages. `HeapAlloc` can include unreachable objects awaiting the next GC;
   it is still the direct allocator/collector pressure signal, not a claim
   that every sampled byte remains reachable. The Mimir-continuity probe tests
   the metric store itself with the raw range of an always-emitted build-info
   control; it never treats a dashboard rendering or traffic aggregate as the
   signal. The MinIO probe (§11.6a) reads MinIO's own v3 drive, usage, quota
   and request series from Mimir with the host's inventory identity and a
   180-second freshness bound. MinIO's metrics endpoint is authenticated, and
   its bearer token, like the root `mc` alias, stays root-only on the MinIO
   host; the monitor holds neither.
6. **Identity, not volume.** Dedup key = (signal id, class, target, frame)
   per SIGNALS.md §6. Rate is reported; volume is never severity. The current
   cadence gate deduplicates an identity within a batch, counts its consecutive
   failing executions, and emits repeated eligible active Alerts. It does not
   emit an in-place ticket update or an automatic resolution (§7).
7. **Aggregate + individual, always both** (§6.3). Per-node redis probes,
   not just cluster_state; per-query-id pg breakdowns, not just counts.

## 2. Topology and access

The monitor is deployed with special permissions: it can ssh into any host
in the environment as the `monitor` user and run commands — psql on the db
host, redis-cli on the redis hosts, top/ss/dmesg/journalctl/docker anywhere.
ssh authentication is delegated to `~/.ssh/config` (host → IdentityFile),
assumed set up on whatever runs the monitor; no key material lives in
`vault/<env>/monitor.yml` — it carries only the login user, host roles,
operator-disabled state, overlay IPs, redis ports, the optional Slack
alert webhook (`alerts.slack_webhook_url`, a credential; §3.6), and the
optional pager event endpoint (`alerts.pager_webhook_url`, a credential;
§3.6).

**ssh-exec is the universal transport.** Every command in SIGNALS.md is
written as a run-on-the-host command, and that is exactly how the monitor
executes them: `ssh monitor@<host> '<command>'` with stdin for payloads
(SQL batteries; secrets on stdin line 1, never argv). This has three
consequences:

- The monitor works from anywhere that can reach the hosts' ssh: the LAN
  (deployed) or the VPN overlay (local development on a workstation, where
  LAN IPs like 192.168.51.x are NOT routable but 172.28.208.x is). Address
  selection is a config knob, not an architecture change.
- No pg/redis client libraries needed for the remote side; psql/redis-cli
  on the hosts are the client. Output is parsed (psql `--csv -t` with a
  structural CSV decoder for machine-readable rows; `INFO`/`CLUSTER NODES`
  are line protocols). Embedded newlines, pipes, and quotes remain inside the
  PostgreSQL cell that owns them; malformed or unterminated CSV fails closed
  as an observation error.
- Direct TCP connectors (pgx to 5432, go-redis to nodes) are a later
  in-LAN optimization behind the same connector interface, not a
  requirement.

**Host tools available on the monitor machine** (assume present): `by-ip
<host>` resolves an inventory host name to its address; `by-pass <host>
by` returns the sudo password for that host; and `warpctl` — in particular
`warpctl logs <env> <service> [<blocks>...] [--query=] [--since=]
[--limit=] [-f]`, which streams a service's logs fleet-wide from one
command (the transport for the always-on log tail, §3.7) and `warpctl ls
versions <env>` (the publish side of the deploy clock). Two consequences: (1) the
monitor can resolve addresses via `by-ip` instead of storing IPs, so
`monitor.yml` need only carry host names + roles (the overlay/LAN IPs become
a fallback); (2) commands that need root — `docker ps` for deploy state
(SIGNALS.md §8), `dmesg`, some `ss`/`journalctl` — run under sudo with the
password fed via `sudo -S -p ''` over ssh **stdin**, never argv:
`by-pass <host> by | ssh <host> "sudo -S -p '' docker ps ..."`. The control-
plane clock (§9) reads deploy state this way — the running container image
tags on the edges, not git.

The monitor has full vault + config access (the standard WARP_HOME
resolvers) and reads every shared fact from its source of truth rather than
duplicating it: pg credentials from `vault/<env>/pg.yml`, redis credentials
from `vault/<env>/redis.yml`, the Grafana datasource-probe credential from
`vault/<env>/grafana.yml`, optional read-only mobile-reporting credentials from
`vault/<env>/google-play-reporting.json` and
`vault/<env>/apple-reporting.yml`, and host LAN IPs from
`config/<env>/settings.yml` routes. Public edge IPv6 identities come from the
first active version in `vault/<env>/services.yml`; historical versions are
never probe targets.
`vault/<env>/monitor.yml` (§7) carries only what exists nowhere else: the
monitor ssh identity, host roles, explicit operator-disabled state, overlay
IPs (local dev), redis port layout, and the Slack alert webhook that the
monitor and Grafana's default contact point share. The pg path has one special rule from
the 2026-07-17 incident: diagnose on **direct 5432**, never through
pgbouncer 6432 — but *also* probe 6432 cheaply, because "6432 queues/dies
while 5432 connects instantly" is itself a documented discriminator
(SIGNALS.md §4 query_wait_timeout).

## 3. Architecture

```
                 ┌────────────────────────────────────────────┐
                 │ scheduler (per-probe cadence, jitter,      │
                 │ per-host concurrency caps, hard timeouts)  │
                 └───────────────┬────────────────────────────┘
                                 │ runs
   ┌─────────────────────────────▼─────────────────────────────┐
   │ probes (one per SIGNALS.md signal)                        │
   │   tier-0: 60s   tier-1: 5m–1h   daily: stats-landmine etc │
   └───────┬───────────────────────────────────────────────────┘
           │ via                       on trip │
   ┌───────▼────────────┐      ┌───────────────▼───────────────┐
   │ connectors         │      │ escalation batteries          │
   │  sshExec (universal│◄─────┤ (playbook §5 evidence steps,  │
   │  transport)        │      │  run once per trip to enrich) │
   │  pgQuery, redisCmd │      └───────────────┬───────────────┘
   └───────┬────────────┘                      │
           │ observations                      │ evidence
   ┌───────▼──────────────────────────────────▼────────────────┐
   │ evaluator: static bands + learned baselines, hysteresis   │
   │ (N consecutive executions, per-probe sustain)            │
   └───────────────────────────┬───────────────────────────────┘
                               │ findings
   ┌───────────────────────────▼───────────────────────────────┐
   │ cadence gate: identity dedupe + sustain                  │
   │ active Alerts, renders SIGNALS.md §6b shape               │
   └───────────────────────────┬───────────────────────────────┘
                               │ emits
   ┌───────────────────────────▼───────────────────────────────┐
   │ CLI handler: Markdown or JSONL batches on stdout          │
   └───────────────────────────────────────────────────────────┘
   baseline store: local disk (history ring per metric) — independent
   of pg/redis so it works precisely when they don't
```

### 3.1 Signals

One reusable `Signal` per automated SIGNALS.md check is registered by
`NewSignals`. Each catalog section declares a short semantic `Probe:` key;
`contract-rate`, for example, lives in `signal_contract_rate.go` and has a
synthetic failure in `signal_contract_rate_test.go`. The Go file comments its
source section (`SIGNALS.md §1.1`). The registry test enforces the catalog key,
semantic filenames, source comment, and registration together.

```go
type Signal interface {
    Number() string
    Key() string
    ID() string
    Name() string
    Cadence() time.Duration
    Run(context.Context, SignalSettings) (Alerts, error)
}
```

`SignalSettings` contains environment inventory, canonical feature state used
to classify feature-owned work, PostgreSQL settings, SSH users and identity
paths, timeouts, state directory, and an injectable `SignalSource`. Production
uses the read-only SSH transport; every synthetic
test supplies a source with deterministic PostgreSQL, Redis, host-command,
local-command, and raw TCP-exchange output. An `Alert` carries stable identity
plus symptom, mechanism, baseline, observed values, evidence, action,
verification, and playbook fields. `Alert.Markdown` and `AlertsMarkdown`
render the same value as a detailed human-readable alert file;
`WriteAlertsJSONL` emits the ordered structured values one alert per line.
Task-oriented synthetic failures also assert that every seeded identifier is
absent from the rendered Markdown, while exact internal lifecycle correlation
still selects the correct attempt and executor.

Probes are cheap by construction: tier-0 is five queries/commands per 60s
tick (SIGNALS.md §1 — contract rate, canaries, idle-in-tx/active split,
cluster state + per-node PING, log-class rates). Expensive collection (the
keyspace family histogram §3.3, EXPLAIN with real params) happens only in
escalation batteries or on daily cadence.

### 3.2 Escalation batteries

When a probe trips, the matching playbook's *evidence steps* run once,
automatically, before the ticket is emitted — detection stays cheap at
steady state, tickets arrive pre-loaded with the measurements a diagnostician
would run first (and which are perishable). Mapping:

| trip | battery (from SIGNALS.md) |
|---|---|
| active-pileup | group actives by query_id; 60s pg_stat_statements counter delta for top ids; 30s idx_scan delta on implicated tables; pg_stats n_distinct on known flag columns (5.8 steps 1–3) |
| canary-dead / task-parked | reschedule_error text of every failing task; claim_time freshness vs release_time (1.2) |
| node-unreachable / cluster-state | CLUSTER NODES parse (fail/noaddr list); ss -lnt Recv-Q on the node's port; top snapshot of the process (5.2 signature set) |
| node-mem-* | INFO memory dataset-vs-clients split; CLIENT LIST top omem; on skew: family histogram on that node (3.1–3.3) |
| contracts-collapse | shape classification (cliff/sag/ramp per 1.1); canary states; open-set count (2.6); last control-plane event age |
| oom-writes | node attribution from error text; that node's INFO memory (5.4) |
| new-panic-frame / log classes | rate + distinct target set + one full sample line (§4) |

Batteries are bounded: one battery run per identity per cooldown window, and
they respect the same read-only/timeout budget as probes.

### 3.3 Baselines

Two layers, evaluated together:

- **Static bands** from SIGNALS.md — always active, the floor. Encoded next
  to each probe (healthy band, broken threshold, sustain duration).
- **Learned baselines** — a local time-series of every probe metric
  (60s-resolution ring, ~14 days). Supports: trailing-hour median (contract
  rate is a daily cycle — compare to trailing median, not a constant, per
  1.1); 7-day same-hour band; per-function finished_task duration p95
  (task-duration-regression); week-over-week redis family counts;
  step-change detection (connected_clients +50%/10min).

Persistence: flat append-only files per metric under a state dir (local
disk), loaded on start. Missing/short history degrades gracefully to static
bands only. Nothing about baselines touches pg or redis.

### 3.4 Evaluator

- **Hysteresis:** each threshold carries its sustain requirement from §7
  ("for 2 min" = N consecutive failing executions at the probe's cadence).
  `Sustain` defaults to one; classes configured for immediate paging remain
  immediate. `PageSustain`, where specified, controls escalation separately.
- **Shape awareness** where SIGNALS.md demands it: contract-rate cliff vs
  sag vs ramp (1.1) — a ramp during recovery suppresses re-alerts; open-set
  spot values during a drain don't re-page (2.6: alert on sustained rise).
- An identity absent from a completed alert batch loses its failing streak;
  that is an internal sustain reset, not emitted evidence of target recovery.
- **Legacy lifecycle only:** the private ticket manager has automatic
  resolution. The current CLI does not invoke it. Neither path implements the
  previously described reopen cooldown/flap counter. Require direct healthy
  observations for §6.8 recovery confirmation.

### 3.5 Legacy ticket model

The following lifecycle and historical rendered example describe the private
legacy ticket manager, not the current CLI's Alert output. Current structured
Alerts and their Markdown rendering are described in §3.1; they carry action
and verification details but no OPEN, UPDATE, or RESOLVE event kind.

Identity: `(probe id, class, target, frame)` — e.g.
`(logs/dial-timeout, dial-io-timeout, 192.168.51.193:6389, -)`. One open
ticket per identity. Lifecycle events: OPEN, UPDATE on subsequent broken
findings, and RESOLVE after the legacy healthy-tick window.

Rendered shape = SIGNALS.md §6b, with baseline made explicit:

```
TICKET pg/active-pileup OPEN 2026-07-17T12:41:03Z tier=page env=main
SYMPTOM   pg (by-us-fmt-5-edge-2) active client backends = 387 sustained 4m
          (threshold > 100 for 2m)
BASELINE  active 2–6 at this hour over trailing 7 days; lifetime means of the
          implicated queries 0.7ms / 1.2ms
OBSERVED  top query_ids: -8886165072987082751 = 186 backends,
          -9081667096631174736 = 159; 92% wait_event '-' (on-CPU); host load
          490 on 96 cores; pgbouncer 6432 killing queued clients with
          query_wait_timeout while direct 5432 connects in 40ms; current
          per-call means (60s counter delta): 4,588ms / 3,548ms
EVIDENCE  transfer_contract idx_scan 30s delta:
          transfer_contract_pair_open_create_time = 0,
          transfer_contract_open_payer_network_id_transfer_byte_count = 916;
          pg_stats transfer_contract.open n_distinct = 1 (MCV {f}@1.0);
          open-contract count 699,045 rising
CONTEXT   last control-plane event: none in 6h (no deploy/restart)
PLAYBOOK  SIGNALS.md 5.8
```

Every ticket carries: identity, tier, environment, the observed values with
real names, the baseline it violates and where that baseline came from
(static band vs learned), perishable evidence from the battery, last
control-plane event age (§6.4), and the SIGNALS.md playbook pointer. No
remediation instructions beyond the playbook reference — fixing is the
downstream system's specialization.

### 3.6 Emitters and self-health

```go
type AlertHandler func(ctx context.Context, signal Signal, alerts Alerts) error
type SignalExecutionHandler func(ctx context.Context, signal Signal, execution SignalExecution) error
```

### Optional scheduler invocation evidence

Optional scheduler invocation evidence is a monitor utility, not an implemented
health probe. `-invocation-witness-output` opts a future continuous CLI launch
into a new private 0600 sidecar under a private directory, using validated
same-process startup identity and the selected key/number/cadence digest. A
settings-witness identity already present at startup is reused. Disabled default
performs no witness I/O or discovery. One record is at most 4096 bytes; each
launch permits at most 512 MiB and 1,000,000 records. The first write, bound,
identity-association or close error disables only the witness and emits one fixed
safe diagnostic; it must not cancel the monitor, skip a Run/handler, change a
source error/panic/cadence, retry, rotate or truncate. Regular-file writes have no
wall-clock or fsync-durability guarantee.

`dispatch_begin` is the post-admission wrapper's pre-call boundary, not proof the
callee or Check body entered. A matching `run_return` proves only that exact
Signal.Run returned; returned-nil is not healthy, target/source completeness,
child/backend completion, or scheduler due/enablement evidence. Empty and
held-only results also receive invocation records; gate state is not persisted.
A canceled parent's nil return is explicitly nonaffirmative. Missing, torn,
unpaired or refused records leave coverage UNKNOWN, never stalled. Process/run
and selected-key binding is not a full custody attestation or proof all171
registered keys were selected, enabled, due or contacted. Native and effective
configured cadence fields are policy context; elapsed dispatch time includes
witness overhead. Preserve standing-drain exemption and post-handler waits.

The current CLI supplies a `SignalExecutionHandler` to `RunExecutionLoop`,
which schedules exactly like `RunLoopWithOptions`. A `SignalExecution` carries
the gated alerts an `AlertHandler` receives, the alerts the cadence gate still
holds below their Sustain, and whether the execution failed. The handler
writes each nonempty set of gated alerts to stdout in the selected Markdown or
JSONL format. Stderr is diagnostic
output, not a second machine-readable ticket-event channel. The legacy console
emitter's lifecycle JSON and the historical webhook/PR proposals are not
current CLI capabilities; sinks other than the Slack notifier below remain
deferred. The fixed-schema `monitor-log-reconcile ` diagnostic receipt
described below is bounded collector evidence, not an Alert, ticket event, or
all-probes heartbeat.

**Slack transition notifier** (`alert_slack.go`, owner decision 2026-10-14).
In continuous mode the handler also gives every gated execution, empty ones
included, to a notifier that posts to `vault/<env>/monitor.yml`
`alerts.slack_webhook_url`, the webhook Grafana's default contact point uses
(`bringyourctl grafana reconcile-alerting`). It posts one concise message per
transition of an incident keyed by (signal id, class, target), frame excluded
per SIGNALS.md §7: raised, escalated once to PAGE, and cleared after two
consecutive complete runs of every signal that reported it in which nothing
observed it. An alert the gate holds below its Sustain, as it does for the
first runs after a one-run dip, is still observed. A run is incomplete, and
clears nothing, when it failed or carries an unobservable alert, gated or
held. It also resets that signal's accumulated absence streak; complete
observations separated by an incomplete run are not consecutive. Other
signals' recovery streaks are unchanged. Every signal's unknown state is unobservable: `alert_classes.go`
classifies every alert class the monitor emits as visibility, an unknown
state reported in place of an incident (`cannot-observe`, every
`*-unobservable`, `pg-cpu-unavailable`, `host-metrics-missing`, the
`*-schema-unavailable` classes and more), or incident, and a test fails for a
class it leaves out. Probe `monitor/visibility`, the provider, PG sample,
settings-generation and crash-report visibility alerts, the proxy public path
without an allocation, and the `monitor/host-scope` partial alert in a run
with blocked hosts (not the configured exclusion settings freshness reports
every run) are unobservable too. The classification errs toward visibility.
A persistent unknown state, such as service-load's
`*-capability-unobservable` during a rollout, keeps that signal's other
incidents from clearing until it resolves. Accept filters let unobservable
findings through, so the shared redis memory probe's `redis/node-mem`
`cannot-observe` also appears under redis-connections and redis-buffers. See
SIGNALS.md, the cadence-mode `Sustain` note before §1. A clear says the
incident is no longer reported, not that it recovered.

State is process-local, so a restarted watcher, or a handoff candidate,
re-announces every active alert. The raises from each signal's first Sustain
complete runs, within the start window, which is where such alerts first pass
the gate, are folded into one `[ACTIVE AT START] N incident(s)` digest, pages
first. A digest posts two minutes after its first raise, at once when it gains
a page (a page raise or the escalation of an incident it holds), and at exit.
Failed runs do not use up a signal's start window, but the window closes 30
minutes after start, or after three cadence floors when that is longer (45
minutes with `-min-probe-cadence=15m`): a signal that fails for hours posts
its first complete run's raises one by one. A clear of a digest incident
posts the digest first. An at-start raise carries its incident's latest
state, so a transition of that incident still held for the summary is
dropped rather than posted after the digest. Later raises post one by one.
With the 15-minute floor, expect a digest for each startup wave that has
incidents: one a few minutes in for the standing logs, then one about two
minutes after each Sustain round of the active probes. The PG query
sample's configured-off state (no sample flag) is never posted.

Messages are capped at 10 per sliding minute. Transitions over the cap, or
refused by a full queue, are held for one summary that names them, incidents
with a page first, 20 lines and a count of the rest. Posts never block the
handler: a bounded queue feeds one sender that spaces posts by a second. A
summary or digest the full queue refuses keeps its content for the next try.
A post that Slack refuses with a 429 or a 503 is retried once after Slack's
Retry-After (1 s without one, at most 30 s); only the sender waits. A timeout
or another 5xx is not retried, because Slack may have taken the post. A
message that fails is undelivered: once a post succeeds again, one
`[UNDELIVERED] N message(s) queued between T1 and T2 failed to post` message
lists them, though some may have reached the channel. Without a new message,
the sender tries that report itself at most once a minute, and once more at
exit. At exit the CLI first restores default signal handling, so a second
Ctrl-C or SIGTERM ends the process at once, then drains the notifier for up
to 15 s; one stderr line counts what the deadline abandoned, and another the
undelivered messages never reported. Message text gets the same address
scrubbing as stdout and stderr. Two overlapping watchers both post; there is
no poster lease.

An empty webhook disables the notifier with one stderr line at startup;
`-slack-alerts=false` disables it for a watcher that must not post. `-once`
never posts. The webhook is a credential: it is never logged or put in a
message, and post failures are logged as a fixed class (net/http errors embed
the URL), once per run of failures. A changed webhook makes a running posting
watcher's settings stale (§1.6 settings freshness). A watcher that never posts
leaves the webhook out of its compared settings, so a rotation does not make
it stale.

**Pager notifier** (`alert_pager.go`; the sidecar design's §19.8, D-OPS-9 and
owner decision 143). With `-pager-alerts`, off by default, the continuous
handler gives every gated execution, empty ones included, to a second
notifier first, so a stdout or Slack failure cannot hold a page back. It keeps
the Slack notifier's incident rule on its own state, and pages only an
incident at PAGE whose class has a row in `page_classes.go`, §19.8's page
classes: a set at risk or a cluster refusing writes, the Postgres primary
down, 2% of a 30-day budget burned in an hour, P0 past the write budget's
refill, and a file-cluster key held over a minute. Every other PAGE stays on
Slack, and a WARN never pages. A page triggers when its incident reaches PAGE
and resolves when the incident clears, so a run that failed or could not
observe ends no page. A page leaves the site, so it carries its class, the
time, the environment, an opaque dedup key (a hash of the environment and the
incident identity) and its row's fixed condition and action, and never a
target, symptom or evidence: those stay on stdout and Slack. Handle never
waits on the network. One sender (`pager.RetrySink`) keeps one slot per key,
so a long outage or a flapping incident cannot grow it past the open
incidents, and retries each event until the service takes it, backing off
from 1 s to 30 s; while it cannot, a `pager-sink-failing` WARN stands on
Slack, and it clears once the service takes a page again. A restarted
watcher re-raises its open incidents under the same keys, which the service
deduplicates. Acknowledgment and the second person's page after 30 minutes
belong to the pager service (plan-OPS-pager-service); `pager.FakeSink` models
them for FS-50's tests. The endpoint is vault `monitor.yml`
`alerts.pager_webhook_url`, a credential handled as the Slack webhook is, and
compared in a paging watcher's settings. Until the service is chosen and the
sidecar design's §2.8 lists it, the sink takes only a loopback endpoint: any
other leaves the watcher unable to page, which it says on stderr and as a
standing Slack WARN. At exit the pager drains for up to 15 s before Slack
does, since its warn travels through Slack.

Self-health: the monitor distinguishes three states per target — *healthy
observation*, *broken observation* (ticket about the target), and *cannot
observe* (ssh unreachable / command timeout → a `monitor/visibility` ticket
naming what is now unmonitored, because blindness during an incident is
itself urgent). There is no current "all probes ran" output. A live process,
growing stdout, or one healthy probe does not establish complete observation
coverage. Retain the durable session, reconcile the expected standing tails,
and verify every selected probe's full cadence as required by RUN-MAIN.md.

### 3.7 Log tailers — the always-on collectors

Logs are a first-class signal (SIGNALS.md 1.5): the monitor tails ALL
services AT ALL TIMES looking for error signatures. Unlike cadence probes,
a tailer is a standing collector: one long-running `warpctl logs <env>
<service> -f` per service, each line classified against the SIGNALS.md §4
taxonomy as it arrives. A connected external WebSocket is not a completeness
proof: Loki can ingest an older source timestamp behind an already-advanced
cursor, and an internal gRPC tail backend can fail while the external stream
stays open. Each tailer therefore also runs a bounded two-minute range
reconciliation every 45 seconds. Each logical query supplies one exclusive
`--until` cutoff to all Warpctl aggregate, block and continuation reads.
The cutoff equals the original lower bound plus two minutes. Coverage
freshness ages from that cutoff. Two-window recovery requires overlapping
source intervals and advancing, timely completions. Exact fingerprints make alert-relevant
overlap idempotent; ordinary lines are not retained. Per
minute, each tailer folds its counts into
findings — (class, target ip:port, innermost frame) identity, rate, one
sample line — through the same active-Alert path as every other probe.
Unmatched error-shaped lines at rate are reported as class `novel` (new
panic frames and unseen failure modes are exactly what a fixed taxonomy
misses). Tailer self-health: a tailer that exits or goes silent while its
service is running restarts with backoff and raises `monitor/visibility`
if it cannot stay up. Failed, stale, or truncated reconciliation raises the
independent `tailer-reconcile` visibility class, because a connected process
does not prove complete contents. Producer-declared timestamp skipping also
fails every aggregate, block, or continuation page, even when the query exits
zero below the requested cap; the fixed diagnostic resets completion proof
without retaining the producer's timestamp, count, or block selector.

Every standing-log cadence writes coverage and activity to retained stderr.
The coverage line uses the exact prefix `monitor-log-reconcile ` followed by a versioned JSON object.
Historical schema 1 contains `schema`, `observed_at`, integer `collectors`,
`enabled`, `fresh`, and `consecutive_two`, plus five `{oldest,newest}` UTC ranges:
`collector_started_at`, `previous_window_start`, `latest_window_start`,
`previous_completed_at`, and `latest_completed_at`. Missing endpoints are null.
Schema 1 is aggregate-only; it cannot identify deficient collectors.

The separate `monitor-log-reconcile-activity ` line has schema 1 and a 4-KiB
bound. It shares the per-collector copy and observation clock with coverage.
For each fixed service key, an active row reports the collector start, local
attempt number and start, completed Warpctl page count, and most recent local
page return. A saturated page can increment this count while coverage stays
stale. An idle row has no active-attempt fields. A missing line, ambiguous
key, or invalid clock supplies no activity evidence. Activity has no effect
on Alert output, cadence, pagination, freshness or two-window recovery.

Schema 2 uses `collector_scopes` with fixed public service keys
alt/api/app/connect/gossip/grafana/mcp/mmm/proxy/taskworker/web and
`scope_projection_complete`; this is identity completeness, not healthy
coverage. Unsupported or duplicate services leave the scope map incomplete.
The sorted vector has at most eleven rows. Each row retains `service_key`,
`collector_count`, enabled/start state, `last_success_at`, previous/latest query
start/completion clocks, `fresh`, `consecutive_two`, `coverage_state`, and
`last_failure_present`. Duplicate keys have one ambiguous counted row with null
clocks/authority booleans. Unsupported names contribute only a count.
Null, partial and future timestamps retain their authority qualifiers.
`last_failure_present` does not identify HTTP429 or a cause. The `fresh` and
`consecutive_two` booleans retain the original latest/pair predicates:
`invalid-time` can coexist with `fresh=true` when another stored clock is
future-dated. Such a row does not qualify a fully coherent time window; do not
silently rewrite aggregate booleans. Historical `last_success_at` does not
replace an invalidated success pair. Sequential collector snapshots are not
an atomic fleet instant or an in-flight census. No arbitrary service, block,
host, label, content or raw error is emitted. The same single diagnostic write
is bounded to 8 KiB including framing; serialization, overflow or sink failure
leaves diagnostic evidence absent without changing collection or Alerts.

Only two successful query receipts per collector remain in memory; failures,
incomplete queries, and cancellation clear the pair. Both query lower bounds
and completions must advance, with less than 90 seconds between completions;
latest completions must be no more than the current observation time and less
than 90 seconds old. Repeated snapshots cannot create another success.

For two-window closure, bind the receipt to the current watcher generation's
immutable binary/session/stderr artifact and intended collector inventory.
Require `collectors=enabled=fresh=consecutive_two > 0`, valid ordered ranges,
and starts/completions meeting the incident's post-boundary window. Collector
start ranges bind the process-local history; never combine predecessor and
candidate receipts. These are query lower bounds and local completions, not
source-record timestamps or proof that live tails are connected. Require
independent fresh-source controls and the signal's no-loss observation window
as well. Missing, malformed, stale, partial-scope, or unwritten receipts leave
completion unknown; alert absence alone is insufficient. Diagnostic sink
failure is nonfatal and never changes findings or manufactures an Alert.

The separate `loki-tail-backend-eof` class
matches only the internal tail-querier's unquoted EOF; client-driven
`context canceled` during deliberate watcher retirement is excluded.
Escalation batteries pull incident windows non-interactively with
`--since=<duration>` instead of tailing.

## 4. Scheduler and load budget

- Per-probe cadence timers; a probe never overlaps itself.
- Each probe starts a fresh cadence timer after its observation and alert
  handler complete. Time spent queued or running therefore cannot create a
  buffered or wall-aligned back-to-back catch-up query against an already-slow
  dependency.
- `RunLoopWithOptions` and `RunExecutionLoop` accept a per-watcher
  `MinimumProbeCadence`; the CLI
  exposes `-min-probe-cadence=15m` for an explicitly requested 15-minute active
  observation floor. Zero/default preserves immediate active startup and native
  cadences. A positive floor delays the **first active probe** by that floor,
  then waits `max(native cadence, floor)` after each observation and handler.
  Slower native probes remain slower. This is not a process-global throttle.
  Standing log streams start immediately; their native drains and independent
  overlap reconciliation are unchanged. Sustain/PageSustain still count actual
  consecutive observations, so active-probe alert maturation takes longer.
- One runtime-shared semaphore per destination host, capped at two actual SSH
  commands across every probe and probe-local battery. A limiter created per
  probe is not sufficient: four admitted signals can each fan out internally
  and cross OpenSSH's default `MaxStartups=10` before authentication. Different
  hosts retain independent budgets, and the command timeout begins only after
  a host slot is admitted, so queue time cannot masquerade as host failure.
- Global kill: SIGTERM drains in-flight commands (same quitEvent pattern as
  the other services).
- Budget at steady state (all tier-0 + tier-1): a handful of
  sub-second read-only queries and PINGs per minute per host — deliberately
  smaller than the 65s hand-polling loop used during the incidents.

## 5. What runs when (initial probe schedule)

| cadence | probes (SIGNALS.md ref) |
|---|---|
| 60s | contract rate 1.1; canary completions + failing tasks 1.2; idle-in-tx/active split 1.3; cluster_state + per-node PING 1.4; taskworker allocated-heap skew 2.12; MinIO drive free space vs its write floor, offline drives, bucket usage vs hard quota, S3 5xx/4xx rates 11.6a |
| 5m | open-set count 2.6; per-node INFO memory 3.1/3.2; connected_clients 3.5; parked tasks 1.2; pgbouncer 6432 reachability; authoritative/recursive DNS aliases 18.3; control-plane clock (journalctl warp logs + docker container status per host — feeds every ticket's CONTEXT line) |
| continuous | log tailers §3.7: one `warpctl logs <service> -f` per service plus a 45s bounded overlap reconciliation, §4 classification per line, per-minute rate findings |
| 15m | pg_stat_statements top-20 mean drift 2.3 |
| 30m | Google Play crash issue/version advances plus explicit vitals freshness 20.1 |
| 1h | vacuum health 2.4; task duration percentiles 2.5; phantom/replica/node-inventory topology 3.6; zombie-tx 1.3 |
| 6h | Apple App Crashes daily instances, privacy visibility, and replacement corrections 20.2 |
| 24h | stats-landmine check (pg_stats n_distinct on transfer_contract.open + open-partial reltuples) §7; keyspace family histogram on fullest node 3.3; dmesg OOM scan 3.4 |

The log tailers are always-on (a standing `warpctl logs -f` per service),
not scheduled — §3.7. The 1.2 task reschedule_error text remains the
cheapest first read on most log classes and stays as its own probe.

## 6. Package layout

One importable `package monitor` at `server/monitor`; process wiring is the
thin `server/cli/monitor` command:

Reserve `signal_*.go` for registered probe entry points. Supporting code uses
its owning component name, such as `migration_sn_mainnet.go`; it does not
acquire an independent cadence or registry entry by being split into a file.

```
server/monitor/
  MONITOR.md            this design
  SIGNALS.md            the signal catalog (what "wrong" looks like)
  alert.go              structured Alert plus Markdown and JSONL rendering
  settings.go           SignalSettings and injectable SignalSource
  signal.go             Signal interface and common adapter
  registry.go           Monitor constructor and explicit signal registry
  run.go                run-all, one-signal, and cadence scheduling utilities
  provider_reports.go   bounded provider HTTP/auth-adjacent, cursor, checksum,
                        gzip, pagination, locking, and evidence utilities
  signal_short_key.go       focused implementation linked to SIGNALS.md §X.Y
  signal_short_key_test.go  synthetic broken-state test for that probe
  config.go             monitor/shared vault + settings.yml routes assembly
  conn.go               ssh-exec transport; pg/redis/shell/warpctl runners
  baseline.go           local metric history (trailing medians, retention)
  battery.go            escalation batteries (5.8 plan wall, 5.2/5.4 node)
  tailer.go             always-on log tailers + §4 classifier + novel class
server/cli/monitor/
  main.go               flags, process signals, and calls into package monitor
```

Follows the repo's conventions: built automatically by the existing
Dockerfile `./...` build, docopt CLI, `server.RequireEnv()`/`WARP_ENV` for
environment, `server.Vault.RequireSimpleResource("monitor.yml")` for
credentials.

## 7. Configuration

`vault/<env>/monitor.yml` (vault/main/monitor.yml created 2026-07-17 with
the full inventory; abbreviated shape):

```yaml
ssh:
  user: monitor       # deployed login user (in-lan)
  dev_user: by        # login user for local dev over the overlay
  identity_files:     # optional; otherwise ~/.ssh/config remains authoritative
    - /run/secrets/monitor_ed25519
address_mode: overlay # lan (deployed) | overlay (local dev)
hosts:                # only monitor-specific facts; lan ips come
  - name: by-us-fmt-5-edge-2   # from config settings.yml routes by name
    overlay_ip: 172.28.208.182
    roles: [pg-primary]
  - name: by-us-fmt-5-edge-5
    # disabled: true           # known offline; excluded from all probes
    overlay_ip: 172.28.208.176
    roles: [minio, redis-cluster]       # minio arms SIGNALS.md §11.6a
    redis: {node_ports: [6412, 6427]}   # nodes only; edge-6 is the entry
  - name: by-us-fmt-5-edge-6
    overlay_ip: 172.28.208.177
    roles: [redis-cluster]
    redis: {entry_port: 6379, node_ports: [6380, 6411], expected_replicas: 0}
  - name: snow
    overlay_ip: 172.28.208.185
    roles: [subtensor]
    subtensor:
      public_rpc_url: https://test.finney.opentensor.ai
      expected_chain: Bittensor
      expected_genesis_hash: "0x..."
      expected_spec_name: node-subtensor
      expected_spec_version: 468  # current verified upstream pin; update with Xops
      expected_transaction_version: 1
      expected_evm_chain_id: "0x3b1"
      warp_max_lag: 4096
      nodes:
        - {name: archive, sync_mode: full, rpc_port: 9945, gateway_port: 9944}
        - {name: lightnode, sync_mode: warp, rpc_port: 9947, gateway_port: 9946}
  # ... other service hosts with roles [services]
pg:
  port: 5432          # direct; 6432 probed separately as pgbouncer
source_attribution:   # optional; each expected address arms that family
  expected_ipv4: 203.0.113.10
  expected_ipv6: 2001:db8::10
dns_aliases:          # optional; explicit desired state, never learned from DNS
  managed_domains: [example.test]
  expected_a: [192.0.2.10, 198.51.100.20]
  expected_aaaa: [2001:db8::10, 2001:db8:1::20]
```

The `minio` role needs no other monitor.yml key. SIGNALS.md §11.6a joins
Fluent Bit's `host` label (the xops inventory name, which must equal the host's
`name`) to the host and reads MinIO's v3 series through any `services` host's
loopback Mimir gateway; MinIO's own drive count is the expected denominator. No
MinIO bearer token, `mc` credentials or drive list belongs here. With no
enabled `minio` host the probe stays dark.

A Redis cluster may span several `redis-cluster` hosts. Each host lists its
own `node_ports` (a two-element list is an inclusive range), node ports are
unique across hosts, and exactly one host sets `entry_port`; settings
validation rejects any other layout. Cluster-wide observations (CLUSTER
INFO/NODES and `-c` reads) go through the entry host, per-node observations
run on every host over its own ports, and a node finding targets the
`host:port` that runs it. `expected_replicas` is cluster-wide and is read from
the entry host.

One unreadable host does not blank a Redis signal. A sweep reports the host
it cannot read as `cannot-observe` on `<host>/<observation>` (for example
`by-us-fmt-5-edge-5/key-events`) and keeps judging the other hosts' nodes, so
edge-6's pages still fire while edge-5 is unreachable. A cluster-wide verdict
judged without the host is marked partial (`unobserved_hosts=` in its observed
values, `(partial: …)` in its symptom), a cluster-wide healthy verdict waits
until every host is read again, and partial data is never recorded as a
baseline. The signal fails as a whole only when no host can be read, as a
single host always has.

Validation checks the inventory only against itself, so `redis-topology`
(SIGNALS.md §3.6) also checks it against the cluster. Every addressed CLUSTER
NODES member must announce the LAN address of the redis-cluster host whose
`node_ports` lists its port, and every listed port must be such a member. Any
mismatch is a `node-inventory-mismatch` warning naming the host and ports. Two
layouts that validate are caught this way. A missing `redis:` block would drop
that host's nodes from every per-node probe. A range covering ports that
edge-6's nginx bridges to edge-5 would read edge-5's nodes as edge-6's and
judge their memory against edge-6's RAM. A host's LAN address is its
`config/<env>/settings.yml` route that most hosts' `routes` blocks agree on.
A host outside the LAN (sille) overrides the Redis hosts to their overlay
addresses, so no single block can be trusted.

SSH identity paths are optional; when omitted, `~/.ssh/config` supplies the
IdentityFile per host. Everything else shared is read from its source of
truth, never duplicated here (§2): pg credentials from `vault/<env>/pg.yml`
(password passed on stdin line 1 of each battery, never argv), redis
credentials from `vault/<env>/redis.yml`, LAN routes from
`config/<env>/settings.yml`, the Grafana admin credential used only for the
authenticated datasource control from `vault/<env>/grafana.yml`, and active
nontransparent edge IPv6 interfaces from the first
`vault/<env>/services.yml` version. Transparent proxy hostnames, interfaces,
address families, LB units, and stable routing-table assignments are likewise
derived from the active topology plus its retained assignment history. The
proxy-path probe compares the expected placement count with the armed monitor
hosts, so a missing inventory join is a visibility alert rather than a silent
no-op. Its dynamic allocation read requires observation access to the host's
container runtime; a denied runtime command is classified as unobservable and
must never be interpreted as zero allocations. The Google package and Apple numeric app ID
remain authoritative in `google.yml` and `apple.yml`; the dedicated reporting
resources contain only provider identities. Either reporting resource may be
absent, in which case its corresponding §20 signal performs no validation,
opens no network connection, and returns no alert. Once a resource exists,
malformed or incomplete content is a visibility failure rather than an
implicit disable. The optional `dns_aliases` block is likewise the sole
desired-state source for §18.3: an absent block noops, while a present invalid
block alerts before any DNS observation. Its managed domains and expected
A/AAAA sets are public configuration, remain distinct from `services.yml` LB
addresses, and are compared in memory without rendering addresses in alerts.

### 7.1 Explicit read-only router enrollment

Router observations (§§18.4–18.6) use a separate optional `routers` list. The
following values are synthetic documentation examples, not an enrollment:

```yaml
routers:
  - name: router-test
    lan_ip: 192.0.2.9
    overlay_ip: 198.51.100.9
    ssh_user: synthetic-reader
    ssh_identity_files: ["/synthetic/router-observer-key"]
    disabled: true
```

An operator must explicitly enable an approved exact router and provide a
current numeric address for the selected `address_mode`. No router is added
to `hosts`, assigned Linux roles, inferred from an alert, or selected through
the legacy first-host LAN-route map. Per-router SSH identity overrides the
environment identity; keys are normal existing local SSH identity files.
Disabled/excluded router names and known shared endpoints remain denied. The
same guard includes disabled Linux hosts' known public/alias endpoints while
leaving enabled generic-host denominators unchanged. Exclusion selectors can
name either inventory and reject unknown/ambiguous identities.

The local Warp tool must support read-only `vyos create-config` and the
versioned `vyos compare-config` summary. Server does not import Warp. Each
probe renders ONE desired config into a mode-0700 ephemeral directory;
config captures are private files there and are removed after comparison.
The comparison command never generates/applies a migration, and topology-only
calls may leave running/saved captures absent without treating them as equal.
Desired input changes are checked in memory before/after the observation;
they require controlled monitor promotion, not hot-reload. No secret-derived
fingerprint or raw output is published.

SSH is batch/strict-host-key and unprivileged. The remote command gates on
`hostname -s`, then brackets reads with the boot identity and an end marker.
Config uses `/opt/vyatta/bin/vyatta-op-cmd-wrapper show configuration` and
`/config/config.boot`; neighbors use `ip -s neigh show nud all`; conntrack
uses read-only `/proc` count/max/stats and module hashsize. No Python, `ip -j`,
sudo, pings, historical RPC, cache flush or router restart is attempted.
Missing tools/permissions, truncation, nonzero exit, concealed values or
unsupported formats stay unknown. Compatible firmware/CLI and actual hardware
behavior require separate acceptance; a boot bracket is not atomic config.

Each probe has a 45-second whole-run budget, two concurrent target tasks,
20-second command deadlines, and locally enforced output caps (1 MiB per
config, 256 KiB telemetry/summary, 64 KiB stderr). Cancellation also stops
queued targets. The existing per-endpoint SSH semaphore remains authoritative.
Injected sources must honor context cancellation; there is no native network
fallback when a synthetic/alternate source lacks local capability. Empty
inventory is explicitly unconfigured, cold neighbor state is unknown, and
conntrack counter health needs a bounded same-boot pair. These are not fleet
coverage or client-request success claims.

## 8. Development plan

Phase 0 (now): local run from the workstation against main —
`WARP_ENV=main address_mode=overlay`, console emitter. This is the
develop/test loop: every probe is verified against the live environment the
same way the SIGNALS.md queries were verified during incidents.

Run it locally:

```
WARP_HOME=/Users/brien/urnetwork WARP_ENV=main WARP_VERSION=0.0.0 \
  go run ./cli/monitor --once        # one pass, render a Markdown alert file
WARP_HOME=... WARP_ENV=main ... go run ./cli/monitor   # cadence loop
WARP_HOME=... WARP_ENV=main ... go run ./cli/monitor -min-probe-cadence=15m
```

The optional cadence floor is continuous-mode only; negative, malformed, or
nonzero `-once`/`-list-signals` combinations fail before settings or probes.
It neither schedules one-shots nor replaces stateful monitoring with repeated
snapshots. Coordinate any watcher overlap separately under RUN-MAIN.md; a
per-watcher option does not coordinate active work across two processes.

During an explicit per-host routing maintenance window, add
`-exclude-edge-ipv6-host <configured-host-name>`. This removes only that
host's exact public IPv6 targets from both edge IPv6 and Grafana ingress
probes; every other signal and host continues. Unknown host names fail closed.

The dated completion notes below are historical implementation records. Their
legacy ticket/console behavior is not the current CLI wiring described in §3.

1. **Skeleton + tier-0 — DONE (2026-07-17).** main loop + `--once`, sshExec
   connector (conn/), four tier-0 probes (contract rate 1.1, pg state split
   1.3, task canary + parked 1.2, redis cluster + per-node PING 1.4), static
   bands, ticket lifecycle with hysteresis + auto-resolve (ticket/), console
   emitter with §6b rendering + JSON on stderr (emit/). Verified against main:
   correctly opened idle-in-tx (638, the live network-peers whale storm) and
   task-parked (10 AdvancePayment/Circle failures), stayed quiet on healthy
   contract rate / canary / redis cluster. Two bugs found and fixed in the
   first live run: psql `SET` command tags polluting parsed rows (moved to
   PGOPTIONS at connection); `--once` needs `Immediate` mode to surface
   findings without waiting for the multi-tick sustain. (Log-class probe 1.5
   deferred to phase 6.)
   A 2026-09-07 task error exposed a second shared framing bug: newline/pipe
   splitting could turn an error continuation into a synthetic task-family
   frame, bypassing the error-cell identifier redactor. The PostgreSQL
   transport now decodes psql CSV structurally and rejects malformed or
   truncated output instead of attributing a fragment.
2. **Legacy ticket lifecycle — implemented in phase 1**, but not used by the
   current CLI (identity/dedupe/hysteresis/auto-resolve; legacy JSON event line
   on stderr). Additional alerting channels
   (webhook, github pr, persistence/spool) deliberately DEFERRED — console
   only for now (user decision 2026-07-17). The 2026-10-14 owner decision
   added one: Slack transition messages from the continuous CLI (§3.6).
3. **Baselines — DONE (2026-07-17).** Local history store (baseline.go:
   append-only per-metric files under ~/.urnetwork-monitor/<env>/baseline,
   14d retention, compaction); trailing-hour median brownout band live on
   1.1 (guarded: needs 30 samples and median >= 2000); open-set rising
   check 2.6; duration-regression from finished_task history (no local
   store needed); redis medians recorded for future step-change checks.
4. **Escalation batteries — DONE (2026-07-17).** 5.8 plan wall (15s
   pg_stat_statements + idx_scan snapshot deltas diffed in Go — temp
   tables are unavailable read-only — plus the 2.3 pg_stats landmine
   check) wired into active-pileup; 5.2/5.4 redis node battery (memory
   attribution, top omem clients, accept queue) wired into
   node-unreachable / mem-critical / client-buffers; logWindowBattery
   (`warpctl logs --since`) available for incident windows.
5. **Tier-1 + daily probes — DONE (2026-07-17).** Per-node memory table +
   skew + client buffers + connected spike (one ssh round for all 32
   nodes); topology phantoms/replicas; open-set; pgbouncer reachability;
   vacuum dead-tuples; daily stats-landmine. First live pass immediately
   surfaced real findings: transfer_escrow_sweep 23.8M and contract_close
   19.7M dead tuples, node 6400 connected_clients 8.8x fleet median.
   Field-name catch: the deployed redis has no `used_memory_clients` —
   client buffers = mem_clients_normal + mem_clients_slaves (SIGNALS.md
   3.2 corrected). Family histogram 3.3 DONE same day: daily sampled scan
   (300k keys, 200s budget via sshTimeout) on the fullest node, ids
   normalized to shapes, per-family counts recorded as baseline metrics;
   alert = family > 3x its trailing 7-day median and > 20k in sample;
   the full histogram logs daily as the diagnostician's inventory.
   Tailer calibration from the first live pass measured two contract-error
   backgrounds (insufficient-balance ~1,000+/min,
   missing-origin-contract ~90/min). Those lines are now rate-limited
   exemplars; the lossless bounded counter and file-provisioned Grafana rules
   own their rate alerts (SIGNALS.md §4). The same pass found a real Grafana
   panic-loop (stale CloudWatch datasource, log group missing).
6. **Log tailers — DONE (2026-07-17; reconciled 2026-08-31)** (§3.7):
   standing `warpctl logs -f` per configured service, §4 taxonomy classifier
   + novel-class detection, per-minute drain through a probe into the same
   ticket path; restart-with-backoff. A bounded two-minute reconciliation
   closes the late-ingestion timestamp-cursor gap and has independent
   visibility health. If the aggregate query reaches its 20,000-line cap, the
   monitor repeats the same absolute window for each block in the active
   `services.yml` version. A cap-sized block continues from its inclusive
   final source timestamp, de-duplicates that boundary, and may consume at
   most eight pages. A live Proxy full-sync burst exercised both levels; the
   same burst made Loki reset its dropped-stream metadata 18,165 times/minute,
   which is now an explicit `loki-tail-dropped-streams` finding. Deterministic
   tests cover partition recovery, boundary recovery, non-advancement, and the
   page bound. The ingester reset remains `loki-tail-dropped-streams`; the raw
   Grafana log is not affected-selector attribution. Upstream Loki 3.7.3
   discards its internal `DroppedStreams` metadata at the querier hop, while
   Warp commit `5927527` forwards that bounded metadata into Loki's existing
   HTTP `dropped_entries` response without raising a queue. The later
   querier-to-WebSocket overflow uses the same field. Warpctl at Warp commit
   `26089b2` surfaces every non-empty response as one privacy-safe service/count
   summary. The monitor maps that direct, service-attributed evidence to the
   separate `loki-tail-dropped-entries` class and correlates it with the raw
   reset to distinguish the earlier stage.
   A later exact 60-second Loki backend-EOF cadence exposed
   Warp's ring TCP application read deadline; the classifier now distinguishes
   that internal EOF from expected client cancellation while reconciliation
   continues to cover the independent cursor boundary. The first v152 live
   minute classified six EOFs while all eight tails and reconciliation stayed
   healthy; gracefully retiring v151 did not misclassify its cancellation
   burst. Loop mode only (--no-tail to disable); not exercised by --once.
7. **Deployment**: provision `monitor` user + vault/main/monitor.yml,
   deploy as a warp service in-LAN; webhook emitter for the diagnosing
   system.

## 9. Decisions and open questions

Decided (2026-07-17):

- **Historical ticket sink**: the 2026-07-17 decision used a console emitter
  with stdout rendering and lifecycle JSON on stderr. Current CLI output is
  the selected active-Alert format on stdout (§3.6), plus the optional Slack
  transition notifier (2026-10-14); webhook and github-PR emitters for the
  diagnosing system remain deferred.
- **Control-plane events** (§6.4): read from the source of truth on the
  edges — the warp logs via journalctl and docker container status
  (`docker ps` state/created-at, `docker events` window) over ssh. A
  control-plane probe maintains the per-host "last deploy/restart" clock
  that every ticket's CONTEXT line reads from. No side-channel feed.
- **Grafana split**: the monitor identifies issues — events/alerts that
  need investigation, delivered as tickets. Grafana normally supports the
  *fixer/debugger* working a ticket, not detection. Explicit exceptions are
  bounded application-counter rates whose lossless rate cannot be reconstructed
  after required log sampling, §2.12's fresh process-originated Go heap
  metrics, §11.6a's fresh MinIO-originated storage and request series, and
  §11.20's raw always-emitted control used to test Mimir continuity. All
  retain concrete series identity and static bands; none uses a
  dashboard-derived judgment as the signal.
- **Runtime**: developed and run locally first (address_mode: overlay,
  ssh_override with the existing workstation access) against main; in-LAN
  deployment as a warp service comes after the probe set stabilizes.
- **vault/main/monitor.yml**: created 2026-07-17 with the §7 shape — ssh
  login user (`monitor`, `dev_user: by` for overlay) and the full 10-host
  inventory with roles. No key material: `~/.ssh/config` supplies the
  IdentityFile per host (assumed set up). The `monitor` user does NOT exist
  on hosts yet — provisioning is an ops task.
- **Vault + config access**: the monitor runs with the standard WARP_HOME
  resolvers and reads shared values (pg/redis/Grafana credentials, LAN routes)
  directly from vault/<env> and config/<env> — monitor.yml never duplicates
  a fact that has a source of truth elsewhere.

Decided (2026-10-25):

- **Public network status** (`GET /health`, model/network_health_model.go):
  the status ur.io shows in its footer pill and degraded banner. The
  root-cause agent sets and clears it with `bringyourctl health` (RUN-MAIN.md,
  "Public network status"); the monitor does not write it. The monitor may
  write it later. That needs an exception to principle 3 for that one key,
  fixed public reasons per alert class (alert text names hosts, tables and
  keys, and must never reach the site), and never replacing or clearing a
  status an operator set (the record keeps its source for this).

Open:

- **monitor pg role**: probes currently need pg_stat_* and catalog reads;
  a dedicated read-only role (pg_monitor grant) would be cleaner than the
  bringyour app user. Ops task, not blocking.
- **Multi-env**: design is env-parameterized via WARP_ENV; only main is in
  scope until the service is stable.
- **LLM enrichment stage** (post-detection ticket narration, novel-pattern
  sweeps): explicitly out of the loop for now; reconsider after webhook
  handoff exists.
