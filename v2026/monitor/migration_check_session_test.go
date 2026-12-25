// A test that checks hundreds of schemas keeps one session with the check's
// statements planned, and compares it with production's form where that counts.
package monitor

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server/v2026"
)

// The names of the statements that one session has planned.
type migrationPlannedStatements map[string]string

// Returns the command that runs statement, which the session plans once.
func (self migrationPlannedStatements) execute(ctx context.Context, tx server.PgTx, statement string) (string, error) {
	name, planned := self[statement]
	if !planned {
		name = fmt.Sprintf("migration_census_%d", len(self))
		if _, err := tx.Exec(ctx, "PREPARE "+name+" AS "+statement, pgx.QueryExecModeSimpleProtocol); err != nil {
			return "", err
		}
		self[statement] = name
	}
	return "EXECUTE " + name, nil
}

// A session of its own on the test database, and the form of its checks.
//
// Production opens a session for each check and sends the check in statements of
// 16 guards. PostgreSQL then takes 7 s, most of it to plan 8 MB of SQL and to
// list the public columns, indexes and constraints anew in every statement. The
// planned form has the same guards in the same order, in statements of up to 100
// that the session plans once, and takes PostgreSQL 2 s. It reads the catalogs at
// each check, but a plan or a value that a session keeps could hide a change
// that a new session sees. A test that uses it therefore also runs production's
// form, on the healthy current schema and on the first of each kind of change
// that it makes.
type migrationCheckSession struct {
	conn     *pgx.Conn
	settings func(SignalSource) SignalSettings
	planned  migrationPlannedStatements
	// The trigger states that production's form has checked beside this session.
	triggerStates map[string]bool
}

func newMigrationProductionSession(t testing.TB, ctx context.Context) *migrationCheckSession {
	t.Helper()
	var config *pgx.ConnConfig
	server.Db(ctx, func(conn server.PgConn) { config = conn.Conn().Config() })
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("open a migration check session: %v", err)
	}
	return &migrationCheckSession{conn: conn, settings: syntheticSettings}
}

func newMigrationPlannedSession(t testing.TB, ctx context.Context) *migrationCheckSession {
	t.Helper()
	session := newMigrationProductionSession(t, ctx)
	session.planned = migrationPlannedStatements{}
	session.triggerStates = map[string]bool{}
	session.settings = func(source SignalSource) SignalSettings {
		census := DefaultMigrationCensusSettings()
		// the most that json_build_array takes
		census.MaximumColumnsPerStatement = 100
		settings := syntheticSettings(source)
		settings.MigrationCensus = &census
		return settings
	}
	return session
}

func (self *migrationCheckSession) close(t testing.TB) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	if err := self.conn.Close(ctx); err != nil {
		t.Errorf("close a migration check session: %v", err)
	}
}

// What one check read and reported.
type migrationCheckResult struct {
	rows   []Row
	alerts []Alert
}

func (self migrationCheckResult) drift() string {
	for _, alert := range self.alerts {
		if alert.Class == "migration-schema-drift" {
			return alert.Markdown()
		}
	}
	return ""
}

// Fails when another form of the same check read or reported anything else.
func (self migrationCheckResult) requireEqual(t testing.TB, name string, production migrationCheckResult) {
	t.Helper()
	if len(self.rows) != 1 || len(production.rows) != 1 {
		t.Fatalf("%s: the planned check read %d rows, production's %d", name, len(self.rows), len(production.rows))
	}
	if !reflect.DeepEqual(self.rows, production.rows) {
		for column := range min(len(self.rows[0]), len(production.rows[0])) {
			if self.rows[0][column] != production.rows[0][column] {
				t.Errorf("%s: column %d is %q in the planned check, %q in production's", name, column, self.rows[0][column], production.rows[0][column])
			}
		}
		t.Fatalf("%s: the planned check read another row than production's", name)
	}
	if !reflect.DeepEqual(self.alerts, production.alerts) {
		t.Fatalf("%s: the planned check reports %+v, production's %+v", name, self.alerts, production.alerts)
	}
}

// What differs from the migrated schema when a check runs.
type migrationSchemaChange struct {
	// DDL that the check's transaction runs first.
	sql string
	// The check also runs ahead of the DDL in the same transaction.
	between bool
	// The foreign key trigger that the check reads in another state, or zero.
	triggerId    uint32
	triggerState string
}

// Runs one check in a transaction that is rolled back.
func (self *migrationCheckSession) check(t testing.TB, ctx context.Context, change migrationSchemaChange) migrationCheckResult {
	t.Helper()
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead}
	if change.sql == "" {
		options.AccessMode = pgx.ReadOnly
	}
	tx, err := self.conn.BeginTx(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := tx.Rollback(cleanupCtx); err != nil {
			t.Errorf("join migration check rollback: %v", err)
		}
	}()
	var rewrite func(string) (string, error)
	if change.triggerId != 0 {
		id, state := fmt.Sprint(change.triggerId), "'"+change.triggerState+"'"
		if self.planned != nil {
			// the statements keep one text, so one plan, for every trigger
			if _, err := tx.Exec(ctx, `SELECT set_config('migration_check.trigger_id', $1, true), set_config('migration_check.trigger_state', $2, true)`, id, change.triggerState); err != nil {
				t.Fatalf("project trigger %s as %s: %v", id, state, err)
			}
			id, state = "current_setting('migration_check.trigger_id')::oid", "current_setting('migration_check.trigger_state')"
		}
		rewrite = func(query string) (string, error) { return migrationForeignKeyTriggerProjection(query, id, state) }
	}
	run := func() migrationCheckResult {
		source := &snMainnetMigrationTxSource{tx: tx, planned: self.planned, rewrite: rewrite}
		alerts, err := NewMigrationsSignal().Run(ctx, self.settings(source))
		if err != nil {
			t.Fatalf("check the schema with %+v: %v", change, err)
		}
		return migrationCheckResult{rows: source.censusRows, alerts: alerts}
	}
	if change.between {
		run()
	}
	if change.sql != "" {
		if _, err := tx.Exec(ctx, change.sql); err != nil {
			t.Fatalf("apply %q: %v", change.sql, err)
		}
	}
	return run()
}

