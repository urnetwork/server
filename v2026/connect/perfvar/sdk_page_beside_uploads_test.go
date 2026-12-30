package perfvar

import (
	"context"
	"crypto/tls"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026/connect/perfvardevice"
)

// A user opens a page while another app of the phone uploads, as a photo backup
// does. The page's questions, its connections and its requests leave by the link
// that the upload fills.
const (
	// The longest a user may look at an empty page beside an upload: from the tap
	// to the document's first byte, for the median of a run's pages.
	pageBesideUploadsStartTime = 2 * time.Second
	// The median and the slowest answer of a page's names, each for the median
	// page of a run. All the questions share the full line's queue with the upload.
	pageBesideUploadsNameTime        = 3500 * time.Millisecond
	pageBesideUploadsSlowestNameTime = 5500 * time.Millisecond
	// a page loads from this many names, as an ordinary large page does
	pageBesideUploadsNameCount = 48
	pageBesideUploadsPageCount = 4
	// how long the upload has run before the first page, and between two
	pageBesideUploadsQuietTime = 4 * time.Second
	// The phone's link: a slow one from the phone, as at home or on a train.
	pageBesideUploadsUpBitRate   = 2_000_000
	pageBesideUploadsDownBitRate = 20_000_000
	// what may wait for the rate of the slow link, as the time it takes to send
	pageBesideUploadsLinkQueue = 200 * time.Millisecond
	// other rows for a comparison: "RATE" in bits per second, "RATE,UPLOADS"
	pageBesideUploadsRowEnv = "PERFVAR_PAGE_BESIDE_UPLOADS_ROW"

	// The longest that the median download beside four uploads may take. Alone it
	// takes about 3 s; it waits for the acknowledgements that share the slow link
	// with the uploads.
	downloadBesideUploadsTime  = 12 * time.Second
	downloadBesideUploadsCount = 4

	// The longest that the slowest photo beside an upload may take, from the tap to
	// the server's answer. It takes several round trips, for its connection and while
	// its tcp grows, and each waits in front of the full line. So it is well above the
	// half second that the line needs for the photo alone, and the slowest one of a run
	// took up to 4 s. Behind an upload that has filled all that the device lets wait,
	// the photo takes more than 5 s. The median
	// one would not do: such an upload may stall, and the photos after that have the
	// line to themselves and are quick.
	photoBesideUploadsTime      = 5 * time.Second
	photoBesideUploadsByteCount = 100 * 1024
	photoBesideUploadsCount     = 4
	// how long the upload has run before the first photo
	photoBesideUploadsRunTime = 20 * time.Second
	// a photo that has no answer by then is given up
	photoBesideUploadsPatience = 90 * time.Second
)

