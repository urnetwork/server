package perfvar

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026/connect/perfvardevice"
)

// A user opens a page while large downloads run, and the page and the downloads
// go through the same exit. TestFullTunH1Sdk32PagesBesideDownloadsWithIosMemory
// opens such pages on a device with several exits.
const (
	// The longest a user may look at an empty page: from the tap to the
	// document's first byte, for the median of a run's pages. In an idle tunnel a
	// page has manyNamesPageStartTime, 0.6 s. Beside downloads it shares the link
	// and the exit with them and may take longer, but not until they are done.
	pageBesideDownloadsStartTime = 2 * time.Second
	// The same for the slowest page of a run: a user notices the one page that
	// waits, and the median doesn't show it.
	pageBesideDownloadsSlowestStartTime = 3 * time.Second
	// From the tap until a page has every name and file, for each page of a run.
	// Past it a user waits on although the downloads are long done.
	pageBesideDownloadsLoadTime = 30 * time.Second
	// a page loads from this many names, as a large news page does
	pageBesideDownloadsNameCount = 250
	// the downloads beside each page, of manyNamesPageDownloadByteCount each
	pageBesideDownloadsDownloadCount = 4
)

type pageBesideDownloadsResult struct {
	// nil for a page whose document never came, and then why
	page    *manyNamesPageResult
	pageErr error
	// how long each download took that came whole, sorted, and why the others
	// did not
	downloadTimes  []time.Duration
	downloadErrors []error
	// Both from the start of the downloads, not from the tap, which every time
	// of the page counts from: until the tap, and until the page and all its
	// downloads were done.
	opened time.Duration
	done   time.Duration
}

// What of the page or of its downloads never came, empty for one that finished.
func (self *pageBesideDownloadsResult) missing(page manyNamesPage) string {
	missing := []string{}
	if self.pageErr != nil {
		missing = append(missing, self.pageErr.Error())
	} else {
		if 0 < self.page.noAddressNameCount {
			missing = append(missing, fmt.Sprintf("%d of %d names had no address", self.page.noAddressNameCount, page.nameCount))
		}
		if self.page.noAddressNameCount < self.page.unfetchedCount {
			missing = append(missing, fmt.Sprintf("%d files did not come though their names had an address", self.page.unfetchedCount-self.page.noAddressNameCount))
		}
	}
	if 0 < len(self.downloadErrors) {
		missing = append(missing, fmt.Sprintf("%d of %d downloads did not come in %v: %v", len(self.downloadErrors),
			len(self.downloadErrors)+len(self.downloadTimes), manyNamesPagePatience, errors.Join(self.downloadErrors...)))
	}
	return strings.Join(missing, "; ")
}

// Starts the downloads, opens the page once each of them runs, and returns when
// the page and the downloads have come or been given up.
func openPageBesideDownloads(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config, page manyNamesPage, pageIndex int) *pageBesideDownloadsResult {
	downloadCtx, cancel := context.WithTimeout(ctx, manyNamesPagePatience)
	defer cancel()
	result := &pageBesideDownloadsResult{}
	startTime := time.Now()
	var stateLock sync.Mutex
	var running, downloads sync.WaitGroup
	running.Add(page.downloadCount)
	for range page.downloadCount {
		downloads.Add(1)
		go func() {
			defer downloads.Done()
			downloadStartTime := time.Now()
			err := downloadManyNamesPageFile(downloadCtx, tun, clientTls, sync.OnceFunc(running.Done))
			downloadTime := time.Since(downloadStartTime)
			stateLock.Lock()
			defer stateLock.Unlock()
			if err != nil {
				result.downloadErrors = append(result.downloadErrors, err)
			} else {
				result.downloadTimes = append(result.downloadTimes, downloadTime)
			}
		}()
	}
	running.Wait()
	result.opened = time.Since(startTime)
	result.page, result.pageErr = openManyNamesPage(ctx, tun, clientTls, page, pageIndex)
	downloads.Wait()
	result.done = time.Since(startTime)
	slices.Sort(result.downloadTimes)
	return result
}

