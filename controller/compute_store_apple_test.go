//go:build sidecar_pending

package controller

// The App Store's compute tiers on the private stack's PostgreSQL and Redis (BAL-M12-09; DESIGN-COMPUTE §9.5, §9.11,
// §9.12, §48.5, §48.6, D-BAL-8, D-TIER-2, D-TIER-12, D-TIER-18; TIER-2, TIER-7, TIER-8 and TIER-11's grant part at the
// store), from verified claims as Apple's pinned-root verifier answers them, with a stand-in for the App Store's
// history: a tier's period credited its month's grant once, by the app's report or the notification, whichever comes
// first, and a retired consumable crediting nothing; a renewal granting its month once, through a billing retry, at the
// catalog's cpu-1 price of the day; upgrades in a sitting granting about the largest tier's grant, one from Pro's own
// product the whole; a refund and a revocation reversing the lot; a purchase naming no network binding as Pro's offer
// codes do; a gone network credited nothing and recorded for support; a payer past its limits credited and flagged; and
// a tier granting Pro through Pro's cycle chain, never through Pro's own App Store tables, while Pro's products reach
// no compute path. Under -tags sidecar_pending, since the ledger's tables are MG-C1's.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

// One store test's ledger: its env over the test's database and Redis, the networks that stand, and the store deps.
type testComputeStoreEnv struct {
	t        testing.TB
	ctx      context.Context
	env      operator.Env
	clock    *sidecartest.FakeClock
	metrics  *sidecartest.FakeMetrics
	deps     *ComputeStoreDeps
	networks sync.Map
}

func newTestComputeStoreEnv(t testing.TB) *testComputeStoreEnv {
	metrics := sidecartest.NewFakeMetrics(nil)
	clock := sidecartest.NewFakeClock(server.NowUtc())
	env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Metrics: metrics, Clock: clock}, &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	store := &testComputeStoreEnv{t: t, ctx: context.Background(), env: env, clock: clock, metrics: metrics}
	store.deps = &ComputeStoreDeps{
		Env:              func() operator.Env { return env },
		Secrets:          func() sidecarcontroller.ComputeLedgerSecrets { return testComputeSecrets{} },
		Active:           func() bool { return true },
		TierEnclavePrice: testComputeTierEnclavePrice{hourNanoUsd: testComputeCpu1HourNanoUsd},
		NetworkExists: func(ctx context.Context, networkId server.Id) (bool, error) {
			_, ok := store.networks.Load(networkId)
			return ok, nil
		},
	}
	return store
}

// The test catalog's cheapest verified cpu-1, an hour: $0.006, Cathedral's sealed-1x2 at $0.005 with the 1.20 markup,
// so the mail enclave's 730-hour month is $4.38 (§48.5).
const testComputeCpu1HourNanoUsd int64 = 6_000_000

// The test catalog's price of an enclave shape, standing in for the catalog's read until tier-month-reserve-shapes
// prices cpu-1: the hour's price for cpu-1, no verified seller for any other shape.
type testComputeTierEnclavePrice struct {
	hourNanoUsd int64
}

// Return the chosen hourly rate only for cpu-1.
func (self testComputeTierEnclavePrice) EnclaveHourNanoUsd(env operator.Env, ctx context.Context, shapeId string) (int64, bool, error) {
	return self.hourNanoUsd, shapeId == "cpu-1", nil
}

// A tier's month's grant at an hour's cpu-1 price, in nano-USD: the 730-hour month plus the tier's compute credits.
func testComputeTierGrantNanoUsd(tier sidecar.ComputeTier, hourNanoUsd int64) int64 {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return hourNanoUsd*730 + product.ComputeCredits*sidecarmodel.ComputeCreditNanoUsd
}

// The same grant in credits.
func testComputeTierGrantCredits(tier sidecar.ComputeTier, hourNanoUsd int64) float64 {
	return float64(testComputeTierGrantNanoUsd(tier, hourNanoUsd)) / float64(sidecarmodel.ComputeCreditNanoUsd)
}

// Whether credited is want, to the nano-USD's float rounding.
func testComputeCreditedIs(credited float64, want float64) bool {
	return want-0.000001 < credited && credited < want+0.000001
}

// A network that stands.
func (self *testComputeStoreEnv) network() server.Id {
	networkId := server.NewId()
	self.networks.Store(networkId, true)
	return networkId
}

