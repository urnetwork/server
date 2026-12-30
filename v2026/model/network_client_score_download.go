// What the providers' downloads (provider_download_figures.go) say of the
// providers on offer: which are slow, and how much of its weight each would
// keep if it were drawn by its speed. Each score export counts both by country.
//
//   - A provider is slow when its last two downloads, from two sites, were both
//     under the bar (SlowDownloadBytesPerSecond). Two sites, since a provider
//     far from one of them reads slow from it alone.
//   - A download is judged against the round trip of its turn. The part is over
//     before a connection is up to speed, so a fast path takes a few round trips
//     for it whatever its speed, and its bytes a second say how far away the
//     provider is from the prober and not how fast it is. A download within
//     providerDownloadFastRoundTrips is fast enough. One without a round trip
//     says nothing.
//   - A provider that had its full test and brought no download has no speed.
//     It is counted apart: neither slow nor as good as a fast one.
//   - Each native list of a country keeps providers whatever the bar says,
//     fastest first: one of each network while few networks are left in it,
//     since an answer takes one provider of a party, and then a few providers
//     more. So a country with few providers keeps them all, a slow country keeps
//     its lists, and an operator with many slow providers neither loses all of
//     them nor fills the places alone.
//
// Nothing is judged before nearly all providers on offer had their full test,
// or across two methods of the prober (providerDownload.Method): only the
// downloads of the newest method that nearly all have count.
package model

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The time an export's reads of the downloads and of the last full tests have
// together.
const clientScoreDownloadReadTimeout = 5 * time.Second

const (
	// how long a download speaks for its provider: the longest cadence of a
	// full test and two hours for its last tries
	providerDownloadMaxAge = 26 * time.Hour
	// the share of the providers on offer that must have had their full test
	// before any is judged, and of those with a download that must have one by
	// the judged method. A test that brought no download counts, so providers
	// that carry none hold nobody up
	providerDownloadMinCoverage = 0.9

	// the last downloads that must all be under the bar
	providerSlowDownloadCount = 2
	// the networks, and then the providers, that each native list of a country
	// keeps, slow or not
	providerSlowListMinNetworkCount = 10
	providerSlowListMinCount        = 10
	// the most slow providers of one network that a list keeps
	providerSlowListNetworkMaxCount = 2

	// the scale of the slowest
	providerDownloadMinScale = 0.1
	// the scale of a provider whose speed is not known: under a fast one's and
	// above the slowest's
	providerDownloadUnknownScale = 0.5
	// the speed from which a provider is as fast as any
	providerDownloadFullBytesPerSecond = ByteCount(2_000_000)
	// The round trips within which a part has its full speed, by the first
	// method. A higher method needs a figure of its own before its downloads
	// scale a weight (scales).
	providerDownloadFastRoundTrips = 7
	// The longest round trip a download is excused by. The provider's own delay
	// is in it, so without an end a slow provider would look fast by answering
	// late.
	providerDownloadMaxRoundTripMillis = 600
)

type providerDownloadSpeed int

const (
	// not judged, never tested, a single download under the bar, or one
	// without a round trip
	providerDownloadSpeedUnknown providerDownloadSpeed = iota
	providerDownloadSpeedAtBar
	providerDownloadSpeedSlow
	// had its full test and brought no download
	providerDownloadSpeedNone
)

// The time of a path that carries the part as fast as its round trip lets it.
func (self providerDownload) fastMillis() int {
	return providerDownloadFastRoundTrips * min(self.RoundTripMillis, providerDownloadMaxRoundTripMillis)
}

func (self providerDownload) withinRoundTrips() bool {
	return 0 < self.BytesPerSecond && self.PartMillis <= self.fastMillis()
}

// Whether the download is evidence of the provider's speed: one its path did
// not carry, or one with a round trip to judge it by. Where the read is cut off
// before a fast path can bring the whole part, half of it leaves the speed
// open, and less does not.
func (self providerDownload) judged() bool {
	if self.BytesPerSecond == 0 {
		return true
	}
	if self.RoundTripMillis <= 0 {
		return false
	}
	readMillis := int(download.DefaultSettings().ReadDuration / time.Millisecond)
	return self.fastMillis() <= readMillis || self.PartMillis <= readMillis || 2*readMillis < self.PartMillis
}

// The downloads one score export goes by.
type clientScoreDownloads struct {
	// newest first and each from another site, of the judged method alone
	clientIdDownloads map[server.Id][]providerDownload
	// tested, without a download of any method
	noDownloadClientIds map[server.Id]bool
	// nearly all providers on offer had their full test, and nearly all with a
	// download have one by this method
	judged             bool
	method             int
	slowBytesPerSecond ByteCount
	// judge slow by the bar alone, whatever the round trip: the count tells by
	// it how many providers the round trip excuses
	barAlone bool
}

