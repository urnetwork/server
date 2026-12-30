//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The owner's "it bridge" case (2026-11-21): "a bunch of ip subnets joining and leaving the network, and port forwards
// setting up and being removed, and clients sending traffic to the subnets. We need to make sure ip forwarding and
// port forwarding from gvisor clients reaches the right destinations." §17 on the World (world_test.go), through
// it_bridge_world_test.go's network:
//
//	subnets   S subnets join and leave the network concurrently, each behind its own forwarding device: a subnet joins
//	          by its device's BridgeRoute under the document's standing route rule (§17.7), and leaves by a reset
//	          BridgeWithdraw of it (§17.8's revocation row); a route grant that activates and expires or is revoked is
//	          §17's next way in and out, which TestE2eItBridgeRouteGrants runs (it_bridge_grants_test.go), and a bridge
//	          share another network accepts and the sharing network revokes is the last, which TestE2eItBridgeShares runs
//	          (it_bridge_shares_test.go)
//	forwards  P port forwards are set up and removed concurrently on H other devices: each a BridgeMap of its host's
//	          overlay address's port to a service on the host's loopback (§17.6's rule 1), removed by a reset
//	          BridgeWithdraw; every host claimed its overlay address first
//	clients   C clients send TCP, UDP and long-lived TCP streams to random addresses of the subnets and to the
//	          forwarded ports, and ICMP echoes to the hosts' overlay addresses (rule 3, the one place the design forwards
//	          an echo the case can answer on the test host), through their gVisor stacks and routers, continuously, in
//	          bursts of concurrent attempts with random pauses between
//	chaos     mid-run, a subnet's device's bridge restarts on its posture store, the exchange's connect handler restarts,
//	          and a forward host's bridge restarts
//	tier      the network runs on the World's own tier, §20.4's Community column, whose limit of devices the World does
//	          not enforce unless it is given one, for the case's 18 sidecars are more than Community's; a share's two
//	          networks subscribe to Pro (ItBridgeSettings.Pro)
//
// and the oracle, over every attempt and over every request each destination received:
//
//   - every flow that reached a destination reached the one that owns the prefix or the port it was sent to (its
//     answer names its owner, and each destination checks the address it was sent to), the longest prefix the client
//     routes winning, and only from a client the document grants that prefix, port and protocol: a denied source never
//     reaches a denied range or port, and a subnet's address its clients route never falls back to the campus around
//     it; a route grant in force grants as the document does, and a share's reacher in another network reaches only the
//     share's targets, through their aliases, while the share is in force;
//   - nothing reaches a subnet or a forward before its filing began, nor later than LeaveBound after its withdrawal
//     returned, not even over a TCP stream opened before it: past the bound it is refused or unreachable, never
//     delivered to a stale or wrong owner;
//   - each incarnation is reached in its stable window, outside chaos, and after the churn every subnet and forward,
//     joined again, is reached by every client its rules grant and by no other (the sweeps);
//   - no link's own NAT dialed anything locally;
//   - while the links are up, server counts no more sidecar clients of a network connected than the network has
//     sidecars, and no more devices (CheckSidecarClients): a link's window clients count none of their own;
//   - the transfer balance reconciles exactly at the end, as §20.6 bills each contract: every byte drawn from the
//     network's balances is a debit on a meter or what escrow paid for a share contract the network dialed, which no
//     meter counts (§20.6's share row: a cross-network share is FriendsAndFamily, escrowed as Public from the dialer's
//     network, both directions; owner decision 11), the relay meter's debits are exactly each relayed contract's
//     settled count and each share contract's payout its own, recomputed from its close reports, none overdraws, and
//     together with what went between two devices directly, which no meter counts (owner decision 1593), they cover at
//     least the bytes the clients moved; every network of the case alike. TestE2eItBridgeStatic's network turns its
//     direct links off, so each byte of it is relayed and paid.
//
// What the case found in the product, and where each stands (2026-11-22):
//
//	fixed     an activated route grant compiled into no table entry and no route row (route-grant-compile, sidecar
//	          eb98e5e4 to a72d7d95), and AclEngine's checks and the save's ip: tests read its sealed detail by one
//	          reader (acl-engine-route-grants, ae8a1fc8 and e9cf5cd1): TestE2eItBridgeRouteGrants asserts both compiles'
//	          rows and the save's QD-1164 side
//	fixed     no share host held FriendsAndFamily, so the platform refused every share link's contracts
//	          (share-provide-mode, sidecar f7bbf694 to c0a4fe79): the share's reacher must reach each target
//	fixed     nothing fed a DnsClient its label table (dns-feed-labels-wiring, sidecar a5409d64 to 45f167c2): Y's save
//	          resolves network:X with no stand-in
//	fixed     share escrow went unreconciled (share-contract-metering, server 92034416e to 00c10ee3f): the ledgers
//	          read each share contract as §20.6 bills it
//	fixed     ActivateShare built its grant's action afresh at every call, so no admin's decision was spent
//	          (listen-actions-mcp-tls, sidecar c991dd0d to 70452cd9): the share's activation spends its decision into
//	          the grant it activates, once, where the case activated in ActivateShare's place before
//	fixed     server counted a sidecar's window clients against sidecar_clients (window-clients-limit, server
//	          f8b013543), a limit that refuses nobody since owner decision 1515: the case runs on the Community column
//	          again, where it ran on Pro before, and TestE2eItBridgeLinksPastSidecarClients holds the count at a limit
//	          of devices (concurrent_clients) one past the sidecars
//	fixed     §16.6's stock gate held every exposure for a person's decision, even one the document's standing route or
//	          dial rule covers (approval-gate-standing-exposures, sidecar 99d7f101 to e1c83b88): every filing device
//	          runs the stock gate alone (World.InstallApprovalGate), where the World's worldDeviceGate approved the
//	          exposures before, so an exposure the gate held for a person now fails its join
//	fixed     no bootstrap drew a network's first bridge block (§17.4; bridge-block-bootstrap, sidecar 58fd1846 to
//	          a49e3bff): each network runs on the block its bootstrap drew, which the case reads and holds every host's
//	          claimed address and every device's compile to (it_bridge_world_test.go's readBlock), where its owner set
//	          one as an admin's act before, which once the bootstrap drew replaced the draw, left it draining for 10
//	          minutes, and was refused as the block itself in one draw of 62
//
// What the case got wrong in itself, fixed here: the churn's comeback probe picked any client the document grants a
// destination's address, and a client no rule of a nested subnet's names reaches the campus there, so a subnet's
// incarnation probed so was left to the random traffic; bridge-block-bootstrap's run at a49e3bff failed the liveness
// row that way (subnet-3's incarnation 2, one granted attempt and no arrival in a 4 s window: the probe's campus answer
// at once and JoinedHoldMin, opened as router-0's chaos restart ended, since a join is adopted once every bridge is,
// router-0's restarted one among them). The probe now picks a client the target itself answers, and the liveness row
// names each granted attempt of a window it fails.
//
// On every fix, e2e-headers-final's run passed all five cases (2026-11-23, server e4a38cd64 on sidecar c88a64af):
// TestE2eItBridge in 162 s, TestE2eItBridgeStatic in 89 s, TestE2eItBridgeRouteGrants in 242 s,
// TestE2eItBridgeShares in 318 s and TestE2eItBridgeLinksPastSidecarClients in 106 s.
//
// Run it through the build's wrapper: -tags 'sidecar_e2e sidecar_pending sidecar_localstack' -run TestE2eItBridge.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
)

