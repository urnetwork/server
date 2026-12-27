package controller

// The agents' x402 skus and the inline 402 (sidecar DESIGN-MCP.md §51.5,
// §51.8; AGENTS-HANDOFF.md items 1 and 8; D-AG-9, D-AG-10; CO-150; Q-AG-8,
// "Prepaid credit + inline 402 (Recommended)"; Q-AG-14, "Same prices over x402
// (Recommended)").
//
// Beside the data packs x402 sells:
//
//	team_1month        the Team plan's included seats for 30 days at UI-16's
//	                   price (pro.yml team.price_usd.base), prepaid
//	team_seat_1month   one further seat for 30 days at a seat's price
//	                   (team.price_usd.seat), with a live Team month
//	compute_credit_N   N dollars of compute credit, N a multiple of $5 from $5
//	                   to $100 (§48.7's steps; x402's largest payment). The
//	                   catalog lists 5, 10, 20, 50 and 100; any step is sold
//
// Each is on when x402.yml lists its key under skus (team_1month,
// team_seat_1month, compute_credit), and priced: the Team skus by pro.yml's team
// block, credit at a dollar a credit (D-TIER-3). The Pro month is not sold to
// agents (x402_agent_refusal.go).
//
// Every purchase, of these and of the older skus, is recorded by its settle
// transaction in x402_purchase with the agent key it was made with
// (x402RecordPurchaseInTx), which is the key id on the purchase (§51.12), the
// settlement id its usage lists, and for credit the lot the compute ledger
// writes once (model/x402_purchase_model.go).
//
// Before any payment settles, x402PreSettleCheck refuses what the purchase may
// not do: a payment above the key's payment cap, spending past its spend caps,
// a seat with no live Team month, and compute credit past §48.8's daily load.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// X402Sku.Kind
const (
	X402SkuKindPro           = "pro"
	X402SkuKindData          = "data"
	X402SkuKindTeam          = "team"
	X402SkuKindTeamSeat      = "team_seat"
	X402SkuKindComputeCredit = "compute_credit"
)

// The x402.yml key that turns compute credit on.
const X402SkuComputeCreditConfigKey = "compute_credit"

// Compute credit's steps (DESIGN-COMPUTE §48.7: "sold in steps of $5"), up to
// x402's largest payment, $100.
const (
	ComputeCreditStepUsd  = 5.0
	ComputeCreditStepsMax = 20
)

// The steps the catalog lists; any other step is sold too.
var x402ComputeCreditCatalogSteps = []int{1, 2, 4, 10, 20}

// §48.8's daily load: a network's purchases a UTC day, whatever pays.
const X402ComputeCreditDailyLoadUsd = 1500.0

const x402ComputeCreditSkuPrefix = "compute_credit_"

// The sku id of steps $5 steps of compute credit.
func X402ComputeCreditSkuId(steps int) string {
	return x402ComputeCreditSkuPrefix + strconv.Itoa(steps*int(ComputeCreditStepUsd))
}

// The $5 steps a compute credit sku id names, ok false for any other id.
func x402ComputeCreditSteps(skuId string) (int, bool) {
	usdText, found := strings.CutPrefix(skuId, x402ComputeCreditSkuPrefix)
	if !found {
		return 0, false
	}
	usd, err := strconv.Atoi(usdText)
	if err != nil || usd <= 0 || usd%int(ComputeCreditStepUsd) != 0 || strconv.Itoa(usd) != usdText {
		return 0, false
	}
	steps := usd / int(ComputeCreditStepUsd)
	if ComputeCreditStepsMax < steps {
		return 0, false
	}
	return steps, true
}

func x402ComputeCreditSku(steps int) *X402Sku {
	usd := float64(steps) * ComputeCreditStepUsd
	return &X402Sku{
		SkuId:       X402ComputeCreditSkuId(steps),
		Description: fmt.Sprintf("URnetwork compute credit, $%.0f", usd),
		PriceUsd:    usd,
		Amount:      usdToAtomic(usd),
		Kind:        X402SkuKindComputeCredit,
		CreditUsd:   usd,
	}
}