// Uploads until the context ends. sent counts what the app handed over, and
// longestWait the longest that one piece of it waited.
func uploadBesideManyNamesPages(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config, sent *atomic.Int64, longestWait *atomic.Int64) error {
	raw, err := tun.DialContext(ctx, "tcp", manyNamesPageAddress)
	if err != nil {
		return err
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	connection := tls.Client(raw, clientTls)
	if err := connection.HandshakeContext(ctx); err != nil {
		return err
	}
	if _, err := connection.Write([]byte(manyNamesPageUploadRequest)); err != nil {
		return err
	}
	piece := make([]byte, 16*1024)
	for {
		startTime := time.Now()
		n, err := connection.Write(piece)
		sent.Add(int64(n))
		if wait := int64(time.Since(startTime)); longestWait.Load() < wait {
			longestWait.Store(wait)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Runs uploads that fill the phone's slow link, on a phone's memory limit of
// 32 MiB, and beside them what run does. The log has what the uploads got.
func runBesideUploads(t *testing.T, transportMode sdk.TransportMode, uploadCount int, run func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config)) {
	upBitRate := int64(pageBesideUploadsUpBitRate)
	if row := os.Getenv(pageBesideUploadsRowEnv); row != "" {
		rate, uploads, found := strings.Cut(row, ",")
		var err error
		if upBitRate, err = strconv.ParseInt(rate, 10, 64); err != nil {
			t.Fatal(err)
		}
		if found {
			if uploadCount, err = strconv.Atoi(uploads); err != nil {
				t.Fatal(err)
			}
		}
	}
	upLink := newLinkProfile(upBitRate, manyNamesPageRoundTripTime*2/5, 0, 0, pageBesideUploadsLinkQueue)
	// A slow line is slow from its first packet on. The profile's own burst would
	// let half a second of it through at once.
	upLink.BurstByteCount = upLink.OuterMtu
	downLink := newLinkProfile(pageBesideUploadsDownBitRate, manyNamesPageRoundTripTime*2/5, 0, 0, manyNamesPageLinkQueue)
	processConfig := &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: transportMode, IosMemory: true, OneExit: true}}
	runWithManyNamesPageFixtureOnLinks(t, processConfig, upLink, downLink, func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		uploadCtx, cancel := context.WithCancel(fixture.ctx)
		var sent, longestWait atomic.Int64
		uploadErrs := make([]error, uploadCount)
		var uploads sync.WaitGroup
		for uploadIndex := range uploadCount {
			uploads.Add(1)
			go func() {
				defer uploads.Done()
				uploadErrs[uploadIndex] = uploadBesideManyNamesPages(uploadCtx, fixture.appTun, clientTls, &sent, &longestWait)
			}()
		}
		defer uploads.Wait()
		defer cancel()
		_, firstUp := phoneLinkSnapshots(t, fixture)
		app := fixture.appTun.Stats().TCP
		firstSent, firstAgain, firstTimeouts := app.SegmentsSent.Value(), app.Retransmits.Value(), app.Timeouts.Value()
		uploadStartTime := time.Now()
		run(t, fixture, clientTls)
		uploadTime := time.Since(uploadStartTime)
		_, up := phoneLinkSnapshots(t, fixture)
		sentByteCount := sent.Load()
		cancel()
		uploads.Wait()
		for uploadIndex, err := range uploadErrs {
			if err != nil {
				t.Errorf("upload %d ended: %v", uploadIndex, err)
			}
		}
		t.Logf("%d uploads at %.1f Mbit/s up handed over %.2f Mbit/s, a piece waited %v at most; the phone's link carried %.2f Mbit/s and dropped %d packets",
			uploadCount, float64(upBitRate)/1e6, float64(sentByteCount)*8/uploadTime.Seconds()/1e6, time.Duration(longestWait.Load()).Round(time.Millisecond),
			float64(up.DeliveredByteCount-firstUp.DeliveredByteCount)*8/uploadTime.Seconds()/1e6, up.QueueDropPacketCount-firstUp.QueueDropPacketCount)
		t.Logf("the apps' connections sent %d segments, %d of them again, and had %d timeouts",
			app.SegmentsSent.Value()-firstSent, app.Retransmits.Value()-firstAgain, app.Timeouts.Value()-firstTimeouts)
	})
}

func waitBesideUploads(t testing.TB, fixture *syntheticFastNativeFixture, quietTime time.Duration) {
	select {
	case <-fixture.ctx.Done():
		t.Fatal(fixture.ctx.Err())
	case <-time.After(quietTime):
	}
}

