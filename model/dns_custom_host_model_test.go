//go:build sidecar_pending

package model

// §12.8's custom hosts (dns_custom_host_model.go; DNS-M6-02, DNS-M7-03): on every plan, refused off a verified
// domain or at an apex or system owner; strong mode pending and out of the map; weak mode only with its
// disclosure; each of certs' verdicts at setup and later with its admin event; removal and a domain's removal
// withdrawing rows; an owner's 65th host refused naming the limit; a verified domain's acme_token, fixed and
// shown, which certs' challenge route takes; a strict-mode MX host mapped for mxedge with nothing published; and
// a host a downgrade withholds (QD-840), which neither of certs' verdicts moves or removes.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A records world whose network is a team, or not, with a verified domain.
type testDnsCustomHostWorld struct {
	*testDnsRecordsWorld
	domain string
}

// Holds the world's network to Team, or not, for the test.
func testDnsSetTeam(t testing.TB, team map[server.Id]bool) {
	t.Helper()
	previous := dnsRequireTeamTierInTx
	dnsRequireTeamTierInTx = func(ctx context.Context, tx server.PgTx, networkId server.Id) error {
		if team[networkId] {
			return nil
		}
		return requireTeamTierOf(NetworkTierFree)
	}
	t.Cleanup(func() { dnsRequireTeamTierInTx = previous })
}

