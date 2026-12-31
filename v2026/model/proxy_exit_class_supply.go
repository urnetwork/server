package model

// The residential lock's supply by class and region
// (HOSTED-PROXY-RESIDENTIAL-LOCK.md §5): the distinct fresh keys in each
// region whose egress the lock admits, beside the keys of every other class
// there, before find-providers2's gates and the pins; and the usable
// residential supply below, what a locked draw could take now. The unique-exit
// sweep sets both with the country supply (setUniqueExitSupplyGauge), on any
// one taskworker replica, so their panels read only the replica whose snapshot
// is fresh.

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// The classes of the supply gauge.
const (
	// a provider behind the key passes the residential lock
	UniqueExitSupplyClassResidential = "residential"
	// no provider behind the key passes it: hosting, unknown, risk, an
	// unclassified or stale egress, or a flagged connection
	UniqueExitSupplyClassOther = "other"
)

var (
	proxyUniqueExitSupplyClassKeys = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_class_keys",
		Help: "Distinct fresh provider egress keys by country, region and class: residential when a provider behind the key passes the residential lock, other otherwise. A region without a residential key is summed into its country's series with an empty region",
	}, []string{"country", "region", "class"})
	proxyUniqueExitSupplyClassSnapshot = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_class_snapshot_timestamp_seconds",
		Help: "Unix time this replica last set the unique-exit supply gauge by class and region",
	})
)

func init() {
	prometheus.MustRegister(
		proxyUniqueExitSupplyClassKeys,
		proxyUniqueExitSupplyClassSnapshot,
	)
}

// The distinct fresh egress keys of a country and region, and whether any
// provider behind each key passes the residential lock: a residential egress
// class observed since $2 over a connection whose rollup carries neither ARIN
// flag (residentialExitClientIdsSql). The rollup is read only for a
// residential egress, by its primary key, so the read stays one pass over the
// fresh egress rows. A region is the egress location's own region; a key
// whose location has none, or is not stored, has an empty region.
const uniqueExitSupplyClassSql = `
	SELECT
		keyed.country_code,
		keyed.region,
		keyed.residential,
		count(*)
	FROM (
		SELECT
			egress.country_code,
			COALESCE(region.location_name, '') AS region,
			egress.egress_key,
			bool_or(
				egress.egress_class = $3 AND
				$2 <= egress.egress_class_observed_at AND
				EXISTS (
					SELECT 1
					FROM network_client_location_reliability AS reliability
					WHERE
						reliability.client_id = egress.client_id AND
						NOT reliability.arin_risk AND
						NOT reliability.arin_non_quality
				)
			) AS residential
		FROM provider_egress_location AS egress
		LEFT JOIN location AS place ON
			place.location_id = egress.location_id
		LEFT JOIN location AS region ON
			region.location_id = place.region_location_id
		WHERE
			egress.egress_key IS NOT NULL AND
			$1 <= egress.egress_key_observed_at
		GROUP BY 1, 2, 3
	) AS keyed
	GROUP BY 1, 2, 3
`

// One row of the read: the keys of a country and region in one class.
type uniqueExitSupplyClassCount struct {
	countryCode string
	region      string
	residential bool
	keys        int
}

// One series of the gauge.
type uniqueExitSupplyClassSeries struct {
	country string
	region  string
	class   string
}

func readUniqueExitSupplyClassCounts(
	ctx context.Context,
	keyObservedSince time.Time,
	classObservedSince time.Time,
) []uniqueExitSupplyClassCount {
	counts := []uniqueExitSupplyClassCount{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			uniqueExitSupplyClassSql,
			keyObservedSince.UTC(),
			classObservedSince.UTC(),
			ProviderEgressClassResidential,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var count uniqueExitSupplyClassCount
				server.Raise(result.Scan(&count.countryCode, &count.region, &count.residential, &count.keys))
				counts = append(counts, count)
			}
		})
	}, server.OptReadOnly())
	return counts
}

