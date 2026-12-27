package controller

// The x402 settlement_pending leg of the payment reconciliation
// (payment_reconcile_x402_pending.go), through reconcileX402 with the x402
// fakes (x402_settled_not_granted_test.go): the events are recorded by the
// purchase's own x402RecordSettlementPending, the chain is x402FakeChain, and
// Stripe, when a test books in it, is newX402StripeFixture. No Postgres, no
// chain, no Stripe.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// x402FakeChain stands in for the chains: each transaction's state, or an
// error, and every read. A transaction it was not told about reads as not
// found.
type x402FakeChain struct {
	states map[string]x402ChainState
	errs   map[string]error
	// the reads of a transaction that fail on the way (a 503 from the source)
	// before it answers
	transientFailures map[string]int
	reads             []string
}

func newX402FakeChain() *x402FakeChain {
	return &x402FakeChain{
		states:            map[string]x402ChainState{},
		errs:              map[string]error{},
		transientFailures: map[string]int{},
	}
}

func (self *x402FakeChain) settlementState(_ context.Context, network string, transaction string) (x402ChainState, error) {
	self.reads = append(self.reads, network+"/"+transaction)
	if n := self.transientFailures[transaction]; 0 < n {
		self.transientFailures[transaction] = n - 1
		return "", &cryptoRpcStatusError{Method: "getSignatureStatuses", StatusCode: http.StatusServiceUnavailable}
	}
	if err, ok := self.errs[transaction]; ok {
		return "", err
	}
	if state, ok := self.states[transaction]; ok {
		return state, nil
	}
	return x402ChainStateNotFound, nil
}

// The x402 fakes with a chain the test sets, and the event table stamping
// each event with *now, the test's clock.
func installX402SettlementPendingFakes(t *testing.T, now *time.Time) (*x402FakeEventTable, *x402FakeGrants, *x402FakeChain) {
	table, grants := installX402SettledNotGrantedFakes(t)
	chain := newX402FakeChain()
	newX402SettlementChainReaderFunc = func() x402SettlementChainReader {
		return chain
	}
	table.clock = func() time.Time {
		return *now
	}
	return table, grants, chain
}

// A synthetic Base transaction hash.
func x402PendingTestTransaction(n int) string {
	return fmt.Sprintf("0x%064x", 0x5e771e0000+n)
}

// Records a settlement_pending event the way X402Purchase does when the
// facilitator broadcast the payment and could not confirm it.
func x402PendingTestRecord(networkId server.Id, sku *X402Sku, network string, transaction string) {
	x402RecordSettlementPending(
		context.Background(),
		&networkId,
		sku,
		&x402PreparedPayment{
			version: X402VersionV2,
			network: network,
			amount:  usdToAtomic(sku.PriceUsd),
		},
		&X402SettleResponse{
			Success:     false,
			ErrorReason: x402SettlementPending,
			Transaction: transaction,
			Network:     network,
		},
	)
}

func x402PendingTestProSku() *X402Sku {
	return &X402Sku{
		SkuId:     X402SkuProMonth,
		PriceUsd:  5,
		Pro:       true,
		ByteCount: model.ByteCount(600) * 1024 * 1024 * 1024,
	}
}

func x402PendingTestDataSku() *X402Sku {
	return &X402Sku{
		SkuId:     X402SkuData1Tib,
		PriceUsd:  3,
		ByteCount: model.ByteCount(1024) * 1024 * 1024 * 1024,
	}
}