// The lot of market and marketRef, nil where none was credited.
func (self *testComputeStoreEnv) lot(market sidecarmodel.ComputeMarket, marketRef string) *sidecarmodel.ComputeLot {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	var lot *sidecarmodel.ComputeLot
	err = db.Tx(self.ctx, func(tx operator.DbTx) error {
		var err error
		lot, err = sidecarmodel.ComputeLotByMarketRefInTx(self.env, self.ctx, tx, market, marketRef, false)
		return err
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	if err != nil {
		self.t.Fatal(err)
	}
	return lot
}

// The sum of a network's lots, in credits.
func (self *testComputeStoreEnv) credited(networkId server.Id) float64 {
	self.t.Helper()
	var sum int64
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_lot WHERE network_id = $1`, networkId).Scan(&sum))
	})
	return float64(sum) / float64(sidecarmodel.ComputeCreditNanoUsd)
}

// A count a query selects.
func (self *testComputeStoreEnv) count(sql string, args ...any) int64 {
	self.t.Helper()
	var count int64
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, sql, args...).Scan(&count))
	})
	return count
}

// The App Store's history, standing in: each subscription's transactions by original transaction id.
type testComputeAppleHistory struct {
	stateLock sync.Mutex
	chains    map[string][]map[string]any
	reads     int
}

func (self *testComputeAppleHistory) add(claims map[string]any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	original := claims["originalTransactionId"].(string)
	// newest first
	self.chains[original] = append([]map[string]any{claims}, self.chains[original]...)
}

func (self *testComputeAppleHistory) History(ctx context.Context, environment string, transactionId string, pageMaxCount int) ([]map[string]any, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reads += 1
	for _, chain := range self.chains {
		for _, claims := range chain {
			if claims["transactionId"] == transactionId {
				return append([]map[string]any{}, chain...), nil
			}
		}
	}
	return nil, fmt.Errorf("no transaction %s", transactionId)
}

// The App Store paths over the store env, with the history standing in.
func newTestComputeAppleStore(store *testComputeStoreEnv) (*ComputeAppleStore, *testComputeAppleHistory) {
	history := &testComputeAppleHistory{chains: map[string][]map[string]any{}}
	return NewComputeAppleStore(nil, store.deps, history), history
}

// The tiers' product ids.
var (
	testComputeMini  = sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
	testComputePro   = sidecar.ComputeStoreProductId(sidecar.ComputeTierPro)
	testComputeUltra = sidecar.ComputeStoreProductId(sidecar.ComputeTierUltra)
)

// A compute transaction's verified claims.
type testAppleTransaction struct {
	transactionId    string
	originalId       string
	productId        string
	networkId        *server.Id
	appTransactionId string
	purchase         time.Time
	reason           string
}

func (self *testAppleTransaction) claims() map[string]any {
	product, _ := sidecar.ComputeStoreProductOf(nil, self.productId)
	original := self.originalId
	if original == "" {
		original = self.transactionId
	}
	claims := map[string]any{
		"transactionId":         self.transactionId,
		"originalTransactionId": original,
		"productId":             self.productId,
		"purchaseDate":          float64(self.purchase.UnixMilli()),
		"environment":           "Production",
		"inAppOwnershipType":    "PURCHASED",
		"appTransactionId":      self.appTransactionId,
	}
	if self.networkId != nil {
		claims["appAccountToken"] = self.networkId.String()
	}
	if product != nil {
		// every compute product is a tier, a monthly subscription
		claims["type"] = computeAppleTypeSubscription
		claims["expiresDate"] = float64(self.purchase.AddDate(0, 1, 0).UnixMilli())
	} else {
		// a retired consumable's id, or one of Pro's the test makes a subscription of itself
		claims["type"] = computeAppleTypeConsumable
	}
	if self.reason != "" {
		claims["transactionReason"] = self.reason
	}
	return claims
}

// A notification of kind about transaction.
func testAppleNotification(kind string, subtype string, claims map[string]any) AppleNotificationDecodedPayload {
	return AppleNotificationDecodedPayload{
		NotificationType: kind,
		Subtype:          subtype,
		NotificationUUID: server.NewId().String(),
		SignedDate:       server.NowUtc().UnixMilli(),
		TransactionInfo:  claims,
	}
}

// A tier's first period is credited its month's grant once, by the app's report or by SUBSCRIBED, whichever comes
// first: the second answers already_credited, or credits nothing. A retired consumable's ONE_TIME_CHARGE is
// acknowledged and credits nothing (§48.7: no store sells credits).
func TestAppleTierCreditedOnceByReportOrNotification(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		reported := store.network()
		reportFirst := (&testAppleTransaction{transactionId: "2000000000000001", productId: testComputeMini, networkId: &reported, purchase: server.NowUtc()}).claims()
		result, err := apple.VerifyTransaction(store.ctx, reportFirst, reported)
		if err != nil || result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the report: %+v %v", result, err)
		}
		// the app that reported it shows its plan at once, with auto-renew left to the notification
		if tier := store.tier(reported); tier == nil || tier.Tier != sidecarmodel.ComputeTierLevelMini || tier.MarketRef != "2000000000000001" ||
			tier.State != sidecarmodel.ComputeTierStateActive || store.plan(reported).On {
			tb.Fatalf("after the report the tier is %+v, auto-renew %+v", tier, store.plan(reported))
		}
		processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", reportFirst))
		if err != nil || processed {
			tb.Fatalf("the notification after the report: %t %v", processed, err)
		}
		if tier := store.tier(reported); tier == nil || tier.State != sidecarmodel.ComputeTierStateActive || !store.plan(reported).On {
			tb.Fatalf("after the notification the tier is %+v, auto-renew %+v", tier, store.plan(reported))
		}
		notified := store.network()
		notificationFirst := (&testAppleTransaction{transactionId: "2000000000000002", productId: testComputePro, networkId: &notified, purchase: server.NowUtc()}).claims()
		processed, err = apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", notificationFirst))
		if err != nil || !processed {
			tb.Fatalf("the notification: %t %v", processed, err)
		}
		result, err = apple.VerifyTransaction(store.ctx, notificationFirst, notified)
		if err != nil || result.Status != VerifyPurchaseStatusAlreadyCredited {
			tb.Fatalf("the report after the notification: %+v %v", result, err)
		}
		consumable := (&testAppleTransaction{transactionId: "2000000000000003", productId: "compute.credits_25", networkId: &reported, purchase: server.NowUtc()}).claims()
		if processed, err := apple.Notification(store.ctx, testAppleNotification("ONE_TIME_CHARGE", "", consumable)); err != nil || processed {
			tb.Fatalf("a retired consumable: %t %v", processed, err)
		}
		if result, err := apple.VerifyTransaction(store.ctx, consumable, reported); err != nil || result.Status != VerifyPurchaseStatusInvalid {
			tb.Fatalf("a retired consumable reported: %+v %v", result, err)
		}
		if !testComputeCreditedIs(store.credited(reported), testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)) ||
			!testComputeCreditedIs(store.credited(notified), testComputeTierGrantCredits(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)) {
			tb.Fatalf("credited %v and %v", store.credited(reported), store.credited(notified))
		}
		if store.count(`SELECT count(*) FROM compute_lot WHERE network_id IN ($1, $2) AND kind <> $3`, reported, notified, int16(sidecarmodel.ComputeLotKindSubscription)) != 0 {
			tb.Fatal("a tier's period credited a lot that is no subscription grant")
		}
	})
}

// Enrolls the sidecar an app runs under a child of its device's client, as it is bound at its first run.
func (self *testComputeStoreEnv) appSidecar(networkId server.Id, deviceClientId server.Id) server.Id {
	sidecarId, clientId := server.NewId(), server.NewId()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_client (client_id, network_id, active) VALUES ($1, $2, true)`, deviceClientId, networkId))
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_client (client_id, network_id, active, source_client_id) VALUES ($1, $2, true, $3)`, clientId, networkId, deviceClientId))
		server.RaisePgResult(tx.Exec(self.ctx, `
			INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
			VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
		`, sidecarId, networkId, make([]byte, 32), server.NowUtc()))
		server.RaisePgResult(tx.Exec(self.ctx, `
			INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
			VALUES ($1, 1, $2, $3, $4, $5)
		`, sidecarId, clientId, make([]byte, 32), []byte("signatures"), server.NowUtc()))
	})
	return sidecarId
}

// Whether the network's tier names want as the device that reported its purchase, nil for none.
func (self *testComputeStoreEnv) reportedBy(networkId server.Id, want *server.Id) bool {
	tier := self.tier(networkId)
	return tier != nil && (tier.StoreSidecarId == nil) == (want == nil) && (want == nil || *tier.StoreSidecarId == *want)
}

// The app whose report the store's purchase came with is the device its plan is changed on (§48.6, TIER-2): the first
// report's, whichever of it and the notification credits the period, kept through a renewal and an upgrade. The
// network's own credential names no device, and another network's report none of this one's.
func TestAppleTierNamesTheAppThatReportedIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		networkId := store.network()
		phoneClientId, tabletClientId, bareClientId := server.NewId(), server.NewId(), server.NewId()
		phoneId := store.appSidecar(networkId, phoneClientId)
		store.appSidecar(networkId, tabletClientId)
		first := server.NowUtc()
		bought := (&testAppleTransaction{transactionId: "2000000000000201", productId: testComputeMini, networkId: &networkId, purchase: first}).claims()
		if processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", bought)); err != nil || !processed {
			tb.Fatalf("the notification: %t %v", processed, err)
		}
		report := func(reporter server.Id, clientId *server.Id, claims map[string]any, status string) {
			tb.Helper()
			clientSession := session.Testing_CreateClientSession(store.ctx, &session.ByJwt{NetworkId: reporter, UserId: server.NewId(), ClientId: clientId})
			if result, err := apple.VerifyReport(clientSession, claims); err != nil || result.Status != status {
				tb.Fatalf("the report: %+v %v, want %s", result, err, status)
			}
		}
		report(networkId, nil, bought, VerifyPurchaseStatusAlreadyCredited)
		report(networkId, &bareClientId, bought, VerifyPurchaseStatusAlreadyCredited)
		other, otherClientId := store.network(), server.NewId()
		store.appSidecar(other, otherClientId)
		report(other, &otherClientId, bought, VerifyPurchaseStatusWrongNetwork)
		if !store.reportedBy(networkId, nil) {
			tb.Fatalf("no app of the network reported it, and the tier is %+v", store.tier(networkId))
		}
		report(networkId, &phoneClientId, bought, VerifyPurchaseStatusAlreadyCredited)
		report(networkId, &tabletClientId, bought, VerifyPurchaseStatusAlreadyCredited)
		if !store.reportedBy(networkId, &phoneId) {
			tb.Fatalf("the phone reported it first, and the tier is %+v", store.tier(networkId))
		}
		renewed := (&testAppleTransaction{transactionId: "2000000000000202", originalId: "2000000000000201", productId: testComputeMini,
			networkId: &networkId, purchase: first.AddDate(0, 1, 0), reason: "RENEWAL"}).claims()
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_RENEW", "", renewed)); err != nil || !processed {
			tb.Fatalf("the renewal: %t %v", processed, err)
		}
		if tier := store.tier(networkId); !store.reportedBy(networkId, &phoneId) || !tier.PeriodStart.After(first) {
			tb.Fatalf("after the renewal the tier is %+v", tier)
		}
	})
}

// A subscription's SUBSCRIBED and each DID_RENEW grant a month under their own transaction ids, each once; a replay and
// the app's report of a credited month add nothing, and nothing is keyed by the original transaction id. A billing
// retry credits nothing until the recovered renewal, which grants its month once. Each grant reads the catalog at its
// renewal: with cpu-1's price raised, the next grant follows it, its compute credits staying 5 (TIER-11).
func TestAppleRenewalGrantsItsMonthOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		networkId := store.network()
		start := server.NowUtc().Add(-24 * time.Hour)
		first := (&testAppleTransaction{transactionId: "3000000000000001", productId: testComputeMini, networkId: &networkId, purchase: start}).claims()
		renewal := (&testAppleTransaction{transactionId: "3000000000000002", originalId: "3000000000000001", productId: testComputeMini, networkId: &networkId, purchase: start.AddDate(0, 1, 0), reason: computeAppleReasonRenewal}).claims()
		for _, notification := range []AppleNotificationDecodedPayload{
			testAppleNotification("SUBSCRIBED", "INITIAL_BUY", first),
			testAppleNotification("DID_RENEW", "", renewal),
			testAppleNotification("DID_RENEW", "", renewal),
		} {
			if _, err := apple.Notification(store.ctx, notification); err != nil {
				tb.Fatal(err)
			}
		}
		result, err := apple.VerifyTransaction(store.ctx, renewal, networkId)
		if err != nil || result.Status != VerifyPurchaseStatusAlreadyCredited {
			tb.Fatalf("the report of a credited month: %+v %v", result, err)
		}
		month := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		if !testComputeCreditedIs(store.credited(networkId), 2*month) || store.lot(sidecarmodel.ComputeMarketAppStore, "3000000000000002").Kind != sidecarmodel.ComputeLotKindSubscription {
			tb.Fatalf("two months credited %v", store.credited(networkId))
		}
		// the store's billing retry: the failure credits nothing, the recovered renewal its month once
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_FAIL_TO_RENEW", "GRACE_PERIOD", renewal)); err != nil || processed {
			tb.Fatalf("the billing retry: %t %v", processed, err)
		}
		raised := testComputeCpu1HourNanoUsd + 1_000_000
		// the catalog's cpu-1 raised: the test's price source is fixed when made, where the catalog's reads its newest
		// price at each call, so a source at the raised price, and the store paths over it, stand in for the next day
		store.deps.TierEnclavePrice = testComputeTierEnclavePrice{hourNanoUsd: raised}
		apple, _ = newTestComputeAppleStore(store)
		recovered := (&testAppleTransaction{transactionId: "3000000000000003", originalId: "3000000000000001", productId: testComputeMini, networkId: &networkId, purchase: start.AddDate(0, 2, 0), reason: computeAppleReasonRenewal}).claims()
		for i := 0; i < 2; i += 1 {
			processed, err := apple.Notification(store.ctx, testAppleNotification("DID_RENEW", "BILLING_RECOVERY", recovered))
			if err != nil || processed != (i == 0) {
				tb.Fatalf("the recovered renewal %d: %t %v", i, processed, err)
			}
		}
		next := testComputeTierGrantCredits(sidecar.ComputeTierMini, raised)
		if !testComputeCreditedIs(store.credited(networkId), 2*month+next) || !testComputeCreditedIs(next-month, 0.73) {
			tb.Fatalf("after the recovered renewal %v credits, its month %v", store.credited(networkId), next)
		}
	})
}

// Two upgrades in one sitting, Compute Mini to Pro to Ultra, each taking effect at once with its prorated refund,
// grant about the largest tier's grant, not their sum (TIER-2); a downgrade takes effect at the next renewal, which
// grants the smaller tier whole. An upgrade from Pro's own product finds no tier it replaces and grants the whole.
func TestAppleUpgradesGrantTheDifference(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, history := newTestComputeAppleStore(store)
		networkId := store.network()
		start := server.NowUtc()
		original := "4000000000000001"
		for i, productId := range []string{testComputeMini, testComputePro, testComputeUltra} {
			claims := (&testAppleTransaction{
				transactionId: fmt.Sprintf("400000000000000%d", i+1), originalId: original,
				productId: productId, networkId: &networkId, purchase: start.Add(time.Duration(i) * time.Minute),
			}).claims()
			history.add(claims)
			kind, subtype := "DID_CHANGE_RENEWAL_PREF", computeAppleSubtypeUpgrade
			if i == 0 {
				kind, subtype = "SUBSCRIBED", "INITIAL_BUY"
			}
			if processed, err := apple.Notification(store.ctx, testAppleNotification(kind, subtype, claims)); err != nil || !processed {
				tb.Fatalf("change %d: %t %v", i, processed, err)
			}
		}
		ultra := testComputeTierGrantCredits(sidecar.ComputeTierUltra, testComputeCpu1HourNanoUsd)
		if credited := store.credited(networkId); credited < ultra-0.1 || ultra+0.1 < credited {
			tb.Fatalf("two changes in a sitting credited %v credits, not about the largest tier's %v", credited, ultra)
		}
		downgrade := (&testAppleTransaction{
			transactionId: "4000000000000009", originalId: original, productId: testComputeMini, networkId: &networkId,
			purchase: start.Add(2*time.Minute).AddDate(0, 1, 0), reason: computeAppleReasonRenewal,
		}).claims()
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_CHANGE_RENEWAL_PREF", "DOWNGRADE", downgrade)); err != nil || processed {
			tb.Fatalf("a downgrade's notice credited: %t %v", processed, err)
		}
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_RENEW", "", downgrade)); err != nil || !processed {
			tb.Fatalf("the renewal at the smaller tier: %t %v", processed, err)
		}
		mini := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		if credited := store.credited(networkId); credited < ultra+mini-0.1 || ultra+mini+0.1 < credited {
			tb.Fatalf("after the renewal %v credits", credited)
		}
		// Pro's own subscription, in the same group, upgraded to a tier
		fromPro := store.network()
		pro := (&testAppleTransaction{transactionId: "4100000000000001", productId: "supporter", networkId: &fromPro, purchase: start}).claims()
		pro["type"] = computeAppleTypeSubscription
		pro["expiresDate"] = float64(start.AddDate(0, 1, 0).UnixMilli())
		history.add(pro)
		upgraded := (&testAppleTransaction{
			transactionId: "4100000000000002", originalId: "4100000000000001", productId: testComputeMini, networkId: &fromPro,
			purchase: start.Add(time.Minute),
		}).claims()
		history.add(upgraded)
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_CHANGE_RENEWAL_PREF", computeAppleSubtypeUpgrade, upgraded)); err != nil || !processed {
			tb.Fatalf("the upgrade from Pro: %t %v", processed, err)
		}
		if !testComputeCreditedIs(store.credited(fromPro), mini) {
			tb.Fatalf("the upgrade from Pro credited %v, not the whole grant %v", store.credited(fromPro), mini)
		}
	})
}

// A REFUND or a REVOKE reverses the transaction's lot, what it paid for staying charged; a refunded transaction the
// app reports again credits nothing.
func TestAppleRefundReversesTheLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		networkId := store.network()
		for _, kind := range []string{"REFUND", "REVOKE"} {
			claims := (&testAppleTransaction{transactionId: "5000000000000001" + kind, productId: testComputePro, networkId: &networkId, purchase: server.NowUtc()}).claims()
			if _, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims)); err != nil {
				tb.Fatal(err)
			}
			claims["revocationDate"] = float64(server.NowUtc().UnixMilli())
			if _, err := apple.Notification(store.ctx, testAppleNotification(kind, "", claims)); err != nil {
				tb.Fatal(err)
			}
			lot := store.lot(sidecarmodel.ComputeMarketAppStore, claims["transactionId"].(string))
			if lot == nil || lot.ReversedTime == nil {
				tb.Fatalf("%s left the lot: %+v", kind, lot)
			}
			result, err := apple.VerifyTransaction(store.ctx, claims, networkId)
			if err != nil || result.Status != VerifyPurchaseStatusInvalid {
				tb.Fatalf("a refunded transaction reported: %+v %v", result, err)
			}
		}
	})
}

// A refund can overtake the notice and the report of its purchase, whose claims were signed before it: Apple sends a
// notice again for days, and a device keeps its report. Neither credits the month after its money went back, whether or
// not anything was credited before; a refund that Apple takes back credits the one that never was.
func TestAppleRefundBeforeItsPurchaseCreditsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		setProCycleTestData(tb, 10*model.Tib)
		// Pro is written for a network that has its row
		network := func(name string) server.Id {
			networkId := store.network()
			model.Testing_CreateNetwork(store.ctx, networkId, name, server.NewId())
			return networkId
		}
		notify := func(kind string, claims map[string]any, want bool) {
			tb.Helper()
			if processed, err := apple.Notification(store.ctx, testAppleNotification(kind, "", claims)); err != nil || processed != want {
				tb.Fatalf("%s: credited %t %v", kind, processed, err)
			}
		}
		report := func(claims map[string]any, networkId server.Id, want string) {
			tb.Helper()
			if result, err := apple.VerifyTransaction(store.ctx, claims, networkId); err != nil || result.Status != want {
				tb.Fatalf("a report: %+v %v, want %s", result, err, want)
			}
		}
		renewals := func(networkId server.Id) int64 {
			return store.count(`SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND $2 < end_time`, networkId, server.NowUtc())
		}

		networkId := network("synthetic-refund-never")
		const never = "5000000000000101"
		sold := (&testAppleTransaction{transactionId: never, productId: testComputePro, networkId: &networkId, purchase: server.NowUtc()}).claims()
		notify("REFUND", testAppleRefunded(sold, server.NowUtc()), false)
		notify("SUBSCRIBED", sold, false)
		report(sold, networkId, VerifyPurchaseStatusInvalid)
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, never); lot != nil || renewals(networkId) != 0 || store.tier(networkId) != nil {
			tb.Fatalf("a month refunded before its notice came gives the lot %+v, %d of Pro and the tier %+v", lot, renewals(networkId), store.tier(networkId))
		}
		notify("REFUND_REVERSED", sold, true)
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, never); lot == nil || lot.ReversedTime != nil || renewals(networkId) != 1 {
			tb.Fatalf("a month whose refund was taken back gives the lot %+v and %d of Pro", lot, renewals(networkId))
		}
		report(sold, networkId, VerifyPurchaseStatusAlreadyCredited)

		otherId := network("synthetic-refund-credited")
		const credited = "5000000000000102"
		had := (&testAppleTransaction{transactionId: credited, productId: testComputePro, networkId: &otherId, purchase: server.NowUtc()}).claims()
		notify("SUBSCRIBED", had, true)
		notify("REFUND", testAppleRefunded(had, server.NowUtc()), false)
		for range 2 {
			notify("SUBSCRIBED", had, false)
			report(had, otherId, VerifyPurchaseStatusInvalid)
			notify("REFUND_REVERSED", had, false)
			if lot := store.lot(sidecarmodel.ComputeMarketAppStore, credited); lot == nil || lot.ReversedTime == nil || renewals(otherId) != 0 {
				tb.Fatalf("a refunded month told again gives the lot %+v and %d of Pro", lot, renewals(otherId))
			}
			if tier := store.tier(otherId); tier == nil || tier.State != sidecarmodel.ComputeTierStateEnded {
				tb.Fatalf("a refunded month told again leaves the tier %+v", tier)
			}
		}

		// Apple took the refund back after the month was over: support hears of it
		lateId := network("synthetic-refund-late")
		const late = "5000000000000103"
		over := (&testAppleTransaction{transactionId: late, productId: testComputePro, networkId: &lateId, purchase: server.NowUtc().AddDate(0, -2, 0)}).claims()
		notify("REFUND", testAppleRefunded(over, server.NowUtc()), false)
		notify("REFUND_REVERSED", over, false)
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, late); lot != nil {
			tb.Fatalf("a month that is over was credited: %+v", lot)
		}
		if onFile := store.count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND action = 'credit_unfulfillable'`, late); onFile != 1 {
			tb.Fatalf("a month paid for and never had is on file %d times", onFile)
		}
	})
}

