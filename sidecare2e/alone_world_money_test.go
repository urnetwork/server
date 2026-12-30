//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_money_test.go -- what a person pays for in the server of the journeys (alone_world_test.go): the card company
// and the two stores, as far as they stand outside the person's device. Compute's plans and credits are sold by the fakes of
// computetest (FakeStores), a Team by alone_world_people_test.go, and UR Pro by alone_world_pro_test.go. No real company is
// asked for anything.
//
// The control address does what happens outside an app: the person pays on the page that the app opened, or in the store's
// sheet; the company says so to our server, at once or late, and always twice; a payment is given back, renews or ends. It
// credits nothing itself: that is our server's, once the company's signed word has come or the app has reported.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

const (
	// The card company's own host, which compute's part of our server asks.
	aloneCardHost = "api.stripe.com"
	// The App Store Server API: what our server asks of a subscription that a phone bought.
	aloneAppStoreHost        = "api.storekit.itunes.apple.com"
	aloneAppStoreSandboxHost = "api.storekit-sandbox.itunes.apple.com"
	// Where the pages of the card company are. An app opens no payment page elsewhere.
	aloneCheckoutBase = "https://checkout.stripe.com/c/pay/"
	// What the App Store sells of ours: apple app/network/Shared/Billing/AppStoreSubscriptionManager.swift and
	// sidecar compute_products.go.
	aloneAppleProMonth = "supporter_monthly_26"
	aloneAppleProYear  = "supporter_yearly_26"
	aloneAppleGroup    = "urnetwork_pro"
	// How often a company looks for notices that are still to be sent.
	aloneNoticeInterval = 200 * time.Millisecond
	// How often a company sends each notice that was taken.
	aloneNoticeCount = 2
)

// The companies that take the payments.
type aloneMoney struct {
	world   *World
	compute *aloneCompute
	stores  *computetest.FakeStores
	play    *alonePlay
	pro     *alonePro
	// the company's part for a Team, and compute's
	team, fake http.Handler

	// held by what makes notices and by what sends them
	stateLock sync.Mutex
	// a notice that waits, by its id: the payment that it tells of
	held map[string]string
	// how often each notice was taken by our server
	taken map[string]int
	// whose card the page for pay as you go is about (alone_world_paygo_test.go)
	paygoCustomer string
}

// A key of this run alone, as compute-ledger.yml holds it.
func aloneLedgerKey() string {
	key := make([]byte, 32)
	rand.Read(key)
	return base64.StdEncoding.EncodeToString(key)
}

