package model

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Every test of the package checks each reused page against a decode of its
// bytes: a FindProviders2 path writing into a shared map fails its test.
func init() {
	clientScorePageCacheVerifyReuse = true
}

// The pages UpdateClientScores exports for n providers
// (evidenceTestExportedPool); probed ones carry URL evidence.
func pageCacheTestPages(t testing.TB, n int, probed bool) [][]byte {
	t.Helper()
	providers := make([]*evidenceTestProvider, n)
	for i := range providers {
		providers[i] = &evidenceTestProvider{lookbacks: evidenceTestScored(0.9 + 0.001*float64(i%90)), hasLatencyTest: true, latencyMillis: 10 + (i*37)%190, bytesPerSecond: ByteCount(1+(i*13)%75) * Mib}
		if probed {
			providers[i].urlOk, providers[i].urlTotal = 9, 10
		}
	}
	pool, _ := evidenceTestExportedPool(t, server.NowUtc(), RankModeQuality, providers)
	payload := exportClientScores(false, RankModeQuality, pool)
	pages := make([][]byte, len(payload.counts))
	for i := range pages {
		pages[i] = payload.encodeSample(i)
	}
	return pages
}

func pageCacheTestDecode(t testing.TB, page []byte) []*ClientScore {
	t.Helper()
	scores, err := decodeClientScoreSample(page)
	if err != nil {
		t.Fatal(err)
	}
	return scores
}

// A read reuses a page only for identical bytes and returns the decode of what
// it read; other bytes replace the held page; another key decodes.
func TestClientScorePageCacheReusesOnlyIdenticalBytes(t *testing.T) {
	cache := newClientScorePageCache(DefaultClientScorePageCacheSettings())
	first := pageCacheTestPages(t, 150, false)[0]
	second := pageCacheTestPages(t, 150, true)[0]
	read := func(key string, page []byte, reused float64) []*ClientScore {
		t.Helper()
		before := testutil.ToFloat64(clientScorePageCacheReused)
		scores, err := cache.read(key, page)
		if err != nil || testutil.ToFloat64(clientScorePageCacheReused)-before != reused || !reflect.DeepEqual(scores, pageCacheTestDecode(t, page)) {
			t.Fatal(key, err, reused)
		}
		return scores
	}

	a, b := read("k", first, 0), read("k", first, 1)
	for i := range a {
		if a[i] == b[i] {
			t.Fatal("shared")
		}
	}
	read("k", append([]byte(nil), first...), 1) // an equal copy of the bytes
	read("k", second, 0)                        // a newer export of the key
	read("k", second, 1)
	read("k", first, 0)
	read("other", first, 0)

	// one changed byte is another page (here, one that does not decode)
	damaged := append([]byte(nil), first...)
	damaged[len(damaged)/2] ^= 0xff
	if scores, err := cache.read("k", damaged); err == nil && reflect.DeepEqual(scores, a) {
		t.Fatal("damaged")
	}
}

// setScaledWeight leaves the map the score was read with as it was.
func TestClientScoreSetScaledWeightCopiesTheMap(t *testing.T) {
	shared := map[string]float32{RankModeQuality: 0.5, RankModeSpeed: 0.25}
	score, unset := &ClientScore{ScaledWeights: shared}, &ClientScore{}
	score.setScaledWeight(RankModeQuality, 0.125)
	score.setScaledWeight(RankModeOnline, 1)
	unset.setScaledWeight(RankModeOnline, 1)
	if !maps.Equal(shared, map[string]float32{RankModeQuality: 0.5, RankModeSpeed: 0.25}) ||
		!maps.Equal(score.ScaledWeights, map[string]float32{RankModeQuality: 0.125, RankModeSpeed: 0.25, RankModeOnline: 1}) ||
		!maps.Equal(unset.ScaledWeights, map[string]float32{RankModeOnline: 1}) {
		t.Fatal(shared, score.ScaledWeights, unset.ScaledWeights)
	}
}

// An answer's location ids are its own: the score's are shared with the page
// cache, and callers may keep or change an answer.
func TestFindProvidersProviderLocationOwnsItsIds(t *testing.T) {
	ids := []server.Id{server.NewId(), server.NewId(), server.NewId()}
	directory := map[server.Id]*locationDirectoryEntry{}
	for i, locationType := range []LocationType{LocationTypeCity, LocationTypeRegion, LocationTypeCountry} {
		directory[ids[i]] = &locationDirectoryEntry{Name: locationType, CountryCode: "us", LocationType: locationType}
	}
	score := &ClientScore{ClientId: server.NewId(), CityLocationId: &ids[0], RegionLocationId: &ids[1], CountryLocationId: &ids[2]}
	location := findProvidersProviderFromClientScore(score, RankModeQuality, directory).Location
	if location == nil || location.City != LocationTypeCity || location.Region != LocationTypeRegion || location.Country != LocationTypeCountry {
		t.Fatalf("location %+v", location)
	}
	for i, id := range []*server.Id{location.CityLocationId, location.RegionLocationId, location.CountryLocationId} {
		if id == nil || *id != ids[i] || id == &ids[i] {
			t.Fatal("shared")
		}
	}
}

