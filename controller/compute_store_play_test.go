//go:build sidecar_pending

package controller

// Google Play's compute tiers on the private stack's PostgreSQL and Redis against a fake Android Publisher API
// (BAL-M12-10; DESIGN-COMPUTE §9.5, §9.11, §9.12, §48.5, §48.6, D-BAL-8, D-TIER-2, D-TIER-12, D-TIER-18; TIER-2,
// TIER-7, TIER-8 and TIER-11's grant part at the store): a tier's period credited its month's grant once by its order
// id and acknowledged after, a one-time notice of the family crediting nothing; a subscription's renewals credited
// once each under one token, through a billing retry; replacements granting the difference, one replacing Pro's own
// subscription the whole; a voided purchase reversing the lot; a gone network's order refunded; a purchase naming no
// account binding as Pro's do; a tier granting Pro through Pro's cycle chain and Pro's messages reaching no compute
// path; and a pending purchase answering pending. Under -tags sidecar_pending, since the ledger's tables are MG-C1's.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The fake's package.
const testComputePlayPackage = "network.ur.example"

// A fake Android Publisher API for compute: one-time products and their consumes, subscriptions and their
// acknowledgements, cancels and deferrals, and order refunds.
type testComputePlayFake struct {
	stateLock     sync.Mutex
	products      map[string]map[string]any
	subscriptions map[string]map[string]any
	consumes      []string
	acknowledges  []string
	refunds       []string
	// the bodies of the cancels and deferrals, by token
	cancels map[string][]map[string]any
	defers  map[string][]map[string]any
	// called at each consume with its token, before the fake marks it consumed
	onConsume func(token string)
	server    *httptest.Server
}

func newTestComputePlayFake(t testing.TB) *testComputePlayFake {
	fake := &testComputePlayFake{
		products: map[string]map[string]any{}, subscriptions: map[string]map[string]any{},
		cancels: map[string][]map[string]any{}, defers: map[string][]map[string]any{},
	}
	writeJson := func(w http.ResponseWriter, status int, object any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(object)
	}
	prefix := "/androidpublisher/v3/applications/{pkg}/"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"purchases/products/{productId}/tokens/{token}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		purchase, ok := fake.products[r.PathValue("productId")+"/"+r.PathValue("token")]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJson(w, http.StatusOK, purchase)
	})
	mux.HandleFunc("POST "+prefix+"purchases/products/{productId}/tokens/{tokenAction}", func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutSuffix(r.PathValue("tokenAction"), ":consume")
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		fake.stateLock.Lock()
		onConsume := fake.onConsume
		fake.stateLock.Unlock()
		if onConsume != nil {
			onConsume(token)
		}
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		fake.consumes = append(fake.consumes, token)
		if purchase, ok := fake.products[r.PathValue("productId")+"/"+token]; ok {
			purchase["consumptionState"] = 1
		}
		writeJson(w, http.StatusOK, map[string]any{})
	})
	mux.HandleFunc("GET "+prefix+"purchases/subscriptionsv2/tokens/{token}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		sub, ok := fake.subscriptions[r.PathValue("token")]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJson(w, http.StatusOK, sub)
	})
	mux.HandleFunc("POST "+prefix+"purchases/subscriptionsv2/tokens/{tokenAction}", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		json.NewDecoder(r.Body).Decode(&body)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		token, action, _ := strings.Cut(r.PathValue("tokenAction"), ":")
		sub, ok := fake.subscriptions[token]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		item := sub["lineItems"].([]any)[0].(map[string]any)
		switch action {
		case "cancel":
			fake.cancels[token] = append(fake.cancels[token], body)
			sub["subscriptionState"] = "SUBSCRIPTION_STATE_CANCELED"
			item["autoRenewingPlan"] = map[string]any{"autoRenewEnabled": false}
			writeJson(w, http.StatusOK, map[string]any{})
		case "defer":
			fake.defers[token] = append(fake.defers[token], body)
			deferral, _ := body["deferralContext"].(map[string]any)
			wait, err := time.ParseDuration(fmt.Sprint(deferral["deferDuration"]))
			expiry, expiryErr := time.Parse(time.RFC3339, fmt.Sprint(item["expiryTime"]))
			if err != nil || expiryErr != nil || wait < 24*time.Hour || deferral["etag"] != sub["etag"] {
				writeJson(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
				return
			}
			item["expiryTime"] = expiry.Add(wait).Format(time.RFC3339)
			sub["etag"] = fmt.Sprintf("etag_%d", len(fake.defers[token]))
			writeJson(w, http.StatusOK, map[string]any{"itemExpiryTimeDetails": []any{map[string]any{"productId": item["productId"], "expiryTime": item["expiryTime"]}}})
		default:
			writeJson(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	})
	mux.HandleFunc("POST "+prefix+"purchases/subscriptions/{subscriptionId}/tokens/{tokenAction}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		token, _ := strings.CutSuffix(r.PathValue("tokenAction"), ":acknowledge")
		fake.acknowledges = append(fake.acknowledges, token)
		if sub, ok := fake.subscriptions[token]; ok {
			sub["acknowledgementState"] = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		}
		writeJson(w, http.StatusOK, map[string]any{})
	})
	mux.HandleFunc("POST "+prefix+"orders/{orderAction}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		orderId, _ := strings.CutSuffix(r.PathValue("orderAction"), ":refund")
		fake.refunds = append(fake.refunds, orderId)
		writeJson(w, http.StatusOK, map[string]any{})
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// A consumable's purchase: purchased unless state says otherwise, named by account where given.
func (self *testComputePlayFake) product(productId string, token string, orderId string, state int, account string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	purchase := map[string]any{"purchaseTimeMillis": fmt.Sprint(server.NowUtc().UnixMilli()), "purchaseState": state, "consumptionState": 0, "orderId": orderId, "purchaseType": 1}
	if account != "" {
		purchase["obfuscatedExternalAccountId"] = account
	}
	self.products[productId+"/"+token] = purchase
}

// A subscription as subscriptionsv2 answers it, its current period paid by orderId, linked to linked where given.
func (self *testComputePlayFake) subscription(token string, productId string, orderId string, start time.Time, expiry time.Time, account string, linked string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sub := map[string]any{
		"startTime": start.Format(time.RFC3339), "subscriptionState": "SUBSCRIPTION_STATE_ACTIVE", "latestOrderId": orderId,
		"acknowledgementState": "ACKNOWLEDGEMENT_STATE_PENDING",
		"lineItems":            []any{map[string]any{"productId": productId, "expiryTime": expiry.Format(time.RFC3339), "latestSuccessfulOrderId": orderId}},
	}
	if account != "" {
		sub["externalAccountIdentifiers"] = map[string]any{"obfuscatedExternalAccountId": account}
	}
	if linked != "" {
		sub["linkedPurchaseToken"] = linked
	}
	self.subscriptions[token] = sub
}

func (self *testComputePlayFake) consumeCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.consumes)
}

