package perfvar

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/connect/perfvardevice"
	"golang.org/x/net/dns/dnsmessage"
)

// A page as a browser opens it: the document's name, its connection and its
// first byte, then the page's other names, each resolved and then fetched from.
type manyNamesPage struct {
	label     string
	nameCount int
	// downloads that run as the page opens
	downloadCount int
	// Of the pages with this set, the median has to start in time, and the
	// slowest is in the log. Every other page without downloads has to itself.
	medianStart bool
}

type manyNamesPageResult struct {
	// from the tap to the document's first byte, and its parts
	firstByte time.Duration
	lookup    time.Duration
	connect   time.Duration
	secure    time.Duration
	request   time.Duration
	// how long each of the other names took to resolve, sorted, and each of its
	// questions: A, AAAA and HTTPS
	nameTimes     []time.Duration
	questionTimes [3][]time.Duration
	// questions that had no answer within a second and were asked again
	askedAgainCount int
	// questions that never had an answer
	unansweredCount int
	// Names whose address never came, neither the A nor the AAAA answer, and
	// names that lacked only their HTTPS answer, which a browser does without.
	noAddressNameCount int
	noHttpsNameCount   int
	// files that never came, with those of the names without an address
	unfetchedCount int
	// From the tap until every file was there, zero for a page that lacks one,
	// and until every question and file had come or was given up.
	loaded time.Duration
	ended  time.Duration
	// how long each download beside the page took that came whole, sorted
	downloadTimes []time.Duration
}

const (
	// How the platform of the page tests sends. In production it sends with bbr,
	// which the test network's stack does not have.
	manyNamesPagePlatformCongestionControl = "cubic"
	// how many of a page's names a browser resolves and fetches from at once
	manyNamesPageOpenCount = 64
	// the file that a page loads from each of its names
	manyNamesPageFileByteCount = 8 * 1024
	// what a download beside a page fetches, and its request
	manyNamesPageDownloadByteCount = 5 * 1024 * 1024
	manyNamesPageDownloadRequest   = "GET download"
	// the request of an upload, whose data follows until its sender closes
	manyNamesPageUploadRequest = "PUT upload"
	// a page that has not loaded by then is given up
	manyNamesPagePatience = 60 * time.Second
	// What may wait for the rate of the phone's link and of an exit's, as the time
	// it takes to send. Real routers and hosts take a burst of that length. With
	// 20 ms the network's own TCP lost packets of its bursts, and a page beside
	// downloads waited for them to come again.
	manyNamesPageLinkQueue = 100 * time.Millisecond
	// The link's round trip, and what a page may take on it.
	//
	// The document needs four: its name, the connection, the TLS handshake and
	// the request. Six leave a busy host half as much again. The eight names of
	// an ordinary page took two, and up to six after a large page, when the
	// resolver's connection still has the small window that page left it. Neither
	// bound has room for the retry of a question or a connection, a second each.
	manyNamesPageRoundTripTime    = 100 * time.Millisecond
	manyNamesPageStartTime        = 6 * manyNamesPageRoundTripTime
	manyNamesPageOrdinaryNameTime = 8 * manyNamesPageRoundTripTime
	// A page of 250 names, 64 open at a time, asks 192 questions at once, nine
	// round trips of 22, and opens 250 connections at the device's 128 a
	// second, so some wait for their retry of a second. Its names took up to
	// 1.8 s and the page 5.7 to 6.1 s. While the tunnel's resolver ran 12
	// requests and each question took a token of the connections' rate, they
	// took up to 7.1 s and the page 9.3 to 10.0 s.
	manyNamesPageNameTime = 4 * time.Second
	manyNamesPageLoadTime = 8 * time.Second
	manyNamesPageHost     = "page.example"
	// the HTTPS record, which dnsmessage has no name for
	manyNamesPageHttpsType = dnsmessage.Type(65)
	manyNamesPageAddress   = "203.0.113.10:443"
)

