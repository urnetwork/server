//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_store_test.go -- the App Store in the server of the journeys (alone_world_test.go): it sells what the server says
// that a store sells, for a price of its own, and signs each purchase as Apple does, under a root of its own. The server checks
// that signature and credits the purchase itself; nothing here gives a network a plan.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The Team's own subscription group (sidecar/team_products.go).
const aloneTeamStoreGroup = "urnetwork_team"

type aloneAppStore struct {
	stores *computetest.FakeStores
}

// The App Store by itself, for a server without the companies that take payments (alone_world_money_test.go), whose store it
// is otherwise.
func newAloneAppStore(t testing.TB) *aloneAppStore {
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stores.Close)
	apple := settings.AppStore
	t.Cleanup(handlers.Testing_InstallAppleComputeVerifier(
		stores.AppStore.RootCertificate(), apple.BundleId, apple.AppAppleId, apple.Environment, sidecar.TeamStoreProducts()[0].ProductId))
	return &aloneAppStore{stores: stores}
}

// The store's price of a product in thousandths of a dollar.
func (self *aloneAppStore) price(productId string) (milli int64, err error) {
	product, sold := sidecar.TeamStoreProductOf(productId)
	if !sold {
		return 0, fmt.Errorf("the App Store has no product %q", productId)
	}
	milli = product.SeatCount * 12_990
	if product.Year {
		milli *= 10
	}
	return milli, nil
}

func (self *aloneAppStore) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// answers the price as the store writes it
	of("/app-store/price", func(_ context.Context, value func(name string) string) (string, error) {
		milli, err := self.price(value("product_id"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%q", fmt.Sprintf("$%d.%02d", milli/1000, milli%1000/10)), nil
	})
	// the person confirms the store's sheet: answers the signed purchase, which the store's kit hands to the app
	of("/app-store/buy", func(_ context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("account_id"))
		if err != nil {
			return "", err
		}
		milli, err := self.price(value("product_id"))
		if err != nil {
			return "", err
		}
		bought, err := self.stores.AppStore.Subscribe(&computetest.FakeApplePurchase{
			ProductId: value("product_id"), SubscriptionGroupId: aloneTeamStoreGroup, AppAccountToken: networkId.String(),
			Payer: networkId.String(), Price: milli,
		})
		if err != nil {
			return "", err
		}
		signed, err := self.stores.AppStore.SignedTransaction(bought.TransactionId)
		if err != nil {
			return "", err
		}
		answer, err := json.Marshal(map[string]string{"transaction_id": bought.TransactionId, "signed_transaction": signed})
		return string(answer), err
	})
}
