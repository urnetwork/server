//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-5: what the broker's own metrics say of the tunnels a device opened through it, to the seller of a model, to
// NVIDIA's attestation service and to a new enclave's setup address. The first two are one kind and the third another,
// and nothing in the registry says which host, address, seller, network, device or enclave it was, or what passed.
//
// The setup address is a stand-in on both sides: the broker's orchestrator admits none yet (ENC-M14-18's held part), so
// computetest's allowlist admits it, and the far end is a script instead of an enclave's sshd.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	noticeTunnelPrefix  = "urnetwork_compute_tunnel_"
	noticeTunnelOpened  = noticeTunnelPrefix + "opened_total"
	noticeTunnelRefused = noticeTunnelPrefix + "refused_total"
	noticeTunnelBytes   = noticeTunnelPrefix + "bytes"
	noticeTunnelSeconds = noticeTunnelPrefix + "seconds"
	// The enclave's setup address, and a host the policy names nowhere.
	noticeSetupHost    = "203.0.113.77"
	noticeSetupPort    = 22
	noticeUnlistedHost = "unlisted-evidence.example"
	// What the setup session sends each way: unlike each other, so the directions cannot be mistaken.
	noticeSetupUpByteCount   = 4_321
	noticeSetupDownByteCount = 98_765
)

// What the broker did at one far end.
type noticeTunnelEnd struct {
	dialCount     int
	upByteCount   int64
	downByteCount int64
}

// The broker's way out: the seller's and NVIDIA's services on their own network, and the setup address on a listener of
// the case. It counts, by far end, what the broker dialed, wrote and read, which the metrics are held against. Safe for
// concurrent use.
type noticeTunnelDialer struct {
	net          *computetest.FakeEvidenceNet
	setupAddress netip.AddrPort
	setupServer  string

	stateLock sync.Mutex
	hosts     map[netip.Addr]string
	ends      map[string]*noticeTunnelEnd
}

var _ computeservice.ComputeTunnelDialer = (*noticeTunnelDialer)(nil)

// See computeservice.ComputeTunnelDialer.
func (self *noticeTunnelDialer) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	addresses, err := self.net.Resolve(ctx, host)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, address := range addresses {
		self.hosts[address] = host
	}
	return addresses, err
}

// See computeservice.ComputeTunnelDialer.
func (self *noticeTunnelDialer) Dial(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	var conn net.Conn
	var err error
	if address == self.setupAddress {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", self.setupServer)
	} else {
		conn, err = self.net.Dial(ctx, address)
	}
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	name := address.String()
	if host, ok := self.hosts[address.Addr()]; ok {
		name = host
	}
	if self.ends[name] == nil {
		self.ends[name] = &noticeTunnelEnd{}
	}
	self.ends[name].dialCount += 1
	return &noticeTunnelConn{Conn: conn, dialer: self, end: self.ends[name]}, nil
}

// What the broker has done at the far end name so far.
func (self *noticeTunnelDialer) end(name string) noticeTunnelEnd {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ends[name] == nil {
		return noticeTunnelEnd{}
	}
	return *self.ends[name]
}

// Every address the broker was given for a name.
func (self *noticeTunnelDialer) addresses() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	addresses := []string{}
	for address := range self.hosts {
		addresses = append(addresses, address.String())
	}
	return addresses
}

// One of the broker's connections, its bytes counted.
type noticeTunnelConn struct {
	net.Conn
	dialer *noticeTunnelDialer
	end    *noticeTunnelEnd
}

// Counts the bytes that came down the tunnel.
func (self *noticeTunnelConn) Read(data []byte) (int, error) {
	n, err := self.Conn.Read(data)
	self.dialer.stateLock.Lock()
	defer self.dialer.stateLock.Unlock()
	self.end.downByteCount += int64(n)
	return n, err
}

// Counts the bytes that went up the tunnel.
func (self *noticeTunnelConn) Write(data []byte) (int, error) {
	n, err := self.Conn.Write(data)
	self.dialer.stateLock.Lock()
	defer self.dialer.stateLock.Unlock()
	self.end.upByteCount += int64(n)
	return n, err
}

