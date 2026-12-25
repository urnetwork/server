// The App Store's notification history leg of the hourly reconciliation
// (payment_reconcile_apple_history.go). The fake App Store answers the
// renewal leg with no transactions and serves the notification history from a
// list, in pages, recording each request's window.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The products the fake App Store sells in these tests.
const (
	appleHistoryTestMonthly = "synthetic_history_monthly"
	appleHistoryTestYearly  = "synthetic_history_yearly"
)

type appleHistoryTestNotification struct {
	signedDate time.Time
	payload    string
}

type appleHistoryTestRequest struct {
	start time.Time
	end   time.Time
}

type appleHistoryTestEnv struct {
	mutex         sync.Mutex
	notifications []*appleHistoryTestNotification
	requests      []appleHistoryTestRequest
	pageSize      int
	// transaction id -> the claims Get Transaction Info serves: the latest
	// notification's copy, unless current names the transaction's state now
	transactions map[string]map[string]any
	current      map[string]map[string]any
	infoReads    map[string]int
	// Get Transaction Info answers 500 while set
	infoDown bool
	// transaction id -> what Get All Subscription Statuses serves; no
	// transactions for any other
	statuses map[string]*appleSubscriptionStatusesResponse
}

func newAppleHistoryTestEnv(t testing.TB) *appleHistoryTestEnv {
	t.Helper()
	newAppleReconcileTestEnv(t, []string{appleHistoryTestMonthly, appleHistoryTestYearly})
	env := &appleHistoryTestEnv{
		pageSize:     2,
		transactions: map[string]map[string]any{},
		current:      map[string]map[string]any{},
		infoReads:    map[string]int{},
		statuses:     map[string]*appleSubscriptionStatusesResponse{},
	}
	mux := http.NewServeMux()
	// Get Transaction Info: the transaction's state now
	mux.HandleFunc("GET /inApps/v1/transactions/{transactionId}", func(w http.ResponseWriter, r *http.Request) {
		transactionId := r.PathValue("transactionId")
		env.mutex.Lock()
		env.infoReads[transactionId] += 1
		claims, ok := env.current[transactionId]
		if !ok {
			claims, ok = env.transactions[transactionId]
		}
		down := env.infoDown
		env.mutex.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if down {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errorCode":4040010,"errorMessage":"Transaction id not found."}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"signedTransactionInfo": appleTestJws(t, claims)})
	})
	// the renewal leg: nothing to conclude about any subscription
	mux.HandleFunc("GET /inApps/v1/subscriptions/{transactionId}", func(w http.ResponseWriter, r *http.Request) {
		env.mutex.Lock()
		statuses := env.statuses[r.PathValue("transactionId")]
		env.mutex.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if statuses != nil {
			json.NewEncoder(w).Encode(statuses)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	})
	mux.HandleFunc("POST /inApps/v1/notifications/history", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			StartDate int64 `json:"startDate"`
			EndDate   int64 `json:"endDate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		start := time.UnixMilli(body.StartDate).UTC()
		end := time.UnixMilli(body.EndDate).UTC()
		env.mutex.Lock()
		defer env.mutex.Unlock()
		env.requests = append(env.requests, appleHistoryTestRequest{start: start, end: end})
		window := []*appleHistoryTestNotification{}
		for _, notification := range env.notifications {
			if !notification.signedDate.Before(start) && notification.signedDate.Before(end) {
				window = append(window, notification)
			}
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("paginationToken"))
		page := map[string]any{"notificationHistory": []map[string]any{}, "hasMore": false}
		items := []map[string]any{}
		for i := offset; i < len(window) && i < offset+env.pageSize; i += 1 {
			items = append(items, map[string]any{"signedPayload": window[i].payload})
		}
		page["notificationHistory"] = items
		if offset+env.pageSize < len(window) {
			page["hasMore"] = true
			page["paginationToken"] = strconv.Itoa(offset + env.pageSize)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page)
	})
	backend := httptest.NewServer(mux)
	previousUrl := appleAppStoreServerApiBaseUrl
	appleAppStoreServerApiBaseUrl = backend.URL
	t.Cleanup(func() {
		appleAppStoreServerApiBaseUrl = previousUrl
		backend.Close()
	})
	return env
}

// Adds a notification the App Store sent at signedDate, carrying the
// transaction's claims.
func (self *appleHistoryTestEnv) add(t testing.TB, notificationType string, signedDate time.Time, transaction map[string]any) {
	t.Helper()
	payload := appleTestJws(t, map[string]any{
		"notificationType": notificationType,
		"notificationUUID": server.NewId().String(),
		"signedDate":       signedDate.UnixMilli(),
		"data": map[string]any{
			"environment":           "Production",
			"signedTransactionInfo": appleTestJws(t, transaction),
		},
	})
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.notifications = append(self.notifications, &appleHistoryTestNotification{signedDate: signedDate, payload: payload})
	if transactionId, ok := transaction["transactionId"].(string); ok {
		self.transactions[transactionId] = transaction
	}
}

// Sets the transaction's state now, which Get Transaction Info serves in place
// of the notifications' copy.
func (self *appleHistoryTestEnv) setCurrent(transactionId string, claims map[string]any) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.current[transactionId] = claims
}

// Takes Get Transaction Info down, or up again.
func (self *appleHistoryTestEnv) setInfoDown(down bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.infoDown = down
}

// Sets what Get All Subscription Statuses serves for the transaction.
func (self *appleHistoryTestEnv) setStatuses(transactionId string, statuses *appleSubscriptionStatusesResponse) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.statuses[transactionId] = statuses
}

// How many times Get Transaction Info was read for the transaction.
func (self *appleHistoryTestEnv) infoReadCount(transactionId string) int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.infoReads[transactionId]
}

func (self *appleHistoryTestEnv) requestWindows() []appleHistoryTestRequest {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return append([]appleHistoryTestRequest{}, self.requests...)
}

// A transaction's claims as the App Store signs them, priced in a currency of
// large units, with an original transaction id.
func appleHistoryTestTransaction(
	t testing.TB,
	networkId *server.Id,
	transactionId string,
	productId string,
	purchaseTime time.Time,
	expiresTime time.Time,
) map[string]any {
	t.Helper()
	claims := map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": transactionId,
		"productId":             productId,
		"purchaseDate":          purchaseTime.UnixMilli(),
		"expiresDate":           expiresTime.UnixMilli(),
		"price":                 22000000,
		"currency":              "XTS",
		"inAppOwnershipType":    "PURCHASED",
		"environment":           "Production",
	}
	if networkId != nil {
		claims["appAccountToken"] = networkId.String()
	}
	return claims
}

// The run's events of the store and action whose evidence is the transaction.
func appleHistoryTestEvents(events []*model.PaymentReconciliationEvent, action string, evidence string) []*model.PaymentReconciliationEvent {
	matched := []*model.PaymentReconciliationEvent{}
	for _, event := range events {
		if event.Store == model.SubscriptionMarketApple && event.Action == action && event.Evidence == evidence {
			matched = append(matched, event)
		}
	}
	return matched
}

// A yearly subscription bought ten days ago, which our webhook refused (on
// Main the price bound read a large-unit currency as dollars) and so never
// gave the network an App Store renewal: the renewal leg never asks about it.
// The history leg credits it through the ledger gate, the network is Pro, and
// the next run credits nothing twice. Before the leg nothing ever credited it.
func TestPaymentReconcileAppleHistoryCreditsASaleNoRenewalShows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-refused", server.NewId())
		transactionId := "synthetic-history-refused-yearly"
		purchase := now.Add(-10 * 24 * time.Hour)
		env.add(t, "SUBSCRIBED", purchase, appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestYearly, purchase, purchase.AddDate(1, 0, 0)))
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Credited != 1 || !model.IsProNetwork(ctx, networkId) {
			t.Fatalf("a sale the App Store notified and our webhook refused stayed uncredited: credited %d, Pro %v", result.Credited, model.IsProNetwork(ctx, networkId))
		}
		connect.AssertEqual(t, result.Errors, 0)
		ledgerNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, transactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, ledgerNetworkId, networkId)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionCredited, transactionId)), 1)

		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.Errors, 0)
	})
}

// A monthly renewal our webhook refused, whose period has since ended: its
// network's renewals cover the month before it and none covers it. The leg
// credits nothing (an ended window gives the customer nothing) and records it
// once as credit_unfulfillable, reason period_ended, with its network and the
// store's ids, for a person to make good. A later run records it no more.
func TestPaymentReconcileAppleHistoryHandsAnEndedPeriodToSupport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-ended", server.NewId())
		// the month before, credited
		appleTestCredit(t, ctx, networkId, "synthetic-history-ended-first", appleHistoryTestMonthly, now.Add(-90*day), now.Add(-60*day))
		// the refused renewal, ended ten days ago
		missedId := "synthetic-history-ended-missed"
		env.add(t, "DID_RENEW", now.Add(-60*day), appleHistoryTestTransaction(t, &networkId, missedId, appleHistoryTestMonthly, now.Add(-60*day), now.Add(-30*day)))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		unfulfillable := appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, missedId)
		if len(unfulfillable) != 1 || unfulfillable[0].Details["reason"] != appleHistoryPeriodEndedReason ||
			unfulfillable[0].NetworkId == nil || *unfulfillable[0].NetworkId != networkId {
			t.Fatalf("the ended, refused renewal was not handed to support once: %+v", unfulfillable)
		}
		_, credited := model.GetAppleTransactionNetworkId(ctx, missedId)
		connect.AssertEqual(t, credited, false)

		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		events = model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, missedId)), 0)
	})
}

// What the leg leaves alone: a Family Sharing member's copy (no payment, no
// token), a transaction already in the ledger, an ended period a renewal of
// ours covers under another id (the handler before the ledger wrote those),
// and a revoked transaction. None is credited or recorded.
func TestPaymentReconcileAppleHistoryLeavesFamilyCopiesAndCoveredPeriods(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		familyId := "synthetic-history-family-copy"
		family := appleHistoryTestTransaction(t, nil, familyId, appleHistoryTestMonthly, now.Add(-5*day), now.Add(25*day))
		family["inAppOwnershipType"] = "FAMILY_SHARED"
		env.add(t, "DID_RENEW", now.Add(-5*day), family)

		creditedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, creditedNetworkId, "synthetic-history-credited", server.NewId())
		creditedId := "synthetic-history-credited-transaction"
		appleTestCredit(t, ctx, creditedNetworkId, creditedId, appleHistoryTestMonthly, now.Add(-3*day), now.Add(27*day))
		env.add(t, "DID_RENEW", now.Add(-3*day), appleHistoryTestTransaction(t, &creditedNetworkId, creditedId, appleHistoryTestMonthly, now.Add(-3*day), now.Add(27*day)))

		coveredNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, coveredNetworkId, "synthetic-history-covered", server.NewId())
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          coveredNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-60*day + 6*time.Hour),
			EndTime:            now.Add(-30*day + 12*time.Hour),
			NetRevenue:         model.UsdToNanoCents(4.0),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      "synthetic-history-covered-older-id",
		}), nil)
		coveredId := "synthetic-history-covered-transaction"
		env.add(t, "DID_RENEW", now.Add(-60*day), appleHistoryTestTransaction(t, &coveredNetworkId, coveredId, appleHistoryTestMonthly, now.Add(-60*day), now.Add(-30*day)))

		revokedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, revokedNetworkId, "synthetic-history-revoked", server.NewId())
		revokedId := "synthetic-history-revoked-transaction"
		revoked := appleHistoryTestTransaction(t, &revokedNetworkId, revokedId, appleHistoryTestYearly, now.Add(-20*day), now.Add(345*day))
		revoked["revocationDate"] = now.Add(-19 * day).UnixMilli()
		env.add(t, "SUBSCRIBED", now.Add(-20*day), revoked)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.Errors, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		for _, evidence := range []string{familyId, creditedId, coveredId, revokedId} {
			for _, action := range []string{model.PaymentReconcileActionCredited, model.PaymentReconcileActionCreditUnfulfillable, model.PaymentReconcileActionError} {
				if matched := appleHistoryTestEvents(events, action, evidence); len(matched) != 0 {
					t.Fatalf("%s: recorded %s, want nothing", evidence, action)
				}
			}
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, revokedNetworkId), false)
	})
}

// A sale whose token names a deleted network is recorded once as
// credit_unfulfillable, destination_deleted, with that network, and never
// credited to anyone.
func TestPaymentReconcileAppleHistoryRecordsADeletedDestination(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)

		// a network id no network row holds: its account was deleted
		deletedNetworkId := server.NewId()
		transactionId := "synthetic-history-deleted-destination"
		env.add(t, "DID_RENEW", now.Add(-2*24*time.Hour), appleHistoryTestTransaction(t, &deletedNetworkId, transactionId, appleHistoryTestMonthly, now.Add(-2*24*time.Hour), now.Add(28*24*time.Hour)))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		unfulfillable := appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, transactionId)
		if len(unfulfillable) != 1 || unfulfillable[0].Details["reason"] != "destination_deleted" {
			t.Fatalf("the deleted destination was not recorded once: %+v", unfulfillable)
		}
	})
}

// A deleted network's month that an App Store renewal of that network covered
// was delivered before the network was deleted: the leg records nothing for
// it. On Main the first pass handed support such months (renewals the handler
// before the ledger credited under other ids, on networks deleted later) as
// payments no network was credited for. A later month of the same deleted
// network that no renewal covers is still recorded, destination_deleted.
func TestPaymentReconcileAppleHistoryLeavesADeletedNetworksDeliveredPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		// its renewal was credited under an older id, then its account was
		// deleted: the renewal stays, no network row does
		deletedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, deletedNetworkId, "synthetic-history-deleted-later", server.NewId())
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          deletedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-90*day + 2*time.Second),
			EndTime:            now.Add(-59*day + 2*time.Second),
			NetRevenue:         model.UsdToNanoCents(4.0),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      "synthetic-history-deleted-older-id",
		}), nil)
		cryptoDbExec(ctx, `DELETE FROM network WHERE network_id = $1`, deletedNetworkId)
		deliveredId := "synthetic-history-deleted-delivered"
		env.add(t, "SUBSCRIBED", now.Add(-90*day), appleHistoryTestTransaction(t, &deletedNetworkId, deliveredId, appleHistoryTestMonthly, now.Add(-90*day), now.Add(-60*day)))
		refusedId := "synthetic-history-deleted-refused"
		env.add(t, "DID_RENEW", now.Add(-60*day), appleHistoryTestTransaction(t, &deletedNetworkId, refusedId, appleHistoryTestMonthly, now.Add(-60*day), now.Add(-30*day)))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		for _, action := range []string{model.PaymentReconcileActionCredited, model.PaymentReconcileActionCreditUnfulfillable, model.PaymentReconcileActionError} {
			if matched := appleHistoryTestEvents(events, action, deliveredId); len(matched) != 0 {
				t.Fatalf("the deleted network's delivered month recorded %s, want nothing: %+v", action, matched)
			}
		}
		refused := appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, refusedId)
		if len(refused) != 1 || refused[0].Details["reason"] != "destination_deleted" ||
			refused[0].NetworkId == nil || *refused[0].NetworkId != deletedNetworkId {
			t.Fatalf("the deleted network's month no renewal covers was not recorded once: %+v", refused)
		}
	})
}

// The first pass reads back AppleHistoryFirstLookback, page by page; the next
// starts where the last complete pass ended, less the overlap, and reads a
// notification signed inside the overlap again without crediting it twice.
func TestPaymentReconcileAppleHistoryPassesContinueFromTheLastOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		settings := DefaultPaymentReconcileSettings()

		networkIds := []server.Id{}
		for i := 0; i < 5; i += 1 {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("synthetic-history-page-%d", i), server.NewId())
			networkIds = append(networkIds, networkId)
			purchase := now.Add(-time.Duration(i+1) * time.Hour)
			env.add(t, "SUBSCRIBED", purchase, appleHistoryTestTransaction(t, &networkId, fmt.Sprintf("synthetic-history-page-%d", i), appleHistoryTestMonthly, purchase, purchase.Add(30*24*time.Hour)))
		}

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 5)
		for _, networkId := range networkIds {
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		}
		first := env.requestWindows()
		// five notifications in pages of two: three requests over one window
		connect.AssertEqual(t, len(first), 3)
		lookback := first[0].end.Sub(first[0].start)
		if lookback < settings.AppleHistoryFirstLookback-2*time.Hour || settings.AppleHistoryFirstLookback < lookback {
			t.Fatalf("the first pass read back %s, want about %s", lookback, settings.AppleHistoryFirstLookback)
		}

		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		second := env.requestWindows()[len(first):]
		if len(second) == 0 {
			t.Fatal("the second run read no history")
		}
		if want := first[0].end.Add(-settings.AppleHistoryOverlap); !second[0].start.Equal(want) {
			t.Fatalf("the second pass began at %s, want the first pass's end less the overlap, %s", second[0].start, want)
		}
	})
}

// A sale notified a minute ago is the webhook's: the leg leaves it within the
// grace, and credits it once the grace is over (here, a run with no grace).
func TestPaymentReconcileAppleHistoryLeavesAFreshSaleToTheWebhook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-fresh", server.NewId())
		transactionId := "synthetic-history-fresh-transaction"
		purchase := now.Add(-time.Minute)
		env.add(t, "SUBSCRIBED", purchase, appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestMonthly, purchase, purchase.Add(30*24*time.Hour)))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		settings := DefaultPaymentReconcileSettings()
		settings.AppleHistoryCreditGrace = 0
		result, err = RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{Settings: settings})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
