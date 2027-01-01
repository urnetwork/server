// A network's agent keys share an admission lock. Purchases and work reserve
// the same day and month budgets. No remote call holds a database lock.

package model

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// A payment's authorization or a job's immutable operation id names one spend.
type AgentSpend struct {
	Id              []byte
	NetworkId       server.Id
	ApiKeyId        *server.Id
	Kind            string
	SkuId           string
	AmountNanoUsd   int64
	CreditNanoUsd   int64
	AdmittedAt      time.Time
	State           string
	TransactionId   string
	Chain           string
	SettlementTerms map[string]any
	Fingerprint     []byte
	PayerInPayment  bool
}

const (
	AgentSpendPayment   = "payment"
	AgentSpendHeld      = "held"
	AgentSpendPending   = "pending"
	AgentSpendPaid      = "paid"
	AgentSpendPosted    = "posted"
	AgentSpendRefused   = "refused"
	AgentSpendUnknown   = "unknown"
	AgentSpendConflict  = "spend_conflict"
	AgentSpendDailyLoad = "daily_load"
)

// Read a prior decision before a retry checks the remaining budget again.
// Do not disclose a different principal's payment or let it pay for a new job.
func FindAgentSpend(ctx context.Context, db server.PgQuerier, request *AgentSpend) (previous *AgentSpend, refusal AgentKeyRefusal) {
	rows, err := db.Query(ctx, `
        SELECT network_id,api_key_id,kind,sku_id,amount_nano_usd,credit_nano_usd,
            admitted_at,state,COALESCE(transaction_id,''),COALESCE(chain,''),fingerprint,payer_in_payment
        FROM agent_spend WHERE spend_id=$1
    `, request.Id)
	server.WithPgResult(rows, err, func() {
		if !rows.Next() {
			return
		}
		found := &AgentSpend{Id: request.Id}
		server.Raise(rows.Scan(&found.NetworkId, &found.ApiKeyId, &found.Kind, &found.SkuId, &found.AmountNanoUsd,
			&found.CreditNanoUsd, &found.AdmittedAt, &found.State, &found.TransactionId, &found.Chain, &found.Fingerprint, &found.PayerInPayment))
		if found.NetworkId != request.NetworkId || (found.ApiKeyId == nil) != (request.ApiKeyId == nil) ||
			found.ApiKeyId != nil && *found.ApiKeyId != *request.ApiKeyId ||
			!bytes.Equal(found.Fingerprint, request.Fingerprint) || found.Kind != request.Kind || found.SkuId != request.SkuId || found.AmountNanoUsd != request.AmountNanoUsd ||
			found.CreditNanoUsd != request.CreditNanoUsd {
			refusal = AgentSpendConflict
			return
		}
		previous = found
	})
	return
}

