package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
)

// Synthetic destinations: no production address appears in these tests.
const (
	payinTestDestination   = "demand-usdc-wallet-example"
	payinTestZecDeposit    = "zec-deposit-example"
	payinTestAsbMonero     = "asb-monero-example"
	payinTestAsbBtcDeposit = "asb-btc-deposit-example"
	payinTestUsdcReceiver  = "usdc-receiver-example"
)

// A Monday: the shadow week is the week it starts, and live begins a week on.
var payinTestStart = time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)

func payinTestYaml(mode string, approved string, extra string) string {
	return fmt.Sprintf(`payins:
  mode: %s
  approved_config_sha256: "%s"
  start: %s
  coins:
    btc: {enabled: true}
    usdc: {enabled: true}
    zec:
      enabled: true
      coinbase_deposit_address: %s
      wallet: {rpc_url: "http://zecd.example:8232", user: "u", password: "p"}
    xmr:
      enabled: true
      wallet: {rpc_url: "http://monero.example:18082", user: "u", password: "p"}
%s`, mode, approved, payinTestStart.Format(time.RFC3339), payinTestZecDeposit, extra)
}

const payinTestAsbYaml = `      venue:
        asb:
          monero_address: ` + payinTestAsbMonero + `
          coinbase_btc_deposit_address: ` + payinTestAsbBtcDeposit + `
`

const payinTestDemandYaml = "usdc_wallet:\n  address: " + payinTestDestination + "\n"

const payinTestCoinbaseYaml = "api:\n  host: coinbase.example\n  key_name: organizations/example/apiKeys/example\n  private_key: example-not-a-key\n"

type payinTestReceipt struct {
	asset        string
	atomic       int64
	usdNanoCents int64
	firstSeen    time.Time
}

type payinTestEvent struct {
	mode string
	kind string
	data map[string]any
}

type fakePayinStore struct {
	stateLock sync.Mutex
	states    map[string][]byte
	versions  map[string]uint64
	saves     int
	events    []*payinTestEvent
	receipts  []*payinTestReceipt
}

func newFakePayinStore() *fakePayinStore {
	return &fakePayinStore{states: map[string][]byte{}, versions: map[string]uint64{}}
}

func (self *fakePayinStore) LoadState(ctx context.Context, mode string) ([]byte, uint64) {
	return self.states[mode], self.versions[mode]
}

func (self *fakePayinStore) SaveState(ctx context.Context, mode string, state []byte, version uint64) (uint64, bool) {
	if self.versions[mode] != version {
		return version + 1, false
	}
	self.states[mode], self.versions[mode] = state, version+1
	self.saves += 1
	return version + 1, true
}

func (self *fakePayinStore) AddEvent(ctx context.Context, mode string, eventTime time.Time, kind string, data map[string]any) {
	self.events = append(self.events, &payinTestEvent{mode: mode, kind: kind, data: data})
}

func (self *fakePayinStore) CreditedTotals(ctx context.Context, assets []string, since time.Time, until time.Time) map[string]*model.PayinCreditedTotal {
	totals := map[string]*model.PayinCreditedTotal{}
	for _, asset := range assets {
		totals[asset] = &model.PayinCreditedTotal{Asset: asset, AmountAtomic: new(big.Int), UsdValueNanoCents: new(big.Int)}
	}
	for _, receipt := range self.receipts {
		total := totals[receipt.asset]
		if total == nil || receipt.firstSeen.Before(since) || (!until.IsZero() && !receipt.firstSeen.Before(until)) {
			continue
		}
		total.AmountAtomic.Add(total.AmountAtomic, big.NewInt(receipt.atomic))
		total.UsdValueNanoCents.Add(total.UsdValueNanoCents, big.NewInt(receipt.usdNanoCents))
		total.Count += 1
	}
	return totals
}

// journaled reports whether the mode's saved state holds the text: a write's
// journal entry is saved before the write leaves.
func (self *fakePayinStore) journaled(mode string, text string) bool {
	return strings.Contains(string(self.states[mode]), text)
}

func (self *fakePayinStore) kinds() []string {
	kinds := []string{}
	for _, event := range self.events {
		kinds = append(kinds, event.kind)
	}
	return kinds
}

type payinTestCreated struct {
	kind          string
	clientOrderId string
	product       string
	size          string
	price         string
	// the live state held the order's client order id when it went out
	journaled bool
}

type payinTestSend struct {
	to     string
	amount string
	idem   string
	// the live state held the send's key when it went out
	journaled bool
}

type fakePayinExchange struct {
	store     *fakePayinStore
	products  map[string]*payinSweepProduct
	books     map[string]*payinSweepBook
	available map[string]string
	deposits  map[string][]*payinSweepDeposit
	owned     map[string]bool
	orders    map[string]*payinSweepOrder
	created   []*payinTestCreated
	edits     []string
	cancels   []string
	sends     []*payinTestSend
	found     map[string]*payinSweepSendResult
	// the next send fails in transport, with its outcome unknown
	sendUnknown bool
	// the network fee charged on top of each send, micro-USDC: a send the
	// available balance cannot carry with it is refused, as the exchange does
	sendFeeMicro int64
	// the sends the exchange refuses
	refuseSends bool
	// how many book reads fail before one answers
	bookFailures int
	// orders the exchange refuses
	refuseOrders bool
	// the next order is taken, but its answer is lost
	orderUnknown bool
	// orders are not listed yet
	hideOrders bool
	// when an order was made, by its id: the list starts at a time
	orderTimes map[string]time.Time
	writes     int
	// what the key may not do, and how often it was asked
	keyMayNot payinSweepKeyPermissions
	keyChecks int
}

func (self *fakePayinExchange) KeyPermissions(ctx context.Context) (*payinSweepKeyPermissions, error) {
	self.keyChecks += 1
	return &payinSweepKeyPermissions{View: !self.keyMayNot.View, Trade: !self.keyMayNot.Trade, Transfer: !self.keyMayNot.Transfer}, nil
}

func newFakePayinExchange(store *fakePayinStore) *fakePayinExchange {
	return &fakePayinExchange{
		store: store,
		products: map[string]*payinSweepProduct{
			"BTC-USDC": {BaseIncrement: "0.00000001", BaseMinSize: "0.00000001", PriceIncrement: "0.01"},
			"ZEC-USDC": {BaseIncrement: "0.0001", BaseMinSize: "0.01", PriceIncrement: "0.01"},
		},
		books: map[string]*payinSweepBook{
			"BTC-USDC": {Bid: "50000", Ask: "50000.10"},
			"ZEC-USDC": {Bid: "40", Ask: "40.02"},
		},
		available: map[string]string{"BTC": "100", "ZEC": "1000", "USDC": "1000000"},
		deposits:  map[string][]*payinSweepDeposit{},
		owned:     map[string]bool{"USDC/" + payinTestUsdcReceiver: true},
		orders:    map[string]*payinSweepOrder{},
		found:     map[string]*payinSweepSendResult{},
	}
}

func (self *fakePayinExchange) Product(ctx context.Context, productId string) (*payinSweepProduct, error) {
	product, ok := self.products[productId]
	if !ok {
		return nil, errors.New("no product")
	}
	return product, nil
}

func (self *fakePayinExchange) Book(ctx context.Context, productId string) (*payinSweepBook, error) {
	if 0 < self.bookFailures {
		self.bookFailures -= 1
		return nil, errors.New("book: transport failed")
	}
	book, ok := self.books[productId]
	if !ok {
		return nil, errors.New("no book")
	}
	return &payinSweepBook{Bid: book.Bid, Ask: book.Ask}, nil
}

func (self *fakePayinExchange) Available(ctx context.Context, currency string) (string, error) {
	return self.available[currency], nil
}

func (self *fakePayinExchange) Deposits(ctx context.Context, currency string, address string) ([]*payinSweepDeposit, error) {
	return self.deposits[currency+"/"+address], nil
}

func (self *fakePayinExchange) OwnsAddress(ctx context.Context, currency string, address string) (bool, error) {
	return self.owned[currency+"/"+address], nil
}

func (self *fakePayinExchange) GetOrder(ctx context.Context, orderId string) (*payinSweepOrder, error) {
	order, ok := self.orders[orderId]
	if !ok {
		return nil, errors.New("no order")
	}
	copied := *order
	return &copied, nil
}

func (self *fakePayinExchange) FindOrder(ctx context.Context, productId string, clientOrderId string, since time.Time) (*payinSweepOrder, error) {
	for _, order := range self.orders {
		if made, ok := self.orderTimes[order.OrderId]; self.hideOrders || ok && made.Before(since) {
			continue
		}
		if order.ClientOrderId == clientOrderId {
			copied := *order
			return &copied, nil
		}
	}
	return nil, nil
}

func (self *fakePayinExchange) create(kind string, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	self.writes += 1
	if self.refuseOrders {
		self.created = append(self.created, &payinTestCreated{kind: kind + " refused", clientOrderId: clientOrderId})
		return "", &errPayinSweepOrderRefused{Reason: "INSUFFICIENT_FUND"}
	}
	for _, order := range self.orders {
		if order.ClientOrderId == clientOrderId {
			return "", errors.New("coinbase create order: the client order id is taken")
		}
	}
	self.created = append(self.created, &payinTestCreated{kind: kind, clientOrderId: clientOrderId, product: productId, size: baseSize, price: limitPrice,
		journaled: self.store.journaled(model.PayinSweepModeLive, clientOrderId)})
	orderId := fmt.Sprintf("order-%d", len(self.created))
	self.orders[orderId] = &payinSweepOrder{OrderId: orderId, ClientOrderId: clientOrderId, Status: "OPEN", FilledSize: "0", FilledValue: "0", TotalFees: "0"}
	if self.orderUnknown {
		self.orderUnknown = false
		return "", errors.New("coinbase create order: transport failed")
	}
	return orderId, nil
}

func (self *fakePayinExchange) CreateLimitGtc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return self.create("maker", clientOrderId, productId, baseSize, limitPrice)
}

func (self *fakePayinExchange) CreateLimitIoc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return self.create("ioc", clientOrderId, productId, baseSize, limitPrice)
}

func (self *fakePayinExchange) EditOrder(ctx context.Context, orderId string, price string, size string) error {
	self.writes += 1
	self.edits = append(self.edits, price)
	return nil
}

func (self *fakePayinExchange) CancelOrder(ctx context.Context, orderId string) error {
	self.writes += 1
	self.cancels = append(self.cancels, orderId)
	return nil
}

func (self *fakePayinExchange) SendUsdc(ctx context.Context, to string, amount string, idem string) (*payinSweepSendResult, error) {
	self.writes += 1
	self.sends = append(self.sends, &payinTestSend{to: to, amount: amount, idem: idem, journaled: self.store.journaled(model.PayinSweepModeLive, idem)})
	micro, err1 := payinSweepMicro(amount)
	availableMicro, err2 := payinSweepMicro(self.available["USDC"])
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	if self.refuseSends || availableMicro < micro+self.sendFeeMicro {
		return nil, &errPayinSweepSendRefused{Reason: "http 400 validation_error"}
	}
	result := &payinSweepSendResult{Id: fmt.Sprintf("send-%d", len(self.sends)), Status: "pending", FeeMicro: self.sendFeeMicro}
	self.found[idem] = result
	if self.sendUnknown {
		self.sendUnknown = false
		return nil, errors.New("coinbase send: transport failed")
	}
	return result, nil
}

func (self *fakePayinExchange) SendStatus(ctx context.Context, sendId string) (*payinSweepSendResult, error) {
	for _, result := range self.found {
		if result.Id == sendId {
			copied := *result
			return &copied, nil
		}
	}
	return nil, errors.New("no send")
}

func (self *fakePayinExchange) FindSend(ctx context.Context, idem string) (*payinSweepSendResult, error) {
	result, ok := self.found[idem]
	if !ok {
		return nil, nil
	}
	copied := *result
	return &copied, nil
}

type fakePayinWallet struct {
	store     *fakePayinStore
	spendable uint64
	sent      []string
	// the next send fails in transport, with its outcome unknown
	unknown bool
	// with unknown: the wallet sent anyway, so its history shows the send
	sentAnyway bool
	// the balance cannot be read
	unreadable bool
	// whether the live state held a sending transfer when each send went out
	journaled []bool
	// the sends the wallet's history shows: "to base8" to the transaction
	history map[string]string
}

func (self *fakePayinWallet) Spendable(ctx context.Context) (uint64, error) {
	if self.unreadable {
		return 0, errors.New("wallet: transport failed")
	}
	return self.spendable, nil
}

func (self *fakePayinWallet) Send(ctx context.Context, to string, base8 uint64) (string, error) {
	self.journaled = append(self.journaled, self.store.journaled(model.PayinSweepModeLive, `"stage":"sending"`))
	self.sent = append(self.sent, fmt.Sprintf("%s %d", to, base8))
	txId := fmt.Sprintf("tx-%d", len(self.sent))
	if self.unknown && !self.sentAnyway {
		return "", errors.New("wallet: transport failed")
	}
	if self.history == nil {
		self.history = map[string]string{}
	}
	self.history[fmt.Sprintf("%s %d", to, base8)] = txId
	self.spendable -= base8
	if self.unknown {
		return "", errors.New("wallet: transport failed after the send")
	}
	return txId, nil
}

func (self *fakePayinWallet) FindSend(ctx context.Context, to string, base8 uint64, since time.Time) (*payinSweepWalletSend, error) {
	if self.unreadable {
		return nil, errors.New("wallet: transport failed")
	}
	if txId, ok := self.history[fmt.Sprintf("%s %d", to, base8)]; ok {
		return &payinSweepWalletSend{TxId: txId}, nil
	}
	return nil, nil
}

type fakePayinRates struct {
	rates map[string]float64
}