func (self *testComputePlayFake) refunded() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.refunds...)
}

// The Play paths over the store env, at the fake.
func newTestComputePlayStore(store *testComputeStoreEnv, fake *testComputePlayFake) *ComputePlayStore {
	return NewComputePlayStore(nil, store.deps, &ComputePlayApi{
		BaseUrl:     func() string { return fake.server.URL },
		PackageName: func() string { return testComputePlayPackage },
		AuthHeader:  func(ctx context.Context, header http.Header) {},
	})
}

// A report from networkId's app.
func testPlayReport(ctx context.Context, play *ComputePlayStore, networkId server.Id, productId string, token string) *VerifyStorePurchaseResult {
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
	result, err := play.VerifyPurchase(&VerifyPlayPurchaseArgs{ProductId: productId, PurchaseToken: token}, clientSession)
	if err != nil {
		return &VerifyStorePurchaseResult{Status: "error: " + err.Error()}
	}
	return result
}

// The RTDN of a subscription of productId and token.
func testPlaySubscriptionRtdn(productId string, token string, kind int) *PlayRtdnMessage {
	return &PlayRtdnMessage{PackageName: testComputePlayPackage, SubscriptionNotification: &PlaySubscriptionNotification{
		NotificationType: kind, PurchaseToken: token, SubscriptionId: productId,
	}}
}

// A tier's first period is credited its month's grant once by its order id, by the app's report or the RTDN, and the
// purchase acknowledged; a one-time notice of the family is acknowledged and credits nothing, since no compute product
// is a one-time product (§48.7).
func TestPlayTierCreditedOnceByReportOrRtdn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		fake.subscription("token_synthetic_one", testComputeMini, "GPA.0000-0000-0000-00001", start, start.AddDate(0, 1, 0), networkId.String(), "")
		if result := testPlayReport(store.ctx, play, networkId, testComputeMini, "token_synthetic_one"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the report: %s", result.Status)
		}
		if handled, err := play.Rtdn(store.ctx, testPlaySubscriptionRtdn(testComputeMini, "token_synthetic_one", computePlaySubscriptionPurchased)); !handled || err != nil {
			tb.Fatalf("the notification: %t %v", handled, err)
		}
		if result := testPlayReport(store.ctx, play, networkId, testComputeMini, "token_synthetic_one"); result.Status != VerifyPurchaseStatusAlreadyCredited {
			tb.Fatalf("the report again: %s", result.Status)
		}
		if handled, err := play.Rtdn(store.ctx, &PlayRtdnMessage{PackageName: testComputePlayPackage, OneTimeProductNotification: &PlayOneTimeProductNotification{
			NotificationType: 1, PurchaseToken: "token_synthetic_one_time", Sku: testComputeMini,
		}}); !handled || err != nil {
			tb.Fatalf("a one-time notice of a tier: %t %v", handled, err)
		}
		if result := testPlayReport(store.ctx, play, networkId, "compute.credits_25", "token_synthetic_retired"); result.Status != VerifyPurchaseStatusInvalid {
			tb.Fatalf("a retired consumable's report: %s", result.Status)
		}
		if !testComputeCreditedIs(store.credited(networkId), testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)) || fake.consumeCount() != 0 {
			tb.Fatalf("credited %v, consumed %d times", store.credited(networkId), fake.consumeCount())
		}
	})
}

