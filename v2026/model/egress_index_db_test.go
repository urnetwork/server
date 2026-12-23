package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The egress index and its buckets against the database (connect/GEOMAP.md
// §10.3, §10.6): the rollup's columns, the tiers, the exclusions and the gate,
// the counts, and the online bucket.

// The providers connected so far, which picks each one's documentation
// address.
var egressTestIpCount atomic.Int64

// Creates a city location with its region and country.
func egressTestCity(ctx context.Context, city string, region string, country string, countryCode string) *Location {
	location := &Location{
		LocationType: LocationTypeCity,
		City:         city,
		Region:       region,
		Country:      country,
		CountryCode:  countryCode,
	}
	CreateLocation(ctx, location)
	return location
}

// A provider's client samples: a relative latency and a throughput, a
// negative value for no sample of that kind.
type egressTestPerformance struct {
	latencyMs      int
	bytesPerSecond ByteCount
}

// fast in both modes: no latency or throughput adjustment in quality, none in
// speed either
var egressTestFast = egressTestPerformance{latencyMs: 10, bytesPerSecond: 100 * 1024 * 1024}

// one speed tier down: 30 of adjustment for throughput short of speed's
// threshold, well inside its cutoff
var egressTestSpeedTierOne = egressTestPerformance{latencyMs: 10, bytesPerSecond: 10 * 1024 * 1024}

// past speed's latency cutoff, one point of quality latency adjustment
var egressTestSlow = egressTestPerformance{latencyMs: 60, bytesPerSecond: 100 * 1024 * 1024}

// no client sample of either kind
var egressTestUnsampled = egressTestPerformance{latencyMs: -1, bytesPerSecond: -1}

// A connected provider and the ids a test asks about.
type egressTestProvider struct {
	clientId     server.Id
	networkId    server.Id
	connectionId server.Id
}

// Both provide keys, what egressTestConnect gives a provider by default.
var egressTestPublicAndNetwork = map[ProvideMode][]byte{
	ProvideModePublic:  []byte("public-secret"),
	ProvideModeNetwork: []byte("network-secret"),
}

// Connects one provider at `location` with the given provide keys and client
// samples, as a real connection stores them.
func egressTestConnect(
	ctx context.Context,
	t testing.TB,
	location *Location,
	performance egressTestPerformance,
	modes map[ProvideMode][]byte,
	scores *ConnectionLocationScores,
) *egressTestProvider {
	t.Helper()
	return egressTestConnectOn(ctx, t, server.NewId(), location, performance, modes, scores)
}

// The same, on networkId, so several providers can share one network.
func egressTestConnectOn(
	ctx context.Context,
	t testing.TB,
	networkId server.Id,
	location *Location,
	performance egressTestPerformance,
	modes map[ProvideMode][]byte,
	scores *ConnectionLocationScores,
) *egressTestProvider {
	t.Helper()
	// a portable fixture has no address database, and its ip overrides cover
	// only the first range below: whether a lookup fell through to the missing
	// database depended on how many providers the process had connected before
	if !server.IpInfoDatabaseDeployed() {
		useSyntheticIpDb(t)
	}
	if modes == nil {
		modes = egressTestPublicAndNetwork
	}
	if scores == nil {
		scores = &ConnectionLocationScores{ArinQualityVerified: true}
	}
	provider := &egressTestProvider{
		clientId:  server.NewId(),
		networkId: networkId,
	}
	Testing_CreateDevice(ctx, provider.networkId, server.NewId(), provider.clientId, "", "")
	handlerId := CreateNetworkClientHandler(ctx)
	// every provider gets its own documentation address, so no connection
	// geolocates and every expected latency is zero
	n := egressTestIpCount.Add(1) % (3 * 250)
	ip := fmt.Sprintf("%s.%d:0", []string{"192.0.2", "198.51.100", "203.0.113"}[n/250], n%250+1)
	connectionId, _, _, _, err := ConnectNetworkClient(ctx, provider.clientId, ip, handlerId)
	connect.AssertEqual(t, err, nil)
	provider.connectionId = connectionId
	connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, location.LocationId, scores), nil)
	SetProvide(ctx, provider.clientId, modes)

	server.Tx(ctx, func(tx server.PgTx) {
		if 0 <= performance.latencyMs {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, $2, $3)`,
				connectionId, performance.latencyMs, 1,
			))
		}
		if 0 <= performance.bytesPerSecond {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, $2, $3)`,
				connectionId, performance.bytesPerSecond, 1,
			))
		}
	})
	return provider
}

