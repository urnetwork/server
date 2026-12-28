// What the sign-in tokens were used for (sign_in_token_use_schema.go), read back
// from the migration list.
package server

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The table is created only when absent, under a five-second lock bound set
// first, and nothing existing is altered, rewritten, sampled or deleted, so it
// can run while the previous release serves.
func TestSignInTokenUseMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := signInTokenUseSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS sign_in_token_use (`,
		`PRIMARY KEY (token_hash)`,
		`CREATE INDEX IF NOT EXISTS sign_in_token_use_expire_time ON sign_in_token_use (expire_time)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the sign-in token migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("the sign-in token migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY|REFERENCES)\b`).MatchString(sql) {
		t.Error("the sign-in token migration touches more than its own new table")
	}
}

// The migration applies while another transaction holds the tables that every
// sign-in reads, adds an empty table, and a second migrate, or the statement a
// second time, keeps the uses that are recorded by then.
func TestSignInTokenUseMigrationWaitsForNoSignIn(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		version := SignInTokenUseSchemaMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)
		useCount := func() (count int) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM sign_in_token_use`).Scan(&count))
			})
			return
		}

		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `LOCK TABLE network_user, network_user_auth_sso, network, network_user_auth_password IN ACCESS EXCLUSIVE MODE`))
			ApplyDbMigrationsUpTo(ctx, version)
		}, OptNoRetry())
		if got := useCount(); got != 0 {
			t.Errorf("the new table has %d rows, want none", got)
		}

		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `INSERT INTO sign_in_token_use (token_hash, expire_time) VALUES ('\x01', now() AT TIME ZONE 'utc')`))
		})
		ApplyDbMigrationsUpTo(ctx, version)
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, signInTokenUseSchemaSql))
		})
		if got := DbVersion(ctx); got != version {
			t.Errorf("the database is at %d after a second migrate, want %d", got, version)
		}
		if got := useCount(); got != 1 {
			t.Errorf("%d recorded uses after a second migrate, want 1", got)
		}
	})
}