func x402TeamMonthSku(prices *model.TeamX402Prices) *X402Sku {
	return &X402Sku{
		SkuId:       model.TeamX402SkuMonth,
		Description: fmt.Sprintf("URnetwork Team, %d seats, 1 month", prices.IncludedSeats),
		PriceUsd:    prices.MonthUsd,
		Amount:      usdToAtomic(prices.MonthUsd),
		Kind:        X402SkuKindTeam,
		Seats:       prices.IncludedSeats,
	}
}

func x402TeamSeatSku(prices *model.TeamX402Prices) *X402Sku {
	return &X402Sku{
		SkuId:       model.TeamX402SkuSeat,
		Description: "URnetwork Team, 1 further seat, 1 month",
		PriceUsd:    prices.SeatUsd,
		Amount:      usdToAtomic(prices.SeatUsd),
		Kind:        X402SkuKindTeamSeat,
		Seats:       1,
	}
}

// The agents' skus x402.yml turns on, in catalog order.
func x402AgentSkusForConfig(c *X402Config) []*X402Sku {
	skus := []*X402Sku{}
	prices := model.GetTeamX402Prices()
	if _, ok := c.Skus[model.TeamX402SkuMonth]; ok {
		if prices.Priced() {
			skus = append(skus, x402TeamMonthSku(prices))
		} else {
			glog.Errorf("[x402]no Team price in pro.yml (team.price_usd, team.included_seats); not offering %s\n", model.TeamX402SkuMonth)
		}
	}
	if _, ok := c.Skus[model.TeamX402SkuSeat]; ok {
		if prices.Priced() {
			skus = append(skus, x402TeamSeatSku(prices))
		} else {
			glog.Errorf("[x402]no Team price in pro.yml (team.price_usd, team.included_seats); not offering %s\n", model.TeamX402SkuSeat)
		}
	}
	if _, ok := c.Skus[X402SkuComputeCreditConfigKey]; ok {
		for _, steps := range x402ComputeCreditCatalogSteps {
			skus = append(skus, x402ComputeCreditSku(steps))
		}
	}
	return skus
}

// A compute credit sku of any step, when x402.yml sells credit; nil otherwise.
func x402ComputeCreditSkuForConfig(c *X402Config, skuId string) *X402Sku {
	if _, ok := c.Skus[X402SkuComputeCreditConfigKey]; !ok {
		return nil
	}
	steps, ok := x402ComputeCreditSteps(skuId)
	if !ok {
		return nil
	}
	return x402ComputeCreditSku(steps)
}

// Whether the sku is one of the agents' (granted by x402GrantAgentSkuInConn).
func x402AgentSku(sku *X402Sku) bool {
	switch sku.Kind {
	case X402SkuKindTeam, X402SkuKindTeamSeat, X402SkuKindComputeCredit:
		return true
	}
	return false
}

// Restores Kind, Seats and CreditUsd of a sku the reconciler rebuilt from a
// settled_not_granted record, by its id; the price stays the one paid.
func x402RestoreSkuKind(sku *X402Sku) *X402Sku {
	switch {
	case sku.Pro:
		// the Pro month and the data packs are granted by Pro and as data,
		// as before: their kind is left as their records leave it
	case sku.SkuId == model.TeamX402SkuMonth:
		sku.Kind = X402SkuKindTeam
		sku.Seats = model.GetTeamX402Prices().IncludedSeats
	case sku.SkuId == model.TeamX402SkuSeat:
		sku.Kind = X402SkuKindTeamSeat
		sku.Seats = 1
	default:
		if steps, ok := x402ComputeCreditSteps(sku.SkuId); ok {
			sku.Kind = X402SkuKindComputeCredit
			sku.CreditUsd = float64(steps) * ComputeCreditStepUsd
		}
	}
	return sku
}

// The sales notice's item for an agent sku.
func x402AgentSkuSalesItem(sku *X402Sku) string {
	switch sku.Kind {
	case X402SkuKindTeam:
		return fmt.Sprintf("Team monthly (%d seats)", sku.Seats)
	case X402SkuKindTeamSeat:
		return "Team seat monthly"
	case X402SkuKindComputeCredit:
		return fmt.Sprintf("Compute credit $%.0f", sku.CreditUsd)
	}
	return sku.SkuId
}

// ----- the purchase's key and record -----

