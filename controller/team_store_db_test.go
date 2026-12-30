//go:build sidecar_pending

package controller

// The Team bought in a store, against a fake Play and verified App Store claims, on Postgres with
// MG6 (DESIGN.md 20.9; owner decisions 911, 922, 929, 930; PAY-6; UI-109), and the further seats it
// buys at ur.io.

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	testTeamStoreMonth = "team.seats3.monthly"
	testTeamStoreYear  = "team.seats3.yearly"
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

// A network that is no Team until convert, a clock the case moves, and the stores that sell a Team's
// first seats: verified App Store claims and a fake Google Play.
type testStoreTeam struct {
	*testPaidSeats
	env    *teamStripeTestEnv
	play   *testComputePlayFake
	now    time.Time
	userId server.Id
}

func newTestStoreTeam(t testing.TB, ctx context.Context) *testStoreTeam {
	t.Helper()
	env := newTeamStripeTestEnv(t)
	t.Cleanup(model.Testing_SetEscrowDrawOrder(true))
	self := &testStoreTeam{testPaidSeats: &testPaidSeats{}, env: env, play: newTestComputePlayFake(t), now: server.NowUtc().Truncate(time.Second)}
	self.networkId, self.userId = server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, self.networkId, "store-"+self.networkId.String(), self.userId)
	self.clientSession = session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: self.networkId, UserId: self.userId})

	t.Cleanup(testKeepTeamClocks())
	now := func() time.Time { return self.now }
	teamStoreNow, teamSeatsNow, teamCheckoutNow, stripeDunningNow = now, now, now, now
	play := NewComputePlayStore(nil, nil, &ComputePlayApi{
		BaseUrl:     func() string { return self.play.server.URL },
		PackageName: func() string { return testComputePlayPackage },
		AuthHeader:  func(ctx context.Context, header http.Header) {},
	})
	previousProcess, previousPackage, previousRate := computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc
	previousAppleNow := appleVerifyNowFunc
	computePlayStoreProcess = func() *ComputePlayStore { return play }
	playPackageNameFunc = func() string { return testComputePlayPackage }
	playVerifyRateLimitFunc = func(clientSession *session.ClientSession) error { return nil }
	appleVerifyNowFunc = now
	t.Cleanup(func() {
		computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc = previousProcess, previousPackage, previousRate
		appleVerifyNowFunc = previousAppleNow
	})
	return self
}

// Makes the network a Team, as its owner's team-create does.
func (self *testStoreTeam) convert(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, self.networkId))
	})
}

// The verified claims of the App Store's transaction for a month of three seats from start.
func (self *testStoreTeam) apple(transactionId string, start time.Time) map[string]any {
	return testTeamAppleClaims(self.networkId, testTeamStoreMonth, transactionId, "team-original", start, start.AddDate(0, 1, 0))
}

// The same for a year from start.
func (self *testStoreTeam) appleYear(transactionId string, start time.Time) map[string]any {
	return testTeamAppleClaims(self.networkId, testTeamStoreYear, transactionId, "team-original", start, start.AddDate(1, 0, 0))
}

// The ends of the months' data the Team was granted, in order, and those of them that have not ended.
func (self *testStoreTeam) months(t testing.TB, ctx context.Context) (endTimes []time.Time, liveEndTimes []time.Time) {
	t.Helper()
	for _, balance := range testTeamBalances(t, ctx, self.networkId) {
		if balance.grantKind == string(model.GrantKindTeam) {
			endTimes = append(endTimes, balance.endTime)
			if self.now.Before(balance.endTime) {
				liveEndTimes = append(liveEndTimes, balance.endTime)
			}
		}
	}
	slices.SortFunc(endTimes, time.Time.Compare)
	slices.SortFunc(liveEndTimes, time.Time.Compare)
	return
}

// The app's own report of a transaction, on networkId's person, and the status it is answered.
func (self *testStoreTeam) verifyApple(t testing.TB, ctx context.Context, claims map[string]any, networkId server.Id) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, []string{"supporter_monthly"}, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: self.userId}))
	if err != nil {
		t.Fatal(err)
	}
	return result.Status
}

