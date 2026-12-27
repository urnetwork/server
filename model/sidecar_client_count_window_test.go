//go:build sidecar_pending

package model

// §20.8's forwarding row (owner decision 197): a sidecar's links' window clients (§17.5), its forwarding client F and
// F's own window clients inherit the sidecar's strict_exp at mint, and none counts, neither in the connected sidecar set
// nor among the plan's devices, so a sidecar counts once, by its own client, and a device once, by its top-level
// client (owner decision 1515). Every client here is minted through AuthNetworkClient as production mints
// it, so its marks are the ones the mint writes. MG0 holds the owner row and MG8 forward_only, so these run under
// -tags sidecar_pending, through .stack/server-test.sh.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A network's two sidecars and each kind of client the forwarding row names.
type sidecarWindowClients struct {
	// S, a top-level sidecar client bound to its sidecar, and its token's session
	*forwardOnlyFixture
	// an app device client, which the network's root mints admin_refused, with no strict_exp
	appDevice *AuthNetworkClientResult
	// the app's sidecar, which the device's own token mints as its strict_exp child (§5.6's sdk host)
	appSidecar *AuthNetworkClientResult
	// two window clients of S's links, each minted by S's token as S's child
	windows []*AuthNetworkClientResult
	// S's forwarding client F, and a window client of F's links, minted by F's token as F's child
	forwarding       *AuthNetworkClientResult
	forwardingWindow *AuthNetworkClientResult
}

func newSidecarWindowClients(t testing.TB) *sidecarWindowClients {
	t.Helper()
	self := &sidecarWindowClients{forwardOnlyFixture: newForwardOnlyFixture(t)}
	self.appDevice = self.mint(t, self.root, &AuthNetworkClientArgs{Description: "app", DeviceSpec: "test", AdminRefused: true})
	self.appSidecar = self.mint(t, self.sessionOf(t, self.appDevice), &AuthNetworkClientArgs{
		SourceClientId:   self.appDevice.ClientId,
		Description:      "app sidecar",
		DeviceSpec:       "test",
		AdminRefused:     true,
		StrictExp:        true,
		DeclaresNoEgress: true,
	})
	for range 2 {
		self.windows = append(self.windows, self.mint(t, self.sidecarSession, &AuthNetworkClientArgs{
			SourceClientId: self.sidecarClient.ClientId,
			Description:    "window",
			DeviceSpec:     "test",
		}))
	}
	self.forwarding = self.mint(t, self.sidecarSession, self.forwardArgs(testSidecarKey(t)))
	self.forwardingWindow = self.mint(t, self.sessionOf(t, self.forwarding), &AuthNetworkClientArgs{
		SourceClientId: self.forwarding.ClientId,
		Description:    "window",
		DeviceSpec:     "test",
	})
	Testing_ForgetSidecarClientMarks()
	return self
}

// The clients that never count: S's window clients, F and F's window client.
func (self *sidecarWindowClients) exemptClientIds() []server.Id {
	clientIds := []server.Id{}
	for _, window := range self.windows {
		clientIds = append(clientIds, *window.ClientId)
	}
	return append(clientIds, *self.forwarding.ClientId, *self.forwardingWindow.ClientId)
}

