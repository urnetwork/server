package controller

// The earnings email's share and SN25α for a share under one basis point. A
// settlement v2 share is rounded down to whole basis points
// (stLedgerV2ShareBps), so a network with under 0.01% of an epoch has share
// 0 beside its amount. The email showed it as "0.00%", and an amount under
// 0.0001 α as "0.0000 SN25α", so a paid epoch read as unpaid.

import (
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/urnetwork/server/v2026"
)

// A share of 0.00004 of an epoch (0.4 basis points, which the ledger reader
// rounds to 0) reads "<0.01%" in the email, with its amount; an amount under
// 0.0001 α reads its exact digits.
func TestEpochEarningsEmailSubBasisPointShareReadsAsPaid(t *testing.T) {
	// 0.04 α of a 1,000 α epoch
	amount := uint256.NewInt(40_000_000)
	total := uint256.NewInt(1_000_000_000_000)
	shareBps := stLedgerV2ShareBps(amount, total)
	if shareBps != 0 {
		t.Fatalf("share = %d bps, want 0", shareBps)
	}
	template := &EpochEarningsTemplate{Epoch: 8, Points: 336, ShareBps: shareBps, HasWallet: true, UnclaimedRao: amount.ToBig(), EpochEnd: server.NowUtc()}
	if got := template.SharePercent(); got != "<0.01%" {
		t.Fatalf("share = %q, want <0.01%%", got)
	}
	if got := template.AlphaText(); got != "0.0400 SN25α" {
		t.Fatalf("alpha = %q, want 0.0400 SN25α", got)
	}
	_, bodyHtml, bodyText, err := RenderEmailTemplate(template)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodyText, "Share of current block: <0.01%") || !strings.Contains(bodyHtml, "&lt;0.01%") {
		t.Fatalf("email shows no share under 0.01%%:\n%s\n%s", bodyText, bodyHtml)
	}
	for _, body := range []string{bodyHtml, bodyText} {
		if strings.Contains(body, "0.00%") || !strings.Contains(body, "0.0400 SN25α") {
			t.Fatalf("email reads the paid epoch as 0:\n%s", body)
		}
	}

	// 0.00004 α, under four decimals
	template.UnclaimedRao = big.NewInt(40_000)
	if got := template.AlphaText(); got != "0.00004 SN25α" {
		t.Fatalf("alpha = %q, want 0.00004 SN25α", got)
	}
	_, bodyHtml, bodyText, err = RenderEmailTemplate(template)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{bodyHtml, bodyText} {
		if strings.Contains(body, "0.0000 SN25α") || !strings.Contains(body, "0.00004 SN25α") {
			t.Fatalf("email reads the paid amount as 0:\n%s", body)
		}
	}
}

// Zero, tiny and normal shares: a true zero reads "0%", apart from a tiny
// one; a whole basis point and more read as before.
func TestSnEpochShareTextZeroTinyAndNormal(t *testing.T) {
	cases := []struct {
		shareBps  int
		amountRao *big.Int
		want      string
	}{
		{shareBps: 0, amountRao: nil, want: "0%"},
		{shareBps: 0, amountRao: big.NewInt(0), want: "0%"},
		{shareBps: 0, amountRao: big.NewInt(1), want: "<0.01%"},
		{shareBps: 0, amountRao: big.NewInt(40_000_000), want: "<0.01%"},
		{shareBps: 1, amountRao: nil, want: "0.01%"},
		{shareBps: 71, amountRao: big.NewInt(3_241_000_000), want: "0.71%"},
		{shareBps: 10_000, amountRao: nil, want: "100.00%"},
		{shareBps: 0, amountRao: big.NewInt(-1), want: "0%"},
	}
	for _, c := range cases {
		if got := snEpochShareText(c.shareBps, c.amountRao); got != c.want {
			t.Errorf("snEpochShareText(%d, %v) = %q, want %q", c.shareBps, c.amountRao, got, c.want)
		}
	}
}

// A nonzero amount never reads as zero; amounts of 0.0001 α and more keep
// four decimals.
func TestSnAlphaTextNeverReadsNonzeroAsZero(t *testing.T) {
	cases := []struct {
		rao  *big.Int
		want string
	}{
		{rao: big.NewInt(0), want: "0.0000 SN25α"},
		{rao: big.NewInt(1), want: "0.000000001 SN25α"},
		{rao: big.NewInt(40_000), want: "0.00004 SN25α"},
		{rao: big.NewInt(99_999), want: "0.000099999 SN25α"},
		{rao: big.NewInt(100_000), want: "0.0001 SN25α"},
		{rao: big.NewInt(40_000_000), want: "0.0400 SN25α"},
		{rao: big.NewInt(3_241_000_000), want: "3.2410 SN25α"},
		{rao: big.NewInt(-40_000), want: "-0.00004 SN25α"},
		{rao: new(big.Int).Lsh(big.NewInt(math.MaxInt64), 8), want: "2361183241434.8226 SN25α"},
	}
	for _, c := range cases {
		if got := snAlphaText(c.rao); got != c.want {
			t.Errorf("snAlphaText(%v) = %q, want %q", c.rao, got, c.want)
		}
	}
}
