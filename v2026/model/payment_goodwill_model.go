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
//
// A Google Play window has no transaction id: Play's ends are scoped by the
// purchase token (owner, 2026-12-10: "Extend to Play", keyed on the purchase
// token and order). A Play marker's evidence is the order that paid the window
// (the GPA.… id on the customer's receipt, as the voided order's record names
// it), and its details also name the purchase token; the latest marker of a
// network's order decides. While a marker of the purchase holds past now, the
// purchase-token-scoped end on its network (on any network, for an end that
// names none) ends nothing: the Play refund leg and the voided purchase
// notification (EndVoidedPlayPurchaseInConn), the revocation webhook, and the
// renewal poll's and the reconcile's end of a purchase Play reports over. The
// command bounds a Play marker by the purchase's open window
// (bringyourctl payments goodwill), so it never keeps a later order's window.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The action of a goodwill marker row (payment_reconciliation_event).
const PaymentReconcileActionGoodwill = "goodwill"

// One goodwill marker: the window of NetworkId's renewals in Store that
// TransactionId paid (for Google Play, that OrderId paid for the purchase
// PurchaseToken) is not ended before Until.
type PaymentGoodwill struct {
	EventId   server.Id
	Store     string
	NetworkId server.Id
	// the store transaction that paid the window; "" for Google Play
	TransactionId string
	// Google Play only: the purchase, and the order that paid the window
	PurchaseToken string
	OrderId       string
	Until         time.Time
	Reason        string
	EventTime     time.Time
}

// The details of a goodwill marker row, as stored.
type paymentGoodwillDetails struct {
	Until  string `json:"until"`
	Reason string `json:"reason"`
	// Google Play only
	PurchaseToken string `json:"purchase_token,omitempty"`
}

var errPaymentGoodwillIncomplete = errors.New("a goodwill marker needs a store, a network, a transaction id (for Google Play, a purchase token and an order) and an until")

// Writes the marker as a payment_reconciliation_event row in the caller's
// transaction, the run id runId (the command or run that set it). The marker's
// event id and time are set on goodwill.
func AddPaymentGoodwillInTx(
	tx server.PgTx,
	ctx context.Context,
	runId server.Id,
	goodwill *PaymentGoodwill,
) error {
	if goodwill.Store == "" || goodwill.NetworkId == (server.Id{}) || goodwill.Until.IsZero() {
		return errPaymentGoodwillIncomplete
	}
	details := map[string]any{
		"until":  goodwill.Until.UTC().Format(time.RFC3339Nano),
		"reason": goodwill.Reason,
	}
	evidence := goodwill.TransactionId
	if goodwill.Store == SubscriptionMarketGoogle {
		if goodwill.PurchaseToken == "" || goodwill.OrderId == "" || goodwill.TransactionId != "" {
			return errPaymentGoodwillIncomplete
		}
		evidence = goodwill.OrderId
		details["purchase_token"] = goodwill.PurchaseToken
	}
	if evidence == "" {
		return errPaymentGoodwillIncomplete
	}
	networkId := goodwill.NetworkId
	event := &PaymentReconciliationEvent{
		RunId:     runId,
		Store:     goodwill.Store,
		NetworkId: &networkId,
		Action:    PaymentReconcileActionGoodwill,
		Evidence:  evidence,
		Details:   details,
	}
	if err := AddPaymentReconciliationEventInTx(tx, ctx, event); err != nil {
		return err
	}
	goodwill.EventId = event.EventId
	goodwill.EventTime = event.EventTime
	return nil
}

// movePaymentGoodwillsInTx lets the markers that still hold at now follow a purchase
// that moves to toNetworkId, whose window there names toTransactionId ("" for Google
// Play, whose markers name the purchase and its order). The operator gave the days to
// the person, for this plan, so they go where the plan goes: each marker is written
// again for toNetworkId, and lifted on the network it was written for, whose window
// can then end. A window is never kept on both.
func movePaymentGoodwillsInTx(
	tx server.PgTx,
	ctx context.Context,
	goodwills []*PaymentGoodwill,
	toNetworkId server.Id,
	toTransactionId string,
	now time.Time,
) {
	runId := server.NewId()
	for _, goodwill := range goodwills {
		if !now.Before(goodwill.Until) {
			continue
		}
		moved := *goodwill
		moved.NetworkId = toNetworkId
		moved.TransactionId = toTransactionId
		server.Raise(AddPaymentGoodwillInTx(tx, ctx, runId, &moved))
		lifted := *goodwill
		lifted.Until = now
		server.Raise(AddPaymentGoodwillInTx(tx, ctx, runId, &lifted))
	}
}

