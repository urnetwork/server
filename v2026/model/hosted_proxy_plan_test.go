package model

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Pure: the rule at each edge. A network that was created one second before the
// launch and had an address has the grace, one without an address has none, nor
// has one that got its address at the launch or was created then; the grace holds in its
// last instant and is over 30 days after the launch to the instant; Pro or an
// Embed allowance is included at any time; and nothing is said before the
// launch, or without one, whatever the network has.
func TestHostedProxiesPlanAt(t *testing.T) {
	launch := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	end := launch.Add(30 * 24 * time.Hour)
	old := launch.Add(-400 * 24 * time.Hour)
	for _, c := range []struct {
		name              string
		launchTime        time.Time
		included          bool
		networkCreateTime time.Time
		addressTime       time.Time
		now               time.Time
		state             string
		endTime           time.Time
	}{
		{"no launch time", time.Time{}, false, old, old, launch, "", time.Time{}},
		{"no launch time, included", time.Time{}, true, old, old, launch, "", time.Time{}},
		{"the instant before the launch", launch, false, old, old, launch.Add(-time.Nanosecond), "", time.Time{}},
		{"before the launch, included", launch, true, old, old, launch.Add(-time.Second), "", time.Time{}},

		{"at the launch, an old network", launch, false, old, old, launch, HostedProxiesGrace, end},
		{"at the launch, created one second before", launch, false, launch.Add(-time.Second), launch.Add(-time.Second), launch, HostedProxiesGrace, end},
		{"at the launch, created then", launch, false, launch, launch, launch, HostedProxiesProRequired, time.Time{}},
		{"at the launch, included", launch, true, launch, launch, launch, HostedProxiesIncluded, time.Time{}},

		{"in the grace, created after the launch", launch, false, launch.Add(time.Hour), launch.Add(time.Hour), launch.Add(48 * time.Hour), HostedProxiesProRequired, time.Time{}},
		{"the last second of day 30", launch, false, old, old, end.Add(-time.Second), HostedProxiesGrace, end},
		{"the last instant of day 30", launch, false, old, old, end.Add(-time.Nanosecond), HostedProxiesGrace, end},
		{"30 days after the launch", launch, false, old, old, end, HostedProxiesProRequired, time.Time{}},
		{"30 days after the launch, included", launch, true, old, old, end, HostedProxiesIncluded, time.Time{}},
		{"a year later, included", launch, true, launch.Add(time.Hour), time.Time{}, end.Add(365 * 24 * time.Hour), HostedProxiesIncluded, time.Time{}},

		{"no launch time, no address", time.Time{}, false, old, time.Time{}, launch, "", time.Time{}},
		{"the instant before the launch, no address", launch, false, old, time.Time{}, launch.Add(-time.Nanosecond), "", time.Time{}},
		{"at the launch, no address", launch, false, old, time.Time{}, launch, HostedProxiesProRequired, time.Time{}},
		{"at the launch, no address, included", launch, true, old, time.Time{}, launch, HostedProxiesIncluded, time.Time{}},
		{"an address one second before the launch", launch, false, old, launch.Add(-time.Second), launch, HostedProxiesGrace, end},
		{"an address at the launch", launch, false, old, launch, launch, HostedProxiesProRequired, time.Time{}},
		{"an address after the launch", launch, false, old, launch.Add(time.Hour), launch.Add(2 * time.Hour), HostedProxiesProRequired, time.Time{}},
		{"no address after day 30", launch, false, old, time.Time{}, end, HostedProxiesProRequired, time.Time{}},

		// a network that could not be read is not refused for it
		// while it could give a grace, and does not matter once none is left
		{"an unread network in the grace", launch, false, time.Time{}, time.Time{}, launch.Add(time.Hour), "", time.Time{}},
		{"an unread network after it", launch, false, time.Time{}, time.Time{}, end, HostedProxiesProRequired, time.Time{}},
	} {
		plan := hostedProxiesPlanAt(c.launchTime, c.included, hostedProxyNetwork{createTime: c.networkCreateTime, addressTime: c.addressTime}, c.now)
		if plan.State != c.state || !plan.EndTime.Equal(c.endTime) {
			t.Errorf("%s: %q until %s, want %q until %s", c.name, plan.State, plan.EndTime, c.state, c.endTime)
		}
		if allowed := c.state != HostedProxiesProRequired; plan.Allowed() != allowed {
			t.Errorf("%s: allowed %t, want %t", c.name, plan.Allowed(), allowed)
		}
	}
}

// Pure: the end of a grace is in UTC whatever zone the launch time is in, since
// it is written to the api as it is.
func TestHostedProxiesPlanEndTimeIsUtc(t *testing.T) {
	launch := time.Date(2027, 1, 20, 9, 0, 0, 0, time.FixedZone("synthetic", -8*60*60))
	created := launch.Add(-time.Hour)
	plan := hostedProxiesPlanAt(launch, false, hostedProxyNetwork{createTime: created, addressTime: created}, launch)
	connect.AssertEqual(t, plan.EndTime.Format(time.RFC3339), "2027-02-19T17:00:00Z")
}

