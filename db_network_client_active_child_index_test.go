package server

import (
	"context"
	"strings"
	"testing"
	"time"
)

const activeChildNetworkClientIndexTestDefinition = "CREATE INDEX network_client_active_child_source_client_id ON public.network_client USING btree (source_client_id, client_id) WHERE (active AND (source_client_id IS NOT NULL))"

// Pure: the index is appended once, builds online with a recovery drop, and is
// enrolled in completion recovery under its own version, with the definition
// PostgreSQL renders and the monitor pins.
func TestActiveChildNetworkClientIndexMigrationIsEnrolled(t *testing.T) {
	version := ActiveChildNetworkClientIndexMigrationVersion()
	if version <= migrationVersionOf(providerUsageArchiveZeroByteSkipSql) || MigrationCount() < version {
		t.Fatalf("active child index version %d, count %d", version, MigrationCount())
	}
	migration, ok := migrations[version-1].(*OnlineSqlMigration)
	if !ok || migration.recoverySql != activeChildNetworkClientIndexRecoverySql || migration.auditSql != activeChildNetworkClientIndexAuditSql || len(migration.productionSqlSteps()) != 2 {
		t.Fatal("the active child index is not a restartable online migration")
	}
	if !strings.Contains(migration.sql, "CREATE INDEX CONCURRENTLY") {
		t.Fatal("the active child index does not build online")
	}
	completion := migration.completion
	if completion == nil || completion.version != int32(version) || completion.table != "network_client" ||
		completion.index != "network_client_active_child_source_client_id" ||
		completion.definition != activeChildNetworkClientIndexTestDefinition ||
		completion.predicate != "(active AND (source_client_id IS NOT NULL))" {
		t.Fatalf("active child index completion = %+v", completion)
	}
}

// DB-backed: replays the online index over a same-name leftover without its
// predicate, again over its built index, and through the schema audit's
// transactional path. Each leaves the exact usable index the monitor pins, and
// the replay keeps the completed build, as it keeps one built out of band,
// instead of rebuilding it.
func TestActiveChildNetworkClientIndexMigrationReplay(t *testing.T) {
	migration := migrations[ActiveChildNetworkClientIndexMigrationVersion()-1].(*OnlineSqlMigration)
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		assertIndex := func(conn PgConn) uint32 {
			t.Helper()
			var oid uint32
			var definition string
			var valid, ready, live bool
			Raise(conn.QueryRow(ctx, `SELECT indexrelid, pg_get_indexdef(indexrelid), indisvalid, indisready, indislive
				FROM pg_index WHERE indexrelid = to_regclass('public.network_client_active_child_source_client_id')
				AND indrelid = 'public.network_client'::regclass`).Scan(&oid, &definition, &valid, &ready, &live))
			if definition != activeChildNetworkClientIndexTestDefinition || !valid || !ready || !live {
				t.Fatalf("active child index=%q valid=%t ready=%t live=%t", definition, valid, ready, live)
			}
			return oid
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			RaisePgResult(conn.Exec(ctx, `CREATE TABLE network_client (
				client_id uuid PRIMARY KEY, source_client_id uuid NULL, active boolean NOT NULL DEFAULT true);
				CREATE INDEX network_client_active_child_source_client_id ON network_client (source_client_id)`))
			var residue uint32
			Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.network_client_active_child_source_client_id')::oid`).Scan(&residue))
			Raise(executeOnlineSqlMigrationOnConn(ctx, conn, migration))
			built := assertIndex(conn)
			if built == residue {
				t.Fatal("a same-name leftover without the predicate was taken for the index")
			}
			Raise(executeOnlineSqlMigrationOnConn(ctx, conn, migration))
			if replayed := assertIndex(conn); replayed != built {
				t.Fatalf("the completed index was rebuilt on replay: oid %d became %d", built, replayed)
			}
		}, OptReadWrite(), OptNoRetry())
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, migration.auditSql))
		})
		MaintenanceDb(ctx, func(conn PgConn) { assertIndex(conn) }, OptReadOnly(), OptNoRetry())
	})
}
