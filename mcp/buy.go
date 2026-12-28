package mcp

// The catalog's `buy` row, asked here. No tool pays: a person pays in an app
// of theirs or on ur.io, where they see the price and approve it, and an
// agent-only network's agent pays with its own wallet at the x402 purchase
// path, which asks for the payment itself. So `buy` says where, and takes no
// payment.

import (
	"context"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

func init() {
	RegisterControlPlaneTool("buy", buyToolHandler)
}

const (
	MsgBuyPerson = "Nothing is bought through a tool, and nothing was bought. " +
		"The person buys it themself, where they see the price first: in URnetwork, under Account, Plan, or at https://ur.io/app. " +
		"Tell them what you need it for."
	MsgBuyAgent = "Nothing is bought through a tool, and nothing was bought. " +
		"GET https://api.bringyour.com/x402/skus lists what this network can buy, and the purchase path there answers 402 with the terms that your own wallet pays."
	// an agent-only network's, for a listing-safe client (listing_safe.go)
	MsgBuyListingSafe = "Nothing is bought through a tool, and nothing was bought. " +
		"The network's owner adds balance or a plan for it at https://ur.io."
)

func buyToolHandler(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpRead) {
		return insufficientScopeResult(oauth.ScopeMcpRead), nil
	}
	message := MsgBuyPerson
	if networkId, _, err := enclaveCaller(ctx); err == nil {
		server.HandleError(func() {
			if model.IsAgentOnlyNetwork(ctx, networkId) {
				message = MsgBuyAgent
				if listingSafeContext(ctx) {
					message = MsgBuyListingSafe
				}
			}
		})
	}
	return privateToolError(message), nil
}
