package model

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Moves the network to createTime, with the confirmed email it was created with:
// a sign-up writes both at once, and the address counts from its own time.
func hostedProxyTestSetNetworkCreateTime(ctx context.Context, networkId server.Id, createTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network SET create_time = $2 WHERE network_id = $1`,
			networkId,
			createTime,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_user_auth_password
				SET create_time = $2
				WHERE user_id = (SELECT admin_user_id FROM network WHERE network_id = $1)
			`,
			networkId,
			createTime,
		))
	})
}

// Ends the network's Pro, as the end of a trial or a paid period does.
func hostedProxyTestEndPro(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1 AND pro = true`,
			networkId,
			server.NowUtc().Add(-time.Second),
		))
	})
	connect.AssertEqual(t, UpdateProNetwork(ctx, networkId), false)
}

// What a network with one hosted proxy meets at each gate and reads in its
// plan. allowed is the create, the reissue and the use alike. The proxies list
// has the proxy in every state: a published browser extension whose proxy
// stopped answering makes a new one only when the list no longer has its proxy.
func hostedProxyTestCheck(t testing.TB, ctx context.Context, name string, userSession *session.ClientSession, proxy *AuthNetworkClientResult, state string, endTime time.Time) {
	t.Helper()
	allowed := state != HostedProxiesProRequired
	proxyId := proxy.ProxyConfigResult.ProxyId

	listed, err := GetNetworkProxies(userSession)
	connect.AssertEqual(t, err, nil)
	if listed.Plan == nil || listed.Plan.HostedProxies != state {
		t.Fatalf("%s: plan %+v, want hosted proxies %q", name, listed.Plan, state)
	}
	if endTime.IsZero() {
		connect.AssertEqual(t, listed.Plan.HostedProxiesEndTime == nil, true)
	} else if listed.Plan.HostedProxiesEndTime == nil || !listed.Plan.HostedProxiesEndTime.Equal(endTime) {
		t.Fatalf("%s: hosted proxies end %v, want %s", name, listed.Plan.HostedProxiesEndTime, endTime)
	}
	found := false
	for _, client := range listed.Clients {
		found = found || client.ClientId == *proxy.ClientId
	}
	if !found {
		t.Fatalf("%s: the list lost the network's proxy", name)
	}
	connect.AssertEqual(t, IsClientRemoved(ctx, *proxy.ClientId), false)

	if used := ProxyFeatureAllowed(ctx, proxyId, FeatureHttpsProxy); used != allowed {
		t.Fatalf("%s: https allowed %t, want %t", name, used, allowed)
	}
	if used := ProxyHostedAllowed(ctx, proxyId); used != allowed {
		t.Fatalf("%s: proxy allowed %t, want %t", name, used, allowed)
	}

	created := testAuthProxyClient(t, userSession)
	reissued, err := AuthNetworkClient(&AuthNetworkClientArgs{
		ClientId:    proxy.ClientId,
		Description: "proxy",
		DeviceSpec:  "proxy",
	}, userSession)
	connect.AssertEqual(t, err, nil)
	for gate, result := range map[string]*AuthNetworkClientResult{"create": created, "reissue": reissued} {
		if allowed {
			if result.Error != nil || result.ByClientJwt == nil {
				t.Fatalf("%s: %s refused: %+v", name, gate, result.Error)
			}
			continue
		}
		if result.Error == nil || result.ByClientJwt != nil || result.ClientId != nil {
			t.Fatalf("%s: %s allowed", name, gate)
		}
		connect.AssertEqual(t, *result.Error, *hostedProxyProRequiredRefusal())
	}
	if created.ClientId != nil {
		// the next check starts from the one proxy again
		removed, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: *created.ClientId}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removed.Error == nil, true)
	}
}

// A pro.yml without a launch time, as it is until the owner names one, changes
// nothing: networks old and new, with Pro, with an Embed allowance and with
// neither, create, replace and use hosted proxies as before the rule, under the
// same caps and the same features, the answers have no field of it, and no
// refusal is counted, the cap's neither.
func TestHostedProxiesAreAsBeforeWithoutALaunchTime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx := context.Background()
		c := Pro()
		free, pro := c.Free, c.Pro
		c.Free.HttpsProxy, c.Free.SocksProxy, c.Free.WireguardProxy = true, false, false
		c.Pro.HttpsProxy, c.Pro.SocksProxy, c.Pro.WireguardProxy = true, true, true
		defer func() { c.Free, c.Pro = free, pro }()

		var parsed proConfigYaml
		if err := yaml.Unmarshal([]byte("enforce_features: true\n"), &parsed); err != nil {
			t.Fatal(err)
		}
		launchTime := parseCommunityHostedProxiesLaunchTime(parsed.CommunityHostedProxies)
		connect.AssertEqual(t, launchTime.IsZero(), true)
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		refusals := hostedProxyTestRefusals()
		defer func() {
			hostedProxyTestRequireRefusals(t, "without a launch time", refusals, nil)
		}()

		fields := func(value any) []string {
			t.Helper()
			valueJson, err := json.Marshal(value)
			connect.AssertEqual(t, err, nil)
			byName := map[string]json.RawMessage{}
			connect.AssertEqual(t, json.Unmarshal(valueJson, &byName), nil)
			return slices.Sorted(maps.Keys(byName))
		}

		for _, enforceFeatures := range []bool{false, true} {
			for _, network := range []struct {
				name string
				// how long ago the network was created
				age      time.Duration
				embed    bool
				pro      bool
				maxCount int
			}{
				{"a new free network", 0, false, false, 1},
				{"an old free network", 1000 * 24 * time.Hour, false, false, 1},
				{"an Embed allowance", 1000 * 24 * time.Hour, true, false, 3},
				{"Pro", 0, false, true, 2},
			} {
				func() {
					name := fmt.Sprintf("%s, features enforced %t", network.name, enforceFeatures)
					defer Testing_SetEnforceFeatures(enforceFeatures)()
					networkId, userSession := testProxyLimitNetwork(ctx)
					hostedProxyTestSetNetworkCreateTime(ctx, networkId, server.NowUtc().Add(-network.age))
					if network.embed {
						server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 3))
					}
					if network.pro {
						testProxyLimitAddPro(t, ctx, networkId)
						connect.AssertEqual(t, UpdateProNetwork(ctx, networkId), true)
					}

					restoreLimits := Testing_SetProxyClientLimits(1, 2)
					var proxy *AuthNetworkClientResult
					for range network.maxCount {
						proxy = testAuthProxyClient(t, userSession)
						if proxy.Error != nil {
							t.Fatalf("%s: a proxy under the cap was refused: %+v", name, proxy.Error)
						}
						connect.AssertEqual(t, fields(proxy), []string{"by_client_jwt", "client_id", "proxy_config_result"})
					}
					// the cap refuses, as before, and not the plan
					over := testAuthProxyClient(t, userSession)
					restoreLimits()
					if over.Error == nil || !over.Error.ClientLimitExceeded {
						t.Fatalf("%s: a proxy over the cap: %+v", name, over)
					}
					connect.AssertEqual(t, slices.Contains(fields(over.Error), "reason"), false)

					func() {
						defer Testing_LiftProxyClientLimits()()
						if network.embed {
							// an allowance's own limit is not lifted with the plans'
							server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 100))
						}
						hostedProxyTestCheck(t, ctx, name, userSession, proxy, "", time.Time{})
					}()
					listed, err := GetNetworkProxies(userSession)
					connect.AssertEqual(t, err, nil)
					connect.AssertEqual(t, fields(listed.Plan), []string{"pro", "pro_features_enforced"})

					// SOCKS and WireGuard stay Pro's, also with an Embed allowance
					for _, feature := range []string{FeatureSocksProxy, FeatureWireguardProxy} {
						want := network.pro || !enforceFeatures
						connect.AssertEqual(t, ProxyFeatureAllowed(ctx, proxy.ProxyConfigResult.ProxyId, feature), want)
						connect.AssertEqual(t, NetworkFeatureAllowed(ctx, networkId, feature), want)
					}
					connect.AssertEqual(t, NetworkHostedProxiesWithoutPro(ctx, networkId, server.NowUtc()), HostedProxies{})
				}()
			}
		}
	})
}

// Both gates and the plan answer agree for a network without Pro at each edge of
// the launch. Before the rule every one of these created and used proxies.
func TestHostedProxiesNeedProOnceLaunched(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour

		for _, c := range []struct {
			name       string
			launchTime time.Time
			// how long before the launch the network was created
			createdBefore time.Duration
			state         string
		}{
			{"launch absent", time.Time{}, 0, ""},
			{"launch ahead", now.Add(time.Hour), time.Second, ""},
			{"created one second before the launch", now.Add(-time.Hour), time.Second, HostedProxiesGrace},
			{"created at the launch", now.Add(-time.Hour), 0, HostedProxiesProRequired},
			{"created after the launch", now.Add(-day), -time.Hour, HostedProxiesProRequired},
			{"the end of day 30", now.Add(-30*day + 10*time.Minute), 100 * day, HostedProxiesGrace},
			{"after day 30", now.Add(-30 * day), 100 * day, HostedProxiesProRequired},
		} {
			func() {
				networkId, userSession := testProxyLimitNetwork(ctx)
				proxy := testAuthProxyClient(t, userSession)
				connect.AssertEqual(t, proxy.Error == nil, true)
				if !c.launchTime.IsZero() {
					hostedProxyTestSetNetworkCreateTime(ctx, networkId, c.launchTime.Add(-c.createdBefore))
				}
				defer Testing_SetCommunityHostedProxiesLaunchTime(c.launchTime)()
				endTime := time.Time{}
				if c.state == HostedProxiesGrace {
					endTime = c.launchTime.Add(30 * day)
				}
				hostedProxyTestCheck(t, ctx, c.name, userSession, proxy, c.state, endTime)
			}()
		}
	})
}

// A trial counts as Pro. One that ends during the 30 days leaves the network
// its grace, and Pro that lapses after them leaves it none. The refused proxy is
// kept, and the same one works again once the network has Pro.
func TestHostedProxiesFollowProAsItEndsAndReturns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		launchTime := now.Add(-10 * day)

		networkId, userSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-day))
		proxy := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, proxy.Error == nil, true)

		testProxyLimitAddPro(t, ctx, networkId)
		restore := Testing_SetCommunityHostedProxiesLaunchTime(launchTime)
		hostedProxyTestCheck(t, ctx, "in a trial", userSession, proxy, HostedProxiesIncluded, time.Time{})
		// what the mail at the trial's end says
		withoutPro := NetworkHostedProxiesWithoutPro(ctx, networkId, now)
		connect.AssertEqual(t, withoutPro.State, HostedProxiesGrace)
		connect.AssertEqual(t, withoutPro.EndTime.Equal(launchTime.Add(30*day)), true)
		hostedProxyTestEndPro(t, ctx, networkId)
		hostedProxyTestCheck(t, ctx, "a trial over in the grace", userSession, proxy, HostedProxiesGrace, launchTime.Add(30*day))
		restore()

		// the same network 40 days after the launch
		launchTime = now.Add(-40 * day)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-day))
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		hostedProxyTestCheck(t, ctx, "after the grace", userSession, proxy, HostedProxiesProRequired, time.Time{})
		testProxyLimitAddPro(t, ctx, networkId)
		hostedProxyTestCheck(t, ctx, "Pro bought", userSession, proxy, HostedProxiesIncluded, time.Time{})
		hostedProxyTestEndPro(t, ctx, networkId)
		hostedProxyTestCheck(t, ctx, "Pro lapsed", userSession, proxy, HostedProxiesProRequired, time.Time{})
	})
}

// An Embed allowance exempts a network at both gates whatever its create time
// and however long after the launch, without Pro. Its hosted proxy cap is then
// the allowance, not the free plan's 1: with an allowance of 3 it holds three,
// and its fourth is refused by the cap, not for want of Pro. Once ops clears the
// allowance the network needs Pro.
func TestHostedProxiesOfANetworkWithAnEmbedAllowance(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientLimits(1, 20)()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour

		for _, launchTime := range []time.Time{now.Add(-day), now.Add(-90 * day)} {
			func() {
				defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
				// created after the launch: no grace of its own
				networkId, userSession := testProxyLimitNetwork(ctx)
				hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(time.Hour))
				refused := testAuthProxyClient(t, userSession)
				connect.AssertEqual(t, refused.Error != nil && refused.Error.Reason == ReasonProxyProRequired, true)

				server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 3))
				connect.AssertEqual(t, IsProFresh(ctx, &networkId), false)
				proxy := testAuthProxyClient(t, userSession)
				connect.AssertEqual(t, proxy.Error == nil, true)
				hostedProxyTestCheck(t, ctx, "an Embed allowance", userSession, proxy, HostedProxiesIncluded, time.Time{})
				for range 2 {
					connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
				}
				connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 3)
				fourth := testAuthProxyClient(t, userSession)
				connect.AssertEqual(t, fourth.Error != nil && fourth.Error.ClientLimitExceeded, true)
				connect.AssertEqual(t, fourth.Error.Reason, "")

				ClearNetworkTopLevelClientLimit(ctx, networkId)
				hostedProxyTestCheck(t, ctx, "the allowance cleared", userSession, proxy, HostedProxiesProRequired, time.Time{})
			}()
		}
	})
}

// In the 30 days a free network keeps the free plan's one hosted proxy: a second
// is refused by the cap as before, and once it removes the one it has it creates
// another, as the browser extension does when the location changes.
func TestHostedProxyIsReplacedInTheGraceUnderTheFreeCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientLimits(1, 20)()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx := context.Background()
		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()

		networkId, userSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-time.Second))
		first := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, first.Error == nil, true)
		second := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, second.Error != nil, true)
		connect.AssertEqual(t, *second.Error, *proxyClientLimitRefusal(1, false))

		removed, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: *first.ClientId}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removed.Error == nil, true)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
	})
}

// A refused create writes nothing and does not count toward the create rate, and
// it is refused for the plan before its proxy config is looked at. A refused
// reissue changes nothing of the proxy's client. The network's other clients are
// created and reissued as before, and an unknown client is still one that does
// not exist. Each refusal is counted once by what was asked for, and nothing
// that went ahead is.
func TestHostedProxyRefusalWritesNothingAndLeavesOtherClientsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		// the create rate stays on
		defer Testing_SetProxyClientLimits(0, 0)()
		ctx := context.Background()
		networkId, userSession := testProxyLimitNetwork(ctx)
		proxy := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, proxy.Error == nil, true)
		deviceId := testAuthDeviceClient(t, userSession).ClientId

		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime)
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		// a minute no create was counted in
		createNow := time.Unix(1_762_320_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return createNow })()
		clientCount, deviceCount, proxyCount := authClientTestNetworkCounts(ctx, networkId)
		description, authTime, _ := authClientTestClientState(ctx, *proxy.ClientId)
		refusals := hostedProxyTestRefusals()

		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error.Reason, ReasonProxyProRequired)
		derived := testAuthDerivedClient(t, userSession, *deviceId, true)
		connect.AssertEqual(t, derived.Error != nil && derived.Error.Reason == ReasonProxyProRequired, true)
		noLocation, err := AuthNetworkClient(&AuthNetworkClientArgs{ProxyConfig: &ProxyConfig{}}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, noLocation.Error != nil && noLocation.Error.Reason == ReasonProxyProRequired, true)
		reissued, err := AuthNetworkClient(&AuthNetworkClientArgs{
			ClientId:    proxy.ClientId,
			Description: "changed",
			DeviceSpec:  "changed",
		}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reissued.Error != nil && reissued.Error.Reason == ReasonProxyProRequired, true)

		nextClientCount, nextDeviceCount, nextProxyCount := authClientTestNetworkCounts(ctx, networkId)
		connect.AssertEqual(t, []int{nextClientCount, nextDeviceCount, nextProxyCount}, []int{clientCount, deviceCount, proxyCount})
		nextDescription, nextAuthTime, found := authClientTestClientState(ctx, *proxy.ClientId)
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, nextDescription, description)
		connect.AssertEqual(t, nextAuthTime.Equal(authTime), true)
		countedCreates := func() (counted int64) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				counted, err = r.Exists(ctx, proxyClientCreateKey(networkId, proxyClientCreateBlock(createNow))).Result()
				server.Raise(err)
			})
			return
		}
		connect.AssertEqual(t, countedCreates(), int64(0))

		device, err := AuthNetworkClient(&AuthNetworkClientArgs{ClientId: deviceId, DeviceSpec: "device"}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, device.Error == nil && device.ByClientJwt != nil, true)
		connect.AssertEqual(t, testAuthDeviceClient(t, userSession).Error == nil, true)
		unknownId := server.NewId()
		unknown, err := AuthNetworkClient(&AuthNetworkClientArgs{ClientId: &unknownId}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, unknown.Error != nil && unknown.Error.Message == "Client does not exist.", true)

		// with Pro the create goes ahead and is counted
		testProxyLimitAddPro(t, ctx, networkId)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		connect.AssertEqual(t, countedCreates(), int64(1))
		hostedProxyTestRequireRefusals(t, "the refused requests", refusals, map[string]float64{
			HostedProxyRefusedCreate:  3,
			HostedProxyRefusedReissue: 1,
		})
	})
}

// A network that just bought Pro creates at once, though this process still
// holds its old plan: Pro is read again before a refusal.
func TestHostedProxyCreateReadsProAgainBeforeItRefuses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		ctx := context.Background()
		networkId, userSession := testProxyLimitNetwork(ctx)
		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime)
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error.Reason, ReasonProxyProRequired)

		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(AddProTransferBalanceInTx(tx, ctx, networkId, ByteCount(1024*1024), now.Add(-time.Hour), now.Add(time.Hour)))
		})
		setProNetworkLocal(networkId, proEntitlement{pro: false, version: now.Add(time.Hour).UnixMicro()})
		connect.AssertEqual(t, IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
	})
}

// With the plan's features enforced the rule adds to them: in the 30 days HTTPS
// works and SOCKS stays Pro only, and after them neither does.
func TestHostedProxyFeaturesInTheGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		ctx := context.Background()
		c := Pro()
		free, pro := c.Free, c.Pro
		c.Free.HttpsProxy, c.Free.SocksProxy = true, false
		c.Pro.HttpsProxy, c.Pro.SocksProxy = true, true
		defer func() {
			c.Free.HttpsProxy, c.Free.SocksProxy = free.HttpsProxy, free.SocksProxy
			c.Pro.HttpsProxy, c.Pro.SocksProxy = pro.HttpsProxy, pro.SocksProxy
		}()
		defer Testing_SetEnforceFeatures(true)()

		networkId, userSession := testProxyLimitNetwork(ctx)
		proxyId := testAuthProxyClient(t, userSession).ProxyConfigResult.ProxyId
		now := server.NowUtc()
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, now.Add(-100*24*time.Hour))
		for _, step := range []struct {
			launchTime time.Time
			https      bool
		}{
			{time.Time{}, true},
			{now.Add(-24 * time.Hour), true},
			{now.Add(-31 * 24 * time.Hour), false},
		} {
			func() {
				defer Testing_SetCommunityHostedProxiesLaunchTime(step.launchTime)()
				connect.AssertEqual(t, ProxyFeatureAllowed(ctx, proxyId, FeatureHttpsProxy), step.https)
				connect.AssertEqual(t, ProxyFeatureAllowed(ctx, proxyId, FeatureSocksProxy), false)
			}()
		}
	})
}

// A new hosted proxy's answer names the end of the 30 days while they run, in
// the fields of GET /network/proxies, so a program that creates proxies and never
// lists them learns of it. It is absent before the launch, for a network with
// Pro or an Embed allowance, and beside any client that is no hosted proxy. The
// answer had no such field: such a program first learned of it from a refusal.
func TestHostedProxyCreateSaysWhenTheGraceEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		networkId, userSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-time.Second))

		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Plan == nil, true)

		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		created := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, created.Error == nil, true)
		if created.Plan == nil {
			t.Fatal("a proxy created in the grace does not say when it ends")
		}
		connect.AssertEqual(t, created.Plan.HostedProxies, HostedProxiesGrace)
		connect.AssertEqual(t, created.Plan.HostedProxiesEndTime.Equal(launchTime.Add(30*24*time.Hour)), true)
		answer, err := json.Marshal(created)
		connect.AssertEqual(t, err, nil)
		says := `"plan":{"hosted_proxies":"grace","hosted_proxies_end_time":"` + launchTime.Add(30*24*time.Hour).UTC().Format(time.RFC3339) + `"}`
		if !strings.Contains(string(answer), says) {
			t.Fatalf("the answer lacks %s: %s", says, answer)
		}
		connect.AssertEqual(t, testAuthDeviceClient(t, userSession).Plan == nil, true)

		server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 100))
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Plan == nil, true)
		ClearNetworkTopLevelClientLimit(ctx, networkId)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Plan != nil, true)
		testProxyLimitAddPro(t, ctx, networkId)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Plan == nil, true)
	})
}

// From the launch on, an Embed allowance has Pro's rate of proxy creates, and the
// refusal past it offers no upgrade. Until then it has the free plan's rate, as
// before, and a network without an allowance keeps that.
func TestEmbedAllowanceHasProsProxyCreateRateOnceLaunched(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientLimits(0, 0)()
		defer Testing_SetProxyClientCreatesPerMinute(1, 3)()
		ctx := context.Background()
		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		createNow := time.Unix(1_762_320_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return createNow })()

		// what the network creates in one minute, and the refusal that ends it
		createsInAMinute := func(userSession *session.ClientSession) (int, *AuthNetworkClientError) {
			t.Helper()
			createNow = createNow.Add(time.Minute)
			for count := range 10 {
				if created := testAuthProxyClient(t, userSession); created.Error != nil {
					return count, created.Error
				}
			}
			t.Fatal("no create was refused")
			return 0, nil
		}
		for _, c := range []struct {
			name       string
			launchTime time.Time
			embed      bool
			creates    int
			pro        bool
		}{
			{"an allowance before the launch", time.Time{}, true, 1, false},
			{"an allowance after the launch", launchTime, true, 3, true},
			{"no allowance after the launch", launchTime, false, 1, false},
		} {
			func() {
				networkId, userSession := testProxyLimitNetwork(ctx)
				hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-time.Hour))
				if c.embed {
					server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 1000))
				}
				defer Testing_SetCommunityHostedProxiesLaunchTime(c.launchTime)()
				creates, refusal := createsInAMinute(userSession)
				if creates != c.creates {
					t.Fatalf("%s: %d creates in a minute, want %d", c.name, creates, c.creates)
				}
				connect.AssertEqual(t, refusal.ClientLimitExceeded, true)
				connect.AssertEqual(t, refusal.Reason, "")
				connect.AssertEqual(t, refusal.UpgradeRequired, !c.pro)
				connect.AssertEqual(t, refusal.Message, proxyClientCreateRateMessage(c.creates, c.pro))
			}()
		}
	})
}

// With the plan's features enforced, an Embed allowance has SOCKS and WireGuard
// from the launch on, at issuance and at the proxy, and the proxies list does not
// call one it used Pro's. OpenVPN stays Pro's. Before the launch, and without an
// allowance, all three are.
func TestEmbedAllowanceHasSocksAndWireguardOnceLaunched(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		c := Pro()
		free, pro := c.Free, c.Pro
		c.Free.HttpsProxy, c.Free.SocksProxy, c.Free.WireguardProxy, c.Free.OpenVpnProxy = true, false, false, false
		c.Pro.HttpsProxy, c.Pro.SocksProxy, c.Pro.WireguardProxy, c.Pro.OpenVpnProxy = true, true, true, true
		defer func() { c.Free, c.Pro = free, pro }()
		defer Testing_SetEnforceFeatures(true)()

		launchTime := server.NowUtc().Truncate(time.Second).Add(-24 * time.Hour)
		for _, step := range []struct {
			name       string
			launchTime time.Time
			embed      bool
			included   bool
		}{
			{"an allowance before the launch", time.Time{}, true, false},
			{"an allowance after the launch", launchTime, true, true},
			{"no allowance after the launch", launchTime, false, false},
		} {
			func() {
				networkId, userSession := testProxyLimitNetwork(ctx)
				hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-time.Hour))
				if step.embed {
					server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, 100))
				}
				defer Testing_SetCommunityHostedProxiesLaunchTime(step.launchTime)()
				proxyId := testAuthProxyClient(t, userSession).ProxyConfigResult.ProxyId
				for feature, included := range map[string]bool{
					FeatureHttpsProxy:     true,
					FeatureSocksProxy:     step.included,
					FeatureWireguardProxy: step.included,
					FeatureOpenVpnProxy:   false,
				} {
					if issued := NetworkFeatureAllowed(ctx, networkId, feature); issued != included {
						t.Errorf("%s: %s issued %t, want %t", step.name, feature, issued, included)
					}
					if used := ProxyFeatureAllowed(ctx, proxyId, feature); used != included {
						t.Errorf("%s: %s used %t, want %t", step.name, feature, used, included)
					}
				}

				uses := NewProxyFeatureUses(ctx, DefaultProxyFeatureUseSettings())
				defer uses.Close()
				uses.Note(proxyId, FeatureSocksProxy, server.NowUtc())
				uses.Flush(ctx)
				listed, err := GetNetworkProxies(userSession)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, len(listed.Clients), 1)
				connect.AssertEqual(t, len(listed.Clients[0].ProFeatures) == 0, step.included)
			}()
		}
	})
}
