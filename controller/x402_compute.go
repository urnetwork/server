package controller

// Compute credits over x402 (DESIGN-SECOND-PASS.md entry 23, §48.8 and §48.17, to become DESIGN-COMPUTE.md §48;
// D-TIER-14, Q-TIER-5; the answer to .stack/questions/tier-credits-card-crypto-x402-agent-topup.md, QD-1892). The x402
// rail sells one compute item, sku compute_credits, in the compute ledger's $5 steps, quantity 1 to 20 as the crypto
// invoice's (CryptoStepMinCount to CryptoStepMaxCount), so $5 to $100 a payment, settled as every x402 sku is and
// credited to the caller's own network, the network whose credential presented the payment: no purchase names another.
//
//	x402ComputeSkuForConfig    the sku for a quantity of steps, nil where it isn't sold: x402.yml does not list it, the
//	                           quantity is off the steps, or this binary links no compute ledger
//	x402ComputePurchaseSku     a purchase's sku and its checks, before terms are quoted and again before the payment
//	                           is verified, so no money moves for a refused purchase: the ledger linked, sales open
//	                           (Q-BAL-13), and the network's daily load and balance cap (ComputePurchaseCheck with
//	                           market x402). No new-account limit binds a payment with no chargeback, and it names no
//	                           payer (§48.8, §9.11 as entry 23's item 24 amends it)
//	x402GrantComputeCredits    a settled payment becomes one purchase lot, market x402 (7), its market_ref the
//	                           settlement's transaction, so a repeat of the same settlement, by the agent's retry or
//	                           the sweep, credits nothing more (the lot's UNIQUE (market, market_ref)); the lot keeps
//	                           no payer and no wallet
//	X402ComputeLotSweep        a payment settled but not credited (x402GrantSettled's settled_not_granted event) is
//	                           credited after each payment reconciliation run releases its lock, since the ledger takes
//	                           connections of its own, which a run's pinned session may not; reconcileX402 leaves such
//	                           events to it
//
// QD-1892 (option 1) puts the agent's side at its sidecar: the agent signs with a wallet it holds, its sidecar's broker
// counts the top-up against the agent's day budget (§16.4), and the sidecar presents the payment here under the
// network's credential. This file is that payee's half. The sidecar's half, the agent's route and the broker's count,
// is not built here (tier-credits-card-crypto's report); until it is, no agent reaches this sku, since an agent holds
// no network credential. Like the crypto invoice, the rail credits whichever network's credential paid, within that
// network's daily load and cap. Refunds are credits, never coins (§48.8).

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The x402 sku for compute credits (§48.8): an identifier.
const X402SkuComputeCredits = "compute_credits"

// The ledger x402's compute credits read and credit: nil takes the process's own (computeStoreDepsOf). Replaceable
// only by tests.
var x402ComputeDeps *ComputeStoreDeps

// The ledger's deps with the process's own in every field a test left nil.
func x402ComputeDepsFilled() ComputeStoreDeps {
	return computeStoreDepsOf(x402ComputeDeps)
}

// The sweep's settings (QD-702).
type X402ComputeSettings struct {
	// The most settled payments one sweep credits: 500, the rest left for the next.
	SweepBatchCount int
}

// The defaults, the only place one is set.
func DefaultX402ComputeSettings() *X402ComputeSettings {
	return &X402ComputeSettings{SweepBatchCount: 500}
}

// The sweep's settings. Replaceable only by tests.
var x402ComputeSettings = DefaultX402ComputeSettings()

// The compute credits sku for quantity of the ledger's steps, 0 meaning the fewest a payment buys, or nil where it is
// not sold (see the file header). Its price is the steps' dollars, one credit a dollar (§48.7).
func x402ComputeSkuForConfig(c *X402Config, quantity int64) *X402Sku {
	if _, ok := c.Skus[X402SkuComputeCredits]; !ok {
		return nil
	}
	deps := x402ComputeDepsFilled()
	if !deps.Active() {
		return nil
	}
	if quantity == 0 {
		quantity = deps.Ledger.CryptoStepMinCount
	}
	amount, ok := cryptoComputeAmountNanoUsd(deps.Ledger, quantity)
	if !ok {
		return nil
	}
	priceUsd := float64(amount) / float64(sidecarmodel.ComputeCreditNanoUsd)
	return &X402Sku{
		SkuId:       X402SkuComputeCredits,
		Description: fmt.Sprintf("URnetwork compute credits, $%d", amount/sidecarmodel.ComputeCreditNanoUsd),
		PriceUsd:    priceUsd,
		Amount:      usdToAtomic(priceUsd),
		Quantity:    quantity,
		QuantityMax: deps.Ledger.CryptoStepMaxCount,
	}
}

