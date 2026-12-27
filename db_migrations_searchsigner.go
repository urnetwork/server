package server

// MG-S1, the search signer's own migration list (DESIGN-COMPUTE §14.4's MG-S1 row, §14.2, §21.5; CSRV-M13-01;
// compute-plan-searchsigner-migrations, QD-1375). Its tables live in searchsigner's own database, on hosts of its own,
// and server's runner applies one list to one database (db_migrations.go), so MG-S1 is a list of its own:
//
//   - it is never in server's migrations slice, so `bringyourctl db migrate` never makes the signer's tables on the
//     broker's database (TestServerMigrationsNeverHoldTheSignerTables);
//   - `sidecarctl searchsigner migrate` applies it through ApplySearchSignerDbMigrations to the database the signer's
//     environment names: the process's main pool, which reads the signer's own role file, pg-searchsigner.yml, as a
//     block's own role file is read (QD-992), and the command refuses to run where that file is absent;
//   - its runner keeps an audit table of its own, search_signer_migration_audit, as server's keeps migration_audit, and
//     refuses a database that holds server's migration_audit, so it never applies MG-S1 beside the platform's tables;
//   - the signer's block is ready only once its database is at the list's head (SearchSignerSchemaReady), which the
//     engine asks before it starts the signer, whose start reads MG-S1's tables.
//
// Every build links the list, a release build too (decision 1498: web search from the first day), so its steps never
// change once a release has applied them, and a later change is a step after the marker. It is additive and works with
// the signer's release running when it applies, as every sidecar group is (connect/CODESTYLE.md, "Database migrations
// and deploy order"). It is SRCH's part, the eight tables of §14.4's MG-S1 row from
// searchsigner.SearchSignerMigrations, then its marker, the code migration sidecar_mg_s1, which SidecarMgS1Linked
// reads. Versions are 1-indexed by end_version_number, a step's index plus one,
// as server's are. Every step applies in one transaction with its audit row, under an advisory lock, so two runs never
// apply one step twice and a step that fails leaves nothing of itself.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/sidecar/searchsigner"
)

// The code migration that ends MG-S1 and marks it linked.
const sidecarMgS1MigrationId = "sidecar_mg_s1"

// The audit table of MG-S1's runner in the signer's database, and the lock each step takes, by name: identifiers.
const (
	SearchSignerMigrationAuditTable = "search_signer_migration_audit"
	searchSignerMigrationLockName   = "searchsigner.migrate"
)

// The runner's tunables.
type SearchSignerMigrateSettings struct {
	// How long a step waits for the lock another run holds, or for a lock its statement needs: 1 minute, past which
	// the run fails with nothing of that step applied. Not positive: unbounded.
	LockTimeout time.Duration
}

// The defaults.
func DefaultSearchSignerMigrateSettings() *SearchSignerMigrateSettings {
	return &SearchSignerMigrateSettings{
		LockTimeout: 1 * time.Minute,
	}
}

// MG-S1, §14.4's signer tables (M13), in the signer's own database, in order: SRCH's part, then its marker.
var searchSignerMigrations = slices.Concat(
	sidecarMgS1SignerMigrations(),
	[]any{
		// the list's marker (SidecarMgS1Linked); it changes nothing
		newCodeMigration(sidecarMgS1MigrationId, func(ctx context.Context) {}),
	},
)

// MG-S1's §21.5 part, SRCH's (SRCH-M13-03): search_signer_nonce, search_signer_day, search_signer_engine_day,
// search_signer_cursor, search_signer_facilitator, search_signer_screen, search_signer_operator_stop and search_signer_float, from
// searchsigner's own SearchSignerMigrations, each a statement.
func sidecarMgS1SignerMigrations() []any {
	return sidecarComputeMigrationValues(searchsigner.SearchSignerMigrations())
}

// How many steps MG-S1 holds in this binary: the version its head is.
func SearchSignerMigrationCount() int {
	return len(searchSignerMigrations)
}

var sidecarMgS1Linked = sync.OnceValue(func() bool {
	for _, migration := range searchSignerMigrations {
		if code, ok := migration.(*CodeMigration); ok && code.id == sidecarMgS1MigrationId {
			return true
		}
	}
	return false
})

// Whether this binary's list ends with MG-S1's marker, as every build's does: the signer's block is never ready while
// it is false, and no command applies anything.
func SidecarMgS1Linked() bool {
	return sidecarMgS1Linked()
}

// The refusal for a database that holds server's migrations: the broker's, never the signer's own.
var ErrSearchSignerServerDatabase = errors.New("this database holds server's migration_audit, so it is the platform's and never the search signer's own")

// The audit table, as server's migration_audit is.
const searchSignerMigrationAuditSql = `
	CREATE TABLE IF NOT EXISTS search_signer_migration_audit (
		migration_time timestamp NOT NULL DEFAULT now(),
		start_version_number int NOT NULL,
		end_version_number int NULL,
		status varchar(32) NOT NULL
	)
`

// Whether the database querier reaches holds server's migration_audit, and whether it holds MG-S1's audit table.
func searchSignerDatabaseTables(ctx context.Context, querier PgCanQuery) (serverAudit bool, signerAudit bool) {
	result, err := querier.Query(ctx, `
		SELECT
			to_regclass('migration_audit') IS NOT NULL,
			to_regclass('search_signer_migration_audit') IS NOT NULL
	`)
	WithPgResult(result, err, func() {
		if result.Next() {
			Raise(result.Scan(&serverAudit, &signerAudit))
		}
	})
	return
}