// A domain row of the network, verified or not, with an acme_token once verified.
func testDnsNetworkDomain(t testing.TB, ctx context.Context, networkId server.Id, domain string, verified bool) string {
	t.Helper()
	acmeToken := ""
	server.Tx(ctx, func(tx server.PgTx) {
		var verifyTime *time.Time
		var token *string
		if verified {
			now := server.NowUtc()
			verifyTime = &now
			minted, err := newNetworkDomainAcmeToken()
			server.Raise(err)
			acmeToken = minted
			token = &minted
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_domain (network_id, domain, challenge, verify_time, acme_token) VALUES ($1, $2, $3, $4, $5)`,
			networkId,
			domain,
			"challenge",
			verifyTime,
			token,
		))
	})
	return acmeToken
}

func newTestDnsCustomHostWorld(t testing.TB, ctx context.Context) *testDnsCustomHostWorld {
	t.Helper()
	world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
	t.Cleanup(Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return -1, nil }))
	testDnsSetTeam(t, map[server.Id]bool{world.networkId: true})
	domain := "corp" + strings.ReplaceAll(world.networkId.String()[24:], "-", "") + ".example"
	testDnsNetworkDomain(t, ctx, world.networkId, domain, true)
	return &testDnsCustomHostWorld{testDnsRecordsWorld: world, domain: domain}
}

// An add as the network's credential sends it.
func (self *testDnsCustomHostWorld) add(ctx context.Context, add *sidecar.DnsCustomHostAddRequest) (*sidecar.DnsCustomHostAnswer, error) {
	return AddDnsCustomHost(ctx, &DnsCustomHostRequest{Root: self.root, NetworkId: self.networkId, Add: add, ActorKind: AdminEventActorSystem})
}

// The network's row for host, nil for none.
func (self *testDnsCustomHostWorld) row(ctx context.Context, host string) *DnsCustomHostRow {
	var row *DnsCustomHostRow
	server.Db(ctx, func(conn server.PgConn) {
		if rows := getDnsCustomHostRowsInTx(ctx, conn, `host = $1`, host); 0 < len(rows) {
			row = rows[0]
		}
	})
	return row
}

// Whether the active map holds host.
func testDnsCustomHostMapped(ctx context.Context, host string) bool {
	for _, row := range DnsCustomHostActiveRows(ctx) {
		if row.Host == host {
			return true
		}
	}
	return false
}

// The results of the network's admin events of action, oldest first.
func testDnsAdminEventResults(ctx context.Context, networkId server.Id, action string) []string {
	results := []string{}
	for _, event := range GetNetworkAdminEvents(ctx, networkId, 0, 0) {
		if event.Action == action {
			results = append(results, event.Result)
		}
	}
	return results
}

// Refused, with nothing written: a host under no verified domain or under an
// unverified one, the zone's apex as owner, * and a system owner, an owner outside the label's zone, a mode
// that is neither, and a host under the root.
func TestDnsCustomHostAddRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		owner := "shop." + world.apex
		testDnsNetworkDomain(t, ctx, world.networkId, "pending"+world.domain, false)
		cases := []struct {
			name   string
			add    *sidecar.DnsCustomHostAddRequest
			status int
		}{
			{name: "unverified domain", add: &sidecar.DnsCustomHostAddRequest{Host: "www.pending" + world.domain, Owner: owner}, status: http.StatusForbidden},
			{name: "no domain", add: &sidecar.DnsCustomHostAddRequest{Host: "www.other.example", Owner: owner}, status: http.StatusForbidden},
			{name: "apex owner", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: world.apex}, status: http.StatusBadRequest},
			{name: "wildcard owner", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: "*." + world.apex}, status: http.StatusBadRequest},
			{name: "system owner", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: "b." + world.apex}, status: http.StatusBadRequest},
			{name: "burner owner", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: "maple-1234." + world.apex}, status: http.StatusBadRequest},
			{name: "deep owner", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: "a.shop." + world.apex}, status: http.StatusBadRequest},
			{name: "other zone", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: "shop.otherlabel." + world.root}, status: http.StatusBadRequest},
			{name: "mode", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: owner, Mode: "medium"}, status: http.StatusBadRequest},
			{name: "under the root", add: &sidecar.DnsCustomHostAddRequest{Host: "x." + strings.TrimSuffix(world.root, "."), Owner: owner}, status: http.StatusBadRequest},
			{name: "weak without disclosure", add: &sidecar.DnsCustomHostAddRequest{Host: "www." + world.domain, Owner: owner, Mode: sidecar.DnsCustomHostModeWeak}, status: http.StatusBadRequest},
			{name: "weak apex", add: &sidecar.DnsCustomHostAddRequest{Host: world.domain, Owner: owner, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true}, status: http.StatusBadRequest},
		}
		for _, c := range cases {
			if _, err := world.add(ctx, c.add); testDnsApiError(t, err).Status != c.status {
				t.Errorf("%s: %v, want %d", c.name, err, c.status)
			}
		}
		if rows := DnsCustomHostActiveRows(ctx); len(rows) != 0 || world.row(ctx, "www."+world.domain) != nil {
			t.Errorf("a refusal left rows %+v", rows)
		}
	})
}

// A personal network can map a verified domain. A pending row takes one DNS entry exactly once, even at capacity on a
// replay, and no published name of the plan, whose limit is full here (owner decision 1509): the plan's DNS entries
// are what holds the count of own hosts, on Free and on Team alike.
func TestDnsCustomHostPersonalLimitsAndReplay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for _, team := range []bool{false, true} {
			world := newTestDnsCustomHostWorld(t, ctx)
			testDnsSetTeam(t, map[server.Id]bool{world.networkId: team})
			world.limits.set(DnsEntriesLimitKey, 1)
			world.limits.set(sidecar.AclTlsEndpointsLimitKey, 0)
			first := &sidecar.DnsCustomHostAddRequest{Host: "first." + world.domain, Owner: "shop." + world.apex}
			second := &sidecar.DnsCustomHostAddRequest{Host: "second." + world.domain, Owner: first.Owner}
			for range 2 {
				answer, err := world.add(ctx, first)
				if err != nil || answer.CustomHost.State != sidecar.DnsCustomHostStatePending || DnsEntryCount(ctx, world.networkId) != 1 {
					t.Fatalf("pending host after add: %+v, %v", answer, err)
				}
			}
			_, err := world.add(ctx, second)
			e := testDnsApiError(t, err)
			want := sidecar.QuotaRefusal{LimitKey: DnsEntriesLimitKey, Limit: 1, Used: 1, Upgrade: true}
			if e.Status != http.StatusPaymentRequired || e.Refusal == nil || *e.Refusal != want || world.row(ctx, second.Host) != nil {
				t.Fatalf("want %+v, got %d %+v", want, e.Status, e.Refusal)
			}
			world.limits.set(DnsEntriesLimitKey, 2)
			if _, err := world.add(ctx, second); err != nil || DnsEntryCount(ctx, world.networkId) != 2 {
				t.Fatalf("second host with room for one more DNS entry: %v", err)
			}
		}
	})
}

// No address of the person's own is outside the count: a wildcard is no custom host, and neither is a host under a
// domain the network has not proved, so neither gets a row, and the map tlsedge routes by holds rows alone.
func TestDnsCustomHostWildcardAndUnprovenHostTakeNoRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		owner := "shop." + world.apex
		for _, mode := range []string{sidecar.DnsCustomHostModeStrong, sidecar.DnsCustomHostModeWeak} {
			for _, host := range []string{"*." + world.domain, "*", "a.*." + world.domain, "www.other-" + world.domain, "other.example"} {
				if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: host, Owner: owner, Mode: mode, WeakDisclosureAccepted: true}); err == nil {
					t.Errorf("%s host %s was mapped", mode, host)
				}
			}
		}
		if count := DnsEntryCount(ctx, world.networkId); count != 0 || len(DnsCustomHostActiveRows(ctx)) != 0 {
			t.Fatalf("refused hosts left %d DNS entries", count)
		}
	})
}

// A hosted network's endpoint count must not use the hourly abuse
// scan's extra live-page enumeration. An unavailable live list still
// blocks the scan itself, without changing the custom-host quota.
func TestDnsCustomHostDoesNotScanProgramPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestDnsCustomHostWorld(t, ctx)
		testDnsCommunityComputePlan(ctx, world.networkId)
		live := TlsLiveNamesSource(func(context.Context, server.Id) ([]string, error) {
			return nil, ErrTlsPublishedNamesUnavailable
		})
		old := tlsLiveNamesSource.Swap(&live)
		defer tlsLiveNamesSource.Store(old)
		now := server.NowUtc()
		if endpoints, err := dnsPublishedEndpoints(ctx, world.networkId, now); err != nil || len(endpoints) != 0 {
			t.Fatalf("endpoints of a new hosted network = %v, %v", endpoints, err)
		}
		network := &tlsPublishedNamesNetwork{networkId: world.networkId}
		if _, err := tlsPublishedNamesOfNetwork(ctx, nil, &live, network, now, true); !errors.Is(err, ErrTlsPublishedNamesUnavailable) {
			t.Fatalf("abuse scan skipped its live names = %v", err)
		}
	})
}

// A Community network serves custom hosts beside its one page: past the first days a mapping takes none of its one unit,
// whichever came first, and neither does a second one, on that page or on another.
func TestDnsCustomHostServesBesideCommunitysOneEndpoint(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestDnsCustomHostWorld(t, ctx)
		testDnsScopeSource(t, world.networkId)
		defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return -1, nil })()
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 1})()
		defer SetTlsLiveNamesSource(nil)
		for _, liveNames := range [][]string{{}, {"tls/443/shop"}} {
			SetTlsLiveNamesSource(func(context.Context, server.Id) ([]string, error) { return liveNames, nil })
			hosts := []string{}
			for i, owner := range []string{"shop.", "shop.", "wiki."} {
				host := fmt.Sprintf("host%d.%s", i, world.domain)
				if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: host, Owner: owner + world.apex}); err != nil {
					t.Fatalf("custom host %d beside %q: %v", i, liveNames, err)
				}
				hosts = append(hosts, host)
				facts, err := GetTlsListenFacts(ctx, world.networkId, server.NowUtc())
				if err != nil || facts.TlsEndpoints != 1 || len(facts.TlsEndpointHostNames) != 0 {
					t.Fatalf("listen facts with custom host %d: %+v, %v", i, facts, err)
				}
			}
			for _, host := range hosts {
				if _, err := RemoveDnsCustomHost(ctx, &DnsCustomHostRequest{Root: world.root, NetworkId: world.networkId, Remove: &sidecar.DnsCustomHostRemoveRequest{Host: host}, ActorKind: AdminEventActorSystem}); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

// A custom host takes no unit of the plan's at api's verifier either, so past the first days Community's one unit is
// there for a page beside it, the one it leads to or another. It pays for no page: with no unit neither is granted.
func TestDnsCustomHostTakesNoUnitOfAGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestDnsCustomHostWorld(t, ctx)
		testDnsScopeSource(t, world.networkId)
		defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return -1, nil })()
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 1})()
		SetTlsLiveNamesSource(func(context.Context, server.Id) ([]string, error) { return []string{}, nil })
		defer SetTlsLiveNamesSource(nil)
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "first." + world.domain, Owner: "shop." + world.apex}); err != nil {
			t.Fatal(err)
		}
		// what the verifier says of a grant that publishes host, at a tip with no other grant
		grant := func(host string) error {
			action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
				Kind: uint32(sidecar.SidecarActionPublish), Host: host, Port: 443,
				Audience: uint32(protocol.AclAudience_ACL_AUDIENCE_MEMBERS), AppMode: uint32(protocol.AclAppMode_ACL_APP_MODE_HTTP),
				RuleId: server.NewId().Bytes(), Subject: server.NewId().Bytes(),
				GrantDst: []string{"dns:" + host, "sock:tls/443/" + host}, GrantAllow: []string{"publish", "listen"},
			})
			if err != nil {
				t.Fatal(err)
			}
			body, err := proto.Marshal(&protocol.GrantActivate{GrantId: server.NewId().Bytes(), CanonicalAction: action.Bytes})
			if err != nil {
				t.Fatal(err)
			}
			signed, err := proto.Marshal(&bridge.Signed{Body: body})
			if err != nil {
				t.Fatal(err)
			}
			verdict := sidecar.ConfigVerdict{SignedType: bridge.SignedType_SIGNED_GRANT_ACTIVATE}
			return CheckGrantActivationLimits(ctx, world.networkId, &sidecar.ConfigState{}, signed, verdict, server.NowUtc().UnixMilli())
		}
		for _, host := range []string{"shop", "wiki"} {
			if err := grant(host); err != nil {
				t.Fatalf("the grant of %s beside a custom host: %v", host, err)
			}
		}
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 0})()
		for _, host := range []string{"shop", "wiki"} {
			refusal := &QuotaRefusalError{}
			if err := grant(host); !errors.As(err, &refusal) || refusal.Refusal.LimitKey != sidecar.AclTlsEndpointsLimitKey || refusal.Refusal.Used != 0 {
				t.Fatalf("the grant of %s with no unit: %v", host, err)
			}
		}
	})
}

// The cap of a network's first days counts own hosts beside its published names (§21.7), whatever its plan has: a page
// and the own host that leads to it are one, a second host is a second (owner decision 1544), and the refusal says
// until when. A replay of a mapping
// that stands reads nothing, and where the published names do not read a new one is refused, since this cap guards
// against abuse. Once no cap holds, own hosts are the plan's DNS entries alone and nothing is listed for them.
func TestDnsCustomHostInTheFirstDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestDnsCustomHostWorld(t, ctx)
		testDnsScopeSource(t, world.networkId)
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 3})()
		defer Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 20})()
		standing := int64(1)
		defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return standing, nil })()
		available := true
		SetTlsLiveNamesSource(func(ctx context.Context, networkId server.Id) ([]string, error) {
			if !available || networkId != world.networkId {
				return nil, ErrTlsPublishedNamesUnavailable
			}
			return []string{"tls/443/shop", "tls/443/wiki", "tls/443/mta-sts"}, nil
		})
		defer SetTlsLiveNamesSource(nil)

		first := &sidecar.DnsCustomHostAddRequest{Host: "first." + world.domain, Owner: "shop." + world.apex}
		second := &sidecar.DnsCustomHostAddRequest{Host: "second." + world.domain, Owner: first.Owner}
		if _, err := world.add(ctx, first); err != nil {
			t.Fatal(err)
		}
		facts, err := GetTlsListenFacts(ctx, world.networkId, server.NowUtc())
		if err != nil || facts.TlsEndpoints != 1 || !slices.Equal(facts.TlsEndpointHostNames, []string{"tls/443/shop"}) {
			t.Fatalf("listen facts under a cap of one with one own host: %+v, %v", facts, err)
		}
		// what another page reads: the first days' cap, its end, and no bigger plan. The service counts the own host's name
		if named, endTime := facts.TlsEndpointsRefusal, NetworkFirstDaysEndTime(ctx, world.networkId); named == nil || endTime == nil ||
			*named != (sidecar.QuotaRefusal{LimitKey: sidecar.AclTlsEndpointsLimitKey, Limit: 1, UntilMs: endTime.UnixMilli()}) {
			t.Fatalf("the refusal the facts name in the first days: %+v, %v", named, endTime)
		}
		_, err = world.add(ctx, second)
		e := testDnsApiError(t, err)
		if e.Refusal == nil || e.Refusal.LimitKey != sidecar.AclTlsEndpointsLimitKey || e.Refusal.Limit != 1 || e.Refusal.Used != 1 || e.Refusal.Upgrade {
			t.Fatalf("own host past the standing's cap: %+v", e)
		}
		if endTime := NetworkFirstDaysEndTime(ctx, world.networkId); endTime == nil || e.Refusal.UntilMs != endTime.UnixMilli() {
			t.Fatalf("the refusal ends at %d, the first days at %v", e.Refusal.UntilMs, endTime)
		}
		available = false
		if _, err := world.add(ctx, first); err != nil {
			t.Fatalf("replay while unavailable: %v", err)
		}
		_, err = world.add(ctx, second)
		if e := testDnsApiError(t, err); e.Status != http.StatusServiceUnavailable || world.row(ctx, second.Host) != nil {
			t.Fatalf("second host during an outage: %+v", e)
		}

		// past the first days: no name is read, and the plan's three stay whole for its pages
		standing = -1
		if _, err := world.add(ctx, second); err != nil {
			t.Fatalf("own host past the first days: %v", err)
		}
		facts, err = GetTlsListenFacts(ctx, world.networkId, server.NowUtc())
		if err != nil || facts.TlsEndpoints != 3 || len(facts.TlsEndpointHostNames) != 0 {
			t.Fatalf("listen facts past the first days with two own hosts: %+v, %v", facts, err)
		}
		// the plan's limit: the own hosts are none of it, and a bigger plan has more
		if named := facts.TlsEndpointsRefusal; named == nil || *named != (sidecar.QuotaRefusal{LimitKey: sidecar.AclTlsEndpointsLimitKey, Limit: 3, Upgrade: true}) {
			t.Fatalf("the refusal the facts name past the first days: %+v", named)
		}
	})
}

// In a network's first days a host that leads to a name the network hasn't published is a second address beside its
// page, and so is one that leads to another network's name, which is no owner at all.
func TestDnsCustomHostThatLeadsElsewhereInTheFirstDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// the world made last is the one whose limits stand
		other := newTestDnsCustomHostWorld(t, ctx)
		world := newTestDnsCustomHostWorld(t, ctx)
		testDnsScopeSource(t, world.networkId)
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 3})()
		defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) { return 1, nil })()
		SetTlsLiveNamesSource(func(ctx context.Context, networkId server.Id) ([]string, error) {
			return []string{"tls/443/shop"}, nil
		})
		defer SetTlsLiveNamesSource(nil)
		_, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "blog." + world.domain, Owner: "blog." + world.apex})
		if e := testDnsApiError(t, err); e.Refusal == nil || e.Refusal.LimitKey != sidecar.AclTlsEndpointsLimitKey || e.Refusal.Used != 1 {
			t.Fatalf("a host that leads to no published page: %+v", e)
		}
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "shop." + world.domain, Owner: "shop." + other.apex}); testDnsApiError(t, err).Status != http.StatusBadRequest {
			t.Fatalf("a host that leads to another network's page: %v", err)
		}
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "shop." + world.domain, Owner: "shop." + world.apex}); err != nil {
			t.Fatalf("the page's own host: %v", err)
		}
	})
}

// Strong mode, every apex's, commits pending and unmapped; certs' passing walk activates it, mapped with its
// chain checked; a later failure leaves it mapped with the flag cleared, an alarming event and the authority
// notice owed; a later pass sets the flag again. A failing first walk refuses the host, removing its row.
func TestDnsCustomHostStrongModeVerdicts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		owner := "shop." + world.apex
		for _, host := range []string{world.domain, "www." + world.domain} {
			answer, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: host, Owner: owner})
			if err != nil {
				t.Fatal(err)
			}
			if got := answer.CustomHost; got.State != sidecar.DnsCustomHostStatePending || got.CaaMode != sidecar.DnsCustomHostModeStrong || got.EffectiveCaaChainOk {
				t.Fatalf("%s added as %+v", host, got)
			}
			if testDnsCustomHostMapped(ctx, host) {
				t.Fatalf("pending %s is mapped", host)
			}
			// adding it again answers it as it stands
			if again, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: host, Owner: owner}); err != nil || again.CustomHost.Host != host {
				t.Fatalf("adding %s again: %+v, %v", host, again, err)
			}
		}

		apply := func(host string, pass bool) DnsCustomHostOutcome {
			outcome, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: host, Pass: pass})
			if err != nil {
				t.Fatalf("%s: %v", host, err)
			}
			return outcome
		}
		www := "www." + world.domain
		if outcome := apply(www, true); outcome != DnsCustomHostOutcomeActivated {
			t.Fatalf("a passing first walk: %s", outcome)
		}
		if row := world.row(ctx, www); row.State != sidecar.DnsCustomHostStateActive || !row.EffectiveCaaChainOk || !testDnsCustomHostMapped(ctx, www) {
			t.Fatalf("after a pass the row is %+v", row)
		}
		zone, err := GetDnsZoneView(ctx, world.root, world.networkId)
		if err != nil || len(zone.CustomHosts) != 2 {
			t.Fatalf("device zone mappings: %+v, %v", zone, err)
		}
		if zone.CustomHosts[1].Host != www || zone.CustomHosts[1].Owner != owner || zone.CustomHosts[1].State != sidecar.DnsCustomHostStateActive {
			t.Fatalf("device mapping after CAA activation: %+v", zone.CustomHosts)
		}
		if outcome := apply(www, false); outcome != DnsCustomHostOutcomeExposed {
			t.Fatalf("a failing later check: %s", outcome)
		}
		if row := world.row(ctx, www); row.State != sidecar.DnsCustomHostStateActive || row.EffectiveCaaChainOk || !testDnsCustomHostMapped(ctx, www) {
			t.Fatalf("after a later failure the row is %+v", row)
		}
		owed := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`,
				world.networkId,
				SecurityNetworkAuthorityTemplateName,
			).Scan(&owed))
		})
		if owed == 0 {
			t.Error("a later failure owed no authority notice")
		}
		if outcome := apply(www, true); outcome != DnsCustomHostOutcomeChecked {
			t.Fatalf("a passing later check: %s", outcome)
		}
		if row := world.row(ctx, www); !row.EffectiveCaaChainOk {
			t.Fatalf("after a later pass the row is %+v", row)
		}
		if outcome := apply(world.domain, false); outcome != DnsCustomHostOutcomeRefused {
			t.Fatalf("a failing first walk: %s", outcome)
		}
		if row := world.row(ctx, world.domain); row != nil {
			t.Fatalf("a refused host left %+v", row)
		}
		if _, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: world.domain, Pass: true}); !errors.Is(err, ErrDnsCustomHostUnknown) {
			t.Errorf("a verdict for a removed host: %v", err)
		}
		results := testDnsAdminEventResults(ctx, world.networkId, AdminEventActionDnsCustomHostCaa)
		want := []string{AdminEventResultOk, AdminEventResultDnsCustomHostExposed, AdminEventResultOk, AdminEventResultDnsCustomHostOperatorAlias}
		if strings.Join(results, ",") != strings.Join(want, ",") {
			t.Errorf("the verdicts' events are %v, want %v", results, want)
		}
	})
}

