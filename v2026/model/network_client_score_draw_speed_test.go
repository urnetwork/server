package model

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Twenty native providers, the first slowCount of them at a quarter of what
// their round trip allows and the others fast.
func testingDrawDownloads(slowCount int) (clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload) {
	clientIds = testingFullTestIds(20)
	clientIdDownloads = map[server.Id][]providerDownload{}
	for i, clientId := range clientIds {
		clientIdDownloads[clientId] = testingDownloads(2_000_000)
		if i < slowCount {
			clientIdDownloads[clientId] = testingDownloads(357_142)
		}
	}
	return
}

// The share follows a provider's speed, a half without a figure. Nobody has a
// share while the measuring says more of itself than of the providers: a fleet
// of probers that fails, has stopped or is slow must not hand the draws of most
// providers to the few it still measures.
func TestClientScoreDrawScales(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		slowCount int
		// leaves the tests and their downloads as the case has them
		change func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time)
		off    bool
		// how many of the providers have which share; nil for no shares at all
		want map[float64]int
	}{
		{name: "all fast", want: map[float64]int{}},
		{name: "one slow", slowCount: 1, want: map[float64]int{0.25: 1}},
		{name: "switched off", slowCount: 1, off: true},
		{name: "two new ones without a figure", slowCount: 1, change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[18:] {
				delete(clientIdDownloads, clientId)
				delete(clientIdTestTimes, clientId)
			}
		}, want: map[float64]int{0.25: 1, 0.5: 2}},
		// a new fleet has tested only a part of them again
		{name: "three without a test", slowCount: 1, change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[17:] {
				delete(clientIdDownloads, clientId)
				delete(clientIdTestTimes, clientId)
			}
		}},
		{name: "most tests brought no download", change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[:15] {
				delete(clientIdDownloads, clientId)
			}
		}},
		{name: "three tests brought no download", change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[:3] {
				delete(clientIdDownloads, clientId)
			}
		}},
		{name: "downloads without a round trip", change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[:3] {
				clientIdDownloads[clientId][0].RoundTripMillis = 0
				clientIdDownloads[clientId][0].BytesPerSecond = 100_000
			}
		}},
		{name: "one failed round", change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds {
				clientIdDownloads[clientId] = append(testingDownloads(0), clientIdDownloads[clientId]...)
			}
		}, want: map[float64]int{}},
		{name: "most carried nothing in every round", change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds[:15] {
				clientIdDownloads[clientId] = testingDownloads(0, 0, 0)
			}
		}},
		{name: "a quarter slow", slowCount: 5, want: map[float64]int{0.25: 5}},
		{name: "over a quarter slow", slowCount: 6},
		{name: "all slow", slowCount: 20},
		// nobody was tested within the age of a figure
		{name: "the tests have stopped", slowCount: 1, change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds {
				clientIdTestTimes[clientId] = now.Add(-providerDownloadMaxAge - time.Second)
			}
		}},
		{name: "a later method", slowCount: 1, change: func(clientIds []server.Id, clientIdDownloads map[server.Id][]providerDownload, clientIdTestTimes map[server.Id]time.Time) {
			for _, clientId := range clientIds {
				clientIdDownloads[clientId][0].Method = 2
			}
		}},
	} {
		clientIds, clientIdDownloads := testingDrawDownloads(test.slowCount)
		clientIdTestTimes := map[server.Id]time.Time{}
		for _, clientId := range clientIds {
			clientIdTestTimes[clientId] = now
		}
		if test.change != nil {
			test.change(clientIds, clientIdDownloads, clientIdTestTimes)
		}
		settings := DefaultEgressIndexSettings()
		settings.DrawByDownloadSpeed = !test.off
		drawScales := newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, clientIds, settings).drawScales(clientIds, settings)
		if (drawScales == nil) != (test.want == nil) {
			t.Errorf("%s: shares %v, want %v", test.name, drawScales, test.want)
			continue
		}
		got := map[float64]int{}
		for _, scale := range drawScales {
			got[math.Round(scale*1000)/1000] += 1
		}
		if test.want != nil {
			connect.AssertEqual(t, got, test.want)
		}
	}

	// a failed read, and an offer without a native provider
	settings := DefaultEgressIndexSettings()
	var failed *clientScoreDownloads
	connect.AssertEqual(t, failed.drawScales(testingFullTestIds(1), settings) == nil, true)
	connect.AssertEqual(t, (&clientScoreDownloads{judged: true, method: 1}).drawScales(nil, settings) == nil, true)
}

