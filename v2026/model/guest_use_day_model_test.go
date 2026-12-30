package model

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Only a guest account with a running App Store or Google Play plan and no sign-in has
// a day of last use, and it loses it with any of the three. A later run leaves the day
// of an account that has one alone, unless a device is connected at that moment.
func TestKeepGuestUseDays(t *testing.T) {
	t.Cleanup(session.Testing_SetSessionCreationEnabled(true))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		today := now.Truncate(24 * time.Hour)
		day := 24 * time.Hour
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		plan := func(networkId server.Id, market SubscriptionMarket, startTime time.Time, endTime time.Time) {
			AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            endTime,
				NetRevenue:         UsdToNanoCents(40),
				SubscriptionMarket: market,
				TransactionId:      "guest-use-day-" + server.NewId().String(),
			})
		}
		running := func(networkId server.Id, market SubscriptionMarket) {
			plan(networkId, market, now.Add(-100*day), now.Add(100*day))
		}
		lastUseDay := now.Add(-40 * day).Truncate(day)

		want := map[server.Id]time.Time{}
		check := func(name string) {
			t.Helper()
			KeepGuestUseDays(ctx, now)
			got := testingGuestUseDays(ctx)
			for networkId, wantDay := range want {
				if gotDay, ok := got[networkId]; !ok || !gotDay.Equal(wantDay) {
					t.Errorf("%s: the day of %s is %v (%t), want %v", name, networkId, gotDay, ok, wantDay)
				}
			}
			connect.AssertEqual(t, len(got), len(want))
		}

		// nothing is signed in: the last use that is on record
		appleNetworkId, appleUserId, _ := testingCreateUnreachableGuest(ctx, now)
		running(appleNetworkId, SubscriptionMarketApple)
		want[appleNetworkId] = lastUseDay
		googleNetworkId, _, _ := testingCreateUnreachableGuest(ctx, now)
		running(googleNetworkId, SubscriptionMarketGoogle)
		want[googleNetworkId] = lastUseDay
		// a phone that is signed in, or a session: used today for all anyone knows
		phoneNetworkId, _, phoneClientId := testingCreateUnreachableGuest(ctx, now)
		running(phoneNetworkId, SubscriptionMarketApple)
		exec(`UPDATE network_client SET active = true, deactivate_time = NULL WHERE client_id = $1`, phoneClientId)
		want[phoneNetworkId] = today
		sessionNetworkId, sessionUserId, _ := testingCreateUnreachableGuest(ctx, now)
		running(sessionNetworkId, SubscriptionMarketGoogle)
		_, err := session.MintNetworkSession(ctx, session.NewByJwt(sessionNetworkId, sessionUserId, "guest", true, false), "guest")
		connect.AssertEqual(t, err, nil)
		want[sessionNetworkId] = today

		// no day for: a guest with no plan, one whose plan ended or has not begun, one
		// whose plan no store restores, one with a sign-in, and an account that is not
		// a guest
		testingCreateUnreachableGuest(ctx, now)
		endedNetworkId, _, _ := testingCreateUnreachableGuest(ctx, now)
		plan(endedNetworkId, SubscriptionMarketApple, now.Add(-100*day), now.Add(-time.Minute))
		plan(endedNetworkId, SubscriptionMarketApple, now.Add(day), now.Add(100*day))
		otherNetworkId, _, _ := testingCreateUnreachableGuest(ctx, now)
		running(otherNetworkId, SubscriptionMarketStripe)
		signInNetworkId, signInUserId, _ := testingCreateUnreachableGuest(ctx, now)
		running(signInNetworkId, SubscriptionMarketApple)
		_, err = GenerateSeedphrase(ctx, signInUserId)
		connect.AssertEqual(t, err, nil)
		signedUpNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, signedUpNetworkId, "guestusedaysignedup", server.NewId())
		running(signedUpNetworkId, SubscriptionMarketApple)
		check("the first run")

		exec(`UPDATE guest_use_day SET use_day = $2::date WHERE network_id = $1`, phoneNetworkId, today.AddDate(0, 0, -7))
		want[phoneNetworkId] = today.AddDate(0, 0, -7)
		check("a day that is kept")

		// the phone has been connected since that day, with no other request
		_, _, _, _, err = ConnectNetworkClient(ctx, phoneClientId, "192.0.2.1:1234", server.NewId())
		connect.AssertEqual(t, err, nil)
		want[phoneNetworkId] = today
		check("a day under an open connection")

		// a sign-in, the end of the plan, and an account that is gone
		_, err = GenerateSeedphrase(ctx, appleUserId)
		connect.AssertEqual(t, err, nil)
		delete(want, appleNetworkId)
		exec(`UPDATE subscription_renewal SET end_time = $2 WHERE network_id = $1`, googleNetworkId, now)
		delete(want, googleNetworkId)
		exec(`INSERT INTO guest_use_day (network_id, use_day) VALUES ($1, $2::date)`, server.NewId(), today)
		check("what has ended")
	})
}