type x402PurchaseApiKeyContextKey struct{}

// Carries the key a purchase was made with into its grant, which records it.
func withX402PurchaseApiKey(ctx context.Context, apiKeyId *server.Id) context.Context {
	if apiKeyId == nil {
		return ctx
	}
	return context.WithValue(ctx, x402PurchaseApiKeyContextKey{}, *apiKeyId)
}

func x402PurchaseApiKey(ctx context.Context) *server.Id {
	if apiKeyId, ok := ctx.Value(x402PurchaseApiKeyContextKey{}).(server.Id); ok {
		return &apiKeyId
	}
	return nil
}

// The network of a log line, or "(none)" for a sign-up's payment before its
// network exists.
func x402LogNetwork(networkId *server.Id) string {
	if networkId == nil {
		return "(none)"
	}
	return networkId.String()
}

// Records the purchase by its settle transaction in the grant's transaction,
// with the key the context carries. A settle transaction with no id records
// nothing (the grant keys nothing on it either).
func x402RecordPurchaseInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sku *X402Sku, settleResponse *X402SettleResponse, at time.Time) {
	if settleResponse.Transaction == "" {
		return
	}
	record := &model.X402PurchaseRecord{
		TransactionId: settleResponse.Transaction,
		NetworkId:     networkId,
		ApiKeyId:      x402PurchaseApiKey(ctx),
		SkuId:         sku.SkuId,
		AmountNanoUsd: model.UsdToNanoCents(sku.PriceUsd),
		Chain:         settleResponse.Network,
		PurchaseTime:  at,
	}
	if sku.Kind == X402SkuKindComputeCredit {
		credit := model.UsdToNanoCents(sku.CreditUsd)
		record.ComputeCreditNanoUsd = &credit
	}
	model.AddX402PurchaseInTx(ctx, tx, record)
}

// ----- the grant -----

// The agents' grant seam, as x402GrantProMonthFunc's.
var x402GrantAgentSkuFunc = x402GrantAgentSkuInConn

// Delivers a granted compute credit to the compute ledger at once, where this
// process has one (x402ComputeCreditLedgerReady). Without one the credit waits
// in x402_purchase for the reconciler's drain (X402ComputeCreditDrain). A
// delivery that fails leaves the credit waiting too; the ledger's lot is unique
// by the settlement, so a later delivery credits once.
var X402ComputeCreditDeliver func(ctx context.Context, credit *model.X402ComputeCredit) error = x402ComputeCreditDeliverToLedger

// Grants an agent sku once per settle transaction, under the network's
// payment lock and the transaction's lock, as the Pro and data grants do. A
// retry of a granted transaction grants nothing twice. No receipt: the
// receipt's template describes Pro and data.
func x402GrantAgentSkuInConn(
	connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	sku *X402Sku,
	netRevenue model.NanoCents,
	settleResponse *X402SettleResponse,
	receipt *x402Receipt,
) (returnErr error) {
	now := server.NowUtc()
	granted := false
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		granted = false
		returnErr = nil
		if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
			returnErr = err
			return
		}
		x402LockSettleTransactionInTx(ctx, tx, settleResponse.Transaction)
		grant, err := x402SettleTransactionGrantableInTx(ctx, tx, networkId, settleResponse.Transaction)
		if !grant {
			returnErr = err
			return
		}
		switch sku.Kind {
		case X402SkuKindTeam:
			prices := &model.TeamX402Prices{MonthUsd: sku.PriceUsd, IncludedSeats: sku.Seats}
			if _, _, err := model.GrantSettledTeamX402MonthInTx(ctx, tx, networkId, settleResponse.Transaction, prices, netRevenue, now); err != nil {
				returnErr = err
				return
			}
		case X402SkuKindTeamSeat:
			if _, _, err := model.GrantSettledTeamX402SeatInTx(ctx, tx, networkId, settleResponse.Transaction, now); err != nil {
				returnErr = err
				return
			}
		case X402SkuKindComputeCredit:
			// the credit is the purchase's record, which the ledger drains
		default:
			returnErr = fmt.Errorf("x402 sku %s is not an agent sku", sku.SkuId)
			return
		}
		x402RecordPurchaseInTx(ctx, tx, networkId, sku, settleResponse, now)
		addSalesPaymentNoticeInTx(tx, func() *model.SalesPaymentNotice {
			return x402SalesNotice(networkId, sku, settleResponse)
		})
		granted = true
	}, server.TxReadCommitted)
	if returnErr != nil || !granted {
		return
	}

	switch sku.Kind {
	case X402SkuKindTeam:
		// the month's Pro takes effect now, not after ProCacheTtl
		model.UpdateProNetworkInConn(connOwner, ctx, networkId)
	case X402SkuKindComputeCredit:
		if deliver := X402ComputeCreditDeliver; deliver != nil && x402ComputeCreditLedgerReady() {
			credit := &model.X402ComputeCredit{
				TransactionId: settleResponse.Transaction,
				NetworkId:     networkId,
				ApiKeyId:      x402PurchaseApiKey(ctx),
				AmountNanoUsd: model.UsdToNanoCents(sku.CreditUsd),
				PurchaseTime:  now,
			}
			if err := deliver(ctx, credit); err != nil {
				glog.Errorf("[x402]compute credit %s waits for the ledger: %s\n", settleResponse.Transaction, err)
			} else {
				model.MarkX402ComputeCreditLedgered(ctx, settleResponse.Transaction, server.NowUtc())
			}
		}
	}
	return
}