// uniqueExitSupplyClassGauge folds the read into the gauge's series. A region
// with a residential key keeps its own series in both classes, the
// comparison the lock's customers need (a US state, say); every other region
// of a country is summed into the country's series with an empty region, so
// the gauge grows with the regions that have residential supply rather than
// with every region that has a provider.
func uniqueExitSupplyClassGauge(counts []uniqueExitSupplyClassCount) map[uniqueExitSupplyClassSeries]int {
	type place struct {
		countryCode string
		region      string
	}
	residentialPlaces := map[place]bool{}
	for _, count := range counts {
		if count.residential && 0 < count.keys {
			residentialPlaces[place{count.countryCode, count.region}] = true
		}
	}
	series := map[uniqueExitSupplyClassSeries]int{}
	for _, count := range counts {
		region := count.region
		if !residentialPlaces[place{count.countryCode, region}] {
			region = ""
		}
		class := UniqueExitSupplyClassOther
		if count.residential {
			class = UniqueExitSupplyClassResidential
		}
		series[uniqueExitSupplyClassSeries{country: count.countryCode, region: region, class: class}] += count.keys
	}
	return series
}

// setUniqueExitSupplyClassGauge reads and sets the gauge. Keys are fresh as
// the country supply counts them (UniqueExitSettings.EgressKeyMaxAge), and a
// class as the lock trusts it (ResidentialExitSettings.ClassMaxAge). A failed
// read leaves the last values and their snapshot time, which the panels then
// drop as stale.
func setUniqueExitSupplyClassGauge(ctx context.Context, now time.Time, settings *UniqueExitSettings) {
	server.HandleError(func() {
		counts := readUniqueExitSupplyClassCounts(
			ctx,
			now.Add(-settings.EgressKeyMaxAge),
			now.Add(-GetResidentialExitSettings().ClassMaxAge),
		)
		proxyUniqueExitSupplyClassKeys.Reset()
		for series, keys := range uniqueExitSupplyClassGauge(counts) {
			proxyUniqueExitSupplyClassKeys.WithLabelValues(series.country, series.region, series.class).Set(float64(keys))
		}
		proxyUniqueExitSupplyClassSnapshot.Set(float64(server.NowUtc().Unix()))
	})
}

// The residential lock's usable supply (2026-12-13): the fresh residential
// keys a residential-locked unique exit could be drawn now, by country and
// region, free when a provider behind the key has a slot free and full when
// every one that could be drawn is at the pin cap. The class gauge above
// counts every fresh residential key before find-providers2's gates and the
// pins: on Main it read 2,422 US keys while about 45 were reachable and 10
// free, so it could not predict no_unique_supply. A key counts once, as a
// unique exit does, when a provider behind it passes what a locked draw
// applies:
//   - the lock, with a fresh key, over a connection that is connected and
//     valid (the class gauge's residential cohort);
//   - the client-score job's bucket decision (decideProviderEgress), the
//     URL-success rule and the Online URL ratio included: a member of a
//     bucket, not hard excluded, and modern, as every lookup's draw requires
//     (FindProviders2ForLookup);
//   - the published hard exclusions and a liveness lease, as the sweep reads
//     them (uniqueExitProviderExcluded, uniqueExitProviderOffline);
//   - a key stable across StableProbeCount probes, or a connection address
//     that is not slot-like (filterUniqueExitCandidates).
//
// The slots are the pin cap's (proxyExitSlotCountsSql), so the slot a held
// strict exit keeps (UniqueExitSettings.StrictHeldReserve) is taken: a draw
// cannot have it. What it cannot see is a draw's own: its location's match (by
// connection, not egress, location), its network's held keys and contract
// rule, and the pages a draw samples. So it is the most a draw could find in a
// region, not what every draw finds.
//
// The decision reads each cohort provider's evidence window, as the provider
// inspection does (InspectProviderEgress), and the lock admits a few thousand
// providers, so this runs with the class gauge every SupplyGaugeInterval.

// The slot states of the usable supply gauge.
const (
	// a provider behind the key could be drawn and has a slot free
	UniqueExitSupplySlotsFree = "free"
	// every provider behind it that could be drawn is at the pin cap
	UniqueExitSupplySlotsFull = "full"
)

var (
	proxyUniqueExitResidentialUsableKeys = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_residential_usable_keys",
		Help: "Distinct fresh residential egress keys a residential-locked unique exit could be drawn, by country, region and slots: free when a provider behind the key passes the lock, find-providers2's bucket decision (the URL-success rule and the Online URL ratio included), the hard exclusions, liveness and the slot-like rule, and has a pin slot free; full when every such provider is at the pin cap",
	}, []string{"country", "region", "slots"})
	proxyUniqueExitResidentialUsableSnapshot = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_residential_usable_snapshot_timestamp_seconds",
		Help: "Unix time this replica last set the usable residential unique-exit supply gauge",
	})
)

