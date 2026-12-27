package model

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A region with a residential key keeps its own series in both classes; the
// other regions of a country are summed into the country's series with an
// empty region, so the gauge grows only with the regions that have
// residential supply.
func TestUniqueExitSupplyClassGaugeKeepsTheRegionsWithResidentialSupply(t *testing.T) {
	series := uniqueExitSupplyClassGauge([]uniqueExitSupplyClassCount{
		{countryCode: "us", region: "New York", residential: true, keys: 5},
		{countryCode: "us", region: "New York", residential: false, keys: 50},
		{countryCode: "us", region: "Alaska", residential: false, keys: 3},
		{countryCode: "us", region: "Hawaii", residential: false, keys: 2},
		{countryCode: "us", region: "", residential: false, keys: 4},
		{countryCode: "ca", region: "", residential: true, keys: 1},
		{countryCode: "de", region: "Berlin", residential: false, keys: 10},
	})
	connect.AssertEqual(t, series, map[uniqueExitSupplyClassSeries]int{
		{country: "us", region: "New York", class: UniqueExitSupplyClassResidential}: 5,
		{country: "us", region: "New York", class: UniqueExitSupplyClassOther}:       50,
		{country: "us", region: "", class: UniqueExitSupplyClassOther}:               9,
		{country: "ca", region: "", class: UniqueExitSupplyClassResidential}:         1,
		{country: "de", region: "", class: UniqueExitSupplyClassOther}:               10,
	})
	connect.AssertEqual(t, len(uniqueExitSupplyClassGauge(nil)), 0)
}