// A refund whose notice is handled while the purchase's own is being credited finds no lot to reverse, and the credit
// finds the refund once its lot stands: nothing of the month is left, and no Pro was granted.
func TestAppleRefundWhileItsPurchaseIsCreditedLeavesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		setProCycleTestData(tb, 10*model.Tib)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-refund-meanwhile", server.NewId())
		const transactionId = "5000000000000111"
		sold := (&testAppleTransaction{transactionId: transactionId, productId: testComputePro, networkId: &networkId, purchase: server.NowUtc()}).claims()
		var apple *ComputeAppleStore
		refunded := false
		exists := store.deps.NetworkExists
		// asked between the credit's look at the refunds on file and its lot
		store.deps.NetworkExists = func(ctx context.Context, networkId server.Id) (bool, error) {
			if !refunded {
				refunded = true
				if _, err := apple.Notification(ctx, testAppleNotification("REFUND", "", testAppleRefunded(sold, server.NowUtc()))); err != nil {
					return false, err
				}
			}
			return exists(ctx, networkId)
		}
		apple, _ = newTestComputeAppleStore(store)
		if processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", sold)); err != nil || processed || !refunded {
			tb.Fatalf("a purchase refunded meanwhile: credited %t, refunded %t, %v", processed, refunded, err)
		}
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, transactionId); lot == nil || lot.ReversedTime == nil {
			tb.Fatalf("a purchase refunded meanwhile keeps the lot %+v", lot)
		}
		if pro := store.count(`SELECT count(*) FROM subscription_renewal WHERE network_id = $1`, networkId); pro != 0 {
			tb.Fatalf("a purchase refunded meanwhile gives Pro %d times", pro)
		}
		if tier := store.tier(networkId); tier != nil && tier.State != sidecarmodel.ComputeTierStateEnded {
			tb.Fatalf("a purchase refunded meanwhile gives the tier %+v", tier)
		}
	})
}