// Records explicit individual policy-one outcomes. The aggregate latest row is
// retained only as a legacy diagnostic; it cannot satisfy the URL-policy gate.
// The provider is modern as well, as an upgraded provider is: the capability
// probe measured both capabilities just now, so the modern provider gate
// keeps it in Quality and Speed whichever side of the gate's start a test
// runs on. egressTestForgetModernEvidence takes that away.
func egressTestHealth(ctx context.Context, clientId server.Id, measuredAt time.Time, total int, failed int) {
	server.Raise(RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{
		E2eNegotiated:             true,
		KeyExchange:               "X25519MLKEM768",
		PostQuantum:               true,
		WindowAdvertised:          true,
		MaxReceiveWindowByteCount: 4 * 1024 * 1024,
		ObservedAt:                server.NowUtc(),
	}))
	SetProviderEgressHealth(ctx, &ProviderEgressHealth{
		ClientId:   clientId,
		MeasuredAt: measuredAt,
		OKCount:    total - failed,
		Total:      total,
		ClassResults: map[string]ProviderEgressHealthClassResult{
			"site": {OK: total - failed, Total: total},
		},
	})
	server.Tx(ctx, func(tx server.PgTx) {
		for index := range total {
			// each run at its own time, the failures earliest (egressTestRunAt)
			measuredAt := egressTestRunAt(measuredAt, index, total)
			ok := 0
			if index >= failed {
				ok = 1
			}
			evidence := fp2TestUrlProbeEvidence(measuredAt, ok == 1)
			server.Raise(evidence.ValidateOutcome(ok, 1, false))
			encoded, err := json.Marshal(evidence)
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_health_history
				(run_id,client_id,measured_at,ok_count,total_count,class_results,tls_authentication_failure,url_probe_evidence,url_probe_policy_version)
				VALUES($1,$2,$3,$4,1,'{}',false,$5::jsonb,$6)`, server.NewId(), clientId, measuredAt.UTC(), ok, string(encoded), evidence.PolicyVersion))
		}
	})
}

// Removes the capability probe's evidence of the providers, which
// egressTestHealth records for every provider it probes, so the modern
// provider gate sees them as never measured.
func egressTestForgetModernEvidence(ctx context.Context, clientIds ...server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_modern_evidence WHERE client_id = ANY($1)`, clientIds))
	})
}

// Records a fresh run of 60 loads with `failed` failed and a fresh location
// probe observing the exit in `countryCode`.
func egressTestProbed(ctx context.Context, provider *egressTestProvider, location *Location, failed int, countryCode string) {
	now := server.NowUtc()
	egressTestHealth(ctx, provider.clientId, now, 60, failed)
	SetProviderEgressLocation(ctx, &ProviderEgressLocation{
		ClientId:    provider.clientId,
		LocationId:  location.LocationId,
		CountryCode: countryCode,
		ObservedAt:  now,
	})
}

// Records a current dark verdict for the provider. The dark rule is the
// prober's (GetAllProviderBlackholedClientIds): one failed check is a failure,
// not a verdict, so this writes the run of failures the rule needs through the
// prober's own fixture, the one place a dark provider is made here.
func egressTestBlackhole(ctx context.Context, clientId server.Id) {
	Testing_SetProviderBlackholed(ctx, clientId, server.NowUtc())
}

