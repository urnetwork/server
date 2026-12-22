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
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecart3"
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

func (self *tierComputePlatform) ApiTransport() http.RoundTripper {
	return self.transport
}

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

func (self *tierFacilitator) close() {
	controller.SetX402Config(nil)
	self.server.Close()
}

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
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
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

		// The payment itself carries the wallet through the API. No store and no
		// log keeps it, or what Sam calls his agents.
		const wallet = "the agents' wallet"
		capture := world.T3().Net().Capture()
		capture.Forbid(wallet, []byte(tierX402Payer))
		for _, name := range []string{"night-indexer", "day-indexer"} {
			capture.Forbid("an agent's name", []byte(name))
		}
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, finding := range capture.Scan() {
			if finding.Needle != wallet || finding.Class != sidecartest.PrivacyClassHandler {
				t.Errorf("the services hold %s in %s as %s: %s", finding.Needle, finding.Class, finding.Form, finding.Source)
			}
		}
		if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("the scan read %d objects, %d Redis keys and %d rows: %v", objects, keys, rows, stores.Errors())
		}
	})
}