// A database that does not answer says nothing of whose a tier's purchase is: the report fails and is sent again, where
// an invalid answer would have the app finish a purchase that was paid.
func TestPlayTierLookupFailsAndIsAskedAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		rename := func(from string, to string) {
			server.Tx(store.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(store.ctx, `ALTER TABLE `+from+` RENAME TO `+to))
			})
		}
		start := server.NowUtc()
		for i, purchase := range []struct {
			token   string
			account string
			table   string
		}{
			{"token_synthetic_named", networkId.String(), "subscription_payment"},
			{"token_synthetic_unnamed", "", "play_purchase_binding"},
		} {
			orderId := fmt.Sprintf("GPA.0000-0000-0000-0001%d", i)
			fake.subscription(purchase.token, testComputeMini, orderId, start, start.AddDate(0, 1, 0), purchase.account, "")
			rename(purchase.table, purchase.table+"_away")
			result := testPlayReport(store.ctx, play, networkId, testComputeMini, purchase.token)
			rename(purchase.table+"_away", purchase.table)
			if !strings.HasPrefix(result.Status, "error: ") {
				tb.Fatalf("%s with no %s: %s", purchase.token, purchase.table, result.Status)
			}
			if result := testPlayReport(store.ctx, play, networkId, testComputeMini, purchase.token); result.Status != VerifyPurchaseStatusCredited {
				tb.Fatalf("%s asked again: %s", purchase.token, result.Status)
			}
		}
	})
}

// A subscription's periods are credited once each by their own order ids under one purchase token, never by the
// token, which renewals share, and the purchase is acknowledged. Play's billing retry, the subscription in grace and
// then on hold, credits nothing until SUBSCRIPTION_RECOVERED, whose period is credited once.
func TestPlayRenewalsCreditedOnceEachUnderOneToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		rtdn := func(kind int) {
			tb.Helper()
			if handled, err := play.Rtdn(store.ctx, testPlaySubscriptionRtdn(testComputePro, "token_synthetic_sub", kind)); !handled || err != nil {
				tb.Fatalf("notification %d: %t %v", kind, handled, err)
			}
		}
		fake.subscription("token_synthetic_sub", testComputePro, "GPA.1111-1111-1111-11111", start, start.AddDate(0, 1, 0), networkId.String(), "")
		rtdn(computePlaySubscriptionPurchased)
		fake.subscription("token_synthetic_sub", testComputePro, "GPA.1111-1111-1111-11111..0", start, start.AddDate(0, 2, 0), networkId.String(), "")
		rtdn(computePlaySubscriptionRenewed)
		rtdn(computePlaySubscriptionRenewed)
		if result := testPlayReport(store.ctx, play, networkId, testComputePro, "token_synthetic_sub"); result.Status != VerifyPurchaseStatusAlreadyCredited {
			tb.Fatalf("the report of a credited period: %s", result.Status)
		}
		month := testComputeTierGrantCredits(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)
		if !testComputeCreditedIs(store.credited(networkId), 2*month) || store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.1111-1111-1111-11111..0") == nil ||
			store.lot(sidecarmodel.ComputeMarketGooglePlay, "token_synthetic_sub") != nil {
			tb.Fatalf("two periods credited %v", store.credited(networkId))
		}
		const (
			// RTDN's SUBSCRIPTION_ON_HOLD and SUBSCRIPTION_IN_GRACE_PERIOD
			onHold  = 5
			inGrace = 6
		)
		fake.renewal("token_synthetic_sub", "SUBSCRIPTION_STATE_IN_GRACE_PERIOD", true)
		rtdn(inGrace)
		if result := testPlayReport(store.ctx, play, networkId, testComputePro, "token_synthetic_sub"); result.Status != VerifyPurchaseStatusPending {
			tb.Fatalf("a period in grace reported: %s", result.Status)
		}
		fake.renewal("token_synthetic_sub", "SUBSCRIPTION_STATE_ON_HOLD", true)
		rtdn(onHold)
		fake.subscription("token_synthetic_sub", testComputePro, "GPA.1111-1111-1111-11111..1", start, start.AddDate(0, 3, 0), networkId.String(), "")
		rtdn(computePlaySubscriptionRecovered)
		rtdn(computePlaySubscriptionRecovered)
		if !testComputeCreditedIs(store.credited(networkId), 3*month) {
			tb.Fatalf("after the billing retry %v credited", store.credited(networkId))
		}
	})
}

