// Compute credits on the crypto invoice rail (DESIGN-SECOND-PASS.md entry 23, §48.8 and §48.17, to become
// DESIGN-COMPUTE.md §48; D-TIER-14, Q-TIER-4; §9.11 and §9.12 as its items 24 and 25 amend them). Pro's rail is
// unchanged but for one item: POST /pay/crypto/intent with item_id compute_credits and quantity, the number of $5
// steps, 1 to 20, so $5 to the rail's $100 an invoice, in every coin the rail takes, delivered to the caller's network.
//
//	cryptoComputeIntentRequest   the invoice's request: the quantity on the ledger's steps, the ledger linked, sales
//	                             open (Q-BAL-13), and the network's daily load and balance cap (ComputePurchaseCheck
//	                             with market crypto): no new-account limit, which bounds stolen cards, binds a
//	                             purchase with no chargeback, and it names no payer
//	cryptoCreditComputeIntentInConn
//	                             a credited invoice becomes one purchase lot, market crypto, its market_ref the
//	                             invoice's id, credited before the invoice's one-shot so a payment is never marked
//	                             credited without its lot; the lot's UNIQUE (market, market_ref) makes a second credit,
//	                             by the scanner, the reconciler or an operator, credit nothing more. A void that wins the
//	                             one-shot reverses the lot. An invoice whose lot an orphan reversed is not credited
//	                             again under the same reference: it stays open for an operator's manual lot
//	CryptoComputeLotSweep        the lot derived from the invoice's own state: every credited invoice owing its lot is
//	                             credited it, and every lot of a voided invoice, or of one whose credit was taken back
//	                             because its payment left the chain at its coin's final depth, is reversed, as a store's
//	                             refund reverses one, what it paid for staying charged (§9.12). It runs after each scan
//	                             and after each payment reconciliation run releases its lock
//
// A pinned reconciliation run credits the lot on the invoice's connection. The versioned projection updates
// after commit and takes no other database session. A legacy credited invoice with no lot is recovered by the
// sweep or, if it wins their invoice lock, by the unlink transaction before it removes the network.
//
// Crypto buys credits only (Q-TIER-4): a compute tier renews by itself, which an invoice can't, so a plan or item naming
// one is refused "credits only". Refunds are credits, never coins, but where the law requires one (Terms §16), which an
// operator pays in the same coin as today. The lot keeps no sender: the rail's receipts stay the rail's.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The rail's item for compute credits (§48.8): an identifier.
const CryptoItemComputeCredits = "compute_credits"

// The refusal codes of a compute credits invoice past the ledger's rules, as POST /compute/checkout answers them
// (§14.3): identifiers.
const (
	CryptoComputeErrorCodeSalesClosed      = "sales_closed"
	CryptoComputeErrorCodeAgentSalesClosed = "agent_sales_closed"
	CryptoComputeErrorCodeDailyLimit       = "daily_limit"
	CryptoComputeErrorCodeBalanceCap       = "balance_cap"
)

// What a buyer reads while nothing its network may use can spend compute credit (Q-BAL-13). It guesses no reason: the
// compute block's log has it, by service (sidecar/computeservice's sales_answer.go).
const computeSalesClosedMessage = "Compute credit is not on sale right now."

// What an agent or a program reads while web search alone can spend compute credit.
const computeAgentSalesClosedMessage = "Agents and other programs can't buy compute credit yet. For now it pays only for web search, whose terms a person has to accept. A person can buy credit in the app or with ur compute buy. Nothing was charged."

// The ledger a compute invoice reads and credits: nil takes the process's own (computeStoreDepsOf). Replaceable only
// by tests.
var cryptoComputeDeps *ComputeStoreDeps

// The ledger's deps with the process's own in every field a test left nil.
func cryptoComputeDepsFilled() ComputeStoreDeps {
	return computeStoreDepsOf(cryptoComputeDeps)
}