// A purchase naming no network, such as an offer code redeemed in the store, binds as Pro's do: to the network whose
// app reports it first, its notification waiting for that report, and another network's report of it wrong_network.
func TestAppleNoAccountTokenBindsAsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		reporter := store.network()
		other := store.network()
		claims := (&testAppleTransaction{transactionId: "6000000000000001", productId: testComputeMini, purchase: server.NowUtc()}).claims()
		// the notification before any report has no network to credit: Apple sends it again
		if _, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims)); err == nil {
			tb.Fatal("an unbound notification was taken")
		}
		result, err := apple.VerifyTransaction(store.ctx, claims, reporter)
		if err != nil || result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the reporter: %+v %v", result, err)
		}
		if store.count(`SELECT count(*) FROM apple_offer_code_binding WHERE original_transaction_id = $1 AND network_id = $2`, "6000000000000001", reporter) != 1 {
			tb.Fatal("the report bound nothing")
		}
		result, err = apple.VerifyTransaction(store.ctx, claims, other)
		if err != nil || result.Status != VerifyPurchaseStatusWrongNetwork || !result.Held {
			tb.Fatalf("another network's report: %+v %v", result, err)
		}
		// its renewal follows the binding through the chain
		renewal := (&testAppleTransaction{transactionId: "6000000000000002", originalId: "6000000000000001", productId: testComputeMini, purchase: server.NowUtc().AddDate(0, 1, 0), reason: computeAppleReasonRenewal}).claims()
		if processed, err := apple.Notification(store.ctx, testAppleNotification("DID_RENEW", "", renewal)); err != nil || !processed {
			tb.Fatalf("the bound renewal: %t %v", processed, err)
		}
		month := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		if !testComputeCreditedIs(store.credited(reporter), 2*month) || store.credited(other) != 0 {
			tb.Fatalf("credited %v to the reporter, %v to the other", store.credited(reporter), store.credited(other))
		}
	})
}

