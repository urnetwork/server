package controller

// the public network stats collector.
// periodically refreshes the urnetwork_stats_* gauges behind the warp
// grafana front's public /stats.json feed (warp repo, grafana/stats.go),
// which implements the network operator stats contract consumed by ur.xyz:
//
//	urnetwork_stats_epoch_number                     the current settlement epoch (epoch clock)
//	urnetwork_stats_epoch_start_seconds              unix time of the current epoch's start block (epoch clock)
//	urnetwork_stats_epoch_end_seconds                unix time the current epoch ends, projected (epoch clock)
//	urnetwork_stats_epoch_start_block                the current epoch's first chain block (epoch clock)
//	urnetwork_stats_epoch_end_block                  the next epoch's first chain block (epoch clock)
//	urnetwork_stats_prev_epoch_start_seconds         unix time the last finished epoch started (epoch clock)
//	urnetwork_stats_total_networks                   total networks (db)
//	urnetwork_stats_mcp_enclaves_created             MCP enclaves ever created, where MG-C3 links (stats_mcp_enclaves.go)
//	urnetwork_stats_epoch_users                      unique top-level identities with contract usage this epoch (db)
//	urnetwork_stats_online_providers                 connected valid public providers (db)
//	urnetwork_stats_countries                        countries with connected valid providers (db)
//	urnetwork_stats_staked_alpha                     cumulative α staked in the ST reserve (chain)
//	urnetwork_stats_epoch_demand_deposits_alpha      demand deposits this epoch (st_event mirror and the off-coordinator ledger)
//	urnetwork_stats_epoch_miner_emissions_alpha      miner emission captured this epoch (st_event mirror)
//	urnetwork_stats_alpha_usd                        α price in USD (geckoterminal, sourced server side)
//	urnetwork_stats_prev_epoch_users                 users of the last finished epoch (redis snapshot)
//	urnetwork_stats_prev_epoch_demand_deposits_alpha demand deposits of the last finished epoch
//	urnetwork_stats_prev_epoch_miner_emissions_alpha miner emission of the last finished epoch
//
// and the public grafana dashboard (grafana/dashboards/public-traffic.json)
// additionally reads:
//
//	urnetwork_stats_users_24h                        unique top-level identities with contract usage in the last 24h (db)
//	urnetwork_stats_online_providers_by_country      the same, per country {country_code, country} (db)
//	urnetwork_stats_provider_regions                 distinct regions with a connected valid public provider (db)
//	urnetwork_stats_provider_cities                  distinct cities with a connected valid public provider (db)
//	urnetwork_stats_online_extenders                 active extenders with at least one active address (db)
//	urnetwork_stats_online_extenders_by_country      the same, per country {country_code, country} (db)
//	urnetwork_stats_online_providers_by_ip_family    online providers by proven family {ip_family} (db)
//	urnetwork_stats_online_extenders_by_ip_family    online extenders by active address family {ip_family} (db)
//	urnetwork_stats_epoch_miner_claims_alpha         alpha claimed by miners this epoch (st_event mirror)
//	urnetwork_stats_epoch_miners_claimed             distinct miner coldkeys that claimed this epoch (st_event mirror)
//	urnetwork_stats_prev_epoch_miner_claims_alpha    alpha claimed by miners in the last finished epoch
//	urnetwork_stats_prev_epoch_miners_claimed        distinct miner coldkeys that claimed in the last finished epoch
//
// every epoch gauge is also published, with the same value, under the name it
// had as a "block" gauge (urnetwork_stats_block_number for
// urnetwork_stats_epoch_number, urnetwork_stats_prev_block_users for
// urnetwork_stats_prev_epoch_users, and so on). those names are deprecated
// aliases for feeds deployed before the epoch clock; nothing in this repo reads
// them, and they can go once no such feed runs. the three epoch clock gauges
// without a block name (start and end block, previous start) are new.
//
// the derived-location gauges are internal (connect/GEOMAP.md §5.4, §5.7)
// and are read only by grafana/dashboards/extenders.json:
//
//	urnetwork_stats_derived_locations                nodes with a published derived location {node_kind} (db)
//	urnetwork_stats_derived_location_crossings       of those, the ones mapped outside the genesis region or country {kind} (db)
//	urnetwork_stats_derive_excluded_sources          sources the last derivation excluded on reputation (redis, written by the derivation)
//	urnetwork_stats_derive_residual_km               the last derivation's RMS ping residual {at} (redis, written by the derivation)
//	urnetwork_stats_derive_last_run_seconds          unix time of the last derivation (redis, written by the derivation)
//	urnetwork_stats_derive_light_bound_falsified     providers the last derivation flagged as listed in a country light speed rules out {listed, closest} (redis, written by the derivation)
//	urnetwork_stats_derive_country_check_providers   pinged providers by what their pings say about the country they are listed in {verdict} (redis, written by the derivation)
//	urnetwork_stats_derive_country_check_disagreements  of those, the ones that disagree {listed, measured} (redis, written by the derivation)
//	urnetwork_stats_derive_country_check_extenders   extenders the check tried, by whether others prove their place {state} (redis, written by the derivation)
//	urnetwork_stats_derive_country_check_held        1 while verdicts wait for days because too many came at once (redis, written by the derivation)
//
// the extender restart gauges are internal (connect/EXTENDER.md G3) and are
// read only by grafana/dashboards/extenders.json:
//
//	urnetwork_stats_extenders_restarting_24h         extenders with 5 or more process runs started in the trailing 24 hours (db)
//	urnetwork_stats_extenders_reporting_runs_24h     extenders with any run id in the trailing 24 hours, what the first is drawn from (db)
//
// the per-extender counters are internal, listed in stats_extender_counters.go
// and read only by grafana/dashboards/extenders.json.
//
// the lag.dev gauges are internal (lag.dev/PLAN.md X9), listed in
// stats_collector_lag.go and read only by grafana/dashboards/lag-dev.json.
//
// The private device_versions{population,version} distribution and its
// device_versions_observed_at_seconds source clock are listed in
// stats_device_versions.go and read by grafana/dashboards/providers.json.
// They use the device's reported app version, not capability evidence.
//
// The provider capability census (provider_capabilities{e2e,window},
// provider_capability_evidence_age{age}, provider_capability_key_exchanges
// {key_exchange} and provider_capabilities_observed_at_seconds) is listed in
// stats_provider_capabilities.go and read by
// grafana/dashboards/capability-probes.json.
//
// the egress index gauges are internal (connect/GEOMAP.md §10.4) and are read
// only by grafana/dashboards/providers.json:
//
//	urnetwork_stats_provider_egress_index            connected valid public providers per bucket and egress index {bucket, index} (db)
//	urnetwork_stats_provider_excluded                of those, the ones the egress rules leave out of a bucket {reason} (db)
//	urnetwork_stats_provider_online_success_exempt   per country the URL-success rule exempts, the providers the exemption keeps online {country_code} (redis, written by the score export)
//	urnetwork_stats_provider_modern_gate_shadow      of the providers the other rules admit to quality and speed, those the modern provider gate keeps and each reason it would take one out {bucket, outcome} (db)
//	urnetwork_stats_provider_egress_capability       of those, each bucket's providers by the capability labels of the classified decision (FP2-PROTOCOL.md §8.1) {bucket, ip, protocol} (db)
//	urnetwork_stats_provider_post_quantum            of those, each bucket's providers by the classified decision and their post-quantum signal in the window (FP2-PROTOCOL.md §8.1, §12.4) {bucket, signal} (db)
//
// the ARIN database canary gauges are internal (arindbctl/ARINDB.md,
// "Dual-database canary"), listed in stats_arindb_canary.go and read by
// grafana/dashboards/providers.json, the warp alert rules and monitor signal
// §2.9d. They export the decision the score export published (redis).
//
// the contract gauges are internal (connect/EXTENDER.md M3, M4) and are read
// only by grafana/dashboards/providers.json:
//
//	urnetwork_stats_open_contracts                   transfer contracts open now (db)
//	urnetwork_stats_contracts_24h                    transfer contracts created in the trailing 24 hours (db + redis hour buckets)
//	urnetwork_stats_open_contracts_with_extender     of the open contracts, those with an extender party (db)
//	urnetwork_stats_contracts_with_extender_24h      the same over the trailing 24 hours (db + redis hour buckets)
//	urnetwork_stats_open_disputes                    disputes raised and not yet decided (db)
//	urnetwork_stats_disputes_24h                     contracts created in the trailing 24 hours that are disputed (db + redis hour buckets)
//
// The three open gauges are exact-only, NaN when capped or unavailable. Their
// contract_open_lower_bound, contract_open_status and
// contract_open_observed_at_seconds companions carry fixed kind labels. A
// coherent statement snapshot is published by stats_contract_counts.go; the
// dashboard must join status and source freshness from the same process.
//
// the 24 hour contract numbers are summed from one hour buckets of
// create_time; a complete bucket is computed once by whichever host needs it
// first and cached in redis. The periodic collector also shares the complete
// window for five minutes, so only one lease owner scans the current partial
// hour (model/contract_stats_model.go). contract_hour_window_end_seconds is
// the original window end, not the cache-hit time; contract_hour_available
// drops to zero and the three counts become NaN when that source expires.
//
// the epoch accumulators reset when an epoch rolls over, so the feed also
// serves the finished epoch as a stable reference. deposits, emissions and
// claims recompute exactly from the st_event mirror over the epoch's chain
// blocks, and deposits add the ones made outside the coordinator to the epoch
// they were for (stats_off_coordinator_deposits.go); users come from a
// per-epoch redis snapshot frozen forward by this
// collector (a last-seen activity marker cannot reconstruct a past window),
// so prev_epoch_users starts publishing at the first rollover after deploy.
// the snapshots are keyed by epoch under their own prefix, so a snapshot of a
// Sunday block, the pre-mainnet clock, is never read as an epoch's. a
// previous-epoch value that does not apply -- no snapshot of that epoch, or no
// previous epoch at all -- is withdrawn (NaN, which the push receiver drops,
// so the series goes stale) rather than left holding the epoch before's.
//
// StartStatsCollector is called only by the taskworker
// (cli/taskworker/main.go), so only taskworker registries export these
// series. The database reads that cost the most are made by one host for all:
// the provider-egress and hourly-contract aggregates, and the networks,
// providers by country, users, device versions and capability census of
// stats_shared_read.go. The other values are recomputed on each host's own
// clock. The feed reads each gauge with max across hosts. The per-extender
// counters are not that: each hour is in one process, and a reader sums them.
// a gauge registers with the default registry (pushed by
// server.StartStatsPusher) on its first set, so a stat that never has a value
// here (st disabled, no netuid) is never exported at all rather than exported
// as 0.
//
// the epoch here is the SN25 settlement epoch, from the epoch clock in
// stats_epoch_clock.go: the coordinator's schedule of chain blocks, with
// block-derived times. it replaced the Sunday block clock of model/sn_model.go
// here, which the points leaderboard still uses and which is unchanged; it is
// unrelated to the warp deploy block label.

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	stconn "github.com/urnetwork/server/st"
)

