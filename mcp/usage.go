package mcp

// The usage tool (sidecar DESIGN-MCP.md §51.12; D-AG-18; Q-AG-13, "Yes, counts
// only (Recommended)"; the catalog's `usage` row, served on the hosted MCP as
// a control-plane tool; AGENT-20).
//
// Per agent key per UTC day, counts only: bytes through the key's proxies and
// exits, enclave hours, model calls and their charges, searches, and
// purchases with their settlement ids, as GET /account/usage answers them
// (model.GetApiKeyUsage). Never a site, a destination, content, a DNS query or
// an address: no table behind it holds one. A token minted for an agent key
// sees that key's days alone; the network's own sign-in sees every key's.
//
// UsageToolHandler is the handler the catalog registers for its control-plane
// row (RegisterControlPlaneTool, catalog.go; the init below), which lists it
// with the catalog's definition only where config/<env>/mcp.yml's catalog
// gate is on. With the gate off the hosted MCP's list stays as it was.
//
// A curated store's client is told how many purchases a day had and nothing
// about them: what was sold, for how much and in which settlement is a price
// and an x402 term, which no result shows it (listing_safe.go; §51.25,
// R-AG-22, D-AG-28). What its usage was charged stays, since that bills the
// network's balance and is nothing to pay.
//
// usageToolDefinition is the same row's definition, for this package's tests;
// a listing-safe client's description names no payment.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// The catalog's `usage` row runs here, listed only behind the catalog gate.
func init() {
	RegisterControlPlaneTool("usage", UsageToolHandler)
}

const usageToolTitle = "Usage per key per day"

// The catalog's description (sidecar mcp/catalog.json, the `usage` row).
const usageToolDescription = "Usage per agent key per UTC day, counts only: bytes through its proxies and exits, enclave hours, model calls and their charges, searches, and purchases with their x402 settlement ids. Never sites, destinations, content, DNS queries or IP addresses."

// The same, for a listing-safe client: no payment named.
const usageToolListingSafeDescription = "Usage per agent key per UTC day, counts only: bytes through its proxies and exits, enclave hours, model calls and their charges, searches, and the number of purchases. Never sites, destinations, content, DNS queries or IP addresses."

// client-facing tool errors. Internal detail is logged, not sent.
const (
	MsgUsageError          = "Unable to read usage. Please try again later."
	MsgUsageOtherNetwork   = "This session acts on its own network only: leave network out, or name this network."
	MsgUsageKeyNotAnId     = "key is an agent key's id."
	MsgUsageArgumentLong   = "An argument is longer than it can be: key is an id, from and to are YYYY-MM-DD."
	MsgUsageArguments      = "usage takes key, from, to and network, each a string."
	MsgUsageFoundDays      = "Usage for %d key-days."
	MsgUsageFoundNoDays    = "No usage in this range."
	usageNetworkMaxLength  = 256
	usageArgumentMaxLength = 64
)

// One key's UTC day, as the tool answers it: ids as strings, counts and
// amounts only.
type UsageDay struct {
	Key           string  `json:"key"`
	Day           string  `json:"day"`
	ByteCount     int64   `json:"byte_count"`
	EnclaveHours  float64 `json:"enclave_hours"`
	ModelCalls    int64   `json:"model_calls"`
	ChargeUsd     float64 `json:"charge_usd"`
	Searches      int64   `json:"searches"`
	PurchaseCount int64   `json:"purchase_count"`
	// neither is there for a listing-safe client
	PurchaseUsd *float64         `json:"purchase_usd,omitempty"`
	Purchases   []*UsagePurchase `json:"purchases,omitempty"`
}

// One purchase of the day, by its settlement id.
type UsagePurchase struct {
	TransactionId string  `json:"transaction_id"`
	SkuId         string  `json:"sku_id"`
	AmountUsd     float64 `json:"amount_usd"`
}

// Structured output of the usage tool: an object, as the mcp spec requires.
type UsageResult struct {
	From string      `json:"from"`
	To   string      `json:"to"`
	Days []*UsageDay `json:"days"`
}

// The tool's answer of result: for a listing-safe client the purchases are
// counted, and nothing else is said of them.
func usageResultOf(result *model.GetApiKeyUsageResult, listingSafe bool) *UsageResult {
	out := &UsageResult{
		From: result.From,
		To:   result.To,
		Days: make([]*UsageDay, 0, len(result.Days)),
	}
	for _, day := range result.Days {
		usageDay := &UsageDay{
			Key:           day.ApiKeyId.String(),
			Day:           day.Day,
			ByteCount:     int64(day.ByteCount),
			EnclaveHours:  day.EnclaveHours,
			ModelCalls:    day.ModelCalls,
			ChargeUsd:     day.ChargeUsd,
			Searches:      day.Searches,
			PurchaseCount: day.PurchaseCount,
		}
		if !listingSafe {
			usageDay.PurchaseUsd = &day.PurchaseUsd
			for _, purchase := range day.Purchases {
				usageDay.Purchases = append(usageDay.Purchases, &UsagePurchase{
					TransactionId: purchase.TransactionId,
					SkuId:         purchase.SkuId,
					AmountUsd:     purchase.AmountUsd,
				})
			}
		}
		out.Days = append(out.Days, usageDay)
	}
	return out
}

