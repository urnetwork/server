// Package perfvardevice is the SDK device of a perfvar page test in a process of
// its own (program), as a phone's tunnel extension has it, so that what the
// device's memory limits read is the device's memory. In one process with the
// platform, the providers and the browser, the process holds three to five times
// the packet tunnel's limit, and a test there can show neither what the device
// drops when memory is short nor what its garbage collections cost. perfvar's
// test binary itself holds 12 MiB before it does anything, so the program links
// only the device.
//
// The test's process keeps the platform, the providers, the emulated links, the
// resolver and the application's tun. A unix socket joins the two, one
// connection for each of:
//   - the control: the device's configuration, then the readings of each page;
//   - the application's packets, in SendPacketBatch's framing, both ways;
//   - each of the device's dials to the platform and its API, which the test's
//     process makes from the device's emulated access interface. It answers with
//     a TCP socket of the system, whose other end it holds.
//
// The program opens no socket but these: on Linux the system refuses it every
// socket of the network (refuseNetworkSockets).
package perfvardevice

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"
)

const (
	// a batch of SendPacketBatch at most
	maxBatchByteCount = 96 * 1024
	// how often the process's memory is read, as the device reads it at most
	// every 10 ms
	sampleInterval = 5 * time.Millisecond
)

// The packet tunnel's memory on iOS: the Go limit its app sets, and the policy
// the sdk gives an iOS device (sdk applyIosDeviceLocalSettings). What else a phone
// runs is on as well (sdk SetPhoneRuntimeForTesting): the collection after 15 quiet
// seconds (sdk idle_memory.go) and the limit on the apps' packets that the device
// holds (sdk mobile_packet_pressure.go). Missing here are the brake's thresholds on
// iOS's own count of the process's memory, and how many addresses and names the
// device keeps of a block action and of a dns lookup.
const (
	iosPacketTunnelSoftLimitByteCount    = 32 * 1024 * 1024
	iosPacketTunnelReserveByteCount      = 14 * 1024 * 1024
	iosPacketTunnelSendSequenceByteCount = 50 * 1024
	iosPacketTunnelBlockActionCount      = 256
	// the sdk collects on a phone once the heap has grown by a quarter
	// (gcPercentForPlatform), elsewhere once it has doubled
	iosPacketTunnelGcPercent = 25
)

// A dial made by the test's process, which the program has through a TCP socket of the
// system (ReceiveSocket): what connect asks of such a socket and sets on it, it asks and
// sets here too (connect.TcpSocketRoom). The addresses are the dial's own.
type dialConn struct {
	net.Conn
	localAddress  net.Addr
	remoteAddress net.Addr
}

// The system's socket, where connect looks for it.
func (self *dialConn) NetConn() net.Conn { return self.Conn }

func (self *dialConn) LocalAddr() net.Addr  { return self.localAddress }
func (self *dialConn) RemoteAddr() net.Addr { return self.remoteAddress }

func openConn(ctx context.Context, socketPath string, hello *Hello) (net.Conn, error) {
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, err
	}
	if err := WriteLine(connection, hello); err != nil {
		connection.Close()
		return nil, err
	}
	return connection, nil
}

func dialThroughTest(ctx context.Context, socketPath string, network string, address string) (net.Conn, error) {
	connection, err := openConn(ctx, socketPath, &Hello{Kind: KindDial, Network: network, Address: address})
	if err != nil {
		return nil, err
	}
	// a dial given up ends here and in the test's process
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	var result DialResult
	if err := ReadLine(connection, &result); err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	local, err := netip.ParseAddrPort(result.LocalAddress)
	if err != nil {
		return nil, err
	}
	remote, err := netip.ParseAddrPort(result.RemoteAddress)
	if err != nil {
		return nil, err
	}
	socket, err := ReceiveSocket(connection)
	if err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	return &dialConn{Conn: socket, localAddress: net.TCPAddrFromAddrPort(local), remoteAddress: net.TCPAddrFromAddrPort(remote)}, nil
}

// The device's log, and the lines that say it drops new flows for its memory
// (sdk device_local_flow_drop_log.go).
type dropLogger struct {
	connect.Logger
	stateLock sync.Mutex
	dropLines []string
}

func (self *dropLogger) Infof(format string, args ...any) {
	if strings.HasPrefix(format, "[memory]new flows ") {
		self.stateLock.Lock()
		self.dropLines = append(self.dropLines, strings.TrimSpace(fmt.Sprintf(format, args...)))
		self.stateLock.Unlock()
	}
	self.Logger.Infof(format, args...)
}

func (self *dropLogger) takeDropLines() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	lines := self.dropLines
	self.dropLines = nil
	return lines
}