// Replacements, upgrades Play prorates, grant the new tier's grant less the old tier's for the part of its period
// Play gives back, so two changes in a sitting grant about the largest tier's grant (TIER-2); one that keeps the old
// plan's billing date, as the app asks Play for, the part of the difference it is charged, an hour's in the last hour;
// a tier bought again for a whole month grants the whole, and so does a replacement of Pro's own subscription, none of
// compute's.
func TestPlayReplacementGrantsTheDifference(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		linked := ""
		for i, productId := range []string{testComputeMini, testComputePro, testComputeUltra} {
			token := fmt.Sprintf("token_synthetic_plan_%d", i)
			changed := start.Add(time.Duration(i) * time.Minute)
			fake.subscription(token, productId, fmt.Sprintf("GPA.2222-2222-2222-2222%d", i), changed, changed.AddDate(0, 1, 0), networkId.String(), linked)
			if result := testPlayReport(store.ctx, play, networkId, productId, token); result.Status != VerifyPurchaseStatusCredited {
				tb.Fatalf("change %d: %s", i, result.Status)
			}
			linked = token
		}
		ultra := testComputeTierGrantCredits(sidecar.ComputeTierUltra, testComputeCpu1HourNanoUsd)
		if credited := store.credited(networkId); credited < ultra-0.1 || ultra+0.1 < credited {
			tb.Fatalf("two replacements in a sitting credited %v credits, not about the largest tier's %v", credited, ultra)
		}
		// the billing date kept: the replaced plan has expired, and the new one's expiry is when it was to renew
		kept := store.network()
		changed := start.Truncate(time.Second)
		end := changed.Add(time.Hour)
		begin := computePlayMonths(end, -1)
		fake.subscription("token_synthetic_kept_mini", testComputeMini, "GPA.2222-2222-2222-22226", begin, end, kept.String(), "")
		if result := testPlayReport(store.ctx, play, kept, testComputeMini, "token_synthetic_kept_mini"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the plan before the last hour: %s", result.Status)
		}
		before := store.credited(kept)
		fake.subscription("token_synthetic_kept_mini", testComputeMini, "GPA.2222-2222-2222-22226", begin, changed, kept.String(), "")
		fake.subscription("token_synthetic_kept_ultra", testComputeUltra, "GPA.2222-2222-2222-22227", changed, end, kept.String(), "token_synthetic_kept_mini")
		if result := testPlayReport(store.ctx, play, kept, testComputeUltra, "token_synthetic_kept_ultra"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the replacement in the last hour: %s", result.Status)
		}
		part := float64(time.Hour) / float64(end.Sub(begin))
		if want := (ultra - testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)) * part; !testComputeCreditedIs(store.credited(kept)-before, want) || 1 < want {
			tb.Fatalf("a replacement an hour before the renewal credited %v, want %v", store.credited(kept)-before, want)
		}
		// a plan cancelled and bought again, a whole month charged: Play may end it seconds short of the calendar's
		again := store.network()
		fake.subscription("token_synthetic_before", testComputeMini, "GPA.2222-2222-2222-22224", changed.Add(-20*24*time.Hour), changed.Add(10*24*time.Hour), again.String(), "")
		if result := testPlayReport(store.ctx, play, again, testComputeMini, "token_synthetic_before"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the plan before it was bought again: %s", result.Status)
		}
		before = store.credited(again)
		fake.subscription("token_synthetic_before", testComputeMini, "GPA.2222-2222-2222-22224", changed.Add(-20*24*time.Hour), changed, again.String(), "")
		fake.subscription("token_synthetic_again", testComputeMini, "GPA.2222-2222-2222-22225", changed, computePlayMonths(changed, 1).Add(-2*time.Second), again.String(), "token_synthetic_before")
		if result := testPlayReport(store.ctx, play, again, testComputeMini, "token_synthetic_again"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the plan bought again: %s", result.Status)
		}
		if mini := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd); !testComputeCreditedIs(store.credited(again)-before, mini) {
			tb.Fatalf("a month paid whole credited %v, want %v", store.credited(again)-before, mini)
		}
		fromPro := store.network()
		fake.subscription("token_synthetic_pro_plan", "supporter_monthly_26", "GPA.2222-2222-2222-22229", start, start.AddDate(0, 1, 0), fromPro.String(), "")
		fake.subscription("token_synthetic_from_pro", testComputeMini, "GPA.2222-2222-2222-22228", start.Add(time.Minute), start.Add(time.Minute).AddDate(0, 1, 0), fromPro.String(), "token_synthetic_pro_plan")
		if result := testPlayReport(store.ctx, play, fromPro, testComputeMini, "token_synthetic_from_pro"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the replacement of Pro: %s", result.Status)
		}
		if mini := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd); !testComputeCreditedIs(store.credited(fromPro), mini) {
			tb.Fatalf("the replacement of Pro credited %v, not the whole grant %v", store.credited(fromPro), mini)
		}
	})
}

// A plan bought on the 31st has a first month of 28 days in February. A replacement within it is credited for its part of
// those 28 days, which is what Play charges, not of the 31 a calendar month before its end has; and one that begins a
// month of its own on the 31st is no replacement that keeps the old plan's. One with a month of its own gives back the
// rest of the month the old plan was in, as long as that one was.
func TestPlayReplacementReckonsAShortMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		account := server.NewId().String()
		day := func(month time.Month, day int) time.Time {
			return time.Date(2027, month, day, 12, 0, 0, 0, time.UTC)
		}
		mini := testComputeTierGrantNanoUsd(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		ultra := testComputeTierGrantNanoUsd(sidecar.ComputeTierUltra, testComputeCpu1HourNanoUsd)
		product, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierUltra)
		for index, test := range []struct {
			name string
			// the replaced plan's start and end, and the replacement's
			oldStart time.Time
			oldEnd   time.Time
			start    time.Time
			end      time.Time
			want     int64
		}{
			{name: "in a first month of 28 days", oldStart: day(time.January, 31), oldEnd: day(time.February, 14), start: day(time.February, 14), end: day(time.February, 28),
				want: (ultra - mini) / 2},
			{name: "in a later month", oldStart: day(time.January, 10), oldEnd: day(time.March, 27), start: day(time.March, 27), end: day(time.April, 10),
				want: (ultra - mini) * 14 / 31},
			{name: "with a month of its own from the 31st", oldStart: day(time.January, 10), oldEnd: day(time.February, 10), start: day(time.January, 31), end: day(time.February, 28),
				want: ultra - mini*10/31},
			{name: "with a month of its own, in the old one's first of 28 days", oldStart: day(time.January, 31), oldEnd: day(time.February, 28), start: day(time.February, 14), end: day(time.March, 14),
				want: ultra - mini*14/28},
			{name: "with a month of its own, in the old one's second", oldStart: day(time.January, 31), oldEnd: day(time.March, 31), start: day(time.March, 10), end: day(time.April, 10),
				want: ultra - mini*21/31},
		} {
			oldToken, token := fmt.Sprintf("token_synthetic_short_old_%d", index), fmt.Sprintf("token_synthetic_short_%d", index)
			orderId := fmt.Sprintf("GPA.5555-5555-5555-5555%d", index)
			fake.subscription(oldToken, testComputeMini, orderId+"0", test.oldStart, test.oldEnd, account, "")
			fake.subscription(token, testComputeUltra, orderId, test.start, test.end, account, oldToken)
			sub, err := play.subscription(store.ctx, token)
			if err != nil {
				tb.Fatal(err)
			}
			// each division rounds down to the nano-USD
			if got, err := play.periodGrant(store.ctx, product, sub, orderId); err != nil || got < test.want-1 || test.want+1 < got {
				tb.Errorf("a replacement %s credits %d nano-USD, %v, want %d", test.name, got, err, test.want)
			}
		}
	})
}

