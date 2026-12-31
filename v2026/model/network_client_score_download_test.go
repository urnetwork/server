package model

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A stored turn tells a provider's speed by what it downloaded, with the time
// the whole part takes at that speed and the round trip of the same turn, and by
// 0 when its path did not carry it. A turn whose download has no verdict tells
// nothing.
func TestProviderDownloadOfATurn(t *testing.T) {
	at := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name     string
		evidence egresshealth.UrlProbeDownloadEvidence
		// the speed test's connect
		connectMillis float64
		want          providerDownload
		ok            bool
	}{
		// the evidence's own figure may count a piece of it
		{"measured", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeMeasured, Host: "Files.example", ByteCount: 1024 * 1024, BodyMillis: 2000, BitsPerSecond: 8_000_000}, 0,
			providerDownload{BytesPerSecond: 524_288, Method: 1, PartMillis: 2000, RoundTripMillis: 210}, true},
		{"cut off", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeMeasured, Host: "files.example", ByteCount: 50_000, BodyMillis: 3000}, 0,
			providerDownload{BytesPerSecond: 16_666, Method: 1, PartMillis: 62_914, RoundTripMillis: 210}, true},
		{"a later method, the speed test's connect", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeMeasured, Host: "files.example", ByteCount: 1024 * 1024, BodyMillis: 2000, Method: 3}, 150.9,
			providerDownload{BytesPerSecond: 524_288, Method: 3, PartMillis: 2000, RoundTripMillis: 150}, true},
		{"not carried, a longer speed test's connect", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeFailed, Host: "files.example", ByteCount: 9000, BodyMillis: 10}, 400,
			providerDownload{Method: 1, RoundTripMillis: 210}, true},
		{"refused by its site", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeRefusedBySite, Host: "files.example"}, 0, providerDownload{}, false},
		{"not tested", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeNotTested, Host: "files.example"}, 0, providerDownload{}, false},
		{"no site", egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeFailed}, 0, providerDownload{}, false},
	} {
		health := &ProviderEgressHealth{MeasuredAt: at, OKCount: 1, Total: 1, UrlProbeEvidence: &egresshealth.UrlProbeEvidence{
			TcpMillis: 210.7,
			FullTest: &egresshealth.UrlProbeFullTestEvidence{
				Download:  test.evidence,
				SpeedTest: egresshealth.UrlProbeSpeedTestEvidence{ConnectMillis: test.connectMillis},
			},
		}}
		result, _ := providerFullTestResultOf(health)
		got, ok := providerDownloadOf(health, result)
		want := test.want
		if test.ok {
			want.At, want.Host = at, "files.example"
		}
		if ok != test.ok || got != want {
			t.Errorf("%s: %+v %t, want %+v %t", test.name, got, ok, want, test.ok)
		}
	}
}