// Another network's app that still has the transaction learns whether the server holds it for the network it names: not
// before a notification or that network's own report credited it, so the app leaves it open in the store and reports it
// again, and from then on. Its reports credit neither network.
func TestAppleAnotherNetworksReportSaysWhetherItIsHeld(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		payer, other := store.network(), store.network()
		claims := (&testAppleTransaction{transactionId: "6500000000000001", productId: testComputeMini, networkId: &payer, purchase: server.NowUtc()}).claims()
		for range 2 {
			result, err := apple.VerifyTransaction(store.ctx, claims, other)
			if err != nil || result.Status != VerifyPurchaseStatusWrongNetwork || result.Held {
				tb.Fatalf("before the notification: %+v %v", result, err)
			}
			if store.credited(payer) != 0 || store.credited(other) != 0 {
				tb.Fatal("another network's report credited")
			}
		}
		if processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims)); err != nil || !processed {
			tb.Fatalf("the notification: %t %v", processed, err)
		}
		result, err := apple.VerifyTransaction(store.ctx, claims, other)
		if err != nil || result.Status != VerifyPurchaseStatusWrongNetwork || !result.Held {
			tb.Fatalf("after the notification: %+v %v", result, err)
		}
		if result, err := apple.VerifyTransaction(store.ctx, claims, payer); err != nil || result.Status != VerifyPurchaseStatusAlreadyCredited || result.Held {
			tb.Fatalf("the network's own report: %+v %v", result, err)
		}
		if store.credited(other) != 0 {
			tb.Fatal("another network's report credited its own")
		}
	})
}

