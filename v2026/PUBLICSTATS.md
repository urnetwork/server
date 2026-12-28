# PUBLICSTATS — the public network stats dashboard

2026-08-17. The grafana public dashboard "urnetwork / network stats"
(`grafana/dashboards/public-traffic.json`, uid `urnetwork-public-traffic`,
tagged `public`) was expanded from 20 panels to 55: a two-band KPI header,
live traffic and devices, the provider network (world map, top countries,
share, reach), growth, the weekly subnet block clock and ledger (since
2026-10-15 the settlement epoch clock), and alpha economics. It is
published read-only, no login, by `bringyourctl grafana load-defaults` (see
`grafana/grafana.go`) and listed at
`<env>-grafana.<domain>/stats`; the uid is unchanged so the existing public
url (access token) is preserved.

## Data sources

Everything is PromQL against the warp mimir (`warp-mimir`), fed by the
service stats pushers (`grafana.go`; series are per process, keyed by
{env, service, block, host, instance}). Two families are public:

- connect-fleet series, always aggregated across the fleet with `sum(...)`
  and `{instance!=""}` (a redeploy's overlapping old+new processes stay
  separate series): `urnetwork_connect_transfer_bytes` (contract-settled,
  acknowledged bytes — "bytes carried"), `urnetwork_connect_resident_clients`
  (distinct devices), `urnetwork_connect_exchange_io_bytes_total{sent,data}`
  plus `urnetwork_connect_exchange_local_bytes_total{sent,data}` (live relay
  throughput: bytes over exchange sockets plus the same traffic delivered in
  process, transports and forwards alike, which connect counts as the socket
  would, so the sum stays continuous as blocks turn in-process delivery on;
  both terms sum over the `op` label, and the local term falls back to zero
  only where the socket term has a sample, so a Mimir gap stays a gap),
  `urnetwork_connect_connection_new` (new
  connections per minute).
- the operator measurements `urnetwork_stats_*` from the taskworker stats
  collector (`controller/stats_collector.go`), read with `max(...)` because
  every taskworker publishes the same value. This work added, on the same
  5-minute db tick / 60-second chain tick:
  - `users_24h` — block-users predicate over a rolling 24h window
  - `online_providers`, `online_providers_by_country{country_code,country}`,
    `provider_regions`, `provider_cities` — one scan of the connected valid
    public provider population (`model.CountProvidersByCountry`; the same
    predicate as the public `/stats/providers-map`). `countries` is now the
    number of countries in that result, so the two can never disagree. The
    per-country vec deletes series for countries that lost their last
    provider (`statsGaugeVec.replace`) so they go stale instead of pushing a
    stale count forever.
  - `block_number`, `block_start_seconds`, `block_end_seconds` — the subnet
    block clock (`model.SubnetBlockStart` etc.), so the dashboard's progress
    gauge and countdown are `time()` arithmetic against exported truth
    rather than a genesis constant copied into json. Renamed `epoch_*` by
    the settlement epoch clock below.
  - `block_miner_claims_alpha`, `block_miners_claimed` and their
    `prev_block_*` — MinerClaimed events in the st_event mirror windowed by
    chain block like deposits and emissions (`model.SumStMinerClaimedInBlockRange`).

### The settlement epoch clock (2026-10-15)

The stats window by the SN25 settlement epoch instead of the pre-mainnet
Sunday block. The clock is `controller/stats_epoch_clock.go`, and it is the
stats collector's alone: `model/sn_model.go`'s Sunday clock is unchanged,
because the points leaderboard, its payout-period rollup
(`account_payment_block`) and the points readiness signal still use it.

- **Epochs are the coordinator's.** The collector reads the coordinator's
  policy schedule (`policyCount`, `policyByIndex`) and computes
  `currentEpoch`, `epochStartBlock` and `epochEndBlock` the way the contract
  does. On mainnet epoch 0 was 7,200 blocks from block 9,240,028, and every
  epoch from 1 on is 50,400 blocks from block 9,247,228 (the policy the
  governance Safe scheduled at block 9,240,407). That schedule is built in
  for the time before the first chain read; the schedule is read again in
  each new epoch.
