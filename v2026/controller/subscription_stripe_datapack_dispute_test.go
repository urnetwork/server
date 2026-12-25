package controller

// Database-backed tests of a data pack's won dispute (stripeHandleDisputeClosed,
// model.RestoreBalanceCodeClawbackInTx; owner 2026-12-10: "Restore
// automatically"). A dispute's clawback voids a checkout's unredeemed codes
// and ends its redeemed balances, and keeps exactly what it took with its
// disputed event; a won dispute puts back exactly that. Before, a won dispute
// of a data pack restored nothing: the money came back and the buyer kept
// nothing. Runs against the fake Stripe API of subscription_stripe_refund_test.go.
// Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A data pack checkout of two lines, fulfilled: line 0's code redeemed into
// the network, line 1's code emailed and unredeemed, and the charge that paid
// it, which the fake Stripe API serves with the session its payment intent
// finds.
type stripeDataPackDisputeTestPack struct {
	ctx           context.Context
	env           *stripeRefundTestEnv
	clientSession *session.ClientSession
	networkId     server.Id
	sessionId     string
	chargeId      string
	disputeId     string
	// the redeemed balance before any dispute
	balance *model.TransferBalance
}

func newStripeDataPackDisputeTestPack(t testing.TB, name string) *stripeDataPackDisputeTestPack {
	ctx := context.Background()
	env := newStripeRefundTestEnv(t)
	pack := &stripeDataPackDisputeTestPack{
		ctx:           ctx,
		env:           env,
		clientSession: reconcileTestSession(t, ctx),
		networkId:     server.NewId(),
		sessionId:     "cs_synthetic_" + name,
		chargeId:      "ch_synthetic_" + name,
		disputeId:     "dp_synthetic_" + name,
	}
	testingCreatePaymentNetworkRow(ctx, pack.networkId)
	connect.AssertEqual(t, CreateBalanceCode(
		ctx,
		1*model.Tib,
		30*24*time.Hour,
		model.UsdToNanoCents(5.00),
		stripeCheckoutPurchaseEventId(pack.sessionId, 0),
		"synthetic-record",
		"buyer@synthetic.example",
		&pack.networkId,
	), nil)
	connect.AssertEqual(t, CreateBalanceCode(
		ctx,
		1*model.Tib,
		30*24*time.Hour,
		model.UsdToNanoCents(5.00),
		stripeCheckoutPurchaseEventId(pack.sessionId, 1),
		"synthetic-record",
		"buyer@synthetic.example",
		nil,
	), nil)
	balances := model.GetActiveTransferBalances(ctx, pack.networkId)
	connect.AssertEqual(t, len(balances), 1)
	pack.balance = balances[0]
	connect.AssertEqual(t, pack.codeLive(t, 1), true)

	paymentIntentId := "pi_synthetic_" + name
	env.charges[pack.chargeId] = map[string]any{
		"id":              pack.chargeId,
		"payment_intent":  paymentIntentId,
		"amount":          1000,
		"amount_refunded": 0,
	}
	env.sessionsByPaymentIntent[paymentIntentId] = []map[string]any{{"id": pack.sessionId}}
	return pack
}

// Opens the dispute with its funds withdrawn, as charge.dispute.created does.
func (self *stripeDataPackDisputeTestPack) openDispute(t testing.TB) {
	_, err := stripeHandleDisputeFunds(&StripeEventDisputeObject{
		Id:     self.disputeId,
		Charge: self.chargeId,
		Amount: 1000,
		Status: "needs_response",
	}, "charge.dispute.created", self.clientSession)
	connect.AssertEqual(t, err, nil)
}

// Closes the dispute, as charge.dispute.closed does.
func (self *stripeDataPackDisputeTestPack) closeDispute(t testing.TB, status string) {
	_, err := stripeHandleDisputeClosed(&StripeEventDisputeObject{
		Id:     self.disputeId,
		Charge: self.chargeId,
		Amount: 1000,
		Status: status,
	}, self.clientSession)
	connect.AssertEqual(t, err, nil)
}

// Whether the code of the line is live: not voided, so it can be redeemed or
// has been.
func (self *stripeDataPackDisputeTestPack) codeLive(t testing.TB, line int) bool {
	var cancelTime *time.Time
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			self.ctx,
			`SELECT cancel_time FROM transfer_balance_code WHERE purchase_event_id = $1`,
			stripeCheckoutPurchaseEventId(self.sessionId, line),
		).Scan(&cancelTime))
	})
	return cancelTime == nil
}

// The balance the line's redeemed code points at.
func (self *stripeDataPackDisputeTestPack) redeemBalanceId(t testing.TB, line int) server.Id {
	var balanceId server.Id
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			self.ctx,
			`SELECT redeem_balance_id FROM transfer_balance_code WHERE purchase_event_id = $1`,
			stripeCheckoutPurchaseEventId(self.sessionId, line),
		).Scan(&balanceId))
	})
	return balanceId
}