// Pure: pro.yml's launch time. An absent key, and a value that is not RFC 3339,
// leave hosted proxies on every plan; a time with an offset is the same instant.
func TestParseCommunityHostedProxiesLaunchTime(t *testing.T) {
	launch := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		value string
		want  time.Time
	}{
		{"", time.Time{}},
		{"  ", time.Time{}},
		{"2027-01-20T17:00:00Z", launch},
		{" 2027-01-20T17:00:00Z ", launch},
		{"2027-01-20T09:00:00-08:00", launch},
		{"2027-01-20", time.Time{}},
		{"2027-01-20 17:00:00", time.Time{}},
		{"tomorrow", time.Time{}},
	} {
		launchTime := parseCommunityHostedProxiesLaunchTime(proCommunityHostedProxiesYaml{LaunchTime: c.value})
		if !launchTime.Equal(c.want) || launchTime.IsZero() != c.want.IsZero() {
			t.Errorf("%q: %s, want %s", c.value, launchTime, c.want)
		}
		if !launchTime.IsZero() {
			connect.AssertEqual(t, launchTime.Location(), time.UTC)
		}
	}
}

// Pure: the refusal as clients read it. client_limit_exceeded must be false.
// The published browser extensions (2026-11-19 to 2026-12-20,
// src/bridge/background.ts provisionClient) answer that flag by removing their
// install's hosted proxy on the server and asking again for its slot. A person
// who only changed the location after the 30 days would lose the proxy that Pro
// turns back on, though this rule deletes nothing. upgrade_required alone opens
// every published client's upgrade prompt.
func TestHostedProxyProRequiredRefusalNeverCostsAnExtensionItsProxy(t *testing.T) {
	refusal := hostedProxyProRequiredRefusal()
	connect.AssertEqual(t, refusal.ClientLimitExceeded, false)
	connect.AssertEqual(t, refusal.UpgradeRequired, true)

	refusalJson, err := json.Marshal(refusal)
	connect.AssertEqual(t, err, nil)
	fields := map[string]any{}
	connect.AssertEqual(t, json.Unmarshal(refusalJson, &fields), nil)
	connect.AssertEqual(t, fields, map[string]any{
		"client_limit_exceeded": false,
		"upgrade_required":      true,
		"reason":                "proxy_pro_required",
		"message":               "Hosted proxies and the browser extension come with UR Pro, together with 10 TiB a month. Get UR Pro at ur.io. Special proxy needs? Tell us about your use case: support@ur.io",
	})

	// every other refusal's json is as it was
	capJson, err := json.Marshal(proxyClientLimitRefusal(1, false))
	connect.AssertEqual(t, err, nil)
	fields = map[string]any{}
	connect.AssertEqual(t, json.Unmarshal(capJson, &fields), nil)
	_, hasReason := fields["reason"]
	connect.AssertEqual(t, hasReason, false)
}

// Pure: the Embed allowances are read once a ttl for all networks. A failed read
// keeps the last set and is tried again sooner, a set never read answers that it
// is not known, and a reset reads again at once.
func TestEmbedAllowanceSetReadsOnceATtl(t *testing.T) {
	embedNetworkId, otherNetworkId := server.NewId(), server.NewId()
	reads := 0
	var readErr error
	networkIds := map[server.Id]bool{embedNetworkId: true}
	read := func() map[server.Id]bool {
		reads += 1
		server.Raise(readErr)
		return networkIds
	}
	set := &embedAllowanceSet{}
	now := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	check := func(networkId server.Id, wantContains bool, wantOk bool, wantReads int) {
		t.Helper()
		contains, ok := set.contains(networkId, now, read)
		if contains != wantContains || ok != wantOk || reads != wantReads {
			t.Fatalf("contains %t, ok %t after %d reads, want %t, %t after %d", contains, ok, reads, wantContains, wantOk, wantReads)
		}
	}

	readErr = errors.New("synthetic read failure")
	check(embedNetworkId, false, false, 1)
	check(embedNetworkId, false, false, 1)

	readErr = nil
	now = now.Add(embedAllowanceSetRetryTimeout)
	check(embedNetworkId, true, true, 2)
	check(otherNetworkId, false, true, 2)
	now = now.Add(embedAllowanceSetTtl - time.Nanosecond)
	check(otherNetworkId, false, true, 2)

	// the last read stands while the next ones fail
	now = now.Add(time.Nanosecond)
	readErr = errors.New("synthetic read failure")
	check(embedNetworkId, true, true, 3)
	check(otherNetworkId, false, true, 3)

	readErr = nil
	networkIds = map[server.Id]bool{otherNetworkId: true}
	set.Reset()
	check(embedNetworkId, false, true, 4)
	check(otherNetworkId, true, true, 4)
}