const statsCollectorInterval = 60 * time.Second

// the db counts scan the hot network_client table, so they refresh on
// every statsCollectorDbTicks'th tick rather than every tick
const statsCollectorDbTicks = 5

// statsGauge registers with the default registry on first set, so an
// unset gauge is never pushed. set only from the collector goroutine
type statsGauge struct {
	gauge      prometheus.Gauge
	registered bool
}

func newStatsGauge(name string, help string) *statsGauge {
	return &statsGauge{
		gauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "urnetwork",
			Subsystem: "stats",
			Name:      name,
			Help:      help,
		}),
	}
}

func (self *statsGauge) set(value float64) {
	if !self.registered {
		prometheus.MustRegister(self.gauge)
		self.registered = true
	}
	self.gauge.Set(value)
}

// unset withdraws the value: a gauge never set stays unexported, and an
// exported one reads NaN. the warp push receiver drops NaN samples, so the
// series goes stale in mimir and the feed and the dashboards show no value,
// rather than a value that no longer applies pushed forward
func (self *statsGauge) unset() {
	if self.registered {
		self.gauge.Set(math.NaN())
	}
}

// statsEpochGauge publishes an epoch value under its epoch name and, with the
// same value, under the deprecated block name it had before the epoch clock
// (see the file comment). set only from the collector goroutine
type statsEpochGauge struct {
	epoch *statsGauge
	block *statsGauge
}

func (self statsEpochGauge) set(value float64) {
	self.epoch.set(value)
	self.block.set(value)
}

func (self statsEpochGauge) unset() {
	self.epoch.unset()
	self.block.unset()
}

// statsGaugeVec is a labeled stats gauge with the same lazy registration.
// each refresh replaces the whole label set: series for labels absent from
// the new set are deleted so they go stale in the store instead of pushing
// their last value forever. set only from the collector goroutine
type statsGaugeVec struct {
	gauge      *prometheus.GaugeVec
	registered bool
	// the label values currently set, keyed by their joined values
	current map[string][]string
}

func newStatsGaugeVec(name string, help string, labelNames ...string) *statsGaugeVec {
	return &statsGaugeVec{
		gauge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "urnetwork",
			Subsystem: "stats",
			Name:      name,
			Help:      help,
		}, labelNames),
		current: map[string][]string{},
	}
}

// statsLabeledValue is one series of a statsGaugeVec: label values in the
// vec's label name order and the value
type statsLabeledValue struct {
	labelValues []string
	value       float64
}

func statsLabelKey(labelValues []string) string {
	return strings.Join(labelValues, "\x00")
}

// replace sets every given series and deletes the series that were set by
// the previous replace and are absent now
func (self *statsGaugeVec) replace(values []statsLabeledValue) {
	if !self.registered {
		prometheus.MustRegister(self.gauge)
		self.registered = true
	}
	next := map[string][]string{}
	for _, value := range values {
		self.gauge.WithLabelValues(value.labelValues...).Set(value.value)
		next[statsLabelKey(value.labelValues)] = value.labelValues
	}
	for key, labelValues := range self.current {
		if _, ok := next[key]; !ok {
			self.gauge.DeleteLabelValues(labelValues...)
		}
	}
	self.current = next
}

var statsTotalNetworksGauge = newStatsGauge(
	"total_networks",
	"Total networks at the operator",
)
var statsEpochUsersGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_users",
		"Unique top-level clients with contract usage this settlement epoch",
	),
	block: newStatsGauge(
		"block_users",
		"Deprecated alias of urnetwork_stats_epoch_users",
	),
}
var statsCountriesGauge = newStatsGauge(
	"countries",
	"Countries with a connected valid provider",
)
var statsStakedAlphaGauge = newStatsGauge(
	"staked_alpha",
	"Cumulative alpha staked in the ST reserve (the reserve sink's principal)",
)
var statsEpochDemandDepositsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_demand_deposits_alpha",
		"Alpha demand deposits this settlement epoch",
	),
	block: newStatsGauge(
		"block_demand_deposits_alpha",
		"Deprecated alias of urnetwork_stats_epoch_demand_deposits_alpha",
	),
}
var statsEpochMinerEmissionsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_miner_emissions_alpha",
		"Alpha miner emission captured this settlement epoch",
	),
	block: newStatsGauge(
		"block_miner_emissions_alpha",
		"Deprecated alias of urnetwork_stats_epoch_miner_emissions_alpha",
	),
}
var statsAlphaUsdGauge = newStatsGauge(
	"alpha_usd",
	"Alpha price in USD as the operator observes it",
)
var statsPrevEpochUsersGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"prev_epoch_users",
		"Unique top-level clients with contract usage in the last finished settlement epoch",
	),
	block: newStatsGauge(
		"prev_block_users",
		"Deprecated alias of urnetwork_stats_prev_epoch_users",
	),
}
var statsPrevEpochDemandDepositsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"prev_epoch_demand_deposits_alpha",
		"Alpha demand deposits in the last finished settlement epoch",
	),
	block: newStatsGauge(
		"prev_block_demand_deposits_alpha",
		"Deprecated alias of urnetwork_stats_prev_epoch_demand_deposits_alpha",
	),
}
var statsPrevEpochMinerEmissionsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"prev_epoch_miner_emissions_alpha",
		"Alpha miner emission captured in the last finished settlement epoch",
	),
	block: newStatsGauge(
		"prev_block_miner_emissions_alpha",
		"Deprecated alias of urnetwork_stats_prev_epoch_miner_emissions_alpha",
	),
}
var statsUsers24hGauge = newStatsGauge(
	"users_24h",
	"Unique top-level clients with contract usage in the last 24 hours",
)
var statsOnlineProvidersGauge = newStatsGauge(
	"online_providers",
	"Connected valid providers holding a public provide key",
)
var statsOnlineProvidersByCountryGauge = newStatsGaugeVec(
	"online_providers_by_country",
	"Connected valid providers holding a public provide key, per country",
	"country_code",
	"country",
)
var statsProviderRegionsGauge = newStatsGauge(
	"provider_regions",
	"Distinct regions with a connected valid public provider",
)
var statsProviderCitiesGauge = newStatsGauge(
	"provider_cities",
	"Distinct cities with a connected valid public provider",
)
var statsOnlineExtendersGauge = newStatsGauge(
	"online_extenders",
	"Active extenders with at least one active address",
)
var statsOnlineExtendersByCountryGauge = newStatsGaugeVec(
	"online_extenders_by_country",
	"Active extenders with at least one active address, per country",
	"country_code",
	"country",
)
var statsOnlineProvidersByIpFamilyGauge = newStatsGaugeVec(
	"online_providers_by_ip_family",
	"Connected valid public providers by the ip families they have proven",
	"ip_family",
)
var statsOnlineExtendersByIpFamilyGauge = newStatsGaugeVec(
	"online_extenders_by_ip_family",
	"Online extenders by the ip families they have an active address on",
	"ip_family",
)

// The egress index (connect/GEOMAP.md §10.4), read only by the providers
// dashboard: the connected valid public providers of each bucket by their
// index, and the ones each rule of §10.3 leaves out, so a probe outage shows
// as a wave of "unprobed" and an online bucket that grows to answer for it,
// rather than as a silent drop in quality supply. The labels are bounded
// enums: three buckets, the index from zero to the largest the settings can
// produce plus "none" for a row the new rollup has not written, and five
// reasons. Every series is published every refresh, zero included.
var statsProviderEgressIndexGauge = newStatsGaugeVec(
	"provider_egress_index",
	"Connected valid public providers of each bucket by their egress index",
	"bucket",
	"index",
)

// The providers each rule of §10.3 leaves out of a bucket, per reason.
var statsProviderExcludedGauge = newStatsGaugeVec(
	"provider_excluded",
	"Connected valid public providers the egress rules leave out of a bucket, per reason",
	"reason",
)