// The cache keeps both bounds, evicting the least recently read first, holds no
// page above its byte bound and accounts exactly.
func TestClientScorePageCacheBounds(t *testing.T) {
	pages := pageCacheTestPages(t, 1000, false)
	// the export's pages are of one size
	pageBytes := clientScorePageRetainedBytes(pages[0], pageCacheTestDecode(t, pages[0]))
	// reads each {key, page}, then checks the keys held, most recent first
	requireHeld := func(cache *clientScorePageCache, reads [][2]int, want ...string) {
		t.Helper()
		for _, read := range reads {
			if _, err := cache.read(fmt.Sprint(read[0]), pages[read[1]]); err != nil {
				t.Fatal(err)
			}
		}
		keys, total := []string{}, int64(0)
		for element := cache.recency.Front(); element != nil; element = element.Next() {
			entry := element.Value.(*clientScorePageCacheEntry)
			keys, total = append(keys, entry.key), total+entry.retainedBytes
		}
		if !slices.Equal(keys, want) || len(keys) != len(cache.entries) || total != cache.retainedBytes {
			t.Fatal(keys, len(cache.entries), total, cache.retainedBytes, want)
		}
	}

	byPages := newClientScorePageCache(&ClientScorePageCacheSettings{MaxPages: 3, MaxBytes: math.MaxInt64})
	requireHeld(byPages, [][2]int{{0, 0}, {1, 1}, {2, 2}, {3, 3}}, "3", "2", "1")
	requireHeld(byPages, [][2]int{{1, 1}, {4, 4}}, "4", "1", "3")
	// rewriting a key replaces its page and its bytes
	requireHeld(byPages, [][2]int{{1, 2}}, "1", "4", "3")
	byBytes := newClientScorePageCache(&ClientScorePageCacheSettings{MaxPages: 100, MaxBytes: 2*pageBytes + pageBytes/2})
	requireHeld(byBytes, [][2]int{{0, 0}, {1, 1}, {2, 2}}, "2", "1")
	tooSmall := newClientScorePageCache(&ClientScorePageCacheSettings{MaxPages: 100, MaxBytes: pageBytes / 2})
	requireHeld(tooSmall, [][2]int{{0, 0}, {0, 0}})
	requireHeld(newClientScorePageCache(&ClientScorePageCacheSettings{}), [][2]int{{0, 0}})
}