// The App Store's notice of a transaction, signed now; whether it was taken.
func (self *testStoreTeam) notifyApple(t testing.TB, ctx context.Context, kind string, subtype string, claims map[string]any) bool {
	t.Helper()
	notification := testAppleNotification(kind, subtype, claims)
	notification.SignedDate = self.now.UnixMilli()
	processed, err := ProcessAppleNotification(ctx, notification, []string{"supporter_monthly"})
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return processed
}

// The app's own report of a Google Play purchase.
func (self *testStoreTeam) verifyPlay(t testing.TB, productId string, token string) string {
	t.Helper()
	result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{ProductId: productId, PurchaseToken: token}, self.clientSession)
	if err != nil {
		t.Fatal(err)
	}
	return result.Status
}

// The seats the Team pays for now.
func (self *testStoreTeam) paid(ctx context.Context) int64 {
	return self.seats(ctx, self.now).Paid
}

// The network's tier, read past every cache.
func (self *testStoreTeam) tier(ctx context.Context) model.NetworkTier {
	return model.NetworkTierOfFresh(ctx, self.networkId)
}

// The month the App Store sells is credited once, and only to a network that is a Team; it holds its three seats and
// the tier, keeps them while the store retries a renewal, ends with a refund and comes back with a reversed one.
func TestTeamStoreAppleMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		start := self.now.Add(-time.Hour)
		claims := self.apple("team-1", start)

		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusPending)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 0)
		self.convert(ctx)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, server.NewId()), VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "SUBSCRIBED", "INITIAL_BUY", claims), false)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 1)
		// closing the account asks the App Store about it first
		connect.AssertEqual(t, model.GetRemoveNetworkStoreSnapshot(ctx, self.networkId).AppleTransactionIds, []string{"team-1"})
		// it bought no Pro
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeSupporter)), 0)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)

		// a shared family purchase and a sandbox one are no Team
		for name, value := range map[string]string{"inAppOwnershipType": "FAMILY_SHARED", "environment": "Sandbox"} {
			other := self.apple("team-"+value, start)
			other[name] = value
			connect.AssertEqual(t, self.verifyApple(t, ctx, other, self.networkId), VerifyPurchaseStatusInvalid)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "", other), false)
		}
		// nor does a family member's access going away end the buyer's Team, or put a refund on file
		family := self.apple("team-1", start)
		family["inAppOwnershipType"] = "FAMILY_SHARED"
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REVOKE", "", family), false)
		connect.AssertEqual(t, model.TeamStorePaymentRefundedInConn(nil, ctx, model.SubscriptionMarketApple, "team-1"), false)
		connect.AssertEqual(t, self.paid(ctx), int64(3))

		// the renewal fails and the store retries it for a while: the Team stays, with no more data
		end := start.AddDate(0, 1, 0)
		self.now = end.Add(time.Hour)
		held := testAppleNotification("DID_FAIL_TO_RENEW", appleGracePeriodSubtype, claims)
		held.SignedDate = self.now.UnixMilli()
		held.RenewalInfo = map[string]any{"originalTransactionId": "team-original", "gracePeriodExpiresDate": float64(self.now.Add(72 * time.Hour).UnixMilli())}
		for range 2 {
			if processed, err := ProcessAppleNotification(ctx, held, []string{"supporter_monthly"}); err != nil || processed {
				t.Fatalf("the grace period: %t %v", processed, err)
			}
		}
		self.now = end.Add(49 * time.Hour)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 1)

		renewed := self.apple("team-2", self.now)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "BILLING_RECOVERY", renewed), true)
		self.now = self.now.Add(time.Hour * 24 * 10)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		self.notifyApple(t, ctx, "REFUND", "", renewed)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
		// neither a report nor a notice sent again credits a refunded month
		connect.AssertEqual(t, self.verifyApple(t, ctx, renewed, self.networkId), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "BILLING_RECOVERY", renewed), false)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", renewed), true)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
	})
}

