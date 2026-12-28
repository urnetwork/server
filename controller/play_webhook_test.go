package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// playWebhookTestEnv stands up a fake Android Publisher API and swaps the
// vault/config-backed seams for test values, restoring everything on cleanup.
// This test env has no google vault/config, so the seams are the only way to
// drive PlayWebhook end to end -- which is exactly the coverage the Play path
// never had (the old TestGooglePlayPubSub harness below is long dead).
type playWebhookTestEnv struct {
	packageName string
	// purchase token -> the subscription the fake API serves
	subscriptions map[string]*PlaySubscription
	// how many times each token was acknowledged
	acknowledged map[string]*atomic.Int64
	// purchase token -> synthetic status returned by the subscription GET
	statusFailures map[string]int
	// purchase token -> how many reads statusFailures answers before the
	// subscription is served; none or zero fails every read
	statusFailureCounts map[string]int
	// purchase token -> the read statusFailures starts answering at (1 for
	// the first read); none or zero starts at the first
	statusFailureFirstReads map[string]int
	// purchase token -> how many times the subscription GET was read
	subscriptionReads map[string]int
	readsLock         sync.Mutex
	// when true, the acknowledge endpoint answers 500
	failAcknowledge bool
	// when true, acknowledging a purchase the subscription already reports as
	// ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED answers 400 (the unverified Play
	// behavior a renewal RTDN would hit, UPGRADE.md S5)
	rejectReacknowledge bool
	// purchase token -> extra top-level fields the subscription GET serves
	// beside the encoded PlaySubscription (fields the struct may not decode)
	extraFields map[string]map[string]any
	// the voided purchases the refund leg lists
	// (payment_reconcile_play_voided.go); empty unless a test sets them
	voidedPurchases []map[string]any
	voidedListReads atomic.Int64

	testServer *httptest.Server
	// when set, a subscription read it returns true for (the purchase token
	// and its read count, from 1) is answered by it
	subscriptionReadHook func(w http.ResponseWriter, r *http.Request, purchaseToken string, read int) bool
}

