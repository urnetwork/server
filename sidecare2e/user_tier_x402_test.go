//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// An agent topping up its own network over x402 (INTEGRATION.md, TIER-6's
// "Also"): the agent holds its own wallet and signs each payment, its sidecar's
// broker counts the step against the agent's day, and the API settles it
// through a facilitator that runs here.
package sidecare2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	tierX402Network = "eip155:8453"
	tierX402Step    = "5000000"
)

var (
	tierX402PayTo = "0x" + strings.Repeat("b1", 20)
	tierX402Payer = "0x" + strings.Repeat("c2", 20)
)

// A device's own platform, with its broker reached through the world's load
// balancer rather than a public name.
type tierComputePlatform struct {
	sidecar.SidecarPlatform
	transport http.RoundTripper
}

// One transport serves api and compute.
func (self *tierComputePlatform) ApiTransport() http.RoundTripper {
	return self.transport
}

// One transport serves api and compute.
func (self *tierComputePlatform) ComputeTransport() http.RoundTripper {
	return self.transport
}

// The payment's fields a facilitator reads.
type tierX402Payment struct {
	X402Version int `json:"x402Version"`
	Payload     struct {
		Authorization struct {
			From        string `json:"from"`
			Nonce       string `json:"nonce"`
			To          string `json:"to"`
			ValidAfter  string `json:"validAfter"`
			ValidBefore string `json:"validBefore"`
			Value       string `json:"value"`
		} `json:"authorization"`
		Signature string `json:"signature"`
	} `json:"payload"`
	Accepted json.RawMessage `json:"accepted"`
	Resource json.RawMessage `json:"resource"`
}

// The terms a 402 quotes.
type tierX402Terms struct {
	X402Version int               `json:"x402Version"`
	Resource    json.RawMessage   `json:"resource"`
	Accepts     []json.RawMessage `json:"accepts"`
}

// A facilitator that settles each authorization once, answers a repeat with the
// same transaction, and can be down.
type tierFacilitator struct {
	server *httptest.Server

	stateLock    sync.Mutex
	down         bool
	calls        map[string]int
	transactions map[string]string
}

// Serves a facilitator for x402 payments, and configures the platform to settle credits through it.
func openTierFacilitator(t testing.TB) *tierFacilitator {
	t.Helper()
	self := &tierFacilitator{calls: map[string]int{}, transactions: map[string]string{}}
	self.server = httptest.NewServer(self)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	document, err := yaml.Marshal(map[string]any{
		"enabled": true,
		"facilitator": map[string]any{
			"url": self.server.URL, "api_key_id": server.NewId().String(), "api_key_secret": base64.StdEncoding.EncodeToString(private),
		},
		"pay_to": map[string]any{"base": tierX402PayTo}, "networks": []string{"base"}, "asset": "usdc",
		"skus": map[string]any{controller.X402SkuComputeCredits: map[string]any{}}, "max_payment_usd": 100.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	config := &controller.X402Config{}
	if err := yaml.Unmarshal(document, config); err != nil {
		t.Fatal(err)
	}
	controller.SetX402Config(config)
	return self
}

// Takes the facilitator out of the platform's configuration, and stops it.
func (self *tierFacilitator) close() {
	controller.SetX402Config(nil)
	self.server.Close()
}

// Takes the facilitator down, or brings it back.
func (self *tierFacilitator) setDown(down bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = down
}

// How many requests came to path, and how many payments settled.
func (self *tierFacilitator) counts(path string) (int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.calls[path], len(self.transactions)
}

// See http.Handler.
func (self *tierFacilitator) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls[request.URL.Path] += 1
	answer := func(status int, body map[string]any) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_ = json.NewEncoder(writer).Encode(body)
	}
	if self.down {
		answer(http.StatusServiceUnavailable, map[string]any{"errorType": "service_unavailable"})
		return
	}
	if !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ") {
		answer(http.StatusUnauthorized, map[string]any{"errorType": "unauthorized"})
		return
	}
	if request.URL.Path == "/supported" {
		answer(http.StatusOK, map[string]any{"kinds": []any{map[string]any{"x402Version": 2, "scheme": "exact", "network": tierX402Network}}})
		return
	}
	var ask struct {
		PaymentPayload      tierX402Payment `json:"paymentPayload"`
		PaymentRequirements struct {
			Amount string `json:"amount"`
			PayTo  string `json:"payTo"`
		} `json:"paymentRequirements"`
	}
	err := json.NewDecoder(request.Body).Decode(&ask)
	paid := ask.PaymentPayload.Payload.Authorization
	if err != nil || paid.Nonce == "" || paid.Value != ask.PaymentRequirements.Amount || paid.To != ask.PaymentRequirements.PayTo {
		answer(http.StatusBadRequest, map[string]any{"isValid": false, "success": false, "invalidReason": "invalid_payload", "errorReason": "invalid_payload"})
		return
	}
	switch request.URL.Path {
	case "/verify":
		answer(http.StatusOK, map[string]any{"isValid": true, "payer": paid.From})
	case "/settle":
		transaction, settled := self.transactions[paid.Nonce]
		if !settled {
			transaction = tierX402Word()
			self.transactions[paid.Nonce] = transaction
		}
		answer(http.StatusOK, map[string]any{"success": true, "payer": paid.From, "transaction": transaction, "network": tierX402Network})
	default:
		http.NotFound(writer, request)
	}
}