// Read the live key and its policy under the network lock. Deleting a key,
// lowering a limit or revoking it cannot race past this check.
func agentSpendKeyInTx(ctx context.Context, tx server.PgTx, request *AgentSpend, at time.Time) AgentKeyRefusal {
	key := *request.ApiKeyId
	var exists bool
	server.Raise(tx.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM account_api_key WHERE network_id=$1 AND api_key_id=$2 FOR SHARE)
    `, request.NetworkId, key).Scan(&exists))
	if !exists {
		return AgentKeyRefusalRevoked
	}
	var policy *AgentKeyPolicy
	rows, err := tx.Query(ctx, `SELECT `+agentKeyPolicyColumns+` FROM account_api_key_policy WHERE api_key_id=$1 FOR SHARE`, key)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			policy = scanAgentKeyPolicy(rows)
		}
	})
	if policy == nil {
		return AgentKeyRefusalNone
	}
	if policy.NetworkId != request.NetworkId || !policy.UsableAt(server.NowUtc()) {
		return AgentKeyRefusalRevoked
	}
	if request.Kind == AgentSpendPayment && policy.PaymentCapNanoUsd != nil && *policy.PaymentCapNanoUsd < request.AmountNanoUsd {
		return AgentKeyRefusalPaymentCap
	}
	if policy.SpendCapDayNanoUsd != nil || policy.SpendCapMonthNanoUsd != nil {
		spent := agentKeySpentInConn(ctx, tx, request.NetworkId, key, at)
		if !agentKeySpendWithin(policy, spent, request.AmountNanoUsd) {
			return AgentKeyRefusalSpendCap
		}
	}
	return AgentKeyRefusalNone
}

// A nil prior decision and an empty refusal transfer the hold to this caller.
// Use read committed. Statements after the advisory lock must see the previous
// owner's commit. Check the compute ledger on this same transaction.
func ReserveAgentSpendInTx(ctx context.Context, tx server.PgTx, request *AgentSpend, at time.Time, dailyLoad int64, checkCredit func() AgentKeyRefusal) (*AgentSpend, AgentKeyRefusal) {
	if len(request.Id) != 32 || request.AmountNanoUsd < 0 || request.CreditNanoUsd < 0 ||
		request.Kind == "" || request.Kind != AgentSpendPayment && (request.ApiKeyId == nil || request.CreditNanoUsd != 0) {
		return nil, AgentSpendConflict
	}
	if err := LockPaymentNetworkInTx(tx, ctx, request.NetworkId); err != nil {
		return nil, AgentKeyRefusalRevoked
	}
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "agent_spend/"+request.NetworkId.String()))
	if previous, refusal := FindAgentSpend(ctx, tx, request); previous != nil || refusal != "" {
		return previous, refusal
	}
	if request.ApiKeyId != nil {
		if refusal := agentSpendKeyInTx(ctx, tx, request, at); refusal != "" {
			return nil, refusal
		}
	}
	if request.CreditNanoUsd > 0 {
		start := apiKeyUsageDay(at)
		var posted, today int64
		// Read both sides of a concurrent hold-to-purchase transfer in one snapshot.
		server.Raise(tx.QueryRow(ctx, `
            SELECT (SELECT COALESCE(SUM(compute_credit_nano_usd),0)
                FROM x402_purchase WHERE network_id=$1 AND $2<=purchase_time AND purchase_time<$3
                    AND compute_credit_nano_usd IS NOT NULL),
                COALESCE(SUM(credit_nano_usd) FILTER (WHERE $2<=admitted_at AND admitted_at<$3),0)
            FROM agent_spend WHERE network_id=$1 AND state NOT IN ('posted','refused')
        `, request.NetworkId, start, start.AddDate(0, 0, 1)).Scan(&posted, &today))
		if dailyLoad-posted < today || dailyLoad-posted-today < request.CreditNanoUsd {
			return nil, AgentSpendDailyLoad
		}
		if checkCredit != nil {
			if refusal := checkCredit(); refusal != "" {
				return nil, refusal
			}
		}
	}
	tag := server.RaisePgResult(tx.Exec(ctx, `
        INSERT INTO agent_spend (
            spend_id,network_id,api_key_id,kind,sku_id,amount_nano_usd,credit_nano_usd,admitted_at,state,update_time,settlement_terms,fingerprint
        ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'held',$8,$9,$10)
        ON CONFLICT (spend_id) DO NOTHING
    `, request.Id, request.NetworkId, request.ApiKeyId, request.Kind, request.SkuId, request.AmountNanoUsd, request.CreditNanoUsd, at, request.SettlementTerms, request.Fingerprint))
	if tag.RowsAffected() != 1 {
		return nil, AgentSpendConflict
	}
	return nil, AgentKeyRefusalNone
}

// A transaction already bound to another authorization cannot buy twice.
var ErrAgentSettlementUsed = errors.New("settlement already bound to another payment")

// Record the facilitator's decision before attempting the grant. The same
// settlement can be returned for two submissions. Only its original hold may
// reach the ledger, irrespective of which handler finishes first.
func RecordAgentPayment(ctx context.Context, request *AgentSpend, state string, transaction string, chain string) (returnErr error) {
	switch state {
	case AgentSpendPending, AgentSpendPaid:
		if transaction == "" || chain == "" {
			return errors.New("missing payment confirmation")
		}
	case AgentSpendUnknown, AgentSpendRefused:
		if transaction != "" || chain != "" {
			return errors.New("unexpected payment confirmation")
		}
	default:
		return errors.New("invalid payment outcome")
	}
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		outcome := state
		if transaction != "" {
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "x402_settle/"+transaction))
			var duplicate bool
			server.Raise(tx.QueryRow(ctx, `
                SELECT EXISTS (SELECT 1 FROM agent_spend WHERE transaction_id=$1 AND spend_id<>$2)
                    OR EXISTS (SELECT 1 FROM x402_purchase WHERE transaction_id=$1
                        AND NOT EXISTS (SELECT 1 FROM agent_spend WHERE transaction_id=$1 AND spend_id=$2))
            `, transaction, request.Id).Scan(&duplicate))
			if duplicate {
				outcome = AgentSpendRefused
				returnErr = ErrAgentSettlementUsed
			}
		}
		tag := server.RaisePgResult(tx.Exec(ctx, `
            UPDATE agent_spend SET state=$2,
                transaction_id=CASE WHEN $2<>'refused' THEN NULLIF($3,'') END,
                chain=CASE WHEN $2<>'refused' THEN NULLIF($4,'') END,update_time=$5,payer_in_payment=$7
            WHERE spend_id=$1 AND kind='payment' AND state IN ('held','unknown') AND network_id=$6
        `, request.Id, outcome, transaction, chain, server.NowUtc(), request.NetworkId, request.PayerInPayment))
		if tag.RowsAffected() == 0 {
			previous, refusal := FindAgentSpend(ctx, tx, request)
			if refusal != "" || previous == nil || previous.TransactionId != transaction ||
				(previous.State != state && !(previous.State == AgentSpendPosted && state == AgentSpendPaid)) {
				returnErr = ErrAgentSettlementUsed
			}
		}
	}, server.TxReadCommitted)
	return
}

// Finish the original reservation inside the grant, even when reconciliation
// runs in another process after the caller vanished.
func postAgentPaymentInTx(ctx context.Context, tx server.PgTx, record *X402PurchaseRecord) {
	rows, err := tx.Query(ctx, `
        UPDATE agent_spend SET state='posted',update_time=$3
        WHERE network_id=$1 AND transaction_id=$2 AND state IN ('paid','pending')
        RETURNING api_key_id,admitted_at,sku_id,amount_nano_usd
    `, record.NetworkId, record.TransactionId, server.NowUtc())
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			var amount int64
			var sku string
			server.Raise(rows.Scan(&record.ApiKeyId, &record.PurchaseTime, &sku, &amount))
			if record.SkuId != sku || record.AmountNanoUsd != amount {
				server.Raise(errors.New("the settlement does not match the admitted purchase"))
			}
		}
	})
}

// The chain reader established that the pending transfer failed. Unconfirmed
// or missing replies stay reserved until there is a definitive outcome.
func RefusePendingAgentPaymentInConn(conn server.PgConn, ctx context.Context, transaction string) {
	server.TxInConn(ctx, conn, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
            UPDATE agent_spend SET state='refused',update_time=$2
            WHERE transaction_id=$1 AND state='pending'
        `, transaction, server.NowUtc()))
	}, server.TxReadCommitted)
}

