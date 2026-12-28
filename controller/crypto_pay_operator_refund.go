package controller

// `bringyourctl crypto refund` (owner decision 3, 2026-12-10: "Add them"):
// records the owner's refund of a crypto purchase and takes back what the
// purchase bought. The coins are the owner's to send, by hand from the cold
// wallet; this only records it. A refund starts only when the customer asks
// for one (owner, 2026-11-11), and nothing here offers one.
//
// It refunds:
//   - a payment by its refund code (--refund-code), the value its buyer
//     received with the invoice and presents to claim a refund
//     (model/crypto_payment_refund_model.go): a crypto invoice or a payment of
//     the old Solana Pay endpoints made with shows_refund_code, which its
//     credit unlinked from the account it paid for. The code's keyed hash finds the payment, and the pointers
//     it derives find exactly what the payment bought and nothing else, never
//     by network or amount. It is the only way to what such a payment bought:
//     nothing the server keeps derives it;
//   - a crypto invoice (--intent) with no refund code: one whose client did
//     not show it (shows_refund_code), or made before refund codes, linked to
//     its network, or unlinked 30 days after its credit, through the
//     invoice's old unlink pointer, keyed by its id (model
//     crypto_payment_return_model.go). An invoice that keeps a refund hash is
//     refused here: its refund needs its code;
//   - a payment of the old Solana Pay endpoints (--reference) with no refund
//     code, the same way: POST /solana/payment-intent (a plan, its renewal keyed by
//     the reference, or by the signature for the credits of 2025-09-06 to
//     2025-09-09) and POST /pay/data/solana-intent (a data pack, its balance
//     keyed by the reference as its purchase token), linked or unlinked.
//
// What still runs ends at the commit's time, through the end paths: a plan's
// renewal, its Pro balance and the running Pro cycle grant
// (EndReconciledEntitlementForTransactionsInTx), a data pack's balance, a data
// code (voided when unredeemed, its balance ended when redeemed), a gift
// order's unredeemed codes (RefundCryptoGiftOrderInTx: a redeemed gift code's
// year never ends, decision 16). What is over already is only marked. Each
// renewal window and data balance the refund covers gets a refund marker
// (model AddCryptoRefundMarkersInTx), so the revenue and the data-pack
// fulfilment stop counting it. The refund itself is the payment's refunded
// event, with the address the coins go to and, when given, the outgoing
// transaction: an invoice's refunded_at is its one-shot, an old endpoint
// payment's refunded event is its own.
//
// The dry run reads the payment and what it bought in one read-only
// transaction, decides, and prints a digest of everything the refund acts on.
// --commit --expect=<digest> takes the payment's row lock, reads and decides
// again in its transaction, refuses unless the digest is the same, and writes
// it all in that transaction, so a stale dry run or a repeated commit writes
// nothing. Every refund destination is screened against OFAC's addresses
// first (mmm/BTCPAY.md §17.3): a match, or an address the list cannot screen,
// records nothing.
//
// A payment unlinked before the unlink kept its pointer, or a data pack of
// the old endpoint credited before its balance kept the reference, has
// nothing anyone can find: its refund ends nothing, says so, and is recorded.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server/core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	// the refund can be recorded
	CryptoRefundStateRefund = "refund"
	// a commit recorded it
	CryptoRefundStateRefunded = "refunded"
	// a check failed; nothing will be written
	CryptoRefundStateRefused = "refused"
)

var ErrCryptoRefundRefused = errors.New("crypto refund: refused; nothing was written")

var ErrCryptoRefundDigestMismatch = errors.New("crypto refund: --expect is not the digest of this refund now; nothing was written; run the dry run again")

// A refund of an old endpoint's payment that was refunded in the meantime.
var errCryptoRefundSolanaRefused = errors.New("the payment was refunded already")

// What a refund takes back: a payment by its refund code, a crypto invoice by
// its id, or a payment of the old Solana Pay endpoints by its reference.
// Exactly one is set; the refund of a refund code names the payment it found
// in IntentId or SolanaReference beside it.
type CryptoRefundTarget struct {
	IntentId        *server.Id
	SolanaReference string
	// the buyer's refund code (model.FormatCryptoRefundCode)
	RefundCode string
}

// The target as the dry run and the audit name it, never with the refund
// code itself.
func (self CryptoRefundTarget) String() string {
	byCode := ""
	if self.RefundCode != "" {
		byCode = " by its refund code"
	}
	switch {
	case self.IntentId != nil:
		return "invoice " + self.IntentId.String() + byCode
	case self.SolanaReference != "":
		return "solana payment " + self.SolanaReference + byCode
	case self.RefundCode != "":
		return "a refund code"
	}
	return "nothing"
}