// Asks one question as a stub resolver does: again after 1, 2, 4 and 8 seconds.
// Returns how long the answer took, how often the question was asked, zero for
// one that was never answered, and whether the answer has an address.
func askManyNamesPageQuestion(ctx context.Context, tun *clientconnect.Tun, name string, qType dnsmessage.Type, id uint16) (time.Duration, int, bool, error) {
	startTime := time.Now()
	parsedName, err := dnsmessage.NewName(name)
	if err != nil {
		return 0, 0, false, err
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	if err := builder.StartQuestions(); err != nil {
		return 0, 0, false, err
	}
	if err := builder.Question(dnsmessage.Question{Name: parsedName, Type: qType, Class: dnsmessage.ClassINET}); err != nil {
		return 0, 0, false, err
	}
	query, err := builder.Finish()
	if err != nil {
		return 0, 0, false, err
	}
	connection, err := tun.DialContext(ctx, "udp", net.JoinHostPort(clientconnect.DefaultDnsUpgradeMaskAddress, "53"))
	if err != nil {
		return 0, 0, false, err
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	response := make([]byte, 2048)
	askCount := 0
	for wait := time.Second; wait <= 8*time.Second; wait *= 2 {
		askCount += 1
		if _, err := connection.Write(query); err != nil {
			return 0, 0, false, err
		}
		if err := connection.SetReadDeadline(time.Now().Add(wait)); err != nil {
			return 0, 0, false, err
		}
		if n, err := connection.Read(response); err == nil && 12 <= n {
			return time.Since(startTime), askCount, hasManyNamesPageAddress(response[:n]), nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return time.Since(startTime), 0, false, nil
}

func hasManyNamesPageAddress(response []byte) bool {
	var message dnsmessage.Message
	if err := message.Unpack(response); err != nil {
		return false
	}
	return slices.ContainsFunc(message.Answers, func(resource dnsmessage.Resource) bool {
		return resource.Header.Type == dnsmessage.TypeA || resource.Header.Type == dnsmessage.TypeAAAA
	})
}

// Fetches one file over a connection of its own, and times its parts.
func fetchManyNamesPageFile(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config) (connect time.Duration, secure time.Duration, request time.Duration, err error) {
	connectStartTime := time.Now()
	raw, err := tun.DialContext(ctx, "tcp", manyNamesPageAddress)
	if err != nil {
		return 0, 0, 0, err
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	connect = time.Since(connectStartTime)
	secureStartTime := time.Now()
	connection := tls.Client(raw, clientTls)
	if err := connection.HandshakeContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	secure = time.Since(secureStartTime)
	requestStartTime := time.Now()
	if _, err := connection.Write([]byte("GET")); err != nil {
		return 0, 0, 0, err
	}
	file := make([]byte, manyNamesPageFileByteCount)
	if _, err := io.ReadFull(connection, file[:1]); err != nil {
		return 0, 0, 0, err
	}
	request = time.Since(requestStartTime)
	_, err = io.ReadFull(connection, file[1:])
	return connect, secure, request, err
}

// Fetches one large file over a connection of its own; begun is called with its
// first byte, or when it fails before that.
func downloadManyNamesPageFile(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config, begun func()) error {
	defer begun()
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
	if _, err := connection.Write([]byte(manyNamesPageDownloadRequest)); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, connection, 1); err != nil {
		return err
	}
	begun()
	_, err = io.CopyN(io.Discard, connection, manyNamesPageDownloadByteCount-1)
	return err
}

// Opens a page beside its downloads, once each of them runs, and returns when
// the page and the downloads have come or been given up.
func openManyNamesPageBesideDownloads(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config, page manyNamesPage, pageIndex int) (*manyNamesPageResult, error) {
	downloadCtx, cancel := context.WithTimeout(ctx, manyNamesPagePatience)
	defer cancel()
	var stateLock sync.Mutex
	downloadTimes := []time.Duration{}
	var running, downloads sync.WaitGroup
	for range page.downloadCount {
		running.Add(1)
		downloads.Add(1)
		go func() {
			defer downloads.Done()
			startTime := time.Now()
			if err := downloadManyNamesPageFile(downloadCtx, tun, clientTls, sync.OnceFunc(running.Done)); err == nil {
				stateLock.Lock()
				defer stateLock.Unlock()
				downloadTimes = append(downloadTimes, time.Since(startTime))
			}
		}()
	}
	running.Wait()
	result, err := openManyNamesPage(ctx, tun, clientTls, page, pageIndex)
	downloads.Wait()
	if err != nil {
		return nil, err
	}
	slices.Sort(downloadTimes)
	result.downloadTimes = downloadTimes
	return result, nil
}

// Opens a page, and returns when it has loaded or been given up.
func openManyNamesPage(ctx context.Context, tun *clientconnect.Tun, clientTls *tls.Config, page manyNamesPage, pageIndex int) (*manyNamesPageResult, error) {
	pageCtx, cancel := context.WithTimeout(ctx, manyNamesPagePatience)
	defer cancel()
	result := &manyNamesPageResult{}
	tapTime := time.Now()
	lookup, askCount, hasAddress, err := askManyNamesPageQuestion(pageCtx, tun, fmt.Sprintf("document-%02d.page.example.", pageIndex), dnsmessage.TypeA, uint16(1+pageIndex))
	if err != nil {
		return nil, err
	}
	if askCount == 0 {
		return nil, fmt.Errorf("the document's name was not answered in %v", lookup)
	}
	if !hasAddress {
		return nil, errors.New("the answer for the document's name has no address")
	}
	if 1 < askCount {
		result.askedAgainCount += 1
	}
	result.lookup = lookup
	result.connect, result.secure, result.request, err = fetchManyNamesPageFile(pageCtx, tun, clientTls)
	if err != nil {
		return nil, fmt.Errorf("the document did not come: %w", err)
	}
	result.firstByte = result.lookup + result.connect + result.secure + result.request

	var stateLock sync.Mutex
	open := make(chan struct{}, manyNamesPageOpenCount)
	var names sync.WaitGroup
	for nameIndex := range page.nameCount {
		open <- struct{}{}
		names.Add(1)
		go func() {
			defer names.Done()
			// the next name's turn, once this one's file is there or given up
			release := sync.OnceFunc(func() { <-open })
			defer release()
			name := fmt.Sprintf("part-%02d-%03d.page.example.", pageIndex, nameIndex)
			hasAddress, fetched, httpsAnswered := false, false, false
			var nameTime time.Duration
			var fetchOnce sync.Once
			var questions sync.WaitGroup
			for typeIndex, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, manyNamesPageHttpsType} {
				questions.Add(1)
				go func() {
					defer questions.Done()
					questionTime, askCount, answerHasAddress, err := askManyNamesPageQuestion(pageCtx, tun, name, qType, uint16(1000+3*nameIndex+typeIndex))
					func() {
						stateLock.Lock()
						defer stateLock.Unlock()
						nameTime = max(nameTime, questionTime)
						if err != nil || askCount == 0 {
							result.unansweredCount += 1
							return
						}
						result.askedAgainCount += askCount - 1
						result.questionTimes[typeIndex] = append(result.questionTimes[typeIndex], questionTime)
						hasAddress = hasAddress || answerHasAddress
						httpsAnswered = httpsAnswered || qType == manyNamesPageHttpsType
					}()
					if !answerHasAddress {
						return
					}
					// the file needs the address, and waits for no other answer
					fetchOnce.Do(func() {
						defer release()
						if _, _, _, err := fetchManyNamesPageFile(pageCtx, tun, clientTls); err != nil {
							return
						}
						stateLock.Lock()
						defer stateLock.Unlock()
						fetched = true
						result.loaded = time.Since(tapTime)
					})
				}()
			}
			questions.Wait()
			stateLock.Lock()
			defer stateLock.Unlock()
			result.nameTimes = append(result.nameTimes, nameTime)
			if !hasAddress {
				result.noAddressNameCount += 1
			} else if !httpsAnswered {
				result.noHttpsNameCount += 1
			}
			if !fetched {
				result.unfetchedCount += 1
			}
		}()
	}
	names.Wait()
	result.ended = time.Since(tapTime)
	if 0 < result.unfetchedCount {
		result.loaded = 0
	}
	slices.Sort(result.nameTimes)
	for typeIndex := range result.questionTimes {
		slices.Sort(result.questionTimes[typeIndex])
	}
	return result, nil
}

// What a page took, and what the device's transfers held after it.
func (self *manyNamesPageResult) log(t testing.TB, pageIndex int, page manyNamesPage, rootUsedByteCount int64, rootBudgetByteCount int64) {
	for typeIndex, times := range self.questionTimes {
		if 0 < len(times) {
			t.Logf("page %2d %-11s type %d: min %d median %d max %d ms", pageIndex, page.label, typeIndex, times[0].Milliseconds(), times[len(times)/2].Milliseconds(), times[len(times)-1].Milliseconds())
		}
	}
	ended := fmt.Sprintf("loaded %5d ms", self.loaded.Milliseconds())
	if self.loaded == 0 {
		ended = fmt.Sprintf("not loaded, the rest given up after %d ms", self.ended.Milliseconds())
	}
	t.Logf("page %2d %-11s first byte %5d ms (lookup %d connect %d tls %d request %d), names %3d median %5d p90 %5d max %5d ms, asked again %d, names without an address %d, without the HTTPS answer only %d, questions without an answer %d, unfetched %d, %s, root %d of %d KiB",
		pageIndex, page.label, self.firstByte.Milliseconds(), self.lookup.Milliseconds(), self.connect.Milliseconds(), self.secure.Milliseconds(), self.request.Milliseconds(),
		len(self.nameTimes), self.nameTimes[len(self.nameTimes)/2].Milliseconds(), self.nameTimes[len(self.nameTimes)*9/10].Milliseconds(), self.nameTimes[len(self.nameTimes)-1].Milliseconds(),
		self.askedAgainCount, self.noAddressNameCount, self.noHttpsNameCount, self.unansweredCount, self.unfetchedCount, ended,
		rootUsedByteCount/1024, rootBudgetByteCount/1024)
}

// What the device's process held during a page.
func logManyNamesPageDevice(t testing.TB, pageIndex int, page manyNamesPage, report *perfvardevice.Report) {
	t.Logf("page %2d %-11s the device's process: heap and stacks %.1f MiB at most, Go total %.1f MiB at most, %d collections, %d packets refused",
		pageIndex, page.label, sdkDeviceProcessMib(report.HighestByteCount), sdkDeviceProcessMib(report.HighestGoTotalByteCount), report.CollectionCount, report.RefusedPacketCount)
}

// The document's and the files' origin: a small file for each request, or a
// large one for a download's. It reads an upload to its end, and answers it if
// its sender only ended the data and still listens.
func serveManyNamesPageFiles(listener net.Listener, serverTls *tls.Config) {
	file := make([]byte, manyNamesPageFileByteCount)
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer connection.Close()
			secure := tls.Server(connection, serverTls)
			request := make([]byte, 64)
			n, err := secure.Read(request)
			if err != nil {
				return
			}
			if string(request[:n]) == manyNamesPageUploadRequest {
				if _, err := io.Copy(io.Discard, secure); err == nil {
					_, _ = secure.Write(request[:1])
				}
				return
			}
			byteCount := len(file)
			if string(request[:n]) == manyNamesPageDownloadRequest {
				byteCount = manyNamesPageDownloadByteCount
			}
			for ; 0 < byteCount; byteCount -= len(file) {
				if _, err := secure.Write(file); err != nil {
					return
				}
			}
			// until the reader has it all and closes
			_, _ = secure.Read(request)
		}()
	}
}

// A page of 250 names, as a large news page has, on a device of 32 MiB, three
// times, with ordinary pages before, right after and between. A page's start is
// what its user waits for: the document's first byte and the answers of its
// names. The device's bounds for DNS questions, their requests and new
// connections all meet in the large page. What the test holds: every name is
// answered and every file comes; every page starts within the round trips it
// needs, also the large one and the one right after it; an ordinary page asks no
// question twice; and the large page's names and files come within their times.
//
// The deterministic tests of the causes are connect's
// TestDnsPageOfManyNamesIsAnsweredWithoutARetry and
// TestMemoryTargetConcurrentReclaimsGiveWayOnce, and the sdk's
// TestDeviceLocalFlowOpenerLeavesDnsQuestionsToTheUpgradeMux.
func TestFullTunH1Sdk32PagesAroundAPageWithManyNames(t *testing.T) {
	runManyNamesPages(t, nil, manyNamesPagesInTurn())
}

// The same pages with the device in a process of its own (perfvardevice) that
// has the iOS packet tunnel's Go limit and memory policy, as an iPhone has it.
// Beside what every page is held to, no page finds the process over its memory
// limit, where the device drops new names and connections until its memory is
// back under it. How near a page comes to that limit, and how often the process
// collects its garbage for it, is in the log.
func TestFullTunH1Sdk32PagesInADeviceProcessWithIosMemory(t *testing.T) {
	runManyNamesPages(t, &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: sdk.TransportModeH1, IosMemory: true}}, manyNamesPagesInTurn())
}