// A provider keeps its last downloads, newest first and each from another
// site, for as long as they speak for it.
func TestProviderDownloadsKeptAndRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		// more providers than a page
		settings.PageCount = 2
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		figure := func(age time.Duration, host string, bytesPerSecond ByteCount) providerDownload {
			return providerDownload{At: now.Add(-age), Host: host, BytesPerSecond: bytesPerSecond, Method: 2, PartMillis: 1500, RoundTripMillis: 210}
		}
		record := func(clientId server.Id, age time.Duration, host string, bytesPerSecond ByteCount) {
			connect.AssertEqual(t, recordProviderDownload(ctx, clientId, figure(age, host, bytesPerSecond), settings), nil)
		}
		wantMalformedCount := 0
		readAll := func() (clientIdDownloads map[server.Id][]providerDownload) {
			server.Redis(ctx, func(r server.RedisClient) {
				var malformedCount int
				var err error
				clientIdDownloads, malformedCount, err = readProviderDownloads(ctx, r, now, providerDownloadMaxAge, settings)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, malformedCount, wantMalformedCount)
			})
			return
		}
		read := func(clientId server.Id) []providerDownload {
			return readAll()[clientId]
		}
		clientId := server.NewId()
		connect.AssertEqual(t, len(read(clientId)), 0)
		record(clientId, 25*time.Hour, "a.example", 100)
		record(clientId, 17*time.Hour, "b.example", 200)
		record(clientId, 9*time.Hour, "a.example", 300)
		connect.AssertEqual(t, read(clientId), []providerDownload{figure(9*time.Hour, "a.example", 300), figure(17*time.Hour, "b.example", 200)})
		record(clientId, 2*time.Hour, "c.example", 0)
		record(clientId, time.Hour, "d.example", 500)
		connect.AssertEqual(t, read(clientId), []providerDownload{
			figure(time.Hour, "d.example", 500), figure(2*time.Hour, "c.example", 0), figure(9*time.Hour, "a.example", 300),
		})

		old, forgotten := server.NewId(), server.NewId()
		record(old, providerDownloadMaxAge+time.Second, "a.example", 100)
		record(forgotten, settings.Retention+time.Second, "a.example", 100)
		for range 5 {
			record(server.NewId(), time.Hour, "a.example", 100)
		}
		connect.AssertEqual(t, len(read(old)), 0)
		server.Redis(ctx, func(r server.RedisClient) {
			connect.AssertEqual(t, r.HExists(ctx, providerFullTestDownloadsKey, old.String()).Val(), true)
			connect.AssertEqual(t, r.HExists(ctx, providerFullTestDownloadsKey, forgotten.String()).Val(), false)
		})
		connect.AssertEqual(t, len(readAll()), 6)

		// what cannot be read costs itself alone, and a later writer may add
		// fields
		server.Redis(ctx, func(r server.RedisClient) {
			good := r.HGet(ctx, providerFullTestDownloadsKey, clientId.String()).Val()
			server.Raise(r.HSet(ctx, providerFullTestDownloadsKey,
				clientId.String(), "x;"+good+" later;1 b.example 2 1 many 0",
				server.NewId().String(), "",
				"no id", good,
			).Err())
		})
		wantMalformedCount = 4
		connect.AssertEqual(t, len(read(clientId)), 3)
		connect.AssertEqual(t, len(readAll()), 6)
	})
}

// Downloads of 1 MB over a path with a round trip of 100 ms, by their speed.
func testingDownloads(bytesPerSecond ...ByteCount) (downloads []providerDownload) {
	for _, value := range bytesPerSecond {
		download := providerDownload{BytesPerSecond: value, Method: 1, RoundTripMillis: 100}
		if 0 < value {
			download.PartMillis = int(1_000_000_000 / value)
		}
		downloads = append(downloads, download)
	}
	return
}

// Slow is a provider whose last two downloads, each from another site, were
// under the bar and longer than a fast path takes at their round trip. One that
// brought none is told apart, and nobody is judged before the offer was tested.
func TestProviderSpeedByItsDownloads(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	// the other brought a download: while nobody did, nothing is judged
	clientId, otherId := server.NewId(), server.NewId()
	speed := func(settings *EgressIndexSettings, testTime time.Time, downloads []providerDownload) providerDownloadSpeed {
		return newClientScoreDownloads(now,
			map[server.Id][]providerDownload{clientId: downloads, otherId: testingDownloads(1_500_000)},
			map[server.Id]time.Time{clientId: testTime, otherId: now},
			[]server.Id{clientId, otherId}, settings).speed(clientId)
	}
	far := func(roundTripMillis int, bytesPerSecond ...ByteCount) []providerDownload {
		downloads := testingDownloads(bytesPerSecond...)
		for i := range downloads {
			downloads[i].RoundTripMillis = roundTripMillis
		}
		return downloads
	}
	for _, test := range []struct {
		name      string
		downloads []providerDownload
		want      providerDownloadSpeed
	}{
		{"none", nil, providerDownloadSpeedNone},
		{"one slow", testingDownloads(100_000), providerDownloadSpeedUnknown},
		{"one fast", testingDownloads(900_000), providerDownloadSpeedAtBar},
		{"two slow", testingDownloads(399_999, 100_000), providerDownloadSpeedSlow},
		{"at the bar", testingDownloads(400_000, 100_000), providerDownloadSpeedAtBar},
		// the slow one's site is far away
		{"one of two slow", testingDownloads(100_000, 900_000), providerDownloadSpeedAtBar},
		{"slow now, fast before", testingDownloads(100_000, 200_000, 900_000), providerDownloadSpeedSlow},
		{"fast again", testingDownloads(900_000, 100_000, 100_000), providerDownloadSpeedAtBar},
		{"not carried twice", testingDownloads(0, 0), providerDownloadSpeedSlow},
		{"as fast as 500 ms allow", far(500, 300_000, 300_000), providerDownloadSpeedAtBar},
		{"slow at 400 ms", far(400, 300_000, 300_000), providerDownloadSpeedSlow},
		// a read is cut off after 3 s, before 500 ms bring the whole part
		{"cut off at 500 ms with 50 kB", far(500, 16_666, 16_666), providerDownloadSpeedSlow},
		{"cut off at 500 ms with half the part", far(500, 200_000, 200_000), providerDownloadSpeedUnknown},
		{"cut off at 400 ms with half the part", far(400, 200_000, 200_000), providerDownloadSpeedSlow},
		{"late answers excuse no more than 600 ms", far(5000, 100_000, 100_000), providerDownloadSpeedSlow},
		{"no round trip", far(0, 100_000, 100_000), providerDownloadSpeedUnknown},
	} {
		if got := speed(settings, now, test.downloads); got != test.want {
			t.Errorf("%s: %d, want %d", test.name, got, test.want)
		}
	}
	connect.AssertEqual(t, speed(settings, now.Add(-providerDownloadMaxAge-time.Second), testingDownloads(1, 1)), providerDownloadSpeedUnknown)
	nobody := newClientScoreDownloads(now, nil, map[server.Id]time.Time{clientId: now}, []server.Id{clientId}, settings)
	connect.AssertEqual(t, nobody.speed(clientId), providerDownloadSpeedUnknown)
	withoutBar := *settings
	withoutBar.SlowDownloadBytesPerSecond = 0
	connect.AssertEqual(t, speed(&withoutBar, now, testingDownloads(1, 1)), providerDownloadSpeedAtBar)
}