// A purchase naming a network that is gone credits nothing; only Apple refunds, so it is recorded for support.
func TestAppleGoneNetworkCreditsNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		gone := server.NewId()
		claims := (&testAppleTransaction{transactionId: "7000000000000001", productId: testComputeUltra, networkId: &gone, purchase: server.NowUtc()}).claims()
		processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims))
		if err != nil || processed {
			tb.Fatalf("a gone network: %t %v", processed, err)
		}
		if store.lot(sidecarmodel.ComputeMarketAppStore, "7000000000000001") != nil || store.credited(gone) != 0 {
			tb.Fatal("a gone network was credited")
		}
		if store.count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND action = 'credit_unfulfillable'`, "7000000000000001") != 1 {
			tb.Fatal("the payment was not recorded for support")
		}
	})
}

// Money that no network can ever be credited for doesn't leave a purchase open in the store for good: another network's
// report of one whose own network is gone, and a token that is no network's id, are recorded for support once and
// answered invalid, on which the app finishes it. A payment that names no network waits for a report, which binds and
// credits it, and support hears of it after a day without one.
func TestApplePaymentNoNetworkCanGetIsRecordedForSupport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		reporter := store.network()
		recorded := func(transactionId string, reason string) int64 {
			return store.count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND action = 'credit_unfulfillable' AND details::jsonb->>'reason' = $2`, transactionId, reason)
		}
		gone := server.NewId()
		goneClaims := (&testAppleTransaction{transactionId: "7100000000000001", productId: testComputeMini, networkId: &gone, purchase: server.NowUtc()}).claims()
		badClaims := (&testAppleTransaction{transactionId: "7100000000000002", productId: testComputeMini, purchase: server.NowUtc()}).claims()
		badClaims["appAccountToken"] = "no network"
		for _, unowned := range []struct {
			claims map[string]any
			reason string
		}{{claims: goneClaims, reason: "destination_deleted"}, {claims: badClaims, reason: "destination_unresolved"}} {
			transactionId := unowned.claims["transactionId"].(string)
			for range 2 {
				result, err := apple.VerifyTransaction(store.ctx, unowned.claims, reporter)
				if err != nil || result.Status != VerifyPurchaseStatusInvalid || result.Held {
					tb.Fatalf("%s: %+v %v", unowned.reason, result, err)
				}
			}
			if count := recorded(transactionId, unowned.reason); count != 1 {
				tb.Fatalf("%s: recorded %d times", unowned.reason, count)
			}
		}
		// no money of its own: a sandbox purchase is refused and nobody hears of it
		sandbox := (&testAppleTransaction{transactionId: "7100000000000003", productId: testComputeMini, purchase: server.NowUtc()}).claims()
		sandbox["appAccountToken"], sandbox["environment"] = "no network", appleEnvironmentSandbox
		if result, err := apple.VerifyTransaction(store.ctx, sandbox, reporter); err != nil || result.Status != VerifyPurchaseStatusInvalid {
			tb.Fatalf("a sandbox purchase: %+v %v", result, err)
		}
		if recorded("7100000000000003", "destination_unresolved") != 0 {
			tb.Fatal("a sandbox purchase was recorded for support")
		}

		for _, unbound := range []struct {
			transactionId string
			age           time.Duration
			recorded      int64
		}{{transactionId: "7100000000000004", age: time.Hour}, {transactionId: "7100000000000005", age: appleStoreUnreportedAge + time.Hour, recorded: 1}} {
			claims := (&testAppleTransaction{transactionId: unbound.transactionId, productId: testComputeMini, purchase: server.NowUtc().Add(-unbound.age)}).claims()
			for range 2 {
				if _, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims)); err == nil {
					tb.Fatal("a notification that names no network was taken, and Apple sends it no more")
				}
			}
			if count := recorded(unbound.transactionId, "destination_unresolved"); count != unbound.recorded {
				tb.Fatalf("%s after its purchase: recorded %d times, want %d", unbound.age, count, unbound.recorded)
			}
			result, err := apple.VerifyTransaction(store.ctx, claims, reporter)
			if err != nil || result.Status != VerifyPurchaseStatusCredited {
				tb.Fatalf("the report that binds it: %+v %v", result, err)
			}
		}
	})
}