func (self *fakePayinRates) UsdPerUnit(ctx context.Context, asset string) (float64, error) {
	rate, ok := self.rates[asset]
	if !ok {
		return 0, errors.New("no rate")
	}
	return rate, nil
}

type payinTestHarness struct {
	t        *testing.T
	cfg      *payinSweepConfig
	settings *payinSweepSettings
	store    *fakePayinStore
	ex       *fakePayinExchange
	zec      *fakePayinWallet
	xmr      *fakePayinWallet
	rates    *fakePayinRates
	random   float64
	// where the USDC pay-ins land
	usdcReceiver string
}

// newPayinTestHarness parses the config as the vault would give it, with the
// pay-ins key when withKey.
func newPayinTestHarness(t *testing.T, payinsYaml string, withKey bool) *payinTestHarness {
	t.Helper()
	var coinbaseRaw []byte
	if withKey {
		coinbaseRaw = []byte(payinTestCoinbaseYaml)
	}
	cfg, err := parsePayinSweepConfig([]byte(payinsYaml), coinbaseRaw, []byte(payinTestDemandYaml))
	if err != nil {
		t.Fatal(err)
	}
	store := newFakePayinStore()
	return &payinTestHarness{
		t: t, cfg: cfg, settings: defaultPayinSweepSettings(), store: store, ex: newFakePayinExchange(store),
		zec: &fakePayinWallet{store: store}, xmr: &fakePayinWallet{store: store},
		rates:        &fakePayinRates{rates: map[string]float64{model.CryptoAssetXmr: 150, model.CryptoAssetBtc: 50000, model.CryptoAssetZec: 40}},
		usdcReceiver: payinTestUsdcReceiver,
	}
}

// approved makes the config live and approves its hash as it stands: set the
// coins first, since the hash covers them.
func (self *payinTestHarness) approved() {
	self.cfg.Mode = model.PayinSweepModeLive
	self.cfg.ApprovedConfigSha256 = self.cfg.approvalHash()
}

func (self *payinTestHarness) run(now time.Time) *PayinSweepResult {
	self.t.Helper()
	result, err := self.runErr(now)
	if err != nil {
		self.t.Fatalf("run at %s: %v", now, err)
	}
	return result
}

func (self *payinTestHarness) runErr(now time.Time) (*PayinSweepResult, error) {
	deps := payinSweepDeps{
		store: self.store, publicExchange: self.ex, zecWallet: self.zec, xmrWallet: self.xmr, rates: self.rates,
		random:       func() float64 { return self.random },
		usdcReceiver: func() string { return self.usdcReceiver },
	}
	if self.cfg.Coinbase != nil {
		deps.exchange = self.ex
	}
	return runPayinSweep(context.Background(), self.cfg, self.settings, deps, now)
}

func (self *payinTestHarness) state(mode string) *payinSweepState {
	self.t.Helper()
	raw := self.store.states[mode]
	if raw == nil {
		self.t.Fatalf("no %s state", mode)
	}
	state, err := decodePayinSweepState(raw, mode)
	if err != nil {
		self.t.Fatal(err)
	}
	return state
}

func (self *payinTestHarness) receipt(asset string, atomic int64, usd float64, firstSeen time.Time) {
	self.store.receipts = append(self.store.receipts, &payinTestReceipt{asset: asset, atomic: atomic, usdNanoCents: model.UsdToNanoCents(usd), firstSeen: firstSeen})
}

// The vault config: a valid one reads, with shadow the default and the demand
// wallet as the destination; each malformed field is refused by name.
func TestPayinSweepConfigRefusals(t *testing.T) {
	cfg, err := parsePayinSweepConfig([]byte(strings.Replace(payinTestYaml("shadow", "", ""), "  mode: shadow\n", "", 1)), nil, []byte(payinTestDemandYaml))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != model.PayinSweepModeShadow || cfg.Destination != payinTestDestination || cfg.Coinbase != nil || cfg.XmrAsb != nil ||
		!cfg.Enabled["btc"] || !cfg.Enabled["zec"] || cfg.ZecDepositAddress != payinTestZecDeposit {
		t.Fatalf("config: %+v", cfg)
	}
	valid := payinTestYaml("shadow", "", "")
	cases := []struct {
		name     string
		payins   string
		coinbase string
		demand   string
		refusal  string
	}{
		{name: "an unknown field", payins: strings.Replace(valid, "  start:", "  surprise: 1\n  start:", 1), demand: payinTestDemandYaml, refusal: "does not parse"},
		{name: "a mode that is neither", payins: payinTestYaml("sometimes", "", ""), demand: payinTestDemandYaml, refusal: "payins.mode"},
		{name: "a start that is not a time", payins: strings.Replace(valid, "  start: "+payinTestStart.Format(time.RFC3339)+"\n", "  start: next monday\n", 1), demand: payinTestDemandYaml, refusal: "payins.start"},
		{name: "an unknown coin", payins: strings.Replace(valid, "    btc: {enabled: true}\n", "    doge: {enabled: true}\n", 1), demand: payinTestDemandYaml, refusal: "payins.coins.doge"},
		{name: "zec with no deposit address", payins: strings.Replace(valid, "      coinbase_deposit_address: "+payinTestZecDeposit+"\n", "", 1), demand: payinTestDemandYaml, refusal: "coinbase_deposit_address"},
		{name: "a wallet without its password", payins: strings.Replace(valid, `wallet: {rpc_url: "http://zecd.example:8232", user: "u", password: "p"}`, `wallet: {rpc_url: "http://zecd.example:8232", user: "u"}`, 1), demand: payinTestDemandYaml, refusal: "payins.coins.zec.wallet"},
		{name: "an asb venue without its BTC deposit address", payins: payinTestYaml("shadow", "", "      venue:\n        asb:\n          monero_address: "+payinTestAsbMonero+"\n"), demand: payinTestDemandYaml, refusal: "venue.asb"},
		{name: "btc with a wallet", payins: strings.Replace(valid, "    btc: {enabled: true}\n", "    btc: {enabled: true, coinbase_deposit_address: x}\n", 1), demand: payinTestDemandYaml, refusal: "takes only enabled"},
		{name: "no demand wallet", payins: valid, demand: "alpha_wallet: {}\n", refusal: "usdc_wallet.address"},
		{name: "an incomplete key", payins: valid, coinbase: "api:\n  host: coinbase.example\n", demand: payinTestDemandYaml, refusal: payinSweepCoinbaseVaultResource},
	}
	for _, c := range cases {
		var coinbaseRaw []byte
		if c.coinbase != "" {
			coinbaseRaw = []byte(c.coinbase)
		}
		_, err := parsePayinSweepConfig([]byte(c.payins), coinbaseRaw, []byte(c.demand))
		if err == nil || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("%s: %v, want a refusal naming %q", c.name, err, c.refusal)
		}
		if err != nil && (strings.Contains(err.Error(), "example") || strings.Contains(err.Error(), `"p"`)) {
			t.Errorf("%s: the refusal repeats a value: %v", c.name, err)
		}
	}
}

// The start is midnight UTC, as every window the sweep reads starts. The
// retention unlink keeps a credited payment's times to the day (a receipt's
// first sighting, a USDC invoice's credit, about a minute after it for an
// invoice whose client showed the refund code), so a pay-in credited on the
// day of a later start would fall before it once unlinked and leave the
// totals the sweep had already taken it into. A start inside a day is refused.
func TestPayinSweepStartIsADaysStart(t *testing.T) {
	valid := payinTestYaml("shadow", "", "")
	line := "  start: " + payinTestStart.Format(time.RFC3339) + "\n"
	withStart := func(start string) string {
		return strings.Replace(valid, line, "  start: "+start+"\n", 1)
	}
	for _, start := range []string{
		payinTestStart.Add(13 * time.Hour).Format(time.RFC3339),
		payinTestStart.Add(time.Second).Format(time.RFC3339),
		"2027-01-04T00:00:00+01:00",
	} {
		_, err := parsePayinSweepConfig([]byte(withStart(start)), nil, []byte(payinTestDemandYaml))
		if err == nil || !strings.Contains(err.Error(), "payins.start") {
			t.Errorf("start %s: %v, want a refusal naming payins.start", start, err)
		}
	}
	// midnight UTC in any zone's notation
	cfg, err := parsePayinSweepConfig([]byte(withStart("2027-01-04T01:00:00+01:00")), nil, []byte(payinTestDemandYaml))
	if err != nil || !cfg.Start.Equal(payinTestStart) {
		t.Fatalf("start %v: %v", cfg, err)
	}
}

// The approval hash covers where money goes, and nothing a wallet's RPC or a
// secret changes.
func TestPayinSweepApprovalHashCoversDestinations(t *testing.T) {
	parse := func(payins string, demand string, coinbase string) string {
		cfg, err := parsePayinSweepConfig([]byte(payins), []byte(coinbase), []byte(demand))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.approvalHash()
	}
	base := parse(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestDemandYaml, payinTestCoinbaseYaml)
	for name, changed := range map[string]string{
		"the destination":     parse(payinTestYaml("shadow", "", payinTestAsbYaml), "usdc_wallet:\n  address: other-example\n", payinTestCoinbaseYaml),
		"the zec deposit":     parse(strings.Replace(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestZecDeposit, "other-zec-example", 1), payinTestDemandYaml, payinTestCoinbaseYaml),
		"the venue's address": parse(strings.Replace(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestAsbMonero, "other-asb-example", 1), payinTestDemandYaml, payinTestCoinbaseYaml),
		"the venue's deposit": parse(strings.Replace(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestAsbBtcDeposit, "other-btc-example", 1), payinTestDemandYaml, payinTestCoinbaseYaml),
		"the coins":           parse(strings.Replace(payinTestYaml("shadow", "", payinTestAsbYaml), "    btc: {enabled: true}\n", "    btc: {enabled: false}\n", 1), payinTestDemandYaml, payinTestCoinbaseYaml),
		"the start":           parse(strings.Replace(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestStart.Format(time.RFC3339), payinTestStart.AddDate(0, 0, 7).Format(time.RFC3339), 1), payinTestDemandYaml, payinTestCoinbaseYaml),
		"the key":             parse(payinTestYaml("shadow", "", payinTestAsbYaml), payinTestDemandYaml, strings.Replace(payinTestCoinbaseYaml, "apiKeys/example", "apiKeys/other", 1)),
	} {
		if changed == base {
			t.Errorf("changing %s keeps the approval hash", name)
		}
	}
	same := parse(strings.ReplaceAll(strings.ReplaceAll(payinTestYaml("shadow", "", payinTestAsbYaml), `password: "p"`, `password: "q"`), "zecd.example", "zecd2.example"), payinTestDemandYaml, strings.Replace(payinTestCoinbaseYaml, "example-not-a-key", "other-not-a-key", 1))
	if same != base {
		t.Error("a wallet's RPC or a secret changed the approval hash")
	}
}

// A live run needs mode live and the approved hash; before the shadow week
// ends, or without the key, it runs in shadow and says why. A refused config
// reads and writes nothing.
func TestPayinSweepLiveRefusedWithoutApprovedHashOrBeforeShadowWeekEnds(t *testing.T) {
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	if shadowEnd != payinTestStart.AddDate(0, 0, 7) {
		t.Fatalf("shadow week ends %s", shadowEnd)
	}
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	if mode, refused, _ := decidePayinSweepMode(h.cfg, shadowEnd.Add(time.Hour)); mode != model.PayinSweepModeShadow || refused != "" {
		t.Fatalf("mode shadow ran %q %q", mode, refused)
	}
	wrong := newPayinTestHarness(t, payinTestYaml("live", strings.Repeat("0", 64), ""), true)
	result := wrong.run(shadowEnd.Add(time.Hour))
	if result.Refused == "" || result.Mode != "" || len(wrong.store.states) != 0 || len(wrong.store.events) != 0 || wrong.ex.writes != 0 {
		t.Fatalf("a live config with another hash: %+v, %d states, %d events", result, len(wrong.store.states), len(wrong.store.events))
	}
	h.approved()
	if mode, _, waiting := decidePayinSweepMode(h.cfg, shadowEnd.Add(-time.Hour)); mode != model.PayinSweepModeShadow || !strings.Contains(waiting, "shadow week") {
		t.Fatalf("live before the shadow week's end: %q %q", mode, waiting)
	}
	noKey := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	hash := noKey.cfg.approvalHash()
	noKeyLive, err := parsePayinSweepConfig([]byte(payinTestYaml("live", hash, "")), nil, []byte(payinTestDemandYaml))
	if err != nil {
		t.Fatal(err)
	}
	if mode, _, waiting := decidePayinSweepMode(noKeyLive, shadowEnd.Add(time.Hour)); mode != model.PayinSweepModeShadow || !strings.Contains(waiting, payinSweepCoinbaseVaultResource) {
		t.Fatalf("live without the key: %q %q", mode, waiting)
	}
	if mode, refused, waiting := decidePayinSweepMode(h.cfg, shadowEnd.Add(time.Hour)); mode != model.PayinSweepModeLive || refused != "" || waiting != "" {
		t.Fatalf("an approved live config after the shadow week: %q %q %q", mode, refused, waiting)
	}
}

