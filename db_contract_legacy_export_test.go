// The legacy export (db_contract_legacy_export.go) against PostgreSQL: what it
// archives, keeps, refuses and undoes, resumed from every step, and that a
// partial capture never looks complete.
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A cut over database with a legacy partition of several weeks, and the
// settings of an export over it. The clock is the database's own; the cutover is
// ten days back, so a contract of the legacy closed at least that long ago
// unless it says otherwise.
type testLegacyExport struct {
	t        testing.TB
	ctx      context.Context
	now      time.Time
	cutover  time.Time
	fromWeek time.Time
	settings *ContractLegacyExportSettings
	logs     []string
}

const testLegacyExportDay = 24 * time.Hour

// contract ids of a millisecond with a random tail, in SQL, of the timestamp
// expression at
func testLegacyExportIdSql(at string) string {
	return fmt.Sprintf(`(lpad(to_hex(floor(extract(epoch FROM (%s) AT TIME ZONE 'UTC') * 1000)::bigint), 12, '0') || substr(md5(random()::text || random()::text), 1, 20))::uuid`, at)
}

func newTestLegacyExport(t testing.TB, ctx context.Context) *testLegacyExport {
	t.Helper()
	now := testContractPartitionScalar[time.Time](t, ctx, `SELECT date_trunc('second', now() AT TIME ZONE 'UTC')`).UTC()
	self := &testLegacyExport{t: t, ctx: ctx, now: now}
	self.cutover = ContractPartitionDayStart(now.Add(-10 * testLegacyExportDay))
	self.fromWeek = PartitionGranularityWeekly.RangeStart(self.cutover.Add(-8 * testLegacyExportDay))
	Testing_PartitionContractsFrom(ctx, self.cutover)
	for week := PartitionGranularityWeekly.RangeStart(self.fromWeek.Add(-testLegacyExportDay)); week.Before(now); week = PartitionGranularityWeekly.NextRangeStart(week) {
		if _, err := providerUsageArchivePartitionFamily.EnsureRangeFor(ctx, week); err != nil {
			t.Fatal(err)
		}
	}
	// SN epochs: 1 recorded, 2 and 3 not; the amendment begins at epoch 4,
	// whose window opens after the clock
	chain := &testSnChain{deploymentKey: "964:0xtest", anchorBlock: 9_000_000, anchorTime: now}
	if err := testArchiveExec(ctx,
		chain.anchorSql(),
		chain.epochSql(1, 26*testLegacyExportDay, "finalized"),
		chain.epochSql(2, 19*testLegacyExportDay, "open"),
		chain.epochSql(3, 12*testLegacyExportDay, "open"),
	); err != nil {
		t.Fatal(err)
	}
	// what an operator sets on a leaf itself: options, a column's statistics
	// target, a statistics object, a check that is not valid (as Main's)
	self.exec(`
		ALTER TABLE transfer_contract_legacy SET (autovacuum_vacuum_scale_factor = 0, autovacuum_vacuum_threshold = 50000000);
		ALTER TABLE contract_close_legacy SET (autovacuum_vacuum_cost_limit = 200);
		ALTER TABLE transfer_contract_legacy ALTER COLUMN outcome SET STATISTICS 300;
		CREATE STATISTICS public.legacy_export_test_predicate_l ON (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) FROM public.transfer_contract_legacy;
		ALTER STATISTICS public.legacy_export_test_predicate_l SET STATISTICS 250;
		CREATE STATISTICS public.legacy_export_test_kinds_l (ndistinct, dependencies) ON contract_id, party FROM public.contract_close_legacy`)
	self.settings = self.newSettings()
	return self
}

func (self *testLegacyExport) newSettings() *ContractLegacyExportSettings {
	settings := DefaultContractLegacyExportSettings()
	settings.FromWeek = self.fromWeek
	settings.DropWithinHorizon = true
	settings.SnAmendedFromEpoch = 5
	settings.SnMargin = contractLegacyExportMinSnMargin
	settings.Policy = &ContractLegacyExportPolicy{Now: self.now, PaymentDischargeTime: self.now.Add(-7 * testLegacyExportDay)}
	settings.BatchRows = 40
	settings.MinBatchRows = 5
	settings.MaxRowsPerSecond = 1e9
	settings.LockRetryWait = 20 * time.Millisecond
	settings.SwapRetryWait = 20 * time.Millisecond
	// the shared test server's vacuums and transactions come and go
	settings.LockAttempts = 200
	settings.SwapAttempts = 200
	settings.QuietTime = 0
	settings.XidAgeMax = 2_000_000_000
	settings.MxidAgeMax = 2_000_000_000
	settings.DbXidAgeMax = 2_000_000_000
	settings.MaxTransactionAge = time.Hour
	settings.ActivityInterval = 0
	settings.SwapWorkTimeout = 5 * time.Second
	settings.MaxLockedCheck = 700 * time.Millisecond
	settings.MaxRoundTrip = 5 * time.Second
	settings.Logf = func(format string, args ...any) {
		self.logs = append(self.logs, fmt.Sprintf(format, args...))
	}
	// a Wednesday noon: no closed window
	settings.Hooks = &ContractLegacyExportHooks{Now: func() time.Time {
		return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	}}
	return settings
}