// Restore the ordinary reconciliation event if a worker died between saving
// a receipt and queuing or granting it. A missing receipt is never evidence
// of failure. Surface such holds for the operator and leave them charged to
// the original allowance until the facilitator supplies a definitive answer.
func RecoverAgentPaymentsInConn(conn server.PgConn, ctx context.Context, before time.Time, limit int) (awaitingReceipt bool) {
	server.TxInConn(ctx, conn, func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
            SELECT EXISTS (SELECT 1 FROM agent_spend
                WHERE kind='payment' AND state IN ('held','unknown') AND update_time<$1)
        `, before).Scan(&awaitingReceipt))
		rows, err := tx.Query(ctx, `
            SELECT network_id,state,transaction_id,chain,settlement_terms
            FROM agent_spend s
            WHERE kind='payment' AND state IN ('paid','pending') AND update_time<$1
                AND settlement_terms IS NOT NULL
                AND NOT EXISTS (SELECT 1 FROM payment_reconciliation_event
                    WHERE store=$2 AND evidence=s.transaction_id AND NOT dry_run AND action IN ($3,$4))
            ORDER BY update_time,spend_id LIMIT $5 FOR UPDATE OF s SKIP LOCKED
        `, before, SubscriptionMarketX402, PaymentReconcileActionSettledNotGranted, PaymentReconcileActionSettlementPending, limit)
		var events []*PaymentReconciliationEvent
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var state, chain string
				event := &PaymentReconciliationEvent{RunId: server.NewId(), Store: SubscriptionMarketX402, Action: PaymentReconcileActionSettledNotGranted}
				server.Raise(rows.Scan(&event.NetworkId, &state, &event.Evidence, &chain, &event.Details))
				if state == AgentSpendPending {
					event.Action = PaymentReconcileActionSettlementPending
				}
				event.Details["network"] = chain
				events = append(events, event)
			}
		})
		for _, event := range events {
			AddPaymentReconciliationEventOnceInTx(tx, ctx, event)
		}
	}, server.TxReadCommitted)
	return
}