// ----- before the payment settles -----

// Refuses, before anything is verified or settled, a purchase its key's caps
// or the plan's state would not allow. The refusal is a 402 when another
// purchase would do (the Team month before a seat), and a 403 when the key
// refuses it.
func x402PreSettleCheck(ctx context.Context, networkId server.Id, sku *X402Sku, apiKeyId *server.Id) error {
	if apiKeyId != nil {
		if refusal := model.CheckAgentKeyPayment(ctx, networkId, *apiKeyId, sku.PriceUsd); refusal != model.AgentKeyRefusalNone {
			return &X402PaymentError{
				Status:  http.StatusForbidden,
				Message: model.AgentKeyRefusalMessage(ctx, *apiKeyId, refusal),
				Reason:  refusal,
			}
		}
	}
	switch sku.Kind {
	case X402SkuKindTeam:
		if err := model.CheckTeamX402Purchase(ctx, networkId, false, server.NowUtc()); err != nil {
			return &X402PaymentError{Status: http.StatusForbidden, Message: err.Error(), Reason: "team_refused"}
		}
	case X402SkuKindTeamSeat:
		if !model.GetTeamPlan(ctx, networkId, server.NowUtc()).Live {
			terms, _ := X402TermsFor(x402PurchaseResource, model.TeamX402SkuMonth, model.ErrTeamX402NotLive.Error())
			return &X402PaymentError{
				Status:  http.StatusPaymentRequired,
				Message: model.ErrTeamX402NotLive.Error(),
				Reason:  "team_required",
				Terms:   terms,
			}
		}
		if err := model.CheckTeamX402Purchase(ctx, networkId, true, server.NowUtc()); err != nil {
			return &X402PaymentError{Status: http.StatusForbidden, Message: err.Error(), Reason: "team_refused"}
		}
	case X402SkuKindComputeCredit:
		dayNanoUsd := model.GetX402ComputeCreditDayNanoUsd(ctx, networkId, server.NowUtc())
		if model.UsdToNanoCents(X402ComputeCreditDailyLoadUsd) < dayNanoUsd+model.UsdToNanoCents(sku.CreditUsd) {
			return &X402PaymentError{
				Status:  http.StatusForbidden,
				Message: fmt.Sprintf("The network is at today's $%.0f of compute credit purchases.", X402ComputeCreditDailyLoadUsd),
				Reason:  "daily_load",
			}
		}
		// where this process has the ledger, its own daily load, which counts
		// every purchase, and its balance cap
		if x402ComputeCreditLedgerReady() {
			allowed, code, err := X402ComputeCreditCheck(ctx, nil, networkId, model.UsdToNanoCents(sku.CreditUsd))
			if err != nil {
				glog.Errorf("[x402]compute credit for %s: the limits could not be read: %s\n", networkId, err)
				return &X402PaymentError{Status: http.StatusBadGateway, Message: "x402 compute credit could not be checked"}
			}
			if !allowed {
				return &X402PaymentError{
					Status:  http.StatusForbidden,
					Message: "The network is at its limit of compute credit, so no more was sold. Nothing was charged.",
					Reason:  code,
				}
			}
		}
	}
	return nil
}