// The device's process without a limit: against the pages with the device in
// the test's process, what the sockets between the two processes add.
func TestFullTunH1Sdk32PagesInADeviceProcessWithoutAMemoryLimit(t *testing.T) {
	runManyNamesPages(t, &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: sdk.TransportModeH1}}, manyNamesPagesInTurn())
}

// As TestFullTunH1Sdk32PagesInADeviceProcessWithIosMemory, with the transports
// most phones have: the device chooses its carrier.
func TestFullTunAutoSdk32PagesInADeviceProcessWithIosMemory(t *testing.T) {
	runManyNamesPages(t, &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: sdk.TransportModeAuto, IosMemory: true}}, manyNamesPagesInTurn())
}

// The page of many names while four downloads run, on a device in a process of
// its own with the iOS packet tunnel's memory, four times with ordinary pages
// between. The downloads fill the memory that the device keeps for messages it
// has received, and the page's answers and files need some of it too. What the
// test holds: every name is answered before the resolver gives up asking after
// 15 s, every file comes, and so do the downloads; the device drops no new name
// or connection for its memory; and the ordinary pages between keep their times,
// for the document's first byte their median, because a busy computer makes one
// page late now and then. How long the page takes beside the downloads is only in
// the log.
func TestFullTunH1Sdk32PagesBesideDownloadsWithIosMemory(t *testing.T) {
	pages := []manyNamesPage{{label: "ordinary", nameCount: 8, medianStart: true}}
	for range 4 {
		pages = append(pages,
			manyNamesPage{label: "beside downloads", nameCount: 250, downloadCount: 4},
			manyNamesPage{label: "ordinary", nameCount: 8, medianStart: true},
		)
	}
	runManyNamesPages(t, &sdkDeviceProcessConfig{Config: perfvardevice.Config{TransportMode: sdk.TransportModeH1, IosMemory: true}}, pages)
}

