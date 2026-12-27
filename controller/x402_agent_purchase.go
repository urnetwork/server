package controller

// 402 before sign-in, and x402 discovery (owner 2026-12-18: "Yes, 402 before
// sign-in"; the marketplace report's step D2; sidecar DESIGN-MCP.md §51.5,
// §51.8; Q-AG-3).
//
// An agent with no account reaches the agents' skus at POST /x402/purchase
// (sku_id in the body; with no body, x402AgentFirstSkuId) and at
// POST /x402/agent/<sku> (one route per sku, as the Bazaar indexes a route per
// paid call):
//
//	no payment   402 with the sku's x402 terms, v2 in PAYMENT-REQUIRED and v1
//	             in the body, the v2 terms declaring the Bazaar's discovery
//	             extension and the service's metadata, a PNG icon among it
//	a payment    within the paid sign-ups' daily budget (refused before payment
//	             when it is reached), the payment is verified; for a sku under
//	             X402SkipSignupLimitMinUsd ($3), the source's per-source
//	             sign-up limit is checked, as a free sign-up's is, and a
//	             source past it is refused 429 with nothing settled (owner
//	             2026-12-20: "Minimum $3 to skip limit"), while a sku of at
//	             least the minimum skips the limit; an agent-only network is
//	             made, bound to the paying wallet
//	             (model.CreateX402AgentNetwork); only then does the payment
//	             settle, and its settle transaction is bound to the network,
//	             once (model.BindX402AgentNetworkTransaction); the sku is
//	             granted to it; and the answer carries its seedphrase and an
//	             agent key, once. A replay of the payment binds nothing and is
//	             refused 409, naming the network it made and no key
//
// Paid means delivered: a network that cannot be made takes no money, as the
// payment has not settled yet. Once the money moved there is a network: a
// step after the settle that fails or panics leaves the payment recorded for
// the network (settled_not_granted, which the payment reconciler grants), and
// the agent still gets the network's seedphrase. A payment that does not
// settle leaves its network unbound and unanswered. Before, the payment
// settled first, and a create that panicked left it taken with no record.
//
// Agents are offered the Team month, data packs and, while a network that is
// not made yet could spend it (x402ComputeSalesRefusalForNew), compute credit,
// never the Pro month (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402"); a further seat needs a signed-in Team. A signed-in caller
// is served as before. No OAuth client reaches these routes, so the
// listing-safe rule (oauth/listing_safe.go) holds where it applies, on the
// hosted MCP.
//
// GET /.well-known/x402 lists the agents' sku routes, with no sign-in, in the
// form x402scan reads (version 1, resources, instructions).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/urnetwork/glog"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The agents' sku routes: /x402/agent/<sku>.
const x402AgentRoutePrefix = "/x402/agent/"

// The icon the Bazaar shows: a PNG, as it takes no SVG. Until x402.yml's
// icon_url names another, ur.io serves it here (the PNG logo the urnetwork/mcp
// listing prepares; to publish at this path).
const X402IconUrlDefault = "https://ur.io/icon-512.png"

const x402ServiceName = "URnetwork"

var x402ServiceTags = []string{"vpn", "proxy", "privacy", "network", "agents"}

func x402IconUrl() string {
	if iconUrl := X402().IconUrl; iconUrl != "" {
		return iconUrl
	}
	return X402IconUrlDefault
}

// Whether an agent with no account may buy the sku: the Team month, a data
// pack or compute credit, that one while sales are open for a network that is
// not made yet (x402ComputeSalesRefusalForNew).
func x402AgentPreAuthSku(sku *X402Sku) bool {
	if sku == nil || sku.Pro {
		return false
	}
	switch sku.Kind {
	case X402SkuKindTeam, X402SkuKindData, X402SkuKindComputeCredit:
		return true
	}
	return false
}

// Why an agent with no account may neither be quoted nor pay for compute
// credit now, nil where it may: asked once for every such agent, as of a
// network nobody has, so it opens by itself once such a network can spend
// credit on what takes no person.
func x402ComputeSalesRefusalForNew(ctx context.Context) *X402PaymentError {
	return x402ComputeSalesRefusal(x402ComputeCreditDepsOf(nil).Env(), ctx, server.Id(sidecarcontroller.ComputeSalesNewNetworkId))
}

