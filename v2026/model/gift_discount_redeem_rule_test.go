package model

// Hermetic tests (no database) of discounted gift packs' redeem rule
// (gift_discount_redeem_rule.go): which orders follow it, which redemptions
// it refuses and with what, and that a gift with no rule is never refused.

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A pack below a single gift's price follows the rule; a single gift at full
// price, and an order with no single price to judge by, do not.
func TestGiftOrderDiscountRedeemRule(t *testing.T) {
	single := Testing_GiftConfig().UnitPriceCents(1)
	cases := []struct {
		unitPriceCents   int64
		singlePriceCents int64
		want             bool
	}{
		{Testing_GiftConfig().UnitPriceCents(2), single, true},
		{Testing_GiftConfig().UnitPriceCents(5), single, true},
		{Testing_GiftConfig().UnitPriceCents(20), single, true},
		{Testing_GiftConfig().UnitPriceCents(1), single, false},
		{2999, 0, false},
	}
	for _, c := range cases {
		if got := giftOrderDiscountRedeemRule(c.unitPriceCents, c.singlePriceCents); got != c.want {
			t.Errorf("unit price %d against %d: %t, want %t", c.unitPriceCents, c.singlePriceCents, got, c.want)
		}
	}
}

// The buyer's network is refused, a network issued the welcome offer is
// refused, any other network is accepted, and a gift with no rule (a single
// gift at full price, or a pack sold before the rule) is accepted whoever
// redeems it. The welcome offer is read only when it decides.
func TestGiftDiscountRedeemRefusal(t *testing.T) {
	buyer := server.NewId()
	other := server.NewId()
	offered := server.NewId()
	reads := 0
	issued := func(networkId server.Id) func() bool {
		return func() bool {
			reads += 1
			return networkId == offered
		}
	}

	refusal := giftDiscountRedeemRefusal(true, &buyer, buyer, issued(buyer))
	if refusal == nil || refusal.Code != GiftRedeemErrorCodeOwnGift || refusal.Message != "This gift can't be redeemed by the account that bought it. Share it with someone else." {
		t.Fatalf("the buyer: %+v", refusal)
	}
	if reads != 0 {
		t.Fatalf("the buyer's refusal read the welcome offer")
	}
	refusal = giftDiscountRedeemRefusal(true, &buyer, offered, issued(offered))
	if refusal == nil || refusal.Code != GiftRedeemErrorCodeWelcomeOffer || refusal.Message != "This discounted gift can't be redeemed by an account that already got the welcome offer. Share it with someone else." {
		t.Fatalf("a welcome offer network: %+v", refusal)
	}
	if refusal := giftDiscountRedeemRefusal(true, &buyer, other, issued(other)); refusal != nil {
		t.Fatalf("another network was refused: %+v", refusal)
	}
	// a pack bought without signing in names no buyer: only the welcome offer
	// refuses
	if refusal := giftDiscountRedeemRefusal(true, nil, other, issued(other)); refusal != nil {
		t.Fatalf("a buyer unknown, another network: %+v", refusal)
	}
	if refusal := giftDiscountRedeemRefusal(true, nil, offered, issued(offered)); refusal == nil || refusal.Code != GiftRedeemErrorCodeWelcomeOffer {
		t.Fatalf("a buyer unknown, a welcome offer network: %+v", refusal)
	}
	// no rule: a single gift at full price, or a pack sold before the rule
	readsBefore := reads
	for _, networkId := range []server.Id{buyer, offered, other} {
		if refusal := giftDiscountRedeemRefusal(false, &buyer, networkId, issued(networkId)); refusal != nil {
			t.Fatalf("a gift with no rule was refused: %+v", refusal)
		}
	}
	if reads != readsBefore {
		t.Fatalf("a gift with no rule read the welcome offer")
	}
}

// What the apps read: the refusal's code beside its message, and no code on
// the refusals that have none.
func TestGiftDiscountRedeemRefusalJson(t *testing.T) {
	buyer := server.NewId()
	data, err := json.Marshal(&RedeemBalanceCodeResult{Error: giftDiscountRedeemRefusal(true, &buyer, buyer, func() bool { return false })})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"error":{"code":"gift_own_gift","message":"This gift can't be redeemed by the account that bought it. Share it with someone else."}}`
	if string(data) != want {
		t.Fatalf("refusal json = %s\nwant %s", data, want)
	}
	data, _ = json.Marshal(&RedeemBalanceCodeError{Message: balanceCodeRedeemedMessage})
	if string(data) != `{"message":"Balance code already redeemed."}` {
		t.Fatalf("a refusal with no code = %s", data)
	}
}
