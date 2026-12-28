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
// network's credential. The strict_exp gate allows only the narrower
// /compute/credits/x402 entry (QD-1940), where the payee checks the broker's
// budget count before touching the facilitator. Refunds are credits (§48.8).

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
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
// is sold one at a time. An agent key buys compute credit as its own skus (x402_agent_skus.go), whose record its spend
// caps count, and which are quoted and settled only while x402 sells networkId credit (x402ComputeSalesRefusal).
func x402PurchaseSku(ctx context.Context, networkId server.Id, purchase *X402PurchaseArgs) (*X402Sku, error) {
	if purchase.SkuId == X402SkuComputeCredits {
		if purchase.ApiKeyId != nil {
			return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("An agent key buys compute credit as %s to %s, in steps of $%d.",
				X402ComputeCreditSkuId(1), X402ComputeCreditSkuId(ComputeCreditStepsMax), int(ComputeCreditStepUsd))}
		}
		return x402ComputePurchaseSku(ctx, networkId, purchase.Quantity)
	}
	if purchase.Quantity != 0 && purchase.Quantity != 1 {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: fmt.Sprintf("x402 sku %s is sold one at a time", purchase.SkuId)}
	}
	sku := x402PaymentSkuById(purchase.SkuId, server.NowUtc())
	if sku == nil {
		message := fmt.Sprintf("unknown x402 sku: %s", purchase.SkuId)
		if purchase.SkuId == X402SkuProMonth {
			message = x402NotSoldMessage() + " Nothing was charged."
		}
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: message}
	}
	if sku.Kind == X402SkuKindComputeCredit {
		if refusal := x402ComputeSalesRefusal(x402ComputeCreditDepsOf(nil).Env(), ctx, networkId); refusal != nil {
			return nil, refusal
		}
	}
	if sku.Pro {
		// before a quote and before a payment is verified, so nothing is taken
		if refusal := proRefusalForTeam(ctx, networkId); refusal != nil {
			return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: refusal.Code, Message: refusal.Message}
		}
	}
	return sku, nil
}

// Why networkId is sold no compute credit by x402 now, nil where it is (sidecar/controller's ComputeX402SalesRefusal). It
// claims nothing of an earlier payment, which may be presented again.
func x402ComputeSalesRefusal(env operator.Env, ctx context.Context, networkId server.Id) *X402PaymentError {
	switch code := string(sidecarcontroller.ComputeX402SalesRefusal(env, ctx, networkId, sidecarcontroller.ComputeSalesPay)); code {
	case "":
		return nil
	case CryptoComputeErrorCodeAgentSalesClosed:
		return &X402PaymentError{Status: http.StatusForbidden, Reason: code, Message: computeAgentSalesClosedMessage}
	default:
		return &X402PaymentError{Status: http.StatusForbidden, Reason: code, Message: computeSalesClosedMessage}
	}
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
	if refusal := x402ComputeSalesRefusal(env, ctx, networkId); refusal != nil {
		return nil, refusal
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
		code, message, _ := cryptoComputeLimitRefusal(deps.Ledger, limits)
		return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: code, Message: message}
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
		NetworkId: networkId,
		Kind:      sidecarmodel.ComputeLotKindPurchase,
		Market:    sidecarmodel.ComputeMarketX402,
		MarketRef: settleResponse.Transaction,
		VerifyInTx: func(tx operator.DbTx) error {
			owned, ok := core.ServerTxOf(tx)
			if !ok {
				return errComputeStoreInactive
			}
			if err := model.LockPaymentNetworkInTx(owned, ctx, networkId); err != nil {
				return err
			}
			x402LockSettleTransactionInTx(ctx, owned, settleResponse.Transaction)
			grant, err := x402SettleTransactionGrantableInTx(ctx, owned, networkId, settleResponse.Transaction)
			if err != nil || grant {
				return err
			}
			// Only an exact retry may reuse a payment already made here.
			lot, err := sidecarmodel.ComputeLotByMarketRefInTx(deps.Env(), ctx, tx, sidecarmodel.ComputeMarketX402, settleResponse.Transaction, false)
			if err != nil {
				return err
			}
			if lot == nil || lot.NetworkId != networkId || lot.AmountNanoUsd != amount {
				return errX402SettleTransactionUsed
			}
			return nil
		},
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

// Accept exactly the two purchase fields a device can supply, in either
// order. In particular an extra email, even if empty, has no place here.
func x402ComputeDeviceBody(body []byte, purchase *X402PurchaseArgs) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	sku, quantity := false, false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return false
		}
		switch key {
		case "sku_id":
			if sku || decoder.Decode(&purchase.SkuId) != nil {
				return false
			}
			sku = true
		case "quantity":
			if quantity || decoder.Decode(&purchase.Quantity) != nil {
				return false
			}
			quantity = true
		default:
			return false
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return false
	}
	_, err := decoder.Token()
	return sku && quantity && err == io.EOF
}

// The device's only sku and payment header. No receipt email or network
// selector is carried on this entry. The v2 signature names its own chain.
func x402ComputeDeviceArgs(purchase *X402PurchaseArgs, header http.Header) bool {
	if purchase.SkuId != X402SkuComputeCredits || purchase.Email != "" || purchase.Network != "" || len(header.Values("X-Payment")) != 0 || len(header.Values("Payment-Signature")) > 1 {
		return false
	}
	_, ok := cryptoComputeAmountNanoUsd(x402ComputeDepsFilled().Ledger, purchase.Quantity)
	return ok
}

// Only the server that claimed the payment can know that no transfer was
// attempted. In particular an HTTP 402 can mean a broadcast still pending,
// and a concurrent request must never undo a successful first request.
func x402ComputeDevicePurchase(ctx context.Context, networkId, clientId server.Id, payment string, purchase *X402PurchaseArgs, guestRefusal error) (*X402PurchaseResult, error) {
	deps := x402ComputeDepsFilled()
	if !deps.Active() {
		return nil, &X402PaymentError{Status: http.StatusServiceUnavailable, Message: "Compute credits are unavailable."}
	}
	amount, ok := cryptoComputeAmountNanoUsd(deps.Ledger, purchase.Quantity)
	if !ok || payment == "" || purchase.SkuId != X402SkuComputeCredits || purchase.Email != "" || purchase.Network != "" {
		return nil, &X402PaymentError{Status: http.StatusBadRequest, Message: "Invalid device purchase."}
	}
	env := deps.Env()
	topupId := sidecar.ComputeX402TopupId(networkId, payment)
	claimed, err := sidecarmodel.ComputeX402TopupClaim(env, ctx, networkId, clientId, topupId, amount)
	if err != nil {
		return nil, &X402PaymentError{Status: http.StatusServiceUnavailable, Message: "Budget unavailable."}
	}
	if !claimed {
		return nil, &X402PaymentError{Status: http.StatusForbidden, Message: "A matching unused budget approval is required."}
	}
	settling := false
	var result *X402PurchaseResult
	err = guestRefusal
	if err == nil {
		result, err = x402Purchase(ctx, networkId, payment, purchase, x402PurchaseResource, func() { settling = true })
	}
	if err != nil && !settling {
		if voidErr := sidecarmodel.ComputeX402TopupVoid(env, ctx, networkId, topupId); voidErr != nil {
			return nil, &X402PaymentError{Status: http.StatusServiceUnavailable, Message: "Budget unavailable."}
		}
	}
	return result, err
}