// Concurrent readers of rewritten pages get the decode of what they read and
// make every write a request makes without reaching a held page; the reuse
// check catches the forbidden one, into a shared map. Run with -race.
func TestClientScorePageCacheCopiesArePrivate(t *testing.T) {
	cache := newClientScorePageCache(&ClientScorePageCacheSettings{MaxPages: 3, MaxBytes: math.MaxInt64})
	versions := [][]byte{pageCacheTestPages(t, 120, false)[0], pageCacheTestPages(t, 120, true)[0]}
	decoded := [][]*ClientScore{pageCacheTestDecode(t, versions[0]), pageCacheTestDecode(t, versions[1])}

	var wg sync.WaitGroup
	failures := make(chan string, 8)
	for reader := range 8 {
		wg.Go(func() {
			for i := range 40 {
				key, version := fmt.Sprint((reader+i)%4), (reader/2+i)%2
				scores, err := cache.read(key, versions[version])
				if err != nil || !reflect.DeepEqual(scores, decoded[version]) {
					failures <- fmt.Sprintf("reader %d read %d: %v", reader, i, err)
					return
				}
				// every write of filterPool and validateQualityPool
				for j, score := range scores {
					score.Online = !score.Online
					score.UrlProbeSuccessWeight = 1
					score.setScaledWeight(RankModeOnline, 1.0)
					score.setScaledWeight(RankModeQuality, score.ScaledWeights[RankModeQuality]*0.5)
					score.PassesMinimums = maps.Clone(score.PassesMinimums)
					delete(score.PassesMinimums, RankModeSpeed)
					if j%2 == 0 {
						score.PassesMinimums = nil
					}
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
	for _, entry := range cache.entries {
		entry.verify()
	}

	scores, err := cache.read("0", versions[1])
	if err != nil {
		t.Fatal(err)
	}
	scores[0].ScaledWeights[RankModeSpeed] = 7
	defer func() {
		if recover() == nil {
			t.Fatal("unnoticed")
		}
	}()
	cache.entries["0"].verify()
}

// provider.yml's client_score_page_cache bounds the process's cache over the
// defaults; a non-positive bound decodes every read.
func TestClientScorePageCacheDisabledDecodesEveryRead(t *testing.T) {
	defaults := *DefaultClientScorePageCacheSettings()
	page := pageCacheTestPages(t, 150, false)[0]
	for config, want := range map[string]ClientScorePageCacheSettings{
		"{}":                           defaults,
		"client_score_page_cache: [1]": defaults,
		"client_score_page_cache: {max_pages: 7, max_bytes: 1024}": {MaxPages: 7, MaxBytes: 1024},
		"client_score_page_cache: {max_pages: 0}":                  {MaxBytes: defaults.MaxBytes},
		"client_score_page_cache: {max_bytes: -1}":                 {MaxPages: defaults.MaxPages, MaxBytes: -1},
	} {
		pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(config))
		settings := clientScorePageCacheSettings()
		pop()
		if *settings != want {
			t.Errorf("%s: %+v, want %+v", config, *settings, want)
		}
		cache, reused := newClientScorePageCache(settings), testutil.ToFloat64(clientScorePageCacheReused)
		for range 3 {
			if _, err := cache.read("k", page); err != nil {
				t.Fatal(err)
			}
		}
		if (want.MaxPages <= 0 || want.MaxBytes <= 0) && testutil.ToFloat64(clientScorePageCacheReused) != reused {
			t.Error(config)
		}
	}
}

// No FindProviders2 path (every mode, force_minimum, down-weighted
// intermediaries, both readers) writes into a held page; the second round
// reuses the first's pages, each reuse and held page checked.
func TestFindProviders2LeavesDecodedScorePagesUnwritten(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Page Cache City", "Page Cache Region", "United States", "us")
		// native Quality and Speed, native Speed only, in neither bucket, unprobed
		quality := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		speed := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{})
		slow := egressTestConnect(ctx, t, city, egressTestSlow, nil, &ConnectionLocationScores{})
		unprobed := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, &ConnectionLocationScores{})
		// network-only, answered to its own network
		private := egressTestConnect(ctx, t, city, egressTestFast, map[ProvideMode][]byte{ProvideModeNetwork: []byte("synthetic-private")}, nil)
		for _, provider := range []*egressTestProvider{quality, speed, private} {
			egressTestHealth(ctx, provider.clientId, server.NowUtc(), 5, 0)
		}
		egressTestHealth(ctx, slow.clientId, server.NowUtc(), 3, 1)
		egressTestPasses(ctx, t)

		reusedBefore := testutil.ToFloat64(clientScorePageCacheReused)
		for round := range 2 {
			for _, nativeReader := range []bool{false, true} {
				pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(fmt.Sprintf("subscriber_quality_policy_version: 2\negress_index:\n  native_reader_enabled: %t\n", nativeReader)))
				requestEgressIndexSettingsSnapshot.Store(nil)
				for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
					for _, forceMinimum := range []bool{false, true} {
						clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(private.networkId, server.NewId(), "page-cache-test", false, false))
						result, err := FindProviders2(&FindProviders2Args{
							Specs:        egressTestLocationSpec(city),
							Count:        20,
							ForceCount:   true,
							RankMode:     rankMode,
							ForceMinimum: forceMinimum,
							// speed, slow and quality are intermediaries,
							// unprobed and private final destinations
							ExcludeDestinations: [][]server.Id{
								{speed.clientId, slow.clientId, unprobed.clientId},
								{quality.clientId, private.clientId},
							},
						}, clientSession)
						if err != nil || result == nil {
							t.Fatal(round, nativeReader, rankMode, forceMinimum, err)
						}
					}
				}
				pop()
				requestEgressIndexSettingsSnapshot.Store(nil)
			}
		}
		if testutil.ToFloat64(clientScorePageCacheReused) == reusedBefore {
			t.Fatal("no reuse")
		}

		cache := clientScorePages()
		cache.stateLock.Lock()
		defer cache.stateLock.Unlock()
		if len(cache.entries) == 0 {
			t.Fatal("no page held")
		}
		for _, entry := range cache.entries {
			entry.verify()
		}
	})
}