// Whether plan or itemId names a compute tier rather than credits: what crypto never buys (Q-TIER-4).
func cryptoNamesComputeTier(plan string, itemId string) bool {
	return strings.HasPrefix(plan, "compute") || (strings.HasPrefix(itemId, "compute") && itemId != CryptoItemComputeCredits)
}

// The refusal of a compute tier by crypto (Q-TIER-4).
func cryptoComputeTierRefusal() *CryptoPaymentIntentResult {
	return cryptoIntentError(
		PurchaseErrorCodePlanUnavailable,
		"Crypto buys compute credits only. Compute Mini, Compute Pro and Compute Ultra renew by card or in a store.",
	)
}

// The refusal of a quantity off the ledger's steps, naming the invoice's limit.
func cryptoComputeQuantityRefusal(ledger *sidecarmodel.ComputeLedgerSettings) *CryptoPaymentIntentResult {
	step := ledger.CreditStepNanoUsd / sidecarmodel.ComputeCreditNanoUsd
	return cryptoIntentError(PurchaseErrorCodeInvalidRequest, fmt.Sprintf(
		"An invoice buys compute credits in steps of $%d, quantity %d to %d: $%d to $%d.",
		step, ledger.CryptoStepMinCount, ledger.CryptoStepMaxCount, step*ledger.CryptoStepMinCount, step*ledger.CryptoStepMaxCount,
	))
}

// A purchase limits refuse, on an invoice or over x402: its code, the limit in words with the most that works now
// ("Paying is always easy": the limit is said and what works is offered), and that as a quantity of steps, 0 for none.
func cryptoComputeLimitRefusal(ledger *sidecarmodel.ComputeLedgerSettings, limits *sidecarcontroller.ComputePurchaseAnswer) (code string, message string, maxQuantity int64) {
	code = CryptoComputeErrorCodeDailyLimit
	message = fmt.Sprintf("This would pass the network's compute purchases for today, $%d a UTC day.", ledger.DailyLoadNanoUsd/sidecarmodel.ComputeCreditNanoUsd)
	if limits.Code() == CryptoComputeErrorCodeBalanceCap {
		code = CryptoComputeErrorCodeBalanceCap
		message = fmt.Sprintf("This would take the network's compute balance past $%d.", ledger.BalanceCapNanoUsd/sidecarmodel.ComputeCreditNanoUsd)
	}
	if 0 < ledger.CreditStepNanoUsd {
		maxQuantity = min(limits.MaxSoldNanoUsd(ledger)/ledger.CreditStepNanoUsd, ledger.CryptoStepMaxCount)
	}
	if maxQuantity < ledger.CryptoStepMinCount {
		return code, message, 0
	}
	return code, fmt.Sprintf("%s $%d works now.", message, maxQuantity*ledger.CreditStepNanoUsd/sidecarmodel.ComputeCreditNanoUsd), maxQuantity
}

// What quantity of the ledger's steps costs, in nano-USD, and whether the rail sells it: 1 to 20 steps of $5.
func cryptoComputeAmountNanoUsd(ledger *sidecarmodel.ComputeLedgerSettings, quantity int64) (int64, bool) {
	if quantity < ledger.CryptoStepMinCount || ledger.CryptoStepMaxCount < quantity || quantity <= 0 || ledger.CreditStepNanoUsd <= 0 {
		return 0, false
	}
	return quantity * ledger.CreditStepNanoUsd, true
}

// The person who asks may not buy, as POST /compute/checkout says it
// (sidecar's ComputeApiRefusalMayNotBuy).
const PurchaseErrorCodeMayNotBuy = "may_not_buy"

// Whether the network keeps its own storage, where api can't tell from a device's token whose device it is
// (computeApiNetworkCommunity of api). Tests replace it.
var cryptoComputeNetworkOwnStorage = func(ctx context.Context, networkId server.Id) bool {
	return model.GetNetworkLogLocalSettings().CommunityLocal && model.ReadNetworkKeepsOwnStorage(ctx, networkId, nil)
}