// Says how a run with more than one exit broke that, or nil. The device tells
// which exits it has and how often it was given its one provider, and the
// providers' own connections to the site tell who carried the page: the fixture
// has other providers, and none of them may have been used.
func oneExitError(report *perfvardevice.Report, exit string, dialsBefore []uint64, dialsAfter []uint64) error {
	othersDialCount := uint64(0)
	for ordinal := 1; ordinal < len(dialsAfter); ordinal += 1 {
		othersDialCount += dialsAfter[ordinal] - dialsBefore[ordinal]
	}
	if len(report.Exits) == 1 && report.Exits[0] == exit && report.ProviderOfferCount == 1 && othersDialCount == 0 {
		return nil
	}
	return fmt.Errorf("the page and its downloads have to share one exit, so this run's times mean nothing: the device has the exits %q, at the start it had %q, it was given its provider %d times, want once, and other providers made %d connections to the site, want none",
		report.Exits, exit, report.ProviderOfferCount, othersDialCount)
}

// The counters of the phone's link, to the phone and from it.
func phoneLinkSnapshots(t testing.TB, fixture *syntheticFastNativeFixture) (down directionalLinkSnapshot, up directionalLinkSnapshot) {
	t.Helper()
	network := fixture.environment.network
	phone := ""
	network.stateLock.Lock()
	for name, node := range network.nodes {
		if node.tun == fixture.deviceCarrier {
			phone = name
		}
	}
	network.stateLock.Unlock()
	links := network.snapshotLinks()
	down, foundDown := links[fixture.environment.deviceEdgeName+"->"+phone]
	up, foundUp := links[phone+"->"+fixture.environment.deviceEdgeName]
	if !foundDown || !foundUp {
		t.Fatalf("the phone %q has no link to %q", phone, fixture.environment.deviceEdgeName)
	}
	return down, up
}

