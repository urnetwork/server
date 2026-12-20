package model

// Database-backed test of the reconciler's listings of unresolved x402
// events (GetUnresolvedSettlementPendingEvents,
// GetUnresolvedSettledNotGrantedEvents). Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The settlement_pending listing names each transaction no real credited,
// already_credited, credit_unfulfillable or settlement_failed event resolves,
// once, by its first record, oldest first; dry-run rows neither list nor
// resolve, and events without a transaction or of another store are not
// listed. settlement_failed does not resolve a settled_not_granted event:
// that payment was settled.
func TestGetUnresolvedSettlementPendingEvents(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		evidence := func(name string) string {
			return "synthetic-" + name + "-" + server.NewId().String()
		}
		add := func(store string, action string, evidence string, dryRun bool) *PaymentReconciliationEvent {
			t.Helper()
			event := &PaymentReconciliationEvent{
				RunId:    server.NewId(),
				Store:    store,
				Action:   action,
				Evidence: evidence,
				Details:  map[string]any{"sku_id": "data_1tib"},
				DryRun:   dryRun,
			}
			connect.AssertEqual(t, AddPaymentReconciliationEvent(ctx, event), nil)
			return event
		}

		failed := evidence("failed")
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, failed, false)
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementFailed, failed, false)
		credited := evidence("credited")
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, credited, false)
		add(SubscriptionMarketX402, PaymentReconcileActionCredited, credited, false)
		support := evidence("support")
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, support, false)
		add(SubscriptionMarketX402, PaymentReconcileActionCreditUnfulfillable, support, false)
		retried := evidence("retried")
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, retried, false)
		add(SubscriptionMarketX402, PaymentReconcileActionAlreadyCredited, retried, false)

		// open: resolved only by a dry run
		dryResolved := evidence("dry-resolved")
		first := add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, dryResolved, false)
		add(SubscriptionMarketX402, PaymentReconcileActionCredited, dryResolved, true)
		// open: recorded twice, listed once by its first record
		twice := evidence("twice")
		second := add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, twice, false)
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, twice, false)

		// never listed
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, "", false)
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, evidence("dry-run"), true)
		add(SubscriptionMarketStripe, PaymentReconcileActionSettlementPending, evidence("other-store"), false)
		settled := evidence("settled")
		add(SubscriptionMarketX402, PaymentReconcileActionSettledNotGranted, settled, false)
		add(SubscriptionMarketX402, PaymentReconcileActionSettlementFailed, settled, false)

		events := GetUnresolvedSettlementPendingEvents(ctx, SubscriptionMarketX402, 10)
		connect.AssertEqual(t, len(events), 2)
		connect.AssertEqual(t, events[0].Evidence, dryResolved)
		connect.AssertEqual(t, events[0].EventId, first.EventId)
		connect.AssertEqual(t, events[0].Action, PaymentReconcileActionSettlementPending)
		connect.AssertEqual(t, events[0].Details["sku_id"], "data_1tib")
		connect.AssertEqual(t, events[1].Evidence, twice)
		connect.AssertEqual(t, events[1].EventId, second.EventId)

		limited := GetUnresolvedSettlementPendingEvents(ctx, SubscriptionMarketX402, 1)
		connect.AssertEqual(t, len(limited), 1)
		connect.AssertEqual(t, limited[0].Evidence, dryResolved)

		// the settled payment stays open for its grant
		settledEvents := GetUnresolvedSettledNotGrantedEvents(ctx, SubscriptionMarketX402, 10)
		connect.AssertEqual(t, len(settledEvents), 1)
		connect.AssertEqual(t, settledEvents[0].Evidence, settled)
		connect.AssertEqual(t, settledEvents[0].Action, PaymentReconcileActionSettledNotGranted)
	})
}