// Whether the caller is a device or a key of a network that keeps its own storage. Credit is bought there with the
// person's own sign-in alone, as at /compute/checkout: the device may be an agent's, and so may the key.
func cryptoComputeNeedsPersonsSignIn(clientSession *session.ClientSession) bool {
	byJwt := clientSession.ByJwt
	if byJwt.ClientId == nil && byJwt.ApiKeyId == nil && !clientSession.ApiKeyAuthenticated {
		return false
	}
	return cryptoComputeNetworkOwnStorage(clientSession.Ctx, byJwt.NetworkId)
}

// The invoice's request for quantity steps of credits to the caller's network (see the file header), or the refusal.
// The asset, the guest guard and the per-network rate limit are the rail's, checked before.
func cryptoComputeIntentRequest(
	clientSession *session.ClientSession,
	asset string,
	networkId server.Id,
	quantity int64,
) (*cryptoIntentRequest, *CryptoPaymentIntentResult) {
	deps := cryptoComputeDepsFilled()
	amount, ok := cryptoComputeAmountNanoUsd(deps.Ledger, quantity)
	if !ok {
		return nil, cryptoComputeQuantityRefusal(deps.Ledger)
	}
	if !deps.Active() {
		// this binary links no MG-C1: nothing could credit the invoice
		return nil, cryptoIntentError(PurchaseErrorCodeItemUnavailable, "Compute credits are not available yet.")
	}
	ctx := clientSession.Ctx
	env := deps.Env()
	if !sidecarcontroller.ComputeSalesOpen(env, ctx, networkId) {
		return nil, cryptoIntentError(CryptoComputeErrorCodeSalesClosed, computeSalesClosedMessage)
	}
	if model.IsAgentOnlyNetwork(ctx, networkId) {
		// nobody but its agent pays: sold what x402 would sell it
		if refusal := x402ComputeSalesRefusal(env, ctx, networkId); refusal != nil {
			return nil, cryptoIntentError(refusal.Reason, refusal.Message)
		}
	}
	limits, err := sidecarcontroller.ComputePurchaseCheck(env, ctx, deps.Ledger, deps.Secrets(), &sidecarcontroller.ComputePurchaseRequest{
		NetworkId:     networkId,
		AmountNanoUsd: amount,
		Market:        sidecarmodel.ComputeMarketCrypto,
	})
	if err != nil {
		glog.Errorf("[cryptopay]compute credits for %s: the limits could not be read: %s\n", networkId, err)
		return nil, cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	if !limits.Allowed {
		code, message, maxQuantity := cryptoComputeLimitRefusal(deps.Ledger, limits)
		refusal := cryptoIntentError(code, message)
		refusal.Error.MaxQuantity = maxQuantity
		return nil, refusal
	}
	return &cryptoIntentRequest{
		asset:      asset,
		item:       CryptoItemComputeCredits,
		delivery:   model.CryptoDeliveryAccount,
		networkId:  &networkId,
		priceUsd:   float64(amount) / float64(sidecarmodel.ComputeCreditNanoUsd),
		regularUsd: float64(amount) / float64(sidecarmodel.ComputeCreditNanoUsd),
		// an open invoice is handed out again only for the same quantity (cryptoStartIntent)
		reuse: cryptoReusesNetworkInvoice(clientSession),
	}, nil
}

// The quantity of the ledger's steps an invoice for compute credits was priced at; 0 for any other invoice.
func cryptoComputeQuantity(intent *model.CryptoPaymentIntent) int64 {
	if intent.Item != CryptoItemComputeCredits {
		return 0
	}
	step := cryptoComputeDepsFilled().Ledger.CreditStepNanoUsd
	if step <= 0 || cryptoComputeCreditNanoUsd(intent.PriceUsdNanoCents)%step != 0 {
		return 0
	}
	return cryptoComputeCreditNanoUsd(intent.PriceUsdNanoCents) / step
}

// What a credit's USD value is in the ledger's nano-USD: server's NanoCents is the same unit, 10^9 to the dollar
// (operator-core's, owner decision 251).
func cryptoComputeCreditNanoUsd(usdNanoCents model.NanoCents) int64 {
	return int64(usdNanoCents)
}

// The lot of an invoice whose reference an orphan already reversed is not credited again under it: an operator credits
// the payment with a manual lot.
var errCryptoComputeLotReversed = errors.New("this invoice's compute lot was reversed when its payment left the chain; credit the payment with an operator's manual lot")

// Credits a compute credits invoice (see the file header): the lot, then the invoice's one-shot, its receipts and the
// sales notice in one transaction. credited is false where another credit or a void won the one-shot.
func cryptoCreditComputeIntentInConn(
	connOwner server.PgConn,
	clientSession *session.ClientSession,
	intent *model.CryptoPaymentIntent,
	credit *cryptoCredit,
) (credited bool, returnErr error) {
	ctx := clientSession.Ctx
	if intent.Delivery != model.CryptoDeliveryAccount || intent.NetworkId == nil {
		return false, fmt.Errorf("compute invoice %s has no network of its own to credit", intent.IntentId)
	}
	if intent.Asset == model.CryptoAssetUsdcSolana && (intent.SolanaReference == nil || credit.solanaSignature == "") {
		return false, fmt.Errorf("USDC invoice %s needs its Solana reference and the paying signature", intent.IntentId)
	}
	if intent.CreditedAt != nil || intent.VoidedAt != nil {
		return false, nil
	}
	amount := cryptoComputeCreditNanoUsd(credit.usdNanoCents)
	if amount <= 0 {
		return false, fmt.Errorf("compute invoice %s credits nothing", intent.IntentId)
	}
	deps := cryptoComputeDepsFilled()
	if !deps.Active() {
		return false, errComputeStoreInactive
	}
	// The pinned path must commit the lot with the invoice on its one session.
	pinned := connOwner != nil
	var publish func()
	var lotId string
	if !pinned {
		// the lot first: a credit that fails after it leaves the invoice open, and the next credits nothing more
		lot, err := cryptoCreditComputeLot(ctx, deps, intent, amount)
		if errors.Is(err, errCryptoComputeInvoiceClosed) {
			if current := model.GetCryptoPaymentIntent(ctx, intent.IntentId); current != nil && current.VoidedAt != nil {
				_, err = cryptoReverseComputeLot(ctx, intent.IntentId)
				return false, err
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		lotId = lot.LotId.String()
	}

	now := server.NowUtc()
	server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			credited = false
			publish = nil
			if err := model.LockPaymentNetworkInTx(tx, ctx, *intent.NetworkId); err != nil {
				server.Raise(err)
			}
			if !cryptoClaimIntentInTx(tx, clientSession, intent, credit, now) {
				return
			}
			if pinned {
				// The claim locks the same row as the unlink. Use its committed
				// destination and value, never stale fields of the scanner.
				current := model.GetCryptoPaymentIntentInTx(tx, ctx, intent.IntentId)
				if current == nil || current.Item != CryptoItemComputeCredits || current.NetworkId == nil ||
					*current.NetworkId != *intent.NetworkId || current.UnlinkedAt != nil || current.RefundedAt != nil ||
					current.CreditedUsdNanoCents == nil || cryptoComputeCreditNanoUsd(*current.CreditedUsdNanoCents) != amount {
					server.Raise(errCryptoComputeInvoiceClosed)
				}
				answer, finish, err := sidecarcontroller.ComputeCreditCryptoInTx(
					deps.Env(), ctx, core.DbTxOf(tx), deps.Ledger, *current.NetworkId, intent.IntentId.String(), amount, now,
				)
				server.Raise(err)
				if answer.Lot == nil || answer.Lot.ReversedTime != nil {
					server.Raise(errCryptoComputeLotReversed)
				}
				publish = finish
				lotId = answer.Lot.LotId.String()
			}
			cryptoCreditReceiptsInTx(tx, ctx, intent, credit)
			addSalesPaymentNoticeInTx(tx, func() *model.SalesPaymentNotice {
				notice := cryptoSalesNotice(intent, credit, false, 0, intent.RefundSecret != nil)
				notice.Item = fmt.Sprintf("Compute credits, $%d", amount/sidecarmodel.ComputeCreditNanoUsd)
				return notice
			})
			credited = true
		}, server.TxReadCommitted)
	}, func(err error) {
		credited = false
		returnErr = err
	})
	if returnErr != nil {
		return false, returnErr
	}
	if !credited {
		// another credit won the one-shot, which credited the same lot, or a void did: a voided invoice buys nothing,
		// and on a pinned session the sweep reverses its lot
		if !pinned {
			if again := model.GetCryptoPaymentIntentInConn(connOwner, ctx, intent.IntentId); again != nil && again.VoidedAt != nil {
				if _, err := cryptoReverseComputeLot(ctx, intent.IntentId); err != nil {
					return false, err
				}
			}
		}
		return false, nil
	}
	if publish != nil {
		publish()
	}
	cryptoPayCredits.WithLabelValues(intent.Asset, intent.Delivery, cryptoCreditTiming(credit.late)).Inc()
	glog.Infof("[cryptopay]credited compute invoice %s (%s, lot %s)\n", intent.IntentId, intent.Asset, lotId)
	return true, nil
}