// Four pages of 48 names, one after the other, while one upload fills the
// phone's slow link. What the test holds: every name has its address and every
// file comes; the median page starts within pageBesideUploadsStartTime; and the
// names of the median page are answered within pageBesideUploadsNameTime for its
// median name and pageBesideUploadsSlowestNameTime for its slowest.
func TestFullTunH1Sdk32PagesBesideAnUpload(t *testing.T) {
	runBesideUploads(t, sdk.TransportModeH1, 1, func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		startTimes, nameTimes, slowestNameTimes := []time.Duration{}, []time.Duration{}, []time.Duration{}
		for pageIndex := range pageBesideUploadsPageCount {
			waitBesideUploads(t, fixture, pageBesideUploadsQuietTime)
			page := manyNamesPage{label: "beside upload", nameCount: pageBesideUploadsNameCount}
			_, upBefore := phoneLinkSnapshots(t, fixture)
			pageStartTime := time.Now()
			result, err := openManyNamesPageBesideDownloads(fixture.ctx, fixture.appTun, clientTls, page, pageIndex)
			pageTime := time.Since(pageStartTime)
			_, up := phoneLinkSnapshots(t, fixture)
			if err != nil {
				t.Errorf("page %d (%s): %v", pageIndex, page.label, err)
				continue
			}
			report, err := fixture.deviceProcess.report()
			if err != nil {
				t.Fatalf("page %d (%s): %v", pageIndex, page.label, err)
			}
			logManyNamesPageDevice(t, pageIndex, page, report)
			result.log(t, pageIndex, page, report.RootUsedByteCount, report.RootBudgetByteCount)
			t.Logf("page %2d %-11s the phone's link carried %.2f Mbit/s from the phone, %d packets dropped by its full queue",
				pageIndex, page.label, float64(up.DeliveredByteCount-upBefore.DeliveredByteCount)*8/pageTime.Seconds()/1e6, up.QueueDropPacketCount-upBefore.QueueDropPacketCount)
			if 0 < result.noAddressNameCount || 0 < result.unfetchedCount {
				t.Errorf("page %d (%s): %d of %d names had no address and %d files did not come", pageIndex, page.label, result.noAddressNameCount, page.nameCount, result.unfetchedCount)
			}
			startTimes = append(startTimes, result.firstByte.Round(time.Millisecond))
			nameTimes = append(nameTimes, result.nameTimes[len(result.nameTimes)/2].Round(time.Millisecond))
			slowestNameTimes = append(slowestNameTimes, result.nameTimes[len(result.nameTimes)-1].Round(time.Millisecond))
		}
		if len(startTimes) == 0 {
			return
		}
		medianStart, slowestStart := medianAndSlowest(startTimes)
		medianName, _ := medianAndSlowest(nameTimes)
		medianSlowestName, slowestName := medianAndSlowest(slowestNameTimes)
		t.Logf("%d pages: the first bytes took %v, median %v (limit %v), slowest %v; the names' medians %v (limit %v for the median page), their slowest %v (limit %v for the median page), at most %v",
			len(startTimes), startTimes, medianStart, pageBesideUploadsStartTime, slowestStart,
			nameTimes, pageBesideUploadsNameTime, slowestNameTimes, pageBesideUploadsSlowestNameTime, slowestName)
		if pageBesideUploadsStartTime < medianStart {
			t.Errorf("the pages started late: the median first byte took %v, want %v at most", medianStart, pageBesideUploadsStartTime)
		}
		if pageBesideUploadsNameTime < medianName {
			t.Errorf("the pages' names came late: the median page's median name took %v, want %v at most", medianName, pageBesideUploadsNameTime)
		}
		if pageBesideUploadsSlowestNameTime < medianSlowestName {
			t.Errorf("the pages' last names came late: the median page's slowest took %v, want %v at most", medianSlowestName, pageBesideUploadsSlowestNameTime)
		}
	})
}

