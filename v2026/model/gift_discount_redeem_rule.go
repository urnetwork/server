package model

// Discounted gift packs may not be redeemed by their buyer, or by a network
// that was issued the welcome offer (owner, 2026-11-30: "No self-redeem of
// discounted gifts").
//
// Gift years sold in a pack cost less than a single gift: 2 and more at
// $29.99 (25% off), 5 and more at $23.99 (40% off; pro.yml gift.tiers). The
// onboarding plan's binding rule (mmm/onboarding/PLAN.md, the welcome offer's
// "Binding rule", written for the UK DMCC Act) says that no offer may equal
// or beat 25% off a first year for a network that was issued the welcome
// offer. A buyer who redeemed their own discounted pack, or handed it to a
// network that got the welcome offer, would get exactly that.
//
// So an order whose gifts sell below a single gift's price is stored with
// discount_redeem_rule (CreateGiftOrder), and a code of such an order is
// refused, with nothing consumed, when it is redeemed by:
//
//   - the network that bought it: the order's signed-in buyer (its
//     referrer_network_id, which each of its codes carries). A pack bought
//     without signing in names no buyer, so only the second check applies.
//   - a network that was issued the welcome offer (network_onboarding_offer),
//     whether or not it used it.
//
// Every other network redeems the code as before. A single gift at full price
// has no rule. Orders sold before the rule existed keep their terms: their
// column reads false (server gift_discount_redeem_rule_schema.go).

import (
	"context"

	"github.com/urnetwork/server/v2026"
)

// The codes of a refused redemption of a discounted pack's gift
// (RedeemBalanceCodeError.Code). Clients show their own words for them
// (localizations gift_redeem_error_own_gift and
// gift_redeem_error_welcome_offer) and fall back to the message.
const (
	// the network that bought the pack
	GiftRedeemErrorCodeOwnGift = "gift_own_gift"
	// a network that was issued the welcome offer
	GiftRedeemErrorCodeWelcomeOffer = "gift_welcome_offer"
)

// The messages of the refusals, beside their codes.
const (
	giftRedeemOwnGiftMessage      = "This gift can't be redeemed by the account that bought it. Share it with someone else."
	giftRedeemWelcomeOfferMessage = "This discounted gift can't be redeemed by an account that already got the welcome offer. Share it with someone else."
)

// giftOrderDiscountRedeemRule reports whether an order whose gifts sell at
// unitPriceCents follows the rule: below a single gift's price
// (singlePriceCents). A configuration with no single price has no discount to
// judge, so no order follows it.
func giftOrderDiscountRedeemRule(unitPriceCents int64, singlePriceCents int64) bool {
	return 0 < singlePriceCents && unitPriceCents < singlePriceCents
}

// giftDiscountRedeemRefusal is the refusal of a redemption of a code whose
// order follows the rule (rule), by networkId, or nil when the redemption
// goes ahead. buyerNetworkId is the order's signed-in buyer, nil when the pack
// was bought without signing in; welcomeOfferIssued reports whether networkId
// was issued the welcome offer, read only when it is asked.
func giftDiscountRedeemRefusal(
	rule bool,
	buyerNetworkId *server.Id,
	networkId server.Id,
	welcomeOfferIssued func() bool,
) *RedeemBalanceCodeError {
	if !rule {
		return nil
	}
	if buyerNetworkId != nil && *buyerNetworkId == networkId {
		return &RedeemBalanceCodeError{
			Code:    GiftRedeemErrorCodeOwnGift,
			Message: giftRedeemOwnGiftMessage,
		}
	}
	if welcomeOfferIssued() {
		return &RedeemBalanceCodeError{
			Code:    GiftRedeemErrorCodeWelcomeOffer,
			Message: giftRedeemWelcomeOfferMessage,
		}
	}
	return nil
}

// networkWelcomeOfferIssuedInTx reports whether the network was issued the
// welcome offer, used or not.
func networkWelcomeOfferIssuedInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (issued bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network_onboarding_offer WHERE network_id = $1)`,
		networkId,
	).Scan(&issued))
	return
}