// A payer past its new account's $100 a day across networks is credited all the same, the store having taken the
// money, and flagged for review: five of Compute Pro's grants come to $96.90, the sixth passes $100.
func TestApplePayerPastLimitsCreditedAndFlagged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		month := testComputeTierGrantCredits(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)
		for i := 0; i < 6; i += 1 {
			networkId := store.network()
			claims := (&testAppleTransaction{
				transactionId: fmt.Sprintf("800000000000000%d", i), productId: testComputePro, networkId: &networkId,
				appTransactionId: "app_synthetic_heavy", purchase: server.NowUtc(),
			}).claims()
			if processed, err := apple.Notification(store.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims)); err != nil || !processed {
				tb.Fatalf("purchase %d: %t %v", i, processed, err)
			}
			flagged := store.metrics.Value("urnetwork_compute_alarms_total", sidecarcontroller.ComputeAlarmPurchaseFlagged)
			if (i < 5 && flagged != 0) || (i == 5 && flagged != 1) {
				tb.Fatalf("purchase %d flagged %v times", i, flagged)
			}
			if !testComputeCreditedIs(store.credited(networkId), month) {
				tb.Fatalf("purchase %d credited %v", i, store.credited(networkId))
			}
		}
	})
}

// A tier includes Pro (D-TIER-2; TIER-8): through the routes Pro's purchases take, a tier's period is credited its
// grant and grants Pro through Pro's cycle chain, a supporter renewal of market compute_tier with its paid end and the
// cycle's grant, once a period however often reported, and never through Pro's App Store tables; Pro's products reach
// no compute path, so Pro grants no credits.
func TestAppleTierGrantsProAndProGrantsNoCompute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		previous := computeAppleStoreProcess
		computeAppleStoreProcess = func() *ComputeAppleStore { return apple }
		defer func() { computeAppleStoreProcess = previous }()
		setProCycleTestData(tb, 10*model.Tib)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "compute-apple-tier-pro", server.NewId())
		clientSession := session.Testing_CreateClientSession(store.ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
		proProducts := []string{"supporter", "supporter_yearly"}
		start := server.NowUtc().Add(-time.Hour)
		tier := (&testAppleTransaction{transactionId: "9000000000000001", productId: testComputeMini, networkId: &networkId, purchase: start}).claims()
		result, err := VerifyAppleTransactionClaims(tier, proProducts, clientSession)
		if err != nil || result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the routed report: %+v %v", result, err)
		}
		notification := testAppleNotification("SUBSCRIBED", "INITIAL_BUY", tier)
		if processed, err := ProcessAppleNotification(store.ctx, notification, proProducts); err != nil || processed {
			tb.Fatalf("the routed notification of a reported period: %t %v", processed, err)
		}
		renewals := computeTierProTestRenewals(tb, store.ctx, networkId, model.SubscriptionMarketComputeTier)
		if len(renewals) != 1 || renewals[0].transactionId != "9000000000000001" || renewals[0].paidEndTime == nil ||
			!renewals[0].paidEndTime.Equal(start.AddDate(0, 1, 0).Truncate(time.Millisecond)) {
			tb.Fatalf("the tier's Pro periods %+v", renewals)
		}
		if !model.IsProNetworkFresh(store.ctx, networkId) {
			tb.Fatal("the tier did not grant Pro")
		}
		if _, grants := proCycleTestBalances(tb, store.ctx, networkId); len(grants) != 1 || grants[0].startByteCount != 10*model.Tib {
			tb.Fatalf("the tier's cycle grants %+v", grants)
		}
		if store.count(`SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND market <> $2`, networkId, model.SubscriptionMarketComputeTier) != 0 ||
			store.count(`SELECT count(*) FROM apple_subscription_transaction WHERE network_id = $1`, networkId) != 0 ||
			store.count(`SELECT count(*) FROM apple_notification WHERE notification_uuid = $1`, notification.NotificationUUID) != 0 {
			tb.Fatal("a compute product reached Pro's own App Store path")
		}
		if !testComputeCreditedIs(store.credited(networkId), testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)) {
			tb.Fatalf("compute credited %v", store.credited(networkId))
		}
		// Pro's products are none of compute's
		pro := (&testAppleTransaction{transactionId: "9000000000000003", productId: "supporter", networkId: &networkId, purchase: server.NowUtc()}).claims()
		pro["expiresDate"] = float64(server.NowUtc().AddDate(0, 1, 0).UnixMilli())
		if computeAppleNotificationOf(testAppleNotification("SUBSCRIBED", "INITIAL_BUY", pro)) {
			tb.Fatal("a Pro notification routes to compute")
		}
		if result, err := apple.VerifyTransaction(store.ctx, pro, networkId); err != nil || result.Status != VerifyPurchaseStatusInvalid {
			tb.Fatalf("a Pro product in compute's path: %+v %v", result, err)
		}
		if store.lot(sidecarmodel.ComputeMarketAppStore, "9000000000000003") != nil {
			tb.Fatal("a Pro product credited compute")
		}
		// the tier's refund ends its Pro with its lot
		tier["revocationDate"] = float64(server.NowUtc().UnixMilli())
		if _, err := apple.Notification(store.ctx, testAppleNotification("REFUND", "", tier)); err != nil {
			tb.Fatal(err)
		}
		if model.IsProNetworkFresh(store.ctx, networkId) {
			tb.Fatal("the refunded tier left Pro on")
		}
	})
}