// Records the provider's reliability over one lookback, as the reliability
// scores job writes it: independentWeight is what the
// lookback's floor is checked against, weight what the online bucket is
// ordered by.
func egressTestReliability(ctx context.Context, clientId server.Id, lookbackIndex int, independentWeight float64, weight float64) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_connection_reliability_score (
				client_id,
				lookback_index,
				independent_reliability_score,
				independent_reliability_weight,
				reliability_score,
				reliability_weight
			)
			VALUES ($1, $2, $3, $3, $4, $4)
			ON CONFLICT (client_id, lookback_index) DO UPDATE
			SET
				independent_reliability_score = EXCLUDED.independent_reliability_score,
				independent_reliability_weight = EXCLUDED.independent_reliability_weight,
				reliability_score = EXCLUDED.reliability_score,
				reliability_weight = EXCLUDED.reliability_weight
			`,
			clientId,
			lookbackIndex,
			independentWeight,
			weight,
		))
	})
}

// Records a completed reliability check of each provider: its witness
// score, the hour, passing at full weight, as the score pass writes it for a
// provider steadily connected over the hour. Serving needs one once any
// provider has one (providerReliabilityUncheckedSql). The hour alone ranks
// the provider as no score did, at full weight.
func egressTestChecked(ctx context.Context, providers ...*egressTestProvider) {
	for _, provider := range providers {
		egressTestReliability(ctx, provider.clientId, providerReliabilityWitnessLookbackIndex, 1, 1)
	}
}

// Runs the rollup, the client-score export and the count pass, in the order
// the taskworker runs them.
func egressTestPasses(ctx context.Context, t testing.TB) {
	t.Helper()
	now := server.NowUtc()
	UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
	connect.AssertEqual(t, UpdateClientScores(ctx, time.Hour, 1), nil)
	connect.AssertEqual(t, UpdateClientLocations(ctx, time.Hour), nil)
}

// The non-forced (or forced) sample of one mode for a location, as
// FindProviders2 reads it.
func egressTestCachedScores(ctx context.Context, t testing.TB, location *Location, rankMode RankMode, forceMinimum bool) map[server.Id]*ClientScore {
	t.Helper()
	clientScores, err := loadClientScores(
		forceMinimum,
		rankMode,
		ctx,
		map[server.Id]bool{location.LocationId: true},
		map[server.Id]bool{},
		server.Id{},
		1000,
		[]ipFamilyFacet{ipFamilyFacetDualstack, ipFamilyFacetV4Only},
	)
	connect.AssertEqual(t, err, nil)
	return clientScores
}

// Asks FindProviders2 for exactly `count` providers at the location, as a
// caller in callerNetworkId.
func egressTestFind(
	ctx context.Context,
	t testing.TB,
	specs []*ProviderSpec,
	rankMode RankMode,
	count int,
	forceMinimum bool,
	callerNetworkId server.Id,
) []*FindProvidersProvider {
	t.Helper()
	clientSession := testingCreateProviderSearchSession(
		ctx,
		session.NewByJwt(callerNetworkId, server.NewId(), "egress-test", false, false),
	)
	result, err := FindProviders2(&FindProviders2Args{
		Specs:        specs,
		Count:        count,
		ForceCount:   true,
		RankMode:     rankMode,
		ForceMinimum: forceMinimum,
	}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Providers
}

// The one spec that asks for the location.
func egressTestLocationSpec(location *Location) []*ProviderSpec {
	return []*ProviderSpec{{LocationId: &location.LocationId}}
}

// The answer's client ids, in its order.
func egressTestIds(providers []*FindProvidersProvider) []server.Id {
	clientIds := []server.Id{}
	for _, provider := range providers {
		clientIds = append(clientIds, provider.ClientId)
	}
	return clientIds
}

// The provider count published for the location.
func egressTestLocationCount(ctx context.Context, t testing.TB, location *Location) int {
	t.Helper()
	clientLocations, err := loadClientLocations(ctx, map[server.Id]bool{location.LocationId: true})
	connect.AssertEqual(t, err, nil)
	if clientLocation, ok := clientLocations[location.LocationId]; ok {
		return clientLocation.ClientCount
	}
	return 0
}

// The rollup writes the three columns per provider from its latest health run
// and location probe: the weighted failures, the 90 % verdict and the newer of
// the two runs, and without a usable run an index of 0 and no verdict. The
// net-type score, the foreign flag included, enters none of it.
func TestEgressIndexRollupWritesTheColumns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		now := server.NowUtc()

		probed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		failing := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		unprobed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		foreign := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, NetTypeForeign: 1})
		stale := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		short := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)

		probedAt := now.Add(-time.Hour)
		observedAt := now.Add(-30 * time.Minute)
		SetProviderEgressHealth(ctx, &ProviderEgressHealth{
			ClientId:   probed.clientId,
			MeasuredAt: probedAt,
			OKCount:    57,
			Total:      60,
			ClassResults: map[string]ProviderEgressHealthClassResult{
				"dns":          {OK: 10, Total: 10},
				"connectivity": {OK: 9, Total: 10},
				"cdn":          {OK: 8, Total: 10},
				"site":         {OK: 30, Total: 30},
			},
			// stored and never read: reputation is not part of the index
			ReputationOK:    0,
			ReputationTotal: 4,
		})
		egressTestHealth(ctx, probed.clientId, probedAt, 60, 3)
		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:    probed.clientId,
			LocationId:  city.LocationId,
			CountryCode: "us",
			ObservedAt:  observedAt,
		})
		egressTestHealth(ctx, failing.clientId, now, 60, 12)
		staleAt := now.Add(-ProviderEgressLocationMaxAge - time.Hour)
		egressTestHealth(ctx, stale.clientId, staleAt, 60, 0)
		egressTestHealth(ctx, short.clientId, now, 40, 0)

		UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		// the three columns of each rollup row
		type rollupRow struct {
			egressIndex        *int
			egressQuality      *bool
			egressEvidenceTime *time.Time
		}
		clientIdRows := map[server.Id]rollupRow{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT client_id, egress_index, egress_quality, egress_evidence_time
				FROM network_client_location_reliability
				`,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var row rollupRow
					server.Raise(result.Scan(&clientId, &row.egressIndex, &row.egressQuality, &row.egressEvidenceTime))
					clientIdRows[clientId] = row
				}
			})
		})

		check := func(name string, provider *egressTestProvider, index int, quality *bool, evidenceTime *time.Time) {
			row, ok := clientIdRows[provider.clientId]
			if !ok {
				t.Fatalf("%s: no rollup row", name)
			}
			if row.egressIndex == nil || *row.egressIndex != index {
				t.Errorf("%s: egress_index %v, want %d", name, row.egressIndex, index)
			}
			switch {
			case quality == nil && row.egressQuality != nil:
				t.Errorf("%s: egress_quality %t, want NULL", name, *row.egressQuality)
			case quality != nil && (row.egressQuality == nil || *row.egressQuality != *quality):
				t.Errorf("%s: egress_quality %v, want %t", name, row.egressQuality, *quality)
			}
			switch {
			case evidenceTime == nil && row.egressEvidenceTime != nil:
				t.Errorf("%s: egress_evidence_time %s, want NULL", name, row.egressEvidenceTime)
			case evidenceTime != nil && (row.egressEvidenceTime == nil || row.egressEvidenceTime.UnixMilli() != evidenceTime.UnixMilli()):
				t.Errorf("%s: egress_evidence_time %v, want %s", name, row.egressEvidenceTime, evidenceTime)
			}
		}
		passes := true
		// one connectivity and two cdn loads failed; the evidence time is the
		// location probe, the newer run
		check("probed", probed, 1, &passes, &observedAt)
		// twelve of sixty failed: capped at six, and over the one-in-ten line
		check("failing", failing, 2, &passes, &now)
		check("unprobed", unprobed, 0, nil, nil)
		check("unprobed and foreign", foreign, 0, nil, nil)
		// past EvidenceMaxAge: no evidence, but the run's time is kept so a
		// reader can tell stale evidence from none
		check("stale", stale, 0, nil, &staleAt)
		// fewer than MinScoredLoads loads: no evidence
		check("short", short, 0, &passes, &now)
	})
}