// Weak mode is taken with its disclosure, active and mapped at once, recorded as weak in its admin event, and
// certs judges it neither way; removal withdraws a row, and a domain's removal its hosts.
func TestDnsCustomHostWeakModeAndRemovals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		weak := "blog." + world.domain
		answer, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: weak, Owner: "shop." + world.apex, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true})
		if err != nil {
			t.Fatal(err)
		}
		if answer.CustomHost.State != sidecar.DnsCustomHostStateActive || answer.Disclosure != sidecar.DnsCustomHostWeakDisclosure || !testDnsCustomHostMapped(ctx, weak) {
			t.Fatalf("weak mode answered %+v", answer)
		}
		if results := testDnsAdminEventResults(ctx, world.networkId, AdminEventActionDnsCustomHostAdd); len(results) != 1 || results[0] != AdminEventResultDnsCustomHostWeak {
			t.Errorf("weak mode's events %v", results)
		}
		if _, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: weak, Pass: false}); !errors.Is(err, ErrDnsCustomHostUnknown) {
			t.Errorf("a verdict for a weak host: %v", err)
		}
		removed, err := RemoveDnsCustomHost(ctx, &DnsCustomHostRequest{Root: world.root, NetworkId: world.networkId, Remove: &sidecar.DnsCustomHostRemoveRequest{Host: weak}})
		if err != nil || !removed.Removed || world.row(ctx, weak) != nil || testDnsCustomHostMapped(ctx, weak) {
			t.Fatalf("removal answered %+v, %v", removed, err)
		}
		if again, err := RemoveDnsCustomHost(ctx, &DnsCustomHostRequest{Root: world.root, NetworkId: world.networkId, Remove: &sidecar.DnsCustomHostRemoveRequest{Host: weak}}); err != nil || again.Removed {
			t.Fatalf("removing again answered %+v, %v", again, err)
		}
		for _, host := range []string{"a." + world.domain, "b." + world.domain} {
			if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: host, Owner: "shop." + world.apex}); err != nil {
				t.Fatal(err)
			}
		}
		removedCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			removedCount = DnsRemoveDomainCustomHostsInTx(ctx, tx, world.networkId, world.domain)
		})
		if removedCount != 2 || world.row(ctx, "a."+world.domain) != nil {
			t.Errorf("the domain's removal took %d hosts", removedCount)
		}
	})
}