// The skus offered to an agent with no account now, in catalog order, the Team
// month first.
func x402AgentPreAuthSkus(ctx context.Context) []*X402Sku {
	skus := []*X402Sku{}
	for _, kind := range []string{X402SkuKindTeam, X402SkuKindData, X402SkuKindComputeCredit} {
		if kind == X402SkuKindComputeCredit && !sidecarcontroller.ComputeSalesShownForNew(x402ComputeCreditDepsOf(nil).Env(), ctx) {
			continue
		}
		for _, sku := range X402Skus() {
			if sku.Kind == kind && x402AgentPreAuthSku(sku) {
				skus = append(skus, sku)
			}
		}
	}
	return skus
}

// The purchase's answer when it made a network, with the credentials it shows
// once.
type X402AgentPurchaseResult struct {
	*X402PurchaseResult
	// false when the grant failed after the payment settled, or the
	// settlement is pending: the reconciler grants it from its record
	Granted bool `json:"granted"`
	// the facilitator broadcast the transaction and could not confirm it: it
	// is granted to the network once its chain confirms it
	Pending        bool                      `json:"pending,omitempty"`
	CreatedNetwork *X402AgentPurchaseNetwork `json:"created_network,omitempty"`
	// shown once: the agent key, and the network's seedphrase, its account's
	// recovery
	ApiKeyId   string `json:"api_key_id,omitempty"`
	ApiKey     string `json:"api_key,omitempty"`
	Seedphrase string `json:"seedphrase,omitempty"`
	NextStep   string `json:"next_step,omitempty"`
}

// The answer to a retried settlement: the network it made, never a key.
type x402AgentReplayResult struct {
	Error          string                    `json:"error"`
	Reason         string                    `json:"reason"`
	CreatedNetwork *X402AgentPurchaseNetwork `json:"created_network,omitempty"`
}

type X402AgentPurchaseNetwork struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	AgentOnly   bool      `json:"agent_only"`
}

// The Bazaar's discovery extension for an http route that takes body: the
// declared input, an output example and the JSON Schema of both (x402
// extensions/bazaar.md).
func x402BazaarHttpExtension(body map[string]any, outputExample any) map[string]any {
	return map[string]any{
		"info": map[string]any{
			"input": map[string]any{
				"type":     "http",
				"method":   http.MethodPost,
				"bodyType": "json",
				"body":     body,
			},
			"output": map[string]any{
				"type":    "json",
				"example": outputExample,
			},
		},
		"schema": map[string]any{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type":    "object",
			"properties": map[string]any{
				"input": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"type":     map[string]any{"type": "string", "const": "http"},
						"method":   map[string]any{"type": "string", "const": http.MethodPost},
						"bodyType": map[string]any{"type": "string", "const": "json"},
						"body": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"sku_id":  map[string]any{"type": "string", "description": "the sku to buy; on /x402/agent/<sku> the path names it"},
								"network": map[string]any{"type": "string", "description": "the network paid on, as /x402/skus names it, when the payment does not name one"},
							},
						},
					},
					"required": []string{"type", "method", "bodyType", "body"},
				},
				"output": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"type":    map[string]any{"type": "string"},
						"example": map[string]any{"type": "object"},
					},
					"required": []string{"type"},
				},
			},
			"required": []string{"input"},
		},
	}
}

// The Bazaar's discovery extension for an MCP tool (type mcp, the tool's
// name and input schema, an example of its arguments).
func X402BazaarMcpExtension(toolName string, inputSchema any, example any) map[string]any {
	return map[string]any{
		"info": map[string]any{
			"input": map[string]any{
				"type":        "mcp",
				"toolName":    toolName,
				"inputSchema": inputSchema,
				"transport":   "streamable-http",
				"example":     example,
			},
		},
		"schema": map[string]any{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type":    "object",
			"properties": map[string]any{
				"input": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"type":        map[string]any{"type": "string", "const": "mcp"},
						"toolName":    map[string]any{"type": "string"},
						"inputSchema": map[string]any{"type": "object"},
					},
					"required": []string{"type", "toolName", "inputSchema"},
				},
			},
			"required": []string{"input"},
		},
	}
}

// A copy of terms whose v2 terms carry the service's metadata and the
// extension; terms with no v2 are returned as they are.
func x402WithExtension(terms *X402Terms, description string, bazaar map[string]any) *X402Terms {
	if terms == nil || terms.V2 == nil {
		return terms
	}
	v2 := *terms.V2
	v2.Resource.Description = description
	v2.Resource.MimeType = "application/json"
	v2.Resource.IconUrl = x402IconUrl()
	v2.Resource.ServiceName = x402ServiceName
	v2.Resource.Tags = x402ServiceTags
	v2.Extensions = map[string]any{"bazaar": bazaar}
	withExtension := *terms
	withExtension.V2 = &v2
	return &withExtension
}

