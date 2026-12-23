package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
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
		days := func() map[server.Id]time.Time {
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
		lastUseDay := now.Add(-40 * day).Truncate(day)

		want := map[server.Id]time.Time{}
		check := func(name string) {
			t.Helper()
			KeepGuestUseDays(ctx, now)
			got := days()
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