// Opens the companies. Before the first request, which reads their keys and prices; people sells the Teams.
func newAloneMoney(t testing.TB, world *World, compute *aloneCompute, internet *aloneServices, people *alonePeople) *aloneMoney {
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	settings.Stripe.CheckoutUrlBase = aloneCheckoutBase
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: "journeys of one app", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stores.Close)
	self := &aloneMoney{world: world, compute: compute, stores: stores, team: aloneCompanyAt(t, people.companyUrl), fake: aloneCompanyAt(t, stores.Stripe.Url()),
		held: map[string]string{}, taken: map[string]int{}}
	self.pro = newAlonePro(stores.Stripe.WebhookSecret())
	people.secret = stores.Stripe.WebhookSecret()
	t.Cleanup(server.Vault.PushSimpleResource("stripe.yml", fmt.Appendf(nil, "api:\n  token: %s\n  publishable_key: pk_test_alone\nwebhook:\n  signing_secret: %s\n",
		stores.Stripe.ApiKey(), stores.Stripe.WebhookSecret())))
	// the keys of the ledger's keyed hashes, without which nobody buys credit
	t.Cleanup(server.Vault.PushSimpleResource(controller.ComputeLedgerSecretsResourceName, fmt.Appendf(nil, "payer_hash_key: %s\npromo_hash_key: %s\n", aloneLedgerKey(), aloneLedgerKey())))
	t.Cleanup(server.Config.PushSimpleResource("stripe.yml", fmt.Appendf(nil, `checkout:
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
  return_url: https://billing.example/return
team_prices:
  seats_month: %s
  seat_month: %s
subscription_prices:
  monthly: %s
  yearly: %s
skus:
  %s: {fee_fraction: 0.03, supporter: true}
compute:
  product_id: prod_alone
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
  paygo:
    test_only: true
    success_url: https://billing.example/complete
    cancel_url: https://billing.example/cancel
    price_id: price_test_compute_block
    team_price_id: price_test_team_compute_block
    meter_id: mtr_test_compute_blocks
    event_name: compute_blocks
`, aloneTeamSeatsPrice, aloneTeamSeatPrice, aloneProMonthPrice, aloneProYearPrice, aloneProProduct)))
	// what ur says that Pro costs: a server without prices sells none
	t.Cleanup(model.Testing_SetProPriceTiers(model.Testing_ProPriceTier(model.PriceTierStandard, aloneProMonthCents/100, 40)))
	company := httptest.NewServer(self)
	t.Cleanup(company.Close)
	previous := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(company.URL), HTTPClient: company.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
	restore, err := controller.Testing_UseLoopbackStripeOrigin(company.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	internet.services[aloneCardHost] = self

	products := []string{aloneAppleProMonth, aloneAppleProYear}
	for _, tier := range []string{"mini", "pro", "ultra"} {
		products = append(products, "compute."+tier+".monthly")
	}
	for _, product := range sidecar.TeamStoreProducts() {
		products = append(products, product.ProductId)
	}
	store := settings.AppStore
	t.Cleanup(handlers.Testing_InstallAppleComputeVerifier(stores.AppStore.RootCertificate(), store.BundleId, store.AppAppleId, store.Environment, products...))

	key, err := stores.AppStore.ApiKeyPem()
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(map[string]any{"app_store_server_api_key_id": stores.AppStore.ApiKeyId(), "issuer_id": stores.AppStore.IssuerId(), "private_key": string(key),
		"app_store_notifications": map[string]any{"bundle_id": store.BundleId, "app_apple_id": store.AppAppleId, "product_ids": products, "environments": []string{store.Environment}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Vault.PushSimpleResource("apple.yml", credentials))
	appStore := aloneCompanyAt(t, stores.AppStore.Url())
	internet.services[aloneAppStoreHost], internet.services[aloneAppStoreSandboxHost] = appStore, appStore

	stores.Stripe.Events().SetEndpoint(world.apiOrigin()+"/pay/stripe", world.apiClient())
	stores.AppStore.Notifications().SetEndpoint(world.apiOrigin()+"/apple/notification", world.apiClient())
	self.play = newAlonePlay(t, stores)
	stores.Play.Notifications().SetEndpoint(world.apiOrigin()+"/pay/play", world.apiClient())
	ctx, cancel := context.WithCancel(world.T3().Context())
	var sending sync.WaitGroup
	sending.Go(func() { self.send(ctx) })
	sending.Go(func() { self.book(ctx) })
	t.Cleanup(func() {
		cancel()
		sending.Wait()
	})
	return self
}

func aloneCompanyAt(t testing.TB, origin string) http.Handler {
	t.Helper()
	target, err := url.Parse(origin)
	if err != nil || target.Host == "" {
		t.Fatalf("no company at %q: %v", origin, err)
	}
	return &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
}

// The card company as our server calls it: each request goes to the part that sells what it is about.
func (self *aloneMoney) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if r.Header.Get("Authorization") != "Bearer "+self.stores.Stripe.ApiKey() {
		http.Error(w, "another account's key", http.StatusUnauthorized)
		return
	}
	form := r.URL.Query()
	if written, err := url.ParseQuery(string(body)); err == nil {
		for name, values := range written {
			form[name] = values
		}
	}
	price := form.Get("line_items[0][price]")
	switch {
	case price == aloneTeamSeatsPrice, strings.HasPrefix(r.URL.Path, "/v1/prices/price_alone_team"), strings.Contains(r.URL.Path, aloneTeamMark), r.Method == http.MethodGet && r.URL.Path == "/v1/customers":
		self.team.ServeHTTP(w, r)
	case self.pro.sells(r, form):
		self.pro.serve(w, r, form)
	default:
		self.openPaygo(r, form)
		self.fake.ServeHTTP(w, r)
	}
}

// One notice of a company to our server.
type aloneNotice struct {
	id      string
	deliver func(ctx context.Context) (int, error)
}

func (self *aloneMoney) notices() []*aloneNotice {
	notices := self.pro.notices(self.world)
	for _, sent := range []*computetest.FakeStoreNotifications{self.stores.Stripe.Events(), self.stores.AppStore.Notifications(), self.stores.Play.Notifications()} {
		for _, notification := range sent.All() {
			notices = append(notices, &aloneNotice{id: notification.Id, deliver: func(ctx context.Context) (int, error) { return sent.Deliver(ctx, notification.Id) }})
		}
	}
	return notices
}

// taskworker's compute_settle: every two seconds what was settled comes among the network's charges.
func (self *aloneMoney) book(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(self.compute.ledger.SettleInterval):
		}
		for shard := range self.compute.ledger.SettleShardCount {
			if _, err := computeledger.ComputeBook(self.compute.env, ctx, self.compute.ledger, int16(shard)); err != nil && ctx.Err() == nil {
				glog.Warningf("[world]the charges of shard %d aren't booked: %v", shard, err)
			}
		}
	}
}