// What a refund buys back, by the purchase's delivery.
const (
	cryptoRefundKindCompute = "compute"
	cryptoRefundKindPlan    = "plan"
	cryptoRefundKindData    = "data"
	cryptoRefundKindCode    = "code"
	cryptoRefundKindGift    = "gift"
)

// A refund as the dry run reads it and the commit writes it. It has no email
// and no status token.
type CryptoRefundPlan struct {
	// when the plan was read
	Time   time.Time
	Target CryptoRefundTarget
	State  string
	// why the refund is refused; empty unless the state is refused
	Refusals []string

	// the coin, what was bought (an invoice's item, a Solana Pay intent's
	// plan), how (an invoice's delivery; "" for a Solana Pay payment) and the
	// market its renewal and its events are under
	Asset    string
	Item     string
	Delivery string
	Market   string
	// plan, data, code or gift
	Kind string
	// the payment's network while it is linked; nil once unlinked, and for a
	// code
	NetworkId  *server.Id
	CreditedAt *time.Time
	// the invoice's unlink, or whether the Solana Pay payment is unlinked
	UnlinkedAt *time.Time
	PastUnlink bool
	// the signature that paid a Solana Pay payment
	Signature string
	// what was received, atomic and in coin units
	ReceivedAtomic int64
	Received       string
	// where the coins go (canonical), and the outgoing transaction when the
	// owner gave it
	PayoutAddress string
	ReturnTx      string

	// what the payment bought, as found: running ones end at the commit, the
	// others are over already
	Renewals []*model.CryptoRefundRenewal
	// the renewals' transaction ids a goodwill marker keeps running: no end
	// path ends them
	GoodwillKept map[string]bool
	Balances     []*model.CryptoRefundBalance
	Codes        []*model.CryptoRefundCode
	// a gift order's invoice: the order, and what its refund voids now
	GiftOrderId *server.Id
	Gift        *CryptoOperatorGiftRefund
	// why nothing was found to end, when nothing was
	NothingFound string

	// the digest of what the refund acts on, set when the state is refund or
	// refunded
	Digest string

	// a commit: the networks whose balances it ended, and its refunded event
	EndedNetworkIds []server.Id
	EventId         *server.Id

	// the first refusal, as CryptoOperatorRefund returns it
	refusal error
	intent  *model.CryptoPaymentIntent
	// a data code's purchase event, as the codes hold it now
	codePurchaseEventId string
	// Private reference for a statutory refund, never part of the payment receipt.
	computeReference string
	finishCompute    func()
}

func (self *CryptoRefundPlan) refuse(err error) {
	if self.refusal == nil {
		self.refusal = err
	}
	self.Refusals = append(self.Refusals, err.Error())
}

// The first refusal, nil unless the state is refused.
func (self *CryptoRefundPlan) RefusalError() error {
	return self.refusal
}

// Whether an end time the plan reads is past the plan's own: what a commit
// ends.
func (self *CryptoRefundPlan) Running(endTime time.Time) bool {
	return self.Time.Before(endTime)
}