// The transactions that settled, sorted.
func (self *tierFacilitator) settled() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Sorted(maps.Values(self.transactions))
}

// Stripe's side of a settled step: the API books each transfer there by its
// transaction, for Stripe to look up on the chain.
type tierStripeBook struct {
	server  *httptest.Server
	restore func()

	stateLock    sync.Mutex
	transactions []string
	// what was asked that is no booking of one $5 step in USDC on Base
	refused []string
}

// Has the controller call this book in Stripe's place.
func openTierStripeBook(t testing.TB) *tierStripeBook {
	t.Helper()
	self := &tierStripeBook{}
	self.server = httptest.NewServer(self)
	restore, err := controller.Testing_UseLoopbackStripeOrigin(self.server.URL)
	if err != nil {
		self.server.Close()
		t.Fatal(err)
	}
	self.restore = restore
	return self
}

// Gives the controller Stripe's own address back.
func (self *tierStripeBook) close() {
	self.restore()
	self.server.Close()
}

// See http.Handler.
func (self *tierStripeBook) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	const verification = "payment_method_options[crypto][transaction_verification_options]"
	err := request.ParseForm()
	transaction := request.PostForm.Get(verification + "[transaction_hash]")
	if err != nil || request.Method+" "+request.URL.Path != "POST /v1/payment_intents" || transaction == "" ||
		request.PostForm.Get("amount") != "500" || request.PostForm.Get("currency") != "usd" ||
		request.PostForm.Get("payment_method_options[crypto][mode]") != "transaction_verification" ||
		request.PostForm.Get(verification+"[network]") != "base" || request.Header.Get("Idempotency-Key") != "x402-record-"+transaction {
		self.refused = append(self.refused, request.Method+" "+request.URL.Path+" "+request.PostForm.Encode())
		http.Error(writer, `{"error":{"type":"invalid_request_error"}}`, http.StatusBadRequest)
		return
	}
	self.transactions = append(self.transactions, transaction)
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(map[string]any{"id": "pi_" + strconv.Itoa(len(self.transactions)), "status": "succeeded", "amount": 500})
}

// Requires that Stripe's book holds each of settled once and nothing else.
func (self *tierStripeBook) requireBooked(t testing.TB, settled []string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if booked := slices.Sorted(slices.Values(self.transactions)); len(self.refused) != 0 || !slices.Equal(booked, settled) {
		t.Fatalf("Stripe booked %v, want %v, and refused %v", booked, settled, self.refused)
	}
}

// A fresh 32-byte word, as a chain writes its hashes and a wallet its nonces.
func tierX402Word() string {
	word := make([]byte, 32)
	_, _ = rand.Read(word)
	return "0x" + hex.EncodeToString(word)
}

// One agent's harness, holding its gateway token and its own wallet.
type tierX402Agent struct {
	t      testing.TB
	url    string
	token  string
	client *http.Client
}

// Asks for count steps with payment, empty for a quote.
func (self *tierX402Agent) topUp(ctx context.Context, count int, payment string) (int, http.Header, []byte) {
	t := self.t
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.url, strings.NewReader(`{"quantity":`+strconv.Itoa(count)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+self.token)
	if payment != "" {
		request.Header.Set(controller.X402V2PaymentSignatureHeader, payment)
	}
	response, err := self.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, body
}

