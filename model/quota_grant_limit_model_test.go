package model

// QUOTA-M4-04 at api's verifier: CheckGrantActivationLimits passes everything while enforce_sidecar_limits is
// off, judges only a GrantActivate that took effect at the tip, and refuses one whose bytes it cannot read,
// the closed direction. The count itself is sidecar.AclCheckTlsEndpoints, which acl_limits_test.go holds to its
// table, so the writer and the verifier judge on one table by construction. The limit it counts against is
// the lower of the tier's and §21.7's standing's (C-20; QUOTA-M5-01), probation's one while no standing read is
// installed.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

func TestGrantActivationLimitsPassWhileDark(t *testing.T) {
	defer Testing_SetEnforceSidecarLimits(false)()
	verdict := sidecar.ConfigVerdict{SignedType: bridge.SignedType_SIGNED_GRANT_ACTIVATE}
	if err := CheckGrantActivationLimits(t.Context(), server.NewId(), nil, []byte("not a statement"), verdict, 0); err != nil {
		t.Fatalf("dark limits refused: %v", err)
	}
}

func TestGrantActivationLimitsJudgeOnlyAnAcceptedActivation(t *testing.T) {
	defer Testing_SetEnforceSidecarLimits(true)()
	ctx := t.Context()
	networkId := server.NewId()
	// another statement type, and an activation the tip already refused, pass with nothing read
	for _, verdict := range []sidecar.ConfigVerdict{
		{SignedType: bridge.SignedType_SIGNED_SIDECAR_ADMIT},
		{SignedType: bridge.SignedType_SIGNED_GRANT_ACTIVATE, Refusal: errors.New("refused at the tip")},
	} {
		if err := CheckGrantActivationLimits(ctx, networkId, nil, []byte("not a statement"), verdict, 0); err != nil {
			t.Errorf("%v: %v", verdict.SignedType, err)
		}
	}
	// an accepted activation whose bytes do not read is refused, never passed unseen
	verdict := sidecar.ConfigVerdict{SignedType: bridge.SignedType_SIGNED_GRANT_ACTIVATE}
	if err := CheckGrantActivationLimits(ctx, networkId, nil, []byte{0xff, 0xff, 0xff}, verdict, 0); err == nil {
		t.Error("an activation that does not parse passed")
	}
}

// Until ABUSE installs the standing read, every network is held to probation's one endpoint, the closed direction,
// under a tier that allows more or has no limit; a tier that allows none keeps its zero, and its refusal then says
// a purchase lifts it.
func TestTlsEndpointsLimitIsProbationsUntilTheStandingIsRead(t *testing.T) {
	defer Testing_SetTlsEndpointStandingLimit(nil)()
	for _, c := range []struct {
		tierLimit     int64
		limit         int64
		standingBinds bool
	}{
		{tierLimit: 20, limit: 1, standingBinds: true},
		{tierLimit: -1, limit: 1, standingBinds: true},
		{tierLimit: 1, limit: 1, standingBinds: true},
		{tierLimit: 0, limit: 0, standingBinds: false},
	} {
		limit, standingBinds, err := networkTlsEndpointsLimit(t.Context(), server.NewId(), c.tierLimit)
		if err != nil || limit != c.limit || standingBinds != c.standingBinds {
			t.Errorf("tier %d: %d, binds %t, %v; want %d, binds %t", c.tierLimit, limit, standingBinds, err, c.limit, c.standingBinds)
		}
	}
}

// With the standing read installed, a standard network has its tier's endpoints, and one on probation or
// restricted at most one whatever its tier, so a Pro network's first week holds one (C-20); a read that fails
// refuses.
func TestTlsEndpointsLimitTakesTheLowerOfTierAndStanding(t *testing.T) {
	probationNetworkId := server.NewId()
	failingNetworkId := server.NewId()
	standardNetworkId := server.NewId()
	defer Testing_SetTlsEndpointStandingLimit(func(ctx context.Context, networkId server.Id) (int64, error) {
		switch networkId {
		case probationNetworkId:
			return 1, nil
		case failingNetworkId:
			return 0, errors.New("the standing could not be read")
		}
		return -1, nil
	})()
	for _, c := range []struct {
		networkId     server.Id
		tierLimit     int64
		limit         int64
		standingBinds bool
	}{
		{networkId: standardNetworkId, tierLimit: 20, limit: 20, standingBinds: false},
		{networkId: standardNetworkId, tierLimit: -1, limit: -1, standingBinds: false},
		{networkId: probationNetworkId, tierLimit: 20, limit: 1, standingBinds: true},
		{networkId: probationNetworkId, tierLimit: -1, limit: 1, standingBinds: true},
		{networkId: probationNetworkId, tierLimit: 0, limit: 0, standingBinds: false},
	} {
		limit, standingBinds, err := networkTlsEndpointsLimit(t.Context(), c.networkId, c.tierLimit)
		if err != nil || limit != c.limit || standingBinds != c.standingBinds {
			t.Errorf("tier %d: %d, binds %t, %v; want %d, binds %t", c.tierLimit, limit, standingBinds, err, c.limit, c.standingBinds)
		}
	}
	if _, _, err := networkTlsEndpointsLimit(t.Context(), failingNetworkId, 20); err == nil {
		t.Error("a standing that could not be read gave a limit")
	}
}

