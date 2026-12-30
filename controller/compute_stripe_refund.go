package controller

// Compute's refunds on Stripe (DESIGN-COMPUTE §9.12; BAL-M12-14): sidecar/controller's ComputeStripeRefunds on
// ComputeServerStripe, and the network removal's compute step.
//
//	OweInTx                     a self-serve refund's second ask, queued for taskworker in the refund's own transaction
//	                            (sidecar/work's compute_refund_send), so one whose first ask failed, or whose process
//	                            ended before it, still reaches the card
//	RefundLot                   a lot's money back as a partial refund on its PaymentIntent, a self-serve refund's or a
//	                            closure's, once a lot: a refund of the PaymentIntent whose metadata names the lot is
//	                            the one asked before, and no second is made, whenever a retry comes; a new one goes
//	                            under an idempotency key of the lot and its amount. Its metadata names it the ledger's
//	                            (compute_refund), so its charge.refunded books nothing more (compute_stripe_webhook.go).
//	                            A pay-as-you-go block has no PaymentIntent of its own (§48.9): its part goes back on
//	                            the one that paid its invoice, or, while no invoice bills it, as a credit on its
//	                            customer's balance, which its next invoice takes off.
//	                            Stripe pays an invoice from what it owes the customer first, such as the rest of a Pro
//	                            that a tier replaced, and charges the card for what is left. So a tier's month or a
//	                            block goes back to the card as far as the card paid it, and what the credit paid is
//	                            the customer's credit again
//	networkRemoveCloseCompute   the closure step of network removal (network_remove_providers.go), before the network
//	                            is removed while its billing contacts still read: a network with a compute account has
//	                            it closed (sidecar/controller's ComputeCloseNetwork), its unspent Stripe credit within
//	                            90 days of purchase refunded, the rest forfeited with notice, its plan cancelled, once
//	                            the store steps stopped its store subscriptions (compute_store_close.go), whose read it
//	                            is handed; one with none, as every network before compute ships, has nothing to close
//
// InstallComputeRefunds registers the process's refunds with sidecar/controller once, for the api's compute routes,
// network removal and taskworker's compute jobs.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

// On a refund the ledger makes of a lot: the lot it returns, by which a retry finds the refund made before.
const computeStripeMetadataRefundLot = "compute_refund_lot"

// How the id of a Stripe invoice begins: a tier's month that took nothing from a card is credited under it.
const computeStripeInvoicePrefix = "in_"

var _ sidecarcontroller.ComputeStripeRefunds = (*ComputeServerStripe)(nil)

// A refund's transaction that is not server's own, in which nothing could be queued.
var errComputeStripeRefundTx = errors.New("compute stripe: a refund is owed in server's own transaction")

// See sidecarcontroller.ComputeStripeRefunds (and the file header). A failed write ends the transaction.
func (self *ComputeServerStripe) OweInTx(env operator.Env, ctx context.Context, tx operator.DbTx, lotId operator.Id, runAt time.Time) error {
	pgTx, ok := core.ServerTxOf(tx)
	if !ok {
		return errComputeStripeRefundTx
	}
	return sidecarhost.ScheduleInTx(ctx, pgTx, work.ComputeRefundSendRequest(lotId, runAt))
}

// See sidecarcontroller.ComputeStripeRefunds (and the file header).
func (self *ComputeServerStripe) RefundLot(ctx context.Context, request *sidecarcontroller.ComputeStripeLotRefund) error {
	err := self.refundLot(ctx, request)
	if err != nil {
		// Stripe's code alone: its words may name the payment
		code := ""
		var refusal *stripe.Error
		if errors.As(err, &refusal) {
			code = string(refusal.Code)
		}
		glog.Errorf("[compute]stripe has not taken the %s refund of lot %s: %T %s\n", request.Reason, request.LotId, err, code)
	}
	return err
}