// The countries the URL-success rule exempts because the probe fails for most
// of their providers, each with the providers the exemption keeps online,
// under the guard the score export last published: those without a success,
// and while the Online URL ratio is on with its country exemption, those
// below it; none while the ratio applies in every country. No series while
// the export applied the rule nowhere (its kill switch) or no trusted guard
// is published.
var statsProviderOnlineSuccessExemptGauge = newStatsGaugeVec(
	"provider_online_success_exempt",
	"Providers measured without a URL success, or below the online URL ratio, that the URL-success rule keeps online, per country it exempts",
	"country_code",
)

// The modern provider gate's shadow (FP2FIX.md, 2026-10-14): of the
// providers the other rules admit to quality and to speed, how many the probe
// has shown to be modern and why each other one is not, whether or not the
// gate is on. Every outcome but modern is what the gate takes out of the
// bucket once it is on. The online bucket, which the gate never holds, counts
// the Online members by modern outcome (FP2-MODERN.md). Three buckets and
// five outcomes, every series published every refresh, zero included.
var statsProviderModernGateShadowGauge = newStatsGaugeVec(
	"provider_modern_gate_shadow",
	"Connected valid public providers the other egress rules admit to quality or speed, by what the modern provider gate decides for them",
	"bucket",
	"outcome",
)

// The classified decision's supply (FP2-PROTOCOL.md §3.4, §8.1): the
// providers of each bucket by their IP label (dualstack, ipv4) and protocol
// label (dualproto, tcp). A provider whose URL checks took no capability
// away counts by its strict decision, so the dualproto rows of quality and
// speed are today's hard-gate supply and the tcp rows what selector-mode
// requests add. Three buckets and four label pairs, every series published
// every refresh, zero included.
var statsProviderEgressCapabilityGauge = newStatsGaugeVec(
	"provider_egress_capability",
	"Connected valid public providers of each bucket of the classified egress decision, by capability labels",
	"bucket",
	"ip",
	"protocol",
)

// The classified decision's supply by post-quantum signal (FP2-PROTOCOL.md
// §8.1, §12.4): positive when the newest post-quantum outcome of the URL
// probe in the window is positive, the only providers a strict post-quantum
// request matches once the marker is set; negative when the newest is
// negative; none without an outcome. Three buckets and three signals, every
// series published every refresh, zero included.
var statsProviderPostQuantumGauge = newStatsGaugeVec(
	"provider_post_quantum",
	"Connected valid public providers of each bucket of the classified egress decision, by post-quantum signal",
	"bucket",
	"signal",
)

// The modern provider gate under this process's provider.yml at the last
// refresh (FP2FIX.md; FP2-MODERN.md): one while it holds quality and speed to
// modern providers, which only quality_speed_requires_modern_provider: true
// does since modern-first priority replaced the gate. The monitor's
// readiness signal (monitor SIGNALS.md §2.29) reads it per taskworker, to
// see that the fleet decides the gate alike.
// The seal-proven providers, the online bucket's positive post-quantum signal,
// by whether the platform lists a post-quantum identity key for them, and the
// listed share, which starts strict post-quantum identity at 80% (owner
// decision D8; model/network_client_post_quantum_identity.go). Not published
// while the listings cannot be read.
var statsProviderPostQuantumIdentityGauge = newStatsGaugeVec(
	"post_quantum_identity_providers",
	"Seal-proven providers (the online bucket's positive post-quantum signal) by whether the platform lists a post-quantum identity key for them (state: listed, unlisted)",
	"state",
)

var statsProviderPostQuantumIdentityShareGauge = newStatsGauge(
	"post_quantum_identity_share",
	"The listed share of the seal-proven providers, 0 to 1; strict post-quantum identity starts for post-quantum clients at 0.8",
)

var statsProviderPostQuantumIdentityStrictGauge = newStatsGauge(
	"post_quantum_identity_strict",
	"One once strict post-quantum identity has started: post-quantum clients use only providers whose post-quantum identity checks out",
)

var statsProviderModernGateOnGauge = newStatsGauge(
	"provider_modern_gate_on",
	"One while the modern provider gate holds quality and speed to modern providers under this process's provider.yml",
)

var statsProviderEgressAvailableGauge = newStatsGauge(
	"provider_egress_refresh_available",
	"One when the last provider-egress refresh obtained a complete fresh snapshot; zero means unavailable",
)

var statsProviderEgressStartedGauge = newStatsGauge(
	"provider_egress_source_started_seconds",
	"Original source-read start time of the published provider-egress counts; cache hits do not advance it",
)

var statsProviderEgressCompletedGauge = newStatsGauge(
	"provider_egress_source_completed_seconds",
	"Original successful source-read completion time of the published provider-egress counts; cache hits do not advance it",
)

// the extender gauges are internal and are read only by
// grafana/dashboards/extenders.json.
//
// every label here is a bounded enum, so the series count does not grow with
// the extender population -- which is open, so a label carrying an extender id
// per series would be unbounded. the only stats that name extenders are the
// per-extender counters (stats_extender_counters.go), which bound their series.
var statsExtenderGossipPendingGauge = newStatsGaugeVec(
	"extender_gossip_pending",
	"Extender gossip messages written but not yet released to the network, per kind",
	"kind",
)
var statsExtenderGossipOldestPendingGauge = newStatsGaugeVec(
	"extender_gossip_oldest_pending_seconds",
	"Age of the oldest unreleased extender gossip message, per kind",
	"kind",
)
var statsExtenderGossipReleased24hGauge = newStatsGaugeVec(
	"extender_gossip_released_24h",
	"Extender gossip messages released to the network in the last 24 hours, per kind",
	"kind",
)
var statsExtenderGossipExtenders24hGauge = newStatsGaugeVec(
	"extender_gossip_extenders_24h",
	"Distinct extenders behind the gossip messages released in the last 24 hours, per kind",
	"kind",
)

// The restarts of the extender processes (connect/EXTENDER.md G3), read only
// by the extenders dashboard. Two plain counts with no label, so the series
// count does not grow with the population; which extenders they are, and how
// their runs ended, is the query of connect/EXTENDER-ACTIVATION.md §7.
//
// The second is the population the first is drawn from: run ids arrive with a
// connect release, so a zero restarting reads as no restarts only beside a
// population of extenders that report them.
var statsExtendersRestarting24hGauge = newStatsGauge(
	"extenders_restarting_24h",
	"Extenders whose activations in the last 24 hours carried 5 or more distinct process runs that started in those 24 hours",
)
var statsExtendersReportingRuns24hGauge = newStatsGauge(
	"extenders_reporting_runs_24h",
	"Extenders whose activations in the last 24 hours carried a process run id",
)

// The runs started in a window that make an extender restarting. A process that
// runs through the window started none and a restart every half hour is about
// 48 a day, so five stands well clear of a host that was only updated or
// rebooted a few times.
const statsExtenderRestartingMinRuns = 5

// The window of the extender restart gauges.
const statsExtenderRunsWindow = 24 * time.Hour

// The pings the operator stored (connect/GEOMAP.md §2.5-§2.7), read only by
// the extenders dashboard. A ping is a ping here: providers and extenders both
// ping, every verdict counts, a ping relayed through an NLayer chain counts
// (§2.9), and the labels say which. The window gauges carry only bounded
// labels: two pinger kinds, three verdicts, relayed or not, and the reason of a
// refusal, one of eight.
//
// The reason is what says whom a refusal speaks against: without it, a stale
// directory refusing every pinger it does not know (unknown_pinger) reads as
// targets refusing honest claims, as it did from 2026-11-07, a day after
// gossip publishing stopped. The window gauge is 36 series, and at most 4
// more when a pinger reports a reason no target sends (other).
var statsExtenderPings24hGauge = newStatsGaugeVec(
	"extender_pings_24h",
	"Pings stored in the 24 clock hours up to and including the current one, per pinger kind, verdict, refusal reason and whether an NLayer chain relayed them, from the ingest's hour tally. "+
		"The reason is the target's (connect ExtenderProbeVerdictReason*): none for a co-signed or unknown verdict and for a refusal that named none; "+
		"rtt_below_observed, nonce, wrong_extender, unknown_pinger, bad_signature, rate_limited; other for a reason no target sends",
	"pinger_kind",
	"outcome",
	"relayed",
	"reason",
)
var statsExtenderPingSources24hGauge = newStatsGaugeVec(
	"extender_ping_sources_24h",
	"Distinct pingers with a ping stored in the last 24 hours, per pinger kind, counted exactly over the utc days that cover them, so at most a day wider",
	"pinger_kind",
)
var statsExtenderPingedExtenders24hGauge = newStatsGauge(
	"extender_pinged_extenders_24h",
	"Distinct extenders pinged in the last 24 hours, counted exactly over the utc days that cover them, so at most a day wider",
)

