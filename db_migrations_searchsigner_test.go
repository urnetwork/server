package server

// MG-S1, the search signer's own list (CSRV-M13-01; DESIGN-COMPUTE §14.4; compute-plan-searchsigner-migrations,
// QD-1375): server's migrations slice never holds it, and its own runner applies it to a database of its own, with an
// audit table of its own, never beside the platform's tables. The database tests run on the private stack's
// PostgreSQL through .stack/server-test.sh with -tags sidecar_pending, where this binary links MG-S1, each on a
// database of the test's own that holds no server migration, as the signer's own database holds none; a release
// build links no MG-S1, and they skip there, not read.

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/searchsigner"
)

// The six tables of §14.4's MG-S1 row.
var searchSignerTestTables = []string{"search_signer_nonce", "search_signer_day", "search_signer_cursor", "search_signer_facilitator", "search_signer_screen", "search_signer_operator_stop"}

// server's slice holds no statement that creates or names the signer's tables or its runner's audit, and no MG-S1
// marker, in this build whichever groups it links; MG-S1's own list, where this binary links it, is SRCH's six tables
// as searchsigner gives them, then its marker, and nothing else.
func TestServerMigrationsNeverHoldTheSignerTables(t *testing.T) {
	names := append(slices.Clone(searchSignerTestTables), SearchSignerMigrationAuditTable, sidecarMgS1MigrationId)
	for index, migration := range migrations {
		text := ""
		switch value := migration.(type) {
		case *SqlMigration:
			text = value.sql
		case *OnlineSqlMigration:
			text = value.sql + value.auditSql
		case *CodeMigration:
			text = value.id
		}
		for _, name := range names {
			if strings.Contains(text, name) {
				t.Fatalf("server's migration %d names %s, which only MG-S1, in the signer's own database, holds", index, name)
			}
		}
	}
	if SidecarMgS1Linked() != (0 < len(searchSignerMigrations)) || SearchSignerMigrationCount() != len(searchSignerMigrations) {
		t.Fatalf("linked %t with %d steps", SidecarMgS1Linked(), len(searchSignerMigrations))
	}
	if !SidecarMgS1Linked() {
		return
	}
	created := regexp.MustCompile(`CREATE TABLE (\w+)`)
	tables := []string{}
	signerSteps := searchsigner.SearchSignerMigrations()
	if len(searchSignerMigrations) != len(signerSteps)+1 {
		t.Fatalf("MG-S1 holds %d steps, want SRCH's %d and its marker", len(searchSignerMigrations), len(signerSteps))
	}
	for index, migration := range searchSignerMigrations[:len(signerSteps)] {
		step, ok := migration.(*SqlMigration)
		if !ok || step.sql != signerSteps[index].Sql {
			t.Fatalf("MG-S1's step %d is not SRCH's statement %s", index+1, signerSteps[index].Id)
		}
		if match := created.FindStringSubmatch(step.sql); match != nil {
			tables = append(tables, match[1])
		}
	}
	if !slices.Equal(tables, searchSignerTestTables) {
		t.Fatalf("MG-S1 creates %v, want %v", tables, searchSignerTestTables)
	}
	if marker, ok := searchSignerMigrations[len(searchSignerMigrations)-1].(*CodeMigration); !ok || marker.id != sidecarMgS1MigrationId {
		t.Fatal("MG-S1 does not end with its marker")
	}
}

// A release build links no MG-S1, and the runner and readiness refuse there with nothing read.
func TestSearchSignerMigrationsWaitForTheirLink(t *testing.T) {
	if SidecarMgS1Linked() {
		t.Skip("this binary links MG-S1: the database tests hold its runner")
	}
	if _, err := ApplySearchSignerDbMigrations(context.Background(), nil); err == nil {
		t.Fatal("a binary that links no MG-S1 applied it")
	}
	ready, why, err := SearchSignerSchemaReady(context.Background())
	if ready || err != nil || !strings.Contains(why, "links no MG-S1") {
		t.Fatalf("ready %t %q %v", ready, why, err)
	}
}

// Runs callback on a database of the test's own that holds no server migration, as the signer's own holds none.
func runSearchSignerDatabase(t *testing.T, callback func(t testing.TB, ctx context.Context)) {
	if !SidecarMgS1Linked() {
		t.Skip("this binary links no MG-S1: run it under sidecar_pending")
	}
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		callback(tb, context.Background())
	})
}

// The tables the database holds of names, in names' order.
func searchSignerHeldTables(t testing.TB, ctx context.Context, names []string) []string {
	held := []string{}
	Db(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, `
			SELECT table_name FROM information_schema.tables
			WHERE table_schema = current_schema() AND table_name = ANY($1)
		`, names)
		WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				Raise(result.Scan(&name))
				held = append(held, name)
			}
		})
	})
	ordered := []string{}
	for _, name := range names {
		if slices.Contains(held, name) {
			ordered = append(ordered, name)
		}
	}
	return ordered
}

// The audit rows that say a step succeeded.
func searchSignerAuditRows(ctx context.Context) int {
	count := 0
	Db(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, `SELECT count(*) FROM search_signer_migration_audit WHERE status = 'success'`)
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&count))
			}
		})
	})
	return count
}

