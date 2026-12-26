//go:build sidecar_pending

package controller

// The Team bought in a store, against a fake Play and verified App Store claims, on Postgres with
// MG6 (DESIGN.md 20.9; owner decisions 911, 922, 930; UI-109).

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func testSetTeamStoreNow(now time.Time) func() {
	previous := teamStoreNow
	teamStoreNow = func() time.Time { return now }
	restoreSeats := testSetTeamSeatsNow(now)
	return func() {
		teamStoreNow = previous
		restoreSeats()
	}
}

// Puts the Team's clocks back however the test ends, so that a failed one leaves none of them to the
// tests after it.
func testKeepTeamClocks() func() {
	store, seats, checkout, dunning := teamStoreNow, teamSeatsNow, teamCheckoutNow, stripeDunningNow
	return func() {
		teamStoreNow, teamSeatsNow, teamCheckoutNow, stripeDunningNow = store, seats, checkout, dunning
	}
}

// The start of a month that holds the computer's clock, by which the network's cached tier reads. It
// starts on a 10th, so no month after it is cut short.
func testTeamMonthStart() time.Time {
	now := server.NowUtc()
	start := time.Date(now.Year(), now.Month(), 10, 9, 30, 0, 0, time.UTC)
	if now.Before(start.Add(time.Hour)) {
		start = start.AddDate(0, -1, 0)
	}
	return start
}

func testTeamAppleClaims(networkId server.Id, productId string, transactionId string, originalTransactionId string, start time.Time, end time.Time) map[string]any {
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             productId,
		"type":                  "Auto-Renewable Subscription",
		"appAccountToken":       networkId.String(),
		"purchaseDate":          float64(start.UnixMilli()),
		"expiresDate":           float64(end.UnixMilli()),
		"environment":           "Production",
		"inAppOwnershipType":    "PURCHASED",
	}
}

func testTeamAppleNotification(notificationType string, subtype string, claims map[string]any, renewal map[string]any) AppleNotificationDecodedPayload {
	return AppleNotificationDecodedPayload{
		NotificationType: notificationType,
		Subtype:          subtype,
		NotificationUUID: server.NewId().String(),
		SignedDate:       server.NowUtc().UnixMilli(),
		TransactionInfo:  claims,
		RenewalInfo:      renewal,
	}
}