// The network's compute tier, nil for none.
func (self *testComputeStoreEnv) tier(networkId server.Id) *sidecarmodel.ComputeTier {
	self.t.Helper()
	tier, err := sidecarmodel.ComputeTierGet(self.env, self.ctx, networkId)
	if err != nil {
		self.t.Fatal(err)
	}
	return tier
}

// The network's monthly plan, as GET api/compute/auto-renew shows it.
func (self *testComputeStoreEnv) plan(networkId server.Id) *sidecarcontroller.ComputeMonthlyState {
	self.t.Helper()
	state, err := sidecarcontroller.ComputeAutoRenew(self.env, self.ctx, sidecarmodel.DefaultComputeLedgerSettings(), networkId)
	if err != nil {
		self.t.Fatal(err)
	}
	return state.Monthly
}

// A notification of kind about transaction, with its renewal info: auto-renew's switch and the plan that renews next.
func testAppleRenewalNotification(kind string, subtype string, claims map[string]any, autoRenewStatus int, autoRenewProductId string) AppleNotificationDecodedPayload {
	notification := testAppleNotification(kind, subtype, claims)
	notification.RenewalInfo = map[string]any{
		"originalTransactionId": claims["originalTransactionId"],
		"autoRenewStatus":       float64(autoRenewStatus),
		"autoRenewProductId":    autoRenewProductId,
	}
	return notification
}

// A tier's subscription is the network's monthly plan as its notifications report it (BAL-M12-11, §48.5): SUBSCRIBED
// records it by its original transaction id, a downgrade's DID_CHANGE_RENEWAL_PREF shows the tier that renews next and
// credits nothing, DID_CHANGE_RENEWAL_STATUS turns it off and on, EXPIRED ends it, and the app's report of a month
// credits alone, the plan left as the notifications said.
func TestApplePlanReportedToAutoRenew(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		networkId := store.network()
		start := server.NowUtc().Add(-24 * time.Hour)
		proTier, miniTier := testComputePro, testComputeMini
		month := testComputeTierGrantCredits(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)
		first := (&testAppleTransaction{transactionId: "6000000000000001", productId: proTier, networkId: &networkId, purchase: start}).claims()
		if _, err := apple.Notification(store.ctx, testAppleRenewalNotification("SUBSCRIBED", "INITIAL_BUY", first, 1, proTier)); err != nil {
			tb.Fatal(err)
		}
		if plan := store.plan(networkId); !plan.On || plan.Market != sidecarmodel.ComputeMarketAppStore || plan.Credits != 15 || plan.Tier != sidecar.ComputeTierPro {
			tb.Fatalf("subscribed: %+v", plan)
		}
		if _, err := apple.Notification(store.ctx, testAppleRenewalNotification("DID_CHANGE_RENEWAL_PREF", "DOWNGRADE", first, 1, miniTier)); err != nil {
			tb.Fatal(err)
		}
		if plan := store.plan(networkId); !plan.On || plan.Credits != 5 || plan.Tier != sidecar.ComputeTierMini || !testComputeCreditedIs(store.credited(networkId), month) {
			tb.Fatalf("a downgrade: %+v, %v credited", plan, store.credited(networkId))
		}
		if _, err := apple.Notification(store.ctx, testAppleRenewalNotification("DID_CHANGE_RENEWAL_STATUS", "AUTO_RENEW_DISABLED", first, 0, miniTier)); err != nil {
			tb.Fatal(err)
		}
		if plan := store.plan(networkId); plan.On {
			tb.Fatalf("auto-renew turned off: %+v", plan)
		}
		if _, err := apple.Notification(store.ctx, testAppleRenewalNotification("DID_CHANGE_RENEWAL_STATUS", "AUTO_RENEW_ENABLED", first, 1, miniTier)); err != nil {
			tb.Fatal(err)
		}
		if plan := store.plan(networkId); !plan.On {
			tb.Fatalf("auto-renew turned on: %+v", plan)
		}
		if _, err := apple.Notification(store.ctx, testAppleRenewalNotification("EXPIRED", "VOLUNTARY", first, 1, miniTier)); err != nil {
			tb.Fatal(err)
		}
		if plan := store.plan(networkId); plan.On {
			tb.Fatalf("expired: %+v", plan)
		}
		renewal := (&testAppleTransaction{transactionId: "6000000000000002", originalId: "6000000000000001", productId: proTier, networkId: &networkId, purchase: start.AddDate(0, 1, 0), reason: computeAppleReasonRenewal}).claims()
		result, err := apple.VerifyTransaction(store.ctx, renewal, networkId)
		if err != nil || result.Status != VerifyPurchaseStatusCredited {
			tb.Fatalf("the app's report of a month: %+v %v", result, err)
		}
		if plan := store.plan(networkId); plan.On || !testComputeCreditedIs(store.credited(networkId), 2*month) {
			tb.Fatalf("after the app's report: %+v, %v credited", plan, store.credited(networkId))
		}
		if store.count(`SELECT count(*) FROM compute_auto_renew WHERE network_id = $1 AND store_ref = $2`, networkId, "6000000000000001") != 1 {
			tb.Fatal("the plan is not kept by its original transaction id")
		}
	})
}
