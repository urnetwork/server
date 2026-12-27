package api

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
)

// The existing invoice controller applies the guest, sales and billing limits.
var computeApiInvoice = controller.CreateCryptoPaymentIntent

// Only a presently admitted member device on this network can start the
// invoice, or the person's own sign-in where the network keeps its own storage
// and api knows no device's member. A request never authorizes a spend or a
// broker purchase.
func computeApiBindInvoice(client *session.ClientSession, caller *handler.ComputeApiCaller) {
	jwt := client.ByJwt
	if jwt == nil || client.ApiKeyAuthenticated || jwt.ApiKeyId != nil || client.UnsignedIdentity ||
		jwt.GuestMode || jwt.LagGuest ||
		caller.MemberId == nil || caller.NetworkId != jwt.NetworkId || !caller.MayBuy() {
		return
	}
	device := jwt.ClientId != nil && caller.Credential == handler.ComputeApiCredentialSidecar
	person := jwt.ClientId == nil && caller.Credential == handler.ComputeApiCredentialNetwork && caller.Community
	if !device && !person {
		return
	}
	caller.CryptoInvoice = computeApiCryptoInvoice(client)
}

// Opens an invoice of compute credits for client's network.
func computeApiCryptoInvoice(client *session.ClientSession) func(asset string, quantity int64) (*sidecar.ComputeInvoice, error) {
	return func(asset string, quantity int64) (*sidecar.ComputeInvoice, error) {
		result, err := computeApiInvoice(&controller.CreateCryptoPaymentIntentArgs{
			Asset: asset, ItemId: controller.CryptoItemComputeCredits, Quantity: quantity,
		}, client)
		if err != nil || result == nil {
			return nil, &handler.ComputeApiRefusal{Status: http.StatusServiceUnavailable, Code: handler.ComputeApiRefusalUnavailable}
		}
		if result.Error != nil {
			// past a limit, the most that works now is told with it
			return nil, &handler.ComputeApiRefusal{
				Status: http.StatusBadRequest, Code: result.Error.Code,
				MaxNanoUsd: result.Error.MaxQuantity * model.DefaultComputeLedgerSettings().CreditStepNanoUsd,
			}
		}
		if result.Asset != asset || result.ItemId != controller.CryptoItemComputeCredits || result.Quantity != quantity ||
			result.ExpiresAt == nil || result.ExpiresAt.IsZero() || result.Network == "" || result.NetworkWarning == "" ||
			result.Amount == "" || result.Address == "" || result.IntentId == "" {
			return nil, &handler.ComputeApiRefusal{Status: http.StatusServiceUnavailable, Code: handler.ComputeApiRefusalUnavailable}
		}
		return &sidecar.ComputeInvoice{
			IntentId: result.IntentId, Asset: asset, Quantity: quantity, Network: result.Network, NetworkWarning: result.NetworkWarning,
			Address: result.Address, Amount: result.Amount, Memo: result.Memo, Uri: result.Uri, ExpiresAt: *result.ExpiresAt,
		}, nil
	}
}
