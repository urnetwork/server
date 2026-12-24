package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// S9: an x402 payment the facilitator settled but whose grant failed must leave a
// durable record, and the payment reconciler must retry the idempotent grant from
// it. The event table and the grants are in-memory fakes; no Postgres.

// x402FakeEventTable is payment_reconciliation_event in memory. Details are
// round-tripped through json, as the db column does.
type x402FakeEventTable struct {
	events []*model.PaymentReconciliationEvent
	// stamps each added event's time, as the database does; nil leaves it
	// zero
	clock func() time.Time
}

func (self *x402FakeEventTable) add(_ context.Context, event *model.PaymentReconciliationEvent) error {
	stored := *event
	if event.Details != nil {
		detailsJson, err := json.Marshal(event.Details)
		if err != nil {
			return err
		}
		stored.Details = nil
		if err := json.Unmarshal(detailsJson, &stored.Details); err != nil {
			return err
		}
	}
	if self.clock != nil {
		stored.EventTime = self.clock()
	}
	self.events = append(self.events, &stored)
	return nil
}

// addOnce mirrors model.AddPaymentReconciliationEventOnce
func (self *x402FakeEventTable) addOnce(ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
	for _, existing := range self.events {
		if existing.Store == event.Store && existing.Action == event.Action && existing.Evidence == event.Evidence && !existing.DryRun {
			return false, nil
		}
	}
	return true, self.add(ctx, event)
}

// unresolved mirrors model.GetUnresolvedSettledNotGrantedEvents
func (self *x402FakeEventTable) unresolved(_ context.Context, limit int) []*model.PaymentReconciliationEvent {
	return self.unresolvedFor(
		model.PaymentReconcileActionSettledNotGranted,
		model.PaymentReconcileSettledNotGrantedResolvingActions(),
		limit,
	)
}

// unresolvedSettlementPending mirrors model.GetUnresolvedSettlementPendingEvents
func (self *x402FakeEventTable) unresolvedSettlementPending(_ context.Context, limit int) []*model.PaymentReconciliationEvent {
	return self.unresolvedFor(
		model.PaymentReconcileActionSettlementPending,
		model.PaymentReconcileSettlementPendingResolvingActions(),
		limit,
	)
}

// The x402 events of action that no real event of resolving with the same
// evidence resolves, one per evidence (its first), in the order they were
// added.
func (self *x402FakeEventTable) unresolvedFor(action string, resolving []string, limit int) []*model.PaymentReconciliationEvent {
	resolved := map[string]bool{}
	for _, event := range self.events {
		if event.Store == model.SubscriptionMarketX402 && !event.DryRun && slices.Contains(resolving, event.Action) {
			resolved[event.Evidence] = true
		}
	}
	seen := map[string]bool{}
	unresolved := []*model.PaymentReconciliationEvent{}
	for _, event := range self.events {
		if event.Store != model.SubscriptionMarketX402 ||
			event.Action != action ||
			event.Evidence == "" || event.DryRun ||
			resolved[event.Evidence] || seen[event.Evidence] {
			continue
		}
		seen[event.Evidence] = true
		unresolved = append(unresolved, event)
	}
	if limit < len(unresolved) {
		unresolved = unresolved[:limit]
	}
	return unresolved
}

func (self *x402FakeEventTable) count(action string, evidence string, dryRun bool) int {
	n := 0
	for _, event := range self.events {
		if event.Action == action && event.Evidence == evidence && event.DryRun == dryRun {
			n += 1
		}
	}
	return n
}

// x402FakeGrants stands in for the grant functions and the granted check
type x402FakeGrants struct {
	err error
	// settle transaction -> what was granted
	granted map[string]*X402Sku
	calls   int
}

// Stands in for every grant function; the receipt is not modeled.
func (self *x402FakeGrants) grant(_ context.Context, _ server.Id, sku *X402Sku, _ model.NanoCents, settleResponse *X402SettleResponse, _ *x402Receipt) error {
	self.calls += 1
	if self.err != nil {
		return self.err
	}
	if _, ok := self.granted[settleResponse.Transaction]; !ok {
		self.granted[settleResponse.Transaction] = sku
	}
	return nil
}

func (self *x402FakeGrants) isGranted(_ context.Context, _ server.Id, transaction string) bool {
	_, ok := self.granted[transaction]
	return ok
}