// Credited pay-ins since the start are taken in once: a coin at the exchange
// waits for its batch, a wallet coin in its wallet, USDC as USDC. One first
// seen before the start is never taken.
func TestPayinSweepAttributesCreditedReceiptsOnce(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	at := payinTestStart.Add(2 * time.Hour)
	h.receipt(model.CryptoAssetBtc, 30_000_000, 15_000, at)
	h.receipt(model.CryptoAssetBtc, 50_000_000, 25_000, payinTestStart.Add(-time.Hour))
	h.receipt(model.CryptoAssetZec, 2_000_000_000, 800, at)
	h.receipt(model.CryptoAssetXmr, 3_000_000_000_000, 450, at)
	h.receipt(model.CryptoAssetUsdcSolana, 40_000_000, 40, at)
	h.cfg.Enabled = map[string]bool{"btc": true, "zec": true, "xmr": true, "usdc": true}
	h.settings.MinSliceMicro = 1_000_000_000_000 // no batch: this test is about what waits
	h.run(at.Add(time.Hour))
	h.run(at.Add(2 * time.Hour))
	state := h.state(model.PayinSweepModeShadow)
	if state.PendingBase8["btc"] != 30_000_000 || state.WalletBase8["zec"] != 2_000_000_000 || state.WalletBase8["xmr"] != 300_000_000 {
		t.Fatalf("pending %v, wallet %v", state.PendingBase8, state.WalletBase8)
	}
	if state.UsdcPayinMicro+state.UsdcPendingMicro != 40_000_000 {
		t.Fatalf("usdc %d credited, %d pending", state.UsdcPayinMicro, state.UsdcPendingMicro)
	}
	h.receipt(model.CryptoAssetBtc, 10_000_000, 5_000, at.Add(3*time.Hour))
	h.run(at.Add(4 * time.Hour))
	if pending := h.state(model.PayinSweepModeShadow).PendingBase8["btc"]; pending != 40_000_000 {
		t.Fatalf("btc pending %d after a new receipt", pending)
	}
}

// A pay-in refunded after its sale was sold all the same. The coin's next
// pay-ins make up for it before they are sold: otherwise the sweep would sell
// more than its pay-ins, out of what else is in the account.
func TestPayinSweepRefundAfterTheSaleComesOffTheNextPayins(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	h.cfg.Enabled = map[string]bool{"btc": true, "usdc": true}
	h.settings.MinSliceMicro = 10_000_000
	_, week := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetUsdcSolana, 40_000_000, 40, payinTestStart.Add(time.Hour))
	h.run(week)
	h.run(week.Add(time.Minute))
	state := h.state(model.PayinSweepModeShadow)
	if len(state.Slices) != 1 || state.Slices[0].SoldBase8 != 100_000 || state.PendingBase8["btc"] != 0 || state.UsdcPendingMicro != 0 {
		t.Fatalf("the sale: %+v, pending %v, usdc %d", state.Slices, state.PendingBase8, state.UsdcPendingMicro)
	}
	// both are refunded, and less than that comes in
	h.store.receipts = nil
	h.receipt(model.CryptoAssetBtc, 30_000, 15, week.Add(time.Hour))
	h.receipt(model.CryptoAssetUsdcSolana, 10_000_000, 10, week.Add(time.Hour))
	h.run(week.Add(2 * time.Hour))
	state = h.state(model.PayinSweepModeShadow)
	if state.PendingBase8["btc"] != 0 || state.UsdcPendingMicro != 0 || state.summary().ShortfallBase8["btc"] != 70_000 || state.summary().ShortfallBase8["usdc"] != 30_000_000 {
		t.Fatalf("after the refund: pending %v, usdc %d, short %v", state.PendingBase8, state.UsdcPendingMicro, state.ShortfallBase8)
	}
	// the next ones cover the rest, and what is left of them waits
	h.receipt(model.CryptoAssetBtc, 90_000, 45, week.Add(3*time.Hour))
	h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, week.Add(3*time.Hour))
	h.run(week.Add(4 * time.Hour))
	state = h.state(model.PayinSweepModeShadow)
	if state.PendingBase8["btc"] != 20_000 || state.UsdcPendingMicro != 20_000_000 || len(state.ShortfallBase8) != 0 {
		t.Fatalf("covered: pending %v, usdc %d, short %v", state.PendingBase8, state.UsdcPendingMicro, state.ShortfallBase8)
	}
}

// A refund before the sale comes off what waits, and leaves no shortfall.
func TestPayinSweepRefundBeforeTheSaleComesOffWhatWaits(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	h.cfg.Enabled = map[string]bool{"btc": true}
	// this week's batch is over: what comes in now waits for the next one
	h.run(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetBtc, 60_000, 30, payinTestStart.Add(2*time.Hour))
	h.run(payinTestStart.Add(3 * time.Hour))
	h.store.receipts = h.store.receipts[:1]
	h.run(payinTestStart.Add(4 * time.Hour))
	if state := h.state(model.PayinSweepModeShadow); state.PendingBase8["btc"] != 100_000 || len(state.ShortfallBase8) != 0 {
		t.Fatalf("pending %v, short %v", state.PendingBase8, state.ShortfallBase8)
	}
}

// A pay-in refunded while its slice is for sale leaves a shortfall. If the slice
// doesn't sell, its units make up for it: sold in the next week, they would be
// more than the pay-ins that are left.
func TestPayinSweepUnsoldUnitsMakeUpForARefund(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 60_000, 30, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetBtc, 40_000, 20, payinTestStart.Add(2*time.Hour))
	h.ex.refuseOrders = true
	h.run(start)
	h.store.receipts = h.store.receipts[:1]
	h.run(start.Add(time.Minute))
	if state := h.state(model.PayinSweepModeLive); state.ShortfallBase8["btc"] != 40_000 || state.PendingBase8["btc"] != 0 {
		t.Fatalf("while it is for sale: short %v, pending %v", state.ShortfallBase8, state.PendingBase8)
	}
	for i := 2; i < h.settings.MaxRefusals; i += 1 {
		h.run(start.Add(time.Duration(i) * time.Minute))
	}
	if state := h.state(model.PayinSweepModeLive); state.Slices[0].Stage != payinSweepSliceSold || state.PendingBase8["btc"] != 60_000 || len(state.ShortfallBase8) != 0 {
		t.Fatalf("unsold: slice %+v, short %v, pending %v", state.Slices[0], state.ShortfallBase8, state.PendingBase8)
	}
}

// A week's batch is in even slices of about MaxSliceMicro, each due at a point
// of its share drawn from the random source; together they take what waits.
func TestPayinSweepWeeklyBatchSlicesSpreadWithJitter(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.random = 0.5
	// 0.2 BTC at the 50,000 bid is $10,000: five slices of $2,000
	h.receipt(model.CryptoAssetBtc, 20_000_000, 10_000, payinTestStart.Add(time.Hour))
	now := payinTestStart.Add(2 * time.Hour)
	h.run(now)
	state := h.state(model.PayinSweepModeShadow)
	if len(state.Slices) != 5 {
		t.Fatalf("%d slices", len(state.Slices))
	}
	share := h.settings.SpreadPeriod / 5
	total := uint64(0)
	for i, slice := range state.Slices {
		want := now.Add(share*time.Duration(i) + time.Duration(0.5*h.settings.SliceJitterFraction*float64(share)))
		if !slice.DueAt.Equal(want) {
			t.Errorf("slice %d due %s, want %s", i, slice.DueAt, want)
		}
		total += slice.SizeBase8
	}
	if total != 20_000_000 || state.PendingBase8["btc"] != 0 {
		t.Fatalf("slices take %d, %d left", total, state.PendingBase8["btc"])
	}
}

// Shadow never writes: no order, edit, cancel or send leaves, and no wallet
// sends, while every leg runs: slices fill at the bid, the wallet coins are
// taken as arrived, and the week's USDC is recorded as sent.
func TestPayinSweepShadowNeverWrites(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", payinTestAsbYaml), true)
	at := payinTestStart.Add(time.Hour)
	h.receipt(model.CryptoAssetBtc, 20_000_000, 10_000, at)
	h.receipt(model.CryptoAssetZec, 5_000_000_000, 2_000, at)
	h.receipt(model.CryptoAssetXmr, 4_000_000_000_000, 600, at)
	h.receipt(model.CryptoAssetUsdcSolana, 30_000_000, 30, at)
	// the zec wallet cannot be read: shadow simulates without its balance
	h.zec.unreadable, h.xmr.spendable = true, 400_000_000
	for hour := 2; hour <= 24*14; hour += 3 {
		h.run(payinTestStart.Add(time.Duration(hour) * time.Hour))
	}
	if h.ex.writes != 0 || len(h.zec.sent) != 0 || len(h.xmr.sent) != 0 {
		t.Fatalf("shadow wrote: %d exchange writes, zec %v, xmr %v", h.ex.writes, h.zec.sent, h.xmr.sent)
	}
	state := h.state(model.PayinSweepModeShadow)
	if state.ProceedsMicro <= 0 || state.SentMicro <= 0 || state.WalletBase8["zec"] != 0 || state.WalletBase8["xmr"] != 0 {
		t.Fatalf("shadow proceeds %d, sent %d, wallets %v", state.ProceedsMicro, state.SentMicro, state.WalletBase8)
	}
	for _, event := range h.store.events {
		if event.data["shadow"] != true || event.mode != model.PayinSweepModeShadow {
			t.Fatalf("a %s event is not marked shadow", event.kind)
		}
	}
	if _, ok := h.store.states[model.PayinSweepModeLive]; ok {
		t.Fatal("shadow wrote the live state")
	}
}

// Live, a due slice is journaled, then posted one tick inside the ask; the
// order is repriced as the ask moves, cancelled at the maker timeout, and an
// IOC at the bid less the tolerance takes the rest. The slice's net USDC is
// credited and what no order sold waits again.
func TestPayinSweepLiveMakerThenIoc(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	// $50 of shadow-week pay-ins: a $100 cap
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.settings.MinSliceMicro = 10_000_000
	now := shadowEnd.Add(time.Minute)
	h.run(now)
	state := h.state(model.PayinSweepModeLive)
	if len(state.Slices) != 1 || state.Slices[0].SizeBase8 != 100_000 {
		t.Fatalf("live slices %+v", state.Slices)
	}
	h.run(state.Slices[0].DueAt)
	if len(h.ex.created) != 1 {
		t.Fatalf("%d orders", len(h.ex.created))
	}
	maker := h.ex.created[0]
	if maker.kind != "maker" || maker.product != "BTC-USDC" || maker.size != "0.001" || maker.price != "50000.09" || !maker.journaled {
		t.Fatalf("maker %+v", maker)
	}
	again := h.state(model.PayinSweepModeLive)
	if again.Slices[0].Orders[0].ClientOrderId != maker.clientOrderId || maker.clientOrderId != h.harnessJob().clientId(again.Slices[0], "maker", 1) {
		t.Fatal("the maker's client order id is not the journaled one")
	}
	// the ask drops under ours: repriced after the reprice interval
	h.ex.books["BTC-USDC"].Ask = "50000.05"
	h.ex.books["BTC-USDC"].Bid = "49999.90"
	due := again.Slices[0].DueAt
	h.run(due.Add(h.settings.RepriceInterval))
	if len(h.ex.edits) != 1 || h.ex.edits[0] != "50000.04" {
		t.Fatalf("reprices %v", h.ex.edits)
	}
	// half fills, then the maker timeout cancels it
	order := h.ex.orders["order-1"]
	order.FilledSize, order.FilledValue, order.TotalFees = "0.0005", "25.00", "0.05"
	h.run(due.Add(h.settings.MakerTimeout))
	if len(h.ex.cancels) != 1 {
		t.Fatalf("cancels %v", h.ex.cancels)
	}
	order.Status = "CANCELLED"
	h.run(due.Add(h.settings.MakerTimeout + time.Minute))
	if len(h.ex.created) != 2 {
		t.Fatalf("%d orders after the timeout", len(h.ex.created))
	}
	ioc := h.ex.created[1]
	// 49,999.90 less 0.3% is 49,849.9003, floored to the cent
	if ioc.kind != "ioc" || ioc.size != "0.0005" || ioc.price != "49849.9" || !ioc.journaled {
		t.Fatalf("ioc %+v", ioc)
	}
	iocOrder := h.ex.orders["order-2"]
	iocOrder.Status, iocOrder.FilledSize, iocOrder.FilledValue, iocOrder.TotalFees = "FILLED", "0.0005", "24.95", "0.15"
	h.run(due.Add(h.settings.MakerTimeout + 2*time.Minute))
	final := h.state(model.PayinSweepModeLive)
	if final.Slices[0].Stage != payinSweepSliceSold || final.ProceedsMicro != 49_750_000 || final.PendingBase8["btc"] != 0 {
		t.Fatalf("slice %+v, proceeds %d, pending %d", final.Slices[0], final.ProceedsMicro, final.PendingBase8["btc"])
	}
}

// A cancel that the exchange accepted and did not carry out is asked for again,
// after a pause and until the order is over. Asked once, the order would rest
// on, and its coin would sell nothing more.
func TestPayinSweepRepeatsACancelThatDidNotHappen(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.run(start)
	asked := start.Add(h.settings.MakerTimeout)
	for _, c := range []struct {
		after   time.Duration
		cancels int
	}{
		{0, 1}, {time.Minute, 1}, {h.settings.CancelRetryInterval, 2}, {h.settings.CancelRetryInterval + time.Minute, 2}, {2 * h.settings.CancelRetryInterval, 3},
	} {
		h.run(asked.Add(c.after))
		if len(h.ex.cancels) != c.cancels || len(h.ex.created) != 1 {
			t.Fatalf("%s after the timeout: cancels %v, %d orders", c.after, h.ex.cancels, len(h.ex.created))
		}
	}
	h.ex.orders["order-1"].Status = "CANCELLED"
	h.run(asked.Add(3 * h.settings.CancelRetryInterval))
	if len(h.ex.cancels) != 3 || len(h.ex.created) != 2 || h.ex.created[1].kind != "ioc" {
		t.Fatalf("after the cancel: cancels %v, %+v", h.ex.cancels, h.ex.created[1:])
	}
}

