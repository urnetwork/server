package controller

// What an agent is sold and told, now that no route sells it UR Pro.
//
// Agents don't buy UR Pro (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402"; "agents can also add data packs and compute credits with
// x402"). x402 is the agents' way to pay, so its catalog has no Pro month, no
// route quotes one, and the texts here name only what the catalog sells now: the
// Team month once it is sold, data packs and compute credit. Where a plan is
// what is missing, they say that a person can add one.
//
// Earlier versions did quote a Pro month: signed in at /x402/purchase and
// /x402/agent/pro_1month, and at auth-client to a refused caller that asked for
// terms. A payment for such a quote is still settled and granted in full
// (x402QuotedProMonthSku). One that settled is granted from its record at any
// time (payment_reconcile_controller.go).

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Says where a plan comes from, at the end of an agent's text.
const x402PersonAddsPlan = "A person can add a plan at https://ur.io."

// The last moment a payment for a Pro month's terms is settled. The terms are
// good for five minutes, and versions that quote them answer beside this one
// until the roll has retired them, so by then nobody holds a quote. A payment
// presented later is refused before anything is settled: it takes no money.
var x402ProMonthQuotesEndTime = time.Date(2027, time.January, 31, 0, 0, 0, 0, time.UTC)

// The Pro month as earlier versions quoted it, for a payment that is presented
// for that quote; nil once x402ProMonthQuotesEndTime has passed, or where it was
// never on sale. It is in no catalog and no terms: a payment that fails is not
// quoted it again.
func x402QuotedProMonthSku(c *X402Config, now time.Time) *X402Sku {
	if !now.Before(x402ProMonthQuotesEndTime) {
		return nil
	}
	if _, ok := c.Skus[X402SkuProMonth]; !ok {
		return nil
	}
	priceUsd := model.Pro().PriceMonthlyUsd()
	byteCount := model.Pro().DataAmount(true)
	// Never for nothing: with no pro.yml both are zero, and a payment of
	// nothing would match and be granted a Pro month.
	if priceUsd <= 0 || byteCount <= 0 {
		glog.Errorf("[x402]no price/amount in pro.yml for %s; not taking a payment for it\n", X402SkuProMonth)
		return nil
	}
	return &X402Sku{
		SkuId:       X402SkuProMonth,
		Description: "UR Pro, 1 month",
		PriceUsd:    priceUsd,
		Amount:      usdToAtomic(priceUsd),
		Pro:         true,
		ByteCount:   byteCount,
		Kind:        X402SkuKindPro,
	}
}

// The sku a presented payment may buy: any in the catalog, or the Pro month an
// earlier version quoted. Quotes and catalogs use X402SkuById.
func x402PaymentSkuById(skuId string, now time.Time) *X402Sku {
	if skuId == X402SkuProMonth {
		return x402QuotedProMonthSku(X402(), now)
	}
	return X402SkuById(skuId)
}

// What the catalog sells an agent, in words, the Team month first: "a Team
// month, data packs and compute credit" without what is not sold now; "" when
// nothing is.
func x402AgentSalesText(skus []*X402Sku) string {
	kinds := map[string]bool{}
	for _, sku := range skus {
		kinds[sku.Kind] = true
	}
	words := []string{}
	for _, sale := range []struct {
		kind string
		word string
	}{
		{X402SkuKindTeam, "a Team month"},
		{X402SkuKindData, "data packs"},
		{X402SkuKindComputeCredit, "compute credit"},
	} {
		if kinds[sale.kind] {
			words = append(words, sale.word)
		}
	}
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// Answers a request for a sku that x402 does not sell an agent: what it does
// sell, and who adds a plan.
func x402NotSoldMessage() string {
	if sales := x402AgentSalesText(X402Skus()); sales != "" {
		return "That isn't sold over x402. An agent can buy " + sales + ": GET /x402/skus lists them. " + x402PersonAddsPlan
	}
	return "That isn't sold over x402. " + x402PersonAddsPlan
}

// The sku an agent that names none is quoted: the Team month once it is sold,
// then the smallest data pack, then the smallest compute credit.
func x402AgentFirstSkuId(ctx context.Context) string {
	if skuId := X402FetchProxyCapSkuId(); skuId != "" {
		return skuId
	}
	if skuId := X402FetchDataSkuId(); skuId != "" {
		return skuId
	}
	if skus := x402AgentPreAuthSkus(ctx); 0 < len(skus) {
		return skus[0].SkuId
	}
	return ""
}

// Whether the request is an agent's: it asks for x402 terms or presents a
// payment, or its credential or network is an agent's (model.IsAgentSession).
func x402AgentRequest(header http.Header, clientSession *session.ClientSession) bool {
	return X402QuotesClient(header) ||
		header.Get(X402V2PaymentSignatureHeader) != "" ||
		header.Get(X402V1PaymentHeader) != "" ||
		model.IsAgentSession(clientSession)
}

// AnswerAgentRefusal gives auth-client's JSON refusal an agent's text, where a
// plan lifts the refusal and the caller is an agent: no offer of UR Pro, what
// x402 sells, and that a person can add a plan. A person's client is answered
// as it was.
func AnswerAgentRefusal(header http.Header, clientSession *session.ClientSession, result *model.AuthNetworkClientResult) {
	if result == nil || result.Error == nil || !result.Error.UpgradeRequired {
		return
	}
	if !x402AgentRequest(header, clientSession) {
		return
	}
	refusal := result.Error.ForAgent()
	if X402Enabled() {
		if skuId := X402FetchProxyCapSkuId(); skuId != "" {
			refusal.Message += afterRefusalText(refusal.Message) + "An agent can buy a Team month over x402, which includes this: POST /x402/purchase, sku_id " + skuId + "."
		} else if sales := x402AgentSalesText(X402Skus()); sales != "" {
			// said plainly, so nobody pays for one to get past the refusal
			refusal.Message += afterRefusalText(refusal.Message) + "Over x402 an agent can buy " + sales + " (GET /x402/skus), which don't change this limit."
		}
	}
	result.Error = refusal
}
