//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_store_test.go -- the App Store and Google Play in the server of the journeys (alone_world_test.go). Each sells what
// the server says that a store sells, for a price of its own. The App Store signs each purchase as Apple does, under a root of
// its own; Google Play answers for its token when the server asks. The server checks that and credits the purchase itself;
// nothing here gives a network a plan.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The Team's own subscription group (sidecar/team_products.go).
const aloneTeamStoreGroup = "urnetwork_team"

type aloneAppStore struct {
	stores *computetest.FakeStores
	play   *alonePlay
	// whose payments share the stores, nil where there are none: a Team's purchase is none of what one of them holds back
	money *aloneMoney
}

func (self *aloneAppStore) buys(do func() (string, error)) (string, error) {
	if self.money == nil {
		return do()
	}
	return self.money.happen(false, do)
}

// Google Play, and the purchases as Android's app keeps them.
type alonePlay struct {
	fake        *computetest.FakePlay
	packageName string

	stateLock sync.Mutex
	// by the digest that the app calls a purchase by
	bought map[string]*alonePlayPurchase
}

type alonePlayPurchase struct {
	Id string `json:"id"`
	// the plan in force, also while another waits for the renewal: Google Play's answer to the app names that one only after it
	ProductId   string `json:"product_id"`
	Account     string `json:"account"`
	Signed      string `json:"signed"`
	PackageName string `json:"package_name"`
	// the app told Google Play that it has it, and forgot it
	finished bool
	// the purchase that took its place
	next *alonePlayPurchase
	// the plan that waits for the renewal, "" for none
	waits string
	// the money went back, and the store account has it no more
	ended bool
}

// The plan of Pro in Google Play that renews each month (controller/store_plan.go), and the name of any other product's plan.
const alonePlayProPlan, alonePlayPlan = "supporter-base", "monthly"

// Our server asks this Google Play from here on, before the first request reads who it is.
func newAlonePlay(t testing.TB, stores *computetest.FakeStores) *alonePlay {
	t.Helper()
	settings := computetest.DefaultFakePlaySettings()
	t.Cleanup(controller.Testing_UseComputePlayFixture(t, stores.Play.Url(), stores.Play.TokenInfoUrl(), settings.PackageName, stores.Play.AccessToken()))
	t.Cleanup(server.Vault.PushSimpleResource("google.yml",
		// the made-up sign-in is never used, since the world gives the token, but without one our server doesn't ask what renews
		fmt.Appendf(nil, "webhook:\n  publisher_email: %q\n  audience: %q\n  package_name: %q\noauth:\n  client_id: journeys\n  client_secret: journeys\n  refresh_token: journeys\n",
			settings.PublisherEmail, settings.Audience, settings.PackageName)))
	t.Cleanup(server.Config.PushSimpleResource("play.yml", []byte("skus:\n  supporter: {fee_fraction: 0.15, supporter: true}\n")))
	return &alonePlay{fake: stores.Play, packageName: settings.PackageName, bought: map[string]*alonePlayPurchase{}}
}

// The person confirms Google Play's sheet for the network account. Answers the purchase by the digest that the app calls it by
// (android ComputeStoreProvider.kt: proofId), since the token itself opens it.
func (self *alonePlay) buy(productId string, account string) (id string, err error) {
	purchase, err := self.take(productId, account, self.fake.Subscribe)
	if err != nil {
		return "", err
	}
	return purchase.Id, nil
}

// The same for a plan in the place of the account's plan replaces, as the app asks for it: SidecarComputeReplace* of the sdk,
// which android ComputeStoreProvider.kt turns into Google Play's ReplacementMode.
func (self *alonePlay) replace(productId string, account string, replaces string, mode string) (id string, err error) {
	old := (*alonePlayPurchase)(nil)
	for _, owned := range self.owned(account) {
		if owned.ProductId == replaces {
			old = owned
		}
	}
	if old == nil {
		return "", fmt.Errorf("%s has no %s to replace", account, replaces)
	}
	purchase, err := self.take(productId, account, func(bought *computetest.FakePlayPurchase) (string, error) {
		switch mode {
		case "full_price":
			return self.fake.Replace(old.Signed, bought)
		case "prorated", "keep_date":
			bought.KeepsBillingDate = true
			return self.fake.Replace(old.Signed, bought)
		case "at_renewal":
			return self.fake.ReplaceAtRenewal(old.Signed, bought)
		}
		return "", fmt.Errorf("Google Play replaces no plan by %q", mode)
	})
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	old.next = purchase
	if mode == "at_renewal" {
		purchase.ProductId, purchase.waits = old.ProductId, productId
	}
	return purchase.Id, nil
}