// Google Play's month and year are read back from its API and credited once an order. A license tester's
// purchase credits nobody, one that is not paid now stays with the app, and a voided order ends what it
// gave; a notice that one was revoked ends nothing while Google Play holds it active.
func TestTeamStorePlay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		start := self.now.Add(-time.Hour)
		self.play.subscription("token-test", testTeamStoreMonth, "order-test", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		self.play.subscriptions["token-test"]["testPurchase"] = map[string]any{}
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-test"), VerifyPurchaseStatusInvalid)
		otherNetworkId, _ := newTeamStripeTestNetwork(t, ctx)
		self.play.subscription("token-other", testTeamStoreMonth, "order-other", start, start.AddDate(0, 1, 0), otherNetworkId.String(), "")
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-other"), VerifyPurchaseStatusWrongNetwork)
		// one whose own network is gone gets its money back
		self.play.subscription("token-gone", testTeamStoreMonth, "order-gone", start, start.AddDate(0, 1, 0), server.NewId().String(), "")
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-gone"), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, self.play.refunded(), []string{"order-gone"})
		self.play.subscription("token-held", testTeamStoreMonth, "order-held", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		for _, state := range []string{computePlayStateOnHold, computePlayStatePaused} {
			self.play.renewal("token-held", state, true)
			connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-held"), VerifyPurchaseStatusPending)
		}
		connect.AssertEqual(t, self.paid(ctx), int64(0))

		notice := func(productId string, token string, kind int) bool {
			t.Helper()
			handled, err := teamPlayRtdn(ctx, testPlaySubscriptionRtdn(productId, token, kind))
			connect.AssertEqual(t, err, nil)
			return handled
		}
		self.play.subscription("token-year", testTeamStoreYear, "order-year", start, start.AddDate(1, 0, 0), self.networkId.String(), "")
		connect.AssertEqual(t, notice(testTeamStoreYear, "token-year", computePlaySubscriptionPurchased), true)
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreYear, "token-year"), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		// the year's data comes by the month
		_, liveEndTimes := self.months(t, ctx)
		connect.AssertEqual(t, len(liveEndTimes), 1)
		connect.AssertEqual(t, len(self.play.acknowledges), 1)
		connect.AssertEqual(t, notice(testTeamStoreYear, "token-year", computePlaySubscriptionRevoked), true)
		connect.AssertEqual(t, self.paid(ctx), int64(3))

		// another product's notice and another order's void stay Pro's
		connect.AssertEqual(t, notice("example.pro", "token-pro", computePlaySubscriptionPurchased), false)
		voided := func(orderId string) bool {
			t.Helper()
			handled, err := teamPlayRtdn(ctx, &PlayRtdnMessage{VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{OrderId: orderId}})
			if err != nil {
				t.Fatal(err)
			}
			return handled
		}
		connect.AssertEqual(t, voided("order-pro"), false)
		connect.AssertEqual(t, voided("order-year"), true)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
		// Google Play may hold it active still
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreYear, "token-year"), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
	})
}

// A payment whose money went back before it was credited gives nothing, whatever still names it: claims the App Store
// signed before the refund, its notice sent again, or a Google Play subscription that a refund left active. Only the
// store's own reversal credits it.
func TestTeamStoreRefundComesFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		start := self.now.Add(-time.Hour)
		claims := self.apple("team-1", start)
		// refunded while the network was no Team, and one that named no network
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND", "", claims), false)
		unnamed := self.apple("team-9", start)
		unnamed["originalTransactionId"] = "team-9"
		delete(unnamed, "appAccountToken")
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND", "", unnamed), false)
		self.convert(ctx)
		for _, refunded := range []map[string]any{claims, unnamed} {
			connect.AssertEqual(t, self.verifyApple(t, ctx, refunded, self.networkId), VerifyPurchaseStatusInvalid)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "SUBSCRIBED", "INITIAL_BUY", refunded), false)
		}
		connect.AssertEqual(t, self.paid(ctx), int64(0))
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), true)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		self.notifyApple(t, ctx, "REFUND", "", claims)
		connect.AssertEqual(t, self.paid(ctx), int64(0))

		self.play.subscription("token-refunded", testTeamStoreMonth, "order-refunded", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		_, err := playHandleVoidedPurchaseNotification(session.Testing_CreateClientSession(ctx, nil), testComputePlayPackage,
			&PlayVoidedPurchaseNotification{PurchaseToken: "token-refunded", OrderId: "order-refunded"})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-refunded"), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, len(self.play.acknowledges), 0)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
	})
}