// The gauge as the sweep sets it from Main's rows: a key is residential when
// any provider behind it passes the lock (a fresh residential egress over a
// connection with neither ARIN flag), and counts once; a residential egress
// over a flagged connection, an unknown egress and a stale class are other; a
// region without a residential key is summed into its country's series.
func TestUniqueExitSupplyClassGaugeCountsKeysAsTheLockAdmits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		residentialSettings := DefaultResidentialExitSettings()
		residentialSettings.ClassMaxAge = time.Hour
		defer Testing_SetResidentialExitSettings(residentialSettings)()

		newYork := &Location{LocationType: LocationTypeCity, City: "Albany", Region: "New York", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, newYork)
		texas := &Location{LocationType: LocationTypeCity, City: "Austin", Region: "Texas", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, texas)
		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Land Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)

		now := server.NowUtc()
		provider := func(location *Location, address string, egressClass string, connectionNonQuality bool, classAge time.Duration) {
			clientId := server.NewId()
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  location.LocationId,
				CountryCode: location.CountryCode,
				ObservedAt:  now,
			})
			SetProviderEgressKeyAndClass(ctx, clientId, netip.MustParseAddr(address), egressClass, 1_764_000_000, now.Add(-classAge))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client_location_reliability (client_id, update_block_number, arin_risk, arin_non_quality)
						VALUES ($1, 1, false, $2)
					`,
					clientId,
					connectionNonQuality,
				))
			})
		}
		// New York: two residential keys, one of them shared with an
		// unknown egress; a residential egress behind a flagged connection;
		// a residential class past the lock's age
		provider(newYork, "198.51.100.60", ProviderEgressClassResidential, false, 0)
		provider(newYork, "198.51.100.61", ProviderEgressClassUnknown, false, 0)
		provider(newYork, "198.51.100.61", ProviderEgressClassResidential, false, 0)
		provider(newYork, "198.51.100.62", ProviderEgressClassResidential, true, 0)
		provider(newYork, "198.51.100.63", ProviderEgressClassResidential, false, 2*time.Hour)
		// Texas: no residential key
		provider(texas, "198.51.100.64", ProviderEgressClassUnknown, false, 0)
		provider(texas, "198.51.100.65", ProviderEgressClassExcluded, false, 0)
		// Berlin: no residential key; a key past the supply's age is not counted
		provider(berlin, "198.51.100.66", ProviderEgressClassRisk, false, 0)
		provider(berlin, "198.51.100.67", ProviderEgressClassResidential, false, 2*DefaultUniqueExitSettings().EgressKeyMaxAge)

		setUniqueExitSupplyClassGauge(ctx, now, DefaultUniqueExitSettings())
		value := func(country string, region string, class string) float64 {
			return testutil.ToFloat64(proxyUniqueExitSupplyClassKeys.WithLabelValues(country, region, class))
		}
		connect.AssertEqual(t, testutil.CollectAndCount(proxyUniqueExitSupplyClassKeys), 4)
		connect.AssertEqual(t, value("us", "New York", UniqueExitSupplyClassResidential), float64(2))
		connect.AssertEqual(t, value("us", "New York", UniqueExitSupplyClassOther), float64(2))
		connect.AssertEqual(t, value("us", "", UniqueExitSupplyClassOther), float64(2))
		connect.AssertEqual(t, value("de", "", UniqueExitSupplyClassOther), float64(1))
		connect.AssertEqual(t, now.Unix()-60 <= int64(testutil.ToFloat64(proxyUniqueExitSupplyClassSnapshot)), true)
	})
}

// Pure: a locked draw can be answered a provider only if the client-score
// job's decision keeps it in a bucket, does not hard exclude it, and finds it
// modern. The URL-success rule's providers (no_success) and the Online URL
// ratio's (low_success), which emptied Main's US residential pool on
// 2026-12-13, are in no bucket, and an unprobed provider is online.
func TestUniqueExitSupplyDrawableFollowsTheBucketDecision(t *testing.T) {
	passing := true
	failing := false
	modern := ProviderModernOutcomeModern
	for _, c := range []struct {
		name     string
		facts    providerEgressFacts
		drawable bool
	}{
		{name: "passing", facts: providerEgressFacts{egressQuality: &passing, qualityRunsMet: true, speedRunsMet: true, modernOutcome: modern}, drawable: true},
		{name: "failing health, online", facts: providerEgressFacts{egressQuality: &failing, modernOutcome: modern}, drawable: true},
		{name: "unprobed", facts: providerEgressFacts{modernOutcome: modern}, drawable: true},
		{name: "low_success", facts: providerEgressFacts{egressQuality: &passing, lowUrlSuccess: true, modernOutcome: modern}, drawable: false},
		{name: "no_success", facts: providerEgressFacts{egressQuality: &passing, noUrlSuccess: true, modernOutcome: modern}, drawable: false},
		{name: "reliability", facts: providerEgressFacts{egressQuality: &passing, reliabilityFailed: true, modernOutcome: modern}, drawable: false},
		{name: "zero carry", facts: providerEgressFacts{egressQuality: &passing, zeroCarry: true, modernOutcome: modern}, drawable: false},
		{name: "not modern", facts: providerEgressFacts{egressQuality: &passing, qualityRunsMet: true, speedRunsMet: true, modernOutcome: ProviderModernOutcomeNotPostQuantum}, drawable: false},
	} {
		facts := c.facts
		if drawable := uniqueExitSupplyDrawable(decideProviderEgress(&facts, true)); drawable != c.drawable {
			t.Errorf("%s: drawable %t, want %t", c.name, drawable, c.drawable)
		}
	}
}

// The usable residential supply counts what a locked draw could take, where
// the class gauge counts every fresh residential key: of nine residential
// providers on eight keys, a draw could be answered three keys, and pin two.
// Not counted: a provider below the Online URL ratio, one hard excluded, one
// offline, an unstable slot-like one, and one that is not modern. A provider
// at the pin cap is full; one whose pins are pending past their hold, never
// confirmed, is free; a key shared by a full provider and a free one is free.
// Before the fix the class gauge, which read 8 here, was the only supply
// gauge.
func TestUniqueExitResidentialUsableSupplyCountsWhatALockedDrawCouldTake(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newYork := &Location{LocationType: LocationTypeCity, City: "Albany", Region: "New York", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, newYork)
		now := server.NowUtc()
		settings := DefaultUniqueExitSettings()

		provider := func(address string, stableProbes int) server.Id {
			clientId := server.NewId()
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  newYork.LocationId,
				CountryCode: newYork.CountryCode,
				ObservedAt:  now,
			})
			for i := range stableProbes {
				SetProviderEgressKeyAndClass(ctx, clientId, netip.MustParseAddr(address), ProviderEgressClassResidential, 1_764_000_000, now.Add(time.Duration(i-stableProbes)*time.Minute))
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client_location_reliability (
							client_id,
							update_block_number,
							country_location_id,
							client_address_hash_count,
							location_count,
							connected,
							arin_risk,
							arin_non_quality
						)
						VALUES ($1, 1, $2, 1, 1, true, false, false)
					`,
					clientId,
					newYork.CountryLocationId,
				))
			})
			return clientId
		}
		free := provider("198.51.100.70", 2)
		lowSuccess := provider("198.51.100.71", 2)
		full := provider("198.51.100.72", 2)
		excluded := provider("198.51.100.73", 2)
		offline := provider("198.51.100.74", 2)
		slot := provider("198.51.100.75", 1)
		notModern := provider("198.51.100.76", 2)
		sharedFull := provider("198.51.100.77", 2)
		provider("198.51.100.77", 2)

		// hosted proxies' pins: confirmed on the full providers, and pending
		// past their hold, never confirmed, on the free one
		pin := func(providerClientId server.Id, state string, assignedAt time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				proxyClientId := server.NewId()
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO proxy_exit_assignment (assignment_id, network_id, proxy_client_id, provider_client_id, egress_key, state, assigned_at)
						VALUES ($1, $2, $3, $4, $5, $6, $7)
					`,
					server.NewId(),
					server.NewId(),
					proxyClientId,
					providerClientId,
					proxyClientId.Bytes(),
					state,
					assignedAt.UTC(),
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`,
					server.NewId(),
					proxyClientId,
					server.NewId(),
				))
			})
		}
		for range settings.PinsPerProvider {
			pin(full, proxyExitAssignmentActive, now)
			pin(sharedFull, proxyExitAssignmentActive, now)
			pin(free, proxyExitAssignmentPending, now.Add(-settings.PendingPinHold-time.Minute))
		}

		passing := true
		defer Testing_SetUniqueExitSupplyDecisions(func(ctx context.Context, cohort []*uniqueExitResidentialSupplyProvider) map[server.Id]providerEgressDecision {
			decisions := map[server.Id]providerEgressDecision{}
			for _, member := range cohort {
				facts := providerEgressFacts{egressQuality: &passing, qualityRunsMet: true, speedRunsMet: true, modernOutcome: ProviderModernOutcomeModern}
				switch member.clientId {
				case lowSuccess:
					facts.lowUrlSuccess = true
				case notModern:
					facts.modernOutcome = ProviderModernOutcomeNotPostQuantum
				}
				decisions[member.clientId] = decideProviderEgress(&facts, true)
			}
			return decisions
		})()
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return map[server.Id]bool{offline: true}, nil
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return map[server.Id]bool{excluded: true}, nil
			},
		)()
		defer Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *UniqueExitSettings) map[server.Id]bool {
			return map[server.Id]bool{slot: true}
		})()

		setUniqueExitSupplyClassGauge(ctx, now, settings)
		connect.AssertEqual(t, testutil.ToFloat64(proxyUniqueExitSupplyClassKeys.WithLabelValues("us", "New York", UniqueExitSupplyClassResidential)), float64(8))

		setUniqueExitResidentialUsableGauge(ctx, now, settings)
		usable := func(slots string) float64 {
			return testutil.ToFloat64(proxyUniqueExitResidentialUsableKeys.WithLabelValues("us", "New York", slots))
		}
		connect.AssertEqual(t, testutil.CollectAndCount(proxyUniqueExitResidentialUsableKeys), 2)
		connect.AssertEqual(t, usable(UniqueExitSupplySlotsFree), float64(2))
		connect.AssertEqual(t, usable(UniqueExitSupplySlotsFull), float64(1))
		connect.AssertEqual(t, now.Unix()-60 <= int64(testutil.ToFloat64(proxyUniqueExitResidentialUsableSnapshot)), true)

		// a read the gauge cannot judge leaves its values and snapshot
		before := testutil.ToFloat64(proxyUniqueExitResidentialUsableSnapshot)
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return nil, context.DeadlineExceeded
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, nil
			},
		)()
		setUniqueExitResidentialUsableGauge(ctx, now.Add(time.Hour), settings)
		connect.AssertEqual(t, usable(UniqueExitSupplySlotsFree), float64(2))
		connect.AssertEqual(t, testutil.ToFloat64(proxyUniqueExitResidentialUsableSnapshot), before)
	})
}
