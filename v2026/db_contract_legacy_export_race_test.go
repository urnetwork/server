// The legacy export (db_contract_legacy_export.go) beside everything that writes
// the contract tables, and at scale: no row lost, none doubled, and what each
// step takes.
package server

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/connect/v2026"
)

// The archive's floor and the export's epochs are the same rule: for every shape
// of epochs the archive's drop knows, the export's floor over every epoch is the
// archive's, or both refuse to place one.
func TestContractLegacyExportEpochsMatchTheArchiveFloor(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		anchor := time.Date(2026, 11, 21, 22, 0, 0, 0, time.UTC)
		chain := &testSnChain{deploymentKey: "964:0xtest", anchorBlock: 9_557_954, anchorTime: anchor}
		other := &testSnChain{deploymentKey: "945:0xtest", anchorBlock: 5_000_000, anchorTime: anchor}
		ago := func(epoch int64) time.Duration {
			return time.Duration(7-epoch) * testSnEpoch
		}
		main := func(epoch5 ...string) []string {
			statements := []string{chain.anchorSql(), chain.activationSql(1, 4)}
			for epoch := int64(0); epoch <= 3; epoch++ {
				statements = append(statements, chain.epochSql(epoch, ago(epoch), "finalized"))
			}
			return append(append(statements,
				chain.epochSql(4, ago(4), "finalized"),
				chain.epochSql(5, ago(5), "open"),
				chain.epochSql(6, ago(6), "open"),
				chain.epochSql(7, ago(7), "open"),
				chain.rootSql(1, 1, 4, "finalized", true),
				chain.rootSql(1, 3, 6, "pending", false),
				chain.rowsSql(1, 4, false),
				chain.rowsSql(1, 6, false),
			), epoch5...)
		}
		for name, statements := range map[string][]string{
			"no epoch":                                  nil,
			"Main":                                      main(chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, false)),
			"epoch 5's amounts not recorded":            main(chain.rootSql(1, 2, 5, "finalized", false), chain.rowsSql(1, 5, false)),
			"epoch 5 with no root":                      main(chain.rowsSql(1, 5, false)),
			"epoch 5 committed again":                   main(chain.rootSql(1, 2, 5, "finalized", true), chain.rootSql(1, 4, 5, "pending", false), chain.rowsSql(1, 5, false)),
			"a rebuild of epoch 5 requested":            main(chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, true)),
			"epoch 5 finalized for another pool":        main(chain.rootSql(2, 2, 5, "finalized", true), chain.rowsSql(1, 5, false)),
			"epoch 5's replaced and deleted roots":      main(chain.rootSql(1, 10, 5, "replaced", false), chain.rootSql(1, 11, 5, "deleted", false), chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, false)),
			"v2 records of an epoch st_epoch lacks":     main(chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, false), chain.rootSql(1, 5, 9, "pending", false)),
			"a v1 epoch not finalized":                  {chain.anchorSql(), chain.epochSql(1, ago(1), "finalized"), chain.epochSql(2, ago(2), "committed"), chain.epochSql(3, ago(3), "finalized"), chain.epochSql(4, ago(4), "open")},
			"every epoch finalized: the latest counts":  {chain.anchorSql(), chain.epochSql(1, ago(1), "finalized"), chain.epochSql(2, ago(2), "finalized")},
			"no chain sync anchor":                      {chain.epochSql(1, ago(1), "finalized"), chain.epochSql(2, ago(2), "open")},
			"the earliest of two deployments":           append(main(chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, false)), other.anchorSql(), other.epochSql(30, 6*testSnEpoch, "closed"), other.epochSql(31, 5*testSnEpoch, "open")),
			"a deployment without an anchor of its own": append(main(chain.rootSql(1, 2, 5, "finalized", true), chain.rowsSql(1, 5, false)), other.epochSql(30, 6*testSnEpoch, "closed"), other.epochSql(31, 5*testSnEpoch, "open")),
			"a missed epoch the next root covers":       testSnMissedEpoch(chain, ago, chain.rootSql(1, 2, 6, "finalized", true)),
			"a missed epoch, the next root pending":     testSnMissedEpoch(chain, ago, chain.rootSql(1, 2, 6, "pending", false)),
			"a missed epoch, its cover not recorded":    testSnMissedEpoch(chain, ago, chain.rootSql(1, 2, 6, "finalized", false), chain.rootSql(1, 3, 7, "finalized", true), chain.rowsSql(1, 7, false)),
			"a missed epoch, a rebuild requested": testSnMissedEpoch(chain, ago,
				`UPDATE st_ledger_v2_epoch_rows SET rebuild_requested_by = 'operator' WHERE epoch = 5`, chain.rootSql(1, 2, 6, "finalized", true)),
		} {
			connect.AssertEqual(t, testArchiveExec(ctx,
				`DELETE FROM st_epoch`, `DELETE FROM st_chain_sync`, `DELETE FROM st_ledger_v2_activation`,
				`DELETE FROM st_ledger_v2_root`, `DELETE FROM st_ledger_v2_epoch_rows`,
			), nil)
			connect.AssertEqual(t, testArchiveExec(ctx, statements...), nil)
			inputs, err := ReadContractLegacyExportInputs(ctx)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			floor, _, problem := inputs.snAmendedFloor(0, providerUsageArchiveSnFloorMargin)
			got := floor.Format(partitionTimestampLayout)
			if problem != "" {
				got = "refused"
			}
			want := testSnFloor(t, ctx)
			if want == "null" || want == "-infinity" {
				// nothing is missing: the archive drops past -infinity never, and
				// without any epoch it has no floor; the export refuses both
				want = "refused"
			}
			if got != want {
				t.Errorf("%s: the export's floor is %s (%s), the archive's %s", name, got, problem, want)
			}
		}
	})
}