// The sale follows the market, not a broken book. While the bid is far below
// the rate several sources agree on, or there is no such rate, no order goes
// out, neither the maker nor the IOC after it, and the ledger says so once. A
// market that fell everywhere is sold at pace.
func TestPayinSweepSellsOnlyNearTheRate(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	now := shadowEnd
	step := func() *payinSweepSlice {
		t.Helper()
		now = now.Add(time.Minute)
		h.run(now)
		return h.state(model.PayinSweepModeLive).Slices[0]
	}
	book := func(bid string, ask string) {
		h.ex.books["BTC-USDC"].Bid, h.ex.books["BTC-USDC"].Ask = bid, ask
	}
	waits := func() int {
		return strings.Count(strings.Join(h.store.kinds(), ","), "price_waits")
	}
	// the batch is planned and due at once; the bid is 4% under the rate
	book("48000", "50000.10")
	step()
	if slice := step(); len(h.ex.created) != 0 || slice.Stage != payinSweepSlicePlanned || slice.PriceWait == "" || waits() != 1 {
		t.Fatalf("a thin book: %d orders, %+v, %d waits", len(h.ex.created), slice, waits())
	}
	book("50000", "50000.10")
	delete(h.rates.rates, model.CryptoAssetBtc)
	if step(); len(h.ex.created) != 0 {
		t.Fatalf("%d orders without a rate", len(h.ex.created))
	}
	// near the rate the maker goes out, and does not follow the book down
	h.rates.rates[model.CryptoAssetBtc] = 50000
	if slice := step(); len(h.ex.created) != 1 || slice.PriceWait != "" {
		t.Fatalf("near the rate: %d orders, %+v", len(h.ex.created), slice)
	}
	book("30000", "30000.10")
	if step(); len(h.ex.edits) != 0 {
		t.Fatalf("repriced into a broken book: %v", h.ex.edits)
	}
	// nor does the IOC after its timeout
	now = now.Add(h.settings.MakerTimeout)
	step()
	h.ex.orders["order-1"].Status = "CANCELLED"
	step()
	if slice := step(); len(h.ex.cancels) != 1 || len(h.ex.created) != 1 || slice.IocAttempts != 0 {
		t.Fatalf("an ioc into a broken book: %d orders, %+v", len(h.ex.created), slice)
	}
	// the other sources fell too: this is the price
	h.rates.rates[model.CryptoAssetBtc] = 30000
	if step(); len(h.ex.created) != 2 || h.ex.created[1].kind != "ioc" || h.ex.created[1].price != "29910" {
		t.Fatalf("a fallen market: %+v", h.ex.created[1:])
	}
}

// The status says why a due slice sells nothing, as long as it waits. Before,
// only the ledger did, once.
func TestPayinSweepStatusSaysWhyASliceWaits(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.ex.books["BTC-USDC"].Bid = "48000"
	h.run(start)
	h.run(start.Add(time.Minute))
	state := h.state(model.PayinSweepModeLive)
	if waits := state.summary().PriceWaits; len(state.Slices) != 1 || len(waits) != 1 || waits[state.Slices[0].Id] != "the bid is too far below the rate" {
		t.Fatalf("a thin book: %d slices, waits %v", len(state.Slices), waits)
	}
	h.ex.books["BTC-USDC"].Bid = "50000"
	h.run(start.Add(2 * time.Minute))
	if waits := h.state(model.PayinSweepModeLive).summary().PriceWaits; len(h.ex.created) != 1 || len(waits) != 0 {
		t.Fatalf("near the rate: %d orders, waits %v", len(h.ex.created), waits)
	}
}

// A new key is tried in shadow, with reads alone: one that may not trade or
// send, or that belongs to another account than the pay-ins arrive at, is told
// before a live run needs it. Shadow made no signed request at all, so its week
// proved nothing about the key.
func TestPayinSweepShadowLooksAtTheKey(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true, "usdc": true}
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.ex.keyMayNot.Trade = true
	h.ex.available["BTC"] = "0.0005"
	h.ex.owned = map[string]bool{}
	at := payinTestStart.Add(2 * time.Hour)
	h.run(at)
	check := h.state(model.PayinSweepModeShadow).summary().KeyCheck
	if check == nil || check.Ok || len(check.Problems) != 3 {
		t.Fatalf("the wrong key: %+v", check)
	}
	h.ex.keyMayNot = payinSweepKeyPermissions{}
	h.ex.available["BTC"] = "0.001"
	h.ex.owned["USDC/"+payinTestUsdcReceiver] = true
	h.run(at.Add(time.Minute))
	if h.ex.keyChecks != 1 {
		t.Fatalf("looked %d times within the recheck interval", h.ex.keyChecks)
	}
	at = at.Add(h.settings.KeyRecheckInterval)
	h.run(at)
	h.run(at.Add(h.settings.KeyCheckInterval - time.Minute))
	if check := h.state(model.PayinSweepModeShadow).summary().KeyCheck; h.ex.keyChecks != 2 || check == nil || !check.Ok || h.ex.writes != 0 {
		t.Fatalf("the right key: %d looks, %d writes, %+v", h.ex.keyChecks, h.ex.writes, check)
	}
	// another key is looked at right away; without one there is nothing to say
	h.cfg.Coinbase.KeyName += "-next"
	h.run(at.Add(h.settings.KeyCheckInterval - time.Second))
	if h.ex.keyChecks != 3 {
		t.Fatalf("another key: %d looks", h.ex.keyChecks)
	}
	h.cfg.Coinbase = nil
	h.run(at.Add(h.settings.KeyCheckInterval))
	if check := h.state(model.PayinSweepModeShadow).KeyCheck; check != nil || h.ex.keyChecks != 3 {
		t.Fatalf("without a key: %+v", check)
	}
}

// setPaused writes the owner's stop into the live state, as payins pause does.
func (self *payinTestHarness) setPaused(paused bool) {
	self.t.Helper()
	state := self.state(model.PayinSweepModeLive)
	state.Paused = paused
	self.saveLive(state)
}

// The owner's stop: the order that rests is canceled and what it filled is
// kept, and then nothing is planned, ordered or sent, whatever comes due.
// Pay-ins are still counted. After the resume the rest of the slice sells and
// the week's USDC goes out.
func TestPayinSweepPauseStopsEverything(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true, "usdc": true}
	h.cfg.WeeklyCapMicro = map[string]int64{"btc": 100_000_000, "usdc": 100_000_000}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.run(start)
	if len(h.ex.created) != 1 || len(h.ex.sends) != 0 {
		t.Fatalf("before the pause: %d orders, %d sends", len(h.ex.created), len(h.ex.sends))
	}
	h.setPaused(true)
	if result := h.run(start.Add(time.Minute)); len(h.ex.cancels) != 1 || !result.Active {
		t.Fatalf("the resting order: cancels %v, %+v", h.ex.cancels, result)
	}
	if open := h.state(model.PayinSweepModeLive).summary().OpenOrders; open != 1 {
		t.Fatalf("%d open orders while the cancel is under way", open)
	}
	order := h.ex.orders["order-1"]
	order.Status, order.FilledSize, order.FilledValue, order.TotalFees = "CANCELLED", "0.0006", "30", "0.1"
	h.run(start.Add(2 * time.Minute))
	if open := h.state(model.PayinSweepModeLive).summary().OpenOrders; open != 0 {
		t.Fatalf("%d open orders after the cancel", open)
	}
	writes := h.ex.writes
	next := start.AddDate(0, 0, 7)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, next.Add(-time.Hour))
	h.receipt(model.CryptoAssetUsdcSolana, 40_000_000, 40, next.Add(-time.Hour))
	for hour := 0; hour < 24; hour += 1 {
		if result := h.run(next.Add(time.Duration(hour) * time.Hour)); result.Active {
			t.Fatalf("still active %d hours into a paused week", hour)
		}
	}
	state := h.state(model.PayinSweepModeLive)
	if h.ex.writes != writes || len(state.Slices) != 1 || state.Slices[0].SoldBase8 != 60_000 || state.PendingBase8["btc"] != 100_000 || !state.summary().Paused {
		t.Fatalf("paused: %d writes, %d slices, sold %d, pending %v", h.ex.writes-writes, len(state.Slices), state.Slices[0].SoldBase8, state.PendingBase8)
	}
	h.setPaused(false)
	h.run(next.Add(25 * time.Hour))
	if len(h.ex.created) != 2 || h.ex.created[1].kind != "ioc" || h.ex.created[1].size != "0.0004" || len(h.ex.sends) != 1 || h.ex.sends[0].amount != "40" {
		t.Fatalf("after the resume: %+v, %d sends", h.ex.created[1:], len(h.ex.sends))
	}
}

// A send journaled before the pause, whose request may never have left, is
// looked for but not made; one that is out is followed to its end.
func TestPayinSweepPauseMakesNoSend(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, payinTestStart.Add(time.Hour))
	h.ex.sendUnknown = true
	if _, err := h.runErr(start); err == nil {
		t.Fatal("a send with an unknown outcome did not fail the run")
	}
	idem := h.ex.sends[0].idem
	result := h.ex.found[idem]
	delete(h.ex.found, idem)
	h.setPaused(true)
	h.run(start.Add(time.Minute))
	if open := h.state(model.PayinSweepModeLive).summary().OpenSends; open != 1 {
		t.Fatalf("%d open sends while one's outcome is unknown", open)
	}
	if len(h.ex.sends) != 1 || h.harnessJob().owedMicro() != 0 {
		t.Fatalf("paused: %d sends, owed %d", len(h.ex.sends), h.harnessJob().owedMicro())
	}
	h.ex.found[idem] = result
	result.Status = "completed"
	h.run(start.Add(2 * time.Minute))
	if state := h.state(model.PayinSweepModeLive); len(h.ex.sends) != 1 || state.Sends[0].Stage != payinSweepSendCompleted || state.SentMicro != 50_000_000 || state.summary().OpenSends != 0 {
		t.Fatalf("a send that was out: %+v", state.Sends[0])
	}
}

// harnessJob is a job over the harness's live state, for its derived ids.
func (self *payinTestHarness) harnessJob() *payinSweepJob {
	return &payinSweepJob{state: self.state(model.PayinSweepModeLive)}
}

// Live, a coin's week commits at most twice the shadow week's credited value;
// the rest is held, later weeks never take it in, and it sells uncapped only
// after the owner releases it.
func TestPayinSweepCapHoldsAboveTwiceTheShadowWeek(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	// $100 in the shadow week: the cap is $200
	h.receipt(model.CryptoAssetBtc, 200_000, 100, payinTestStart.Add(time.Hour))
	// $400 more after it: $500 waits
	h.receipt(model.CryptoAssetBtc, 800_000, 400, shadowEnd.Add(time.Minute))
	h.settings.MinSliceMicro = 10_000_000
	h.run(shadowEnd.Add(2 * time.Minute))
	sliced := func(state *payinSweepState) uint64 {
		total := uint64(0)
		for _, slice := range state.Slices {
			total += slice.SizeBase8
		}
		return total
	}
	state := h.state(model.PayinSweepModeLive)
	week := payinSweepWeek(shadowEnd)
	if sliced(state) != 400_000 || state.PendingBase8["btc"] != 0 || state.HeldBase8[week+"/btc"] != 600_000 ||
		state.HeldMicro[week+"/btc"] != 300_000_000 || state.CommittedMicro[week+"/btc"] != 200_000_000 {
		t.Fatalf("sliced %d, pending %d, held %v %v, committed %v", sliced(state), state.PendingBase8["btc"], state.HeldBase8, state.HeldMicro, state.CommittedMicro)
	}
	// the next week takes its own pay-ins up to its cap, never the held
	nextWeek := shadowEnd.AddDate(0, 0, 7)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, nextWeek.Add(-time.Hour))
	h.run(nextWeek.Add(time.Minute))
	next := h.state(model.PayinSweepModeLive)
	if sliced(next) != 500_000 || next.HeldBase8[week+"/btc"] != 600_000 || next.CommittedMicro[payinSweepWeek(nextWeek)+"/btc"] != 50_000_000 {
		t.Fatalf("the next week: sliced %d, held %v, committed %v", sliced(next), next.HeldBase8, next.CommittedMicro)
	}
	// the owner's go: the held $300 sells, uncapped
	release := releasePayinSweepHeld(next, week, "btc", nextWeek.Add(time.Hour))
	if release == nil || release.Base8 != 600_000 || release.Micro != 300_000_000 || releasePayinSweepHeld(next, week, "btc", nextWeek) != nil {
		t.Fatalf("release %+v", release)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.store.SaveState(context.Background(), model.PayinSweepModeLive, encoded, h.store.versions[model.PayinSweepModeLive]); !ok {
		t.Fatal("release save")
	}
	h.run(nextWeek.Add(2 * time.Hour))
	released := h.state(model.PayinSweepModeLive)
	if sliced(released) != 1_100_000 || released.ReleasedBase8["btc"] != 0 || len(released.HeldBase8) != 0 ||
		released.CommittedMicro[payinSweepWeek(nextWeek)+"/btc"] != 50_000_000 {
		t.Fatalf("after the release: sliced %d, released %v, held %v, committed %v", sliced(released), released.ReleasedBase8, released.HeldBase8, released.CommittedMicro)
	}
}