// ----- the inline 402 -----

// What a short balance is offered (§51.8): the smallest number of $5 steps
// that covers it within the key's payment cap; or, past the cap, no offer and
// the cap named; or, under the chains stop, no offer and `paused`.
type X402ComputeOffer struct {
	// the chains stop (D-GAMMA-6) paused paid work: nothing is offered
	Paused bool `json:"paused,omitempty"`
	// the smallest covering offer is above the key's payment cap: nothing is
	// offered, and the cap is named
	CapExceeded   bool    `json:"cap_exceeded,omitempty"`
	PaymentCapUsd float64 `json:"payment_cap_usd,omitempty"`
	// the offer: its $5 steps and sku, and its terms for resource
	Steps int        `json:"steps,omitempty"`
	SkuId string     `json:"sku_id,omitempty"`
	Terms *X402Terms `json:"-"`
	// what the caller is told
	Message string `json:"message"`
}

// The x402 reason codes of an inline 402 that offers nothing.
const (
	X402ComputeReasonPaused     = "paused"
	X402ComputeReasonPaymentCap = "key_payment_cap"
	X402ComputeReasonCredit     = "compute_credit_required"
)

// Pure: the smallest number of $5 steps that covers shortNanoUsd, ok false
// when even x402's largest payment does not.
func computeCreditStepsCovering(shortNanoUsd int64) (int, bool) {
	stepNanoUsd := model.UsdToNanoCents(ComputeCreditStepUsd)
	steps := int((shortNanoUsd + stepNanoUsd - 1) / stepNanoUsd)
	if steps < 1 {
		steps = 1
	}
	return steps, steps <= ComputeCreditStepsMax
}

// Errors of the offer that are the caller's to fix.
var errX402ComputeCreditOff = errors.New("compute credit is not sold over x402 (x402.yml skus compute_credit)")

// The offer for a call that needs shortNanoUsd more than the balance holds,
// for the key's payment cap (nil: no key cap, so up to x402's $100) and the
// chains stop. resource is the url path the call came to, which the terms are
// bound to; the agent's client pays it and retries the same request, whose
// handler settles the payment as /x402/purchase does (X402Purchase with
// X402ComputeCreditSkuId(offer.Steps)). The hosted MCP's and the MCP enclave's
// endpoint use it; a call the balance can cover never asks.
func X402ComputeCreditOfferFor(resource string, shortNanoUsd int64, paymentCapNanoUsd *int64, paused bool) (*X402ComputeOffer, error) {
	if paused {
		return &X402ComputeOffer{
			Paused:  true,
			Message: "Paid work is paused while the chains are stopped; nothing can be bought now.",
		}, nil
	}
	if _, ok := X402().Skus[X402SkuComputeCreditConfigKey]; !ok || !X402Enabled() {
		return nil, errX402ComputeCreditOff
	}
	steps, ok := computeCreditStepsCovering(shortNanoUsd)
	capNanoUsd := x402AgentPaymentCapNanoUsd(paymentCapNanoUsd)
	if !ok || capNanoUsd < model.UsdToNanoCents(float64(steps)*ComputeCreditStepUsd) {
		capUsd := model.NanoCentsToUsd(capNanoUsd)
		return &X402ComputeOffer{
			CapExceeded:   true,
			PaymentCapUsd: capUsd,
			Message: fmt.Sprintf(
				"This call needs $%.2f more compute credit than the balance holds, more than the key's x402 payment cap of $%.2f a payment. Raise the key's payment_cap_usd, or buy credit in smaller steps first.",
				model.NanoCentsToUsd(shortNanoUsd), capUsd,
			),
		}, nil
	}
	skuId := X402ComputeCreditSkuId(steps)
	message := fmt.Sprintf("Compute credit is short by $%.2f: pay $%.0f of credit and retry the same request.", model.NanoCentsToUsd(shortNanoUsd), float64(steps)*ComputeCreditStepUsd)
	terms, err := X402TermsFor(resource, skuId, message)
	if err != nil {
		return nil, err
	}
	return &X402ComputeOffer{
		Steps:   steps,
		SkuId:   skuId,
		Terms:   terms,
		Message: message,
	}, nil
}