// The writers beside an export, and what each did: what the database must hold
// in the end.
type testLegacyExportRace struct {
	*testLegacyExport
	stop  chan struct{}
	group sync.WaitGroup
	mutex sync.Mutex
	// expected in the end
	live     map[Id]bool
	archived map[Id]string
	gone     map[Id]bool
	// legacy contracts a writer may still take, and those it settled; churn is
	// what the reaper deletes, some of it of zero bytes
	open    []Id
	churn   []Id
	planned []Id
	settled []Id
	// what the writers met
	done     map[string]int
	busy     map[string]int
	slowest  map[string]time.Duration
	failures []string
	// between two reaps
	reapPause atomic.Int64
}

// The usage of a contract, as the live row or the archived one holds it.
func (self *testLegacyExportRace) usage(ids []Id) map[Id]string {
	usages := map[Id]string{}
	MaintenanceDb(self.ctx, func(conn PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT contract_id, md5(ROW(contract_id, outcome, close_time, provider_usage)::text)
			FROM (
				SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract
				UNION ALL
				SELECT contract_id, outcome, close_time, provider_usage FROM st_provider_usage_archive
			) AS usage
			WHERE contract_id = ANY($1)`, ids)
		WithPgResult(result, err, func() {
			for result.Next() {
				var id Id
				var usage string
				Raise(result.Scan(&id, &usage))
				usages[id] += usage
			}
		})
	})
	return usages
}

// Runs work again and again until the race stops. A statement that the swap's
// locks made wait too long, or that a deadlock check ended, is tried again, as
// the application's are.
func (self *testLegacyExportRace) writer(name string, pause func() time.Duration, work func() bool) {
	self.group.Add(1)
	go func() {
		defer self.group.Done()
		for {
			select {
			case <-self.stop:
				return
			case <-self.ctx.Done():
				return
			case <-time.After(pause()):
			}
			worked := false
			start := time.Now()
			err := partitionRegistryRun(func() {
				worked = work()
			})
			elapsed := time.Since(start)
			self.mutex.Lock()
			if worked {
				self.done[name] += 1
				self.slowest[name] = max(self.slowest[name], elapsed)
			}
			if err != nil {
				var pgErr *pgconn.PgError
				code := ""
				for _, busy := range []string{"55P03", "40P01", "57014"} {
					if errors.As(err, &pgErr) && pgErr.Code == busy || strings.Contains(err.Error(), "SQLSTATE "+busy) {
						code = busy
					}
				}
				if code == "" {
					self.failures = append(self.failures, fmt.Sprintf("%s: %v", name, err))
				} else {
					self.busy[name+" "+code] += 1
				}
			}
			self.mutex.Unlock()
		}
	}()
}

func testLegacyExportPause(least time.Duration, spread time.Duration) func() time.Duration {
	return func() time.Duration {
		return least + rand.N(spread)
	}
}

// Takes a random id out of ids.
func (self *testLegacyExportRace) take(ids *[]Id) (id Id, ok bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if len(*ids) == 0 {
		return Id{}, false
	}
	i := rand.IntN(len(*ids))
	id = (*ids)[i]
	(*ids)[i] = (*ids)[len(*ids)-1]
	*ids = (*ids)[:len(*ids)-1]
	return id, true
}

func (self *testLegacyExportRace) put(ids *[]Id, id Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	*ids = append(*ids, id)
}

func (self *testLegacyExportRace) tx(callback func(tx PgTx)) {
	Tx(self.ctx, callback, TxReadCommitted, OptNoRetry())
}

// Creates contracts in the days after the cutover.
func (self *testLegacyExportRace) insert() bool {
	at := self.cutover.Add(time.Hour + rand.N(9*testLegacyExportDay-2*time.Hour)).Truncate(time.Millisecond)
	ids := self.fill(at, at.Add(time.Second), 3, "settled")
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for _, id := range ids {
		self.live[id] = true
	}
	return true
}

// Resolves an open contract of the legacy, as a settlement does.
func (self *testLegacyExportRace) close() bool {
	id, ok := self.take(&self.open)
	if !ok {
		return false
	}
	closed := int64(0)
	defer func() {
		if closed == 0 {
			self.put(&self.open, id)
		}
	}()
	self.tx(func(tx PgTx) {
		// escrow first, as a settlement
		RaisePgResult(tx.Exec(self.ctx, `SELECT 1 FROM transfer_escrow WHERE contract_id = $1 FOR UPDATE`, id))
		updated := RaisePgResult(tx.Exec(self.ctx, `UPDATE transfer_contract SET outcome = 'settled', close_time = now() AT TIME ZONE 'UTC', provider_usage = '{"version":1,"byte_count":7,"providers":[]}' WHERE contract_id = $1 AND outcome IS NULL`, id)).RowsAffected()
		RaisePgResult(tx.Exec(self.ctx, `UPDATE transfer_escrow SET settled = true, settle_time = now() AT TIME ZONE 'UTC' WHERE contract_id = $1`, id))
		RaisePgResult(tx.Exec(self.ctx, `INSERT INTO contract_close_report (contract_id, party, report_id, used_transfer_byte_count, checkpoint) VALUES ($1, 'destination', gen_random_uuid(), 7, false)`, id))
		if updated != 1 {
			panic(fmt.Errorf("the open contract %s is %d rows", id, updated))
		}
		closed = updated
	})
	self.put(&self.settled, id)
	return true
}

// Deletes a settled contract of the captured weeks, as the reaper does.
func (self *testLegacyExportRace) reap() bool {
	id, ok := self.take(&self.churn)
	if !ok {
		return false
	}
	reaped := false
	defer func() {
		if !reaped {
			self.put(&self.churn, id)
		}
	}()
	deleted := int64(0)
	self.tx(func(tx PgTx) {
		// its contract first: the reaper locks it, and archives it at its delete
		if RaisePgResult(tx.Exec(self.ctx, `SELECT 1 FROM transfer_contract WHERE contract_id = $1 FOR UPDATE SKIP LOCKED`, id)).RowsAffected() == 0 {
			return
		}
		for _, table := range []string{"contract_close_report", "contract_close", "transfer_escrow", "transfer_escrow_sweep", "contract_extender"} {
			RaisePgResult(tx.Exec(self.ctx, fmt.Sprintf(`DELETE FROM public.%s WHERE contract_id = $1`, quoteIdentifier(table)), id))
		}
		deleted = RaisePgResult(tx.Exec(self.ctx, `DELETE FROM public.transfer_contract WHERE contract_id = $1`, id)).RowsAffected()
	})
	// not there: archived by the swap, and so is it in the end
	reaped = true
	return deleted == 1
}

// Plans a payment over a settled contract's sweep: the contract is held from
// here on when it is still live, and archived when it is not.
func (self *testLegacyExportRace) plan() bool {
	id, ok := self.take(&self.planned)
	if !ok {
		return false
	}
	held := int64(0)
	planned := false
	defer func() {
		if !planned {
			self.put(&self.planned, id)
		}
	}()
	self.tx(func(tx PgTx) {
		held = RaisePgResult(tx.Exec(self.ctx, `UPDATE transfer_escrow_sweep SET payment_id = gen_random_uuid() WHERE contract_id = $1 AND payment_id IS NULL`, id)).RowsAffected()
	})
	planned = true
	if held == 1 {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		delete(self.archived, id)
		self.live[id] = true
	}
	return held == 1
}

// Reads every known credit-bearing contract in one statement: each is live or
// archived, once.
func (self *testLegacyExportRace) read(ids []Id) bool {
	var lost, doubled int64
	self.tx(func(tx PgTx) {
		Raise(tx.QueryRow(self.ctx, testLegacyExportPlacedSql, ids).Scan(&lost, &doubled))
	})
	self.misplaced("one statement", lost, doubled)
	return true
}

// As read, on a snapshot that is older than the read.
func (self *testLegacyExportRace) readLater(ids []Id) bool {
	var lost, doubled int64
	MaintenanceTx(self.ctx, func(tx PgTx) {
		var one int64
		Raise(tx.QueryRow(self.ctx, `SELECT count(*) FROM network_client`).Scan(&one))
		time.Sleep(rand.N(300 * time.Millisecond))
		Raise(tx.QueryRow(self.ctx, testLegacyExportPlacedSql, ids).Scan(&lost, &doubled))
	}, pgx.RepeatableRead, OptNoRetry())
	self.misplaced("an older snapshot", lost, doubled)
	return true
}

func (self *testLegacyExportRace) misplaced(reader string, lost int64, doubled int64) {
	if lost == 0 && doubled == 0 {
		return
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.failures = append(self.failures, fmt.Sprintf("%s: %d contracts neither live nor archived, %d both", reader, lost, doubled))
}

const testLegacyExportPlacedSql = `
	SELECT count(*) FILTER (WHERE live + archived = 0), count(*) FILTER (WHERE 1 < live + archived)
	FROM (
		SELECT
			(SELECT count(*) FROM transfer_contract AS contract WHERE contract.contract_id = known.contract_id) AS live,
			(SELECT count(*) FROM st_provider_usage_archive AS usage WHERE usage.contract_id = known.contract_id) AS archived
		FROM unnest($1::uuid[]) AS known (contract_id)
	) AS placed`

// The whole export while contracts are created, settled, planned for payment,
// reaped and read beside it, from the first step to the last: at every moment a
// reader sees each contract live or archived, once, and in the end every row
// that anyone wrote is where it belongs, with what they wrote.
func TestContractLegacyExportRacesEveryWriter(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := &testLegacyExportRace{
			testLegacyExport: newTestLegacyExport(t, t.Context()),
			stop:             make(chan struct{}),
			live:             map[Id]bool{},
			archived:         map[Id]string{},
			gone:             map[Id]bool{},
			done:             map[string]int{},
			busy:             map[string]int{},
			slowest:          map[string]time.Duration{},
		}
		world := self.populate()
		self.churn = self.fill(self.fromWeek.Add(time.Hour), self.cutover.Add(-time.Hour), 1_200, "settled")
		self.open = self.fill(self.fromWeek.Add(2*time.Hour), self.cutover.Add(-2*time.Hour), 60, "open")
		// of zero bytes, and so gone in the end: reaped, or left out by the export
		zeroByte := self.fill(self.fromWeek.Add(30*time.Minute), self.cutover.Add(-30*time.Minute), 200, "zero_byte")
		planned := self.fill(self.fromWeek.Add(90*time.Minute), self.cutover.Add(-90*time.Minute), 200, "settled")
		// a sweep each: every other contract of a fill has one
		self.planned = nil
		for id := range self.sweptOf(planned) {
			self.planned = append(self.planned, id)
		}
		self.analyze()
		// what every contract is expected to be unless a writer takes it
		archivable := append(append([]Id{}, world.captured...), self.churn...)
		archivable = append(append(archivable, planned...), world.reaped...)
		archivable = append(archivable, world.daysReaped...)
		for id, usage := range self.usage(archivable) {
			self.archived[id] = usage
		}
		self.churn = append(self.churn, zeroByte...)
		for _, id := range append(append([]Id{}, world.gone...), zeroByte...) {
			self.gone[id] = true
		}
		for _, id := range append(append([]Id{}, self.open...), world.days...) {
			self.live[id] = true
		}
		for _, id := range world.kept {
			self.live[id] = true
		}
		known := append([]Id{}, archivable...)
		known = append(append(known, self.open...), world.days...)
		known = append(known, world.kept["open"], world.kept["unsettled"], world.kept["payment_hold"], world.kept["block_points"])
		opened := len(self.open)
		churned := len(self.churn)

		self.reapPause.Store(int64(5 * time.Millisecond))
		self.writer("insert", testLegacyExportPause(10*time.Millisecond, 30*time.Millisecond), self.insert)
		self.writer("insert", testLegacyExportPause(10*time.Millisecond, 30*time.Millisecond), self.insert)
		self.writer("close", testLegacyExportPause(80*time.Millisecond, 200*time.Millisecond), self.close)
		self.writer("reap", func() time.Duration {
			pause := time.Duration(self.reapPause.Load())
			return pause + rand.N(pause)
		}, self.reap)
		self.writer("plan", testLegacyExportPause(150*time.Millisecond, 400*time.Millisecond), self.plan)
		self.writer("read", testLegacyExportPause(5*time.Millisecond, 20*time.Millisecond), func() bool { return self.read(known) })
		self.writer("read", testLegacyExportPause(5*time.Millisecond, 20*time.Millisecond), func() bool { return self.read(known) })
		self.writer("read later", testLegacyExportPause(5*time.Millisecond, 50*time.Millisecond), func() bool { return self.readLater(known) })
		ended := false
		end := func() {
			if !ended {
				ended = true
				close(self.stop)
				self.group.Wait()
			}
		}
		defer end()

		// batches small enough that the writers come between them
		self.settings.BatchRows = 60
		self.settings.TargetBatchDuration = time.Second
		self.settings.MaxRowsPerSecond = 1_500
		attempts := 0
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) {
			attempts = attempt
		}
		for _, step := range []string{"prepare", "capture", "keep", "check"} {
			self.must(step)
		}
		// the reaper rests before the swap, as the runbook has it; what is left
		// deletes now and then
		self.reapPause.Store(int64(250 * time.Millisecond))
		self.must("swap")
		swapAttempts := attempts
		time.Sleep(300 * time.Millisecond)
		self.must("verify", "drop", "finish")
		time.Sleep(200 * time.Millisecond)
		end()
		connect.AssertEqual(t, self.stepNow(), "")
		for _, failure := range self.failures {
			t.Errorf("%s", failure)
		}
		t.Logf("done %v, waited too long %v, slowest %v, the swap took %d attempts", self.done, self.busy, self.slowest, swapAttempts)
		for _, writer := range []string{"insert", "close", "reap", "plan", "read", "read later"} {
			if self.done[writer] == 0 {
				t.Errorf("no %s ended", writer)
			}
		}

		// every contract once, where it belongs, with what it held
		places := self.places()
		archivedIds, liveIds := []Id{}, []Id{}
		for id := range self.archived {
			archivedIds = append(archivedIds, id)
			if places[id] != (testLegacyExportPlace{archived: 1}) {
				t.Errorf("a settled contract %s is %+v", id, places[id])
			}
		}
		for id := range self.live {
			liveIds = append(liveIds, id)
			if places[id] != (testLegacyExportPlace{live: 1}) {
				t.Errorf("a live contract %s is %+v", id, places[id])
			}
		}
		for id := range self.gone {
			if places[id] != (testLegacyExportPlace{}) {
				t.Errorf("a canceled or zero-byte contract %s is %+v", id, places[id])
			}
		}
		connect.AssertEqual(t, len(places), len(self.archived)+len(self.live))
		for id, usage := range self.usage(archivedIds) {
			if usage != self.archived[id] {
				t.Errorf("the archived usage of %s is not its contract's", id)
			}
		}
		// every dependent row of a live contract, none of any other
		for table, rows := range map[string]string{"transfer_escrow": "= 1", "contract_close": "= 2", "contract_close_report": "IN (1, 2)"} {
			connect.AssertEqual(t, testLegacyExportQuery[int64](self.testLegacyExport, fmt.Sprintf(
				`SELECT count(*) FROM unnest($1::uuid[]) AS known (contract_id) WHERE NOT ((SELECT count(*) FROM %s AS dependent WHERE dependent.contract_id = known.contract_id) %s)`, table, rows), liveIds), int64(0))
		}
		for _, table := range ContractPartitionTables[1:] {
			connect.AssertEqual(t, testLegacyExportQuery[int64](self.testLegacyExport, fmt.Sprintf(
				`SELECT count(*) FROM %s AS dependent WHERE NOT EXISTS (SELECT 1 FROM transfer_contract AS contract WHERE contract.contract_id = dependent.contract_id)`, quoteIdentifier(table))), int64(0))
		}
		// what the closers wrote, all of it
		connect.AssertEqual(t, testLegacyExportQuery[int64](self.testLegacyExport, `
			SELECT count(*)
			FROM transfer_contract AS contract
			WHERE contract.contract_id = ANY($1) AND contract.outcome = 'settled' AND contract.provider_usage->>'byte_count' = '7'
				AND EXISTS (SELECT 1 FROM contract_close_report AS report WHERE report.contract_id = contract.contract_id AND report.party = 'destination' AND report.used_transfer_byte_count = 7)
				AND NOT EXISTS (SELECT 1 FROM transfer_escrow AS escrow WHERE escrow.contract_id = contract.contract_id AND (NOT escrow.settled OR escrow.settle_time < $2))`,
			self.settled, self.now), int64(len(self.settled)))
		connect.AssertEqual(t, len(self.settled)+len(self.open), opened)
		t.Logf("of %d open contracts %d were settled; of %d to reap %d were, one by one; %d payments were planned", opened, len(self.settled), churned, self.done["reap"], self.done["plan"])
	})
}

func (self *testLegacyExportRace) sweptOf(ids []Id) map[Id]bool {
	swept := map[Id]bool{}
	MaintenanceDb(self.ctx, func(conn PgConn) {
		result, err := conn.Query(self.ctx, `SELECT DISTINCT contract_id FROM transfer_escrow_sweep WHERE contract_id = ANY($1)`, ids)
		WithPgResult(result, err, func() {
			for result.Next() {
				var id Id
				Raise(result.Scan(&id))
				swept[id] = true
			}
		})
	})
	return swept
}

// The contracts of Main's legacy by the day of their mint before the cutover,
// in millions, on 2026-12-03 (its statistics' histogram).
var testLegacyExportHistogramMillions = []float64{132, 132, 133, 131, 130, 128, 127, 126, 120, 106, 90, 65}

// The whole export at scale with the default bounds, over the mint histogram of
// Main's legacy: what each step takes, and how long the swap holds its locks.
// Set CONTRACT_LEGACY_EXPORT_REHEARSAL to the number of contracts.
func TestContractLegacyExportRehearsal(t *testing.T) {
	count, _ := strconv.Atoi(os.Getenv("CONTRACT_LEGACY_EXPORT_REHEARSAL"))
	if count <= 0 {
		t.Skip("set CONTRACT_LEGACY_EXPORT_REHEARSAL to the number of contracts to rehearse with")
	}
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		start := time.Now()
		days := []time.Time{}
		weights, total := []float64{}, float64(0)
		for day := self.fromWeek; day.Before(self.cutover); day = day.Add(testLegacyExportDay) {
			before := int(self.cutover.Sub(day)/testLegacyExportDay) - 1
			weight := float64(40)
			if before < len(testLegacyExportHistogramMillions) {
				weight = testLegacyExportHistogramMillions[before]
			}
			days, weights, total = append(days, day), append(weights, weight), total+weight
		}
		contracts := 0
		for i, day := range days {
			rows := int(float64(count) * weights[i] / total)
			for at, left := day, rows; 0 < left; {
				take := min(left, 10_000)
				next := at.Add(time.Duration(float64(testLegacyExportDay) * float64(take) / float64(rows)))
				self.fill(at, next, take, "settled")
				at, left = next, left-take
			}
			contracts += rows
		}
		self.fill(self.fromWeek, self.cutover, max(1, contracts/100), "canceled")
		// kept: as many as Main may hold, of every kind that is found by an index
		kept := self.fill(self.fromWeek.Add(time.Hour), self.cutover.Add(-time.Hour), 200, "open")
		unsettled := self.fill(self.fromWeek.Add(time.Hour), self.cutover.Add(-time.Hour), 100, "settled")
		self.exec(`UPDATE transfer_escrow SET settled = false WHERE contract_id = ANY($1)`, unsettled)
		held := self.fill(self.fromWeek.Add(time.Hour), self.cutover.Add(-time.Hour), 400, "settled")
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = gen_random_uuid() WHERE contract_id = ANY($1)`, held)
		// paid and done: sweeps of payments that let their contracts go
		paid := self.fill(self.fromWeek.Add(time.Hour), self.cutover.Add(-time.Hour), 2_000, "settled")
		self.exec(`
			WITH paid AS (
				SELECT contract_id, gen_random_uuid() AS payment_id FROM transfer_escrow_sweep WHERE contract_id = ANY($1)
			), payment AS (
				INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time)
				SELECT payment_id, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, (now() AT TIME ZONE 'UTC') - interval '20 days' FROM paid
			)
			UPDATE transfer_escrow_sweep SET payment_id = paid.payment_id FROM paid WHERE transfer_escrow_sweep.contract_id = paid.contract_id`, paid)
		// the reaper's work of the first week before the export
		reaped := self.fill(self.fromWeek, self.fromWeek.Add(3*testLegacyExportDay), contracts/12, "settled")
		for _, table := range []string{"contract_close_report", "contract_close", "transfer_escrow", "transfer_escrow_sweep", "contract_extender", "transfer_contract"} {
			self.exec(fmt.Sprintf(`DELETE FROM %s WHERE contract_id = ANY($1)`, quoteIdentifier(table)), reaped)
		}
		for _, table := range ContractPartitionTables {
			self.exec("ANALYZE " + quoteIdentifier(ContractLegacyPartitionName(table)))
		}
		counts := map[string]int64{}
		for _, table := range ContractPartitionTables {
			counts[table] = testLegacyExportQuery[int64](self, "SELECT count(*) FROM "+quoteIdentifier(ContractLegacyPartitionName(table)))
		}
		t.Logf("made in %s: %v", time.Since(start).Round(time.Second), counts)
		usageSql := `
			SELECT count(*) || ' ' || coalesce(sum(hashtextextended(ROW(contract_id, outcome, close_time, provider_usage)::text, 0)::numeric), 0)
			FROM (
				SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE ` + ProviderUsageArchiveKeepsSql("transfer_contract") + `
				UNION ALL
				SELECT contract_id, outcome, close_time, provider_usage FROM st_provider_usage_archive
			) AS usage`
		usage := testLegacyExportQuery[string](self, usageSql)
		keptIds := append(append([]Id{}, kept...), unsettled...)
		for id := range (&testLegacyExportRace{testLegacyExport: self}).sweptOf(held) {
			keptIds = append(keptIds, id)
		}
		rowsOf := func() []string {
			lines := []string{}
			for _, table := range ContractPartitionTables {
				lines = append(lines, table+" "+testLegacyExportQuery[string](self, fmt.Sprintf(`SELECT count(*) || ' ' || coalesce(sum(hashtextextended(source::text, 0)::numeric), 0) FROM %s AS source WHERE contract_id = ANY($1)`, quoteIdentifier(table)), keptIds))
			}
			return lines
		}
		before := rowsOf()

		// the default bounds, but the database of a test is farther than edge-0
		settings := DefaultContractLegacyExportSettings()
		settings.FromWeek = self.fromWeek
		settings.DropWithinHorizon = true
		settings.SnAmendedFromEpoch = 5
		settings.SnMargin = 48 * time.Hour
		settings.Policy = &ContractLegacyExportPolicy{Now: self.now, PaymentDischargeTime: self.now.Add(-7 * testLegacyExportDay)}
		settings.MaxRoundTrip = 20 * time.Millisecond
		settings.SwapRetryWait = 2 * time.Second
		settings.LockRetryWait = time.Second
		settings.LockAttempts, settings.SwapAttempts = 60, 60
		settings.XidAgeMax, settings.MxidAgeMax, settings.DbXidAgeMax = 2_000_000_000, 2_000_000_000, 2_000_000_000
		settings.MaxTransactionAge = time.Hour
		settings.QuietTime = time.Second
		settings.Hooks = self.settings.Hooks
		settings.Logf = func(format string, args ...any) {
			t.Logf("  "+format, args...)
		}
		self.settings = settings
		sizes := func() string {
			return testLegacyExportQuery[string](self, `SELECT coalesce(string_agg(format('%s %s MiB', relname, (pg_total_relation_size(oid) / 1048576)), ', ' ORDER BY relname), '') FROM pg_class WHERE relnamespace = to_regnamespace('contract_legacy_export') AND relname LIKE 'st\_provider%' AND relkind = 'r'`)
		}
		for _, step := range []string{"prepare", "capture", "keep", "check", "swap", "verify", "drop", "finish"} {
			walBefore := testLegacyExportQuery[string](self, `SELECT pg_current_wal_lsn()::text`)
			start := time.Now()
			if err := self.run(step); err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			wal := testLegacyExportQuery[int64](self, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::text::pg_lsn)::bigint`, walBefore)
			t.Logf("%s: %s, %d MiB of WAL (the server's, every database's)", step, elapsed.Round(time.Millisecond), wal/(1<<20))
			if step == "capture" || step == "keep" {
				t.Logf("  staged: %s", sizes())
			}
		}
		connect.AssertEqual(t, testLegacyExportQuery[string](self, usageSql), usage)
		connect.AssertEqual(t, rowsOf(), before)
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM transfer_contract WHERE create_time < $1`, self.cutover.UTC()), int64(len(keptIds)))
		connect.AssertEqual(t, self.stepNow(), "")
	})
}