// Input of the usage tool, as the catalog's input schema names it.
type UsageArgs struct {
	Key     string `json:"key,omitempty" jsonschema:"an agent key's id; omitted, the calling key's, or every key's for a role that sees charges"`
	From    string `json:"from,omitempty" jsonschema:"the first UTC day, YYYY-MM-DD"`
	To      string `json:"to,omitempty" jsonschema:"the last UTC day, YYYY-MM-DD"`
	Network string `json:"network,omitempty" jsonschema:"the network to act on, by id or name; omitted, the project's or the only one"`
}

// The catalog's input schema of the usage row (sidecar mcp/catalog.json).
var usageToolInputSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"from": map[string]any{"type": "string", "description": "the first UTC day, YYYY-MM-DD"},
		"key": map[string]any{
			"type":        "string",
			"description": "an agent key's id; omitted, the calling key's, or every key's for a role that sees charges",
		},
		"network": map[string]any{
			"type":        "string",
			"description": "the network to act on, by id or name; omitted, the project's or the only one",
		},
		"to": map[string]any{"type": "string", "description": "the last UTC day, YYYY-MM-DD"},
	},
	"additionalProperties": false,
}

// The usage row's definition: it reads only, and nothing outside URnetwork.
func usageToolDefinition(listingSafe bool) *mcpsdk.Tool {
	description := usageToolDescription
	if listingSafe {
		description = usageToolListingSafeDescription
	}
	return &mcpsdk.Tool{
		Name:        "usage",
		Title:       usageToolTitle,
		Description: description,
		InputSchema: usageToolInputSchema,
		Annotations: &mcpsdk.ToolAnnotations{
			Title:          usageToolTitle,
			ReadOnlyHint:   true,
			IdempotentHint: true,
			OpenWorldHint:  boolPtr(false),
		},
	}
}

// The usage row's handler, as the catalog takes a control-plane row's: the
// arguments the catalog's schema allows, the counts as structured content and
// mirrored as text.
func UsageToolHandler(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	args := UsageArgs{}
	if req.Params != nil && 0 < len(req.Params.Arguments) {
		decoder := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&args); err != nil {
			return usageErrorResult(MsgUsageArguments), nil
		}
	}
	result, out, err := usageTool(ctx, req, args)
	if err != nil {
		return nil, err
	}
	if out != nil {
		result.StructuredContent = out
	}
	return result, nil
}

// Whether network, as the caller named it, is the session's own network: its
// id or its name, or nothing (as proxy_create and proxy_release read it on the
// catalog's branch).
func usageNetworkIsOwn(clientSession *session.ClientSession, network string) bool {
	network = strings.TrimSpace(network)
	if network == "" || network == clientSession.ByJwt.NetworkId.String() {
		return true
	}
	if _, err := server.ParseId(network); err == nil {
		// another network's id
		return false
	}
	tokenNetwork := model.GetNetwork(clientSession)
	return tokenNetwork != nil && tokenNetwork.NetworkName == network
}

func usageTool(ctx context.Context, req *mcpsdk.CallToolRequest, args UsageArgs) (*mcpsdk.CallToolResult, *UsageResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpRead) {
		return insufficientScopeResult(oauth.ScopeMcpRead), nil, nil
	}
	if usageNetworkMaxLength < len(args.Network) || usageArgumentMaxLength < len(args.Key) ||
		usageArgumentMaxLength < len(args.From) || usageArgumentMaxLength < len(args.To) {
		return usageErrorResult(MsgUsageArgumentLong), nil, nil
	}

	clientSession, err := clientSessionFromToken(ctx, req)
	if err != nil {
		// auth errors are actionable by the caller, return as-is
		return nil, nil, err
	}
	defer clientSession.Cancel()

	if !usageNetworkIsOwn(clientSession, args.Network) {
		return usageErrorResult(MsgUsageOtherNetwork), nil, nil
	}
	usageArgs := &model.GetApiKeyUsageArgs{
		From: args.From,
		To:   args.To,
	}
	if key := strings.TrimSpace(args.Key); key != "" {
		apiKeyId, err := server.ParseId(key)
		if err != nil {
			return usageErrorResult(MsgUsageKeyNotAnId), nil, nil
		}
		usageArgs.ApiKeyId = &apiKeyId
	}

	result, err := model.GetApiKeyUsage(usageArgs, clientSession)
	if err != nil {
		glog.Infof("[mcp]usage error = %s\n", err)
		return nil, nil, errors.New(MsgUsageError)
	}
	if result.Error != nil {
		return usageErrorResult(result.Error.Message), nil, nil
	}

	out := usageResultOf(result, listingSafeContext(ctx))
	text := MsgUsageFoundNoDays
	if 0 < len(out.Days) {
		text = fmt.Sprintf(MsgUsageFoundDays, len(out.Days))
	}
	// mirror the structured output in the text, as providerLocations does
	outJson, err := json.Marshal(out)
	if err != nil {
		glog.Infof("[mcp]marshal usage error = %s\n", err)
		return nil, nil, errors.New(MsgUsageError)
	}
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: text},
			&mcpsdk.TextContent{Text: string(outJson)},
		},
	}, out, nil
}

// A refusal the caller can act on, as a tool error.
func usageErrorResult(message string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: message}},
	}
}
