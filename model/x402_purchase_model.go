package model

// Every x402 purchase, by its settle transaction (sidecar DESIGN-MCP.md §51.5,
// §51.8, §51.12; AGENTS-HANDOFF.md items 8 and 9; D-AG-10, D-AG-18).
//
// x402_purchase is written in the grant's own transaction for every sku, so a
// settle transaction names its network once whatever it bought: the key it was
// made with (the key id on charges and lots, §51.12), its sku and amount, and,
// for compute credit, the credit the compute ledger has yet to write as a lot.
//
// The compute ledger's outbox. The ledger, sidecar's computeservice as entry 23
// builds it (DESIGN-COMPUTE §9.4, §48.8), writes one purchase lot of market
// x402 per settlement, its market_ref the settle transaction, under the lots'
// UNIQUE (market, market_ref), so a settlement credits once however often it
// is delivered. Where no process links that ledger the credit waits here:
// ListX402ComputeCreditsPending and MarkX402ComputeCreditLedgered are what the
// reconciler drains (controller.X402ComputeCreditDrain).

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// One x402 purchase as granted.
type X402PurchaseRecord struct {
	TransactionId string
	NetworkId     server.Id
	// the agent key the purchase was made with; nil for a network's own sign-in
	ApiKeyId      *server.Id
	SkuId         string
	AmountNanoUsd int64
	// the network the money moved on, as x402 v1 names it ("base", "solana")
	Chain        string
	PurchaseTime time.Time
	// compute credit only: what the ledger credits
	ComputeCreditNanoUsd *int64
}

// Records the purchase in tx, once per settle transaction; inserted is false
// when the transaction has its row already. A purchase made with a key counts
// to the key's day (agent_usage_model.go).
func AddX402PurchaseInTx(ctx context.Context, tx server.PgTx, record *X402PurchaseRecord) (inserted bool) {
	postAgentPaymentInTx(ctx, tx, record)
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO x402_purchase (
				transaction_id,
				network_id,
				api_key_id,
				sku_id,
				amount_nano_usd,
				chain,
				purchase_time,
				compute_credit_nano_usd
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (transaction_id) DO NOTHING
		`,
		record.TransactionId,
		record.NetworkId,
		record.ApiKeyId,
		record.SkuId,
		record.AmountNanoUsd,
		record.Chain,
		record.PurchaseTime,
		record.ComputeCreditNanoUsd,
	))
	inserted = tag.RowsAffected() == 1
	if inserted && record.ApiKeyId != nil {
		addApiKeyUsageInTx(ctx, tx, record.NetworkId, *record.ApiKeyId, record.PurchaseTime, &ApiKeyUsageDelta{
			PurchaseCount:   1,
			PurchaseNanoUsd: record.AmountNanoUsd,
		})
	}
	return
}

// The network's compute credit bought by x402 in the UTC day of now, in nano
// USD: §48.8's daily load counts it with every other purchase.
func GetX402ComputeCreditDayNanoUsd(ctx context.Context, networkId server.Id, now time.Time) (nanoUsd int64) {
	day := now.UTC().Truncate(24 * time.Hour)
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COALESCE(SUM(compute_credit_nano_usd), 0)
				FROM x402_purchase
				WHERE network_id = $1 AND $2 <= purchase_time AND purchase_time < $3
					AND compute_credit_nano_usd IS NOT NULL
			`,
			networkId,
			day,
			day.Add(24*time.Hour),
		).Scan(&nanoUsd))
	})
	return
}

// One compute credit the ledger has to write as a lot of market x402.
type X402ComputeCredit struct {
	TransactionId string
	NetworkId     server.Id
	ApiKeyId      *server.Id
	AmountNanoUsd int64
	PurchaseTime  time.Time
}

// The compute credits waiting for the ledger, oldest first.
func ListX402ComputeCreditsPending(ctx context.Context, limit int) (credits []*X402ComputeCredit) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT transaction_id, network_id, api_key_id, compute_credit_nano_usd, purchase_time
				FROM x402_purchase
				WHERE compute_credit_nano_usd IS NOT NULL AND ledger_credit_time IS NULL
				ORDER BY purchase_time, transaction_id
				LIMIT $1
			`,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				credit := &X402ComputeCredit{}
				server.Raise(result.Scan(
					&credit.TransactionId,
					&credit.NetworkId,
					&credit.ApiKeyId,
					&credit.AmountNanoUsd,
					&credit.PurchaseTime,
				))
				credit.PurchaseTime = credit.PurchaseTime.UTC()
				credits = append(credits, credit)
			}
		})
	})
	return
}

// Marks the credit written as a lot; false when it was marked already or is no
// compute credit. The ledger marks only after its lot commits, and its lot is
// unique by the settlement, so a crash between the two credits once.
func MarkX402ComputeCreditLedgered(ctx context.Context, transactionId string, at time.Time) (marked bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE x402_purchase
				SET ledger_credit_time = $2
				WHERE transaction_id = $1 AND compute_credit_nano_usd IS NOT NULL AND ledger_credit_time IS NULL
			`,
			transactionId,
			at,
		))
		marked = tag.RowsAffected() == 1
	})
	return
}