// A voided order whose notice was lost is found by the reconciler in the store's own list, and ends the Team it paid
// for once. A dry run ends nothing.
func TestTeamStorePlayVoidIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		start := self.now.Add(-time.Hour)
		self.play.subscription("token-1", testTeamStoreMonth, "order-1", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		connect.AssertEqual(t, self.verifyPlay(t, testTeamStoreMonth, "token-1"), VerifyPurchaseStatusCredited)

		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, playRevokeTestSupporterSkus())
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		defer func() { playReconcileHasCredentials = previousHasCredentials }()
		playEnv.voidedPurchases = []map[string]any{{
			"purchaseToken": "token-1", "orderId": "order-1", "voidedTimeMillis": strconv.FormatInt(self.now.UnixMilli(), 10),
		}}
		for _, run := range []struct {
			dryRun bool
			ended  int
			paid   int64
		}{{true, 1, 3}, {false, 1, 0}, {false, 0, 0}} {
			reconciled, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}, DryRun: run.dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{reconciled.Errors, reconciled.Ended}, []int{0, run.ended})
			// the hourly run ends a month at the time it ran, by the server's clock
			self.now = server.NowUtc()
			connect.AssertEqual(t, self.paid(ctx), run.paid)
		}
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, "order-1"), true)
	})
}

// A database that does not answer says nothing of a purchase: the report fails and is sent again, where an invalid
// answer would have the app finish a purchase that was paid.
func TestTeamStorePlayLookupFailsAndIsAskedAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		start := self.now.Add(-time.Hour)
		rename := func(from string, to string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to))
			})
		}
		for _, purchase := range []struct {
			token   string
			account string
			table   string
		}{
			{"token-named", self.networkId.String(), "subscription_payment"},
			{"token-unnamed", "", "play_purchase_binding"},
		} {
			self.play.subscription(purchase.token, testTeamStoreMonth, "order-"+purchase.token, start, start.AddDate(0, 1, 0), purchase.account, "")
			rename(purchase.table, purchase.table+"_away")
			args := &VerifyPlayPurchaseArgs{ProductId: testTeamStoreMonth, PurchaseToken: purchase.token}
			result, err := teamPlayVerifyPurchase(args, self.clientSession)
			rename(purchase.table+"_away", purchase.table)
			if err == nil {
				t.Fatalf("%s with no %s: %+v", purchase.token, purchase.table, result)
			}
			result, err = teamPlayVerifyPurchase(args, self.clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
		}
	})
}