// The terms of an agent sku route, declaring the Bazaar's discovery; any
// other sku's terms are returned as they are.
func x402WithAgentDiscovery(terms *X402Terms, skuId string) *X402Terms {
	sku := X402SkuById(skuId)
	if !x402AgentPreAuthSku(sku) {
		return terms
	}
	description := x402WithHostedProxyNote(fmt.Sprintf(
		"%s by x402, for an agent. With no account, paying makes an agent-only URnetwork network and answers its agent key once.",
		sku.Description,
	), sku)
	if 500 < len(description) {
		description = description[:500]
	}
	return x402WithExtension(terms, description, x402BazaarHttpExtension(
		map[string]any{"sku_id": sku.SkuId},
		x402AgentPurchaseExample(sku),
	))
}

// What a purchase answers, for the Bazaar's output example: placeholders, no
// real credential.
func x402AgentPurchaseExample(sku *X402Sku) map[string]any {
	return map[string]any{
		"complete":        true,
		"sku_id":          sku.SkuId,
		"kind":            sku.Kind,
		"transaction":     "0x…",
		"network":         "base",
		"granted":         true,
		"created_network": map[string]any{"network_id": "…", "network_name": "…", "agent_only": true},
		"api_key_id":      "…",
		"api_key":         "urn_…",
		"seedphrase":      "…",
	}
}

// POST /x402/agent/<sku>: one agent sku's route.
func X402AgentPurchaseHandler(w http.ResponseWriter, r *http.Request) {
	if !X402Enabled() {
		http.Error(w, "x402 is not enabled.", http.StatusNotFound)
		return
	}
	clientSession, ok := x402PurchaseSession(w, r)
	if !ok {
		return
	}
	skuId := ""
	if pathValues := router.GetPathValues(r); 0 < len(pathValues) {
		skuId = pathValues[0]
	}
	purchase, ok := x402ReadPurchaseArgs(w, r)
	if !ok {
		return
	}
	if purchase.SkuId != "" && purchase.SkuId != skuId {
		http.Error(w, "The path names the sku; sku_id must match it or be left out.", http.StatusBadRequest)
		return
	}
	purchase.SkuId = skuId
	if purchase.Network == "" {
		purchase.Network = r.URL.Query().Get("network")
	}
	resource := x402AgentRoutePrefix + skuId
	if r.Header.Get("Authorization") == "" {
		x402UnauthenticatedPurchase(w, r, clientSession, purchase, resource)
		return
	}
	x402AuthenticatedPurchase(w, r, clientSession, purchase, resource)
}