// A settlement the facilitator broadcast and could not confirm, which the
// chain then finalizes as successful, is granted exactly as bought, once, and
// booked in Stripe once. Before, nothing read the settlement_pending event:
// the payment was taken and nothing was granted or surfaced. One recorded
// inside the delay is not read yet, and a dry run grants nothing.
func TestX402ReconcileGrantsSettlementPendingTheChainConfirms(t *testing.T) {
	run := x402ReconcileTestRun(false)
	settings := DefaultPaymentReconcileSettings()
	clock := run.now.Add(-settings.X402SettlementPendingDelay - time.Minute)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	stripe := newX402StripeFixture(t)
	ctx := context.Background()

	networkId := server.NewId()
	sku := x402PendingTestProSku()
	confirmed := x402PendingTestTransaction(1)
	x402PendingTestRecord(networkId, sku, X402NetworkBase, confirmed)
	chain.states[confirmed] = x402ChainStateConfirmed
	// recorded inside the delay: not due yet
	clock = run.now.Add(-settings.X402SettlementPendingDelay + time.Minute)
	young := x402PendingTestTransaction(2)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkBase, young)
	chain.states[young] = x402ChainStateConfirmed

	// a dry run reads the chain, and grants and books nothing
	dryRun := x402ReconcileTestRun(true)
	complete, err := reconcileX402(dryRun, dryRun.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, complete, true)
	if n := table.count(model.PaymentReconcileActionWouldCredit, confirmed, true); n != 1 {
		t.Fatalf("a dry run recorded %d would_credit events for the confirmed settlement, want 1", n)
	}
	connect.AssertEqual(t, grants.calls, 0)
	connect.AssertEqual(t, len(stripe.recorded()), 0)

	complete, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, complete, true)
	if grants.calls != 1 {
		t.Fatalf("the confirmed settlement was granted %d times, want once", grants.calls)
	}
	granted := grants.granted[confirmed]
	connect.AssertNotEqual(t, granted, nil)
	connect.AssertEqual(t, *granted, *sku)
	connect.AssertEqual(t, run.credited, 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, confirmed, false), 1)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Examined, 1)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 0)
	connect.AssertEqual(t, run.storeDetail(model.SubscriptionMarketX402)["settlement_pending_waiting"], 1)
	for _, event := range table.events {
		if event.Action == model.PaymentReconcileActionCredited {
			connect.AssertEqual(t, *event.NetworkId, networkId)
			connect.AssertEqual(t, event.Details["leg"], x402SettlementPendingLeg)
		}
	}
	// the young one was never read
	for _, read := range chain.reads {
		if strings.HasSuffix(read, young) {
			t.Fatalf("a settlement inside the delay was read: %v", chain.reads)
		}
	}
	unresolved := table.unresolvedSettlementPending(ctx, 10)
	connect.AssertEqual(t, len(unresolved), 1)
	connect.AssertEqual(t, unresolved[0].Evidence, young)

	// booked in Stripe once, at the amount the payment was bound to
	calls := stripe.recorded()
	connect.AssertEqual(t, len(calls), 1)
	connect.AssertEqual(t, calls[0].form.Get("amount"), "500")
	connect.AssertEqual(t, calls[0].form.Get("payment_method_options[crypto][transaction_verification_options][transaction_hash]"), confirmed)
	connect.AssertEqual(t, calls[0].idempotencyKey, x402StripeIdempotencyKey(confirmed))

	// a later run grants it no more
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, grants.calls, 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, confirmed, false), 1)
	connect.AssertEqual(t, len(stripe.recorded()), 1)
}

// An agent that retried the same payment got its settlement confirmed and
// granted by the purchase itself: the reconciler resolves the pending event
// as already_credited and grants nothing twice, without reading the chain.
func TestX402ReconcileSettlementPendingAnAgentRetryGrantedOnce(t *testing.T) {
	run := x402ReconcileTestRun(false)
	clock := run.now.Add(-time.Hour)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	ctx := context.Background()

	networkId := server.NewId()
	sku := x402PendingTestDataSku()
	transaction := x402PendingTestTransaction(3)
	x402PendingTestRecord(networkId, sku, X402NetworkSolana, transaction)
	chain.states[transaction] = x402ChainStateConfirmed
	// the retry: the facilitator answered success for the same transaction
	connect.AssertEqual(t, x402GrantSettled(ctx, networkId, sku, &X402SettleResponse{
		Success:     true,
		Transaction: transaction,
		Network:     X402NetworkSolana,
	}, nil), nil)
	connect.AssertEqual(t, grants.calls, 1)

	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	if n := table.count(model.PaymentReconcileActionAlreadyCredited, transaction, false); n != 1 {
		t.Fatalf("the settlement an agent retry granted has %d already_credited events, want 1", n)
	}
	connect.AssertEqual(t, grants.calls, 1)
	connect.AssertEqual(t, len(chain.reads), 0)
	connect.AssertEqual(t, len(table.unresolvedSettlementPending(ctx, 10)), 0)
}

