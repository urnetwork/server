//go:build sidecar_pending

package model

// The plan's limit of devices where MG0 and MG1 are linked (owner decision 1515): the enrollment of a
// computer with `ur` alone past it, and the room a sidecar's own computer leaves, named by its
// sidecar id. network_device_limit_test.go holds the rest.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// How many uses the network's one auth key has spent.
func (self *sessionCapEnrollFixture) authKeyUseCount() (useCount int) {
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT use_count FROM network_auth_key WHERE network_id = $1`, self.networkId).Scan(&useCount))
	})
	return
}

// Requires the enrollment refused as a quota refusal of this status, with no client made and no use
// of the key spent.
func (self *sessionCapEnrollFixture) requireQuotaRefused(t testing.TB, declaresNoEgress bool, status int, want sidecar.QuotaRefusal) {
	t.Helper()
	clients := countNetworkClients(self.clientOwnerFixture)
	uses := self.authKeyUseCount()
	result, err := self.enroll(t, declaresNoEgress)
	refusal := &QuotaRefusalError{}
	if result != nil || !errors.As(err, &refusal) {
		t.Fatalf("enroll = %+v, %v, want a quota refusal", result, err)
	}
	if refusal.Refusal != want || refusal.HttpStatus() != status {
		t.Fatalf("enroll refused with %d %+v, want %d %+v", refusal.HttpStatus(), refusal.Refusal, status, want)
	}
	connect.AssertEqual(t, countNetworkClients(self.clientOwnerFixture), clients)
	connect.AssertEqual(t, self.authKeyUseCount(), uses)
}

// Enrolls a computer and returns its client. Its token may carry no session: this file asks for none.
func (self *sessionCapEnrollFixture) enrolledClient(t testing.TB, declaresNoEgress bool) server.Id {
	t.Helper()
	result, err := self.enroll(t, declaresNoEgress)
	if err != nil {
		t.Fatal("enroll", err)
	}
	return result.ClientId
}

// At the limit a further computer with `ur` alone is refused at its enrollment, egress or not, with
// the limit, its number and how many are connected, and by the connection's gate where it enrolled
// while there was room; the connected one reconnects. An upgrade is offered, as 402, only where Pro
// allows more. Once a device leaves, the next enrolls.
func TestEnrollAtTheDeviceLimitIsAQuotaRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10})
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 2)()
		ttl := time.Hour

		// both enroll while none is connected: enrollment reserves nothing
		connectedId := self.enrolledClient(t, true)
		racedId := self.enrolledClient(t, true)
		admission := AdmitNetworkPeer(self.ctx, connectedId, false, ttl)
		connect.AssertEqual(t, admission.Admitted && admission.Added, true)
		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, racedId, false, ttl).Admitted, false)

		full := sidecar.QuotaRefusal{LimitKey: "concurrent_clients", Limit: 1, Used: 1, Upgrade: true}
		self.requireQuotaRefused(t, true, http.StatusPaymentRequired, full)
		self.requireQuotaRefused(t, false, http.StatusPaymentRequired, full)

		// the connected one connects again
		again := AdmitNetworkPeer(self.ctx, connectedId, false, 2*ttl)
		connect.AssertEqual(t, again.Admitted && !again.Added, true)

		// no plan allows more
		func() {
			defer Testing_SetConcurrentClientsLimit(1, 1)()
			full.Upgrade = false
			self.requireQuotaRefused(t, true, http.StatusTooManyRequests, full)
		}()

		RemoveNetworkPeerHold(self.ctx, self.networkId, connectedId, again.HoldExpiryMs)
		nextId := self.enrolledClient(t, true)
		connect.AssertEqual(t, AdmitNetworkPeer(self.ctx, nextId, false, ttl).Admitted, true)
	})
}

// An Embed row's create cap, the only one there is (owner decision 1530), refuses an enrollment and
// names no limit of a plan. A computer that declares no egress is outside it, and counts while it
// is connected alone.
func TestEnrollAtAnEmbedRowsCreateCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10})
		self.mint(t, self.root, &AuthNetworkClientArgs{Description: "device", DeviceSpec: "test"})
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 2)()
		// an allowance of one, which the device fills unconnected
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(self.ctx, self.networkId, 1), nil)

		clients := countNetworkClients(self.clientOwnerFixture)
		uses := self.authKeyUseCount()
		result, err := self.enroll(t, false)
		refusal := &NetworkEnrollRefusal{}
		if result != nil || !errors.As(err, &refusal) || refusal.Status != http.StatusTooManyRequests {
			t.Fatalf("enroll = %+v, %v, want the allowance's refusal", result, err)
		}
		connect.AssertEqual(t, countNetworkClients(self.clientOwnerFixture), clients)
		connect.AssertEqual(t, self.authKeyUseCount(), uses)
		self.enrolledClient(t, true)

		// without the row the same computer enrolls
		ClearNetworkTopLevelClientLimit(self.ctx, self.networkId)
		self.enrolledClient(t, false)
	})
}

// The room without a sidecar's own computer, as one is replaced by another: a sidecar id stands for
// every client bound to it, a client named beside its sidecar counts once, and a sidecar id of
// another network, or of none, frees nothing.
func TestNetworkDeviceRoomWithoutASidecar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(3, 3)()
		bind := func(networkId server.Id, sidecarId server.Id, identityPublicKey []byte, generation int64, clientId server.Id) {
			t.Helper()
			record := testSidecarBindingRecord(t, networkId, sidecarId, identityPublicKey, generation)
			record.ClientId = clientId
			if outcome, _ := BindSidecarIdentity(ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
				t.Fatalf("the binding of client %s: %s", clientId, outcome)
			}
		}
		// a sidecar bound twice, as one that enrolled again, its older client still counted
		older := testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, true)
		sidecarId := server.NewId()
		identityPublicKey := testSidecarKey(t)
		bind(kinds.networkId, sidecarId, identityPublicKey, 1, older)
		bind(kinds.networkId, sidecarId, identityPublicKey, 2, kinds.declaredSidecar)
		for _, clientId := range []server.Id{older, kinds.declaredSidecar, kinds.ordinaryOccupant} {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Added, true)
		}

		without := func(ids ...server.Id) *DeviceRoom {
			return NetworkDeviceRoom(ctx, kinds.networkId, ids)
		}
		connect.AssertEqual(t, *without(), DeviceRoom{Limit: 3, Connected: 3, Known: true})
		connect.AssertEqual(t, without(kinds.declaredSidecar).Connected, int64(2))
		connect.AssertEqual(t, without(sidecarId).Connected, int64(1))
		connect.AssertEqual(t, without(sidecarId).Fits(2), true)
		connect.AssertEqual(t, without(sidecarId, kinds.declaredSidecar, older).Connected, int64(1))
		connect.AssertEqual(t, without(sidecarId, kinds.ordinaryOccupant).Connected, int64(0))

		other := testingSidecarCountKinds(t, ctx)
		otherSidecarId := server.NewId()
		bind(other.networkId, otherSidecarId, testSidecarKey(t), 1, other.declaredSidecar)
		connect.AssertEqual(t, without(otherSidecarId, server.NewId()).Connected, int64(3))
		connect.AssertEqual(t, NetworkDeviceRoom(ctx, other.networkId, []server.Id{sidecarId}).Connected, int64(0))
	})
}