func (self *ComputeServerStripe) refundLot(ctx context.Context, request *sidecarcontroller.ComputeStripeLotRefund) error {
	if request.PaymentIntentId == "" || request.AmountCents <= 0 || request.Reason == "" {
		return fmt.Errorf("%w: a refund names its PaymentIntent, a positive amount and its reason", sidecarcontroller.ErrComputeRefundArgs)
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	intentId, customerId := request.PaymentIntentId, ""
	switch block := request.Block; {
	case block != nil:
		if block.CustomerId == "" || block.Paid && block.InvoiceId == "" {
			return fmt.Errorf("%w: a block's refund names its customer, and a paid block its invoice", sidecarcontroller.ErrComputeRefundArgs)
		}
		intentId, customerId = "", block.CustomerId
		if block.Paid {
			// none for an invoice the customer's credit paid, which took nothing from a card
			if intentId, err = self.invoiceIntent(ctx, client, block.InvoiceId); err != nil {
				return err
			}
		}
	case strings.HasPrefix(intentId, computeStripeInvoicePrefix):
		// a tier's month with nothing due, whose lot names its invoice: the customer's credit paid all of it
		invoice, err := client.V1Invoices.Retrieve(ctx, intentId, nil)
		if err != nil {
			return fmt.Errorf("compute stripe: the invoice of a refund %s: %w", intentId, err)
		}
		if invoice.Customer != nil {
			customerId = invoice.Customer.ID
		}
		intentId = ""
	}
	if intentId == "" {
		return self.refundParts(ctx, client, customerId, nil, request)
	}
	intent, err := self.intent(ctx, client, intentId)
	if err != nil {
		return err
	}
	if customerId == "" && intent.Customer != nil {
		customerId = intent.Customer.ID
	}
	return self.refundParts(ctx, client, customerId, intent, request)
}

// Gives back request's amount, once a lot: on intent's charge as far as that took it, and the rest, or all of it with a
// nil intent, as a credit on customerId's balance. What an earlier ask gave back is found by the lot, whichever way it
// went and whatever has paid since, so a retry gives back what is still missing and nothing twice.
func (self *ComputeServerStripe) refundParts(ctx context.Context, client *stripe.Client, customerId string, intent *stripe.PaymentIntent, request *sidecarcontroller.ComputeStripeLotRefund) error {
	rest := request.AmountCents
	if customerId != "" {
		credited, err := self.refundCredited(ctx, client, customerId, request.LotId)
		if err != nil {
			return err
		}
		rest -= credited
	}
	if 0 < rest && intent != nil {
		refunded, outside, err := self.refundRefunded(ctx, client, intent.ID, request.LotId)
		if err != nil {
			return err
		}
		rest -= refunded
		card := rest
		if customerId != "" && intent.LatestCharge != nil {
			// What the charge does not hold of the lot, the customer's credit paid; but for what was refunded outside the
			// ledger, which has gone back: asked for again Stripe refuses it, and a person settles it
			card -= max(0, rest-max(0, intent.LatestCharge.Amount-intent.LatestCharge.AmountRefunded)-outside)
		}
		if refunded == 0 && 0 < card {
			if err := self.refundIntent(ctx, client, intent.ID, card, request); err != nil {
				return err
			}
			rest -= card
		}
	}
	if rest <= 0 {
		return nil
	}
	if customerId == "" {
		return fmt.Errorf("compute stripe: %d cents of %s are left to refund, with no customer to credit", rest, request.PaymentIntentId)
	}
	create := &stripe.CustomerBalanceTransactionCreateParams{
		Customer: stripe.String(customerId),
		Amount:   stripe.Int64(-rest),
		Currency: stripe.String(computeStripeCurrency),
		Metadata: map[string]string{
			ComputeStripeMetadataRefund:    request.Reason,
			computeStripeMetadataRefundLot: request.LotId.String(),
		},
	}
	create.SetIdempotencyKey("compute_refund_block_" + request.LotId.String())
	if _, err := client.V1CustomerBalanceTransactions.Create(ctx, create); err != nil {
		return fmt.Errorf("compute stripe: the credit to %s: %w", customerId, err)
	}
	return nil
}

// The cents of lotId that earlier asks credited to customerId's balance.
func (self *ComputeServerStripe) refundCredited(ctx context.Context, client *stripe.Client, customerId string, lotId operator.Id) (int64, error) {
	params := &stripe.CustomerBalanceTransactionListParams{Customer: stripe.String(customerId)}
	params.Limit = stripe.Int64(self.settings.RefundListMaxCount)
	read, credited := int64(0), int64(0)
	for credit, err := range client.V1CustomerBalanceTransactions.List(ctx, params).All(ctx) {
		if err != nil {
			return 0, fmt.Errorf("compute stripe: the balance of %s: %w", customerId, err)
		}
		if credit.Metadata[computeStripeMetadataRefundLot] == lotId.String() {
			credited -= credit.Amount
		}
		read += 1
		if self.settings.RefundListMaxCount <= read {
			break
		}
	}
	return credited, nil
}

// The cents of lotId that earlier asks refunded on intentId, and those refunded there outside the ledger.
func (self *ComputeServerStripe) refundRefunded(ctx context.Context, client *stripe.Client, intentId string, lotId operator.Id) (refunded int64, outside int64, returnErr error) {
	params := &stripe.RefundListParams{PaymentIntent: stripe.String(intentId)}
	params.Limit = stripe.Int64(self.settings.RefundListMaxCount)
	read := int64(0)
	for refund, err := range client.V1Refunds.List(ctx, params).All(ctx) {
		if err != nil {
			return 0, 0, fmt.Errorf("compute stripe: the refunds of %s: %w", intentId, err)
		}
		switch {
		case refund.Metadata[computeStripeMetadataRefundLot] == lotId.String():
			refunded += refund.Amount
		case refund.Metadata[ComputeStripeMetadataRefund] == "":
			outside += refund.Amount
		}
		read += 1
		if self.settings.RefundListMaxCount <= read {
			break
		}
	}
	return refunded, outside, nil
}

// Refunds amountCents of request's lot on intentId. The key names the amount too: Stripe keeps a refusal under its key, and
// an ask made beside another lot's refund of the same charge may be refused where the next one, for less, is not.
func (self *ComputeServerStripe) refundIntent(ctx context.Context, client *stripe.Client, intentId string, amountCents int64, request *sidecarcontroller.ComputeStripeLotRefund) error {
	create := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(intentId),
		Amount:        stripe.Int64(amountCents),
		Metadata: map[string]string{
			ComputeStripeMetadataRefund:    request.Reason,
			computeStripeMetadataRefundLot: request.LotId.String(),
		},
	}
	create.SetIdempotencyKey(fmt.Sprintf("compute_refund_lot_%s_%d", request.LotId, amountCents))
	if _, err := client.V1Refunds.Create(ctx, create); err != nil {
		return fmt.Errorf("compute stripe: the refund of %s: %w", intentId, err)
	}
	return nil
}