func testingGuestUseDays(ctx context.Context) map[server.Id]time.Time {
	days := map[server.Id]time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT network_id, use_day FROM guest_use_day`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var useDay time.Time
				server.Raise(result.Scan(&networkId, &useDay))
				days[networkId] = useDay.UTC()
			}
		})
	})
	return days
}

// testingCreatePaidGuest makes a guest that was last used 40 days before now and has a
// running App Store plan.
func testingCreatePaidGuest(ctx context.Context, now time.Time) (networkId server.Id, userId server.Id, clientId server.Id) {
	networkId, userId, clientId = testingCreateUnreachableGuest(ctx, now)
	AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          now.Add(-100 * 24 * time.Hour),
		EndTime:            now.Add(100 * 24 * time.Hour),
		NetRevenue:         UsdToNanoCents(40),
		SubscriptionMarket: SubscriptionMarketApple,
		TransactionId:      "guest-use-day-" + server.NewId().String(),
	})
	return
}

func testingSetGuestUseDay(ctx context.Context, networkId server.Id, day time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO guest_use_day (network_id, use_day) VALUES ($1, $2::date)`, networkId, day))
	})
}

// An account whose sessions can't be read waits for its day, and holds up nothing else:
// another new account gets its day, an ended one loses it, a connected one moves on.
func TestKeepGuestUseDaysGoesOnWithoutAnAccountsSessions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		today := now.Truncate(24 * time.Hour)
		lastUseDay := now.Add(-40 * 24 * time.Hour).Truncate(24 * time.Hour)

		unreadableNetworkId, _, _ := testingCreatePaidGuest(ctx, now)
		sessionKey := session.SessionKey(unreadableNetworkId, "z")
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.ZAdd(ctx, sessionKey, redis.Z{Score: float64(now.Add(time.Hour).UnixMilli()), Member: "no session id"}).Err()
		}))
		newNetworkId, _, _ := testingCreatePaidGuest(ctx, now)
		connectedNetworkId, _, connectedClientId := testingCreatePaidGuest(ctx, now)
		testingSetGuestUseDay(ctx, connectedNetworkId, today.AddDate(0, 0, -7))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = true, deactivate_time = NULL WHERE client_id = $1`, connectedClientId))
		})
		_, _, _, _, err := ConnectNetworkClient(ctx, connectedClientId, "192.0.2.1:1234", server.NewId())
		connect.AssertEqual(t, err, nil)
		testingSetGuestUseDay(ctx, server.NewId(), today)

		want := map[server.Id]time.Time{newNetworkId: lastUseDay, connectedNetworkId: today}
		check := func(name string) {
			t.Helper()
			server.HandleError(func() { KeepGuestUseDays(ctx, now) }, func(err error) {
				t.Errorf("%s: %s", name, err)
			})
			if got := testingGuestUseDays(ctx); !maps.EqualFunc(got, want, time.Time.Equal) {
				t.Errorf("%s: the days are %v, want %v", name, got, want)
			}
		}
		check("an account with unreadable sessions")

		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.Del(ctx, sessionKey).Err()
		}))
		want[unreadableNetworkId] = lastUseDay
		check("its sessions can be read again")
	})
}

// The session store is read while no transaction is open: what the run did before is
// committed, and an account that changes meanwhile gets no day. A store that is away
// ends the reads of a run at the limit.
func TestKeepGuestUseDaysReadsSessionsBetweenTransactions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		userIds := map[server.Id]server.Id{}
		for range 4 {
			networkId, userId, _ := testingCreatePaidGuest(ctx, now)
			userIds[networkId] = userId
		}
		testingSetGuestUseDay(ctx, server.NewId(), now)

		reads := 0
		settings := defaultKeepGuestUseDaysSettings()
		settings.maxSessionReadFailures = 2
		settings.liveNetworkSessions = func(ctx context.Context, networkId server.Id, now time.Time) ([]session.LiveNetworkSession, error) {
			reads += 1
			connect.AssertEqual(t, len(testingGuestUseDays(ctx)), 0)
			return nil, errors.New("the session store is away")
		}
		keepGuestUseDays(ctx, now, settings)
		connect.AssertEqual(t, reads, 2)
		connect.AssertEqual(t, len(testingGuestUseDays(ctx)), 0)

		reads = 0
		var signInNetworkId server.Id
		settings.liveNetworkSessions = func(ctx context.Context, networkId server.Id, now time.Time) ([]session.LiveNetworkSession, error) {
			reads += 1
			if reads == 1 {
				signInNetworkId = networkId
				_, err := GenerateSeedphrase(ctx, userIds[networkId])
				connect.AssertEqual(t, err, nil)
			}
			return nil, nil
		}
		keepGuestUseDays(ctx, now, settings)
		connect.AssertEqual(t, reads, 4)
		days := testingGuestUseDays(ctx)
		connect.AssertEqual(t, len(days), 3)
		_, ok := days[signInNetworkId]
		connect.AssertEqual(t, ok, false)
	})
}
