//go:build sidecar_pending

package controller

// A Team whose included seats a store bills, and the further seats it buys at ur.io (team_store.go,
// team_seat_checkout.go; DESIGN.md 20.9; owner decisions 911, 922, 929; PAY-6), on Postgres with MG6, against the fake
// Android Publisher API and the fake Stripe.

import (
	"context"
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
	testTeamStoreMonth = "example.team.month"
	testTeamStoreYear  = "example.team.year"
)

// A Team that nothing bills yet, and the stores that sell its included seats.
type testStoreTeam struct {
	*testSeatTeam
	play   *testComputePlayFake
	store  *TeamStore
	now    time.Time
	userId server.Id
}

// A network that is no Team until convert, the store products a Team's month and year are sold as, and a clock the case
// moves.
func newTestStoreTeam(t testing.TB, ctx context.Context) *testStoreTeam {
	t.Helper()
	env := newTeamStripeTestEnv(t)
	t.Cleanup(model.Testing_SetEscrowDrawOrder(true))
	t.Cleanup(model.Testing_SetTeamStoreProducts(testTeamStoreMonth, testTeamStoreYear, 800))
	computeEnv := newTestComputeStoreEnv(t)
	self := &testStoreTeam{testSeatTeam: &testSeatTeam{env: env}, play: newTestComputePlayFake(t), now: server.NowUtc().Truncate(time.Second)}
	self.networkId, self.userId = server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, self.networkId, "store-"+self.networkId.String(), self.userId)
	self.store = NewTeamStore(nil, newTestComputePlayStore(computeEnv, self.play), func() time.Time { return self.now })
	previousStore, previousAppleNow := teamStoreProcess, appleVerifyNowFunc
	teamStoreProcess = func() *TeamStore { return self.store }
	appleVerifyNowFunc = func() time.Time { return self.now }
	t.Cleanup(func() { teamStoreProcess, appleVerifyNowFunc = previousStore, previousAppleNow })
	previousPackage, previousRate := playPackageNameFunc, playVerifyRateLimitFunc
	playPackageNameFunc = func() string { return testComputePlayPackage }
	playVerifyRateLimitFunc = func(clientSession *session.ClientSession) error { return nil }
	t.Cleanup(func() { playPackageNameFunc, playVerifyRateLimitFunc = previousPackage, previousRate })
	testSetTeamSeatNow(t, func() time.Time { return self.now })
	return self
}

// Makes the network a Team, as its owner's team-create does, with the people of testSeatTeam.
func (self *testStoreTeam) convert(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, self.networkId))
	})
	self.owner = self.member(t, ctx, model.NetworkMemberRoleOwner)
	self.admin = self.member(t, ctx, model.NetworkMemberRoleAdmin)
	self.payer = self.member(t, ctx, model.NetworkMemberRoleBillingAdmin)
}

// The verified claims of the App Store's transaction for a month from start.
func (self *testStoreTeam) apple(transactionId string, start time.Time) map[string]any {
	claims := (&testAppleTransaction{
		transactionId: transactionId, originalId: "team-original", productId: testTeamStoreMonth, networkId: &self.networkId, purchase: start,
	}).claims()
	claims["type"] = computeAppleTypeSubscription
	claims["expiresDate"] = float64(start.AddDate(0, 1, 0).UnixMilli())
	claims["price"], claims["currency"] = float64(10000), "USD"
	return claims
}

// The same for a year from start.
func (self *testStoreTeam) appleYear(transactionId string, start time.Time) map[string]any {
	claims := self.apple(transactionId, start)
	claims["productId"] = testTeamStoreYear
	claims["expiresDate"] = float64(start.AddDate(1, 0, 0).UnixMilli())
	claims["price"] = float64(80000)
	return claims
}