// The highest of the process's memory between two reports.
type memorySampler struct {
	highestByteCount        atomic.Int64
	highestGoTotalByteCount atomic.Int64
	collectionCount         uint64
}

func (self *memorySampler) run(ctx context.Context) {
	samples := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	raise := func(highest *atomic.Int64, byteCount int64) {
		for {
			last := highest.Load()
			if byteCount <= last || highest.CompareAndSwap(last, byteCount) {
				return
			}
		}
	}
	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		raise(&self.highestByteCount, int64(connect.ReadProcessHeapAndStackByteCount()))
		metrics.Read(samples)
		raise(&self.highestGoTotalByteCount, int64(samples[0].Value.Uint64()-samples[1].Value.Uint64()))
	}
}

func (self *memorySampler) take(report *Report) {
	report.HighestByteCount = self.highestByteCount.Swap(0)
	report.HighestGoTotalByteCount = self.highestGoTotalByteCount.Swap(0)
	samples := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(samples)
	count := samples[0].Value.Uint64()
	report.CollectionCount, self.collectionCount = count-self.collectionCount, count
}

// Run is the program: one device until the test's process ends the control.
// Returns the exit status.
func Run(socketPath string) int {
	runtime.GC()
	idleByteCount := int64(connect.ReadProcessHeapAndStackByteCount())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	control, err := openConn(ctx, socketPath, &Hello{Kind: KindControl})
	if err != nil {
		fmt.Fprintf(os.Stderr, "the device's process: %v\n", err)
		return 1
	}
	defer control.Close()
	if err := serve(ctx, socketPath, control, idleByteCount); err != nil {
		_ = WriteLine(control, &Report{Error: err.Error(), IdleByteCount: idleByteCount})
		return 1
	}
	return 0
}