// The setup address's far end: takes the whole of what the device sends, then answers with the whole of its script, for
// each connection. The answer is what it took.
func newNoticeSetupServer(t testing.TB, script []byte) (string, <-chan []byte) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	taken := make(chan []byte, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				body := make([]byte, noticeSetupUpByteCount)
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
				taken <- body
				if _, err := conn.Write(script); err != nil {
					return
				}
				// the device hangs up
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	return listener.Addr().String(), taken
}

// count bytes that hold canary over and over.
func noticeSessionBytes(canary string, count int) []byte {
	return bytes.Repeat([]byte(canary), count/len(canary)+1)[:count]
}

// The tunnel's series on the process's registry, each by its family, its labels and, of a histogram, its part. The
// families, their label names and the labels' values are each the closed set, so a series with a third kind or a label
// that says more fails here.
func readNoticeTunnelMetrics(t testing.TB) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{"evidence", "setup"}
	labels := map[string]map[string][]string{
		noticeTunnelOpened:  {"kind": kinds},
		noticeTunnelBytes:   {"kind": kinds, "direction": {"down", "up"}},
		noticeTunnelSeconds: {"kind": kinds},
		noticeTunnelRefused: {"reason": {"target", "host", "allowlist_unknown", "handshake", "rate", "concurrent", "dial"}},
	}
	values := map[string]float64{}
	for _, family := range families {
		name := family.GetName()
		if !strings.HasPrefix(name, noticeTunnelPrefix) {
			continue
		}
		allowed, ok := labels[name]
		if !ok {
			t.Errorf("the tunnel has a family %s nobody named", name)
			continue
		}
		for _, metric := range family.GetMetric() {
			series := []string{}
			for _, label := range metric.GetLabel() {
				if !slices.Contains(allowed[label.GetName()], label.GetValue()) {
					t.Errorf("%s carries %s=%q", name, label.GetName(), label.GetValue())
				}
				series = append(series, label.GetName()+"="+label.GetValue())
			}
			if len(series) != len(allowed) {
				t.Errorf("%s carries the labels %v, wanted %v", name, series, slices.Sorted(maps.Keys(allowed)))
			}
			slices.Sort(series)
			key := name + " " + strings.Join(series, " ")
			if metric.GetCounter() != nil {
				if metric.GetCounter().GetExemplar() != nil {
					t.Errorf("%s names one request as its example", key)
				}
				values[key] = metric.GetCounter().GetValue()
				continue
			}
			histogram := metric.GetHistogram()
			if histogram == nil {
				t.Errorf("%s is neither a count nor a histogram", key)
				continue
			}
			for _, bucket := range histogram.GetBucket() {
				if bucket.GetExemplar() != nil {
					t.Errorf("%s names one tunnel as its example", key)
				}
			}
			values[key+" count"] = float64(histogram.GetSampleCount())
			values[key+" sum"] = histogram.GetSampleSum()
		}
	}
	return values
}

// How much each tunnel series rose since earlier, once every tunnel the broker opened since has ended: a tunnel's bytes
// and seconds are counted then.
func awaitNoticeTunnelRise(t testing.TB, ctx context.Context, earlier map[string]float64) map[string]float64 {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	read := func() map[string]float64 {
		rise := map[string]float64{}
		for key, value := range readNoticeTunnelMetrics(t) {
			if value != earlier[key] {
				rise[key] = value - earlier[key]
			}
		}
		return rise
	}
	for {
		rise := read()
		open := 0.0
		for _, kind := range []string{"evidence", "setup"} {
			open += rise[noticeTunnelOpened+" kind="+kind] - rise[noticeTunnelSeconds+" kind="+kind+" count"]
		}
		if open == 0 {
			// one read gathers the families one after another, and a tunnel's seconds are counted last: the next read has the
			// bytes that the first may have passed just before they were counted
			return read()
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%v tunnels never ended: %v", open, rise)
		}
	}
}