// A settlement the chain finalizes as failed moved no money: it is resolved
// with settlement_failed, and nothing is granted.
func TestX402ReconcileResolvesSettlementPendingTheChainFailed(t *testing.T) {
	run := x402ReconcileTestRun(false)
	clock := run.now.Add(-time.Hour)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	ctx := context.Background()

	failed := x402PendingTestTransaction(4)
	x402PendingTestRecord(server.NewId(), x402PendingTestProSku(), X402NetworkBase, failed)
	chain.states[failed] = x402ChainStateFailed

	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	if n := table.count(model.PaymentReconcileActionSettlementFailed, failed, false); n != 1 {
		t.Fatalf("the failed settlement has %d settlement_failed events, want 1", n)
	}
	connect.AssertEqual(t, grants.calls, 0)
	connect.AssertEqual(t, run.credited, 0)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 0)
	connect.AssertEqual(t, len(table.unresolvedSettlementPending(ctx, 10)), 0)

	// resolved: never read again
	reads := len(chain.reads)
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(chain.reads), reads)
	connect.AssertEqual(t, grants.calls, 0)
}

// A settlement the chain does not show is left while it may still land, and
// once older than the max age is recorded for support exactly once
// (credit_unfulfillable, reason settlement_unconfirmed), with nothing
// granted. So is one the chain cannot be asked about. One in a block that is
// not final yet is never handed over: it is read again.
func TestX402ReconcileRecordsUnconfirmedSettlementPendingOnceForSupport(t *testing.T) {
	run := x402ReconcileTestRun(false)
	settings := DefaultPaymentReconcileSettings()
	clock := run.now.Add(-settings.X402SettlementPendingMaxAge - time.Hour)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	ctx := context.Background()

	networkId := server.NewId()
	unconfirmed := x402PendingTestTransaction(5)
	x402PendingTestRecord(networkId, x402PendingTestProSku(), X402NetworkBase, unconfirmed)
	// a network the chain reader cannot ask about
	unknown := x402PendingTestTransaction(6)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), "synthetic-network", unknown)
	chain.states[unknown] = x402ChainStateUnknown
	// mined, not final, for as long
	notFinal := x402PendingTestTransaction(7)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkBase, notFinal)
	chain.states[notFinal] = x402ChainStatePending
	// not shown, inside the max age
	clock = run.now.Add(-settings.X402SettlementPendingMaxAge + time.Hour)
	recent := x402PendingTestTransaction(8)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkBase, recent)

	for range 3 {
		run = x402ReconcileTestRun(false)
		_, err := reconcileX402(run, run.now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 0)
	}

	for _, transaction := range []string{unconfirmed, unknown} {
		if n := table.count(model.PaymentReconcileActionCreditUnfulfillable, transaction, false); n != 1 {
			t.Fatalf("the unconfirmed settlement %s has %d support records, want 1", transaction, n)
		}
	}
	for _, event := range table.events {
		if event.Action == model.PaymentReconcileActionCreditUnfulfillable && event.Evidence == unconfirmed {
			connect.AssertEqual(t, event.Details["reason"], x402SettlementUnconfirmedReason)
			connect.AssertEqual(t, event.Details["chain_state"], string(x402ChainStateNotFound))
			connect.AssertEqual(t, event.Details["sku_id"], X402SkuProMonth)
			connect.AssertEqual(t, event.Details["network"], X402NetworkBase)
			connect.AssertEqual(t, *event.NetworkId, networkId)
		}
	}
	for _, transaction := range []string{notFinal, recent} {
		connect.AssertEqual(t, table.count(model.PaymentReconcileActionCreditUnfulfillable, transaction, false), 0)
	}
	connect.AssertEqual(t, grants.calls, 0)
	connect.AssertEqual(t, run.credited, 0)

	// the support records resolve theirs: the last run read only the two left
	unresolved := table.unresolvedSettlementPending(ctx, 10)
	connect.AssertEqual(t, len(unresolved), 2)
	connect.AssertEqual(t, unresolved[0].Evidence, notFinal)
	connect.AssertEqual(t, unresolved[1].Evidence, recent)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Examined, 2)
	connect.AssertEqual(t, run.storeDetail(model.SubscriptionMarketX402)["settlement_pending_waiting"], 2)
}

