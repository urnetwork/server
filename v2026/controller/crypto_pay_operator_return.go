package controller

// `bringyourctl crypto return` (owner decision 3, 2026-12-10: "Add them"):
// records that the owner sent back, by hand, a crypto payment that bought
// nothing. Crypto a customer paid that no purchase took is held until the
// customer asks for it back, and its return is the owner's (owner,
// 2026-11-11); nothing here sends coins or offers a return. Two payments:
//   - a held receipt of the crypto rail (--asset --receipt): one in review for
//     any reason but orphaned (short or late of its invoice, a second payment,
//     an address no invoice was given, a voided invoice, a sanctions, screen
//     or shape hold, a late payment past the unlink, a credit that kept
//     failing), or one ignored (time-locked, a transparent Zcash output). It
//     moves to returned: it never counts toward a credit
//     (CryptoOperatorCredit), and neither the uncredited gauge nor any alert
//     counts it. A gift invoice it held is unlinked at the next run;
//   - an unfulfilled USDC payment (--usdc-tx): a no_intent or underpaid record
//     of solana_unfulfilled_payment, whose signature nothing credited. It
//     moves to the returned reason: no reconcile leg credits it, a redelivery
//     does not record it again, and neither the gauge nor any alert counts it.
//
// Either way a returned event records it, with the outgoing transaction and
// the destination, which is screened against OFAC's addresses first
// (mmm/BTCPAY.md §17.3): a match, or an address the list cannot screen,
// records nothing. A receipt the sanctions screen held as a match is returned
// only with sanctionsCleared: the owner and counsel cleared the return.
//
// The dry run reads in one read-only transaction and prints the digest of
// everything the return acts on; --commit --expect=<digest> takes the
// payment's row lock, reads and decides again, refuses unless the digest is
// the same, and writes the state and the event in one transaction.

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

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const (
	// the return can be recorded
	CryptoReturnStateReturn = "return"
	// a commit recorded it
	CryptoReturnStateReturned = "returned"
	// a check failed; nothing will be written
	CryptoReturnStateRefused = "refused"
)

var ErrCryptoReturnRefused = errors.New("crypto return: refused; nothing was written")

var ErrCryptoReturnDigestMismatch = errors.New("crypto return: --expect is not the digest of this return now; nothing was written; run the dry run again")

// A return of a payment that was returned in the meantime.
var errCryptoReturnReturned = errors.New("the payment was returned already")

// What a return records: a receipt of the crypto rail by its key, or an
// unfulfilled USDC payment by its signature. Exactly one is set.
type CryptoReturnTarget struct {
	Receipt       *model.CryptoPaymentReceiptKey
	UsdcSignature string
}

// The target as the dry run and the audit name it.
func (self CryptoReturnTarget) String() string {
	if self.Receipt != nil {
		return fmt.Sprintf("receipt %s %s/%s", self.Receipt.Asset, self.Receipt.TxId, self.Receipt.OutputKey)
	}
	return "usdc payment " + self.UsdcSignature
}

// The longest outgoing transaction a return records: past any coin's
// transaction id or signature, and the event's evidence width.
const cryptoReturnTxMaxLength = 128