// The App Store's three seats: the app's report and Apple's notice credit a month once between
// them, a renewal the next one; what is bought is no Pro of its own; a failed renewal tells the
// billing contacts once, and the plan ends a day after the paid month with a second mail; a refund
// ends the month it paid for at once.
func TestTeamFromTheAppStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKeepTeamClocks()()
		newTeamStripeTestEnv(t)
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		billingMemberId, _ := testAddTeamMember(t, ctx, networkId, model.NetworkMemberRoleBillingAdmin, 0)
		billingEmail := testTeamMemberSignInEmail(t, ctx, billingMemberId)
		team := &testPaidSeats{networkId: networkId, clientSession: clientSession}
		start := testTeamMonthStart()
		end := start.AddDate(0, 1, 0)
		now := start.Add(time.Minute)
		restore := testSetTeamStoreNow(now)
		claims := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_1", "apple_team_1", start, end)
		claims["storefront"] = "USA"

		report := func(claims map[string]any, clientSession *session.ClientSession) string {
			t.Helper()
			result, err := VerifyAppleTransactionClaims(claims, []string{"pro"}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}
		connect.AssertEqual(t, testBilledOutside(ctx, networkId), false)
		connect.AssertEqual(t, report(claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, testBilledOutside(ctx, networkId), true)
		connect.AssertEqual(t, report(claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		processed, err := ProcessAppleNotification(ctx, testTeamAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims, nil), []string{"pro"})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, false)
		seats := team.seats(ctx, now)
		connect.AssertEqual(t, seats.Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		connect.AssertEqual(t, model.NetworkTierOf(ctx, networkId), model.NetworkTierTeam)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, networkId, model.SubscriptionTypeSupporter)), 0)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, networkId, model.SubscriptionTypeTeam)), 1)

		// another network's app, a sandbox purchase of no tester, a product nobody sells, a family's copy
		_, otherSession := newTeamStripeTestNetwork(t, ctx)
		another, err := VerifyAppleTransactionClaims(claims, []string{"pro"}, otherSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []any{another.Status, another.Held}, []any{VerifyPurchaseStatusWrongNetwork, true})
		uncredited := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_uncredited", "apple_team_uncredited", start, end)
		another, err = VerifyAppleTransactionClaims(uncredited, []string{"pro"}, otherSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []any{another.Status, another.Held}, []any{VerifyPurchaseStatusWrongNetwork, false})
		// one whose own network is gone is support's, and the app finishes it
		connect.AssertEqual(t, report(testTeamAppleClaims(server.NewId(), "team.seats3.monthly", "apple_team_gone", "apple_team_gone", start, end), otherSession), VerifyPurchaseStatusInvalid)
		sandbox := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_sandbox", "apple_team_sandbox", start, end)
		sandbox["environment"] = "Sandbox"
		connect.AssertEqual(t, report(sandbox, clientSession), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, report(testTeamAppleClaims(networkId, "team.seats9.monthly", "apple_team_nine", "apple_team_nine", start, end), clientSession), VerifyPurchaseStatusInvalid)
		shared := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_shared", "apple_team_shared", start, end)
		shared["inAppOwnershipType"] = "FAMILY_SHARED"
		connect.AssertEqual(t, report(shared, clientSession), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))

		// a purchase of a network that is no team yet stays with the app, which makes it one and
		// reports again
		personalId, personalUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, personalId, "personal-"+personalId.String(), personalUserId)
		personalSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalId, UserId: personalUserId})
		personalClaims := testTeamAppleClaims(personalId, "team.seats3.yearly", "apple_team_early", "apple_team_early", start, start.AddDate(1, 0, 0))
		connect.AssertEqual(t, report(personalClaims, personalSession), VerifyPurchaseStatusPending)
		if _, err := ProcessAppleNotification(ctx, testTeamAppleNotification("SUBSCRIBED", "INITIAL_BUY", personalClaims, nil), []string{"pro"}); err == nil {
			t.Fatal("a notice of a network that is no team was acknowledged, and Apple sends it no more")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, personalId))
		})
		connect.AssertEqual(t, report(personalClaims, personalSession), VerifyPurchaseStatusCredited)
		restore()

		// the renewal, told by its notice alone
		secondEnd := end.AddDate(0, 1, 0)
		renewed := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_2", "apple_team_1", end, secondEnd)
		now = end.Add(time.Minute)
		restore = testSetTeamStoreNow(now)
		processed, err = ProcessAppleNotification(ctx, testTeamAppleNotification("DID_RENEW", "", renewed, map[string]any{"autoRenewStatus": float64(1)}), []string{"pro"})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		restore()
		// the last month's data ends with its day of grace, and the new month's stays
		connect.AssertEqual(t, team.data(ctx, end.Add(48*time.Hour)), 30*model.Tib)

		// the next renewal fails, twice told
		now = secondEnd.Add(time.Hour)
		restore = testSetTeamStoreNow(now)
		for range 2 {
			_, err = ProcessAppleNotification(ctx, testTeamAppleNotification("DID_FAIL_TO_RENEW", "", renewed, map[string]any{"autoRenewStatus": float64(1)}), []string{"pro"})
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, testTeamMails(t, ctx, billingEmail), map[string]int{model.TeamStoreRenewalTemplateName: 1})
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		restore()

		// a day later the plan is over; it is told once
		ended := secondEnd.Add(25 * time.Hour)
		connect.AssertEqual(t, team.seats(ctx, ended).Paid, int64(0))
		connect.AssertEqual(t, team.data(ctx, ended), model.ByteCount(0))
		for range 2 {
			model.NoticeEndedTeamPlans(ctx, ended.Add(-7*24*time.Hour), ended)
		}
		connect.AssertEqual(t, testTeamMails(t, ctx, billingEmail), map[string]int{model.TeamStoreRenewalTemplateName: 1, model.TeamPlanEndedTemplateName: 1})

		// bought again, then refunded: over at once
		again := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_3", "apple_team_1", ended.Add(time.Hour), ended.AddDate(0, 1, 0))
		now = ended.Add(2 * time.Hour)
		defer testSetTeamStoreNow(now)()
		connect.AssertEqual(t, report(again, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		_, err = ProcessAppleNotification(ctx, testTeamAppleNotification("REFUND", "", renewed, nil), []string{"pro"})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		_, err = ProcessAppleNotification(ctx, testTeamAppleNotification("REFUND", "", again, nil), []string{"pro"})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(0))
		connect.AssertEqual(t, team.data(ctx, now), model.ByteCount(0))
	})
}