// The case: setup, the joins, a sweep, the churn with traffic and chaos, a sweep again, the oracle and the ledgers.
func TestE2eItBridge(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		// the links go directly where they can, as a network's do unless it turns that off
		settings.Wire = DefaultItBridgeWireSettings()
		settings.Wire.Direct = true
		runItBridge(t, settings)
	})
}

// The case's static half, smaller and with no churn: every subnet and forward joins, and every client reaches exactly
// what the document grants it, by TCP, UDP and ICMP, in the sweep; then the oracle and the ledgers. The network's
// direct_links is off, so its links relay every byte, which the network pays, though they would ask for a direct way.
func TestE2eItBridgeStatic(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.SubnetCount = 2
		settings.ForwardCount = 2
		settings.ForwardHostCount = 1
		settings.ClientCount = 3
		settings.Wire = DefaultItBridgeWireSettings()
		settings.Wire.Direct = true
		settings.DirectLinksOff = true
		world := NewItBridgeWorld(t, settings)
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := world.JoinAll(ctx); err != nil {
			world.FailProgress(t, "the joins", err, nil)
		}
		for _, err := range world.Sweep(ctx, "sweep") {
			t.Errorf("sweep: %v", err)
		}
		world.CheckSidecarClients(ctx, t)
		world.Check(t)
		world.LogBridges(t)
		world.Reconcile(ctx, t)
		world.Summarize(t)
	})
}

// Links that ask for a direct way and never get one, as those of a device behind a proxy, whose window clients open no
// peer connection: the relay carries every byte of theirs, so the network's balances pay for every byte, though the
// contracts ride a stream (owner decision 10: relayed same-network traffic counts, and only what goes peer to peer
// does not).
func TestE2eItBridgeNeverDirect(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.SubnetCount = 1
		settings.ForwardCount = 1
		settings.ForwardHostCount = 1
		settings.ClientCount = 2
		settings.Wire = DefaultItBridgeWireSettings()
		settings.Wire.Direct, settings.Wire.NoPeerConnections = true, true
		world := NewItBridgeWorld(t, settings)
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := world.JoinAll(ctx); err != nil {
			world.FailProgress(t, "the joins", err, nil)
		}
		for _, err := range world.Sweep(ctx, "sweep") {
			t.Errorf("sweep: %v", err)
		}
		world.Check(t)
		world.LogBridges(t)
		world.ReconcileNeverDirect(ctx, t)
		world.Summarize(t)
	})
}

// Route grants joining a subnet to a client's reach and taking it out again (it_bridge_grants_test.go): every client
// the document denies a subnet asks a route grant on it, which the owner's device approves and the client's gate
// spends in a GrantActivate; while the grant is in force the client must reach the subnet by TCP and UDP, its table
// holding the subnet's entry and the subnet's device's rows its route row, and once the grant expires or is revoked,
// past LeaveBound, nothing reaches the subnet from it. Then a sweep, the oracle and the ledgers, as the case's.
func TestE2eItBridgeRouteGrants(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.SubnetCount = 3
		settings.ForwardCount = 1
		settings.ForwardHostCount = 1
		settings.ClientCount = 3
		settings.CampusPrefix = netip.Prefix{}
		settings.RouteGrants = true
		world := NewItBridgeWorld(t, settings)
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := world.JoinAll(ctx); err != nil {
			world.FailProgress(t, "the joins", err, nil)
		}
		for _, err := range world.Sweep(ctx, "sweep") {
			t.Errorf("sweep: %v", err)
		}
		world.RouteGrantCycle(ctx, t)
		for _, err := range world.Sweep(ctx, "last sweep") {
			t.Errorf("last sweep: %v", err)
		}
		world.CheckSidecarClients(ctx, t)
		world.Check(t)
		world.LogBridges(t)
		world.Reconcile(ctx, t)
		world.Summarize(t)
	})
}