// Installs the in-memory event table and grants. Every other seam the x402
// leg reaches is faked too: no chain is read (a transaction reads as not
// found, x402FakeChain), and nothing is booked in Stripe unless a test
// installs its fake Stripe (newX402StripeFixture) afterwards.
func installX402SettledNotGrantedFakes(t *testing.T) (*x402FakeEventTable, *x402FakeGrants) {
	table := &x402FakeEventTable{}
	grants := &x402FakeGrants{granted: map[string]*X402Sku{}}

	prevAdd := addPaymentReconciliationEvent
	prevAddOnce := addPaymentReconciliationEventOnce
	prevProMonth := x402GrantProMonthFunc
	prevData := x402GrantDataFunc
	prevAgentSku := x402GrantAgentSkuFunc
	prevList := x402ListUnresolvedSettledNotGranted
	prevListPending := x402ListUnresolvedSettlementPending
	prevGranted := x402ReconcileTransactionGranted
	prevChain := newX402SettlementChainReaderFunc
	prevStripeEnabled := x402StripeRecordEnabledFunc
	t.Cleanup(func() {
		addPaymentReconciliationEvent = prevAdd
		addPaymentReconciliationEventOnce = prevAddOnce
		x402GrantProMonthFunc = prevProMonth
		x402GrantDataFunc = prevData
		x402GrantAgentSkuFunc = prevAgentSku
		x402ListUnresolvedSettledNotGranted = prevList
		x402ListUnresolvedSettlementPending = prevListPending
		x402ReconcileTransactionGranted = prevGranted
		newX402SettlementChainReaderFunc = prevChain
		x402StripeRecordEnabledFunc = prevStripeEnabled
	})

	addPaymentReconciliationEvent = func(_ server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) error {
		return table.add(ctx, event)
	}
	addPaymentReconciliationEventOnce = func(_ server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
		return table.addOnce(ctx, event)
	}
	grant := func(_ server.PgConn, ctx context.Context, networkId server.Id, sku *X402Sku, revenue model.NanoCents, response *X402SettleResponse, receipt *x402Receipt) error {
		return grants.grant(ctx, networkId, sku, revenue, response, receipt)
	}
	x402GrantProMonthFunc = grant
	x402GrantDataFunc = grant
	x402GrantAgentSkuFunc = grant
	x402ListUnresolvedSettledNotGranted = func(_ server.PgConn, ctx context.Context, limit int) []*model.PaymentReconciliationEvent {
		return table.unresolved(ctx, limit)
	}
	x402ListUnresolvedSettlementPending = func(_ server.PgConn, ctx context.Context, limit int) []*model.PaymentReconciliationEvent {
		return table.unresolvedSettlementPending(ctx, limit)
	}
	x402ReconcileTransactionGranted = func(_ server.PgConn, ctx context.Context, networkId server.Id, transaction string) bool {
		return grants.isGranted(ctx, networkId, transaction)
	}
	newX402SettlementChainReaderFunc = func() x402SettlementChainReader {
		return newX402FakeChain()
	}
	x402StripeRecordEnabledFunc = func() bool { return false }
	return table, grants
}

func x402ReconcileTestRun(dryRun bool) *paymentReconcileRun {
	return &paymentReconcileRun{
		clientSession: &session.ClientSession{Ctx: context.Background()},
		runId:         server.NewId(),
		now:           time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC),
		dryRun:        dryRun,
		budget:        DefaultPaymentReconcileSettings().LegApiBudget,
		storeDetails:  map[string]map[string]any{},
		storeResults:  map[string]*PaymentReconcileStoreResult{},
	}
}

func TestX402SettledButNotGrantedIsRecordedAndReconciled(t *testing.T) {
	table, grants := installX402SettledNotGrantedFakes(t)
	ctx := context.Background()

	networkId := server.NewId()
	sku := &X402Sku{
		SkuId:     X402SkuProMonth,
		PriceUsd:  5,
		Pro:       true,
		ByteCount: model.ByteCount(600) * 1024 * 1024 * 1024,
	}
	settleResponse := &X402SettleResponse{
		Success:     true,
		Transaction: "0xsettled-not-granted-1",
		Network:     "base",
	}

	// the facilitator settled; the grant fails
	grants.err = errors.New("synthetic grant failure")
	err := x402GrantSettled(ctx, networkId, sku, settleResponse, nil)
	connect.AssertNotEqual(t, err, nil)

	recorded := table.count(model.PaymentReconcileActionSettledNotGranted, settleResponse.Transaction, false)
	if recorded != 1 {
		t.Fatalf("settled-but-not-granted tx %s left %d durable records, want 1; the only trace is a log line", settleResponse.Transaction, recorded)
	}
	event := table.events[0]
	connect.AssertEqual(t, event.Store, model.SubscriptionMarketX402)
	connect.AssertEqual(t, *event.NetworkId, networkId)

	// a dry run audits the would-be credit and grants nothing
	run := x402ReconcileTestRun(true)
	complete, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, complete, true)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionWouldCredit, settleResponse.Transaction, true), 1)
	connect.AssertEqual(t, len(grants.granted), 0)

	// the grant still fails: an error, and the record stays unresolved
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Errors, 1)
	connect.AssertEqual(t, len(table.unresolved(ctx, 10)), 1)

	// the grant recovers: credited exactly as bought, and resolved
	grants.err = nil
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.credited, 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, settleResponse.Transaction, false), 1)
	granted := grants.granted[settleResponse.Transaction]
	connect.AssertNotEqual(t, granted, nil)
	connect.AssertEqual(t, *granted, *sku)
	connect.AssertEqual(t, len(table.unresolved(ctx, 10)), 0)

	// later runs leave it alone
	callsBefore := grants.calls
	run = x402ReconcileTestRun(false)
	_, err = reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketX402).Examined, 0)
	connect.AssertEqual(t, grants.calls, callsBefore)
}

