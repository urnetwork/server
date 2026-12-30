//go:build sidecar_pending

package controller

// POST /sidecar/waiting-refuse (sidecar_waiting_refuse_controller.go), on Postgres with MG1 and MG6: whom a device's
// person may refuse, what a refusal ends and leaves, and a device that the network let in, which it never touches. The
// verified state's rows are the test's, through sidecarWakeRows.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A team with one admitted device a role, whose log's rows are the test's.
type sidecarRefuseFixture struct {
	*memberRemoveFixture
	rows     sidecarWaitingTestRows
	stateErr error
	callers  map[model.NetworkMemberRole]*session.ClientSession
	devices  map[model.NetworkMemberRole]server.Id
}

func newSidecarRefuseFixture(t testing.TB) *sidecarRefuseFixture {
	t.Helper()
	self := &sidecarRefuseFixture{
		memberRemoveFixture: newMemberRemoveFixture(t, "refuse"), rows: sidecarWaitingTestRows{},
		callers: map[model.NetworkMemberRole]*session.ClientSession{}, devices: map[model.NetworkMemberRole]server.Id{},
	}
	self.pay(t)
	holdTestNetworkLog(t, self.ctx, self.teamNetworkId)
	previousRows, previousLocal := sidecarWakeRows, sidecarWaitingLogLocal
	t.Cleanup(func() { sidecarWakeRows, sidecarWaitingLogLocal = previousRows, previousLocal })
	sidecarWakeRows = func(ctx context.Context, networkId server.Id, sidecarIds []sidecar.Id) (map[sidecar.Id]*bridge.SidecarRow, error) {
		held := map[sidecar.Id]*bridge.SidecarRow{}
		for _, sidecarId := range sidecarIds {
			if row := self.rows[networkId][sidecarId]; row != nil {
				held[sidecarId] = row
			}
		}
		return held, self.stateErr
	}
	// our servers hold the team's log, those rows
	sidecarWaitingLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) { return false, false, nil }
	for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleItAdmin, model.NetworkMemberRoleBillingAdmin} {
		self.members[role] = self.addMember(t, role)
	}
	for role, member := range self.members {
		self.callers[role], self.devices[role] = self.device(t, member, string(role)+" computer")
		self.rows.admit(self.teamNetworkId, self.devices[role], member.MemberId)
	}
	return self
}

func (self *sidecarRefuseFixture) device(t testing.TB, member *model.NetworkMember, name string) (*session.ClientSession, server.Id) {
	t.Helper()
	return self.rows.device(t, self.ctx, self.teamNetworkId, member.UserId, &member.MemberId, name, false, false)
}