func (self *stripeDataPackDisputeTestPack) wonEvents(t testing.TB) int {
	return countPaymentReconciliationEventRows(t, self.ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionDisputeWon, self.disputeId)
}

// A won dispute of a data pack puts back exactly what its clawback took: the
// unredeemed code it voided is live again, and the balance it ended gets its
// paid end back, with its bytes. A redelivery changes nothing and writes no
// second event.
func TestStripeDataPackDisputeWonRestoresWhatItTook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		pack := newStripeDataPackDisputeTestPack(t, "pack_dispute_won")
		ctx := pack.ctx

		pack.openDispute(t)
		connect.AssertEqual(t, pack.codeLive(t, 1), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, pack.networkId)), 0)

		pack.closeDispute(t, stripeDisputeStatusWon)

		connect.AssertEqual(t, pack.codeLive(t, 1), true)
		balances := model.GetActiveTransferBalances(ctx, pack.networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceId, pack.balance.BalanceId)
		connect.AssertEqual(t, balances[0].EndTime.Equal(pack.balance.EndTime), true)
		connect.AssertEqual(t, balances[0].BalanceByteCount, pack.balance.BalanceByteCount)
		connect.AssertEqual(t, pack.wonEvents(t), 1)

		// the restored code redeems like any
		balanceCodeId, err := model.GetBalanceCodeIdForPurchaseEventId(ctx, stripeCheckoutPurchaseEventId(pack.sessionId, 1))
		connect.AssertEqual(t, err, nil)
		balanceCode, err := model.GetBalanceCode(ctx, balanceCodeId)
		connect.AssertEqual(t, err, nil)
		redeemNetworkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, redeemNetworkId)
		redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{
			Secret:    balanceCode.Secret,
			NetworkId: redeemNetworkId,
		}, ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, redeemed.Error, nil)

		pack.closeDispute(t, stripeDisputeStatusWon)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, pack.networkId)), 1)
		connect.AssertEqual(t, pack.wonEvents(t), 1)
	})
}

// A dispute outlasts the balance it ended: balance retention removes an ended
// balance a week after its end. Won, the balance is made again with what it
// held at the cut and its paid end, its code points at it, and a later full
// refund of the charge still ends it.
func TestStripeDataPackDisputeWonRemakesARemovedBalance(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		pack := newStripeDataPackDisputeTestPack(t, "pack_dispute_removed")
		ctx := pack.ctx

		pack.openDispute(t)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM transfer_balance WHERE balance_id = $1`,
				pack.balance.BalanceId,
			))
		})

		pack.closeDispute(t, stripeDisputeStatusWon)

		balances := model.GetActiveTransferBalances(ctx, pack.networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertNotEqual(t, balances[0].BalanceId, pack.balance.BalanceId)
		connect.AssertEqual(t, balances[0].EndTime.Equal(pack.balance.EndTime), true)
		connect.AssertEqual(t, balances[0].StartBalanceByteCount, pack.balance.StartBalanceByteCount)
		connect.AssertEqual(t, balances[0].BalanceByteCount, pack.balance.BalanceByteCount)
		connect.AssertEqual(t, balances[0].NetRevenue, pack.balance.NetRevenue)
		connect.AssertEqual(t, balances[0].Pro, false)
		connect.AssertEqual(t, pack.redeemBalanceId(t, 0), balances[0].BalanceId)
		connect.AssertEqual(t, pack.codeLive(t, 1), true)

		err := stripeHandleRefund(
			pack.clientSession,
			"re_synthetic_after_won",
			pack.chargeId,
			"",
			"pi_synthetic_pack_dispute_removed",
			model.PaymentReconcileActionRefunded,
			"refund.created",
			1000,
			false,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, pack.networkId)), 0)
		connect.AssertEqual(t, pack.codeLive(t, 1), false)
	})
}

// Money given back in a refund stays given back, whatever the dispute did, and
// a lost dispute's clawback stands.
func TestStripeDataPackDisputeWonOnARefundedChargeStaysCut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		pack := newStripeDataPackDisputeTestPack(t, "pack_dispute_refunded")
		ctx := pack.ctx

		pack.openDispute(t)
		pack.closeDispute(t, stripeDisputeStatusLost)
		connect.AssertEqual(t, pack.codeLive(t, 1), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, pack.networkId)), 0)

		pack.env.charges[pack.chargeId]["amount_refunded"] = 1000
		pack.closeDispute(t, stripeDisputeStatusWon)
		connect.AssertEqual(t, pack.codeLive(t, 1), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, pack.networkId)), 0)
		connect.AssertEqual(t, pack.wonEvents(t), 1)
	})
}