// What the App Store said last stands: the app's next report of a plan that was turned off doesn't turn
// it on again, and a refund that Apple takes back gives the paid month its seats and its data again,
// once.
func TestTeamOfTheAppStoreKeepsWhatAppleSaidLast(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKeepTeamClocks()()
		newTeamStripeTestEnv(t)
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		team := &testPaidSeats{networkId: networkId, clientSession: clientSession}
		start := testTeamMonthStart()
		now := start.Add(time.Minute)
		defer testSetTeamStoreNow(now)()
		claims := testTeamAppleClaims(networkId, "team.seats3.monthly", "apple_team_last_1", "apple_team_last_1", start, start.AddDate(0, 1, 0))
		report := func() string {
			t.Helper()
			result, err := VerifyAppleTransactionClaims(claims, []string{"pro"}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}
		notice := func(notificationType string, renewal map[string]any) (processed bool) {
			t.Helper()
			processed, err := ProcessAppleNotification(ctx, testTeamAppleNotification(notificationType, "", claims, renewal), []string{"pro"})
			connect.AssertEqual(t, err, nil)
			return processed
		}
		renews := func() bool {
			t.Helper()
			billing, err := GetNetworkTeamBilling(clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(billing.Subscriptions), 1)
			return billing.Subscriptions[0].Renews
		}
		off := map[string]any{"autoRenewStatus": float64(0)}

		connect.AssertEqual(t, report(), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, renews(), true)
		notice("DID_CHANGE_RENEWAL_STATUS", off)
		connect.AssertEqual(t, renews(), false)
		connect.AssertEqual(t, report(), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, renews(), false)

		// nothing was refunded yet, so there is nothing to give back
		connect.AssertEqual(t, notice("REFUND_REVERSED", off), false)
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		notice("REFUND", off)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(0))
		connect.AssertEqual(t, team.data(ctx, now), model.ByteCount(0))
		// a report signed before the refund brings nothing back
		connect.AssertEqual(t, report(), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(0))
		connect.AssertEqual(t, notice("REFUND_REVERSED", off), true)
		connect.AssertEqual(t, notice("REFUND_REVERSED", off), false)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		connect.AssertEqual(t, renews(), false)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, networkId, model.SubscriptionTypeTeam)), 1)
	})
}

// The address a member signs in with, which a team's billing mail goes to, whatever address its
// invite went to.
func testTeamMemberSignInEmail(t testing.TB, ctx context.Context, memberId server.Id) (email string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT network_user.user_auth
				FROM network_member
				INNER JOIN network_user ON network_user.user_id = network_member.user_id
				WHERE network_member.member_id = $1
			`,
			memberId,
		).Scan(&email))
	})
	return
}

// The Team's mails to the address, by template.
func testTeamMails(t testing.TB, ctx context.Context, address string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT template_name, COUNT(*) FROM account_message_outbox WHERE user_auth = $1 GROUP BY template_name`, address)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var name string
				var count int
				server.Raise(rows.Scan(&name, &count))
				counts[name] = count
			}
		})
	})
	return counts
}