// A coin with no pay-ins in the shadow week has a cap of zero from it, so a
// live week would hold all of the coin until the owner releases it, every
// week. A cap its block names is its cap instead: that much of a live week
// sells and the rest is held. The other coins keep the shadow week's.
func TestPayinSweepNamedCapReplacesTheShadowWeeks(t *testing.T) {
	yaml := strings.Replace(payinTestYaml("shadow", "", ""), "btc: {enabled: true}", "btc: {enabled: true, weekly_cap_usd: 60}", 1)
	h := newPayinTestHarness(t, yaml, true)
	h.cfg.Enabled = map[string]bool{"btc": true, "usdc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 10_000_000, 10, payinTestStart.Add(time.Hour))
	// $100, all of it after the shadow week
	h.receipt(model.CryptoAssetBtc, 200_000, 100, shadowEnd.Add(time.Minute))
	h.run(shadowEnd.Add(2 * time.Minute))
	state := h.state(model.PayinSweepModeLive)
	week := payinSweepWeek(shadowEnd)
	if len(state.Slices) != 1 || state.Slices[0].SizeBase8 != 120_000 || state.HeldBase8[week+"/btc"] != 80_000 || state.CommittedMicro[week+"/btc"] != 60_000_000 {
		t.Fatalf("slices %d, held %v, committed %v", len(state.Slices), state.HeldBase8, state.CommittedMicro)
	}
	job := &payinSweepJob{cfg: h.cfg, settings: h.settings, mode: model.PayinSweepModeLive, deps: payinSweepDeps{store: h.store}}
	job.loadCaps(context.Background(), shadowEnd)
	if job.caps["btc"] != 60_000_000 || job.caps["usdc"] != 20_000_000 {
		t.Fatalf("caps %v", job.caps)
	}
}

// A named cap is part of what the owner approves: another number is another
// config. A config that names none keeps the hash it had. A cap that is no
// sensible number of dollars is refused.
func TestPayinSweepNamedCapIsApproved(t *testing.T) {
	parse := func(block string) (*payinSweepConfig, error) {
		return parsePayinSweepConfig([]byte("payins:\n  start: 2027-01-04T00:00:00Z\n  coins:\n    btc: "+block+"\n"), nil, []byte(payinTestDemandYaml))
	}
	hashes := map[string]bool{}
	for _, block := range []string{"{enabled: true}", "{weekly_cap_usd: 60}", "{weekly_cap_usd: 61}"} {
		cfg, err := parse(block)
		if err != nil {
			t.Fatalf("%s: %v", block, err)
		}
		hashes[cfg.approvalHash()] = true
	}
	if len(hashes) != 3 {
		t.Fatalf("%d hashes for three caps", len(hashes))
	}
	for _, block := range []string{"{weekly_cap_usd: 0}", "{weekly_cap_usd: -5}", "{weekly_cap_usd: 1000001}", "{weekly_cap_usd: 12.5}"} {
		if _, err := parse(block); err == nil {
			t.Fatalf("%s parsed", block)
		}
	}
}

// An unavailable balance cannot postpone the decision to hold receipts
// over the cap. The second week receives nothing new.
func TestPayinSweepCapHoldsBeforeBalanceLimits(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true, "zec": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	week := payinSweepWeek(start)
	next := start.AddDate(0, 0, 7)
	h.receipt(model.CryptoAssetBtc, 200_000, 100, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetBtc, 800_000, 400, start.Add(time.Minute))
	h.receipt(model.CryptoAssetZec, 250_000_000, 100, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetZec, 1_000_000_000, 400, start.Add(time.Minute))
	h.ex.available["BTC"] = "0.004"
	h.zec.spendable = 500_000_000
	check := func(now time.Time) *payinSweepState {
		t.Helper()
		h.run(now)
		state := h.state(model.PayinSweepModeLive)
		for coin, units := range map[string]uint64{"btc": 600_000, "zec": 750_000_000} {
			key := week + "/" + coin
			if state.CommittedMicro[key] != 200_000_000 || state.HeldMicro[key] != 300_000_000 || state.HeldBase8[key] != units ||
				state.CommittedMicro[payinSweepWeek(next)+"/"+coin] != 0 || state.PendingBase8[coin] != 0 || state.WalletBase8[coin] != 0 {
				t.Fatalf("%s at %s, held %v, committed %v, pending %v, wallet %v", coin, now, state.HeldMicro, state.CommittedMicro, state.PendingBase8, state.WalletBase8)
			}
		}
		if len(h.zec.sent) != 1 || len(state.Slices) != 1 || state.Slices[0].SizeBase8 != 400_000 {
			t.Fatalf("unexpected transfers or sales at %s, %v, %v", now, h.zec.sent, state.Slices)
		}
		return state
	}
	check(start.Add(2 * time.Minute))
	h.ex.available["BTC"] = "0.006"
	h.zec.spendable = 750_000_000
	state := check(next.Add(time.Minute))
	for _, coin := range []string{"btc", "zec"} {
		if release := releasePayinSweepHeld(state, week, coin, next.Add(time.Hour)); release == nil || release.Micro != 300_000_000 {
			t.Fatalf("missing %s release, %v", coin, release)
		}
	}
	h.saveLive(state)
	h.run(next.Add(2 * time.Hour))
	state = h.state(model.PayinSweepModeLive)
	if len(state.HeldMicro) != 0 || len(h.zec.sent) != 2 || state.Transfers[1].Base8 != 750_000_000 ||
		len(state.Slices) != 2 || state.Slices[1].SizeBase8 != 600_000 || len(state.CommittedMicro) != 2 {
		t.Fatalf("release did not move only the held units, %+v", state)
	}
}

// At an exchange increment boundary, approved units stay approved and
// only the ordinary units that actually enter the plan consume the cap.
func TestPayinSweepReleaseKeepsItsIncrementRemainder(t *testing.T) {
	for _, pending := range []uint64{0, 100_002} {
		h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
		h.cfg.Enabled = map[string]bool{"btc": true}
		h.approved()
		_, start := payinSweepShadowWeek(payinTestStart)
		h.ex.products["BTC-USDC"].BaseIncrement = "0.001"
		h.receipt(model.CryptoAssetBtc, int64(pending), 100, payinTestStart.Add(time.Hour))
		state := newPayinSweepState(model.PayinSweepModeLive, func() float64 { return 0 })
		state.ReleasedBase8["btc"] = 100_001
		h.saveLive(state)
		h.run(start)
		state = h.state(model.PayinSweepModeLive)
		if pending == 0 {
			if state.ReleasedBase8["btc"] != 1 || state.PendingBase8["btc"] != 0 || len(state.CommittedMicro) != 0 {
				t.Fatal("release dust entered ordinary pending or consumed the cap")
			}
		} else if state.ReleasedBase8["btc"] != 0 || state.PendingBase8["btc"] != 3 ||
			state.CommittedMicro[payinSweepWeek(start)+"/btc"] != 49_999_500 {
			t.Fatalf("mixed increment accounting, released %v, pending %v, committed %v", state.ReleasedBase8, state.PendingBase8, state.CommittedMicro)
		}
	}
}

// Persist operator changes through the same versioned state the next run loads.
func (self *payinTestHarness) saveLive(state *payinSweepState) {
	self.t.Helper()
	encoded, err := json.Marshal(state)
	if err != nil {
		self.t.Fatal(err)
	}
	if _, ok := self.store.SaveState(self.t.Context(), model.PayinSweepModeLive, encoded, self.store.versions[model.PayinSweepModeLive]); !ok {
		self.t.Fatal("live state conflict")
	}
}

// The caps read the rail's own USD values, 1e9 nano cents to the USD
// (model.UsdToNanoCents), as its credit stores them. 0.001 BTC at $50,000,
// valued as the rail values a receipt, is a $50 shadow week: the cap is $100,
// and live, the $50 waiting commits whole with nothing held. Read as 1e11 nano
// cents to the USD, the cap was $1 and $49 of it was held.
func TestPayinSweepCapReadsTheRailsNanoCents(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	value := cryptoAtomicUsdValueNanoCents(100_000, cryptoAssetDecimals(model.CryptoAssetBtc), 50_000)
	if value != model.UsdToNanoCents(50) {
		t.Fatalf("the rail values 0.001 BTC at $50,000 at %d nano cents", value)
	}
	h.store.receipts = append(h.store.receipts, &payinTestReceipt{asset: model.CryptoAssetBtc, atomic: 100_000, usdNanoCents: value, firstSeen: payinTestStart.Add(time.Hour)})
	h.settings.MinSliceMicro = 10_000_000
	now := shadowEnd.Add(time.Minute)

	// the status reads the caps the same way
	job := &payinSweepJob{cfg: h.cfg, settings: h.settings, mode: model.PayinSweepModeLive, deps: payinSweepDeps{store: h.store}}
	job.loadCaps(context.Background(), now)
	if job.caps["btc"] != 100_000_000 {
		t.Fatalf("the cap is %d micro-USD, not $100", job.caps["btc"])
	}

	h.run(now)
	state := h.state(model.PayinSweepModeLive)
	week := payinSweepWeek(now)
	if len(state.HeldBase8) != 0 || state.CommittedMicro[week+"/btc"] != 50_000_000 || len(state.Slices) != 1 || state.Slices[0].SizeBase8 != 100_000 {
		t.Fatalf("held %v, committed %v, slices %+v", state.HeldBase8, state.CommittedMicro, state.Slices)
	}
}

// A read that fails at the week's first run does not skip the week: the next
// run plans the batch.
func TestPayinSweepFailedReadRetriesTheWeek(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.receipt(model.CryptoAssetBtc, 20_000_000, 10_000, payinTestStart.Add(time.Hour))
	h.ex.bookFailures = 1
	if _, err := h.runErr(payinTestStart.Add(2 * time.Hour)); err == nil {
		t.Fatal("a failed book read did not fail the run")
	}
	h.run(payinTestStart.Add(3 * time.Hour))
	if state := h.state(model.PayinSweepModeShadow); len(state.Slices) == 0 || state.PendingBase8["btc"] != 0 {
		t.Fatalf("the week was skipped: %d slices, %d pending", len(state.Slices), state.PendingBase8["btc"])
	}
}

// What is too little to sell waits quietly: one event, not one a run.
func TestPayinSweepSmallRemainderWaitsQuietly(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), false)
	h.cfg.Enabled = map[string]bool{"zec": true}
	// 0.1 ZEC at the 40 bid is $4, under the $25 slice minimum
	h.receipt(model.CryptoAssetZec, 10_000_000, 4, payinTestStart.Add(time.Hour))
	h.zec.spendable = 10_000_000
	for minute := 120; minute < 120+24*60; minute += 5 {
		h.run(payinTestStart.Add(time.Duration(minute) * time.Minute))
	}
	waits := 0
	for _, kind := range h.store.kinds() {
		if kind == "batch_waits" {
			waits += 1
		}
	}
	state := h.state(model.PayinSweepModeShadow)
	if waits != 1 || state.PendingBase8["zec"] != 10_000_000 || len(state.Slices) != 0 {
		t.Fatalf("%d batch_waits events, %d pending, %d slices", waits, state.PendingBase8["zec"], len(state.Slices))
	}
}

// The week's USDC goes in one send keyed by the week: journaled first; an
// unknown outcome is found by its key, never sent again; completed, it counts
// as sent, and the week sends nothing more.
func TestPayinSweepWeeklySendIsIdempotent(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 30_000_000, 30, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetUsdcSolana, 30_000_000, 30, shadowEnd.Add(time.Minute))
	h.ex.sendUnknown = true
	if _, err := h.runErr(shadowEnd.Add(2 * time.Minute)); err == nil {
		t.Fatal("a send with an unknown outcome did not fail the run")
	}
	if len(h.ex.sends) != 1 || h.ex.sends[0].to != payinTestDestination || h.ex.sends[0].amount != "60" || !h.ex.sends[0].journaled {
		t.Fatalf("sends %+v", h.ex.sends)
	}
	idem := h.ex.sends[0].idem
	state := h.state(model.PayinSweepModeLive)
	if len(state.Sends) != 1 || state.Sends[0].Stage != payinSweepSendSending || state.Sends[0].Idem != idem {
		t.Fatalf("journal %+v", state.Sends)
	}
	h.run(shadowEnd.Add(time.Hour))
	if len(h.ex.sends) != 1 {
		t.Fatalf("an unknown send was made again: %+v", h.ex.sends)
	}
	h.ex.found[idem].Status = "completed"
	h.run(shadowEnd.Add(2 * time.Hour))
	h.run(shadowEnd.Add(3 * time.Hour))
	done := h.state(model.PayinSweepModeLive)
	if len(h.ex.sends) != 1 || done.Sends[0].Stage != payinSweepSendCompleted || done.SentMicro != 60_000_000 {
		t.Fatalf("after completion: sends %d, %+v, sent %d", len(h.ex.sends), done.Sends[0], done.SentMicro)
	}
	if idem != payinSweepIdem(done.Instance, payinSweepWeek(shadowEnd)) || len(idem) != 36 || idem[14] != '4' {
		t.Fatalf("idem %q is not the week's v4-form key", idem)
	}
}

// A pending or uncertain send stays reserved. A confirmed cancellation
// releases it once, and the next week includes the unsent proceeds.
func TestPayinSweepWeeklySendRecoversFromCancellation(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	next := start.AddDate(0, 0, 7)
	h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, payinTestStart.Add(time.Hour))
	h.run(start)
	idem := h.ex.sends[0].idem
	result := h.ex.found[idem]
	h.run(start.Add(time.Minute))
	delete(h.ex.found, idem)
	if _, err := h.runErr(start.Add(2 * time.Minute)); err == nil || len(h.ex.sends) != 1 || h.harnessJob().owedMicro() != 0 {
		t.Fatal("unresolved send lost its reservation or was retried")
	}
	h.ex.found[idem] = result
	result.Status = "canceled"
	h.run(start.Add(3 * time.Minute))
	h.run(start.Add(4 * time.Minute))
	state := h.state(model.PayinSweepModeLive)
	if len(h.ex.sends) != 1 || state.Sends[0].Stage != "canceled" || h.harnessJob().owedMicro() != 50_000_000 || state.SentMicro != 0 ||
		strings.Count(strings.Join(h.store.kinds(), ","), "send_canceled") != 1 || state.summary().CanceledSendsMicro[payinSweepWeek(start)] != 50_000_000 {
		t.Fatalf("canceled send was not released once, %+v, events %v", state.Sends[0], h.store.kinds())
	}
	h.receipt(model.CryptoAssetUsdcSolana, 75_000_000, 75, next.Add(-time.Hour))
	h.run(next)
	h.run(next.Add(time.Minute))
	if len(h.ex.sends) != 2 || h.ex.sends[1].amount != "125" || h.ex.sends[1].idem == idem || !h.ex.sends[1].journaled {
		t.Fatalf("next week sent the wrong amount or reused a key, %v", h.ex.sends)
	}
	h.ex.found[h.ex.sends[1].idem].Status = "completed"
	h.run(next.Add(2 * time.Minute))
	h.run(next.Add(3 * time.Minute))
	if len(h.ex.sends) != 2 || h.harnessJob().owedMicro() != 0 || h.state(model.PayinSweepModeLive).SentMicro != 125_000_000 {
		t.Fatal("the successful send counted incorrectly after restart")
	}
}