// Asks for one step's terms and signs a payment of them.
func (self *tierX402Agent) sign(ctx context.Context) string {
	t := self.t
	t.Helper()
	status, header, body := self.topUp(ctx, 1, "")
	terms := &tierX402Terms{}
	quoted, err := base64.StdEncoding.DecodeString(header.Get(controller.X402V2PaymentRequiredHeader))
	if status != http.StatusPaymentRequired || err != nil || json.Unmarshal(quoted, terms) != nil || len(terms.Accepts) != 1 {
		t.Fatalf("the quote for one step: HTTP %d %s, terms %s, %v", status, body, quoted, err)
	}
	var term struct {
		Network string `json:"network"`
		Amount  string `json:"amount"`
		PayTo   string `json:"payTo"`
	}
	if err := json.Unmarshal(terms.Accepts[0], &term); err != nil || term.Network != tierX402Network || term.Amount != tierX402Step || term.PayTo != tierX402PayTo {
		t.Fatalf("one step is quoted as %s, want $5 of USDC on Base", terms.Accepts[0])
	}
	payment := &tierX402Payment{X402Version: terms.X402Version, Accepted: terms.Accepts[0], Resource: terms.Resource}
	authorization := &payment.Payload.Authorization
	authorization.From, authorization.To, authorization.Value, authorization.Nonce = tierX402Payer, term.PayTo, term.Amount, tierX402Word()
	authorization.ValidAfter, authorization.ValidBefore = "0", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	payment.Payload.Signature = tierX402Word() + strings.Repeat("5a", 33)
	encoded, err := json.Marshal(payment)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(encoded)
}

