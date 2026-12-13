// The stores of idempotency records (idempotency.go): Redis for most routes,
// Postgres for money. Both keep one value per record key, written by a claim
// and replaced or removed only by the request whose claim it still holds
// (compare-and-set on the claim value), and both treat a record whose time
// has passed as absent. A Redis claim's time is its ClaimTimeout; a Postgres
// claim's is the key's whole record lifetime, so a claim whose holder ended
// stays, and its repeats are answered outcome unknown rather than run again.
package router

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// The Redis store. A request whose claim fails runs without a record
// (runsUnrecorded): availability over deduplication.
type redisIdempotencyStore struct{}

// Keeps records in Redis, one key each, with their time as the key's TTL.
func RedisIdempotencyStore() IdempotencyStore {
	return &redisIdempotencyStore{}
}

func (self *redisIdempotencyStore) name() string {
	return "redis"
}

func (self *redisIdempotencyStore) runsUnrecorded() bool {
	return true
}

// One key per record, in its own hash tag.
func redisIdempotencyKey(recordKey [32]byte) string {
	return "http_idempotency:{" + hex.EncodeToString(recordKey[:]) + "}"
}

// Replaces this request's claim with its answer, or writes the answer where
// nothing holds the key: a claim that ended while its handler ran, or one
// whose reply was lost and that never landed. A value another copy wrote
// stays.
var redisIdempotencyRecordScript = server.NewRedisScript("http_idempotency_record", `
local value = redis.call('GET', KEYS[1])
if value == ARGV[1] or value == false then
	redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
	return 1
end
return 0
`)

// Gives this request's claim back.
var redisIdempotencyReleaseScript = server.NewRedisScript("http_idempotency_release", `
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// SET NX GET: claims an absent key for ClaimTimeout, or reads what holds it.
func (self *redisIdempotencyStore) claim(ctx context.Context, recordKey [32]byte, claimValue []byte, settings *IdempotencySettings) (previous []byte, claimed bool, err error) {
	err = server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		value, err := r.SetArgs(ctx, redisIdempotencyKey(recordKey), claimValue, redis.SetArgs{
			Mode: "NX",
			TTL:  settings.ClaimTimeout,
			Get:  true,
		}).Bytes()
		if errors.Is(err, redis.Nil) {
			claimed = true
			return nil
		}
		previous = value
		return err
	}, server.OptRedisKeepLateReplies())
	return
}

func (self *redisIdempotencyStore) record(ctx context.Context, recordKey [32]byte, claimValue []byte, value []byte, lifetime time.Duration) (bool, error) {
	var replaced int64
	err := server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		var err error
		replaced, err = redisIdempotencyRecordScript.Run(ctx, r, []string{redisIdempotencyKey(recordKey)}, claimValue, value, max(1, lifetime.Milliseconds())).Int64()
		return err
	}, server.OptRedisKeepLateReplies())
	return replaced == 1, err
}

func (self *redisIdempotencyStore) release(ctx context.Context, recordKey [32]byte, claimValue []byte) error {
	return server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		return redisIdempotencyReleaseScript.Run(ctx, r, []string{redisIdempotencyKey(recordKey)}, claimValue).Err()
	}, server.OptRedisKeepLateReplies())
}

func (self *redisIdempotencyStore) read(ctx context.Context, recordKey [32]byte) (value []byte, err error) {
	err = server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		var err error
		value, err = r.Get(ctx, redisIdempotencyKey(recordKey)).Bytes()
		if errors.Is(err, redis.Nil) {
			value = nil
			return nil
		}
		return err
	}, server.OptRedisKeepLateReplies())
	return
}

// The Postgres store (http_idempotency_schema.go). A request whose claim
// fails is refused with 503 (runsUnrecorded is false): a money route needs
// Postgres to run at all, and a record that Redis could lose in a failover
// must not let a payment run twice. A claim's row lives as long as the key's
// answer would (claimLifetime), so a claim whose holder ended is never taken
// for a free key; the gate reads the claim's own end to tell a holder that
// runs from one that ended. Expired rows are removed by the taskworker's
// retention (model.RemoveExpiredHttpIdempotencyRecords).
type pgIdempotencyStore struct{}

// Keeps records in the http_idempotency_record table.
func PgIdempotencyStore() IdempotencyStore {
	return &pgIdempotencyStore{}
}

func (self *pgIdempotencyStore) name() string {
	return "pg"
}

func (self *pgIdempotencyStore) runsUnrecorded() bool {
	return false
}

// Runs one bounded statement group on its own connection, without the
// default reruns, and returns a raise as an error. Never called with a
// connection or transaction held.
func pgIdempotencyDb(ctx context.Context, callback func(server.PgConn)) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	server.HandleError(func() {
		server.Db(ctx, callback, server.OptNoRetry())
	}, func(err error) {
		returnErr = err
	})
	if returnErr == nil && ctx.Err() != nil {
		returnErr = ctx.Err()
	}
	return
}

// Inserts the claim, or takes over a record whose time has ended; then, when
// a record whose time has not ended holds the key, reads it. A record that
// ends between the two statements is claimed again, up to ClaimAttemptCount
// tries in all.
func (self *pgIdempotencyStore) claim(ctx context.Context, recordKey [32]byte, claimValue []byte, settings *IdempotencySettings) (previous []byte, claimed bool, err error) {
	for range max(1, settings.ClaimAttemptCount) {
		err = pgIdempotencyDb(ctx, func(conn server.PgConn) {
			now := server.NowUtc()
			tag := server.RaisePgResult(conn.Exec(
				ctx,
				`
					INSERT INTO http_idempotency_record (record_key, value, create_time, expire_time)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT (record_key) DO UPDATE
					SET
						value = EXCLUDED.value,
						create_time = EXCLUDED.create_time,
						expire_time = EXCLUDED.expire_time
					WHERE http_idempotency_record.expire_time <= EXCLUDED.create_time
				`,
				recordKey[:],
				claimValue,
				now,
				now.Add(settings.claimLifetime()),
			))
			if tag.RowsAffected() == 1 {
				claimed = true
				return
			}
			previous = nil
			rows, err := conn.Query(
				ctx,
				`SELECT value FROM http_idempotency_record WHERE record_key = $1 AND $2 < expire_time`,
				recordKey[:],
				now,
			)
			server.Raise(err)
			defer rows.Close()
			for rows.Next() {
				server.Raise(rows.Scan(&previous))
			}
			server.Raise(rows.Err())
		})
		if err != nil || claimed || previous != nil {
			return
		}
	}
	return nil, false, errors.New("http idempotency record did not settle")
}

func (self *pgIdempotencyStore) record(ctx context.Context, recordKey [32]byte, claimValue []byte, value []byte, lifetime time.Duration) (replaced bool, err error) {
	err = pgIdempotencyDb(ctx, func(conn server.PgConn) {
		tag := server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE http_idempotency_record
				SET value = $3, expire_time = $4
				WHERE record_key = $1 AND value = $2
			`,
			recordKey[:],
			claimValue,
			value,
			server.NowUtc().Add(lifetime),
		))
		replaced = tag.RowsAffected() == 1
	})
	return
}

