package server

// The migration that adds what a client's row keeps of its connections
// (network_client_connect_facts_schema.go), read back from the migration list,
// and applied while a writer of the release before it keeps connecting and
// disconnecting clients as that release does.

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The migration is a plain SQL migration in the list, and its version is its
// position.
func TestNetworkClientConnectFactsMigrationIsAppended(t *testing.T) {
	version := NetworkClientConnectFactsSchemaVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != networkClientConnectFactsSchemaMigration {
		t.Fatalf("connect facts migration version %d is not its position", version)
	}
}

// The columns are added only when absent, nullable with no default (no
// rewrite, and every row already stored reads NULL), under a two-second lock
// bound set first; nothing else is altered, and nothing is updated, deleted,
// dropped or indexed.
func TestNetworkClientConnectFactsMigrationIsBoundedAndAdditive(t *testing.T) {
	sql := networkClientConnectFactsSchemaMigration.sql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '2s';`,
		`ALTER TABLE network_client`,
		`ADD COLUMN IF NOT EXISTS price_tier varchar(32) NULL`,
		`ADD COLUMN IF NOT EXISTS has_connected bool NULL`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the migration does not contain %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("the lock bound is set after the alter")
	}
	if strings.Count(strings.ToUpper(sql), "ALTER TABLE") != 1 || strings.Count(sql, "ADD COLUMN") != 2 {
		t.Error("the migration alters more than the two columns of network_client")
	}
	if regexp.MustCompile(`(?i)\b(DEFAULT|NOT NULL|UPDATE|INSERT|DELETE|TRUNCATE|DROP|RENAME|INDEX|CONSTRAINT|ANALYZE|VACUUM)\b`).MatchString(sql) {
		t.Error("the migration does more than add nullable columns")
	}
}

// A connect service of the release before keeps writing while the migration
// applies, with that release's statements: a client, its connection with the
// address facts and the port, and its disconnect, which marks the row closed.
// None fails, the migration applies, the writer's rows read NULL in the new
// columns, and a connect of this release writes beside them.
func TestNetworkClientConnectFactsMigrationAppliesBesideAnOldWriter(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		version := NetworkClientConnectFactsSchemaVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)

		var stop atomic.Bool
		var writes atomic.Int64
		var writeErr atomic.Value
		var wrote sync.WaitGroup
		oldWrite := func() error {
			clientId := NewId()
			connectionId := NewId()
			var err error
			HandleError(func() {
				Tx(ctx, func(tx PgTx) {
					RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id) VALUES ($1, $2)`, clientId, NewId()))
					RaisePgResult(tx.Exec(
						ctx,
						`
							INSERT INTO network_client_connection (
								client_id,
								connection_id,
								connect_time,
								connection_host,
								connection_service,
								connection_block,
								client_address_hash,
								client_address_port,
								handler_id,
								expected_latency_ms,
								ip_version,
								ip_family_intent,
								extender_id
							)
							VALUES ($1, $2, $3, 'host', 'connect', 'test', $4, 40000, $5, 12, 4, 0, NULL)
						`,
						clientId,
						connectionId,
						NowUtc(),
						make([]byte, 32),
						NewId(),
					))
				}, TxReadCommitted)
				Tx(ctx, func(tx PgTx) {
					RaisePgResult(tx.Exec(
						ctx,
						`UPDATE network_client_connection SET connected = false, disconnect_time = $2 WHERE connection_id = $1`,
						connectionId,
						NowUtc(),
					))
				}, TxReadCommitted)
			}, func(r error) {
				err = r
			})
			return err
		}
		wrote.Add(1)
		go func() {
			defer wrote.Done()
			for !stop.Load() {
				if err := oldWrite(); err != nil {
					writeErr.CompareAndSwap(nil, err)
					return
				}
				writes.Add(1)
			}
		}()
		for writes.Load() < 5 {
			time.Sleep(10 * time.Millisecond)
		}
		migrateCtx, migrateCancel := context.WithTimeout(ctx, 2*time.Minute)
		defer migrateCancel()
		ApplyDbMigrationsUpTo(migrateCtx, version)
		writesAtMigration := writes.Load()
		for writes.Load() < writesAtMigration+5 {
			if err := writeErr.Load(); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop.Store(true)
		wrote.Wait()
		if err := writeErr.Load(); err != nil {
			t.Fatalf("the old writer failed beside the migration: %v", err)
		}
		if got := DbVersion(ctx); got != version {
			t.Fatalf("the version after the migration is %d, want %d", got, version)
		}

		// the old writer's rows read NULL in the new columns
		var known int
		Db(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_client WHERE price_tier IS NOT NULL OR has_connected IS NOT NULL`).Scan(&known))
		})
		if known != 0 {
			t.Fatalf("%d rows of the old writer read a value in the new columns", known)
		}

		// a connect of this release writes beside them
		clientId := NewId()
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id) VALUES ($1, $2)`, clientId, NewId()))
			RaisePgResult(tx.Exec(
				ctx,
				`
					WITH connection AS (
						INSERT INTO network_client_connection (
							client_id, connection_id, connect_time, connection_host, connection_service, connection_block, handler_id
						)
						VALUES ($1, $2, $3, 'host', 'connect', 'test', $4)
						RETURNING client_id
					)
					UPDATE network_client
					SET has_connected = true, price_tier = $5::varchar(32)
					FROM connection
					WHERE network_client.client_id = connection.client_id
				`,
				clientId,
				NewId(),
				NowUtc(),
				NewId(),
				"regional",
			))
		})
		var priceTier string
		var hasConnected bool
		Db(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `SELECT price_tier, has_connected FROM network_client WHERE client_id = $1`, clientId).Scan(&priceTier, &hasConnected))
		})
		if priceTier != "regional" || !hasConnected {
			t.Fatalf("the new connect wrote %q and %t", priceTier, hasConnected)
		}
	})
}