// Pages of 250 names, each opened while four downloads of 5 MiB run through the
// same exit, on a phone's memory limit of 32 MiB, with an ordinary page before
// each. What the test holds: every name has its address before the phone gives
// up asking after 15 s, and every file and download comes; the median page
// starts within pageBesideDownloadsStartTime and the slowest within
// pageBesideDownloadsSlowestStartTime; and every page has loaded within
// pageBesideDownloadsLoadTime. The log has what the page's start costs the rest:
// when the last download and when everything is done, both counted from the start
// of the downloads.
func TestFullTunH1Sdk32PagesBesideDownloadsThroughOneExit(t *testing.T) {
	const pageCount = 4
	processConfig := &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: sdk.TransportModeH1, IosMemory: true, OneExit: true}}
	runWithManyNamesPageFixture(t, processConfig, manyNamesPageAccessLink(0, manyNamesPageLinkQueue), func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		report, err := fixture.deviceProcess.report()
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Exits) != 1 {
			t.Fatalf("the page and its downloads have to share one exit, but the device starts with the exits %q", report.Exits)
		}
		exit := report.Exits[0]
		originDialCounts := func() []uint64 {
			counts := []uint64{}
			for ordinal := range fixture.originDials {
				counts = append(counts, fixture.originDials[ordinal].Load())
			}
			return counts
		}
		unfinishedCount := 0
		startTimes, lookupTimes := []time.Duration{}, []time.Duration{}
		noAddressNameCounts := []int{}
		loadedCount := 0
		var slowestLoad, slowestDownload, slowestDone time.Duration
		var highestGoTotalByteCount int64
		firstDown, firstUp := phoneLinkSnapshots(t, fixture)
		for pageIndex := range 2 * pageCount {
			page := manyNamesPage{label: "ordinary", nameCount: 8}
			if pageIndex%2 == 1 {
				page = manyNamesPage{label: "beside downloads", nameCount: pageBesideDownloadsNameCount, downloadCount: pageBesideDownloadsDownloadCount}
			}
			dialsBefore := originDialCounts()
			downBefore, upBefore := phoneLinkSnapshots(t, fixture)
			result := openPageBesideDownloads(fixture.ctx, fixture.appTun, clientTls, page, pageIndex)
			down, up := phoneLinkSnapshots(t, fixture)
			report, err := fixture.deviceProcess.report()
			if err != nil {
				t.Fatalf("page %d (%s): %v", pageIndex, page.label, err)
			}
			logManyNamesPageDevice(t, pageIndex, page, report)
			if 0 < len(report.MemoryDropLines) {
				t.Logf("page %2d %-11s the device dropped new names and connections for its memory: %q", pageIndex, page.label, report.MemoryDropLines)
			}
			t.Logf("page %2d %-11s the phone's link: down %.1f MiB, %d packets dropped by its full queue, %d lost; up %.1f MiB, %d dropped, %d lost",
				pageIndex, page.label,
				float64(down.DeliveredByteCount-downBefore.DeliveredByteCount)/(1024*1024), down.QueueDropPacketCount-downBefore.QueueDropPacketCount, down.LossDropPacketCount-downBefore.LossDropPacketCount,
				float64(up.DeliveredByteCount-upBefore.DeliveredByteCount)/(1024*1024), up.QueueDropPacketCount-upBefore.QueueDropPacketCount, up.LossDropPacketCount-upBefore.LossDropPacketCount)
			if result.page != nil {
				result.page.log(t, pageIndex, page, report.RootUsedByteCount, report.RootBudgetByteCount)
			}
			if err := oneExitError(report, exit, dialsBefore, originDialCounts()); err != nil {
				t.Fatalf("page %d (%s): %v", pageIndex, page.label, err)
			}
			if missing := result.missing(page); missing != "" {
				unfinishedCount += 1
				t.Errorf("page %d (%s) did not finish: %s", pageIndex, page.label, missing)
			}
			highestGoTotalByteCount = max(highestGoTotalByteCount, report.HighestGoTotalByteCount)
			if page.downloadCount == 0 {
				continue
			}
			t.Logf("page %2d %-11s downloads: %d of %d came, in %v; the page was opened %v after their start, and everything was done after %v",
				pageIndex, page.label, len(result.downloadTimes), page.downloadCount, result.downloadTimes, result.opened.Round(time.Millisecond), result.done.Round(time.Millisecond))
			if 0 < len(result.downloadTimes) {
				slowestDownload = max(slowestDownload, result.downloadTimes[len(result.downloadTimes)-1])
			}
			slowestDone = max(slowestDone, result.done)
			if result.page != nil {
				startTimes = append(startTimes, result.page.firstByte.Round(time.Millisecond))
				lookupTimes = append(lookupTimes, result.page.lookup.Round(time.Millisecond))
				noAddressNameCounts = append(noAddressNameCounts, result.page.noAddressNameCount)
				if 0 < result.page.loaded {
					loadedCount += 1
					slowestLoad = max(slowestLoad, result.page.loaded)
				}
				if pageBesideDownloadsLoadTime < result.page.loaded {
					t.Errorf("page %d (%s) loaded late: it took %v, want %v at most", pageIndex, page.label, result.page.loaded.Round(time.Millisecond), pageBesideDownloadsLoadTime)
				}
			}
		}
		medianStart, slowestStart := medianAndSlowest(startTimes)
		if pageBesideDownloadsStartTime < medianStart {
			t.Errorf("the pages started late: the median first byte took %v, want %v at most", medianStart, pageBesideDownloadsStartTime)
		}
		if pageBesideDownloadsSlowestStartTime < slowestStart {
			t.Errorf("a page started late: the slowest first byte took %v, want %v at most", slowestStart, pageBesideDownloadsSlowestStartTime)
		}
		down, up := phoneLinkSnapshots(t, fixture)
		t.Logf("%d pages beside downloads, all through one exit: %d of all pages did not finish; the first bytes took %v, median %v (limit %v), slowest %v (limit %v), of which the page's own address %v; names without an address %v of %d each; %d pages loaded, in %v at most (limit %v); the last download came in %v and everything was done %v after the downloads' start, both at most; Go memory at most %.1f MiB; the phone's link dropped %d packets by its full queue",
			pageCount, unfinishedCount, startTimes, medianStart, pageBesideDownloadsStartTime, slowestStart, pageBesideDownloadsSlowestStartTime, lookupTimes,
			noAddressNameCounts, pageBesideDownloadsNameCount, loadedCount, slowestLoad.Round(time.Millisecond), pageBesideDownloadsLoadTime, slowestDownload.Round(time.Millisecond), slowestDone.Round(time.Millisecond),
			sdkDeviceProcessMib(highestGoTotalByteCount),
			down.QueueDropPacketCount-firstDown.QueueDropPacketCount+up.QueueDropPacketCount-firstUp.QueueDropPacketCount)
	})
}