// Certs' pass leaves a withheld host withheld (QD-840): a passing verdict does not activate it and a failing one
// neither removes it, as a pending host's would, nor clears its flag, as an active host's would; neither raises
// the map, adds an event or owes the authority notice, and each answers ErrDnsCustomHostWithheld, which is
// ErrDnsCustomHostUnknown too. A withheld weak-mode host answers as any weak-mode host does. Once released, the
// strong host takes certs' verdicts as an active host again.
func TestDnsCustomHostVerdictsLeaveAWithheldHostWithheld(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		host := "www." + world.domain
		weak := "blog." + world.domain
		world.strongHost(t, ctx, host, "shop."+world.apex)
		if _, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: host, Pass: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: weak, Owner: "shop." + world.apex, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true}); err != nil {
			t.Fatal(err)
		}
		if count := world.withholdCustomHosts(t, ctx); count != 2 {
			t.Fatalf("withheld %d", count)
		}
		owedNotices := func() int {
			owed := 0
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`,
					world.networkId,
					SecurityNetworkAuthorityTemplateName,
				).Scan(&owed))
			})
			return owed
		}
		withheld := world.row(ctx, host)
		mapVersion := world.customHostMap(t, ctx).Version
		verdictEvents := len(testDnsAdminEventResults(ctx, world.networkId, AdminEventActionDnsCustomHostCaa))
		owed := owedNotices()
		for _, pass := range []bool{true, false} {
			outcome, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: host, Pass: pass})
			if !errors.Is(err, ErrDnsCustomHostWithheld) || !errors.Is(err, ErrDnsCustomHostUnknown) || outcome != "" {
				t.Fatalf("a verdict of %t on a withheld host: %s %v", pass, outcome, err)
			}
			row := world.row(ctx, host)
			if row == nil || row.State != DnsCustomHostStateWithheld || row.EffectiveCaaChainOk != withheld.EffectiveCaaChainOk || row.MapVersion != withheld.MapVersion || row.ReadyTime != nil {
				t.Fatalf("after a verdict of %t the row is %+v", pass, row)
			}
		}
		if _, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: weak, Pass: false}); !errors.Is(err, ErrDnsCustomHostUnknown) || errors.Is(err, ErrDnsCustomHostWithheld) {
			t.Errorf("a verdict on a withheld weak host: %v", err)
		}
		if row := world.row(ctx, weak); row == nil || row.State != DnsCustomHostStateWithheld {
			t.Errorf("the weak host after a verdict %+v", row)
		}
		if version := world.customHostMap(t, ctx).Version; version != mapVersion {
			t.Errorf("a verdict raised the map to %d from %d", version, mapVersion)
		}
		if events := len(testDnsAdminEventResults(ctx, world.networkId, AdminEventActionDnsCustomHostCaa)); events != verdictEvents {
			t.Errorf("verdicts added %d events", events-verdictEvents)
		}
		if after := owedNotices(); after != owed {
			t.Errorf("a verdict owed %d notices", after-owed)
		}
		// released, an active host again: a failing later check exposes it, mapped
		if count := world.releaseCustomHosts(t, ctx); count != 2 {
			t.Fatalf("released %d", count)
		}
		outcome, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: host, Pass: false})
		if err != nil || outcome != DnsCustomHostOutcomeExposed {
			t.Fatalf("a verdict after the release: %s %v", outcome, err)
		}
		if row := world.row(ctx, host); row.State != sidecar.DnsCustomHostStateActive || row.EffectiveCaaChainOk || !testDnsCustomHostMapped(ctx, host) {
			t.Fatalf("after a failing check the released row is %+v", row)
		}
	})
}

// An owner maps at most CertifiedNameMaxCount custom hosts: the 65th is refused naming the limit, and another
// owner still takes one.
func TestDnsCustomHostOwnerLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		owner := "shop." + world.apex
		limit := dnsCustomHostOwnerMaxCount()
		if limit != 64 {
			t.Fatalf("the limit is %d", limit)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for index := range limit {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_dns_custom_host (host, root, network_id, owner, state, caa_mode, create_time)
						VALUES ($1, $2, $3, $4, 'pending', 'strong', $5)
					`,
					fmt.Sprintf("h%d.%s", index, world.domain),
					world.root,
					world.networkId,
					owner,
					server.NowUtc(),
				))
			}
		})
		_, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "over." + world.domain, Owner: owner})
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusConflict || !strings.Contains(apiError.Message, "certified_name_max_count") {
			t.Errorf("the 65th host: %v", apiError)
		}
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "over." + world.domain, Owner: "other." + world.apex}); err != nil {
			t.Errorf("another owner: %v", err)
		}
	})
}