// The derived locations (connect/GEOMAP.md §5.4, §5.7), read only by the
// extenders dashboard. The published rows are counted from the table, so the
// counts fall as the sweep removes rows a derivation did not renew; what the
// last derivation left out and how well it fit is known only to that run,
// which records it for every collector to publish alike
// (model.DeriveLocationsRun). Every label is a bounded enum.
var statsDerivedLocationsGauge = newStatsGaugeVec(
	"derived_locations",
	"Nodes with a published derived location, per node kind",
	"node_kind",
)
var statsDerivedLocationCrossingsGauge = newStatsGaugeVec(
	"derived_location_crossings",
	"Published derived locations whose mapped place lies outside the genesis region or country, per kind of crossing",
	"kind",
)
var statsDeriveExcludedSourcesGauge = newStatsGauge(
	"derive_excluded_sources",
	"Sources the last derivation left out of its solve on reputation",
)
var statsDeriveResidualKmGauge = newStatsGaugeVec(
	"derive_residual_km",
	"RMS ping residual of the last derivation's final solve, in km, at the derived positions and at genesis",
	"at",
)
var statsDeriveLastRunSecondsGauge = newStatsGauge(
	"derive_last_run_seconds",
	"Unix time of the last derivation",
)

// The providers the last derivation flagged as listed in a country light
// speed rules out (GEOMAP §5.9; taskworker/work derive_location_light_bound.go),
// by the country they are listed in and the country of the extender they
// measured the least round trip to. The run names at most
// LightBoundMaxLabelPairs pairs and adds the rest into other/other, so the
// label set stays bounded. A flag moves and excludes nothing.
var statsDeriveLightBoundFalsifiedGauge = newStatsGaugeVec(
	"derive_light_bound_falsified",
	"Providers the last derivation flagged as listed in a country that light speed rules out from at least two independent extenders, by listed country and the country of their closest extender (flagged only, never moved or excluded); past the run's bound on pairs, other/other",
	"listed",
	"closest",
)

// The country check of the last derivation (taskworker/work
// derive_location_country_check.go). It is counted only: no provider is moved
// or dropped by it. The verdicts moved and dropped include their confirmed
// ones; unexplained are the providers whose pings fit no country at all, and
// unmeasured those with a ping but too few proven extenders near the country
// they are listed in.
var statsDeriveCountryCheckProvidersGauge = newStatsGaugeVec(
	"derive_country_check_providers",
	"Providers with a ping by what the last derivation's country check says about the country they are listed in: agrees, moved (their pings place them in another country), dropped (their pings only rule the listed country out), moved_confirmed and dropped_confirmed (of those, the ones that lasted), unexplained (their pings fit no country), unmeasured (counted only, never moved or dropped)",
	"verdict",
)
var statsDeriveCountryCheckDisagreementsGauge = newStatsGaugeVec(
	"derive_country_check_disagreements",
	"Providers whose pings disagree with the country they are listed in, by listed country and the country the pings place them in, none when they only rule the listed one out (counted only); past the run's bound on pairs, other/other",
	"listed",
	"measured",
)
var statsDeriveCountryCheckExtendersGauge = newStatsGaugeVec(
	"derive_country_check_extenders",
	"Extenders the last derivation's country check tried, by whether nodes of other networks prove their place: proven, unproven",
	"state",
)
var statsDeriveCountryCheckHeldGauge = newStatsGauge(
	"derive_country_check_held",
	"1 while verdicts of the country check are held, because so many providers newly disagreed in one derivation that they are confirmed only after days, else 0",
)

// The derive job's capacity (GEOMAP §5.3, "Scale"; SIGNALS.md §2.19c,
// "capacity"): what the last run's solve took, what the planner projects for
// the next at the taskworker host's cores, and the budget the projection is
// judged against, each as an `at` of one gauge per resource, so a panel sets
// the three side by side; and how long the last run read the day over its
// cursors.
var statsDeriveSolveSecondsGauge = newStatsGaugeVec(
	"derive_solve_seconds",
	"The last derivation's solve wall time (measured), the planner's projection of the next at the taskworker host's cores (projected), and the budget it is judged against (budget), in seconds",
	"at",
)
var statsDeriveSolveBytesGauge = newStatsGaugeVec(
	"derive_solve_bytes",
	"The last derivation's peak heap over its ingest and solve (peak), the planner's projection of the next (projected), and the budget it is judged against (budget), in bytes",
	"at",
)
var statsDeriveIngestSecondsGauge = newStatsGauge(
	"derive_ingest_seconds",
	"The last derivation's wall time reading the day's co-signed pings over its cursors",
)

// the node_kind label values of the derived locations
var statsDerivedNodeKindNames = map[int]string{
	model.DerivedLocationNodeKindProvider: "provider",
	model.DerivedLocationNodeKindExtender: "extender",
}

// The label values of the ping metrics, which are the report's own words for
// the pinger kinds and verdicts (connect's ExtenderPingerKind and
// ExtenderPingOutcome).
var statsPingerKindNames = map[int]string{
	model.NetworkPingPingerKindProvider: "provider",
	model.NetworkPingPingerKindExtender: "extender",
}
var statsPingOutcomeNames = map[int]string{
	model.NetworkPingCosignCosigned: "cosigned",
	model.NetworkPingCosignRejected: "rejected",
	model.NetworkPingCosignUnknown:  "unknown",
}

// The reason label values of the ping window gauge, connect's names for the
// target's refusal reasons (ExtenderProbeVerdictReason*). A co-signed or
// unknown verdict carries none, and so does a refusal that named none. The
// pinger reports the reason, so any value no target sends is other, and the
// label stays bounded whatever a pinger sends.
var statsPingReasonNames = map[int]string{
	int(connect.ExtenderProbeVerdictReasonOk):               "none",
	int(connect.ExtenderProbeVerdictReasonRttBelowObserved): "rtt_below_observed",
	int(connect.ExtenderProbeVerdictReasonNonce):            "nonce",
	int(connect.ExtenderProbeVerdictReasonWrongExtender):    "wrong_extender",
	int(connect.ExtenderProbeVerdictReasonUnknownPinger):    "unknown_pinger",
	int(connect.ExtenderProbeVerdictReasonBadSignature):     "bad_signature",
	int(connect.ExtenderProbeVerdictReasonRateLimited):      "rate_limited",
}

const statsPingReasonOther = "other"

// the ip family label values, in publication order. every family gauge
// publishes all three on every refresh, so a family with no members is a zero
// rather than an absent series (M4)
var statsIpFamilies = []string{"ipv4", "ipv6", "dualstack"}

func statsIpFamilyValues(ipv4 int64, ipv6 int64, dualstack int64) []statsLabeledValue {
	counts := map[string]int64{
		"ipv4":      ipv4,
		"ipv6":      ipv6,
		"dualstack": dualstack,
	}
	values := make([]statsLabeledValue, 0, len(statsIpFamilies))
	for _, ipFamily := range statsIpFamilies {
		values = append(values, statsLabeledValue{
			labelValues: []string{ipFamily},
			value:       float64(counts[ipFamily]),
		})
	}
	return values
}

// the settlement epoch clock (stats_epoch_clock.go)
var statsEpochNumberGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_number",
		"The current SN25 settlement epoch, numbered from 0 as the coordinator numbers it",
	),
	block: newStatsGauge(
		"block_number",
		"Deprecated alias of urnetwork_stats_epoch_number",
	),
}
var statsEpochStartSecondsGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_start_seconds",
		"Unix time of the current settlement epoch's start block",
	),
	block: newStatsGauge(
		"block_start_seconds",
		"Deprecated alias of urnetwork_stats_epoch_start_seconds",
	),
}
var statsEpochEndSecondsGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_end_seconds",
		"Unix time the current settlement epoch ends and the next starts, projected from the finalized head",
	),
	block: newStatsGauge(
		"block_end_seconds",
		"Deprecated alias of urnetwork_stats_epoch_end_seconds",
	),
}
var statsEpochStartBlockGauge = newStatsGauge(
	"epoch_start_block",
	"The current settlement epoch's first chain block",
)
var statsEpochEndBlockGauge = newStatsGauge(
	"epoch_end_block",
	"The next settlement epoch's first chain block (the coordinator's epochEndBlock)",
)
var statsPrevEpochStartSecondsGauge = newStatsGauge(
	"prev_epoch_start_seconds",
	"Unix time the last finished settlement epoch started; it ended at the current epoch's start",
)
var statsEpochMinerClaimsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_miner_claims_alpha",
		"Alpha claimed by miners this settlement epoch",
	),
	block: newStatsGauge(
		"block_miner_claims_alpha",
		"Deprecated alias of urnetwork_stats_epoch_miner_claims_alpha",
	),
}
var statsEpochMinersClaimedGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"epoch_miners_claimed",
		"Distinct miner coldkeys that claimed this settlement epoch",
	),
	block: newStatsGauge(
		"block_miners_claimed",
		"Deprecated alias of urnetwork_stats_epoch_miners_claimed",
	),
}
var statsPrevEpochMinerClaimsAlphaGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"prev_epoch_miner_claims_alpha",
		"Alpha claimed by miners in the last finished settlement epoch",
	),
	block: newStatsGauge(
		"prev_block_miner_claims_alpha",
		"Deprecated alias of urnetwork_stats_prev_epoch_miner_claims_alpha",
	),
}
var statsPrevEpochMinersClaimedGauge = statsEpochGauge{
	epoch: newStatsGauge(
		"prev_epoch_miners_claimed",
		"Distinct miner coldkeys that claimed in the last finished settlement epoch",
	),
	block: newStatsGauge(
		"prev_block_miners_claimed",
		"Deprecated alias of urnetwork_stats_prev_epoch_miners_claimed",
	),
}

// statsRaoToAlpha converts rao (1e-9 α) to whole α
func statsRaoToAlpha(rao *big.Int) float64 {
	value, _ := new(big.Float).Quo(new(big.Float).SetInt(rao), big.NewFloat(1e9)).Float64()
	return value
}