// A shape check of the outgoing transaction the owner
// gives: a coin's transaction id or signature (hex, base58, a TAO extrinsic's
// block-index), letters, digits and . : _ - only, so the dry run's command
// line prints it as it is.
func cryptoReturnTxOk(returnTx string) bool {
	if returnTx == "" || cryptoReturnTxMaxLength < len(returnTx) {
		return false
	}
	for _, c := range returnTx {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '.', c == ':', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// The receipt states a return takes: held for an operator, or never counted.
var cryptoReturnReceiptStates = []string{
	model.CryptoReceiptStateReview,
	model.CryptoReceiptStateIgnored,
}

// The reasons of the unfulfilled USDC payments a return takes.
var cryptoReturnUsdcReasons = []string{
	model.SolanaUnfulfilledReasonNoIntent,
	model.SolanaUnfulfilledReasonUnderpaid,
}

// A return as the dry run reads it and the commit writes it. It has no email
// and no status token.
type CryptoReturnPlan struct {
	// when the plan was read
	Time   time.Time
	Target CryptoReturnTarget
	State  string
	// why the return is refused; empty unless the state is refused
	Refusals []string

	// the coin, the market its event is under, and what arrived, atomic and
	// in coin units
	Asset        string
	Market       string
	AmountAtomic int64
	Amount       string
	// a receipt: its state and why it is held, its invoice (nil for an
	// address no invoice was given) and that invoice's network while linked,
	// and when it was first seen
	ReceiptState string
	ReviewReason string
	IntentId     *server.Id
	NetworkId    *server.Id
	FirstSeenAt  time.Time
	// a USDC payment: why it bought nothing, the reference it named, its
	// on-chain and record times
	Reason           string
	PaymentReference *string
	TransactionTime  *time.Time
	RecordTime       time.Time
	// where the coins went (canonical), the outgoing transaction, and
	// whether counsel cleared a sanctions hold's return
	Address          string
	ReturnTx         string
	SanctionsCleared bool

	// the digest of what the return acts on, set when the state is return or
	// returned
	Digest string
	// a commit: its returned event
	EventId *server.Id

	refusal error
}

func (self *CryptoReturnPlan) refuse(err error) {
	if self.refusal == nil {
		self.refusal = err
	}
	self.Refusals = append(self.Refusals, err.Error())
}

// The first refusal, nil unless the state is refused.
func (self *CryptoReturnPlan) RefusalError() error {
	return self.refusal
}

// The dry run. It reads in one read-only
// transaction and writes nothing.
func CryptoOperatorPlanReturn(
	ctx context.Context,
	target CryptoReturnTarget,
	address string,
	returnTx string,
	sanctionsCleared bool,
) (plan *CryptoReturnPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readCryptoReturnPlanInTx(tx, ctx, target, address, returnTx, sanctionsCleared, false, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Records the return when the digest of the plan it reads again under the
// payment's row lock is expect. It returns that plan, and an error when it
// refuses (the first refusal) or fails, in which case nothing was written.
func CryptoOperatorCommitReturn(
	clientSession *session.ClientSession,
	target CryptoReturnTarget,
	address string,
	returnTx string,
	sanctionsCleared bool,
	expect string,
) (plan *CryptoReturnPlan, returnErr error) {
	ctx := clientSession.Ctx
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitCryptoReturnInTx(tx, ctx, target, address, returnTx, sanctionsCleared, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.State = CryptoReturnStateRefused
			plan.EventId = nil
		}
		returnErr = err
	})
	if returnErr == nil && plan != nil && plan.State == CryptoReturnStateReturned {
		glog.Infof("[cryptopay]return: %s returned, digest %s\n", plan.Target, plan.Digest)
	}
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the first write; any failure after it raises, which
// rolls the return back.
func commitCryptoReturnInTx(
	tx server.PgTx,
	ctx context.Context,
	target CryptoReturnTarget,
	address string,
	returnTx string,
	sanctionsCleared bool,
	expect string,
	now time.Time,
) (*CryptoReturnPlan, error) {
	plan := readCryptoReturnPlanInTx(tx, ctx, target, address, returnTx, sanctionsCleared, true, now)
	if plan.State == CryptoReturnStateRefused {
		return plan, plan.refusal
	}
	if plan.Digest != expect {
		return plan, ErrCryptoReturnDigestMismatch
	}

	details := map[string]any{
		"asset":          plan.Asset,
		"amount_atomic":  fmt.Sprintf("%d", plan.AmountAtomic),
		"return_tx":      plan.ReturnTx,
		"payout_address": plan.Address,
		"leg":            model.PaymentReconcileLegOperatorReturn,
	}
	evidence := ""
	if receipt := target.Receipt; receipt != nil {
		if !model.MarkCryptoPaymentReceiptReturnedInTx(tx, ctx, *receipt, plan.ReceiptState, now) {
			server.Raise(errCryptoReturnReturned)
		}
		evidence = receipt.TxId
		details["output_key"] = receipt.OutputKey
		details["held_state"] = plan.ReceiptState
		details["review_reason"] = plan.ReviewReason
		if plan.IntentId != nil {
			details["intent_id"] = plan.IntentId.String()
		}
		if plan.SanctionsCleared {
			details["sanctions_cleared"] = true
		}
	} else {
		if !model.MarkUnfulfilledSolanaPaymentReturnedInTx(tx, ctx, target.UsdcSignature, plan.Reason) {
			server.Raise(errCryptoReturnReturned)
		}
		evidence = target.UsdcSignature
		details["reason"] = plan.Reason
	}
	event := &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     plan.Market,
		NetworkId: plan.NetworkId,
		Action:    model.PaymentReconcileActionReturned,
		Evidence:  evidence,
		Details:   details,
	}
	server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, event))
	plan.EventId = &event.EventId
	plan.State = CryptoReturnStateReturned
	return plan, nil
}