// The ends of the months' data the Team was granted, in order, and how many of them have not ended.
func (self *testStoreTeam) months(t testing.TB, ctx context.Context) (endTimes []time.Time, liveCount int) {
	t.Helper()
	for _, balance := range testTeamBalances(t, ctx, self.networkId) {
		if balance.grantKind == string(model.GrantKindTeam) {
			endTimes = append(endTimes, balance.endTime)
			if self.now.Before(balance.endTime) {
				liveCount += 1
			}
		}
	}
	slices.SortFunc(endTimes, time.Time.Compare)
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

// The included and the further seats the Team pays for now.
func (self *testStoreTeam) paid(ctx context.Context) []int64 {
	seats := model.GetTeamSeats(ctx, self.networkId, self.now)
	return []int64{seats.IncludedCount, seats.FurtherCount}
}

// The network's tier, read past every cache.
func (self *testStoreTeam) tier(ctx context.Context) model.NetworkTier {
	return model.NetworkTierOfFresh(ctx, self.networkId)
}

// The month the App Store sells is credited once, and only to a network that is a Team; it holds the included seats and
// the tier, keeps them while the store retries a renewal, ends with a refund and comes back with a reversed one.
func TestTeamStoreAppleMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		start := self.now.Add(-time.Hour)
		claims := self.apple("team-1", start)

		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusPending)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 0)
		self.convert(t, ctx)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, server.NewId()), VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "SUBSCRIBED", "INITIAL_BUY", claims), false)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 1)
		// closing the account asks the App Store about it first
		connect.AssertEqual(t, model.GetRemoveNetworkStoreSnapshot(ctx, self.networkId).AppleTransactionIds, []string{"team-1"})
		// it bought no Pro
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeSupporter)), 0)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)

		// a shared family purchase and a sandbox one are no Team
		for name, value := range map[string]string{"inAppOwnershipType": "FAMILY_SHARED", "environment": "Sandbox"} {
			other := self.apple("team-"+value, start)
			other[name] = value
			connect.AssertEqual(t, self.verifyApple(t, ctx, other, self.networkId), VerifyPurchaseStatusInvalid)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "", other), false)
		}
		// nor does a family member's access going away end the buyer's Team
		family := self.apple("team-1", start)
		family["inAppOwnershipType"] = "FAMILY_SHARED"
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REVOKE", "", family), false)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})

		// the renewal fails and the store retries it for a while: the Team stays, with no more data
		self.now = start.AddDate(0, 1, 0).Add(25 * time.Hour)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		held := testAppleNotification("DID_FAIL_TO_RENEW", appleGracePeriodSubtype, claims)
		held.SignedDate = self.now.UnixMilli()
		held.RenewalInfo = map[string]any{"originalTransactionId": "team-original", "gracePeriodExpiresDate": float64(self.now.Add(72 * time.Hour).UnixMilli())}
		for range 2 {
			if processed, err := ProcessAppleNotification(ctx, held, []string{"supporter_monthly"}); err != nil || processed {
				t.Fatalf("the grace period: %t %v", processed, err)
			}
		}
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 2)

		renewed := self.apple("team-2", self.now)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "BILLING_RECOVERY", renewed), true)
		self.now = self.now.Add(time.Hour * 24 * 10)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		self.notifyApple(t, ctx, "REFUND", "", renewed)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		// neither a report nor a notice sent again credits a refunded month
		connect.AssertEqual(t, self.verifyApple(t, ctx, renewed, self.networkId), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.notifyApple(t, ctx, "DID_RENEW", "BILLING_RECOVERY", renewed), false)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", renewed), true)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
	})
}

