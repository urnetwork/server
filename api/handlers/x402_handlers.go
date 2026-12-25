package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
)

// x402 is a header protocol: the signed payment arrives in `PAYMENT-SIGNATURE`
// (x402 v2) or `X-PAYMENT` (v1), and the "not paid yet" answer is a 402 status
// carrying the payment terms in its `PAYMENT-REQUIRED` header (v2) and body (v1).
// So these are raw handlers rather than the usual router.Wrap* impls, which own
// the status code and cannot see request headers.

// X402Skus lists what an agent can buy and for how much.
func X402Skus(w http.ResponseWriter, r *http.Request) {
	controller.X402SkusHandler(w, r)
}

// X402Purchase quotes payment terms (402) or settles a signed payment and
// grants, in the payment's protocol version.
func X402Purchase(w http.ResponseWriter, r *http.Request) {
	controller.X402PurchaseHandler(w, r)
}

// The device's x402 purchase, compute credits for its own network only.
func X402ComputeCredits(w http.ResponseWriter, r *http.Request) {
	controller.X402ComputeCreditsHandler(w, r)
}

// X402AgentPurchase quotes or settles one agent sku at /x402/agent/<sku>,
// signed in or not (controller/x402_agent_purchase.go).
func X402AgentPurchase(w http.ResponseWriter, r *http.Request) {
	controller.X402AgentPurchaseHandler(w, r)
}

// X402WellKnown lists the agents' sku routes at /.well-known/x402, with no
// sign-in.
func X402WellKnown(w http.ResponseWriter, r *http.Request) {
	controller.X402WellKnownHandler(w, r)
}
