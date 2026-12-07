package api

// The api/compute mount on Community (D-CACL-9; owner decision 816; storage-compute-broker): api holds no projection,
// so the network's own credential, the owner's sign-in, carries the Community mark and names the network's owner as
// its member, whom every charge counts to and who pays; a bound sidecar's token is the network's client with no member,
// role or consent, never held 503 for a state api will not load; a team names no owner; and Pro's callers are as they
// were. Pure: every read of the mount is the test's.

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestComputeApiCallerCommunity(t *testing.T) {
	networkId := server.NewId()
	ownerId := server.NewId()
	clientId := server.NewId()
	sidecarId := server.NewId()
	memberId := server.NewId()
	community := true
	team := false
	ownerRead := true
	stateReads := 0
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, callerClientId server.Id) (server.Id, bool) {
		return sidecarId, callerNetworkId == networkId && callerClientId == clientId
	})
	setComputeApiRead(t, &computeApiVerifiedState, func(stateNetworkId server.Id) (handler.ComputeApiVerifiedState, bool) {
		stateReads += 1
		return nil, false
	})
	setComputeApiRead(t, &computeApiMemberRole, func(ctx context.Context, roleNetworkId server.Id, roleMemberId server.Id) (bridge.MemberRole, bool) {
		if roleNetworkId == networkId && roleMemberId == memberId {
			return bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, true
		}
		return bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED, false
	})
	setComputeApiRead(t, &computeApiNetworkIsTeam, func(ctx context.Context, teamNetworkId server.Id) bool {
		return team
	})
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, communityNetworkId server.Id) bool {
		return community && communityNetworkId == networkId
	})
	setComputeApiRead(t, &computeApiNetworkOwner, func(ctx context.Context, ownerNetworkId server.Id) (server.Id, bool) {
		return ownerId, ownerRead && ownerNetworkId == networkId
	})
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	callerOf := func(byJwt *session.ByJwt, edit func(clientSession *session.ClientSession)) (*handler.ComputeApiCaller, *computeApiMountRefusal) {
		clientSession := session.Testing_CreateClientSession(context.Background(), byJwt)
		defer clientSession.Cancel()
		if edit != nil {
			edit(clientSession)
		}
		return mount.callerOf(clientSession)
	}
	network := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	strict := network.Client(server.NewId(), clientId)
	strict.SetStrictExp(true)

	// the owner's sign-in, and an API key reaching billing: the Owner, naming the owner, with the mark
	for label, edit := range map[string]func(clientSession *session.ClientSession){
		"the owner's sign-in": nil,
		"a key scoped all": func(clientSession *session.ClientSession) {
			clientSession.ApiKeyAuthenticated = true
			clientSession.ApiKeyScopes = []string{model.ApiKeyScopeAll}
		},
	} {
		caller, refusal := callerOf(network, edit)
		if refusal != nil || caller.Credential != handler.ComputeApiCredentialNetwork || caller.NetworkId != networkId ||
			caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || caller.MemberId == nil || *caller.MemberId != ownerId ||
			!caller.Community || caller.SidecarId != nil || !caller.MayBuy() || !caller.SeesNetwork() {
			t.Fatalf("%s on Community: %+v, %+v", label, caller, refusal)
		}
	}
	// a bound sidecar's token: the network's client, no person's surface, and no state read
	caller, refusal := callerOf(strict, nil)
	if refusal != nil || caller.Credential != handler.ComputeApiCredentialSidecar || caller.SidecarId == nil || *caller.SidecarId != sidecarId ||
		caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || !caller.Community || caller.Consented ||
		caller.MayBuy() || caller.SeesNetwork() || stateReads != 0 {
		t.Fatalf("a Community sidecar's token: %+v, %+v, %d state reads", caller, refusal, stateReads)
	}
	// a client bound to no sidecar is refused as before
	other := network.Client(server.NewId(), server.NewId())
	other.SetStrictExp(true)
	if caller, refusal := callerOf(other, nil); caller != nil || refusal == nil || refusal.status != http.StatusForbidden ||
		refusal.code != handler.ComputeApiRefusalCredentialRefused {
		t.Fatalf("an unbound client on Community: %+v, %+v", caller, refusal)
	}
	// an owner that does not read names no member, which a route needing a payer refuses
	ownerRead = false
	if caller, refusal := callerOf(network, nil); refusal != nil || caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || !caller.Community {
		t.Fatalf("an owner that did not read: %+v, %+v", caller, refusal)
	}
	ownerRead = true

	// a lapsed team on Community: a member's credential its membership, marked; the team's own names no owner
	team = true
	member := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	member.MemberId = &memberId
	if caller, refusal := callerOf(member, nil); refusal != nil || caller.MemberId == nil || *caller.MemberId != memberId ||
		caller.Role != bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN || !caller.Community {
		t.Fatalf("a lapsed team member's credential: %+v, %+v", caller, refusal)
	}
	if caller, refusal := callerOf(network, nil); refusal != nil || caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED {
		t.Fatalf("a lapsed team's own credential: %+v, %+v", caller, refusal)
	}
	team = false

	// Pro: the network's credential names no member and carries no mark, and the sidecar's token waits for the state
	community = false
	if caller, refusal := callerOf(network, nil); refusal != nil || caller.MemberId != nil || caller.Community || caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatalf("a Pro network's credential: %+v, %+v", caller, refusal)
	}
	if caller, refusal := callerOf(strict, nil); caller != nil || refusal == nil || refusal.status != http.StatusServiceUnavailable || stateReads != 1 {
		t.Fatalf("a Pro sidecar's token with no state: %+v, %+v, %d state reads", caller, refusal, stateReads)
	}
}

// The mount's own Community read follows model's switch: off, no network is Community and nothing is read.
func TestComputeApiNetworkCommunityFollowsTheSwitch(t *testing.T) {
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false}))
	if computeApiNetworkCommunity(context.Background(), server.NewId()) {
		t.Fatal("a network is Community with the switch off")
	}
}