// Sends every notice that doesn't wait, until our server took it aloneNoticeCount times.
func (self *aloneMoney) send(ctx context.Context) {
	for ctx.Err() == nil {
		for _, notice := range self.notices() {
			self.stateLock.Lock()
			due := self.held[notice.id] == "" && self.taken[notice.id] < aloneNoticeCount
			self.stateLock.Unlock()
			if !due {
				continue
			}
			if status, err := notice.deliver(ctx); err != nil || status != http.StatusOK {
				continue
			}
			self.stateLock.Lock()
			self.taken[notice.id] += 1
			self.stateLock.Unlock()
		}
		select {
		case <-ctx.Done():
		case <-time.After(aloneNoticeInterval):
		}
	}
}

// Does what makes notices, and keeps those back where late is set, under the payment that do names.
func (self *aloneMoney) happen(late bool, do func() (payment string, err error)) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	before := map[string]bool{}
	for _, notice := range self.notices() {
		before[notice.id] = true
	}
	payment, err := do()
	if err != nil || !late {
		return payment, err
	}
	for _, notice := range self.notices() {
		if !before[notice.id] {
			self.held[notice.id] = payment
		}
	}
	return payment, nil
}

// The late notices of a payment are sent now.
func (self *aloneMoney) release(payment string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	found := false
	for id, of := range self.held {
		if of == payment {
			delete(self.held, id)
			found = true
		}
	}
	if !found {
		return fmt.Errorf("no notice of %s waits", payment)
	}
	return nil
}

// What a page's payment is known by: the last part of its address, or the id that the app has of it.
func alonePayment(page string) string {
	if parsed, err := url.Parse(page); err == nil && parsed.Host != "" {
		return parsed.Path[strings.LastIndex(parsed.Path, "/")+1:]
	}
	return page
}

// The person pays on the card company's page.
func (self *aloneMoney) pay(page string, declined bool, late bool) (string, error) {
	return self.happen(late, func() (string, error) {
		payment := alonePayment(page)
		if self.pro.owns(payment) {
			return payment, self.pro.pay(payment, declined)
		}
		if payment == self.stores.Stripe.PaygoSession() {
			return payment, self.payPaygo(declined)
		}
		card := &computetest.FakeStripeCard{Label: "journeys", Behavior: computetest.FakeStripeCardSucceeds}
		if declined {
			card.Behavior = computetest.FakeStripeCardDeclines
		}
		_, err := self.stores.Stripe.CompleteCheckout(payment, card)
		return payment, err
	})
}

