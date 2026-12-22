//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A private checkout uses the stock hosted payment route and its signed
// webhook settlement. Only the provider and its endpoint transport are fakes.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The day's credit stays on the same network and in a single captured lot.
type userDay1CreditDigest struct {
	LotId            string `json:"lot_id"`
	PurchasedNanoUsd int64  `json:"purchased_nano_usd"`
	AvailableNanoUsd int64  `json:"available_nano_usd"`
}

// Set before creating the world, so the existing Stripe adapter reaches only
// the private fake and the other clients keep their own in-world transports.
func startUserDay1CreditFixture(t *testing.T) (*computeLedgerStripeFixture, func()) {
	t.Helper()
	// The SDK's stock allowlist validates the receipt. The fixture only parses
	// the session ID and completes it inside the loopback processor.
	checkout := url.URL{Scheme: "https", Host: "checkout.stripe.com", Path: "/c/pay/"}
	settings := computetest.DefaultFakeStoresSettings()
	settings.Stripe.CheckoutUrlBase = checkout.String()
	markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(markets.Close)
	fake, err := url.Parse(markets.Stripe.Url())
	if err != nil || fake.Scheme != "http" {
		t.Fatalf("the synthetic processor supplied no private HTTP origin: %v", err)
	}
	addr, err := netip.ParseAddrPort(fake.Host)
	if err != nil || !addr.Addr().IsLoopback() {
		t.Fatalf("the synthetic processor is outside loopback: %v", err)
	}
	api, err := url.Parse(controller.DefaultComputeStripeSettings().ApiUrl)
	if err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	local := &http.Transport{DisableKeepAlives: true}
	route := &computeLedgerStripeRoute{api: api, fake: fake, local: local}
	bridge := &userDay1CreditTransport{previous: previous, stripe: route, checkoutHost: checkout.Hostname()}
	transport := &http.Transport{}
	transport.RegisterProtocol("https", bridge)
	transport.RegisterProtocol("http", bridge)
	http.DefaultTransport = transport
	fixture := &computeLedgerStripeFixture{
		markets: markets, stripe: markets.Stripe, route: route,
		checkoutUrlBase: settings.Stripe.CheckoutUrlBase, checkoutHost: checkout.Host,
	}
	return fixture, func() {
		http.DefaultTransport = previous
		transport.CloseIdleConnections()
		local.CloseIdleConnections()
		if bridge.checkoutAttempts.Load() != 0 {
			t.Error("the private purchase attempted to open the checkout URL")
		}
	}
}

// Preserves the ordinary local calls and redirects only the known processor
// API. The loopback-only namespace is required before this transport is used.
type userDay1CreditTransport struct {
	previous         http.RoundTripper
	stripe           *computeLedgerStripeRoute
	checkoutHost     string
	checkoutAttempts atomic.Int64
}

func (self *userDay1CreditTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	host := request.URL.Hostname()
	if host == self.checkoutHost {
		self.checkoutAttempts.Add(1)
	} else {
		if request.URL.Scheme == self.stripe.api.Scheme && request.URL.Host == self.stripe.api.Host {
			return self.stripe.RoundTrip(request)
		}
		address, err := netip.ParseAddr(host)
		if err == nil && address.IsLoopback() || strings.HasSuffix(host, ".localhost") || host == "localhost" {
			return self.previous.RoundTrip(request)
		}
	}
	if request.Body != nil {
		request.Body.Close()
	}
	return nil, errors.New("the private release fixture refused transport beyond its local services")
}