// TIER-6, "Also": an agent tops up its own network by x402 in $5 steps within
// its daily budget, and is refused past it before any money moves.
func TestE2eUserTier6X402(t *testing.T) {
	runTierDesk(t, "TIER-6", nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		facilitator := openTierFacilitator(t)
		defer facilitator.close()
		book := openTierStripeBook(t)
		defer book.close()
		began := world.clock.Now()
		network := world.addNetwork(ctx, "sam-agents", 1, func(name string, settings *sidecar.SidecarSettings) {
			world.configureDevice(name, settings)
			world.configureStripeBuyer(name, settings)
		})
		computeledger.RegisterComputeSpendableService("tier-6-x402", computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
		owner := network.Owner()
		settings := *owner.Settings
		connectSettings := *settings.Connect
		connectSettings.Platform = &tierComputePlatform{SidecarPlatform: connectSettings.Platform, transport: world.t3.Api().Transport()}
		settings.Connect = &connectSettings
		owner.Settings = &settings
		if err := owner.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		world.awaitApiProjection(ctx, owner)
		note := world.closing.tierNote(ctx, t, network)
		world.publishCatalog(ctx, 1)
		if status, _ := world.catalog(ctx, owner, worldBlockComputeLedger); status != http.StatusOK {
			t.Fatalf("the broker answers Sam's device HTTP %d", status)
		}

		running := owner.Sidecar()
		router, err := running.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		clock := sidecartest.NewFakeClock(time.Now().Truncate(time.Millisecond))
		processes := sidecartest.NewFakeProcessTable(clock)
		mcpSettings := mcp.NewMcpServerSettings(owner.Settings, sidecar.Version)
		mcpSettings.Processes = processes
		gatewaySettings := sidecar.DefaultGatewaySettings()
		gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 59000
		gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
			StateDirectory: t.TempDir(), Settings: gatewaySettings, Clock: clock, Processes: processes,
		})
		defer gateway.Close()
		gateway.SetHosts(&gatewaySessionNetwork{Sidecar: running, router: router})
		gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		hire := func(name string) *tierX402Agent {
			t.Helper()
			_, token := mintGatewaySession(t, ctx, gateway, processes, name)
			return &tierX402Agent{
				t: t, token: token.Token, client: &http.Client{Transport: transport},
				url: "http://127.0.0.1:" + strconv.Itoa(gateway.Status().Port) + "/v1/ur/compute/credits",
			}
		}
		agent := hire("night-indexer")
		requireCredits := func(label string, credits int64) []*sidecar.ComputeLotRow {
			t.Helper()
			balance, err := world.client(owner).Balance(ctx)
			lots := world.lots(ctx, owner, began)
			if err != nil || balance.BalanceNanoUsd != credits*computeLedgerCredit || int64(len(lots)) != credits/5 {
				t.Fatalf("%s: %+v with %d lots, %v, want $%d in $5 steps", label, balance, len(lots), err, credits)
			}
			return lots
		}

		if world.qualification.chaos {
			// The facilitator is down when the first payment is checked. Nothing
			// settles, the step returns to the agent's day, and a new payment goes
			// through on it.
			payment := agent.sign(ctx)
			facilitator.setDown(true)
			status, _, body := agent.topUp(ctx, 1, payment)
			facilitator.setDown(false)
			if _, settled := facilitator.counts("/settle"); status == http.StatusOK || settled != 0 {
				t.Fatalf("a payment nobody could check answered HTTP %d %s", status, body)
			}
			requireCredits("a payment nobody could check", 0)
			world.causes("the facilitator is down for one payment", sidecartest.CaseSurpriseError, `\[x402\](verify failed |purchase failed: x402 verify failed)`, 2, 2)
			world.qualification.faults++
		}

		// The first step is within the agent's $5 a day.
		payment := agent.sign(ctx)
		status, header, body := agent.topUp(ctx, 1, payment)
		if status != http.StatusOK || header.Get(controller.X402V2PaymentResponseHeader) == "" {
			t.Fatalf("the agent's first step: HTTP %d %s", status, body)
		}
		lots := requireCredits("the agent's first step", 5)
		if lots[0].Kind != sidecar.ComputeLotKindPurchase || lots[0].Market != sidecar.ComputeMarketX402 {
			t.Fatalf("the agent's step is listed as %+v", lots[0])
		}
		var row string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT to_jsonb(compute_lot)::text FROM compute_lot WHERE lot_id = $1`, server.Id(lots[0].LotId)).Scan(&row))
		})
		if strings.Contains(strings.ToLower(row), strings.TrimPrefix(tierX402Payer, "0x")) {
			t.Fatalf("the ledger keeps the agent's wallet: %s", row)
		}

		// Presenting the same payment again credits nothing more.
		if status, _, body := agent.topUp(ctx, 1, payment); status == http.StatusOK {
			t.Fatalf("a payment already made was taken again: %s", body)
		}
		world.causes("the agent presents a payment it already made", sidecartest.CaseSurpriseError, `\[x402\]purchase failed: A matching unused budget approval is required`, 1, 1)
		requireCredits("the same payment again", 5)

		// A second step the same day is past the agent's budget. Its broker
		// refuses it, so the facilitator never sees the payment.
		second := agent.sign(ctx)
		verified, settled := facilitator.counts("/verify")
		status, _, body = agent.topUp(ctx, 1, second)
		var refusal struct {
			Code string `json:"code"`
			Line string `json:"line"`
		}
		if status != http.StatusPaymentRequired || json.Unmarshal(body, &refusal) != nil || refusal.Code != "budget" || refusal.Line != "agent_day" {
			t.Fatalf("a second step the same day: HTTP %d %s, want the agent's day refused", status, body)
		}
		world.showed("the agent", "a second step the same day", string(body), "agent_day")
		if again, still := facilitator.counts("/verify"); again != verified || still != settled || settled != 1 {
			t.Fatalf("the refused step reached the facilitator: %d checks from %d, %d settled", again, verified, still)
		}
		requireCredits("the refused step", 5)

		// The day is one agent's own: another agent of Sam's has its first step.
		colleague := hire("day-indexer")
		if status, _, body := colleague.topUp(ctx, 1, colleague.sign(ctx)); status != http.StatusOK {
			t.Fatalf("another agent's first step: HTTP %d %s", status, body)
		}
		requireCredits("another agent's first step", 10)
		book.requireBooked(t, facilitator.settled())

		// The payment itself carries the wallet into the API, and the receipt of
		// each settled one names it back to the agent that paid, as x402 has it.
		// Nothing else holds it, or what Sam calls his agents.
		world.requireWalletsUnkept([]string{tierX402Payer}, len(facilitator.settled()), "night-indexer", "day-indexer")
		world.closing.expect(tierSoloNetwork(network, note))
	})
}