// A crash between saving the journal and submitting the request leaves
// no transaction to find. Resume under the original key and amount.
func TestPayinSweepResumesJournaledSendBeforeSubmission(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	state := newPayinSweepState(model.PayinSweepModeLive, func() float64 { return 0 })
	state.ProceedsMicro = 80_000_000
	week := payinSweepWeek(start)
	send := &payinSweepSend{Week: week, Idem: payinSweepIdem(state.Instance, week), To: payinTestDestination, Stage: payinSweepSendSending, Micro: 50_000_000}
	state.Sends = append(state.Sends, send)
	h.saveLive(state)
	h.run(start)
	h.run(start.Add(time.Minute))
	if len(h.ex.sends) != 1 || h.ex.sends[0].idem != send.Idem || h.ex.sends[0].amount != "50" || h.harnessJob().owedMicro() != 30_000_000 {
		t.Fatalf("journal recovery changed the send or its reservation, %v", h.ex.sends)
	}
}

// The exchange charges its network fee on top of a send. With nothing in the
// account but the week's own USDC, a send of all of it is refused, so the send
// leaves room for the fee, goes out in whole cents, and books what was charged.
func TestPayinSweepWeeklySendLeavesRoomForItsFee(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 50_123_456, 50.123456, payinTestStart.Add(time.Hour))
	h.ex.available["USDC"] = "50.123456"
	h.ex.sendFeeMicro = 235_500
	h.run(start)
	if len(h.ex.sends) != 1 || h.ex.sends[0].amount != "49.12" {
		t.Fatalf("sends %+v", h.ex.sends)
	}
	h.ex.found[h.ex.sends[0].idem].Status = "completed"
	h.run(start.Add(time.Minute))
	h.run(start.Add(2 * time.Minute))
	state := h.state(model.PayinSweepModeLive)
	if state.Sends[0].Stage != payinSweepSendCompleted || state.SentMicro != 49_120_000 || state.SendFeesMicro != 235_500 ||
		h.harnessJob().owedMicro() != 50_123_456-49_120_000-235_500 {
		t.Fatalf("send %+v, sent %d, fees %d, owed %d", state.Sends[0], state.SentMicro, state.SendFeesMicro, h.harnessJob().owedMicro())
	}
}

// A send the exchange refuses sent nothing. It does not fail the run or hold
// the later weeks up: the next week's send carries its amount, under its own
// key.
func TestPayinSweepRefusedSendWaitsForTheNextWeek(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, payinTestStart.Add(time.Hour))
	h.ex.refuseSends = true
	h.run(start)
	h.run(start.Add(time.Minute))
	state := h.state(model.PayinSweepModeLive)
	if len(h.ex.sends) != 1 || state.Sends[0].Stage != payinSweepSendCanceled || state.Sends[0].Status != payinSweepSendStatusRefused ||
		state.Sends[0].Error == "" || h.harnessJob().owedMicro() != 50_000_000 || state.summary().CanceledSendsMicro[payinSweepWeek(start)] != 50_000_000 {
		t.Fatalf("after the refusal: %d sends, %+v, owed %d", len(h.ex.sends), state.Sends[0], h.harnessJob().owedMicro())
	}
	h.ex.refuseSends = false
	h.run(start.AddDate(0, 0, 7))
	if len(h.ex.sends) != 2 || h.ex.sends[1].amount != "50" || h.ex.sends[1].idem == h.ex.sends[0].idem {
		t.Fatalf("the next week's send: %+v", h.ex.sends[1:])
	}
}

// A refusal after an unknown outcome is no proof that the first request sent
// nothing. The send keeps its key and its reservation until the exchange's list
// has not shown it for SendRefusedAfter, and ends then.
func TestPayinSweepRefusalAfterAnUnknownSendKeepsItsReservation(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, payinTestStart.Add(time.Hour))
	h.ex.sendUnknown = true
	if _, err := h.runErr(start); err == nil {
		t.Fatal("a send with an unknown outcome did not fail the run")
	}
	idem := h.ex.sends[0].idem
	delete(h.ex.found, idem)
	h.ex.refuseSends = true
	if _, err := h.runErr(start.Add(h.settings.SendRefusedAfter - time.Second)); err == nil || h.harnessJob().owedMicro() != 0 {
		t.Fatalf("the reservation went with the refusal: %v, owed %d", err, h.harnessJob().owedMicro())
	}
	h.run(start.Add(h.settings.SendRefusedAfter))
	if state := h.state(model.PayinSweepModeLive); state.Sends[0].Stage != payinSweepSendCanceled || h.harnessJob().owedMicro() != 50_000_000 {
		t.Fatalf("after the wait: %+v, owed %d", state.Sends[0], h.harnessJob().owedMicro())
	}
	for _, send := range h.ex.sends {
		if send.idem != idem {
			t.Fatalf("a second key in the same week: %+v", send)
		}
	}
}

// Every end of a send that did not go out releases its amount once. Only
// canceled did: a failed or expired send was followed forever, and no later
// week sent.
func TestPayinSweepEndedSendReleasesItsReservation(t *testing.T) {
	for _, status := range []string{"canceled", "failed", "expired"} {
		h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
		h.cfg.Enabled = map[string]bool{"usdc": true}
		h.approved()
		_, start := payinSweepShadowWeek(payinTestStart)
		h.receipt(model.CryptoAssetUsdcSolana, 50_000_000, 50, payinTestStart.Add(time.Hour))
		h.run(start)
		h.ex.found[h.ex.sends[0].idem].Status = status
		h.run(start.Add(time.Minute))
		h.run(start.Add(2 * time.Minute))
		if state := h.state(model.PayinSweepModeLive); state.Sends[0].Stage != payinSweepSendCanceled || state.SentMicro != 0 || h.harnessJob().owedMicro() != 50_000_000 {
			t.Fatalf("%s: %+v, sent %d, owed %d", status, state.Sends[0], state.SentMicro, h.harnessJob().owedMicro())
		}
		h.run(start.AddDate(0, 0, 7))
		if len(h.ex.sends) != 2 || h.ex.sends[1].amount != "50" {
			t.Fatalf("%s: the next week sent %+v", status, h.ex.sends[1:])
		}
	}
}

// USDC pay-ins go only from the exchange: landed at the destination they are
// delivered in place, and landed anywhere else the sweep cannot spend from
// they are held and said so; neither sends.
func TestPayinSweepUsdcGoesOnlyFromTheExchange(t *testing.T) {
	for _, c := range []struct {
		name     string
		receiver string
	}{
		{name: "in place", receiver: payinTestDestination},
		{name: "elsewhere", receiver: "self-custody-example"},
	} {
		h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
		h.cfg.Enabled = map[string]bool{"usdc": true}
		h.approved()
		h.usdcReceiver = c.receiver
		_, shadowEnd := payinSweepShadowWeek(payinTestStart)
		h.receipt(model.CryptoAssetUsdcSolana, 30_000_000, 30, payinTestStart.Add(time.Hour))
		h.run(shadowEnd.Add(time.Minute))
		h.run(shadowEnd.Add(time.Hour))
		state := h.state(model.PayinSweepModeLive)
		if len(h.ex.sends) != 0 || state.UsdcPayinMicro != 0 {
			t.Fatalf("%s: sends %+v, credited %d", c.name, h.ex.sends, state.UsdcPayinMicro)
		}
		switch c.name {
		case "in place":
			if state.UsdcInPlaceMicro != 30_000_000 || state.UsdcPendingMicro != 0 || state.Stopped["usdc"] != "" {
				t.Fatalf("in place: %d in place, %d pending, %q", state.UsdcInPlaceMicro, state.UsdcPendingMicro, state.Stopped["usdc"])
			}
		case "elsewhere":
			if state.UsdcPendingMicro != 30_000_000 || state.Stopped["usdc"] == "" || len(h.store.kinds()) == 0 {
				t.Fatalf("elsewhere: %d pending, %q", state.UsdcPendingMicro, state.Stopped["usdc"])
			}
		}
	}
}

// XMR without a venue is held and said so; with one, its week is journaled,
// then sent to the venue, at most its cap at the rail's rate, and the venue's
// matched withdrawal alone becomes what sells as its proceeds.
func TestPayinSweepXmrHeldWithoutVenueAndTransferredWithIt(t *testing.T) {
	held := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	held.cfg.Enabled = map[string]bool{"xmr": true}
	held.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	held.receipt(model.CryptoAssetXmr, 2_000_000_000_000, 300, payinTestStart.Add(time.Hour))
	held.xmr.spendable = 200_000_000
	held.run(shadowEnd.Add(time.Minute))
	if len(held.xmr.sent) != 0 || !strings.Contains(strings.Join(held.store.kinds(), ","), "transfer_held") {
		t.Fatalf("no venue: sent %v, events %v", held.xmr.sent, held.store.kinds())
	}

	h := newPayinTestHarness(t, payinTestYaml("shadow", "", payinTestAsbYaml), true)
	h.cfg.Enabled = map[string]bool{"xmr": true}
	h.approved()
	key := "BTC/" + payinTestAsbBtcDeposit
	txId := strings.Repeat("ab", 32)
	h.ex.deposits[key] = []*payinSweepDeposit{
		{Id: "historical", Amount: "0.0119", Completed: true, NetworkHash: txId, CreatedAt: payinTestStart.Add(-time.Minute)},
	}
	h.run(shadowEnd)
	if state := h.state(model.PayinSweepModeLive); len(state.Slices) != 0 || len(state.CountedDeposits) != 0 {
		t.Fatal("historical deposit entered a sale before any xmr was transferred")
	}
	// The first pass marked today's transfer period with no receipts.
	shadowEnd = shadowEnd.AddDate(0, 0, 1)
	// $300 in the shadow week: a $600 cap; 6 XMR at $150 is $900 waiting
	h.receipt(model.CryptoAssetXmr, 2_000_000_000_000, 300, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetXmr, 4_000_000_000_000, 600, shadowEnd.Add(time.Minute))
	h.xmr.spendable = 600_000_000
	h.run(shadowEnd.Add(2 * time.Minute))
	if len(h.xmr.sent) != 1 || h.xmr.sent[0] != payinTestAsbMonero+" 400000000" || !h.xmr.journaled[0] {
		t.Fatalf("xmr sends %v, journaled %v", h.xmr.sent, h.xmr.journaled)
	}
	state := h.state(model.PayinSweepModeLive)
	week := payinSweepWeek(shadowEnd)
	if state.WalletBase8["xmr"] != 0 || state.HeldBase8[week+"/xmr"] != 200_000_000 || state.CommittedMicro[week+"/xmr"] != 600_000_000 || state.HeldMicro[week+"/xmr"] != 300_000_000 {
		t.Fatalf("wallet %v, committed %v, held %v %v", state.WalletBase8, state.CommittedMicro, state.HeldBase8, state.HeldMicro)
	}
	at := shadowEnd.Add(10 * time.Minute)
	h.ex.deposits[key] = append(h.ex.deposits[key],
		&payinSweepDeposit{Id: "unrelated", Amount: "0.0119", Completed: true, NetworkHash: strings.Repeat("cd", 32), CreatedAt: at},
		&payinSweepDeposit{Id: "before-send", Amount: "0.0119", Completed: true, NetworkHash: txId, CreatedAt: shadowEnd},
		&payinSweepDeposit{Id: "no-date", Amount: "0.0119", Completed: true, NetworkHash: txId},
		&payinSweepDeposit{Id: "wrong-amount", Amount: "1", Completed: true, NetworkHash: txId, CreatedAt: at},
		&payinSweepDeposit{Id: "deposit-2", Amount: "0.0119", Completed: false, NetworkHash: txId, CreatedAt: at},
		&payinSweepDeposit{Id: "deposit-1", Amount: "0.0119", Completed: true, NetworkHash: txId, CreatedAt: at},
		&payinSweepDeposit{Id: "duplicate", Amount: "0.0119", Completed: true, NetworkHash: txId, CreatedAt: at},
	)
	h.run(at)
	state = h.state(model.PayinSweepModeLive)
	if len(state.CountedDeposits) != 0 || len(state.Slices) != 0 {
		t.Fatal("an xmr send alone authorized a btc deposit")
	}
	transferId := state.Transfers[0].Id
	if swap := state.summary().PendingSwaps[transferId]; swap == nil || swap.XmrTxId != state.Transfers[0].TxId {
		t.Fatal("operator status omitted the unsettled swap")
	}
	if err := settlePayinSweepSwap(state, transferId, strings.ToUpper(txId), "0.0119", at); err != nil {
		t.Fatal(err)
	}
	if settlePayinSweepSwap(state, transferId, txId, "0.0119", at) == nil {
		t.Fatal("recorded the same settlement twice")
	}
	h.saveLive(state)
	h.run(shadowEnd.Add(time.Hour))
	h.run(shadowEnd.Add(2 * time.Hour))
	proceeds := h.state(model.PayinSweepModeLive)
	sliced := uint64(0)
	for _, slice := range proceeds.Slices {
		if slice.Coin == "xmr" && slice.Product == "BTC-USDC" {
			sliced += slice.SizeBase8
		}
	}
	if sliced != 1_190_000 || proceeds.PendingBase8["xmr"] != 0 || !proceeds.CountedDeposits["deposit-1"] || len(proceeds.CountedDeposits) != 1 ||
		proceeds.Transfers[0].Stage != payinSweepTransferArrived || proceeds.Transfers[0].SwapDepositId != "deposit-1" {
		t.Fatalf("proceeds sliced %d, pending %d, counted %v", sliced, proceeds.PendingBase8["xmr"], proceeds.CountedDeposits)
	}
}