// The month a replacement falls in is the one Play charges a part of: one that ends on March 31 began on February 28; a
// second replacement in a plan's first month is still in the month the first plan began; and a plan that took a month of
// its own as it replaced another began that month itself. Plans changed a minute apart in one sitting are all in the month
// the first of them began.
func TestPlayReplacementFindsTheMonthItFallsIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		account := server.NewId().String()
		day := func(month time.Month, day int) time.Time {
			return time.Date(2027, month, day, 12, 0, 0, 0, time.UTC)
		}
		mini := testComputeTierGrantNanoUsd(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		pro := testComputeTierGrantNanoUsd(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)
		ultra := testComputeTierGrantNanoUsd(sidecar.ComputeTierUltra, testComputeCpu1HourNanoUsd)
		product, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierUltra)
		type plan struct {
			productId string
			start     time.Time
			end       time.Time
		}
		for index, test := range []struct {
			name string
			// each plan replaces the one before it, and the last one's first period is credited
			plans []plan
			want  int64
		}{
			{name: "in a month that ends on the 31st", plans: []plan{
				{productId: testComputeMini, start: day(time.January, 31), end: day(time.March, 17)},
				{productId: testComputeUltra, start: day(time.March, 17), end: day(time.March, 31)},
			}, want: (ultra - mini) * 14 / 31},
			{name: "that is the second in a first month of 28 days", plans: []plan{
				{productId: testComputeMini, start: day(time.January, 31), end: day(time.February, 7)},
				{productId: testComputePro, start: day(time.February, 7), end: day(time.February, 14)},
				{productId: testComputeUltra, start: day(time.February, 14), end: day(time.February, 28)},
			}, want: (ultra - pro) / 2},
			{name: "of a plan that began its own month on the 31st", plans: []plan{
				{productId: testComputeMini, start: day(time.January, 10), end: day(time.January, 31)},
				{productId: testComputePro, start: day(time.January, 31), end: day(time.February, 14)},
				{productId: testComputeUltra, start: day(time.February, 14), end: day(time.February, 28)},
			}, want: (ultra - pro) / 2},
			{name: "that is the second in one sitting", plans: []plan{
				{productId: testComputeMini, start: day(time.May, 5), end: day(time.May, 5).Add(time.Minute)},
				{productId: testComputePro, start: day(time.May, 5).Add(time.Minute), end: day(time.May, 5).Add(2 * time.Minute)},
				{productId: testComputeUltra, start: day(time.May, 5).Add(2 * time.Minute), end: day(time.June, 5)},
			}, want: (ultra - pro) * (31*24*60 - 2) / (31 * 24 * 60)},
			{name: "of a plan changed in the minute it was bought, on the 31st", plans: []plan{
				{productId: testComputeMini, start: day(time.January, 31), end: day(time.January, 31).Add(30 * time.Second)},
				{productId: testComputePro, start: day(time.January, 31).Add(30 * time.Second), end: day(time.February, 14)},
				{productId: testComputeUltra, start: day(time.February, 14), end: day(time.February, 28)},
			}, want: (ultra - pro) / 2},
			{name: "of a plan that began its own month in the sitting", plans: []plan{
				{productId: testComputeMini, start: day(time.May, 5), end: day(time.May, 5).Add(time.Minute)},
				{productId: testComputePro, start: day(time.May, 5).Add(time.Minute), end: day(time.May, 20)},
				{productId: testComputeUltra, start: day(time.May, 20), end: day(time.June, 5).Add(time.Minute)},
			}, want: (ultra - pro) * (16*24*60 + 1) / (31 * 24 * 60)},
		} {
			token, orderId := "", ""
			for planIndex, plan := range test.plans {
				linked := token
				token = fmt.Sprintf("token_synthetic_month_%d_%d", index, planIndex)
				orderId = fmt.Sprintf("GPA.6666-6666-6666-666%d%d", index, planIndex)
				fake.subscription(token, plan.productId, orderId, plan.start, plan.end, account, linked)
			}
			sub, err := play.subscription(store.ctx, token)
			if err != nil {
				tb.Fatal(err)
			}
			// each division rounds down to the nano-USD
			if got, err := play.periodGrant(store.ctx, product, sub, orderId); err != nil || got < test.want-1 || test.want+1 < got {
				tb.Errorf("a replacement %s credits %d nano-USD, %v, want %d", test.name, got, err, test.want)
			}
		}

		// and a period's Pro begins where the last one ended
		fake.subscription("token_synthetic_month_31", testComputeMini, "GPA.6666-6666-6666-66690", day(time.January, 31), day(time.March, 31), account, "")
		sub, err := play.subscription(store.ctx, "token_synthetic_month_31")
		if err != nil {
			tb.Fatal(err)
		}
		if start, end, err := computePlayPaidPeriod(sub); err != nil || !start.Equal(day(time.February, 28)) || !end.Equal(day(time.March, 31)) {
			tb.Errorf("the period that ends on March 31 is %s to %s, %v", start, end, err)
		}
	})
}

