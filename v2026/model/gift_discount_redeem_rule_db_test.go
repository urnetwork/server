package model

// Discounted gift packs' redeem rule against the database
// (gift_discount_redeem_rule.go): a pack's gift is refused for its buyer and
// for a network issued the welcome offer, with nothing consumed, and is
// redeemed by another network; a single gift at full price and a pack sold
// before the rule are redeemed by their buyer as before. Needs the test
// database (server.DefaultTestEnv).

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func TestRedeemDiscountedGiftPackRule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()

		buyer := giftTestNetwork(t, ctx, "synthetic-gift-pack-buyer")
		other := giftTestNetwork(t, ctx, "synthetic-gift-pack-other")
		offered := giftTestNetwork(t, ctx, "synthetic-gift-pack-offered")
		if _, created, err := IssueOnboardingOffer(ctx, &IssueOnboardingOfferArgs{
			NetworkId:  offered,
			IssuedBy:   OnboardingOfferIssuedByEmail,
			Surface:    OnboardingOfferSurfaceEmailLink,
			Tier:       "standard",
			PercentOff: 25,
			MonthsFree: 3,
			Validity:   5 * 24 * time.Hour,
		}); err != nil || !created {
			t.Fatalf("issue the welcome offer: created %t, err %v", created, err)
		}

		refused := func(name string, networkId server.Id, secret string, code string) {
			t.Helper()
			result := giftTestRedeem(t, ctx, networkId, secret)
			if result.Error == nil || result.Error.Code != code || result.Pro != nil || result.TransferBalance != nil || result.gift != nil {
				t.Fatalf("%s: redeem answered %+v %+v", name, result, result.Error)
			}
		}

		// a pack of 2 at the pack price: the rule is stored with the order
		pack, packCodes := giftTestCodes(t, ctx, 2, &buyer)
		if !pack.DiscountRedeemRule || !GetGiftOrder(ctx, pack.GiftOrderId).DiscountRedeemRule {
			t.Fatalf("a pack of 2 at %d cents is stored without the rule", pack.UnitPriceCents)
		}
		refused("the buyer", buyer, packCodes[0].Secret, GiftRedeemErrorCodeOwnGift)
		refused("a welcome offer network", offered, packCodes[0].Secret, GiftRedeemErrorCodeWelcomeOffer)
		// nothing consumed: the code is still unredeemed, and neither network is Pro
		if listed := GetGiftOrderCodes(ctx, pack.GiftOrderId); listed[0].Redeemed || IsProNetwork(ctx, buyer) || IsProNetwork(ctx, offered) {
			t.Fatalf("a refused redemption consumed the code or granted Pro: %+v", listed[0])
		}
		// another network redeems it
		if result := giftTestRedeem(t, ctx, other, packCodes[0].Secret); result.Error != nil || result.Pro == nil {
			t.Fatalf("another network: %+v %+v", result, result.Error)
		}

		// a single gift at full price: the buyer redeems it as before
		single, singleCodes := giftTestCodes(t, ctx, 1, &buyer)
		if single.DiscountRedeemRule {
			t.Fatalf("a single gift at full price is stored with the rule")
		}
		if result := giftTestRedeem(t, ctx, buyer, singleCodes[0].Secret); result.Error != nil || result.Pro == nil {
			t.Fatalf("the buyer's single gift: %+v %+v", result, result.Error)
		}

		// a pack sold before the rule keeps its terms
		earlier, earlierCodes := giftTestCodes(t, ctx, 2, &buyer)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE gift_order SET discount_redeem_rule = false WHERE gift_order_id = $1`,
				earlier.GiftOrderId,
			))
		})
		if result := giftTestRedeem(t, ctx, offered, earlierCodes[0].Secret); result.Error != nil || result.Pro == nil {
			t.Fatalf("a pack sold before the rule, a welcome offer network: %+v %+v", result, result.Error)
		}
	})
}