// The dry run. It reads in one read-only
// transaction and writes nothing.
func CryptoOperatorPlanRefund(
	ctx context.Context,
	target CryptoRefundTarget,
	payoutAddress string,
	returnTx string,
) (plan *CryptoRefundPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readCryptoRefundPlanInTx(tx, ctx, target, payoutAddress, returnTx, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Records the refund when the digest of the plan it reads again under the
// payment's row lock is expect. It returns that plan, and an error when it
// refuses (the first refusal) or fails, in which case nothing was written.
// After it commits, the Pro cache of each network it ended a balance of is
// refreshed.
func CryptoOperatorCommitRefund(
	clientSession *session.ClientSession,
	target CryptoRefundTarget,
	payoutAddress string,
	returnTx string,
	expect string,
) (plan *CryptoRefundPlan, returnErr error) {
	ctx := clientSession.Ctx
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitCryptoRefundInTx(tx, ctx, target, payoutAddress, returnTx, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.State = CryptoRefundStateRefused
			plan.EndedNetworkIds = nil
			plan.EventId = nil
		}
		returnErr = err
	})
	if returnErr != nil || plan == nil || plan.State != CryptoRefundStateRefunded {
		return
	}
	if plan.finishCompute != nil {
		plan.finishCompute()
		plan.finishCompute = nil
	}
	for _, networkId := range plan.EndedNetworkIds {
		model.UpdateProNetwork(ctx, networkId)
	}
	glog.Infof("[cryptopay]refund: %s refunded, digest %s\n", plan.Target, plan.Digest)
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the first write; any failure after it raises, which
// rolls the whole refund back.
func commitCryptoRefundInTx(
	tx server.PgTx,
	ctx context.Context,
	target CryptoRefundTarget,
	payoutAddress string,
	returnTx string,
	expect string,
	now time.Time,
) (*CryptoRefundPlan, error) {
	// a concurrent refund of the payment waits here, and then reads it
	// refunded. A refund code's payment is found by its hash first
	lockTarget := target
	if target.RefundCode != "" {
		lockTarget = cryptoRefundCodeTargetInTx(tx, ctx, target.RefundCode)
	}
	switch {
	case lockTarget.IntentId != nil:
		model.LockCryptoPaymentIntentInTx(tx, ctx, *lockTarget.IntentId)
	case lockTarget.SolanaReference != "":
		model.LockSolanaPaymentIntentInTx(tx, ctx, lockTarget.SolanaReference)
	}
	plan := readCryptoRefundPlanInTx(tx, ctx, target, payoutAddress, returnTx, now)
	if plan.State == CryptoRefundStateRefused {
		return plan, plan.refusal
	}
	if plan.Digest != expect {
		return plan, ErrCryptoRefundDigestMismatch
	}
	// the payment the plan found: a refund code's, or the one named
	target = plan.Target

	details := map[string]any{
		"asset":           plan.Asset,
		"item":            plan.Item,
		"received_atomic": fmt.Sprintf("%d", plan.ReceivedAtomic),
		"payout_address":  plan.PayoutAddress,
		"leg":             model.PaymentReconcileLegOperatorRefund,
	}
	if plan.ReturnTx != "" {
		details["return_tx"] = plan.ReturnTx
	}
	if plan.PastUnlink {
		details["past_unlink"] = true
	}
	if target.RefundCode != "" {
		// found by its buyer's refund code, which the event never holds
		details["by_refund_code"] = true
	}
	evidence := ""
	if target.IntentId != nil {
		// the invoice's one-shot
		if !model.MarkCryptoPaymentIntentRefundedInTx(tx, ctx, *target.IntentId, now) {
			server.Raise(errCryptoRefundRefused)
		}
		evidence = target.IntentId.String()
	} else {
		// the refunded event below is the payment's one-shot, under its row
		// lock
		details["signature"] = plan.Signature
		evidence = target.SolanaReference
	}

	endedNetworkIds := []server.Id{}
	markerTransactionIds := []string{}
	markerBalanceIds := []server.Id{}
	switch plan.Kind {
	case cryptoRefundKindCompute:
		// The inspected digest, invoice one-shot and statutory refund reverse
		// in one transaction. No ordinary store or Pro grant is touched.
		deps := cryptoComputeDepsFilled()
		if !deps.Active() {
			server.Raise(errComputeStoreInactive)
		}
		answer, finish, err := sidecarcontroller.ComputeReverseLotInTx(deps.Env(), ctx, core.DbTxOf(tx), deps.Ledger, &sidecarcontroller.ComputeReverseRequest{
			Market:    sidecarmodel.ComputeMarketCrypto,
			MarketRef: plan.computeReference,
		}, now)
		server.Raise(err)
		if answer.Lot == nil || !answer.Reversed {
			server.Raise(errCryptoRefundRefused)
		}
		plan.finishCompute = finish
	case cryptoRefundKindGift:
		// only the unredeemed codes are refunded, and paid back; a redeemed
		// code's year never ends. The order is not named: the event keeps the
		// invoice's id
		refund := model.RefundCryptoGiftOrderInTx(tx, ctx, *plan.GiftOrderId, now)
		if refund != nil && refund.FinalSale {
			server.Raise(errCryptoRefundGiftFinalSale)
		}
		if refund == nil || refund.Refunded == 0 {
			server.Raise(errCryptoRefundGiftNothingRefundable)
		}
		plan.Gift = cryptoOperatorGiftRefund(plan.intent, plan.ReceivedAtomic, refund)
		details["gift_codes_refunded"] = refund.Refunded
		details["gift_codes_redeemed"] = refund.Redeemed
		details["refund_atomic"] = fmt.Sprintf("%d", plan.Gift.RefundAtomic)

	case cryptoRefundKindPlan:
		for _, renewal := range plan.Renewals {
			if !slices.Contains(markerTransactionIds, renewal.TransactionId) {
				markerTransactionIds = append(markerTransactionIds, renewal.TransactionId)
			}
		}
		if 0 < len(markerTransactionIds) {
			endedNetworkIds = append(endedNetworkIds, model.EndReconciledEntitlementForTransactionsInTx(
				tx, ctx, plan.Market, markerTransactionIds, now,
			)...)
		}

	case cryptoRefundKindCode:
		if 0 < len(plan.Codes) {
			_, _, ended := model.ClawbackBalanceCodesForPurchaseEventInTx(tx, ctx, plan.codePurchaseEventId, now)
			endedNetworkIds = append(endedNetworkIds, ended...)
		}
		for _, code := range plan.Codes {
			if code.RedeemBalanceId != nil {
				markerBalanceIds = append(markerBalanceIds, *code.RedeemBalanceId)
			}
		}

	case cryptoRefundKindData:
		for _, balance := range plan.Balances {
			if networkId := model.EndCryptoRefundBalanceInTx(tx, ctx, balance.BalanceId, now); networkId != nil {
				endedNetworkIds = append(endedNetworkIds, *networkId)
			}
			markerBalanceIds = append(markerBalanceIds, balance.BalanceId)
		}
	}

	runId := server.NewId()
	endedNetworkIds = append(endedNetworkIds, model.AddCryptoRefundMarkersInTx(tx, ctx, runId, plan.Market, markerTransactionIds, markerBalanceIds, now)...)
	event := &model.PaymentReconciliationEvent{
		RunId:     runId,
		Store:     plan.Market,
		NetworkId: plan.NetworkId,
		Action:    model.PaymentReconcileActionRefunded,
		Evidence:  evidence,
		Details:   details,
	}
	server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, event))

	for _, networkId := range endedNetworkIds {
		if !slices.Contains(plan.EndedNetworkIds, networkId) {
			plan.EndedNetworkIds = append(plan.EndedNetworkIds, networkId)
		}
	}
	plan.EventId = &event.EventId
	plan.State = CryptoRefundStateRefunded
	return plan, nil
}

