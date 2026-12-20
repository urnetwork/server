package controller

// 402 before sign-in, and x402 discovery (owner 2026-12-18: "Yes, 402 before
// sign-in"; the marketplace report's step D2; sidecar DESIGN-MCP.md §51.5,
// §51.8; Q-AG-3).
//
// An agent with no account reaches the agents' skus at POST /x402/purchase
// (sku_id in the body; with no body, the Team month) and at
// POST /x402/agent/<sku> (one route per sku, as the Bazaar indexes a route per
// paid call):
//
//	no payment   402 with the sku's x402 terms, v2 in PAYMENT-REQUIRED and v1
//	             in the body, the v2 terms declaring the Bazaar's discovery
//	             extension and the service's metadata, a PNG icon among it
//	a payment    within the paid sign-ups' daily budget (refused before payment
//	             when it is reached), the payment settles; an agent-only network
//	             is made, bound to the paying wallet, once per settle
//	             transaction (model.CreateX402AgentNetwork); the sku is granted
//	             to it; and the answer carries its seedphrase and an agent key,
//	             once. A replay of the payment makes nothing and is refused 409,
//	             naming the network it made and no key
//
// Agents are offered the Team month, data packs and compute credit, never the
// Pro month (owner 2026-12-18: "agents don't buy UR pro. They buy teams with
// x402"); a further seat needs a signed-in Team. A signed-in caller is served
// as before. No OAuth client reaches these routes, so the listing-safe rule
// (oauth/listing_safe.go) holds where it applies, on the hosted MCP.
//
// GET /.well-known/x402 lists the agents' sku routes, with no sign-in, in the
// form x402scan reads (version 1, resources, instructions).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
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
// pack or compute credit.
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

// The agents' skus in catalog order, the Team month first.
func x402AgentPreAuthSkus() []*X402Sku {
	skus := []*X402Sku{}
	for _, kind := range []string{X402SkuKindTeam, X402SkuKindData, X402SkuKindComputeCredit} {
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
	// false when the grant failed after the payment settled: the reconciler
	// grants it from its record
	Granted        bool                      `json:"granted"`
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
	description := fmt.Sprintf(
		"%s by x402, for an agent. With no account, paying makes an agent-only URnetwork network and answers its agent key once.",
		sku.Description,
	)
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
		x402UnauthenticatedPurchase(w, r, purchase, resource)
		return
	}
	x402AuthenticatedPurchase(w, r, clientSession, purchase, resource)
}

