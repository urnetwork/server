package model

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// DB-backed: the retention deletes the records past their expiry, oldest
// first and a batch to a transaction, keeps every live record (an answer and
// a claim), counts its deletes under the table and publishes the rows it left
// due. A run whose budget ends with rows left says so and publishes them as
// due; the next run catches up and publishes none.
func TestRemoveExpiredHttpIdempotencyRecords(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// a timestamp column keeps microseconds
		now := server.NowUtc().Truncate(time.Microsecond)
		insert := func(name string, expireTime time.Time) {
			recordKey := sha256.Sum256([]byte("synthetic http idempotency record " + name))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO http_idempotency_record (record_key, value, create_time, expire_time)
						VALUES ($1, $2, $3, $4)
					`,
					recordKey[:],
					[]byte("synthetic"),
					expireTime.Add(-time.Minute),
					expireTime,
				))
			})
		}
		// five expired, the oldest first to go; an answer and a claim live
		for i := range 5 {
			insert(fmt.Sprintf("expired-%d", i), now.Add(-time.Duration(5-i)*time.Minute))
		}
		insert("live-answer", now.Add(24*time.Hour))
		insert("live-claim", now.Add(time.Minute))
		remaining := func() (expiredCount int, oldestExpired time.Time, liveCount int) {
			server.Db(ctx, func(conn server.PgConn) {
				var oldest *time.Time
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							count(*) FILTER (WHERE expire_time < $1),
							min(expire_time) FILTER (WHERE expire_time < $1),
							count(*) FILTER (WHERE $1 <= expire_time)
						FROM http_idempotency_record
					`,
					now,
				).Scan(&expiredCount, &oldest, &liveCount))
				if oldest != nil {
					oldestExpired = *oldest
				}
			})
			return
		}
		deleted := func() float64 {
			return testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableHttpIdempotencyRecord))
		}
		due := func() float64 {
			return testutil.ToFloat64(retentionDueRowsGauge.WithLabelValues(RetentionTableHttpIdempotencyRecord))
		}
		deletedBefore := deleted()

		settings := DefaultHttpIdempotencyRecordRetentionSettings()
		settings.BatchSize = 2
		// the first full batch spends the run's budget
		settings.RunBudget = 0
		removedCount, more, err := RemoveExpiredHttpIdempotencyRecords(ctx, now, settings)
		if err != nil || removedCount != 2 || !more {
			t.Fatalf("the budgeted run = (%d, %t, %v), want two rows removed and more left", removedCount, more, err)
		}
		expiredCount, oldestExpired, liveCount := remaining()
		if expiredCount != 3 || liveCount != 2 {
			t.Fatalf("the budgeted run left %d expired and %d live records, want 3 and 2", expiredCount, liveCount)
		}
		if want := now.Add(-3 * time.Minute); !oldestExpired.Equal(want) {
			t.Fatalf("the oldest expired record left expires at %s, want %s: the run did not take the oldest first", oldestExpired, want)
		}
		if value := due(); value != 3 {
			t.Fatalf("the budgeted run published %v due rows, want 3", value)
		}

		settings.RunBudget = time.Minute
		removedCount, more, err = RemoveExpiredHttpIdempotencyRecords(ctx, now, settings)
		if err != nil || removedCount != 3 || more {
			t.Fatalf("the next run = (%d, %t, %v), want three rows removed and none left", removedCount, more, err)
		}
		expiredCount, _, liveCount = remaining()
		if expiredCount != 0 || liveCount != 2 {
			t.Fatalf("the next run left %d expired and %d live records, want 0 and 2", expiredCount, liveCount)
		}
		if value := due(); value != 0 {
			t.Fatalf("the caught-up run published %v due rows, want 0", value)
		}
		if value := deleted() - deletedBefore; value != 5 {
			t.Fatalf("the runs counted %v deleted rows, want 5", value)
		}
	})
}