// A voided purchase reverses its order's lot; a voided order compute never credited is left to Pro's paths.
func TestPlayVoidedPurchaseReversesTheLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		fake.subscription("token_synthetic_voided", testComputeUltra, "GPA.3333-3333-3333-33333", start, start.AddDate(0, 1, 0), networkId.String(), "")
		if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, "token_synthetic_voided"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the report: %s", result.Status)
		}
		handled, err := play.Rtdn(store.ctx, &PlayRtdnMessage{PackageName: testComputePlayPackage, VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{
			PurchaseToken: "token_synthetic_voided", OrderId: "GPA.3333-3333-3333-33333", ProductType: 1, RefundType: 1,
		}})
		if !handled || err != nil {
			tb.Fatalf("the voided purchase: %t %v", handled, err)
		}
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.3333-3333-3333-33333"); lot == nil || lot.ReversedTime == nil {
			tb.Fatalf("the lot stands: %+v", lot)
		}
		handled, err = play.Rtdn(store.ctx, &PlayRtdnMessage{PackageName: testComputePlayPackage, VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{
			PurchaseToken: "token_synthetic_pro", OrderId: "GPA.9999-9999-9999-99999", ProductType: 1, RefundType: 1,
		}})
		if handled || err != nil {
			tb.Fatalf("a voided order compute never credited: %t %v", handled, err)
		}
	})
}

// A purchase naming a network that is gone credits nothing, and its order is refunded through Play.
func TestPlayGoneNetworkRefunded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		gone := server.NewId()
		start := server.NowUtc()
		fake.subscription("token_synthetic_gone", testComputeMini, "GPA.4444-4444-4444-44444", start, start.AddDate(0, 1, 0), gone.String(), "")
		handled, err := play.Rtdn(store.ctx, testPlaySubscriptionRtdn(testComputeMini, "token_synthetic_gone", computePlaySubscriptionPurchased))
		if !handled || err != nil {
			tb.Fatalf("a gone network: %t %v", handled, err)
		}
		if refunds := fake.refunded(); len(refunds) != 1 || refunds[0] != "GPA.4444-4444-4444-44444" {
			tb.Fatalf("refunds %v", refunds)
		}
		// as well where another network's app reports it before Play's notice: its money goes back, and neither is credited
		reporter := store.network()
		fake.subscription("token_synthetic_gone_reported", testComputeMini, "GPA.4444-4444-4444-44445", start, start.AddDate(0, 1, 0), gone.String(), "")
		if result := testPlayReport(store.ctx, play, reporter, testComputeMini, "token_synthetic_gone_reported"); result.Status != VerifyPurchaseStatusInvalid {
			tb.Fatalf("another network's report of a gone one's: %s", result.Status)
		}
		if refunds := fake.refunded(); len(refunds) != 2 || refunds[1] != "GPA.4444-4444-4444-44445" || store.credited(reporter) != 0 {
			tb.Fatalf("refunds %v, credited %v", refunds, store.credited(reporter))
		}
		if store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.4444-4444-4444-44444") != nil {
			tb.Fatal("a gone network was credited")
		}
	})
}

// A lookup that fails names no network and no reason to refuse: the purchase is asked for again, where taking the
// payment id for a network's would find it gone and give the money back.
func TestPlayFailedLookupIsTriedAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		play := newTestComputePlayStore(newTestComputeStoreEnv(tb), newTestComputePlayFake(tb))
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		networkId, err := play.networkOf(cancelled, server.NewId().String(), "token_synthetic_failed", "", nil)
		if networkId != nil || err == nil || errors.Is(err, errComputePlayNoNetwork) {
			tb.Fatalf("a failed lookup: %v %v", networkId, err)
		}

		plain := server.NewId()
		networkId, err = play.networkOf(context.Background(), plain.String(), "token_synthetic_plain", "", nil)
		if err != nil || networkId == nil || *networkId != plain {
			tb.Fatalf("a plain network id: %v %v", networkId, err)
		}
		if _, err = play.networkOf(context.Background(), "no id", "token_synthetic_no_id", "", nil); !errors.Is(err, errComputePlayNoNetwork) {
			tb.Fatalf("an account id that is no id: %v", err)
		}
	})
}

// A purchase naming no account binds as Pro's do: to the network whose app reports it first, its RTDN before then
// waiting, another network's report wrong_network.
func TestPlayNoAccountBindsAsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		reporter := store.network()
		other := store.network()
		start := server.NowUtc()
		fake.subscription("token_synthetic_unbound", testComputeMini, "GPA.5555-5555-5555-55555", start, start.AddDate(0, 1, 0), "", "")
		notification := testPlaySubscriptionRtdn(testComputeMini, "token_synthetic_unbound", computePlaySubscriptionPurchased)
		if handled, err := play.Rtdn(store.ctx, notification); !handled || err == nil {
			tb.Fatalf("an unbound notification: %t %v", handled, err)
		}
		if result := testPlayReport(store.ctx, play, reporter, testComputeMini, "token_synthetic_unbound"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the reporter: %s", result.Status)
		}
		if store.count(`SELECT count(*) FROM play_purchase_binding WHERE purchase_token = $1 AND network_id = $2`, "token_synthetic_unbound", reporter) != 1 {
			tb.Fatal("the report bound nothing")
		}
		if result := testPlayReport(store.ctx, play, other, testComputeMini, "token_synthetic_unbound"); result.Status != VerifyPurchaseStatusWrongNetwork || !result.Held {
			tb.Fatalf("another network's report: %s", result.Status)
		}
		if handled, err := play.Rtdn(store.ctx, notification); !handled || err != nil {
			tb.Fatalf("the bound notification: %t %v", handled, err)
		}
		mini := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		if !testComputeCreditedIs(store.credited(reporter), mini) || store.credited(other) != 0 {
			tb.Fatalf("credited %v and %v", store.credited(reporter), store.credited(other))
		}
	})
}