// A purchase with no credential: quoted, or paid, making an agent-only
// network (the file header).
func x402UnauthenticatedPurchase(w http.ResponseWriter, r *http.Request, purchase *X402PurchaseArgs, resource string) {
	sku := X402SkuById(purchase.SkuId)
	if sku == nil {
		http.Error(w, fmt.Sprintf("Unknown x402 sku: %s.", purchase.SkuId), http.StatusBadRequest)
		return
	}
	if !x402AgentPreAuthSku(sku) {
		http.Error(w, "Without an account, x402 sells a Team month, data packs and compute credit. A further seat is bought by its Team signed in.", http.StatusBadRequest)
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
			fmt.Sprintf("payment required for %s; paying without an account makes an agent-only network and answers its key once", sku.SkuId),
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

	settled, err := x402SettlePayment(r.Context(), nil, payment, purchase, sku, resource)
	if err != nil {
		model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
		glog.Infof("[agent]x402 purchase without an account failed: %s\n", err)
		writeX402PurchaseError(w, err)
		return
	}
	// the money moved: what follows runs whatever the agent does
	ctx := context.WithoutCancel(r.Context())
	settleResponse := settled.settleResponse
	payer := settleResponse.Payer
	if payer == "" && settled.verifyResponse != nil {
		payer = settled.verifyResponse.Payer
	}

	network, replay, err := model.CreateX402AgentNetwork(ctx, settleResponse.Transaction, payer, settleResponse.Network, server.NowUtc())
	if replay {
		x402CountPayment(settled.prepared.version, "already_used")
		// a retried settlement is answered the network it made, and no second
		// key (§51.25): the key and the seedphrase were answered once
		replayAnswer := &x402AgentReplayResult{
			Error:  "This payment was used already: it made its network once, and the network's key was answered then.",
			Reason: "already_used",
		}
		if network != nil {
			replayAnswer.CreatedNetwork = &X402AgentPurchaseNetwork{
				NetworkId:   network.NetworkId,
				NetworkName: network.NetworkName,
				AgentOnly:   true,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(replayAnswer)
		return
	}
	if err != nil {
		glog.Errorf("[agent]SETTLED BUT NO NETWORK sku=%s tx=%s network=%s: %s\n", sku.SkuId, settleResponse.Transaction, settleResponse.Network, err)
		if recordErr := addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
			RunId:    server.NewId(),
			Store:    model.SubscriptionMarketX402,
			Action:   model.PaymentReconcileActionSettledNotGranted,
			Evidence: settleResponse.Transaction,
			Details:  x402SettledNotGrantedDetails(sku, settleResponse, err),
		}); recordErr != nil {
			glog.Errorf("[agent]settled payment %s could not be recorded: %s\n", settleResponse.Transaction, recordErr)
		}
		http.Error(w, fmt.Sprintf(
			"The payment settled (transaction %s on %s) but no network was made. Do not pay again: write to support@ur.io with the transaction.",
			settleResponse.Transaction, settleResponse.Network,
		), http.StatusBadGateway)
		return
	}

	answer := &X402AgentPurchaseResult{
		CreatedNetwork: &X402AgentPurchaseNetwork{
			NetworkId:   network.NetworkId,
			NetworkName: network.NetworkName,
			AgentOnly:   true,
		},
		Seedphrase: network.Seedphrase,
		NextStep:   "Keep the api_key and the seedphrase: neither is shown again. Sign in with the key as Authorization: Bearer <api_key>, or exchange it at /oauth/token (grant_type client_credentials, client_id urn_agent_<api_key_id>) for the hosted MCP.",
	}
	result, err := x402GrantSettledPayment(ctx, network.NetworkId, purchase, settled)
	if err != nil {
		// recorded for the reconciler by the grant; the network stands
		glog.Errorf("[agent]x402 network %s: the grant of %s failed after settlement: %s\n", network.NetworkId, sku.SkuId, err)
		result = &X402PurchaseResult{
			SkuId:       sku.SkuId,
			Kind:        sku.Kind,
			Transaction: settleResponse.Transaction,
			Network:     settleResponse.Network,
			Payer:       payer,
			X402Version: settled.prepared.version,
		}
	} else {
		answer.Granted = true
	}
	answer.X402PurchaseResult = result

	apiKeyId, apiKey, err := model.CreateAgentKeyForNetwork(ctx, network.NetworkId, "x402", nil)
	if err != nil {
		glog.Errorf("[agent]x402 network %s: its key was not minted: %s\n", network.NetworkId, err)
		answer.NextStep = "The network was made and its key was not: sign in with the seedphrase and mint a key at POST /account/api-key. Keep the seedphrase: it is not shown again."
	} else {
		answer.ApiKeyId = apiKeyId.String()
		answer.ApiKey = apiKey
	}
	// the day's free data, as every new network gets it
	server.HandleError(func() {
		AddRefreshTransferBalance(ctx, network.NetworkId)
	}, func(err error) {
		glog.Errorf("[agent]x402 network %s: the day's free data: %s\n", network.NetworkId, err)
	})

	writeX402Settlement(w, settled.prepared.version, x402SettlementFor(settled.prepared.version, settleResponse, settleResponse.Network, payer))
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
	wellKnown := &X402WellKnown{
		Version:   1,
		Resources: []string{},
		Instructions: strings.Join([]string{
			"URnetwork sells agents a Team month, data packs and compute credit over x402, chain-neutral.",
			"POST a resource with no account to be quoted its terms (402); pay them, and the answer makes an agent-only network and gives its agent key once.",
			"Signed in (Authorization: Bearer <agent key>), the same routes buy for that network. GET /x402/skus lists every sku and price.",
		}, " "),
	}
	for _, sku := range x402AgentPreAuthSkus() {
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