func newClientScoreDownloads(
	now time.Time,
	clientIdDownloads map[server.Id][]providerDownload,
	clientIdTestTimes map[server.Id]time.Time,
	offerClientIds []server.Id,
	settings *EgressIndexSettings,
) *clientScoreDownloads {
	self := &clientScoreDownloads{
		clientIdDownloads:   map[server.Id][]providerDownload{},
		noDownloadClientIds: map[server.Id]bool{},
		slowBytesPerSecond:  settings.SlowDownloadBytesPerSecond,
	}
	testedCount := 0
	carriedCount := 0
	methodCounts := map[int]int{}
	for _, clientId := range offerClientIds {
		if testTime, ok := clientIdTestTimes[clientId]; !ok || providerDownloadMaxAge < now.Sub(testTime) {
			continue
		}
		testedCount += 1
		downloads := clientIdDownloads[clientId]
		if len(downloads) == 0 {
			self.noDownloadClientIds[clientId] = true
			continue
		}
		carriedCount += 1
		methods := map[int]bool{}
		for _, download := range downloads {
			methods[download.Method] = true
		}
		for method := range methods {
			methodCounts[method] += 1
		}
	}
	if testedCount == 0 || float64(testedCount) < providerDownloadMinCoverage*float64(len(offerClientIds)) {
		return self
	}
	for method, count := range methodCounts {
		if providerDownloadMinCoverage*float64(carriedCount) <= float64(count) && (!self.judged || self.method < method) {
			self.judged = true
			self.method = method
		}
	}
	if !self.judged {
		return self
	}
	for clientId, downloads := range clientIdDownloads {
		for _, download := range downloads {
			if download.Method == self.method {
				self.clientIdDownloads[clientId] = append(self.clientIdDownloads[clientId], download)
			}
		}
	}
	return self
}

// Reads the downloads of an export and counts its lists by them. It runs once
// the lists are published and changes none of them, so nothing here may fail
// or hold up the export: the read has a deadline of its own, and whatever goes
// wrong is a pass without the count.
func runClientScoreDownloadCount(
	ctx context.Context,
	now time.Time,
	offerClientIds []server.Id,
	locationClientScores map[server.Id]map[server.Id]*ClientScore,
	countryCodes map[server.Id]string,
	settings *EgressIndexSettings,
) {
	outcome := clientScoreDownloadReadFailed
	server.HandleError(func() {
		downloads, malformedCount, err := loadClientScoreDownloads(ctx, now, offerClientIds, settings)
		if err != nil {
			glog.Errorf("[nclm]read provider downloads: %s\n", err)
			return
		}
		publishClientScoreDownloadCounts(downloads, countClientScoreDownloads(downloads, locationClientScores, countryCodes))
		outcome = clientScoreDownloadReadComplete
		if 0 < malformedCount {
			glog.Errorf("[nclm]%d entries of the providers' downloads and full tests cannot be read\n", malformedCount)
			outcome = clientScoreDownloadReadPartial
		}
	})
	if outcome == clientScoreDownloadReadFailed {
		// no figure is better than the last pass's
		clientScoreDownloadMethod.Set(0)
		clientScoreDownloadProviders.Reset()
	}
	clientScoreDownloadReads.WithLabelValues(outcome).Inc()
}

func loadClientScoreDownloads(ctx context.Context, now time.Time, offerClientIds []server.Id, settings *EgressIndexSettings) (downloads *clientScoreDownloads, malformedCount int, returnErr error) {
	fullTestSettings := DefaultProviderFullTestSettings()
	readCtx, cancel := context.WithTimeout(ctx, clientScoreDownloadReadTimeout)
	defer cancel()
	clientIdDownloads := map[server.Id][]providerDownload{}
	clientIdTestTimes := map[server.Id]time.Time{}
	returnErr = server.RedisWithDeadline(readCtx, func(r server.RedisClient) (err error) {
		if clientIdDownloads, malformedCount, err = readProviderDownloads(readCtx, r, now, providerDownloadMaxAge, fullTestSettings); err != nil {
			return
		}
		malformedTimeCount, err := scanProviderFullTestTimes(readCtx, r, providerFullTestTestedKey, clientIdTestTimes, fullTestSettings)
		malformedCount += malformedTimeCount
		return err
	})
	if returnErr != nil {
		return nil, 0, returnErr
	}
	return newClientScoreDownloads(now, clientIdDownloads, clientIdTestTimes, offerClientIds, settings), malformedCount, nil
}