// On a database of its own MG-S1 applies to its head with its own audit table and none of server's, the signer's
// readiness waiting for it until then; a second run changes nothing.
func TestSearchSignerMigrationsApplyToTheirOwnDatabase(t *testing.T) {
	runSearchSignerDatabase(t, func(t testing.TB, ctx context.Context) {
		head := SearchSignerMigrationCount()
		ready, why, err := SearchSignerSchemaReady(ctx)
		if ready || err != nil || !strings.Contains(why, "version 0 of") {
			t.Fatalf("before any step: ready %t %q %v", ready, why, err)
		}
		version, err := ApplySearchSignerDbMigrations(ctx, nil)
		if err != nil || version != head {
			t.Fatalf("applied to %d of %d: %v", version, head, err)
		}
		all := append(slices.Clone(searchSignerTestTables), SearchSignerMigrationAuditTable, "migration_audit")
		held := searchSignerHeldTables(t, ctx, all)
		if !slices.Equal(held, append(slices.Clone(searchSignerTestTables), SearchSignerMigrationAuditTable)) {
			t.Fatalf("the signer's database holds %v", held)
		}
		if ready, why, err := SearchSignerSchemaReady(ctx); !ready || err != nil {
			t.Fatalf("at the head: ready %t %q %v", ready, why, err)
		}
		version, err = ApplySearchSignerDbMigrations(ctx, nil)
		if err != nil || version != head || searchSignerAuditRows(ctx) != head {
			t.Fatalf("a second run: %d, %v, %d audit rows of %d", version, err, searchSignerAuditRows(ctx), head)
		}
	})
}

// Below the head the signer's readiness says the version it waits at; the rest of the run brings it there.
func TestSearchSignerSchemaReadyBelowItsHead(t *testing.T) {
	runSearchSignerDatabase(t, func(t testing.TB, ctx context.Context) {
		head := SearchSignerMigrationCount()
		if version, err := applySearchSignerDbMigrationsUpTo(ctx, nil, 2); err != nil || version != 2 {
			t.Fatalf("applied to %d: %v", version, err)
		}
		ready, why, err := SearchSignerSchemaReady(ctx)
		if ready || err != nil || !strings.Contains(why, "version 2 of") {
			t.Fatalf("at version 2: ready %t %q %v", ready, why, err)
		}
		if version, err := ApplySearchSignerDbMigrations(ctx, nil); err != nil || version != head {
			t.Fatalf("the rest: %d of %d, %v", version, head, err)
		}
		if ready, _, err := SearchSignerSchemaReady(ctx); !ready || err != nil {
			t.Fatalf("at the head: ready %t %v", ready, err)
		}
	})
}

// A step that fails leaves nothing of itself and stops the run at the version before it, and the next run, once the
// cause is gone, goes on from there.
func TestSearchSignerMigrationStepFailsWhole(t *testing.T) {
	runSearchSignerDatabase(t, func(t testing.TB, ctx context.Context) {
		head := SearchSignerMigrationCount()
		// a table in the way of MG-S1's day table, as a hand-made one would be
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `CREATE TABLE search_signer_day (day date)`))
		})
		if _, err := ApplySearchSignerDbMigrations(ctx, nil); err == nil {
			t.Fatal("a step whose table stood applied")
		}
		dayStep := slices.IndexFunc(searchsigner.SearchSignerMigrations(), func(step *operator.Migration) bool { return step.Id == "search_signer_day" })
		if version, err := SearchSignerDbVersion(ctx); err != nil || version != dayStep {
			t.Fatalf("stopped at version %d (%v), want %d, the step before the day table's", version, err, dayStep)
		}
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `DROP TABLE search_signer_day`))
		})
		if version, err := ApplySearchSignerDbMigrations(ctx, nil); err != nil || version != head {
			t.Fatalf("after the cause went: %d of %d, %v", version, head, err)
		}
	})
}

// Two runs at once apply each step once: each step takes the runner's lock and reads the version under it.
func TestSearchSignerMigrationsTwoRunsApplyEachStepOnce(t *testing.T) {
	runSearchSignerDatabase(t, func(t testing.TB, ctx context.Context) {
		head := SearchSignerMigrationCount()
		var group sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			group.Add(1)
			go func() {
				defer group.Done()
				version, err := ApplySearchSignerDbMigrations(ctx, nil)
				if err == nil && version != head {
					err = errors.New("a run ended below the head")
				}
				results <- err
			}()
		}
		group.Wait()
		close(results)
		for err := range results {
			if err != nil {
				t.Fatal(err)
			}
		}
		if rows := searchSignerAuditRows(ctx); rows != head {
			t.Fatalf("%d audit rows for %d steps", rows, head)
		}
	})
}

// On server's own database, which holds migration_audit, the runner refuses with nothing made, and the signer's
// readiness says its pool reaches the wrong database.
func TestSearchSignerMigrationsRefuseServersDatabase(t *testing.T) {
	if !SidecarMgS1Linked() {
		t.Skip("this binary links no MG-S1: run it under sidecar_pending")
	}
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if _, err := ApplySearchSignerDbMigrations(ctx, nil); !errors.Is(err, ErrSearchSignerServerDatabase) {
			t.Fatalf("server's database answered %v", err)
		}
		all := append(slices.Clone(searchSignerTestTables), SearchSignerMigrationAuditTable)
		if held := searchSignerHeldTables(t, ctx, all); len(held) != 0 {
			t.Fatalf("server's database holds %v", held)
		}
		ready, why, err := SearchSignerSchemaReady(ctx)
		if ready || err != nil || !strings.Contains(why, "server's database") {
			t.Fatalf("ready %t %q %v", ready, why, err)
		}
	})
}
