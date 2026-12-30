package controller

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/model"
)

// Counts the plans a restore moved off an account that is gone. An unreachable guest
// is judged by what is on record (model/unreachable_guest_model.go), so more of these
// moves than there are lost phones is a reason to look. The moves themselves are the
// subscription_moved events of payment_reconciliation_event.
var storePurchaseMoves = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "purchase_moves_total",
	Help:      "Store purchases a restore moved to the account that made it, by market, by why the account they were on is gone (from: deleted, or unreachable_guest for a guest account that nobody can reach) and by what the move gave (credit: given, none for a period that was credited and has ended, unknown for one from before the credits were kept in full, which support has to look up)",
}, []string{"market", "from", "credit"})

// What a move gave the account that made it.
const (
	// Pro, for what was left of the period or for one that was never credited
	storeMoveCreditGiven = "given"
	// nothing: the period was credited, and its window has ended or is there already
	storeMoveCreditNone = "none"
	// nothing, and nothing tells whether the purchase was ever credited
	storeMoveCreditUnknown = "unknown"
)

func init() {
	prometheus.MustRegister(storePurchaseMoves)
	// every series from zero, so an increase sees each one's first count
	for _, market := range []string{model.SubscriptionMarketApple, model.SubscriptionMarketGoogle} {
		for _, source := range []storeMoveSource{storeMoveSourceDeleted, storeMoveSourceUnreachableGuest} {
			for _, credit := range []string{storeMoveCreditGiven, storeMoveCreditNone, storeMoveCreditUnknown} {
				storePurchaseMoves.WithLabelValues(market, string(source), credit)
			}
		}
	}
}
