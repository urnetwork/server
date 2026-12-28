package mcp

// Listing-safe mode on the hosted MCP (owner 2026-12-18: "Yes, build
// listing-safe mode"; oauth/listing_safe.go has the why and the allowlist).
//
// A request whose access token was issued to a curated store's OAuth client
// is served a server of its own (newMcpHandlerFuncFor): the same tools by the
// same names, whose instructions, descriptions, input and output schemas name
// no payment, and whose results carry no x402 terms and no price. fetch takes
// no payment from such a client, and when the network's plan refuses another
// egress it says so in plain words and points to ur.io. The usage it causes
// bills the signed-in network as any client's does. Every other client keeps
// x402 and the inline 402 (sidecar DESIGN-MCP.md §51.8).
//
// fetch's openWorldHint is true for both (tools.go), as the stores ask of a
// tool that reaches arbitrary sites.

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// Whether the request's access token was issued to a listing-safe client.
func listingSafeContext(ctx context.Context) bool {
	tokenInfo := auth.TokenInfoFromContext(ctx)
	if tokenInfo == nil {
		return false
	}
	clientId, _ := tokenInfo.Extra["client_id"].(string)
	return oauth.ListingSafeClient(clientId)
}

// The fetch input fields and output fields that carry a payment or its terms.
var (
	listingSafeFetchInputFields  = []string{"payment"}
	listingSafeFetchOutputFields = []string{"x402Version", "error", "resource", "accepts", "payment_required", "extensions"}
)

// fetch as a listing-safe client sees it: the payment line gone from its
// description, and the payment fields gone from its schemas. A schema that
// cannot be derived leaves the tool to the sdk's, and the result still
// carries no terms (listingSafeFetchShortResult).
func listingSafeFetchTool(tool *mcpsdk.Tool) {
	lines := []string{}
	for _, line := range strings.Split(tool.Description, "\n") {
		if strings.HasPrefix(line, "- payment_required") {
			continue
		}
		lines = append(lines, line)
	}
	tool.Description = strings.Join(lines, "\n") +
		"\n\nWhen the network's plan does not cover another egress, the result says so; the network's owner adds balance or a plan at https://ur.io."

	if input, err := jsonschema.For[FetchArgs](&jsonschema.ForOptions{}); err == nil {
		for _, field := range listingSafeFetchInputFields {
			delete(input.Properties, field)
		}
		tool.InputSchema = input
	} else {
		glog.Errorf("[mcp]listing-safe fetch input schema: %s\n", err)
	}
	if output, err := jsonschema.For[FetchResult](&jsonschema.ForOptions{}); err == nil {
		for _, field := range listingSafeFetchOutputFields {
			delete(output.Properties, field)
		}
		tool.OutputSchema = output
	} else {
		glog.Errorf("[mcp]listing-safe fetch output schema: %s\n", err)
	}
}

// A row of the catalog as a listing-safe client sees it: buy's argument and
// usage's description name no way of paying.
func listingSafeCatalogTool(tool *mcpsdk.Tool) {
	switch tool.Name {
	case "buy":
		if input, ok := tool.InputSchema.(*jsonschema.Schema); ok && input.Properties["sku"] != nil {
			input.Properties["sku"].Description = "what to buy"
		}
	case "usage":
		tool.Description = usageToolListingSafeDescription
	}
}

// The enclave tools' output for a listing-safe client: without the Team
// plan's offer, whose result it is not given either (enclaveTools.create).
func listingSafeEnclaveOutputSchema() *jsonschema.Schema {
	output, err := jsonschema.For[EnclaveResult](&jsonschema.ForOptions{})
	if err != nil {
		// the sdk derives the same schema for every other client
		panic(fmt.Sprintf("[mcp]listing-safe enclave output schema: %s", err))
	}
	delete(output.Properties, "team")
	return output
}

// The instructions without the payment item: the numbered list's fourth
// item, the x402 retry, becomes the plain statement.
func mcpListingSafeInstructions() string {
	lines := []string{}
	for _, line := range strings.Split(McpInstructions, "\n") {
		if strings.HasPrefix(line, "4. payment_required") {
			lines = append(lines, "4. When the network's plan does not cover another egress, the result says so in plain words; the network's owner adds balance or a plan at https://ur.io, and the call can then be made again.")
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// A plan limit, for a listing-safe client: the refusal in plain words, with
// where to add balance, and no terms, price or payment step.
func listingSafeFetchShortResult(upgrade *upgradeRequired) (*mcpsdk.CallToolResult, *FetchResult, error) {
	message := upgrade.message
	if message == "" {
		message = MsgFetchUpgradeRequired
	}
	nextStep := "Reuse an existing signed_proxy_id, or ask the network's owner to add balance or a plan for it at https://ur.io, then call again."
	if upgrade.reason == model.ReasonProxyProRequired {
		message, nextStep = proRequiredAnswer(true)
	}
	out := &FetchResult{
		Resources: []*FetchResourceEntry{},
		Reason:    upgrade.reason,
		NextStep:  nextStep,
	}
	return withStructuredOutput(&mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: message},
			&mcpsdk.TextContent{Text: out.NextStep},
		},
	}, out), out, nil
}