// A bridge share between two networks of the case (it_bridge_shares_test.go): X, the case's network, shares its host's
// forward and its router's subnet with Y, a second network whose document lets its first client reach X; Y's owner
// accepts, X's owner activates the share as its preview showed it, and the alias tables are checked at both ends and in
// each compile; while the share is in force Y's first client must reach each target through its alias, by every
// protocol the target takes, and Y's second client never, nor the first anything beside the share (ProbeBeside): a second
// forward of the same host among it; once X revokes the share and Y releases its aliases, past
// LeaveBound, nothing reaches X's targets from Y. Then a sweep of X, the oracle of both networks and their ledgers. Past
// their bootstraps' the networks publish five config bases, X's document and share grant and Y's two documents and its
// share signer, each network at one a minute (§7.9's config_bases_per_min), so the case's bound is past the
// conventions' 10 minutes.
func TestE2eItBridgeShares(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.SubnetCount = 1
		settings.ForwardCount = 2
		settings.ForwardHostCount = 1
		// one for each forward: the document's matrix names no client for a second forward where the network has one
		settings.ClientCount = 2
		settings.CampusPrefix = netip.Prefix{}
		settings.ShareTargets = true
		// both networks on Pro
		settings.Pro = true
		worldSettings := DefaultWorldSettings()
		worldSettings.AclContractGate = true
		worldSettings.Hosts.CaseTimeout = 25 * time.Minute
		// a share never reached prints its host's session lines, which the frames between them would push out
		worldSettings.DumpLogLineCount = 20000
		settings.World = worldSettings
		x := NewItBridgeWorld(t, settings)
		ctx, cancel := x.world.StepContext(t.Context(), x.world.HostsSettings().CaseTimeout)
		defer cancel()
		// X past §21.7's probation, which gives no outbound share, before anything api runs reads its standing; then what
		// api's process installs at its start and the World's api does not, an invite's standing among it
		if err := worldAgeNetwork(ctx, x.network.NetworkId, settings.ShareNetworkAge); err != nil {
			t.Fatal(err)
		}
		x.world.T3().OnClose(itBridgeInstallAbuseStanding(x.world.T3().Context()))
		if err := x.JoinAll(ctx); err != nil {
			x.FailProgress(t, "the joins", err, nil)
		}
		for _, err := range x.Sweep(ctx, "sweep") {
			t.Errorf("sweep: %v", err)
		}
		zone, err := worldDeviceZone(ctx, x.owner.t3)
		if err != nil {
			t.Fatalf("X's label: %v", err)
		}
		ySettings := DefaultItBridgeSettings()
		ySettings.NetworkName = "itc"
		ySettings.DeviceNamePrefix = "y-"
		ySettings.SubnetCount = 0
		ySettings.ForwardCount = 0
		ySettings.ForwardHostCount = 0
		ySettings.ClientCount = 2
		ySettings.CampusPrefix = netip.Prefix{}
		ySettings.Pro = true
		ySettings.Seed = settings.Seed + 1
		y := x.AddPeer(t, ySettings)
		// Y's first client reaches X: the share's one reacher
		share := x.NewShare(y, []*itBridgeTarget{x.forwards[0], x.subnets[0]}, y.clients[:1])
		share.SaveAcceptingDocument(ctx, t, zone.Label)
		share.Cycle(ctx, t)
		for _, err := range x.Sweep(ctx, "last sweep") {
			t.Errorf("last sweep: %v", err)
		}
		x.Check(t)
		y.Check(t)
		x.LogBridges(t)
		y.LogBridges(t)
		x.Reconcile(ctx, t)
		x.Summarize(t)
		y.Summarize(t)
	})
}

// §20.8's table on the forwarding path: a sidecar's window clients count no device of their own (its sidecar counts
// once), and §17's links are capped by nothing but the transfer balance (R-BRIDGE-11, owner decision 66). A small
// network on the World's own tier, its concurrent_clients one past its sidecars, so every sidecar connects and every
// link's window client must too: each granted pair is reached in the sweep, and server counts no more connected
// sidecar clients or devices than the network has sidecars (CheckSidecarClients). With sidecar_clients as the limit,
// which refuses nobody since owner decision 1515, it failed until window-clients-limit (server f8b013543): server
// counted every strict_exp client, which a client's children inherit at mint, so all but the first link's window client
// were closed at the exchange with 4001 client limit exceeded and held off for minutes; the mark is now a sidecar's own
// client alone.
func TestE2eItBridgeLinksPastSidecarClients(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.Pro = false
		settings.SubnetCount = 1
		settings.ForwardCount = 1
		settings.ForwardHostCount = 1
		settings.ClientCount = 2
		settings.CampusPrefix = netip.Prefix{}
		sidecarCount := 1 + settings.SubnetCount + settings.ForwardHostCount + settings.ClientCount
		worldSettings := DefaultWorldSettings()
		t3Settings := sidecart3.DefaultT3WorldSettings()
		limits := *t3Settings.SidecarLimits
		limits.FreeDevices = sidecarCount + 1
		t3Settings.SidecarLimits = &limits
		worldSettings.T3 = t3Settings
		settings.World = worldSettings
		world := NewItBridgeWorld(t, settings)
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := world.JoinAll(ctx); err != nil {
			world.FailProgress(t, "the joins", err, nil)
		}
		for _, err := range world.Sweep(ctx, "sweep") {
			t.Errorf("sweep: %v", err)
		}
		world.CheckSidecarClients(ctx, t)
		world.Check(t)
		world.LogBridges(t)
		world.Summarize(t)
	})
}

// §20.8's counts on the forwarding path, read while the links are up: server counts no more sidecar clients of the
// network connected than the network has sidecars, its owner's and every bridging device's, and no more devices against
// concurrent_clients, since a sidecar's window clients and its forwarding client count none of their own
// (window-clients-limit, server f8b013543; owner decision 1515). The counts are logged either way, with how many window
// clients the links opened.
func (self *ItBridgeWorld) CheckSidecarClients(ctx context.Context, t testing.TB) {
	t.Helper()
	sidecarCount := 1 + len(self.devices)
	windowClientCount := 0
	for _, device := range self.devices {
		if wire := device.currentWire(); wire != nil {
			windowClientCount += wire.links.WindowClientCount()
		}
	}
	connected, devices, err := itBridgeConnectedCounts(ctx, self.network.NetworkId)
	if err != nil {
		t.Errorf("%s: %v", self.settings.NetworkName, err)
		return
	}
	if int64(sidecarCount) < connected {
		t.Errorf("server counts %d connected sidecar clients for %s, a network of %d sidecars whose links opened %d window clients: "+
			"a sidecar's window clients count as sidecars, which §20.8 exempts", connected, self.settings.NetworkName, sidecarCount, windowClientCount)
	}
	if int64(sidecarCount) < devices {
		t.Errorf("server counts %d connected devices for %s, a network of %d sidecars whose links opened %d window clients: "+
			"what runs on a device counts against concurrent_clients beside it", devices, self.settings.NetworkName, sidecarCount, windowClientCount)
	}
	t.Logf("%s: server counts %d connected sidecar clients and %d devices for its %d sidecars, whose links opened %d window clients",
		self.settings.NetworkName, connected, devices, sidecarCount, windowClientCount)
}

// The case on settings.
func runItBridge(t testing.TB, settings *ItBridgeSettings) {
	world := NewItBridgeWorld(t, settings)
	ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
	defer cancel()
	if err := world.JoinAll(ctx); err != nil {
		world.FailProgress(t, "the first joins", err, nil)
	}
	for _, err := range world.Sweep(ctx, "first sweep") {
		t.Errorf("first sweep: %v", err)
	}
	world.Churn(ctx)
	if err := world.JoinAll(ctx); err != nil {
		world.FailProgress(t, "the last joins", err, nil)
	}
	for _, err := range world.Sweep(ctx, "last sweep") {
		t.Errorf("last sweep: %v", err)
	}
	world.CheckSidecarClients(ctx, t)
	world.Check(t)
	world.LogBridges(t)
	world.Reconcile(ctx, t)
	world.Summarize(t)
}

// Logs each device's bridge line while the bridges still run, before the ledgers end them.
func (self *ItBridgeWorld) LogBridges(t testing.TB) {
	for _, device := range self.devices {
		t.Logf("bridge %s", self.deviceProgress(device))
	}
}