// Answers HTTP 402 for the offer: with its terms (the x402 header and body),
// or, for a paused or capped offer, a 402 that names why and offers nothing.
func WriteX402ComputeCreditRequired(w http.ResponseWriter, offer *X402ComputeOffer) {
	if offer.Terms != nil {
		WriteX402PaymentRequired(w, offer.Terms)
		return
	}
	reason := X402ComputeReasonPaymentCap
	if offer.Paused {
		reason = X402ComputeReasonPaused
	}
	w.Header().Set("Cache-Control", x402TermsCacheControl)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	fmt.Fprintf(w, `{"error":%q,"reason":%q,"accepts":[]}`+"\n", offer.Message, reason)
}

// The terms of the Team month for resource, for a call refused `team_required`
// (an MCP enclave's create on a network with no live Team plan, a running MCP
// enclave in its lapse's 24 hours).
func X402TeamRequiredTerms(resource string) (*X402Terms, error) {
	return X402TermsFor(resource, model.TeamX402SkuMonth, "team_required: an MCP enclave runs on a Team plan; buy a Team month and retry")
}

// ----- what agents are offered -----

// What a call an agent made needs, that its network cannot give it now.
type X402AgentNeed struct {
	// the call needs a live Team plan (an MCP enclave, §51.8)
	TeamRequired bool
	// transfer the network's balances cannot cover
	ShortByteCount model.ByteCount
	// compute the credit balance cannot cover
	ShortComputeNanoUsd int64
}

// The x402 offers an agent is made, in order (owner 2026-12-18: "agents don't
// buy UR pro. They buy teams with x402"; "agents can also add data packs and
// compute credits with x402"): the Team month first for a network without a
// live one, then the smallest data pack that covers the transfer it needs, then
// the smallest compute credit that covers the compute it needs. Each is within
// the key's payment cap (nil: x402's $100); one above it is left out, so an
// empty list with a need is the cap's refusal. Never the Pro month.
func X402AgentOffersFor(ctx context.Context, networkId server.Id, need *X402AgentNeed, paymentCapNanoUsd *int64) []*X402Sku {
	teamLive := model.GetTeamPlan(ctx, networkId, server.NowUtc()).Live
	return x402AgentOffers(X402Skus(), teamLive, need, paymentCapNanoUsd)
}

// Pure: X402AgentOffersFor from the catalog and the network's Team state.
func x402AgentOffers(catalog []*X402Sku, teamLive bool, need *X402AgentNeed, paymentCapNanoUsd *int64) []*X402Sku {
	capNanoUsd := model.UsdToNanoCents(model.AgentKeyPaymentCapMaxUsd)
	if paymentCapNanoUsd != nil && *paymentCapNanoUsd < capNanoUsd {
		capNanoUsd = *paymentCapNanoUsd
	}
	within := func(sku *X402Sku) bool {
		return sku != nil && model.UsdToNanoCents(sku.PriceUsd) <= capNanoUsd
	}
	offers := []*X402Sku{}
	if !teamLive {
		for _, sku := range catalog {
			if sku.Kind == X402SkuKindTeam && within(sku) {
				offers = append(offers, sku)
			}
		}
	}
	if need == nil {
		return offers
	}
	if 0 < need.ShortByteCount {
		// the smallest pack that covers it, or the largest within the cap
		var covering, largest *X402Sku
		for _, sku := range catalog {
			if sku.Kind != X402SkuKindData || !within(sku) {
				continue
			}
			if need.ShortByteCount <= sku.ByteCount && (covering == nil || sku.ByteCount < covering.ByteCount) {
				covering = sku
			}
			if largest == nil || largest.ByteCount < sku.ByteCount {
				largest = sku
			}
		}
		if covering != nil {
			offers = append(offers, covering)
		} else if largest != nil {
			offers = append(offers, largest)
		}
	}
	if 0 < need.ShortComputeNanoUsd {
		hasCredit := false
		for _, sku := range catalog {
			if sku.Kind == X402SkuKindComputeCredit {
				hasCredit = true
				break
			}
		}
		if steps, ok := computeCreditStepsCovering(need.ShortComputeNanoUsd); hasCredit && ok {
			if sku := x402ComputeCreditSku(steps); within(sku) {
				offers = append(offers, sku)
			}
		}
	}
	return offers
}

