package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Adds one sign-in, or one other record of an address, at createTime.
type hostedProxyTestSignIn func(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time)

func hostedProxyTestPassword(userAuth string, verified bool) hostedProxyTestSignIn {
	return func(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
		server.Raise(addUserAuthInTx(tx, &AddUserAuthArgs{
			UserId:       userId,
			UserAuth:     &userAuth,
			PasswordHash: []byte("synthetic"),
			PasswordSalt: []byte("synthetic"),
			Verified:     verified,
		}, ctx))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET create_time = $2 WHERE user_id = $1`, userId, createTime))
	}
}

func hostedProxyTestSso(authType AuthType, userAuth string) hostedProxyTestSignIn {
	return func(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
		server.Raise(addSsoAuthInTx(tx, ctx, &AddSsoAuthArgs{
			ParsedAuthJwt: AuthJwt{AuthType: authType, UserAuth: userAuth},
			AuthJwt:       "synthetic",
			AuthJwtType:   SsoAuthType(authType),
			UserId:        userId,
		}))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_sso SET create_time = $2 WHERE user_id = $1`, userId, createTime))
	}
}

// The identity on network_user alone, as an account from before the sign-in
// tables may have it.
func hostedProxyTestCreatedWith(authType AuthType, userAuth string, verified bool) hostedProxyTestSignIn {
	return func(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user SET auth_type = $2, user_auth = $3, verified = $4 WHERE user_id = $1`,
			userId, authType, userAuth, verified,
		))
	}
}

func hostedProxyTestSeedphrase(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
	server.Raise(CreateSeedphraseAuthInTx(tx, ctx, userId, "synthetic "+userId.String()))
}

func hostedProxyTestWallet(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
	server.Raise(addWalletAuthInTx(tx, &AddWalletAuthArgs{
		WalletAuth: &WalletAuthArgs{PublicKey: "synthetic" + userId.String(), Blockchain: AuthTypeSolana},
		UserId:     userId,
	}, ctx))
}

// A product-updates email entered an hour before createTime and, when confirmed,
// confirmed at createTime.
func hostedProxyTestUpdatesEmail(confirmed bool) hostedProxyTestSignIn {
	return func(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, createTime time.Time) {
		var confirmTime *time.Time
		if confirmed {
			confirmTime = &createTime
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_product_updates_email
				(consent_id, network_id, email, consent_time, consent_text_version, confirm_time)
				VALUES ($1, $2, $3, $4, 'synthetic', $5)
			`,
			server.NewId(), networkId, "updates@example.com", createTime.Add(-time.Hour), confirmTime,
		))
	}
}

