//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The App Store for the TIER cases, on the clock of the case's Stripe.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierStoreGroup      = "urnetwork_pro"
	userTierStoreSubscribed = "SUBSCRIBED/INITIAL_BUY"
	userTierStoreUpgraded   = "DID_CHANGE_RENEWAL_PREF/UPGRADE"
	userTierStoreFailed     = "DID_FAIL_TO_RENEW/GRACE_PERIOD"
)

// The App Store beside the Stripe of a sheet case, on the same clock: the person buys on the store's own sheet, the
// store sends its signed notices, and the app reports the purchase through its SDK.
type userTierStore struct {
	world *userTierSheets
	space *sdk.NetworkSpace
	apple *computetest.FakeAppStore
}

// Points the API's store clients at the case's App Store, which sells the three plans.
func (self *userTierSheets) openStore(space *sdk.NetworkSpace) *userTierStore {
	t := self.t
	t.Helper()
	apple, app := self.markets.AppStore, computetest.DefaultFakeAppStoreSettings()
	key, err := apple.ApiKeyPem()
	if err != nil {
		t.Fatal(err)
	}
	productIds := []string{}
	for _, product := range sidecar.ComputeStoreProducts(nil) {
		productIds = append(productIds, product.ProductId)
	}
	config, err := yaml.Marshal(map[string]any{
		"app_store_server_api_key_id": apple.ApiKeyId(), "issuer_id": apple.IssuerId(), "private_key": string(key),
		"app_store_notifications": map[string]any{
			"bundle_id": app.BundleId, "app_apple_id": app.AppAppleId, "product_ids": productIds, "environments": []string{app.Environment},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, restore := range []func(){
		server.Vault.PushSimpleResource("apple.yml", config),
		handlers.Testing_InstallAppleComputeVerifier(apple.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, productIds...),
		controller.Testing_UseAppleServerApi(t, apple.Url()),
	} {
		t.Cleanup(restore)
	}
	apple.Notifications().SetEndpoint(self.apiOrigin()+"/apple/notification", self.apiClient())
	return &userTierStore{world: self, space: space, apple: apple}
}

// The store's product for a plan and its price, in thousandths of a dollar.
func (self *userTierStore) listing(tier sidecar.ComputeTier) (string, int64) {
	t := self.world.t
	t.Helper()
	products := sidecar.ComputeStoreProducts(nil)
	index := slices.IndexFunc(products, func(product *sidecar.ComputeStoreProduct) bool { return product.Tier == tier })
	if index < 0 {
		t.Fatalf("no store sells %s", tier.Name())
	}
	return products[index].ProductId, products[index].PriceNanoUsd / (computeLedgerCredit / 1000)
}

// The person subscribes on the store's sheet, ago before now.
func (self *userTierStore) subscribe(person *userTierPerson, tier sidecar.ComputeTier, ago time.Duration) *computetest.FakeAppleTransaction {
	t := self.world.t
	t.Helper()
	productId, price := self.listing(tier)
	self.world.storeClock.Advance(-ago)
	transaction, err := self.apple.Subscribe(&computetest.FakeApplePurchase{
		ProductId: productId, SubscriptionGroupId: userTierStoreGroup, Payer: person.network.Name,
		AppAccountToken: person.network.NetworkId.String(), Price: price,
	})
	self.world.storeClock.Advance(ago)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The person moves the subscription up on the store's sheet, which bills the new plan now.
func (self *userTierStore) upgrade(previous *computetest.FakeAppleTransaction, tier sidecar.ComputeTier) *computetest.FakeAppleTransaction {
	t := self.world.t
	t.Helper()
	productId, price := self.listing(tier)
	transaction, err := self.apple.Upgrade(previous.OriginalTransactionId, productId, price)
	if err != nil {
		t.Fatalf("move up to %s in the App Store: %v", tier.Name(), err)
	}
	return transaction
}

// A world for a case that also buys from the App Store: the store's reports take the app's own API session, so it has
// the SDK's TLS ingress. space is set once the world is up.
func userTierStoreWorld(space **sdk.NetworkSpace) newUserTierWorld {
	return func(t testing.TB, closing *caseClose) *computeLedgerWorld {
		t.Helper()
		world, opened := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		*space = opened
		ledger := attachComputeLedgerWorld(t, world)
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start the compute block behind the SDK's ingress: %v", err)
		}
		return ledger
	}
}

// What the SDK tells the app about the purchase it reports.
type userTierStoreReport struct {
	Status   string `json:"status"`
	Terminal bool   `json:"terminal"`
	Finalize string `json:"finalize"`
}

// The app is signed in as the person's network until the answered function runs.
func (self *userTierStore) signIn(person *userTierPerson) func() {
	network, api := person.network, self.space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign())
	return func() { api.SetByJwt(previous) }
}

// The app reports a purchase with the signature the store gave it.
func (self *userTierStore) report(device *userTierDevice, transaction *computetest.FakeAppleTransaction) (*userTierStoreReport, error) {
	signed, err := self.apple.SignedTransaction(transaction.TransactionId)
	if err != nil {
		return nil, err
	}
	proof, err := json.Marshal(&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
	if err != nil {
		return nil, err
	}
	answer, err := device.app.Compute().StorePurchase(self.space.GetApi(), "app_store", string(proof))
	if err != nil {
		return nil, err
	}
	report := &userTierStoreReport{}
	return report, json.Unmarshal([]byte(answer), report)
}

// Both reports of one purchase end with the store told to finish it, and only one of all its reports and notices
// credited it.
func (self *userTierStore) reportTwice(person *userTierPerson, device *userTierDevice, transaction *computetest.FakeAppleTransaction, first string) {
	t := self.world.t
	t.Helper()
	defer self.signIn(person)()
	for _, status := range []string{first, controller.VerifyPurchaseStatusAlreadyCredited} {
		report, err := self.report(device, transaction)
		if err != nil || report.Status != status || !report.Terminal || report.Finalize != sdk.SidecarComputeFinalizeFinish {
			t.Fatalf("%s's report of %s was answered %+v, %v, want %s", device.name, transaction.ProductId, report, err, status)
		}
	}
}

// The store's last notice of a kind, sent twice, as a store that saw no answer does.
func (self *userTierStore) notify(ctx context.Context, kind string) {
	t := self.world.t
	t.Helper()
	notice := self.apple.Notifications().Last(kind)
	if notice == nil {
		t.Fatalf("the App Store sent no %s", kind)
	}
	for range 2 {
		if status, err := self.apple.Notifications().Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
			t.Fatalf("deliver the App Store's %s: HTTP %d, %v", kind, status, err)
		}
	}
}

// The app's reports of a purchase and the store's notices of it reach the API at once, two of each. All of them are
// answered as done, and one of the reports at most says it credited the purchase.
func (self *userTierStore) race(ctx context.Context, person *userTierPerson, device *userTierDevice, transaction *computetest.FakeAppleTransaction, kind string) {
	t := self.world.t
	t.Helper()
	notice := self.apple.Notifications().Last(kind)
	if notice == nil {
		t.Fatalf("the App Store sent no %s", kind)
	}
	defer self.signIn(person)()
	start, ends := make(chan struct{}), make(chan error, 4)
	credited := atomic.Int64{}
	for range 2 {
		go func() {
			<-start
			status, err := self.apple.Notifications().Deliver(ctx, notice.Id)
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("the App Store's %s was answered HTTP %d", kind, status)
			}
			ends <- err
		}()
		go func() {
			<-start
			report, err := self.report(device, transaction)
			switch {
			case err != nil:
			case report.Status == controller.VerifyPurchaseStatusCredited:
				credited.Add(1)
			case report.Status != controller.VerifyPurchaseStatusAlreadyCredited:
				err = fmt.Errorf("the report was answered %+v", report)
			}
			ends <- err
		}()
	}
	close(start)
	wait, cancel := context.WithTimeout(ctx, userTierStepWait)
	defer cancel()
	for range 4 {
		select {
		case err := <-ends:
			if err != nil {
				t.Fatalf("a report racing the store's notice: %v", err)
			}
		case <-wait.Done():
			t.Fatalf("wait for the reports and notices: %v", wait.Err())
		}
	}
	if 1 < credited.Load() {
		t.Fatalf("%d reports each credited the one purchase", credited.Load())
	}
}

// What a move up on Stripe credits (§48.6): it keeps the month and charges the plans' difference for the rest of it, so
// the difference of their credits for the same part.
func userTierRestOfMonthGrant(plans *sidecar.ComputeTiers, from, to sidecar.ComputeTier, startMs, endMs, movedMs int64) int64 {
	rest := new(big.Int).Mul(big.NewInt(userTierGrant(plans, to)-userTierGrant(plans, from)), big.NewInt(endMs-movedMs))
	return rest.Quo(rest, big.NewInt(endMs-startMs)).Int64()
}

// What a move up in a store credits (D-BAL-8): a new month of the new plan, less the old one's for the part of its
// period given back.
func userTierUpgradeGrant(plans *sidecar.ComputeTiers, from, to sidecar.ComputeTier, startMs, endMs, movedMs int64) int64 {
	back := new(big.Int).Mul(big.NewInt(userTierGrant(plans, from)), big.NewInt(endMs-movedMs))
	return userTierGrant(plans, to) - back.Quo(back, big.NewInt(endMs-startMs)).Int64()
}

// A plan's month of credits as the sheet's answer states it.
func userTierGrant(plans *sidecar.ComputeTiers, tier sidecar.ComputeTier) int64 {
	for _, plan := range plans.Plans {
		if plan.Tier == tier.String() {
			return plan.GrantNanoUsd
		}
	}
	return 0
}

// Every grant the network was given since the case began, oldest first, all of them this market's.
func (self *userTierSheets) requireGrants(ctx context.Context, device *userTierDevice, market sidecar.ComputeMarket, want ...int64) {
	t := self.t
	t.Helper()
	lots := []*sidecar.ComputeLotRow{}
	began, now := time.Now().UTC(), self.clock.Now().UTC()
	for month := time.Date(began.Year(), began.Month(), 1, 0, 0, 0, 0, time.UTC); !now.Before(month); month = month.AddDate(0, 1, 0) {
		statement, err := self.client(device.device).Statement(ctx, month.Format("2006-01"))
		if err != nil {
			t.Fatalf("read %s's statement of %s: %v", device.name, month.Format("2006-01"), err)
		}
		lots = append(lots, statement.Lots...)
	}
	slices.SortStableFunc(lots, func(a, b *sidecar.ComputeLotRow) int { return a.CreateTime.Compare(b.CreateTime) })
	amounts := []int64{}
	for _, lot := range lots {
		if lot.Market != market || lot.Kind != sidecar.ComputeLotKindSubscription || lot.ReversedTime != nil {
			t.Fatalf("%s's statement lists the lot %+v", device.name, lot)
		}
		amounts = append(amounts, lot.AmountNanoUsd)
	}
	if !slices.Equal(amounts, want) {
		t.Fatalf("%s's statement credits %v, want %v", device.name, amounts, want)
	}
}

// The network is on Pro now, from its compute plan alone.
func (self *userTierSheets) requirePlanPro(ctx context.Context, t testing.TB, person *userTierPerson) {
	t.Helper()
	networkId := server.Id(person.networkId())
	if !model.IsProNetworkFresh(ctx, networkId) {
		t.Fatalf("%s is not on Pro", person.network.Name)
	}
	renewals := model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter)
	if len(renewals) == 0 {
		t.Fatalf("%s has no Pro that a plan paid for", person.network.Name)
	}
	for _, renewal := range renewals {
		if renewal.Market != model.SubscriptionMarketComputeTier {
			t.Fatalf("%s pays for Pro beside its plan: %+v", person.network.Name, renewal)
		}
	}
}