// StartStatsCollector refreshes the public stats gauges until the context
// is done. each refresh is isolated so a transient db, chain, or fetch
// error never stops the collector. The returned channel closes once the
// collector has stopped, so its owner can join it.
func StartStatsCollector(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go server.HandleError(func() {
		defer close(done)
		dbTick := 0
		for {
			now := time.Now()
			// the clock projects without a data source, so a failed refresh
			// still leaves this tick a window
			window := statsEpochClockState.window(now)
			server.HandleError(func() {
				window = statsRefreshEpochClock(ctx, now)
			})
			// the canary decision is one Redis read, so every tick exports it
			server.HandleError(func() {
				statsRefreshArindbCanary(ctx)
			})
			// an hour of the per-extender counters takes two ticks, and no other
			// refresh's failure holds it up
			statsRefreshExtenderCounters(ctx, now)
			// The reads one process makes for the fleet are asked on every tick: a
			// stored value is one Redis read, and a process that found another
			// one reading picks the value up a minute later rather than five.
			server.HandleError(func() {
				statsRefreshDeviceVersions(ctx)
			})
			server.HandleError(func() {
				statsRefreshProviderCapabilities(ctx)
			})
			if dbTick == 0 {
				statsRefreshDbIsolated(ctx, window)
			} else {
				// a new epoch has a value of its own, so its users, and the
				// finished epoch's final count, are read on its first tick
				server.HandleError(func() {
					statsRefreshSharedCounts(ctx, window)
				})
				// A cold follower must pick up the completed shared snapshot on
				// a later minute tick instead of racing the next five-minute fill.
				server.HandleError(func() {
					statsRefreshProviderEgress(ctx)
				})
				server.HandleError(func() {
					statsRefreshContractHourWindow(ctx)
				})
			}
			dbTick = (dbTick + 1) % statsCollectorDbTicks
			server.HandleError(func() {
				statsRefreshChain(ctx, window)
			})
			server.HandleError(func() {
				statsRefreshPrice(ctx)
			})
			select {
			case <-ctx.Done():
				return
			case <-time.After(statsCollectorInterval):
			}
		}
	})
	return done
}

// statsEpochClockState is the collector's settlement epoch clock
var statsEpochClockState = newStatsEpochClock()

// statsRefreshEpochClock re-anchors the epoch clock on the chain when the st
// subsystem is on, then publishes the epoch it projects for now. it refreshes
// on every tick and is the first stat a fresh deploy exports; without the
// chain it publishes the built-in mainnet schedule
func statsRefreshEpochClock(ctx context.Context, now time.Time) statsEpochWindow {
	if StEnabled() {
		if cfg, client, err := stRequire(); err == nil {
			if err := statsEpochClockState.refresh(ctx, client, cfg.BlockSeconds, now); err != nil {
				glog.Infof("[stats]epoch clock projects from its last anchor (%s)\n", err)
			}
		}
	}
	window := statsEpochClockState.window(now)
	statsPublishEpochClock(window)
	return window
}

func statsPublishEpochClock(window statsEpochWindow) {
	statsEpochNumberGauge.set(float64(window.Epoch))
	statsEpochStartSecondsGauge.set(float64(window.Start.Unix()))
	statsEpochEndSecondsGauge.set(float64(window.End.Unix()))
	statsEpochStartBlockGauge.set(float64(window.StartBlock))
	statsEpochEndBlockGauge.set(float64(window.EndBlock))
	if window.HasPrev {
		statsPrevEpochStartSecondsGauge.set(float64(window.PrevStart.Unix()))
	} else {
		statsPrevEpochStartSecondsGauge.unset()
	}
}

// statsEpochSource is what the epoch accumulators read: the users count, its
// per-epoch redis snapshots, the st_event mirror sums over chain blocks
// [minBlock, maxBlock), and the deposits made outside the coordinator. tests
// swap it
type statsEpochSource struct {
	countUsersSince  func(ctx context.Context, startTime time.Time) int64
	setUsersSnapshot func(ctx context.Context, epoch uint64, users int64)
	getUsersSnapshot func(ctx context.Context, epoch uint64) (int64, bool)
	// the coordinator's deposits, by block
	depositsRao func(ctx context.Context, deploymentKey model.StDeploymentKey, minBlock uint64, maxBlock uint64) *big.Int
	// the transactions of the coordinator's deposits, at any block, in lower
	// case
	depositTxHashes func(ctx context.Context, deploymentKey model.StDeploymentKey) map[string]bool
	// by deployment (stats_off_coordinator_deposits.go)
	offCoordinatorDeposits map[model.StDeploymentKey][]statsOffCoordinatorDeposit
	emissionsRao           func(ctx context.Context, deploymentKey model.StDeploymentKey, minBlock uint64, maxBlock uint64) *big.Int
	claims                 func(ctx context.Context, deploymentKey model.StDeploymentKey, minBlock uint64, maxBlock uint64) (*big.Int, int64)
}

var statsEpochModelSource = statsEpochSource{
	countUsersSince:        model.CountTopLevelClientsWithContractSince,
	setUsersSnapshot:       model.SetEpochUsersSnapshot,
	getUsersSnapshot:       model.GetEpochUsersSnapshot,
	depositsRao:            model.SumStDepositedInBlockRangeRao,
	depositTxHashes:        statsModelDepositTxHashes,
	offCoordinatorDeposits: statsOffCoordinatorDeposits,
	emissionsRao:           model.SumStEmissionCapturedInBlockRangeRao,
	claims:                 model.SumStMinerClaimedInBlockRange,
}

// The counts one process reads for the fleet (stats_shared_read.go).
var (
	statsNetworksRead          = newStatsSharedRead[int64]("networks:v1")
	statsProviderCountriesRead = newStatsSharedRead[[]model.ProviderCountryCount]("provider_countries:v1")
	statsUsers24hRead          = newStatsSharedRead[int64]("users_24h:v1")
	// scoped by epoch
	statsEpochUsersRead = newStatsSharedRead[int64]("epoch_users:v1")
)

// The value of a shared count, ok false when there is none yet: the gauges
// keep their last values. A read of this process that failed is raised, as the
// read itself would.
func statsSharedCount[T any](ctx context.Context, shared *statsSharedRead[T], scope string, read func(ctx context.Context, startedAt time.Time) T) (value T, ok bool) {
	snapshot, err := shared.get(ctx, scope, func(ctx context.Context, startedAt time.Time) (T, error) {
		return read(ctx, startedAt), nil
	})
	if isStatsSharedReadError(err) {
		server.Raise(err)
	}
	if err != nil {
		return value, false
	}
	return snapshot.Value, true
}

// The shared counts alone, between two db refreshes. The first read that fails
// ends it, like a db refresh. The epoch's users go first, so a rollover waits
// for nothing.
func statsRefreshSharedCounts(ctx context.Context, window statsEpochWindow) {
	statsRefreshEpochUsers(ctx, window)
	statsRefreshNetworks(ctx)
	statsRefreshProviderCountries(ctx)
	statsRefreshUsers24h(ctx)
}

func statsRefreshNetworks(ctx context.Context) {
	if networks, ok := statsSharedCount(ctx, statsNetworksRead, statsSharedReadFleetScope, func(ctx context.Context, _ time.Time) int64 {
		return model.CountNetworks(ctx)
	}); ok {
		statsTotalNetworksGauge.set(float64(networks))
	}
}

func statsRefreshUsers24h(ctx context.Context) {
	if users, ok := statsSharedCount(ctx, statsUsers24hRead, statsSharedReadFleetScope, func(ctx context.Context, startedAt time.Time) int64 {
		return model.CountTopLevelClientsWithContractSince(ctx, startedAt.Add(-24*time.Hour))
	}); ok {
		statsUsers24hGauge.set(float64(users))
	}
}

func statsRefreshEpochUsers(ctx context.Context, window statsEpochWindow) {
	statsPublishEpochUsers(ctx, window, statsEpochUsersRead, statsEpochModelSource)
}

// statsPublishEpochUsers publishes the users of the current epoch and of the
// last finished one. the process that reads the running count freezes it
// forward into the epoch's snapshot, so the last write before the rollover is
// the finished epoch's final count; the previous epoch's users are published
// only from its own snapshot, so they start at the first rollover after deploy
// and are withdrawn when that snapshot is missing
func statsPublishEpochUsers(ctx context.Context, window statsEpochWindow, shared *statsSharedRead[int64], source statsEpochSource) {
	scope := strconv.FormatUint(window.Epoch, 10)
	if !shared.got(scope) {
		// the gauge holds another epoch's users, which are not this one's
		statsEpochUsersGauge.unset()
	}
	if users, ok := statsSharedCount(ctx, shared, scope, func(ctx context.Context, _ time.Time) int64 {
		users := source.countUsersSince(ctx, window.Start)
		source.setUsersSnapshot(ctx, window.Epoch, users)
		return users
	}); ok {
		statsEpochUsersGauge.set(float64(users))
	}
	if !window.HasPrev {
		statsPrevEpochUsersGauge.unset()
		return
	}
	if prevUsers, ok := source.getUsersSnapshot(ctx, window.Epoch-1); ok {
		statsPrevEpochUsersGauge.set(float64(prevUsers))
	} else {
		statsPrevEpochUsersGauge.unset()
	}
}