// What a notice of the card company is about.
type aloneCharged struct {
	Id           string            `json:"id"`
	Metadata     map[string]string `json:"metadata"`
	Subscription string            `json:"subscription"`
	AmountPaid   int               `json:"amount_paid"`
	Parent       struct {
		Details struct {
			Metadata map[string]string `json:"metadata"`
		} `json:"subscription_details"`
	} `json:"parent"`
}

func (self *aloneCharged) of(networkId string) bool {
	for _, metadata := range []map[string]string{self.Metadata, self.Parent.Details.Metadata} {
		for _, value := range metadata {
			if value == networkId {
				return true
			}
		}
	}
	return false
}

// The compute purchases of the network that the card company told of as kind, each once.
func (self *aloneMoney) told(kind string, networkId string) ([]*aloneCharged, error) {
	told, seen := []*aloneCharged{}, map[string]bool{}
	for _, event := range self.stores.Stripe.Events().All() {
		if event.Type != kind {
			continue
		}
		said := struct {
			Data struct {
				Object *aloneCharged `json:"object"`
			} `json:"data"`
		}{}
		if err := json.Unmarshal(event.Body, &said); err != nil {
			return nil, err
		}
		if object := said.Data.Object; object != nil && object.of(networkId) && !seen[object.Id] {
			seen[object.Id] = true
			told = append(told, object)
		}
	}
	return told, nil
}

// How many payments of the network's the card company took, and how much of them it gave back, in cents.
func (self *aloneMoney) charged(networkId string) (count int, cents int, refunded int, err error) {
	count, cents, refunded = self.pro.charged(networkId)
	packs, err := self.told("payment_intent.succeeded", networkId)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, pack := range packs {
		charge, _ := self.stores.Stripe.PaymentIntent(pack.Id)["latest_charge"].(map[string]any)
		took, _ := charge["amount_captured"].(int64)
		gave, _ := charge["amount_refunded"].(int64)
		count, cents, refunded = count+1, cents+int(took), refunded+int(gave)
	}
	months, err := self.told("invoice.paid", networkId)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, month := range months {
		count, cents = count+1, cents+month.AmountPaid
	}
	return count, cents, refunded, nil
}

