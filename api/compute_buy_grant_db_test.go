//go:build sidecar_pending

package api

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A team suspends a Member whom its rules let buy (owner decision 1446). Its log says nothing of that yet, so the
// verified state still grants: their login and their device buy nothing from the suspension on all the same, and buy
// again once the team brought them back.
func TestASuspendedMemberBuysNothingByARule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		teamId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), server.NewId())
		model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
		var member *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
			var err error
			member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: model.NetworkMemberRoleMember})
			server.Raise(err)
		})
		signIn := model.ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc())
		if signIn == nil || signIn.MemberId == nil {
			tb.Fatal("the member has no sign-in to the team")
		}
		login := model.NewNetworkSignInByJwt(signIn, false)

		memberId, sidecarId, clientId, group := member.MemberId, server.NewId(), server.NewId(), sidecar.NewId()
		state := &testComputeApiState{
			sidecars: map[sidecar.Id]*bridge.SidecarRow{sidecarId: {SidecarId: sidecarId.Bytes(), MemberId: memberId.Bytes()}},
			members:  map[sidecar.Id]*bridge.MemberRow{memberId: {MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER}},
		}
		acl, err := sidecar.NewAclState(&protocol.AclRows{
			HasDocument: true,
			Atoms:       []*protocol.AclAtom{{Atom: group.Bytes(), MemberIds: [][]byte{memberId.Bytes()}}},
			Rules: []*protocol.AclRule{{RuleId: sidecar.NewId().Bytes(), SrcAtoms: [][]byte{group.Bytes()},
				Targets: []*protocol.AclTarget{{ComputeResource: protocol.AclComputeResource_ACL_COMPUTE_RESOURCE_BUY}},
				Actions: []uint32{uint32(protocol.AclAction_ACL_ACTION_BUY)}}},
		}, &testComputeBuyView{FakeAclView: sidecartest.NewFakeAclView(), state: state})
		if err != nil {
			tb.Fatal(err)
		}
		setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, networkId server.Id, callerClientId server.Id) (server.Id, bool) {
			return sidecarId, networkId == teamId && callerClientId == clientId
		})
		setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, networkId server.Id) bool { return false })
		setComputeApiRead(t, &computeApiVerifiedState, func(networkId server.Id) (handler.ComputeApiVerifiedState, bool) {
			return state, networkId == teamId
		})
		setComputeApiRead(t, &computeApiBuyState, func(networkId server.Id) (handler.ComputeApiVerifiedState, *sidecar.AclState, bool) {
			return state, acl, networkId == teamId
		})
		mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
		buys := func(token *session.ByJwt) bool {
			tb.Helper()
			clientSession := session.Testing_CreateClientSession(ctx, token)
			defer clientSession.Cancel()
			caller, refusal := mount.callerOf(clientSession)
			return refusal == nil && caller.MayBuy()
		}
		device := login.Client(server.NewId(), clientId)
		device.SetStrictExp(true)
		if !buys(login) || !buys(device) {
			tb.Fatalf("a Member the rule names buys by their login %t, on their device %t", buys(login), buys(device))
		}
		event := func(action string) *model.AdminEvent {
			requestId := server.NewId()
			return &model.AdminEvent{NetworkId: teamId, ActorKind: model.AdminEventActorSystem, Action: action,
				TargetKind: model.AdminEventTargetMember, TargetId: &memberId, Result: model.AdminEventResultOk, RequestId: &requestId}
		}
		for _, waits := range []bool{false, true} {
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := model.SuspendNetworkMemberInTx(ctx, tx, &model.NetworkMemberSuspend{NetworkId: teamId, MemberId: memberId,
					Time: server.NowUtc(), RemovalWaits: waits, Event: event(model.AdminEventActionMemberSuspend)})
				server.Raise(err)
			})
			if buys(login) || buys(device) {
				tb.Fatalf("a suspended Member (the provider's %t) buys by their login %t, on their device %t", waits, buys(login), buys(device))
			}
			if session.ValidateByJwtState(ctx, login, false) == nil {
				tb.Fatalf("a suspended Member's sign-in stands (the provider's %t)", waits)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				restored, err := model.RestoreNetworkMemberInTx(ctx, tx, teamId, memberId, false, event(model.AdminEventActionMemberRestore))
				server.Raise(err)
				if !restored {
					tb.Fatal("the member is not back")
				}
			})
			if !buys(login) || !buys(device) {
				tb.Fatalf("a Member brought back buys by their login %t, on their device %t", buys(login), buys(device))
			}
		}
	})
}

// The verified state's members and devices as the rules' evaluation reads them.
type testComputeBuyView struct {
	*sidecartest.FakeAclView
	state *testComputeApiState
}

func (self *testComputeBuyView) SidecarIds() []sidecar.Id {
	ids := []sidecar.Id{}
	for id := range self.state.sidecars {
		ids = append(ids, id)
	}
	return ids
}

func (self *testComputeBuyView) Sidecar(sidecarId sidecar.Id) *sidecar.AclSidecar {
	row := self.state.sidecars[sidecarId]
	if row == nil {
		return nil
	}
	memberId, _ := sidecar.IdFromBytes(row.GetMemberId())
	return &sidecar.AclSidecar{Row: row, MemberId: memberId}
}

func (self *testComputeBuyView) Member(memberId sidecar.Id) *bridge.MemberRow {
	return self.state.members[memberId]
}