// Gates that admit every step.
func (self *testLegacyExport) gates() *ContractLegacyExportGates {
	return &ContractLegacyExportGates{
		At:            time.Date(2026, 12, 2, 11, 59, 0, 0, time.UTC),
		FreeBytes:     5000 * gibibyte,
		DeployLock:    "agent=test",
		ValidatorIdle: time.Hour,
		OwnerGo:       "the test's owner, now",
	}
}

func (self *testLegacyExport) exec(sql string, args ...any) {
	self.t.Helper()
	Tx(self.ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(self.ctx, sql, args...))
	}, TxReadCommitted, OptNoRetry())
}

func testLegacyExportQuery[T any](self *testLegacyExport, sql string, args ...any) T {
	self.t.Helper()
	return testContractPartitionScalar[T](self.t, self.ctx, sql, args...)
}

// Contracts with every dependent row, count of them evenly spread over [from,
// to), closed 30 minutes after their mint. outcome is their outcome: "open" and
// "unresolved" (under dispute) for none. Each has usage, one byte more than the
// one before it: a delete archives no contract without any
// (ProviderUsageArchiveKeepsSql).
func (self *testLegacyExport) fill(from time.Time, to time.Time, count int, outcome string) (ids []Id) {
	self.t.Helper()
	return self.fillClosed(from, to, count, outcome, nil, "")
}

// As fill, closed at closed when it is not nil, each with usage as its snapshot
// when that is not empty ("null" for none). A snapshot is immutable, so it
// comes with the insert.
func (self *testLegacyExport) fillClosed(from time.Time, to time.Time, count int, outcome string, closed *time.Time, usage string) (ids []Id) {
	self.t.Helper()
	step := to.Sub(from) / time.Duration(count)
	Tx(self.ctx, func(tx PgTx) {
		ids = nil
		result, err := tx.Query(self.ctx, fmt.Sprintf(`
			WITH minted AS MATERIALIZED (
				SELECT %s AS contract_id, at.at AS create_time, i, i + 1 AS used
				FROM generate_series(0, $3::int - 1) AS i
				CROSS JOIN LATERAL (SELECT $1::timestamp + i * $2::bigint * interval '1 microsecond' AS at) AS at
			), contract AS (
				INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time, close_time, dispute, outcome, provider_usage, payer_network_id, usage_origin_is_source)
				SELECT contract_id, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1048576, create_time,
					CASE WHEN $4::text IN ('open', 'unresolved') THEN NULL ELSE coalesce($5::timestamp, create_time + interval '30 minutes') END,
					$4::text = 'unresolved',
					CASE WHEN $4::text IN ('open', 'unresolved') THEN NULL ELSE $4::text END,
					CASE WHEN $4::text IN ('canceled', 'open', 'unresolved') THEN NULL WHEN $6::text != '' THEN nullif($6::text::jsonb, 'null'::jsonb) ELSE jsonb_build_object('version', 1, 'byte_count', used, 'providers', jsonb_build_array(jsonb_build_object('client_id', gen_random_uuid(), 'network_id', gen_random_uuid(), 'byte_count', used))) END,
					gen_random_uuid(), i %% 2 = 0
				FROM minted
				RETURNING contract_id
			), escrow AS (
				INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count, settled, settle_time) SELECT contract_id, gen_random_uuid(), 0, true, create_time FROM minted
			), close AS (
				INSERT INTO contract_close (contract_id, party, used_transfer_byte_count) SELECT contract_id, party, used FROM minted CROSS JOIN (VALUES ('source'), ('destination')) AS party (party)
			), sweep AS (
				INSERT INTO transfer_escrow_sweep (contract_id, balance_id, network_id, payout_byte_count, payout_net_revenue_nano_cents, sweep_time) SELECT contract_id, gen_random_uuid(), gen_random_uuid(), 0, 0, create_time + interval '31 minutes' FROM minted WHERE i %% 2 = 0
			), report AS (
				INSERT INTO contract_close_report (contract_id, party, report_id, used_transfer_byte_count, checkpoint) SELECT contract_id, 'source', gen_random_uuid(), used, false FROM minted
			), extender AS (
				INSERT INTO contract_extender (contract_id, extender_id, party, client_id, network_id) SELECT contract_id, gen_random_uuid(), 'source', gen_random_uuid(), gen_random_uuid() FROM minted WHERE i %% 50 = 0
			)
			SELECT contract_id FROM minted ORDER BY contract_id`, testLegacyExportIdSql("at.at")),
			from.UTC(), step.Microseconds(), count, outcome, closed, usage,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var id Id
				Raise(result.Scan(&id))
				ids = append(ids, id)
			}
		})
	}, TxReadCommitted, OptNoRetry())
	return
}