// Reads the payment and what it bought at now, checks the destination, and
// decides. The caller's transaction may be read only.
func readCryptoRefundPlanInTx(
	tx server.PgTx,
	ctx context.Context,
	target CryptoRefundTarget,
	payoutAddress string,
	returnTx string,
	now time.Time,
) *CryptoRefundPlan {
	plan := &CryptoRefundPlan{
		Time:          now,
		Target:        target,
		State:         CryptoRefundStateRefused,
		PayoutAddress: strings.TrimSpace(payoutAddress),
		ReturnTx:      strings.TrimSpace(returnTx),
		GoodwillKept:  map[string]bool{},
	}
	switch {
	case target.RefundCode != "" && target.IntentId == nil && target.SolanaReference == "":
		secret, ok := model.ParseCryptoRefundCode(target.RefundCode)
		if !ok {
			plan.refuse(errors.New("that is not a refund code"))
			return plan
		}
		found := cryptoRefundCodeTargetInTx(tx, ctx, target.RefundCode)
		switch {
		case found.IntentId != nil:
			plan.Target = found
			if !readCryptoRefundInvoiceInTx(tx, ctx, plan, *found.IntentId, model.CryptoInvoiceUnlinkKeys(*found.IntentId, secret)) {
				return plan
			}
		case found.SolanaReference != "":
			plan.Target = found
			if !readCryptoRefundSolanaPaymentInTx(tx, ctx, plan, found.SolanaReference, model.SolanaPaymentUnlinkKeys(found.SolanaReference, secret)) {
				return plan
			}
		default:
			plan.refuse(errors.New("no credited payment has that refund code: a payment keeps it from its credit on"))
			return plan
		}
	case target.IntentId != nil && target.SolanaReference == "" && target.RefundCode == "":
		if !readCryptoRefundInvoiceInTx(tx, ctx, plan, *target.IntentId, nil) {
			return plan
		}
	case target.IntentId == nil && target.SolanaReference != "" && target.RefundCode == "":
		if !readCryptoRefundSolanaPaymentInTx(tx, ctx, plan, target.SolanaReference, nil) {
			return plan
		}
	default:
		plan.refuse(errors.New("name exactly one of a refund code, an invoice and a Solana Pay reference"))
		return plan
	}

	plan.Received = cryptoFormatAtomic(plan.ReceivedAtomic, cryptoAssetDecimals(plan.Asset))
	if len(plan.Refusals) == 0 {
		plan.State = CryptoRefundStateRefund
		plan.Digest = cryptoRefundDigest(plan)
	}
	return plan
}