func manyNamesPagesInTurn() []manyNamesPage {
	pages := []manyNamesPage{
		{label: "ordinary", nameCount: 8},
		{label: "ordinary", nameCount: 8},
		{label: "ordinary", nameCount: 8},
	}
	for range 3 {
		pages = append(pages,
			manyNamesPage{label: "many names", nameCount: 250},
			manyNamesPage{label: "right after", nameCount: 8},
			manyNamesPage{label: "ordinary", nameCount: 8},
		)
	}
	return pages
}

// The phone's link of the page tests, the same in both directions. Loss is each
// packet's chance to be lost, drawn from the profile's fixed seed, so a run can
// be repeated. The queue is what may wait for the link's rate, as the time it
// takes to send; packets already on their way take no room in it.
func manyNamesPageAccessLink(loss float64, queue time.Duration) linkProfile {
	return newLinkProfile(50_000_000, manyNamesPageRoundTripTime*2/5, 0, loss, queue)
}

// Opens the pages one after the other, on a device in this process or, with a
// configuration, in one of its own.
func runManyNamesPages(t *testing.T, processConfig *sdkDeviceProcessConfig, pages []manyNamesPage) {
	runWithManyNamesPageFixture(t, processConfig, manyNamesPageAccessLink(0, manyNamesPageLinkQueue), func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config) {
		medianStartTimes := []time.Duration{}
		for pageIndex, page := range pages {
			result, err := openManyNamesPageBesideDownloads(fixture.ctx, fixture.appTun, clientTls, page, pageIndex)
			if err != nil {
				t.Errorf("page %d (%s): %v", pageIndex, page.label, err)
				continue
			}
			var rootUsedByteCount, rootBudgetByteCount int64
			if fixture.device != nil {
				usage := fixture.device.MemoryUsed()
				rootUsedByteCount, rootBudgetByteCount = usage.TransferRootUsedByteCount, usage.TransferRootBudgetByteCount
			} else {
				report, err := fixture.deviceProcess.report()
				if err != nil {
					t.Fatalf("page %d (%s): %v", pageIndex, page.label, err)
				}
				rootUsedByteCount, rootBudgetByteCount = report.RootUsedByteCount, report.RootBudgetByteCount
				logManyNamesPageDevice(t, pageIndex, page, report)
				if 0 < len(report.MemoryDropLines) {
					t.Errorf("page %d (%s): the device dropped new names and connections for its memory: %q", pageIndex, page.label, report.MemoryDropLines)
				}
			}
			result.log(t, pageIndex, page, rootUsedByteCount, rootBudgetByteCount)
			slowestNameTime := result.nameTimes[len(result.nameTimes)-1]
			if 0 < result.unansweredCount || 0 < result.unfetchedCount {
				t.Errorf("page %d (%s): %d questions had no answer, %d of %d names had no address and %d files did not come", pageIndex, page.label, result.unansweredCount, result.noAddressNameCount, page.nameCount, result.unfetchedCount)
			}
			if 0 < page.downloadCount {
				t.Logf("page %2d %-11s downloads: %d of %d came, in %v", pageIndex, page.label, len(result.downloadTimes), page.downloadCount, result.downloadTimes)
				if len(result.downloadTimes) < page.downloadCount {
					t.Errorf("page %d (%s): %d of %d downloads did not come in %v", pageIndex, page.label, page.downloadCount-len(result.downloadTimes), page.downloadCount, manyNamesPagePatience)
				}
				continue
			}
			if page.medianStart {
				medianStartTimes = append(medianStartTimes, result.firstByte.Round(time.Millisecond))
			} else if manyNamesPageStartTime < result.firstByte {
				t.Errorf("page %d (%s): the document's first byte took %v, want %v at most", pageIndex, page.label, result.firstByte, manyNamesPageStartTime)
			}
			if page.nameCount <= manyNamesPageOpenCount {
				if 0 < result.askedAgainCount || manyNamesPageOrdinaryNameTime < slowestNameTime {
					t.Errorf("page %d (%s): the slowest of %d names took %v and %d questions were asked again, want %v at most and none", pageIndex, page.label, page.nameCount, slowestNameTime, result.askedAgainCount, manyNamesPageOrdinaryNameTime)
				}
			} else if manyNamesPageNameTime < slowestNameTime || manyNamesPageLoadTime < result.loaded {
				t.Errorf("page %d (%s): the slowest of %d names took %v and the page %v, want %v and %v at most", pageIndex, page.label, page.nameCount, slowestNameTime, result.loaded, manyNamesPageNameTime, manyNamesPageLoadTime)
			}
		}
		if 0 < len(medianStartTimes) {
			median, slowest := medianAndSlowest(medianStartTimes)
			t.Logf("the ordinary pages' first bytes took %v, median %v (limit %v), slowest %v", medianStartTimes, median, manyNamesPageStartTime, slowest)
			if manyNamesPageStartTime < median {
				t.Errorf("the ordinary pages started late: the median first byte took %v, want %v at most", median, manyNamesPageStartTime)
			}
		}
	})
}

