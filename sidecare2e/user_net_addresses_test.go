//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// NET-1 sends private DNS and ordinary HTTP through each enrolled device's
// packet tunnel. The provider maps the server's overlay addresses to a real
// loopback web service, and a fixture supplies upstream DNS responses.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A name and its chosen address survive a device restart. During a block cycle
// the name changes to the new address and both addresses serve until drain ends.
func TestE2eUserNet1Names(t *testing.T) {
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	seed := uint64(1)
	var completed bool
	var faults int
	if legSet || variantSet || chaosSet {
		seedText := os.Getenv(worldBurstSeedEnv)
		parsedSeed, err := strconv.ParseUint(seedText, 10, 64)
		if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
			err != nil || strconv.FormatUint(parsedSeed, 10) != seedText {
			t.Fatal("the NET-1 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
		}
		seed = parsedSeed
		t.Cleanup(func() {
			if t.Failed() || t.Skipped() {
				return
			}
			wantFaults := 0
			if chaosMode == "1" {
				wantFaults = 1
			}
			if !completed || faults != wantFaults {
				t.Fatalf("NET-1 completed=%t, verified %d additional listener outages, want %d", completed, faults, wantFaults)
			}
			t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"NET-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
				strconv.FormatUint(seed, 10), chaosMode == "1", faults)
		})
	}
	requireLoopbackOnly(t, "the hosted private-name fixture")
	closing := newCaseClose(t, "NET-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const zone = "private.net1.test"
		clock := sidecartest.NewFakeClock(time.Now())
		var upstreamQueries atomic.Int64
		upstream := func(_ context.Context, message []byte) ([]byte, error) {
			query := &dns.Msg{}
			if err := query.Unpack(message); err != nil {
				return nil, err
			}
			upstreamQueries.Add(1)
			return new(dns.Msg).SetRcode(query, dns.RcodeNameError).Pack()
		}
		settings := DefaultItBridgeSettings()
		settings.Seed = seed
		settings.NetworkName = "private-addresses"
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 0
		settings.ForwardHostCount = 0
		settings.ClientCount = 3
		settings.Wire.NameZones = []string{zone}
		settings.Wire.Bridge = func(settings *device.BridgeSettings) {
			settings.Clock = clock
			settings.ResolverUpstream = upstream
		}
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings.World)
		world := NewItBridgeWorld(t, settings)
		// Join the hosted world and its workers before TestEnv drops their stores.
		defer world.world.Close()
		defer world.Close()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		host, laptop, phone := world.clients[0], world.clients[1], world.clients[2]
		hearUserNetLog(ctx, t, closing, world.owner.t3.Follower().Client())
		var requests atomic.Int64
		page, stopPage := startNet1Web(t, "127.0.0.1:0", &requests)
		webPort := page.TcpAddress().Port()
		host.dialer.AddTarget("tcp", page)
		hostName := "file-server." + zone
		// what the server is called and what its page says are the network's own
		closing.Plant(world.world.T3().Net().Capture(), "a private name", hostName)
		closing.Plant(world.world.T3().Net().Capture(), "a private web page", "private web page for")
		nameRows := &protocol.ConfigNameTable{}
		selectors := []string{}
		for index, name := range []string{"file-server", "laptop", "phone"} {
			id := world.clients[index].SidecarId()
			nameRows.Names = append(nameRows.Names, &protocol.ConfigName{SidecarId: id.Bytes(), Name: name})
			selectors = append(selectors, "sidecar:"+id.String())
		}
		grantDocument, err := json.Marshal(map[string]any{"grants": []map[string]any{{
			"src": selectors, "dst": selectors, "allow": []string{"dial"}, "ip": []string{fmt.Sprintf("tcp:%d", webPort)},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		hearUserNetLog(ctx, t, closing, world.owner.t3.Follower().Client())
		if err := world.saveDocument(ctx, string(grantDocument), nil); err != nil {
			world.FailProgress(t, "save the devices' private reach policy", err, nil)
		}
		if err := world.awaitDocument(ctx); err != nil {
			world.FailProgress(t, "adopt the devices' private reach policy", err, nil)
		}
		origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
		originalBlock := world.block
		chosen := net1AddressAt(originalBlock, 0x032a)
		addresses := make([]netip.Addr, 0, len(world.clients))
		for index, hostDevice := range world.clients {
			filer, err := world.newFiler(hostDevice)
			if err != nil {
				t.Fatal(err)
			}
			var desired netip.Addr
			switch index {
			case 0:
				desired = chosen
			case 1:
				if _, err := filer.ClaimAddress(ctx, origin, chosen); !errors.Is(err, sidecar.ErrBridgeAddressTaken) {
					t.Fatalf("the laptop's duplicate address claim: %v", err)
				}
			}
			filed, err := filer.ClaimAddress(ctx, origin, desired)
			if err != nil || filed == nil || !originalBlock.Contains(filed.Address) || slices.Contains(addresses, filed.Address) ||
				desired.IsValid() && filed.Address != desired {
				t.Fatalf("claim %s's private address: %v, %v", hostDevice.name, filed, err)
			}
			addresses = append(addresses, filed.Address)
			if err := world.AwaitAdopted(ctx, hostDevice.t3.Follower().Client().Pin().GetVersion()); err != nil {
				world.FailProgress(t, "adopt "+hostDevice.name+"'s private address", err, nil)
			}
		}
		encodedNames, err := proto.MarshalOptions{Deterministic: true}.Marshal(nameRows)
		if err != nil {
			t.Fatal(err)
		}
		writer := &itBridgeHeadWriter{world: world, device: world.owner}
		hearUserNetLog(ctx, t, closing, world.owner.t3.Follower().Client())
		if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encodedNames)
		}); err != nil {
			world.FailProgress(t, "name the three devices", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adopt the private DNS names", err, nil)
		}
		for index, hostDevice := range world.clients {
			if held := hostDevice.currentWire().bridge.Status().Addresses; !slices.Equal(held, []netip.Addr{addresses[index]}) {
				t.Fatalf("%s has addresses %v, want %s", hostDevice.name, held, addresses[index])
			}
		}

		oldResolver := net1AddressAt(originalBlock, 53)
		for _, client := range []*itBridgeDevice{laptop, phone} {
			net1AwaitTarget(t, ctx, world, client, host, chosen)
			net1ExpectPage(t, ctx, world, client, oldResolver, hostName, chosen, webPort)
			for _, queryType := range []uint16{dns.TypeAAAA, dns.TypeHTTPS, dns.TypeMX, dns.TypeTXT, dns.TypeCNAME} {
				answer, err := net1Lookup(ctx, client, oldResolver, hostName, queryType)
				if err != nil || answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 0 {
					t.Fatalf("%s's private %s resolves without data: %v, %v", client.name, dns.TypeToString[queryType], answer, err)
				}
			}
			links := client.currentWire().links
			_, connected, opened := links.WindowClientCounts()
			if connected == 0 || opened == 0 || len(links.LocalDials()) != 0 {
				t.Fatalf("%s's private HTTP did not use its hosted carrier", client.name)
			}
		}
		if upstreamQueries.Load() != 0 {
			t.Fatal("a private name reached the upstream DNS resolver")
		}
		outside, err := net1Lookup(ctx, laptop, oldResolver, "outside.net1.test", dns.TypeA)
		if err != nil || outside.Rcode != dns.RcodeNameError || upstreamQueries.Load() != 1 {
			t.Fatalf("the upstream DNS control did not answer: %v, %v", outside, err)
		}
		if host.currentWire().bridge.Status().PrincipalVerifiedCount < 2 {
			t.Fatal("the server's forwarding policy did not verify both clients' carrier principals")
		}
		t.Logf("both devices resolved %s locally and loaded its private web page over hosted carriers", hostName)

		if err := world.RestartDevice(ctx, laptop); err != nil {
			world.FailProgress(t, "restart the laptop's private tunnel", err, nil)
		}
		if held := laptop.currentWire().bridge.Status().Addresses; !slices.Equal(held, []netip.Addr{addresses[1]}) {
			t.Fatalf("the laptop's private address changed on restart: %v", held)
		}
		net1AwaitTarget(t, ctx, world, laptop, host, chosen)
		net1ExpectPage(t, ctx, world, laptop, oldResolver, hostName, chosen, webPort)

		// The auth log uses real time. The forwarding roles' clock alone moves
		// across the signed deadline after both addresses have answered.
		blockSettings := sidecar.DefaultBridgeFilerSettings()
		blockSettings.BlockDrainTimeout = time.Minute
		owner := world.owner.t3.Follower()
		admin, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
			Sidecar: world.owner.t3.Sidecar(), Config: owner.Client(), Heads: owner.Heads(), AclLocal: owner.AclLocal,
			HeadWriter: func() sidecar.BridgeHeadWriter { return writer }, Settings: blockSettings,
		})
		if err != nil {
			t.Fatal(err)
		}
		cycled, err := admin.SetBlock(ctx, origin, &sidecar.BridgeBlockRequest{Cycle: true})
		if err != nil || cycled == nil || bridgeWirePrefix(cycled.GetPreviousPrefix()) != originalBlock {
			t.Fatalf("the admin's block cycle: %v, %v", cycled, err)
		}
		newBlock := bridgeWirePrefix(cycled.GetIpv4Prefix())
		if !newBlock.IsValid() || newBlock.Overlaps(originalBlock) {
			t.Fatalf("the cycled block %s overlaps %s", newBlock, originalBlock)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adopt the cycled block", err, nil)
		}
		next := net1AddressAt(newBlock, 0x032a)
		newResolver := net1AddressAt(newBlock, 53)
		if held := host.currentWire().bridge.Status().Addresses; len(held) != 2 || !slices.Contains(held, next) || !slices.Contains(held, chosen) {
			t.Fatalf("the server's addresses during drain: %v", held)
		}
		net1AwaitTarget(t, ctx, world, laptop, host, next)
		net1ExpectPage(t, ctx, world, laptop, newResolver, hostName, next, webPort)
		net1ExpectPage(t, ctx, world, laptop, oldResolver, chosen.String(), chosen, webPort)
		generation := host.currentWire().bridge.Status().PolicyGeneration
		changed := make(chan struct{}, 1)
		remove := host.currentWire().bridge.AddChangeCallback(func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		defer remove()
		clock.AdvanceTo(time.UnixMilli(cycled.GetDrainUntil()).Add(time.Millisecond))
		host.currentWire().bridge.CheckClock()
		step, stop := context.WithTimeout(ctx, world.settings.AdoptTimeout)
		defer stop()
		for host.currentWire().bridge.Status().PolicyGeneration <= generation {
			select {
			case <-changed:
			case <-step.Done():
				world.FailProgress(t, "end the previous block's drain", step.Err(), nil)
			}
		}
		before := requests.Load()
		probe, stopProbe := context.WithTimeout(ctx, world.settings.AttemptTimeout)
		_, err = net1GetPage(probe, laptop, newResolver, chosen.String(), chosen, webPort)
		stopProbe()
		if err == nil || requests.Load() != before {
			t.Fatal("the previous address still reached the web server after drain")
		}
		net1ExpectPage(t, ctx, world, laptop, newResolver, hostName, next, webPort)
		net1ExpectPage(t, ctx, world, phone, newResolver, hostName, next, webPort)
		t.Logf("the private server moved from %s to %s after the signed block drain", chosen, next)
		if chaosMode == "1" {
			reader := []*itBridgeDevice{laptop, phone}[settings.Seed%2]
			listenerAddress := page.TcpAddress()
			stopPage()
			beforeRequests := requests.Load()
			beforeDials := len(host.dialer.Dials())
			attempt, cancel := context.WithTimeout(ctx, settings.AttemptTimeout)
			_, err := net1GetPage(attempt, reader, newResolver, hostName, next, webPort)
			cancel()
			outageDial := slices.ContainsFunc(host.dialer.Dials()[beforeDials:], func(dial *ItBridgeDial) bool {
				return dial.Network == "tcp" && dial.Owner == page.owner && dial.Address == listenerAddress.String()
			})
			if err == nil || !outageDial || requests.Load() != beforeRequests {
				t.Fatalf("%s did not witness the owned listener outage through its authorized bridge: mapped dial=%t, error=%v", reader.name, outageDial, err)
			}

			// The bridge already routes this exact address and port. Only the
			// private HTTP listener returns, with the same address and policy.
			startNet1Web(t, listenerAddress.String(), &requests)
			net1ExpectPage(t, ctx, world, reader, newResolver, hostName, next, webPort)
			if requests.Load() <= beforeRequests {
				t.Fatal("the restarted listener did not handle the authorized request")
			}
			faults++
			t.Logf("%s witnessed an additional private HTTP listener outage and recovery", reader.name)
		}
		closing.expect(&caseNetwork{
			network: world.network.T3Network, client: owner.Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				world.owner.SidecarId(): "the admin's device", host.SidecarId(): "the file server",
				laptop.SidecarId(): "the laptop", phone.SidecarId(): "the phone",
			},
			statements: []string{
				"sidecar_admit by the admin's device", "sidecar_admit by the admin's device", "sidecar_admit by the admin's device",
				"bridge_address by the file server", "bridge_address by the laptop", "bridge_address by the phone",
			},
		})
		closing.finish(ctx, t)
		completed = true
	})
}