// A wallet send whose outcome is unknown is never sent again: the next run
// stops the coin's leg for an operator.
func TestPayinSweepUnknownWalletSendStopsTheLeg(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"zec": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetZec, 500_000_000, 200, payinTestStart.Add(time.Hour))
	h.zec.spendable, h.zec.unknown = 500_000_000, true
	if _, err := h.runErr(shadowEnd.Add(time.Minute)); err == nil {
		t.Fatal("an unknown send did not fail the run")
	}
	h.zec.unknown = false
	h.run(shadowEnd.Add(time.Hour))
	// the next week's pay-ins wait too: the coin's transfers stay stopped
	h.receipt(model.CryptoAssetZec, 100_000_000, 40, shadowEnd.AddDate(0, 0, 7).Add(-time.Hour))
	h.zec.spendable = 600_000_000
	h.run(shadowEnd.AddDate(0, 0, 7).Add(time.Hour))
	state := h.state(model.PayinSweepModeLive)
	if len(h.zec.sent) != 1 || state.Stopped["zec"] == "" || state.Transfers[0].Stage != payinSweepTransferUnknown {
		t.Fatalf("zec sends %v, stopped %v, transfers %+v", h.zec.sent, state.Stopped, state.Transfers)
	}
}

// The exchange client: the public book goes unsigned; an order is a signed
// post-only sell with its client order id; a refused order is definite; the
// send carries its key and the network.
func TestPayinCoinbaseClientRequestShapes(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), deterministicPayinReader{})
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
	type seen struct {
		method string
		path   string
		query  string
		auth   bool
		body   map[string]any
	}
	var requests []*seen
	var lock sync.Mutex
	refuse := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		entry := &seen{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, auth: strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")}
		if len(raw) != 0 {
			json.Unmarshal(raw, &entry.body)
		}
		lock.Lock()
		requests = append(requests, entry)
		lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v3/brokerage/market/product_book":
			w.Write([]byte(`{"pricebook":{"bids":[{"price":"10.00"}],"asks":[{"price":"10.02"}]}}`))
		case r.URL.Path == "/api/v3/brokerage/orders" && refuse:
			w.Write([]byte(`{"success":false,"error_response":{"error":"INSUFFICIENT_FUND"}}`))
		case r.URL.Path == "/api/v3/brokerage/orders":
			w.Write([]byte(`{"success":true,"success_response":{"order_id":"o-1"}}`))
		case r.URL.Path == "/v2/accounts/USDC":
			w.Write([]byte(`{"data":{"id":"usdc-account"}}`))
		case r.URL.Path == "/v2/accounts/usdc-account/transactions/t-1":
			w.Write([]byte(`{"data":{"id":"t-1","status":"completed","network":{"hash":"h-9"}}}`))
		case r.URL.Path == "/v2/accounts/usdc-account/transactions":
			w.Write([]byte(`{"data":{"id":"t-1","status":"pending","network":{"hash":""}}}`))
		case r.URL.Path == "/v2/accounts/ZEC":
			w.Write([]byte(`{"data":{"id":"zec-account"}}`))
		case r.URL.Path == "/v2/accounts/zec-account/addresses" && r.URL.Query().Get("starting_after") == "":
			w.Write([]byte(`{"data":[{"id":"a-1","address":"other-example"}],"pagination":{"next_uri":"/v2/accounts/zec-account/addresses?limit=100&starting_after=a-1"}}`))
		case r.URL.Path == "/v2/accounts/zec-account/addresses":
			w.Write([]byte(`{"data":[{"id":"a-2","address":"` + payinTestZecDeposit + `"}],"pagination":{"next_uri":null}}`))
		case r.URL.Path == "/v2/accounts/zec-account/addresses/a-2/transactions":
			w.Write([]byte(`{"data":[{"id":"t-9","type":"send","status":"completed","created_at":"2027-01-11T00:00:00Z","amount":{"amount":"1.5","currency":"ZEC"},"network":{"hash":"h-1"}},` +
				`{"id":"t-10","type":"send","status":"completed","amount":{"amount":"-0.5","currency":"ZEC"},"network":{"hash":"h-2"}}],"pagination":{"next_uri":null}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	previous := payinCoinbaseBaseUrl
	payinCoinbaseBaseUrl = func(host string) string { return server.URL }
	defer func() { payinCoinbaseBaseUrl = previous }()

	client := newPayinCoinbaseClient(&cryptoCoinbaseSettings{Host: "coinbase.example", KeyName: "organizations/example/apiKeys/shapes-example", PrivateKey: pemKey})
	ctx := context.Background()
	if book, err := client.Book(ctx, "ZEC-USDC"); err != nil || book.Bid != "10.00" || book.Ask != "10.02" {
		t.Fatalf("book %+v %v", book, err)
	}
	if orderId, err := client.CreateLimitGtc(ctx, "client-1", "ZEC-USDC", "1.5", "10.01"); err != nil || orderId != "o-1" {
		t.Fatalf("order %q %v", orderId, err)
	}
	refuse = true
	var refused *errPayinSweepOrderRefused
	if _, err := client.CreateLimitIoc(ctx, "client-2", "ZEC-USDC", "1.5", "9.97"); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "INSUFFICIENT_FUND") {
		t.Fatalf("a refused order: %v", err)
	}
	if result, err := client.SendUsdc(ctx, payinTestDestination, "12.5", "00000000-0000-4000-8000-000000000000"); err != nil || result.Id != "t-1" {
		t.Fatalf("send %+v %v", result, err)
	}
	if status, err := client.SendStatus(ctx, "t-1"); err != nil || status.Status != "completed" || status.NetworkHash != "h-9" {
		t.Fatalf("send status %+v %v", status, err)
	}
	// a pinned address found on the list's second page, its deposits only, and
	// its id read once
	for i := 0; i < 2; i += 1 {
		deposits, err := client.Deposits(ctx, "ZEC", payinTestZecDeposit)
		if err != nil || len(deposits) != 1 || deposits[0].Id != "t-9" || deposits[0].Amount != "1.5" || !deposits[0].Completed || deposits[0].NetworkHash != "h-1" ||
			!deposits[0].CreatedAt.Equal(time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("deposits %+v %v", deposits, err)
		}
	}
	addressPages := 0
	for _, request := range requests {
		if request.path == "/v2/accounts/zec-account/addresses" {
			addressPages += 1
		}
	}
	if addressPages != 2 {
		t.Fatalf("the address list was read %d times, not its 2 pages once", addressPages)
	}
	if owns, err := client.OwnsAddress(ctx, "ZEC", "missing-example"); err != nil || owns {
		t.Fatalf("an address the account does not have: %v %v", owns, err)
	}
	if requests[0].auth || requests[0].query != "limit=1&product_id=ZEC-USDC" {
		t.Fatalf("the public book: %+v", requests[0])
	}
	order := requests[1]
	configuration, _ := order.body["order_configuration"].(map[string]any)
	gtc, _ := configuration["limit_limit_gtc"].(map[string]any)
	if !order.auth || order.body["client_order_id"] != "client-1" || order.body["side"] != "SELL" || gtc["post_only"] != true || gtc["base_size"] != "1.5" || gtc["limit_price"] != "10.01" {
		t.Fatalf("the maker order: %+v", order)
	}
	send := requests[4]
	if !send.auth || send.body["type"] != "send" || send.body["to"] != payinTestDestination || send.body["currency"] != "USDC" || send.body["network"] != "solana" ||
		send.body["idem"] != "00000000-0000-4000-8000-000000000000" || send.body["amount"] != "12.5" {
		t.Fatalf("the send: %+v", send)
	}
}

// An answer that refuses a send is a refusal, one that says nothing about it
// leaves its outcome unknown, and a completed send reads its network fee.
func TestPayinCoinbaseClientTellsARefusedSend(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), deterministicPayinReader{})
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v3/brokerage/key_permissions":
			w.Write([]byte(`{"can_view":true,"can_trade":true,"can_transfer":false,"portfolio_uuid":"p-1","portfolio_type":"DEFAULT"}`))
		case r.URL.Path == "/v2/accounts/USDC":
			w.Write([]byte(`{"data":{"id":"usdc-account"}}`))
		case r.Method == http.MethodPost && status != http.StatusOK:
			w.WriteHeader(status)
			w.Write([]byte(`{"errors":[{"id":"validation_error","message":"not enough funds"}]}`))
		default:
			w.Write([]byte(`{"data":{"id":"t-1","status":"completed","network":{"hash":"h-1","transaction_fee":{"amount":"0.2355","currency":"USDC"}}}}`))
		}
	}))
	defer server.Close()
	previous := payinCoinbaseBaseUrl
	payinCoinbaseBaseUrl = func(host string) string { return server.URL }
	defer func() { payinCoinbaseBaseUrl = previous }()
	client := newPayinCoinbaseClient(&cryptoCoinbaseSettings{Host: "coinbase.example", KeyName: "organizations/example/apiKeys/refusal-example",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))})
	if permissions, err := client.KeyPermissions(context.Background()); err != nil || *permissions != (payinSweepKeyPermissions{View: true, Trade: true}) {
		t.Fatalf("the key's permissions: %+v %v", permissions, err)
	}
	send := func() (*payinSweepSendResult, error) {
		return client.SendUsdc(context.Background(), payinTestDestination, "12.5", "00000000-0000-4000-8000-000000000000")
	}
	if result, err := send(); err != nil || result.Status != "completed" || result.FeeMicro != 235_500 {
		t.Fatalf("a completed send: %+v %v", result, err)
	}
	for _, c := range []struct {
		status  int
		refused bool
	}{
		{http.StatusBadRequest, true}, {http.StatusForbidden, true},
		{http.StatusRequestTimeout, false}, {http.StatusConflict, false}, {http.StatusTooManyRequests, false}, {http.StatusBadGateway, false},
	} {
		status = c.status
		var refused *errPayinSweepSendRefused
		if _, err := send(); err == nil || errors.As(err, &refused) != c.refused {
			t.Fatalf("http %d: %v", c.status, err)
		}
	}
}

// An order is refused only when the answer says so. After a timeout, a conflict
// or a rate limit it may have been taken, and a client order id that is taken
// means that it was: neither may be forgotten, or its units are sold again.
func TestPayinCoinbaseClientTellsARefusedOrder(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), deterministicPayinReader{})
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	status, answer := http.StatusOK, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(answer))
	}))
	defer server.Close()
	previous := payinCoinbaseBaseUrl
	payinCoinbaseBaseUrl = func(host string) string { return server.URL }
	defer func() { payinCoinbaseBaseUrl = previous }()
	client := newPayinCoinbaseClient(&cryptoCoinbaseSettings{Host: "coinbase.example", KeyName: "organizations/example/apiKeys/order-example",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))})
	for _, c := range []struct {
		status  int
		answer  string
		refused bool
	}{
		{http.StatusOK, `{"success":false,"error_response":{"error":"INSUFFICIENT_FUND","message":"not enough"}}`, true},
		{http.StatusOK, `{"success":false,"error_response":{"error":"DUPLICATE_CLIENT_ORDER_ID"}}`, false},
		{http.StatusOK, `{"success":false,"error_response":{"error":"UNKNOWN_FAILURE_REASON","new_order_failure_reason":"DUPLICATE_CLIENT_ORDER_ID"}}`, false},
		{http.StatusOK, `{"success":false,"failure_reason":"DUPLICATE_CLIENT_ORDER_ID"}`, false},
		{http.StatusBadRequest, `{"error":"INVALID_ARGUMENT","message":"bad size"}`, true},
		{http.StatusBadRequest, `{"error":"DUPLICATE_CLIENT_ORDER_ID"}`, false},
		// said in the message alone, which no error's text holds
		{http.StatusOK, `{"success":false,"error_response":{"error":"UNKNOWN_FAILURE_REASON","message":"DUPLICATE_CLIENT_ORDER_ID: the id is taken"}}`, false},
		{http.StatusBadRequest, `{"error":"INVALID_ARGUMENT","message":"DUPLICATE_CLIENT_ORDER_ID: the id is taken"}`, false},
		{http.StatusForbidden, `{}`, true},
		{http.StatusRequestTimeout, `{}`, false}, {http.StatusConflict, `{}`, false}, {http.StatusTooEarly, `{}`, false},
		{http.StatusTooManyRequests, `{}`, false}, {http.StatusBadGateway, `{}`, false},
	} {
		status, answer = c.status, c.answer
		var refused *errPayinSweepOrderRefused
		if _, err := client.CreateLimitGtc(context.Background(), "client-1", "BTC-USDC", "0.001", "50000"); err == nil || errors.As(err, &refused) != c.refused {
			t.Fatalf("http %d %s: %v", c.status, c.answer, err)
		}
	}
}

// A maker order whose answer was lost, and that the exchange listed too late,
// is tried again under the same client order id. The exchange says that the id
// is taken: the first order is found, however old, and sells the slice once.
func TestPayinSweepTakenOrderIdFindsTheFirstOrder(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, now := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.ex.orderUnknown, h.ex.hideOrders = true, true
	if _, err := h.runErr(now); err == nil || len(h.ex.orders) != 1 {
		t.Fatalf("the lost answer: %v, %d orders", err, len(h.ex.orders))
	}
	h.ex.orderTimes = map[string]time.Time{"order-1": now}
	h.run(now.Add(h.settings.OrderRecoverAfter + time.Minute))
	state := h.state(model.PayinSweepModeLive)
	if slice := state.Slices[0]; slice.Stage != payinSweepSlicePlanned || len(slice.Orders) != 0 {
		t.Fatalf("an order that is not listed: %+v", slice)
	}
	// the coin sells nothing more until it is found, so the status names it
	if unlisted := state.summary().UnlistedOrders; len(unlisted) != 1 || unlisted[0] != state.Slices[0].Id {
		t.Fatalf("the status names %v", unlisted)
	}
	h.ex.hideOrders = false
	now = now.Add(h.settings.MinSliceGap + time.Minute)
	if _, err := h.runErr(now); err == nil {
		t.Fatal("a taken client order id did not leave the order unknown")
	}
	h.run(now.Add(time.Minute))
	state = h.state(model.PayinSweepModeLive)
	if slice := state.Slices[0]; len(slice.Orders) != 1 || slice.Orders[0].OrderId != "order-1" || slice.Refusals != 0 || len(state.summary().UnlistedOrders) != 0 {
		t.Fatalf("the first order is not followed: %+v", slice)
	}
	order := h.ex.orders["order-1"]
	order.Status, order.FilledSize, order.FilledValue = "FILLED", "0.001", "50"
	h.run(now.Add(2 * time.Minute))
	if state := h.state(model.PayinSweepModeLive); len(h.ex.orders) != 1 || state.Slices[0].Stage != payinSweepSliceSold || state.Slices[0].SoldBase8 != 100_000 {
		t.Fatalf("%d orders, slice %+v", len(h.ex.orders), state.Slices[0])
	}
}

// An order the exchange refuses again and again waits for the next week:
// after MaxRefusals the slice ends unsold and its units wait again.
func TestPayinSweepRefusedOrdersWaitForTheNextWeek(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.settings.MinSliceMicro = 10_000_000
	h.ex.refuseOrders = true
	for i := 0; i < h.settings.MaxRefusals+3; i += 1 {
		h.run(shadowEnd.Add(time.Duration(i+1) * time.Minute))
	}
	state := h.state(model.PayinSweepModeLive)
	if len(h.ex.created) != h.settings.MaxRefusals || state.Slices[0].Stage != payinSweepSliceSold || state.Slices[0].SoldBase8 != 0 || state.PendingBase8["btc"] != 100_000 {
		t.Fatalf("%d orders, slice %+v, pending %d", len(h.ex.created), state.Slices[0], state.PendingBase8["btc"])
	}
}

// A maker order whose answer was lost and that was listed too late still holds
// its units, so the slice's next tries are refused for want of funds. Before the
// slice gives up, the first order is looked for once more: given up, its units
// would wait for another sale although it sells them.
func TestPayinSweepLooksForAnEarlierOrderBeforeGivingUp(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	h.approved()
	_, now := payinSweepShadowWeek(payinTestStart)
	h.receipt(model.CryptoAssetBtc, 100_000, 50, payinTestStart.Add(time.Hour))
	h.ex.orderUnknown, h.ex.hideOrders = true, true
	if _, err := h.runErr(now); err == nil || len(h.ex.orders) != 1 {
		t.Fatalf("the lost answer: %v, %d orders", err, len(h.ex.orders))
	}
	h.run(now.Add(h.settings.OrderRecoverAfter + time.Minute))
	h.ex.hideOrders, h.ex.refuseOrders = false, true
	now = now.Add(h.settings.MinSliceGap + time.Minute)
	for i := 0; i < h.settings.MaxRefusals; i += 1 {
		h.run(now.Add(time.Duration(i) * time.Minute))
	}
	state := h.state(model.PayinSweepModeLive)
	if slice := state.Slices[0]; len(slice.Orders) != 1 || slice.Orders[0].OrderId != "order-1" || state.PendingBase8["btc"] != 0 {
		t.Fatalf("the first order is not followed: %+v, pending %v", slice, state.PendingBase8)
	}
	order := h.ex.orders["order-1"]
	order.Status, order.FilledSize, order.FilledValue = "FILLED", "0.001", "50"
	h.run(now.Add(time.Hour))
	if state = h.state(model.PayinSweepModeLive); len(h.ex.orders) != 1 || state.Slices[0].Stage != payinSweepSliceSold || state.Slices[0].SoldBase8 != 100_000 || state.PendingBase8["btc"] != 0 {
		t.Fatalf("%d orders, slice %+v, pending %v", len(h.ex.orders), state.Slices[0], state.PendingBase8)
	}
}

// The spending monero-wallet-rpc: the unlocked balance in 1e-8 units, and a
// transfer of the week to one address with the fee taken from it; the
// daemon's error is a refusal.
func TestPayinMoneroWalletShapes(t *testing.T) {
	params := payinMoneroTransferParams(payinTestAsbMonero, 150_000_000)
	destinations, _ := params["destinations"].([]map[string]any)
	if len(destinations) != 1 || destinations[0]["address"] != payinTestAsbMonero || fmt.Sprint(destinations[0]["amount"]) != "1500000000000" ||
		fmt.Sprint(params["subtract_fee_from_outputs"]) != "[0]" || params["account_index"] != 0 {
		t.Fatalf("transfer params %v", params)
	}
	daemon := newFakeRelayedDaemon(t, cryptoRpcAuthDigest, 0, map[string]string{
		"get_balance": `{"id":"0","jsonrpc":"2.0","result":{"balance":3000000000000,"unlocked_balance":2500000000000}}`,
		"transfer":    `{"id":"0","jsonrpc":"2.0","result":{"tx_hash":"xmr-tx-1","amount":1500000000000}}`,
	})
	wallet := newPayinMoneroWallet(&payinSweepRpc{RpcUrl: daemon.server.URL, User: fakeRelayedUser, Password: fakeRelayedPassword})
	ctx := context.Background()
	if spendable, err := wallet.Spendable(ctx); err != nil || spendable != 250_000_000 {
		t.Fatalf("spendable %d %v", spendable, err)
	}
	if txHash, err := wallet.Send(ctx, payinTestAsbMonero, 150_000_000); err != nil || txHash != "xmr-tx-1" {
		t.Fatalf("send %q %v", txHash, err)
	}
	refusing := newFakeRelayedDaemon(t, cryptoRpcAuthDigest, 0, map[string]string{
		"transfer": `{"id":"0","jsonrpc":"2.0","error":{"code":-17,"message":"not enough money"}}`,
	})
	var refused *errPayinSweepWalletRefused
	refusingWallet := newPayinMoneroWallet(&payinSweepRpc{RpcUrl: refusing.server.URL, User: fakeRelayedUser, Password: fakeRelayedPassword})
	if _, err := refusingWallet.Send(ctx, payinTestAsbMonero, 150_000_000); !errors.As(err, &refused) {
		t.Fatalf("a daemon error is not a refusal: %v", err)
	}
}

// A deterministic reader for the test key: the key's value is irrelevant to
// what the test checks, and it never leaves the test.
type deterministicPayinReader struct{}

func (deterministicPayinReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i*7 + 3)
	}
	return len(p), nil
}

// A v1 live journal has no evidence tying unsold btc to a venue withdrawal.
// Preserve settled sales, cancel an open maker on the next live pass and
// quarantine its final fill without repricing it or selling the remainder.
func TestPayinSweepLegacySwapInventoryRequiresReview(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", payinTestAsbYaml), true)
	h.cfg.Enabled = map[string]bool{"xmr": true}
	h.approved()
	_, now := payinSweepShadowWeek(payinTestStart)
	state := newPayinSweepState(model.PayinSweepModeLive, func() float64 { return 0 })
	state.Version = 1
	state.CountedDeposits["old"] = true
	state.PendingBase8["xmr"] = 100_000
	state.ArrivedBase8["xmr"] = 100_000
	state.ProceedsMicro = 1_000_000
	state.Slices = []*payinSweepSlice{
		{Id: "sold", Coin: "xmr", Stage: payinSweepSliceSold, GrossMicro: state.ProceedsMicro},
		{Id: "planned", Coin: "xmr", Product: "BTC-USDC", Stage: payinSweepSlicePlanned, SizeBase8: 100_000},
		{Id: "active", Coin: "xmr", Product: "BTC-USDC", Stage: payinSweepSliceSelling, SizeBase8: 100_000,
			Orders: []*payinSweepOrderRecord{{Kind: "maker", OrderId: "open", CreatedAt: now}}},
	}
	h.saveLive(state)
	h.ex.orders["open"] = &payinSweepOrder{OrderId: "open", Status: "OPEN"}
	migrated := h.state(model.PayinSweepModeLive)
	if migrated.Version != payinSweepStateVersion || migrated.ReviewBtcBase8 != 100_000 || migrated.PendingBase8["xmr"] != 0 ||
		migrated.ArrivedBase8["xmr"] != 0 || len(migrated.summary().ReviewSlices) != 2 || h.ex.writes != 0 {
		t.Fatalf("migration did not isolate unattributed inventory, %+v", migrated)
	}
	h.run(now)
	if len(h.ex.cancels) != 1 || h.ex.cancels[0] != "open" || len(h.ex.created) != 0 || len(h.ex.edits) != 0 {
		t.Fatalf("old order was replaced or left open, %+v", h.ex)
	}
	h.ex.orders["open"] = &payinSweepOrder{OrderId: "open", Status: "CANCELLED", FilledSize: "0.0005", FilledValue: "25", TotalFees: "0"}
	h.run(now.Add(time.Minute))
	h.run(now.AddDate(0, 0, 7))
	after := h.state(model.PayinSweepModeLive)
	if after.ReviewBtcBase8 != 100_000 || len(after.Slices) != 3 || !after.CountedDeposits["old"] || after.Slices[0].Stage != payinSweepSliceSold ||
		after.Slices[1].Stage != payinSweepSliceReview || after.Slices[2].Stage != payinSweepSliceReview || after.Slices[2].GrossMicro != 25_000_000 ||
		after.ProceedsMicro != 1_000_000 || len(h.ex.created) != 0 || len(h.ex.sends) != 0 {
		t.Fatalf("migration replayed a sale or lost journal history, %+v", after)
	}
}

// An older worker already recorded cancellation but kept subtracting the
// send. Recover from that durable reply even when history is unavailable.
func TestPayinSweepLegacyCanceledSendReleasesItsReservation(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"usdc": true}
	h.approved()
	_, start := payinSweepShadowWeek(payinTestStart)
	state := newPayinSweepState(model.PayinSweepModeLive, func() float64 { return 0 })
	state.Version = 1
	state.ProceedsMicro = 200_000_000
	week := payinSweepWeek(start)
	state.Sends = []*payinSweepSend{{Week: week, Stage: payinSweepSendSent, Status: "canceled", Id: "previous", Micro: 50_000_000}}
	h.saveLive(state)
	h.run(start)
	summary := h.state(model.PayinSweepModeLive).summary()
	if summary.CanceledSendsMicro[week] != 50_000_000 || summary.OwedMicro != 200_000_000 || len(h.ex.sends) != 0 {
		t.Fatalf("legacy cancellation left an incorrect balance, %+v", summary)
	}
	h.run(start.AddDate(0, 0, 7))
	if len(h.ex.sends) != 1 || h.ex.sends[0].amount != "200" {
		t.Fatalf("next week's send did not recover all proceeds, %v", h.ex.sends)
	}
}

// A settlement must name a sent xmr transfer, specify exact satoshis and
// reserve the btc transaction only once across the entire journal.
func TestPayinSweepSwapRejectsAmbiguousSettlements(t *testing.T) {
	state := newPayinSweepState(model.PayinSweepModeLive, func() float64 { return 0 })
	now := payinTestStart.Add(time.Hour)
	txId := strings.Repeat("12", 32)
	state.Transfers = []*payinSweepTransfer{
		{Id: "one", Stage: payinSweepTransferSent, Coin: "xmr", TxId: "wallet-one", Base8: 1, CreatedAt: payinTestStart},
		{Id: "two", Stage: payinSweepTransferSent, Coin: "xmr", TxId: "wallet-two", Base8: 1, CreatedAt: payinTestStart},
		{Id: "other", Stage: payinSweepTransferSent, Coin: "zec", TxId: "wallet-three", Base8: 1, CreatedAt: payinTestStart},
		{Id: "unknown", Stage: payinSweepTransferUnknown, Coin: "xmr", Base8: 1, CreatedAt: payinTestStart},
	}
	for _, transferId := range []string{"other", "unknown", "missing"} {
		if settlePayinSweepSwap(state, transferId, txId, "0.00000001", now) == nil {
			t.Fatalf("accepted invalid transfer %s", transferId)
		}
	}
	for _, amount := range []string{"0", "-1", "0.000000011", "1/2", "1e-7"} {
		if settlePayinSweepSwap(state, "one", txId, amount, now) == nil {
			t.Fatalf("accepted invalid settlement amount %s", amount)
		}
	}
	if settlePayinSweepSwap(state, "one", "malformed", "0.00000001", now) == nil {
		t.Fatal("accepted a malformed transaction id")
	}
	if err := settlePayinSweepSwap(state, "one", txId, "0.00000001", now); err != nil {
		t.Fatal(err)
	}
	if settlePayinSweepSwap(state, "two", txId, "0.00000001", now) == nil {
		t.Fatal("the same btc withdrawal was assigned to two transfers")
	}
}