// An obsolete reader of a now unlinked invoice cannot recreate its raw
// lot reference. A void, refund or change of network also closes it.
var errCryptoComputeInvoiceClosed = errors.New("compute invoice no longer open for credit")

// Credits intent's lot of amount once (see the file header), refusing one an orphan already reversed.
func cryptoCreditComputeLot(ctx context.Context, deps ComputeStoreDeps, intent *model.CryptoPaymentIntent, amount int64) (*sidecarmodel.ComputeLot, error) {
	answer, err := sidecarcontroller.ComputeCreditLot(deps.Env(), ctx, deps.Ledger, &sidecarcontroller.ComputeCreditRequest{
		NetworkId: *intent.NetworkId,
		Kind:      sidecarmodel.ComputeLotKindPurchase,
		Market:    sidecarmodel.ComputeMarketCrypto,
		MarketRef: intent.IntentId.String(),
		VerifyInTx: func(tx operator.DbTx) error {
			owned, ok := core.ServerTxOf(tx)
			if !ok || !model.LockCryptoPaymentIntentInTx(owned, ctx, intent.IntentId) {
				return errCryptoComputeInvoiceClosed
			}
			current := model.GetCryptoPaymentIntentInTx(owned, ctx, intent.IntentId)
			if current == nil || current.Item != CryptoItemComputeCredits || current.NetworkId == nil ||
				*current.NetworkId != *intent.NetworkId || current.UnlinkedAt != nil || current.VoidedAt != nil || current.RefundedAt != nil {
				return errCryptoComputeInvoiceClosed
			}
			return nil
		},
		AmountNanoUsd: amount,
	})
	if err != nil {
		return nil, fmt.Errorf("compute invoice %s: the lot: %w", intent.IntentId, err)
	}
	if answer.Lot == nil || answer.Lot.ReversedTime != nil {
		return nil, fmt.Errorf("compute invoice %s: %w", intent.IntentId, errCryptoComputeLotReversed)
	}
	if answer.Flagged {
		glog.Errorf("[cryptopay]compute invoice %s was credited past its network's limits; flagged for review\n", intent.IntentId)
	}
	return answer.Lot, nil
}