- **Times are block-derived.** A mined boundary's time is its header
  timestamp. The epoch's end, and the block the chain is at between reads,
  are projected from the finalized head at the configured 12 s a block. The
  head is the one chain read per minute the collector already made; the
  schedule and the boundary timestamps are read about once an epoch.
- **Gauges.** `epoch_number`, `epoch_start_seconds`, `epoch_end_seconds`,
  `epoch_start_block`, `epoch_end_block`, `prev_epoch_start_seconds`, and
  the accumulators `epoch_users`, `epoch_demand_deposits_alpha`,
  `epoch_miner_emissions_alpha`, `epoch_miner_claims_alpha`,
  `epoch_miners_claimed` with their `prev_epoch_*`. The accumulators sum the
  st_event mirror over the epoch's blocks, `[epoch_start_block,
  epoch_end_block)`, and the previous epoch's. Emissions and claims include
  settlement v2's vault2 events (`V2EmissionCaptured`, `V2Claimed`). An
  epoch's emission is captured in the next epoch's first 120 blocks, so it
  counts in the epoch it is captured in. Demand deposits also count the
  deposits made outside the coordinator, by the epoch they were for (below).
- **Previous users.** `prev_epoch_users` comes only from the finished
  epoch's own snapshot (`stats.epoch_users.<epoch>`, a new redis prefix), so
  it starts at the first rollover after deploy and a Sunday block's snapshot
  is never read as an epoch's. A previous value that does not apply is
  withdrawn (NaN, which warp's push receiver drops, so the series goes stale
  within Mimir's five-minute lookback) rather than left holding an older
  epoch's.
- **Deprecated aliases.** Every epoch gauge is also published under its
  former `block_*` name with the same value, for stats feeds deployed before
  the epoch clock. The dashboards read the `epoch_*` names; the aliases are
  only on the internal signals dashboard (`deprecatedBlockAliasMetrics`) and
  can go once no older feed runs.

### Demand deposits made outside the coordinator (2026-12-05)

`epoch_demand_deposits_alpha` and `prev_epoch_demand_deposits_alpha` sum the
coordinator's `Deposited` events in the epoch's blocks. The coordinator
credits a deposit to the epoch it lands in, so block and epoch agree for its
deposits. A deposit paid by another route emits no `Deposited` event. On
mainnet the coordinator took no deposit for epochs 7 and 8: epoch 7's did not
land, and epoch 8 was at zero price. On 2026-11-30 the operator paid both,
3,000 α each, from its own funds into the settlement v2 vault, in one escrow
transaction in epoch 8's blocks. The feed read 0 for both epochs, and in epoch
9 its `prev_demand_deposits_alpha` read 0.

- **The ledger.** `controller/stats_off_coordinator_deposits.go` lists each
  deposit made outside the coordinator, by coordinator deployment: the
  transaction that took it into the vault, its block, the epoch it was for and
  its amount, with the public record it was read from. A deposit is listed
  once its transactions are final, and an entry never changes after that.
- **The rule.** The collector adds a listed deposit to the epoch it was for,
  never by its block, so two epochs paid in one transaction don't both count in
  that transaction's epoch. Epochs 7, 8 and 9 each read 3,000 α.
- **Counted once.** A listed transaction that the mirror holds as a
  coordinator `Deposited` event is left to the mirror, which counts it in the
  epoch of its block, so a deposit counts once whichever record holds it. A
  coordinator deposit and a different listed deposit for one epoch both count.
- **Only the stats read the ledger.** The deposit task's idempotency check and
  `bringyourctl`'s display read the coordinator's events alone.
- **No other figure counts these deposits.** `epoch_miner_emissions_alpha`
  sums `V2EmissionCaptured`'s `amount`, the emission the vault captured. The
  surplus assigned to an epoch's pool, which carried these deposits into epoch
  8's pool, shows only in that event's `funded_through`. `staked_alpha` is
  the reserve sink's principal, which only coordinator deposits reach.
  `epoch_miner_claims_alpha` counts the alpha again only when providers claim
  it, as the vault's payout rather than a deposit. ur.xyz's `/mainnet` lists
  each epoch's deposit from its own data, and its operators page shows this
  feed.
- **History.** Mimir keeps the samples published before the ledger, which
  read 0 for epochs 7 and 8. A history built from those samples, such as
  ur.xyz's per-epoch history (it reads the first sample after each epoch
  ends), still shows 0 for them.

### The extender network (2026-09-13, connect/EXTENDER.md M)

Four more public gauges on the same 5-minute db tick, and an `extender
network` row on the public dashboard between the provider network and growth:

- `online_extenders` and
  `online_extenders_by_country{country_code,country}` — extenders that are
  active with at least one active probed address
  (`model.CountExtendersByCountry`, one scan). An extender is a host that
  relays client traffic to the operator and to providers on paths that would
  otherwise be blocked; the directory already gives its address away, so its
  per-country count publishes nothing new. The country label is the name of
  the country location the activation resolved
  (`network_extender.country_location_id`, stored by the activation handler
  through `model.CreateLocation`), or the upper-case code for a row not yet
  filled by an activation. The vec replaces its whole label set like the
  provider one, so an emptied country goes stale rather than pushing forever.
  An extender whose activation resolved no country at all counts in the total
  and has no series.
- `online_providers_by_ip_family{ip_family}` and
  `online_extenders_by_ip_family{ip_family}`, with `ip_family` one of `ipv4`,
  `ipv6`, `dualstack` — **always all three series**, so a family with no
  members is a zero and never an absence. A provider's family comes from
  `network_client_location_reliability.ipv4_proven`/`ipv6_proven`: both is
  dualstack, v6 alone is ipv6, everything else is ipv4 (a row written before
  those columns reads as v4-only everywhere else in this schema). An
  extender's family is the families it has active address rows on. The family
  counts of either population sum to its total, and the provider split comes
  out of the existing per-country scan rather than a second pass.

`/stats/providers-map` gains `extender_count` on every region entry, always
present: `GetProvidersMap` runs a second aggregate of the online extenders by
`network_extender.region_location_id` and merges it with the provider
aggregate, so a region with extenders and no providers is exported with
`provider_count` 0. An extender located only to its country is placed under
the country location's own name at the country centroid; one with no location
at all is counted in the gauges only.

Derived numbers are plain PromQL: new networks in range/per day
(`total_networks` minus its `offset`), staked and block amounts in USD
(× `alpha_usd`), price change (`offset 24h`/`7d`), block progress and
countdown (`time()`), provider share (`topk(6)` plus the remainder).

## Internal measurements: the contract gauges

Six gauges from the same collector tick are deliberately **not** public
(connect/EXTENDER.md M3, M4). They are listed in `grafana_test.go` as
`internalMeasurementMetrics`, which requires them on `providers.json` and
keeps them out of `publicSafeMetrics`:

    urnetwork_stats_open_contracts                transfer contracts open now
    urnetwork_stats_contracts_24h                 contracts created in the trailing 24h
    urnetwork_stats_open_contracts_with_extender  of the open ones, those with an extender party
    urnetwork_stats_contracts_with_extender_24h   the same over the trailing 24h
    urnetwork_stats_open_disputes                 disputes raised and not yet decided
    urnetwork_stats_disputes_24h                  contracts created in the trailing 24h that are disputed

A gauge is a point in time, so each number comes in two forms. The open counts
read the partial indexes on `transfer_contract` (`open`, and `dispute AND
outcome IS NULL`) plus an existence probe of `contract_extender` over the open
set, which is cheap because the open set is small.

### The hour bucket cache

The 24 hour counts are bucketized in one hour blocks of `create_time`
(`model/contract_stats_model.go`). A complete bucket never changes, so it is
computed once — by whichever taskworker needs it first — and cached in redis
under `stats.contract_hour.<unix bucket start>` as json with a 26 hour ttl. A
cold cache is filled with **one grouped query per table** over the whole
missing range (`date_trunc('hour', create_time)`), not one query per bucket.
A bucket counts as complete only once its hour has been over for a minute, so
an insert still in flight when the hour turned can never freeze a short count
into the cache; until then that bucket is counted live, as the current partial
one always is. The 24 hour value is the 23 closed buckets before the current
one plus the current partial one, so the window is at most 24 hours long and
no contract is counted twice.

A bucket's contract and dispute counts are one range scan of the
`transfer_contract` primary key with `count(*) FILTER (WHERE dispute)`.
Contract ids lead with the millisecond they were minted, within 15 minutes of
the contract's `create_time` (`model.ContractIdCreateTimeRange`), so the
bucket's contract id range holds every contract it counts, and its
`create_time` predicate stays as the filter that decides the bucket, wrapped
in `IS TRUE` so it is never an index condition (a skip scan of
`transfer_contract_destination_id_create_time` otherwise outbids the id range,
whose selectivity PostgreSQL cannot estimate). No index on `create_time` is
needed. Its
extender count is a range scan of `contract_extender` by the
`(create_time, contract_id)` index the extender work added, so it is never a
probe per contract. Every party row of one contract copies the contract's own
`create_time` at insert, so a contract never straddles two buckets.

The clock is a parameter (`model.CountContracts(ctx, now)`), so the window is
placed by the caller and the tests never sleep.
`model.Testing_ContractHourCacheStats` reports what the last window did —
buckets from redis, buckets filled, fill queries, buckets counted live — which
is how the tests tell a consulted cache from a rescanned range.

## The providers dashboard

`grafana/dashboards/providers.json`, uid `urnetwork-providers`, title
`urnetwork / providers`, internal (no `public` tag). It has one template
variable, `env`, from
`label_values(urnetwork_stats_online_providers, env)`, and no block or host
variable: every gauge here is replicated by every taskworker and read with
`max(<metric>{env="$env"})`, so a fleet breakout would only split one
measurement. Rows: population (providers and extenders with their family
splits), contracts (each of the six gauges as a stat and a time series),
ratios (the share of open contracts with an extender party, the 24 hour
dispute rate), and the top 10 provider and extender countries.
`TestProvidersDashboardPinsInternalMeasurements` pins all of that and fails if
a contract gauge ever reaches a public dashboard.

## What is deliberately NOT public

`grafana/grafana_test.go` `TestPublicDashboardsQueryOnlyPublicSafeMetrics`
allowlists the metrics a `public`-tagged dashboard may query and rejects any
`by (host|instance|block|service|env)` breakout. Adding a metric to
`publicSafeMetrics` is a publication decision. Left out on purpose: error and
auth taxonomies (`contract_failures`, `control_frame_failures`,
`auth_jwt_*`), drain/deploy/readiness state, redis/pg/allocator internals,
exchange mesh topology, `build_info`, per-provider or per-network numbers,
payouts and balances (auth-gated on the api today), consumer geography
(only provider geography is published, as `/stats/providers-map` already
does).

## Unlisted public dashboards

A dashboard tagged both `public` and `unlisted` is published the same way,
but the warp front leaves it out of `/stats` and `/stats.json`, so only those
given its link find it. `bringyourctl grafana load-defaults` prints its link
under "Unlisted public dashboards". `publicDashboardOwnMetrics` in
`grafana/grafana_test.go` lets one named public dashboard query metrics
outside `publicSafeMetrics`, each entry a publication decision for that
dashboard's unlisted share only. The one entry is
`grafana/dashboards/proxy-test-shared.json`, "urnetwork / proxy test
(shared)": the proxy test dashboard over all countries with fixed queries,
including the runner's `urnetwork_proxy_test_build_info` version, for one
outside viewer (owner decision, 2026-11-09). Its panels show only the
runner's labels (country, outcome, phase, stat, call, version);
`grafana/proxy_test_shared_dashboard_test.go` holds it to the internal
`proxy-test.json`.

## Grafana public dashboard constraints (verified against 13.x)

- No template variables (`$env`); built-ins `$__range`, `$__rate_interval`,
  `$__interval` are interpolated by the prometheus backend and work, as do
  `offset $__range` and `time()`. Frontend-only globals (`$__from`, …) do not.
- Hidden (`hide: true`) queries are not executed publicly — none are used.
- The world map is a geomap markers layer over an instant table query of the
  per-country gauge, placed by looking `country_code` up in grafana's
  bundled `public/gazetteer/countries.json` (upper-case ISO alpha-2, which is
  why the collector upper-cases the db's lower-case codes). Basemap tiles
  come from CARTO and are fetched by the viewer's browser.
- Daily bars (`increase(...[1d])`, min step 1d) align to UTC midnight and
  show complete days only.

### Missing points are not zero traffic

The public panels intentionally do not zero-fill or span missing samples. A
gap in `live throughput` means Mimir returned no stored evaluation for that
interval; it does not mean the network carried zero bits. This distinction is
especially important because the build-info control is independent of user
traffic.

The 2026-09-01 investigation found matching multi-hour gaps across Connect
throughput/resident-client metrics and independent taskworker provider/network
gauges. Every endpoint correlated with a Mimir fleet restart. The Grafana
bundle used an ephemeral local TSDB directory while Mimir's clean-shutdown
flush defaulted off, so removing a container discarded the recent unuploaded
head. Warp must render
`blocks_storage.tsdb.flush_blocks_on_shutdown: true`; `SIGNALS.md` §11.20 and
the `mimir-continuity` probe test the raw seven-day control range. Historical
holes are not reconstructable from Mimir and disappear from this dashboard
only when they age out of its range.

## Adding a public stat (checklist)

1. Export it: `newStatsGauge`/`newStatsGaugeVec` in the collector (a gauge
   that is never set is never exported — absence, not zero).
2. Put it on the internal `signals.json` measurements row as
   `max(<metric>{env="$env"})` — `TestInternalDashboardsCoverEveryApplicationMetric`
   and `TestInternalNetworkMeasurementsAreScopedAndReplicaSafe` enforce it.
3. Add it to `networkMeasurementMetrics` (or the labeled list) and, if it
   may be public, that is what admits it to `publicSafeMetrics`; then place it
   on `public-traffic.json` read with `max(...)`.
4. Render check: `grafana.LoadDefaults` against a local grafana
   (`docker run grafana/grafana-oss` + a prometheus backfilled with
   `promtool tsdb create-blocks-from openmetrics`) and
   `/render/d/urnetwork-public-traffic/x?kiosk&width=1600&height=4300` via
   `grafana/grafana-image-renderer` (`BROWSER_MAX_HEIGHT` above 3000).
   Prometheus's 5-minute instant lookback matters with backfilled data
   (`--query.lookback-delta`), not with the 15-second production push.

## Files

- `grafana/dashboards/public-traffic.json` — the dashboard (68 panels)
- `grafana/dashboards/providers.json` — the internal providers dashboard
- `grafana/dashboards/signals.json` — internal panels for the new gauges
- `grafana/dashboards/connect.json` — receive-queue drop counters on the
  dropped-messages panel (in-flight connect work; coverage test)
- `grafana/grafana_test.go` — measurement lists, replica-safe read checks,
  public allowlist + fleet-label guard, provider-map structure test
- `controller/stats_collector.go` (+ `_test.go`) — new gauges, block clock,
  labeled gauge vec with stale-series deletion
- `controller/stats_off_coordinator_deposits.go` (+ `_test.go`,
  `_db_test.go`) — the demand deposits made outside the coordinator
- `model/network_stats_model.go` — `CountProvidersByCountry` with its ip
  family split; `CountProviderCountries` derived from it
  (`providers_map_model_test.go`)
- `model/network_extender_stats_model.go` (+ `_test.go`) —
  `CountExtendersByCountry`
- `model/contract_stats_model.go` (+ `_test.go`) — the open contract counts
  and the hour bucket cache
- `model/providers_map_model.go` (+ `_test.go`) — `extender_count` on the map
- `model/network_extender_model.go` — the four location ids on an activation
  (`controller/extender_controller.go` resolves and creates the location)
- `model/st_model.go` (+ `st_model_db_test.go`) — `SumStMinerClaimedInBlockRange`