// Google Play's plan names the app that reported it as the App Store's does (§48.6). An upgrade is a purchase of its
// own, so its own report names the device anew.
func TestPlayTierNamesTheAppThatReportedIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId, clientId := store.network(), server.NewId()
		phoneId := store.appSidecar(networkId, clientId)
		start := server.NowUtc().Add(-time.Hour)
		fake.subscription("token_synthetic_device", testComputeMini, "GPA.7777-7777-7777-77777", start, start.AddDate(0, 1, 0), networkId.String(), "")
		fake.renewal("token_synthetic_device", "SUBSCRIPTION_STATE_ACTIVE", true)
		report := func(clientId *server.Id, status string) {
			tb.Helper()
			clientSession := session.Testing_CreateClientSession(store.ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId(), ClientId: clientId})
			result, err := play.VerifyPurchase(&VerifyPlayPurchaseArgs{ProductId: testComputeMini, PurchaseToken: "token_synthetic_device"}, clientSession)
			if err != nil || result.Status != status {
				tb.Fatalf("the report: %+v %v, want %s", result, err, status)
			}
		}
		report(nil, VerifyPurchaseStatusCredited)
		if !store.reportedBy(networkId, nil) {
			tb.Fatalf("a report with no client named a device: %+v", store.tier(networkId))
		}
		report(&clientId, VerifyPurchaseStatusAlreadyCredited)
		if !store.reportedBy(networkId, &phoneId) {
			tb.Fatalf("the phone reported it, and the tier is %+v", store.tier(networkId))
		}
	})
}

// A tier includes Pro (D-TIER-2; TIER-8): through the routes Pro's purchases take, a tier's period is credited its
// grant and grants Pro through Pro's cycle chain, a supporter renewal of market compute_tier, once by its order id;
// its revocation ends that Pro with its lot; and a Pro subscription's message is none of compute's, so Pro grants no
// credits.
func TestPlayTierGrantsProAndProGrantsNoCompute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		previousProcess, previousPackage, previousRate := computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc
		computePlayStoreProcess = func() *ComputePlayStore { return play }
		playPackageNameFunc = func() string { return testComputePlayPackage }
		playVerifyRateLimitFunc = func(clientSession *session.ClientSession) error { return nil }
		defer func() {
			computePlayStoreProcess, playPackageNameFunc, playVerifyRateLimitFunc = previousProcess, previousPackage, previousRate
		}()
		setProCycleTestData(tb, 10*model.Tib)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "compute-play-tier-pro", server.NewId())
		clientSession := session.Testing_CreateClientSession(store.ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
		start := server.NowUtc().Add(-time.Hour)
		fake.subscription("token_synthetic_routed", testComputePro, "GPA.6666-6666-6666-66666", start, start.AddDate(0, 1, 0), networkId.String(), "")
		result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{ProductId: testComputePro, PurchaseToken: "token_synthetic_routed"}, clientSession)
		if err != nil || result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the routed report: %+v %v", result, err)
		}
		message, _ := json.Marshal(testPlaySubscriptionRtdn(testComputePro, "token_synthetic_routed", computePlaySubscriptionPurchased))
		if _, err := PlayWebhook(&PlayWebhookArgs{Message: &PlayWebhookMessage{Data: base64.StdEncoding.EncodeToString(message)}}, clientSession); err != nil {
			tb.Fatalf("the routed RTDN: %v", err)
		}
		renewals := computeTierProTestRenewals(tb, store.ctx, networkId, model.SubscriptionMarketComputeTier)
		if len(renewals) != 1 || renewals[0].transactionId != "GPA.6666-6666-6666-66666" || renewals[0].purchaseToken != "token_synthetic_routed" {
			tb.Fatalf("the tier's Pro periods %+v", renewals)
		}
		if store.count(`SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND market <> $2`, networkId, model.SubscriptionMarketComputeTier) != 0 {
			tb.Fatal("a compute product reached Pro's own Play path")
		}
		if !model.IsProNetworkFresh(store.ctx, networkId) {
			tb.Fatal("the tier did not grant Pro")
		}
		if !testComputeCreditedIs(store.credited(networkId), testComputeTierGrantCredits(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)) {
			tb.Fatalf("compute credited %v", store.credited(networkId))
		}
		handled, err := play.Rtdn(store.ctx, testPlaySubscriptionRtdn("supporter_monthly_26", "token_synthetic_pro", computePlaySubscriptionPurchased))
		if handled || err != nil {
			tb.Fatalf("a Pro subscription's message: %t %v", handled, err)
		}
		// SUBSCRIPTION_REVOKED: the period's lot reversed and its Pro ended
		const revoked = 12
		fake.renewal("token_synthetic_routed", "SUBSCRIPTION_STATE_EXPIRED", false)
		if handled, err := play.Rtdn(store.ctx, testPlaySubscriptionRtdn(testComputePro, "token_synthetic_routed", revoked)); !handled || err != nil {
			tb.Fatalf("the revocation: %t %v", handled, err)
		}
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, "GPA.6666-6666-6666-66666"); lot == nil || lot.ReversedTime == nil {
			tb.Fatalf("the revoked period's lot stands: %+v", lot)
		}
		if model.IsProNetworkFresh(store.ctx, networkId) {
			tb.Fatal("the revoked tier left Pro on")
		}
	})
}