// Replaces the test network's own email sign-in.
func hostedProxyTestSetSignIns(ctx context.Context, networkId server.Id, userId server.Id, createTime time.Time, signIns ...hostedProxyTestSignIn) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user SET auth_type = $2, user_auth = NULL, verified = false WHERE user_id = $1`,
			userId, AuthTypeSeedphrase,
		))
		for _, signIn := range signIns {
			signIn(ctx, tx, networkId, userId, createTime)
		}
	})
}

// Drops the proxy's cache entry, as a restart does.
func hostedProxyTestForget(proxyId server.Id) {
	proxyNetworkCacheMutex.Lock()
	defer proxyNetworkCacheMutex.Unlock()
	delete(proxyNetworkCache, proxyId)
}

// The time to read the proxy's cache entry again has come.
func hostedProxyTestReadAgainNow(proxyId server.Id) {
	proxyNetworkCacheMutex.Lock()
	defer proxyNetworkCacheMutex.Unlock()
	if owner, ok := proxyNetworkCache[proxyId]; ok && !owner.readAgainTime.IsZero() {
		owner.readAgainTime = server.NowUtc()
		proxyNetworkCache[proxyId] = owner
	}
}

// A network from before the launch keeps its hosted proxy for the 30 days when it
// had an address by then, whatever it signs in with, and needs Pro from the
// launch on when it had none. Creating, reissuing, using and reporting agree.
// Before the rule asked for an address every one of these had the 30 days.
func TestHostedProxyGraceNeedsAnAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		launchTime := now.Add(-2 * time.Hour)
		before, after := launchTime.Add(-day), launchTime.Add(time.Hour)

		for _, c := range []struct {
			name  string
			grace bool
			// when the sign-ins were added
			signInTime time.Time
			signIns    []hostedProxyTestSignIn
		}{
			{"a confirmed email", true, before, []hostedProxyTestSignIn{hostedProxyTestPassword("confirmed@example.com", true)}},
			{"a confirmed phone number", true, before, []hostedProxyTestSignIn{hostedProxyTestPassword("+14152370800", true)}},
			{"Google", true, before, []hostedProxyTestSignIn{hostedProxyTestSso(AuthTypeGoogle, "google@example.com")}},
			{"Apple", true, before, []hostedProxyTestSignIn{hostedProxyTestSso(AuthTypeApple, "apple@example.com")}},
			{"Microsoft", true, before, []hostedProxyTestSignIn{hostedProxyTestSso(AuthTypeMicrosoft, "microsoft@example.com")}},
			{"X", true, before, []hostedProxyTestSignIn{hostedProxyTestSso(AuthTypeX, "x@example.com")}},
			{"an old account with a confirmed email", true, before, []hostedProxyTestSignIn{hostedProxyTestCreatedWith(AuthTypePassword, "old@example.com", true)}},
			{"an old account with Apple", true, before, []hostedProxyTestSignIn{hostedProxyTestCreatedWith(AuthTypeApple, "oldapple@example.com", false)}},
			{"a seed phrase and a confirmed email", true, before, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestPassword("seedphrase@example.com", true)}},
			{"a seed phrase and Google", true, before, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestSso(AuthTypeGoogle, "seedphrasegoogle@example.com")}},
			{"a wallet and a confirmed email", true, before, []hostedProxyTestSignIn{hostedProxyTestWallet, hostedProxyTestPassword("wallet@example.com", true)}},
			{"a seed phrase and a confirmed product-updates email", true, before, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestUpdatesEmail(true)}},
			// entered half an hour before the launch and confirmed half an hour after it
			{"a seed phrase, and a product-updates email entered before the launch and confirmed after it", true, launchTime.Add(30 * time.Minute), []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestUpdatesEmail(true)}},

			{"a seed phrase", false, before, []hostedProxyTestSignIn{hostedProxyTestSeedphrase}},
			{"a wallet", false, before, []hostedProxyTestSignIn{hostedProxyTestWallet}},
			{"a guest", false, before, nil},
			{"an email that nobody confirmed", false, before, []hostedProxyTestSignIn{
				hostedProxyTestCreatedWith(AuthTypePassword, "unconfirmed@example.com", false),
				hostedProxyTestPassword("unconfirmed@example.com", false),
			}},
			{"a seed phrase and a product-updates email that nobody confirmed", false, before, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestUpdatesEmail(false)}},
			{"a seed phrase, and an email added after the launch", false, after, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestPassword("late@example.com", true)}},
			{"a seed phrase, and Google added after the launch", false, after, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestSso(AuthTypeGoogle, "lategoogle@example.com")}},
			{"a seed phrase, and a product-updates email entered from the launch on", false, after, []hostedProxyTestSignIn{hostedProxyTestSeedphrase, hostedProxyTestUpdatesEmail(true)}},
		} {
			networkId, userSession := testProxyLimitNetwork(ctx)
			hostedProxyTestSetNetworkCreateTime(ctx, networkId, before.Add(-day))
			hostedProxyTestSetSignIns(ctx, networkId, userSession.ByJwt.UserId, c.signInTime, c.signIns...)
			proxy := testAuthProxyClient(t, userSession)
			connect.AssertEqual(t, proxy.Error == nil, true)

			at := func(name string, launchTime time.Time, state string, endTime time.Time) {
				defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
				// a process has one launch time for its whole life
				hostedProxyTestForget(proxy.ProxyConfigResult.ProxyId)
				hostedProxyTestCheck(t, ctx, c.name+", "+name, userSession, proxy, state, endTime)
			}
			at("before the launch", now.Add(time.Hour), "", time.Time{})
			if c.grace {
				at("after the launch", launchTime, HostedProxiesGrace, launchTime.Add(30*day))
			} else {
				at("after the launch", launchTime, HostedProxiesProRequired, time.Time{})
			}
			// the launch of 30 days earlier: an address makes no difference now
			at("after day 30", now.Add(-30*day), HostedProxiesProRequired, time.Time{})
		}
	})
}

// A network without an address that gets Pro has hosted proxies as any other: the
// proxy it had works again, and is refused when Pro ends, with no 30 days left to
// fall back to.
func TestHostedProxyWithoutAnAddressFollowsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		launchTime := server.NowUtc().Truncate(time.Second).Add(-time.Hour)
		created := launchTime.Add(-time.Hour)

		networkId, userSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, created)
		hostedProxyTestSetSignIns(ctx, networkId, userSession.ByJwt.UserId, created, hostedProxyTestSeedphrase)
		proxy := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, proxy.Error == nil, true)

		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		hostedProxyTestCheck(t, ctx, "without Pro", userSession, proxy, HostedProxiesProRequired, time.Time{})
		testProxyLimitAddPro(t, ctx, networkId)
		hostedProxyTestCheck(t, ctx, "Pro bought", userSession, proxy, HostedProxiesIncluded, time.Time{})
		hostedProxyTestEndPro(t, ctx, networkId)
		hostedProxyTestCheck(t, ctx, "Pro ended", userSession, proxy, HostedProxiesProRequired, time.Time{})
	})
}

// An address that was added by the launch and confirmed after it gives the network
// its 30 days, on a proxy host without a restart. One that was added after the
// launch never does.
func TestHostedProxyAddressConfirmedAfterTheLaunch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		defer Testing_SetEnforceFeatures(false)()
		ctx := context.Background()
		launchTime := server.NowUtc().Truncate(time.Second).Add(-2 * time.Hour)
		defer Testing_SetCommunityHostedProxiesLaunchTime(time.Time{})()

		for _, c := range []struct {
			name       string
			signInTime time.Time
			state      string
			endTime    time.Time
		}{
			{"added before the launch", launchTime.Add(-time.Hour), HostedProxiesGrace, launchTime.Add(CommunityHostedProxyGrace)},
			{"added after the launch", launchTime.Add(time.Hour), HostedProxiesProRequired, time.Time{}},
		} {
			func() {
				networkId, userSession := testProxyLimitNetwork(ctx)
				userId := userSession.ByJwt.UserId
				hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-24*time.Hour))
				hostedProxyTestSetSignIns(ctx, networkId, userId, c.signInTime,
					hostedProxyTestSeedphrase, hostedProxyTestPassword(userId.String()+"@example.com", false))
				proxy := testAuthProxyClient(t, userSession)
				connect.AssertEqual(t, proxy.Error == nil, true)
				proxyId := proxy.ProxyConfigResult.ProxyId

				defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
				hostedProxyTestCheck(t, ctx, c.name+", not confirmed", userSession, proxy, HostedProxiesProRequired, time.Time{})

				// what AuthVerify writes
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET verified = true WHERE user_id = $1`, userId))
				})
				// the proxy host answers from its entry until it reads it again
				connect.AssertEqual(t, ProxyHostedAllowed(ctx, proxyId), false)
				hostedProxyTestReadAgainNow(proxyId)
				hostedProxyTestCheck(t, ctx, c.name+", confirmed", userSession, proxy, c.state, c.endTime)
			}()
		}
	})
}