// The share is in the weights of Quality and Speed and in nothing else of a
// score: not in its membership, its tiers or what orders the Online fallback.
func TestRankClientScoreTakesTheShareInItsDrawnWeightsAlone(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	clientId := server.NewId()
	rank := func(drawScales map[server.Id]float64) *ClientScore {
		clientScore := &ClientScore{ClientId: clientId, LookbackClientScores: map[int]*ClientScore{}}
		for lookbackIndex := range providerReliabilityMinimums() {
			lookbackClientScore := &ClientScore{ClientId: clientId, LookbackIndex: lookbackIndex, ReliabilityWeight: 0.8, IndependentReliabilityWeight: 1, HasLatencyTest: true, HasSpeedTest: true, Scores: map[string]int{}, Tiers: map[string]int{}}
			bases, minimumBases := clientScoreRankModeBases(0, 0, nil)
			setClientScoreRanks(lookbackClientScore, bases, minimumBases, 10, 100*1024*1024, true, true)
			clientScore.LookbackClientScores[lookbackIndex] = lookbackClientScore
		}
		rankClientScoreWithCounts(clientScore, providerEgressDecision{quality: true, speed: true, online: true},
			ProviderEgressHealthCounts{}, false, providerCountFilter{drawScales: drawScales}, settings, providerReliabilityMinimums())
		return clientScore
	}
	whole := rank(nil)
	connect.AssertEqual(t, rank(map[server.Id]float64{server.NewId(): 0.25}), whole)
	scaled := rank(map[server.Id]float64{clientId: 0.25})
	for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
		connect.AssertEqual(t, 0 < whole.ScaledWeights[rankMode], true)
		if share := scaled.ScaledWeights[rankMode] / whole.ScaledWeights[rankMode]; math.Abs(float64(share)-0.25) > 0.0001 {
			t.Errorf("%s: the weight has a share of %f, want 0.25", rankMode, share)
		}
	}
	scaled.ScaledWeights = whole.ScaledWeights
	connect.AssertEqual(t, scaled, whole)
}

