package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Pure: the rule with both times of pro.yml. From the new networks' time on, a
// network created since needs Pro or an Embed allowance, before the launch and
// in the 30 days after it. A network older than that is answered at every time as
// it is without the key.
func TestHostedProxiesOfANewNetwork(t *testing.T) {
	newNetworksTime := time.Date(2027, 1, 10, 20, 0, 0, 0, time.UTC)
	launch := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name              string
		included          bool
		networkCreateTime time.Time
		now               time.Time
		// the state with the new networks' time and without a launch time, and
		// with both
		alone string
		both  string
	}{
		{"the instant before", false, newNetworksTime, newNetworksTime.Add(-time.Nanosecond), "", ""},
		{"created then", false, newNetworksTime, newNetworksTime, HostedProxiesProRequired, HostedProxiesProRequired},
		{"created an hour later", false, newNetworksTime.Add(time.Hour), newNetworksTime.Add(time.Hour), HostedProxiesProRequired, HostedProxiesProRequired},
		{"created then, included", true, newNetworksTime, newNetworksTime, "", ""},
		{"an unknown create time", false, time.Time{}, newNetworksTime, "", ""},
		// no 30 days at the launch
		{"created between the two times, launched", false, launch.Add(-time.Second), launch, HostedProxiesProRequired, HostedProxiesProRequired},
		{"created between the two times, included, launched", true, launch.Add(-time.Second), launch, "", HostedProxiesIncluded},
		{"created after the launch", false, launch.Add(time.Hour), launch.Add(time.Hour), HostedProxiesProRequired, HostedProxiesProRequired},
	} {
		network := hostedProxyNetwork{createTime: c.networkCreateTime, addressTime: c.networkCreateTime}
		alone := hostedProxiesAt(&ProConfig{CommunityHostedProxiesNewNetworksTime: newNetworksTime}, c.included, network, c.now)
		both := hostedProxiesAt(&ProConfig{
			CommunityHostedProxiesNewNetworksTime: newNetworksTime,
			CommunityHostedProxiesLaunchTime:      launch,
		}, c.included, network, c.now)
		if alone.State != c.alone || both.State != c.both || !alone.EndTime.IsZero() || !both.EndTime.IsZero() {
			t.Errorf("%s: %+v without a launch time and %+v with one, want %q and %q", c.name, alone, both, c.alone, c.both)
		}
	}

	for _, launchTime := range []time.Time{{}, launch} {
		for _, network := range []hostedProxyNetwork{
			{},
			{createTime: newNetworksTime.Add(-time.Nanosecond)},
			{createTime: newNetworksTime.Add(-time.Nanosecond), addressTime: newNetworksTime.Add(-time.Nanosecond)},
			{createTime: newNetworksTime.AddDate(-2, 0, 0)},
			{createTime: newNetworksTime.AddDate(-2, 0, 0), addressTime: newNetworksTime.AddDate(-2, 0, 0)},
		} {
			for _, included := range []bool{false, true} {
				for _, now := range []time.Time{
					newNetworksTime.Add(-time.Hour), newNetworksTime, launch.Add(-time.Second), launch,
					launch.Add(CommunityHostedProxyGrace - time.Second), launch.Add(CommunityHostedProxyGrace), launch.AddDate(1, 0, 0),
				} {
					got := hostedProxiesAt(&ProConfig{
						CommunityHostedProxiesNewNetworksTime: newNetworksTime,
						CommunityHostedProxiesLaunchTime:      launchTime,
					}, included, network, now)
					if want := hostedProxiesPlanAt(launchTime, included, network, now); got != want {
						t.Errorf("an older network %+v at %s, launch %s: %+v, want %+v", network, now, launchTime, got, want)
					}
				}
			}
		}
	}
}

// Pure: a new networks' time after the launch adds nothing to it. A network
// created between the two needs Pro from the launch on, and an older one with an
// address has its 30 days.
func TestNewNetworksTimeAfterTheLaunchAddsNothing(t *testing.T) {
	launch := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	newNetworksTime := launch.Add(27 * time.Hour)
	old := launch.AddDate(-1, 0, 0)
	for _, network := range []hostedProxyNetwork{
		{},
		{createTime: old},
		{createTime: old, addressTime: old},
		{createTime: launch, addressTime: launch},
		{createTime: newNetworksTime, addressTime: newNetworksTime},
	} {
		for _, now := range []time.Time{launch.Add(-time.Second), launch, newNetworksTime.Add(-time.Second), newNetworksTime, launch.Add(CommunityHostedProxyGrace)} {
			if now.Before(network.createTime) {
				continue
			}
			got := hostedProxiesAt(&ProConfig{
				CommunityHostedProxiesNewNetworksTime: newNetworksTime,
				CommunityHostedProxiesLaunchTime:      launch,
			}, false, network, now)
			if want := hostedProxiesPlanAt(launch, false, network, now); got != want {
				t.Errorf("%+v at %s: %+v, want %+v", network, now, got, want)
			}
		}
	}
}

