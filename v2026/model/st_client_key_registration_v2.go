// Registration v2's re-issue and v1 purge (owner decisions 52 and 53,
// 2026-12-12; docs/operations/client-key-registration-v2.md).
//
// The re-issue steps every current v1 head of the operator's domain to v2,
// re-stating its key or withdrawal as the next generation
// (ReissueStClientKeyHistoryV2), so every live device's history continues in
// v2 and is served from that step. A device that registers before the re-issue
// reaches it is stepped by that registration.
//
// The purge then deletes each stepped history's v1 generations, the rows that
// name the device's network, once the step is StClientKeyHistoryV1PurgeFloor
// old. Validators never read a client-key registration back from the server
// once a capture returns: they keep the complete response and replay it from
// their own files (sn validator/release_client_key_history_v2.go:3-5,
// release_decision_history_v2.go:270-292), and a live capture lasts one
// steering pass. The floor is the 22 days the owner set for removing
// client-key registration evidence on 2026-12-08
// (evidencemove/move.go:264-286), which covers that pass, a 7-day epoch with
// its 48-hour finalize and challenge windows, and the 7-day history floor.
// The history guard (db_client_key_registration_v2.go) admits only these
// deletes, and refuses any younger one.
// Functions are safe concurrently.
package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The shortest time from a history's v2 step to the deletion of its v1
// generations. The history guard enforces the same floor.
const StClientKeyHistoryV1PurgeFloor = 22 * 24 * time.Hour

// Registration v2 writes, by kind: a registration, the step a registration
// wrote before it, or the re-issue's step.
var stClientKeyRegistrationV2WrittenCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_st_client_key_registration_v2_written_total",
	Help: "Client-key registrations written as registration v2, by kind: registration, step (the v1 -> v2 step a registration wrote first) or reissue",
}, []string{"kind"})

// The v1 generations the purge deleted.
var stClientKeyHistoryV1PurgedRowsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_st_client_key_history_v1_purged_rows_total",
	Help: "v1 client-key registrations the registration v2 purge deleted",
}, []string{})

func init() {
	for _, kind := range []string{"registration", "step", "reissue"} {
		stClientKeyRegistrationV2WrittenCounter.WithLabelValues(kind)
	}
	stClientKeyHistoryV1PurgedRowsCounter.WithLabelValues()
	prometheus.MustRegister(stClientKeyRegistrationV2WrittenCounter, stClientKeyHistoryV1PurgedRowsCounter)
}

// Counts one committed v2 write of writes generations.
func stClientKeyRegistrationV2Writes(writes int, stepped bool, reissue bool) {
	switch {
	case reissue:
		stClientKeyRegistrationV2WrittenCounter.WithLabelValues("reissue").Add(float64(writes))
	case stepped:
		stClientKeyRegistrationV2WrittenCounter.WithLabelValues("step").Inc()
		stClientKeyRegistrationV2WrittenCounter.WithLabelValues("registration").Add(float64(writes - 1))
	default:
		stClientKeyRegistrationV2WrittenCounter.WithLabelValues("registration").Add(float64(writes))
	}
}