// Preserves the network's host bits when forming a fixture address in a /16.
func net1AddressAt(prefix netip.Prefix, hostBits uint16) netip.Addr {
	bytes := prefix.Addr().As4()
	bytes[2], bytes[3] = byte(hostBits>>8), byte(hostBits)
	return netip.AddrFrom4(bytes)
}

// Serves real HTTP on the physical loopback listener behind the tunnel.
func startNet1Web(t testing.TB, address string, requests *atomic.Int64) (*itBridgeService, func()) {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		fmt.Fprint(writer, "private web page for "+request.Host)
	}), ReadHeaderTimeout: 5 * time.Second}
	finished := make(chan error, 1)
	go func() {
		finished <- server.Serve(listener)
	}()
	stop := sync.OnceFunc(func() {
		if err := server.Close(); err != nil {
			t.Errorf("close the private HTTP listener: %v", err)
		}
		if err := <-finished; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the private HTTP listener stopped unexpectedly: %v", err)
		}
	})
	t.Cleanup(stop)
	return &itBridgeService{owner: "private file server", tcp: listener}, stop
}

// Queries the bridge resolver at its service address over the device's UDP stack.
func net1Lookup(ctx context.Context, client *itBridgeDevice, resolver netip.Addr, name string, queryType uint16) (*dns.Msg, error) {
	conn, err := client.currentWire().DialUdp(ctx, netip.AddrPortFrom(resolver, 53))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	query := new(dns.Msg).SetQuestion(dns.Fqdn(name), queryType)
	packet, err := query.Pack()
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(packet); err != nil {
		return nil, err
	}
	answer := &dns.Msg{}
	buffer := make([]byte, 4096)
	n, err := conn.Read(buffer)
	if err != nil {
		return nil, err
	}
	if err := answer.Unpack(buffer[:n]); err != nil {
		return nil, err
	}
	if !answer.Response || answer.Id != query.Id || !slices.Equal(answer.Question, query.Question) {
		return nil, errors.New("the private DNS reply did not answer this query")
	}
	return answer, nil
}