// Four downloads, one after the other, while four uploads fill the phone's slow
// link. What the test holds: every download comes, and the median one within
// downloadBesideUploadsTime.
func TestFullTunH1Sdk32DownloadsBesideFourUploads(t *testing.T) {
	runBesideUploads(t, sdk.TransportModeH1, 4, func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		downloadTimes := []time.Duration{}
		for downloadIndex := range downloadBesideUploadsCount {
			waitBesideUploads(t, fixture, pageBesideUploadsQuietTime)
			ctx, cancel := context.WithTimeout(fixture.ctx, manyNamesPagePatience)
			startTime := time.Now()
			err := downloadManyNamesPageFile(ctx, fixture.appTun, clientTls, func() {})
			cancel()
			if err != nil {
				t.Errorf("download %d did not come within %v: %v", downloadIndex, manyNamesPagePatience, err)
				continue
			}
			downloadTimes = append(downloadTimes, time.Since(startTime).Round(time.Millisecond))
		}
		if len(downloadTimes) == 0 {
			return
		}
		median, slowest := medianAndSlowest(downloadTimes)
		t.Logf("%d downloads took %v, median %v (limit %v), slowest %v", len(downloadTimes), downloadTimes, median, downloadBesideUploadsTime, slowest)
		if downloadBesideUploadsTime < median {
			t.Errorf("the downloads came late: the median one took %v, want %v at most", median, downloadBesideUploadsTime)
		}
	})
}

// Sends one photo over a connection of its own, as an app does. Returns how long
// its connection took, and how long it was until the server had it all and
// answered.
func sendPhotoBesideUploads(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config) (connected time.Duration, answered time.Duration, err error) {
	startTime := time.Now()
	raw, err := tun.DialContext(ctx, "tcp", manyNamesPageAddress)
	if err != nil {
		return 0, 0, err
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	connection := tls.Client(raw, clientTls)
	if err := connection.HandshakeContext(ctx); err != nil {
		return 0, 0, err
	}
	connected = time.Since(startTime)
	if _, err := connection.Write([]byte(manyNamesPageUploadRequest)); err != nil {
		return connected, 0, err
	}
	if _, err := connection.Write(make([]byte, photoBesideUploadsByteCount)); err != nil {
		return connected, 0, err
	}
	if err := connection.CloseWrite(); err != nil {
		return connected, 0, err
	}
	var answer [1]byte
	if _, err := connection.Read(answer[:]); err != nil {
		return connected, 0, err
	}
	return connected, time.Since(startTime), nil
}

// Four photos, one after the other, while an upload that has run for a while
// fills the phone's slow link, on the carrier that a phone chooses itself. What
// the test holds: every photo gets its answer, and the slowest one within
// photoBesideUploadsTime. The device here has no limit on the apps' packets that it
// holds, which a phone has (sdk mobile_packet_pressure.go).
func TestFullTunAutoSdk32PhotosBesideAnUpload(t *testing.T) {
	runBesideUploads(t, sdk.TransportModeAuto, 1, func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		connectTimes, photoTimes := []time.Duration{}, []time.Duration{}
		quietTime := photoBesideUploadsRunTime
		for photoIndex := range photoBesideUploadsCount {
			waitBesideUploads(t, fixture, quietTime)
			quietTime = pageBesideUploadsQuietTime
			ctx, cancel := context.WithTimeout(fixture.ctx, photoBesideUploadsPatience)
			connected, answered, err := sendPhotoBesideUploads(ctx, fixture.appTun, clientTls)
			cancel()
			if err != nil {
				t.Errorf("photo %d had no answer within %v: %v", photoIndex, photoBesideUploadsPatience, err)
				continue
			}
			connectTimes = append(connectTimes, connected.Round(time.Millisecond))
			photoTimes = append(photoTimes, answered.Round(time.Millisecond))
		}
		if report, err := fixture.deviceProcess.report(); err != nil {
			t.Error(err)
		} else {
			t.Logf("the device refused %d of the apps' packets", report.RefusedPacketCount)
		}
		if len(photoTimes) == 0 {
			return
		}
		median, slowest := medianAndSlowest(photoTimes)
		t.Logf("%d photos took %v, median %v, slowest %v (limit %v); their connections took %v of it", len(photoTimes), photoTimes, median, slowest, photoBesideUploadsTime, connectTimes)
		if photoBesideUploadsTime < slowest {
			t.Errorf("the photos took long: the slowest one took %v, want %v at most", slowest, photoBesideUploadsTime)
		}
	})
}