// statsPublishEpochAlpha publishes the deposits, emissions and claims of the
// current epoch, its chain blocks [StartBlock, EndBlock), and of the last
// finished one, [PrevStartBlock, StartBlock). each recomputes exactly from
// the event mirror, so the previous epoch is right from the first refresh
// after deploy. an epoch's deposits are the coordinator's in its blocks plus
// the ones made outside the coordinator for it, which count by the epoch they
// were for rather than the block they landed in
// (stats_off_coordinator_deposits.go)
func statsPublishEpochAlpha(ctx context.Context, deploymentKey model.StDeploymentKey, window statsEpochWindow, source statsEpochSource) {
	offCoordinatorDeposits := source.offCoordinatorDeposits[deploymentKey]
	// read at most once a refresh, and only for an epoch with a listed deposit
	var depositTxHashes map[string]bool
	readDepositTxHashes := func() map[string]bool {
		if depositTxHashes == nil {
			depositTxHashes = source.depositTxHashes(ctx, deploymentKey)
		}
		return depositTxHashes
	}
	depositsRao := func(epoch uint64, minBlock uint64, maxBlock uint64) *big.Int {
		return new(big.Int).Add(
			source.depositsRao(ctx, deploymentKey, minBlock, maxBlock),
			statsOffCoordinatorDepositsRao(offCoordinatorDeposits, epoch, readDepositTxHashes),
		)
	}

	statsEpochDemandDepositsAlphaGauge.set(statsRaoToAlpha(depositsRao(window.Epoch, window.StartBlock, window.EndBlock)))
	statsEpochMinerEmissionsAlphaGauge.set(statsRaoToAlpha(source.emissionsRao(ctx, deploymentKey, window.StartBlock, window.EndBlock)))
	claimsRao, minersClaimed := source.claims(ctx, deploymentKey, window.StartBlock, window.EndBlock)
	statsEpochMinerClaimsAlphaGauge.set(statsRaoToAlpha(claimsRao))
	statsEpochMinersClaimedGauge.set(float64(minersClaimed))

	if !window.HasPrev {
		statsPrevEpochDemandDepositsAlphaGauge.unset()
		statsPrevEpochMinerEmissionsAlphaGauge.unset()
		statsPrevEpochMinerClaimsAlphaGauge.unset()
		statsPrevEpochMinersClaimedGauge.unset()
		return
	}
	statsPrevEpochDemandDepositsAlphaGauge.set(statsRaoToAlpha(depositsRao(window.Epoch-1, window.PrevStartBlock, window.StartBlock)))
	statsPrevEpochMinerEmissionsAlphaGauge.set(statsRaoToAlpha(source.emissionsRao(ctx, deploymentKey, window.PrevStartBlock, window.StartBlock)))
	prevClaimsRao, prevMinersClaimed := source.claims(ctx, deploymentKey, window.PrevStartBlock, window.StartBlock)
	statsPrevEpochMinerClaimsAlphaGauge.set(statsRaoToAlpha(prevClaimsRao))
	statsPrevEpochMinersClaimedGauge.set(float64(prevMinersClaimed))
}

// One db refresh of the collector, whose failure never stops it. The first read
// that fails ends the refresh, so in a database incident the extender run
// gauges' own read is never reached: they are withdrawn here too, rather than
// held at their last values for as long as it lasts.
func statsRefreshDbIsolated(ctx context.Context, window statsEpochWindow) {
	server.HandleError(func() {
		statsRefreshDb(ctx, window)
	}, statsWithdrawExtenderRuns)
}

func statsRefreshDb(ctx context.Context, window statsEpochWindow) {
	now := time.Now()

	statsRefreshNetworks(ctx)
	statsRefreshMcpEnclaves(ctx)
	statsRefreshProviderCountries(ctx)

	// isolated, so an egress read that fails -- a database the migration has
	// not reached -- costs these gauges one refresh and never the ones after
	server.HandleError(func() {
		statsRefreshProviderEgress(ctx)
	})
	server.HandleError(func() {
		statsRefreshProviderOnlineSuccessExempt(ctx)
	})

	// one scan of the online extenders, grouped by country with the same
	// family filters (M2). an extender whose activation resolved no country
	// counts in the population and its family but has no country to label, so
	// it is left out of the per-country gauge rather than published under an
	// empty code
	extenderCountries := model.CountExtendersByCountry(ctx)
	extendersByCountry := make([]statsLabeledValue, 0, len(extenderCountries))
	var extenders int64
	var extendersIpv4 int64
	var extendersIpv6 int64
	var extendersDualstack int64
	for _, extenderCountry := range extenderCountries {
		extenders += extenderCountry.Count
		extendersIpv4 += extenderCountry.Ipv4Count
		extendersIpv6 += extenderCountry.Ipv6Count
		extendersDualstack += extenderCountry.DualstackCount
		if extenderCountry.CountryCode == "" {
			continue
		}
		extendersByCountry = append(extendersByCountry, statsLabeledValue{
			labelValues: []string{extenderCountry.CountryCode, extenderCountry.Country},
			value:       float64(extenderCountry.Count),
		})
	}
	statsOnlineExtendersGauge.set(float64(extenders))
	statsOnlineExtendersByCountryGauge.replace(extendersByCountry)
	statsOnlineExtendersByIpFamilyGauge.replace(statsIpFamilyValues(
		extendersIpv4,
		extendersIpv6,
		extendersDualstack,
	))

	// the extender gossip and popularity gauges (grafana/dashboards/extenders.json)
	statsRefreshExtenders(ctx, now)

	// the extender supply gauges (stats_extender_supply.go); isolated, so a
	// read that fails costs only its own gauges
	server.HandleError(func() {
		statsRefreshExtenderSupply(ctx, now)
	})

	// the lag.dev gauges (grafana/dashboards/lag-dev.json, stats_collector_lag.go);
	// isolated, so a lag read that fails costs only its own gauges
	server.HandleError(func() {
		statsRefreshLag(ctx, now)
	})

	// the full test's schedule (stats_full_test_schedule.go)
	server.HandleError(func() {
		statsRefreshProviderFullTest(ctx)
	})

	// Open counts are a bounded snapshot, separate from the hourly cache.
	// A capped or unavailable read must never masquerade as an exact gauge.
	statsRefreshOpenContracts(ctx)
	statsRefreshContractHourWindow(ctx)

	statsRefreshUsers24h(ctx)

	statsRefreshEpochUsers(ctx, window)
}

// one scan of the connected valid public provider population gives the
// per-country counts, the country count, and the region and city reach
func statsRefreshProviderCountries(ctx context.Context) {
	providerCountries, ok := statsSharedCount(ctx, statsProviderCountriesRead, statsSharedReadFleetScope, func(ctx context.Context, _ time.Time) []model.ProviderCountryCount {
		return model.CountProvidersByCountry(ctx)
	})
	if !ok {
		return
	}
	byCountry := make([]statsLabeledValue, 0, len(providerCountries))
	var providers int64
	var regions int64
	var cities int64
	var providersIpv4 int64
	var providersIpv6 int64
	var providersDualstack int64
	for _, providerCountry := range providerCountries {
		byCountry = append(byCountry, statsLabeledValue{
			labelValues: []string{providerCountry.CountryCode, providerCountry.Country},
			value:       float64(providerCountry.Count),
		})
		providers += providerCountry.Count
		regions += providerCountry.RegionCount
		cities += providerCountry.CityCount
		providersIpv4 += providerCountry.Ipv4Count
		providersIpv6 += providerCountry.Ipv6Count
		providersDualstack += providerCountry.DualstackCount
	}
	statsCountriesGauge.set(float64(len(providerCountries)))
	statsOnlineProvidersGauge.set(float64(providers))
	statsOnlineProvidersByCountryGauge.replace(byCountry)
	statsProviderRegionsGauge.set(float64(regions))
	statsProviderCitiesGauge.set(float64(cities))
	// the family split comes from the same per-country scan, so the population
	// is never counted twice (M4)
	statsOnlineProvidersByIpFamilyGauge.replace(statsIpFamilyValues(
		providersIpv4,
		providersIpv6,
		providersDualstack,
	))
}

// Publishes the pool as the egress rules decide it, with the rollout flag as
// it is now (model.CountProviderEgress), and the modern provider gate first,
// so it stays current while a refresh is unavailable.
func statsRefreshProviderEgress(ctx context.Context) {
	statsPublishProviderModernGate(server.NowUtc())
	statsProviderEgressAvailableGauge.set(0)
	snapshot, err := getStatsProviderEgressSnapshot(ctx, statsProviderEgressPolicyKey(ctx))
	server.Raise(err)
	statsPublishProviderEgressCounts(snapshot.Counts)
	statsStartPostQuantumIdentityStrict(ctx, snapshot.Counts, model.DefaultPostQuantumIdentitySettings(), model.StartPostQuantumIdentityStrict)
	statsPublishPostQuantumIdentityStrict(model.PostQuantumIdentityStrictStarted(ctx, server.NowUtc()))
	statsProviderEgressStartedGauge.set(statsSourceTimestampSeconds(snapshot.StartedAt))
	statsProviderEgressCompletedGauge.set(statsSourceTimestampSeconds(snapshot.CompletedAt))
	statsProviderEgressAvailableGauge.set(1)
}

// Publishes whether the modern provider gate is on under this process's
// provider.yml at now. The gate has no start any more (FP2-MODERN.md), so
// urnetwork_stats_provider_modern_gate_start_seconds is not published.
func statsPublishProviderModernGate(now time.Time) {
	onValue := 0.0
	if model.GetModernProviderGateOn(now) {
		onValue = 1
	}
	statsProviderModernGateOnGauge.set(onValue)
}