func (self *testLegacyExport) one(at time.Time, outcome string) Id {
	self.t.Helper()
	return self.oneWithUsage(at, outcome, "")
}

func (self *testLegacyExport) oneWithUsage(at time.Time, outcome string, usage string) Id {
	self.t.Helper()
	return self.fillClosed(at, at.Add(time.Second), 1, outcome, nil, usage)[0]
}

// What the fixture's contracts are, and where each must be after the export.
type testLegacyExportWorld struct {
	// archived, every one
	captured []Id
	// live, by the rule that keeps each
	kept map[string]Id
	// neither: an outcome nothing archives
	gone []Id
	// archived before the export, in a captured week
	reaped []Id
	// neither, deleted before the export in a captured week: they had no usage
	// (owner 2026-12-17: "the rule for zero usage contracts can be just delete
	// on close")
	reapedWithoutUsage []Id
	// contracts of the days after the cutover, and archived ones of the
	// captured week's part after it
	days       []Id
	daysReaped []Id
	// every row of every kept contract
	keptRows map[Id][]string
	// what the archive must hold of each contract populate reaped, as it was
	// before its delete
	reapedUsage map[Id]string
}

// The whole population: the weeks below the first captured one, the captured
// weeks, the days after the cutover.
func (self *testLegacyExport) populate() *testLegacyExportWorld {
	self.t.Helper()
	world := &testLegacyExportWorld{kept: map[string]Id{}, reapedUsage: map[Id]string{}}
	world.captured = self.fill(self.fromWeek, self.cutover, 200, "settled")
	world.captured = append(world.captured, self.fill(self.fromWeek.Add(3*time.Hour), self.cutover.Add(-time.Hour), 20, "dispute_resolved_to_source")...)
	world.captured = append(world.captured, self.fill(self.fromWeek.Add(4*time.Hour), self.cutover.Add(-time.Hour), 20, "dispute_resolved_to_destination")...)
	world.gone = self.fill(self.fromWeek.Add(5*time.Hour), self.cutover.Add(-time.Hour), 15, "canceled")

	// below the first captured week
	for i, outcome := range []string{"settled", "canceled"} {
		world.kept[fmt.Sprintf("below %d", i)] = self.one(self.fromWeek.Add(-time.Duration(i+1)*time.Hour), outcome)
	}
	at := self.fromWeek.Add(30 * time.Hour)
	next := func() time.Time {
		at = at.Add(17 * time.Minute)
		return at
	}
	world.kept["open"] = self.one(next(), "open")
	world.kept["unresolved"] = self.one(next(), "unresolved")
	unsettled := self.one(next(), "settled")
	self.exec(`UPDATE transfer_escrow SET settled = false WHERE contract_id = $1`, unsettled)
	world.kept["unsettled"] = unsettled
	recent := next()
	world.kept["recent_close"] = self.closedAt(recent, self.now.Add(-7*testLegacyExportDay))
	for name, payment := range map[string]string{
		"payment_hold":       `INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, canceled) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', false, false)`,
		"payment_recent":     `INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, (now() AT TIME ZONE 'UTC') - interval '2 days')`,
		"payment_review":     `INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time, attribution_review_required) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, (now() AT TIME ZONE 'UTC') - interval '20 days', true)`,
		"payment_incomplete": "",
		"payment_done":       `INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, (now() AT TIME ZONE 'UTC') - interval '20 days')`,
	} {
		paymentId := NewId()
		contractId := self.one(next(), "settled")
		if payment != "" {
			self.exec(payment, paymentId)
		}
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = $2 WHERE contract_id = $1`, contractId, paymentId)
		if name == "payment_done" {
			world.captured = append(world.captured, contractId)
		} else {
			world.kept[name] = contractId
		}
	}
	blockStart := self.fromWeek.Add(60 * time.Hour)
	self.settings.Policy.BlockPointsWindowStarts = []time.Time{blockStart}
	self.settings.Policy.BlockPointsWindowEnds = []time.Time{blockStart.Add(time.Minute)}
	block := self.one(next(), "settled")
	self.exec(`UPDATE transfer_escrow_sweep SET sweep_time = $2 WHERE contract_id = $1`, block, blockStart.Add(30*time.Second).UTC())
	world.kept["block_points"] = block

	// the reaper's work before the export, archived in a captured week
	for i := range 12 {
		id := self.one(self.fromWeek.Add(time.Duration(i+1)*time.Hour+7*time.Minute), "settled")
		world.reapedUsage[id] = self.usage("transfer_contract", id)
		testReapContract(self.t, self.ctx, id)
		world.reaped = append(world.reaped, id)
	}
	for i := range 3 {
		id := self.oneWithUsage(self.fromWeek.Add(time.Duration(i+1)*time.Hour+13*time.Minute), "settled", testUsageOfNoBytes)
		testReapContract(self.t, self.ctx, id)
		world.reapedWithoutUsage = append(world.reapedWithoutUsage, id)
	}
	// after the cutover, in the last captured week's leaf when they are of its
	// week
	world.days = self.fill(self.cutover.Add(time.Hour), self.cutover.Add(2*testLegacyExportDay), 30, "settled")
	for i := range 3 {
		id := self.one(self.cutover.Add(time.Duration(i+1)*time.Hour+11*time.Minute), "settled")
		world.reapedUsage[id] = self.usage("transfer_contract", id)
		testReapContract(self.t, self.ctx, id)
		world.daysReaped = append(world.daysReaped, id)
	}
	self.analyze()
	self.snapshot(world)
	return world
}

// The statistics the export's space check counts by.
func (self *testLegacyExport) analyze() {
	self.t.Helper()
	self.exec(`ANALYZE transfer_contract_legacy`)
}

func (self *testLegacyExport) closedAt(minted time.Time, closed time.Time) Id {
	self.t.Helper()
	closed = closed.UTC()
	return self.fillClosed(minted, minted.Add(time.Second), 1, "settled", &closed, "")[0]
}

func (self *testLegacyExport) snapshot(world *testLegacyExportWorld) {
	world.keptRows = map[Id][]string{}
	for _, id := range world.kept {
		world.keptRows[id] = testContractRows(self.t, self.ctx, id)
	}
}

// What the usage archive keeps of a contract, as table holds it: its outcome,
// close time and usage. Empty when it holds none.
func (self *testLegacyExport) usage(table string, contractId Id) string {
	self.t.Helper()
	return testLegacyExportQuery[string](self, fmt.Sprintf(`
		SELECT coalesce(string_agg(to_jsonb(usage)::text, ' '), '')
		FROM (SELECT outcome, close_time, provider_usage FROM %s WHERE contract_id = $1) AS usage`, quoteIdentifier(table)), contractId)
}

// Where every contract of the world is, live and archived, and how often.
type testLegacyExportPlace struct {
	live     int64
	archived int64
}

func (self *testLegacyExport) places() map[Id]testLegacyExportPlace {
	self.t.Helper()
	places := map[Id]testLegacyExportPlace{}
	MaintenanceDb(self.ctx, func(conn PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT contract_id, sum(live)::bigint, sum(archived)::bigint
			FROM (
				SELECT contract_id, 1 AS live, 0 AS archived FROM transfer_contract
				UNION ALL
				SELECT contract_id, 0, 1 FROM st_provider_usage_archive
			) AS placed GROUP BY contract_id`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var id Id
				var place testLegacyExportPlace
				Raise(result.Scan(&id, &place.live, &place.archived))
				places[id] = place
			}
		})
	})
	return places
}