// cryptoRefundCodeTargetInTx is the payment a refund code names, by its refund
// hash (or, credited by an older build and not unlinked yet, its secret): a
// crypto invoice's id, or an old endpoint's reference, with the code; neither
// when no credited payment has it, or the code is not one.
func cryptoRefundCodeTargetInTx(tx server.PgTx, ctx context.Context, refundCode string) CryptoRefundTarget {
	target := CryptoRefundTarget{RefundCode: refundCode}
	secret, ok := model.ParseCryptoRefundCode(refundCode)
	if !ok {
		return target
	}
	if intent := model.GetCryptoPaymentIntentByRefundSecretInTx(tx, ctx, secret); intent != nil {
		target.IntentId = &intent.IntentId
	} else if reference, ok := model.GetSolanaPaymentIntentByRefundSecretInTx(tx, ctx, secret); ok {
		target.SolanaReference = reference
	}
	return target
}

// A payment that keeps a refund hash was unlinked from what it bought at its
// credit: only its refund code finds that.
var errCryptoRefundNeedsCode = errors.New("the payment was unlinked from what it bought with its refund code shown, and only that code finds it: ask the buyer for it and refund with --refund-code")

// The invoice and what it bought, and the destination, checked before what
// the invoice bought, as the refund has always checked it. keys find what an
// unlinked invoice bought: a refund code's (model.CryptoInvoiceUnlinkKeys with
// its secret), or nil for the invoice's old pointer, keyed by its id, which an
// invoice that keeps a refund hash refuses. false when the invoice is refused
// before anything else is read: it does not exist, was never credited, or was
// refunded already.
func readCryptoRefundInvoiceInTx(tx server.PgTx, ctx context.Context, plan *CryptoRefundPlan, intentId server.Id, keys *model.CryptoUnlinkKeys) bool {
	intent := model.GetCryptoPaymentIntentInTx(tx, ctx, intentId)
	if intent == nil {
		plan.refuse(errors.New("no such invoice"))
		return false
	}
	if keys == nil {
		if intent.RefundHash != nil {
			plan.refuse(errCryptoRefundNeedsCode)
			return false
		}
		keys = model.CryptoInvoiceUnlinkKeys(intentId, nil)
	}
	plan.intent = intent
	plan.Asset = intent.Asset
	plan.Item = intent.Item
	plan.Delivery = intent.Delivery
	plan.Market = cryptoAssetMarket(intent.Asset)
	plan.NetworkId = intent.NetworkId
	plan.CreditedAt = intent.CreditedAt
	plan.UnlinkedAt = intent.UnlinkedAt
	plan.PastUnlink = intent.UnlinkedAt != nil
	if intent.CreditedAt == nil {
		plan.refuse(errors.New("the invoice was never credited: void it instead"))
		return false
	}
	if intent.RefundedAt != nil {
		plan.refuse(errCryptoRefundRefused)
		return false
	}
	if plan.Market == "" {
		plan.refuse(fmt.Errorf("the invoice has an unknown asset %s", intent.Asset))
		return false
	}
	cryptoRefundCheckDestination(plan)

	// what was received: the credited receipts, or a USDC invoice's quote,
	// which its Solana payment covered
	for _, receipt := range model.GetCryptoPaymentReceiptsForIntentInTx(tx, ctx, intentId) {
		if receipt.State == model.CryptoReceiptStateCredited {
			plan.ReceivedAtomic += receipt.AmountAtomic
		}
	}
	if intent.Asset == model.CryptoAssetUsdcSolana {
		plan.ReceivedAtomic = intent.AmountAtomic
	}

	linked := intent.UnlinkedAt == nil
	switch {
	case intent.Item == CryptoItemComputeCredits:
		plan.Kind = cryptoRefundKindCompute
		plan.computeReference = intentId.String()
		if !linked {
			plan.computeReference = keys.ComputeLotReference()
		}
		deps := cryptoComputeDepsFilled()
		if !deps.Active() {
			plan.refuse(errComputeStoreInactive)
			return false
		}
		lot, err := sidecarmodel.ComputeLotByMarketRefInTx(deps.Env(), ctx, core.DbTxOf(tx), sidecarmodel.ComputeMarketCrypto, plan.computeReference, false)
		server.Raise(err)
		if lot == nil || lot.ReversedTime != nil || linked && (intent.NetworkId == nil || lot.NetworkId != *intent.NetworkId) {
			plan.refuse(errCryptoRefundRefused)
			return false
		}
	case cryptoGiftInvoice(intent):
		plan.Kind = cryptoRefundKindGift
		// a gift order's invoice refunds only its unredeemed codes
		// (model.RefundCryptoGiftOrderInTx); once unlinked the order is
		// found by its codes' base, the invoice's pointer
		if linked {
			plan.GiftOrderId = model.GetCryptoGiftOrderIdInTx(tx, ctx, intentId)
		} else {
			plan.GiftOrderId = model.GetGiftOrderIdByPurchaseEventBaseInTx(tx, ctx, keys.GiftPurchaseEventBase())
		}
		if plan.GiftOrderId == nil {
			plan.refuse(errors.New("the gift invoice's order cannot be found (it was unlinked before the unlink kept its pointer): settle it with its buyer by hand"))
			return true
		}
		preview := model.PreviewCryptoGiftOrderRefundInTx(tx, ctx, *plan.GiftOrderId)
		switch {
		case preview != nil && preview.FinalSale:
			plan.refuse(errCryptoRefundGiftFinalSale)
		case preview == nil || preview.Refunded == 0:
			plan.refuse(errCryptoRefundGiftNothingRefundable)
		default:
			plan.Gift = cryptoOperatorGiftRefund(intent, plan.ReceivedAtomic, preview)
		}

	case slices.Contains(cryptoPayKnownPlans, intent.Item):
		plan.Kind = cryptoRefundKindPlan
		transactionId := ""
		if linked {
			_, transactionId = model.CryptoPaymentRenewalHandle(intent)
		} else {
			transactionId = keys.RenewalTransactionId(intent.Asset)
		}
		if transactionId != "" {
			plan.Renewals = model.GetCryptoRefundRenewalsInTx(tx, ctx, plan.Market, []string{transactionId})
			plan.GoodwillKept = model.CryptoRefundGoodwillKeptInTx(tx, ctx, plan.Market, []string{transactionId}, plan.Time)
		}
		if linked && intent.NetworkId != nil {
			for _, renewal := range plan.Renewals {
				if renewal.NetworkId != *intent.NetworkId {
					plan.refuse(fmt.Errorf("a renewal of network %s carries the invoice's transaction id, not the invoice's network %s: settle it by hand", renewal.NetworkId, *intent.NetworkId))
				}
			}
		}
		if len(plan.Renewals) == 0 {
			plan.NothingFound = cryptoRefundNothingFound(linked, "renewal")
		}

	case intent.Delivery == model.CryptoDeliveryCode:
		plan.Kind = cryptoRefundKindCode
		if linked {
			plan.codePurchaseEventId = model.CryptoPaymentPurchaseEventId(intentId)
		} else {
			plan.codePurchaseEventId = keys.CodePurchaseEventId()
		}
		plan.Codes = model.GetCryptoRefundCodesInTx(tx, ctx, plan.codePurchaseEventId)
		for _, code := range plan.Codes {
			if code.RedeemBalanceId != nil {
				if balance := model.GetCryptoRefundBalanceInTx(tx, ctx, *code.RedeemBalanceId); balance != nil {
					plan.Balances = append(plan.Balances, balance)
				}
			}
		}
		if len(plan.Codes) == 0 {
			plan.NothingFound = cryptoRefundNothingFound(linked, "data code")
		}

	default:
		plan.Kind = cryptoRefundKindData
		if linked {
			if intent.BalanceId != nil {
				if balance := model.GetCryptoRefundBalanceInTx(tx, ctx, *intent.BalanceId); balance != nil {
					plan.Balances = append(plan.Balances, balance)
				}
			}
		} else {
			plan.Balances = model.GetCryptoRefundBalancesByPurchaseTokenInTx(tx, ctx, keys.BalancePurchaseToken())
		}
		for _, balance := range plan.Balances {
			if balance.Pro {
				plan.refuse(fmt.Errorf("balance %s the data pack names carries Pro: settle it by hand", balance.BalanceId))
			}
		}
		if len(plan.Balances) == 0 {
			plan.NothingFound = cryptoRefundNothingFound(linked, "data balance")
		}
	}
	return true
}

