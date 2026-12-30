//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The coins' side of compute credits (INTEGRATION.md, TIER-6). A Monero wallet,
// a Zcash wallet, a Bitcoin node with Coinbase's deposit addresses and USDC's
// webhook stand behind the API's stock clients, and the test runs the coin jobs
// as taskworker does. The person pays from a wallet of their own.
package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/internal/cryptosanctionslist"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tierRailMonero  = "xmr"
	tierRailZcash   = "zec"
	tierRailUsdc    = "usdc_solana"
	tierRailBitcoin = "btc"

	// USDC's own mint on Solana, public and the same for everyone.
	tierRailUsdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

// The coins TIER-6 pays in, their sources private to one child process.
type tierRail struct {
	t        testing.TB
	monero   *computetest.FakeCryptoRail
	zcash    *computetest.FakeZcashRail
	usdc     *computetest.FakeUsdcRail
	bitcoin  *computetest.FakeBitcoinRail
	rates    *computetest.FakeCryptoRates
	restores []func()
}

// Opens the coins' sources and puts their policy, wallets and screening table
// in place. The API reads its coin policy once, so this comes before the world.
func openTierRail(t testing.TB) *tierRail {
	t.Helper()
	clock := sidecar.RealClock{}
	self := &tierRail{
		t:       t,
		monero:  computetest.NewFakeCryptoRail(nil, clock),
		zcash:   computetest.NewFakeZcashRail(nil, clock),
		usdc:    computetest.NewFakeUsdcRail(computetest.DefaultFakeUsdcRailSettings(tierRailUsdcMint), clock),
		bitcoin: computetest.NewFakeBitcoinRail(nil, clock),
		// Kraken's ticker for Bitcoin is XBT, and Coinbase's is BTC.
		rates: computetest.NewFakeCryptoRates(map[string]float64{"XMR": 200, "ZEC": 50, "XBT": 100_000, "BTC": 100_000}, clock),
	}
	assets := map[string]any{
		tierRailMonero:  map[string]any{"enabled": true, "network": "stagenet", "plans": []string{model.SolanaPlanYearly}},
		tierRailZcash:   map[string]any{"enabled": true, "network": "testnet", "plans": []string{model.SolanaPlanYearly}},
		tierRailUsdc:    map[string]any{"enabled": true, "plans": []string{model.SolanaPlanYearly}},
		tierRailBitcoin: map[string]any{"enabled": true, "plans": []string{model.SolanaPlanYearly}, "address_pool_target": 2},
	}
	self.restores = append(self.restores,
		self.monero.Close, self.zcash.Close, self.bitcoin.Close, self.rates.Close,
		server.Config.PushSimpleResource("crypto_pay.yml", self.yaml(map[string]any{
			"crypto_pay": map[string]any{"address_pool_target": 8, "assets": assets},
		})),
		server.Vault.PushSimpleResource("monero.yml", []byte(self.monero.VaultYaml())),
		server.Vault.PushSimpleResource("zcash.yml", []byte(self.zcash.VaultYaml())),
		server.Vault.PushSimpleResource("helius.yml", []byte(self.usdc.VaultYaml())),
		server.Vault.PushSimpleResource("coinbase.yml", self.coinbaseYaml()),
		self.screeningTable(),
	)
	for _, install := range []func() (func(), error){
		func() (func(), error) { return controller.Testing_UseLoopbackCryptoRates(self.rates.Url()) },
		func() (func(), error) { return controller.Testing_UseLoopbackBitcoin(self.bitcoin.Url()) },
	} {
		restore, err := install()
		if err != nil {
			t.Fatal(err)
		}
		self.restores = append(self.restores, restore)
	}
	return self
}

// Puts everything back, and requires that no source was asked for something it
// does not serve.
func (self *tierRail) close() {
	for label, err := range map[string]error{
		"the Monero rail": self.monero.Unscripted(), "the Zcash rail": self.zcash.Unscripted(), "the rates": self.rates.Unscripted(),
	} {
		if err != nil {
			self.t.Errorf("%s: %v", label, err)
		}
	}
	if unserved := self.bitcoin.Unserved(); len(unserved) != 0 {
		self.t.Errorf("the Bitcoin rail was asked for %v", unserved)
	}
	for _, restore := range slices.Backward(self.restores) {
		restore()
	}
}

