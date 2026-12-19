package handlers

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// Selling URnetwork Pro gift codes (controller/gift_checkout_controller.go,
// mmm/GIFTOFPRIVACY.md §10.2). Every route but the Gamma purchase is public;
// the card and coin purchases take an optional sign-in, which only
// `referral_credit` reads. The Gamma purchase is paid from the signed-in
// network's deposit, so it needs a bearer, as POST /pay/gamma/intent does, and
// so does the read of the account's gift orders paid with Gamma; its cancel
// takes the order's token, as the order's status does, or, without one, the
// bearer of the account that pays the order.

// GiftConfig is GET /pay/gift/config: whether gifts are sold, the tiers and
// the coins.
func GiftConfig(w http.ResponseWriter, r *http.Request) {
	router.WrapNoAuth(controller.GiftConfig, w, r)
}

// GiftCheckout is POST /pay/gift/checkout: an order paid by card through
// Stripe Checkout, embedded or hosted.
func GiftCheckout(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.GiftCheckout, w, r)
}

// GiftCryptoIntent is POST /pay/gift/crypto-intent: an order paid with a
// coin, through the crypto invoice the site's CryptoPayPanel renders.
func GiftCryptoIntent(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuth(controller.GiftCryptoIntent, w, r)
}

// GiftGammaIntent is POST /pay/gift/gamma-intent: an order paid with Gamma,
// from the signed-in network's deposit hotkey. A bearer is required, as for
// POST /pay/gamma/intent (controller/gift_gamma_controller.go).
func GiftGammaIntent(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.GiftGammaIntent, w, r)
}

// GiftGammaOrders is GET /pay/gift/gamma-orders: the signed-in network's gift
// orders paid with Gamma that can still be charged, are being charged, or were
// paid, for the gift dialog's re-check of an order whose answer it never got
// (controller/gift_gamma_controller.go). A bearer is required, and the route
// is App admin, as POST /pay/gift/gamma-intent is: an Embed network's client
// token is refused with 403 before this handler.
func GiftGammaOrders(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GiftGammaOrders, w, r, func(_ *session.ClientSession, _ *controller.GiftGammaOrdersResult) bool {
		// it carries the buyer's masked address and changes as an order is
		// paid: never cached
		w.Header().Set("Cache-Control", "no-store")
		return false
	})
}

// GiftGammaCancel is POST /pay/gift/gamma-cancel: the order's Gamma purchase
// voided, for "pay another way". {order_id, token}: the token travels in the
// body, as for POST /pay/gift/order, and no bearer is read. {order_id} with no
// token: the bearer of the account whose deposit pays the order, authenticated
// as POST /pay/gift/gamma-intent's is (a bearer that does not verify is 401,
// an Embed network's client token is 403), for an app that has no token
// (controller/gift_gamma_controller.go).
func GiftGammaCancel(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuthWhen(controller.GiftGammaCancelBySignIn, controller.GiftGammaCancel, w, r, func(_ *session.ClientSession, _ *controller.GiftGammaCancelResult) bool {
		w.Header().Set("Cache-Control", "no-store")
		return false
	})
}

// GiftOrder is POST /pay/gift/order {order_id, token}: the order's status,
// 404 for a token that does not open it. The token travels in the body, never
// in the url, where it would land in access logs.
func GiftOrder(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.GiftOrderStatus, w, r, func(_ *session.ClientSession, _ *controller.GiftOrderStatusResult) bool {
		// it carries the buyer's masked address and changes as the order is
		// paid: never cached
		w.Header().Set("Cache-Control", "no-store")
		return false
	})
}

// GiftCardsPdf is POST /pay/gift/cards.pdf {order_id, token}: every card of
// the order, one per page, as a download (the dialog saves it as a Blob). 404
// until the cards are rendered.
func GiftCardsPdf(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.GiftCardsPdf, w, r, func(_ *session.ClientSession, result *controller.GiftCardsPdfResult) bool {
		writeGiftCardsPdf(w, result)
		return true
	})
}

// writeGiftCardsPdf writes the cards as a download. The cards carry the
// codes, so nothing may keep a copy.
func writeGiftCardsPdf(w http.ResponseWriter, result *controller.GiftCardsPdfResult) {
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", controller.GiftCardsPdfFileName))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(result.Pdf)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(result.Pdf)
}

// GiftCheckCode is POST /pay/gift/check-code: a code's kind and status
// without a sign-in, for ur.io/redeem.
func GiftCheckCode(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.GiftCheckCode, w, r)
}
