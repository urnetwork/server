// The migration check never plans more than one bounded part at a time, however
// many steps are pending and whatever source reads it.
package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/server"
)

// What the census may cost the database, and how far it may grow before this test says so.
type migrationCensusBoundsSettings struct {
	// What the planner may allocate for one part, by its own count. The largest
	// part took 74 MiB on 2026-12-24, and the undivided census over 9 GiB.
	partPlanMiB int
	// What one part and the whole check may take: the product's own bounds.
	part  time.Duration
	whole time.Duration
	// Steps added to the registered contracts. The pending groups held 391 steps
	// without a contract on 2026-12-24.
	unregisteredSteps int
}

// The defaults, the only place one is set.
func defaultMigrationCensusBoundsSettings() migrationCensusBoundsSettings {
	return migrationCensusBoundsSettings{
		partPlanMiB: 256, part: DefaultPostgreSQLSettings().StatementTimeout, whole: 60 * time.Second,
		unregisteredSteps: 400,
	}
}

// A source as another package writes one: it runs what it is given and cannot
// see the marker that asks for parts.
type migrationCensusWholeSource struct {
	queries []string
}

// Keeps the query and answers a migrated database.
func (self *migrationCensusWholeSource) PostgreSQL(_ context.Context, query string) ([]Row, error) {
	self.queries = append(self.queries, query)
	return []Row{syntheticMigrationArtifactRow(server.RegisteredMigrationCount())}, nil
}

func (*migrationCensusWholeSource) Redis(context.Context, HostSettings, int, ...string) (string, error) {
	return "", errors.New("the migration check reads PostgreSQL alone")
}

func (*migrationCensusWholeSource) Host(context.Context, HostSettings, string) (string, error) {
	return "", errors.New("the migration check reads PostgreSQL alone")
}

// On 2026-12-24 a test's source sent the whole census to a shared PostgreSQL:
// one backend held 11.8 GB for half an hour. Such a source gets no statement,
// and the check is told as not made, not as passed.
func TestMigrationCensusIsNotSentWholeToASourceThatCannotSplitIt(t *testing.T) {
	source := &migrationCensusWholeSource{}
	settings := syntheticSettings(source)
	alerts, err := newPublishedMigrationsSignal().Run(t.Context(), settings)
	if err == nil || !strings.Contains(err.Error(), "migration census not checked") {
		t.Fatalf("the whole census was accepted: alerts %+v, error %v", alerts, err)
	}
	if len(source.queries) != 0 {
		t.Fatalf("the source got %d statements, the first of %d bytes", len(source.queries), len(source.queries[0]))
	}
	if len(alerts) != 0 {
		t.Fatalf("a check that was not made has a verdict: %+v", alerts)
	}
	told := visibilityAlert(settings, newPublishedMigrationsSignal(), err)
	if told.Class != "cannot-observe" || told.Severity != SeverityWarn {
		t.Fatalf("a check that was not made is told as %s %s", told.Severity, told.Class)
	}
	requireMigrationCensusBoundTold(t, told, "undivided-statement")
}

func requireMigrationCensusBoundTold(t testing.TB, told Alert, bound string) {
	t.Helper()
	if want := "error_class=" + observationErrorClassBoundExceeded + " migration_census_bound=" + bound; !strings.HasPrefix(told.Observed, want) {
		t.Fatalf("a census over its %s bound is told as %q, want %q", bound, told.Observed, want)
	}
	if !strings.Contains(told.Action, "until the monitor changes") {
		t.Fatalf("a census over its %s bound sends its reader to %q", bound, told.Action)
	}
}

