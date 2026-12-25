# FindProviders2: modern providers

Design, 2026-10-28, revised the same day for the peer review in
[FP2-MODERN-REVIEW.md](FP2-MODERN-REVIEW.md) (see
[Review corrections](#review-corrections)). Every question is decided: the
owner's decisions of 2026-10-28 are recorded below, and the owner accepted the
remaining defaults the same day.

**Time-critical, independent of this work.** Until this design ships, the
modern provider gate turns on by itself at 2026-11-11 00:00 UTC. This design
retires the gate, so `main/provider.yml` must set
`quality_speed_requires_modern_provider: false` before that instant. That needs
a config release and a restart of every taskworker, api and alt block. See
[Rollout](#rollout), step 0.

**Every lookup requires modern providers (owner, 2026-12-09).** "Apply the
modern provider gates so that all providers support pq tls to the operator."
Since then the platform sets `require_modern_provider` on every lookup it
answers, whatever the client sent, post-quantum on or off
(`model.FindProviders2ForLookup`, `network_client_location_modern_rule.go`):
an app's lookup over http, a hosted proxy's discovery (localclient), and the
unique-exit and residential-lock draws for its exits, the taskworker's exit
sweep included. Each is answered as the [request filter](#the-request-filter)
below answers a request with the field:

- every band, `rank_mode: online` and `force_minimum` draw modern providers
  only, from modern pages only;
- a provider named by `client_id` (a Fixed IP redial, a recent exit) is
  answered only when modern, except the caller's own device on a lookup that
  has a caller (Decision 7's 2026-11-24 amendment); an http lookup has none.

It is a selection filter of each request: the export, the buckets and the
pages are unchanged, so it moves no provider in or out of Quality or Speed
(the lesson of the 2026-10-21 postmortem). [Priority](#priority-within-each-band)
no longer decides any lookup's answer; it remains only for a direct call of
`FindProviders2`. Provider status tells a provider that is not modern that
clients aren't offered it (`not_modern`). The capability label of the outcome
metrics, and `urnetwork_findproviders2_post_quantum_requests_total`, still
count what each request asked for, so the cohorts of post-quantum clients stay
apart, and strict post-quantum identity (`network_client_post_quantum_identity.go`)
still applies only to a request that set `require_modern_provider` itself or
asks for the identity: clients with post-quantum off are left out of it. The probe is not a lookup: URL turns take their providers from the due
queue and dial each through a tunnel pinned to its client id, which connect
never looks up while post-quantum is off, so providers that are not modern
keep being measured and return once a turn measures them modern. There is no
setting; reverting the change is the undo.

Not covered, because they are not lookups: a hosted proxy pinned to a provider
through a client-id location, and an assigned unique exit, keep their provider
until it is replaced, and nothing replaces a pin for not being modern.

**Every location list lists only modern supply (owner, 2026-12-10).**
"Modern-only list (Recommended)." With every lookup modern, a client with
post-quantum off was still offered every location with public supply,
whether or not its lookups could answer: that morning 11 of the 105 listed
countries and 462 of the 1,440 listed cities had no modern provider. Since
then every list publishes only the modern supply the score export counted, for
every client: the initial list (`GET /network/provider-locations`), the blank
list and every search (`find-provider-locations`, with `require_modern_provider`
or without), and the lists a hosted proxy and the mcp server read. See
[The location list](#the-location-list). There is no setting either.

**The carrier list lists only modern supply too (2026-12-14).** By the same
decision: the mobile carrier list (`/network/find-provider-carriers`) still
counted every connected public provider on a carrier, so it could offer a
carrier whose lookups answer nothing, one whose providers in a location are
all classical. Since then it counts only modern providers, for every client: a
carrier is listed for a location only with at least five modern providers
there, with their count, and find-providers2's `carrier` filter matches only
there and keeps only them. See [The carrier list](#the-carrier-list). No
setting.

## Decisions (owner, 2026-10-28)

1. **End-to-end discovery requires modern providers only.** While its profile
   enables end-to-end encryption, the multi client sends
   `require_modern_provider` and stops sending `post_quantum_encryption`.
2. **Priority is strict and covers the whole band.** Within each band, every
   modern candidate comes ahead of the family-facet preference and the evidence
   rank, wherever it sits in the target's pages. Non-modern providers only fill
   what the band's modern candidates leave. The export orders each target's
   pages modern first, and the readers traverse them that way
   ([Priority within each band](#priority-within-each-band)).
3. **Priority ships on and replaces the modern provider gate.**
   `rank_modern_first` is on by default, and `false` is its kill switch.
   Non-modern providers keep their Quality and Speed membership and are drawn
   after modern ones.
4. **The capability probe covers every Online provider**, judged with the same
   Online inputs as the export, not just Quality and Speed members.
5. **The gate is retired in config and in code.** provider.yml sets the switch
   to `false`, and an absent switch now means off. Only an explicit `true` turns
   the gate on.
6. **Non-modern native providers report `not_modern`** in provider status while
   priority is on, with the existing text.
7. **Network-only providers are judged by their declaration.** The probe can't
   reach them, so for a provider holding a Network key and no Public key,
   `require_modern_provider` accepts the `post_quantum_encryption` declaration
   instead of probe evidence.
   **Superseded on 2026-11-13** (owner: "They must have a positive quality
   probe handshake to count"). A network-only provider is modern only with the
   same probe evidence as a Public one. No provider counts on its declaration
   (FP2-PROTOCOL.md D12.6, §12.8).
   **Amended on 2026-11-24** (owner, before post-quantum turns on by default
   in the apps): a named provider in the caller's own network is answered
   without the requirement. See [Connect multi client](#connect-multi-client).
8. **The response is unchanged.** `FindProvidersProvider` gets no `modern`
   field.
9. **Location lists are out of scope.** Provider-locations stays
   capability-blind. Counting modern supply there is a follow-up.
   **Done on 2026-11-24** (owner: "Fix first, then flip"): see
   [The location list](#the-location-list).
   **Every list on 2026-12-10** (owner: "Modern-only list (Recommended)"),
   since every lookup requires modern providers, and the carrier list on
   2026-12-14 ([The carrier list](#the-carrier-list)).
10. **The field is named `require_modern_provider`.**
11. **`post_quantum_encryption` keeps its meaning on the server**, for any
    client that sends it.
12. **Probe capacity stays at `concurrency: 32` and `limit: 128`**, which
    main's `capability_probe.yml` has set since 2026-10-15. The widened
    population is accepted on measured throughput.

## Summary

- **Index.** Every score the export publishes carries `Modern`. Each target's
  pages are partitioned modern first, with metadata bound to the pages it
  describes.
- **Request filter.** `require_modern_provider` ignores non-modern providers
  in every draw: own bucket, borrowed bucket, Online fallback, `rank_mode:
  online`, `force_minimum` and providers named by `client_id`. A modern-only
  request reads only modern pages.
- **Priority.** Each band reads its modern pages, across all the requested
  families, before any non-modern page. It draws modern providers first. A
  non-modern provider only fills what the band's modern candidates leave.
  Tiers, band order and band offsets don't change. This replaces the gate.
- **Provider status.** A non-modern Quality or Speed provider reports
  `not_modern` while priority is on.
- **Capability probe.** It measures every Online provider, with the export's
  Online inputs.
- **Connect.** Every find-providers2 request the generator makes while the
  profile enables end-to-end encryption sets `require_modern_provider`.

There is no migration and no protocol message change. The request gains one
optional JSON field. The index gains one small key per target payload.

## Background

### Modern providers today

The capability probe ([capprobe/README.md](capprobe/README.md)) measures each
provider on a real client-to-provider session and records the result in
`provider_modern_evidence` (migration 836).
`classifyProviderModernEvidence` turns a row into one of five outcomes:
`modern`, `not_post_quantum`, `no_resizable_windows`, `no_evidence`, or
`stale_evidence` (seven days or older).

Today the probe measures only providers the egress rules admit to Quality or
Speed **before** the gate. It refreshes evidence every 72 hours by default.

Today the gate takes non-modern providers out of Quality and Speed from
2026-11-11 00:00 UTC, unless provider.yml sets
`quality_speed_requires_modern_provider`. Modern providers are scarce, per the
2026-10-21 postmortem
([../factury/postmortem/2026-10-21-provider-gate-churn-storage.md](../factury/postmortem/2026-10-21-provider-gate-churn-storage.md)):

| When | Quality: modern / admitted | Speed: modern / admitted |
| --- | --- | --- |
| 10-19 07:47 saved finding | 1 / 456 | 2,397 / 27,725 (8.6%) |
| 10-21 flip, score export | 1 / 146 | 203 / 2,165 (9.4%) |

### The declared capability (2026-10-26)

A provider sets `Provide.post_quantum_encryption` when its encryption session
manager serves post-quantum sessions. `SetProvideWithCapabilities` keeps the
latest declaration in `provide_capability` (migration 894), but only from a
provide that carries a Public or a Network key. A provide with neither key, such
as a window client's return-traffic provide, leaves the row as it was. So a
declaration can outlive the keys it was made with.

`FindProviders2Args.post_quantum_encryption` kept only declaring providers,
reading declarations from Postgres per candidate. Since 2026-11-13 no selection
reads the declaration. The row stays the provider's record of what it
announced, and `post_quantum_encryption` needs a probe's positive evidence
(FP2-PROTOCOL.md §12.4, §12.8).

### The index FindProviders2 reads

The taskworker export (`UpdateClientScores`, a run-once task with a 120-minute
budget publishing with a five-hour TTL) does three things:

- decides each provider once (`decideProviderEgress`);
- ranks each of its scores (`rankClientScore`);
- publishes gob pages of `*ClientScore`, each at most 200 scores, per
  force_minimum, rank mode, caller country and target.

The page sets are:

- the union pool: one counts document (a gob `[]int` of page sizes) and its
  pages per family facet, plus the legacy un-faceted set;
- the `native_v1` pages, native members only, behind a checksummed manifest;
- the forced pool.

A score with no Public provide key is `NetworkOnly`, and is served only to
callers in its own network.

FindProviders2 runs in the api, in alt (which mounts the api router) and in the
proxy for hosted devices. Both readers build a cursor that appends whole facet
groups in preference order, shuffling pages only within a group
(`newClientScoreCursor`, `loadNativeClientScoresWithCursor`). `refillPool`
stops once the band's quota is met.

### Bands

| Band | Drawn from | Tier the client sees |
| --- | --- | --- |
| Named | providers named by `client_id`, placed ahead of discovery | 0 |
| Native | the requested mode's members | the mode's tier, 0–3 |
| Borrowed | the other mode's members (Quality borrows only Speed members within its own cutoffs) | their tier + `backfill_tier_offset` (11) |
| Online fallback | the Online bucket, once both native sources run out; for a `force_minimum` answer whose forced pool answered nothing, the Online bucket's members drawn uniformly, as a `rank_mode: online` request draws them (owner decision 2026-12-06) | 2 × offset (22) |

A `rank_mode: online` answer is one band, and so is a `force_minimum` answer,
whose forced pool falls back to the Online band only when it answers nothing.
Within a band today, the draw takes family facets in preference order, then
evidence ranks (with `rank_measured_first`), then a weighted draw listed by
tier.

The client keeps an answer's providers in a map keyed by destination and ranks
them by `Tier` plus its own demerits. No client sees the order of an answer. So
priority has to decide **which** providers a band draws.

## Design

### Definition

A provider is **modern** at an instant `now` when it holds a Public or a
Network provide key and `classifyProviderModernEvidence(row, now)` is
`modern`: evidence measured less than seven days before `now` of a post-quantum
end-to-end session (X25519MLKEM768), and of acks advertising
`receive_window_byte_count`. Once the post-quantum marker is set, the quality
probe's 8-hour positive replaces the post-quantum half (FP2-PROTOCOL.md §12.4).

- **A network-only provider** (a Network key and no Public key) needs the same
  evidence. The probe can never contract with such a provider, so it is modern
  only while evidence from a former Public provide is fresh. Until 2026-11-13
  its declaration counted instead (Decision 7, superseded).
- **A provider with neither key** is never modern, whatever evidence or
  declaration a former provide left behind.
- **No provider is modern by its own declaration.**

**Limitation: modern doesn't mean sealable** (until 2026-11-13). The capability
probe recorded a negotiated post-quantum session as positive even when it never
sealed (`capprobe/reading.go`, "unsealed"), and so did the URL ingest that
replaced it. Such a result was evidence that the provider negotiates the
session, not proof that a required-encryption client will seal with it. Since
2026-11-13 the URL ingest records post-quantum only for the quality probe's
positive outcome, a session sealed before the request (FP2-PROTOCOL.md §12.8).
Older rows keep their reading until the provider's next conclusive turn, or
seven days at most.

The client's `EncryptionModeRequired` still decides every send. A modern
provider that fails session validation costs the client a failed dial, never
plaintext, and `capprobe`'s tests keep an unsealed positive from becoming
plaintext delivery. Nothing here claims that every modern answer carries sealed
transport.

### The index flag

```go
	// Modern is whether the provider qualified as modern at the export's
	// instant (FP2-MODERN.md): measured modern by the probe's evidence,
	// whatever provide keys it holds, never by its declaration. Set whatever
	// buckets it is in. Zero, as every entry written before the field
	// decodes, is not modern. Set only on the top-level score, like the
	// location ids.
	Modern bool
```

**How the export sets it.**

- `providerEgressDecision` gains `modern`. `decideProviderEgress` sets it for
  every provider it does not hard-exclude, from `facts.modernOutcome`.
  `rankClientScore` copies it onto each score.
- A `NetworkOnly` score takes the same decision. Until 2026-11-13 it took the
  provider's declaration instead, read once per export for the cohort's
  network-only providers.

**Compatibility.** gob doesn't send a false bool, and an older reader drops a
field it doesn't know. A page written before the field decodes `Modern ==
false`.

**Freshness.** Decided at the export's instant. The cache's five-hour TTL bounds
staleness against a seven-day evidence window, so no expiry instant is stored.

### The modern-first page partition

The export writes each page set modern first, so a reader can take modern
candidates before any non-modern one without reading the whole pool.

**Pages.** Each facet's providers, union and native alike, are split into
modern and non-modern. Each part is shuffled and cut into balanced pages of at
most 200, then the modern pages are written first. A page holds one class only.
The counts document keeps its format, a gob `[]int` of page sizes in page
order, so an older reader, which shuffles a facet's pages, is unaffected. The
un-faceted union set isn't partitioned: only exporters that predate facets
produce one a reader uses.

**Native metadata.** `clientScoreNativeManifest` gains `ModernPages
map[ipFamilyFacet]int`, the count of leading modern pages per facet. The
manifest is already bound to its generation, and every page to its checksum.
An older manifest without the field decodes with an empty map.

**Union metadata.** A new key per payload, beside the counts documents:

```
{cs_<fm>_<rm>_<caller>_<target>}m_l   (m_g for a location group)
```

It holds a gob `clientScoreModernPartition`: for each family facet, the
SHA-256 of that facet's counts document and the SHA-256 of each of its leading
modern pages. A reader picks the caller or the baseline copy by the same alias
decision as the counts (`selectClientScorePayload`).

Before replacing a payload, the exporter puts a unique publication token in
its metadata key by comparing against the previously read metadata. Retries
retain that comparison value, so a superseded writer cannot reclaim the key.
Readers classify the token as `stale`. Every subsequent counts or page write
checks the token atomically in Redis, so a superseding export fences the
older writer. Only after all payload writes succeed does a guarded commit
replace the token with the completed metadata, using the payload's expiration.
Completed metadata includes a unique generation, so an intervening export
cannot restore an identical comparison value even if its pages are unchanged.
Until commit, the token lasts at least as long as both the previous metadata
and the attempted payload; a failed shorter-lived export must not expose
surviving pages as an `absent` partition.

This write-before-payload barrier is required even when the page counts do
not change. A counts checksum alone cannot distinguish 400 non-modern
providers from 400 modern providers when both exports use two pages of 200.
The incomplete publication remains `stale` after a failure, allowing readers
to inspect the surviving pages within their ordinary read allowance.

**Each target's partition has one of three states, per source:**

| State | When | Its pages |
| --- | --- | --- |
| `partitioned` | native: the manifest has `ModernPages`; union: the metadata's counts checksum equals the counts bytes read | leading modern pages in the modern phase, the rest in the non-modern phase |
| `absent` | an older export wrote the target | all in the non-modern phase: their scores decode as not modern anyway |
| `stale` | union only: publication is incomplete, the counts checksum differs, or an expected modern-phase page is missing or fails its listed checksum | all its unread pages move into the modern phase, so no modern page is skipped |

A stale state can arise while publication is in progress, after a failed
publication, or when a read straddles two exports. Modern-only cursors retain
the other page references for recovery without reading them while the
partition is valid. If a modern-page check fails, those pages join the modern
phase; this neither resets the read allowance nor bypasses the per-provider
modern filter. Staleness costs reads within that allowance.

**Readiness marker.** Each complete export sets `client_score_modern_v1_ready`
to the instant its source load started. It is written after the target fan-out
joins, as the existing schema markers are. The client rollout gate reads it
([Rollout](#rollout), step 5).

### The request filter

The new field, in `model.FindProviders2Args` and `connect.FindProviders2Args`
(connect with `omitempty`), and in the spec, which `TestSpecConformance`
checks:

```go
	// RequireModernProvider keeps only modern providers in every draw of the
	// request, named providers included (FP2-MODERN.md). Unset keeps the
	// capability-blind answer.
	RequireModernProvider bool `json:"require_modern_provider"`
```

| Draw | With `require_modern_provider` |
| --- | --- |
| Native, borrowed, Online fallback | only modern-phase pages are read, and non-modern candidates are removed before any read or count |
| `rank_mode: online` | the Online bucket's modern members, drawn uniformly |
| `force_minimum` | the forced pool's modern members |
| Named by `client_id`, with or without discovery | answered only when modern, by the [definition](#definition) |
| With `post_quantum_encryption` too | both filters apply |

**Pages.** The cursor holds only the modern phase:

- partitioned targets contribute their modern pages;
- stale ones contribute every page;
- absent ones contribute none, since their scores decode as not modern.

**A request-only refusal.** `clientScoreRequestFilter` gains `requireModern`,
and `rejection` returns a new cell 4 for `!score.Modern`.

- `unchecked` feeds every database read the request makes for its candidates.
  So no post-quantum, hard-exclusion, liveness or validation read is spent on
  a refused provider.
- `apply` removes refused providers before quota counting. The refill counts
  them as discarded rows.

**Named providers.** They are not in the index. One read-only query reads the
named ids in one snapshot. For each id it returns its evidence row, classified
at the request's `filterTime`, and only for an id that holds a Public or a
Network key.

The [definition](#definition) then decides each id: with either key, the
evidence; with neither, refused. Until 2026-11-13 a network-only id was decided
by its declaration. The helper (`readProviderModernClientIds`) returns errors
rather than raising, and a failed read fails the request.

- In the discovery path, the read runs before the other named reads, and
  refused ids join `namedExcludedClientIds`.
- In the named-only path, refused ids join `hardExcludedClientIds`.

### Priority within each band

The guarantee: within a band, a non-modern provider is drawn only when the
band's modern candidates, after every request filter and live check, number
fewer than the band's need. All of them are then drawn first.

It holds across family facets and beyond the first load, wherever a target's
pages put the modern providers. The one exception is a finite union allowance
running out, covered under that point below.

**Traversal.** With `rank_modern_first` on, both readers order the cursor in
two phases:

1. The modern phase: the modern pages of every requested family, facet groups
   in preference order, each shuffled.
2. The non-modern phase: the non-modern pages, facet groups in the same order.

The first load already reads from the modern phase. With priority off, a
facet's two classes merge into one shuffled group, which is today's traversal.

**Quota.** `refillPool` counts by phase. While the cursor is in the modern
phase, the quota counts only modern survivors:

- natives after filters;
- for Quality, after live validation (`qualityReadClientIds`).

The refill continues until modern survivors meet the band's need, or the modern
phase is exhausted. Only then does it read non-modern pages, until all
survivors meet the need or the source is exhausted. A non-modern row read in
the modern phase, from a stale target, never ends that phase.

**Validation.** `validateQualityPool` runs in two passes:

- modern pending candidates first, with the need counted against validated
  modern members;
- then every pending candidate, counted against all validated members.

Otherwise non-modern validations could fill the need and leave modern
candidates unvalidated, and an unvalidated Quality native can never be drawn.

**The draws.** `selectModernFirst(candidates, n, draw)` draws `n` from the
modern candidates with the band's own draw, then the remainder from the rest.
It wraps:

- the native draw and the validation draw;
- the borrowed draw;
- the Online fallback (`selectOnlineClientScores`);
- `rank_mode: online` (`selectOnlineUniformly`, uniform within each class);
- `force_minimum`.

Named providers keep their place.

**A finite allowance, the one exception.** Union reads keep their finite row
allowance (`findProviders2RefillLoadCount`), and each phase has one of its own.

- The modern phase may spend its whole allowance.
- If the allowance ends inside the modern phase with too few modern survivors,
  the cursor skips the rest of the modern phase, and the non-modern phase
  fills the band from its own allowance. Availability doesn't depend on
  priority.
- The answer is recorded in
  `urnetwork_findproviders2_modern_priority_incomplete_total`.
- With priority off there is no modern phase, so the single allowance is
  today's.

Strict priority therefore holds whenever the band's modern survivors lie
within one allowance of modern rows: about 2,420 rows for count 20. Native
sources read to exhaustion and have no such exception.

**What the client sees.** Tiers, band offsets and band order are unchanged. The
answer lists providers in draw order, which is no contract.

**Load shift.** Speed answers move onto the roughly 9% of Speed natives that
are modern, wherever a target holds enough. Those providers carry about ten
times their share until more providers update. Non-modern providers keep their
buckets and fill every shortfall.

**The switch.** `rank_modern_first` lives in provider.yml's `egress_index`
block, next to `rank_measured_first`.

- It defaults to true, and `false` is the kill switch.
- It is read per request through `requestEgressIndexSettings`, in the api, alt
  and the proxy.
- Each process publishes its value as
  `urnetwork_findproviders2_rank_modern_first_enabled`.
- The export always partitions, whatever the switch.
- Changing it is a config release and a restart of those readers.

### The gate is retired

**Update 2026-12-25: the gate is gone from the code.** Every lookup requires
modern providers since 2026-12-09, so an explicit switch had nothing left to
do. The switch, the `not_modern` exclusion reason, the shadow counts, the
`urnetwork_stats_provider_modern_gate_*` gauges and the monitor's readiness
signal are removed, and a provider.yml that still carries either key changes
nothing. The members of each bucket by modern outcome stay, as
`urnetwork_stats_provider_modern_members{bucket, outcome}`; a provider's status
still says `not_modern`. The rest of this section is the design as it was.

Priority replaces the modern provider gate (Decisions 3 and 5).

**Code.**

- `RequiresModernProvider(now)` returns the switch when it is set and false
  when it is absent. The signature stays as it is.
- `QualitySpeedModernProviderStart`, `DefaultQualitySpeedModernProviderStart`
  and the `quality_speed_modern_provider_start` key retire. A provider.yml that
  still carries the key decodes it as ignored, and logs that once.
- The gate stays behind an explicit `true`. The `not_modern` exclusion, the
  shadow counts and the counts policy key are unchanged.
- `urnetwork_stats_provider_modern_gate_start_seconds` is no longer published.
- The export's log line and `bringyourctl provider inspect` report the switch
  and priority, and no start.

**Config.** `main/provider.yml` sets the switch false and drops the start
(config 808328a).

**Monitor.** SIGNALS.md §2.29 loses its start windows (`modern-gate-not-ready`,
`modern-gate-flip-drop`). It keeps the fleet-agreement check and the decode
WARN, for an explicit switch.

**Docs.** FP2FIX.md records the decision at its top. Its matrix row becomes
"not required; modern providers are drawn first within each band".

### Provider status

While `rank_modern_first` is on and the gate is off, a provider gets
`not_modern` when all of these hold:

- it holds a Public key;
- it is a Quality or Speed member;
- it is not modern.

It keeps its buckets and numbers.

- **Position.** The reason sits just after `not_eligible` for ARIN non-quality,
  and before `speed_test_missing` and `slow`.
- **Why after ARIN non-quality.** A provider ARIN classifies non-quality reads
  `not_eligible` whatever its modern status, like an ARIN-risk or TLS one. If
  `not_modern` came first, a non-modern provider could tell those anti-abuse
  signals apart (`TestProviderStatusAntiAbuseSignalsAreIndistinguishable`).
- **With the gate on** (an explicit `true`), the gate's own `not_modern` keeps
  its place before ARIN non-quality, whatever priority is set to.
- **With the gate off and priority off**, no provider reports `not_modern`.

Network-only providers keep `network_only`. Online-only providers keep the
reasons that already explain their place.

### The capability probe covers every Online provider

**Eligibility.** `FilterProviderCapabilityProbeEligible` evaluates
`decision.online` with the export's Online inputs, as the provider-status path
does:

- each provider's published country, from its location rollup, passed to
  `egressFacts`;
- the URL-success guard the export last published
  (`getProviderOnlineSuccessBaseline`), set on the filter.

So `no_success` and `low_success` providers, which the export places in no
bucket, stay out. So do hard exclusions.

- Unprobed providers become eligible, and so do providers with a failing ratio
  whose countries keep them Online.
- Without a published guard (absent or expired), every country is exempt, as
  provider status reads it. The probe then measures at most those otherwise
  excluded providers, and the selection metric counts the passes that ran
  without a guard.
- The page's Public-key requirement stays, so network-only providers are never
  measured.

**Population.** Online held 49,417 providers on 10-13, about 1.8× the 27,725
Speed providers of 10-19.

**Capacity is an estimate.** At one measurement per provider per 72-hour
refresh, the probe needs about 690 measurements an hour.

- Main has run `concurrency: 32` and `limit: 128` since 2026-10-15. That swept
  about 21,000 Quality and Speed providers in about 15 hours, about 1,400 an
  hour, so the Online population sweeps in about 35 hours.
- The code defaults, 16 and 64, manage about 580 an hour.

The 690 figure is a floor, not a forecast:

- inconclusive and missing evidence stays due, so unsuccessful measurements
  recur every sweep;
- the settings validate refresh plus minimum sweep interval against the
  seven-day window, not the actual sweep duration.

Acceptance of the widened population reads:

- attempted against recorded measurements;
- the measured sweep duration;
- the tail of evidence age;
- the balance burn of prober shard 255, unsuccessful attempts included.

**Identity churn.** One derived client per measurement attempt is a fraction
of a second's churn per second, against 250–760 a second on 10-21.

### Connect multi client

- `FindProviders2Args.RequireModernProvider` goes in `api.go`, and
  `require_modern_provider` goes in the spec.
- While its post-quantum flag is set, `ApiMultiClientGenerator` sends
  `RequireModernProvider: true` from `nextDestinationsContext` and
  `NextDestinationsForClientId`. It no longer sends `PostQuantumEncryption`
  (Decision 1).
- **The guarantee covers the requests the generator makes, and no more.**
  Destinations from fixed `spec.ClientId` specs, and restored window
  identities, bypass discovery and are not filtered. The window clients'
  `EncryptionModeRequired` still decides them.
- The sticky Fixed IP redial and the recent-exit lookups also go through
  `NextDestinationsForClientId`. Under the profile, a recent exit that is not
  modern comes back as not found, and the window discovers again.
- The capability probe's pinned tunnels never set the flag. They must reach
  providers that have no evidence yet.
- An older server ignores the field. Discovery is then capability-blind, and
  the client fails closed per provider.
- **The caller's own devices (2026-11-24).** A provider named by `client_id`
  in the caller's own network is answered without the requirement
  (`readFindProviders2NamedModern`). The probe cannot reach a device that
  provides only to its network, so a client in post-quantum mode could
  otherwise never connect to its own devices. The window client still runs
  `EncryptionModeRequired`, so a device that cannot seal the session costs a
  failed dial, never plaintext. Only the named providers the modern check
  refused read their network, one indexed statement per request.
- **Hosted proxy devices can enable end-to-end encryption.**
  - The proxy applies each device's profile through the sdk
    (`toConnectPerformanceProfile` passes `PostQuantumEncryption` through), and
    the spec documents `post_quantum_encryption` for hosted profiles.
  - So a proxy built with the new connect sends `require_modern_provider` from
    its in-process discovery.
  - That is why readers deploy only after the index is rewritten
    ([Rollout](#rollout), step 2).
- The sdk, the apps and the JS remote device need only the connect bump.

### The location list

Added on 2026-11-24, before post-quantum turns on by default in the apps, so
a client in post-quantum mode is never offered a location it cannot connect
to. Made every list on 2026-12-10 (owner: "Modern-only list (Recommended)"),
once every lookup required modern providers: no client, post-quantum on or
off, is offered a location whose lookups answer no provider.

- **The count.** The score export counts, in each target's `ClientFilter`,
  the modern providers of the same public population as `Count`
  (`ModernCount`, `ModernNetReliabilityWeight`), and marks the filter
  `ModernCounted`. A filter from an export before the count decodes
  `ModernCounted == false`.
- **The list.** Every list publishes only modern supply
  (`locationSupply.listed`), whatever the request sent: the initial list
  (`GET /network/provider-locations`), the blank list and every search
  (`find-provider-locations`), and through them a hosted proxy's local api
  (localclient) and the mcp server's location tool and proxy location. A
  location is listed only when its filter counted a modern provider, with its
  modern provider count and a stability decided by its modern providers'
  weight. A filter that was not counted shows no modern supply and is not
  listed; every export has counted since 2026-11-24. `require_modern_provider`
  is accepted and changes nothing.
  - Until 2026-12-10 only a request with the field was answered so, and it
    listed an uncounted filter as without the field, for an api that ran ahead
    of the first counting export. Without the field the list was
    capability-blind.
- **The candidates.** The locations a list considers, with their names and
  hierarchy, come from the location cache (`UpdateClientLocations`): every
  country with counted public supply for the blank list, and for a search the
  matches, their parents and a matched place's top cities and regions. The
  cache counts all public supply, modern or not, so it is a superset of the
  modern locations, and no list publishes its count. Its counts still choose
  which cities and regions a search for a country suggests.
- **The client.** The sdk asks with the field, for the blank list and every
  search, while its performance profile has post-quantum encryption on; with
  it off it reads `GET /network/provider-locations` for the blank list. Both
  list the same since 2026-12-10. The sdk's blocked-locations screen offers the
  countries the same GET lists, so it offers only countries with modern supply
  to block; a country already blocked stays on its list.
- **Deploy order.** The change is the reader's (api, and the proxy and mcp
  that read the same filters); the export has counted since 2026-11-24, so a
  reader on the change lists modern supply at once.

### The carrier list

Added on 2026-12-14, by the location list's rule (owner, 2026-12-10:
"Modern-only list"): no client is offered a mobile carrier whose lookups
answer no provider. The carrier filter (`model/provider_carrier_model.go`,
2026-12-07) reads one process-wide listing of the connected public providers
whose fresh carrier facts are a mobile network's, read again at most every
five minutes. Until 2026-12-14 it counted every such provider, modern or not.

- **The count.** The listing's read marks each provider modern as a lookup
  decides a provider it does not draw from the score index
  (`readProviderLookupModernClientIds`, which a lookup's named providers use
  too): once the post-quantum marker is set, membership of
  `{provider_modern}`, the score export's own decision (`ClientScore.Modern`),
  within each member's proof deadline; before it, the probe's evidence of the
  last seven days. A provider that is not modern counts nowhere and names no
  carrier. The export holds no carrier facts, so it cannot count modern
  providers per carrier as `ClientFilter.ModernCount` counts them per
  location; its published set is the same decision.
- **The list.** `/network/find-provider-carriers` lists a carrier for a
  location or group only with at least `MinListedProviders` (5) modern
  providers there, with their count, named by the organization most of them
  carry, for every client.
- **The filter.** find-providers2's `carrier` filter matches only where the
  listing lists the carrier, and keeps only the carrier's modern providers, so
  the privacy floor counts providers a lookup can answer. A provider named by
  `client_id` is still answered without the filter.
- **The cost.** One decision per listing read, after the replica's connection
  is released: with the marker set, one Redis transaction over the listing's
  providers; before it, their evidence rows, 256 a statement. A failed
  decision fails the read, so the process answers the listing it had, or the
  error, never one that counts providers no lookup answers.
- **Deploy order.** The change is the reader's: the api, and any process that
  answers a lookup in process (a hosted proxy's local api). The set and the
  evidence it reads are already published, so a reader on the change lists
  modern supply at once.

### Observability

- **Outcomes.** `urnetwork_findproviders2_outcomes_total` gains `capability`:
  `none`, `modern`, `post_quantum` or `modern_post_quantum`.
  `monitor/signal_provider_count.go` keeps its zero-share cohorts to
  `capability!~"modern.*|post_quantum"`, which still counts series without the
  label.
- **Selection.** Selection outcomes gain the reason `filtered_capability`, for
  modern and post-quantum refusals; the latter count as `filtered_hard` today.
  A modern-only request whose targets hold no modern page reads nothing. It
  reports `filtered_capability`, or `returned_small_filtered_capability`, from
  the rows it left unread, not `cache_empty`.
  The selection schema goes from 2 to 3, and `monitor/signal_provider_selection.go`
  learns the reason.
- **New counters.**
  - `urnetwork_findproviders2_answered_modern_total{rank_mode, band, modern}`:
    providers answered per band (`native`, `borrowed`, `online`). Named
    providers are not drawn and are not counted.
  - `urnetwork_findproviders2_modern_partition_total{source, state}`: targets
    read per source (`native`, `union`) and state (`partitioned`, `absent`,
    `stale`).
  - `urnetwork_findproviders2_modern_priority_incomplete_total{rank_mode}`:
    answers whose allowance ended inside a modern phase.
- **Shadow counts** gain an `online` bucket, in the export's
  `[nclm]modern online providers:` log line and in
  `urnetwork_stats_provider_modern_gate_shadow{bucket="online"}`.
  - The dashboard snapshot carries it as `ModernOnlineCounts`.
  - The snapshot decoder refuses unknown fields, so the counts policy key goes
    to schema 6, and each version reads its own snapshots.
- **Probe paging.** The probe's stall page (SIGNALS.md §2.19g) fires past six
  hours when any of these holds:
  - priority is on in any reader;
  - modern requests were answered in the last day;
  - the gate is on.

  A stalled probe ages every provider out of priority and modern requests
  within seven days.

### Rollout

0. **Before 2026-11-11 00:00 UTC, whatever this work's schedule.**
   - Done on 2026-10-28:
     - config 808328a was pushed;
     - config-updater `2026.10.28-outerwerld-1084072720` (`restart: false`)
       was deployed at 18:28Z, and edge-0, edge-1, edge-3 and edge-4 had
       published it by 18:41Z;
     - no block restarted for it.
   - Then, at 22:37–22:48Z, the deploys in the deploy record below recreated
     every taskworker, api and alt block. They also retired the gate's start
     in code, so 2026-11-11 no longer turns anything on.
   - The taskworkers' exports log the switch as false. Reading
     `urnetwork_stats_provider_modern_gate_on` everywhere is still open.
1. **connect.** Merge the args field, the spec entry and the generator change.
   Hold the release until step 5.
2. **server.** Bump connect, then ship the index flag, the partition, the
   filter, priority (on), status, the probe, the gate default, the metrics and
   the monitor changes. There is no migration.
   - **Taskworkers first** (export, probe, gate).
     - Wait until every old taskworker is gone and `client_score_modern_v1_ready`
       holds an export start later than the last old one's exit.
     - Then deploy the **readers** (api, alt, proxy).
   - The proxy needs this order: it is a reader, and it carries the new connect
     generator for hosted devices. If it came first, it would read old pages as
     `absent` and answer its end-to-end devices empty.
   - An old reader ignores the flag and the metadata, so the taskworkers can go
     first safely.
   - Roll the readers out in stages, watching
     `urnetwork_findproviders2_answered_modern_total` and load on modern
     providers. The kill switch is `rank_modern_first: false`, with a config
     release and a reader restart.
3. **capability_probe.yml.** Already in place: main's file has set
   `concurrency: 32` and `limit: 128` since 2026-10-15. After the widened
   population's first sweep, accept it on the probe metrics above.
4. **Docs.** FP2FIX.md, capprobe/README.md and SIGNALS.md §2.19g and §2.29
   change with the merge.
5. **Clients.** Release connect, the sdk and the apps only once all of these
   hold:
   1. every reader runs the new server;
   2. no taskworker on the old code remains, so no old export can still be
      writing;
   3. `client_score_modern_v1_ready` holds an export start later than the last
      old taskworker's exit, so one complete new export ran after the last old
      writer;
   4. `modern_partition_total{state="absent"}` has stopped growing;
   5. modern-only requests answer with modern providers for one native-heavy
      target, one target answered from the union and Online fallback, and one
      `force_minimum` request.

   Record that marker value and those answers in the release notes. Elapsed
   time and reader versions alone are not the gate.

| Client | Server | Result |
| --- | --- | --- |
| new (modern) | new, after step 5's checks | modern providers only |
| new (modern) | old | field ignored: capability-blind, the client fails closed per provider |
| sends `post_quantum_encryption` | new | providers with a probe's post-quantum evidence only (declaring providers until 2026-11-13; FP2-PROTOCOL.md §12.8) |
| neither | new | unchanged, plus priority |

#### Deploy record, 2026-10-28

Server `b916c957d` (this design plus the fenced publication fix in
FP2-MODERN-REVIEW.md, "Implementation follow-up") and connect `7ec0551e`,
built with `warpctl build` from the local checkouts. No migration ran:
production and the build were both at 897.

| Service | Version | Deployed (UTC) |
| --- | --- | --- |
| taskworker | 1084248310 | g1 22:37–22:39, g2 22:40–22:42 |
| api | 1084269800 | 22:40–22:45, in 25/50/75/100% waves |
| alt | 1084250400 | crisp and fireside, 22:44–22:48 |
| proxy | 1084253300 | blocks g1–g10 one at a time, 22:49–23:20 |

- **Taskworkers:** the first new export finished at 22:40:17Z. It logged
  31,602 Online providers, 23,225 of them modern. The other 8,377 were 6,377
  not post-quantum, 163 without resizable windows, 1,112 without evidence and
  725 with stale evidence. Exports log the gate off and `rank_modern_first` on.
  No export logged an update error or a lost publication.
- **Step 2's gate:** the old taskworkers were silent from 22:43:25Z. New
  exports completed at 22:44:36Z and 22:47:41Z. Exports run one at a time, so
  the second started after the last old writer, and its marker covers only new
  writes. Proxy deployed after it.
- **Readers:**
  - api's waves were each ready in 30–55 s, with 5xx flat;
  - alt's new containers took over by 22:47:52Z;
  - every proxy block ended with one new container per host and no restarts.
- **Redis:** dial timeouts ("failed to dial … i/o timeout") rose across api,
  proxy and taskworker after 22:40Z.
  - api peaked at about 100 per 10 minutes at 23:10Z, against a baseline under
    10. By 23:34Z the timeouts were fading.
  - Redis CPU, rejections and new connections stayed flat, and GETs fell.
  - The added commands came from the monitor's PTTL scans and the IP rate
    limiter, most likely from hosted devices reconnecting after the proxy
    swaps.
- **Rollback:** hotfix 3 (taskworker 1084050840, api 1084052700, alt
  1084056600, proxy 1084055340).
- **Afterwards,** taskworker 1084302400 and api 1084304170 from `72fcd28b2`
  (the points-leaderboard fallback) began replacing these. `72fcd28b2` changes
  none of the FP2 code.

**Before the client release (step 5),** these are still open:
- reading the marker's value itself, which the logs above only bound;
- `modern_partition_total{state="absent"}` no longer growing;
- modern-only answers for the three targets in step 5.

### Tests

Each change has a test at the layer where its behavior shows.

**server/model, the index and partition**

- `Modern` is set in every page set, and is false for every non-modern outcome,
  Online-only providers included.
- A network-only provider is modern exactly when its evidence is, never by
  its declaration (until 2026-11-13: exactly when it declared).
- Pages are single-class, modern first, with the counts format unchanged.
- The manifest's `ModernPages` and the union metadata's checksums describe the
  pages written.
- An old reader decodes the new pages and manifest.
- A new reader decodes an old page as not modern and an old target as `absent`.
- Incomplete publication, mismatched counts, and a missing or mismatched
  modern page read as `stale`.
- An interrupted export with unchanged counts, including a zero-modern
  predecessor, leaves modern providers discoverable within the read allowance.
- Overlapping exports and lost-response retries cannot restore an older
  writer's authority or commit a partial payload. A failed shorter-lived
  export keeps its dirty metadata until the surviving old payload expires.
- Modern-only recovery activates retained page references once, preserves the
  read allowance and per-provider filtering, and leaves valid non-modern
  pages unread.

**server/model, priority**, through `FindProviders2` with both native and
legacy readers:

- The cross-facet target: 1,000 eligible non-modern dualstack natives and 100
  modern v4-only natives, count 20. The answer holds 20 modern providers.
- Modern providers placed beyond the first load.
- Modern candidates refused by live checks (offline, ARIN, a failed
  validation), which the refill reads past.
- Genuine modern exhaustion, then non-modern fill.
- An allowance ending inside the modern phase, recorded as incomplete and still
  filled.
- Two-pass validation.
- Uniform draws within each class for `rank_mode: online`.
- With `rank_modern_first: false`, every existing selection test passes
  unchanged.

**server/model, the request filter**

- Non-modern providers are absent from every band, from `rank_mode: online`,
  from `force_minimum` and from named answers.
- No read is spent on a refused candidate.
- A zero answer reports `filtered_capability`.
- A named read error fails the request.
- With `post_quantum_encryption` too, the answer is the intersection.
- Named classification, in both named-only and named-plus-discovery requests:
  - Announce Public with post-quantum, then a return-only provide: the
    declaration and the evidence remain, and the id is refused.
  - A network-only provider with modern evidence is answered; one that only
    declares is refused (since 2026-11-13).
  - Public plus Network requires evidence.

**server/model, the gate**

- An absent switch is off at every instant, 2026-11-11 included.
- An explicit `true` is on, and the start key is ignored.

**server/model, probe eligibility.** Compared against exported Online membership
through the production loader, with a published guard:

- not eligible: a non-exempt provider with no URL success, one below the Online
  ratio, and a hard exclusion;
- eligible: an exempt-country provider, an unprobed one, and an ordinary
  failing-ratio provider that stays Online.

Also covered: a pass without a guard.

**server/model, provider status.** Every combination of priority and gate:

- `not_modern` appears with the gate on;
- with the gate off and priority on, it appears only for non-modern natives;
- with both off, it never appears.

**Rollout**

- New readers with old pages, and with mixed publication.
- The marker is written only after a complete export.

**server/api.** `TestSpecConformance` with the new field.

**connect.**

- With the profile's encryption on, window discovery, family discovery and the
  named redial carry `require_modern_provider` and not
  `post_quantum_encryption`.
- With it off, neither is sent.
- Fixed and restored destinations are unchanged.

**monitor.**

- The provider-count cohorts exclude capability requests.
- The selection signal knows `filtered_capability`.
- §2.29 works without a start.
- The probe page follows priority, modern requests and the gate.

## Review corrections

The peer review (FP2-MODERN-REVIEW.md) found four issues and asked for four
clarifications. Each is addressed here.

1. **A draw wrapper can't enforce priority ahead of facets.** Adopted the
   modern-first page partition, the phased traversal and quota, two-pass
   validation, and an explicit allowance policy. Dropped the 2% coverage claim.
   See [the partition](#the-modern-first-page-partition) and
   [priority](#priority-within-each-band).
2. **The widened probe lacked the Online inputs.** Eligibility now loads the
   published country and the published URL-success guard, and defines the
   no-guard case. See [the probe](#the-capability-probe-covers-every-online-provider).
3. **No Public key doesn't prove a Network provider.** The named query reads
   Network-key presence, and a client with neither key is refused. See
   [named providers](#the-request-filter).
4. **Client rollout needs a completed export.** Step 5 gates on drained old
   exporters, the readiness marker after the last old writer, and verified
   modern-only answers. See [Rollout](#rollout).
5. **Clarifications.**
   - Probe capacity is an estimate with acceptance metrics.
   - Modern doesn't imply sealable.
   - The generator's guarantee covers only the requests it makes.
   - The status tests cover every priority and gate combination.

## Alternatives considered

- **Keep the gate beside priority.** The owner chose to replace it.
- **Prioritize the loaded sample only.** This would be simpler, but a
  facet-ordered first load can hold no modern provider while a whole family of
  them goes unread. That breaks Decision 2. Rejected in review.
- **Dedicated modern pools.** These duplicate the modern subset. Memory would
  grow toward twice the index as the fleet updates. The partition reorders
  pages instead.
- **Read the evidence per candidate per request.** That puts a Postgres read on
  the hot path. The flag in the index is free at request time.
- **A tier demerit for non-modern providers.** This would cross bands.
- **A weight boost instead of strict priority.** Declined (Decision 2).

## Risks

- **Load concentration** on modern providers until the fleet updates. The kill
  switch reverts it per reader; roll the readers out in stages.
- **Supply for end-to-end users.** It is the modern natives plus the modern
  Online-only providers the widened probe finds. A country without one answers
  empty. Since 2026-11-24 the location list of a post-quantum client leaves it
  out, since 2026-12-10 every list does (Decision 9), and since 2026-12-14 the
  carrier list leaves out a carrier without five modern providers there.
- **Probe load** is about 1.8× today's at least. It is accepted on measured
  throughput, not on the estimate.
- **A stalled probe** ages evidence out over seven days. Priority then draws as
  today, and modern-only requests answer empty. The page covers this.
  - Since 2026-12-09 every lookup is modern-only, so a stalled writer empties
    every answer, since 2026-12-10 every location list, and since 2026-12-14
    the carrier list. The writer is the URL probe's post-quantum turns, about
    every four hours per provider. While the post-quantum marker is held,
    which it is while turns keep storing post-quantum outcomes, a provider is
    modern only with a positive in the last eight hours, so turns that stop
    sealing empty every answer within about eight hours. Turns that store
    nothing clear the marker, and the seven days of evidence remain.
  - The warp alerts (`grafana/alerting/modern-evidence.yml`) cover both:
    - `ModernEvidencePositivesDropped` warns when the probe's positives fall
      under a fifth of their usual rate for about an hour;
    - `ModernEvidenceStalled` warns after four hours without a positive, one
      refresh period, and holds a longer stop;
    - `ModernEvidenceAging` warns once under 0.8 of the evidence is younger
      than a day, and `ModernEvidenceAgingCritical` pages at half, about a
      day into a stop and six days before the evidence goes stale;
    - `ModernShareDropped` warns and `ModernShareCollapsed` pages on the
      online modern share, the eight-hour case;
    - `FreshEvidenceDropped` warns on the share with fresh evidence.
- **Network-only supply.** Since 2026-11-13 no declaration counts, so a
  network-only provider without fresh evidence drops out of modern-only and
  post-quantum answers. Its own network's requests without those fields still
  get it. The client verifies every session.
- **Partition reads.** A stale partition consumes more of the finite read
  allowance. The partition-state and incomplete-priority counters show the
  resulting recovery work and any priority limit.
- **Step 0 has a deadline.** A taskworker still on the old code reads an absent
  switch as the 2026-11-11 start.

## Files

**server:**

- `model/network_client_location_model.go`: `ClientScore.Modern`, the
  request field, the export's marker, the named read, the
  phased quotas, and the band draws in `FindProviders2`.
- `model/network_client_score_targets.go`: the modern-first split.
- `model/network_client_score_modern.go` and
  `model/network_client_score_modern_publication.go`: union metadata, fenced
  publication, partition states and readiness.
- `model/network_client_score_native.go`: the manifest's `ModernPages` and the
  native traversal.
- `model/network_client_score_read.go` and
  `model/network_client_score_cursor.go`: the metadata read, the states, the
  phased cursor and the stale detection.
- `model/egress_index.go`: `providerEgressDecision.modern`, `rank_modern_first`
  and its gauge, and the gate default.
- `model/network_client_score_rank.go`: `rankClientScore`.
- `model/egress_modern_provider.go`: the named classification, and the Online
  shadow bucket.
- `model/provider_capability_probe.go`: eligibility with the Online inputs.
- `model/provider_status_model.go`: `not_modern` under priority.
- `model/provider_carrier_model.go`: the carrier list and filter, which count
  modern providers only, decided by
  `model/network_client_location_select.go`'s
  `readProviderLookupModernClientIds`.
- `model/network_client_selection_prefilter.go`,
  `model/network_client_selection_evidence.go`,
  `model/network_client_selection_metrics.go` and
  `model/network_client_location_model_stats.go`: the refusal,
  `selectModernFirst` and the metrics.
- `controller/stats_collector.go`, `bringyourctl`, and the `monitor` signals.
- `FP2FIX.md`, `capprobe/README.md` and `monitor/SIGNALS.md`.

**connect:** `api.go`, `ip_remote_multi_client_api.go`,
`ip_remote_multi_client.go` (the comments), `api/bringyour.yml`, and the
discovery test.

**config:** `main/provider.yml` (step 0, pushed) and
`main/capability_probe.yml` (step 3).

**sdk, apps:** the connect bump only.