// A row the new rollup has not written ranks exactly as before: its net-type
// score is each mode's base, the minimum reads the whole score, and the flag
// gates both buckets on the 24 hour health run. Its indexed twin ranks on the
// index.
func TestEgressIndexNullRowsRemainOnlineWithoutEvidence(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		// 30 ms: no quality latency adjustment, two points of speed's
		performance := egressTestPerformance{latencyMs: 30, bytesPerSecond: 100 * 1024 * 1024}
		old := egressTestConnect(ctx, t, city, performance, nil, nil)
		indexed := egressTestConnect(ctx, t, city, performance, nil, nil)
		egressTestProbed(ctx, indexed, city, 0, "us")
		egressTestPasses(ctx, t)

		// the row as a binary without the index left it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE network_client_location_reliability
				SET
					egress_index = NULL,
					egress_quality = NULL,
					egress_evidence_time = NULL,
					max_net_type_score = 1,
					max_net_type_score_speed = 1
				WHERE client_id = $1
				`,
				old.clientId,
			))
		})
		connect.AssertEqual(t, UpdateClientScores(ctx, time.Hour, 1), nil)

		// today's formula on the old fields: 20 per net-type point, plus the
		// adjustment, the weight scaled on the whole score
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			clientScores := egressTestCachedScores(ctx, t, city, rankMode, false)
			oldScore, ok := clientScores[old.clientId]
			if !ok {
				t.Fatalf("%s: the old row is not in the pool", rankMode)
			}
			wantScore := map[RankMode]int{RankModeQuality: 20, RankModeSpeed: 22}[rankMode]
			connect.AssertEqual(t, oldScore.Scores[rankMode], wantScore)
			connect.AssertEqual(t, oldScore.Tiers[rankMode], 1)
			connect.AssertEqual(t, oldScore.PassesMinimums[rankMode], false)
			connect.AssertEqual(t, oldScore.Online, true)

			// the twin: the index is the quality base, zero the speed base
			indexedScore := clientScores[indexed.clientId]
			wantIndexedScore := map[RankMode]int{RankModeQuality: 0, RankModeSpeed: 2}[rankMode]
			connect.AssertEqual(t, indexedScore.Scores[rankMode], wantIndexedScore)
			connect.AssertEqual(t, indexedScore.Tiers[rankMode], 0)
		}

		// under the flag the old row keeps the old rule: never measured within
		// 24 hours, it is out of both buckets; the indexed twin is not touched
		testing_enableProviderEgressTest(t)
		connect.AssertEqual(t, UpdateClientScores(ctx, time.Hour, 1), nil)
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			clientScores := egressTestCachedScores(ctx, t, city, rankMode, false)
			if score, ok := clientScores[old.clientId]; !ok || !score.Online || score.PassesMinimums[rankMode] {
				t.Errorf("%s: legacy unmeasured row did not remain online-only", rankMode)
			}
			if _, ok := clientScores[indexed.clientId]; !ok {
				t.Errorf("%s: the indexed twin was taken out by the flag", rankMode)
			}
		}
	})
}

// The tier formulas of each mode: quality 20 per index point plus the
// adjustment, speed the adjustment alone, and the index orders quality without
// deciding its membership.
func TestEgressIndexTierFormulas(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		performance := egressTestPerformance{latencyMs: 30, bytesPerSecond: 100 * 1024 * 1024}
		failureCountProviders := map[int]*egressTestProvider{}
		for _, failed := range []int{0, 1, 2, 6} {
			provider := egressTestConnect(ctx, t, city, performance, nil, nil)
			egressTestProbed(ctx, provider, city, failed, "us")
			failureCountProviders[failed] = provider
		}
		slow := egressTestConnect(ctx, t, city, egressTestSlow, nil, nil)
		egressTestProbed(ctx, slow, city, 1, "us")
		egressTestPasses(ctx, t)

		qualityClientScores := egressTestCachedScores(ctx, t, city, RankModeQuality, false)
		speedClientScores := egressTestCachedScores(ctx, t, city, RankModeSpeed, false)
		for failed, want := range map[int]struct {
			qualityScore int
			qualityTier  int
		}{
			0: {qualityScore: 0, qualityTier: 0},
			1: {qualityScore: 20, qualityTier: 1},
			// two failed loads put the score at the minimum's bar, and the
			// provider is still in quality: the index orders, the 90 % rule
			// admits
			2: {qualityScore: 20, qualityTier: 1},
			// six of sixty is the one-in-ten line exactly, capped at six
			6: {qualityScore: 20, qualityTier: 1},
		} {
			clientId := failureCountProviders[failed].clientId
			score, ok := qualityClientScores[clientId]
			if !ok {
				t.Fatalf("%d failed: not in quality", failed)
			}
			connect.AssertEqual(t, score.Scores[RankModeQuality], want.qualityScore)
			connect.AssertEqual(t, score.Tiers[RankModeQuality], want.qualityTier)
			// speed's base is zero: 30 ms is two points past its threshold
			connect.AssertEqual(t, speedClientScores[clientId].Scores[RankModeSpeed], 2)
			connect.AssertEqual(t, speedClientScores[clientId].Tiers[RankModeSpeed], 0)
		}
		// 60 ms: one point of quality latency on top of one failed load, and
		// past speed's cutoff, which is the top tier
		connect.AssertEqual(t, qualityClientScores[slow.clientId].Scores[RankModeQuality], 21)
		connect.AssertEqual(t, qualityClientScores[slow.clientId].Tiers[RankModeQuality], 1)
		connect.AssertEqual(t, speedClientScores[slow.clientId].Tiers[RankModeSpeed], ClientScoreCutoffTier)
	})
}

// ARIN non-quality excludes native and forced Quality, but not a live provider
// named by client id. Eligible native Speed still supplies lower-priority
// Quality discovery fallback, while the common risk gate excludes a provider
// from every selection path.
func TestFindProviders2ArinNonQualityIsSpeedOnly(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		healthy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, healthy, city, 0, "us")
		nonQuality := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, ArinNonQuality: true})
		// 53/60 exceeds the inclusive 0.8 URL-success threshold. The ARIN
		// exception, not URL health, excludes this provider from native Quality.
		egressTestProbed(ctx, nonQuality, city, 7, "us")
		risky := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, ArinNonQuality: true, ArinRisk: true})
		egressTestProbed(ctx, risky, city, 0, "us")
		egressTestPasses(ctx, t)

		qualityClientScores := egressTestCachedScores(ctx, t, city, RankModeQuality, false)
		connect.AssertEqual(t, qualityClientScores[healthy.clientId].PassesMinimums[RankModeQuality], true)
		if score := qualityClientScores[nonQuality.clientId]; score == nil || !score.Online || score.PassesMinimums[RankModeQuality] {
			t.Fatal("ARIN non-quality must remain Online without native Quality membership")
		}
		speedClientScores := egressTestCachedScores(ctx, t, city, RankModeSpeed, false)
		connect.AssertEqual(t, speedClientScores[nonQuality.clientId].PassesMinimums[RankModeSpeed], true)
		connect.AssertEqual(t, speedClientScores[nonQuality.clientId].PassesMinimums[RankModeQuality], false)

		// Speed keeps both eligible providers native, with no risky answer.
		clientIdSpeedTiers := map[server.Id]int{}
		speedProviders := egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeSpeed, 10, false, server.NewId())
		if len(speedProviders) != 2 {
			t.Fatal("Speed must return exactly the two risk-free native providers")
		}
		for _, provider := range speedProviders {
			clientIdSpeedTiers[provider.ClientId] = provider.Tier
		}
		for _, clientId := range []server.Id{healthy.clientId, nonQuality.clientId} {
			if tier, ok := clientIdSpeedTiers[clientId]; !ok || tier != 0 {
				t.Fatal("Speed lost an eligible native provider or changed its tier")
			}
		}

		// Quality discovery exhausts native Quality before borrowing Speed;
		// the common risk exclusion survives that lower-tier selection.
		providers := egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeQuality, 10, false, server.NewId())
		if !slices.Equal(egressTestIds(providers), []server.Id{healthy.clientId, nonQuality.clientId}) {
			t.Fatal("Quality discovery must return native Quality before eligible Speed fallback")
		}
		connect.AssertEqual(t, providers[0].Tier, 0)
		connect.AssertEqual(t, providers[1].Tier, egressTestBackfillOffset())

		// Forced minimum retains the requested Quality policy. A named provider
		// needs a live connection but not ARIN quality. Neither path can use
		// the lower bucket to bypass common risk.
		named := []*ProviderSpec{{ClientId: &healthy.clientId}, {ClientId: &nonQuality.clientId}, {ClientId: &risky.clientId}}
		for _, request := range []struct {
			specs        []*ProviderSpec
			forceMinimum bool
			want         []server.Id
		}{
			{egressTestLocationSpec(city), true, []server.Id{healthy.clientId}},
			{named, false, []server.Id{healthy.clientId, nonQuality.clientId}},
			{named, true, []server.Id{healthy.clientId, nonQuality.clientId}},
		} {
			providers := egressTestFind(ctx, t, request.specs, RankModeQuality, 10, request.forceMinimum, server.NewId())
			if !slices.Equal(egressTestIds(providers), request.want) || providers[0].Tier != 0 {
				t.Fatal("explicit Quality admitted risky access, or forced Quality admitted non-quality access")
			}
		}
	})
}

// ARIN risk and legacy TLS quarantine are hard
// exclusions: absent in both modes, with force_minimum, when named by client
// id, as a network-only provider of the caller's own network, from the
// online bucket and from the counts. Clearing risk restores that provider;
// a clean aggregate cannot clear an unidentified legacy TLS finding, which
// only clean URL rechecks once the provider is back clear. Exact-URL
// recovery is covered separately by TestFp2UrlSecurityRecoveryIsExactOrderedAndIdempotent.
func TestFindProviders2HardExclusionsHoldEverywhere(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		healthy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, healthy, city, 0, "us")
		blackholed := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, ArinRisk: true})
		egressTestProbed(ctx, blackholed, city, 0, "us")
		egressTestBlackhole(ctx, blackholed.clientId)
		intercepted := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, intercepted, city, 0, "us")
		SetProviderEgressHealth(ctx, &ProviderEgressHealth{
			ClientId:                 intercepted.clientId,
			MeasuredAt:               server.NowUtc(),
			OKCount:                  60,
			Total:                    60,
			ClassResults:             map[string]ProviderEgressHealthClassResult{"site": {OK: 60, Total: 60}},
			TLSAuthenticationFailure: true,
		})
		networkOnly := egressTestConnect(ctx, t, city, egressTestFast, map[ProvideMode][]byte{
			ProvideModeNetwork: []byte("network-secret"),
		}, &ConnectionLocationScores{ArinQualityVerified: true, ArinRisk: true})
		egressTestProbed(ctx, networkOnly, city, 0, "us")
		egressTestBlackhole(ctx, networkOnly.clientId)
		// unprobed with client samples: online, but for the verdict
		onlineBlackholed := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, ArinRisk: true})
		egressTestBlackhole(ctx, onlineBlackholed.clientId)
		egressTestPasses(ctx, t)

		excludedClientIds := []server.Id{blackholed.clientId, intercepted.clientId, networkOnly.clientId, onlineBlackholed.clientId}
		assertAbsent := func(where string, providers []*FindProvidersProvider) {
			t.Helper()
			for _, clientId := range egressTestIds(providers) {
				if slices.Contains(excludedClientIds, clientId) {
					t.Errorf("%s: hard-excluded provider %s answered", where, clientId)
				}
			}
		}
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, forceMinimum := range []bool{false, true} {
				where := fmt.Sprintf("%s force_minimum=%t", rankMode, forceMinimum)
				providers := egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, forceMinimum, server.NewId())
				assertAbsent(where, providers)
				connect.AssertEqual(t, egressTestIds(providers), []server.Id{healthy.clientId})
				// the network-only provider's own network does not see it either
				assertAbsent(where+" own network", egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, forceMinimum, networkOnly.networkId))
			}
		}
		// named by client id, which no minimum reaches
		for _, clientId := range excludedClientIds {
			providers := egressTestFind(ctx, t, []*ProviderSpec{{ClientId: &clientId}}, RankModeQuality, 1, false, server.NewId())
			assertAbsent("client id", providers)
		}
		namedProviders := egressTestFind(ctx, t, []*ProviderSpec{{ClientId: &healthy.clientId}}, RankModeQuality, 1, false, server.NewId())
		connect.AssertEqual(t, egressTestIds(namedProviders), []server.Id{healthy.clientId})
		// the counts: the network-only provider is never counted publicly
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 1)

		// Risk clears; the clean aggregate cannot authenticate the legacy target.
		for _, clientId := range []server.Id{blackholed.clientId, networkOnly.clientId, onlineBlackholed.clientId} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_location SET arin_risk=false WHERE client_id=$1`, clientId))
			})
		}
		egressTestHealth(ctx, intercepted.clientId, server.NowUtc().Add(time.Second), 60, 0)
		egressTestPasses(ctx, t)

		returnedClientIds := egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeQuality, 10, false, server.NewId()))
		for _, clientId := range []server.Id{healthy.clientId, blackholed.clientId, onlineBlackholed.clientId} {
			if !slices.Contains(returnedClientIds, clientId) {
				t.Errorf("provider %s did not come back once its verdict cleared", clientId)
			}
		}
		if slices.Contains(returnedClientIds, intercepted.clientId) {
			t.Fatal("clean aggregate restored a provider with legacy TLS quarantine")
		}
		connect.AssertEqual(t, len(egressTestFind(ctx, t, []*ProviderSpec{{ClientId: &intercepted.clientId}}, RankModeQuality, 1, false, server.NewId())), 0)
		ownNetworkClientIds := egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeQuality, 10, false, networkOnly.networkId))
		if !slices.Contains(ownNetworkClientIds, networkOnly.clientId) {
			t.Error("the network-only provider did not come back to its own network")
		}
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 3)
	})
}