// A census that outgrew a bound fails on every run until the monitor changes.
// Its alert names the bound: told as an unreachable source, it would send its
// reader to a database that is well, for as long as it stands.
func TestMigrationCensusOverABoundNamesTheBound(t *testing.T) {
	const query = "WITH version AS (SELECT (1) AS value) SELECT version.value, true, 'private' FROM version;"
	onePerPart := DefaultMigrationCensusSettings()
	onePerPart.MaximumColumnsPerStatement = 1
	well, err := planMigrationCensus(query, onePerPart)
	if err != nil {
		t.Fatal(err)
	}
	begin := len(well.beginQuery())
	outgrown := map[string]func(*MigrationCensusSettings){
		"input-bytes":     func(settings *MigrationCensusSettings) { settings.MaximumInputBytes = len(query) - 1 },
		"nesting":         func(settings *MigrationCensusSettings) { settings.MaximumNesting = 1 },
		"columns":         func(settings *MigrationCensusSettings) { settings.MaximumColumns = well.columns - 1 },
		"batches":         func(settings *MigrationCensusSettings) { settings.MaximumBatches = len(well.batches) - 1 },
		"statement-bytes": func(settings *MigrationCensusSettings) { settings.MaximumStatementBytes = begin - 1 },
		"program-bytes":   func(settings *MigrationCensusSettings) { settings.MaximumProgramBytes = begin },
		"response-bytes":  func(settings *MigrationCensusSettings) { settings.MaximumResponseBytes = 64 },
		"frame-bytes":     func(settings *MigrationCensusSettings) { settings.MaximumFrameBytes = 64 },
		"catalog-rows":    func(settings *MigrationCensusSettings) { settings.MaximumCatalogRows = 1 },
	}
	for bound, outgrow := range outgrown {
		observation := &migrationCensusObservation{settings: well.settings}
		outgrow(&observation.settings)
		rows, err := runMigrationCensus(t.Context(), query, observation, func(plan *migrationCensusPlan, _ string) (string, error) {
			// a database that is well: it answers every part, and two identities
			frames := migrationCensusTestFrames(plan)
			end := len(frames) - 1
			second := strings.Replace(frames[end-1], `"ordinal":0`, `"ordinal":1`, 1)
			frames[end-2] = strings.Replace(frames[end-2], `"count":1`, `"count":2`, 1)
			return migrationCensusTestCsv(append(frames[:end:end], second, frames[end])), nil
		})
		if err == nil || rows != nil || observation.catalogComplete {
			t.Fatalf("a census over its %s bound was published: %+v", bound, rows)
		}
		requireMigrationCensusBoundTold(t, visibilityAlert(syntheticSettings(nil), newPublishedMigrationsSignal(), err), bound)
	}
}

// Whoever watches is told of a check that stays blind, and once: the drift it
// had found keeps its page, since a check that was not made is no pass. Both
// clear only when the census is read again.
func TestMigrationCensusOverABoundForManyRunsIsNoPass(t *testing.T) {
	const blindRuns = 30
	head := server.RegisteredMigrationCount()
	catalogRows := syntheticMigrationCatalogRows(head)
	drifted := syntheticMigrationMissingArtifactRow(t, head, "transfer_escrow_balance_contract")
	restored := syntheticMigrationArtifactRow(head)
	var run atomic.Int32
	source := &syntheticSource{postgresFn: func(query string) ([]Row, error) {
		if strings.Contains(query, "FROM migration_catalog") {
			return catalogRows, nil
		}
		switch at := run.Load(); {
		case at == 0:
			return []Row{drifted}, nil
		case at <= blindRuns:
			outgrown := DefaultMigrationCensusSettings()
			outgrown.MaximumInputBytes = len(query) - 1
			_, err := planMigrationCensus(query, outgrown)
			return nil, err
		default:
			return []Row{restored}, nil
		}
	}}
	drift := "pg/migration-coherence · migration-schema-drift"
	blind := "monitor/visibility · cannot-observe · pg/migration-coherence"
	for _, phase := range []struct {
		runs    int
		cleared int
	}{
		{runs: 1 + blindRuns, cleared: 0},
		// the notifier clears after two complete runs
		{runs: 1 + blindRuns + 2, cleared: 1},
	} {
		webhook, webhookUrl := newFakeSlackWebhook(t)
		notifier := NewSlackAlertNotifier(newSlackTestHarness().settings(webhookUrl))
		postSignalRunsThroughTheGate(t, newPublishedMigrationsSignal(), syntheticSettings(source), phase.runs, func(at int) { run.Store(int32(at)) }, notifier)
		closeSlackNotifier(t, notifier)

		texts := webhook.posted()
		if countSlackPosts(texts, "[PAGE] raised", drift) != 1 || countSlackPosts(texts, "[WARN] raised", blind) != 1 ||
			countSlackPosts(texts, "[WARN] raised", "error_class="+observationErrorClassBoundExceeded) != 1 {
			t.Fatalf("after %d runs the drift or the blind check was not raised exactly once:\n%s", phase.runs, strings.Join(texts, "\n---\n"))
		}
		if countSlackPosts(texts, "[CLEARED]", drift) != phase.cleared || countSlackPosts(texts, "[CLEARED]", blind) != phase.cleared || len(texts) != 2+2*phase.cleared {
			t.Fatalf("after %d runs want %d clears of each:\n%s", phase.runs, phase.cleared, strings.Join(texts, "\n---\n"))
		}
	}
}