// Waits for the compiled sender table to point to the exact host. Its binding
// can arrive after the bridge's first adoption of the config pin.
func net1AwaitTarget(t testing.TB, ctx context.Context, world *ItBridgeWorld, client, host *itBridgeDevice, address netip.Addr) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, world.settings.AdoptTimeout)
	defer cancel()
	want := []connect.Id{connect.Id(host.SidecarId())}
	for !slices.Equal(client.currentWire().bridge.RouteTargets(address), want) {
		select {
		case <-ctx.Done():
			world.FailProgress(t, "compile the private link to "+host.name, ctx.Err(), nil)
		case <-time.After(world.settings.AdoptPollInterval):
		}
	}
}

// Gives a newly compiled link the same bounded opening window as the hosted sweeps.
func net1ExpectPage(t testing.TB, ctx context.Context, world *ItBridgeWorld, client *itBridgeDevice, resolver netip.Addr, name string, address netip.Addr, port uint16) {
	t.Helper()
	var err error
	for attempt := range world.settings.SweepTryCount {
		probe, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
		page := ""
		page, err = net1GetPage(probe, client, resolver, name, address, port)
		cancel()
		if err == nil {
			showUserNet(caseCloseRunning.Load(), client.name, "the private web page", page, name)
			return
		}
		if attempt+1 < world.settings.SweepTryCount {
			select {
			case <-ctx.Done():
				world.FailProgress(t, client.name+" opens the private web page", errors.Join(err, ctx.Err()), nil)
			case <-time.After(world.settings.SweepPause):
			}
		}
	}
	world.FailProgress(t, client.name+" opens the private web page", err, nil)
}