// Joins every subnet and forward that is out, concurrently.
func (self *ItBridgeWorld) JoinAll(ctx context.Context) error {
	var group sync.WaitGroup
	errs := make([]error, len(self.routes())+len(self.forwards))
	for index, target := range slices.Concat(self.routes(), self.forwards) {
		newest := target.timeline.newest()
		if newest != nil && newest.WithdrawAt.IsZero() {
			continue
		}
		group.Go(func() {
			errs[index] = self.Join(ctx, target)
		})
	}
	group.Wait()
	return errors.Join(errs...)
}

// Every client to every destination over every protocol it takes, at once: a pair the document grants must be reached
// within SweepTryCount tries, and a pair it denies is tried SweepDeniedTryCount times, which the oracle holds to never
// being answered. The errors.
func (self *ItBridgeWorld) Sweep(ctx context.Context, phase string) []error {
	var group sync.WaitGroup
	errsLock := sync.Mutex{}
	errs := []error{}
	fail := func(err error) {
		errsLock.Lock()
		defer errsLock.Unlock()
		errs = append(errs, err)
	}
	for _, client := range self.clients {
		for _, target := range self.targets() {
			for _, protocol := range target.protocols() {
				group.Go(func() {
					granted := self.granted(client.clientIndex(), target, protocol)
					tryCount := self.settings.SweepTryCount
					if !granted {
						tryCount = self.settings.SweepDeniedTryCount
					}
					var last *ItBridgeAttempt
					for try := range tryCount {
						if 0 < try {
							select {
							case <-ctx.Done():
								return
							case <-time.After(self.settings.SweepPause):
							}
						}
						last = self.Attempt(ctx, phase, client, target, protocol)
						if last.Reached && granted {
							return
						}
					}
					if granted {
						fail(fmt.Errorf("%s never reached %s over %s in %d tries, last at %s: %s", client.name, target.name, protocol, self.settings.SweepTryCount, last.Address, last.Err))
					}
				})
			}
		}
	}
	group.Wait()
	return errs
}

// The churn: every subnet and forward leaves and joins again ChurnCycleCount times, each on a burst of its own, while
// every client sends its traffic and chaos restarts a subnet's device, the connect handler and a host; then the traffic
// stops. A stall dumps progress and fails the test; each burst's errors fail it after.
func (self *ItBridgeWorld) Churn(ctx context.Context) {
	t := self.t
	settings := self.settings
	stop := make(chan struct{})
	var traffic sync.WaitGroup
	for _, client := range self.clients {
		traffic.Go(func() {
			self.traffic(ctx, client, stop)
		})
	}
	bursts := []*WorldBurst{}
	for _, target := range slices.Concat(self.subnets, self.forwards) {
		bursts = append(bursts, &WorldBurst{
			Name:      target.name,
			StepCount: 2 * settings.ChurnCycleCount,
			Step: func(ctx context.Context, index int, random *rand.Rand) error {
				hold := func(low time.Duration, high time.Duration) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(low + time.Duration(random.Int64N(int64(max(0, high-low))+1))):
						return nil
					}
				}
				if index%2 == 0 {
					if err := hold(settings.JoinedHoldMin, settings.JoinedHoldMax); err != nil {
						return err
					}
					return self.Leave(ctx, target)
				}
				if err := hold(settings.LeftHoldMin, settings.LeftHoldMax); err != nil {
					return err
				}
				if err := self.Join(ctx, target); err != nil {
					return err
				}
				self.probeComeback(ctx, target, random)
				return nil
			},
		})
	}
	churnStart := time.Now()
	chaosSteps := []struct {
		after time.Duration
		run   func(ctx context.Context) error
	}{
		{after: settings.ChaosDeviceAfter, run: func(ctx context.Context) error { return self.RestartDevice(ctx, self.subnets[0].device) }},
		{after: settings.ChaosHandlerAfter, run: self.RestartHandler},
		{after: settings.ChaosSecondHostAfter, run: func(ctx context.Context) error { return self.RestartDevice(ctx, self.hosts[0]) }},
	}
	bursts = append(bursts, &WorldBurst{
		Name:      "chaos",
		StepCount: len(chaosSteps),
		Step: func(ctx context.Context, index int, random *rand.Rand) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Until(churnStart.Add(chaosSteps[index].after))):
			}
			return chaosSteps[index].run(ctx)
		},
	})
	burstSettings := DefaultWorldBurstSettings()
	burstSettings.Seed = settings.Seed
	err := RunBursts(ctx, t, "it bridge churn", bursts, burstSettings)
	close(stop)
	traffic.Wait()
	if err != nil {
		self.FailProgress(t, "the churn", err, bursts)
	}
	FailBurstErrors(t, bursts)
}

// Probes a subnet or forward the churn joined again from one client and protocol its rules grant, picked at random,
// until an attempt reaches it or ComebackTryCount tries: the oracle's liveness row then judges each incarnation the
// churn joins by attempts made for it, where the random traffic may pick another destination for the whole window.
// Only a client the target itself answers is picked: one no rule of a nested subnet's names routes the subnet's
// addresses by the campus's rule, so the campus answers its probe at once and the subnet's incarnation is left to the
// random traffic, which is how subnet-3's incarnation 2 went unprobed when bridge-block-bootstrap's run saw its 4 s
// window reached by nothing.
func (self *ItBridgeWorld) probeComeback(ctx context.Context, target *itBridgeTarget, random *rand.Rand) {
	type pair struct {
		client   *itBridgeDevice
		protocol string
	}
	pairs := []pair{}
	for _, client := range self.clients {
		if self.answerer(client.clientIndex(), target) != target {
			continue
		}
		for _, protocol := range target.protocols() {
			if self.granted(client.clientIndex(), target, protocol) {
				pairs = append(pairs, pair{client: client, protocol: protocol})
			}
		}
	}
	if len(pairs) == 0 {
		return
	}
	chosen := pairs[random.IntN(len(pairs))]
	for try := range self.settings.ComebackTryCount {
		if 0 < try {
			select {
			case <-ctx.Done():
				return
			case <-time.After(self.settings.SweepPause):
			}
		}
		if self.Attempt(ctx, "comeback", chosen.client, target, chosen.protocol).Reached {
			return
		}
	}
}