// The most one payment may be: x402's $100, the key's payment cap when lower,
// and x402.yml's max_payment_usd when lower still (a sku above it is never
// quoted, x402TermsForConfig).
func x402AgentPaymentCapNanoUsd(paymentCapNanoUsd *int64) int64 {
	capNanoUsd := model.UsdToNanoCents(model.AgentKeyPaymentCapMaxUsd)
	if paymentCapNanoUsd != nil && *paymentCapNanoUsd < capNanoUsd {
		capNanoUsd = *paymentCapNanoUsd
	}
	if maxPaymentUsd := X402().MaxPaymentUsd; 0 < maxPaymentUsd && model.UsdToNanoCents(maxPaymentUsd) < capNanoUsd {
		capNanoUsd = model.UsdToNanoCents(maxPaymentUsd)
	}
	return capNanoUsd
}

// ----- listing-safe clients -----

// Whether a call's OAuth client is a curated store's (oauth/listing_safe.go):
// it is shown no x402 terms, price or payment step, and its usage bills the
// signed-in network. Track C's McpEnclaveBootstrap.PaymentRequired asks this
// before it answers a short plan or balance at mcp.<net>.ur.network.
func X402ListingSafeClient(clientId string) bool {
	return oauth.ListingSafeClient(clientId)
}

// Answers a listing-safe client's call that the network's plan or balance
// does not cover: 402 with the plain words and where to add balance, and no
// terms, price or accepts, in place of WriteX402ComputeCreditRequired or the
// Team month's terms.
func WriteX402ListingSafeShort(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", x402TermsCacheControl)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	fmt.Fprintf(w, `{"error":%q,"reason":"plan_or_balance_short"}`+"\n", oauth.ListingSafeShortText)
}

// ----- what fetch's 402 offers -----

// fetch's 402 (owner 2026-12-18: "Team month, once it ships"): at the free
// plan's proxy cap, the Team month by x402 once x402 sells it, and until then
// no plan at all; when the network is out of data, a data pack. Never the Pro
// month. A listing-safe client is offered nothing (mcp/listing_safe.go).

// The sku fetch offers at the plan's proxy cap: the Team month when x402 sells
// it, else "" (the plain refusal). The fetch texts in mcp/ (the instructions in
// server.go, the description in tools.go) name only the data pack: they change
// together with this answer.
func X402FetchProxyCapSkuId() string {
	if X402SkuById(model.TeamX402SkuMonth) != nil {
		return model.TeamX402SkuMonth
	}
	return ""
}

// What a data pack or compute credit says before it is paid, once a new network
// needs Pro for a hosted proxy: an agent that bought one to use a proxy would find
// it refused. "" for any other sku, and until then.
func x402HostedProxyNote(sku *X402Sku, now time.Time) string {
	if sku == nil || !model.HostedProxiesNeedProForNewNetworks(now) {
		return ""
	}
	switch sku.Kind {
	case X402SkuKindData, X402SkuKindComputeCredit:
	default:
		return ""
	}
	note := "It adds no hosted proxy, and the MCP fetch tool needs one: "
	if skuId := X402FetchProxyCapSkuId(); skuId != "" {
		return note + "both come with a Team month (sku_id " + skuId + ")."
	}
	return note + "both need a plan, which a person can add at https://ur.io."
}

// text, a sentence with or without its period, with what the sku leaves out.
func x402WithHostedProxyNote(text string, sku *X402Sku) string {
	note := x402HostedProxyNote(sku, server.NowUtc())
	if note == "" {
		return text
	}
	return strings.TrimSuffix(text, ".") + ". " + note
}

// What a network that buys the sku signed in is quoted. A network from before new
// networks needed Pro keeps its hosted proxies until the launch, so until then
// only one that is refused them reads the note.
func x402NetworkQuoteText(ctx context.Context, networkId server.Id, skuId string, now time.Time) string {
	text := fmt.Sprintf("payment required for %s", skuId)
	if !model.HostedProxiesPartOfPro(now) && model.NetworkHostedProxies(ctx, networkId, now).Allowed() {
		return text
	}
	return x402WithHostedProxyNote(text, X402SkuById(skuId))
}