func init() {
	prometheus.MustRegister(
		proxyUniqueExitResidentialUsableKeys,
		proxyUniqueExitResidentialUsableSnapshot,
	)
}

// The providers the lock admits now with a fresh key and a live connection,
// with what the bucket decision reads from their rollup, without those whose real
// country no draw takes them for (filterUniqueExitCandidates): $1 is the oldest
// fresh key, $2 the oldest trusted class and $3 the residential class.
var uniqueExitResidentialSupplyCohortSql = `
	SELECT
		egress.client_id,
		egress.egress_key,
		egress.egress_key_stable_count,
		egress.country_code,
		COALESCE(region.location_name, ''),
		rollup_country.country_code,
		reliability.egress_index,
		reliability.egress_quality
	FROM provider_egress_location AS egress
	INNER JOIN network_client_location_reliability AS reliability ON
		reliability.client_id = egress.client_id
	LEFT JOIN location AS place ON
		place.location_id = egress.location_id
	LEFT JOIN location AS region ON
		region.location_id = place.region_location_id
	LEFT JOIN location AS rollup_country ON
		rollup_country.location_id = reliability.country_location_id
	WHERE
		egress.egress_key IS NOT NULL AND
		$1 <= egress.egress_key_observed_at AND
		egress.egress_class = $3 AND
		$2 <= egress.egress_class_observed_at AND
		NOT reliability.arin_risk AND
		NOT reliability.arin_non_quality AND
		reliability.connected AND
		reliability.valid AND
		` + exitShowsListedCountrySql("reliability", "rollup_country", "egress.country_code") + `
`

// One provider of the residential cohort.
type uniqueExitResidentialSupplyProvider struct {
	clientId    server.Id
	key         []byte
	stableCount int
	// the egress location's place, as the class gauge reads it
	countryCode string
	region      string
	// what the bucket decision reads from the rollup
	rollupCountryCode *string
	egressIndex       *int
	egressQuality     *bool
}

// One series of the usable supply gauge.
type uniqueExitResidentialUsableSeries struct {
	country string
	region  string
	slots   string
}

func readUniqueExitResidentialSupplyCohort(ctx context.Context, keyObservedSince time.Time, classObservedSince time.Time) []*uniqueExitResidentialSupplyProvider {
	cohort := []*uniqueExitResidentialSupplyProvider{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			uniqueExitResidentialSupplyCohortSql,
			keyObservedSince.UTC(),
			classObservedSince.UTC(),
			ProviderEgressClassResidential,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				provider := &uniqueExitResidentialSupplyProvider{}
				server.Raise(result.Scan(
					&provider.clientId,
					&provider.key,
					&provider.stableCount,
					&provider.countryCode,
					&provider.region,
					&provider.rollupCountryCode,
					&provider.egressIndex,
					&provider.egressQuality,
				))
				cohort = append(cohort, provider)
			}
		})
	}, server.OptReadOnly())
	return cohort
}

// Whether the client-score job's decision lets a lookup's draw answer the
// provider: a member of a bucket (every native is also online), not hard
// excluded, and modern, since every lookup answers modern providers only
// (FindProviders2ForLookup). A provider the URL-success rule or the Online URL
// ratio takes out (no_success, low_success) is in no bucket.
func uniqueExitSupplyDrawable(decision providerEgressDecision) bool {
	return decision.online && !decision.hardExcluded && decision.modern
}

// The bucket decision for each cohort provider, as the provider inspection
// makes it (InspectProviderEgress): the evidence window of these providers
// only, and the online-success guard the score export last published.
// Injectable for tests.
var uniqueExitSupplyDecisions = func(ctx context.Context, cohort []*uniqueExitResidentialSupplyProvider) map[server.Id]providerEgressDecision {
	clientIds := make([]server.Id, 0, len(cohort))
	for _, provider := range cohort {
		clientIds = append(clientIds, provider.clientId)
	}
	countFilter := newProviderQualityFilterForClients(ctx, clientIds)
	countFilter.onlineSuccessBaseline = getProviderOnlineSuccessBaseline(ctx)
	settings := egressIndexSettings()
	decisions := map[server.Id]providerEgressDecision{}
	for _, provider := range cohort {
		facts := countFilter.egressFacts(provider.clientId, provider.rollupCountryCode, provider.egressIndex, provider.egressQuality, settings)
		decisions[provider.clientId] = decideProviderEgress(facts)
	}
	return decisions
}