// Under the standing's cap a page and the own host of the same network that leads to it are one, published or not, and
// a second page, a second host of one page and a host that leads elsewhere each take a unit (owner decision 1544).
func TestTlsOwnHostsCountOneWithTheirPage(t *testing.T) {
	const apex = ".net.example."
	for _, c := range []struct {
		name      string
		owners    []string
		published []string
		count     int64
		// what a grant that publishes tls/443/shop, or tls/443/blog, meets under a cap of one
		shopRefused bool
		blogRefused bool
	}{
		{name: "nothing"},
		{name: "a page", published: []string{"tls/443/shop"}, count: 1},
		{name: "a page and its host", owners: []string{"shop"}, published: []string{"tls/443/shop"}, count: 1, blogRefused: true},
		{name: "a host whose page isn't up", owners: []string{"shop"}, count: 1, blogRefused: true},
		{name: "a page and another's host", owners: []string{"shop"}, published: []string{"tls/443/blog"}, count: 2, blogRefused: true},
		{name: "a page on another port", owners: []string{"shop"}, published: []string{"tls/8443/shop"}, count: 2, blogRefused: true},
		{name: "a page, its host and a second page", owners: []string{"shop"}, published: []string{"tls/443/shop", "tls/443/blog"}, count: 2, blogRefused: true},
		{name: "two hosts of one page", owners: []string{"shop", "shop"}, published: []string{"tls/443/shop"}, count: 2, shopRefused: true, blogRefused: true},
		{name: "two pages, each with its host", owners: []string{"shop", "blog"}, published: []string{"tls/443/shop", "tls/443/blog"}, count: 2, shopRefused: true, blogRefused: true},
	} {
		owners := []string{}
		for _, owner := range c.owners {
			owners = append(owners, owner+apex)
		}
		published := map[string]bool{}
		for _, name := range c.published {
			published[name] = true
		}
		hosts := newTlsOwnHosts(owners)
		if count := hosts.unitCount(published); count != c.count {
			t.Errorf("%s: %d units, want %d", c.name, count, c.count)
		}
		// a grant's own check reads the published names in the network's log, none of them here
		for name, refused := range map[string]bool{"tls/443/shop": c.shopRefused, "tls/443/blog": c.blogRefused} {
			ask := &sidecar.AclGrantAsk{Allow: []protocol.AclAction{protocol.AclAction_ACL_ACTION_PUBLISH}, Dst: []*protocol.AclTarget{{PublicName: name}}}
			refusal := hosts.checkStanding(&sidecar.AclState{}, ask, 0, 1)
			if (refusal != nil) != refused || refusal != nil && (refusal.Limit != 1 || refusal.Used != int64(len(c.owners)) || refusal.Upgrade) {
				t.Errorf("%s, then a grant of %s: refusal %+v", c.name, name, refusal)
			}
		}
	}
}

// What the socket service counts live names against: the plan's names alone (owner decision 1509), and under a cap the
// own hosts' names too.
func TestTlsListenEndpointsOfThePlanAndTheStanding(t *testing.T) {
	one, two := newTlsOwnHosts([]string{"shop.net.example."}), newTlsOwnHosts([]string{"shop.net.example.", "shop.net.example."})
	for _, c := range []struct {
		name      string
		tierLimit int64
		standing  int64
		hosts     *tlsOwnHosts
		limit     int64
		hostNames []string
		refusal   tlsListenRefusal
	}{
		{name: "first days", tierLimit: 20, standing: 1, hosts: newTlsOwnHosts(nil), limit: 1, refusal: tlsListenRefusal{limit: 1, standingBinds: true}},
		{name: "first days, one own host", tierLimit: 20, standing: 1, hosts: one, limit: 1, hostNames: one.names, refusal: tlsListenRefusal{limit: 1, standingBinds: true}},
		{name: "first days, two hosts of one page", tierLimit: 20, standing: 1, hosts: two, limit: 0, hostNames: two.names, refusal: tlsListenRefusal{limit: 1, usedCount: 1, standingBinds: true}},
		{name: "no plan limit under a cap", tierLimit: -1, standing: 1, hosts: one, limit: 1, hostNames: one.names, refusal: tlsListenRefusal{limit: 1, standingBinds: true}},
		{name: "a plan lower than the cap", tierLimit: 1, standing: 5, hosts: two, limit: 1, refusal: tlsListenRefusal{limit: 1}},
		{name: "a cap that own hosts bring under the plan", tierLimit: 4, standing: 5, hosts: two, limit: 4, hostNames: two.names, refusal: tlsListenRefusal{limit: 5, usedCount: 1, standingBinds: true}},
	} {
		limit, hostNames := tlsListenEndpoints(c.tierLimit, c.standing, c.hosts)
		if limit != c.limit || !slices.Equal(hostNames, c.hostNames) {
			t.Errorf("%s: %d with %q, want %d with %q", c.name, limit, hostNames, c.limit, c.hostNames)
		}
		if refusal := newTlsListenRefusal(c.tierLimit, c.standing, c.hosts.extraCount); *refusal != c.refusal {
			t.Errorf("%s: refused with %+v, want %+v", c.name, refusal, c.refusal)
		}
	}
	defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return -1, nil })()
	// past the first days no host is read at all
	if limit, hostNames, refusal, err := networkTlsListenEndpoints(t.Context(), server.NewId(), 20); limit != 20 || hostNames != nil || refusal == nil || *refusal != (tlsListenRefusal{limit: 20}) || err != nil {
		t.Errorf("past the first days: %d with %q, %+v, %v", limit, hostNames, refusal, err)
	}
}