// A network that cannot be read is not refused: a create, and a proxy's first
// use, raise the read's error, and nothing says that the network needs Pro.
func TestHostedProxyPlanThatCannotBeReadIsNoRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		launchTime := server.NowUtc().Add(-time.Hour)
		networkId, userSession := testProxyLimitNetwork(ctx)
		hostedProxyTestSetNetworkCreateTime(ctx, networkId, launchTime.Add(-time.Hour))
		proxy := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, proxy.Error == nil, true)
		proxyId := proxy.ProxyConfigResult.ProxyId
		hostedProxyTestForget(proxyId)
		defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()

		unreadable := server.WithoutPostgres(ctx)
		for name, ask := range map[string]func(){
			"create": func() { HostedProxyAdmission(unreadable, networkId, server.NowUtc()) },
			"read":   func() { readHostedProxyNetwork(unreadable, networkId) },
			"use":    func() { ProxyHostedAllowed(unreadable, proxyId) },
		} {
			answered := false
			err := server.HandleError(func() {
				ask()
				answered = true
			})
			if err == nil || answered {
				t.Errorf("%s: answered without a read", name)
			}
		}
		connect.AssertEqual(t, ProxyHostedAllowed(ctx, proxyId), true)
	})
}

// Pure: a proxy whose network has no 30 days is refused from memory. Its entry is
// read again only after proxyNetworkReadAgainTimeout, by one caller; while that
// read runs, and when it fails, the last answer stands. An entry that can no
// longer change is never read again.
func TestProxyNetworkWithoutAGraceIsReadAgain(t *testing.T) {
	launchTime := time.Date(2027, 1, 20, 17, 0, 0, 0, time.UTC)
	created := launchTime.Add(-24 * time.Hour)
	latest := proxyNetworkReadAgainTimeout * 3 / 2

	proxyId, networkId := server.NewId(), server.NewId()
	defer hostedProxyTestForget(proxyId)
	defer Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
	network := hostedProxyNetwork{createTime: created}
	reads := 0
	var readErr error
	whileReading := func() {}
	read := func() (proxyNetwork, bool) {
		reads += 1
		whileReading()
		server.Raise(readErr)
		return proxyNetwork{networkId: networkId, network: network}, true
	}
	check := func(now time.Time, wantGrace bool, wantReads int) {
		t.Helper()
		owner, ok := networkForProxyAt(proxyId, now, read)
		if !ok || owner.networkId != networkId || owner.network.hasGrace(launchTime) != wantGrace || reads != wantReads {
			t.Fatalf("%+v, %t after %d reads, want a grace %t after %d", owner, ok, reads, wantGrace, wantReads)
		}
	}

	now := launchTime.Add(time.Hour)
	check(now, false, 1)
	check(now.Add(proxyNetworkReadAgainTimeout-time.Nanosecond), false, 1)

	now = now.Add(latest)
	readErr = errors.New("synthetic read failure")
	whileReading = func() { check(now, false, 2) }
	check(now, false, 2)
	whileReading = func() {}
	check(now.Add(proxyNetworkRetryTimeout-time.Nanosecond), false, 2)

	readErr = nil
	now = now.Add(proxyNetworkRetryTimeout)
	check(now, false, 3)
	network.addressTime = created
	now = now.Add(latest)
	check(now, true, 4)
	check(now.Add(20*24*time.Hour), true, 4)

	for _, c := range []struct {
		name       string
		launchTime time.Time
		network    hostedProxyNetwork
		now        time.Time
	}{
		{"no launch time", time.Time{}, hostedProxyNetwork{createTime: created}, launchTime},
		{"created after the launch", launchTime, hostedProxyNetwork{createTime: launchTime.Add(time.Hour)}, launchTime.Add(2 * time.Hour)},
		{"after day 30", launchTime, hostedProxyNetwork{createTime: created}, launchTime.Add(CommunityHostedProxyGrace)},
		{"no network row", launchTime, hostedProxyNetwork{}, launchTime},
	} {
		func() {
			defer Testing_SetCommunityHostedProxiesLaunchTime(c.launchTime)()
			hostedProxyTestForget(proxyId)
			network, reads = c.network, 0
			for _, after := range []time.Duration{0, latest, 365 * 24 * time.Hour} {
				if _, ok := networkForProxyAt(proxyId, c.now.Add(after), read); !ok || reads != 1 {
					t.Errorf("%s: %d reads after %s, want 1", c.name, reads, after)
				}
			}
		}()
	}
}