// The version MG-S1's audit holds: the last step applied, 0 for none.
func searchSignerAuditVersion(ctx context.Context, querier PgCanQuery) int {
	version := 0
	result, err := querier.Query(ctx, `
		SELECT COALESCE(MAX(end_version_number), 0)
		FROM search_signer_migration_audit
		WHERE status = 'success'
	`)
	WithPgResult(result, err, func() {
		if result.Next() {
			Raise(result.Scan(&version))
		}
	})
	return version
}

// A raise of server's helpers as an error, and a runtime panic as itself.
func recoverSearchSignerMigrationError(returnErr *error) {
	recovered := recover()
	if recovered == nil {
		return
	}
	if err, ok := recovered.(error); ok {
		var runtimeErr interface{ RuntimeError() }
		if errors.As(err, &runtimeErr) {
			panic(recovered)
		}
		*returnErr = err
		return
	}
	panic(recovered)
}

// Applies MG-S1 to the database this process's main pool connects to, up to its head, under settings (nil: the
// defaults), and answers the version reached. It refuses a binary that links no MG-S1 and a database that holds
// server's migration_audit, with nothing applied; each step is its own transaction with its audit row.
func ApplySearchSignerDbMigrations(ctx context.Context, settings *SearchSignerMigrateSettings) (int, error) {
	return applySearchSignerDbMigrationsUpTo(ctx, settings, len(searchSignerMigrations))
}

// ApplySearchSignerDbMigrations up to version upTo, for a test that holds a database below the head.
func applySearchSignerDbMigrationsUpTo(ctx context.Context, settings *SearchSignerMigrateSettings, upTo int) (version int, returnErr error) {
	defer recoverSearchSignerMigrationError(&returnErr)
	if settings == nil {
		settings = DefaultSearchSignerMigrateSettings()
	}
	if !SidecarMgS1Linked() {
		return 0, errors.New("this binary links no MG-S1: it is pending under sidecar_pending until M13's Gn-out registers it")
	}
	upTo = min(upTo, len(searchSignerMigrations))
	options := []any{pgx.ReadCommitted, TxLockTimeout(settings.LockTimeout)}
	// the audit table first, in a transaction of its own, refusing the platform's database before anything is made
	Tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, searchSignerMigrationLockName))
		if serverAudit, _ := searchSignerDatabaseTables(ctx, tx); serverAudit {
			panic(ErrSearchSignerServerDatabase)
		}
		RaisePgResult(tx.Exec(ctx, searchSignerMigrationAuditSql))
	}, options...)
	for {
		done := false
		Tx(ctx, func(tx PgTx) {
			// each step reads the version under the lock, at read committed, so it sees the last run's commit
			RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, searchSignerMigrationLockName))
			if serverAudit, _ := searchSignerDatabaseTables(ctx, tx); serverAudit {
				panic(ErrSearchSignerServerDatabase)
			}
			version = searchSignerAuditVersion(ctx, tx)
			if upTo <= version {
				done = true
				return
			}
			switch step := searchSignerMigrations[version].(type) {
			case *SqlMigration:
				RaisePgResult(tx.Exec(ctx, step.sql))
			case *CodeMigration:
				// MG-S1's one code step is its marker, which changes nothing; any other would run on whatever pool
				// its callback named, so the runner applies none
				if step.id != sidecarMgS1MigrationId {
					panic(fmt.Errorf("MG-S1's step %d is a code migration its runner does not apply", version+1))
				}
			default:
				panic(fmt.Errorf("MG-S1's step %d is a %T, which its runner does not apply", version+1, step))
			}
			RaisePgResult(tx.Exec(ctx, `
				INSERT INTO search_signer_migration_audit (start_version_number, end_version_number, status)
				VALUES ($1, $2, 'success')
			`, version, version+1))
			version += 1
		}, options...)
		if done {
			return version, nil
		}
	}
}

// The version MG-S1's audit holds in the database this process's main pool connects to, 0 where it holds no audit
// table, and an error for a database that holds server's migration_audit.
func SearchSignerDbVersion(ctx context.Context) (version int, returnErr error) {
	defer recoverSearchSignerMigrationError(&returnErr)
	Db(ctx, func(conn PgConn) {
		serverAudit, signerAudit := searchSignerDatabaseTables(ctx, conn)
		switch {
		case serverAudit:
			panic(ErrSearchSignerServerDatabase)
		case signerAudit:
			version = searchSignerAuditVersion(ctx, conn)
		}
	})
	return version, nil
}

// Whether the signer's database, the one this process's main pool connects to, is at MG-S1's head, with why not:
// this binary links no MG-S1, the database holds server's migrations, it holds no MG-S1 yet, or a version below the
// head. A version past the head is a newer binary's additive steps, which this one reads around. The error is a
// database that did not answer.
func SearchSignerSchemaReady(ctx context.Context) (bool, string, error) {
	if !SidecarMgS1Linked() {
		return false, "this binary links no MG-S1", nil
	}
	version, err := SearchSignerDbVersion(ctx)
	switch {
	case errors.Is(err, ErrSearchSignerServerDatabase):
		return false, "the signer's pool reaches server's database, never the signer's own (pg-searchsigner.yml)", nil
	case err != nil:
		return false, "", err
	case version < len(searchSignerMigrations):
		return false, fmt.Sprintf("MG-S1 is at version %d of %d (sidecarctl searchsigner migrate)", version, len(searchSignerMigrations)), nil
	}
	return true, "", nil
}