// The old endpoints' payment and what it bought, and the destination, checked
// first. keys find what an unlinked payment bought: a refund code's, or nil
// for the payment's old pointer, keyed by its reference, which a payment that
// keeps a refund hash refuses. false when it is refused before anything else
// is read: there is no such payment, it pays a crypto invoice, it was never
// paid, or it was refunded already.
func readCryptoRefundSolanaPaymentInTx(tx server.PgTx, ctx context.Context, plan *CryptoRefundPlan, reference string, keys *model.CryptoUnlinkKeys) bool {
	plan.Asset = model.CryptoAssetUsdcSolana
	plan.Market = model.SubscriptionMarketSolana
	solanaIntent := model.GetSolanaPaymentIntentInTx(tx, ctx, reference)
	if solanaIntent == nil {
		plan.refuse(errors.New("no Solana Pay payment has that reference"))
		return false
	}
	if keys == nil {
		if solanaIntent.RefundHash != nil {
			plan.refuse(errCryptoRefundNeedsCode)
			return false
		}
		keys = model.SolanaPaymentUnlinkKeys(reference, nil)
	}
	plan.Item = solanaIntent.SubscriptionPlan
	if invoice := model.GetCryptoPaymentIntentBySolanaReferenceInTx(tx, ctx, reference); invoice != nil {
		plan.refuse(fmt.Errorf("the reference is crypto invoice %s's: refund it with crypto refund --intent=%s", invoice.IntentId, invoice.IntentId))
		return false
	}
	if solanaIntent.TxSignature == nil {
		plan.refuse(errors.New("the Solana Pay intent was never paid: there is nothing to refund"))
		return false
	}
	plan.Signature = *solanaIntent.TxSignature
	if model.SolanaPaymentRefundedInTx(tx, ctx, reference) {
		plan.refuse(errCryptoRefundSolanaRefused)
		return false
	}
	cryptoRefundCheckDestination(plan)

	// the zero id is no network: the unlink dropped it
	linked := solanaIntent.NetworkId != (server.Id{})
	plan.PastUnlink = !linked
	if linked {
		networkId := solanaIntent.NetworkId
		plan.NetworkId = &networkId
	}
	matchesNetwork := func(networkId server.Id) bool {
		if linked && networkId != solanaIntent.NetworkId {
			plan.refuse(fmt.Errorf("what network %s holds carries the payment's id, not the payment's network %s: settle it by hand", networkId, solanaIntent.NetworkId))
			return false
		}
		return true
	}
	if solanaIsDataPackPlan(solanaIntent.SubscriptionPlan) {
		plan.Kind = cryptoRefundKindData
		purchaseToken := model.SolanaDataPackPurchaseToken(reference)
		if !linked {
			purchaseToken = keys.SolanaDataPackPurchaseToken()
		}
		for _, balance := range model.GetCryptoRefundBalancesByPurchaseTokenInTx(tx, ctx, purchaseToken) {
			if matchesNetwork(balance.NetworkId) {
				plan.Balances = append(plan.Balances, balance)
				plan.ReceivedAtomic += model.SolanaUsdToMicro(model.NanoCentsToUsd(balance.NetRevenue))
			}
		}
		if len(plan.Balances) == 0 {
			plan.NothingFound = "no data balance carries the payment's reference: the pack was credited before its balance kept it, or its network was deleted; nothing is ended, so end its data by hand if it should stop"
		}
		return true
	}
	plan.Kind = cryptoRefundKindPlan
	transactionIds := []string{reference, plan.Signature}
	if !linked {
		transactionIds = []string{keys.SolanaRenewalTransactionId()}
	}
	for _, renewal := range model.GetCryptoRefundRenewalsInTx(tx, ctx, plan.Market, transactionIds) {
		if matchesNetwork(renewal.NetworkId) {
			plan.Renewals = append(plan.Renewals, renewal)
			plan.ReceivedAtomic += model.SolanaUsdToMicro(model.NanoCentsToUsd(renewal.NetRevenue))
		}
	}
	plan.GoodwillKept = model.CryptoRefundGoodwillKeptInTx(tx, ctx, plan.Market, transactionIds, plan.Time)
	if len(plan.Renewals) == 0 {
		plan.NothingFound = cryptoRefundNothingFound(linked, "renewal")
	}
	return true
}