// Checks a foreign key trigger of the child table in one state. Production's
// form, a new session and the state as text in the query, repeats the first
// check of each state.
func (self *migrationCheckSession) checkTrigger(t testing.TB, ctx context.Context, child string, triggerId uint32, state string) migrationCheckResult {
	t.Helper()
	if len(self.triggerStates) == 0 {
		// The session's first trigger: as it is, disabled, and both once more. A
		// planned check must read the state anew, so each step is compared.
		for step, enabled := range []string{"O", "D", "O", "D"} {
			change := migrationSchemaChange{triggerId: triggerId, triggerState: enabled}
			result, production := self.check(t, ctx, change), migrationProductionCheck(t, ctx, change)
			result.requireEqual(t, fmt.Sprintf("step %d, RI trigger %d of %s as %s", step+1, triggerId, child, enabled), production)
			if drift := production.drift(); (drift != "") != (enabled == "D") {
				t.Fatalf("step %d, RI trigger %d of %s as %s reports drift %q", step+1, triggerId, child, enabled, drift)
			}
			self.triggerStates[enabled] = true
		}
	}
	change := migrationSchemaChange{triggerId: triggerId, triggerState: state}
	result := self.check(t, ctx, change)
	if !self.triggerStates[state] {
		self.triggerStates[state] = true
		result.requireEqual(t, fmt.Sprintf("RI trigger %d of %s as %s", triggerId, child, state), migrationProductionCheck(t, ctx, change))
	}
	return result
}

// Checks the schema at one published version, the last also in production's
// form, since it is today's schema.
func (self *migrationCheckSession) checkVersion(t testing.TB, ctx context.Context, version int) (Row, string) {
	t.Helper()
	result := self.check(t, ctx, migrationSchemaChange{})
	if version == server.MigrationCount() {
		result.requireEqual(t, "the last version", migrationProductionCheck(t, ctx, migrationSchemaChange{}))
	}
	if len(result.rows) != 1 {
		t.Fatalf("version %d: the check read %d rows", version, len(result.rows))
	}
	return result.rows[0], result.drift()
}

// The versions that one database is taken through.
const migrationVersionsPerPart = 100

// Migrates to each published version from first to the last and checks it there.
// Every part of the range is a test of its own, with its own database and its
// own snMainnetMigrationFixtureBudget.
//
// The time grows with every migration: one more version to check, and more SQL in
// each check. On 2026-12-23, at 1081 versions, under race and with a load of
// about 20 on 12 cores, a version took 2.8 to 3.5 s in a test's first part and
// 4.1 to 4.6 s in its last long one, so a part took up to 8 of its 30 minutes. New
// migrations add parts; when a part nears half of its budget, make the parts
// smaller.
func checkMigrationVersions(t *testing.T, first int, check func(t testing.TB, ctx context.Context, version int, row Row, drift string)) {
	for ; first <= server.MigrationCount(); first += migrationVersionsPerPart {
		last := min(first+migrationVersionsPerPart-1, server.MigrationCount())
		t.Run(fmt.Sprintf("v%d-v%d", first, last), func(t *testing.T) {
			(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
				ctx, cancel := snMainnetMigrationFixtureContext(t)
				defer cancel()
				session := newMigrationPlannedSession(t, ctx)
				defer session.close(t)
				for version := first; version <= last; version++ {
					server.ApplyDbMigrationsUpTo(ctx, version)
					row, drift := session.checkVersion(t, ctx, version)
					check(t, ctx, version, row, drift)
				}
			})
		})
	}
}

// The check in production's form, in a new session.
func migrationProductionCheck(t testing.TB, ctx context.Context, change migrationSchemaChange) migrationCheckResult {
	t.Helper()
	session := newMigrationProductionSession(t, ctx)
	defer session.close(t)
	change.between = false
	return session.check(t, ctx, change)
}

var migrationChangeKindPattern = regexp.MustCompile(`(ALTER COLUMN) \S+ (TYPE|(?:SET|DROP) (?:DEFAULT|NOT NULL))|` +
	`((?:ADD|DROP) CONSTRAINT|DROP COLUMN|RENAME TO|SET UNLOGGED|SET \(|RESET \(|(?:DISABLE|DROP|CREATE) TRIGGER|(?:DROP|CREATE)(?: UNIQUE)? INDEX|DROP TABLE|(?:CREATE OR REPLACE|ALTER) FUNCTION)`)

// What the first statement of a change does to the schema, such as DROP INDEX
// or ALTER COLUMN TYPE. A change that names nothing known is a kind of its own.
func migrationChangeKind(change string) string {
	match := migrationChangeKindPattern.FindStringSubmatch(change)
	if match == nil {
		return change
	}
	return strings.TrimSpace(strings.Join(match[1:], " "))
}