// One client's traffic until stop: bursts of up to BurstAttemptCount concurrent attempts, each to a random destination
// over one of its protocols, a TCP one a stream at times, with a random pause before each burst.
func (self *ItBridgeWorld) traffic(ctx context.Context, client *itBridgeDevice, stop <-chan struct{}) {
	targets := self.targets()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-time.After(self.between(0, self.settings.BurstPauseMax)):
		}
		var burst sync.WaitGroup
		for range 1 + self.intN(self.settings.BurstAttemptCount) {
			target := targets[self.intN(len(targets))]
			protocols := target.protocols()
			protocol := protocols[self.intN(len(protocols))]
			if protocol == "tcp" && self.intN(4) == 0 {
				protocol = "stream"
			}
			burst.Go(func() {
				self.Attempt(ctx, "churn", client, target, protocol)
			})
		}
		burst.Wait()
	}
}

// A client of the case by its name, nil for none.
func (self *ItBridgeWorld) clientNamed(name string) *itBridgeDevice {
	for _, client := range self.clients {
		if client.name == name {
			return client
		}
	}
	return nil
}

// The oracle (the file's header), over every attempt, every destination's arrivals, every dialer's dials and every
// link's local dials. Each violation fails t.
func (self *ItBridgeWorld) Check(t testing.TB) {
	t.Helper()
	bound := self.settings.LeaveBound
	for _, attempt := range self.Attempts() {
		if !attempt.Reached {
			continue
		}
		where := fmt.Sprintf("%s's %s to %s (%s) in %s, %s to %s", attempt.Client.name, attempt.Protocol, attempt.Target.name, attempt.Address,
			attempt.Phase, attempt.Start.Format(time.RFC3339Nano), attempt.End.Format(time.RFC3339Nano))
		if attempt.Owner != attempt.Expected.name {
			t.Errorf("%s reached %s, not %s, which owns the address for it", where, attempt.Owner, attempt.Expected.name)
		}
		if !attempt.Granted && !self.grantedOver(attempt.Client, attempt.Expected, attempt.Protocol, attempt.Start, attempt.End) {
			t.Errorf("%s was answered, and neither the document nor a route grant within %s of its end grants it", where, bound)
		}
		if attempt.Expected.timeline != nil && !attempt.Expected.timeline.Allows(attempt.Start, attempt.End, bound) {
			t.Errorf("%s was answered outside every incarnation of %s, %s", where, attempt.Expected.name, self.describeTimeline(attempt.Expected))
		}
	}
	for _, target := range slices.Concat(self.routes(), self.forwards) {
		for _, arrival := range target.service.Arrivals() {
			where := fmt.Sprintf("%s's %s request to %s at %s", arrival.Client, arrival.Network, arrival.Destination, arrival.At.Format(time.RFC3339Nano))
			client := self.clientNamed(arrival.Client)
			if client == nil {
				// another network's client, which only a share this network gave lets in (it_bridge_shares_test.go)
				if err := self.checkShareArrival(target, arrival); err != nil {
					t.Errorf("%s reached %s: %v", where, target.name, err)
				}
				continue
			}
			if !self.grantedOver(client, target, arrival.Network, arrival.At, arrival.At) {
				t.Errorf("%s reached %s, which the document denies it and no route grant within %s of its end gave it", where, target.name, bound)
			}
			if target == self.campus {
				// a nested subnet's address the client routes reaches that subnet's device or nothing, never the
				// broader campus (§17.7's longest prefix and HA rows)
				if address, err := netip.ParseAddrPort(arrival.Destination); err == nil {
					if subnet := self.nestedSubnet(address.Addr()); subnet != nil && self.routesSubnet(client.clientIndex(), subnet) {
						t.Errorf("%s fell back to the campus, and the client routes %s, %s", where, subnet.name, self.describeTimeline(subnet))
					}
				}
			}
			if !target.timeline.Allows(arrival.At, arrival.At, bound) {
				t.Errorf("%s reached %s outside every incarnation, %s", where, target.name, self.describeTimeline(target))
			}
			if !self.destinationOf(target, arrival.Destination) {
				t.Errorf("%s reached %s, which owns no such destination", where, target.name)
			}
		}
	}
	for _, device := range self.devices {
		for _, dial := range device.dialer.Dials() {
			if dial.Owner != "" {
				continue
			}
			// rule 3's loopback pass-through of a hosted address's port no map holds, which the dialer refuses as a
			// loopback port nobody listens on
			if device.hostIndex() < 0 || !self.forwardPortOfHost(device, dial.Address) {
				t.Errorf("%s's NAT dialed %s %s, which no destination of its holds", device.name, dial.Network, dial.Address)
			}
		}
		if wire := device.currentWire(); wire != nil {
			if dials := wire.links.LocalDials(); 0 < len(dials) {
				t.Errorf("%s's links dialed locally: %v", device.name, dials)
			}
		}
	}
	self.checkLiveness(t)
}

// Whether destination, as a client sent it, is target's: an address of its subnet on the service port, or its host's
// overlay address and its port.
func (self *ItBridgeWorld) destinationOf(target *itBridgeTarget, destination string) bool {
	address, err := netip.ParseAddrPort(destination)
	if err != nil {
		return false
	}
	switch target.kind {
	case itBridgeTargetSubnet:
		return target.prefix.Contains(address.Addr()) && address.Port() == self.settings.SubnetServicePort
	case itBridgeTargetForward:
		return address.Addr() == self.hostAddresses[target.device.hostIndex()] && address.Port() == target.port
	}
	return false
}

// Whether address, as a host's NAT dialed it, is 127.0.0.1 and the port of one of the host's forwards: rule 3's
// pass-through.
func (self *ItBridgeWorld) forwardPortOfHost(host *itBridgeDevice, address string) bool {
	parsed, err := netip.ParseAddrPort(address)
	if err != nil || !parsed.Addr().IsLoopback() {
		return false
	}
	for _, forward := range self.forwards {
		if forward.device == host && forward.port == parsed.Port() {
			return true
		}
	}
	return false
}