// A refund of compute's that Stripe took and that never reached the card.
type ComputeStripeFailedRefund struct {
	PaymentIntentId string
	// The lot it returns, "" for a refund made for none.
	LotId       string
	AmountCents int64
	// Why it was made and why Stripe says that it failed.
	Reason        string
	FailureReason string
	CreateTime    time.Time
}

// The refunds the ledger made at or after since that Stripe calls failed or canceled: a card's company may send one back
// up to 30 days later, and the money is then on our Stripe balance while its person has neither it nor the credit.
func (self *ComputeServerStripe) FailedRefunds(ctx context.Context, since time.Time) ([]*ComputeStripeFailedRefund, error) {
	client, err := self.client()
	if err != nil {
		return nil, err
	}
	params := &stripe.RefundListParams{CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: since.Unix()}}
	params.Limit = stripe.Int64(100)
	failed := []*ComputeStripeFailedRefund{}
	for refund, err := range client.V1Refunds.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the refunds since %s: %w", since.UTC().Format(time.DateOnly), err)
		}
		reason := refund.Metadata[ComputeStripeMetadataRefund]
		if reason == "" || refund.Status != stripe.RefundStatusFailed && refund.Status != stripe.RefundStatusCanceled {
			continue
		}
		one := &ComputeStripeFailedRefund{
			LotId: refund.Metadata[computeStripeMetadataRefundLot], AmountCents: refund.Amount, Reason: reason,
			FailureReason: string(refund.FailureReason), CreateTime: time.Unix(refund.Created, 0).UTC(),
		}
		if refund.PaymentIntent != nil {
			one.PaymentIntentId = refund.PaymentIntent.ID
		}
		failed = append(failed, one)
	}
	return failed, nil
}

var installComputeRefundsOnce sync.Once

// Registers the process's Stripe refunds with sidecar/controller, once a process: a second call does nothing.
func InstallComputeRefunds() {
	installComputeRefundsOnce.Do(func() {
		sidecarcontroller.RegisterComputeStripeRefunds(computeStripeProcess())
	})
}

// The env compute's closure runs on: the process's, which core.SetProcessEnv set at its start. A test replaces it.
var networkRemoveComputeEnv = operator.GlobalEnv

// Whether networkId has a compute account to close, read through server's own pool, so a network that never held
// compute credit closes nothing whatever the process's env holds.
func computeNetworkHasAccount(ctx context.Context, networkId server.Id) (bool, error) {
	has := false
	var readErr error
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM compute_account WHERE network_id = $1)`, networkId).Scan(&has))
		})
	}, func(err error) {
		readErr = err
	})
	return has, readErr
}

// The closure step of network removal (see the file header), handed the store subscriptions the store steps checked: an
// error refuses the removal, so the person retries.
func networkRemoveCloseCompute(clientSession *session.ClientSession, computeStores *sidecarcontroller.ComputeStoreSubscriptions, renewalEnded func()) error {
	if !server.SidecarMgC1Linked() {
		return nil
	}
	networkId := clientSession.ByJwt.NetworkId
	has, err := computeNetworkHasAccount(clientSession.Ctx, networkId)
	if err != nil || !has {
		return err
	}
	InstallComputeRefunds()
	InstallComputeAutoRenew()
	InstallComputeNotices()
	answer, err := sidecarcontroller.ComputeCloseNetwork(networkRemoveComputeEnv(), clientSession.Ctx, sidecarmodel.DefaultComputeLedgerSettings(), networkId, computeStores)
	if errors.Is(err, sidecarcontroller.ErrComputeStripeRefundUnavailable) || errors.Is(err, sidecarcontroller.ErrComputeStripeRenewUnavailable) {
		return fmt.Errorf("compute's Stripe is not on this host: %w", err)
	}
	if err == nil && answer != nil && answer.ClosedNow {
		renewalEnded()
	}
	return err
}