// The document as YAML.
func (self *tierRail) yaml(document any) []byte {
	encoded, err := yaml.Marshal(document)
	if err != nil {
		self.t.Fatal(err)
	}
	return encoded
}

// A key made for this run, as coinbase.yml carries the account's.
func (self *tierRail) coinbaseYaml() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		self.t.Fatal(err)
	}
	encoded, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		self.t.Fatal(err)
	}
	return self.yaml(map[string]any{"api": map[string]any{
		"host": "api.coinbase.example", "key_name": "organizations/synthetic/apiKeys/synthetic",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encoded})),
	}})
}

// A release's screening table, empty, beside whatever config the process has. A
// Bitcoin payment is credited only once its senders have been looked up.
func (self *tierRail) screeningTable() func() {
	t := self.t
	home, err := os.MkdirTemp("", "tier-rail-")
	if err != nil {
		t.Fatal(err)
	}
	previous, had := os.LookupEnv("WARP_CONFIG_HOME")
	if root := server.ConfigHomeRoot(); root != "" {
		if err := os.CopyFS(home, os.DirFS(root)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("copy the process's config: %v", err)
		}
	}
	table := filepath.Join(home, "all", "crypto", "2026.11.9+1")
	if err := os.MkdirAll(table, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cryptosanctionslist.WriteTable(table, cryptosanctionslist.Manifest{
		Generator: "synthetic fixture",
		Source:    cryptosanctionslist.Source{Url: "https://sanctions.example/list.xml", PublishDate: "2026-11-09", RetrievedAt: time.Unix(1_762_646_400, 0).UTC()},
	}, map[string][]cryptosanctionslist.Entry{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("WARP_CONFIG_HOME", home); err != nil {
		t.Fatal(err)
	}
	return func() {
		if had {
			os.Setenv("WARP_CONFIG_HOME", previous)
		} else {
			os.Unsetenv("WARP_CONFIG_HOME")
		}
		os.RemoveAll(home)
	}
}

// Fills asset's address pool and scans its payments, as taskworker's two jobs
// do for every coin its wallet watches.
func (self *tierRail) scan(ctx context.Context, asset string) error {
	worker := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer worker.Cancel()
	refill, err := controller.RunCryptoAddressRefill(worker, asset)
	if err != nil || !refill.Configured || refill.Error != "" {
		return fmt.Errorf("the %s address job: %+v, %w", asset, refill, err)
	}
	scan, err := controller.RunCryptoPaymentScan(worker, asset)
	if err != nil || !scan.Configured || scan.Error != "" {
		return fmt.Errorf("the %s scan: %+v, %w", asset, scan, err)
	}
	return nil
}

// Has the rail look for payments in each asset.
func (self *tierRail) requireScan(ctx context.Context, assets ...string) {
	self.t.Helper()
	for _, asset := range assets {
		if err := self.scan(ctx, asset); err != nil {
			self.t.Fatal(err)
		}
	}
}

// Checks every credited Bitcoin payment against the chain again, as
// taskworker's hourly reconciliation does.
func (self *tierRail) reconcileBitcoin(ctx context.Context) {
	self.t.Helper()
	worker := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer worker.Cancel()
	if _, err := controller.RunPaymentReconciliationWithOptions(worker, &controller.PaymentReconcileRunOptions{
		Stores: []string{model.SubscriptionMarketBitcoin},
	}); err != nil {
		self.t.Fatalf("reconcile Bitcoin: %v", err)
	}
}

// What ur.io shows for an invoice, and the refusal in its place.
type tierRailInvoice struct {
	IntentId     string `json:"intent_id"`
	StatusToken  string `json:"status_token"`
	Asset        string `json:"asset"`
	ItemId       string `json:"item_id"`
	Plan         string `json:"plan"`
	Quantity     int64  `json:"quantity"`
	Amount       string `json:"amount"`
	AmountAtomic string `json:"amount_atomic"`
	Address      string `json:"address"`
	Memo         string `json:"memo"`
	Error        *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Asks ur.io's payment page for an invoice as network's signed-in owner.
func (self *tierRail) webInvoice(ctx context.Context, world *tierDesk, network *WorldNetwork, args *controller.CreateCryptoPaymentIntentArgs) *tierRailInvoice {
	t := self.t
	t.Helper()
	invoice := &tierRailInvoice{}
	status, body, err := world.t3.Api().Call(ctx, http.MethodPost, "/pay/crypto/intent", tierDeskBearer(network.NetworkId, network.OwnerUserId, network.Name), args)
	if err != nil || status != http.StatusOK || json.Unmarshal(body, invoice) != nil {
		t.Fatalf("ur.io's invoice in %s: HTTP %d %s, %v", args.Asset, status, body, err)
	}
	return invoice
}

// The status ur.io's page polls for an invoice it holds the token of.
func (self *tierRail) webStatus(ctx context.Context, world *tierDesk, invoice *tierRailInvoice) string {
	t := self.t
	t.Helper()
	status, body, err := world.t3.Api().Call(ctx, http.MethodPost, "/pay/crypto/status", "", &controller.CryptoPaymentStatusArgs{
		IntentId: invoice.IntentId, StatusToken: invoice.StatusToken,
	})
	answer := &controller.CryptoPaymentStatusResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, answer) != nil {
		t.Fatalf("ur.io's invoice status: HTTP %d, %v", status, err)
	}
	return answer.Status
}

// Sends exactly amount of asset from the person's own wallet and lets the chain
// reach the depth it is credited at. Answers the transaction.
func (self *tierRail) pay(ctx context.Context, world *tierDesk, asset string, address string, memo string, amount string) string {
	t := self.t
	t.Helper()
	decimals := map[string]int64{tierRailMonero: 12, tierRailZcash: 8, tierRailBitcoin: 8, tierRailUsdc: 6}[asset]
	atomic, ok := new(big.Rat).SetString(amount)
	if ok {
		atomic.Mul(atomic, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(decimals), nil)))
		ok = atomic.IsInt() && atomic.Num().IsUint64()
	}
	if !ok {
		t.Fatalf("the invoice asks for %q %s", amount, asset)
	}
	units := atomic.Num().Uint64()
	var transaction string
	var err error
	switch asset {
	case tierRailMonero:
		if transaction, err = self.monero.Pay(address, units); err == nil {
			self.monero.Mine(1)
		}
	case tierRailZcash:
		if transaction, err = self.zcash.Pay(address, units); err == nil {
			self.zcash.Mine(10)
		}
	case tierRailBitcoin:
		if transaction, err = self.bitcoin.Pay(address, units); err == nil {
			self.bitcoin.Mine(1)
		}
	case tierRailUsdc:
		if transaction, err = self.usdc.Pay(address, memo, int64(units)); err == nil {
			// Helius may tell the API of one transfer twice.
			for range 2 {
				var status int
				if status, err = self.usdc.Deliver(ctx, world.apiClient(), world.apiOrigin()+"/pay/solana", transaction); err == nil && status != http.StatusOK {
					err = fmt.Errorf("HTTP %d", status)
				}
			}
		}
	default:
		err = fmt.Errorf("no wallet of %s", asset)
	}
	if err != nil {
		t.Fatalf("pay %s %s: %v", amount, asset, err)
	}
	return transaction
}

// The refusal's code an SDK answer carries in place of what was asked.
func tierRailRefusal(t testing.TB, label string, word string, err error) string {
	t.Helper()
	var answer struct {
		Refusal struct {
			Code string `json:"code"`
		} `json:"refusal"`
	}
	if err != nil || json.Unmarshal([]byte(word), &answer) != nil || answer.Refusal.Code == "" {
		t.Fatalf("%s answered %q, %v, want a refusal", label, word, err)
	}
	return answer.Refusal.Code
}

// How the command names an invoice's payment.
var tierRailSend = regexp.MustCompile(`Send (\S+) (\S+) on \S+ to (\S+)`)

// The one lot whose market reference is intentId, as an auditor reads the
// ledger, with every row the payment left behind.
func (self *tierRail) audit(ctx context.Context, intentId string) (lotId server.Id, rows string) {
	t := self.t
	t.Helper()
	id, err := server.ParseId(intentId)
	if err != nil {
		t.Fatal(err)
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT lot_id FROM compute_lot WHERE market_ref = $1`, intentId)
		server.Raise(err)
		lots := []server.Id{}
		for result.Next() {
			var lot server.Id
			server.Raise(result.Scan(&lot))
			lots = append(lots, lot)
		}
		result.Close()
		server.Raise(result.Err())
		if len(lots) != 1 {
			t.Fatalf("invoice %s has %d lots, want one", intentId, len(lots))
		}
		lotId = lots[0]
		server.Raise(conn.QueryRow(ctx, `
			SELECT concat_ws(' ',
				(SELECT string_agg(to_jsonb(compute_lot)::text, ' ') FROM compute_lot WHERE market_ref = $1),
				(SELECT string_agg(to_jsonb(crypto_payment_intent)::text, ' ') FROM crypto_payment_intent WHERE intent_id = $2),
				(SELECT string_agg(to_jsonb(crypto_payment_receipt)::text, ' ') FROM crypto_payment_receipt WHERE intent_id = $2))
		`, intentId, id).Scan(&rows))
	})
	return
}

// TIER-6. Sam buys compute credits with coins from his Android phone and on
// ur.io: once a payment however often the chain shows it, only credits, $100 an
// invoice, with no new-account limit but the daily load. A payment that leaves
// the chain takes its credits back.
func TestE2eUserTier6(t *testing.T) {
	var rail *tierRail
	runTierDesk(t, "TIER-6", func(settings *WorldSettings) {
		rail = openTierRail(t)
	}, func(ctx context.Context, world *tierDesk) {
		t := world.t
		defer rail.close()
		began := world.clock.Now()
		ledger := world.settings
		coins := []string{tierRailMonero, tierRailZcash, tierRailBitcoin}
		rail.requireScan(ctx, coins...)

		open := func(name string) *WorldNetwork {
			network := world.addNetwork(ctx, name, 1, world.configureStripeBuyer)
			computeledger.RegisterComputeSpendableService("tier-6-"+name, computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
			return network
		}
		sam, ivo := open("sam"), open("ivo")
		phone := openUserSdkPhone(ctx, t, world.space, sam.NetworkId, sam.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, sam.Owner(), phone.app)
		// not Ivo's: his terminal's purchase is the first that api hears of his network, and it waits for the log
		world.awaitApiProjection(ctx, sam.Owner())
		android := phone.app.Compute()
		laptop := world.openLaptop(ctx, ivo.Owner())
		note := world.closing.tierNote(ctx, t, ivo)
		world.leaveFixturePlan(ctx, sam, ivo)
		// ur reads the plans before it sells credits (owner decision 1184), and their prices come from the catalog in force.
		world.publishCatalog(ctx, 1)

		// Every coin is offered, on the chain its wallet pays on.
		status, body, err := world.t3.Api().Call(ctx, http.MethodGet, "/pay/crypto/assets", tierDeskBearer(sam.NetworkId, sam.OwnerUserId, sam.Name), nil)
		offered := &controller.CryptoPaymentAssetsResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, offered) != nil {
			t.Fatalf("the coins on offer: HTTP %d, %v", status, err)
		}
		for _, asset := range append(coins, tierRailUsdc) {
			if !slices.ContainsFunc(offered.Assets, func(coin *controller.CryptoPaymentAsset) bool { return coin.Asset == asset }) {
				t.Fatalf("%s is not on offer: %s", asset, body)
			}
		}

		balance := func(network *WorldNetwork) *sidecar.ComputeBalance {
			t.Helper()
			balance, err := world.client(network.Owner()).Balance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return balance
		}
		// The balance's year runs from the last credit added, in the ledger and,
		// once the terms are in force, on every balance a person reads.
		requireYear := func(label string, network *WorldNetwork, added time.Time) {
			t.Helper()
			var stored *time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT credit_expire_time FROM compute_account WHERE network_id = $1`, network.NetworkId).Scan(&stored))
			})
			want := ledger.CreditExpireTimeAfter(added)
			if stored == nil || !stored.Equal(want) {
				t.Fatalf("%s: the balance's year ends %v, want %s", label, stored, want)
			}
			shown, inForce := balance(network).CreditExpireTime, ledger.CreditExpireTimeOf(stored)
			if (shown == nil) != (inForce == nil) || shown != nil && !shown.Equal(*inForce) {
				t.Fatalf("%s: the balance shows its year ending %v, want %v", label, shown, inForce)
			}
		}

		// Sam's phone asks for $25 in Monero: five steps of compute credits.
		word, err := android.BuyCredits(25, "crypto:"+tierRailMonero)
		invoice := tierDeskDecode[sidecar.ComputeInvoice](t, "Sam's Monero invoice", word, err)
		if invoice.Quantity != 5 || invoice.Asset != tierRailMonero {
			t.Fatalf("Sam's Monero invoice: %+v", invoice)
		}
		intentId, err := server.ParseId(invoice.IntentId)
		if err != nil {
			t.Fatal(err)
		}
		if intent := model.GetCryptoPaymentIntent(ctx, intentId); intent == nil || intent.Item != controller.CryptoItemComputeCredits || intent.PriceUsdNanoCents != model.UsdToNanoCents(25) {
			t.Fatalf("the invoice sells %+v, want $25 of compute credits", intent)
		}
		paid := rail.pay(ctx, world, tierRailMonero, invoice.Address, invoice.Memo, invoice.Amount)
		if world.qualification.chaos {
			// The wallet daemon is down for a scan. The payment waits on the chain,
			// and the next scan credits it.
			if err := rail.monero.Arm(computetest.FakeCryptoRailFaultDown, "", "", 0); err != nil {
				t.Fatal(err)
			}
			err := rail.scan(ctx, tierRailMonero)
			rail.monero.Disarm()
			if err == nil || rail.monero.Acted(computetest.FakeCryptoRailFaultDown) == 0 {
				t.Fatalf("a scan with the wallet daemon down ended as %v", err)
			}
			if held := balance(sam); held.BalanceNanoUsd != 0 {
				t.Fatalf("an unread payment was credited: %+v", held)
			}
			world.qualification.faults++
		}
		rail.requireScan(ctx, tierRailMonero)
		firstCredit := world.clock.Now()
		requireYear("the first $25", sam, firstCredit)

		// The rail credits the payment a second time: read again at once, then
		// mined again higher after a reorg.
		world.advance(time.Minute)
		rail.requireScan(ctx, tierRailMonero)
		if err := rail.monero.Reorg(paid); err != nil {
			t.Fatal(err)
		}
		rail.monero.Mine(3)
		rail.requireScan(ctx, tierRailMonero)
		lots := world.lots(ctx, sam.Owner(), began)
		if len(lots) != 1 || lots[0].Kind != sidecar.ComputeLotKindPurchase || lots[0].Market != sidecar.ComputeMarketCrypto ||
			lots[0].AmountNanoUsd != 25*computeLedgerCredit || balance(sam).BalanceNanoUsd != 25*computeLedgerCredit {
			t.Fatalf("$25 of Monero credited twice by the rail became %+v and %+v", lots, balance(sam))
		}
		requireYear("the repeat", sam, firstCredit)
		lotId, _ := rail.audit(ctx, invoice.IntentId)
		if sidecar.Id(lotId) != lots[0].LotId {
			t.Fatalf("Sam's lot %s does not name his invoice, whose lot is %s", lots[0].LotId, lotId)
		}

		// $105 is past an invoice's $100 on every surface, and a compute plan
		// renews, which no coin does.
		if word, err := android.BuyCredits(105, "crypto:"+tierRailMonero); err == nil {
			t.Fatalf("Sam's phone made a $105 invoice: %s", word)
		}
		if _, err := laptop.ur(ctx, "compute", "buy", "105", "--crypto="+tierRailMonero); err == nil || !strings.Contains(err.Error(), "$5 to $100") {
			t.Fatalf("ur compute buy 105 with a coin: %v", err)
		}
		for label, refused := range map[string]struct {
			args    *controller.CreateCryptoPaymentIntentArgs
			code    string
			message string
		}{
			"$105 on ur.io": {
				args: &controller.CreateCryptoPaymentIntentArgs{Asset: tierRailMonero, ItemId: controller.CryptoItemComputeCredits, Quantity: 21},
				code: "invalid_request", message: "$5 to $100",
			},
			"Compute Pro in USDC": {
				args: &controller.CreateCryptoPaymentIntentArgs{Asset: tierRailUsdc, Plan: "compute_pro"},
				code: "plan_unavailable", message: "compute credits only",
			},
			"Compute Pro's product in USDC": {
				args: &controller.CreateCryptoPaymentIntentArgs{Asset: tierRailUsdc, ItemId: "compute.pro.monthly"},
				code: "plan_unavailable", message: "compute credits only",
			},
		} {
			invoice := rail.webInvoice(ctx, world, sam, refused.args)
			if invoice.Error == nil || invoice.Error.Code != refused.code || !strings.Contains(invoice.Error.Message, refused.message) || invoice.Address != "" {
				t.Fatalf("%s: %+v %+v, want %s naming %q", label, invoice, invoice.Error, refused.code, refused.message)
			}
		}

		// The wallets Helius names to the API with each payment of USDC.
		wallets := []string{}
		// Buys count steps on ur.io in asset, pays them and requires the page to
		// say so.
		buy := func(network *WorldNetwork, asset string, count int64) *tierRailInvoice {
			t.Helper()
			invoice := rail.webInvoice(ctx, world, network, &controller.CreateCryptoPaymentIntentArgs{
				Asset: asset, ItemId: controller.CryptoItemComputeCredits, Quantity: count,
			})
			if invoice.Error != nil || invoice.ItemId != controller.CryptoItemComputeCredits || invoice.Quantity != count {
				t.Fatalf("%d steps in %s: %+v %+v", count, asset, invoice, invoice.Error)
			}
			transaction := rail.pay(ctx, world, asset, invoice.Address, invoice.Memo, invoice.Amount)
			if asset == tierRailUsdc {
				sender := rail.usdc.Sender(transaction)
				if _, rows := rail.audit(ctx, invoice.IntentId); sender == "" || strings.Contains(rows, sender) {
					t.Fatalf("the USDC payment names the wallet it came from: %s", rows)
				}
				if !slices.Contains(wallets, sender) {
					wallets = append(wallets, sender)
				}
			} else {
				rail.requireScan(ctx, asset)
			}
			if status := rail.webStatus(ctx, world, invoice); status != "paid" {
				t.Fatalf("ur.io shows the paid %s invoice as %q", asset, status)
			}
			return invoice
		}

		// His first day takes $100 more, which a card's new-account limit of $100 a
		// day would not: the same $105 by card is refused.
		buy(sam, tierRailZcash, 20)
		word, err = android.BuyCredits(105, "card")
		if code := tierRailRefusal(t, "$105 by card on the first day", word, err); code != "daily_limit" {
			t.Fatalf("$105 by card on the first day was refused as %q", code)
		}
		if held := balance(sam); held.BalanceNanoUsd != 125*computeLedgerCredit {
			t.Fatalf("Sam's first day: %+v", held)
		}

		// The next day takes $1,500 in fifteen invoices, and not a step more.
		world.nextDay()
		assets := []string{tierRailZcash, tierRailMonero, tierRailUsdc}
		for index := range 15 {
			if index%8 == 0 {
				controller.Testing_PassCryptoIntentMinute()
			}
			buy(sam, assets[index%len(assets)], 20)
		}
		controller.Testing_PassCryptoIntentMinute()
		if held := balance(sam); held.BalanceNanoUsd != 1_625*computeLedgerCredit {
			t.Fatalf("Sam's balance after the day's $1,500: %+v", held)
		}
		requireYear("the day's $1,500", sam, world.clock.Now())
		over := rail.webInvoice(ctx, world, sam, &controller.CreateCryptoPaymentIntentArgs{Asset: tierRailZcash, ItemId: controller.CryptoItemComputeCredits, Quantity: 1})
		if over.Error == nil || over.Error.Code != "daily_limit" || !strings.Contains(over.Error.Message, "$1500") {
			t.Fatalf("a sixteenth invoice: %+v %+v", over, over.Error)
		}
		word, err = android.BuyCredits(5, "crypto:"+tierRailMonero)
		if code := tierRailRefusal(t, "a sixteenth invoice on the phone", word, err); code != "daily_limit" {
			t.Fatalf("a sixteenth invoice on the phone: %s", code)
		}
		lots = world.lots(ctx, sam.Owner(), began)
		if len(lots) != 17 {
			t.Fatalf("Sam's seventeen invoices became %d lots", len(lots))
		}
		for _, lot := range lots {
			if lot.Market != sidecar.ComputeMarketCrypto || lot.Kind != sidecar.ComputeLotKindPurchase || lot.ReversedTime != nil {
				t.Fatalf("Sam's statement lists %+v", lot)
			}
		}

		// A refund of a coin's credits is no coin back: they stay credits.
		_, err = world.client(sam.Owner()).Refund(ctx, lots[0].LotId)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
		if held := balance(sam); held.BalanceNanoUsd != 1_625*computeLedgerCredit || world.stripe.RequestCount("POST /v1/refunds") != 0 {
			t.Fatalf("the refused refund moved money: %+v", held)
		}
		world.nextDay()
		word, err = android.BuyCredits(5, "crypto:"+tierRailMonero)
		if next := tierDeskDecode[sidecar.ComputeInvoice](t, "the next day's invoice", word, err); next.Quantity != 1 {
			t.Fatalf("the next day's invoice: %+v", next)
		}

		// Ivo pays $25 of Bitcoin from his terminal and spends $4 of it. Six
		// blocks on, at the depth it would be final, its block has left the chain.
		text, err := laptop.ur(ctx, "compute", "buy", "25", "--crypto="+tierRailBitcoin)
		send := tierRailSend.FindStringSubmatch(text)
		if err != nil || send == nil || send[2] != tierRailBitcoin {
			t.Fatalf("ur compute buy 25 with Bitcoin printed %q, %v", text, err)
		}
		world.showed("laptop", "ur compute buy", text, "Send "+send[1]+" btc on ", " to "+send[3])
		bitcoinPaid := rail.pay(ctx, world, tierRailBitcoin, send[3], "", send[1])
		rail.requireScan(ctx, tierRailBitcoin)
		ivoLots := world.lots(ctx, ivo.Owner(), began)
		if len(ivoLots) != 1 || ivoLots[0].AmountNanoUsd != 25*computeLedgerCredit || balance(ivo).BalanceNanoUsd != 25*computeLedgerCredit {
			t.Fatalf("Ivo's Bitcoin: %+v, %+v", ivoLots, balance(ivo))
		}
		world.spendCall(ctx, ivo.Owner(), 4*computeLedgerCredit)
		world.book(ctx, sidecar.Id(ivo.NetworkId), 1)
		bitcoinIntentId := tierRailIntentOf(ctx, t, send[3])
		lotId, rows := rail.audit(ctx, bitcoinIntentId)
		if sidecar.Id(lotId) != ivoLots[0].LotId {
			t.Fatalf("Ivo's lot %s does not name his invoice", ivoLots[0].LotId)
		}
		statement, err := json.Marshal(ivoLots)
		if err != nil {
			t.Fatal(err)
		}
		sender := rail.bitcoin.Sender(bitcoinPaid)
		if sender == "" || strings.Contains(rows, sender) || strings.Contains(string(statement), sender) {
			t.Fatalf("Ivo's payment names the address it came from: %s", rows)
		}
		rail.bitcoin.Mine(5)
		rail.requireScan(ctx, tierRailBitcoin)
		if err := rail.bitcoin.Orphan(bitcoinPaid); err != nil {
			t.Fatal(err)
		}
		// The hourly reconciliation takes a payment for gone once the chain that
		// lost it is the final depth past its block.
		rail.bitcoin.Mine(1)
		rail.requireScan(ctx, tierRailBitcoin)
		for range 2 {
			rail.reconcileBitcoin(ctx)
		}
		ivoLots = world.lots(ctx, ivo.Owner(), began)
		if len(ivoLots) != 1 || ivoLots[0].ReversedTime == nil {
			t.Fatalf("the orphaned payment's credits stand: %+v", ivoLots)
		}
		if held := balance(ivo); held.BalanceNanoUsd != -4*computeLedgerCredit {
			t.Fatalf("Ivo owes %+v, want the $4 he spent", held)
		}
		if held := balance(sam); held.BalanceNanoUsd != 1_625*computeLedgerCredit {
			t.Fatalf("Ivo's orphan moved Sam's balance: %+v", held)
		}
		world.requireWalletsUnkept(wallets, 0, sender)
		world.closing.expect(tierDeskPhoneBuyer(sam, phone), tierSoloNetwork(ivo, note))
	})
}

// The invoice that asked for a payment to address.
func tierRailIntentOf(ctx context.Context, t testing.TB, address string) string {
	t.Helper()
	var intentId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT intent_id FROM crypto_payment_intent WHERE address = $1`, address).Scan(&intentId))
	})
	return intentId.String()
}