// Each incarnation of each subnet and forward whose stable window, from its adoption to its withdrawal's start, runs
// LivenessMinWindow or more and meets no chaos at its device or everywhere, reached at least once inside it.
func (self *ItBridgeWorld) checkLiveness(t testing.TB) {
	t.Helper()
	for _, target := range slices.Concat(self.routes(), self.forwards) {
		arrivals := target.service.Arrivals()
		for _, incarnation := range target.timeline.Incarnations() {
			if incarnation.AdoptedAt.IsZero() {
				continue
			}
			end := incarnation.WithdrawAt
			if end.IsZero() {
				end = time.Now()
			}
			if end.Sub(incarnation.AdoptedAt) < self.settings.LivenessMinWindow ||
				self.chaosOverlaps(target.device, incarnation.AdoptedAt, end, self.settings.LeaveBound) {
				continue
			}
			reached := slices.ContainsFunc(arrivals, func(arrival *ItBridgeArrival) bool {
				return !arrival.At.Before(incarnation.AdoptedAt) && arrival.At.Before(end)
			})
			if !reached {
				attempts := []string{}
				for _, attempt := range self.Attempts() {
					// one still on its way as the withdrawal began may arrive after it, and is judged by its own outcome alone
					if attempt.Expected == target && attempt.Granted && !attempt.Start.Before(incarnation.AdoptedAt) && attempt.End.Before(end) {
						attempts = append(attempts, fmt.Sprintf("%s's %s in %s to %s, %s to %s: %s", attempt.Client.name, attempt.Protocol, attempt.Phase,
							attempt.Address, itBridgeTime(attempt.Start), itBridgeTime(attempt.End), attempt.Err))
					}
				}
				// a window no granted attempt ran whole in has nothing to judge: the churn's probe gives every incarnation it
				// joins its attempts, and the sweeps judge the ones joined before them
				if len(attempts) == 0 {
					t.Logf("%s's incarnation %d had no whole granted attempt in its stable window %s to %s",
						target.name, incarnation.Number, incarnation.AdoptedAt.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
					continue
				}
				t.Errorf("%s's incarnation %d was reached by nothing in its stable window %s to %s, %d granted attempts there: %s",
					target.name, incarnation.Number, incarnation.AdoptedAt.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), len(attempts),
					strings.Join(attempts, "; "))
			}
		}
	}
}

// A target's timeline as one line for a failure's message.
func (self *ItBridgeWorld) describeTimeline(target *itBridgeTarget) string {
	return describeItBridgeTimeline(target.timeline)
}