// What the store account holds for the network account: no purchase that ended or that another took the place of.
func (self *alonePlay) owned(account string) []*alonePlayPurchase {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	owned := []*alonePlayPurchase{}
	for _, purchase := range self.bought {
		if purchase.Account == account && purchase.next == nil && !purchase.ended {
			owned = append(owned, purchase)
		}
	}
	return owned
}

// The paid month of id's subscription is over: the next one is paid, of the plan that waited for it if one did.
func (self *alonePlay) renew(id string) (orderId string, err error) {
	purchase := self.last(id)
	if orderId, err = self.fake.Renew(purchase.Signed); err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if purchase.waits != "" {
		purchase.ProductId, purchase.waits = purchase.waits, ""
	}
	return orderId, nil
}

// The money of id goes back.
func (self *alonePlay) refund(id string) error {
	purchase := self.purchase(id)
	if err := self.fake.Void(purchase.Signed); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	purchase.ended = true
	return nil
}

// The purchase that stands for id's subscription now, nil for a payment that another company took.
func (self *alonePlay) last(id string) *alonePlayPurchase {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	purchase := self.bought[id]
	for purchase != nil && purchase.next != nil {
		purchase = purchase.next
	}
	return purchase
}

func (self *alonePlay) take(productId string, account string, pay func(*computetest.FakePlayPurchase) (string, error)) (*alonePlayPurchase, error) {
	plan := alonePlayPlan
	if productId == "supporter" {
		plan = alonePlayProPlan
	}
	token, err := pay(&computetest.FakePlayPurchase{ProductId: productId, ObfuscatedAccountId: account, BasePlanId: plan})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(token))
	purchase := &alonePlayPurchase{Id: hex.EncodeToString(digest[:16]), ProductId: productId, Account: account, Signed: token, PackageName: self.packageName}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.bought[purchase.Id] = purchase
	return purchase, nil
}

// nil for a payment that another company took.
func (self *alonePlay) purchase(id string) *alonePlayPurchase {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.bought[id]
}

func (self *alonePlay) answer(id string) (string, error) {
	encoded, err := json.Marshal(self.purchase(id))
	return string(encoded), err
}

func (self *alonePlay) isFinished(id string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.bought[id].finished
}

// The app tells Google Play that it has the purchase, which is given back after three days otherwise.
func (self *alonePlay) finish(ctx context.Context, id string) error {
	purchase := self.purchase(id)
	if purchase == nil {
		return errors.New("Google Play has no such purchase")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/androidpublisher/v3/applications/%s/purchases/subscriptions/%s/tokens/%s:acknowledge",
		self.fake.Url(), url.PathEscape(self.packageName), url.PathEscape(purchase.ProductId), url.PathEscape(purchase.Signed)), strings.NewReader("{}"))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+self.fake.AccessToken())
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 1<<10))
		return fmt.Errorf("Google Play answered %d: %s", response.StatusCode, said)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	purchase.finished = true
	return nil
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
	return &aloneAppStore{stores: stores, play: newAlonePlay(t, stores)}
}

// The store's price of a product in thousandths of a dollar.
func (self *aloneAppStore) price(productId string) (milli int64, err error) {
	product, sold := sidecar.TeamStoreProductOf(productId)
	if !sold {
		return 0, fmt.Errorf("the store has no product %q", productId)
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
	// the person confirms the store's sheet: answers the purchase as the store's kit hands it to the app
	of("/app-store/buy", func(_ context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("account_id"))
		if err != nil {
			return "", err
		}
		milli, err := self.price(value("product_id"))
		if err != nil {
			return "", err
		}
		if value("store") == "google" {
			id, err := self.buys(func() (string, error) { return self.play.buy(value("product_id"), networkId.String()) })
			if err != nil {
				return "", err
			}
			return self.play.answer(id)
		}
		transactionId, err := self.buys(func() (string, error) {
			bought, err := self.stores.AppStore.Subscribe(&computetest.FakeApplePurchase{
				ProductId: value("product_id"), SubscriptionGroupId: aloneTeamStoreGroup, AppAccountToken: networkId.String(),
				Payer: networkId.String(), Price: milli,
			})
			if err != nil {
				return "", err
			}
			return bought.TransactionId, nil
		})
		if err != nil {
			return "", err
		}
		signed, err := self.stores.AppStore.SignedTransaction(transactionId)
		if err != nil {
			return "", err
		}
		answer, err := json.Marshal(map[string]string{"id": transactionId, "product_id": value("product_id"), "account": networkId.String(), "signed": signed})
		return string(answer), err
	})
}