// Nobody is judged before nearly all on offer had their full test, and then by
// one method alone: the newest that nearly all with a download have.
func TestClientScoreDownloadsCoverageAndMethod(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	offer := testingFullTestIds(20)
	clientIdDownloads, clientIdTestTimes := map[server.Id][]providerDownload{}, map[server.Id]time.Time{}
	judge := func() *clientScoreDownloads {
		return newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, offer, settings)
	}
	for _, clientId := range offer[:17] {
		clientIdDownloads[clientId] = testingDownloads(1_000_000, 900_000)
		clientIdTestTimes[clientId] = now.Add(-providerDownloadMaxAge)
	}
	// one tested too long ago, and one that is not on offer, cover nothing
	clientIdTestTimes[offer[18]] = now.Add(-providerDownloadMaxAge - time.Second)
	clientIdTestTimes[server.NewId()] = now
	connect.AssertEqual(t, judge().judged, false)
	// a test without a download covers
	clientIdTestTimes[offer[17]] = now
	downloads := judge()
	connect.AssertEqual(t, downloads.judged, true)
	connect.AssertEqual(t, downloads.method, 1)
	connect.AssertEqual(t, downloads.speed(offer[17]), providerDownloadSpeedNone)
	connect.AssertEqual(t, downloads.speed(offer[19]), providerDownloadSpeedUnknown)

	// a second method replaces the first once 16 of the 17 have it, and never
	// joins it
	for i, clientId := range offer[:16] {
		if i == 15 {
			downloads = judge()
			connect.AssertEqual(t, downloads.method, 1)
			connect.AssertEqual(t, len(downloads.clientIdDownloads[offer[0]]), 2)
		}
		second := testingDownloads(5_000_000)[0]
		second.Method = 2
		clientIdDownloads[clientId] = append([]providerDownload{second}, clientIdDownloads[clientId]...)
	}
	downloads = judge()
	connect.AssertEqual(t, downloads.method, 2)
	connect.AssertEqual(t, len(downloads.clientIdDownloads[offer[0]]), 1)
	connect.AssertEqual(t, downloads.speed(offer[16]), providerDownloadSpeedUnknown)
	// it has no figure to scale a weight by
	_, ok := downloads.scale(offer[0])
	connect.AssertEqual(t, ok, false)
}