// A timeline as one line.
func describeItBridgeTimeline(timeline *itBridgeTimeline) string {
	parts := []string{}
	for _, incarnation := range timeline.Incarnations() {
		parts = append(parts, fmt.Sprintf("#%d filed %s landed %s at %d adopted %s, withdraw %s withdrawn %s at %d adopted %s",
			incarnation.Number, itBridgeTime(incarnation.FiledAt), itBridgeTime(incarnation.LandedAt), incarnation.Pin, itBridgeTime(incarnation.AdoptedAt),
			itBridgeTime(incarnation.WithdrawAt), itBridgeTime(incarnation.WithdrawnAt), incarnation.WithdrawPin, itBridgeTime(incarnation.WithdrawAdoptedAt)))
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

// A time for a message, "-" for none.
func itBridgeTime(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Format("15:04:05.000")
}

// The ledgers at the end (the file's header's last row): every bridge and every sidecar of this network and its peers
// ended, so each relayed and share contract is closed by both its parties, then each network's relayed contracts with
// their close reports and the relay meter's rows, all read before the flush moves them, and the share contracts between
// the networks once each settled and its debit was flushed to its dialer's balances, then the World's ledgers,
// flushed, each network's reconciled on its own.
func (self *ItBridgeWorld) Reconcile(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	networks := append([]*ItBridgeWorld{self}, self.peers...)
	self.stateLock.Unlock()
	for _, network := range networks {
		network.stopWires()
	}
	self.world.T3().CloseNetworks()
	ledgerCtx, cancel := context.WithTimeout(ctx, self.settings.LedgerTimeout)
	defer cancel()
	contracts := make([][]*ItBridgeRelayedContract, len(networks))
	stayedOpenCounts := make([]int, len(networks))
	for index, network := range networks {
		contracts[index], stayedOpenCounts[index] = network.closedContracts(ctx, ledgerCtx, t)
	}
	shares := self.settledShareContracts(ctx, ledgerCtx, t, networks)
	ledgers, err := self.world.ReadLedgers(ctx, time.Time{})
	if err != nil {
		t.Fatalf("the ledgers: %v", err)
	}
	for index, network := range networks {
		network.reconcileLedgers(t, ledgers, contracts[index], stayedOpenCounts[index], shares)
	}
}

// The ledgers of a network whose links asked for a direct way that none of them got: once its wires and sidecars ended
// and every contract between its clients closed, its relay meter debited at least what its clients moved over the links,
// and its balances lost what its meters debited and no more.
func (self *ItBridgeWorld) ReconcileNeverDirect(ctx context.Context, t testing.TB) {
	t.Helper()
	networkId := self.network.NetworkId
	self.stopWires()
	self.world.T3().CloseNetworks()
	ledgerCtx, cancel := context.WithTimeout(ctx, self.settings.LedgerTimeout)
	defer cancel()
	streamBound, open := 0, 0
	for {
		contracts, err := itBridgeDeviceContracts(ctx, networkId)
		if err != nil {
			t.Fatalf("%s's contracts: %v", self.settings.NetworkName, err)
		}
		streamBound, open = 0, 0
		for _, contract := range contracts {
			if contract.StreamBound {
				streamBound += 1
			}
			if contract.Pending() {
				open += 1
			}
		}
		if open == 0 {
			break
		}
		select {
		case <-ledgerCtx.Done():
			t.Fatalf("%d of the %d contracts between %s's clients stayed open or not booked past the ledgers' bound of %s", open, len(contracts), self.settings.NetworkName,
				self.settings.LedgerTimeout)
		case <-time.After(self.settings.LedgerPollInterval):
		}
	}
	if streamBound == 0 {
		t.Fatalf("no link asked for a direct way, so the case shows nothing. %s", itBridgeOwnContracts(ctx, networkId))
	}
	ledgers, err := self.world.ReadLedgers(ctx, time.Time{})
	if err != nil {
		t.Fatalf("the ledgers: %v", err)
	}
	ledger := ledgers.Networks[networkId]
	payload := int64(self.reachedPayloadByteCount())
	relay, metered := ledgers.Meters.ByteCount(networkId, sidecar.QuotaMeterRelay), ledgers.Meters.TotalByteCount(networkId)
	if payload == 0 {
		t.Fatal("the clients reached nothing, so the case shows nothing")
	}
	if relay < payload {
		t.Errorf("the relay carried the %d B that %s's clients moved, and its meter debited %d B. %s", payload, self.settings.NetworkName, relay,
			itBridgeOwnContracts(ctx, networkId))
	}
	if ledger.DebitedByteCount() != metered || ledger.BalanceByteCount < 0 {
		t.Errorf("%s's balances lost %d B and hold %d B, and its meters debited %d B", self.settings.NetworkName, ledger.DebitedByteCount(), ledger.BalanceByteCount, metered)
	}
	t.Logf("%s's clients moved %d B over links with no direct way, on %d contracts of a stream; the relay meter debited %d B", self.settings.NetworkName, payload, streamBound, relay)
}

// The bytes of the requests and answers of every attempt that reached its destination.
func (self *ItBridgeWorld) reachedPayloadByteCount() int {
	payload := 0
	for _, attempt := range self.Attempts() {
		if attempt.Reached {
			payload += attempt.PayloadByteCount
		}
	}
	return payload
}

// The share contracts between the case's networks, every contract between clients of two of them, once each one
// settled and its debit was flushed to its dialer's balances (itBridgeFlushTransferDebits), the flush run before each
// read; past ledgerCtx's bound, the ones that did not are reported and kept, since their escrow is still reserved from
// the balances, which the ledgers then count (reconcileLedgers). ctx bounds the flushes and reads, which run once
// more past the bound, as the relayed contracts' wait reads before it ends.
func (self *ItBridgeWorld) settledShareContracts(ctx context.Context, ledgerCtx context.Context, t testing.TB, networks []*ItBridgeWorld) []*ItBridgeShareContract {
	t.Helper()
	for {
		if err := itBridgeFlushTransferDebits(ctx, self.settings.LedgerFlushBalanceCount); err != nil {
			t.Fatalf("the transfer debits: %v", err)
		}
		// each pair of networks read once, from the earlier
		shares := []*ItBridgeShareContract{}
		for index, network := range networks {
			laterNetworkIds := []server.Id{}
			for _, later := range networks[index+1:] {
				laterNetworkIds = append(laterNetworkIds, later.network.NetworkId)
			}
			if len(laterNetworkIds) == 0 {
				continue
			}
			read, err := itBridgeShareContracts(ctx, network.network.NetworkId, laterNetworkIds)
			if err != nil {
				t.Fatalf("%s's share contracts: %v", network.settings.NetworkName, err)
			}
			shares = append(shares, read...)
		}
		unsettled := 0
		for _, share := range shares {
			if !share.Settled() {
				unsettled += 1
			}
		}
		if unsettled == 0 {
			return shares
		}
		select {
		case <-ledgerCtx.Done():
			for _, share := range shares {
				if !share.Settled() {
					t.Errorf("%s is not settled", share.Describe())
				}
			}
			t.Errorf("%d of the %d share contracts stayed unsettled past the ledgers' bound of %s: %v", unsettled, len(shares), self.settings.LedgerTimeout,
				ledgerCtx.Err())
			return shares
		case <-time.After(self.settings.LedgerPollInterval):
		}
	}
}

// The contracts between the network's devices once every one closed and is booked (ItBridgeRelayedContract.Pending), or
// past ledgerCtx's bound the ones that stayed open reported and left out, with how many did: the ledgers still reconcile
// the closed ones, since an open contract's reservation debits nothing until it settles. ctx bounds the reads, so the
// bound never ends one before it can name what is open.
func (self *ItBridgeWorld) closedContracts(ctx context.Context, ledgerCtx context.Context, t testing.TB) ([]*ItBridgeRelayedContract, int) {
	t.Helper()
	networkId := self.network.NetworkId
	var contracts []*ItBridgeRelayedContract
	stayedOpenCount := 0
	for {
		var err error
		contracts, err = itBridgeDeviceContracts(ctx, networkId)
		if err != nil {
			t.Fatalf("%s's contracts: %v", self.settings.NetworkName, err)
		}
		pending := 0
		for _, contract := range contracts {
			if contract.Pending() {
				pending += 1
			}
		}
		if pending == 0 {
			break
		}
		select {
		case <-ledgerCtx.Done():
			for _, contract := range contracts {
				if contract.Pending() {
					t.Errorf("%s's contract %s from %s, on a stream %t, is still open %t or not booked, close reports %v, checkpoints %v", self.settings.NetworkName,
						contract.ContractId, contract.SourceId, contract.StreamBound, contract.Open, contract.CloseReports, contract.CheckpointReports)
				}
			}
			t.Errorf("%d of %s's %d contracts stayed open or not booked past the ledgers' bound of %s: %v", pending, self.settings.NetworkName, len(contracts),
				self.settings.LedgerTimeout, ledgerCtx.Err())
			stayedOpenCount = pending
		case <-time.After(self.settings.LedgerPollInterval):
		}
		if 0 < stayedOpenCount {
			break
		}
	}
	return slices.DeleteFunc(contracts, func(contract *ItBridgeRelayedContract) bool {
		return contract.Pending()
	}), stayedOpenCount
}

// The network's ledgers against its closed contracts and the case's share contracts (Reconcile), as §20.6 bills them: the
// relay meter exactly what its relayed contracts settle, of one on a stream what our relay carried of it, and nothing for
// one without a payer; no contract on a stream while the network's direct_links is off; each share contract it dialed
// escrowed from its balances alone, both directions, and paid exactly what the contract settles, with nothing on any
// meter; the balances lost exactly what its meters debited and what share escrow drew from them, paid or still reserved
// by a contract that never settled; nothing overdrawn; and its relayed and share contracts, with what went directly,
// covering what its clients moved.
func (self *ItBridgeWorld) reconcileLedgers(t testing.TB, ledgers *WorldLedgers, contracts []*ItBridgeRelayedContract, stayedOpenCount int,
	shares []*ItBridgeShareContract) {
	t.Helper()
	networkId := self.network.NetworkId
	ledger := ledgers.Networks[networkId]
	settled, relayedCount, direct, streamCount := int64(0), 0, int64(0), 0
	for _, contract := range contracts {
		if contract.StreamBound {
			streamCount += 1
		}
		if !contract.Relayed {
			direct += contract.CarriedByteCount()
			if 0 < contract.RelayDebitRowCount {
				t.Errorf("contract %s, which nobody pays for, cost %d B in %d rows on the relay meter, where bytes between two devices count nothing",
					contract.ContractId, contract.RelayDebitByteCount, contract.RelayDebitRowCount)
			}
			continue
		}
		relayedCount += 1
		settled += contract.SettledByteCount()
		direct += contract.CarriedByteCount() - contract.SettledByteCount()
		if contract.RelayDebitByteCount != contract.SettledByteCount() || contract.RelayDebitRowCount == 0 {
			t.Errorf("relayed contract %s settles %d B from reports %v, and the relay meter journaled %d B in %d rows",
				contract.ContractId, contract.SettledByteCount(), contract.CloseReports, contract.RelayDebitByteCount, contract.RelayDebitRowCount)
		}
	}
	if self.settings.DirectLinksOff && 0 < streamCount {
		t.Errorf("%d of %s's contracts joined a stream, which leads to a direct way, and the network turned those off", streamCount, self.settings.NetworkName)
	}
	// what share escrow drew from this network's balances, on any share contract: what a settled one paid from them, and
	// what an unsettled one still reserves there
	sharePaid, shareReserved := int64(0), int64(0)
	// the share contracts this network dialed: what they settle, and how many did not settle
	dialedCount, shareSettled, unsettledCount := 0, int64(0), 0
	for _, share := range shares {
		if share.Settled() {
			sharePaid += share.PayoutByteCounts[networkId]
		} else {
			shareReserved += share.EscrowByteCounts[networkId]
		}
		if share.DialerNetworkId() != networkId {
			continue
		}
		dialedCount += 1
		if escrowNetworkIds := slices.Collect(maps.Keys(share.EscrowByteCounts)); len(escrowNetworkIds) != 1 || escrowNetworkIds[0] != networkId {
			t.Errorf("%s: its escrow is reserved from networks %v, where only its dialer's, %s's (%s), pays a share's both directions (owner decision 11)",
				share.Describe(), escrowNetworkIds, self.settings.NetworkName, networkId)
		}
		if 0 < share.ServiceDebitRowCount {
			t.Errorf("%s: service_debit_journal holds %d B in %d rows under it, where escrow alone bills a share and no meter counts it (§20.6)",
				share.Describe(), share.ServiceDebitByteCount, share.ServiceDebitRowCount)
		}
		if !share.Settled() {
			unsettledCount += 1
			continue
		}
		shareSettled += share.SettledByteCount()
		if share.PaidByteCount() != share.SettledByteCount() {
			t.Errorf("%s: it settles %d B from its reports, and its escrow paid %d B", share.Describe(), share.SettledByteCount(), share.PaidByteCount())
		}
	}
	relay := ledgers.Meters.ByteCount(networkId, sidecar.QuotaMeterRelay)
	metered := ledgers.Meters.TotalByteCount(networkId)
	if ledger.DebitedByteCount() != metered+sharePaid+shareReserved {
		t.Errorf("%s's balances lost %d B, and its meters debited %d B and share escrow drew %d B from them, %d B paid and %d B still reserved by unsettled contracts: %s",
			self.settings.NetworkName, ledger.DebitedByteCount(), metered, sharePaid+shareReserved, sharePaid, shareReserved, ledgers.Meters.Describe(networkId))
	}
	if relay != settled {
		t.Errorf("%s's relay meter debited %d B, and the relayed contracts settle %d B", self.settings.NetworkName, relay, settled)
	}
	if ledger.BalanceByteCount < 0 {
		t.Errorf("%s's balances are overdrawn: %d B left", self.settings.NetworkName, ledger.BalanceByteCount)
	}
	payload := self.reachedPayloadByteCount()
	if 0 < stayedOpenCount+unsettledCount {
		t.Logf("%s's contracts' cover of the clients' bytes goes unchecked, since %d contracts between its devices stayed open and %d share contracts it dialed did not settle",
			self.settings.NetworkName, stayedOpenCount, unsettledCount)
	} else if settled+direct+shareSettled < int64(payload) {
		t.Errorf("%s's relayed contracts settle %d B, %d B went directly and the share contracts it dialed settle %d B, under the %d B of requests and answers the clients moved. %s",
			self.settings.NetworkName, settled, direct, shareSettled, payload, itBridgeOwnContracts(t.Context(), networkId))
	}
	t.Logf("%s's ledgers: %d contracts on a stream, and %d B went directly; %d relayed contracts settle %d B, the relay meter %d B, every meter %d B; %d share contracts it dialed settle %d B, and share escrow paid %d B from its balances; the balances lost %d B; the clients' reached attempts moved %d B",
		self.settings.NetworkName, streamCount, direct, relayedCount, settled, relay, metered, dialedCount, shareSettled, sharePaid, ledger.DebitedByteCount(), payload)
}

// Logs what the case did: attempts by phase, protocol and outcome, arrivals by destination, and each device's wires.
func (self *ItBridgeWorld) Summarize(t testing.TB) {
	type key struct {
		phase    string
		protocol string
		granted  bool
		reached  bool
	}
	counts := map[key]int{}
	for _, attempt := range self.Attempts() {
		counts[key{phase: attempt.Phase, protocol: attempt.Protocol, granted: attempt.Granted, reached: attempt.Reached}] += 1
	}
	keys := []key{}
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a key, b key) int {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
	t.Logf("%s: block %s, its bootstrap's draw, host addresses %v", self.settings.NetworkName, self.block, self.hostAddresses)
	for _, k := range keys {
		t.Logf("attempts %s %s granted %t reached %t: %d", k.phase, k.protocol, k.granted, k.reached, counts[k])
	}
	for _, target := range slices.Concat(self.routes(), self.forwards) {
		t.Logf("%s: %d arrivals, %d incarnations %s", target.name, len(target.service.Arrivals()), len(target.timeline.Incarnations()), self.describeTimeline(target))
	}
	for _, grant := range self.routeGrants {
		t.Logf("%s: grant %x, expires %t, %s", grant.name, grant.GrantId(), grant.expires, describeItBridgeTimeline(grant.timeline))
	}
	self.stateLock.Lock()
	shares := slices.Clone(self.shares)
	self.stateLock.Unlock()
	for _, share := range shares {
		if share.x != self {
			continue
		}
		aliases := []string{}
		for _, shareTarget := range share.targets {
			aliases = append(aliases, shareTarget.target.name+" at "+shareTarget.alias.String())
		}
		share.stateLock.Lock()
		grantId := bytes.Clone(share.grantId)
		inviteRefusedCount := share.inviteRefusedCount
		share.stateLock.Unlock()
		t.Logf("%s: share %s, grant %x, aliases %v, %d invites refused 403 first, %s", share.name, share.ShareId(), grantId, aliases,
			inviteRefusedCount, describeItBridgeTimeline(share.timeline))
	}
	self.stateLock.Lock()
	chaos := slices.Clone(self.chaos)
	self.stateLock.Unlock()
	for _, window := range chaos {
		name := "every device"
		if window.device != nil {
			name = window.device.name
		}
		t.Logf("chaos %s at %s: %s to %s", window.what, name, itBridgeTime(window.start), itBridgeTime(window.end))
	}
	for _, device := range self.devices {
		refused := 0
		for _, dial := range device.dialer.Dials() {
			if dial.Owner == "" {
				refused += 1
			}
		}
		t.Logf("%s: %d wires, %d dials, %d refused", device.name, device.WireCount(), len(device.dialer.Dials()), refused)
	}
}
