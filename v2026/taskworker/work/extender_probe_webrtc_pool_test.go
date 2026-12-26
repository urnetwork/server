package work

// The uptime pass's webrtc pool (ExtenderProbeSettings): the addresses
// accepted on the webrtc carrier alone are probed on a pool sized to their
// number, beside the pool of every other address, so a pass in which every
// probe waits out its address budget still ends inside the cadence. The pass
// runs against the churn tests' in-memory store (extender_probe_churn_test.go)
// on the bubble's clock, so a probe that waits out its 15 s budget does so at
// once and to the instant, with no database and no network.

import (
	"context"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// The webrtc pool's size and the worst case it gives, at the defaults: the
// fewest workers that end a pass whose every probe waits out its 15 s budget
// within four minutes, never fewer than the other pool's 16 and never more
// than 256. Past what 256 workers fit, the worst case grows instead.
func TestExtenderProbeWebRtcConcurrencySizing(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	for _, c := range []struct {
		webRtcCount     int
		concurrency     int
		worstCaseRounds int
	}{
		{webRtcCount: 0, concurrency: 16, worstCaseRounds: 0},
		{webRtcCount: 1, concurrency: 16, worstCaseRounds: 1},
		{webRtcCount: 200, concurrency: 16, worstCaseRounds: 13},
		{webRtcCount: 256, concurrency: 16, worstCaseRounds: 16},
		{webRtcCount: 257, concurrency: 17, worstCaseRounds: 16},
		{webRtcCount: 1000, concurrency: 63, worstCaseRounds: 16},
		{webRtcCount: 4000, concurrency: 250, worstCaseRounds: 16},
		{webRtcCount: 4096, concurrency: 256, worstCaseRounds: 16},
		{webRtcCount: 4097, concurrency: 256, worstCaseRounds: 17},
		{webRtcCount: 10000, concurrency: 256, worstCaseRounds: 40},
	} {
		concurrency := settings.webRtcConcurrency(c.webRtcCount, ExtenderProbeAddressTimeout)
		worstCase := extenderProbeWorstCaseDuration(c.webRtcCount, concurrency, ExtenderProbeAddressTimeout)
		if concurrency != c.concurrency || worstCase != time.Duration(c.worstCaseRounds)*ExtenderProbeAddressTimeout {
			t.Errorf("%d addresses: %d at once taking %s at worst, want %d taking %d rounds",
				c.webRtcCount, concurrency, worstCase, c.concurrency, c.worstCaseRounds)
		}
	}

	// settings that probe one at a time, and a pass time below one budget
	narrow := &ExtenderProbeSettings{
		Concurrency:          0,
		WebRtcPassTimeout:    time.Second,
		MaxWebRtcConcurrency: 0,
	}
	if concurrency := narrow.webRtcConcurrency(100, ExtenderProbeAddressTimeout); concurrency != 1 {
		t.Errorf("non-positive bounds gave %d at once, want one", concurrency)
	}
	short := DefaultExtenderProbeSettings()
	short.WebRtcPassTimeout = time.Second
	if concurrency := short.webRtcConcurrency(100, ExtenderProbeAddressTimeout); concurrency != 100 {
		t.Errorf("a pass time below one address budget gave %d at once for 100 addresses, want 100", concurrency)
	}
}

// The activation and the uptime probe agree on the cap: at the activation's
// cap (controller ExtenderActivateSettings.MaxWebRtcOnlyAddresses), which
// counts the addresses this pool probes, the webrtc pool fits a pass whose
// every probe waits out its budget within its pass time, inside the cadence
// and the pass's probe window, without reaching past its bound. A cap raised
// past what the pool's bound fits fails here.
func TestExtenderProbeWebRtcPoolCoversTheActivationCap(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	addressCount := controller.DefaultExtenderActivateSettings().MaxWebRtcOnlyAddresses
	concurrency := settings.webRtcConcurrency(addressCount, ExtenderProbeAddressTimeout)
	worstCase := extenderProbeWorstCaseDuration(addressCount, concurrency, ExtenderProbeAddressTimeout)
	if settings.WebRtcPassTimeout < worstCase || settings.MaxWebRtcConcurrency < concurrency {
		t.Fatalf("at the cap of %d addresses, %d workers take %s at worst, past the pass time %s",
			addressCount, concurrency, worstCase, settings.WebRtcPassTimeout)
	}
	if ExtenderProbeTimeout <= settings.WebRtcPassTimeout || ExtenderProbeMaxTime-ExtenderProbeRecordReserve < settings.WebRtcPassTimeout {
		t.Fatalf("the webrtc pass time %s is not inside the cadence %s and the probe window %s",
			settings.WebRtcPassTimeout, ExtenderProbeTimeout, ExtenderProbeMaxTime-ExtenderProbeRecordReserve)
	}
	connect.AssertEqual(t, addressCount, 4000)
	connect.AssertEqual(t, concurrency, 250)
}

// Adds one active extender of its own network to the store, with an address
// on each family given, both listing carriers, at documentation addresses.
func addTestWebRtcPoolExtender(store *testChurnStore, index int, carriers []string, ipVersions ...int) {
	store.stateLock.Lock()
	defer store.stateLock.Unlock()
	extender := &testChurnExtender{
		extenderId: server.NewId(),
		networkId:  server.NewId(),
		publicKey:  []byte(fmt.Sprintf("extender-public-key-pool-%06d", index)),
		active:     true,
		addresses:  map[int]*testChurnAddress{},
		carriers:   carriers,
	}
	documentationPrefixes := [][3]byte{{192, 0, 2}, {198, 51, 100}, {203, 0, 113}}
	for _, ipVersion := range ipVersions {
		prefix := documentationPrefixes[index%len(documentationPrefixes)]
		ip := netip.AddrFrom4([4]byte{prefix[0], prefix[1], prefix[2], byte(1 + index%250)})
		if ipVersion == 6 {
			ip = netip.MustParseAddr(fmt.Sprintf("2001:db8:7::%x", index))
		}
		extender.addresses[ipVersion] = &testChurnAddress{
			ipVersion:    ipVersion,
			ip:           ip,
			activateTime: testExtenderChurnStart,
			active:       true,
		}
	}
	store.order = append(store.order, extender.extenderId)
	store.extenders[extender.extenderId] = extender
}

// The worst-case pass at 100, 500 and 2,000 extenders on webrtc alone, each
// with an address on both families, beside 200 tcp addresses: every probe
// waits out its 15 s budget. The pass probes every address once and ends
// inside the five-minute cadence, the webrtc pool at the size that fits its
// four minutes -- 16, 63 and 250 at once -- and the tcp pool at its 16 at the
// same time, so the pass takes the longer of the two, not their sum. Before,
// every address shared 16 workers: at 100 extenders such a pass took six
// minutes and a quarter, at 2,000 it stopped starting probes at the eight-minute
// probe window with most addresses unprobed.
func TestExtenderProbeWorstCasePassFitsTheCadence(t *testing.T) {
	const tcpExtenderCount = 100
	tcpAddressCount := 2 * tcpExtenderCount
	settings := DefaultExtenderProbeSettings()
	for _, c := range []struct {
		webRtcExtenderCount int
		webRtcConcurrency   int
	}{
		{webRtcExtenderCount: 100, webRtcConcurrency: 16},
		{webRtcExtenderCount: 500, webRtcConcurrency: 63},
		{webRtcExtenderCount: 2000, webRtcConcurrency: 250},
	} {
		webRtcAddressCount := 2 * c.webRtcExtenderCount
		world := newTestChurnWorld(t)
		for i := range tcpExtenderCount {
			addTestWebRtcPoolExtender(world.store, i, []string{connect.ExtenderCarrierTcp}, 4, 6)
		}
		for i := range c.webRtcExtenderCount {
			addTestWebRtcPoolExtender(world.store, tcpExtenderCount+i, []string{connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic}, 4, 6)
		}

		// the real dispatch over the address's carriers, with each path
		// waiting out the address's budget
		world.restoreProbeDispatch(t)
		stateLock := sync.Mutex{}
		probed := map[string]int{}
		inFlight := map[string]int{}
		maxInFlight := map[string]int{}
		maxTotalInFlight := 0
		waitOut := func(ctx context.Context, path string) error {
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				probed[path] += 1
				inFlight[path] += 1
				maxInFlight[path] = max(maxInFlight[path], inFlight[path])
				maxTotalInFlight = max(maxTotalInFlight, inFlight[connect.ExtenderCarrierTcp]+inFlight[connect.ExtenderCarrierWebRtc])
			}()
			<-ctx.Done()
			stateLock.Lock()
			defer stateLock.Unlock()
			inFlight[path] -= 1
			return ctx.Err()
		}
		stubTestUptimePaths(t,
			func(ctx context.Context, target *model.NetworkExtenderProbeTarget, serverName string, destinationHost string) error {
				return waitOut(ctx, connect.ExtenderCarrierTcp)
			},
			func(ctx context.Context, target *model.NetworkExtenderProbeTarget, destinationHost string) error {
				return waitOut(ctx, connect.ExtenderCarrierWebRtc)
			},
		)

		var result *ExtenderProbeResult
		var elapsed time.Duration
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			result = world.pass()
			elapsed = time.Since(start)
		})

		webRtcWorstCase := extenderProbeWorstCaseDuration(webRtcAddressCount, c.webRtcConcurrency, ExtenderProbeAddressTimeout)
		tcpWorstCase := extenderProbeWorstCaseDuration(tcpAddressCount, settings.Concurrency, ExtenderProbeAddressTimeout)
		if ExtenderProbeTimeout <= elapsed || settings.WebRtcPassTimeout < elapsed || elapsed != max(webRtcWorstCase, tcpWorstCase) {
			t.Errorf("%d extenders on webrtc alone: the worst-case pass took %s, want %s, inside the %s cadence",
				c.webRtcExtenderCount, elapsed, max(webRtcWorstCase, tcpWorstCase), ExtenderProbeTimeout)
		}
		if probed[connect.ExtenderCarrierWebRtc] != webRtcAddressCount || probed[connect.ExtenderCarrierTcp] != tcpAddressCount {
			t.Errorf("%d extenders on webrtc alone: probed %d webrtc and %d tcp addresses, want %d and %d",
				c.webRtcExtenderCount, probed[connect.ExtenderCarrierWebRtc], probed[connect.ExtenderCarrierTcp], webRtcAddressCount, tcpAddressCount)
		}
		if maxInFlight[connect.ExtenderCarrierWebRtc] != c.webRtcConcurrency || maxInFlight[connect.ExtenderCarrierTcp] != settings.Concurrency ||
			maxTotalInFlight != c.webRtcConcurrency+settings.Concurrency {
			t.Errorf("%d extenders on webrtc alone: at most %d webrtc and %d tcp probes at once, %d together, want %d and %d at the same time",
				c.webRtcExtenderCount, maxInFlight[connect.ExtenderCarrierWebRtc], maxInFlight[connect.ExtenderCarrierTcp], maxTotalInFlight,
				c.webRtcConcurrency, settings.Concurrency)
		}
		if result.Probed != webRtcAddressCount+tcpAddressCount || result.WebRtcOnlyProbed != webRtcAddressCount || result.WebRtcConcurrency != c.webRtcConcurrency {
			t.Errorf("%d extenders on webrtc alone: result %+v", c.webRtcExtenderCount, result)
		}
	}
}