func statsPublishProviderEgressCounts(counts *model.ProviderEgressCounts) {
	indexValues := []statsLabeledValue{}
	for _, bucket := range model.ProviderEgressBuckets {
		indexLabelCounts := counts.BucketIndexCounts[bucket]
		for _, indexLabel := range statsProviderEgressIndexLabels(counts.MaxIndex, indexLabelCounts) {
			indexValues = append(indexValues, statsLabeledValue{
				labelValues: []string{bucket, indexLabel},
				value:       float64(indexLabelCounts[indexLabel]),
			})
		}
	}
	statsProviderEgressIndexGauge.replace(indexValues)

	reasonValues := []statsLabeledValue{}
	for _, reason := range model.ProviderExcludedReasons {
		reasonValues = append(reasonValues, statsLabeledValue{
			labelValues: []string{reason},
			value:       float64(counts.ReasonCounts[reason]),
		})
	}
	statsProviderExcludedGauge.replace(reasonValues)

	shadowValues := []statsLabeledValue{}
	for _, bucket := range model.ProviderModernGateBuckets {
		for _, outcome := range model.ProviderModernOutcomes {
			shadowValues = append(shadowValues, statsLabeledValue{
				labelValues: []string{bucket, outcome},
				value:       float64(counts.ModernGateShadowCounts[bucket][outcome]),
			})
		}
	}
	// Online is no gate bucket: its members by outcome, the supply modern
	// requests draw from in the Online fallback (FP2-MODERN.md)
	for _, outcome := range model.ProviderModernOutcomes {
		shadowValues = append(shadowValues, statsLabeledValue{
			labelValues: []string{model.ProviderEgressBucketOnline, outcome},
			value:       float64(counts.ModernOnlineCounts[outcome]),
		})
	}
	statsProviderModernGateShadowGauge.replace(shadowValues)

	capabilityValues := []statsLabeledValue{}
	postQuantumValues := []statsLabeledValue{}
	for _, bucket := range model.ProviderEgressBuckets {
		for _, ip := range model.ProviderEgressCapabilityIps {
			for _, protocol := range model.ProviderEgressCapabilityProtocols {
				capabilityValues = append(capabilityValues, statsLabeledValue{
					labelValues: []string{bucket, ip, protocol},
					value:       float64(counts.CapabilityCounts[bucket][ip][protocol]),
				})
			}
		}
		for _, signal := range model.ProviderPostQuantumSignals {
			postQuantumValues = append(postQuantumValues, statsLabeledValue{
				labelValues: []string{bucket, signal},
				value:       float64(counts.PostQuantumCounts[bucket][signal]),
			})
		}
	}
	statsProviderEgressCapabilityGauge.replace(capabilityValues)
	statsProviderPostQuantumGauge.replace(postQuantumValues)

	if identityCounts := counts.PostQuantumIdentityCounts; identityCounts != nil {
		identityValues := []statsLabeledValue{}
		for _, state := range model.ProviderPostQuantumIdentityStates {
			identityValues = append(identityValues, statsLabeledValue{
				labelValues: []string{state},
				value:       float64(identityCounts[state]),
			})
		}
		statsProviderPostQuantumIdentityGauge.replace(identityValues)
		listed, sealProven := statsPostQuantumIdentityCounts(identityCounts)
		statsProviderPostQuantumIdentityShareGauge.set(model.PostQuantumIdentityShare(listed, sealProven))
	}
}

// The listed and the seal-proven providers of the counts.
func statsPostQuantumIdentityCounts(identityCounts map[string]int64) (listed int64, sealProven int64) {
	listed = identityCounts[model.ProviderPostQuantumIdentityListed]
	return listed, listed + identityCounts[model.ProviderPostQuantumIdentityUnlisted]
}

// Starts strict post-quantum identity once the counts meet the share. Every
// collector reads the same snapshot, and the latch is set once, so they agree.
// Counts that could not read the listings start nothing.
func statsStartPostQuantumIdentityStrict(
	ctx context.Context,
	counts *model.ProviderEgressCounts,
	settings *model.PostQuantumIdentitySettings,
	start func(context.Context, time.Time) (bool, error),
) {
	if counts == nil || counts.PostQuantumIdentityCounts == nil {
		return
	}
	listed, sealProven := statsPostQuantumIdentityCounts(counts.PostQuantumIdentityCounts)
	if !model.PostQuantumIdentityStrictStarts(listed, sealProven, settings) {
		return
	}
	started, err := start(ctx, server.NowUtc())
	if err != nil {
		glog.Infof("[pqid]could not start strict post-quantum identity: %s\n", err)
		return
	}
	if started {
		glog.Infof("[pqid]strict post-quantum identity started: %d of %d seal-proven providers list a post-quantum identity key\n", listed, sealProven)
	}
}

func statsPublishPostQuantumIdentityStrict(started bool) {
	value := 0.0
	if started {
		value = 1
	}
	statsProviderPostQuantumIdentityStrictGauge.set(value)
}

// Publishes the countries the URL-success rule exempts under the guard the
// score export last published, a country with no code as "unknown". Nothing
// is published while the export applied the rule nowhere or no trusted guard
// is readable; this process's own provider.yml is not read.
func statsRefreshProviderOnlineSuccessExempt(ctx context.Context) {
	exemptCountries, _ := model.GetProviderOnlineSuccessExemptCountries(ctx)
	values := []statsLabeledValue{}
	for _, exemptCountry := range exemptCountries {
		countryCode := exemptCountry.CountryCode
		if countryCode == "" {
			countryCode = "unknown"
		}
		values = append(values, statsLabeledValue{
			labelValues: []string{countryCode},
			value:       float64(exemptCountry.Kept),
		})
	}
	statsProviderOnlineSuccessExemptGauge.replace(values)
}

// Every index label a bucket publishes: each index up to the largest the
// settings produce, "none", and any larger index still stored from settings
// that have since been lowered, so a label that has emptied reads as zero
// rather than as a series that stopped.
func statsProviderEgressIndexLabels(maxIndex int, observedLabelCounts map[string]int64) []string {
	indexLabels := []string{}
	for index := 0; index <= maxIndex; index += 1 {
		indexLabels = append(indexLabels, strconv.Itoa(index))
	}
	indexLabels = append(indexLabels, model.ProviderEgressIndexNone)
	extraIndexes := []int{}
	for indexLabel := range observedLabelCounts {
		if index, err := strconv.Atoi(indexLabel); err == nil && maxIndex < index {
			extraIndexes = append(extraIndexes, index)
		}
	}
	slices.Sort(extraIndexes)
	for _, index := range extraIndexes {
		indexLabels = append(indexLabels, strconv.Itoa(index))
	}
	return indexLabels
}

// statsRefreshExtenders publishes the gossip release queue, the ping windows
// and the derived locations. The per-extender counters refresh on their own
// (statsRefreshExtenderCounters).
func statsRefreshExtenders(ctx context.Context, now time.Time) {
	gossipKindNames := map[int]string{
		model.NetworkExtenderPublishKindRecord:     "record",
		model.NetworkExtenderPublishKindRevocation: "revocation",
	}
	pending := []statsLabeledValue{}
	oldestPending := []statsLabeledValue{}
	released := []statsLabeledValue{}
	releasedExtenders := []statsLabeledValue{}
	for _, count := range model.CountExtenderGossipPublish(ctx, now) {
		kind, ok := gossipKindNames[count.Kind]
		if !ok {
			continue
		}
		pending = append(pending, statsLabeledValue{
			labelValues: []string{kind},
			value:       float64(count.Pending),
		})
		oldestPending = append(oldestPending, statsLabeledValue{
			labelValues: []string{kind},
			value:       count.OldestPendingSeconds,
		})
		released = append(released, statsLabeledValue{
			labelValues: []string{kind},
			value:       float64(count.Released24h),
		})
		releasedExtenders = append(releasedExtenders, statsLabeledValue{
			labelValues: []string{kind},
			value:       float64(count.Extenders24h),
		})
	}
	statsExtenderGossipPendingGauge.replace(pending)
	statsExtenderGossipOldestPendingGauge.replace(oldestPending)
	statsExtenderGossipReleased24hGauge.replace(released)
	statsExtenderGossipExtenders24hGauge.replace(releasedExtenders)

	// every kind, verdict, reason and relay is published, zero included, so a
	// verdict that has gone quiet is a zero rather than an absent series (M4)
	pings := model.CountExtenderPings(ctx, now)
	pingOutcomes := statsExtenderPingOutcomeValues(pings.Outcomes24h)
	pingSources := []statsLabeledValue{}
	for _, count := range pings.Sources24h {
		pingerKind, ok := statsPingerKindNames[count.PingerKind]
		if !ok {
			continue
		}
		pingSources = append(pingSources, statsLabeledValue{
			labelValues: []string{pingerKind},
			value:       float64(count.Sources),
		})
	}
	statsExtenderPings24hGauge.replace(pingOutcomes)
	statsExtenderPingSources24hGauge.replace(pingSources)
	statsExtenderPingedExtenders24hGauge.set(float64(pings.Targets24h))

	// isolated, so a derived-location read that fails -- a database the
	// migration has not reached, a redis that is down -- costs these gauges one
	// refresh and never the contract gauges refreshed after them
	server.HandleError(func() {
		statsRefreshDerivedLocations(ctx)
	})
	statsRefreshExtenderRuns(ctx, now)
}