// The sku purchase names, a compute credits purchase's checked for networkId (x402ComputePurchaseSku); every other sku
// is sold one at a time.
func x402PurchaseSku(ctx context.Context, networkId server.Id, purchase *X402PurchaseArgs) (*X402Sku, error) {
	if purchase.SkuId == X402SkuComputeCredits {
		return x402ComputePurchaseSku(ctx, networkId, purchase.Quantity)
	}
	if purchase.Quantity != 0 && purchase.Quantity != 1 {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("x402 sku %s is sold one at a time", purchase.SkuId)}
	}
	sku := X402SkuById(purchase.SkuId)
	if sku == nil {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("unknown x402 sku: %s", purchase.SkuId)}
	}
	return sku, nil
}

// The compute credits sku for quantity steps to networkId, or the refusal (see the file header). A refusal is an
// X402PaymentError, answered with no terms: nothing a payment changes lifts it.
func x402ComputePurchaseSku(ctx context.Context, networkId server.Id, quantity int64) (*X402Sku, error) {
	c := X402()
	if _, ok := c.Skus[X402SkuComputeCredits]; !ok {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("unknown x402 sku: %s", X402SkuComputeCredits)}
	}
	deps := x402ComputeDepsFilled()
	if !deps.Active() {
		// this binary links no MG-C1: nothing could credit the payment
		return nil, &X402PaymentError{Status: http.StatusServiceUnavailable, Message: "Compute credits are not available yet."}
	}
	if quantity == 0 {
		quantity = deps.Ledger.CryptoStepMinCount
	}
	amount, ok := cryptoComputeAmountNanoUsd(deps.Ledger, quantity)
	if !ok {
		step := deps.Ledger.CreditStepNanoUsd / sidecarmodel.ComputeCreditNanoUsd
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf(
			"x402 buys compute credits in steps of $%d, quantity %d to %d: $%d to $%d a payment.",
			step, deps.Ledger.CryptoStepMinCount, deps.Ledger.CryptoStepMaxCount,
			step*deps.Ledger.CryptoStepMinCount, step*deps.Ledger.CryptoStepMaxCount,
		)}
	}
	env := deps.Env()
	if !sidecarcontroller.ComputeSalesOpen(env, ctx, networkId) {
		return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: CryptoComputeErrorCodeSalesClosed, Message: "Compute credits are not sold yet."}
	}
	limits, err := sidecarcontroller.ComputePurchaseCheck(env, ctx, deps.Ledger, deps.Secrets(), &sidecarcontroller.ComputePurchaseRequest{
		NetworkId:     networkId,
		AmountNanoUsd: amount,
		Market:        sidecarmodel.ComputeMarketX402,
	})
	if err != nil {
		glog.Errorf("[x402]compute credits for %s: the limits could not be read: %s\n", networkId, err)
		return nil, &X402PaymentError{Status: http.StatusBadGateway, Message: "x402 compute credits could not be checked"}
	}
	if !limits.Allowed {
		if limits.Code() == CryptoComputeErrorCodeBalanceCap {
			return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: CryptoComputeErrorCodeBalanceCap, Message: fmt.Sprintf(
				"This would take the network's compute balance past $%d.", deps.Ledger.BalanceCapNanoUsd/sidecarmodel.ComputeCreditNanoUsd,
			)}
		}
		return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: CryptoComputeErrorCodeDailyLimit, Message: fmt.Sprintf(
			"This would pass the network's compute purchases for today, $%d a UTC day.", deps.Ledger.DailyLoadNanoUsd/sidecarmodel.ComputeCreditNanoUsd,
		)}
	}
	sku := x402ComputeSkuForConfig(c, quantity)
	if sku == nil {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("unknown x402 sku: %s", X402SkuComputeCredits)}
	}
	return sku, nil
}

// The grant of a settled compute credits payment, a seam so the settle-to-grant failure path is testable without the
// ledger.
var x402GrantComputeCreditsFunc = x402GrantComputeCredits

// A compute lot is not credited again under a settlement whose lot was reversed: an operator credits it by hand.
var errX402ComputeLotReversed = errors.New("this x402 payment's compute lot was reversed; credit the payment with an operator's manual lot")

