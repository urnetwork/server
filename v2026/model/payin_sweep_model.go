package model

// The weekly pay-in sweep's records (payin_sweep_schema.go,
// controller/payin_sweep.go): its state, one versioned row per mode, its
// append-only event ledger, and the read of the credited pay-ins it sells.

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The sweep's modes, each with its own state row.
const (
	PayinSweepModeShadow = "shadow"
	PayinSweepModeLive   = "live"
)

func requirePayinSweepMode(mode string) string {
	if mode != PayinSweepModeShadow && mode != PayinSweepModeLive {
		panic(errors.New("payin sweep: unknown mode"))
	}
	return mode
}

// GetPayinSweepState is the sweep's state in one mode and its version; nil at
// version 0 before its first write.
func GetPayinSweepState(ctx context.Context, mode string) (state []byte, version uint64) {
	mode = requirePayinSweepMode(mode)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT state, version FROM payin_sweep_state WHERE mode = $1`, mode)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var text string
				var stored int64
				server.Raise(result.Scan(&text, &stored))
				state, version = []byte(text), uint64(stored)
			}
		})
	})
	return state, version
}

// SavePayinSweepState replaces the state if it is still at version and returns
// the new version. ok is false when another writer got there first, which
// leaves the row as that writer left it.
func SavePayinSweepState(ctx context.Context, mode string, state []byte, version uint64) (next uint64, ok bool) {
	mode = requirePayinSweepMode(mode)
	server.Tx(ctx, func(tx server.PgTx) {
		now := server.NowUtc()
		var affected int64
		if version == 0 {
			tag, err := tx.Exec(ctx, `
				INSERT INTO payin_sweep_state (mode, version, state, update_time)
				VALUES ($1, 1, $2, $3)
				ON CONFLICT (mode) DO NOTHING
			`, mode, string(state), now)
			server.Raise(err)
			affected = tag.RowsAffected()
		} else {
			tag, err := tx.Exec(ctx, `
				UPDATE payin_sweep_state SET version = $3, state = $4, update_time = $5
				WHERE mode = $1 AND version = $2
			`, mode, int64(version), int64(version+1), string(state), now)
			server.Raise(err)
			affected = tag.RowsAffected()
		}
		ok = affected == 1
	})
	return version + 1, ok
}

// One step of the sweep, as the ledger keeps it.
type PayinSweepEvent struct {
	EventId   server.Id
	Mode      string
	Kind      string
	EventTime time.Time
	Data      map[string]any
}

// AddPayinSweepEvent appends one step to the ledger.
func AddPayinSweepEvent(ctx context.Context, mode string, eventTime time.Time, kind string, data map[string]any) {
	mode = requirePayinSweepMode(mode)
	encoded, err := json.Marshal(data)
	server.Raise(err)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO payin_sweep_event (event_id, mode, kind, event_time, data)
			VALUES ($1, $2, $3, $4, $5)
		`, server.NewId(), mode, kind, eventTime, string(encoded)))
	})
}

// GetPayinSweepEvents is the newest limit events of one mode, newest first.
func GetPayinSweepEvents(ctx context.Context, mode string, limit int) []*PayinSweepEvent {
	mode = requirePayinSweepMode(mode)
	events := []*PayinSweepEvent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT event_id, mode, kind, event_time, data FROM payin_sweep_event
			WHERE mode = $1
			ORDER BY event_time DESC, event_id DESC
			LIMIT $2
		`, mode, limit)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				event := &PayinSweepEvent{}
				var data string
				server.Raise(result.Scan(&event.EventId, &event.Mode, &event.Kind, &event.EventTime, &data))
				if err := json.Unmarshal([]byte(data), &event.Data); err != nil {
					event.Data = map[string]any{"undecodable": true}
				}
				events = append(events, event)
			}
		})
	})
	return events
}

// One asset's credited pay-ins in a window: the atomic amount and the credited
// USD value, both summed exactly.
type PayinCreditedTotal struct {
	Asset             string
	AmountAtomic      *big.Int
	UsdValueNanoCents *big.Int
	Count             int64
}

// GetPayinCreditedTotals sums the credited crypto pay-ins of each asset at or
// after since and, with until nonzero, before until. Only credited payments
// count: one still being confirmed, under review, orphaned or ignored is never
// sold. Every asset asked for is in the answer, at zero when it has none.
//
//   - A coin's pay-ins are its credited receipts, by when each was first seen.
//   - USDC's are the credited USDC invoices, by their credit: the rail records
//     a USDC payment (the Helius webhook's, the reconcile's or an operator's
//     credit) on its invoice and keeps no receipt of it. Each counts at its
//     quoted amount, which the rail takes as received (the refund reads the
//     same; a credited payment is never short of it by more than the
//     webhook's cent of float tolerance), and at the USD value it was
//     credited at. A USDC receipt, which the rail never writes, is not read,
//     so nothing counts twice.
//
// Both times are kept to the day once the invoice is unlinked, so a window
// that starts at midnight UTC keeps every pay-in it took in.
func GetPayinCreditedTotals(ctx context.Context, assets []string, since time.Time, until time.Time) map[string]*PayinCreditedTotal {
	totals := map[string]*PayinCreditedTotal{}
	for _, asset := range assets {
		totals[asset] = &PayinCreditedTotal{Asset: asset, AmountAtomic: new(big.Int), UsdValueNanoCents: new(big.Int)}
	}
	if len(assets) == 0 {
		return totals
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT
				asset,
				COALESCE(SUM(amount_atomic), 0)::text,
				COALESCE(SUM(usd_value_nano_cents), 0)::text,
				COUNT(*)
			FROM (
				SELECT asset, amount_atomic, usd_value_nano_cents
				FROM crypto_payment_receipt
				WHERE state = $1
					AND asset = ANY($2)
					AND asset <> $5
					AND $3 <= first_seen_at
					AND ($4::timestamp IS NULL OR first_seen_at < $4::timestamp)
				UNION ALL
				SELECT asset, amount_atomic, credited_usd_nano_cents
				FROM crypto_payment_intent
				WHERE asset = $5
					AND asset = ANY($2)
					AND credited_at IS NOT NULL
					AND $3 <= credited_at
					AND ($4::timestamp IS NULL OR credited_at < $4::timestamp)
			) payin
			GROUP BY asset
		`, CryptoReceiptStateCredited, assets, since, payinOptionalTime(until), CryptoAssetUsdcSolana)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var asset, amount, usd string
				var count int64
				server.Raise(result.Scan(&asset, &amount, &usd, &count))
				total := totals[asset]
				if total == nil {
					continue
				}
				if _, ok := total.AmountAtomic.SetString(amount, 10); !ok {
					panic(errors.New("payin sweep: undecodable receipt sum"))
				}
				if _, ok := total.UsdValueNanoCents.SetString(usd, 10); !ok {
					panic(errors.New("payin sweep: undecodable receipt value"))
				}
				total.Count = count
			}
		})
	})
	return totals
}

func payinOptionalTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