func (self *clientScoreDownloads) speed(clientId server.Id) providerDownloadSpeed {
	if !self.judged {
		return providerDownloadSpeedUnknown
	}
	if self.noDownloadClientIds[clientId] {
		return providerDownloadSpeedNone
	}
	downloads := self.clientIdDownloads[clientId]
	last := downloads[:min(providerSlowDownloadCount, len(downloads))]
	if slices.ContainsFunc(last, func(download providerDownload) bool {
		return self.slowBytesPerSecond <= download.BytesPerSecond || !self.barAlone && download.withinRoundTrips()
	}) {
		return providerDownloadSpeedAtBar
	}
	if len(last) < providerSlowDownloadCount || slices.ContainsFunc(last, func(download providerDownload) bool {
		return !self.barAlone && !download.judged()
	}) {
		return providerDownloadSpeedUnknown
	}
	return providerDownloadSpeedSlow
}

// The fastest of a provider's downloads: each came from another site, and a
// slow one may be the site's distance.
func (self *clientScoreDownloads) fastest(clientId server.Id) (bytesPerSecond ByteCount) {
	for _, download := range self.clientIdDownloads[clientId] {
		bytesPerSecond = max(bytesPerSecond, download.BytesPerSecond)
	}
	return
}

// Native to the rank mode in the strict decision or in the classified one.
func clientScoreNativeIn(clientScore *ClientScore, rankMode RankMode) bool {
	return clientScore.PassesMinimums[rankMode] ||
		clientScore.capabilityCopy != nil && clientScore.capabilityCopy.PassesMinimums[rankMode]
}

func clientScoreNative(clientScore *ClientScore) bool {
	return clientScoreNativeIn(clientScore, RankModeQuality) || clientScoreNativeIn(clientScore, RankModeSpeed)
}

// The slow native providers of a country, true for the ones a native list of
// the country keeps all the same.
func (self *clientScoreDownloads) lastReserve(clientScores map[server.Id]*ClientScore) (clientIdKept map[server.Id]bool) {
	clientIdKept = map[server.Id]bool{}
	for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
		slowClientScores := []*ClientScore{}
		networkIdCounts := map[server.Id]int{}
		listCount := 0
		for _, clientScore := range clientScores {
			if clientScore.NetworkOnly || !clientScoreNativeIn(clientScore, rankMode) {
				continue
			}
			if self.speed(clientScore.ClientId) == providerDownloadSpeedSlow {
				slowClientScores = append(slowClientScores, clientScore)
				if !clientIdKept[clientScore.ClientId] {
					clientIdKept[clientScore.ClientId] = false
				}
			} else {
				networkIdCounts[clientScore.NetworkId] += 1
				listCount += 1
			}
		}
		slices.SortFunc(slowClientScores, func(a *ClientScore, b *ClientScore) int {
			if d := cmp.Compare(self.fastest(b.ClientId), self.fastest(a.ClientId)); d != 0 {
				return d
			}
			return a.ClientId.Cmp(b.ClientId)
		})
		slowNetworkIdCounts := map[server.Id]int{}
		keep := func(clientScore *ClientScore) {
			clientIdKept[clientScore.ClientId] = true
			networkIdCounts[clientScore.NetworkId] += 1
			slowNetworkIdCounts[clientScore.NetworkId] += 1
			listCount += 1
		}
		rest := []*ClientScore{}
		for _, clientScore := range slowClientScores {
			if len(networkIdCounts) < providerSlowListMinNetworkCount && networkIdCounts[clientScore.NetworkId] == 0 {
				keep(clientScore)
			} else {
				rest = append(rest, clientScore)
			}
		}
		for _, clientScore := range rest {
			if listCount < providerSlowListMinCount && slowNetworkIdCounts[clientScore.NetworkId] < providerSlowListNetworkMaxCount {
				keep(clientScore)
			}
		}
	}
	return
}

// The share of its weight that a provider keeps when it is drawn by its speed,
// false while the method has no figure to judge it by: full at
// providerDownloadFullBytesPerSecond or within the round trips of a fast path,
// and less as its best download falls short of the nearer of the two.
func (self *clientScoreDownloads) scale(clientId server.Id) (float64, bool) {
	if !self.judged || self.method != egresshealth.UrlProbeDownloadMethodFirst {
		return 0, false
	}
	known := false
	best := 0.0
	for _, download := range self.clientIdDownloads[clientId] {
		if !download.judged() {
			continue
		}
		known = true
		scale := float64(download.BytesPerSecond) / float64(providerDownloadFullBytesPerSecond)
		if 0 < download.BytesPerSecond && 0 < download.PartMillis {
			scale = max(scale, float64(download.fastMillis())/float64(download.PartMillis))
		}
		best = max(best, min(1, scale))
	}
	if !known {
		return providerDownloadUnknownScale, true
	}
	return max(providerDownloadMinScale, best), true
}