// A fresh probe observing the exit outside the published country is a gate on
// every bucket and the counts, as a minimum: force_minimum and a client id
// still reach the provider, and no backfill borrows it.
func TestFindProviders2ObservationDoesNotAddCountryGate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		healthy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, healthy, city, 0, "us")
		// published in the us by its connection, observed exiting in gb
		mislocated := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, mislocated, city, 0, "gb")
		egressTestPasses(ctx, t)

		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			providers := egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, false, server.NewId())
			connect.AssertEqual(t, len(providers), 2)
			connect.AssertEqual(t, slices.Contains(egressTestIds(providers), mislocated.clientId), true)

			forcedClientIds := egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, true, server.NewId()))
			if !slices.Contains(forcedClientIds, mislocated.clientId) {
				t.Errorf("%s: force_minimum did not re-admit the country-gated provider", rankMode)
			}
		}
		namedProviders := egressTestFind(ctx, t, []*ProviderSpec{{ClientId: &mislocated.clientId}}, RankModeQuality, 1, false, server.NewId())
		connect.AssertEqual(t, egressTestIds(namedProviders), []server.Id{mislocated.clientId})
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 2)
	})
}

// An unprobed provider is in the online bucket whatever the flag says, never
// in quality or speed's natives, borrowed last at twice the offset, and always
// counted.
func TestFindProviders2UnprobedIsOnlineWhateverTheFlag(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		healthy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, healthy, city, 0, "us")
		unprobed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		offset := DefaultEgressIndexSettings().BackfillTierOffset

		for _, flag := range []bool{false, true} {
			config := fmt.Sprintf("enable_egress_test: %t\n", flag)
			pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(config))
			egressTestPasses(ctx, t)

			for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
				score, ok := egressTestCachedScores(ctx, t, city, rankMode, false)[unprobed.clientId]
				if !ok {
					t.Fatalf("flag %t %s: the online provider is not in the sample", flag, rankMode)
				}
				connect.AssertEqual(t, score.Online, true)
				connect.AssertEqual(t, score.PassesMinimums[rankMode], false)

				providers := egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, false, server.NewId())
				connect.AssertEqual(t, egressTestIds(providers), []server.Id{healthy.clientId, unprobed.clientId})
				connect.AssertEqual(t, providers[1].Tier, 2*offset)
			}
			connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 2)
			pop()
		}
	})
}

