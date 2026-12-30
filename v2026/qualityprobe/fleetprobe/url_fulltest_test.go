package fleetprobe

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// A tunnel whose provider carries a download and answers the speed test, or
// does neither, on the test's clock.
type fullTestTunnel struct {
	*fakeTunnel
	// what a download gets; nil answers with the whole part, 64 KiB each 50 ms
	downloadErr    error
	downloadStatus int
	// the whole part is there at once
	downloadAtOnce bool
	speedTestErr   error
	// what the turn did, in order
	calls []string
}

func (self *fullTestTunnel) HttpClientForHosts(timeout time.Duration, hosts []string) *http.Client {
	self.hosts = hosts
	return &http.Client{Transport: self}
}

func (self *fullTestTunnel) RoundTrip(request *http.Request) (*http.Response, error) {
	self.calls = append(self.calls, "download "+request.URL.Hostname())
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	if self.downloadErr != nil {
		return nil, self.downloadErr
	}
	status := self.downloadStatus
	if status == 0 {
		status = http.StatusPartialContent
	}
	body := io.Reader(pacedBody{})
	if self.downloadAtOnce {
		body = io.LimitReader(zeros{}, 1<<30)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
}

type zeros struct{}

func (self zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type pacedBody struct{}

func (self pacedBody) Read(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * 50 * time.Millisecond / (64 * 1024))
	return len(p), nil
}

func (self *fullTestTunnel) DialSpeedTest(ctx context.Context, address string) (net.Conn, error) {
	self.calls = append(self.calls, "speed test")
	if addrPort, err := netip.ParseAddrPort(address); err != nil || !speedtest.InRange(addrPort.Addr()) {
		return nil, errors.New("not a speed test address")
	}
	if self.speedTestErr != nil {
		return nil, self.speedTestErr
	}
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		if _, err := http.ReadRequest(bufio.NewReader(server)); err == nil {
			io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\np")
		}
	}()
	return client, nil
}

func newFullTestTunnel() *fullTestTunnel {
	lost, lose := context.WithCancelCause(context.Background())
	return &fullTestTunnel{fakeTunnel: &fakeTunnel{lost: lost, lose: lose}}
}

func fullTestPool() *egresshealth.Pool {
	pool := *smallPool()
	pool.Downloads = []download.Target{{Name: "file", Url: "https://files.example/big.iso", ByteCount: download.MinTargetByteCount}}
	return &pool
}

func passedUrlResult() *egresshealth.Result {
	return &egresshealth.Result{Total: 1, OkCount: 1, UrlProbeEvidence: &egresshealth.UrlProbeEvidence{}}
}