func Testing_SetUniqueExitSupplyDecisions(decisions func(ctx context.Context, cohort []*uniqueExitResidentialSupplyProvider) map[server.Id]providerEgressDecision) func() {
	previous := uniqueExitSupplyDecisions
	uniqueExitSupplyDecisions = decisions
	return func() {
		uniqueExitSupplyDecisions = previous
	}
}

// readUniqueExitResidentialUsableSupply reads the cohort and decides each key
// as a locked draw would (the gauge's header): the series of the usable keys,
// each free or full. A failed read of the hard exclusions or of liveness is an
// error: the gauge keeps its last values rather than count what it could not
// judge.
func readUniqueExitResidentialUsableSupply(ctx context.Context, now time.Time, settings *UniqueExitSettings) (map[uniqueExitResidentialUsableSeries]int, error) {
	cohort := readUniqueExitResidentialSupplyCohort(
		ctx,
		now.Add(-settings.EgressKeyMaxAge),
		now.Add(-GetResidentialExitSettings().ClassMaxAge),
	)
	series := map[uniqueExitResidentialUsableSeries]int{}
	if len(cohort) == 0 {
		return series, nil
	}
	clientIds := make([]server.Id, 0, len(cohort))
	unstableClientIds := []server.Id{}
	for _, provider := range cohort {
		clientIds = append(clientIds, provider.clientId)
		if provider.stableCount < settings.StableProbeCount {
			unstableClientIds = append(unstableClientIds, provider.clientId)
		}
	}
	decisions := uniqueExitSupplyDecisions(ctx, cohort)
	excluded, err := uniqueExitProviderExcluded(ctx, clientIds)
	if err != nil {
		return nil, err
	}
	offline, err := uniqueExitProviderOffline(ctx, clientIds, now)
	if err != nil {
		return nil, err
	}
	slotLike := uniqueExitSlotLike(ctx, unstableClientIds, settings)
	var pins map[server.Id]int
	server.Db(ctx, func(conn server.PgConn) {
		pins = proxyExitSlotPinCountsInConn(ctx, conn, clientIds, server.Id{}, settings, now)
	}, server.OptReadOnly())

	// each key's place and whether a provider behind it could be drawn, and
	// with a slot free
	type keyState struct {
		countryCode string
		region      string
		usable      bool
		free        bool
	}
	keys := map[string]*keyState{}
	for _, provider := range cohort {
		state, ok := keys[string(provider.key)]
		if !ok {
			state = &keyState{countryCode: provider.countryCode, region: provider.region}
			keys[string(provider.key)] = state
		}
		if !uniqueExitSupplyDrawable(decisions[provider.clientId]) ||
			excluded[provider.clientId] ||
			offline[provider.clientId] ||
			(provider.stableCount < settings.StableProbeCount && slotLike[provider.clientId]) {
			continue
		}
		state.usable = true
		if pins[provider.clientId] < settings.PinsPerProvider {
			state.free = true
		}
	}
	for _, state := range keys {
		if !state.usable {
			continue
		}
		slots := UniqueExitSupplySlotsFull
		if state.free {
			slots = UniqueExitSupplySlotsFree
		}
		series[uniqueExitResidentialUsableSeries{country: state.countryCode, region: state.region, slots: slots}] += 1
	}
	return series, nil
}

// setUniqueExitResidentialUsableGauge reads and sets the usable supply gauge,
// with its own snapshot: a failed read leaves the last values and their
// snapshot time, which the panels then drop as stale.
func setUniqueExitResidentialUsableGauge(ctx context.Context, now time.Time, settings *UniqueExitSettings) {
	server.HandleError(func() {
		series, err := readUniqueExitResidentialUsableSupply(ctx, now, settings)
		if err != nil {
			glog.Infof("[upe]usable residential supply: %s\n", err)
			return
		}
		proxyUniqueExitResidentialUsableKeys.Reset()
		for s, keys := range series {
			proxyUniqueExitResidentialUsableKeys.WithLabelValues(s.country, s.region, s.slots).Set(float64(keys))
		}
		proxyUniqueExitResidentialUsableSnapshot.Set(float64(server.NowUtc().Unix()))
	})
}