// Before the swap: the legacy live, the reaped archived. After it: the captured
// archived, the kept live, the canceled gone.
func (self *testLegacyExport) check(world *testLegacyExportWorld, swapped bool) {
	self.t.Helper()
	places := self.places()
	expect := func(name string, id Id, want testLegacyExportPlace) {
		if places[id] != want {
			self.t.Errorf("%s contract %s is %+v, want %+v", name, id, places[id], want)
		}
	}
	for _, id := range world.captured {
		if swapped {
			expect("captured", id, testLegacyExportPlace{archived: 1})
		} else {
			expect("captured", id, testLegacyExportPlace{live: 1})
		}
	}
	for _, id := range world.gone {
		if swapped {
			expect("canceled", id, testLegacyExportPlace{})
		} else {
			expect("canceled", id, testLegacyExportPlace{live: 1})
		}
	}
	for name, id := range world.kept {
		expect(name, id, testLegacyExportPlace{live: 1})
		if rows := testContractRows(self.t, self.ctx, id); !slices.Equal(rows, world.keptRows[id]) {
			self.t.Errorf("the %s contract's rows changed: %v, were %v", name, rows, world.keptRows[id])
		}
	}
	for _, id := range append(slices.Clone(world.reaped), world.daysReaped...) {
		expect("reaped", id, testLegacyExportPlace{archived: 1})
	}
	for id, want := range world.reapedUsage {
		if archived := self.usage("st_provider_usage_archive", id); archived != want {
			self.t.Errorf("the archive holds %s of reaped contract %s, want %s", archived, id, want)
		}
	}
	for _, id := range world.reapedWithoutUsage {
		expect("reaped without usage", id, testLegacyExportPlace{})
	}
	for _, id := range world.days {
		expect("after the cutover", id, testLegacyExportPlace{live: 1})
	}
}