// The median, of an even count the slower of the two in the middle, and the
// slowest; zero for none.
func medianAndSlowest(times []time.Duration) (median time.Duration, slowest time.Duration) {
	if len(times) == 0 {
		return 0, 0
	}
	sorted := slices.Sorted(slices.Values(times))
	return sorted[len(sorted)/2], sorted[len(sorted)-1]
}

// Runs a page test on a device whose tunnel is up and whose resolver answers,
// with the pages' origin and the TLS configuration its pages are fetched with.
func runWithManyNamesPageFixture(t *testing.T, processConfig *sdkDeviceProcessConfig, accessLink linkProfile, run func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config)) {
	runWithManyNamesPageFixtureOnLinks(t, processConfig, accessLink, accessLink, run)
}

// The same on a phone whose link differs from it and to it.
func runWithManyNamesPageFixtureOnLinks(t *testing.T, processConfig *sdkDeviceProcessConfig, upLink linkProfile, downLink linkProfile, run func(t testing.TB, fixture *syntheticFastNativeFixture, clientTls *tls.Config)) {
	if testing.Short() {
		t.Skip("full native page fixture requires TestEnv services")
	}
	if processConfig != nil {
		processConfig.program = buildSdkDeviceProgram(t)
	}
	profile := initialNetworkProfiles(7919)["clean-lan"]
	profile.Name = "many-names-access"
	profile.Forward, profile.Reverse = upLink, downLink
	providerProfile := initialNetworkProfiles(7927)["clean-lan"]
	providerProfile.Forward = newLinkProfile(200_000_000, manyNamesPageRoundTripTime/10, 0, 0, manyNamesPageLinkQueue)
	providerProfile.Reverse = providerProfile.Forward
	// Phones and exits send with cubic. Unlike Linux's, this cubic's window also
	// grows while the receiver's limit holds the sender.
	profile.TcpCongestionControl, providerProfile.TcpCongestionControl = "cubic", "cubic"
	profile.PlatformTcpCongestionControl = manyNamesPagePlatformCongestionControl
	profile.PlatformSystemSockets = true
	environment := &server.TestEnv{ApplyDbMigrations: true, RerunCount: 0}
	environment.Run(t, func(t testing.TB) {
		encryption, err := choosePhoneEncryption(nil)
		if err != nil {
			t.Fatal(err)
		}
		fixture, err := newSyntheticFastNativeFixtureWithDeviceProcess(t, 32*1024*1024, profile, providerProfile, t.Cleanup, processConfig, encryption)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := fixture.close(); err != nil {
				t.Error(err)
			}
		}()
		serverTls, clientTls, err := syntheticFastOwnedDohTls([]net.IP{net.IPv4(203, 0, 113, 10)}, []string{manyNamesPageHost})
		if err != nil {
			t.Fatal(err)
		}
		serverTls, clientTls = serverTls.Clone(), clientTls.Clone()
		serverTls.NextProtos, clientTls.NextProtos = nil, nil
		clientTls.ServerName = manyNamesPageHost
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		go serveManyNamesPageFiles(listener, serverTls)
		fixture.stateLock.Lock()
		fixture.originPorts[0] = listener.Addr().(*net.TCPAddr).Port
		fixture.stateLock.Unlock()
		fixture.ownedDoh.servePages(manyNamesPageHost+".", [4]byte{203, 0, 113, 10})
		select {
		case <-fixture.ownedDoh.answered:
		case <-time.After(30 * time.Second):
			t.Fatal("the tunnel's resolver answered nothing in 30 s")
		}
		defer fixture.exitChecks.log(t, fixture.deviceProcess.exitCheckLog(), time.Now())
		run(t, fixture, clientTls)
	})
}