func serve(ctx context.Context, socketPath string, control net.Conn, idleByteCount int64) error {
	var config Config
	if err := ReadLine(control, &config); err != nil {
		return err
	}
	if err := refuseNetworkSockets(config.TransportMode); err != nil {
		return err
	}
	if connect.MemoryBudget() != 0 {
		return errors.New("the device's process already has a memory limit")
	}
	settings := sdk.DefaultLowMemoryDeviceLocalSettings()
	if config.IosMemory {
		debug.SetGCPercent(iosPacketTunnelGcPercent)
		// before the limit, which starts the collection
		defer sdk.SetPhoneRuntimeForTesting(sdk.SetPhoneRuntimeForTesting(true))
		sdk.SetMemoryLimit(iosPacketTunnelSoftLimitByteCount)
		// built again under the limit, as the extension builds them
		settings = sdk.DefaultLowMemoryDeviceLocalSettings()
		settings.RuntimeSoftLimitByteCount = iosPacketTunnelSoftLimitByteCount
		settings.RuntimeReserveByteCount = iosPacketTunnelReserveByteCount
		settings.SendSequenceMemoryByteCount = iosPacketTunnelSendSequenceByteCount
		settings.BlockActionWindowMaxCount = iosPacketTunnelBlockActionCount
	}
	log := &dropLogger{Logger: connect.DefaultLogger()}
	settings.ClientSettings.Log = log

	providerIds := []connect.Id{}
	for _, text := range config.ProviderIds {
		providerId, err := connect.ParseId(text)
		if err != nil {
			return err
		}
		providerIds = append(providerIds, providerId)
	}
	if config.QualityCount < 0 || len(providerIds) < config.QualityCount {
		return fmt.Errorf("%d quality providers of %d", config.QualityCount, len(providerIds))
	}
	platformRoots, err := certificateRoots(config.PlatformCertificate)
	if err != nil {
		return err
	}
	resolverRoots, err := certificateRoots(config.ResolverCertificate)
	if err != nil {
		return err
	}
	// the pause between new connections stays the app's, so that a start takes
	// as long as on a phone
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategySettings.ConnectSettings.TlsConfig = &tls.Config{RootCAs: platformRoots, MinVersion: tls.VersionTLS13}
	strategySettings.ConnectSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(dialCtx context.Context, network string, address string) (net.Conn, error) {
			return dialThroughTest(dialCtx, socketPath, network, address)
		},
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			return nil, errors.New("the device's process has no datagram path")
		},
	}
	strategy := connect.NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	space := sdk.NewNetworkSpaceWithUrls(ctx, config.ApiUrl, config.PlatformUrl, SpaceSettings(connect.DefaultClientStrategySettings(), strategy))
	defer space.Close()
	resolverSettings := connect.DefaultUpgradeMuxSettings()
	resolverSettings.Dns.Resolver.TlsConfig = &tls.Config{RootCAs: resolverRoots}
	pageOrigin := net.ParseIP(config.PageOrigin)
	var discovery connect.NetworkProviderDiscovery = &PoolDiscovery{ProviderIds: providerIds, QualityCount: config.QualityCount, Base: &ApiDiscovery{Strategy: strategy, ApiUrl: config.ApiUrl}}
	oneExit := &oneExitDiscovery{base: discovery}
	if config.OneExit {
		if len(providerIds) != 1 || config.QualityCount != 1 {
			return fmt.Errorf("one exit needs one quality provider, not %d of %d", config.QualityCount, len(providerIds))
		}
		discovery = oneExit
	}
	device, err := NewConsumerDevice(space, settings, config.ByJwt, config.TransportMode, config.PostQuantumEncryption, discovery,
		func(ip net.IP, port int, protocol connect.IpProtocol) bool {
			return port == 443 && protocol == connect.IpProtocolTcp && ip.Equal(pageOrigin)
		}, resolverSettings)
	if err != nil {
		return err
	}
	defer device.Close()
	oneExit.device.Store(device)
	tunAddresses := []netip.Addr{}
	for _, text := range config.TunAddresses {
		address, err := netip.ParseAddr(text)
		if err != nil {
			return err
		}
		tunAddresses = append(tunAddresses, address)
	}
	unmapTunnelNat, err := device.MapTunnelNatAddresses(tunAddresses)
	if err != nil {
		return err
	}
	defer unmapTunnelNat()

	packets, err := openConn(ctx, socketPath, &Hello{Kind: KindPackets})
	if err != nil {
		return err
	}
	defer packets.Close()
	var writeLock sync.Mutex
	writeBuffer := []byte{}
	defer device.AddReceivePacketsCallback(func(_ connect.TransferPath, _ protocol.ProvideMode, _ *connect.IpPath, received [][]byte) {
		writeLock.Lock()
		defer writeLock.Unlock()
		writeBuffer = AppendBatch(writeBuffer[:0], received)
		_, _ = packets.Write(writeBuffer)
	})()
	var refusedPacketCount atomic.Int64
	packetsDone := make(chan error, 1)
	go func() {
		batch := make([]byte, maxBatchByteCount)
		for {
			byteCount, packetCount, err := ReadBatch(packets, batch)
			if err != nil {
				packetsDone <- err
				return
			}
			refusedPacketCount.Add(int64(packetCount) - int64(device.SendPacketBatch(batch[:byteCount])))
		}
	}()

	specs := sdk.NewProviderSpecList()
	specs.Add(&sdk.ProviderSpec{BestAvailable: true})
	device.SetDestination(&sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}}, specs)
	sampler := &memorySampler{}
	samplerCtx, cancelSampler := context.WithCancel(ctx)
	defer cancelSampler()
	go sampler.run(samplerCtx)
	report := func() *Report {
		usage := device.MemoryUsed()
		report := &Report{
			Sources:             Sources,
			Phone:               DescribePhone(device),
			IdleByteCount:       idleByteCount,
			RefusedPacketCount:  refusedPacketCount.Swap(0),
			MemoryDropLines:     log.takeDropLines(),
			RootUsedByteCount:   usage.TransferRootUsedByteCount,
			RootBudgetByteCount: usage.TransferRootBudgetByteCount,
			Exits:               liveExits(device),
			ProviderOfferCount:  oneExit.offerCount.Load(),
		}
		sampler.take(report)
		return report
	}
	if err := waitWindow(device, len(providerIds), packetsDone); err != nil {
		return fmt.Errorf("the phone %+v: %w", DescribePhone(device), err)
	}
	if err := WriteLine(control, report()); err != nil {
		return err
	}
	// each further line asks for a report; the end of the control ends the
	// device
	for {
		var request struct{}
		if err := ReadLine(control, &request); err != nil {
			return nil
		}
		if err := WriteLine(control, report()); err != nil {
			return err
		}
	}
}

func certificateRoots(der []byte) (*x509.CertPool, error) {
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	return roots, nil
}

// Waits until the device's window has its exits.
func waitWindow(device *sdk.DeviceLocal, exitCount int, packetsDone <-chan error) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(120 * time.Second)
	for {
		exits, status := device.GetExits(), device.GetWindowStatus()
		if exits != nil && status != nil && exitCount <= exits.Len()-status.LimitedWindowSize && status.ProviderStateInEvaluation == 0 {
			ready := true
			for index := range exits.Len() {
				exit := exits.Get(index)
				ready = ready && !exit.Done && !exit.Warning && !exit.Quarantined
			}
			if ready {
				return nil
			}
		}
		select {
		case <-timeout:
			return fmt.Errorf("the device's window did not fill: exits %d of %d", exits.Len(), exitCount)
		case err := <-packetsDone:
			return fmt.Errorf("the application's packets ended: %w", err)
		case <-ticker.C:
		}
	}
}
