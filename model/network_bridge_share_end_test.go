//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// DELETE /network/bridge/share/<share_id> (decision 1438), which needs MG6: who may
// end a share, what goes with it on either side, and what stands.

// The states a test installs, and a load for a network that is asked for.
type bridgeShareTestStates struct {
	*sidecartest.FakeAclContractStates

	stateLock sync.Mutex
	callbacks []sidecar.AclGateInstallFunction
	// a network's load, run once when it is asked for
	loads map[sidecar.Id]func()
}

// Installs a source with no state in it for the test.
func newBridgeShareTestStates(t testing.TB) *bridgeShareTestStates {
	t.Helper()
	states := &bridgeShareTestStates{FakeAclContractStates: sidecartest.NewFakeAclContractStates(), loads: map[sidecar.Id]func(){}}
	t.Cleanup(SetNetworkBridgeShareStates(states))
	return states
}

func (self *bridgeShareTestStates) AddInstallCallback(callback sidecar.AclGateInstallFunction) (remove func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.callbacks = append(self.callbacks, callback)
	return func() {}
}

func (self *bridgeShareTestStates) Changed(networkId sidecar.Id) {
	self.FakeAclContractStates.Changed(networkId)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	load, callbacks := self.loads[networkId], self.callbacks
	delete(self.loads, networkId)
	if load != nil {
		go func() {
			load()
			for _, callback := range callbacks {
				callback(networkId, nil)
			}
		}()
	}
}

// Has our servers hold the network's log, whose verified state then says who may end
// a share. One at home is known by api's rows alone.
func (self *bridgeShareTestNetwork) holdLog() {
	self.t.Helper()
	if err := Testing_HoldNetworkLog(self.ctx, self.networkId); err != nil {
		self.t.Fatal(err)
	}
}

// A personal network whose owner's devices are in api's rows and in its verified
// state alike.
type bridgeShareTestNetwork struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	owner     *session.ClientSession
	memberId  sidecar.Id
	view      *sidecartest.FakeAclView
	rows      *protocol.AclRows
	states    *bridgeShareTestStates
}

func newBridgeShareTestNetworks(t testing.TB, ctx context.Context, states *bridgeShareTestStates, count int) (networks []*bridgeShareTestNetwork) {
	t.Helper()
	networkIds := ""
	for range count {
		networkId, userId := server.NewId(), server.NewId()
		name := "share-" + networkId.String()
		Testing_CreateNetwork(ctx, networkId, name, userId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name})
		t.Cleanup(owner.Cancel)
		view := sidecartest.NewFakeAclView()
		networks = append(networks, &bridgeShareTestNetwork{
			t: t, ctx: ctx, networkId: networkId, owner: owner,
			memberId: view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER),
			view:     view, rows: &protocol.AclRows{HasDocument: true}, states: states,
		})
		networkIds += fmt.Sprintf("%q, ", networkId)
	}
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%s]\n", networkIds[:len(networkIds)-2])))
	return networks
}

// An untagged device of memberId's that its member consented to, as an invited
// member's first device is.
func (self *bridgeShareTestNetwork) admit(memberId sidecar.Id) sidecar.Id {
	sidecarId := self.view.AddDevice(memberId)
	row := self.view.Sidecar(sidecarId).Row
	row.Capabilities |= uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED)
	row.AdmissionSigners = [][]byte{sidecar.NewId().Bytes()}
	return sidecarId
}

// A device that mintSession's user holds, bound as sidecarId.
func (self *bridgeShareTestNetwork) device(mintSession *session.ClientSession, sidecarId sidecar.Id, ephemeral bool) *bridgeShareTestSide {
	self.t.Helper()
	device := bindTestRemoveSignedDevice(self.t, self.ctx, mintSession, ephemeral, server.Id(sidecarId), nil, 1, nil)
	return &bridgeShareTestSide{networkId: self.networkId, sidecarId: device.sidecarId, clientSession: device.session}
}

func (self *bridgeShareTestNetwork) install() {
	self.t.Helper()
	if err := self.states.Install(sidecar.Id(self.networkId), self.rows, self.view); err != nil {
		self.t.Fatal(err)
	}
}