// A chain that cannot be read is an error each run, which holds the x402
// watermark, and never hands the settlement to support, however old: the
// money may have moved, and a broken reader must not decide it. Once the
// chain answers, the settlement is granted.
func TestX402ReconcileRetriesSettlementPendingTheChainCannotRead(t *testing.T) {
	run := x402ReconcileTestRun(false)
	settings := DefaultPaymentReconcileSettings()
	clock := run.now.Add(-settings.X402SettlementPendingMaxAge - time.Hour)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	ctx := context.Background()

	transaction := x402PendingTestTransaction(9)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkSolana, transaction)
	// a JSON-RPC error: not sent again in the run
	chain.errs[transaction] = &cryptoRpcError{Method: "getSignatureStatuses", Code: -32000, Message: "synthetic node error"}

	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 1)
	connect.AssertEqual(t, run.watermarkErrorCount(model.SubscriptionMarketX402), 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionError, transaction, false), 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCreditUnfulfillable, transaction, false), 0)
	connect.AssertEqual(t, len(table.unresolvedSettlementPending(ctx, 10)), 1)

	delete(chain.errs, transaction)
	chain.states[transaction] = x402ChainStateConfirmed
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, grants.calls, 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, transaction, false), 1)
	connect.AssertEqual(t, len(table.unresolvedSettlementPending(ctx, 10)), 0)
}

// A chain read that failed on the way (a 503 from the source) is sent once
// more after a short wait, as every chain read of the reconciliation, and the
// settlement is granted on the retry's answer. One that fails on the way
// twice is the event's error, and is read again by the next run.
func TestX402ReconcileRetriesATransientChainReadOnce(t *testing.T) {
	run := x402ReconcileTestRun(false)
	clock := run.now.Add(-time.Hour)
	table, grants, chain := installX402SettlementPendingFakes(t, &clock)
	waits := []time.Duration{}
	prevSleep := paymentReconcileRetrySleep
	paymentReconcileRetrySleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	t.Cleanup(func() { paymentReconcileRetrySleep = prevSleep })

	once := x402PendingTestTransaction(12)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkSolana, once)
	chain.states[once] = x402ChainStateConfirmed
	chain.transientFailures[once] = 1
	twice := x402PendingTestTransaction(13)
	x402PendingTestRecord(server.NewId(), x402PendingTestDataSku(), X402NetworkSolana, twice)
	chain.states[twice] = x402ChainStateConfirmed
	chain.transientFailures[twice] = 2

	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	if n := table.count(model.PaymentReconcileActionCredited, once, false); n != 1 {
		t.Fatalf("the settlement whose read failed once on the way has %d credited events, want 1", n)
	}
	connect.AssertEqual(t, len(waits), 2)
	connect.AssertEqual(t, run.storeDetail(model.SubscriptionMarketX402)["retries"], 2)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, twice, false), 0)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionError, twice, false), 1)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 1)
	connect.AssertEqual(t, grants.calls, 1)

	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, twice, false), 1)
	connect.AssertEqual(t, grants.calls, 2)
}

// A settled payment whose grant failed and that the reconciler granted is
// booked in Stripe once, at the amount its quote was made from, as the
// purchase books the payments it grants itself. Before, a reconcile grant
// was never booked.
func TestX402ReconcileGrantIsBookedInStripe(t *testing.T) {
	table, grants := installX402SettledNotGrantedFakes(t)
	stripe := newX402StripeFixture(t)
	ctx := context.Background()

	transaction := x402PendingTestTransaction(10)
	settleResponse := &X402SettleResponse{Success: true, Transaction: transaction, Network: X402NetworkBase}
	grants.err = errors.New("synthetic grant failure")
	connect.AssertNotEqual(t, x402GrantSettled(ctx, server.NewId(), x402PendingTestDataSku(), settleResponse, nil), nil)
	grants.err = nil

	run := x402ReconcileTestRun(false)
	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, transaction, false), 1)
	calls := stripe.recorded()
	if len(calls) != 1 {
		t.Fatalf("the reconcile grant was booked in Stripe %d times, want once", len(calls))
	}
	connect.AssertEqual(t, calls[0].form.Get("amount"), "300")
	connect.AssertEqual(t, calls[0].form.Get("payment_method_options[crypto][transaction_verification_options][network]"), "base")
	connect.AssertEqual(t, calls[0].idempotencyKey, x402StripeIdempotencyKey(transaction))

	// a Stripe refusal is bookkeeping: the grant stands and nothing errors
	func() {
		stripe.mutex.Lock()
		defer stripe.mutex.Unlock()
		stripe.status = http.StatusPaymentRequired
	}()
	transaction = x402PendingTestTransaction(11)
	grants.err = errors.New("synthetic grant failure")
	connect.AssertNotEqual(t, x402GrantSettled(ctx, server.NewId(), x402PendingTestDataSku(), &X402SettleResponse{Success: true, Transaction: transaction, Network: X402NetworkBase}, nil), nil)
	grants.err = nil
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 0)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, transaction, false), 1)
	connect.AssertEqual(t, len(stripe.recorded()), 2)
}