// The forwarding row as a table: a sidecar's window and forwarding clients are strict_exp children, as the mint writes
// them, and carry no sidecar mark, while both kinds of sidecar client carry it and the app device does not; as
// children they also take no concurrent slot and stay out of the create cap's count, so all three columns exempt them.
func TestSidecarClientMarkExemptsWindowAndForwardingClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg0Linked() || !server.SidecarMg8Linked() {
			t.Fatal("a pending build does not link both MG0 and MG8")
		}
		self := newSidecarWindowClients(t)

		for _, clientId := range self.exemptClientIds() {
			row := self.ownerRow(t, clientId)
			if row == nil || !row.strictExp || !row.adminRefused {
				t.Fatalf("client %s: owner row %+v, want the strict_exp it inherits", clientId, row)
			}
			_, topLevel, _, peer, _ := GetNetworkPeerProfile(self.ctx, clientId)
			connect.AssertEqual(t, peer != nil, true)
			connect.AssertEqual(t, topLevel, false)
		}

		for _, c := range []struct {
			name     string
			clientId server.Id
			marked   bool
		}{
			{name: "sidecar", clientId: *self.sidecarClient.ClientId, marked: true},
			{name: "app sidecar", clientId: *self.appSidecar.ClientId, marked: true},
			{name: "app device", clientId: *self.appDevice.ClientId, marked: false},
			{name: "window", clientId: *self.windows[0].ClientId, marked: false},
			{name: "second window", clientId: *self.windows[1].ClientId, marked: false},
			{name: "forwarding", clientId: *self.forwarding.ClientId, marked: false},
			{name: "forwarding window", clientId: *self.forwardingWindow.ClientId, marked: false},
		} {
			networkId, marked := getSidecarClientMark(self.ctx, c.clientId)
			if marked != c.marked || networkId != self.networkId {
				t.Errorf("%s: marked %t in network %s, want %t in %s", c.name, marked, networkId, c.marked, self.networkId)
			}
		}

		// the create cap counts the top-level clients alone: S and the app device
		var count int
		server.Tx(self.ctx, func(tx server.PgTx) {
			count = countNetworkActiveTopLevelClients(self.ctx, tx, self.networkId, 100, topLevelClientCountExamineBudget)
		})
		connect.AssertEqual(t, count, 2)

		// the concurrent gate passes them with the network's one slot taken
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		AddNetworkPeer(self.ctx, self.networkId, &NetworkPeer{ClientId: *self.appDevice.ClientId}, server.NewId(), time.Hour)
		for _, clientId := range self.exemptClientIds() {
			connect.AssertEqual(t, CanConnectNetworkPeer(self.ctx, clientId, false), true)
		}
	})
}

