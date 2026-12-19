package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The durable idempotency records (server http_idempotency_schema.go,
// router/idempotency_store.go) live until their expire_time: an answer's day
// (a refusal's ten minutes), and a claim's row as long as an answer's would.
// Past it a row answers no request: the store reads it as absent, and the
// key's next claim takes it over. The retention deletes them through the
// expiry index, oldest first, one batch to a maintenance transaction, and
// skips a row a claim or a record write holds (newIndexedRetention); such a
// row has just been renewed, or is deleted by the next run. Deletes are urnetwork_retention_deleted_rows_total{table=
// "http_idempotency_record"}, and the rows a run leaves due are
// urnetwork_retention_due_rows: together the warp RetentionStalled alert.
var httpIdempotencyRecordRetention = newIndexedRetention(RetentionTableHttpIdempotencyRecord, "record_key", "expire_time")

// Tunables of the retention and of its taskworker chain
// (taskworker/work/http_idempotency_retention_work.go).
type HttpIdempotencyRecordRetentionSettings struct {
	// Rows one maintenance transaction deletes. A record is a few hundred
	// bytes to a few KiB, so a batch is a few MiB of deletes.
	BatchSize int
	// How long one run deletes before it leaves the rest of a backlog to its
	// next run, MoreInterval later.
	RunBudget time.Duration
	// The most due rows a run counts after its deletes, as the table's due
	// rows.
	DueProbeLimit int
	// The chain's schedule: a run that caught up starts again after
	// RunInterval, one that left due rows after MoreInterval. The chain starts
	// StartDelay after a taskworker starts, and one run holds its claim at most
	// TaskMaxTime.
	RunInterval  time.Duration
	MoreInterval time.Duration
	StartDelay   time.Duration
	TaskMaxTime  time.Duration
}

// A new instance on every call.
func DefaultHttpIdempotencyRecordRetentionSettings() *HttpIdempotencyRecordRetentionSettings {
	return &HttpIdempotencyRecordRetentionSettings{
		BatchSize:     5000,
		RunBudget:     30 * time.Second,
		DueProbeLimit: 10000,
		// records come due a day after the money requests that wrote them,
		// a few per request: hourly keeps at most an hour of expired rows, and
		// gives the 6 hour stall alert six runs
		RunInterval:  time.Hour,
		MoreInterval: time.Minute,
		StartDelay:   10 * time.Minute,
		TaskMaxTime:  5 * time.Minute,
	}
}

// Deletes the records whose expire_time is before now, then counts the
// records still due (at most DueProbeLimit) as the table's due rows. The count
// runs whether or not the deletes failed, so a retention that fails every run
// still raises the stall alert; returnErr is the deletes' failure, after
// which every batch before the failed one has committed. more is true when the
// run's budget, or its context, ended the deletes with rows left.
func RemoveExpiredHttpIdempotencyRecords(
	ctx context.Context,
	now time.Time,
	settings *HttpIdempotencyRecordRetentionSettings,
) (removedCount int64, more bool, returnErr error) {
	server.HandleError(func() {
		removedCount, more = httpIdempotencyRecordRetention.RemoveBefore(
			ctx,
			now,
			settings.BatchSize,
			time.Now().Add(settings.RunBudget),
		)
	}, func(err error) {
		returnErr = err
	})
	server.HandleError(func() {
		var dueCount int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT count(*) FROM (
						SELECT 1 FROM http_idempotency_record WHERE expire_time < $1 LIMIT $2
					) due
				`,
				now.UTC(),
				settings.DueProbeLimit,
			).Scan(&dueCount))
		})
		recordRetentionDueRows(RetentionTableHttpIdempotencyRecord, dueCount, time.Now())
	})
	return
}