// A purchase with no credential: quoted, or paid, making an agent-only
// network (the file header).
func x402UnauthenticatedPurchase(w http.ResponseWriter, r *http.Request, clientSession *session.ClientSession, purchase *X402PurchaseArgs, resource string) {
	sku := X402SkuById(purchase.SkuId)
	if sku == nil {
		if purchase.SkuId == X402SkuProMonth || purchase.SkuId == "" {
			http.Error(w, x402NotSoldMessage(), http.StatusBadRequest)
			return
		}
		http.Error(w, fmt.Sprintf("Unknown x402 sku: %s.", purchase.SkuId), http.StatusBadRequest)
		return
	}
	if sku.Kind == X402SkuKindComputeCredit {
		if refusal := x402ComputeSalesRefusalForNew(r.Context()); refusal != nil {
			writeX402PurchaseError(w, refusal)
			return
		}
	}
	if !x402AgentPreAuthSku(sku) {
		http.Error(w, x402NotSoldMessage()+" A further seat is bought by its Team signed in.", http.StatusBadRequest)
		return
	}
	payment, err := x402PresentedPayment(r.Header)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if payment == "" {
		terms, err := X402TermsFor(
			resource,
			sku.SkuId,
			x402WithHostedProxyNote(fmt.Sprintf("payment required for %s; paying without an account makes an agent-only network and answers its key once", sku.SkuId), sku),
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		WriteX402PaymentRequired(w, x402WithAgentDiscovery(terms, sku.SkuId))
		return
	}

	// the paid sign-ups' own budget, before anything moves (Q-AG-3)
	settings := model.GetAgentSignupSettings()
	if 0 < settings.PaidDailyMax && settings.PaidDailyMax <= model.CountPaidAgentSignupsDay(r.Context(), server.NowUtc()) {
		model.CountAgentSignup(model.AgentSignupResultPaidBudgetRefused)
		glog.Errorf("[agent]paid agent sign-ups reached today's budget of %d; refusing until the next UTC day\n", settings.PaidDailyMax)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintln(w, `{"error":"Paid agent sign-ups are at today's budget. Nothing was charged; try again after 00:00 UTC.","reason":"paid_signup_budget"}`)
		return
	}

	// verified only: the payment settles once its network committed, so a
	// create that fails or panics takes no money
	verified, err := x402VerifyPayment(r.Context(), nil, payment, purchase, sku, resource)
	if err != nil {
		model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
		glog.Infof("[agent]x402 purchase without an account failed: %s\n", err)
		writeX402PurchaseError(w, err)
		return
	}
	// a sku under the minimum makes its network under the source's sign-up
	// limit, as a free sign-up does: checked once the payment verified, so a
	// payment mistake spends no source budget, and before anything settles,
	// so a refusal takes no money (owner 2026-12-20: "Minimum $3 to skip
	// limit"). A sku of at least the minimum skips it (Q-AG-3).
	if !x402SkuSkipsSignupLimit(sku) {
		if err := model.CheckWalletNetworkCreateRateLimit(r.Context(), clientSession); err != nil {
			glog.Infof("[agent]x402 purchase without an account of %s: the source's sign-up limit refused it; nothing was charged\n", sku.SkuId)
			x402WriteSignupSourceLimited(w, err)
			return
		}
	}
	network, err := model.CreateX402AgentNetwork(r.Context(), verified.payer(), verified.prepared.network, server.NowUtc())
	if err != nil {
		glog.Errorf("[agent]x402 purchase without an account: no network was made, so nothing was charged: %s\n", err)
		http.Error(w, "No network could be made, so nothing was charged. Try again.", http.StatusServiceUnavailable)
		return
	}
	model.NoteExtenderSignupCreated(clientSession)

	// the money can move from the settle on: what follows runs whatever the
	// agent does
	ctx := context.WithoutCancel(r.Context())
	networkId := network.NetworkId
	settled, err := x402SettleVerifiedPayment(ctx, &networkId, verified)
	var settleResponse *X402SettleResponse
	if err == nil {
		settleResponse = settled.settleResponse
	} else if settleResponse = x402PendingSettlement(err); settleResponse == nil {
		// nothing moved: the network stays unbound, its credentials never
		// answered
		model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
		glog.Infof("[agent]x402 purchase without an account: the payment did not settle; network %s is not answered: %s\n", networkId, err)
		writeX402PurchaseError(w, err)
		return
	}
	// else broadcast and not confirmed: recorded for the network
	// (x402RecordSettlementPending), which the reconciler grants once its
	// chain confirms it, so the agent gets the network it pays for

	// The money moved, or may, and there is a network for it: from here a
	// step that fails or panics leaves the payment recorded for the network,
	// and the agent gets the network's credentials.
	var madeBy *model.X402AgentNetwork
	replay := false
	x402AgentPurchaseStep(networkId, "the settle transaction's binding", func() {
		madeBy, replay = model.BindX402AgentNetworkTransaction(ctx, networkId, settleResponse.Transaction)
	})
	if replay {
		x402CountPayment(verified.prepared.version, "already_used")
		x402AnswerAgentPurchaseReplay(w, networkId, settleResponse, madeBy)
		return
	}

	granted := false
	if settled != nil {
		usedElsewhere := false
		if grantFailed := x402AgentPurchaseStep(networkId, "the grant", func() {
			_, err := x402GrantSettledPayment(ctx, networkId, purchase, settled)
			switch {
			case err == nil:
				granted = true
			case x402SettleTransactionUsedError(err):
				// another network's, though its binding did not say so (the
				// binding failed): a replay all the same
				usedElsewhere = true
			default:
				// recorded for the reconciler by the grant; the network stands
				glog.Errorf("[agent]x402 network %s: the grant of %s failed after settlement: %s\n", networkId, sku.SkuId, err)
			}
		}); grantFailed {
			// paid, with the network there: the reconciler grants it
			x402RecordSettledNotGranted(ctx, networkId, sku, settleResponse, errors.New("the grant panicked after settlement"))
		}
		if usedElsewhere {
			x402AnswerAgentPurchaseReplay(w, networkId, settleResponse, nil)
			return
		}
	}
	model.CountAgentSignup(model.AgentSignupResultPaid)
	x402AnswerAgentPurchase(w, ctx, sku, network, verified, settleResponse, granted)
}

// Answers an agent's purchase with no account that its source's sign-up
// limit refused (err, the limit's 429): 429 with the limit's Retry-After, as
// a sign-up is answered, in JSON with the reason, and how to buy anyway.
func x402WriteSignupSourceLimited(w http.ResponseWriter, err error) {
	var rateLimit interface{ RetryAfterSeconds() int }
	if errors.As(err, &rateLimit) && 0 < rateLimit.RetryAfterSeconds() {
		w.Header().Set("Retry-After", strconv.Itoa(rateLimit.RetryAfterSeconds()))
	}
	message := fmt.Sprintf(
		"%s Nothing was charged. Without an account, a sku of $%.2f or more skips this limit; or sign in and buy this sku for your network.",
		strings.TrimPrefix(err.Error(), fmt.Sprintf("%d ", http.StatusTooManyRequests)),
		X402SkipSignupLimitMinUsd,
	)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusTooManyRequests)
	json.NewEncoder(w).Encode(map[string]string{
		"error":  message,
		"reason": "source_limit",
	})
}

