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
//     process makes from the device's emulated access interface;
//   - for each of them over TCP, what of it has left that interface.
//
// The program opens no socket but these: on Linux the system refuses it every
// socket of the network (refuseNetworkSockets).
package perfvardevice

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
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

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sdk"
)

const (
	// a batch of SendPacketBatch at most
	maxBatchByteCount = 96 * 1024
	// how often the process's memory is read, as the device reads it at most
	// every 10 ms
	sampleInterval = 5 * time.Millisecond
)

// The packet tunnel's memory on iOS: the Go limit its app sets, and the policy
// the sdk gives an iOS device (sdk applyIosDeviceLocalSettings). Missing here is
// what only a phone runs: the brake's thresholds on iOS's own count of the
// process's memory, the collection after 15 quiet seconds (sdk idle_memory.go),
// and the limit on the apps' packets that the device holds (sdk
// mobile_packet_pressure.go).
const (
	iosPacketTunnelSoftLimitByteCount    = 32 * 1024 * 1024
	iosPacketTunnelReserveByteCount      = 14 * 1024 * 1024
	iosPacketTunnelSendSequenceByteCount = 50 * 1024
	iosPacketTunnelBlockActionCount      = 256
	// the sdk collects on a phone once the heap has grown by a quarter
	// (gcPercentForPlatform), elsewhere once it has doubled
	iosPacketTunnelGcPercent = 25
)

// A dial made by the test's process.
type dialConn struct {
	net.Conn
	localAddress  net.Addr
	remoteAddress net.Addr
	// nil for datagrams
	room *dialRoom
}

// The room in a dial's emulated socket. An H1 connection takes a message only
// once its socket holds little that it has not sent (connect.TcpSocketRoom), and
// it can ask only a socket of the system. So a dial's write waits in its place,
// by the same limit. All that was written and has not left the phone counts, also
// what is on its way to the test's process, which says what has left.
type dialRoom struct {
	sent            net.Conn
	unsentByteCount int32

	// one write at a time, as a socket takes them
	stateLock        sync.Mutex
	writtenByteCount uint32
	sentByteCount    uint32
	read             [4096]byte
}

// Waits for room, at most until the write's deadline or the end of the dial.
func (self *dialRoom) wait() error {
	for self.unsentByteCount <= int32(self.writtenByteCount-self.sentByteCount) {
		n, err := self.sent.Read(self.read[:])
		if err != nil {
			return err
		}
		if n%4 != 0 {
			return fmt.Errorf("%d bytes do not say what a dial has sent", n)
		}
		// the newest is the last
		self.sentByteCount = binary.BigEndian.Uint32(self.read[n-4 : n])
	}
	return nil
}

func (self *dialConn) Write(b []byte) (int, error) {
	if self.room == nil {
		return self.Conn.Write(b)
	}
	self.room.stateLock.Lock()
	defer self.room.stateLock.Unlock()
	if err := self.room.wait(); err != nil {
		return 0, err
	}
	n, err := self.Conn.Write(b)
	self.room.writtenByteCount += uint32(n)
	return n, err
}

func (self *dialConn) SetDeadline(deadline time.Time) error {
	return errors.Join(self.Conn.SetReadDeadline(deadline), self.SetWriteDeadline(deadline))
}

func (self *dialConn) SetWriteDeadline(deadline time.Time) error {
	if self.room != nil {
		if err := self.room.sent.SetReadDeadline(deadline); err != nil {
			return err
		}
	}
	return self.Conn.SetWriteDeadline(deadline)
}

func (self *dialConn) Close() error {
	if self.room != nil {
		self.room.sent.Close()
	}
	return self.Conn.Close()
}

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
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	var result DialResult
	err = ReadLine(connection, &result)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err == nil && result.Error != "" {
		err = errors.New(result.Error)
	}
	var local, remote netip.AddrPort
	if err == nil {
		local, err = netip.ParseAddrPort(result.LocalAddress)
	}
	if err == nil {
		remote, err = netip.ParseAddrPort(result.RemoteAddress)
	}
	if err == nil {
		err = connection.(*net.UnixConn).SetWriteBuffer(DialBufferByteCount)
	}
	var room *dialRoom
	if unsentByteCount := connect.DefaultPlatformTransportSettings().TcpSocketBuffer.UnsentByteCount; err == nil && 0 < unsentByteCount && strings.HasPrefix(network, "tcp") {
		var sent net.Conn
		if sent, err = openConn(ctx, socketPath, &Hello{Kind: KindSent, LocalAddress: result.LocalAddress, Address: result.RemoteAddress}); err == nil {
			room = &dialRoom{sent: sent, unsentByteCount: int32(unsentByteCount)}
		}
	}
	if err != nil {
		connection.Close()
		return nil, err
	}
	return &dialConn{Conn: connection, localAddress: net.TCPAddrFromAddrPort(local), remoteAddress: net.TCPAddrFromAddrPort(remote), room: room}, nil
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
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategySettings.MinNextConnectDelay, strategySettings.MaxNextConnectDelay = 0, 0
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
	device, err := NewConsumerDevice(space, settings, config.ByJwt, discovery,
		func(ip net.IP, port int, protocol connect.IpProtocol) bool {
			return port == 443 && protocol == connect.IpProtocolTcp && ip.Equal(pageOrigin)
		}, resolverSettings)
	if err != nil {
		return err
	}
	defer device.Close()
	oneExit.device.Store(device)
	device.SetTransportSettings(&sdk.TransportSettings{Mode: config.TransportMode})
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
		return err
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