// The counts are the set past the exclusions and the gate: probed healthy,
// probed over the line, and unprobed, but not the dark, the intercepted or the
// mislocated.
func TestEgressCountsAreTheGatePassingSet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		healthy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, healthy, city, 0, "us")
		overLine := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, overLine, city, 12, "us")
		egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil)
		blackholed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, blackholed, city, 0, "us")
		egressTestBlackhole(ctx, blackholed.clientId)
		intercepted := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		SetProviderEgressHealth(ctx, &ProviderEgressHealth{
			ClientId:                 intercepted.clientId,
			MeasuredAt:               server.NowUtc(),
			OKCount:                  60,
			Total:                    60,
			TLSAuthenticationFailure: true,
		})
		mislocated := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, mislocated, city, 0, "gb")
		egressTestPasses(ctx, t)

		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 6)
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, &Location{LocationId: city.CountryLocationId}), 6)

		// and the same set as the dashboard's reasons see it
		counts := CountProviderEgress(ctx)
		connect.AssertEqual(t, counts.ReasonCounts[ProviderExcludedBlackhole], int64(0))
		connect.AssertEqual(t, counts.ReasonCounts[ProviderExcludedTls], int64(1))
		connect.AssertEqual(t, counts.ReasonCounts[ProviderExcludedCountry], int64(0))
		connect.AssertEqual(t, counts.ReasonCounts[ProviderExcludedHealth], int64(0))
		connect.AssertEqual(t, counts.ReasonCounts[ProviderExcludedUnprobed], int64(2))
		connect.AssertEqual(t, counts.BucketIndexCounts[RankModeQuality]["0"], int64(3))
		connect.AssertEqual(t, counts.BucketIndexCounts[RankModeSpeed]["0"]+counts.BucketIndexCounts[RankModeSpeed]["2"], int64(4))
		connect.AssertEqual(t, counts.BucketIndexCounts[ProviderEgressBucketOnline]["0"], int64(5))
	})
}

