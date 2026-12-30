//go:build sidecar_pending

package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// RTDN's SUBSCRIPTION_CANCELED and SUBSCRIPTION_EXPIRED.
const (
	testPlaySubscriptionCanceled = 3
	testPlaySubscriptionExpired  = 13
)

// One plan at the fake Play and its month, as its tokens change.
type testComputePlayRenewal struct {
	t         testing.TB
	store     *testComputeStoreEnv
	fake      *testComputePlayFake
	play      *ComputePlayStore
	networkId server.Id
	start     time.Time
	end       time.Time
}

// A network whose month of productId was just paid under token.
func newTestComputePlayRenewal(t testing.TB, token string, productId string, orderId string) *testComputePlayRenewal {
	store, fake := newTestComputeStoreEnv(t), newTestComputePlayFake(t)
	self := &testComputePlayRenewal{t: t, store: store, fake: fake, play: newTestComputePlayStore(store, fake), networkId: store.network()}
	self.start = server.NowUtc().AddDate(0, 0, -10).Truncate(time.Second)
	self.end = computePlayMonthAfter(self.start)
	fake.subscription(token, productId, orderId, self.start, self.end, self.networkId.String(), "")
	fake.renewal(token, "SUBSCRIPTION_STATE_ACTIVE", true)
	self.heard(token, productId, computePlaySubscriptionPurchased)
	return self
}

func (self *testComputePlayRenewal) item(productId string, orderId string, expiry time.Time, renews bool) map[string]any {
	item := map[string]any{"productId": productId, "autoRenewingPlan": map[string]any{"autoRenewEnabled": renews}}
	if orderId != "" {
		item["latestSuccessfulOrderId"] = orderId
	}
	if !expiry.IsZero() {
		item["expiryTime"] = expiry.Format(time.RFC3339)
	}
	return item
}

// The token that a change makes, linked to linked, which is over from then on; items as Play lists them, in no order.
func (self *testComputePlayRenewal) replaced(token string, linked string, orderId string, items ...map[string]any) {
	self.fake.stateLock.Lock()
	defer self.fake.stateLock.Unlock()
	lines := []any{}
	for _, item := range items {
		lines = append(lines, item)
	}
	self.fake.subscriptions[token] = map[string]any{
		"startTime": server.NowUtc().Format(time.RFC3339), "subscriptionState": "SUBSCRIPTION_STATE_ACTIVE", "latestOrderId": orderId,
		"acknowledgementState": "ACKNOWLEDGEMENT_STATE_PENDING", "lineItems": lines, "linkedPurchaseToken": linked,
		"externalAccountIdentifiers": map[string]any{"obfuscatedExternalAccountId": self.networkId.String()},
	}
	self.fake.subscriptions[linked]["subscriptionState"] = "SUBSCRIPTION_STATE_EXPIRED"
	self.fake.subscriptions[linked]["canceledStateContext"] = map[string]any{"replacementCancellation": map[string]any{}}
}

// The change to next from the renewal, as Play makes it: the plan in force to the end of its month, and next with no
// expiry.
func (self *testComputePlayRenewal) deferred(token string, linked string, productId string, next string) {
	inForce := self.item(productId, "", self.end, false)
	inForce["deferredItemReplacement"] = map[string]any{"productId": next}
	self.replaced(token, linked, "", self.item(next, "", time.Time{}, true), inForce)
}

func (self *testComputePlayRenewal) heard(token string, productId string, kind int) {
	self.t.Helper()
	// Play sends a notice again when it likes
	for range 2 {
		if handled, err := self.play.Rtdn(self.store.ctx, testPlaySubscriptionRtdn(productId, token, kind)); !handled || err != nil {
			self.t.Fatalf("notification %d of %s: %t %v", kind, token, handled, err)
		}
	}
}

// The months credited so far, whole ones, the plan in force until end, and the one it renews as.
func (self *testComputePlayRenewal) want(label string, inForce sidecar.ComputeTier, renews sidecar.ComputeTier, end time.Time, months ...sidecar.ComputeTier) {
	self.t.Helper()
	credits := 0.0
	for _, month := range months {
		credits += testComputeTierGrantCredits(month, testComputeCpu1HourNanoUsd)
	}
	if credited := self.store.credited(self.networkId); !testComputeCreditedIs(credited, credits) {
		self.t.Fatalf("%s: credited %v, want the months %v, %v", label, credited, months, credits)
	}
	if plan := self.store.plan(self.networkId); !plan.On || plan.Tier != renews {
		self.t.Fatalf("%s: renews %+v, want %s", label, plan, renews.Name())
	}
	if self.store.count(`SELECT count(*) FROM compute_tier WHERE network_id = $1 AND tier = $2 AND period_end = $3`,
		self.networkId, int16(inForce), end.UTC()) != 1 {
		self.t.Fatalf("%s: the plan in force isn't %s until %s", label, inForce.Name(), end)
	}
}