func newPlayWebhookTestEnv(t testing.TB, skus map[string]*Sku) *playWebhookTestEnv {
	env := &playWebhookTestEnv{
		packageName:         "network.ur.test",
		subscriptions:       map[string]*PlaySubscription{},
		acknowledged:        map[string]*atomic.Int64{},
		statusFailures:      map[string]int{},
		statusFailureCounts: map[string]int{},
		subscriptionReads:   map[string]int{},

		statusFailureFirstReads: map[string]int{},
	}

	mux := http.NewServeMux()
	// GET /androidpublisher/v3/applications/{pkg}/purchases/subscriptionsv2/tokens/{token}
	mux.HandleFunc(
		fmt.Sprintf("GET /androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/{token}", env.packageName),
		func(w http.ResponseWriter, r *http.Request) {
			env.readsLock.Lock()
			env.subscriptionReads[r.PathValue("token")] += 1
			reads := env.subscriptionReads[r.PathValue("token")]
			totalReads := reads
			failureCount := env.statusFailureCounts[r.PathValue("token")]
			// reads counted from the first one that fails
			if firstRead := env.statusFailureFirstReads[r.PathValue("token")]; 1 < firstRead {
				reads -= firstRead - 1
			}
			env.readsLock.Unlock()
			if hook := env.subscriptionReadHook; hook != nil && hook(w, r, r.PathValue("token"), totalReads) {
				return
			}
			if status := env.statusFailures[r.PathValue("token")]; status != 0 && 0 < reads && (failureCount <= 0 || reads <= failureCount) {
				http.Error(w, "synthetic provider failure", status)
				return
			}
			sub, ok := env.subscriptions[r.PathValue("token")]
			if !ok {
				http.Error(w, "not found", http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if extra := env.extraFields[r.PathValue("token")]; extra != nil {
				subJson, _ := json.Marshal(sub)
				fields := map[string]any{}
				json.Unmarshal(subJson, &fields)
				for key, value := range extra {
					fields[key] = value
				}
				json.NewEncoder(w).Encode(fields)
				return
			}
			json.NewEncoder(w).Encode(sub)
		},
	)
	// POST /androidpublisher/v3/applications/{pkg}/purchases/subscriptions/{subId}/tokens/{tokenAndAction}
	mux.HandleFunc(
		fmt.Sprintf("POST /androidpublisher/v3/applications/%s/purchases/subscriptions/{subId}/tokens/{tokenAndAction}", env.packageName),
		func(w http.ResponseWriter, r *http.Request) {
			if env.failAcknowledge {
				http.Error(w, "backend error", http.StatusInternalServerError)
				return
			}
			if env.rejectReacknowledge {
				token, _ := strings.CutSuffix(r.PathValue("tokenAndAction"), ":acknowledge")
				if sub, ok := env.subscriptions[token]; ok && sub.AcknowledgementState == "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED" {
					http.Error(w, "purchase already acknowledged", http.StatusBadRequest)
					return
				}
			}
			counter, ok := env.acknowledged[r.PathValue("tokenAndAction")]
			if !ok {
				counter = &atomic.Int64{}
				env.acknowledged[r.PathValue("tokenAndAction")] = counter
			}
			counter.Add(1)
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("{}"))
		},
	)
	// GET /androidpublisher/v3/applications/{pkg}/purchases/voidedpurchases
	mux.HandleFunc(
		fmt.Sprintf("GET /androidpublisher/v3/applications/%s/purchases/voidedpurchases", env.packageName),
		func(w http.ResponseWriter, r *http.Request) {
			env.voidedListReads.Add(1)
			voided := env.voidedPurchases
			if voided == nil {
				voided = []map[string]any{}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"voidedPurchases": voided})
		},
	)
	env.testServer = httptest.NewServer(mux)

	prevBaseUrl := playPublisherApiBaseUrl
	prevPackageName := playPackageNameFunc
	prevSkus := playSkusFunc
	prevAuthorization := playAuthorizationFunc
	prevComputeStore := computePlayStoreProcess

	playPublisherApiBaseUrl = env.testServer.URL
	// a voided order is asked of compute first, whose ledger needs the operator's
	// environment, which these tests of Pro's paths install none of
	computePlayStore := NewComputePlayStore(nil, &ComputeStoreDeps{Active: func() bool { return false }}, nil)
	computePlayStoreProcess = func() *ComputePlayStore { return computePlayStore }
	playPackageNameFunc = func() string { return env.packageName }
	playSkusFunc = func() map[string]*Sku { return skus }
	playAuthorizationFunc = func(ctx context.Context) (string, error) {
		return "Bearer test-token", nil
	}

	t.Cleanup(func() {
		playPublisherApiBaseUrl = prevBaseUrl
		playPackageNameFunc = prevPackageName
		playSkusFunc = prevSkus
		playAuthorizationFunc = prevAuthorization
		computePlayStoreProcess = prevComputeStore
		env.testServer.Close()
	})

	return env
}

// How many times the subscription GET of purchaseToken was read.
func (self *playWebhookTestEnv) readCount(purchaseToken string) int {
	self.readsLock.Lock()
	defer self.readsLock.Unlock()
	return self.subscriptionReads[purchaseToken]
}

func (self *playWebhookTestEnv) acknowledgeCount(purchaseToken string) int64 {
	counter, ok := self.acknowledged[purchaseToken+":acknowledge"]
	if !ok {
		return 0
	}
	return counter.Load()
}

// webhookArgs builds the base64 RTDN envelope Pub/Sub delivers.
func (self *playWebhookTestEnv) webhookArgs(t testing.TB, subscriptionId string, purchaseToken string) *PlayWebhookArgs {
	rtdnMessage := &PlayRtdnMessage{
		Version:     "1.0",
		PackageName: self.packageName,
		SubscriptionNotification: &PlaySubscriptionNotification{
			Version: "1.0",
			// SUBSCRIPTION_PURCHASED
			NotificationType: 4,
			PurchaseToken:    purchaseToken,
			SubscriptionId:   subscriptionId,
		},
	}
	data, err := json.Marshal(rtdnMessage)
	connect.AssertEqual(t, err, nil)
	return &PlayWebhookArgs{
		Message: &PlayWebhookMessage{
			Data: base64.StdEncoding.EncodeToString(data),
		},
	}
}