// QD-175: a domain's first verification mints its acme_token, the same at every read and shown in GET
// /network/dns as <token>.acme.<root>, and an unverified domain has none; certs' challenge route writes a
// verified token's target at the name itself in <root>'s own rows, and refuses any other token.
func TestDnsCustomDomainAcmeToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(Testing_SetDnsChallengesPerNameHour(10))
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		domains := newTestDomains()
		added, err := domains.add(&NetworkDomainArgs{Domain: "tokens.example"}, ownerSession)
		if err != nil || added.Error != nil {
			t.Fatalf("add: %v %+v", err, added)
		}
		if _, err := domains.add(&NetworkDomainArgs{Domain: "unproven.example"}, ownerSession); err != nil {
			t.Fatal(err)
		}
		readTokens := func() map[string]*string {
			tokens := map[string]*string{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT domain, acme_token FROM network_domain WHERE network_id = $1`, networkId)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var domain string
						var token *string
						server.Raise(result.Scan(&domain, &token))
						tokens[domain] = token
					}
				})
			})
			return tokens
		}
		if tokens := readTokens(); tokens["tokens.example"] != nil {
			t.Fatalf("an unverified domain has token %q", *tokens["tokens.example"])
		}
		domains.advance(time.Minute)
		domains.resolver.set("_urnetwork-challenge.tokens.example", added.Domain.TxtValue)
		if verified, err := domains.verify(&NetworkDomainArgs{Domain: "tokens.example"}, ownerSession); err != nil || verified.Error != nil {
			t.Fatalf("verify: %v %+v", err, verified)
		}
		tokens := readTokens()
		token := tokens["tokens.example"]
		if token == nil || len(*token) != 26 || *token != strings.ToLower(*token) || tokens["unproven.example"] != nil {
			t.Fatalf("the tokens after verification: %v", tokens)
		}
		// verifying again keeps it
		domains.advance(time.Minute)
		if _, err := domains.verify(&NetworkDomainArgs{Domain: "tokens.example"}, ownerSession); err != nil {
			t.Fatal(err)
		}
		if again := readTokens()["tokens.example"]; again == nil || *again != *token {
			t.Fatalf("the token moved from %s", *token)
		}

		root := testDnsRoot(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil || label == "" {
			t.Fatal(err)
		}
		networkDns, err := GetNetworkDns(ctx, root, networkId)
		if err != nil {
			t.Fatal(err)
		}
		target := *token + ".acme." + strings.TrimSuffix(root, ".")
		if len(networkDns.CustomDomains) != 1 || networkDns.CustomDomains[0].Domain != "tokens.example" || networkDns.CustomDomains[0].AcmeChallengeTarget != target {
			t.Fatalf("GET /network/dns shows %+v", networkDns.CustomDomains)
		}

		written, err := DnsPutChallenge(ctx, &DnsChallengeArgs{Root: root, Name: target, Values: []string{"delegated-digest"}})
		if err != nil {
			t.Fatal(err)
		}
		served := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: target + ".", Type: dns.TypeTXT}]
		if served.Kind != dnsservice.DnsRecordKindChallenge || len(served.Rdata) != 1 || served.Rdata[0] != `"delegated-digest"` {
			t.Fatalf("serial %d serves %+v", written.Serial, served)
		}
		for _, name := range []string{"unknowntoken.acme." + root, "a." + target} {
			if _, err := DnsPutChallenge(ctx, &DnsChallengeArgs{Root: root, Name: name, Values: []string{"x"}}); !errors.Is(err, ErrDnsChallengeName) {
				t.Errorf("a challenge at %s: %v", name, err)
			}
		}
		// the rate holds for a target as for a label
		t.Cleanup(Testing_SetDnsChallengesPerNameHour(1))
		if _, err := DnsPutChallenge(ctx, &DnsChallengeArgs{Root: root, Name: target, Values: []string{"again"}}); !errors.Is(err, ErrDnsChallengeRate) {
			t.Errorf("a second write under a cap of one: %v", err)
		}
	})
}

// DNS-M7-03's strict mode: the customer's MX host, mapped to the network's mail host, is active at once for
// mxedge and never in the TLS map, and dns writes nothing for it, since only the customer's own signed zone
// carries strict mode's claim.
func TestDnsStrictMxHostPublishesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsCustomHostWorld(t, ctx)
		before := world.serial(t, ctx)
		mxHost := "mx1." + world.domain
		answer, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: mxHost, Owner: "mx." + world.apex})
		if err != nil {
			t.Fatal(err)
		}
		if answer.CustomHost.State != sidecar.DnsCustomHostStateActive {
			t.Fatalf("a strict-mode MX host added as %+v", answer.CustomHost)
		}
		if after := world.serial(t, ctx); after != before {
			t.Errorf("a strict-mode MX host took serial %d", after)
		}
		if testDnsCustomHostMapped(ctx, mxHost) {
			t.Error("a strict-mode MX host is in the TLS map")
		}
		strict := DnsStrictMxHostRows(ctx, world.networkId)
		if len(strict) != 1 || strict[0].Host != mxHost || !strict[0].StrictMx() {
			t.Fatalf("mxedge's rows %+v", strict)
		}
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "mx2." + world.domain, Owner: "mx." + world.apex, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true}); testDnsApiError(t, err).Status != http.StatusBadRequest {
			t.Errorf("a weak strict-mode MX host: %v", err)
		}
	})
}