// Runs the steps from the first to the last named.
func (self *testLegacyExport) run(steps ...string) error {
	self.t.Helper()
	for _, step := range steps {
		if err := self.step(step); err != nil {
			return fmt.Errorf("%s: %w", step, err)
		}
	}
	return nil
}

func (self *testLegacyExport) step(step string) error {
	switch step {
	case "prepare":
		return PrepareContractLegacyExport(self.ctx, self.settings, self.gates())
	case "capture":
		return CaptureContractLegacyExport(self.ctx, self.settings, self.gates())
	case "keep":
		return KeepContractLegacyExport(self.ctx, self.settings, self.gates())
	case "check":
		return CheckContractLegacyExport(self.ctx, self.settings)
	case "swap":
		return SwapContractLegacyExport(self.ctx, self.settings, self.gates())
	case "verify":
		return VerifyContractLegacyExport(self.ctx, self.settings)
	case "undo":
		return UndoContractLegacyExport(self.ctx, self.settings, self.gates())
	case "drop":
		for _, drop := range self.drops() {
			if err := DropContractLegacyExport(self.ctx, self.settings, self.gates(), drop); err != nil {
				return err
			}
		}
		return nil
	case "finish":
		return FinishContractLegacyExport(self.ctx, self.settings, self.gates())
	default:
		return fmt.Errorf("no step %s", step)
	}
}

// Every detached table, confirmed as verify counted it.
func (self *testLegacyExport) drops() (drops []ContractLegacyExportDrop) {
	MaintenanceDb(self.ctx, func(conn PgConn) {
		result, err := conn.Query(self.ctx, `SELECT relation, row_count FROM contract_legacy_export.verified WHERE dropped_time IS NULL ORDER BY relation`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var drop ContractLegacyExportDrop
				Raise(result.Scan(&drop.Table, &drop.ConfirmRows))
				drop.ConfirmTable = drop.Table
				drops = append(drops, drop)
			}
		})
	})
	return
}

func (self *testLegacyExport) must(steps ...string) {
	self.t.Helper()
	if err := self.run(steps...); err != nil {
		self.t.Fatalf("%v\n%s", err, strings.Join(self.logs, "\n"))
	}
}