// Credits sku's steps to networkId as one purchase lot named by settleResponse's transaction (see the file header).
// A repeat credits nothing more and answers nil.
func x402GrantComputeCredits(ctx context.Context, networkId server.Id, sku *X402Sku, settleResponse *X402SettleResponse) error {
	if settleResponse.Transaction == "" {
		return fmt.Errorf("x402 compute credits for %s: the settlement names no transaction", networkId)
	}
	deps := x402ComputeDepsFilled()
	if !deps.Active() {
		return errComputeStoreInactive
	}
	amount, ok := cryptoComputeAmountNanoUsd(deps.Ledger, sku.Quantity)
	if !ok {
		return fmt.Errorf("x402 compute credits for %s: quantity %d is off the ledger's steps", networkId, sku.Quantity)
	}
	answer, err := sidecarcontroller.ComputeCreditLot(deps.Env(), ctx, deps.Ledger, &sidecarcontroller.ComputeCreditRequest{
		NetworkId:     networkId,
		Kind:          sidecarmodel.ComputeLotKindPurchase,
		Market:        sidecarmodel.ComputeMarketX402,
		MarketRef:     settleResponse.Transaction,
		AmountNanoUsd: amount,
	})
	if err != nil {
		return fmt.Errorf("x402 compute credits for %s: the lot: %w", networkId, err)
	}
	if answer.Lot == nil || answer.Lot.ReversedTime != nil {
		return fmt.Errorf("x402 compute credits for %s: %w", networkId, errX402ComputeLotReversed)
	}
	if answer.Flagged {
		glog.Errorf("[x402]compute credits tx=%s were credited past network %s's limits; flagged for review\n", settleResponse.Transaction, networkId)
	}
	if answer.Credited {
		glog.Infof("[x402]credited compute lot %s ($%d) to network %s for tx=%s\n", answer.Lot.LotId, amount/sidecarmodel.ComputeCreditNanoUsd, networkId, settleResponse.Transaction)
	}
	return nil
}

// Whether a settled_not_granted event is a compute credits payment's, which X402ComputeLotSweep credits.
func x402ComputeEvent(event *model.PaymentReconciliationEvent) bool {
	skuId, _ := event.Details["sku_id"].(string)
	return skuId == X402SkuComputeCredits
}

// The settled_not_granted events of x402's store, a seam the hermetic tests replace.
var x402ComputeListUnresolved = func(ctx context.Context, limit int) []*model.PaymentReconciliationEvent {
	return model.GetUnresolvedSettledNotGrantedEvents(ctx, model.SubscriptionMarketX402, limit)
}

// What one sweep did.
type X402ComputeLotSweepResult struct {
	Credited int `json:"credited"`
	Errors   int `json:"errors"`
}

// Credits every x402 compute credits payment settled but not credited (see the file header), each event then resolved
// by a credited one, or by credit_unfulfillable where it names no network. Nothing where the binary links no compute
// ledger. Call it on no pinned session: it takes connections of its own. A failure is logged and counted, and the next
// sweep tries again.
func X402ComputeLotSweep(ctx context.Context) (result *X402ComputeLotSweepResult) {
	result = &X402ComputeLotSweepResult{}
	if !x402ComputeDepsFilled().Active() {
		return result
	}
	server.HandleError(func() {
		x402ComputeLotSweepRun(ctx, result)
	}, func(err error) {
		glog.Errorf("[x402]the compute lot sweep stopped: %s\n", err)
		result.Errors += 1
	})
	return result
}

// One sweep's pass; a failed read raises.
func x402ComputeLotSweepRun(ctx context.Context, result *X402ComputeLotSweepResult) {
	for _, event := range x402ComputeListUnresolved(ctx, x402ComputeSettings.SweepBatchCount) {
		if !x402ComputeEvent(event) {
			continue
		}
		transaction := event.Evidence
		if event.NetworkId == nil {
			if err := addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
				RunId:    server.NewId(),
				Store:    model.SubscriptionMarketX402,
				Action:   model.PaymentReconcileActionCreditUnfulfillable,
				Evidence: transaction,
				Details:  map[string]any{"sku_id": X402SkuComputeCredits, "reason": "destination_unresolved", "leg": "credit"},
			}); err != nil {
				glog.Errorf("[x402]compute tx=%s names no network, and could not be recorded so: %s\n", transaction, err)
				result.Errors += 1
			}
			continue
		}
		networkId := *event.NetworkId
		sku, network, err := x402SkuFromSettledNotGrantedDetails(event.Details)
		if err != nil {
			glog.Errorf("[x402]compute tx=%s: %s\n", transaction, err)
			result.Errors += 1
			continue
		}
		err = x402GrantComputeCreditsFunc(ctx, networkId, sku, &X402SettleResponse{Success: true, Transaction: transaction, Network: network})
		if err != nil {
			glog.Errorf("[x402]compute tx=%s for network %s owes its lot: %s\n", transaction, networkId, err)
			result.Errors += 1
			continue
		}
		if err := addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketX402,
			NetworkId: &networkId,
			Action:    model.PaymentReconcileActionCredited,
			Evidence:  transaction,
			Details:   map[string]any{"sku_id": X402SkuComputeCredits, "quantity": sku.Quantity, "network": network, "leg": "credit"},
		}); err != nil {
			// the lot stands: the next sweep finds it credited once and records it then
			glog.Errorf("[x402]compute tx=%s was credited, and could not be recorded so: %s\n", transaction, err)
			result.Errors += 1
			continue
		}
		result.Credited += 1
	}
}