func playTestSubscription(networkId server.Id, productId string, startTime time.Time, expiryTime time.Time) *PlaySubscription {
	return &PlaySubscription{
		LineItems: []*PlaySubscriptionPurchaseLineItem{
			{
				ProductId:  productId,
				ExpiryTime: expiryTime.UTC().Format(time.RFC3339),
			},
		},
		StartTime:            startTime.UTC().Format(time.RFC3339),
		SubscriptionState:    "SUBSCRIPTION_STATE_ACTIVE",
		AcknowledgementState: "ACKNOWLEDGEMENT_STATE_PENDING",
		ExternalAccountIdentifiers: &PlayExternalAccountIdentifiers{
			ObfuscatedExternalAccountId: networkId.String(),
		},
	}
}

// TestPlayWebhookCreditsAndAcknowledges is the first live test of the Play webhook:
// a PURCHASED notification for a supporter sku acknowledges the purchase with
// Google (an unacknowledged purchase is auto-refunded after 3 days) and credits the
// pro balance INLINE -- and a redelivery of the same notification credits nothing
// twice, because the purchase token's balance already overlaps the expiry.
func TestPlayWebhookCreditsAndAcknowledges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)

		env := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "playcredit", userId)

		clientId := server.NewId()
		webhookSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})

		purchaseToken := "play-token-credit-1"
		env.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"supporter_monthly",
			server.NowUtc().Add(-1*time.Minute),
			server.NowUtc().Add(30*24*time.Hour),
		)

		result, err := PlayWebhook(env.webhookArgs(t, "supporter_monthly", purchaseToken), webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, result, nil)

		// the purchase was acknowledged with Google
		connect.AssertEqual(t, env.acknowledgeCount(purchaseToken), int64(1))

		// the credit landed inline: a pro balance against the purchase token
		// (no data), the cycle's full Pro grant, and the entitlement is visible
		// immediately
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].Pro, true)
		connect.AssertEqual(t, balances[0].BalanceByteCount, model.Pro().DataAmount(true))
		connect.AssertEqual(t, balances[0].GrantKind, model.GrantKindPro)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		// the renewal row names the google market
		active, market := model.HasSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter)
		connect.AssertEqual(t, active, true)
		connect.AssertEqual(t, *market, model.SubscriptionMarketGoogle)

		// Pub/Sub redelivers the same notification: acknowledged again (Google's
		// side is idempotent), but the overlapping balance gate credits nothing new
		result, err = PlayWebhook(env.webhookArgs(t, "supporter_monthly", purchaseToken), webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, result, nil)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

// TestPlayWebhookCreditErrorIsNon2xx pins the S5 fix: a credit failure (here, a sku
// play.yml does not know) must surface as an ERROR from the handler -- a non-2xx to
// Pub/Sub, which then RETRIES the delivery. The old handler discarded the credit
// error and acked 200, so the entitlement arrived only via the task scheduled at
// the END of the paid period, or never.
func TestPlayWebhookCreditErrorIsNon2xx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// play.yml knows no skus at all
		env := newPlayWebhookTestEnv(t, map[string]*Sku{})

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "playskuerr", userId)

		clientId := server.NewId()
		webhookSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})

		purchaseToken := "play-token-badsku-1"
		env.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"unknown_sku",
			server.NowUtc().Add(-1*time.Minute),
			server.NowUtc().Add(30*24*time.Hour),
		)

		_, err := PlayWebhook(env.webhookArgs(t, "unknown_sku", purchaseToken), webhookSession)
		// the error propagates -> the route answers non-2xx -> Pub/Sub retries
		connect.AssertNotEqual(t, err, nil)

		// and no partial credit happened
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 0)
	})
}