// Common-gate passes stay online without probe or client performance evidence.
// Reliability floors still apply, and so does the completed check serving
// needs; missing speed and latency cannot exclude an otherwise eligible
// provider or prevent online fallback.
func TestOnlineBucketMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		// the hour's floor is 0.95 in normal conditions
		reliable := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestReliability(ctx, reliable.clientId, 1, 0.99, 1)
		unreliable := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestReliability(ctx, unreliable.clientId, 1, 0.5, 1)
		// no reliability row: no completed check, while the others have one
		unscored := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		// no client sample of either kind: both penalties, 80 capped at
		// MaxClientScore, against a maximum of 40
		unsampled := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil)
		// a latency sample alone: the missing throughput test's 40 reaches the
		// maximum by itself
		halfSampled := egressTestConnect(ctx, t, city, egressTestPerformance{latencyMs: 10, bytesPerSecond: -1}, nil, nil)
		// past speed's latency cutoff: 0 in speed, which passes the maximum as
		// it passes the speed bucket's minimum
		slow := egressTestConnect(ctx, t, city, egressTestSlow, nil, nil)
		probed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, probed, city, 0, "us")
		stale := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestHealth(ctx, stale.clientId, server.NowUtc().Add(-ProviderEgressLocationMaxAge-time.Hour), 60, 0)
		mislocated := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:    mislocated.clientId,
			LocationId:  city.LocationId,
			CountryCode: "gb",
			ObservedAt:  server.NowUtc(),
		})
		egressTestChecked(ctx, unsampled, halfSampled, slow, probed, stale, mislocated)
		egressTestPasses(ctx, t)

		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			clientScores := egressTestCachedScores(ctx, t, city, rankMode, false)
			online := func(provider *egressTestProvider) bool {
				score, ok := clientScores[provider.clientId]
				return ok && score.Online
			}
			connect.AssertEqual(t, online(reliable), true)
			connect.AssertEqual(t, online(unreliable), false)
			connect.AssertEqual(t, online(unscored), false)
			connect.AssertEqual(t, online(unsampled), true)
			connect.AssertEqual(t, online(halfSampled), true)
			connect.AssertEqual(t, online(slow), true)
			// fresh evidence: native, not online
			connect.AssertEqual(t, online(probed), true)
			connect.AssertEqual(t, clientScores[probed.clientId].PassesMinimums[rankMode], true)
			// stale evidence is none
			connect.AssertEqual(t, online(stale), true)
			connect.AssertEqual(t, online(mislocated), true)
			// under a minimum it is in no non-forced sample at all
			for name, provider := range map[string]*egressTestProvider{
				"under the reliability floor":           unreliable,
				"without a completed reliability check": unscored,
			} {
				if _, ok := clientScores[provider.clientId]; ok {
					t.Errorf("%s: a provider %s is in the sample", rankMode, name)
				}
			}
		}

		// and in no answer, however short the location's buckets are
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			answeredClientIds := egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 20, false, server.NewId()))
			for _, provider := range []*egressTestProvider{unreliable, unscored} {
				if slices.Contains(answeredClientIds, provider.clientId) {
					t.Errorf("%s: a provider outside the online minimums answered a short bucket", rankMode)
				}
			}
			for _, provider := range []*egressTestProvider{reliable, slow, stale, probed, unsampled, halfSampled, mislocated} {
				if !slices.Contains(answeredClientIds, provider.clientId) {
					t.Errorf("%s: a provider within the minimums is missing from a short answer", rankMode)
				}
			}
		}
	})
}