// The control's part about payments.
func (self *aloneMoney) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	self.controlPaygo(of)
	self.controlChange(of)
	// the person pays on the page, late=yes where the company's word comes later
	of("/buy/page", func(_ context.Context, value func(name string) string) (string, error) {
		return self.pay(value("page"), false, value("late") == "yes")
	})
	// the person tries a card that the bank refuses
	of("/buy/page-declined", func(_ context.Context, value func(name string) string) (string, error) {
		payment, err := self.pay(value("page"), true, false)
		if err == nil {
			return "", fmt.Errorf("the company took a refused card for %s", payment)
		}
		return err.Error(), nil
	})
	// the person confirms in the App Store's sheet; the signed transaction is what the store gives the app
	of("/buy/apple", func(_ context.Context, value func(name string) string) (string, error) {
		price, err := strconv.ParseInt(value("price"), 10, 64)
		if err != nil {
			return "", err
		}
		payment, err := self.happen(value("late") == "yes", func() (string, error) {
			bought, err := self.stores.AppStore.Subscribe(&computetest.FakeApplePurchase{ProductId: value("product"), SubscriptionGroupId: aloneAppleGroup,
				Payer: value("payer"), AppAccountToken: value("account"), Price: price})
			if err != nil {
				return "", err
			}
			return bought.TransactionId, nil
		})
		if err != nil {
			return "", err
		}
		return self.transaction(payment)
	})
	// the same in Google Play's sheet, whose purchase token is what the app gets. replace names the plan that the new one takes
	// the place of, and mode how
	of("/buy/google", func(_ context.Context, value func(name string) string) (string, error) {
		id, err := self.happen(value("late") == "yes", func() (string, error) {
			if value("replace") != "" {
				return self.play.replace(value("product"), value("account"), value("replace"), value("mode"))
			}
			return self.play.buy(value("product"), value("account"))
		})
		if err != nil {
			return "", err
		}
		return self.play.answer(id)
	})
	// what Google Play says that its account holds for the network
	of("/buy/google-owned", func(_ context.Context, value func(name string) string) (string, error) {
		encoded, err := json.Marshal(self.play.owned(value("account")))
		return string(encoded), err
	})
	// the App Store gives an app the transactions that no app has finished, and Android's app keeps those of Google Play itself
	of("/buy/unfinished", func(_ context.Context, value func(name string) string) (string, error) {
		if self.play.purchase(value("payment")) != nil {
			if self.play.isFinished(value("payment")) {
				return "", nil
			}
			return self.play.answer(value("payment"))
		}
		unfinished := self.stores.AppStore.Unfinished()
		if !slices.Contains(unfinished, value("payment")) {
			return "", nil
		}
		return self.transaction(value("payment"))
	})
	of("/buy/finish", func(ctx context.Context, value func(name string) string) (string, error) {
		if self.play.purchase(value("payment")) != nil {
			return "", self.play.finish(ctx, value("payment"))
		}
		return "", self.stores.AppStore.Finish(value("payment"))
	})
	// the company's late word arrives
	of("/buy/notice", func(_ context.Context, value func(name string) string) (string, error) {
		return "", self.release(value("payment"))
	})
	// the company gives the money back, as after a claim to it
	of("/buy/refund", func(_ context.Context, value func(name string) string) (string, error) {
		return self.happen(false, func() (string, error) {
			payment := alonePayment(value("payment"))
			if self.pro.owns(payment) {
				return payment, self.pro.refund(payment)
			}
			if self.play.purchase(payment) != nil {
				return payment, self.play.refund(payment)
			}
			return payment, self.stores.AppStore.Refund(payment)
		})
	})
	// a month is over and the company takes the next one's payment, or can't
	of("/buy/renew", func(_ context.Context, value func(name string) string) (string, error) {
		return self.happen(false, func() (string, error) {
			payment := alonePayment(value("payment"))
			if self.pro.owns(payment) {
				return payment, self.pro.renew(payment)
			}
			if self.play.purchase(payment) != nil {
				return self.play.renew(payment)
			}
			if network := value("network_id"); network != "" {
				bought, err := self.told("checkout.session.completed", network)
				if err != nil {
					return "", err
				}
				for _, page := range bought {
					if page.Subscription != "" {
						return self.stores.Stripe.RenewSubscription(page.Subscription)
					}
				}
				return "", errors.New("nobody bought a compute plan for this network")
			}
			renewed, err := self.stores.AppStore.Renew(payment)
			if err != nil {
				return "", err
			}
			return renewed.TransactionId, nil
		})
	})
	// the person ends the renewal on the company's page of their payments
	of("/buy/cancel", func(_ context.Context, value func(name string) string) (string, error) {
		return self.happen(false, func() (string, error) { return "", self.pro.cancel(alonePayment(value("payment"))) })
	})
	// yes while the card company will charge the next month of Pro
	of("/buy/renews", func(_ context.Context, value func(name string) string) (string, error) {
		renews, err := self.pro.renews(alonePayment(value("payment")))
		if err != nil || !renews {
			return "no", err
		}
		return "yes", nil
	})
	// {count, cents, refunded}: what the card company took for the network
	of("/buy/charged", func(_ context.Context, value func(name string) string) (string, error) {
		count, cents, refunded, err := self.charged(value("network_id"))
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(map[string]int{"count": count, "cents": cents, "refunded": refunded})
		return string(encoded), err
	})
	// how many payment pages the card company was asked for, so that a refused purchase is seen to have asked for none
	of("/buy/pages", func(context.Context, func(name string) string) (string, error) {
		return strconv.Itoa(self.stores.Stripe.RequestCount("POST /v1/checkout/sessions") + self.pro.pageCount()), nil
	})
	// others in the network spend nano_usd of its balance on a private model
	of("/spend", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := sidecar.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		nanoUsd, err := strconv.ParseInt(value("nano_usd"), 10, 64)
		if err != nil {
			return "", err
		}
		return "", self.spend(ctx, networkId, nanoUsd)
	})
	// our team stops or starts what credit can be spent on here: the private model's provider, and with of=computers the
	// seller of the cloud computers that the Compute plans promise
	of("/provider", func(ctx context.Context, value func(name string) string) (string, error) {
		db, err := self.compute.env.Db()
		if err != nil {
			return "", err
		}
		// credit is sold while any of the first three can take it, and the plans while the last can
		providers, known := map[string][]computeservice.ComputeProviderId{
			"":          {computeservice.ComputeProviderIdChutes},
			"models":    {aloneDirectProvider},
			"search":    {computeservice.ComputeProviderId(sidecar.WebSearchEngineBrave), computeservice.ComputeProviderId(sidecar.WebSearchEngineParallel)},
			"computers": {computeservice.ComputeProviderIdCathedral},
		}[value("of")]
		if !known {
			return "", fmt.Errorf("nobody sells %q", value("of"))
		}
		for _, provider := range providers {
			gate, _ := computeservice.ComputeProviderGateOf(provider)
			if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, provider,
				&computeservice.ComputeProviderGateResult{Gate: gate, Passed: value("on") == "yes", By: "journeys"}, time.Now().UTC().Truncate(time.Millisecond)); err != nil {
				return "", err
			}
		}
		return "", nil
	})
}