// TestPlayWebhookAcknowledgeFailureIsNon2xx pins the other half of S5: the
// `:acknowledge` result is CHECKED. An acknowledge Google never receives means the
// purchase is auto-refunded after 3 days while any granted balance would stand --
// so a failed acknowledge is a non-2xx, Pub/Sub redelivers, and the acknowledge is
// attempted again before anything is credited.
func TestPlayWebhookAcknowledgeFailureIsNon2xx(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)

		env := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})
		env.failAcknowledge = true

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "playackerr", userId)

		clientId := server.NewId()
		webhookSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})

		purchaseToken := "play-token-ackfail-1"
		env.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"supporter_monthly",
			server.NowUtc().Add(-1*time.Minute),
			server.NowUtc().Add(30*24*time.Hour),
		)

		_, err := PlayWebhook(env.webhookArgs(t, "supporter_monthly", purchaseToken), webhookSession)
		connect.AssertNotEqual(t, err, nil)

		// the failed delivery credits nothing -- the retry (after Pub/Sub
		// redelivers) will acknowledge and credit together
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 0)

		// once the backend recovers, the redelivery acknowledges and credits
		env.failAcknowledge = false
		result, err := PlayWebhook(env.webhookArgs(t, "supporter_monthly", purchaseToken), webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, result, nil)
		connect.AssertEqual(t, env.acknowledgeCount(purchaseToken), int64(1))
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// S5 guard: Play renewals arrive as RTDNs for a purchase that is already
// acknowledged. Acknowledging it again must not be attempted, or a non-200 from
// Play for the repeat would fail every delivery of every renewal, and Pub/Sub
// would redeliver it without end while the renewal is never credited inline.
// No db: the acknowledge step runs against the fake Android Publisher API.
func TestPlayAcknowledgeSkipsAlreadyAcknowledgedPurchase(t *testing.T) {
	env := newPlayWebhookTestEnv(t, map[string]*Sku{})
	env.rejectReacknowledge = true
	ctx := context.Background()

	rtdnMessage := func(purchaseToken string) *PlayRtdnMessage {
		return &PlayRtdnMessage{
			Version:     "1.0",
			PackageName: env.packageName,
			SubscriptionNotification: &PlaySubscriptionNotification{
				Version: "1.0",
				// SUBSCRIPTION_RENEWED
				NotificationType: 2,
				PurchaseToken:    purchaseToken,
				SubscriptionId:   "supporter_monthly",
			},
		}
	}
	networkId := server.NewId()
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	// a renewal: Play reports the purchase as acknowledged
	renewedToken := "play-token-renewed-1"
	renewed := playTestSubscription(networkId, "supporter_monthly", now.Add(-30*24*time.Hour), now.Add(30*24*time.Hour))
	renewed.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	env.subscriptions[renewedToken] = renewed

	for delivery := 1; delivery <= 3; delivery += 1 {
		if err := playAcknowledgeSubscription(ctx, rtdnMessage(renewedToken), renewed); err != nil {
			t.Fatalf("renewal delivery %d of an already-acknowledged purchase failed: %s; every redelivery fails the same way", delivery, err)
		}
	}
	connect.AssertEqual(t, env.acknowledgeCount(renewedToken), int64(0))

	// a first purchase is still acknowledged, and a failed acknowledge still fails
	purchasedToken := "play-token-purchased-1"
	purchased := playTestSubscription(networkId, "supporter_monthly", now, now.Add(30*24*time.Hour))
	env.subscriptions[purchasedToken] = purchased

	env.failAcknowledge = true
	connect.AssertNotEqual(t, playAcknowledgeSubscription(ctx, rtdnMessage(purchasedToken), purchased), nil)
	env.failAcknowledge = false
	connect.AssertEqual(t, playAcknowledgeSubscription(ctx, rtdnMessage(purchasedToken), purchased), nil)
	connect.AssertEqual(t, env.acknowledgeCount(purchasedToken), int64(1))
}