// A provider keeps the share of its weight that its best download reaches: of
// 2 MB/s, or of what its round trip allows. One of unknown speed is in the
// middle, above the slowest and under the fast.
func TestProviderDownloadScale(t *testing.T) {
	for _, test := range []struct {
		name      string
		downloads []providerDownload
		want      float64
	}{
		{"none", nil, 0.5},
		{"not carried", testingDownloads(0, 0), 0.1},
		{"slowest", testingDownloads(50_000), 0.1},
		{"half of what 100 ms allow", testingDownloads(714_285), 0.5},
		{"the best of its sites", testingDownloads(100_000, 1_428_571, 0), 1},
		{"2 MB/s", testingDownloads(2_000_000), 1},
		{"no round trip", []providerDownload{{BytesPerSecond: 100_000, Method: 1, PartMillis: 10_000}}, 0.5},
		{"50 kB in 3 s at 500 ms", []providerDownload{{BytesPerSecond: 16_666, Method: 1, PartMillis: 62_914, RoundTripMillis: 500}}, 0.1},
	} {
		clientId := server.NewId()
		downloads := &clientScoreDownloads{judged: true, method: 1, clientIdDownloads: map[server.Id][]providerDownload{clientId: test.downloads}}
		if got, ok := downloads.scale(clientId); !ok || math.Abs(got-test.want) > 0.001 {
			t.Errorf("%s: %f %t, want %f", test.name, got, ok, test.want)
		}
	}
}

// The count shows the last reserve with the round trip's excuse and by the bar
// alone: a provider as fast as its distance allows, and one whose distance is
// not known, are slow in the second alone.
func TestCountClientScoreDownloadsByTheBarAlone(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	country := server.NewId()
	scores := map[server.Id]*ClientScore{}
	clientIds := []server.Id{}
	clientIdDownloads, clientIdTestTimes := map[server.Id][]providerDownload{}, map[server.Id]time.Time{}
	add := func(roundTripMillis int, bytesPerSecond ByteCount) {
		clientId := server.NewId()
		clientIds = append(clientIds, clientId)
		downloads := testingDownloads(bytesPerSecond, bytesPerSecond)
		for i := range downloads {
			downloads[i].RoundTripMillis = roundTripMillis
		}
		clientIdDownloads[clientId] = downloads
		clientIdTestTimes[clientId] = now
		scores[clientId] = &ClientScore{ClientId: clientId, NetworkId: server.NewId(), PassesMinimums: map[string]bool{RankModeSpeed: true}}
	}
	// enough fast networks for the country to keep no slow one
	for range providerSlowListMinNetworkCount {
		add(100, 1_500_000)
	}
	add(500, 300_000)
	add(0, 300_000)
	add(100, 300_000)
	downloads := newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, clientIds, DefaultEgressIndexSettings())
	counts := countClientScoreDownloads(downloads, map[server.Id]map[server.Id]*ClientScore{country: scores}, map[server.Id]string{country: "xx"})
	for part, want := range map[clientScoreDownloadCount]int{
		{"xx", clientScoreDownloadStepLastReserve, "at_bar"}:         11,
		{"xx", clientScoreDownloadStepLastReserve, "slow"}:           1,
		{"xx", clientScoreDownloadStepLastReserve, "unknown"}:        1,
		{"xx", clientScoreDownloadStepLastReserveBarAlone, "at_bar"}: 10,
		{"xx", clientScoreDownloadStepLastReserveBarAlone, "slow"}:   3,
	} {
		if counts[part] != want {
			t.Errorf("%+v: %d providers, want %d", part, counts[part], want)
		}
	}
	// the judging itself keeps the excuse
	connect.AssertEqual(t, downloads.barAlone, false)
}

