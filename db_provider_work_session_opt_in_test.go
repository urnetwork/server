// The journal trigger's opt-in, without a database and against PostgreSQL with
// the migrated schema (db_provider_work_session_opt_in.go).
package server

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The opt-in body is the v776 trigger body with only the opt-in clause added
// before everything else; its migration is the last that publishes the
// function, bounds its lock wait and changes no table.
func TestProviderWorkSessionMutationOptInMigration(t *testing.T) {
	version := ProviderWorkSessionMutationOptInMigrationVersion()
	if version == 0 || version <= ProviderWorkSessionHeadRetentionGuardMigrationVersion() {
		t.Fatalf("opt-in version %d, head retention guard version %d", version, ProviderWorkSessionHeadRetentionGuardMigrationVersion())
	}
	for index, migration := range migrations[version:] {
		if sql, ok := migration.(*SqlMigration); ok && strings.Contains(sql.sql, "FUNCTION provider_work_session_mutation") {
			t.Fatalf("migration %d republishes the trigger after the opt-in", version+index+1)
		}
	}
	if !strings.HasPrefix(strings.TrimSpace(providerWorkSessionMutationOptInSql), "SET LOCAL lock_timeout = '5s';") {
		t.Error("the opt-in does not bound its lock wait")
	}
	for _, statement := range []string{"ALTER TABLE", "LOCK TABLE", "CREATE INDEX", "DROP ", "CREATE TRIGGER", "DELETE FROM", "INSERT INTO"} {
		if strings.Contains(providerWorkSessionMutationOptInSql, statement) {
			t.Fatalf("the migration runs %s", statement)
		}
	}
	if count := strings.Count(providerWorkSessionMutationOptInSql, "$session_mutation$"); count != 2 {
		t.Fatalf("the delimiter occurs %d times", count)
	}
	const begin = "\nBEGIN\n"
	original := ProviderWorkSessionMutationBodySql()
	if !strings.HasPrefix(original, begin) || strings.Replace(original, begin, begin+providerWorkSessionMutationOptInClauseSql, 1) != ProviderWorkSessionMutationOptInBodySql() {
		t.Fatalf("the opt-in body differs from the v776 body beyond its clause:\n%s", ProviderWorkSessionMutationOptInBodySql())
	}
}

// Through the real trigger, a public provider's connection opens, changes and
// closes without the opt-in and the journal stays empty. One session that
// opted in for a transaction journals that transaction only.
func TestProviderWorkSessionTriggerAppendsOnlyWithTheOptIn(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId, networkId := testProviderWorkSessionClient(t, ctx)
		// opens a connection, changes what the journal records of it, and
		// deletes it
		writeConnection := func(exec func(sql string, args ...any)) {
			connectionId := NewId()
			exec(testProviderWorkSessionConnectSql, clientId, connectionId, NowUtc(), make([]byte, 32), NewId())
			exec(`UPDATE network_client_connection SET extender_id = $2 WHERE connection_id = $1`, connectionId, NewId())
			exec(`DELETE FROM network_client_connection WHERE connection_id = $1`, connectionId)
		}
		// one pooled connection: the opt-in must end with its transaction
		Db(ctx, func(conn PgConn) {
			exec := func(sql string, args ...any) {
				RaisePgResult(conn.Exec(ctx, sql, args...))
			}
			writeConnection(exec)
			if events := testProviderWorkSessionEvents(t, ctx, clientId); len(events) != 0 {
				t.Fatalf("a writer without the opt-in appended %+v", events)
			}

			tx, err := conn.Begin(ctx)
			Raise(err)
			defer rollbackTx(ctx, tx)
			RaisePgResult(tx.Exec(ctx, testProviderWorkSessionJournalSql))
			writeConnection(func(sql string, args ...any) {
				RaisePgResult(tx.Exec(ctx, sql, args...))
			})
			Raise(tx.Commit(ctx))
			writeConnection(exec)
		})
		testProviderWorkSessionRequireEvents(t, testProviderWorkSessionEvents(t, ctx, clientId), networkId,
			[]string{"admit", "retire", "admit", "retire"}, []bool{true, true, true, true})
		if sequence := testProviderWorkSessionHeadSequence(t, ctx, clientId); sequence != 4 {
			t.Fatalf("head %d after one journaled transaction", sequence)
		}
	})
}

// The upgrade of a database that holds a journal, from the head before the
// migrations that ship with the opt-in. While other sessions hold the
// connections and the journal, the migration neither waits nor changes a row.
// The writers never opt in: the same one journals before it and not after, also
// when it closes a connection whose admit the journal holds.
func TestProviderWorkSessionOptInMigrationKeepsTheJournal(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		ApplyDbMigrationsUpTo(ctx, LocationMergeSchemaMigrationVersion()-1)
		clientId, networkId := testProviderWorkSessionClient(t, ctx)
		openConnection := func() (connectionId Id) {
			connectionId = NewId()
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, testProviderWorkSessionConnectSql, clientId, connectionId, NowUtc(), make([]byte, 32), NewId()))
			}, TxReadCommitted)
			return
		}
		deleteConnection := func(connectionId Id) {
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `DELETE FROM network_client_connection WHERE connection_id = $1`, connectionId))
			}, TxReadCommitted)
		}
		// the rows of the connections and the journal, and the files that hold
		// them, which a rewrite replaces
		rows := func() (state string) {
			MaintenanceDb(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, `
					SELECT concat_ws(' ',
						(SELECT md5(string_agg(c::text, ',' ORDER BY connection_id)) FROM network_client_connection AS c),
						(SELECT md5(string_agg(h::text, ',' ORDER BY client_id)) FROM provider_work_session_head AS h),
						(SELECT md5(string_agg(e::text, ',' ORDER BY client_id, sequence)) FROM provider_work_session_event AS e),
						pg_relation_filenode('network_client_connection'),
						pg_relation_filenode('provider_work_session_head'),
						pg_relation_filenode('provider_work_session_event')
					)
				`).Scan(&state))
			})
			return
		}
		requireEvents := func(kinds ...string) {
			t.Helper()
			networks := make([]bool, len(kinds))
			for i := range networks {
				networks[i] = true
			}
			testProviderWorkSessionRequireEvents(t, testProviderWorkSessionEvents(t, ctx, clientId), networkId, kinds, networks)
		}

		deleteConnection(openConnection())
		open := openConnection()
		requireEvents("admit", "retire", "admit")
		before := rows()

		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `LOCK TABLE network_client_connection, provider_work_session_head, provider_work_session_event IN ACCESS EXCLUSIVE MODE`))
			ApplyDbMigrationsUpTo(ctx, ProviderWorkSessionMutationOptInMigrationVersion())
		}, OptNoRetry())
		if got := rows(); got != before {
			t.Fatalf("the migration changed the connections or the journal from %s to %s", before, got)
		}
		// a second run changes nothing
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, providerWorkSessionMutationOptInSql))
		})

		deleteConnection(open)
		deleteConnection(openConnection())
		requireEvents("admit", "retire", "admit")
		// a writer that opts in continues the client's sequence
		testProviderWorkSessionConnect(t, ctx, clientId)
		requireEvents("admit", "retire", "admit", "admit")
		if sequence := testProviderWorkSessionHeadSequence(t, ctx, clientId); sequence != 4 {
			t.Fatalf("head %d after the upgrade, want 4", sequence)
		}
	})
}