func (self *testLegacyExport) stepNow() string {
	self.t.Helper()
	run, err := contractLegacyExportRunNow(self.ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	if run == nil {
		return ""
	}
	return run.Step
}

// The shape of the public relations the export touches, as the catalog
// describes it: what an undo must leave as it found it.
func (self *testLegacyExport) shape() (lines []string) {
	self.t.Helper()
	MaintenanceDb(self.ctx, func(conn PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT line FROM (
				SELECT format('partition %s of %s %s', child.oid::regclass, parent.oid::regclass, pg_get_expr(child.relpartbound, child.oid)) AS line
				FROM pg_inherits JOIN pg_class AS child ON child.oid = inhrelid JOIN pg_class AS parent ON parent.oid = inhparent
				WHERE parent.relkind = 'p' AND parent.relnamespace = 'public'::regnamespace AND parent.relname IN ('transfer_contract', 'transfer_escrow', 'contract_close', 'transfer_escrow_sweep', 'contract_close_report', 'contract_extender', 'st_provider_usage_archive')
				UNION ALL
				SELECT format('index %s on %s: %s, child of %s', indexrelid::regclass, indrelid::regclass, pg_get_indexdef(indexrelid), coalesce((SELECT inhparent::regclass::text FROM pg_inherits WHERE inhrelid = indexrelid), 'none'))
				FROM pg_index JOIN pg_class ON pg_class.oid = indrelid WHERE relnamespace = 'public'::regnamespace AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')
				UNION ALL
				SELECT format('trigger on %s: %s, enabled %s, cloned %s', tgrelid::regclass, pg_get_triggerdef(pg_trigger.oid), tgenabled, tgparentid <> 0)
				FROM pg_trigger JOIN pg_class ON pg_class.oid = tgrelid WHERE relnamespace = 'public'::regnamespace AND NOT tgisinternal AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%' OR relname IN ('transfer_contract', 'transfer_escrow', 'transfer_escrow_sweep'))
				UNION ALL
				SELECT format('constraint %s on %s: %s, valid %s', conname, conrelid::regclass, pg_get_constraintdef(pg_constraint.oid), convalidated)
				FROM pg_constraint JOIN pg_class ON pg_class.oid = conrelid WHERE relnamespace = 'public'::regnamespace AND contype IN ('c', 'p') AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')
				UNION ALL
				SELECT format('constraint %s on %s: not null', conname, conrelid::regclass)
				FROM pg_constraint JOIN pg_class ON pg_class.oid = conrelid WHERE relnamespace = 'public'::regnamespace AND contype = 'n' AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')
				UNION ALL
				SELECT format('statistics %s.%s on %s: %s, target %s', stxnamespace::regnamespace, stxname, stxrelid::regclass, pg_get_statisticsobjdef(pg_statistic_ext.oid), coalesce(stxstattarget, -1))
				FROM pg_statistic_ext JOIN pg_class ON pg_class.oid = stxrelid WHERE relnamespace = 'public'::regnamespace AND relname LIKE '%\_legacy'
				UNION ALL
				SELECT format('column %s of %s: %s, storage %s, compression %s, default %s, generated %s, statistics %s', attname, attrelid::regclass, format_type(atttypid, atttypmod), attstorage, attcompression, coalesce((SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = attrelid AND adnum = attnum), ''), attgenerated, coalesce(attstattarget, -1))
				FROM pg_attribute JOIN pg_class ON pg_class.oid = attrelid WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND 0 < attnum AND NOT attisdropped AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')
				UNION ALL
				SELECT format('options of %s: %s', oid::regclass, coalesce(reloptions::text, ''))
				FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')
				UNION ALL
				SELECT format('schema %s', nspname) FROM pg_namespace WHERE nspname LIKE 'contract\_legacy%'
			) AS shape ORDER BY line`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var line string
				Raise(result.Scan(&line))
				lines = append(lines, line)
			}
		})
	})
	return
}

func testLegacyExportDiff(before []string, after []string) (lines []string) {
	for _, line := range before {
		if !slices.Contains(after, line) {
			lines = append(lines, "- "+line)
		}
	}
	for _, line := range after {
		if !slices.Contains(before, line) {
			lines = append(lines, "+ "+line)
		}
	}
	return
}

// The whole export: before the swap nothing a reader sees changes; after it
// every captured contract is archived once, with its usage, every kept one live
// with every row, and nothing else changed; the dropped leaves are gone and the
// tool leaves nothing behind but the shape the swap carried over.
func TestContractLegacyExportEndToEnd(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.check(world, false)
		before := self.shape()
		archivedBefore := testLegacyExportQuery[string](self, `SELECT count(*) || ' ' || coalesce(sum(hashtextextended(a::text, 0)::numeric), 0) FROM st_provider_usage_archive AS a`)

		for _, step := range []string{"prepare", "capture", "keep", "check"} {
			self.must(step)
			self.check(world, false)
			connect.AssertEqual(t, testLegacyExportQuery[string](self, `SELECT count(*) || ' ' || coalesce(sum(hashtextextended(a::text, 0)::numeric), 0) FROM st_provider_usage_archive AS a`), archivedBefore)
		}
		// the captured usage, as the live rows hold it
		usage := testLegacyExportQuery[string](self, `
			SELECT count(*) || ' ' || coalesce(sum(hashtextextended(ROW(contract_id, outcome, close_time, provider_usage)::text, 0)::numeric), 0)
			FROM (
				SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE outcome IN ('settled', 'dispute_resolved_to_source', 'dispute_resolved_to_destination')
				UNION ALL
				SELECT contract_id, outcome, close_time, provider_usage FROM st_provider_usage_archive
			) AS usage`)
		self.must("swap")
		self.check(world, true)
		// live and archived together hold exactly the usage they held
		connect.AssertEqual(t, testLegacyExportQuery[string](self, `
			SELECT count(*) || ' ' || coalesce(sum(hashtextextended(ROW(contract_id, outcome, close_time, provider_usage)::text, 0)::numeric), 0)
			FROM (
				SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE outcome IN ('settled', 'dispute_resolved_to_source', 'dispute_resolved_to_destination')
				UNION ALL
				SELECT contract_id, outcome, close_time, provider_usage FROM st_provider_usage_archive
			) AS usage`), usage)
		self.must("verify")
		self.check(world, true)
		self.must("drop")
		self.check(world, true)
		self.must("finish")
		self.check(world, true)
		connect.AssertEqual(t, self.stepNow(), "")
		// the swapped-in relations carry over every trigger, index, check and
		// option of the ones they replaced
		if diff := testLegacyExportDiff(before, self.shape()); 0 < len(diff) {
			t.Errorf("the export changed the shape:\n%s", strings.Join(diff, "\n"))
		}
		// the archive's guard still refuses a change, and the capture trigger
		// still archives a delete
		var refused error
		refused = testArchiveExec(self.ctx, fmt.Sprintf(`DELETE FROM st_provider_usage_archive WHERE contract_id = '%s'`, world.captured[0]))
		if refused == nil {
			t.Error("the swapped-in archive leaf lets a row go")
		}
		below := world.kept["below 0"]
		testReapContract(t, self.ctx, below)
		if place := self.places()[below]; place != (testLegacyExportPlace{archived: 1}) {
			t.Errorf("a kept contract's delete left it %+v", place)
		}
		hold := world.kept["payment_hold"]
		testReapContract(t, self.ctx, hold)
		if place := self.places()[hold]; place != (testLegacyExportPlace{archived: 1}) {
			t.Errorf("a kept contract of a captured week, deleted after the export, is %+v", place)
		}
	})
}

var errTestLegacyExportKilled = errors.New("killed")

// Runs a step and returns its failure, a panic of a test's hook included: the
// hook stands for the process being killed there.
func (self *testLegacyExport) attempt(step string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			killed, ok := r.(error)
			if !ok || !errors.Is(killed, errTestLegacyExportKilled) {
				panic(r)
			}
			err = killed
		}
	}()
	return self.step(step)
}

// Kills the process at each named point of a step, inside its transactions and
// between them: the first and the fourth time the point is reached.
type testLegacyExportKiller struct {
	reached map[string]int
	kills   map[string]int
	on      bool
}

func (self *testLegacyExport) killer() *testLegacyExportKiller {
	killer := &testLegacyExportKiller{reached: map[string]int{}, kills: map[string]int{}, on: true}
	at := func(point string) {
		if !killer.on {
			return
		}
		killer.reached[point] += 1
		if reached := killer.reached[point]; reached == 1 || reached == 4 {
			killer.kills[point] += 1
			panic(fmt.Errorf("%w at %s", errTestLegacyExportKilled, point))
		}
	}
	self.settings.Hooks.Committed = func(step string, count int) {
		at("after " + step)
	}
	self.settings.Hooks.BeforeCommit = func(ctx context.Context, tx PgTx, step string) {
		at("inside " + step)
	}
	self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
		at("locked " + step)
	}
	return killer
}

// Runs steps to their end, each again after every kill.
func (self *testLegacyExport) runKilled(steps ...string) {
	self.t.Helper()
	for _, step := range steps {
		for tries := 0; ; tries += 1 {
			err := self.attempt(step)
			if err == nil {
				break
			}
			if !errors.Is(err, errTestLegacyExportKilled) {
				var refusal *ContractLegacyExportRefusal
				if errors.As(err, &refusal) && step == "finish" && self.stepNow() == "" {
					// the run's row went before the kill: undo removes the rest
					step = "undo"
					continue
				}
				if errors.As(err, &refusal) && self.pastStep(step) {
					// the kill came after the step's own commit
					break
				}
				self.t.Fatalf("%s: %v\n%s", step, err, strings.Join(self.logs, "\n"))
			}
			if 400 < tries {
				self.t.Fatalf("%s never ends: %v", step, err)
			}
		}
	}
}

// Whether the run is past what step does.
func (self *testLegacyExport) pastStep(step string) bool {
	done := map[string]string{
		"prepare": contractLegacyExportPrepared,
		"swap":    contractLegacyExportSwapped,
	}[step]
	at := self.stepNow()
	return done != "" && at != "" && contractLegacyExportStepAtLeast(at, done)
}

// Killed at every point of every step, inside its transactions and between
// them, the export ends as one that never was: nothing lost, nothing doubled,
// and the same shape.
func TestContractLegacyExportResumesFromEveryKill(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		before := self.shape()
		killer := self.killer()
		self.runKilled("prepare", "capture", "keep", "check", "swap", "verify", "drop", "finish")
		killer.on = false
		self.check(world, true)
		connect.AssertEqual(t, self.stepNow(), "")
		if diff := testLegacyExportDiff(before, self.shape()); 0 < len(diff) {
			t.Errorf("the export changed the shape:\n%s", strings.Join(diff, "\n"))
		}
		// every kind of point was reached, and killed at
		for _, point := range []string{
			"after state", "inside state", "after stage", "inside stage", "after log", "after bound", "after valid", "after leaf", "after default", "inside prepared", "after prepared", "inside exclusive",
			"after batch_legacy", "inside batch_legacy", "after batch_archive", "inside batch_archive", "inside captured", "after captured",
			"inside selected", "after selected", "inside removed", "after removed", "inside keep_create", "inside keep_copy", "after keep_copy", "inside keep_compare", "after kept_table", "inside kept", "after kept",
			"inside checked", "after checked",
			"locked swap", "inside swap", "after swapped",
			"inside verify", "after verify", "inside tally", "after tally", "inside verified", "after verified",
			"inside drop", "after dropped",
			"after live", "after work",
		} {
			if killer.kills[point] == 0 {
				t.Errorf("the export was never killed %s", point)
			}
		}
	})
}

// Killed at a point of each step and then undone, the database is as it was:
// every contract live with every row, the archive untouched, and the shape the
// same. Undone after the swap, it goes forward again to the end.
func TestContractLegacyExportUndoesEveryStep(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		before := self.shape()
		steps := []string{"prepare", "capture", "keep", "check", "swap", "verify"}
		undone := func(name string) {
			t.Helper()
			// the first undo after a swap undoes the swap, the next removes the rest
			for self.stepNow() != "" {
				if err := self.run("undo"); err != nil {
					t.Fatalf("%s: undo: %v\n%s", name, err, strings.Join(self.logs, "\n"))
				}
				self.check(world, false)
			}
			if diff := testLegacyExportDiff(before, self.shape()); 0 < len(diff) {
				t.Fatalf("%s: undo left the shape changed:\n%s", name, strings.Join(diff, "\n"))
			}
		}
		for i, step := range steps {
			// at the step's end
			self.must(steps[:i+1]...)
			undone("after " + step)
		}
		for _, point := range []struct {
			step  string
			point string
		}{
			{"prepare", "after state"}, {"prepare", "after stage"}, {"prepare", "after log"}, {"prepare", "after bound"}, {"prepare", "after valid"}, {"prepare", "after leaf"}, {"prepare", "after default"},
			{"capture", "after batch_legacy"}, {"capture", "after batch_archive"},
			{"keep", "after selected"}, {"keep", "after removed"}, {"keep", "after keep_copy"}, {"keep", "after kept_table"},
			{"swap", "locked swap"}, {"swap", "inside swap"}, {"swap", "after swapped"},
			{"verify", "after verify"}, {"verify", "after tally"},
		} {
			i := slices.Index(steps, point.step)
			self.must(steps[:i]...)
			killed := false
			at := func(reached string) {
				if !killed && reached == point.point {
					killed = true
					panic(fmt.Errorf("%w at %s", errTestLegacyExportKilled, reached))
				}
			}
			self.settings.Hooks.Committed = func(step string, count int) { at("after " + step) }
			self.settings.Hooks.BeforeCommit = func(ctx context.Context, tx PgTx, step string) { at("inside " + step) }
			self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) { at("locked " + step) }
			if err := self.attempt(point.step); !errors.Is(err, errTestLegacyExportKilled) {
				t.Fatalf("%s was not killed %s: %v", point.step, point.point, err)
			}
			self.settings.Hooks.Committed, self.settings.Hooks.BeforeCommit, self.settings.Hooks.UnderLock = nil, nil, nil
			undone(point.step + " killed " + point.point)
		}
		// undone after the swap and the verify, then forward to the end
		self.must(append(slices.Clone(steps), "undo", "keep", "check", "swap", "verify", "drop", "finish")...)
		self.check(world, true)
		if diff := testLegacyExportDiff(before, self.shape()); 0 < len(diff) {
			t.Errorf("the export changed the shape:\n%s", strings.Join(diff, "\n"))
		}
	})
}