// Each native list of a country keeps one slow provider of a network that has
// no other while it has few networks, the fastest first, then a few more. The
// count tells the kept from the others, and those without a download apart.
func TestCountClientScoreDownloads(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	country := server.NewId()
	type provider struct {
		network        server.Id
		bytesPerSecond ByteCount
	}
	both := func(int) map[string]bool { return map[string]bool{RankModeQuality: true, RankModeSpeed: true} }
	// the providers kept although slow, and the count of the last reserve
	count := func(providers []provider, native func(i int) map[string]bool) (kept []int, outcomes map[string]int) {
		scores := map[server.Id]*ClientScore{}
		clientIds := []server.Id{}
		clientIdDownloads, clientIdTestTimes := map[server.Id][]providerDownload{}, map[server.Id]time.Time{}
		for i, provider := range providers {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			if 0 <= provider.bytesPerSecond {
				clientIdDownloads[clientId] = testingDownloads(provider.bytesPerSecond, provider.bytesPerSecond)
			}
			clientIdTestTimes[clientId] = now
			// native in the classified copy alone
			scores[clientId] = &ClientScore{ClientId: clientId, NetworkId: provider.network, Online: true,
				capabilityCopy: &ClientScore{ClientId: clientId, NetworkId: provider.network, Online: true, PassesMinimums: native(i)}}
		}
		downloads := newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, clientIds, DefaultEgressIndexSettings())
		clientIdKept := downloads.lastReserve(scores)
		for i, clientId := range clientIds {
			if clientIdKept[clientId] {
				kept = append(kept, i)
			}
		}
		outcomes = map[string]int{}
		for part, providers := range countClientScoreDownloads(downloads, map[server.Id]map[server.Id]*ClientScore{country: scores}, map[server.Id]string{country: "xx"}) {
			connect.AssertEqual(t, part.countryCode, "xx")
			if part.step == clientScoreDownloadStepLastReserve {
				outcomes[part.outcome] = providers
			}
		}
		return
	}
	networks := testingFullTestIds(12)

	// 12 fast networks: no slow one is kept, whatever its network
	providers := []provider{}
	for _, network := range networks {
		providers = append(providers, provider{network, 1_500_000})
	}
	kept, outcomes := count(append(providers, provider{networks[0], 100_000}, provider{server.NewId(), 200_000}, provider{server.NewId(), -1}), both)
	connect.AssertEqual(t, len(kept), 0)
	connect.AssertEqual(t, outcomes, map[string]int{"at_bar": 12, "slow": 2, "no_download": 1})

	// two operators, one with a fast provider: the other keeps its fastest,
	// and the list is filled with two at the most of each
	providers = []provider{{networks[0], 1_500_000}}
	for i := range 20 {
		providers = append(providers, provider{networks[1], ByteCount(100_000 + 1000*i)}, provider{networks[0], ByteCount(200_000 + 1000*i)})
	}
	kept, outcomes = count(providers, both)
	connect.AssertEqual(t, kept, []int{37, 38, 39, 40})
	connect.AssertEqual(t, outcomes, map[string]int{"at_bar": 1, "slow": 36, "slow_kept": 4})

	// one operator fills the list with fast providers: the only other one keeps
	// its fastest all the same, for a party that already has an exit there
	filled := []provider{{networks[1], 100_000}, {networks[1], 200_000}, {networks[0], 300_000}}
	for range providerSlowListMinCount {
		filled = append(filled, provider{networks[0], 1_500_000})
	}
	kept, outcomes = count(filled, both)
	connect.AssertEqual(t, kept, []int{1})
	connect.AssertEqual(t, outcomes, map[string]int{"at_bar": 10, "slow": 2, "slow_kept": 1})

	// a list of its own: the slow provider is the only one native to Quality
	kept, _ = count([]provider{providers[0], {networks[2], 100_000}}, func(i int) map[string]bool {
		if i == 1 {
			return map[string]bool{RankModeQuality: true}
		}
		return map[string]bool{RankModeSpeed: true}
	})
	connect.AssertEqual(t, kept, []int{1})
	// online alone is in no native list
	_, outcomes = count([]provider{{networks[0], 100_000}}, func(int) map[string]bool { return nil })
	connect.AssertEqual(t, outcomes, map[string]int{})
}

// Runs in place of the deadline pool's read of the kept downloads.
type testingDownloadReadHook struct {
	read atomic.Pointer[func(ctx context.Context) error]
}

func (self *testingDownloadReadHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *testingDownloadReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, command redis.Cmder) error {
		if read := self.read.Load(); read != nil && command.Name() == "hscan" && command.Args()[1] == any(providerFullTestDownloadsKey) {
			err := (*read)(ctx)
			command.SetErr(err)
			return err
		}
		return next(ctx, command)
	}
}