// The sweep's settings (QD-702).
type CryptoComputeSettings struct {
	// The most invoices one sweep credits, and the most it reverses: 500, the rest left for the next.
	SweepBatchCount int
}

// The defaults, the only place one is set.
func DefaultCryptoComputeSettings() *CryptoComputeSettings {
	return &CryptoComputeSettings{SweepBatchCount: 500}
}

// The sweep's settings. Replaceable only by tests.
var cryptoComputeSettings = DefaultCryptoComputeSettings()

// What one sweep did.
type CryptoComputeLotSweepResult struct {
	Credited int `json:"credited"`
	Reversed int `json:"reversed"`
	Errors   int `json:"errors"`
}

// Brings the ledger's crypto lots to the invoices' state (see the file header): each credited invoice owing its lot is
// credited it, at the value the rail credited, and each lot of a voided invoice or of one whose payment left the chain
// is reversed. Nothing where the binary links no compute ledger. Call it on no pinned session: it takes connections of
// its own. A failure is logged and counted, and the next sweep tries again.
func CryptoComputeLotSweep(ctx context.Context) (result *CryptoComputeLotSweepResult) {
	result = &CryptoComputeLotSweepResult{}
	deps := cryptoComputeDepsFilled()
	if !deps.Active() {
		return result
	}
	// a failed read never reaches the scan or the run that called the sweep
	server.HandleError(func() {
		cryptoComputeLotSweepRun(ctx, deps, result)
	}, func(err error) {
		glog.Errorf("[cryptopay]the compute lot sweep stopped: %s\n", err)
		result.Errors += 1
	})
	return result
}