// Google Play's three seats for a year: verified with Play, credited once and acknowledged; its
// months granted by the job; Play's own grace moves the end on; a month that became a year replaces
// the month's seats and data; a voided payment ends what it paid for.
func TestTeamFromGooglePlay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKeepTeamClocks()()
		newTeamStripeTestEnv(t)
		fake := newTestComputePlayFake(t)
		play := NewComputePlayStore(nil, nil, &ComputePlayApi{
			BaseUrl:     func() string { return fake.server.URL },
			PackageName: func() string { return testComputePlayPackage },
			AuthHeader:  func(ctx context.Context, header http.Header) {},
		})
		previousProcess, previousPackage, previousRate := computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc
		computePlayStoreProcess = func() *ComputePlayStore { return play }
		playPackageNameFunc = func() string { return testComputePlayPackage }
		playVerifyRateLimitFunc = func(clientSession *session.ClientSession) error { return nil }
		defer func() {
			computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc = previousProcess, previousPackage, previousRate
		}()

		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		team := &testPaidSeats{networkId: networkId, clientSession: clientSession}
		start := time.Date(2026, 11, 10, 9, 30, 0, 0, time.UTC)
		now := start.Add(time.Minute)
		restore := testSetTeamStoreNow(now)
		report := func(productId string, token string) string {
			t.Helper()
			result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{ProductId: productId, PurchaseToken: token}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}
		notice := func(productId string, token string, kind int) {
			t.Helper()
			handled, err := teamPlayRtdn(ctx, testPlaySubscriptionRtdn(productId, token, kind))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, handled, true)
		}

		fake.subscription("token_team_month", "team.seats3.monthly", "GPA.7000", start, start.AddDate(0, 1, 0), networkId.String(), "")
		fake.renewal("token_team_month", "SUBSCRIPTION_STATE_ACTIVE", true)
		fake.stateLock.Lock()
		fake.subscriptions["token_team_month"]["regionCode"] = "US"
		fake.stateLock.Unlock()
		connect.AssertEqual(t, report("team.seats3.monthly", "token_team_month"), VerifyPurchaseStatusCredited)
		// the payment came from outside the EEA and the UK
		var outsideTime *time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT outside_time FROM network_billed_region WHERE network_id = $1 AND inside_time IS NULL`, networkId).Scan(&outsideTime))
		})
		connect.AssertEqual(t, outsideTime != nil && outsideTime.Equal(start), true)
		connect.AssertEqual(t, report("team.seats3.monthly", "token_team_month"), VerifyPurchaseStatusAlreadyCredited)
		notice("team.seats3.monthly", "token_team_month", computePlaySubscriptionPurchased)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		fake.stateLock.Lock()
		connect.AssertEqual(t, fake.acknowledges, []string{"token_team_month"})
		fake.stateLock.Unlock()
		restore()

		// ten days later it becomes a year: three seats, not six, and one month's data
		yearStart := start.Add(10 * 24 * time.Hour)
		now = yearStart.Add(time.Minute)
		restore = testSetTeamStoreNow(now)
		fake.subscription("token_team_year", "team.seats3.yearly", "GPA.7001", yearStart, yearStart.AddDate(1, 0, 0), networkId.String(), "token_team_month")
		fake.renewal("token_team_year", "SUBSCRIPTION_STATE_ACTIVE", true)
		notice("team.seats3.yearly", "token_team_year", computePlaySubscriptionPurchased)
		connect.AssertEqual(t, report("team.seats3.yearly", "token_team_year"), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		restore()
		second := yearStart.AddDate(0, 1, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, second)), 1)
		connect.AssertEqual(t, team.data(ctx, second), 30*model.Tib)

		// turned off: it stays to the year's end
		now = second
		restore = testSetTeamStoreNow(now)
		fake.renewal("token_team_year", "SUBSCRIPTION_STATE_CANCELED", false)
		notice("team.seats3.yearly", "token_team_year", 3)
		billing, err := GetNetworkTeamBilling(clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(billing.Subscriptions), 1)
		connect.AssertEqual(t, billing.Subscriptions[0].Renews, false)
		connect.AssertEqual(t, billing.Subscriptions[0].NextSeats, int64(0))
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))

		// further seats are Stripe's: the checkout sells those alone
		restoreGate, restoreCheckout := model.Testing_SetEscrowDrawOrder(true), testSetTeamCheckoutNow(now)
		defer restoreGate()
		connect.AssertEqual(t, team.quote(t, 4).Error.Code, TeamSeatsErrorCodeCheckoutRequired)
		checkout, err := TeamCheckout(&TeamCheckoutArgs{Seats: 5}, clientSession)
		connect.AssertEqual(t, err, nil)
		if checkout.Error != nil {
			t.Fatalf("further seats beside a store's plan: %+v", checkout.Error)
		}
		restoreCheckout()
		restoreGate()

		// the store gave the year's payment back
		handled, err := teamPlayRtdn(ctx, &PlayRtdnMessage{PackageName: testComputePlayPackage, VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{OrderId: "GPA.7001", PurchaseToken: "token_team_year"}})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, handled, true)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(0))
		connect.AssertEqual(t, team.data(ctx, now), model.ByteCount(0))
		restore()

		// a message of Pro's is none of the Team's
		handled, err = teamPlayRtdn(ctx, testPlaySubscriptionRtdn("supporter", "token_pro", computePlaySubscriptionRenewed))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, handled, false)
	})
}