// Pure: pro.yml's new networks' time is read as the launch time is, and neither
// sets the other.
func TestParseCommunityHostedProxiesNewNetworksTime(t *testing.T) {
	newNetworksTime := time.Date(2027, 1, 10, 20, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Time{
		"":                          {},
		"2027-01-10T20:00:00Z":      newNetworksTime,
		"2027-01-10T12:00:00-08:00": newNetworksTime,
		"2027-01-10":                {},
		"now":                       {},
	} {
		y := proCommunityHostedProxiesYaml{NewNetworksTime: value}
		if got := parseCommunityHostedProxiesNewNetworksTime(y); got != want {
			t.Errorf("%q: %s, want %s", value, got, want)
		}
		connect.AssertEqual(t, parseCommunityHostedProxiesLaunchTime(y).IsZero(), true)
	}
	connect.AssertEqual(t, parseCommunityHostedProxiesNewNetworksTime(proCommunityHostedProxiesYaml{LaunchTime: "2027-01-10T20:00:00Z"}).IsZero(), true)
}

// Every gate and the plan answer agree, before a launch and with one: a new
// network without Pro is refused a hosted proxy, and its older neighbour creates,
// replaces and uses its own with nothing said of a plan or an end. Without the
// key the new network is as the older one.
func TestNewNetworksNeedProForAHostedProxyAndOlderOnesDoNot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		newNetworksTime := now.Add(-time.Hour)

		olderNetworkId, olderSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, olderNetworkId, newNetworksTime.Add(-time.Second))
		olderProxy := testAuthProxyClient(t, olderSession)
		connect.AssertEqual(t, olderProxy.Error == nil, true)
		newNetworkId, newSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, newNetworkId, newNetworksTime)
		newProxy := testAuthProxyClient(t, newSession)
		connect.AssertEqual(t, newProxy.Error == nil, true)

		check := func(name string, olderState string, olderEndTime time.Time, newState string) {
			t.Helper()
			hostedProxyTestCheck(t, ctx, name+", the older network", olderSession, olderProxy, olderState, olderEndTime)
			hostedProxyTestCheck(t, ctx, name+", the new network", newSession, newProxy, newState, time.Time{})
		}

		check("without the key", "", time.Time{}, "")
		func() {
			defer Testing_SetCommunityHostedProxiesNewNetworksTime(now.Add(time.Hour))()
			check("a time ahead", "", time.Time{}, "")
			connect.AssertEqual(t, HostedProxiesNeedProForNewNetworks(server.NowUtc()), false)
		}()

		defer Testing_SetCommunityHostedProxiesNewNetworksTime(newNetworksTime)()
		check("in force", "", time.Time{}, HostedProxiesProRequired)
		connect.AssertEqual(t, HostedProxiesNeedProForNewNetworks(server.NowUtc()), true)
		// it is not the launch, for anybody
		connect.AssertEqual(t, HostedProxiesPartOfPro(server.NowUtc()), false)
		connect.AssertEqual(t, NetworkHostedProxiesWithoutPro(ctx, olderNetworkId, server.NowUtc()), HostedProxies{})

		// a device of the new network is no hosted proxy
		connect.AssertEqual(t, testAuthDeviceClient(t, newSession).Error == nil, true)

		// Pro lifts it, a trial's too, and the proxy it had works again
		testProxyLimitAddPro(t, ctx, newNetworkId)
		hostedProxyTestCheck(t, ctx, "with Pro", newSession, newProxy, "", time.Time{})
		hostedProxyTestEndPro(t, ctx, newNetworkId)
		hostedProxyTestCheck(t, ctx, "after Pro", newSession, newProxy, HostedProxiesProRequired, time.Time{})

		// the launch gives the older network its 30 days, and the new one none
		launchTime := now.Add(-time.Minute)
		func() {
			defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
			check("launched", HostedProxiesGrace, launchTime.Add(CommunityHostedProxyGrace), HostedProxiesProRequired)
		}()

		// an Embed allowance lifts it too
		server.Raise(SetNetworkTopLevelClientLimit(ctx, newNetworkId, 100))
		Testing_ClearNetworkClientLimitCache()
		embedAllowances.Reset()
		hostedProxyTestCheck(t, ctx, "with an Embed allowance", newSession, newProxy, "", time.Time{})
	})
}