// The owner's own device ends a share on either side. An agent's device, one that
// runs for a while, an agents' enclave, a read-only one, one its member never
// confirmed and one whose member is no admin in the network's own record are
// refused with 403, a state that does not load with 503, and a network that is no
// side with 404, whoever asks; and nothing of those refusals ends the share.
func TestNetworkBridgeShareEndNeedsAnOwnersOrAdminsDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		bridgeShareTestAllowOutbound(t)
		states := newBridgeShareTestStates(t)
		networks := newBridgeShareTestNetworks(t, ctx, states, 3)
		x, y, z := networks[0], networks[1], networks[2]
		for _, network := range networks {
			network.holdLog()
		}
		xDevice := x.device(x.owner, x.admit(x.memberId), false)
		zDevice := z.device(z.owner, z.admit(z.memberId), false)
		yDevice := y.device(y.owner, y.admit(y.memberId), false)

		refused := map[string]*bridgeShareTestSide{}
		// by api's rows
		agent := y.device(y.owner, y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER)), false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET tagged = true WHERE client_id = $1`, *agent.clientSession.ByJwt.ClientId))
		})
		refused["an agent's device"] = agent
		refused["an ephemeral device"] = y.device(y.owner, y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER)), true)
		// by the network's own record, whose rows at api say no such thing
		enclaveId := y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER))
		y.view.Sidecar(enclaveId).Row.Capabilities |= uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE)
		refused["an agents' enclave"] = y.device(y.owner, enclaveId, false)
		refused["a device its member never confirmed"] = y.device(y.owner, y.view.AddDevice(y.memberId), false)
		refused["a member's device"] = y.device(y.owner, y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_MEMBER)), false)
		refused["an IT admin's device"] = y.device(y.owner, y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_IT_ADMIN)), false)
		refused["a tagged sidecar"] = y.device(y.owner, y.view.AddAgent(y.memberId), false)
		revokedId := y.admit(y.view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER))
		y.view.Revoke(revokedId)
		refused["a revoked device"] = y.device(y.owner, revokedId, false)
		x.install()
		y.install()
		z.install()

		shareId, _, _ := bridgeShareTestAccepted(t, ctx, xDevice, yDevice, NetworkBridgeShareAcceptStatusActive)
		stands := func(who string) {
			t.Helper()
			if _, err := GetNetworkBridgeShare(ctx, shareId); err != nil {
				t.Fatalf("%s ended the share: %v", who, err)
			}
		}
		for who, side := range refused {
			if _, err := EndNetworkBridgeShareForSidecar(shareId, side.clientSession); bridgeShareTestStatus(err) != "403" {
				t.Errorf("%s: %v", who, err)
			}
			stands(who)
			// it still reads the share, as a host does
			if _, err := GetNetworkBridgeShareForSidecar(shareId, side.clientSession); err != nil {
				t.Errorf("%s reading the share: %v", who, err)
			}
		}
		_, unknownErr := EndNetworkBridgeShareForSidecar(server.NewId(), zDevice.clientSession)
		_, thirdErr := EndNetworkBridgeShareForSidecar(shareId, zDevice.clientSession)
		if bridgeShareTestStatus(thirdErr) != "404" || unknownErr == nil || thirdErr.Error() != unknownErr.Error() {
			t.Errorf("a third network's owner: %v, for a share that never was %v", thirdErr, unknownErr)
		}
		stands("a third network")

		states.Remove(sidecar.Id(y.networkId))
		if _, err := EndNetworkBridgeShareForSidecar(shareId, yDevice.clientSession); bridgeShareTestStatus(err) != "503" {
			t.Errorf("with the record not loaded: %v", err)
		}
		stands("a network whose record is not loaded")
		// a record that loads once it is asked for is waited on
		states.loads[sidecar.Id(y.networkId)] = y.install
		if ended, err := EndNetworkBridgeShareForSidecar(shareId, yDevice.clientSession); err != nil || ended.ShareId != shareId {
			t.Fatalf("the invited side's owner: %+v, %v", ended, err)
		}
		for name, side := range map[string]*bridgeShareTestSide{"x": xDevice, "y": yDevice} {
			if _, err := GetNetworkBridgeShareForSidecar(shareId, side.clientSession); bridgeShareTestStatus(err) != "404" {
				t.Errorf("%s reading an ended share: %v", name, err)
			}
			if _, err := EndNetworkBridgeShareForSidecar(shareId, side.clientSession); bridgeShareTestStatus(err) != "404" {
				t.Errorf("%s ending it again: %v", name, err)
			}
		}

		other, _, _ := bridgeShareTestAccepted(t, ctx, xDevice, yDevice, NetworkBridgeShareAcceptStatusActive)
		if _, err := EndNetworkBridgeShareForSidecar(other, xDevice.clientSession); err != nil {
			t.Errorf("the sharing side's owner: %v", err)
		}
	})
}

// A Team's Admin ends a share, and a Member does not, though the Team's own record
// were to call them an Owner: api's row refuses alone.
func TestNetworkBridgeShareEndOfATeamNeedsTheRole(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		bridgeShareTestAllowOutbound(t)
		states := newBridgeShareTestStates(t)
		x := newBridgeShareTestSide(t, ctx)
		networkId, _ := newTestSignInTeam(t, ctx, false)
		payTestTeam(t, ctx, networkId)
		// a paid Team's record is with our servers, and an Admin is asked for in it too
		if err := Testing_HoldNetworkLog(ctx, networkId); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId)))
		view := sidecartest.NewFakeAclView()
		team := &bridgeShareTestNetwork{t: t, ctx: ctx, networkId: networkId, view: view, rows: &protocol.AclRows{HasDocument: true}, states: states}
		team.holdLog()
		device := func(role NetworkMemberRole) *bridgeShareTestSide {
			userId := server.NewId()
			Testing_CreateNetwork(ctx, server.NewId(), "personal-"+userId.String(), userId)
			addTestSignInMember(t, ctx, networkId, userId, role, false)
			clientSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", NewNetworkSignInByJwt(ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc()), false))
			t.Cleanup(clientSession.Cancel)
			return team.device(clientSession, team.admit(view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER)), false)
		}
		admin := device(NetworkMemberRoleAdmin)
		refused := map[NetworkMemberRole]*bridgeShareTestSide{}
		for _, role := range []NetworkMemberRole{NetworkMemberRoleMember, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin, NetworkMemberRoleBillingAdmin} {
			refused[role] = device(role)
		}
		team.install()

		shareId, _, _ := bridgeShareTestAccepted(t, ctx, x, admin, NetworkBridgeShareAcceptStatusActive)
		for role, side := range refused {
			if _, err := EndNetworkBridgeShareForSidecar(shareId, side.clientSession); bridgeShareTestStatus(err) != "403" {
				t.Errorf("a device of role %s: %v", role, err)
			}
		}
		if _, err := EndNetworkBridgeShareForSidecar(shareId, admin.clientSession); err != nil {
			t.Errorf("an Admin's device: %v", err)
		}
	})
}

// The sharing side withdraws: an open invite it ends is claimed by nobody after,
// and a network whose share it ended, the first claim's or a later one's, cannot
// come back by the same code while uses are left. The share of another network
// that claimed the code stands.
func TestNetworkBridgeShareEndBySharingSideWithdrawsTheCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y1, y2, y3 := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, unknown := aclShareTestCode(t)
		_, want := aclShareTestLook(y1, unknown)
		dead := func(when string, codeHash []byte) {
			t.Helper()
			for name, side := range map[string]*bridgeShareTestSide{"y1": y1, "y3": y3} {
				if _, err := aclShareTestLook(side, codeHash); err == nil || err.Error() != want.Error() {
					t.Errorf("%s: %s's look: %v", when, name, err)
				}
				if _, err := aclShareTestClaim(side, codeHash); bridgeShareTestStatus(err) != "404" {
					t.Errorf("%s: %s's claim: %v", when, name, err)
				}
			}
			if GetNetworkAclInvite(ctx, codeHash) != nil {
				t.Errorf("%s: the invite stands", when)
			}
		}

		_, open, invited, _ := aclShareTestInvite(t, x, 2, 0)
		if err := EndNetworkBridgeShare(ctx, invited.ShareId, y1.networkId); err != ErrNetworkBridgeShareNotFound {
			t.Errorf("a network that claimed nothing withdrawing: %v", err)
		}
		if err := EndNetworkBridgeShare(ctx, invited.ShareId, x.networkId); err != nil {
			t.Fatal(err)
		}
		dead("an open invite withdrawn", open)

		for _, ended := range []string{"the first claim's", "a later claim's"} {
			_, codeHash, _, _ := aclShareTestInvite(t, x, 3, 0)
			sides := []*bridgeShareTestSide{y1, y2}
			if ended == "a later claim's" {
				sides = []*bridgeShareTestSide{y2, y1}
			}
			shareIds := map[*bridgeShareTestSide]server.Id{}
			for _, side := range sides {
				claimed, err := aclShareTestClaim(side, codeHash)
				if err != nil {
					t.Fatal(err)
				}
				shareIds[side] = claimed.ShareId
			}
			if err := EndNetworkBridgeShare(ctx, shareIds[y1], x.networkId); err != nil {
				t.Fatal(err)
			}
			dead(ended+" share ended", codeHash)
			if _, err := GetNetworkBridgeShare(ctx, shareIds[y2]); err != nil {
				t.Errorf("%s share ended: y2's went with it: %v", ended, err)
			}
		}
	})
}

// The invited side ends its own share and no more: the code still serves the
// networks it was given to, with the targets and the uses it had, and one that
// claimed it before still finds its own share.
func TestNetworkBridgeShareEndByInvitedSideLeavesTheCodeToOthers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y1, y2, y3 := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, invited, targetTable := aclShareTestInvite(t, x, 2, 0)
		first, err := aclShareTestClaim(y1, codeHash)
		if err != nil || first.ShareId != invited.ShareId {
			t.Fatalf("the first claim: %+v, %v", first, err)
		}
		if err := EndNetworkBridgeShare(ctx, first.ShareId, y1.networkId); err != nil {
			t.Fatal(err)
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 || invite.ShareId == first.ShareId {
			t.Fatalf("the invite after y1 left: %+v", invite)
		}
		second, err := aclShareTestClaim(y2, codeHash)
		if err != nil || second.ShareId == first.ShareId || !bytes.Equal(second.TargetTable, targetTable) || second.TargetTableVersion != 1 {
			t.Fatalf("the claim after y1 left: %+v, %v", second, err)
		}
		for name, side := range map[string]*bridgeShareTestSide{"y1": y1, "y3": y3} {
			if _, err := aclShareTestClaim(side, codeHash); bridgeShareTestStatus(err) != "404" {
				t.Errorf("%s's claim of the spent code: %v", name, err)
			}
		}

		// a spent code whose first claimer leaves still serves the other's repeat
		_, codeHash, _, _ = aclShareTestInvite(t, x, 2, 0)
		first, err = aclShareTestClaim(y1, codeHash)
		if err != nil {
			t.Fatal(err)
		}
		second, err = aclShareTestClaim(y2, codeHash)
		if err != nil {
			t.Fatal(err)
		}
		if err := EndNetworkBridgeShare(ctx, first.ShareId, y1.networkId); err != nil {
			t.Fatal(err)
		}
		if again, err := aclShareTestClaim(y2, codeHash); err != nil || again.ShareId != second.ShareId {
			t.Errorf("y2's repeat: %+v, %v", again, err)
		}
		if _, err := aclShareTestLook(y1, codeHash); bridgeShareTestStatus(err) != "404" {
			t.Errorf("y1's look after it left: %v", err)
		}
		if err := EndNetworkBridgeShare(ctx, second.ShareId, y2.networkId); err != nil {
			t.Fatal(err)
		}
		if GetNetworkAclInvite(ctx, codeHash) != nil {
			t.Error("a spent invite outlived every share of it")
		}
	})
}
