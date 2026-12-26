package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// api as its process links it, with no grant check registered by the test: a Member whom the network's rules let buy
// passes the checkout route's check from their own device, a Member no rule names is refused there, and so is the first
// one once their access ended, which the state doesn't say yet, and while no verified state is loaded.
func TestApiLetsAMemberBuyByTheNetworksRule(t *testing.T) {
	networkId := server.NewId()
	view := sidecartest.NewFakeAclView()
	state := &testComputeApiState{sidecars: map[sidecar.Id]*bridge.SidecarRow{}, members: map[sidecar.Id]*bridge.MemberRow{}}
	clients := map[server.Id]server.Id{}
	device := func() (sidecar.Id, *session.ByJwt) {
		memberId := view.AddMember(bridge.MemberRole_MEMBER_ROLE_MEMBER)
		sidecarId, clientId := view.AddDevice(memberId), server.NewId()
		state.members[memberId] = &bridge.MemberRow{MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER}
		state.sidecars[sidecarId] = &bridge.SidecarRow{SidecarId: sidecarId.Bytes(), MemberId: memberId.Bytes()}
		clients[clientId] = sidecarId
		token := session.NewByJwt(networkId, server.NewId(), "compute-buy", false, false).Client(server.NewId(), clientId)
		token.SetStrictExp(true)
		return memberId, token
	}
	named, namedToken := device()
	_, otherToken := device()
	group := sidecar.NewId()
	acl, err := sidecar.NewAclState(&protocol.AclRows{
		HasDocument: true,
		Atoms:       []*protocol.AclAtom{{Atom: group.Bytes(), MemberIds: [][]byte{named.Bytes()}}},
		Rules: []*protocol.AclRule{{RuleId: sidecar.NewId().Bytes(), SrcAtoms: [][]byte{group.Bytes()},
			Targets: []*protocol.AclTarget{{ComputeResource: protocol.AclComputeResource_ACL_COMPUTE_RESOURCE_BUY}},
			Actions: []uint32{uint32(protocol.AclAction_ACL_ACTION_BUY)}}},
	}, view)
	if err != nil {
		t.Fatal(err)
	}
	loaded := true
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, clientId server.Id) (server.Id, bool) {
		sidecarId, found := clients[clientId]
		return sidecarId, found && callerNetworkId == networkId
	})
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, networkId server.Id) bool { return false })
	setComputeApiRead(t, &computeApiVerifiedState, func(networkId server.Id) (handler.ComputeApiVerifiedState, bool) { return state, true })
	setComputeApiRead(t, &computeApiBuyState, func(stateNetworkId server.Id) (handler.ComputeApiVerifiedState, *sidecar.AclState, bool) {
		return state, acl, loaded && stateNetworkId == networkId
	})
	live := true
	setComputeApiRead(t, &computeApiMemberAccess, func(ctx context.Context, memberNetworkId server.Id, memberId server.Id) (bridge.MemberRole, sidecar.MemberRights, bool) {
		return bridge.MemberRole_MEMBER_ROLE_MEMBER, 0, live && memberNetworkId == networkId
	})
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	// a body that asks for nothing, which the route refuses after its check of who may buy
	checkout := func(token *session.ByJwt) int {
		t.Helper()
		clientSession := session.Testing_CreateClientSession(context.Background(), token)
		defer clientSession.Cancel()
		caller, refusal := mount.callerOf(clientSession)
		if refusal != nil {
			t.Fatalf("the device's token is refused: %+v", refusal)
		}
		answer := httptest.NewRecorder()
		mount.writeAnswer(answer, mount.route(http.MethodPost, "/compute/checkout").Serve(clientSession.Ctx, caller, nil, []byte("no request")))
		return answer.Code
	}
	if status := checkout(namedToken); status != http.StatusBadRequest {
		t.Fatalf("a Member the rule names got %d at the checkout", status)
	}
	if status := checkout(otherToken); status != http.StatusForbidden {
		t.Fatalf("a Member no rule names got %d at the checkout", status)
	}
	live = false
	if status := checkout(namedToken); status != http.StatusForbidden {
		t.Fatalf("a Member whose access ended got %d at the checkout", status)
	}
	live, loaded = true, false
	if status := checkout(namedToken); status != http.StatusForbidden {
		t.Fatalf("a Member got %d at the checkout with no verified state", status)
	}
}