// One page of the re-issue's pass: the heads of domainHash after the cursor,
// in client order, at most scan of them, and the clients among them whose
// current head is still v1 and not retired. done is true once the page ends
// the pass. Each statement reads at most scan index entries.
func ListStClientKeyV1Heads(ctx context.Context, domainHash [32]byte, after server.Id, scan int) (clientIDs []server.Id, last server.Id, done bool, resultErr error) {
	if ctx == nil || scan < 1 {
		return nil, server.Id{}, false, errors.New("client-key v1 head page needs a context and a positive bound")
	}
	resultErr = stClientKeyRaised(server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL statement_timeout = 30000`))
			rows, err := tx.Query(ctx, `
				SELECT client_id, is_current AND NOT retired AND v2_generation IS NULL
				FROM st_client_key_head
				WHERE client_id > $1 AND domain_hash = $2
				ORDER BY client_id
				LIMIT $3
			`, after, domainHash[:], scan)
			server.WithPgResult(rows, err, func() {
				count := 0
				for rows.Next() {
					var clientID server.Id
					var v1 bool
					server.Raise(rows.Scan(&clientID, &v1))
					count++
					last = clientID
					if v1 {
						clientIDs = append(clientIDs, clientID)
					}
				}
				done = count < scan
			})
		}, server.OptReadOnly())
	}))
	if resultErr != nil {
		return nil, server.Id{}, false, resultErr
	}
	if last == (server.Id{}) {
		last = after
	}
	return clientIDs, last, done, nil
}

// A position in the purge's pass over st_client_key_head, in primary key
// order. The zero cursor is before every head.
type StClientKeyV1PurgeCursor struct {
	ClientId   server.Id `json:"client_id"`
	DomainHash []byte    `json:"domain_hash,omitempty"`
}

// What one purge batch did.
type StClientKeyV1PurgeReport struct {
	// heads the batch read, and those whose v1 generations were due
	ExaminedHeadCount int
	DueHeadCount      int
	// v1 generations deleted
	PurgedRowCount int64
	// the batch's page ended the pass
	Done bool
}

// One batch of the v1 purge: it reads at most scan heads after the cursor, in
// primary key order, and deletes the v1 generations of those whose v2 step is
// at least StClientKeyHistoryV1PurgeFloor older than now, in one transaction
// under the history guard's purge opt-in. A head stepped later is deleted by a
// later pass. now is the caller's clock; the guard checks the floor against
// the database's own.
func PurgeStClientKeyHistoryV1(ctx context.Context, now time.Time, after StClientKeyV1PurgeCursor, scan int) (report StClientKeyV1PurgeReport, next StClientKeyV1PurgeCursor, resultErr error) {
	if ctx == nil || scan < 1 || now.IsZero() {
		return report, after, errors.New("client-key v1 purge needs a context, a clock and a positive bound")
	}
	afterDomain := after.DomainHash
	if afterDomain == nil {
		afterDomain = []byte{}
	}
	// an hour's margin, so the database's own clock never refuses the batch
	cutoff := now.UTC().Add(-StClientKeyHistoryV1PurgeFloor - time.Hour)
	next = after
	resultErr = stClientKeyRaised(server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			report, next = StClientKeyV1PurgeReport{}, after
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL statement_timeout = 30000`))
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.client_key_history_v1_purge = 'on'`))
			rows, err := tx.Query(ctx, `
				SELECT client_id, domain_hash, v2_generation IS NOT NULL AND v2_generation > 1 AND v2_time < $3
				FROM st_client_key_head
				WHERE (client_id, domain_hash) > ($1, $2)
				ORDER BY client_id, domain_hash
				LIMIT $4
			`, after.ClientId, afterDomain, cutoff, scan)
			var dueClients []server.Id
			var dueDomains [][]byte
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientID server.Id
					var domainHash []byte
					var due bool
					server.Raise(rows.Scan(&clientID, &domainHash, &due))
					report.ExaminedHeadCount++
					next = StClientKeyV1PurgeCursor{ClientId: clientID, DomainHash: domainHash}
					if due {
						dueClients = append(dueClients, clientID)
						dueDomains = append(dueDomains, domainHash)
					}
				}
			})
			report.Done = report.ExaminedHeadCount < scan
			report.DueHeadCount = len(dueClients)
			if len(dueClients) == 0 {
				return
			}
			tag, err := tx.Exec(ctx, `
				DELETE FROM st_client_key_history r
				USING st_client_key_head h, unnest($1::uuid[], $2::bytea[]) due(client_id, domain_hash)
				WHERE h.client_id = due.client_id AND h.domain_hash = due.domain_hash
					AND r.client_id = h.client_id AND r.domain_hash = h.domain_hash
					AND h.v2_generation IS NOT NULL AND r.generation < h.v2_generation
					AND h.v2_time < $3
			`, idStrings(dueClients), dueDomains, cutoff)
			server.Raise(err)
			report.PurgedRowCount = tag.RowsAffected()
		}, server.TxReadCommitted)
	}))
	if resultErr != nil {
		return StClientKeyV1PurgeReport{}, after, resultErr
	}
	if 0 < report.PurgedRowCount {
		stClientKeyHistoryV1PurgedRowsCounter.WithLabelValues().Add(float64(report.PurgedRowCount))
	}
	return report, next, nil
}

// The histories of the operator's domain that are still v1: current,
// unretired heads with no v2 step, counted up to limit. The runbook's
// re-issue check before the purge (zero once the re-issue has passed).
func CountStClientKeyV1Heads(ctx context.Context, domainHash [32]byte, limit int) (count int64, resultErr error) {
	if ctx == nil || limit < 1 {
		return 0, errors.New("client-key v1 head count needs a context and a positive bound")
	}
	resultErr = stClientKeyRaised(server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			err := conn.QueryRow(ctx, `
				SELECT COUNT(*) FROM (
					SELECT 1 FROM st_client_key_head h
					JOIN network_client n ON n.client_id = h.client_id AND n.network_id = h.network_id AND n.active
					WHERE h.domain_hash = $1 AND h.is_current AND NOT h.retired AND h.v2_generation IS NULL
					LIMIT $2
				) heads
			`, domainHash[:], limit).Scan(&count)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
		}, server.OptReadOnly())
	}))
	if resultErr != nil {
		return 0, fmt.Errorf("client-key v1 head count: %w", resultErr)
	}
	return count, nil
}

// A value server.HandleError recovered, as an error.
func stClientKeyRaised(raised any) error {
	if raised == nil {
		return nil
	}
	if err, ok := raised.(error); ok {
		return err
	}
	return fmt.Errorf("%v", raised)
}