// Another plan from the next renewal at Google Play: its new token credits nothing for the month that was paid under the
// old one, whichever of the app's report and Play's notice comes, and says what renews next. At the renewal the next
// plan's month is credited whole, once.
func TestPlayChangeFromTheNextRenewalCreditsOnceEach(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for i, move := range []struct {
			from string
			to   string
			old  sidecar.ComputeTier
			next sidecar.ComputeTier
		}{
			{from: testComputePro, to: testComputeMini, old: sidecar.ComputeTierPro, next: sidecar.ComputeTierMini},
			{from: testComputeMini, to: testComputeUltra, old: sidecar.ComputeTierMini, next: sidecar.ComputeTierUltra},
		} {
			first, waits := fmt.Sprintf("token_synthetic_first_%d", i), fmt.Sprintf("token_synthetic_deferred_%d", i)
			order, nextOrder := fmt.Sprintf("GPA.5555-5555-5555-5555%d", 2*i), fmt.Sprintf("GPA.5555-5555-5555-5555%d", 2*i+1)
			renewal := newTestComputePlayRenewal(tb, first, move.from, order)
			renewal.want("bought", move.old, move.old, renewal.end, move.old)
			renewal.deferred(waits, first, move.from, move.to)
			if result := testPlayReport(renewal.store.ctx, renewal.play, renewal.networkId, move.to, waits); result.Status != VerifyPurchaseStatusAlreadyCredited {
				tb.Fatalf("the change's report: %s", result.Status)
			}
			renewal.heard(waits, move.to, computePlaySubscriptionPurchased)
			renewal.want("the change", move.old, move.next, renewal.end, move.old)

			// the month ends: the next plan has an order and an expiry of its own, and the old one expired
			next := computePlayMonthAfter(renewal.end)
			renewal.fake.stateLock.Lock()
			renewal.fake.subscriptions[waits]["latestOrderId"] = nextOrder
			renewal.fake.subscriptions[waits]["lineItems"] = []any{
				renewal.item(move.from, "", renewal.end, false), renewal.item(move.to, nextOrder, next, true),
			}
			renewal.fake.stateLock.Unlock()
			renewal.heard(waits, move.to, computePlaySubscriptionRenewed)
			renewal.want("the renewal", move.next, move.next, next, move.old, move.next)
			if len(renewal.fake.refunded()) != 0 {
				tb.Fatalf("refunded %v", renewal.fake.refunded())
			}
		}
	})
}