// Undoes the churn world's prober for the length of the test, so a pass
// dispatches each address over its carriers (probeExtenderAddress) to the
// path probes.
func (self *testChurnWorld) restoreProbeDispatch(t testing.TB) {
	t.Helper()
	previous := probeExtenderAddress
	probeExtenderAddress = defaultProbeExtenderAddress
	t.Cleanup(func() {
		probeExtenderAddress = previous
	})
}

// Replaces the two path probes for the length of the test.
func stubTestUptimePaths(
	t testing.TB,
	tcp func(ctx context.Context, target *model.NetworkExtenderProbeTarget, serverName string, destinationHost string) error,
	webRtc func(ctx context.Context, target *model.NetworkExtenderProbeTarget, destinationHost string) error,
) {
	t.Helper()
	previousTcp := probeExtenderTcpAddress
	previousWebRtc := probeExtenderWebRtcAddress
	probeExtenderTcpAddress = tcp
	probeExtenderWebRtcAddress = webRtc
	t.Cleanup(func() {
		probeExtenderTcpAddress = previousTcp
		probeExtenderWebRtcAddress = previousWebRtc
	})
}

// The production dispatch, captured before any test replaces it.
var defaultProbeExtenderAddress = probeExtenderAddress

// Root cause: the pass warned whenever its webrtc probes, every one failing,
// would outlast WebRtcPassTimeout, four minutes. That is the size the pool is
// fitted to, not a limit: a pass with more runs on into its probe window,
// eight minutes, its active addresses first, and loses nothing. On
// 2026-12-13 the warning fired on every pass, and a pass that did leave
// addresses unprobed at the end of its window would have said no more than
// one that left none. The pass warns when its webrtc probes, every one failing, would
// outlast the window, and when the window ended with addresses unprobed.
func TestExtenderProbeWebRtcWarnsOnlyOnARealOverrun(t *testing.T) {
	// each probe fails once 14 s have passed, a second short of its budget,
	// so the rounds of the pool never end on the window's end
	failSlowly := func(target *model.NetworkExtenderProbeTarget) error {
		time.Sleep(ExtenderProbeAddressTimeout - time.Second)
		return errTestChurnExtenderDown
	}
	answerAtOnce := func(target *model.NetworkExtenderProbeTarget) error {
		return nil
	}
	for _, c := range []struct {
		name         string
		addressCount int
		answer       func(target *model.NetworkExtenderProbeTarget) error
		unprobed     int
		// a part of each warning line, in order
		warnings []string
	}{
		{
			// the most a pass carried on 2026-12-13: 27 rounds of 256 at
			// worst, 6m45s, inside the window
			name:         "6,700 that fail",
			addressCount: 6700,
			answer:       failSlowly,
		},
		{
			// 36 rounds at worst, 9m0s, past the window, which ends once 35
			// rounds of 14 s have started
			name:         "9,216 that fail",
			addressCount: 9216,
			answer:       failSlowly,
			unprobed:     9216 - 35*256,
			warnings:     []string{"9216 addresses on webrtc alone", "256 addresses unprobed, 256 of them active and 256 on webrtc alone"},
		},
		{
			// past the window only if every one failed
			name:         "9,216 that answer",
			addressCount: 9216,
			answer:       answerAtOnce,
			warnings:     []string{"9216 addresses on webrtc alone"},
		},
	} {
		world := newTestChurnWorld(t)
		for i := range c.addressCount {
			addTestWebRtcPoolExtender(world.store, i, testRecoveryWebRtcCarriers, 4)
		}
		world.setAnswer(c.answer)
		var result *ExtenderProbeResult
		warnings := captureExtenderProbeWarnings(t, func() {
			synctest.Test(t, func(t *testing.T) {
				result = world.pass()
			})
		})
		t.Logf("%s: %d unprobed, warnings %q", c.name, result.Unprobed, warnings)
		if result.Unprobed != c.unprobed {
			t.Errorf("%s: the pass left %d addresses unprobed, want %d", c.name, result.Unprobed, c.unprobed)
		}
		if len(warnings) != len(c.warnings) {
			t.Errorf("%s: the pass warned %d times, want %d: %q", c.name, len(warnings), len(c.warnings), warnings)
			continue
		}
		for i, warning := range warnings {
			if !strings.Contains(warning, c.warnings[i]) {
				t.Errorf("%s: warning %q does not say %q", c.name, warning, c.warnings[i])
			}
		}
	}
}