// The phone uses its ordinary Checkout client. The desktop independently
// opens the ledger statement after the private processor settles the purchase.
func buyUserDay1Credit(ctx context.Context, t testing.TB, compute *userDay1Compute, networkId server.Id, desktop *sidecart3.T3Device,
	phone *sdk.Sidecar, fixture *computeLedgerStripeFixture) *userDay1CreditDigest {
	t.Helper()
	// the store dates its events by the wall clock, which the ledger's own clock falls behind over the day
	fixture.clock.AdvanceTo(time.Now().UTC().Truncate(time.Millisecond))
	computeledger.RegisterComputeSpendableService("day1-private-"+networkId.String(), computeLedgerStripeBuyer{networkId: sidecar.Id(networkId)})
	phoneBuyer, err := phone.Core().ComputeClient()
	if err != nil {
		t.Fatal(err)
	}
	before, err := phoneBuyer.Balance(ctx)
	if err != nil || before == nil || !before.MayBuy || !before.SalesOpen || before.HeldNanoUsd != 0 || before.AvailableNanoUsd != userGateFunding-userDaySpent {
		t.Fatalf("Dana's phone did not witness an available checkout for this account: %v", err)
	}
	transfer := snapshotUserDay1Transfer(ctx, t, networkId)
	const pack = userPayPackCredits
	const amount = pack * computeLedgerCredit
	const checkoutRoute = "POST /v1/checkout/sessions"
	const captureRoute = "POST /v1/payment_intents/{id}/capture"
	checkouts := fixture.stripe.RequestCount(checkoutRoute)
	captures := fixture.stripe.RequestCount(captureRoute)
	startMonth := time.Now().UTC().Format("2006-01")
	intent, err := fixture.pay(ctx, phoneBuyer, &sidecar.ComputeCheckoutArgs{Credits: pack}, "synthetic-train-purchase")
	if err != nil {
		t.Fatalf("settle the phone's private checkout: %v", err)
	}
	fixture.checkCharge(intent, amount, 0)
	if fixture.stripe.RequestCount(checkoutRoute) != checkouts+1 ||
		fixture.stripe.RequestCount(captureRoute) != captures+1 || len(fixture.stripe.NotBuiltRequests()) != 0 {
		t.Fatal("the synthetic processor did not create one session and capture one purchase across signed event replays")
	}
	var sdkBalance sidecar.ComputeBalance
	userRecoveryWait(ctx, t, "the phone's newly settled credit", func() (bool, error) {
		raw, err := phone.Compute().Balance()
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal([]byte(raw), &sdkBalance); err != nil {
			return false, err
		}
		return sdkBalance.AvailableNanoUsd == before.AvailableNanoUsd+amount && sdkBalance.BalanceNanoUsd == before.BalanceNanoUsd+amount &&
			sdkBalance.HeldNanoUsd == 0 && sdkBalance.Version > before.Version, nil
	})
	reader := fixture.client(desktop)
	months := []string{startMonth}
	if endMonth := time.Now().UTC().Format("2006-01"); endMonth != startMonth {
		months = append(months, endMonth)
	}
	var purchased *sidecar.ComputeLotRow
	var spent, count int64
	for _, month := range months {
		statement, err := reader.Statement(ctx, month)
		if err != nil || statement == nil {
			t.Fatalf("the desktop could not open the workday's statement: %v", err)
		}
		for _, view := range statement.Rows {
			spent, count = spent+view.Row.AmountNanoUsd, count+view.Row.Count
		}
		for _, lot := range statement.Lots {
			if lot.Market != sidecar.ComputeMarketStripe {
				continue
			}
			if purchased != nil || lot.LotId == (sidecar.Id{}) || lot.AmountNanoUsd != amount || lot.RemainingNanoUsd != amount {
				t.Fatal("the desktop did not verify one intact credit lot for the phone's purchase")
			}
			purchased = lot
		}
	}
	if spent != userDaySpent || count != userDayChargeCount {
		t.Fatalf("the desktop's statement holds %d charges of %d nano-USD, want the day's %d of %d", count, spent, userDayChargeCount, int64(userDaySpent))
	}
	if purchased == nil || !reflect.DeepEqual(transfer, snapshotUserDay1Transfer(ctx, t, networkId)) {
		t.Fatal("the one compute purchase did not reconcile independently of the transfer account")
	}
	compute.checkPhoneSpend(ctx, t, phone, userGateFunding-userDaySpent+amount)
	t.Log("the phone's private checkout settled once, and the desktop reconciled its lot and the unchanged transfer balance")
	return &userDay1CreditDigest{LotId: purchased.LotId.String(), PurchasedNanoUsd: amount, AvailableNanoUsd: sdkBalance.AvailableNanoUsd}
}

// Keeps the aggregate byte counts and each balance keyed by its stable identity.
type userDay1Transfer struct {
	startBytes     model.ByteCount
	availableBytes model.ByteCount
	openBytes      model.ByteCount
	strandedBytes  model.ByteCount
	balances       map[server.Id]model.TransferBalance
}

// Reads the actual transfer account independently of the compute lot.
func snapshotUserDay1Transfer(ctx context.Context, t testing.TB, networkId server.Id) userDay1Transfer {
	t.Helper()
	summary := model.GetTransferBalanceSummary(ctx, networkId)
	balances := make(map[server.Id]model.TransferBalance, len(summary.ActiveTransferBalances))
	for _, balance := range summary.ActiveTransferBalances {
		if balance == nil || balance.BalanceId == (server.Id{}) {
			t.Fatal("a transfer balance had no identity")
		}
		if _, present := balances[balance.BalanceId]; present {
			t.Fatal("the transfer account returned the same balance twice")
		}
		balances[balance.BalanceId] = *balance
	}
	return userDay1Transfer{startBytes: summary.StartBalanceByteCount, availableBytes: summary.BalanceByteCount,
		openBytes: summary.OpenTransferByteCount, strandedBytes: summary.StrandedTransferByteCount, balances: balances}
}