func (self *sidecarRefuseFixture) clientActive(t testing.TB, clientSession *session.ClientSession) (active bool) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT active FROM network_client WHERE client_id = $1`, *clientSession.ByJwt.ClientId).Scan(&active))
	})
	return
}

func (self *sidecarRefuseFixture) refusals(t testing.TB) int {
	t.Helper()
	count := 0
	for _, event := range model.GetNetworkAdminEvents(self.ctx, self.teamNetworkId, 0, 1000) {
		if event.Action == model.AdminEventActionSidecarWaitingRefuse {
			count += 1
		}
	}
	return count
}

// An Owner, Admin or IT admin refuses anybody's waiting device and a person their own; nobody else does. The refused
// device's client ends and its identity stays, so that it is off the list and can ask again.
func TestWhoRefusesAWaitingDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarRefuseFixture(t)
		member := self.members[model.NetworkMemberRoleMember]
		for role, caller := range self.callers {
			colleague := slices.Contains([]model.NetworkMemberRole{model.NetworkMemberRoleOwner, model.NetworkMemberRoleAdmin, model.NetworkMemberRoleItAdmin}, role)
			waiting, waitingId := self.device(t, member, "Member phone")
			events := self.refusals(t)
			result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: waitingId}, caller)
			if may := colleague || role == model.NetworkMemberRoleMember; !may {
				if err != nil || result.Error == nil || result.Error.Code != SidecarWaitingRefuseCodeForbidden || !self.clientActive(t, waiting) || self.refusals(t) != events {
					t.Errorf("%s refuses a colleague's: %+v, %v", role, result, err)
				}
			} else if err != nil || result.Error != nil || self.clientActive(t, waiting) || self.refusals(t) != events+1 {
				t.Errorf("%s refuses it: %+v, %v", role, result, err)
			}
			_, ownId := self.device(t, self.members[role], "Own phone")
			if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: ownId}, caller); err != nil || result.Error != nil {
				t.Errorf("%s refuses their own: %+v, %v", role, result, err)
			}
			if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: ownId}, caller); err != nil || result.Error == nil || result.Error.Code != SidecarWaitingRefuseCodeGone {
				t.Errorf("%s refuses it again: %+v, %v", role, result, err)
			}
			view := model.GetSidecarIdentity(self.ctx, self.teamNetworkId, ownId, 0)
			if view == nil || view.Status != model.SidecarIdentityStatusActive {
				t.Errorf("a refused device's identity: %+v", view)
			}
			if names := sidecarWaitingNames(t, string(role), caller); slices.Contains(names, "Own phone") {
				t.Errorf("%s still reads %q", role, names)
			}
		}

		// whoever invited a person may refuse the device that asks by that invite, and no other of theirs. What the device
		// sent goes with it
		inviter := self.members[model.NetworkMemberRoleAuditor]
		asking, askingId := self.device(t, member, "Invited phone")
		_, otherId := self.device(t, member, "Other phone")
		inviteId := server.NewId()
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO network_invite (invite_id, network_id, token_sha256, email, role, expire_time, inviter_member_id, accept_user_id, accept_member_id, accept_time)
				VALUES ($1, $2, $3, '', 'member', $4, $5, $6, $7, $8)
			`, inviteId, self.teamNetworkId, make([]byte, 32), self.now.Add(time.Hour), inviter.MemberId, member.UserId, member.MemberId, self.now))
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO network_invite_join (sidecar_id, network_id, member_id, invite_id, mac, create_time) VALUES ($1, $2, $3, $4, $5, $6)
			`, askingId, self.teamNetworkId, member.MemberId, inviteId, make([]byte, 32), self.now))
		})
		caller := self.callers[model.NetworkMemberRoleAuditor]
		joins := func() (count int) {
			server.Db(self.ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(self.ctx, `SELECT COUNT(*) FROM network_invite_join WHERE network_id = $1`, self.teamNetworkId).Scan(&count))
			})
			return
		}
		// in a network that keeps its log itself the join says nothing of whether the device still waits
		sidecarWaitingLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) { return true, false, nil }
		if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: askingId}, caller); err != nil || result.Error == nil || result.Error.Code != SidecarWaitingRefuseCodeForbidden || !self.clientActive(t, asking) || joins() != 1 {
			t.Errorf("the inviter, by a local log: %+v, %v", result, err)
		}
		sidecarWaitingLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) { return false, false, nil }
		if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: otherId}, caller); err != nil || result.Error == nil || result.Error.Code != SidecarWaitingRefuseCodeForbidden {
			t.Errorf("another device of the invited person: %+v, %v", result, err)
		}
		if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: askingId}, caller); err != nil || result.Error != nil || self.clientActive(t, asking) {
			t.Errorf("the inviter refuses it: %+v, %v", result, err)
		}
		if count := joins(); count != 0 {
			t.Errorf("%d joins stay", count)
		}
	})
}

// A device that the network's log names is refused to nobody's refusal, neither is one whose going would cut such a
// device off, and where the log doesn't answer nothing happens. A caller that doesn't stand refuses nobody.
func TestAnAdmittedDeviceIsNeverRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarRefuseFixture(t)
		owner, member := self.callers[model.NetworkMemberRoleOwner], self.members[model.NetworkMemberRoleMember]
		expect := func(name string, caller *session.ClientSession, sidecarId server.Id, code string, status int, clients ...*session.ClientSession) {
			t.Helper()
			result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: sidecarId}, caller)
			if status != 0 && (sidecarWakeStatus(err) != status || result != nil) || status == 0 && (err != nil || result.Error == nil || result.Error.Code != code) {
				t.Errorf("%s: %+v, %v", name, result, err)
			}
			for _, client := range clients {
				if !self.clientActive(t, client) {
					t.Errorf("%s: a client ended", name)
				}
			}
			if self.refusals(t) != 0 {
				t.Errorf("%s: an admin event", name)
			}
		}
		memberComputer := self.callers[model.NetworkMemberRoleMember]
		expect("an admitted device", owner, self.devices[model.NetworkMemberRoleMember], SidecarWaitingRefuseCodeSettled, 0, memberComputer)
		removed, removedId := self.device(t, member, "Removed phone")
		self.rows.admit(self.teamNetworkId, removedId, member.MemberId).RevokedAt = 2
		expect("a removed device", owner, removedId, SidecarWaitingRefuseCodeSettled, 0, removed)

		waiting, waitingId := self.device(t, member, "Member phone")
		child, childId := self.device(t, member, "Child")
		grandchild, grandchildId := self.device(t, member, "Grandchild")
		for _, link := range [][2]*session.ClientSession{{child, waiting}, {grandchild, child}} {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `
					UPDATE network_client SET source_client_id = $2, device_id = (SELECT device_id FROM network_client WHERE client_id = $2) WHERE client_id = $1
				`, *link[0].ByJwt.ClientId, *link[1].ByJwt.ClientId))
			})
		}
		self.rows.admit(self.teamNetworkId, grandchildId, member.MemberId)
		expect("a device whose child has an admitted one", owner, waitingId, SidecarWaitingRefuseCodeSettled, 0, waiting, child, grandchild)
		delete(self.rows[self.teamNetworkId], sidecar.Id(grandchildId))
		childRow := self.rows.admit(self.teamNetworkId, childId, member.MemberId)
		expect("a device with an admitted child", owner, waitingId, SidecarWaitingRefuseCodeSettled, 0, waiting, child)
		delete(self.rows[self.teamNetworkId], sidecar.Id(childId))

		expect("no device of the network", owner, server.NewId(), SidecarWaitingRefuseCodeGone, 0)
		expect("itself", owner, self.devices[model.NetworkMemberRoleOwner], "", 400, owner)
		expect("no id", owner, server.Id{}, "", 400)
		expect("a sign-in with no device", self.sessions[model.NetworkMemberRoleOwner], waitingId, "", 403, waiting)
		expect("a device that waits itself", waiting, childId, "", 403, child)
		ownerRow := self.rows[self.teamNetworkId][sidecar.Id(self.devices[model.NetworkMemberRoleOwner])]
		ownerRow.ParkedAt = 3
		expect("a parked device", owner, waitingId, "", 403, waiting)
		ownerRow.ParkedAt, ownerRow.Capabilities = 0, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY)
		expect("a device that only reads", owner, waitingId, "", 403, waiting)
		ownerRow.Capabilities, ownerRow.MemberId = 0, childRow.MemberId
		expect("a device the state gives another member", owner, waitingId, "", 403, waiting)
		ownerRow.MemberId = self.members[model.NetworkMemberRoleOwner].MemberId.Bytes()
		self.stateErr = errors.New("a synthetic failure")
		expect("no state", owner, waitingId, "", 503, waiting)
		self.stateErr = nil

		// a network that keeps its log itself: the caller's own check stands, and the server's rows say who may, the
		// device's own member and an admin
		self.stateErr = errors.New("the log is asked")
		sidecarWaitingLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) { return true, false, nil }
		expect("a Billing admin, by a local log", self.callers[model.NetworkMemberRoleBillingAdmin], waitingId, SidecarWaitingRefuseCodeForbidden, 0, waiting)
		own, ownId := self.device(t, member, "Member tablet")
		if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: ownId}, memberComputer); err != nil || result.Error != nil || self.clientActive(t, own) {
			t.Errorf("their own, by a local log: %+v, %v", result, err)
		}
		if result, err := SidecarWaitingRefuse(&SidecarWaitingRefuseArgs{SidecarId: waitingId}, owner); err != nil || result.Error != nil || self.clientActive(t, waiting) || self.clientActive(t, child) || self.clientActive(t, grandchild) {
			t.Errorf("a local log: %+v, %v", result, err)
		}
	})
}