// The online bucket is supply: a location of online providers alone is
// counted and listed.
func TestOnlineBucketCountsAsSupply(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		for range 3 {
			egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		}
		egressTestPasses(ctx, t)

		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 3)
		stables, err := loadLocationStables(ctx, []server.Id{city.LocationId}, false, RankModeQuality, server.Id{})
		connect.AssertEqual(t, err, nil)
		if _, listed := stables[city.LocationId]; !listed {
			t.Fatal("a location answered only by the online bucket is not listed")
		}
	})
}

// The online bucket's order: reliability weight, highest first, then the
// speed-mode performance adjustment. Every online provider carries the same
// tier, twice the offset, so the client keeps this order rather than inverting
// it by a mode's tier.
func TestOnlineBucketOrdering(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		mostReliable := egressTestConnect(ctx, t, city, egressTestSlow, nil, nil)
		egressTestReliability(ctx, mostReliable.clientId, 1, 0.99, 3)
		fast := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestReliability(ctx, fast.clientId, 1, 0.99, 2)
		slower := egressTestConnect(ctx, t, city, egressTestSpeedTierOne, nil, nil)
		egressTestReliability(ctx, slower.clientId, 1, 0.99, 2)
		leastReliable := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestReliability(ctx, leastReliable.clientId, 1, 0.99, 1)
		egressTestPasses(ctx, t)

		offset := DefaultEgressIndexSettings().BackfillTierOffset
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			providers := egressTestFind(ctx, t, egressTestLocationSpec(city), rankMode, 10, false, server.NewId())
			connect.AssertEqual(t, egressTestIds(providers), []server.Id{
				mostReliable.clientId,
				fast.clientId,
				slower.clientId,
				leastReliable.clientId,
			})
			for _, provider := range providers {
				connect.AssertEqual(t, provider.Tier, 2*offset)
			}
		}
	})
}
