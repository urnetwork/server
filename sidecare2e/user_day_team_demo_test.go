//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The DAY-2 demo uses the already enrolled Acme and Globex devices, with an
// ordinary bridge map and share in the same World as the rest of the week.

package sidecare2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar/device"
)

const userDayTeamDemoPort = 443
const userDayTeamDemoPath = "/demo"

// The week's stock compute World also serves network labels and enforces
// the ordinary Connect contract gate for the partner link.
func newUserDayTeamDemoWorld(t testing.TB) *computeLedgerWorld {
	t.Helper()
	return newUserDayTeamClosedWorld(t, nil)
}

// newUserDayTeamDemoWorld with the case's close joined, nil for none.
func newUserDayTeamClosedWorld(t testing.TB, closing *caseClose) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.CaseClose = closing
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockDns}
	settings.AclContractGate = true
	settings.ProSidecarLimits["config_bases_per_min"] = 6000
	configureComputeLedgerWorld(settings, userTeamIdpDomain)
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute: %v", err)
	}
	return world
}

// The host's standing map covers only Ana's claimed port. The external
// dialing decision still uses the separately approved share request.
func userDayTeamDemoMapGrant(approver, host *sidecart3.T3Device) map[string]any {
	return map[string]any{
		"src":   []string{"sidecar:" + approver.Sidecar().Identity().SidecarId.String()},
		"dst":   []string{"sidecar:" + host.Sidecar().Identity().SidecarId.String()},
		"allow": []string{"dial"},
		"ip":    []string{fmt.Sprintf("tcp:%d", userDayTeamDemoPort)},
	}
}

// Maps a single loopback HTTP service under Ana's already claimed address.
// Both tunnel roles use their live, independently verified enrollments.
func startUserDayTeamDemo(ctx context.Context, t testing.TB, acme, globex *ItBridgeWorld, address netip.Addr, body string) (*itBridgeTarget, func()) {
	t.Helper()
	for _, company := range []*ItBridgeWorld{acme, globex} {
		block, err := company.readBlock(ctx)
		if err != nil {
			t.Fatalf("read %s's signed bridge block: %v", company.owner.name, err)
		}
		company.block = block
	}
	if err := acme.checkHostAddress(address); err != nil {
		t.Fatalf("check Ana's claimed demo address: %v", err)
	}
	postureRoot := t.TempDir()
	demo := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.RequestURI() != userDayTeamDemoPath {
			http.NotFound(response, request)
			return
		}
		response.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(response, body)
	}))
	service := &itBridgeService{owner: "Acme demo", tcp: demo.Listener}
	if endpoint := service.TcpAddress(); !endpoint.Addr().Is4() || !endpoint.Addr().IsLoopback() {
		demo.Close()
		t.Fatal("the Acme demo service must listen on IPv4 loopback")
	}
	for _, company := range []*ItBridgeWorld{acme, globex} {
		exchange := sidecart3.DefaultExchangeSettings()
		if configured := company.world.Settings().T3.Exchange; configured != nil {
			exchange = configured
		}
		company.transportSettings = exchange.Transport
		company.clientStrategy = connect.NewClientStrategy(company.world.T3().Context(), exchange.ClientStrategy)
		owner := company.owner
		owner.settings = company.settings.Wire
		owner.postureDirectory = filepath.Join(postureRoot, owner.name)
		owner.dialer = newItBridgeDialer(owner.name)
		company.devices = []*itBridgeDevice{owner}
	}
	closeDemo := func() {
		globex.owner.stopWire()
		acme.owner.stopWire()
		globex.clientStrategy.Close()
		acme.clientStrategy.Close()
		demo.Close()
	}
	started := false
	defer func() {
		if !started {
			closeDemo()
		}
	}()
	acme.owner.dialer.AddTarget("tcp", service)
	acme.hosts = []*itBridgeDevice{acme.owner}
	acme.hostAddresses = []netip.Addr{address}
	target := &itBridgeTarget{
		kind: itBridgeTargetForward, name: service.owner, device: acme.owner, service: service,
		timeline: &itBridgeTimeline{}, protocol: "tcp", port: userDayTeamDemoPort,
	}
	for _, company := range []*ItBridgeWorld{acme, globex} {
		if err := company.owner.startWire(); err != nil {
			t.Fatalf("start %s's ordinary bridge: %v", company.owner.name, err)
		}
	}
	if err := acme.Join(ctx, target); err != nil {
		t.Fatalf("publish Ana's TCP demo map: %v", err)
	}
	started = true
	return target, closeDemo
}

// Fetches the demo through Globex's sole signed alias and matches the
// response with Acme's independent reach receipt for the approved grant.
func readUserDayTeamDemo(ctx context.Context, t testing.TB, share *itBridgeShare, target *itBridgeTarget, body string) {
	t.Helper()
	if len(share.reachers) != 1 || share.reachers[0] != share.y.owner {
		t.Fatal("the approved demo must have exactly one enrolled Globex reader")
	}
	for _, company := range []*ItBridgeWorld{share.x, share.y} {
		version := company.tip()
		if err := company.AwaitAdopted(ctx, version); err != nil {
			t.Fatalf("adopt %s's signed demo state: %v", company.owner.name, err)
		}
		if err := company.world.T3().SyncGates(ctx, company.network.NetworkId, version); err != nil {
			t.Fatalf("prepare %s's contract gate: %v", company.owner.name, err)
		}
	}
	alias := share.addressOf(share.targets[0])
	assertUserNet4Scope(t, share, target, alias)
	hostClientId := server.Id(share.x.owner.t3.Sidecar().Identity().ClientId)
	mode := protocol.ProvideMode_FriendsAndFamily.String()
	step, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !slices.Contains(itBridgeProvideModes(step, hostClientId), mode) {
		select {
		case <-step.Done():
			t.Fatalf("Acme's controller did not register the approved partner mode: %v", step.Err())
		case <-tick.C:
		}
	}

	events := make(chan device.BridgeReachEvent, 16)
	stop := target.device.currentWire().bridge.AddReachCallback(func(event device.BridgeReachEvent) {
		select {
		case events <- event:
		default:
		}
	})
	defer stop()
	flow := openNet2Lan(t, step, share.y, share.y.owner, alias)
	defer flow.conn.Close()
	if deadline, ok := step.Deadline(); ok {
		if err := flow.conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}
	request, err := http.NewRequestWithContext(step, http.MethodGet, "http://"+alias.String()+userDayTeamDemoPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Close = true
	if err := request.Write(flow.conn); err != nil {
		t.Fatalf("request the demo from Globex: %v", err)
	}
	response, err := http.ReadResponse(flow.reader, request)
	if err != nil {
		t.Fatalf("read Acme's demo response: %v", err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, int64(len(body))+1))
	if err != nil || response.StatusCode != http.StatusOK || string(content) != body {
		t.Fatalf("Globex received status %d and %d demo bytes, want the exact published response: %v", response.StatusCode, len(content), err)
	}
	assertUserNet4Reach(t, step, share, target, events)
	t.Log("Globex received Acme's exact Wednesday demo through the approved TCP alias")
}