// Answers a payment whose settle transaction made another network, or bought
// anything before: refused 409, naming the network it made (madeBy, nil when
// it made none) and no key (§51.25). The network made for this request stays
// unbound and unanswered.
func x402AnswerAgentPurchaseReplay(w http.ResponseWriter, networkId server.Id, settleResponse *X402SettleResponse, madeBy *model.X402AgentNetwork) {
	glog.Infof("[agent]x402 purchase without an account: settle transaction %s was used already; network %s is not answered\n", settleResponse.Transaction, networkId)
	replayAnswer := &x402AgentReplayResult{
		Error:  "This payment was used already: it made its network once, and the network's key was answered then.",
		Reason: "already_used",
	}
	if madeBy != nil {
		replayAnswer.CreatedNetwork = &X402AgentPurchaseNetwork{
			NetworkId:   madeBy.NetworkId,
			NetworkName: madeBy.NetworkName,
			AgentOnly:   true,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(replayAnswer)
}

// Runs one step of an agent's purchase after its payment settled: a step that
// panics is logged, and failed is true.
func x402AgentPurchaseStep(networkId server.Id, step string, do func()) (failed bool) {
	server.HandleError(do, func(err error) {
		failed = true
		glog.Errorf("[agent]x402 network %s: %s failed after settlement: %s\n", networkId, step, err)
	})
	return
}

// What the buyer of a network does next. The key it is given is an agent key,
// which administers nothing (router.AllowAgentKeys), so the answer says so and
// names what does: a buyer that kept only the key would have a network nobody
// can manage or recover.
//
// Once a new network needs Pro for a hosted proxy, a pack or compute credit opens
// none, and the answer says so again (x402HostedProxyNote): the buyer was told
// before it paid.
func x402AgentNextStep(sku *X402Sku) string {
	opens := "The key opens clients and proxies, buys, and reads its own usage. "
	if note := x402HostedProxyNote(sku, server.NowUtc()); note != "" {
		opens = "The key opens clients, buys, and reads its own usage. What you bought adds data or compute. " + note + " "
	}
	return "Keep the api_key and the seedphrase: neither is shown again. " +
		"Sign in with the key as Authorization: Bearer <api_key>, or exchange it at /oauth/token (grant_type client_credentials, client_id urn_agent_<api_key_id>) for the hosted MCP. " +
		opens +
		"It cannot administer the network: those routes answer it 403. " +
		"To administer the network, make another key or recover it, sign in with the seedphrase: POST /auth/login with {\"seedphrase\": \"...\"} answers the network's token in network.by_jwt."
}

// Answers an agent's purchase with no account whose payment settled, or was
// broadcast (settleResponse): the network it made, its seedphrase and a key
// minted for it, once. A key that cannot be minted leaves the seedphrase to
// sign in with.
func x402AnswerAgentPurchase(
	w http.ResponseWriter,
	ctx context.Context,
	sku *X402Sku,
	network *model.X402AgentNetwork,
	verified *x402VerifiedPayment,
	settleResponse *X402SettleResponse,
	granted bool,
) {
	networkId := network.NetworkId
	payer := settleResponse.Payer
	if payer == "" {
		payer = verified.payer()
	}
	answer := &X402AgentPurchaseResult{
		X402PurchaseResult: &X402PurchaseResult{
			Complete:    granted,
			SkuId:       sku.SkuId,
			Pro:         sku.Pro,
			ByteCount:   sku.ByteCount,
			Kind:        sku.Kind,
			Transaction: settleResponse.Transaction,
			Network:     settleResponse.Network,
			Payer:       payer,
			X402Version: verified.prepared.version,
		},
		Granted: granted,
		CreatedNetwork: &X402AgentPurchaseNetwork{
			NetworkId:   networkId,
			NetworkName: network.NetworkName,
			AgentOnly:   true,
		},
		Seedphrase: network.Seedphrase,
		NextStep:   x402AgentNextStep(sku),
	}
	if settleResponse.pending() {
		answer.Pending = true
	}

	minted := false
	x402AgentPurchaseStep(networkId, "the key's mint", func() {
		apiKeyId, apiKey, err := model.CreateAgentKeyForNetwork(ctx, networkId, "x402", nil)
		if err != nil {
			glog.Errorf("[agent]x402 network %s: its key was not minted: %s\n", networkId, err)
			return
		}
		answer.ApiKeyId = apiKeyId.String()
		answer.ApiKey = apiKey
		minted = true
	})
	if !minted {
		answer.NextStep = "The network was made and its key was not: sign in with the seedphrase (POST /auth/login) and mint a key at POST /account/api-key. Keep the seedphrase: it is not shown again."
	}
	// the day's free data, as every new network gets it
	x402AgentPurchaseStep(networkId, "the day's free data", func() {
		AddRefreshTransferBalance(ctx, networkId)
	})

	writeX402Settlement(w, verified.prepared.version, x402SettlementFor(verified.prepared.version, settleResponse, settleResponse.Network, payer))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	body, err := json.Marshal(answer)
	if err != nil {
		http.Error(w, "Could not encode the answer.", http.StatusInternalServerError)
		return
	}
	w.Write(body)
}

// GET /.well-known/x402: the agents' sku routes, in x402scan's form.
type X402WellKnown struct {
	Version      int      `json:"version"`
	Resources    []string `json:"resources"`
	Instructions string   `json:"instructions,omitempty"`
}

func X402WellKnownHandler(w http.ResponseWriter, r *http.Request) {
	if !X402Enabled() {
		http.Error(w, "x402 is not enabled.", http.StatusNotFound)
		return
	}
	sales := x402AgentSalesText(X402Skus())
	if sales == "" {
		sales = "nothing now"
	}
	instructions := []string{
		"URnetwork sells agents " + sales + " over x402, chain-neutral. " + x402PersonAddsPlan,
		"POST a resource with no account to be quoted its terms (402); pay them, and the answer makes an agent-only network and gives its agent key and its seedphrase once. The key uses the network and buys for it; only the seedphrase administers it.",
		"Signed in (Authorization: Bearer <agent key>), the same routes buy for that network. GET /x402/skus lists every sku and price.",
	}
	if model.HostedProxiesNeedProForNewNetworks(server.NowUtc()) && X402FetchProxyCapSkuId() != "" {
		instructions = append(instructions, "Hosted proxies and the MCP fetch tool come with a Team month; a data pack or compute credit alone adds neither.")
	}
	wellKnown := &X402WellKnown{
		Version:      1,
		Resources:    []string{},
		Instructions: strings.Join(instructions, " "),
	}
	for _, sku := range x402AgentPreAuthSkus(r.Context()) {
		resourceUrl, err := x402ResourceUrl(x402AgentRoutePrefix + sku.SkuId)
		if err != nil {
			continue
		}
		wellKnown.Resources = append(wellKnown.Resources, resourceUrl)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	body, err := json.Marshal(wellKnown)
	if err != nil {
		http.Error(w, "Could not encode the resources.", http.StatusInternalServerError)
		return
	}
	w.Write(body)
}

// The terms an MCP tool's payment required result quotes, declaring the
// Bazaar's discovery of the tool (type mcp; the indexer replays example as
// the tool's arguments). A listing-safe client is never quoted terms at all
// (mcp/listing_safe.go), so this reaches every other client only.
func X402WithMcpToolDiscovery(terms *X402Terms, toolName string, description string, inputSchema any, example any) *X402Terms {
	if 500 < len(description) {
		description = description[:500]
	}
	return x402WithExtension(terms, description, X402BazaarMcpExtension(toolName, inputSchema, example))
}