// A network at its limit of devices, S and the app's device connected: the app's sidecar, each window client and the
// forwarding client still open at connect's gates, which hold no place for them, and only the two sidecars' own clients
// are in the connected sidecar set, the resident's question costing no query after the gate's; and a further standalone
// sidecar is refused at enrollment's check and at connect, while a further sidecar of the app's device passes and the
// connected ones stay.
func TestDeviceLimitStillOpensWindowClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarWindowClients(t)
		// minted before the network is full, which refuses a mint too
		further := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "third device", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"sidecar_clients": 2})()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 200)()
		ttl := time.Hour

		for _, clientId := range []server.Id{*self.sidecarClient.ClientId, *self.appDevice.ClientId} {
			admission := AdmitNetworkPeer(self.ctx, clientId, false, ttl)
			connect.AssertEqual(t, admission.Admitted, true)
			connect.AssertEqual(t, admission.Added, true)
		}
		for _, clientId := range []server.Id{*self.sidecarClient.ClientId, *self.appSidecar.ClientId} {
			admission := AdmitSidecarClient(self.ctx, clientId, ttl)
			connect.AssertEqual(t, admission.Admitted, true)
			connect.AssertEqual(t, admission.Added, true)
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(self.ctx, self.networkId), 2)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(self.ctx, self.networkId), int64(2))

		for _, clientId := range append(self.exemptClientIds(), *self.appSidecar.ClientId) {
			admission := AdmitNetworkPeer(self.ctx, clientId, false, ttl)
			if !admission.Admitted || admission.NetworkId != nil || admission.Added {
				t.Errorf("client %s at the limit of devices: %+v, want admitted with no place held", clientId, admission)
			}
		}
		for _, clientId := range self.exemptClientIds() {
			admission := AdmitSidecarClient(self.ctx, clientId, ttl)
			if !admission.Admitted || admission.NetworkId != nil || admission.Added {
				t.Errorf("client %s: %+v, want admitted with no entry", clientId, admission)
			}
			attempts, stop := server.DenyPostgresForTest(t)
			counts := CountsAsSidecarClient(self.ctx, clientId)
			stop()
			connect.AssertEqual(t, counts, false)
			connect.AssertEqual(t, attempts(), uint64(0))
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(self.ctx, self.networkId), 2)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(self.ctx, self.networkId), int64(2))
		connect.AssertEqual(t, CountsAsSidecarClient(self.ctx, *self.sidecarClient.ClientId), true)
		connect.AssertEqual(t, CountsAsSidecarClient(self.ctx, *self.appSidecar.ClientId), true)

		room := NetworkDeviceRoom(self.ctx, self.networkId, nil)
		if room.Fits(1) {
			t.Fatal("a third device was admitted at enrollment")
		}
		refusal := room.Refusal()
		connect.AssertEqual(t, refusal.LimitKey, "concurrent_clients")
		connect.AssertEqual(t, refusal.Limit, int64(2))
		connect.AssertEqual(t, refusal.Used, int64(2))
		connect.AssertEqual(t, refusal.Upgrade, true)

		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, *further.ClientId, false, ttl).Admitted, false)
		// the full network refuses the mint of one more, and not a child's
		refused, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "fourth device", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true}, self.root)
		connect.AssertEqual(t, err, nil)
		if refused.Error == nil || !refused.Error.ClientLimitExceeded || refused.Error.LimitKey != "concurrent_clients" || refused.Error.Limit != 2 || refused.Error.Used != 2 {
			t.Fatalf("a mint at the limit = %+v, error = %+v", refused, refused.Error)
		}
		furtherChild := self.mint(t, self.sessionOf(t, self.appDevice), &AuthNetworkClientArgs{
			SourceClientId: self.appDevice.ClientId,
			Description:    "second app sidecar",
			DeviceSpec:     "test",
			AdminRefused:   true,
			StrictExp:      true,
		})
		child := AdmitNetworkPeer(self.ctx, *furtherChild.ClientId, false, ttl)
		connect.AssertEqual(t, child.Admitted && child.NetworkId == nil, true)
		// counted in the sidecar set, which refuses nobody
		connect.AssertEqual(t, AdmitSidecarClient(self.ctx, *furtherChild.ClientId, ttl).Added, true)
		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, *self.sidecarClient.ClientId, false, ttl).Admitted, true)
		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, *self.appDevice.ClientId, false, ttl).Admitted, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(self.ctx, self.networkId), 2)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(self.ctx, self.networkId), int64(3))

		// dark: nothing is counted, with no I/O
		Testing_SetEnforceSidecarLimits(false)
		attempts, stop := server.DenyPostgresForTest(t)
		connect.AssertEqual(t, CountsAsSidecarClient(self.ctx, *self.sidecarClient.ClientId), false)
		stop()
		connect.AssertEqual(t, attempts(), uint64(0))
	})
}