// The data pack fetch offers a network out of data: the smallest x402 sells,
// which a client at its $1 default cap can pay when it is data_256gib; ""
// when x402 sells none.
func X402FetchDataSkuId() string {
	for _, sku := range x402AgentOffers(X402Skus(), true, &X402AgentNeed{ShortByteCount: 1}, nil) {
		if sku.Kind == X402SkuKindData {
			return sku.SkuId
		}
	}
	return ""
}

// The skus a payment presented on a fetch call may be for, which are those it
// quotes: the Team month once sold, and every data pack.
func X402FetchPaymentSkuIds() []string {
	skuIds := []string{}
	if skuId := X402FetchProxyCapSkuId(); skuId != "" {
		skuIds = append(skuIds, skuId)
	}
	for _, sku := range X402Skus() {
		if sku.Kind == X402SkuKindData {
			skuIds = append(skuIds, sku.SkuId)
		}
	}
	return skuIds
}

// Buys, with a payment presented on a retried call, the one of skuIds whose
// terms for resource it matches: the call quoted one of them, and their
// prices differ. Matching is local; nothing is verified or settled for a
// payment that matches none, which is answered 402 with the first sku's terms.
// The Pro month among skuIds is only taken (x402QuotedProMonthSku), never quoted.
//
// A v2 payment names the price it accepted. A v1 payment names only its
// network, so it is for the sku whose price it signed (x402SignedAmount), and
// one whose amount can't be read here is for the first sku the facilitator
// verifies it for: verifying moves nothing. It used to be held to the first
// sku's price whatever it signed, which refused a payment for any other.
func X402PurchaseMatching(
	ctx context.Context,
	networkId server.Id,
	payment string,
	purchase *X402PurchaseArgs,
	skuIds []string,
	resource string,
) (*X402PurchaseResult, error) {
	decoded, err := x402DecodePayment(payment)
	if err != nil {
		x402CountPayment(0, "malformed")
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: x402MalformedText(err)}
	}
	now := server.NowUtc()
	signedAmount, signedAmountOk := x402SignedAmount(decoded)
	buy := func(skuId string) (*X402PurchaseResult, error) {
		matched := *purchase
		matched.SkuId = skuId
		return X402Purchase(ctx, networkId, payment, &matched, resource)
	}
	matchedSkus := []*X402Sku{}
	var firstTerms *X402Terms
	for _, skuId := range skuIds {
		sku := x402PaymentSkuById(skuId, now)
		if sku == nil {
			continue
		}
		terms, err := x402TermsForSku(X402(), resource, sku, "")
		if err != nil {
			continue
		}
		if firstTerms == nil && !sku.Pro {
			firstTerms = terms
		}
		prepared, err := x402MatchPayment(terms, decoded, purchase.Network)
		if err != nil {
			continue
		}
		if decoded.version != X402VersionV1 || signedAmountOk && prepared.amount == signedAmount {
			return buy(skuId)
		}
		matchedSkus = append(matchedSkus, sku)
	}
	if !signedAmountOk && 1 < len(matchedSkus) {
		for _, sku := range matchedSkus {
			if _, err := x402VerifyPayment(ctx, &networkId, payment, purchase, sku, resource); err == nil {
				return buy(sku.SkuId)
			}
		}
	}
	if 0 < len(matchedSkus) {
		// the facilitator says what is wrong with it, for the first sku's terms
		return buy(matchedSkus[0].SkuId)
	}
	x402CountPayment(decoded.version, "unmatched")
	if firstTerms == nil {
		return nil, &X402PaymentError{
			Status:  http.StatusBadRequest,
			Message: "This call takes no payment now, and nothing was charged. " + x402NotSoldMessage(),
		}
	}
	return nil, &X402PaymentError{
		Status:  http.StatusPaymentRequired,
		Message: "The payment matches none of the terms this call quoted. Sign one of the quoted terms and call again.",
		Terms:   firstTerms,
	}
}