// A pending purchase answers pending and credits nothing; once active, the report credits it.
func TestPlayPendingAnswersPending(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		fake.subscription("token_synthetic_pending", testComputeUltra, "GPA.8888-8888-8888-88888", start, start.AddDate(0, 1, 0), networkId.String(), "")
		fake.renewal("token_synthetic_pending", "SUBSCRIPTION_STATE_PENDING", true)
		if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, "token_synthetic_pending"); result.Status != VerifyPurchaseStatusPending {
			tb.Fatalf("a pending purchase: %s", result.Status)
		}
		if store.credited(networkId) != 0 {
			tb.Fatal("a pending purchase was credited")
		}
		fake.renewal("token_synthetic_pending", "SUBSCRIPTION_STATE_ACTIVE", true)
		if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, "token_synthetic_pending"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("once purchased: %s", result.Status)
		}
	})
}

// Sets a subscription's state and whether its line item auto-renews.
func (self *testComputePlayFake) renewal(token string, state string, autoRenew bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sub := self.subscriptions[token]
	sub["subscriptionState"] = state
	sub["lineItems"].([]any)[0].(map[string]any)["autoRenewingPlan"] = map[string]any{"autoRenewEnabled": autoRenew}
}

// A tier's subscription is the network's monthly plan as Play answers it (BAL-M12-11, §48.5): a period's credit
// records it by its purchase token, SUBSCRIPTION_CANCELED and SUBSCRIPTION_EXPIRED turn it off, SUBSCRIPTION_RESTARTED
// on again, and a replacement, its linked token naming the plan's, moves the plan to the new token with its tier.
func TestPlayPlanReportedToAutoRenew(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		start := server.NowUtc()
		miniTier, proTier := testComputeMini, testComputePro
		rtdn := func(token string, productId string, kind int) {
			tb.Helper()
			if handled, err := play.Rtdn(store.ctx, &PlayRtdnMessage{PackageName: testComputePlayPackage, SubscriptionNotification: &PlaySubscriptionNotification{
				NotificationType: kind, PurchaseToken: token, SubscriptionId: productId,
			}}); !handled || err != nil {
				tb.Fatalf("notification %d: %t %v", kind, handled, err)
			}
		}
		const (
			// RTDN's SUBSCRIPTION_CANCELED and SUBSCRIPTION_EXPIRED
			canceled = 3
			expired  = 13
		)
		fake.subscription("token_synthetic_plan_a", miniTier, "GPA.4444-4444-4444-44441", start, start.AddDate(0, 1, 0), networkId.String(), "")
		fake.renewal("token_synthetic_plan_a", "SUBSCRIPTION_STATE_ACTIVE", true)
		rtdn("token_synthetic_plan_a", miniTier, computePlaySubscriptionPurchased)
		if plan := store.plan(networkId); !plan.On || plan.Market != sidecarmodel.ComputeMarketGooglePlay || plan.Credits != 5 || plan.Tier != sidecar.ComputeTierMini {
			tb.Fatalf("purchased: %+v", plan)
		}
		fake.renewal("token_synthetic_plan_a", "SUBSCRIPTION_STATE_CANCELED", false)
		rtdn("token_synthetic_plan_a", miniTier, canceled)
		if plan := store.plan(networkId); plan.On {
			tb.Fatalf("cancelled: %+v", plan)
		}
		fake.renewal("token_synthetic_plan_a", "SUBSCRIPTION_STATE_ACTIVE", true)
		rtdn("token_synthetic_plan_a", miniTier, computePlaySubscriptionRestarted)
		if plan := store.plan(networkId); !plan.On || !testComputeCreditedIs(store.credited(networkId), testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)) {
			tb.Fatalf("restarted: %+v, %v credited", plan, store.credited(networkId))
		}
		fake.subscription("token_synthetic_plan_b", proTier, "GPA.4444-4444-4444-44442", start.Add(time.Minute), start.Add(time.Minute).AddDate(0, 1, 0), networkId.String(), "token_synthetic_plan_a")
		fake.renewal("token_synthetic_plan_b", "SUBSCRIPTION_STATE_ACTIVE", true)
		if result := testPlayReport(store.ctx, play, networkId, proTier, "token_synthetic_plan_b"); result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the replacement's report: %s", result.Status)
		}
		if plan := store.plan(networkId); !plan.On || plan.Credits != 15 || plan.Tier != sidecar.ComputeTierPro ||
			store.count(`SELECT count(*) FROM compute_auto_renew WHERE network_id = $1 AND store_ref = $2`, networkId, "token_synthetic_plan_b") != 1 {
			tb.Fatalf("the replacement: %+v", plan)
		}
		fake.renewal("token_synthetic_plan_b", "SUBSCRIPTION_STATE_EXPIRED", false)
		rtdn("token_synthetic_plan_b", proTier, expired)
		if plan := store.plan(networkId); plan.On {
			tb.Fatalf("expired: %+v", plan)
		}
	})
}
