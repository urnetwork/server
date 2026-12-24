package api

// The api/compute mount on Community (D-CACL-9; owner decision 816; storage-compute-broker): api holds no projection,
// so the network's own credential, the owner's sign-in, carries the Community mark and names the network's owner as
// its member, whom every charge counts to and who pays; a bound sidecar's token is the network's client with no member,
// role or consent, never held 503 for a state api will not load; a team names no owner; and Pro's callers are as they
// were. Pure: every read of the mount is the test's.

import (
	"context"
	"net/http"
	"net/url"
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
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, communityNetworkId server.Id) bool {
		return community && communityNetworkId == networkId
	})
	setComputeApiRead(t, &computeApiNetworkBilling, func(ctx context.Context, billingNetworkId server.Id) model.ComputeNetworkBilling {
		billing := model.ComputeNetworkBilling{Community: community && billingNetworkId == networkId, Team: team}
		if billing.Community && !team && ownerRead {
			billing.OwnerId = &ownerId
		}
		return billing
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
	network := session.NewByJwt(networkId, ownerId, "compute-api", false, false)
	strict := network.Client(server.NewId(), clientId)
	strict.SetStrictExp(true)
	var spend *handler.ComputeApiRoute
	for _, route := range handler.ComputeApiRoutes(nil) {
		if route.Method == http.MethodGet && route.Path == "/compute/spend" {
			spend = route
			break
		}
	}
	if spend == nil {
		t.Fatal("the spend route is missing")
	}
	wantSpendStatus := func(caller *handler.ComputeApiCaller, want int) {
		t.Helper()
		answer := spend.Serve(t.Context(), caller, url.Values{"unexpected": {"1"}}, nil)
		if answer.Status != want {
			t.Errorf("the spend route returned %d, want %d: %s", answer.Status, want, answer.Body)
		}
	}

	// Both key forms keep ordinary billing rights. Only the owner's sign-in reaches spend request validation.
	for _, credential := range []struct {
		label  string
		edit   func(*session.ClientSession)
		status int
	}{
		{label: "the owner's sign-in", status: http.StatusBadRequest},
		{label: "a key scoped all", status: http.StatusForbidden, edit: func(clientSession *session.ClientSession) {
			clientSession.ApiKeyAuthenticated = true
			clientSession.ApiKeyScopes = []string{model.ApiKeyScopeAll}
		}},
		{label: "a legacy key", status: http.StatusForbidden, edit: func(clientSession *session.ClientSession) {
			clientSession.ApiKeyAuthenticated = true
		}},
	} {
		caller, refusal := callerOf(network, credential.edit)
		if refusal != nil || caller == nil || caller.Credential != handler.ComputeApiCredentialNetwork || caller.NetworkId != networkId ||
			caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || caller.MemberId == nil || *caller.MemberId != ownerId ||
			!caller.Community || caller.SidecarId != nil || !caller.MayBuy() || !caller.SeesNetwork() {
			t.Fatalf("%s on Community: %+v, %+v", credential.label, caller, refusal)
		}
		wantSpendStatus(caller, credential.status)
	}
	otherUser := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	derivedFromKey := *network
	apiKeyId := server.NewId()
	derivedFromKey.ApiKeyId = &apiKeyId
	for _, credential := range []*session.ByJwt{otherUser, &derivedFromKey} {
		caller, refusal := callerOf(credential, nil)
		if refusal != nil || caller == nil {
			t.Fatalf("the network caller: %+v, %+v", caller, refusal)
		}
		wantSpendStatus(caller, http.StatusForbidden)
	}
	// a bound sidecar's token: the network's client, no person's surface, and no state read
	caller, refusal := callerOf(strict, nil)
	if refusal != nil || caller.Credential != handler.ComputeApiCredentialSidecar || caller.SidecarId == nil || *caller.SidecarId != sidecarId ||
		caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || !caller.Community || caller.Consented ||
		caller.MayBuy() || caller.SeesNetwork() || stateReads != 0 {
		t.Fatalf("a Community sidecar's token: %+v, %+v, %d state reads", caller, refusal, stateReads)
	}
	// a client bound to no sidecar is refused, and told that the owner's sign-in is taken
	other := network.Client(server.NewId(), server.NewId())
	other.SetStrictExp(true)
	if caller, refusal := callerOf(other, nil); caller != nil || refusal == nil || refusal.status != http.StatusForbidden ||
		refusal.code != handler.ComputeApiRefusalCredentialRefused || !refusal.ownerSignIn {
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
	teamCaller, refusal := callerOf(member, nil)
	if refusal != nil || teamCaller == nil || teamCaller.MemberId == nil || *teamCaller.MemberId != memberId ||
		teamCaller.Role != bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN || !teamCaller.Community {
		t.Fatalf("a lapsed team member's credential: %+v, %+v", teamCaller, refusal)
	}
	wantSpendStatus(teamCaller, http.StatusForbidden)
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

// TIER-19's plan sheet. A Pro network whose own devices hold its log has no state api could load, so its device is
// answered as the network's client with no member or role, where it was held 503 for good. While api may hold the log
// the device waits for the state as before, and a state that is loaded always speaks first.
func TestComputeApiCallerLocalLog(t *testing.T) {
	networkId, clientId, sidecarId := server.NewId(), server.NewId(), server.NewId()
	local := true
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, callerClientId server.Id) (server.Id, bool) {
		return sidecarId, callerNetworkId == networkId && callerClientId == clientId
	})
	setComputeApiRead(t, &computeApiNetworkCommunity, func(context.Context, server.Id) bool { return false })
	setComputeApiRead(t, &computeApiVerifiedState, func(server.Id) (handler.ComputeApiVerifiedState, bool) { return nil, false })
	setComputeApiRead(t, &computeApiNetworkLogLocal, func(ctx context.Context, localNetworkId server.Id) bool {
		return local && localNetworkId == networkId
	})
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	callerOf := func(callerClientId server.Id) (*handler.ComputeApiCaller, *computeApiMountRefusal) {
		byJwt := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false).Client(server.NewId(), callerClientId)
		byJwt.SetStrictExp(true)
		clientSession := session.Testing_CreateClientSession(t.Context(), byJwt)
		defer clientSession.Cancel()
		return mount.callerOf(clientSession)
	}
	caller, refusal := callerOf(clientId)
	if refusal != nil || caller == nil || caller.Credential != handler.ComputeApiCredentialSidecar || caller.SidecarId == nil || *caller.SidecarId != sidecarId ||
		!caller.LocalLog || caller.Community || caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || caller.Consented || caller.MayBuy() {
		t.Fatalf("a local Pro network's device: %+v, %+v", caller, refusal)
	}
	if caller, refusal := callerOf(server.NewId()); caller != nil || refusal == nil || refusal.status != http.StatusForbidden || !refusal.ownerSignIn {
		t.Fatalf("a client bound to no sidecar of a local Pro network: %+v, %+v", caller, refusal)
	}
	local = false
	if caller, refusal := callerOf(server.NewId()); caller != nil || refusal == nil || refusal.status != http.StatusForbidden || refusal.ownerSignIn {
		t.Fatalf("a client bound to no sidecar of a hosted network: %+v, %+v", caller, refusal)
	}
	if caller, refusal := callerOf(clientId); caller != nil || refusal == nil || refusal.status != http.StatusServiceUnavailable {
		t.Fatalf("a hosted Pro network's device with no state yet: %+v, %+v", caller, refusal)
	}
}

// The mount's own Community read follows model's switch: off, no network is Community and nothing is read.
func TestComputeApiNetworkCommunityFollowsTheSwitch(t *testing.T) {
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false}))
	if computeApiNetworkCommunity(context.Background(), server.NewId()) {
		t.Fatal("a network is Community with the switch off")
	}
}