// The prober's warning lines that run writes. glog writes to stderr in
// tests (server initGlog's -logtostderr, set here too for the run) and writes
// synchronously, so every line is in once run returns. The descriptor is
// redirected rather than os.Stderr, so writers on other goroutines keep their
// file. Under go test -json, os.Stderr is os.Stdout, descriptor 1.
func captureExtenderProbeWarnings(t *testing.T, run func()) []string {
	t.Helper()
	logToStderr := flag.Lookup("logtostderr")
	if logToStderr == nil {
		t.Fatal("glog's -logtostderr flag is not registered")
	}
	previousLogToStderr := logToStderr.Value.String()
	if err := logToStderr.Value.Set("true"); err != nil {
		t.Fatal(err)
	}
	defer logToStderr.Value.Set(previousLogToStderr)

	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	descriptor := 2
	if os.Stderr == os.Stdout {
		descriptor = 1
	}
	original, err := unix.Dup(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(capture.Fd()), descriptor); err != nil {
		unix.Close(original)
		t.Fatal(err)
	}
	func() {
		defer func() {
			// restore first, so a failing run still reports to the real stderr
			if err := unix.Dup2(original, descriptor); err != nil {
				t.Errorf("restore stderr: %v", err)
			}
			unix.Close(original)
		}()
		run()
	}()
	captured, err := os.ReadFile(capture.Name())
	if err != nil {
		t.Fatal(err)
	}
	warnings := []string{}
	for _, line := range strings.Split(string(captured), "\n") {
		// a glog warning line starts with its severity
		if strings.HasPrefix(line, "W") && strings.Contains(line, "[extenderprobe]") {
			warnings = append(warnings, line)
		}
	}
	return warnings
}
