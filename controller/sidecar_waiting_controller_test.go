//go:build sidecar_pending

package controller

// GET /sidecar/waiting through the controller on the private stack (decision 1232). Bindings are real, on MG1's tables,
// so this runs under sidecar_pending. The verified state's rows are the test's, through sidecarWakeRows.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The verified rows of every network of one test, by network.
type sidecarWaitingTestRows map[server.Id]map[sidecar.Id]*bridge.SidecarRow

// A bound device of userId in networkId, as its client's session and sidecar_id. memberId is nil in a personal network.
func (self sidecarWaitingTestRows) device(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id, memberId *server.Id, name string, tagged bool, ephemeral bool) (*session.ClientSession, server.Id) {
	t.Helper()
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, name, "test")
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client_owner (client_id, owner_user_id, member_id, tagged, ephemeral) VALUES ($1, $2, $3, $4, $5)`,
			clientId, userId, memberId, tagged, ephemeral,
		))
	})
	byJwt := session.NewByJwt(networkId, userId, "waiting", false, false).Client(deviceId, clientId)
	byJwt.MemberId = memberId
	clientSession := session.Testing_CreateClientSession(ctx, byJwt)
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return clientSession, keys.sidecarId
}

// Lets sidecarId in as a device of memberId, and answers its row.
func (self sidecarWaitingTestRows) admit(networkId server.Id, sidecarId server.Id, memberId server.Id) *bridge.SidecarRow {
	row := &bridge.SidecarRow{SidecarId: sidecarId.Bytes(), AdmittedAt: 1, MemberId: memberId.Bytes()}
	if self[networkId] == nil {
		self[networkId] = map[sidecar.Id]*bridge.SidecarRow{}
	}
	self[networkId][sidecar.Id(sidecarId)] = row
	return row
}

// The names of the devices that wait, as the caller reads them.
func sidecarWaitingNames(t testing.TB, what string, caller *session.ClientSession) []string {
	t.Helper()
	result, err := SidecarWaiting(caller)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	names := []string{}
	for _, device := range result.Devices {
		if device.DeviceName == nil {
			t.Fatalf("%s: a device without its name: %+v", what, device)
		}
		names = append(names, *device.DeviceName)
	}
	return names
}

// A member's admitted device reads its own member's waiting devices, newest first, with id, name and time. It reads no
// device that is in or was taken out, no tagged or ephemeral one, no other member's, and none of another network, also
// where the same person owns both. A caller that does not stand reads nothing.
func TestSidecarWaitingListsTheMembersOwnWaitingDevices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newMemberRemoveFixture(t, "waiting")
		team.pay(t)
		ctx, networkId := team.ctx, team.teamNetworkId
		rows, stateErr := sidecarWaitingTestRows{}, error(nil)
		previous, previousLocal, local := sidecarWakeRows, sidecarWaitingLogLocal, false
		defer func() { sidecarWakeRows, sidecarWaitingLogLocal = previous, previousLocal }()
		sidecarWaitingLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) { return local, false, nil }
		sidecarWakeRows = func(ctx context.Context, networkId server.Id, sidecarIds []sidecar.Id) (map[sidecar.Id]*bridge.SidecarRow, error) {
			held := map[sidecar.Id]*bridge.SidecarRow{}
			for _, sidecarId := range sidecarIds {
				if row := rows[networkId][sidecarId]; row != nil {
					held[sidecarId] = row
				}
			}
			return held, stateErr
		}
		owner, member := team.members[model.NetworkMemberRoleOwner], team.members[model.NetworkMemberRoleMember]
		device := func(of *model.NetworkMember, name string) (*session.ClientSession, server.Id) {
			return rows.device(t, ctx, networkId, of.UserId, &of.MemberId, name, false, false)
		}

		start := server.NowUtc()
		ownerComputer, ownerComputerId := device(owner, "Owner computer")
		ownerRow := rows.admit(networkId, ownerComputerId, owner.MemberId)
		phone, phoneId := device(owner, "Pocket phone")
		device(owner, "Second phone")
		memberComputer, memberComputerId := device(member, "Member computer")
		rows.admit(networkId, memberComputerId, member.MemberId)
		device(member, "Member phone")

		// none of these waits
		_, inId := device(owner, "Admitted laptop")
		rows.admit(networkId, inId, owner.MemberId)
		_, outId := device(owner, "Revoked laptop")
		rows.admit(networkId, outId, owner.MemberId).RevokedAt = 2
		_, endedId := device(owner, "Ended identity")
		removed, _ := device(owner, "Removed client")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET status = $2 WHERE sidecar_id = $1`, endedId, model.SidecarIdentityStatusRevoked))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, removed.ByJwt.ClientId))
		})
		tagged, _ := rows.device(t, ctx, networkId, owner.UserId, &owner.MemberId, "Tagged server", true, false)
		rows.device(t, ctx, networkId, owner.UserId, &owner.MemberId, "Burner page", false, true)

		// another network of the same person, whose clients name no member. The person exists, so only the network is made
		otherNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
				otherNetworkId, "waiting-"+strings.ToLower(otherNetworkId.String()[:8]), owner.UserId))
		})
		otherComputer, otherComputerId := rows.device(t, ctx, otherNetworkId, owner.UserId, nil, "Other computer", false, false)
		rows.admit(otherNetworkId, otherComputerId, owner.UserId)
		rows.device(t, ctx, otherNetworkId, owner.UserId, nil, "Other phone", false, false)

		for _, test := range []struct {
			what   string
			caller *session.ClientSession
			names  []string
		}{
			{"the owner", ownerComputer, []string{"Second phone", "Pocket phone"}},
			{"the member", memberComputer, []string{"Member phone"}},
			{"the other network", otherComputer, []string{"Other phone"}},
		} {
			if names := sidecarWaitingNames(t, test.what, test.caller); !slices.Equal(names, test.names) {
				t.Errorf("%s reads %q, want %q", test.what, names, test.names)
			}
		}

		// id, name and time are all there is
		result, err := SidecarWaiting(ownerComputer)
		if err != nil || len(result.Devices) != 2 {
			t.Fatalf("the owner: %v %+v", err, result)
		}
		waiting := result.Devices[1]
		if waiting.SidecarId != phoneId || waiting.CreateTime.Before(start.Add(-time.Second)) || server.NowUtc().Add(time.Second).Before(waiting.CreateTime) {
			t.Errorf("the phone: %+v, want %s since %s", waiting, phoneId, start)
		}
		encoded, err := json.Marshal(waiting)
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(encoded, &fields); err != nil || len(fields) != 3 || fields["sidecar_id"] == nil || fields["device_name"] == nil || fields["create_time"] == nil {
			t.Errorf("the phone's fields: %v %s", err, encoded)
		}

		// who is refused, with one answer
		refused := func(what string, caller *session.ClientSession) {
			t.Helper()
			if result, err := SidecarWaiting(caller); sidecarWakeStatus(err) != 403 || result != nil {
				t.Errorf("%s: %v %+v", what, err, result)
			}
		}
		refused("a person with no device", team.sessions[model.NetworkMemberRoleOwner])
		refused("a device that waits itself", phone)
		ownerRow.RevokedAt = 3
		refused("a revoked device", ownerComputer)
		ownerRow.RevokedAt, ownerRow.ParkedAt = 0, 3
		refused("a parked device", ownerComputer)
		ownerRow.ParkedAt, ownerRow.MemberId = 0, member.MemberId.Bytes()
		refused("a device the state gives another member", ownerComputer)
		ownerRow.MemberId = owner.MemberId.Bytes()
		stateErr = errors.New("a synthetic failure")
		if result, err := SidecarWaiting(ownerComputer); sidecarWakeStatus(err) != 503 || result != nil {
			t.Errorf("no state: %v %+v", err, result)
		}
		stateErr = nil

		// a network that keeps its own log: the devices are the member's own, and the device that asks knows which are in
		local, stateErr = true, errors.New("the server has no log of it")
		if names := sidecarWaitingNames(t, "a log of the network's own", ownerComputer); !slices.Equal(names, []string{"Revoked laptop", "Admitted laptop", "Second phone", "Pocket phone"}) {
			t.Errorf("a log of the network's own: %q", names)
		}
		if names := sidecarWaitingNames(t, "a log of the network's own, a member", memberComputer); !slices.Equal(names, []string{"Member phone"}) {
			t.Errorf("a log of the network's own, a member: %q", names)
		}
		refused("a tagged device, a log of the network's own", tagged)
		local, stateErr = false, nil

		// one that is let in is off the list at once
		rows.admit(networkId, phoneId, owner.MemberId)
		if names := sidecarWaitingNames(t, "after the approval", ownerComputer); !slices.Equal(names, []string{"Second phone"}) {
			t.Errorf("after the approval: %q", names)
		}
		// and a removed member's device reads nothing, whatever the state still holds
		if result, err := team.removals.remove(signedRemoval(t, member.MemberId, team.sessions[model.NetworkMemberRoleOwner]), team.sessions[model.NetworkMemberRoleOwner]); err != nil || result.Error != nil {
			t.Fatalf("the removal: %v %+v", err, result)
		}
		refused("a removed member", memberComputer)
	})
}