// A refunded year ends the running month's data at once, and the reversed refund gives it back to the end
// it had, also once retention deleted the grant that the refund ended: whole where its grant is gone, once,
// and with the tier. The month that ended before stays over.
func TestTeamStoreAppleYearRefundReversed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		today := self.now
		// the year's second month runs today, and began at least eighteen days ago
		start := today.AddDate(0, 0, -52)
		claims := self.appleYear("team-year", start)
		self.now = start.Add(time.Hour)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)
		_, liveEndTimes := self.months(t, ctx)
		connect.AssertEqual(t, len(liveEndTimes), 1)

		self.now = start.AddDate(0, 1, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, self.now)), 1)
		_, liveEndTimes = self.months(t, ctx)
		connect.AssertEqual(t, len(liveEndTimes), 1)

		// nothing deleted, all of the grants, then all but the last
		for _, keptCount := range []int{2, 0, 1} {
			self.now = self.now.Add(time.Hour)
			self.notifyApple(t, ctx, "REFUND", "", claims)
			connect.AssertEqual(t, self.paid(ctx), int64(0))
			_, endedTimes := self.months(t, ctx)
			connect.AssertEqual(t, len(endedTimes), 0)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					DELETE FROM transfer_balance
					WHERE network_id = $1 AND end_time <= $2 AND balance_id NOT IN (
						SELECT balance_id FROM transfer_balance WHERE network_id = $1 ORDER BY start_time DESC LIMIT $3
					)
				`, self.networkId, self.now, keptCount))
			})

			self.now = self.now.Add(5 * 24 * time.Hour)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), true)
			_, restoredEndTimes := self.months(t, ctx)
			connect.AssertEqual(t, restoredEndTimes, liveEndTimes)
			connect.AssertEqual(t, self.paid(ctx), int64(3))
			// the notice sent again gives nothing twice
			connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), false)
			_, restoredEndTimes = self.months(t, ctx)
			connect.AssertEqual(t, restoredEndTimes, liveEndTimes)
			connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)
		}
		connect.AssertEqual(t, self.now.Before(today), true)
	})
}

// A Team the App Store bills buys no second plan, and its first further seats by a checkout of their own,
// once. From then on a seat is quoted and approved as any Team's is, the seats keep the Team where the
// store's subscription ends, and Stripe's end of theirs ends it. Who may buy is the role gate's
// (api's TestTeamCheckoutAtTheRoleGate).
func TestTeamStoreFurtherSeats(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		start := self.now.Add(-time.Hour)
		claims := self.apple("team-1", start)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)

		checkout := func(seats int64) *TeamCheckoutResult {
			t.Helper()
			result, err := TeamCheckout(&TeamCheckoutArgs{Seats: seats}, self.clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		// the seats the store sold are sold no second time
		connect.AssertEqual(t, checkout(3).Error.Code, TeamCheckoutErrorCodeSeatsTooFew)
		connect.AssertEqual(t, self.quote(t, 4).Error.Code, TeamSeatsErrorCodeCheckoutRequired)
		connect.AssertEqual(t, len(self.env.postedCheckoutForms()), 0)

		first := checkout(4)
		if first.Error != nil {
			t.Fatalf("the checkout: %+v", first.Error)
		}
		connect.AssertEqual(t, checkout(4).SessionId, first.SessionId)
		// another number ends the page that was open
		second := checkout(5)
		if second.Error != nil || second.SessionId == first.SessionId {
			t.Fatalf("the checkout of another number: %+v", second)
		}
		connect.AssertEqual(t, self.env.checkouts[0]["status"], "expired")
		forms := self.env.postedCheckoutForms()
		connect.AssertEqual(t, len(forms), 2)
		form := forms[1]
		connect.AssertEqual(t, form.Get("line_items[0][price]"), testTeamPriceSeatMonth)
		connect.AssertEqual(t, form.Get("line_items[0][quantity]"), "2")
		for name, values := range form {
			if slices.Contains(values, testTeamPriceSeatsMonth) {
				t.Errorf("the checkout sells the first seats again in %s", name)
			}
		}
		connect.AssertEqual(t, form.Get("subscription_data[metadata]["+stripeMetadataTeam+"]"), stripeTeamMark)
		connect.AssertEqual(t, form.Get("subscription_data[metadata][network_id]"), self.networkId.String())
		// opening it gave nothing
		connect.AssertEqual(t, self.paid(ctx), int64(3))

		// the page is paid
		const subscriptionId, invoiceId = "sub_synthetic_further_seats", "in_synthetic_further_seats"
		end := self.now.AddDate(0, 1, 0)
		self.env.setSubscription(subscriptionId, self.networkId, true, "active")
		self.env.setSubscriptionSeats(subscriptionId, false, false, 2, self.now, end)
		setTestSeatsInvoice(self.env, invoiceId, subscriptionId, "paid", "subscription_create", false, false, 2, self.now, end)
		for range 2 {
			self.env.deliverInvoiceEvent(t, self.clientSession, "invoice.paid", invoiceId)
		}
		connect.AssertEqual(t, self.paid(ctx), int64(5))
		connect.AssertEqual(t, self.env.confirmedCancellations()[subscriptionId], 0)
		connect.AssertEqual(t, checkout(6).Error.Code, PurchaseErrorCodeAlreadySubscribed)

		// the third further seat is quoted and approved
		added := self.change(t, self.quote(t, 6).Quote)
		if added.Error != nil {
			t.Fatalf("the approval: %+v", added.Error)
		}
		connect.AssertEqual(t, self.paid(ctx), int64(6))
		connect.AssertEqual(t, len(self.env.postedCheckoutForms()), 2)
		removed := self.change(t, self.quote(t, 5).Quote)
		if removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		connect.AssertEqual(t, []int64{removed.Seats, removed.NextSeats}, []int64{6, 5})

		// the store's payment goes back: the seats keep the Team
		self.notifyApple(t, ctx, "REFUND", "", claims)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)

		// Stripe ends them: what is paid stays to its end, and nothing renews
		self.env.setSubscriptionStatus(subscriptionId, "canceled")
		self.env.deliverSubscriptionDeleted(t, self.clientSession, subscriptionId)
		connect.AssertEqual(t, self.paid(ctx), int64(3))
		self.now = end.Add(25 * time.Hour)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
	})
}