// Reads the payment at now, with its row lock when lock (a commit), checks
// the destination, and decides. The caller's transaction may be read only
// when it does not lock.
func readCryptoReturnPlanInTx(
	tx server.PgTx,
	ctx context.Context,
	target CryptoReturnTarget,
	address string,
	returnTx string,
	sanctionsCleared bool,
	lock bool,
	now time.Time,
) *CryptoReturnPlan {
	plan := &CryptoReturnPlan{
		Time:             now,
		Target:           target,
		State:            CryptoReturnStateRefused,
		Address:          strings.TrimSpace(address),
		ReturnTx:         strings.TrimSpace(returnTx),
		SanctionsCleared: sanctionsCleared,
	}
	switch {
	case target.Receipt != nil && target.UsdcSignature == "":
		if !readCryptoReturnReceiptInTx(tx, ctx, plan, *target.Receipt, lock) {
			return plan
		}
	case target.Receipt == nil && target.UsdcSignature != "":
		if !readCryptoReturnUsdcInTx(tx, ctx, plan, target.UsdcSignature, lock) {
			return plan
		}
	default:
		plan.refuse(errors.New("name exactly one of a receipt and a USDC payment"))
		return plan
	}
	if plan.ReturnTx == "" {
		plan.refuse(errors.New("the outgoing transaction is empty: record the return once the coins are sent"))
	} else if !cryptoReturnTxOk(plan.ReturnTx) {
		plan.refuse(errors.New("that does not look like a transaction id or signature"))
	}
	if !cryptoValidRefundAddress(plan.Asset, plan.Address) {
		plan.refuse(fmt.Errorf("that does not look like a %s address", plan.Asset))
	} else {
		if plan.Asset == model.CryptoAssetTao {
			canonical, err := cryptoTaoRefundAddressCanonical(plan.Address)
			if err != nil {
				plan.refuse(fmt.Errorf("that does not look like a TAO address: %w", err))
			} else {
				plan.Address = canonical
			}
		}
		if err := cryptoScreenRefundDestination(plan.Asset, plan.Address); err != nil {
			plan.refuse(err)
		}
	}
	plan.Amount = cryptoFormatAtomic(plan.AmountAtomic, cryptoAssetDecimals(plan.Asset))
	if len(plan.Refusals) == 0 {
		plan.State = CryptoReturnStateReturn
		plan.Digest = cryptoReturnDigest(plan)
	}
	return plan
}