// The metric has each list's weights before and after the shares, those of the
// classified copy for a provider that is native by it alone, and tells the
// countries apart by the length of their lists.
func TestSumClientScoreDrawWeights(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clientIds, clientIdDownloads := testingDrawDownloads(2)
	clientIdTestTimes := map[server.Id]time.Time{}
	for _, clientId := range clientIds {
		clientIdTestTimes[clientId] = now
	}
	settings := DefaultEgressIndexSettings()
	downloads := newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, clientIds, settings)
	drawScales := downloads.drawScales(clientIds, settings)
	native := func(clientId server.Id, weight float64) *ClientScore {
		if scale, ok := drawScales[clientId]; ok {
			weight *= scale
		}
		return &ClientScore{ClientId: clientId, PassesMinimums: map[string]bool{RankModeSpeed: true}, ScaledWeights: map[string]float32{RankModeSpeed: float32(weight)}}
	}
	small, large := server.NewId(), server.NewId()
	locationClientScores := map[server.Id]map[server.Id]*ClientScore{small: {}, large: {}}
	// one slow provider is all that the small country has
	locationClientScores[small][clientIds[0]] = native(clientIds[0], 1)
	for _, clientId := range clientIds[1:] {
		locationClientScores[large][clientId] = native(clientId, 1)
	}
	// the slow one of the large country is native by its classified copy
	classified := locationClientScores[large][clientIds[1]]
	locationClientScores[large][clientIds[1]] = &ClientScore{ClientId: clientIds[1], capabilityCopy: classified}
	locationClientScores[large][server.NewId()] = &ClientScore{NetworkOnly: true, PassesMinimums: map[string]bool{RankModeSpeed: true}, ScaledWeights: map[string]float32{RankModeSpeed: 9}}
	locationClientScores[large][server.NewId()] = &ClientScore{Online: true}

	countryCodes := map[server.Id]string{small: "aa", large: "bb"}
	weights := sumClientScoreDrawWeights(downloads, drawScales, locationClientScores, countryCodes)
	want := map[clientScoreDrawWeight]float64{
		{"under_10", RankModeSpeed, clientScoreDrawStageBefore, "under_half"}: 1,
		{"under_10", RankModeSpeed, clientScoreDrawStageAfter, "under_half"}:  0.25,
		{"10_to_99", RankModeSpeed, clientScoreDrawStageBefore, "under_half"}: 1,
		{"10_to_99", RankModeSpeed, clientScoreDrawStageAfter, "under_half"}:  0.25,
		{"10_to_99", RankModeSpeed, clientScoreDrawStageBefore, "full"}:       18,
		{"10_to_99", RankModeSpeed, clientScoreDrawStageAfter, "full"}:        18,
	}
	connect.AssertEqual(t, len(weights), len(want))
	for part, weight := range want {
		if math.Abs(weights[part]-weight) > 0.001 {
			t.Errorf("%+v: %f, want %f", part, weights[part], weight)
		}
	}
}

// The draw follows the measured speed with no config, and one value ends it.
func TestEgressIndexSettingsReadTheDrawBySpeed(t *testing.T) {
	connect.AssertEqual(t, DefaultEgressIndexSettings().DrawByDownloadSpeed, true)
	for config, want := range map[string]bool{
		"egress_index:\n  draw_by_download_speed: false\n": false,
		"egress_index:\n  draw_by_download_speed: true\n":  true,
		"egress_index:\n  country_reserve_providers: 0\n":  true,
	} {
		pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(config))
		connect.AssertEqual(t, egressIndexSettings().DrawByDownloadSpeed, want)
		pop()
	}
}

// Stores a full test of the provider an hour ago with a download at the speed.
func testingRecordFullTest(ctx context.Context, t testing.TB, clientId server.Id, bytesPerSecond ByteCount) {
	t.Helper()
	at := server.NowUtc().Add(-time.Hour)
	download := testingDownloads(bytesPerSecond)[0]
	download.At = at
	download.Host = "files.example"
	connect.AssertEqual(t, recordProviderDownload(ctx, clientId, download, testingProviderFullTestSettings()), nil)
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.ZAdd(ctx, providerFullTestTestedKey, redis.Z{Score: float64(at.Unix()), Member: clientId.String()}).Err())
	})
}