// Owner decision 1515 in one count: an app on a computer takes one place of the plan's devices with all that runs on it,
// its sidecar, a session's own client, a window client, an egress window and the forwarding client with its window,
// every one of them the app's client's child or a child of one, whichever connects first; and a standalone `ur` on
// another computer, which declares no egress, takes one more, with its own window.
func TestADeviceTakesOnePlaceWithAllThatRunsOnIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarWindowClients(t)
		ttl := time.Hour

		// the app's sidecar is bound, as its daemon binds it, so its token mints its forwarding client
		appSidecarSession := self.sessionOf(t, self.appSidecar)
		record := testSidecarBindingRecord(t, self.networkId, server.NewId(), testSidecarKey(t), 1)
		record.ClientId = *self.appSidecar.ClientId
		if outcome, _ := BindSidecarIdentity(self.ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
			t.Fatalf("the app's sidecar binding: %s", outcome)
		}
		childOf := func(parent *AuthNetworkClientResult, args *AuthNetworkClientArgs) *AuthNetworkClientResult {
			t.Helper()
			args.SourceClientId = parent.ClientId
			args.DeviceSpec = "test"
			return self.mint(t, self.sessionOf(t, parent), args)
		}
		appSession := childOf(self.appSidecar, &AuthNetworkClientArgs{Description: "session", AdminRefused: true, StrictExp: true, DeclaresNoEgress: true})
		appWindow := childOf(self.appSidecar, &AuthNetworkClientArgs{Description: "window"})
		appEgressWindow := childOf(self.appSidecar, &AuthNetworkClientArgs{Description: "egress window", EgressWindow: true})
		appForwardArgs := self.forwardArgs(testSidecarKey(t))
		appForwardArgs.SourceClientId = self.appSidecar.ClientId
		appForwarding := self.mint(t, appSidecarSession, appForwardArgs)
		appForwardingWindow := childOf(appForwarding, &AuthNetworkClientArgs{Description: "window"})
		standalone := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "computer", DeviceSpec: "test", AdminRefused: true, StrictExp: true, DeclaresNoEgress: true})
		standaloneWindow := childOf(standalone, &AuthNetworkClientArgs{Description: "window"})

		// a computer with `ur` alone is no listed peer, and is a device
		_, topLevel, category, _, _ := GetNetworkPeerProfile(self.ctx, *standalone.ClientId)
		connect.AssertEqual(t, topLevel, true)
		connect.AssertEqual(t, category, NetworkPeerCategorySidecar)

		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		admit := func(name string, client *AuthNetworkClientResult, places int, connected int) {
			t.Helper()
			admission := AdmitNetworkPeer(self.ctx, *client.ClientId, false, ttl)
			if !admission.Admitted || admission.Added != (0 < places) || (admission.NetworkId != nil) != (0 < places) {
				t.Errorf("%s: %+v, want %d places", name, admission, places)
			}
			if count := GetNetworkEnforceableConnectedCount(self.ctx, self.networkId); count != connected {
				t.Errorf("%s: %d devices connected, want %d", name, count, connected)
			}
		}
		// a child before its device: nothing yet
		admit("the app's sidecar", self.appSidecar, 0, 0)
		admit("the app", self.appDevice, 1, 1)
		admit("a session's own client", appSession, 0, 1)
		admit("a window client", appWindow, 0, 1)
		admit("an egress window", appEgressWindow, 0, 1)
		admit("the forwarding client", appForwarding, 0, 1)
		admit("the forwarding client's window", appForwardingWindow, 0, 1)
		admit("a computer with ur alone", standalone, 1, 2)
		admit("its window client", standaloneWindow, 0, 2)
		connect.AssertEqual(t, NetworkDeviceRoom(self.ctx, self.networkId, nil).Fits(1), false)

		// S, a third computer, is refused, and all that runs on the two still opens
		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, *self.sidecarClient.ClientId, false, ttl).Admitted, false)
		admit("the app's sidecar at the limit", self.appSidecar, 0, 2)
		admit("a session's own client at the limit", appSession, 0, 2)
	})
}

// A child whose source row is gone, as the child reap leaves one when it removes a stale source: F stays exempt by its
// forward_only and F's window client stays the child of a strict_exp client, while an ordinary strict_exp child, whose
// lineage is lost, counts.
func TestSidecarClientMarkOfAChildWhoseSourceIsGone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarWindowClients(t)
		sidecarClientId := *self.sidecarClient.ClientId
		deleteNetworkClientRow(self.ctx, sidecarClientId)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_client_owner WHERE client_id = $1`, sidecarClientId))
		})
		Testing_ForgetSidecarClientMarks()

		for _, c := range []struct {
			name     string
			clientId server.Id
			marked   bool
		}{
			{name: "forwarding", clientId: *self.forwarding.ClientId, marked: false},
			{name: "forwarding window", clientId: *self.forwardingWindow.ClientId, marked: false},
			{name: "window", clientId: *self.windows[0].ClientId, marked: true},
		} {
			_, marked := getSidecarClientMark(self.ctx, c.clientId)
			if marked != c.marked {
				t.Errorf("%s: marked %t, want %t", c.name, marked, c.marked)
			}
		}
	})
}
