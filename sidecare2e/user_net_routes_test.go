//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// NET-2 uses the hosted bridge's real API, exchange, posture, and forwarding
// roles. Local TCP services stand behind two synthetic office routers. The
// approver's signed decision crosses the test boundary in place of a vault inbox.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Both replicas serve one LAN after approval. Withdrawal keeps an established
// stream on the primary, and revoking that device closes its connections.
func TestE2eUserNet2Offices(t *testing.T) {
	requireLoopbackOnly(t, "the hosted route fixture")
	closing := newCaseClose(t, "NET-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		run := readUserNet2StockRun(t)
		sharedPrefix := netip.MustParsePrefix("192.0.2.0/24")
		primaryPrefix := netip.MustParsePrefix("198.51.100.0/24")
		settings := DefaultItBridgeSettings()
		settings.Seed = 2
		settings.NetworkName = "office-routes"
		settings.SubnetCount = 1
		settings.SubnetPrefixes = []netip.Prefix{sharedPrefix}
		settings.SubnetBits = sharedPrefix.Bits()
		settings.CampusPrefix = sharedPrefix
		settings.ClientCount = 2
		settings.ForwardCount = 0
		settings.ForwardHostCount = 0
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.FollowerBridgeBodyJudge = true
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings.World)
		world := NewItBridgeWorld(t, settings)
		// Join the hosted world and its workers before TestEnv drops their stores.
		defer world.world.Close()
		defer world.Close()
		t.Cleanup(worldRunConfigLogEffects(world.world.T3().Context()))
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		office1, office2 := world.subnets[0], world.campus
		cleo, excluded := world.clients[0], world.clients[1]
		t.Cleanup(office1.device.filer.Register())
		t.Cleanup(office2.device.filer.Register())
		sharedLan := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.10"), settings.SubnetServicePort)
		primaryLan := netip.AddrPortFrom(netip.MustParseAddr("198.51.100.10"), settings.SubnetServicePort)
		office1.device.dialer.AddSubnet(primaryPrefix, settings.SubnetServicePort, office1.service)
		for _, fixture := range []struct {
			office  *itBridgeTarget
			address netip.AddrPort
		}{{office1, sharedLan}, {office2, sharedLan}, {office1, primaryLan}} {
			func() {
				if !fixture.office.service.TcpAddress().Addr().IsLoopback() {
					t.Fatal("the office fixture's TCP listener is outside loopback")
				}
				conn, err := fixture.office.device.dialer.dial(ctx, "tcp4", fixture.address.String())
				if err != nil {
					t.Fatalf("translate %s to %s's loopback listener: %v", fixture.address, fixture.office.name, err)
				}
				defer conn.Close()
				control := &net2LanConnection{conn: conn, reader: bufio.NewReader(conn), world: world, clientName: "fixture-control", address: fixture.address}
				control.readReply(t, fixture.office, world.nonce())
			}()
		}
		selector := func(device *itBridgeDevice) string { return "sidecar:" + device.SidecarId().String() }
		source, err := json.Marshal(map[string]any{"grants": []map[string]any{
			{"src": []string{selector(cleo)}, "dst": []string{"ip:" + netip.PrefixFrom(sharedLan.Addr(), 32).String()},
				"via": []string{selector(office1.device), selector(office2.device)}, "allow": []string{"route"}, "ip": []string{fmt.Sprintf("tcp:%d", sharedLan.Port())}},
			{"src": []string{selector(cleo)}, "dst": []string{"ip:" + netip.PrefixFrom(primaryLan.Addr(), 32).String()},
				"via": []string{selector(office1.device)}, "allow": []string{"route"}, "ip": []string{fmt.Sprintf("tcp:%d", primaryLan.Port())}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.saveDocument(ctx, string(source), nil); err != nil {
			world.FailProgress(t, "office reach policy", err, nil)
		}
		if err := world.awaitDocument(ctx); err != nil {
			world.FailProgress(t, "office reach policy adoption", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "office bridge policy", err, nil)
		}
		origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
		if _, err := office1.device.filer.Expose(ctx, origin, &sidecar.BridgeRouteRequest{Prefixes: []netip.Prefix{netip.PrefixFrom(netip.IPv4Unspecified(), 0)}}); !errors.Is(err, sidecar.ErrBridgeFileRefused) || !strings.Contains(err.Error(), "which is an exit's") {
			t.Fatalf("a default prefix offered as an office subnet: %v", err)
		}
		denied := func(phase string, client *itBridgeDevice, address netip.AddrPort) {
			t.Helper()
			before1, before2 := len(office1.service.Arrivals()), len(office2.service.Arrivals())
			attempt := world.AttemptAt(ctx, phase, client, office1, "tcp", address, false)
			if attempt.Reached || len(office1.service.Arrivals()) != before1 || len(office2.service.Arrivals()) != before2 {
				t.Fatalf("%s reached an office LAN listener", phase)
			}
		}
		request := &sidecar.BridgeRouteRequest{Prefixes: []netip.Prefix{sharedPrefix}, SiteId: []byte("fixture-office"), DrainSeconds: 120}
		primaryRule := approveNet2Route(t, ctx, world, office1, request, func() { denied("before approval", cleo, sharedLan) }, true)
		awaitNet2Links(t, ctx, world, cleo, sharedPrefix, primaryRule.RuleId)
		draining := openNet2Lan(t, ctx, world, cleo, sharedLan)
		draining.replyFrom(t, office1)
		t.Log("NET-2 opened Cleo's first authorized office1 flow after signed approval and filing retry")
		if run.at(net2StockApproved) {
			run.checkLan(t, ctx, world, cleo, office1, draining)
		}
		checkNet2Unseen(t, excluded, sharedPrefix)
		denied("excluded device", excluded, sharedLan)
		denied("ungranted LAN address", cleo, netip.AddrPortFrom(netip.MustParseAddr("192.0.2.20"), sharedLan.Port()))

		localOnly, err := newItBridgeService("office private listener", settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(localOnly.close)
		office1.device.dialer.AddTarget("tcp", localOnly)
		beforeAddress := world.tip()
		address, err := office1.device.filer.ClaimAddress(ctx, origin, netip.Addr{})
		if err != nil || address == nil || !address.Address.IsValid() {
			t.Fatalf("claim office1's overlay address: %v", err)
		}
		if err := world.owner.t3.Follower().Client().CatchUp(ctx); err != nil {
			world.FailProgress(t, "office1 overlay address", err, nil)
		}
		if pin := world.tip(); pin <= beforeAddress {
			t.Fatal("office1's overlay address did not land")
		} else if err := world.AwaitAdopted(ctx, pin); err != nil {
			world.FailProgress(t, "office1 overlay address adoption", err, nil)
		}
		denied("unmapped loopback listener", cleo, netip.AddrPortFrom(address.Address, localOnly.TcpAddress().Port()))
		if len(localOnly.Arrivals()) != 0 {
			t.Fatal("subnet reach exposed the office's loopback-only listener")
		}

		secondaryRule := approveNet2Route(t, ctx, world, office2, request, nil, false)
		awaitNet2Links(t, ctx, world, cleo, sharedPrefix, primaryRule.RuleId, secondaryRule.RuleId)
		if _, err := office1.device.filer.Close(ctx, origin, primaryRule.RuleId, false); err != nil {
			world.FailProgress(t, "office1 withdrawal", err, nil)
		}
		withdrawn, err := world.awaitRule(ctx, office1.device, primaryRule.RuleId, true)
		if err != nil {
			world.FailProgress(t, "office1 withdrawal", err, nil)
		}
		if withdrawn.Withdrawn.Mode != bridge.BridgeWithdrawMode_BRIDGE_WITHDRAW_MODE_DRAIN {
			t.Fatal("the office1 withdrawal did not select drain")
		}
		if err := world.AwaitAdopted(ctx, withdrawn.Withdrawn.At); err != nil {
			world.FailProgress(t, "office1 drain adoption", err, nil)
		}
		backup := openNet2Lan(t, ctx, world, cleo, sharedLan)
		backup.replyFrom(t, office2)
		draining.replyFrom(t, office1)
		t.Log("NET-2 withdrawal sent a new flow to office2 while office1's established flow still answered")

		// Expose the shared LAN again with a second prefix that identifies the
		// returning router independently of the replicas' link selection.
		returned := approveNet2Route(t, ctx, world, office1, &sidecar.BridgeRouteRequest{
			Prefixes: []netip.Prefix{sharedPrefix, primaryPrefix}, SiteId: request.SiteId, DrainSeconds: request.DrainSeconds,
		}, nil, false)
		if bytes.Equal(returned.RuleId, primaryRule.RuleId) {
			t.Fatal("the approved return reused the withdrawn rule")
		}
		awaitNet2Links(t, ctx, world, cleo, primaryPrefix, returned.RuleId)
		active := openNet2Lan(t, ctx, world, cleo, primaryLan)
		active.replyFrom(t, office1)
		draining.replyFrom(t, office1)
		t.Log("NET-2 reopened office1 on its dedicated route while the original flow still drained")
		if run.at(net2StockReturned) {
			run.checkLan(t, ctx, world, cleo, office1, active)
		}
		beforeCleo := cleo.currentWire().bridge.Status().PolicyGeneration
		beforeOffice := office1.device.currentWire().bridge.Status().PolicyGeneration
		office1Id := office1.device.SidecarId()
		office1ClientId := office1.device.t3.Sidecar().Identity().ClientId
		networkId := world.network.NetworkId
		if clients, err := worldNetworkActiveClientIds(ctx, networkId); err != nil || !clients[office1ClientId] {
			t.Fatalf("the hosted office1 client is unavailable before the revoke: %v", err)
		}
		// an admin's device answers the revocation with a new base by itself, with which the log lets go of its first entries
		if err := closing.hearLog(ctx, world.owner.t3.Follower().Client()); err != nil {
			t.Fatal(err)
		}
		world.network.Retire(office1.device.t3)
		revoked, err := world.network.FileStatement(ctx, world.owner.t3, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: office1Id.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		if err != nil {
			world.FailProgress(t, "the admin device revokes office1", err, nil)
		}
		if world.owner.t3.Follower().Client().State().SidecarRow(office1Id).GetRevokedAt() != revoked.GetVersion() {
			t.Fatal("the admin's signed revocation did not land")
		}
		if err := world.awaitDeviceAdopted(ctx, cleo, revoked.GetVersion()); err != nil {
			world.FailProgress(t, "Cleo adopts the revocation", err, nil)
		}
		for _, role := range []struct {
			device     *itBridgeDevice
			generation uint64
		}{{cleo, beforeCleo}, {office1.device, beforeOffice}} {
			awaitNet2Revocation(t, ctx, world, role.device, office1Id, revoked, role.generation)
		}
		func() {
			ctx, cancel := context.WithTimeout(ctx, world.settings.AdoptTimeout)
			defer cancel()
			for {
				clients, err := worldNetworkActiveClientIds(ctx, networkId)
				if err == nil && !clients[office1ClientId] {
					t.Log("the hosted effects worker deactivated office1's bound client")
					return
				}
				select {
				case <-ctx.Done():
					t.Errorf("the hosted effects worker did not deactivate office1's bound client: %v", errors.Join(err, ctx.Err()))
					return
				case <-time.After(world.settings.AdoptPollInterval):
				}
			}
		}()
		active.expectClosed(t)
		draining.expectClosed(t)
		waitNet2LanClosed(t, ctx, office1.service)
		backup.replyFrom(t, office2)
		denied("revoked office1's dedicated LAN", cleo, primaryLan)
		stillReachable := openNet2Lan(t, ctx, world, cleo, sharedLan)
		stillReachable.replyFrom(t, office2)
		t.Log("NET-2 checked terminal revocation on both old client sockets and office1's LAN while office2 remained available")
		if run.at(net2StockRevoked) {
			run.checkLan(t, ctx, world, cleo, office2, backup)
		}
		run.report(t)
		closing.expect(&caseNetwork{
			network: world.network.T3Network, client: world.owner.t3.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				world.owner.SidecarId(): "the admin's device", office1Id: "office 1", office2.device.SidecarId(): "office 2",
				cleo.SidecarId(): "Cleo's laptop", excluded.SidecarId(): "the excluded device",
			},
			statements: []string{
				"sidecar_admit by the admin's device", "sidecar_admit by the admin's device",
				"sidecar_admit by the admin's device", "sidecar_admit by the admin's device",
				"bridge_route by office 1", "bridge_address by office 1", "bridge_route by office 2",
				"bridge_withdraw by office 1", "bridge_route by office 1", "sidecar_revoke by the admin's device",
			},
		})
		closing.finish(ctx, t)
	})
}

// Takes the gate's actual pending request, hands back the admin device's signed
// decision, and checks the rule as every bridge adopted it.
func approveNet2Route(t testing.TB, ctx context.Context, world *ItBridgeWorld, office *itBridgeTarget, request *sidecar.BridgeRouteRequest,
	pendingProbe func(), loseReply bool) *sidecar.BridgeLedgerRule {
	t.Helper()
	incarnation := office.timeline.begin()
	office.service.SetIncarnation(incarnation.Number)
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	_, err := office.device.filer.Expose(ctx, origin, request)
	var pending *sidecar.ApprovalPendingError
	if !errors.As(err, &pending) {
		t.Fatalf("%s's exposure did not ask for approval: %v", office.name, err)
	}
	if pendingProbe != nil {
		pendingProbe()
	}
	stored, err := world.storedRequest(office.device, pending.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := world.approve(world.owner, stored)
	if err != nil {
		t.Fatal(err)
	}
	origin.Decision = decision
	expected := sidecar.BridgeRuleId(sidecar.ApprovalEffectKey(pending.ApprovalId, stored.Action.ActionId(pending.ApprovalId)))
	var lost atomic.Bool
	var posts atomic.Int64
	var firstSigned atomic.Pointer[[]byte]
	var changedSignature atomic.Bool
	api := world.world.T3().Api()
	if loseReply {
		api.SetApiHook(func(httpRequest *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			signed := net2RoutePost(httpRequest, expected[:])
			response, err := serve()
			if signed != nil {
				posts.Add(1)
				if !firstSigned.CompareAndSwap(nil, &signed) && !bytes.Equal(*firstSigned.Load(), signed) {
					changedSignature.Store(true)
				}
				if err == nil && response.StatusCode == http.StatusOK && lost.CompareAndSwap(false, true) {
					response.Body.Close()
					return controlPlaneLostAnswer(httpRequest), nil
				}
			}
			return response, err
		})
		defer api.SetApiHook(nil)
	}
	filing, err := office.device.filer.Expose(ctx, origin, request)
	if loseReply {
		if !lost.Load() || !errors.Is(err, sidecar.ErrBridgeFileUncertain) {
			t.Fatalf("the committed filing with a lost answer: %v", err)
		}
		if err := office.device.t3.Sidecar().PostPendingStatements(ctx); err != nil {
			world.FailProgress(t, "retry the approved filing", err, nil)
		}
	} else if err != nil || filing == nil || !bytes.Equal(filing.RuleId, expected[:]) {
		world.FailProgress(t, "the approved office route", fmt.Errorf("%s filing: %v", office.name, err), nil)
	}
	rule, err := world.awaitRule(ctx, office.device, expected[:], false)
	if err != nil || rule == nil || rule.Standing || rule.ApprovalId != pending.ApprovalId {
		t.Fatalf("%s did not land one approved route: %v", office.name, err)
	}
	if err := world.AwaitAdopted(ctx, rule.FirstAt); err != nil {
		world.FailProgress(t, "adopt the approved office route", err, nil)
	}
	if loseReply {
		// The pending replay reached the sequencer. A later user retry sees
		// the held rule at the verified pin and returns its existing ID.
		again, err := office.device.filer.Expose(ctx, origin, request)
		if err != nil || again == nil || !bytes.Equal(again.RuleId, expected[:]) {
			t.Fatalf("the user retry did not return the approved rule: %v", err)
		}
		owner := world.owner.t3.Follower().Client()
		if err := owner.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, read := range owner.BridgeEntries(rule.FirstAt, owner.Pin().GetVersion()) {
			entry := &bridge.AuthEntry{}
			if proto.Unmarshal(read.EntryBytes, entry) == nil && net2SignedRouteMatches(entry.GetBody(), expected[:]) {
				count++
			}
		}
		judged := 0
		for _, statement := range owner.State().Bridge().Statements() {
			if approval := statement.Approval; approval != nil && approval.Kind == sidecar.BridgeBodyApproved && approval.Facts.ApprovalId == pending.ApprovalId {
				judged++
				if !bytes.Equal(approval.Facts.RuleId, expected[:]) || approval.Facts.Uses != 1 {
					t.Fatal("the verified approval changed its rule ID or single-use budget")
				}
			}
		}
		if posts.Load() != 2 || changedSignature.Load() || count != 1 || judged != 1 || rule.NewestAt != rule.FirstAt {
			t.Fatalf("route retry saw %d posts, a changed signature %t, %d logged entries and %d verified approvals at %d through %d",
				posts.Load(), changedSignature.Load(), count, judged, rule.FirstAt, rule.NewestAt)
		}
	}
	return rule
}

// Reads this route's signed filing while preserving the sequencer's request.
func net2RoutePost(request *http.Request, ruleId []byte) []byte {
	if request.Method != http.MethodPost || request.URL.Path != "/network/config/delta" || request.Body == nil {
		return nil
	}
	encoded, err := io.ReadAll(request.Body)
	request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(encoded))
	var args struct{ Signed []byte }
	if err != nil || json.Unmarshal(encoded, &args) != nil || !net2SignedRouteMatches(args.Signed, ruleId) {
		return nil
	}
	return args.Signed
}

// Whether the file or retry is for this exact route rule.
func net2SignedRouteMatches(encoded []byte, ruleId []byte) bool {
	signed := &bridge.Signed{}
	route := &bridge.BridgeRoute{}
	return proto.Unmarshal(encoded, signed) == nil && bridge.SignedType(signed.GetType()) == bridge.SignedType_SIGNED_BRIDGE_ROUTE &&
		proto.Unmarshal(signed.GetBody(), route) == nil && bytes.Equal(route.GetRouteId(), ruleId)
}

// A device the policy excludes sees nothing of the route: the rules its own bridge compiled name no part of it.
func checkNet2Unseen(t testing.TB, excluded *itBridgeDevice, prefix netip.Prefix) {
	t.Helper()
	rules, err := compiledBridgeRules(excluded)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range rules.GetEntries() {
		if seen := bridgeWirePrefix(entry.GetPrefix()); seen.IsValid() && seen.Overlaps(prefix) {
			t.Errorf("%s, which the policy excludes, sees %s of the office's %s", excluded.name, seen, prefix)
		}
	}
}

// Waits until the route has links for the expected advertisers. The role can
// adopt the new pin before its asynchronous client-binding lookup recompiles it.
func awaitNet2Links(t testing.TB, ctx context.Context, world *ItBridgeWorld, cleo *itBridgeDevice, prefix netip.Prefix, ruleIds ...[]byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, world.settings.AdoptTimeout)
	defer cancel()
	for {
		rules, err := compiledBridgeRules(cleo)
		if err == nil && slices.ContainsFunc(rules.GetEntries(), func(entry *bridge.BridgeRuleEntry) bool {
			if !bridgeWirePrefixIs(entry.GetPrefix(), prefix) {
				return false
			}
			for _, ruleId := range ruleIds {
				if !slices.ContainsFunc(entry.GetLinks(), func(link *bridge.BridgeRuleLink) bool { return bytes.Equal(link.GetRuleId(), ruleId) }) {
					return false
				}
			}
			return true
		}) {
			return
		}
		select {
		case <-ctx.Done():
			world.FailProgress(t, "Cleo waits for the approved office links", errors.Join(err, ctx.Err()), nil)
		case <-time.After(world.settings.AdoptPollInterval):
		}
	}
}

// Checks the actual policy publication on each endpoint. A pure denial may be
// enforced by its signed overlay while the last compiled rules still predate it.
func awaitNet2Revocation(t testing.TB, ctx context.Context, world *ItBridgeWorld, endpoint *itBridgeDevice, officeId sidecar.Id,
	pin *bridge.AuthPin, priorGeneration uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := endpoint.t3.Follower().Client()
	n := pin.GetVersion()
	// The world retires the router from generic Sync waits. Its own follower
	// still needs to read and verify this committed pin over its existing session.
	priorPin := client.Pin().GetVersion()
	state, err := client.WaitFor(ctx, n)
	if err != nil {
		t.Errorf("%s's config follower ended at %d while waiting for committed revocation %d: %v",
			endpoint.name, client.Pin().GetVersion(), n, err)
		return
	}
	if !state.OnChain(pin) || state.SidecarRow(officeId).GetRevokedAt() != n {
		t.Errorf("%s's config follower did not verify the admin's committed revocation %d", endpoint.name, n)
		return
	}
	t.Logf("NET-2 %s verified committed revocation %d through its own config follower, starting at %d", endpoint.name, n, priorPin)
	wire := endpoint.currentWire()
	for {
		decision := wire.bridge.Decision()
		compiledPin := decision.BridgeState.GetAuth().GetVersion()
		revokedAt := client.State().SidecarRow(officeId).GetRevokedAt()
		generation := wire.bridge.Status().PolicyGeneration
		overlay := slices.ContainsFunc(decision.Overlay, func(entry device.PostureOverlayEntry) bool {
			return entry.Kind == device.PostureOverlaySidecarRevoke && entry.N == n && bytes.Equal(entry.Id, officeId.Bytes())
		})
		standing := slices.ContainsFunc(decision.BridgeState.GetIdentities(), func(identity *bridge.BridgeIdentity) bool {
			return bytes.Equal(identity.GetSidecarId(), officeId.Bytes()) && !identity.GetRevoked()
		})
		compiledDenial := n <= compiledPin && !standing
		status := fmt.Sprintf("%s follower=%d revoked-at=%d posture=%s/%d compiled=%d overlay=%t compiled-denial=%t egress=%d->%d",
			endpoint.name, client.Pin().GetVersion(), revokedAt, decision.State, decision.Pin.GetVersion(), compiledPin, overlay, compiledDenial, priorGeneration, generation)
		if revokedAt == n && n <= decision.Pin.GetVersion() && (overlay || compiledDenial) && priorGeneration < generation {
			t.Logf("office revocation %d published by %s", n, status)
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("office revocation %d did not reach %s", n, status)
			return
		case <-time.After(world.settings.AdoptPollInterval):
		}
	}
}

// An established TCP flow whose requests identify the responding LAN service.
type net2LanConnection struct {
	conn       net.Conn
	reader     *bufio.Reader
	world      *ItBridgeWorld
	clientName string
	address    netip.AddrPort
}

// Opens a TCP flow through the client's actual bridge, giving its first window
// time to come up under the same retry bound as the hosted bridge sweep.
func openNet2Lan(t testing.TB, ctx context.Context, world *ItBridgeWorld, client *itBridgeDevice, address netip.AddrPort) *net2LanConnection {
	t.Helper()
	var lastErr error
	for attempt := range world.settings.SweepTryCount {
		dialCtx, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
		conn, err := client.currentWire().DialTcp(dialCtx, address)
		cancel()
		if err == nil {
			t.Cleanup(func() { conn.Close() })
			return &net2LanConnection{conn: conn, reader: bufio.NewReader(conn), world: world, clientName: client.name, address: address}
		}
		lastErr = err
		if attempt+1 < world.settings.SweepTryCount {
			select {
			case <-ctx.Done():
				world.FailProgress(t, "open the office LAN", errors.Join(lastErr, ctx.Err()), nil)
			case <-time.After(world.settings.SweepPause):
			}
		}
	}
	world.FailProgress(t, "open the office LAN", lastErr, nil)
	return nil
}

// Exchanges a fresh request on the same TCP flow and verifies its respondent.
func (self *net2LanConnection) replyFrom(t testing.TB, office *itBridgeTarget) {
	t.Helper()
	nonce := self.world.nonce()
	showUserNetWords(self.clientName, office.name+"'s answer", self.readReply(t, office, nonce), nonce)
}

// Reads and verifies the complete response to the given fixture request.
func (self *net2LanConnection) readReply(t testing.TB, office *itBridgeTarget, nonce string) string {
	t.Helper()
	if err := self.conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := self.conn.Write(itBridgeRequest(self.clientName, nonce, self.address.String())); err != nil {
		t.Fatalf("send request to %s's LAN: %v", office.name, err)
	}
	line, err := self.reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply from %s's LAN: %v", office.name, err)
	}
	owner, _, err := itBridgeParseAnswer(line, nonce)
	if err != nil || owner != office.service.owner {
		t.Fatalf("the LAN replied from %q past %s's route: %v", owner, office.name, err)
	}
	return line
}

// A reset yields a terminal read error within the bound.
func (self *net2LanConnection) expectClosed(t testing.TB) {
	t.Helper()
	if err := self.conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var netErr net.Error
	if _, err := self.reader.ReadByte(); err == nil || errors.As(err, &netErr) && netErr.Timeout() {
		t.Errorf("the revoked office's client flow to %s stayed open: %v", self.address, err)
	}
}

// Waits for the LAN server itself to observe that its established sockets ended.
func waitNet2LanClosed(t testing.TB, ctx context.Context, service *itBridgeService) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		service.stateLock.Lock()
		open := len(service.conns)
		service.stateLock.Unlock()
		if open == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("the revoked office's LAN still has %d open sockets", open)
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}
