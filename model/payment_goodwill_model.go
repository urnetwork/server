package model

// Goodwill markers: a window of Pro the operator keeps whatever its store
// later says about the purchase (owner, 2026-12-09: "Pin it as goodwill").
// It came up when the reconcile credited a yearly App Store transaction the
// customer had since upgraded to a monthly plan on another account, and the
// owner left the year in place as goodwill: nothing kept the App Store status
// leg from ending the year's window once the monthly plan lapses.
//
// A marker is a payment_reconciliation_event row, as the reconcile's paged
// legs' checkpoints are (payment_reconcile_checkpoint_model.go), so it needs
// no table of its own: action goodwill, the store (the renewal's market) and
// the network of the window it keeps, evidence the store transaction id that
// paid the window, and details with the time it holds until and a short
// reason. The latest marker of a network's transaction decides, so a later
// marker with an earlier until shortens or lifts it.
//
// endReconciledEntitlementInTx honors it: a transaction whose marker holds
// past now is taken out of the scope of every "store says it is already over"
// end, which are the App Store status leg of the hourly reconciliation and the
// App Store refund and revocation webhook among them, so its window and the Pro
// balance it granted run to their own end. A marker never lengthens a window:
// the window still ends at its own end_time.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

// The action of a goodwill marker row (payment_reconciliation_event).
const PaymentReconcileActionGoodwill = "goodwill"

// One goodwill marker: the window of NetworkId's renewals in Store that
// TransactionId paid is not ended before Until.
type PaymentGoodwill struct {
	EventId       server.Id
	Store         string
	NetworkId     server.Id
	TransactionId string
	Until         time.Time
	Reason        string
	EventTime     time.Time
}

// The details of a goodwill marker row, as stored.
type paymentGoodwillDetails struct {
	Until  string `json:"until"`
	Reason string `json:"reason"`
}

var errPaymentGoodwillIncomplete = errors.New("a goodwill marker needs a store, a network, a transaction id and an until")

// Writes the marker as a payment_reconciliation_event row in the caller's
// transaction, the run id runId (the command or run that set it). The marker's
// event id and time are set on goodwill.
func AddPaymentGoodwillInTx(
	tx server.PgTx,
	ctx context.Context,
	runId server.Id,
	goodwill *PaymentGoodwill,
) error {
	if goodwill.Store == "" || goodwill.NetworkId == (server.Id{}) || goodwill.TransactionId == "" || goodwill.Until.IsZero() {
		return errPaymentGoodwillIncomplete
	}
	networkId := goodwill.NetworkId
	event := &PaymentReconciliationEvent{
		RunId:     runId,
		Store:     goodwill.Store,
		NetworkId: &networkId,
		Action:    PaymentReconcileActionGoodwill,
		Evidence:  goodwill.TransactionId,
		Details: map[string]any{
			"until":  goodwill.Until.UTC().Format(time.RFC3339Nano),
			"reason": goodwill.Reason,
		},
	}
	if err := AddPaymentReconciliationEventInTx(tx, ctx, event); err != nil {
		return err
	}
	goodwill.EventId = event.EventId
	goodwill.EventTime = event.EventTime
	return nil
}

// The latest goodwill marker of each (network, transaction) among
// transactionIds in store: on networkId's renewals, or on any network's when
// networkId is nil. A marker whose details don't read is left out, so it
// keeps nothing. A range of the (store, action, event_time) index.
func GetPaymentGoodwillsInTx(
	tx server.PgTx,
	ctx context.Context,
	store string,
	networkId *server.Id,
	transactionIds []string,
) []*PaymentGoodwill {
	goodwills := []*PaymentGoodwill{}
	if len(transactionIds) == 0 {
		return goodwills
	}
	result, err := tx.Query(
		ctx,
		`
		SELECT DISTINCT ON (network_id, evidence)
			event_id,
			network_id,
			evidence,
			COALESCE(details, ''),
			event_time
		FROM payment_reconciliation_event
		WHERE store = $1
		  AND action = $2
		  AND NOT dry_run
		  AND network_id IS NOT NULL
		  AND evidence = ANY($3)
		  AND ($4::uuid IS NULL OR network_id = $4)
		ORDER BY network_id, evidence, event_time DESC, event_id DESC
		`,
		store,
		PaymentReconcileActionGoodwill,
		transactionIds,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			goodwill := &PaymentGoodwill{Store: store}
			var detailsJson string
			server.Raise(result.Scan(
				&goodwill.EventId,
				&goodwill.NetworkId,
				&goodwill.TransactionId,
				&detailsJson,
				&goodwill.EventTime,
			))
			var details paymentGoodwillDetails
			if json.Unmarshal([]byte(detailsJson), &details) != nil {
				continue
			}
			until, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(details.Until))
			if parseErr != nil {
				continue
			}
			goodwill.Until = until.UTC()
			goodwill.Reason = details.Reason
			goodwills = append(goodwills, goodwill)
		}
	})
	return goodwills
}

// The transaction ids of transactionIds in store that a goodwill marker keeps
// from ending at now: a latest marker that holds past now, on networkId's
// renewals or, nil, any network's.
func paymentGoodwillKeptTransactionIdsInTx(
	tx server.PgTx,
	ctx context.Context,
	store string,
	networkId *server.Id,
	transactionIds []string,
	now time.Time,
) map[string]bool {
	kept := map[string]bool{}
	for _, goodwill := range GetPaymentGoodwillsInTx(tx, ctx, store, networkId, transactionIds) {
		if now.Before(goodwill.Until) {
			kept[goodwill.TransactionId] = true
		}
	}
	return kept
}