// A call as the broker books it, by a device that is none of the journey's apps.
func (self *aloneMoney) spend(ctx context.Context, networkId sidecar.Id, nanoUsd int64) error {
	env, ledger := self.compute.env, self.compute.ledger
	// what a network's calls are counted again by where the balance isn't at hand, as the broker does it (computeCountedBudgets)
	budgets := func(_ context.Context, subjects *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
		lines, err := computemodel.ComputeDefaultCountedLines(ledger, &computemodel.ComputeBudgetCaller{SidecarId: subjects.SidecarId, AgentId: subjects.AgentId}, subjects.MemberId)
		if err != nil {
			return nil, err
		}
		var untaggedId *sidecar.Id
		if subjects.MemberId != nil {
			untaggedId = &subjects.SidecarId
		}
		return append(lines, computemodel.ComputePolicyCountedLines(subjects.NetworkId, untaggedId, subjects.MemberId)...), nil
	}
	hold, err := computeledger.ComputeHold(env, ctx, ledger, &computeledger.ComputeHoldRequest{NetworkId: networkId, Kind: computemodel.ComputeChargeKindInference,
		Path: computemodel.ComputeHoldPathTee, SubjectRef: sidecar.NewId(), SidecarId: sidecar.NewId(), Provider: 1, HoldNanoUsd: nanoUsd, ReserveNanoUsd: nanoUsd, Budgets: budgets})
	if err != nil {
		return err
	}
	if !hold.Admitted {
		return fmt.Errorf("the balance doesn't pay %d: %+v", nanoUsd, hold.Refusal)
	}
	settled, err := computeledger.ComputeSettle(env, ctx, ledger, &computeledger.ComputeSettleRequest{NetworkId: networkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee,
		Outcome: &computeledger.ComputeOutcome{Units: computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20}, AmountNanoUsd: nanoUsd, CostNanoUsd: nanoUsd / 2,
			EndTime: hold.StartTime, SettleTime: hold.StartTime}, Budgets: budgets})
	if err == nil && settled.State != computeledger.ComputeSettleSettled {
		err = fmt.Errorf("the call wasn't charged: %s", settled.State)
	}
	return err
}

// What the App Store gives an app of a transaction: its id and the signed words.
func (self *aloneMoney) transaction(id string) (string, error) {
	transaction := self.stores.AppStore.Transaction(id)
	if transaction == nil {
		return "", errors.New("the App Store has no such transaction")
	}
	signed, err := self.stores.AppStore.SignedTransaction(id)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(map[string]string{"id": id, "product_id": transaction.ProductId, "account": transaction.AppAccountToken, "signed": signed})
	return string(encoded), err
}