// The registered contracts and 400 more of their size, on a schema with every
// step but the first pending and on one with none. Each part is planned alone,
// as the product sends it, and the whole check keeps the command's time.
func TestMigrationCensusStaysBoundedWithEveryStepPending(t *testing.T) {
	bounds := defaultMigrationCensusBoundsSettings()
	_, query, columns := migrationPublicColumnQueries(t)
	suffix := migrationCurrentSuffixArtifactQueries()
	if strings.Count(query, suffix) != 1 {
		t.Fatal("the census lost its one suffix of contracts")
	}
	contracts := migrationCurrentSuffixContracts()
	added := []string{suffix}
	for index := range bounds.unregisteredSteps {
		added = append(added, contracts[index%len(contracts)].query)
	}
	query = strings.Replace(query, suffix, strings.Join(added, ",\n"), 1)
	columns += bounds.unregisteredSteps

	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		for _, version := range []int{1, server.RegisteredMigrationCount()} {
			server.ApplyDbMigrationsUpTo(t.Context(), version)
			row, planMiB, elapsed := migrationCensusBoundsRead(t, bounds, query)
			t.Logf("version %d: %d columns, %d bytes, check %s, largest plan %d MiB", version, len(row), len(query), elapsed, planMiB)
			if len(row) != columns || row[0] != strconv.Itoa(version) {
				t.Fatalf("version %d: %d columns of version %q, want %d", version, len(row), row[0], columns)
			}
			if bounds.whole < elapsed {
				t.Fatalf("version %d: the check took %s, over %s", version, elapsed, bounds.whole)
			}
		}
	})
}

// One census in the product's parts on one repeatable-read transaction. The
// statement timeout holds each part: a part over it fails the read. A part over
// the memory bound fails before the next is planned.
func migrationCensusBoundsRead(t testing.TB, bounds migrationCensusBoundsSettings, query string) (row Row, planMiB int, elapsed time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*bounds.whole)
	defer cancel()
	server.Db(ctx, func(conn server.PgConn) {
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout=%d", bounds.part.Milliseconds())); err != nil {
			t.Fatal(err)
		}
		plan, err := planMigrationCensus(query, DefaultMigrationCensusSettings())
		if err != nil {
			t.Fatal(err)
		}
		for _, batch := range plan.batches {
			partMiB := migrationCensusPlanMiB(t, ctx, tx, batch.query)
			planMiB = max(planMiB, partMiB)
			if bounds.partPlanMiB < partMiB {
				t.Fatalf("part %d of %d columns and %d bytes takes %d MiB to plan, over %d", batch.index, batch.columns, len(batch.query), partMiB, bounds.partPlanMiB)
			}
		}
		observation := &migrationCensusObservation{settings: DefaultMigrationCensusSettings()}
		start := time.Now()
		rows, err := migrationCensusFixtureInTx(ctx, tx, query, observation, func() error { return nil })
		if err != nil {
			t.Fatalf("read the census in parts: %v", err)
		}
		row, elapsed = rows[0], time.Since(start)
	}, server.OptNoRetry())
	return row, planMiB, elapsed
}

// What the planner allocated for a statement, by PostgreSQL's own count.
func migrationCensusPlanMiB(t testing.TB, ctx context.Context, tx server.PgTx, statement string) int {
	t.Helper()
	var encoded string
	if err := tx.QueryRow(ctx, "EXPLAIN (MEMORY, SUMMARY, FORMAT JSON) "+statement, pgx.QueryExecModeSimpleProtocol).Scan(&encoded); err != nil {
		t.Fatalf("plan one part: %v", err)
	}
	var explained []struct {
		Planning struct {
			AllocatedKib int `json:"Memory Allocated"`
		}
	}
	if err := json.Unmarshal([]byte(encoded), &explained); err != nil || len(explained) != 1 || explained[0].Planning.AllocatedKib <= 0 {
		t.Fatalf("PostgreSQL did not count the planner's memory: %v", err)
	}
	return explained[0].Planning.AllocatedKib / 1024
}

// A part that ran out of time is no pass: the check has no verdict and says so.
func TestMigrationCensusPartOutOfTimeIsToldAsNotChecked(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		server.ApplyDbMigrationsUpTo(t.Context(), 1)
		server.Db(t.Context(), func(conn server.PgConn) {
			tx, err := conn.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.WithoutCancel(t.Context()))
			if _, err := tx.Exec(t.Context(), "SET LOCAL statement_timeout=1"); err != nil {
				t.Fatal(err)
			}
			settings := syntheticSettings(&snMainnetMigrationTxSource{tx: tx})
			alerts, err := newPublishedMigrationsSignal().Run(t.Context(), settings)
			// a timer that fires between two statements is told as a user's
			// request, with the same code
			var canceled *pgconn.PgError
			if !errors.As(err, &canceled) || canceled.Code != "57014" {
				t.Fatalf("a part out of time passed: alerts %+v, error %v", alerts, err)
			}
			if len(alerts) != 0 {
				t.Fatalf("a check that was not made has a verdict: %+v", alerts)
			}
			if told := visibilityAlert(settings, newPublishedMigrationsSignal(), err); told.Class != "cannot-observe" {
				t.Fatalf("a part out of time is told as %s", told.Class)
			}
		}, server.OptNoRetry())
	})
}
