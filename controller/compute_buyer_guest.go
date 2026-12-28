package controller

// Compute isn't sold to a network with no login method: its plans, credits and
// pay as you go through Stripe Checkout (POST /compute/checkout and
// /compute/paygo, whose mount in the api reads ComputeBuyerIsGuest), and its
// credits by crypto or x402. What compute runs and stores is reached by signing
// in, so the person adds a sign-in first. Every other purchase takes a guest's
// payment and asks for the sign-in after it (purchase_guest.go).

import (
	"context"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The network has no login method; add one (AddAuth) before buying compute.
const PurchaseErrorCodeGuestSignInRequired = "guest_sign_in_required"

const purchaseGuestSignInRequiredMessage = "Add a sign-in to your account before buying a plan."

// The auth-method lookup, model.HasAnyAuthMethod. Replaceable only by hermetic
// tests, which answer the lookup without a database. Production never mutates
// it.
var purchaseHasAnyAuthMethod func(ctx context.Context, userId server.Id) bool = model.HasAnyAuthMethod

// Whether the person who buys compute has no sign-in, which the compute routes
// refuse with PurchaseErrorCodeGuestSignInRequired.
func ComputeBuyerIsGuest(clientSession *session.ClientSession) bool {
	if !isGuestNetwork(clientSession, purchaseHasAnyAuthMethod) {
		return false
	}
	if glog.V(1) {
		glog.Infof("[sub]refused a compute purchase for guest network %s\n", clientSession.ByJwt.NetworkId)
	}
	return true
}

// The refusal of a guest's x402 payment for compute credits, before anything is
// verified or settled: nil when the caller's network has a sign-in, else a 403
// with the message and code.
func x402RefuseComputeGuest(clientSession *session.ClientSession) error {
	if !ComputeBuyerIsGuest(clientSession) {
		return nil
	}
	return &X402PaymentError{
		Status:  http.StatusForbidden,
		Message: purchaseGuestSignInRequiredMessage,
		Reason:  PurchaseErrorCodeGuestSignInRequired,
	}
}