// A change that waits is taken back, and chosen anew, within one month: each makes a token, and none credits the month
// again, which stays the first order's. A refund of that order reverses it whatever token stands. Play tells of the token that
// is over first, which leaves the plan as it was.
func TestPlayChangeTakenBackCreditsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputePlayRenewal(tb, "token_synthetic_first", testComputePro, "GPA.6666-6666-6666-66661")
		pro, mini := sidecar.ComputeTierPro, sidecar.ComputeTierMini
		renewal.deferred("token_synthetic_deferred", "token_synthetic_first", testComputePro, testComputeMini)
		renewal.heard("token_synthetic_first", testComputePro, testPlaySubscriptionExpired)
		renewal.want("the token before the change", pro, pro, renewal.end, pro)
		renewal.heard("token_synthetic_deferred", testComputeMini, computePlaySubscriptionPurchased)
		renewal.want("the change", pro, mini, renewal.end, pro)
		// WITHOUT_PRORATION keeps the billing date and charges nothing
		renewal.replaced("token_synthetic_kept", "token_synthetic_deferred", "GPA.6666-6666-6666-66662", renewal.item(testComputePro, "GPA.6666-6666-6666-66662", renewal.end, true))
		renewal.heard("token_synthetic_deferred", testComputePro, testPlaySubscriptionExpired)
		renewal.want("the token before the change was taken back", pro, mini, renewal.end, pro)
		if result := testPlayReport(renewal.store.ctx, renewal.play, renewal.networkId, testComputePro, "token_synthetic_kept"); result.Status != VerifyPurchaseStatusAlreadyCredited {
			tb.Fatalf("the report of what was taken back: %s", result.Status)
		}
		renewal.heard("token_synthetic_kept", testComputePro, computePlaySubscriptionPurchased)
		renewal.want("taken back", pro, pro, renewal.end, pro)
		renewal.deferred("token_synthetic_again", "token_synthetic_kept", testComputePro, testComputeMini)
		renewal.heard("token_synthetic_again", testComputeMini, computePlaySubscriptionPurchased)
		renewal.want("chosen again", pro, mini, renewal.end, pro)
		if lot := renewal.store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.6666-6666-6666-66661"); lot == nil || lot.ReversedTime != nil {
			tb.Fatalf("the month's lot: %+v", lot)
		}
		if lot := renewal.store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.6666-6666-6666-66662"); lot != nil {
			tb.Fatalf("an order that charged nothing credited %+v", lot)
		}
		// Play turns the subscription off with a change waiting: nothing renews
		renewal.fake.stateLock.Lock()
		for _, item := range renewal.fake.subscriptions["token_synthetic_again"]["lineItems"].([]any) {
			item.(map[string]any)["autoRenewingPlan"] = map[string]any{"autoRenewEnabled": false}
		}
		renewal.fake.subscriptions["token_synthetic_again"]["subscriptionState"] = "SUBSCRIPTION_STATE_CANCELED"
		renewal.fake.stateLock.Unlock()
		renewal.heard("token_synthetic_again", testComputeMini, testPlaySubscriptionCanceled)
		if plan := renewal.store.plan(renewal.networkId); plan.On {
			tb.Fatalf("stopped with a change waiting: %+v", plan)
		}
	})
}

// The items as Play lists them, in either order: the one in force first, what renews next, and which month is a
// renewal's.
func TestComputePlayItemInForce(t *testing.T) {
	at := func(days int) string {
		return time.Date(2027, time.January, 1+days, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	}
	waits := &PlaySubscriptionPurchaseLineItem{ProductId: "old", ExpiryTime: at(20), DeferredItemReplacement: &PlayDeferredItemReplacement{ProductId: "next"}}
	next := &PlaySubscriptionPurchaseLineItem{ProductId: "next"}
	expired := &PlaySubscriptionPurchaseLineItem{ProductId: "old", ExpiryTime: at(20)}
	renewed := &PlaySubscriptionPurchaseLineItem{ProductId: "next", ExpiryTime: at(50)}
	for _, test := range []struct {
		name    string
		items   []*PlaySubscriptionPurchaseLineItem
		inForce string
		renewal bool
	}{
		{name: "a change that waits", items: []*PlaySubscriptionPurchaseLineItem{waits, next}, inForce: "old"},
		{name: "renewed as the next plan", items: []*PlaySubscriptionPurchaseLineItem{expired, renewed}, inForce: "next", renewal: true},
		{name: "one plan", items: []*PlaySubscriptionPurchaseLineItem{expired}, inForce: "old"},
	} {
		for range 2 {
			sub := &computePlaySubscription{}
			sub.LineItems = test.items
			sub.inForceFirst()
			if sub.LineItems[0].ProductId != test.inForce || sub.replacedAtRenewal() != test.renewal {
				t.Errorf("%s: %s in force, a renewal's month %t", test.name, sub.LineItems[0].ProductId, sub.replacedAtRenewal())
			}
			if len(test.items) == 2 {
				test.items = []*PlaySubscriptionPurchaseLineItem{test.items[1], test.items[0]}
			}
		}
	}
}

// A month as Play bills it keeps the day, or takes the month's last one.
func TestComputePlayMonthAfter(t *testing.T) {
	day := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, 9, 0, 0, 0, time.UTC)
	}
	for start, want := range map[time.Time]time.Time{
		day(2027, time.January, 31): day(2027, time.February, 28), day(2028, time.January, 30): day(2028, time.February, 29),
		day(2027, time.March, 31): day(2027, time.April, 30), day(2027, time.December, 15): day(2028, time.January, 15),
	} {
		if end := computePlayMonthAfter(start); !end.Equal(want) {
			t.Errorf("a month from %s ends %s, want %s", start, end, want)
		}
	}
}