// The latest goodwill marker of each (network, transaction) among
// transactionIds in store: on networkId's renewals, or on any network's when
// networkId is nil. For Google Play the transaction ids are order ids, and each
// marker carries its purchase token. A marker whose details don't read is left
// out, so it keeps nothing. A range of the (store, action, event_time) index.
func GetPaymentGoodwillsInTx(
	tx server.PgTx,
	ctx context.Context,
	store string,
	networkId *server.Id,
	transactionIds []string,
) []*PaymentGoodwill {
	if len(transactionIds) == 0 {
		return []*PaymentGoodwill{}
	}
	return readPaymentGoodwillsInTx(tx, ctx, store, networkId, transactionIds, "")
}

// The latest goodwill marker of each (network, order) of store google that
// names the Play purchase token: on networkId's renewals, or on any network's
// when networkId is nil. Each order's latest marker decides, whichever
// purchase it names, as GetPaymentGoodwillsInTx reads them.
func GetPlayPaymentGoodwillsInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId *server.Id,
	purchaseToken string,
) []*PaymentGoodwill {
	if purchaseToken == "" {
		return []*PaymentGoodwill{}
	}
	return readPaymentGoodwillsInTx(tx, ctx, SubscriptionMarketGoogle, networkId, nil, purchaseToken)
}

// The latest marker of each (network, evidence) in store, among evidences
// (nil reads every evidence), then those that name purchaseToken when it is
// given. The store's markers are few (an operator sets each), and a range of
// the (store, action, event_time) index reads them.
func readPaymentGoodwillsInTx(
	tx server.PgTx,
	ctx context.Context,
	store string,
	networkId *server.Id,
	evidences []string,
	purchaseToken string,
) []*PaymentGoodwill {
	goodwills := []*PaymentGoodwill{}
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
		  AND evidence IS NOT NULL
		  AND ($3::varchar[] IS NULL OR evidence = ANY($3))
		  AND ($4::uuid IS NULL OR network_id = $4)
		ORDER BY network_id, evidence, event_time DESC, event_id DESC
		`,
		store,
		PaymentReconcileActionGoodwill,
		evidences,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			goodwill := &PaymentGoodwill{Store: store}
			var evidence string
			var detailsJson string
			server.Raise(result.Scan(
				&goodwill.EventId,
				&goodwill.NetworkId,
				&evidence,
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
			if store == SubscriptionMarketGoogle {
				// a Play marker names its purchase: one that names none keeps
				// nothing
				if details.PurchaseToken == "" {
					continue
				}
				goodwill.OrderId = evidence
				goodwill.PurchaseToken = details.PurchaseToken
			} else {
				goodwill.TransactionId = evidence
			}
			if purchaseToken != "" && goodwill.PurchaseToken != purchaseToken {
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
	if store == SubscriptionMarketGoogle {
		// Play's ends are scoped by the purchase token
		// (paymentGoodwillKeepsPurchaseInTx)
		return kept
	}
	for _, goodwill := range GetPaymentGoodwillsInTx(tx, ctx, store, networkId, transactionIds) {
		if now.Before(goodwill.Until) {
			kept[goodwill.TransactionId] = true
		}
	}
	return kept
}

// Whether a goodwill marker keeps the Play purchase from ending at now: a
// latest marker of one of its orders (GetPlayPaymentGoodwillsInTx) that holds
// past now, on networkId's renewals or, nil, any network's. Only Google Play
// ends are scoped by a purchase token; another store's keeps nothing here.
func paymentGoodwillKeepsPurchaseInTx(
	tx server.PgTx,
	ctx context.Context,
	store string,
	networkId *server.Id,
	purchaseToken string,
	now time.Time,
) bool {
	if store != SubscriptionMarketGoogle || purchaseToken == "" {
		return false
	}
	for _, goodwill := range GetPlayPaymentGoodwillsInTx(tx, ctx, networkId, purchaseToken) {
		if now.Before(goodwill.Until) {
			return true
		}
	}
	return false
}