// The ping window gauge's series from the window's outcome counts, in their
// order: each count under its kind, verdict, relay and reason, a reason no
// target sends added into other, and a kind or verdict with no label value
// left out, as the other ping gauges leave it. Pure.
func statsExtenderPingOutcomeValues(outcomes []model.ExtenderPingOutcomeCount) []statsLabeledValue {
	values := []statsLabeledValue{}
	keyIndexes := map[string]int{}
	for _, count := range outcomes {
		pingerKind, kindOk := statsPingerKindNames[count.PingerKind]
		outcome, outcomeOk := statsPingOutcomeNames[count.Cosign]
		if !kindOk || !outcomeOk {
			continue
		}
		relayed := "no"
		if count.Relayed {
			relayed = "yes"
		}
		reason, ok := statsPingReasonNames[count.Reason]
		if !ok {
			reason = statsPingReasonOther
		}
		labelValues := []string{pingerKind, outcome, relayed, reason}
		key := statsLabelKey(labelValues)
		if index, ok := keyIndexes[key]; ok {
			values[index].value += float64(count.Pings)
			continue
		}
		keyIndexes[key] = len(values)
		values = append(values, statsLabeledValue{
			labelValues: labelValues,
			value:       float64(count.Pings),
		})
	}
	return values
}

// Publishes how many extenders restarted often in the trailing window, beside
// how many report their runs at all (connect/EXTENDER.md G3). Both are
// published when zero: a zero is the count, and it is what they read until a
// connect release with run ids reaches the extenders. A read that fails costs
// these two gauges alone, and withdraws them.
func statsRefreshExtenderRuns(ctx context.Context, now time.Time) {
	server.HandleError(func() {
		counts := model.CountExtenderRuns(ctx, now.Add(-statsExtenderRunsWindow), statsExtenderRestartingMinRuns)
		statsExtendersRestarting24hGauge.set(float64(counts.Restarting))
		statsExtendersReportingRuns24hGauge.set(float64(counts.Reporting))
	}, statsWithdrawExtenderRuns)
}

// The count of a read that failed is not known, which a 0 or the last value
// would claim, and a flat line through a database incident would read as a
// fleet that stopped restarting.
func statsWithdrawExtenderRuns() {
	statsExtendersRestarting24hGauge.unset()
	statsExtendersReportingRuns24hGauge.unset()
}

// Publishes the published rows and the last derivation. Every kind and
// crossing is published, zero included, so a table the sweep has emptied reads
// as zeros rather than as series that stopped. The last derivation is
// published only once one is recorded: before the first, "no data" is the
// truth.
func statsRefreshDerivedLocations(ctx context.Context) {
	counts := model.CountDerivedLocations(ctx)
	nodeKinds := []statsLabeledValue{}
	for _, count := range counts.NodeKinds {
		nodeKind, ok := statsDerivedNodeKindNames[count.NodeKind]
		if !ok {
			continue
		}
		nodeKinds = append(nodeKinds, statsLabeledValue{
			labelValues: []string{nodeKind},
			value:       float64(count.Count),
		})
	}
	statsDerivedLocationsGauge.replace(nodeKinds)
	statsDerivedLocationCrossingsGauge.replace([]statsLabeledValue{
		{labelValues: []string{"region"}, value: float64(counts.CrossedRegion)},
		{labelValues: []string{"country"}, value: float64(counts.CrossedCountry)},
	})

	if run, ok := model.GetDeriveLocationsRun(ctx); ok {
		statsDeriveExcludedSourcesGauge.set(float64(run.ExcludedSources))
		statsDeriveResidualKmGauge.replace([]statsLabeledValue{
			{labelValues: []string{"derived"}, value: run.ResidualKm},
			{labelValues: []string{"genesis"}, value: run.GenesisResidualKm},
		})
		statsDeriveLastRunSecondsGauge.set(float64(run.RunTime.Unix()))
		statsDeriveSolveSecondsGauge.replace([]statsLabeledValue{
			{labelValues: []string{"measured"}, value: run.SolveSeconds},
			{labelValues: []string{"projected"}, value: run.ProjectedSeconds},
			{labelValues: []string{"budget"}, value: run.MaxSolveSeconds},
		})
		statsDeriveSolveBytesGauge.replace([]statsLabeledValue{
			{labelValues: []string{"peak"}, value: float64(run.PeakBytes)},
			{labelValues: []string{"projected"}, value: float64(run.ProjectedBytes)},
			{labelValues: []string{"budget"}, value: float64(run.MaxSolveBytes)},
		})
		statsDeriveIngestSecondsGauge.set(run.IngestSeconds)
		statsDeriveLightBoundFalsifiedGauge.replace(statsDeriveLightBoundValues(run.LightBoundFalsified))
		statsDeriveCountryCheckProvidersGauge.replace([]statsLabeledValue{
			{labelValues: []string{"agrees"}, value: float64(run.CountryCheckAgreed)},
			{labelValues: []string{"moved"}, value: float64(run.CountryCheckMoved)},
			{labelValues: []string{"dropped"}, value: float64(run.CountryCheckDropped)},
			{labelValues: []string{"moved_confirmed"}, value: float64(run.CountryCheckMovedConfirmed)},
			{labelValues: []string{"dropped_confirmed"}, value: float64(run.CountryCheckDroppedConfirmed)},
			{labelValues: []string{"unexplained"}, value: float64(run.CountryCheckUnexplained)},
			{labelValues: []string{"unmeasured"}, value: float64(run.CountryCheckTested - run.CountryCheckMeasured)},
		})
		disagreements := []statsLabeledValue{}
		for _, count := range run.CountryCheckDisagreements {
			disagreements = append(disagreements, statsLabeledValue{
				labelValues: []string{count.Listed, count.Measured},
				value:       float64(count.Count),
			})
		}
		statsDeriveCountryCheckDisagreementsGauge.replace(disagreements)
		statsDeriveCountryCheckExtendersGauge.replace([]statsLabeledValue{
			{labelValues: []string{"proven"}, value: float64(run.CountryCheckProvenExtenders)},
			{labelValues: []string{"unproven"}, value: float64(run.CountryCheckExtenders - run.CountryCheckProvenExtenders)},
		})
		held := 0.0
		if run.CountryCheckHeld {
			held = 1
		}
		statsDeriveCountryCheckHeldGauge.set(held)
	}
}

// The light-speed gauge's series from a run's counts: one per (listed,
// closest) pair the run named, a pair named twice added up. A run before the
// check names none, which leaves the gauge with no series. Pure.
func statsDeriveLightBoundValues(counts []model.DeriveLightBoundCount) []statsLabeledValue {
	values := []statsLabeledValue{}
	keyIndexes := map[string]int{}
	for _, count := range counts {
		labelValues := []string{count.Listed, count.Closest}
		key := statsLabelKey(labelValues)
		if index, ok := keyIndexes[key]; ok {
			values[index].value += float64(count.Count)
			continue
		}
		keyIndexes[key] = len(values)
		values = append(values, statsLabeledValue{
			labelValues: labelValues,
			value:       float64(count.Count),
		})
	}
	return values
}

// statsRefreshChain publishes the epoch's alpha accumulators and the staked
// total. the accumulators sum the st_event mirror over the epoch's chain
// blocks, so they need no chain read and follow the clock through a chain
// outage; only the staked total reads the chain
func statsRefreshChain(ctx context.Context, window statsEpochWindow) {
	if !StEnabled() {
		return
	}
	cfg, client, err := stRequire()
	if err != nil {
		return
	}

	statsPublishEpochAlpha(ctx, cfg.DeploymentKey(), window, statsEpochModelSource)

	// the reserve sink's principal: every deposit credited to the
	// immutable reserve (CoreStClient.BuybackTotal)
	buybackRao, err := client.BuybackTotal(ctx)
	if err != nil {
		glog.Infof("[stats]reserve principal read error (%s)\n", err)
		return
	}
	statsStakedAlphaGauge.set(statsRaoToAlpha(buybackRao))
}

// Returns the external market URL only for mainnet alpha. Testnet alpha has no
// USD market and querying the mainnet catalogue for its netuid is a false 404.
func statsAlphaPriceURL(cfg *StConfig) string {
	if cfg == nil || cfg.Netuid == 0 || cfg.Profile != stconn.ProfileMainnet {
		return ""
	}
	return fmt.Sprintf("https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-%d", cfg.Netuid)
}

// Refreshes the last-known mainnet market price without clearing it on a
// transient catalogue failure.
func statsRefreshPrice(ctx context.Context) {
	cfg := stConfig()
	url := statsAlphaPriceURL(cfg)
	if url == "" {
		return
	}
	// the subnet pool on geckoterminal; the site's browser-side fallback
	// reads the same pool through coingecko
	type poolResponse struct {
		Data struct {
			Attributes struct {
				BaseTokenPriceUsd string `json:"base_token_price_usd"`
			} `json:"attributes"`
		} `json:"data"`
	}
	response, err := server.HttpGetRequireStatusOk(ctx, url, server.NoCustomHeaders, server.ResponseJsonObject[poolResponse])
	if err != nil {
		// keep the last good value; the series only goes stale if the
		// pusher itself stops
		glog.Infof("[stats]alpha price fetch error (%s)\n", err)
		return
	}
	price, err := strconv.ParseFloat(response.Data.Attributes.BaseTokenPriceUsd, 64)
	if err != nil || price <= 0 {
		return
	}
	statsAlphaUsdGauge.set(price)
}