// The parts of the count: what each step would do with the native providers.
const (
	clientScoreDownloadStepLastReserve         = "last_reserve"
	clientScoreDownloadStepLastReserveBarAlone = "last_reserve_bar_alone"
	clientScoreDownloadStepPreference          = "preference"
)

type clientScoreDownloadCount struct {
	countryCode string
	step        string
	outcome     string
}

// The native providers of each country by what their downloads say.
func countClientScoreDownloads(
	downloads *clientScoreDownloads,
	locationClientScores map[server.Id]map[server.Id]*ClientScore,
	countryCodes map[server.Id]string,
) (counts map[clientScoreDownloadCount]int) {
	counts = map[clientScoreDownloadCount]int{}
	barAloneDownloads := *downloads
	barAloneDownloads.barAlone = true
	for countryLocationId, countryCode := range countryCodes {
		clientScores := locationClientScores[countryLocationId]
		for step, stepDownloads := range map[string]*clientScoreDownloads{
			clientScoreDownloadStepLastReserve:         downloads,
			clientScoreDownloadStepLastReserveBarAlone: &barAloneDownloads,
		} {
			clientIdKept := stepDownloads.lastReserve(clientScores)
			for clientId, clientScore := range clientScores {
				if clientScore.NetworkOnly || !clientScoreNative(clientScore) {
					continue
				}
				outcome := "unknown"
				switch stepDownloads.speed(clientId) {
				case providerDownloadSpeedAtBar:
					outcome = "at_bar"
				case providerDownloadSpeedSlow:
					outcome = "slow"
					if clientIdKept[clientId] {
						outcome = "slow_kept"
					}
				case providerDownloadSpeedNone:
					outcome = "no_download"
				}
				counts[clientScoreDownloadCount{countryCode, step, outcome}] += 1
			}
		}
		for clientId, clientScore := range clientScores {
			if clientScore.NetworkOnly || !clientScoreNative(clientScore) {
				continue
			}
			outcome := ""
			scale, ok := downloads.scale(clientId)
			switch {
			case !ok:
				outcome = "unknown"
			case scale <= providerDownloadMinScale:
				outcome = "lowest"
			case scale < 0.5:
				outcome = "under_half"
			case scale < 1:
				outcome = "from_half"
			default:
				outcome = "full"
			}
			counts[clientScoreDownloadCount{countryCode, clientScoreDownloadStepPreference, outcome}] += 1
		}
	}
	return
}

var clientScoreDownloadProviders = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_client_score_download_providers",
	Help: "Native providers of a country by what their downloads say, in this process's last score export; a count alone, no list follows it. last_reserve: at_bar; slow, the last two downloads under the bar; slow_kept, slow and kept by a list of the country all the same; no_download, a full test that brought none; unknown. last_reserve_bar_alone: the same without regard to the round trip, which excuses a download that is as fast as its distance allows. preference: the share of its weight a provider would keep if drawn by its speed: lowest, under_half, from_half (a provider of unknown speed among them) or full; unknown while the download method has no figure to judge by",
}, []string{"country", "step", "outcome"})

var clientScoreDownloadMethod = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_client_score_download_method",
	Help: "The prober's download method whose figures this process's last score export judged, 0 while too few providers were tested by one",
})

const (
	clientScoreDownloadReadComplete = "complete"
	// some entries cannot be read and are left out
	clientScoreDownloadReadPartial = "partial"
	clientScoreDownloadReadFailed  = "failed"
)

var clientScoreDownloadReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_score_download_reads_total",
	Help: "Score exports by how they read the providers' downloads: complete, partial (some entries cannot be read and are left out) or failed (nothing is counted; the export stands)",
}, []string{"outcome"})

func init() {
	prometheus.MustRegister(clientScoreDownloadProviders, clientScoreDownloadMethod, clientScoreDownloadReads)
}

func publishClientScoreDownloadCounts(downloads *clientScoreDownloads, counts map[clientScoreDownloadCount]int) {
	clientScoreDownloadMethod.Set(float64(downloads.method))
	clientScoreDownloadProviders.Reset()
	totals := map[string]int{}
	for count, providers := range counts {
		clientScoreDownloadProviders.WithLabelValues(count.countryCode, count.step, count.outcome).Set(float64(providers))
		if count.step == clientScoreDownloadStepLastReserve {
			totals[count.outcome] += providers
		}
	}
	glog.Infof("[nclm]provider downloads: %d providers with one, method %d, native providers %v\n", len(downloads.clientIdDownloads), downloads.method, totals)
}
