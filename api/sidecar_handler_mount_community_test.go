package api

// The api/compute mount on Community (D-CACL-9; owner decision 816; storage-compute-broker): api holds no projection,
// so the network's own credential, the owner's sign-in, carries the Community mark and names the network's owner as
// its member, whom every charge counts to and who pays; a bound sidecar's token is the network's client with no member,
// role or consent, never held 503 for a state api will not load; a team names no owner; and Pro's callers are as they
// were. Pure: every read of the mount is the test's.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/urnetwork/sidecar"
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
	setComputeApiRead(t, &computeApiMemberAccess, func(ctx context.Context, roleNetworkId server.Id, roleMemberId server.Id) (bridge.MemberRole, sidecar.MemberRights, bool) {
		if roleNetworkId == networkId && roleMemberId == memberId {
			return bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 0, true
		}
		return bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED, 0, false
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

	// Both key forms see the network's charges and buy nothing: a key may be an agent's. Only the owner's sign-in buys,
	// and it alone reaches spend request validation.
	for _, credential := range []struct {
		label  string
		edit   func(*session.ClientSession)
		buys   bool
		status int
	}{
		{label: "the owner's sign-in", buys: true, status: http.StatusBadRequest},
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
			!caller.Community || caller.SidecarId != nil || caller.MayBuy() != credential.buys || caller.BuysSignedIn() || !caller.SeesNetwork() {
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
		if derived := credential.ApiKeyId != nil; derived && caller.MayBuy() {
			t.Fatal("a sign-in that a key made buys")
		}
	}
	// a bound sidecar's token: the network's client, no person's surface, and no state read
	caller, refusal := callerOf(strict, nil)
	if refusal != nil || caller.Credential != handler.ComputeApiCredentialSidecar || caller.SidecarId == nil || *caller.SidecarId != sidecarId ||
		caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || !caller.Community || caller.Consented ||
		caller.MayBuy() || !caller.BuysSignedIn() || caller.SeesNetwork() || stateReads != 0 {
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
// the device waits for the state as before.
func TestComputeApiCallerOfAProNetworkWithItsOwnStorage(t *testing.T) {
	networkId, clientId, sidecarId := server.NewId(), server.NewId(), server.NewId()
	local := true
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, callerClientId server.Id) (server.Id, bool) {
		return sidecarId, callerNetworkId == networkId && callerClientId == clientId
	})
	setComputeApiRead(t, &computeApiVerifiedState, func(server.Id) (handler.ComputeApiVerifiedState, bool) { return nil, false })
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, localNetworkId server.Id) bool {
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
		!caller.Community || caller.MemberId != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || caller.Consented || caller.MayBuy() {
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

// A sidecar that the personal owner's own sign-in brought is marked so for the routes that show the network's money, and
// what api can't read is refused with a retry. Nobody's else is even asked about: the owner's sign-in, a hosted network's
// device, a lapsed team's, one whose owner doesn't read.
func TestComputeApiOwnerDevice(t *testing.T) {
	networkId, ownerId, sidecarId := server.NewId(), server.NewId(), server.NewId()
	billing := model.ComputeNetworkBilling{}
	asked := 0
	own, failed := false, error(nil)
	setComputeApiRead(t, &computeApiNetworkBilling, func(ctx context.Context, billingNetworkId server.Id) model.ComputeNetworkBilling {
		return billing
	})
	setComputeApiRead(t, &computeApiOwnerClient, func(ctx context.Context, byJwt *session.ByJwt, userId server.Id) (bool, error) {
		asked += 1
		if userId != ownerId || byJwt.NetworkId != networkId {
			t.Errorf("asked about %s in %s", userId, byJwt.NetworkId)
		}
		return own, failed
	})
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	clientSession := session.Testing_CreateClientSession(t.Context(), session.NewByJwt(networkId, ownerId, "compute-api", false, false).Client(server.NewId(), server.NewId()))
	defer clientSession.Cancel()
	for _, test := range []struct {
		name    string
		change  func(caller *handler.ComputeApiCaller)
		billing model.ComputeNetworkBilling
		own     bool
		failed  error
		asked   int
		marked  bool
		status  int
	}{
		{name: "the owner's device", billing: model.ComputeNetworkBilling{Community: true, OwnerId: &ownerId}, own: true, asked: 1, marked: true},
		{name: "a device that a key added", billing: model.ComputeNetworkBilling{Community: true, OwnerId: &ownerId}, asked: 1},
		{name: "a record that doesn't read", billing: model.ComputeNetworkBilling{Community: true, OwnerId: &ownerId}, own: true, failed: errors.New("synthetic"), asked: 1, status: http.StatusServiceUnavailable},
		{name: "a lapsed team's device", billing: model.ComputeNetworkBilling{Community: true, Team: true}, own: true},
		{name: "a network whose owner doesn't read", billing: model.ComputeNetworkBilling{Community: true}, own: true},
		{name: "a hosted network since", billing: model.ComputeNetworkBilling{OwnerId: &ownerId}, own: true},
		{name: "a hosted network's device", billing: model.ComputeNetworkBilling{OwnerId: &ownerId}, own: true, change: func(caller *handler.ComputeApiCaller) { caller.Community = false }},
		{name: "the owner's sign-in", billing: model.ComputeNetworkBilling{Community: true, OwnerId: &ownerId}, own: true, change: func(caller *handler.ComputeApiCaller) {
			caller.Credential, caller.SidecarId = handler.ComputeApiCredentialNetwork, nil
		}},
		{name: "an agent's token", billing: model.ComputeNetworkBilling{Community: true, OwnerId: &ownerId}, own: true, change: func(caller *handler.ComputeApiCaller) { caller.Credential = handler.ComputeApiCredentialAgent }},
	} {
		asked, own, failed, billing = 0, test.own, test.failed, test.billing
		caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: networkId, SidecarId: &sidecarId, Community: true}
		if test.change != nil {
			test.change(caller)
		}
		refusal := mount.ownerDevice(clientSession, caller)
		if (refusal == nil) != (test.status == 0) || refusal != nil && refusal.status != test.status || caller.CommunityOwnerDevice != test.marked || asked != test.asked {
			t.Errorf("%s: refused %+v, marked %v after %d questions", test.name, refusal, caller.CommunityOwnerDevice, asked)
		}
	}
	for _, route := range handler.ComputeApiRoutes(nil) {
		key := route.Method + " " + route.Path
		if reads := key == "GET /compute/charges" || key == "GET /compute/statement" || key == "GET /compute/spend"; computeApiPersonReads(route.Method, route.Path) != reads {
			t.Errorf("%s: read as the owner's %v", key, !reads)
		}
		for with, period := range map[string]bool{"": false, "anything": false, handler.ComputeBalanceWithPeriod: key == "GET /compute/balance"} {
			if computeApiPeriodRead(route.Method, route.Path, url.Values{"with": {with}}) != period {
				t.Errorf("%s with %q: read as the owner's %v", key, with, !period)
			}
		}
	}
}

// Where api holds the network's log, as for a Pro network without a compute plan whose log stayed with us, the owner's own
// device is judged by the log as on every hosted network: unapproved or removed it is refused, without consent or with its
// consent withdrawn it sees no spending, and whose sign-in brought it is never asked (decision 1584).
func TestComputeApiOwnerDeviceWhereApiHoldsTheLog(t *testing.T) {
	networkId, ownerId, clientId, sidecarId, memberId := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	state := &testComputeApiState{
		sidecars:  map[sidecar.Id]*bridge.SidecarRow{},
		members:   map[sidecar.Id]*bridge.MemberRow{memberId: {Role: bridge.MemberRole_MEMBER_ROLE_OWNER}},
		consented: map[sidecar.Id]bool{},
	}
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, callerClientId server.Id) (server.Id, bool) {
		return sidecarId, callerNetworkId == networkId && callerClientId == clientId
	})
	setComputeApiRead(t, &computeApiVerifiedState, func(stateNetworkId server.Id) (handler.ComputeApiVerifiedState, bool) {
		return state, stateNetworkId == networkId
	})
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, communityNetworkId server.Id) bool {
		return false
	})
	setComputeApiRead(t, &computeApiNetworkBilling, func(ctx context.Context, billingNetworkId server.Id) model.ComputeNetworkBilling {
		return model.ComputeNetworkBilling{}
	})
	setComputeApiRead(t, &computeApiOwnerClient, func(ctx context.Context, byJwt *session.ByJwt, userId server.Id) (bool, error) {
		t.Error("asked whose sign-in brought the device")
		return true, nil
	})
	routes := map[string]*handler.ComputeApiRoute{}
	for _, route := range handler.ComputeApiRoutes(nil) {
		if computeApiPersonReads(route.Method, route.Path) {
			routes[route.Path] = route
		}
	}
	if len(routes) != 3 {
		t.Fatalf("%d routes read a person's money", len(routes))
	}
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	byJwt := session.NewByJwt(networkId, ownerId, "compute-api", false, false).Client(server.NewId(), clientId)
	byJwt.SetStrictExp(true)
	clientSession := session.Testing_CreateClientSession(t.Context(), byJwt)
	defer clientSession.Cancel()
	for _, step := range []struct {
		name   string
		change func()
		// whether the log admits it, and whether the spend view then reaches its request's validation
		admitted bool
		spend    int
	}{
		{name: "not approved", change: func() {}},
		{name: "approved without consent", change: func() { state.sidecars[sidecarId] = &bridge.SidecarRow{MemberId: memberId.Bytes()} }, admitted: true, spend: http.StatusForbidden},
		{name: "with consent", change: func() { state.consented[sidecarId] = true }, admitted: true, spend: http.StatusBadRequest},
		{name: "consent withdrawn", change: func() { delete(state.consented, sidecarId) }, admitted: true, spend: http.StatusForbidden},
		{name: "removed", change: func() { state.sidecars[sidecarId].RevokedAt = 1 }},
	} {
		step.change()
		caller, refusal := mount.callerOf(clientSession)
		if !step.admitted {
			if caller != nil || refusal == nil || refusal.status != http.StatusForbidden || refusal.code != handler.ComputeApiRefusalCredentialRefused {
				t.Errorf("%s: %+v, %+v", step.name, caller, refusal)
			}
			continue
		}
		if refusal != nil {
			t.Fatalf("%s: %+v", step.name, refusal)
		}
		if refusal := mount.ownerDevice(clientSession, caller); refusal != nil || caller.Community || caller.CommunityOwnerDevice {
			t.Errorf("%s: %+v, %+v", step.name, caller, refusal)
		}
		if answer := routes["/compute/spend"].Serve(t.Context(), caller, url.Values{"unexpected": {"1"}}, nil); answer.Status != step.spend {
			t.Errorf("%s: the spend view returned %d, want %d: %s", step.name, answer.Status, step.spend, answer.Body)
		}
	}
}