// Resolves a private URL on the device and makes a fresh HTTP request through
// its packet stack, preserving the requested Host header at the server.
func net1GetPage(ctx context.Context, client *itBridgeDevice, resolver netip.Addr, name string, address netip.Addr, port uint16) (string, error) {
	hostPort := net.JoinHostPort(name, strconv.Itoa(int(port)))
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" || target != hostPort {
			return nil, fmt.Errorf("unexpected HTTP dial to %s %s", network, target)
		}
		resolved, err := netip.ParseAddr(name)
		if err != nil {
			answer, err := net1Lookup(ctx, client, resolver, name, dns.TypeA)
			if err != nil {
				return nil, err
			}
			if answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 1 {
				return nil, fmt.Errorf("one private A record for %s: %v", name, answer)
			}
			record, ok := answer.Answer[0].(*dns.A)
			if !ok {
				return nil, fmt.Errorf("%s did not get an A record", name)
			}
			resolved, _ = netip.AddrFromSlice(record.A)
		}
		if resolved.Unmap() != address {
			return nil, fmt.Errorf("%s resolved to %s, want %s", name, resolved, address)
		}
		return client.currentWire().DialTcp(ctx, netip.AddrPortFrom(resolved.Unmap(), port))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostPort+"/", nil)
	if err != nil {
		return "", err
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err == nil && (response.StatusCode != http.StatusOK || string(body) != "private web page for "+hostPort) {
		return "", fmt.Errorf("the private web request got %s with %q", response.Status, body)
	}
	return string(body), err
}