// Google Play's month and year are read back from its API and credited once an order; a year is twelve months' data.
// A license tester's purchase credits nobody, and a voided order ends what it gave.
func TestTeamStorePlay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(t, ctx)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: self.networkId, UserId: self.userId})
		report := func(productId string, token string) string {
			t.Helper()
			result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{ProductId: productId, PurchaseToken: token}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result.Status
		}
		start := self.now.Add(-time.Hour)
		self.play.subscription("token-test", testTeamStoreMonth, "order-test", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		self.play.subscriptions["token-test"]["testPurchase"] = map[string]any{}
		connect.AssertEqual(t, report(testTeamStoreMonth, "token-test"), VerifyPurchaseStatusInvalid)
		self.play.subscription("token-other", testTeamStoreMonth, "order-other", start, start.AddDate(0, 1, 0), server.NewId().String(), "")
		connect.AssertEqual(t, report(testTeamStoreMonth, "token-other"), VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})

		self.play.subscription("token-year", testTeamStoreYear, "order-year", start, start.AddDate(1, 0, 0), self.networkId.String(), "")
		handled, err := self.store.PlayRtdn(ctx, testPlaySubscriptionRtdn(testTeamStoreYear, "token-year", computePlaySubscriptionPurchased))
		connect.AssertEqual(t, handled, true)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, report(testTeamStoreYear, "token-year"), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		grants := 0
		for _, balance := range testTeamBalances(t, ctx, self.networkId) {
			if balance.grantKind == string(model.GrantKindTeam) {
				grants += 1
			}
		}
		connect.AssertEqual(t, grants, 12)
		connect.AssertEqual(t, len(self.play.acknowledges), 1)

		// another product's notice and another order's void stay Pro's
		handled, _ = self.store.PlayRtdn(ctx, testPlaySubscriptionRtdn("example.pro", "token-pro", computePlaySubscriptionPurchased))
		connect.AssertEqual(t, handled, false)
		voided := func(orderId string) bool {
			t.Helper()
			handled, err := self.store.PlayRtdn(ctx, &PlayRtdnMessage{VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{OrderId: orderId}})
			if err != nil {
				t.Fatal(err)
			}
			return handled
		}
		connect.AssertEqual(t, voided("order-pro"), false)
		connect.AssertEqual(t, voided("order-year"), true)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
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
		self.convert(t, ctx)
		for _, refunded := range []map[string]any{claims, unnamed} {
			connect.AssertEqual(t, self.verifyApple(t, ctx, refunded, self.networkId), VerifyPurchaseStatusInvalid)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "SUBSCRIBED", "INITIAL_BUY", refunded), false)
		}
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), true)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		self.notifyApple(t, ctx, "REFUND", "", claims)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})

		self.play.subscription("token-refunded", testTeamStoreMonth, "order-refunded", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		_, err := playHandleVoidedPurchaseNotification(session.Testing_CreateClientSession(ctx, nil), testComputePlayPackage,
			&PlayVoidedPurchaseNotification{PurchaseToken: "token-refunded", OrderId: "order-refunded"})
		connect.AssertEqual(t, err, nil)
		result, err := self.store.VerifyPlay(ctx, "token-refunded", self.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, len(self.play.acknowledges), 0)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
	})
}

// A voided order whose notice was lost is found by the reconciler in the store's own list, and ends the Team it paid
// for once. A dry run ends nothing.
func TestTeamStorePlayVoidIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(t, ctx)
		start := self.now.Add(-time.Hour)
		self.play.subscription("token-1", testTeamStoreMonth, "order-1", start, start.AddDate(0, 1, 0), self.networkId.String(), "")
		result, err := self.store.VerifyPlay(ctx, "token-1", self.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)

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
		}{{true, 1, 5}, {false, 1, 0}, {false, 0, 0}} {
			reconciled, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}, DryRun: run.dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{reconciled.Errors, reconciled.Ended}, []int{0, run.ended})
			connect.AssertEqual(t, self.paid(ctx), []int64{run.paid, 0})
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
		self.convert(t, ctx)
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
			result, err := self.store.VerifyPlay(ctx, purchase.token, self.networkId)
			rename(purchase.table+"_away", purchase.table)
			if err == nil {
				t.Fatalf("%s with no %s: %+v", purchase.token, purchase.table, result)
			}
			result, err = self.store.VerifyPlay(ctx, purchase.token, self.networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
		}
	})
}