// Why a refund finds nothing to end: unlinked before the unlink kept its
// pointer, or the network was deleted. Nothing is ended, and the refund is
// recorded.
func cryptoRefundNothingFound(linked bool, what string) string {
	if linked {
		return fmt.Sprintf("no %s of the payment is left (its network was deleted): nothing is ended", what)
	}
	return fmt.Sprintf("no %s carries the payment's unlink pointer: it was unlinked before the unlink kept one, or its network was deleted; nothing is ended, so end what it bought by hand if it still runs", what)
}

// Checks the destination, in the order the refund has always checked it: a
// plausible address of the coin, a TAO address in its canonical form, then
// OFAC's list.
func cryptoRefundCheckDestination(plan *CryptoRefundPlan) {
	if plan.Asset == "" {
		return
	}
	if plan.ReturnTx != "" && !cryptoReturnTxOk(plan.ReturnTx) {
		plan.refuse(errors.New("that does not look like a transaction id or signature"))
	}
	if !cryptoValidRefundAddress(plan.Asset, plan.PayoutAddress) {
		plan.refuse(fmt.Errorf("that does not look like a %s address", plan.Asset))
		return
	}
	if plan.Asset == model.CryptoAssetTao {
		// the customer's own SS58 address, or a quantum-resistant tao_ address
		// written as its SS58 account: the destination is never the observed
		// sender, which may be a mirror, a multisig, a proxy or an exchange
		canonical, err := cryptoTaoRefundAddressCanonical(plan.PayoutAddress)
		if err != nil {
			plan.refuse(fmt.Errorf("that does not look like a TAO address: %w", err))
			return
		}
		plan.PayoutAddress = canonical
	}
	// every refund destination is screened against OFAC's addresses first, in
	// every coin (mmm/BTCPAY.md §17.3): a match, or an address the list cannot
	// screen, records nothing
	if err := cryptoScreenRefundDestination(plan.Asset, plan.PayoutAddress); err != nil {
		plan.refuse(err)
	}
}