// The held receipt. false when it is refused before the destination is
// checked: there is no such receipt.
func readCryptoReturnReceiptInTx(
	tx server.PgTx,
	ctx context.Context,
	plan *CryptoReturnPlan,
	key model.CryptoPaymentReceiptKey,
	lock bool,
) bool {
	receipt := model.GetCryptoPaymentReceiptInTx(tx, ctx, key, lock)
	if receipt == nil {
		plan.refuse(errors.New("no such receipt"))
		return false
	}
	plan.Asset = receipt.Asset
	plan.Market = cryptoAssetMarket(receipt.Asset)
	plan.AmountAtomic = receipt.AmountAtomic
	plan.ReceiptState = receipt.State
	plan.ReviewReason = receipt.ReviewReason
	plan.IntentId = receipt.IntentId
	plan.FirstSeenAt = receipt.FirstSeenAt
	if receipt.IntentId != nil {
		if intent := model.GetCryptoPaymentIntentInTx(tx, ctx, *receipt.IntentId); intent != nil {
			plan.NetworkId = intent.NetworkId
		}
	}
	if plan.Market == "" {
		plan.refuse(fmt.Errorf("the receipt has an unknown asset %s", receipt.Asset))
	}
	switch {
	case receipt.State == model.CryptoReceiptStateReturned:
		plan.refuse(errCryptoReturnReturned)
	case receipt.State == model.CryptoReceiptStateCredited:
		plan.refuse(errors.New("the receipt is part of a credited payment: refund its invoice with crypto refund --intent"))
	case receipt.State == model.CryptoReceiptStateOrphaned,
		receipt.State == model.CryptoReceiptStateReview && receipt.ReviewReason == model.CryptoReviewReasonOrphaned:
		plan.refuse(errors.New("the receipt left the chain: there are no coins of it to return"))
	case !slices.Contains(cryptoReturnReceiptStates, receipt.State):
		plan.refuse(fmt.Errorf("the receipt is %s: the scanner may still credit it; void its invoice (crypto void) and return it once it is held", receipt.State))
	case receipt.State == model.CryptoReceiptStateReview && receipt.ReviewReason == model.CryptoReviewReasonSanctionsHold && !plan.SanctionsCleared:
		plan.refuse(errors.New("the receipt is held because a sender is on the sanctions list: record its return only once the owner and counsel cleared it (--sanctions-cleared)"))
	}
	return true
}

// The unfulfilled USDC payment. false when it is refused before the
// destination is checked: there is no such record.
func readCryptoReturnUsdcInTx(
	tx server.PgTx,
	ctx context.Context,
	plan *CryptoReturnPlan,
	signature string,
	lock bool,
) bool {
	plan.Asset = model.CryptoAssetUsdcSolana
	plan.Market = model.SubscriptionMarketSolana
	if lock {
		model.LockUnfulfilledSolanaPaymentInTx(tx, ctx, signature)
	}
	payment := model.GetUnfulfilledSolanaPaymentInTx(tx, ctx, signature)
	if payment == nil {
		plan.refuse(errors.New("no unfulfilled USDC payment is recorded with that signature"))
		return false
	}
	plan.Reason = payment.Reason
	plan.AmountAtomic = model.SolanaUsdToMicro(payment.TokenAmountUsd)
	plan.PaymentReference = payment.PaymentReference
	plan.TransactionTime = payment.TransactionTime
	plan.RecordTime = payment.RecordTime
	plan.NetworkId = payment.NetworkId
	switch {
	case payment.Reason == model.SolanaUnfulfilledReasonReturned:
		plan.refuse(errCryptoReturnReturned)
	case !slices.Contains(cryptoReturnUsdcReasons, payment.Reason):
		plan.refuse(fmt.Errorf("the payment is recorded as %s: only a no_intent or underpaid payment is returned", payment.Reason))
	}
	if credits := model.GetSolanaSignatureCreditsInTx(tx, ctx, signature); credits.Credited() {
		plan.refuse(errors.New("the signature is credited: it bought something, so it is refunded, not returned"))
	}
	return true
}

// The sha256, in hex, of the canonical text of everything the return acts on
// or depends on, one fact a line.
func cryptoReturnDigest(plan *CryptoReturnPlan) string {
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
	optionalText := func(text *string) string {
		if text == nil {
			return "none"
		}
		return strconv.Quote(*text)
	}
	lines := []string{
		"urnetwork crypto return v1",
		"target " + strconv.Quote(plan.Target.String()),
		"asset " + plan.Asset,
		"market " + plan.Market,
		fmt.Sprintf("amount_atomic %d", plan.AmountAtomic),
		"receipt_state " + plan.ReceiptState,
		"review_reason " + strconv.Quote(plan.ReviewReason),
		"intent " + optionalId(plan.IntentId),
		"network " + optionalId(plan.NetworkId),
		"first_seen_at " + formatTime(plan.FirstSeenAt),
		"reason " + plan.Reason,
		"payment_reference " + optionalText(plan.PaymentReference),
		"transaction_time " + optionalTime(plan.TransactionTime),
		"record_time " + formatTime(plan.RecordTime),
		"address " + strconv.Quote(plan.Address),
		"return_tx " + strconv.Quote(plan.ReturnTx),
		fmt.Sprintf("sanctions_cleared %t", plan.SanctionsCleared),
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