func (self *testingDownloadReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// The read of the downloads has no hold on the export: it ends by a deadline of
// its own, an error or a raise in it leaves the export standing, with whole
// weights and no count, and an entry that cannot be read is left out alone.
func TestUpdateClientScoresCountsTheDownloadsBehindItsLists(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		now := server.NowUtc()
		clientIds := []server.Id{}
		for range 3 {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			clientIds = append(clientIds, provider.clientId)
			egressTestHealth(ctx, provider.clientId, now, 60, 0)
			for lookbackIndex := range ClientLookbacks {
				egressTestReliability(ctx, provider.clientId, lookbackIndex, 1, 0.5)
			}
			for i, host := range []string{"a.example", "b.example"} {
				connect.AssertEqual(t, recordProviderDownload(ctx, provider.clientId, providerDownload{
					At: now.Add(time.Duration(i-8) * time.Hour), Host: host, BytesPerSecond: 1_500_000, Method: 1, PartMillis: 800, RoundTripMillis: 100,
				}, settings), nil)
			}
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.ZAdd(ctx, providerFullTestTestedKey, redis.Z{Score: float64(now.Unix()), Member: provider.clientId.String()}).Err())
			})
		}
		hook := &testingDownloadReadHook{}
		install, cancelInstall := context.WithTimeout(ctx, time.Second)
		server.Raise(server.RedisWithDeadline(install, func(client server.RedisClient) error {
			client.AddHook(hook)
			return nil
		}))
		cancelInstall()
		weights := func() (weights map[server.Id]float32) {
			weights = map[server.Id]float32{}
			for clientId, clientScore := range egressTestCachedScores(ctx, t, city, RankModeQuality, false) {
				weights[clientId] = clientScore.ScaledWeights[RankModeQuality]
			}
			return
		}
		// the shares that provider status reads
		publishedShares := func() int {
			drawScales, err := readClientScoreDrawScales(ctx, clientIds, time.Second)
			connect.AssertEqual(t, err, nil)
			return len(drawScales)
		}
		export := func(outcome string) {
			before := testutil.ToFloat64(clientScoreDownloadReads.WithLabelValues(outcome))
			// each export's own lists
			server.Redis(ctx, func(r server.RedisClient) {
				keys, err := r.Keys(ctx, "{cs_*").Result()
				server.Raise(err)
				for _, key := range keys {
					server.Raise(r.Del(ctx, key).Err())
				}
			})
			egressTestPasses(ctx, t)
			connect.AssertEqual(t, len(weights()), 3)
			connect.AssertEqual(t, testutil.ToFloat64(clientScoreDownloadReads.WithLabelValues(outcome)), before+1)
		}
		atBar := func() float64 {
			return testutil.ToFloat64(clientScoreDownloadProviders.WithLabelValues("us", clientScoreDownloadStepLastReserve, "at_bar"))
		}

		export(clientScoreDownloadReadComplete)
		connect.AssertEqual(t, atBar(), float64(3))
		scaledWeights := weights()
		connect.AssertEqual(t, publishedShares(), 3)
		connect.AssertEqual(t, testutil.ToFloat64(clientScoreDrawScaled), float64(1))
		for _, end := range []func(){
			func() {},
			// as a lost connection does
			func() { panic(errors.New("synthetic redis raise")) },
		} {
			reads := 0
			read := func(readCtx context.Context) error {
				reads += 1
				deadline, ok := readCtx.Deadline()
				if remaining := time.Until(deadline); !ok || clientScoreDownloadReadTimeout < remaining {
					t.Errorf("the read may hold the export up for %s", remaining)
				}
				end()
				return errors.New("synthetic redis error")
			}
			hook.read.Store(&read)
			export(clientScoreDownloadReadFailed)
			hook.read.Store(nil)
			connect.AssertEqual(t, reads, 1)
			// no figure and no share of an earlier export is left
			connect.AssertEqual(t, atBar(), float64(0))
			connect.AssertEqual(t, publishedShares(), 0)
			connect.AssertEqual(t, testutil.ToFloat64(clientScoreDrawScaled), float64(0))
			for clientId, weight := range weights() {
				// 700 of the 800 ms are what the round trip takes
				if share := scaledWeights[clientId] / weight; math.Abs(float64(share)-0.875) > 0.001 {
					t.Errorf("a failed read leaves a weight of %f, the export before had %f of it", weight, share)
				}
			}
		}

		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.HSet(ctx, providerFullTestDownloadsKey, server.NewId().String(), "x").Err())
			server.Raise(r.ZAdd(ctx, providerFullTestTestedKey, redis.Z{Score: float64(now.Unix()), Member: "no id"}).Err())
		})
		export(clientScoreDownloadReadPartial)
		connect.AssertEqual(t, atBar(), float64(3))
	})
}