// Pure: a caller that finds a read under way goes on with the set there is, and
// a read that a reset overtook is not kept.
func TestEmbedAllowanceSetDoesNotWaitForAnotherCallersRead(t *testing.T) {
	networkId := server.NewId()
	set := &embedAllowanceSet{}
	now := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	nested := func() map[server.Id]bool {
		t.Error("a second read started while one was under way")
		return nil
	}
	contains, ok := set.contains(networkId, now, func() map[server.Id]bool {
		contains, ok := set.contains(networkId, now, nested)
		connect.AssertEqual(t, contains, false)
		connect.AssertEqual(t, ok, false)
		return map[server.Id]bool{networkId: true}
	})
	connect.AssertEqual(t, contains, true)
	connect.AssertEqual(t, ok, true)

	now = now.Add(embedAllowanceSetTtl)
	contains, ok = set.contains(networkId, now, func() map[server.Id]bool {
		set.Reset()
		return map[server.Id]bool{networkId: true}
	})
	connect.AssertEqual(t, contains, false)
	connect.AssertEqual(t, ok, false)
	contains, _ = set.contains(networkId, now, func() map[server.Id]bool {
		return map[server.Id]bool{networkId: true}
	})
	connect.AssertEqual(t, contains, true)
}

// Before the launch the use gate reads nothing: no context is given, so any read
// would fail. It is allowed with no launch time and with one still ahead.
func TestProxyHostedAllowedReadsNothingBeforeTheLaunch(t *testing.T) {
	defer Testing_SetEnforceFeatures(false)()
	for _, launchTime := range []time.Time{{}, server.NowUtc().Add(time.Hour)} {
		func() {
			defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
			connect.AssertEqual(t, ProxyHostedAllowed(nil, server.NewId()), true)
			connect.AssertEqual(t, ProxyFeatureAllowed(nil, server.NewId(), FeatureHttpsProxy), true)
			connect.AssertEqual(t, NetworkHostedProxies(nil, server.NewId(), server.NowUtc()), HostedProxies{})
		}()
	}
}

// Every warm connection of a network without Pro is decided from memory: the
// proxy's cache entry has the network's create time, and Postgres is refused to
// this context.
func TestProxyHostedAllowedReadsNoPostgresOnceWarm(t *testing.T) {
	now := server.NowUtc()
	launchTime := now.Add(-time.Hour)
	defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
	defer Testing_SetEnforceFeatures(false)()
	embedAllowances.Reset()
	defer embedAllowances.Reset()
	embedNetworkId := server.NewId()
	embedAllowances.contains(embedNetworkId, now, func() map[server.Id]bool {
		return map[server.Id]bool{embedNetworkId: true}
	})
	ctx := server.WithoutPostgres(t.Context())
	for _, c := range []struct {
		name              string
		networkId         server.Id
		networkCreateTime time.Time
		address           bool
		pro               bool
		allowed           bool
	}{
		{"created before the launch", server.NewId(), launchTime.Add(-time.Second), true, false, true},
		{"created before the launch, no address", server.NewId(), launchTime.Add(-time.Second), false, false, false},
		{"created before the launch, no address, Pro", server.NewId(), launchTime.Add(-time.Second), false, true, true},
		{"created before the launch, no address, an Embed allowance", embedNetworkId, launchTime.Add(-time.Second), false, false, true},
		{"created at the launch", server.NewId(), launchTime, true, false, false},
		{"created at the launch, Pro", server.NewId(), launchTime, true, true, true},
		{"created at the launch, an Embed allowance", embedNetworkId, launchTime, true, false, true},
	} {
		proxyId := server.NewId()
		network := hostedProxyNetwork{createTime: c.networkCreateTime}
		if c.address {
			network.addressTime = c.networkCreateTime
		}
		testingSetProxyNetwork(t, proxyId, proxyNetwork{networkId: c.networkId, network: network})
		setProNetworkLocal(c.networkId, proEntitlement{pro: c.pro, version: 2})
		if allowed := ProxyHostedAllowed(ctx, proxyId); allowed != c.allowed {
			t.Errorf("%s: allowed %t, want %t", c.name, allowed, c.allowed)
		}
		if allowed := ProxyFeatureAllowed(ctx, proxyId, FeatureHttpsProxy); allowed != c.allowed {
			t.Errorf("%s: https allowed %t, want %t", c.name, allowed, c.allowed)
		}
	}
	connect.AssertEqual(t, server.PacketPostgresAttempts(ctx), uint64(0))
}

// Seeds the network behind a proxy as a first lookup would have.
func testingSetProxyNetwork(t testing.TB, proxyId server.Id, owner proxyNetwork) {
	t.Helper()
	proxyNetworkCacheMutex.Lock()
	proxyNetworkCache[proxyId] = owner
	proxyNetworkCacheMutex.Unlock()
	t.Cleanup(func() {
		proxyNetworkCacheMutex.Lock()
		delete(proxyNetworkCache, proxyId)
		proxyNetworkCacheMutex.Unlock()
	})
}