func TestX402ReconcileResolvesWithoutDoubleGrant(t *testing.T) {
	table, grants := installX402SettledNotGrantedFakes(t)
	ctx := context.Background()

	dataSku := &X402Sku{SkuId: "data_100gib", PriceUsd: 2, ByteCount: model.ByteCount(100) * 1024 * 1024 * 1024}

	// an agent retry granted the tx after the first attempt failed
	retriedNetworkId := server.NewId()
	retried := &X402SettleResponse{Success: true, Transaction: "0xretried", Network: "base"}
	grants.err = errors.New("synthetic grant failure")
	connect.AssertNotEqual(t, x402GrantSettled(ctx, retriedNetworkId, dataSku, retried, nil), nil)
	grants.err = nil
	connect.AssertEqual(t, x402GrantSettled(ctx, retriedNetworkId, dataSku, retried, nil), nil)

	// a network deleted after it paid
	deletedNetworkId := server.NewId()
	deleted := &X402SettleResponse{Success: true, Transaction: "0xdeleted", Network: "base"}
	grants.err = errors.New("synthetic grant failure")
	connect.AssertNotEqual(t, x402GrantSettled(ctx, deletedNetworkId, dataSku, deleted, nil), nil)

	grants.err = nil
	callsBefore := grants.calls
	x402GrantDataFunc = func(connOwner server.PgConn, ctx context.Context, networkId server.Id, sku *X402Sku, netRevenue model.NanoCents, settleResponse *X402SettleResponse, receipt *x402Receipt) error {
		if networkId == deletedNetworkId {
			return model.ErrPaymentNetworkNotFound
		}
		return grants.grant(ctx, networkId, sku, netRevenue, settleResponse, receipt)
	}

	run := x402ReconcileTestRun(false)
	_, err := reconcileX402(run, run.now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, run.credited, 0)
	connect.AssertEqual(t, grants.calls, callsBefore)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionAlreadyCredited, retried.Transaction, false), 1)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCreditUnfulfillable, deleted.Transaction, false), 1)
	connect.AssertEqual(t, len(table.unresolved(ctx, 10)), 0)
}

// An agent that hangs up while its payment settles: the facilitator settles,
// and the request's context ends as it answers. The purchase still reads the
// answer and grants. Before, the settle's read of the answer and the grant's
// transaction ran on the request's context: the read failed ("settle
// failed") or the grant raised on the canceled context, and the record for
// the reconciler failed on it too, so the payment was taken with nothing
// granted and nothing to repair it from. The grant fake raises on a canceled
// context, as the database's transactions do.
func TestX402PurchaseGrantsWhenTheAgentHangsUpDuringTheSettle(t *testing.T) {
	setup := newX402V2TestSetup(t)
	payment, _ := x402V2TestClientPayment(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	previousData := x402GrantDataFunc
	x402GrantDataFunc = func(connOwner server.PgConn, grantCtx context.Context, networkId server.Id, sku *X402Sku, revenue model.NanoCents, response *X402SettleResponse, receipt *x402Receipt) error {
		if err := grantCtx.Err(); err != nil {
			panic(err)
		}
		return previousData(connOwner, grantCtx, networkId, sku, revenue, response, receipt)
	}
	t.Cleanup(func() { x402GrantDataFunc = previousData })
	previousAdd := addPaymentReconciliationEvent
	addPaymentReconciliationEvent = func(connOwner server.PgConn, eventCtx context.Context, event *model.PaymentReconciliationEvent) error {
		if err := eventCtx.Err(); err != nil {
			return err
		}
		return previousAdd(connOwner, eventCtx, event)
	}
	t.Cleanup(func() { addPaymentReconciliationEvent = previousAdd })

	// the agent hangs up as the facilitator answers the settle
	hangUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/settle") {
			cancel()
		}
		setup.facilitator.serve(w, r)
	}))
	t.Cleanup(hangUp.Close)
	previous := *setup.config
	c := *setup.config
	c.Facilitator.Url = hangUp.URL + setup.facilitator.basePath
	SetX402Config(&c)
	defer SetX402Config(&previous)
	setup.facilitator.set(func(f *x402CdpTestFacilitator) {
		f.requireJwt = false
	})

	var purchaseErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				purchaseErr = fmt.Errorf("the purchase raised: %v", r)
			}
		}()
		_, purchaseErr = X402Purchase(ctx, server.NewId(), payment, &X402PurchaseArgs{SkuId: X402SkuData1Tib}, x402PurchaseResource)
	}()
	if purchaseErr != nil {
		t.Fatalf("the settled purchase failed when the agent hung up: %v", purchaseErr)
	}
	if len(setup.grants.granted) != 1 {
		t.Fatalf("the settled purchase granted %d transactions, want its one", len(setup.grants.granted))
	}
}