// An export publishes a slow provider with a share of its weight and leaves it
// in every list. The provider status ranks it by the same weight. A country's
// only passing provider is answered first however slow it is, before one that
// is lent from Online. A prober that turned slow, and the switch, give every
// weight back.
func TestUpdateClientScoresWeighsBySpeed(t *testing.T) {
	useSyntheticIpDb(t)

	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		large := egressTestCity(ctx, "Large City", "Large Region", "United States", "us")
		small := egressTestCity(ctx, "Small City", "Small Region", "Example Country", "zz")
		connectProvider := func(city *Location, failed int) *egressTestProvider {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, server.NowUtc(), 60, failed)
			for lookbackIndex := range ClientLookbacks {
				egressTestReliability(ctx, provider.clientId, lookbackIndex, 1, 0.5)
			}
			return provider
		}
		fast := []*egressTestProvider{}
		for range 10 {
			fast = append(fast, connectProvider(large, 0))
			testingRecordFullTest(ctx, t, fast[len(fast)-1].clientId, 2_000_000)
		}
		slow := connectProvider(large, 0)
		testingRecordFullTest(ctx, t, slow.clientId, 357_142)
		only := connectProvider(small, 0)
		testingRecordFullTest(ctx, t, only.clientId, 50_000)
		// under the bar of the URL checks, and fast
		online := connectProvider(small, 20)
		testingRecordFullTest(ctx, t, online.clientId, 2_000_000)

		shares := func(want float64) {
			t.Helper()
			for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
				scores := egressTestCachedScores(ctx, t, large, rankMode, false)
				connect.AssertEqual(t, len(scores), 11)
				connect.AssertEqual(t, scores[slow.clientId].PassesMinimums[rankMode], true)
				share := float64(scores[slow.clientId].ScaledWeights[rankMode] / scores[fast[0].clientId].ScaledWeights[rankMode])
				if math.Abs(share-want) > 0.001 {
					t.Errorf("%s: the slow provider has a share of %f, want %f", rankMode, share, want)
				}
				weightName := map[RankMode]string{RankModeQuality: ProviderStatusNumberWeightQuality, RankModeSpeed: ProviderStatusNumberWeightSpeed}[rankMode]
				for _, number := range GetClientProviderStatus(ctx, slow.networkId, slow.clientId).Ranking {
					if number.Name == weightName && number.Value != float64(scores[slow.clientId].ScaledWeights[rankMode]) {
						t.Errorf("%s: the status shows a weight of %f, the list has %f", rankMode, number.Value, scores[slow.clientId].ScaledWeights[rankMode])
					}
				}
				connect.AssertEqual(t, egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(small), rankMode, 2, false, server.NewId())),
					[]server.Id{only.clientId, online.clientId})
			}
		}
		egressTestPasses(ctx, t)
		shares(0.25)

		// every other test reads slow now
		for _, provider := range fast[:4] {
			testingRecordFullTest(ctx, t, provider.clientId, 50_000)
		}
		egressTestPasses(ctx, t)
		shares(1)
		for _, provider := range fast[:4] {
			testingRecordFullTest(ctx, t, provider.clientId, 2_000_000)
		}
		egressTestPasses(ctx, t)
		shares(0.25)

		egressTestIndexSetting(t, "draw_by_download_speed", false)
		egressTestPasses(ctx, t)
		shares(1)
	})
}

// A provider that is native by its classified copy alone, one without UDP and
// so without HTTP/3, keeps its class's lists and its share of the copy's weight.
func TestUpdateClientScoresWeighsAClassifiedCopyBySpeed(t *testing.T) {
	useSyntheticIpDb(t)

	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newCapabilityTestFixture(ctx, t, "Speed")
		weight := func(rankMode RankMode) float32 {
			t.Helper()
			scores, err := loadClientScores(false, rankMode, ctx, map[server.Id]bool{fixture.city.LocationId: true}, map[server.Id]bool{}, server.Id{}, 1000, []ipFamilyFacet{clientScoreCapabilityFacetIpv4Tcp})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(scores), 1)
			connect.AssertEqual(t, scores[fixture.d].PassesMinimums[rankMode], true)
			return scores[fixture.d].ScaledWeights[rankMode]
		}
		whole := map[RankMode]float32{RankModeQuality: weight(RankModeQuality), RankModeSpeed: weight(RankModeSpeed)}
		for _, clientId := range []server.Id{fixture.a, fixture.b, fixture.bFromDualstack, fixture.c} {
			testingRecordFullTest(ctx, t, clientId, 2_000_000)
		}
		testingRecordFullTest(ctx, t, fixture.d, 357_142)
		egressTestPasses(ctx, t)
		for rankMode, wholeWeight := range whole {
			if share := weight(rankMode) / wholeWeight; math.Abs(float64(share)-0.25) > 0.001 {
				t.Errorf("%s: the copy has a share of %f, want 0.25", rankMode, share)
			}
		}
	})
}