// The sha256, in hex, of the canonical text of everything the refund acts on
// or depends on, one fact a line.
func cryptoRefundDigest(plan *CryptoRefundPlan) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	optionalTime := func(t *time.Time) string {
		if t == nil {
			return "none"
		}
		return formatTime(*t)
	}
	optionalId := func(id *server.Id) string {
		if id == nil {
			return "none"
		}
		return id.String()
	}
	lines := []string{
		"urnetwork crypto refund v1",
		"target " + strconv.Quote(plan.Target.String()),
		"asset " + plan.Asset,
		"item " + strconv.Quote(plan.Item),
		"delivery " + plan.Delivery,
		"market " + plan.Market,
		"kind " + plan.Kind,
		"network " + optionalId(plan.NetworkId),
		"credited_at " + optionalTime(plan.CreditedAt),
		"unlinked_at " + optionalTime(plan.UnlinkedAt),
		fmt.Sprintf("past_unlink %t", plan.PastUnlink),
		"signature " + strconv.Quote(plan.Signature),
		fmt.Sprintf("received_atomic %d", plan.ReceivedAtomic),
		"payout_address " + strconv.Quote(plan.PayoutAddress),
		"return_tx " + strconv.Quote(plan.ReturnTx),
	}
	for _, renewal := range plan.Renewals {
		lines = append(lines, fmt.Sprintf(
			"renewal %s %s %s %s %s %s %d goodwill %t",
			renewal.Market,
			strconv.Quote(renewal.TransactionId),
			renewal.NetworkId,
			formatTime(renewal.StartTime),
			formatTime(renewal.EndTime),
			optionalTime(renewal.PaidEndTime),
			renewal.NetRevenue,
			plan.GoodwillKept[renewal.TransactionId],
		))
	}
	for _, balance := range plan.Balances {
		lines = append(lines, fmt.Sprintf(
			"balance %s %s %s %s %d %d pro %t",
			balance.BalanceId,
			balance.NetworkId,
			formatTime(balance.StartTime),
			formatTime(balance.EndTime),
			balance.ByteCount,
			balance.NetRevenue,
			balance.Pro,
		))
	}
	for _, code := range plan.Codes {
		lines = append(lines, fmt.Sprintf(
			"code %s %s %d redeemed %s cancelled %t",
			code.BalanceCodeId,
			strconv.Quote(code.PurchaseEventId),
			code.ByteCount,
			optionalId(code.RedeemBalanceId),
			code.Cancelled,
		))
	}
	if plan.GiftOrderId != nil {
		lines = append(lines, "gift_order "+plan.GiftOrderId.String())
	}
	if gift := plan.Gift; gift != nil {
		lines = append(lines, fmt.Sprintf(
			"gift quantity %d refunded %d redeemed %d void %d",
			gift.Quantity,
			gift.Refunded,
			gift.Redeemed,
			gift.AlreadyVoid,
		))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