// The series that rose are those of one kind alone, with as many tunnels as the broker dialed far ends, each counted
// once in each family and direction.
func requireNoticeTunnelKind(t testing.TB, what string, rise map[string]float64, kind string, tunnelCount int) {
	t.Helper()
	want := map[string]float64{noticeTunnelOpened + " kind=" + kind: float64(tunnelCount), noticeTunnelSeconds + " kind=" + kind + " count": float64(tunnelCount)}
	for _, direction := range []string{"up", "down"} {
		want[noticeTunnelBytes+" direction="+direction+" kind="+kind+" count"] = float64(tunnelCount)
	}
	got := map[string]float64{}
	for key, value := range rise {
		if !strings.HasSuffix(key, " sum") {
			got[key] = value
		} else if !strings.HasSuffix(key, "kind="+kind+" sum") {
			t.Errorf("%s moved %s by %v", what, key, value)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s moved %v, wanted %v", what, got, want)
	}
}

// See INTEGRATION.md, NOTICE-5.
func TestE2eUserNotice5(t *testing.T) {
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	// the broker's tunnel opens NVIDIA's service at its one fixed name, which this world's own network answers
	evidence.NrasHost = nras.Hostname()
	setupAddress := netip.AddrPortFrom(netip.MustParseAddr(noticeSetupHost), noticeSetupPort)
	dialer := &noticeTunnelDialer{setupAddress: setupAddress, hosts: map[netip.Addr]string{}, ends: map[string]*noticeTunnelEnd{}}
	allowlist := computetest.NewFakeSetupAllowlist()
	var closing *caseClose
	runUserTeeCaseOf(t, "NOTICE-5", &userTeeWorldArgs{
		Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, GpuModel: "h100", Evidence: evidence,
		Close: func(made *caseClose) {
			closing = made
			leaveUserTeeChecks(closing, userTeeRecorded)
		},
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.SessionClaimRenewAfter = 16 * time.Hour
		},
		Deps: func(world *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
			if dialer.net == nil {
				dialer.net = world.seller.net
			}
			deps.TunnelDialer, deps.TunnelAllowlist = dialer, allowlist
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		capture := sidecartest.NewPrivacyCapture()
		promptCanary, answerCanary := capture.CanaryText("notice-5 prompt"), capture.CanaryText("notice-5 answer")
		upCanary, downCanary := capture.CanaryText("notice-5 setup command"), capture.CanaryText("notice-5 setup report")
		var taken <-chan []byte
		dialer.setupServer, taken = newNoticeSetupServer(world.t, noticeSessionBytes(downCanary, noticeSetupDownByteCount))

		// the policy pins a machine of one GPU too, which NVIDIA is asked about
		world.listGpuMachines(&userTeeGpuState{name: "pinned", gpus: 1})
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			world.seller.evidence.ApplyGpuPolicy(policy)
			for _, profile := range policy.Provider(world.seller.service.Slug()).Profiles {
				if 0 < profile.GpuCount {
					profile.GpuTopology = "single"
					profile.GpuDriverMin = "570.86.15"
					profile.GpuVbiosReleases = []*sidecar.ComputePolicyGpuVbiosRelease{{Version: "97.00.88.00.0f", Release: "1.8.0"}}
				}
			}
		})
		dana := world.addPerson(ctx, "user-notice-5-dana")
		if err := dana.running.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: world.seller.net}, world.seller.net.RootCAs()); err != nil {
			world.t.Fatal(err)
		}
		sellerHost, nvidiaHost := world.seller.service.ApiHost(), nras.Hostname()

		// Step 1, the first evidence host: her agent's call reads the seller's machines there.
		world.listGpuMachines(&userTeeGpuState{name: "plain"})
		start := awaitNoticeTunnelRise(world.t, ctx, nil)
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, promptCanary+": file the lease.", answerCanary+": filed.", userTeeRegion)
		rise := awaitNoticeTunnelRise(world.t, ctx, start)
		seller := dialer.end(sellerHost)
		if seller.dialCount == 0 || dialer.end(nvidiaHost).dialCount != 0 {
			world.t.Fatalf("her first call opened %d tunnels to the seller and %d to NVIDIA, wanted some and none", seller.dialCount, dialer.end(nvidiaHost).dialCount)
		}
		requireNoticeTunnelKind(world.t, "the seller's host", rise, "evidence", seller.dialCount)
		requireNoticeEvidenceBytes(world.t, "the seller's host", rise, seller)
		world.cutAt(ctx, 0, 3, dana)

		// The second: a machine with a GPU, which her device asks NVIDIA about and refuses.
		middle := awaitNoticeTunnelRise(world.t, ctx, nil)
		asking := dana.newAgent("asking", userTeeModel, sidecar.HarnessHedgeOff)
		dana.requireGpuRefused(ctx, asking, &userTeeGpuState{
			name: "debug", gpus: 1, fault: computetest.FakeGpuFaultDebug, asked: true, claims: []string{"dbgstat"}, check: sidecar.AttestCheckGpu,
		})
		rise = awaitNoticeTunnelRise(world.t, ctx, middle)
		nvidia, sellerAgain := dialer.end(nvidiaHost), dialer.end(sellerHost)
		if nvidia.dialCount == 0 {
			world.t.Fatal("her device never asked NVIDIA about the GPU")
		}
		both := noticeTunnelEnd{
			dialCount:     nvidia.dialCount + sellerAgain.dialCount - seller.dialCount,
			upByteCount:   nvidia.upByteCount + sellerAgain.upByteCount - seller.upByteCount,
			downByteCount: nvidia.downByteCount + sellerAgain.downByteCount - seller.downByteCount,
		}
		requireNoticeTunnelKind(world.t, "both evidence hosts", rise, "evidence", both.dialCount)
		requireNoticeEvidenceBytes(world.t, "both evidence hosts", rise, both)
		world.cutAt(ctx, 1, 3, dana)

		// The setup host, for her network's enclave alone: a kind of its own, its bytes by direction to the byte.
		before := awaitNoticeTunnelRise(world.t, ctx, nil)
		enclaveId := sidecar.NewId()
		vm := &computeservice.ComputeVm{VmId: "notice-5-vm-canary", SetupHost: noticeSetupHost, SetupPort: noticeSetupPort}
		if err := allowlist.Admit(dana.running.Identity().NetworkId, enclaveId, vm); err != nil {
			world.t.Fatal(err)
		}
		tunnel, err := dana.running.AttestTunnel()
		if err != nil {
			world.t.Fatal(err)
		}
		setupStarted := time.Now()
		conn, err := tunnel.DialRaw(ctx, setupAddress.String())
		if err != nil {
			world.t.Fatalf("her device could not reach her enclave's setup address: %v", err)
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		command := noticeSessionBytes(upCanary, noticeSetupUpByteCount)
		if _, err := conn.Write(command); err != nil {
			world.t.Fatal(err)
		}
		report := make([]byte, noticeSetupDownByteCount)
		if _, err := io.ReadFull(conn, report); err != nil {
			world.t.Fatal(err)
		}
		conn.Close()
		if !bytes.Equal(<-taken, command) || !bytes.Equal(report, noticeSessionBytes(downCanary, noticeSetupDownByteCount)) {
			world.t.Fatal("the tunnel changed the setup session's bytes")
		}
		rise = awaitNoticeTunnelRise(world.t, ctx, before)
		requireNoticeTunnelKind(world.t, "the setup host", rise, "setup", 1)
		up, down := rise[noticeTunnelBytes+" direction=up kind=setup sum"], rise[noticeTunnelBytes+" direction=down kind=setup sum"]
		if up != noticeSetupUpByteCount || down != noticeSetupDownByteCount {
			world.t.Errorf("the setup session is counted %v bytes up and %v down, wanted %d and %d", up, down, noticeSetupUpByteCount, noticeSetupDownByteCount)
		}
		if seconds := rise[noticeTunnelSeconds+" kind=setup sum"]; seconds <= 0 || time.Since(setupStarted).Seconds() < seconds {
			world.t.Errorf("the setup session lasted %v s by the metrics and at most %v by her clock", seconds, time.Since(setupStarted).Seconds())
		}

		// A host nobody allowed, and the setup address once the enclave is past its setup: counted refused, by a reason
		// that says neither.
		after := awaitNoticeTunnelRise(world.t, ctx, nil)
		allowlist.Withdraw(vm)
		for _, target := range []string{noticeUnlistedHost + ":443", setupAddress.String()} {
			refused := &sidecar.ComputeServiceError{}
			if conn, err := tunnel.DialRaw(ctx, target); err == nil {
				conn.Close()
				world.t.Errorf("the broker opened a tunnel to %s", target)
			} else if !errors.As(err, &refused) || refused.Code != string(computeservice.ComputeRefusalTunnelRefused) {
				world.t.Errorf("the broker refused %s with %v", target, err)
			}
		}
		if rise, want := awaitNoticeTunnelRise(world.t, ctx, after), map[string]float64{noticeTunnelRefused + " reason=host": 2}; !maps.Equal(rise, want) {
			world.t.Errorf("the two refusals moved %v, wanted %v", rise, want)
		}
		world.cutAt(ctx, 2, 3, dana)

		// Step 2: the whole registry, as an operator's dashboard reads it, holds none of what the tunnels were for.
		identity := dana.running.Identity()
		for label, value := range map[string]string{
			"the seller's host": sellerHost, "NVIDIA's host": nvidiaHost, "the setup address": noticeSetupHost,
			"the refused host": noticeUnlistedHost, "the enclave's VM": vm.VmId, "the far end's own address": dialer.setupServer,
		} {
			capture.Forbid(label, []byte(value))
		}
		for _, address := range dialer.addresses() {
			capture.Forbid("an evidence host's address", []byte(address))
		}
		for label, id := range map[string]sidecar.Id{"her network": identity.NetworkId, "her device": identity.SidecarId, "her enclave": enclaveId} {
			capture.Forbid(label, id[:])
			capture.Forbid(label, []byte(id.String()))
		}
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			world.t.Fatal(err)
		}
		for _, family := range families {
			text := family.String()
			capture.Add(sidecartest.PrivacyClassMetric, family.GetName(), []byte(text))
			// other families may count by seller or model, as the broker's balances do; a tunnel's may not
			for _, name := range []string{userTeeSlug, userTeeModelPart, userTeeModelId, "nvidia"} {
				if strings.HasPrefix(family.GetName(), noticeTunnelPrefix) && strings.Contains(strings.ToLower(text), name) {
					world.t.Errorf("%s says %s: %s", family.GetName(), name, text)
				}
			}
		}
		if capture.ItemCount(sidecartest.PrivacyClassMetric) == 0 {
			world.t.Fatal("the registry is empty")
		}
		for _, finding := range capture.Scan() {
			world.t.Errorf("the metrics hold %s as %s, in %s", finding.Needle, finding.Form, finding.Source)
		}
		readNoticeTunnelMetrics(world.t)

		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 1 {
			world.t.Errorf("the record holds %d model calls, wanted the one answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		// the metrics' own scan is above: here the wire, the stores and the logs hold neither her prompt nor its answer
		world.requirePrivate(map[string]string{"NOTICE-5 prompt": promptCanary, "NOTICE-5 answer": answerCanary})
		closing.Screens().Says(userTeeLaptop, userTeeView, answerCanary+": filed.", string(sidecar.InferErrorTeeUnverified))
	})
}

// The evidence kind's bytes are those that passed at the hosts: all the broker wrote to them, and what it read from
// them, less what a device that had its answer no longer took.
func requireNoticeEvidenceBytes(t testing.TB, what string, rise map[string]float64, end noticeTunnelEnd) {
	t.Helper()
	up, down := rise[noticeTunnelBytes+" direction=up kind=evidence sum"], rise[noticeTunnelBytes+" direction=down kind=evidence sum"]
	if up != float64(end.upByteCount) || down <= 0 || float64(end.downByteCount) < down {
		t.Errorf("%s: %v bytes counted up and %v down, wanted %d and at most %d", what, up, down, end.upByteCount, end.downByteCount)
	}
	if up == down {
		t.Errorf("%s: %v bytes each way tell no direction", what, up)
	}
}