// What each way a full test can go is stored as: a provider's own failure as
// one, and everything of the prober's or the site's as saying nothing about
// the provider. The outcome of the turn is never changed.
func TestUrlProbeFullTest(t *testing.T) {
	timeout := context.DeadlineExceeded
	for _, c := range []struct {
		name   string
		change func(tunnel *fullTestTunnel, result *egresshealth.Result)
		pool   *egresshealth.Pool
		// what is left of the turn's budget; 0 is enough
		left      time.Duration
		stalled   bool
		ended     bool
		download  download.Outcome
		speedTest speedtest.Outcome
		calls     []string
		none      bool
		// of the download and of the speed test
		reasons [2]string
	}{
		{name: "both", download: download.OutcomeMeasured, speedTest: speedtest.OutcomeServed, calls: []string{"download files.example", "speed test"}},
		{name: "a later leg failed", change: func(_ *fullTestTunnel, result *egresshealth.Result) {
			result.OkCount = 0
			result.UrlProbeEvidence.H3 = &egresshealth.UrlProbeH3Evidence{}
		}, download: download.OutcomeMeasured, speedTest: speedtest.OutcomeServed, calls: []string{"download files.example", "speed test"}},
		{name: "the page failed", change: func(_ *fullTestTunnel, result *egresshealth.Result) { result.OkCount = 0 }, none: true},
		{name: "not measured", change: func(_ *fullTestTunnel, result *egresshealth.Result) { result.OkCount, result.Total = 0, 0 }, none: true},
		{name: "no speed test", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) {
			tunnel.speedTestErr = errors.New("connection was refused")
		}, download: download.OutcomeMeasured, speedTest: speedtest.OutcomeRefused, calls: []string{"download files.example", "speed test"}},
		{name: "no answer is asked twice", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.speedTestErr = timeout },
			download: download.OutcomeMeasured, speedTest: speedtest.OutcomeNoAnswer, calls: []string{"download files.example", "speed test", "speed test"}},
		{name: "no download", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.downloadErr = errors.New("reset") },
			download: download.OutcomeFailed, speedTest: speedtest.OutcomeServed, calls: []string{"download files.example", "speed test"}},
		{name: "the site refused", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.downloadStatus = http.StatusForbidden },
			download: download.OutcomeRefusedBySite, speedTest: speedtest.OutcomeServed, calls: []string{"download files.example", "speed test"}},
		{name: "the tunnel is gone", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) {
			tunnel.downloadErr, tunnel.speedTestErr = errors.New("reset"), speedtest.ErrPathGone
			tunnel.lose(errors.New("gone"))
		}, download: download.OutcomeNotTested, speedTest: speedtest.OutcomeNotTested, calls: []string{"download files.example", "speed test"},
			reasons: [2]string{"path_gone", "path_gone"}},
		{name: "the body is there at once", change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.downloadAtOnce = true },
			download: download.OutcomeNotTested, speedTest: speedtest.OutcomeServed, calls: []string{"download files.example", "speed test"},
			reasons: [2]string{"one_piece", ""}},
		{name: "the turn ends", ended: true, change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.speedTestErr = timeout },
			download: download.OutcomeNotTested, speedTest: speedtest.OutcomeNotTested, calls: []string{"download files.example", "speed test"},
			reasons: [2]string{"turn_ended", "turn_ended"}},
		{name: "a stall takes the figure and the failure", stalled: true, change: func(tunnel *fullTestTunnel, _ *egresshealth.Result) { tunnel.speedTestErr = timeout },
			download: download.OutcomeNotTested, speedTest: speedtest.OutcomeNotTested, calls: []string{"download files.example", "speed test", "speed test"},
			reasons: [2]string{"stalled", "stalled"}},
		{name: "no time left", left: time.Second, download: download.OutcomeNotTested, speedTest: speedtest.OutcomeNotTested, reasons: [2]string{"no_time", "no_time"}},
		{name: "no file", pool: smallPool(), download: download.OutcomeNotTested, speedTest: speedtest.OutcomeServed, calls: []string{"speed test"}, reasons: [2]string{"no_file", ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tunnel, result := newFullTestTunnel(), passedUrlResult()
				defer tunnel.Close()
				if c.change != nil {
					c.change(tunnel, result)
				}
				pool := c.pool
				if pool == nil {
					pool = fullTestPool()
				}
				fullTest := newUrlProbeFullTest(pool, func(time.Time, time.Time) bool { return c.stalled })
				path, err := openProbePath(t.Context(), func(context.Context) (probeTunnel, error) { return tunnel, nil }, fullTest.hosts(), time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				left := c.left
				if left == 0 {
					left = fullTest.budget()
				}
				okCount, total := result.OkCount, result.Total
				startTime := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if c.ended {
					cancel()
				}
				fullTest.measure(ctx, path, result, startTime.Add(left))
				if elapsed := time.Since(startTime); fullTest.budget() < elapsed {
					t.Errorf("took %s of %s", elapsed, fullTest.budget())
				}
				if result.OkCount != okCount || result.Total != total {
					t.Errorf("the outcome changed: %d of %d", result.OkCount, result.Total)
				}
				if !slices.Equal(tunnel.calls, c.calls) {
					t.Errorf("calls %q, want %q", tunnel.calls, c.calls)
				}
				evidence := result.UrlProbeEvidence.FullTest
				if c.none {
					if evidence != nil {
						t.Errorf("evidence %+v of a turn whose page did not pass", evidence)
					}
					return
				}
				if evidence == nil || evidence.Download.Outcome != c.download || evidence.SpeedTest.Outcome != c.speedTest {
					t.Fatalf("evidence %+v, want %s and %s", evidence, c.download, c.speedTest)
				}
				if reasons := [2]string{evidence.Download.Reason, evidence.SpeedTest.Reason}; reasons != c.reasons {
					t.Errorf("reasons %q, want %q", reasons, c.reasons)
				}
				if (0 < evidence.Download.BitsPerSecond) != (c.download == download.OutcomeMeasured) {
					t.Errorf("a %s download at %f", evidence.Download.Outcome, evidence.Download.BitsPerSecond)
				}
			})
		})
	}
}

// What a full test may add to a turn: a passed turn takes seconds of its
// budget, so the test fits beside it, and it never extends the budget a
// claim's lease counts on.
func TestUrlProbeFullTestBudget(t *testing.T) {
	budget := newUrlProbeFullTest(fullTestPool(), nil).budget()
	options := EgressHealthOptions(45*time.Second, false)
	options.UrlProbe = true
	if budget != 21*time.Second || options.RunBudget(1) < 5*budget {
		t.Fatalf("a full test takes up to %s of a turn's %s", budget, options.RunBudget(1))
	}
}

// Only a URL turn the claim marks may dial a download's site, and it may dial
// the one it drew alone.
func TestFullTestTurnReachesTheTunnel(t *testing.T) {
	pool := fullTestPool()
	pool.Downloads = append(pool.Downloads, download.Target{Name: "file2", Url: "https://other.example/big.iso", ByteCount: download.MinTargetByteCount})
	for range 16 {
		hosts := newUrlProbeFullTest(pool, nil).hosts()
		if len(hosts) != 1 || !strings.HasSuffix(hosts[0], ".example") {
			t.Fatalf("a turn may dial %q", hosts)
		}
	}
	providers := ProvidersFromDue([]ingest.DueProvider{{ClientId: "a", FullTest: true}, {ClientId: "b"}})
	if !providers[0].FullTest || providers[1].FullTest {
		t.Fatalf("marked turns %+v", providers)
	}
}