// One sweep's passes; a failed read raises.
func cryptoComputeLotSweepRun(ctx context.Context, deps ComputeStoreDeps, result *CryptoComputeLotSweepResult) {
	for _, intent := range model.ListCryptoComputeIntentsOwingLot(ctx, cryptoComputeSettings.SweepBatchCount) {
		if intent.CreditedUsdNanoCents == nil || *intent.CreditedUsdNanoCents <= 0 {
			glog.Errorf("[cryptopay]compute invoice %s was credited with no value; its lot is for an operator\n", intent.IntentId)
			result.Errors += 1
			continue
		}
		if _, err := cryptoCreditComputeLot(ctx, deps, intent, cryptoComputeCreditNanoUsd(*intent.CreditedUsdNanoCents)); err != nil {
			glog.Errorf("[cryptopay]compute invoice %s owes its lot: %s\n", intent.IntentId, err)
			result.Errors += 1
			continue
		}
		result.Credited += 1
	}
	for _, intentId := range model.ListCryptoComputeIntentsOwingReversal(ctx, cryptoComputeSettings.SweepBatchCount) {
		reversed, err := cryptoReverseComputeLot(ctx, intentId)
		if err != nil {
			glog.Errorf("[cryptopay]compute invoice %s owes its lot's reversal: %s\n", intentId, err)
			result.Errors += 1
			continue
		}
		if reversed != nil && reversed.Reversed {
			result.Reversed += 1
			glog.Infof("[cryptopay]reversed compute invoice %s's lot: its invoice was voided or its payment left the chain\n", intentId)
		}
	}
}

// Reverses the lot of the compute invoice intentId (§48.8, §9.12): a payment that left the chain at its final depth, or
// a voided invoice. Not a chargeback: the network is not suspended. Nil where no lot was credited for it.
func cryptoReverseComputeLot(ctx context.Context, intentId server.Id) (*sidecarcontroller.ComputeReverseAnswer, error) {
	deps := cryptoComputeDepsFilled()
	if !deps.Active() {
		return nil, errComputeStoreInactive
	}
	return sidecarcontroller.ComputeReverseLot(deps.Env(), ctx, deps.Ledger, &sidecarcontroller.ComputeReverseRequest{
		Market:    sidecarmodel.ComputeMarketCrypto,
		MarketRef: intentId.String(),
	})
}