func (self *pgIdempotencyStore) release(ctx context.Context, recordKey [32]byte, claimValue []byte) error {
	return pgIdempotencyDb(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`DELETE FROM http_idempotency_record WHERE record_key = $1 AND value = $2`,
			recordKey[:],
			claimValue,
		))
	})
}

func (self *pgIdempotencyStore) read(ctx context.Context, recordKey [32]byte) (value []byte, err error) {
	err = pgIdempotencyDb(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(
			ctx,
			`SELECT value FROM http_idempotency_record WHERE record_key = $1 AND $2 < expire_time`,
			recordKey[:],
			server.NowUtc(),
		)
		server.Raise(err)
		defer rows.Close()
		for rows.Next() {
			server.Raise(rows.Scan(&value))
		}
		server.Raise(rows.Err())
	})
	return
}

// The value of the record whatever its time, nil when there is none, read
// under a row lock (IdempotencyAnswerCommitted): a transaction that holds the
// row (pgIdempotencyRecordInTx) is waited for until it ends, so the value is
// what that transaction left, committed or rolled back. The lock ends with the
// statement.
func pgIdempotencyReadSettled(ctx context.Context, recordKey [32]byte) (value []byte, err error) {
	err = pgIdempotencyDb(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(
			ctx,
			`SELECT value FROM http_idempotency_record WHERE record_key = $1 FOR SHARE`,
			recordKey[:],
		)
		server.Raise(err)
		defer rows.Close()
		for rows.Next() {
			server.Raise(rows.Scan(&value))
		}
		server.Raise(rows.Err())
	})
	return
}

// Replaces the claim claimValue with value in tx, the handler's transaction
// (IdempotencyRecordInTx), and holds the row until tx ends. False when the
// claim no longer holds the key. A failed statement raises, which ends tx.
func pgIdempotencyRecordInTx(ctx context.Context, tx server.PgTx, recordKey [32]byte, claimValue []byte, value []byte, lifetime time.Duration) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE http_idempotency_record
			SET value = $3, expire_time = $4
			WHERE record_key = $1 AND value = $2
		`,
		recordKey[:],
		claimValue,
		value,
		server.NowUtc().Add(lifetime),
	))
	return tag.RowsAffected() == 1
}
