//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// This hosted companion covers the two-device, same-port case in NET-6.
// The fixture supplies listed entries, not a native listeners publisher.
func TestE2eUserNet6HostedSamePort(t *testing.T) {
	requireUserSdkFixture(t)
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != "" && variant != "hosted" {
		t.Fatalf("unsupported NET-6 same-port variant %q", variant)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.Seed, settings.NetworkName, settings.HostedConfig = 6, "net6-same-port", true
		settings.SubnetCount, settings.ForwardCount, settings.ForwardHostCount = 0, 0, 0
		settings.CampusPrefix, settings.ClientCount = netip.Prefix{}, 3
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewItBridgeWorld(t, settings)
		defer world.world.Close()
		defer world.Close()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()

		hosts, viewer := world.clients[:2], world.clients[2]
		labels := []string{"net6-left", "net6-right"}
		physical := []string{"127.0.0.1", "127.0.0.2"}
		port := uint16(net6DevPort)
		view := make([]net6SamePortEntry, len(hosts))
		servers := make([]*http.Server, len(hosts))
		listeners := make([]*net6Listener, len(hosts))
		requests := make([]atomic.Int64, len(hosts))
		destinations := make([]string, len(hosts))
		hostNames := &protocol.ConfigNameTable{}
		for i, host := range hosts {
			filer, err := world.newFiler(host)
			if err != nil {
				t.Fatal(err)
			}
			address := net1AddressAt(world.block, 0x0601+uint16(i))
			claim, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, address)
			if err != nil || claim == nil || claim.Address != address {
				t.Fatalf("%s claims %s: %v, %v", labels[i], address, claim, err)
			}
			view[i] = net6SamePortEntry{
				host: host.SidecarId(), hostName: labels[i], name: fmt.Sprintf("%s :%d", labels[i], port),
				endpoint: netip.AddrPortFrom(address, port),
			}
			hostNames.Names = append(hostNames.Names, &protocol.ConfigName{SidecarId: host.SidecarId().Bytes(), Name: labels[i]})
			destinations[i] = "sidecar:" + host.SidecarId().String()
			listeners[i] = net6Listen(t, physical[i], port)
			servers[i] = startNet6SamePortServer(t, listeners[i], labels[i], &requests[i])
			// The bridge maps a private listener to device-local loopback.
			// Both devices live in this process, so the fixture maps that
			// loopback to each device's own physical origin.
			host.dialer.AddSubnet(netip.MustParsePrefix("127.0.0.1/32"), port, &itBridgeService{owner: labels[i], tcp: listeners[i]})
		}
		// The viewer keeps watch answers only for hosts named in the
		// adopted signed configuration, not just in the fixture snapshot.
		names, err := proto.MarshalOptions{Deterministic: true}.Marshal(hostNames)
		if err != nil {
			t.Fatal(err)
		}
		writer := &itBridgeHeadWriter{world: world, device: world.owner}
		if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, names)
		}); err != nil {
			world.FailProgress(t, "save both discovery hosts' private names", err, nil)
		}
		policy, err := json.Marshal(map[string]any{"grants": []map[string]any{{
			"src": []string{"sidecar:" + viewer.SidecarId().String()}, "dst": destinations,
			"allow": []string{"dial"}, "ip": []string{fmt.Sprintf("tcp:%d", port)},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.saveDocument(ctx, string(policy), nil); err != nil {
			world.FailProgress(t, "save the same-port private reach rule", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adopt the same-port private reach rule", err, nil)
		}

		discoveries := make([]*sidecar.BridgeDiscoveryComponent, len(hosts))
		listed := make([]atomic.Bool, len(hosts))
		for i, host := range hosts {
			net1AwaitTarget(t, ctx, world, viewer, host, view[i].endpoint.Addr())
			if !host.currentWire().bridge.DiscoveryReach(connect.Id(viewer.SidecarId()), view[i].endpoint, connect.IpProtocolTcp) {
				t.Fatalf("the same-port entry for %s is not reachable by the enrolled viewer", labels[i])
			}
			listed[i].Store(true)
			entry := &sidecar.BridgeDiscoveryListedEntry{Protocol: "tcp", Port: port, Description: labels[i], Type: "_http._tcp"}
			component, remove := attachItBridgeDiscovery(t, host, &sidecar.BridgeDiscoveryArgs{
				Listed: func() []*sidecar.BridgeDiscoveryListedEntry {
					if !listed[i].Load() {
						return nil
					}
					return []*sidecar.BridgeDiscoveryListedEntry{entry}
				},
				HostLabel: func() string { return labels[i] },
			})
			discoveries[i] = component
			defer remove()
		}
		changes := connect.NewMonitor()
		browser, remove := attachItBridgeDiscovery(t, viewer, &sidecar.BridgeDiscoveryArgs{
			Viewing: func() bool { return true },
			OnView:  func([]*sidecar.BridgeDiscoveryViewInstance) { changes.NotifyAll() },
		})
		defer remove()
		discovery := userNet5Sdk(t, ctx, viewer, func() *sidecar.BridgeDiscoveryComponent { return browser })

		type activity struct{ dials, accepts, requests int64 }
		checkActivity := func(wantLeft, wantRight activity) {
			t.Helper()
			for i, want := range []activity{wantLeft, wantRight} {
				dials := hosts[i].dialer.Dials()
				for _, dial := range dials {
					if dial.Network != "tcp" || dial.Owner != labels[i] || dial.Address != fmt.Sprintf("127.0.0.1:%d", port) {
						t.Fatalf("%s received a misrouted dial: %+v", labels[i], dial)
					}
				}
				got := activity{int64(len(dials)), listeners[i].accepted.Load(), requests[i].Load()}
				if got != want {
					t.Fatalf("%s activity (dials, accepts, HTTP requests) = %+v, want %+v", labels[i], got, want)
				}
			}
			if dials := viewer.dialer.Dials(); len(dials) != 0 {
				t.Fatalf("the viewer's provider received local dials: %v", dials)
			}
			if dials := viewer.currentWire().links.LocalDials(); len(dials) != 0 {
				t.Fatalf("the viewer's Opens fell through to local dials: %v", dials)
			}
		}
		none, once := activity{}, activity{1, 1, 1}
		before := awaitNet6SamePortView(t, ctx, browser, discovery, changes, view)
		checkActivity(none, none)
		for i, host := range hosts {
			body, err := openNet6SamePort(ctx, viewer, before[host.SidecarId()])
			if err != nil || body != labels[i]+" "+view[i].endpoint.String()+"/open" {
				t.Fatalf("Open for %s returned %q, %v", view[i].endpoint, body, err)
			}
			if i == 0 {
				checkActivity(once, none)
			}
		}
		checkActivity(once, once)
		t.Log("both enrolled devices appeared with distinct private addresses on one port, and each explicit Open reached only its origin")

		if err := servers[0].Close(); err != nil {
			t.Fatalf("stop the left listener: %v", err)
		}
		listed[0].Store(false)
		discoveries[0].ViewingChanged()
		after := awaitNet6SamePortView(t, ctx, browser, discovery, changes, view[1:])
		checkActivity(once, once)

		// Leave the signed reach rule unchanged. An explicit Open from the
		// stale view must reach the selected device's now-closed origin,
		// never the remaining service on the same port.
		stale := before[hosts[0].SidecarId()]
		body, err := openNet6SamePort(ctx, viewer, stale)
		var dialErr *net.OpError
		if body != "" || !errors.As(err, &dialErr) || dialErr.Op != "connect" ||
			dialErr.Addr == nil || dialErr.Addr.String() != stale.String() {
			t.Fatalf("Open for the withdrawn endpoint %s: %q, %v", stale, body, err)
		}
		// The fixture TUN uses the default dial race. On refusal it
		// spends every attempt in one Open, all to the same endpoint.
		refusedDials := int64(max(1, connect.DefaultTunSettingsWithBufferSize(settings.Wire.TunChannelSize).DialRace))
		stopped := activity{once.dials + refusedDials, once.accepts, once.requests}
		checkActivity(stopped, once)
		t.Logf("one stale Open to %s made %d mapped backend dial attempts and reached no HTTP handler (%v)", stale, refusedDials, dialErr.Err)
		body, err = openNet6SamePort(ctx, viewer, after[hosts[1].SidecarId()])
		if err != nil || body != labels[1]+" "+view[1].endpoint.String()+"/open" {
			t.Fatalf("Open for the remaining endpoint %s returned %q, %v", view[1].endpoint, body, err)
		}
		checkActivity(stopped, activity{2, 2, 2})
		t.Log("withdrawing one listener did not withdraw or reroute the other, and discovery never dialed either origin")
	})
}

type net6SamePortEntry struct {
	host     sidecar.Id
	hostName string
	name     string
	endpoint netip.AddrPort
}

func awaitNet6SamePortView(t testing.TB, ctx context.Context, browser *sidecar.BridgeDiscoveryComponent, discovery *sdk.SidecarDiscovery, changes *connect.Monitor, want []net6SamePortEntry) map[sidecar.Id]netip.AddrPort {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	const service = "_http._tcp"
	for {
		changed := changes.NotifyChannel()
		view := browser.View()
		if len(view) == len(want) && !slices.ContainsFunc(want, func(entry net6SamePortEntry) bool {
			return !slices.ContainsFunc(view, func(instance *sidecar.BridgeDiscoveryViewInstance) bool {
				return instance.HostSidecarId == entry.host && instance.HostName == entry.hostName &&
					instance.Name == entry.name && instance.Service == service &&
					netip.AddrPortFrom(instance.Address, instance.Port) == entry.endpoint
			})
		}) {
			break
		}
		select {
		case <-step.Done():
			t.Fatalf("the same-port discovery view did not converge to %v: %v", want, step.Err())
		case <-changed:
		}
	}
	found := map[sidecar.Id]netip.AddrPort{}
	for _, host := range userNet5List(t, step, discovery).Remote {
		for _, instance := range host.Instances {
			index := slices.IndexFunc(want, func(entry net6SamePortEntry) bool { return entry.host == host.SidecarId })
			endpoint, err := netip.ParseAddrPort(net.JoinHostPort(instance.Address, fmt.Sprint(instance.Port)))
			if index < 0 || err != nil || host.Name != want[index].hostName || instance.Name != want[index].name || instance.Service != service ||
				endpoint != want[index].endpoint || found[host.SidecarId].IsValid() {
				t.Fatalf("unexpected SDK discovery instance for %s: %+v", host.SidecarId, instance)
			}
			found[host.SidecarId] = endpoint
		}
	}
	if len(found) != len(want) {
		t.Fatalf("SDK discovery had endpoints %v, want %v", found, want)
	}
	return found
}

func startNet6SamePortServer(t testing.TB, listener *net6Listener, label string, requests *atomic.Int64) *http.Server {
	t.Helper()
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		fmt.Fprintf(w, "%s %s%s", label, request.Host, request.URL.Path)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("close %s listener: %v", label, err)
		}
	})
	return server
}

func openNet6SamePort(ctx context.Context, viewer *itBridgeDevice, endpoint netip.AddrPort) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var tunnelDials atomic.Int64
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		tunnelDials.Add(1)
		if network != "tcp" || address != endpoint.String() {
			return nil, fmt.Errorf("unexpected Open dial to %s %s", network, address)
		}
		return viewer.currentWire().DialTcp(ctx, endpoint)
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint.String()+"/open", nil)
	if err != nil {
		return "", err
	}
	reply, err := (&http.Client{Transport: transport}).Do(request)
	if dials := tunnelDials.Load(); dials != 1 {
		if reply != nil {
			reply.Body.Close()
		}
		return "", fmt.Errorf("Open for %s started %d tunnel dials, want one", endpoint, dials)
	}
	if err != nil {
		return "", err
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(io.LimitReader(reply.Body, 256))
	if err != nil || reply.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Open returned HTTP %d: %q (%v)", reply.StatusCode, body, err)
	}
	return string(body), nil
}