// A refunded year ends every month's data at once, and the reversed refund gives each month back to the end it had.
func TestTeamStoreAppleYearRefundReversed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(t, ctx)
		start := self.now.Add(-time.Hour)
		claims := self.appleYear("team-year", start)

		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)
		endTimes, liveCount := self.months(t, ctx)
		connect.AssertEqual(t, []int{len(endTimes), liveCount}, []int{12, 12})

		self.now = self.now.Add(time.Hour)
		self.notifyApple(t, ctx, "REFUND", "", claims)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		_, liveCount = self.months(t, ctx)
		connect.AssertEqual(t, liveCount, 0)

		connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), true)
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
		restoredEndTimes, _ := self.months(t, ctx)
		connect.AssertEqual(t, restoredEndTimes, endTimes)
	})
}

// A refund the App Store takes back after retention deleted the grants it ended gives the Team its months all the same:
// each that is not over once, whole where its grant is gone, and to the end it had. The period came back without them,
// so the Team had neither its data nor its tier.
func TestTeamStoreAppleYearRefundReversedAfterItsGrantsAreDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(t, ctx)
		start := self.now.Add(-time.Hour)
		claims := self.appleYear("team-year-late", start)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)
		endTimes, liveCount := self.months(t, ctx)
		connect.AssertEqual(t, []int{len(endTimes), liveCount}, []int{12, 12})

		// all of them, then all but the last two
		for _, keptCount := range []int{0, 2} {
			self.now = self.now.Add(time.Hour)
			self.notifyApple(t, ctx, "REFUND", "", claims)
			_, liveCount = self.months(t, ctx)
			connect.AssertEqual(t, liveCount, 0)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					DELETE FROM transfer_balance
					WHERE network_id = $1 AND end_time <= $2 AND balance_id NOT IN (
						SELECT balance_id FROM transfer_balance WHERE network_id = $1 ORDER BY start_time DESC LIMIT $3
					)
				`, self.networkId, self.now, keptCount))
			})
			keptEndTimes, _ := self.months(t, ctx)
			connect.AssertEqual(t, len(keptEndTimes), keptCount)

			self.now = self.now.Add(8 * 24 * time.Hour)
			connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), true)
			restoredEndTimes, _ := self.months(t, ctx)
			connect.AssertEqual(t, restoredEndTimes, endTimes)
			connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
			connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)
			// the notice sent again gives nothing twice
			connect.AssertEqual(t, self.notifyApple(t, ctx, "REFUND_REVERSED", "", claims), false)
			restoredEndTimes, _ = self.months(t, ctx)
			connect.AssertEqual(t, restoredEndTimes, endTimes)
		}
	})
}

// A Team the App Store bills buys no second base, and its first further seats by a checkout of their own: once, by who
// pays for the Team. From then on a seat is quoted and approved as any Team's is, the seats keep the Team where the
// store's subscription ends, and Stripe's end of theirs ends it.
func TestTeamStoreFurtherSeats(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(t, ctx)
		restoreCheckoutNow := testSetTeamCheckoutNow(self.now)
		defer restoreCheckoutNow()
		start := self.now.Add(-time.Hour)
		claims := self.apple("team-1", start)
		connect.AssertEqual(t, self.verifyApple(t, ctx, claims, self.networkId), VerifyPurchaseStatusCredited)

		base, err := TeamCheckout(&TeamCheckoutArgs{}, self.owner)
		if err != nil || base.Error == nil || base.Error.Code != PurchaseErrorCodeAlreadySubscribed {
			t.Fatalf("a second base: %+v %v", base, err)
		}
		seats := self.seats(t, self.payer)
		connect.AssertEqual(t, []bool{seats.Sold, seats.Checkout, seats.MayApprove}, []bool{true, true, true})
		quote, err := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: 1}, self.payer)
		connect.AssertEqual(t, err, nil)
		requireTeamSeatError(t, quote.Error, TeamSeatErrorCodeCheckout)

		checkout := func(clientSession *session.ClientSession, count int64) *TeamCheckoutResult {
			t.Helper()
			result, err := CheckoutTeamSeats(&CheckoutTeamSeatsArgs{Seats: count}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		if _, err := CheckoutTeamSeats(&CheckoutTeamSeatsArgs{Seats: 1}, self.admin); err == nil {
			t.Fatal("an Admin bought a seat")
		}
		connect.AssertEqual(t, checkout(self.payer, 0).Error.Code, PurchaseErrorCodeInvalidRequest)
		first := checkout(self.payer, 1)
		if first.Error != nil {
			t.Fatalf("the checkout: %+v", first.Error)
		}
		connect.AssertEqual(t, checkout(self.payer, 1).SessionId, first.SessionId)
		// another number ends the page that was open
		second := checkout(self.payer, 2)
		connect.AssertEqual(t, second.SessionId != first.SessionId, true)
		connect.AssertEqual(t, self.env.checkouts[0]["status"], "expired")
		forms := self.env.postedCheckoutForms()
		connect.AssertEqual(t, len(forms), 2)
		form := forms[1]
		connect.AssertEqual(t, form.Get("line_items[0][price]"), testTeamPriceSeats)
		connect.AssertEqual(t, form.Get("line_items[0][quantity]"), "2")
		connect.AssertEqual(t, form.Has("line_items[1][price]"), false)
		connect.AssertEqual(t, form.Has("client_reference_id"), false)
		for _, name := range []string{stripeMetadataTeam, stripeMetadataTeamSeatsOnly} {
			connect.AssertEqual(t, form.Get("subscription_data[metadata]["+name+"]"), stripeTeamMark)
		}
		connect.AssertEqual(t, form.Get("subscription_data[metadata][network_id]"), self.networkId.String())
		// opening it gave nothing
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})

		// the page is paid; until its invoice comes, no other is opened
		const subscriptionId, invoiceId = "sub_synthetic_seats", "in_synthetic_seats"
		end := self.now.AddDate(0, 1, 0)
		self.env.seats.setSeatsOnly(subscriptionId, self.networkId, "active", self.now, end, 2)
		connect.AssertEqual(t, checkout(self.owner, 2).Error.Code, TeamSeatErrorCodeBusy)
		line := testTeamInvoiceLine(subscriptionId, testTeamPriceSeats, 2*testTeamSeatCents, self.now, end)
		line["quantity"] = 2
		self.env.setInvoice(invoiceId, subscriptionId, "paid", "subscription_create", 2*testTeamSeatCents, line)
		restoreDunningNow := testSetStripeDunningNow(self.now)
		defer func() { restoreDunningNow() }()
		for range 2 {
			self.env.deliverInvoiceEvent(t, self.owner, "invoice.paid", invoiceId)
		}
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 2})
		connect.AssertEqual(t, self.env.confirmedCancellations()[subscriptionId], 0)
		connect.AssertEqual(t, checkout(self.owner, 1).Error.Code, TeamSeatErrorCodeChanged)
		seats = self.seats(t, self.payer)
		connect.AssertEqual(t, []bool{seats.Sold, seats.Checkout}, []bool{true, false})

		// the third further seat is quoted and approved
		approved := self.approve(t, self.payer, *self.quote(t, self.payer, 1).OrderId)
		if approved.Error != nil {
			t.Fatalf("the approval: %+v", approved.Error)
		}
		connect.AssertEqual(t, self.paid(ctx), []int64{5, 3})
		connect.AssertEqual(t, len(self.env.postedCheckoutForms()), 2)
		removed, err := RemoveTeamSeats(&RemoveTeamSeatsArgs{Seats: 1, Renews: 8}, self.payer)
		if err != nil || removed.Error != nil {
			t.Fatalf("the removal: %+v %v", removed, err)
		}
		connect.AssertEqual(t, removed.Seats.Renews, int64(7))

		// the store's payment goes back: the seats keep the Team
		self.notifyApple(t, ctx, "REFUND", "", claims)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 3})
		connect.AssertEqual(t, self.tier(ctx), model.NetworkTierTeam)

		// Stripe ends them: what is paid stays to its end, and nothing renews
		self.env.setSubscriptionStatus(subscriptionId, "canceled")
		self.env.deliverSubscriptionDeleted(t, self.owner, subscriptionId)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 3})
		self.now = end.Add(time.Minute)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		connect.AssertEqual(t, model.GetTeamSeatContract(ctx, self.networkId, 0) == nil, true)
	})
}
