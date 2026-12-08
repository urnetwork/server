package model

// Hermetic tests (no database) of the code of a redeem refused because the
// code is already redeemed: the refusal carries it beside its words, and the
// server's own reading of a refusal prefers it to the words.

import (
	"encoding/json"
	"strings"
	"testing"
)

// The refusal of a code already redeemed carries the code beside its words.
// Before, it carried the words alone ("Balance code already redeemed."), and
// every client matched them as text.
func TestRedeemedCodeRefusalCarriesItsCode(t *testing.T) {
	refusal := balanceCodeRedeemedRefusal()
	if refusal.Error == nil || refusal.Error.Code != RedeemErrorCodeAlreadyRedeemed || refusal.Error.Message != balanceCodeRedeemedMessage {
		t.Fatalf("refusal = %+v", refusal.Error)
	}
	b, err := json.Marshal(refusal)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"code":"already_redeemed"`) || !strings.Contains(string(b), `"message":"Balance code already redeemed."`) {
		t.Errorf("refusal json = %s", b)
	}
	// the other refusals keep no code
	for _, message := range []string{balanceCodeUnknownMessage, balanceCodeExpiredMessage, balanceCodeVoidedMessage} {
		if RedeemRefusedAsAlreadyRedeemed(&RedeemBalanceCodeError{Message: message}) {
			t.Errorf("%q reads as already redeemed", message)
		}
	}
}

// A refusal reads as already redeemed by its code, and by its words from a
// server before the code; another code is never read by the words.
func TestRedeemRefusedAsAlreadyRedeemed(t *testing.T) {
	cases := []struct {
		refusal *RedeemBalanceCodeError
		want    bool
	}{
		{&RedeemBalanceCodeError{Code: RedeemErrorCodeAlreadyRedeemed, Message: balanceCodeRedeemedMessage}, true},
		{&RedeemBalanceCodeError{Message: balanceCodeRedeemedMessage}, true},
		{&RedeemBalanceCodeError{Message: "BALANCE CODE ALREADY REDEEMED"}, true},
		{&RedeemBalanceCodeError{Code: GiftRedeemErrorCodeOwnGift, Message: "already redeemed somewhere"}, false},
		{&RedeemBalanceCodeError{Message: balanceCodeUnknownMessage}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := RedeemRefusedAsAlreadyRedeemed(c.refusal); got != c.want {
			t.Errorf("RedeemRefusedAsAlreadyRedeemed(%+v) = %t, want %t", c.refusal, got, c.want)
		}
	}
}
