// What the legacy export refuses (db_contract_legacy_export.go), against
// PostgreSQL: a partial capture, rows that differ, a payment hold, a missing SN
// floor, the horizon's boundary, shapes it cannot carry over, the space floor,
// the gates, locks, and an unconfirmed drop. Each refusal leaves the database as
// it was.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/connect/v2026"
)

// Expects err to be a refusal that says each of texts.
func (self *testLegacyExport) refused(name string, err error, texts ...string) {
	self.t.Helper()
	if err == nil {
		self.t.Fatalf("%s was not refused", name)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			self.t.Fatalf("%s: %q does not say %q", name, err, text)
		}
	}
}

// The gates are attested once, and an attempt at the locks may come an hour
// later. One that would start inside a closed window, or past the validator's
// idle time, ends the step; one beside a base backup waits. The undo of a swap is
// held by the same windows, validator, backups and long transactions, and an
// owner's go changes none of it.
func TestContractLegacyExportAttemptsKeepTheirGates(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		wednesday := self.settings.Hooks.Now
		payout := time.Date(2026, 12, 5, 22, 30, 0, 0, time.UTC)
		// the first attempt ends under its lock, and the next comes at at
		heldOff := func(at time.Time) {
			self.settings.Hooks.Now = wednesday
			self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
				self.settings.Hooks.Now = func() time.Time { return at }
				self.settings.Hooks.UnderLock = nil
				panic(&pgconn.PgError{Code: "55P03", Message: "held off"})
			}
		}
		for _, test := range []struct {
			at   time.Time
			idle time.Duration
			says string
		}{
			{payout, 400 * time.Hour, "weekly payout"},
			{time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC), 400 * time.Hour, "nightly deploy"},
			{time.Date(2026, 12, 2, 23, 45, 0, 0, time.UTC), 400 * time.Hour, "midnight"},
			{time.Date(2026, 12, 2, 12, 57, 1, 0, time.UTC), time.Hour, "idle time ends in 1m59s"},
			{time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC), time.Hour, "idle time ends in -"},
		} {
			heldOff(test.at)
			gates := self.gates()
			gates.ValidatorIdle = test.idle
			self.refused("a late attempt at "+test.at.String(), SwapContractLegacyExport(self.ctx, self.settings, gates), test.says)
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		}

		// a base backup that begins between the attempts
		backups := 0
		contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
			if 0 < backups {
				backups -= 1
				a.backups = 1
			}
			return a
		}
		waited := func() (count int) {
			for _, line := range self.logs {
				if strings.Contains(line, "waits: a backup or a replica") {
					count += 1
				}
			}
			return
		}
		// every line of an attempt that waited or failed
		attempts := func() (count int) {
			for _, line := range self.logs {
				if strings.Contains(line, "attempt ") && strings.Contains(line, "undo ") {
					count += 1
				}
			}
			return
		}
		// the last moment the validator leaves
		heldOff(time.Date(2026, 12, 2, 12, 57, 0, 0, time.UTC))
		underLock := self.settings.Hooks.UnderLock
		self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
			backups = 2
			underLock(ctx, tx, step)
		}
		self.must("swap")
		connect.AssertEqual(t, waited(), 2)
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		self.check(world, true)

		// the undo keeps to them, whether the owner's go is there or not
		for _, ownerGo := range []string{"", "undo it now"} {
			gates := self.gates()
			gates.OwnerGo = ownerGo
			gates.ValidatorIdle = 400 * time.Hour
			undo := func() error {
				return UndoContractLegacyExport(self.ctx, self.settings, gates)
			}
			heldOff(payout)
			self.refused("an undo's late attempt", undo(), "weekly payout")
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
			// inside the payout, beside a busy validator
			gates.ValidatorIdle = 0
			gates.At = payout
			self.settings.Hooks.Now = func() time.Time { return payout }
			self.refused("an undo inside the payout", undo(), "weekly payout", "validator is idle")
			self.settings.Hooks.Now = wednesday
			gates.At = wednesday().Add(-time.Minute)
			gates.ValidatorIdle = time.Hour
			// beside a base backup, and beside a long client transaction
			contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
				a.backups = 1
				return a
			}
			// they refuse it at once: no attempt at its locks is made or waited for
			tried := attempts()
			self.refused("an undo beside a base backup", undo(), "a backup or a replica")
			connect.AssertEqual(t, attempts(), tried)
			contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
				a.oldest = self.settings.MaxTransactionAge + time.Second
				return a
			}
			self.refused("an undo beside a long transaction", undo(), "client transaction")
			connect.AssertEqual(t, attempts(), tried)
			contractLegacyExportActivityObserved = nil
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		}
		// a base backup that begins after the undo's start holds its attempts
		backups = 0
		contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
			if 0 < backups {
				backups -= 1
				a.backups = 1
			}
			return a
		}
		before := waited()
		self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
			self.settings.Hooks.UnderLock = nil
			backups = 2
			panic(&pgconn.PgError{Code: "55P03", Message: "held off"})
		}
		self.must("undo")
		connect.AssertEqual(t, waited()-before, 2)
		contractLegacyExportActivityObserved = nil
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportCaptured)
		self.check(world, false)
		self.must("keep", "check", "swap", "verify")
		self.check(world, true)
	})
}

// A capture that stopped, or whose chain of batches is not whole, is never taken
// as complete: the run stays prepared, keep, check and swap refuse, and the next
// capture goes on where it stopped.
func TestContractLegacyExportPartialCaptureIsNeverComplete(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare")

		// a chain that ends short once every other one is whole
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "batch_archive" {
				self.settings.Hooks.Committed = nil
				self.exec(`DELETE FROM contract_legacy_export.batch WHERE (source, lower_id) IN (SELECT source, lower_id FROM contract_legacy_export.batch WHERE source = 'legacy' ORDER BY lower_id DESC LIMIT 1)`)
			}
		}
		self.refused("a capture whose chain ends short", self.run("capture"), "are captured to")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportPrepared)
		self.must("undo", "prepare")

		// paused by its duration, batch after batch
		pauses := 0
		for {
			batches := 0
			self.settings.MaxDuration = time.Hour
			self.settings.Hooks.Committed = func(step string, count int) {
				if strings.HasPrefix(step, "batch_") {
					if batches += 1; batches == 2 {
						self.settings.MaxDuration = time.Nanosecond
					}
				}
			}
			err := self.run("capture")
			if err == nil {
				break
			}
			var paused *ContractLegacyExportPaused
			if !errors.As(err, &paused) {
				t.Fatal(err)
			}
			pauses += 1
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportPrepared)
			self.refused("keep of a partial capture", self.run("keep"), "the run is at")
			self.refused("check of a partial capture", self.run("check"), "the run is at")
			self.refused("swap of a partial capture", self.run("swap"), "not checked")
		}
		if pauses < 3 {
			t.Fatalf("the capture paused %d times", pauses)
		}
		self.settings.Hooks.Committed = nil
		self.settings.MaxDuration = 0
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportCaptured)
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT sum(captured_rows)::bigint FROM contract_legacy_export.week`), int64(len(world.captured)+len(world.kept)-4))
		self.must("keep", "check")

		// a batch missing from the middle of a week's chain
		saved := `CREATE TABLE public.zz_saved AS SELECT * FROM contract_legacy_export.batch`
		self.exec(saved)
		self.exec(`DELETE FROM contract_legacy_export.batch WHERE (source, lower_id) IN (SELECT source, lower_id FROM contract_legacy_export.batch WHERE source = 'legacy' ORDER BY lower_id OFFSET 1 LIMIT 1)`)
		self.refused("check of a broken chain", self.run("check"), "break at")
		self.refused("capture over a broken chain", self.run("capture"), "break at")
		self.exec(`DELETE FROM contract_legacy_export.batch; INSERT INTO contract_legacy_export.batch SELECT * FROM public.zz_saved`)
		// the last batch of a chain missing: the chain is whole but short
		self.exec(`DELETE FROM contract_legacy_export.batch WHERE (source, lower_id) IN (SELECT source, lower_id FROM contract_legacy_export.batch WHERE source = 'archive' ORDER BY lower_id DESC LIMIT 1)`)
		self.refused("check of a short chain", self.run("check"), "are captured to")
		self.exec(`DELETE FROM contract_legacy_export.batch; INSERT INTO contract_legacy_export.batch SELECT * FROM public.zz_saved; DROP TABLE public.zz_saved`)
		self.must("check", "swap", "verify")
		self.check(world, true)
	})
}

// A staged row lost, added or changed, an archived row that differs from its
// captured copy, or a legacy row changed after the swap: each is found by its
// digest, and refuses the swap or the drop.
func TestContractLegacyExportChecksumMismatchRefuses(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		victim := world.captured[len(world.captured)/2]
		stage := testLegacyExportQuery[string](self, `SELECT 'contract_legacy_export.' || leaf FROM contract_legacy_export.week WHERE lower_id <= $1 AND $1 < upper_id`, victim)
		old := strings.Replace(stage, contractLegacyExportSchema, contractLegacyExportOldSchema, 1)

		for name, tamper := range map[string][2]string{
			"changed": {
				fmt.Sprintf(`UPDATE %s SET provider_usage = provider_usage || '{"byte_count": -1}' WHERE contract_id = $1`, stage),
				fmt.Sprintf(`UPDATE %[1]s AS staged SET provider_usage = live.provider_usage FROM transfer_contract AS live WHERE live.contract_id = staged.contract_id AND staged.contract_id = $1`, stage),
			},
			"lost": {
				fmt.Sprintf(`DELETE FROM %s WHERE contract_id = $1`, stage),
				fmt.Sprintf(`INSERT INTO %s SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE contract_id = $1`, stage),
			},
			"added": {
				fmt.Sprintf(`INSERT INTO %s SELECT (substr(contract_id::text, 1, 24) || '000000000001')::uuid, outcome, close_time, provider_usage FROM %s WHERE contract_id = $1`, stage, stage),
				fmt.Sprintf(`DELETE FROM %s WHERE contract_id = (substr($1::uuid::text, 1, 24) || '000000000001')::uuid`, stage),
			},
		} {
			self.exec(tamper[0], victim)
			self.refused("check with a staged row "+name, self.run("check"), "holds")
			self.exec(tamper[1], victim)
			self.must("check")
		}

		// a kept contract staged again, with its week's record: the records agree,
		// and only the swap's own check sees that it would be live and archived
		kept := world.kept["payment_hold"]
		keptStage := testLegacyExportQuery[string](self, `SELECT 'contract_legacy_export.' || leaf FROM contract_legacy_export.week WHERE lower_id <= $1 AND $1 < upper_id`, kept)
		again := func(sign string, change string) {
			self.exec(fmt.Sprintf(`WITH changed AS (%s) UPDATE contract_legacy_export.week SET captured_rows = captured_rows %[2]s 1, captured_digest = captured_digest %[2]s (SELECT %[3]s FROM changed) WHERE 'contract_legacy_export.' || leaf = '%[4]s'`,
				change, sign, contractLegacyExportArchiveDigestSql("changed"), keptStage), kept)
		}
		again("+", fmt.Sprintf(`INSERT INTO %s SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE contract_id = $1 RETURNING contract_id, outcome, close_time, provider_usage`, keptStage))
		plan, _, err := contractLegacyExportPlanOfRun(self.ctx, "test", self.settings)
		if err != nil {
			t.Fatal(err)
		}
		_, changes, err := plan.rehearseLocked(self.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(changes, func(change string) bool { return strings.Contains(change, "kept contracts are staged") }) {
			t.Errorf("a kept contract that is staged is not seen: %v", changes)
		}
		// the swap takes it out before it goes on
		self.must("check")
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, fmt.Sprintf(`SELECT count(*) FROM %s WHERE contract_id = $1`, keptStage), kept), int64(0))

		// a row changed in the detached legacy after the swap: the archive no
		// longer holds what it holds
		self.must("swap")
		if err := testArchiveExec(self.ctx, fmt.Sprintf(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET reap_time = now() WHERE contract_id = '%s'`, victim)); err == nil || !strings.Contains(err.Error(), "is detached") {
			t.Fatalf("a detached leaf takes a write: %v", err)
		}
		for _, name := range []string{"transfer_contract_legacy", strings.TrimPrefix(old, contractLegacyExportOldSchema+".")} {
			// past the freeze, as no writer goes
			self.exec(fmt.Sprintf(`ALTER TABLE contract_legacy_export_old.%s DISABLE TRIGGER contract_legacy_export_frozen`, name))
		}
		self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET provider_usage = provider_usage || '{"byte_count": -1}' WHERE contract_id = $1`, victim)
		if err := self.run("verify"); !errors.Is(err, errContractLegacyExportMismatch) {
			t.Fatalf("verify over a changed row: %v", err)
		}
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		self.refused("drop of an unverified table", DropContractLegacyExport(self.ctx, self.settings, self.gates(), ContractLegacyExportDrop{
			Table: "contract_legacy_export_old.transfer_contract_legacy", ConfirmTable: "contract_legacy_export_old.transfer_contract_legacy", ConfirmRows: 1,
		}), "not verified")
		self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy AS old SET provider_usage = archived.provider_usage FROM st_provider_usage_archive AS archived WHERE archived.contract_id = old.contract_id AND old.contract_id = $1`, victim)

		// an archived row lost from the replaced leaf's replacement: the replaced
		// leaf still holds it
		extra := NewId()
		copy(extra[:6], victim[:6])
		self.exec(fmt.Sprintf(`INSERT INTO %s SELECT $2, outcome, close_time, provider_usage FROM st_provider_usage_archive WHERE contract_id = $1`, old), victim, extra)
		if err := self.run("verify"); !errors.Is(err, errContractLegacyExportMismatch) {
			t.Fatalf("verify with a row the replacement lacks: %v", err)
		}
		self.exec(fmt.Sprintf(`DELETE FROM %s WHERE contract_id = $1`, old), extra)

		// a contract that is neither kept nor terminal in the detached legacy, in a
		// window read before or not
		self.exec(`DELETE FROM contract_legacy_export.tally`)
		self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET outcome = NULL WHERE contract_id = $1`, world.gone[0])
		if err := self.run("verify"); !errors.Is(err, errContractLegacyExportMismatch) {
			t.Fatalf("verify with a contract without an outcome: %v", err)
		}
		self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET outcome = 'canceled' WHERE contract_id = $1`, world.gone[0])

		// of an outcome nothing archives, so no digest tells: closed inside the keep
		// time, never closed, or minted below the captured weeks, and not kept
		closed := testLegacyExportQuery[time.Time](self, `SELECT close_time FROM contract_legacy_export_old.transfer_contract_legacy WHERE contract_id = $1`, world.gone[0])
		for name, closeTime := range map[string]any{"closed inside the keep time": self.now.Add(-testLegacyExportDay).UTC(), "never closed": nil} {
			self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET close_time = $2 WHERE contract_id = $1`, world.gone[0], closeTime)
			self.exec(`DELETE FROM contract_legacy_export.tally`)
			err := self.run("verify")
			self.refused("verify with a contract "+name, err, "are not kept")
			if !errors.Is(err, errContractLegacyExportMismatch) {
				t.Fatal(err)
			}
		}
		self.exec(`UPDATE contract_legacy_export_old.transfer_contract_legacy SET close_time = $2 WHERE contract_id = $1`, world.gone[0], closed)
		below := NewId()
		floor := ContractIdFloor(self.fromWeek.Add(-time.Hour))
		copy(below[:6], floor[:6])
		self.exec(`INSERT INTO contract_legacy_export_old.transfer_contract_legacy (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time, close_time, outcome)
			SELECT $2, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time, close_time, outcome FROM contract_legacy_export_old.transfer_contract_legacy WHERE contract_id = $1`, world.gone[0], below)
		self.exec(`DELETE FROM contract_legacy_export.tally`)
		self.refused("verify with a contract below the captured weeks", self.run("verify"), "below the captured weeks are not kept")
		self.exec(`DELETE FROM contract_legacy_export_old.transfer_contract_legacy WHERE contract_id = $1`, below)
		// fewer kept contracts than the kept leaf took
		self.exec(`UPDATE contract_legacy_export.keep_table SET row_count = row_count + 1 WHERE table_name = 'transfer_contract'`)
		self.exec(`DELETE FROM contract_legacy_export.tally`)
		self.refused("verify with a kept contract the detached legacy lacks", self.run("verify"), "the kept leaf took")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		self.exec(`UPDATE contract_legacy_export.keep_table SET row_count = row_count - 1 WHERE table_name = 'transfer_contract'`)
		self.must("verify", "drop", "finish")
		self.check(world, true)
	})
}

// A contract live and archived at once, whoever archived it, refuses the capture
// and the log: the swap would leave it twice. The archive's guard admits an
// exact copy of a live contract, so only the export's own check finds it.
func TestContractLegacyExportLiveAndArchivedRefuses(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		archive := func(id Id) {
			self.exec(`INSERT INTO st_provider_usage_archive SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE contract_id = $1`, id)
		}
		self.must("prepare", "capture", "keep", "check")
		// archived while it is live, after the capture
		archive(world.captured[3])
		for _, step := range []string{"capture", "check", "swap"} {
			if err := self.run(step); !errors.Is(err, errContractLegacyExportLiveAndArchived) {
				t.Fatalf("%s beside a contract live and archived at once: %v", step, err)
			}
		}
		self.must("undo")
		// archived while it is live, before the capture
		self.must("prepare")
		if err := self.run("capture"); !errors.Is(err, errContractLegacyExportLiveAndArchived) {
			t.Fatalf("a contract live and archived at once was captured: %v", err)
		}
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportPrepared)
		self.must("undo")
		// the reaper's own order: deleted and archived in one transaction
		self.exec(`ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_archive_capture`)
		testReapContract(t, self.ctx, world.captured[3])
		self.exec(`ALTER TABLE transfer_contract ENABLE TRIGGER transfer_contract_usage_archive_capture`)
		world.reaped = append(world.reaped, world.captured[3])
		world.captured = slices.Delete(world.captured, 3, 4)

		// captured, then reaped, and its two copies differ: found in the log, and in
		// the week's own leaf
		stageOf := func(id Id) string {
			return testLegacyExportQuery[string](self, `SELECT 'contract_legacy_export.' || leaf FROM contract_legacy_export.week WHERE lower_id <= $1 AND $1 < upper_id`, id)
		}
		reaped := func(i int) Id {
			id := world.captured[i]
			testReapContract(t, self.ctx, id)
			world.captured = slices.Delete(world.captured, i, i+1)
			world.reaped = append(world.reaped, id)
			return id
		}
		self.must("prepare")
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "batch_archive" {
				panic(fmt.Errorf("%w before the merge's end", errTestLegacyExportKilled))
			}
		}
		killedAt := func(source string) int64 {
			return testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export.batch WHERE source = $1`, source)
		}
		if err := self.attempt("capture"); !errors.Is(err, errTestLegacyExportKilled) {
			t.Fatal(err)
		}
		self.settings.Hooks.Committed = nil
		connect.AssertEqual(t, killedAt("archive"), int64(1))
		// its week's leaf is not merged past the first batch
		late := reaped(len(world.captured) - 60)
		self.exec(fmt.Sprintf(`UPDATE %s SET provider_usage = provider_usage || '{"byte_count": -1}' WHERE contract_id = $1`, stageOf(late)), late)
		self.refused("a merge of a row that differs", self.run("capture"), "the archive rows of", "differ from their captured copies")
		self.exec(fmt.Sprintf(`UPDATE %s AS staged SET provider_usage = archived.provider_usage FROM st_provider_usage_archive AS archived WHERE archived.contract_id = staged.contract_id AND staged.contract_id = $1`, stageOf(late)), late)
		self.must("capture", "keep")
		logged := reaped(9)
		self.exec(fmt.Sprintf(`UPDATE %s SET provider_usage = provider_usage || '{"byte_count": -1}' WHERE contract_id = $1`, stageOf(logged)), logged)
		self.refused("a logged row that differs", self.run("check"), "differ from their captured copies")
		self.exec(fmt.Sprintf(`UPDATE %s AS staged SET provider_usage = archived.provider_usage FROM st_provider_usage_archive AS archived WHERE archived.contract_id = staged.contract_id AND staged.contract_id = $1`, stageOf(logged)), logged)
		// a log entry that names no archived row
		self.exec(`INSERT INTO contract_legacy_export.archive_log (contract_id, leaf) SELECT $1, min(leaf) FROM contract_legacy_export.week`, NewId())
		self.refused("a log entry without its archived row", self.run("check"), "2 rows logged on", "name 1 archived rows")
		self.must("undo")
		self.must("prepare", "capture", "keep", "check", "swap", "verify")
		self.check(world, true)
	})
}

// A payment that takes hold of a captured contract after the keep selection
// keeps the contract: the swap finds it, keeps it and leaves it out of the
// archive. One under the lock refuses that attempt, and the next keeps it. More
// held contracts than the bound refuse the export.
func TestContractLegacyExportPaymentHoldKeeps(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		paymentOf := func(contractId Id) {
			paymentId := NewId()
			self.exec(`INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, canceled) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', false, false)`, paymentId)
			self.exec(`UPDATE transfer_escrow_sweep SET payment_id = $2 WHERE contract_id = $1`, contractId, paymentId)
		}
		withSweep := func(skip int) (id Id) {
			return testLegacyExportQuery[Id](self, `SELECT contract_id FROM transfer_escrow_sweep WHERE contract_id = ANY($1::uuid[]) ORDER BY contract_id OFFSET $2 LIMIT 1`, world.captured[:200], skip)
		}
		self.must("prepare", "capture", "keep", "check")
		// after the check, before the swap
		early := withSweep(10)
		paymentOf(early)
		// between the swap's rehearsal and its lock, once
		late := withSweep(40)
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) {
			if late != (Id{}) {
				paymentOf(late)
				late = Id{}
			}
		}
		lateId := late
		self.must("swap")
		self.settings.Hooks.BeforeLock = nil
		for name, id := range map[string]Id{"held before the swap": early, "held under it": lateId} {
			world.captured = slices.DeleteFunc(world.captured, func(captured Id) bool { return captured == id })
			world.kept[name] = id
			world.keptRows[id] = testContractRows(t, self.ctx, id)
			if len(world.keptRows[id]) == 0 {
				t.Errorf("the %s contract has no rows", name)
			}
		}
		self.must("verify")
		self.check(world, true)
		connect.AssertEqual(t, testLegacyExportQuery[string](self, `SELECT reason FROM contract_legacy_export.keep_contract WHERE contract_id = $1`, lateId), "payment_hold")
		// the bound: one contract fewer than the kept refuses, at the keep step (the
		// contracts below the first week are only counted before the capture)
		self.must("undo", "undo")
		self.settings.MaxKeepContracts = int64(len(world.kept) - 1)
		self.must("prepare", "capture")
		self.refused("more kept than the bound", self.run("keep"), "contracts to keep")
		self.must("undo")
		self.settings.MaxKeepContracts = int64(len(world.kept))
		self.must("prepare")
	})
}

// The payment rule reads the payments first and then only the sweeps of those
// that hold a contract. The index entries of sweeps the reaper deleted, which
// no vacuum has removed, are never read. On Main on 2026-12-04 the rescan had
// deleted the sweeps of two completed payments, tens of millions, and the walk
// of the sweep index's distinct payments read every one of their entries and
// ran past its 60 s bound. Here an open snapshot keeps the deleted sweeps'
// entries, so the old walk read each of them; the rule reads none.
func TestContractLegacyExportPaymentRuleSkipsDeletedSweeps(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		const deleted = 2000
		ids := self.fill(self.fromWeek.Add(2*time.Hour), self.cutover.Add(-2*time.Hour), deleted, "settled")
		paymentId := NewId()
		self.exec(`INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time, canceled) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, now() AT TIME ZONE 'UTC' - interval '60 days', false)`, paymentId)
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = $2 WHERE contract_id = ANY($1::uuid[])`, ids, paymentId)
		swept := testLegacyExportQuery[int64](self, `SELECT count(*) FROM transfer_escrow_sweep WHERE payment_id = $1`, paymentId)
		if swept < deleted/4 {
			t.Fatalf("only %d sweeps for %d contracts", swept, deleted)
		}
		// a snapshot from before the deletes keeps their index entries
		holding := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- partitionRegistryRun(func() {
				MaintenanceTx(self.ctx, func(tx PgTx) {
					var one int64
					Raise(tx.QueryRow(self.ctx, `SELECT count(*) FROM transfer_escrow_sweep WHERE payment_id = $1`, paymentId).Scan(&one))
					close(holding)
					<-release
				}, pgx.RepeatableRead, OptNoRetry())
			})
		}()
		<-holding
		self.exec(`DELETE FROM transfer_escrow_sweep WHERE payment_id = $1`, paymentId)
		inputs, err := ReadContractLegacyExportInputs(self.ctx)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := newContractLegacyExportPlan("test", self.settings, inputs)
		if err != nil {
			t.Fatal(err)
		}
		var rule *contractLegacyExportKeepRule
		for _, candidate := range plan.keepRules() {
			if candidate.name == "payment" {
				rule = &candidate
			}
		}
		if rule == nil {
			t.Fatal("no payment rule")
		}
		var fetched int64
		Tx(self.ctx, func(tx PgTx) {
			setContractLegacyExportKeepPlan(self.ctx, tx)
			var before, after int64
			// index entries the scans of the sweeps' indexes returned, deleted or not
			const read = `SELECT coalesce(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)::bigint FROM pg_index WHERE indrelid = 'public.transfer_escrow_sweep_legacy'::regclass`
			Raise(tx.QueryRow(self.ctx, read).Scan(&before))
			queryContractLegacyExportKept(self.ctx, tx, rule.sql, rule.args...)
			Raise(tx.QueryRow(self.ctx, read).Scan(&after))
			fetched = after - before
		}, TxReadCommitted, OptNoRetry())
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if swept/4 <= fetched {
			t.Fatalf("the payment rule read %d index entries of the sweeps for %d deleted sweeps of a payment that holds nothing", fetched, swept)
		}
		// and the selection still keeps what it kept
		self.must("prepare", "capture", "keep", "check")
	})
}

// The keep rules that join a list to the sweeps, the gaps between payments
// and the block windows, read the sweeps' index once per item and never walk
// the leaf. As a plain join under a small LIMIT, the planner walked every sweep
// in contract order instead and tested it against every item (Main,
// 2026-12-04: 569M sweeps, past the statement bound). The rules still find
// what they keep.
func TestContractLegacyExportKeepJoinsProbeTheSweeps(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		const filled = 4000
		ids := self.fill(self.fromWeek.Add(2*time.Hour), self.cutover.Add(-2*time.Hour), filled, "settled")
		// three payments done long ago, and an id between the first two that
		// has no row
		var ordered []Id
		Tx(self.ctx, func(tx PgTx) {
			ordered = nil
			result, err := tx.Query(self.ctx, `SELECT id FROM unnest($1::uuid[]) AS id ORDER BY id`, []Id{NewId(), NewId(), NewId(), NewId()})
			WithPgResult(result, err, func() {
				for result.Next() {
					var id Id
					Raise(result.Scan(&id))
					ordered = append(ordered, id)
				}
			})
		})
		missingPaymentId := ordered[1]
		for _, paymentId := range []Id{ordered[0], ordered[2], ordered[3]} {
			self.exec(`INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time, canceled) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, now() AT TIME ZONE 'UTC' - interval '60 days', false)`, paymentId)
		}
		// the sweeps of the first half are the payments'; of the second half,
		// one names the missing payment, one is in a block window, the rest are
		// unpaid
		half := len(ids) / 2
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = ($2::uuid[])[1 + get_byte(uuid_send(contract_id), 15) % 3] WHERE contract_id = ANY($1::uuid[])`, ids[:half], []Id{ordered[0], ordered[2], ordered[3]})
		unpaid := testLegacyExportQuery[[]Id](self, `SELECT array_agg(contract_id ORDER BY contract_id) FROM transfer_escrow_sweep WHERE contract_id = ANY($1::uuid[])`, ids[half:])
		if len(unpaid) < 2 {
			t.Fatalf("only %d sweeps in the second half", len(unpaid))
		}
		missing, block := unpaid[0], unpaid[1]
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = $2 WHERE contract_id = $1`, missing, missingPaymentId)
		// in the block window of the populated world
		blockStart := self.settings.Policy.BlockPointsWindowStarts[0]
		self.exec(`UPDATE transfer_escrow_sweep SET sweep_time = $2 WHERE contract_id = $1`, block, blockStart.Add(20*time.Second).UTC())
		swept := testLegacyExportQuery[int64](self, `SELECT count(*) FROM ONLY transfer_escrow_sweep_legacy`)
		if swept < filled/4 {
			t.Fatalf("only %d sweeps for %d contracts", swept, filled)
		}
		self.exec(`ANALYZE transfer_escrow_sweep_legacy`)
		self.analyze()
		inputs, err := ReadContractLegacyExportInputs(self.ctx)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := newContractLegacyExportPlan("test", self.settings, inputs)
		if err != nil {
			t.Fatal(err)
		}
		var blockRule *contractLegacyExportKeepRule
		for _, candidate := range plan.keepRules() {
			if candidate.name == "block_points" {
				blockRule = &candidate
			}
		}
		if blockRule == nil {
			t.Fatal("no block_points rule")
		}
		// a bound far under the matches the planner expects: Main's is 20,000
		// against an estimate of 161M
		const bound = 10
		var missingKept, blockKept []contractLegacyExportKeptContract
		var missingRead, blockRead int64
		Tx(self.ctx, func(tx PgTx) {
			setContractLegacyExportKeepPlan(self.ctx, tx)
			// index entries the scans of the sweeps' indexes returned
			read := func() (count int64) {
				Raise(tx.QueryRow(self.ctx, `SELECT coalesce(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)::bigint FROM pg_index WHERE indrelid = 'public.transfer_escrow_sweep_legacy'::regclass`).Scan(&count))
				return
			}
			before := read()
			plan.missingPaymentsIn(self.ctx, func(sql string, args ...any) []contractLegacyExportKeptContract {
				kept := queryContractLegacyExportKept(self.ctx, tx, contractLegacyExportBoundedSql(sql, bound), args...)
				missingKept = append(missingKept, kept...)
				return kept
			}, func(previous *Id) []Id {
				return queryContractLegacyExportPaymentIds(self.ctx, tx, previous)
			})
			middle := read()
			blockKept = queryContractLegacyExportKept(self.ctx, tx, contractLegacyExportBoundedSql(blockRule.sql, bound), blockRule.args...)
			missingRead, blockRead = middle-before, read()-middle
		}, TxReadCommitted, OptNoRetry())
		// these, and the populated world's own
		keptIds := func(kept []contractLegacyExportKeptContract, reason string) (ids []Id) {
			for _, contract := range kept {
				connect.AssertEqual(t, contract.reason, reason)
				ids = append(ids, contract.contractId)
			}
			slices.SortFunc(ids, func(a Id, b Id) int { return a.Cmp(b) })
			return
		}
		sorted := func(ids ...Id) []Id {
			slices.SortFunc(ids, func(a Id, b Id) int { return a.Cmp(b) })
			return ids
		}
		connect.AssertEqual(t, keptIds(missingKept, "payment_incomplete"), sorted(missing, world.kept["payment_incomplete"]))
		connect.AssertEqual(t, keptIds(blockKept, "block_points"), sorted(block, world.kept["block_points"]))
		if swept/4 <= missingRead {
			t.Fatalf("the missing payment rule read %d index entries of %d sweeps", missingRead, swept)
		}
		if swept/4 <= blockRead {
			t.Fatalf("the block points rule read %d index entries of %d sweeps", blockRead, swept)
		}
		// and the steps keep both
		self.must("prepare", "capture", "keep", "check", "swap")
		places := self.places()
		connect.AssertEqual(t, places[missing], testLegacyExportPlace{live: 1})
		connect.AssertEqual(t, places[block], testLegacyExportPlace{live: 1})
	})
}

// The checks under the swap's locks read the payments only through the
// payment log: a sweep given a payment with no row, and a payment made pending
// again, after the payment rules' full read are both seen, and the payments
// are not read whole under the locks (Main: 621k of them, past the bound the
// locks are held for checks). Check and swap keep both contracts.
func TestContractLegacyExportSwapReadsPaymentsByTheLog(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		const filled = 6000
		ids := self.fill(self.fromWeek.Add(2*time.Hour), self.cutover.Add(-2*time.Hour), filled, "settled")
		// a payment done long ago for each sweep of the first half
		self.exec(`
			WITH paid AS (
				SELECT contract_id, gen_random_uuid() AS payment_id FROM transfer_escrow_sweep WHERE contract_id = ANY($1)
			), payment AS (
				INSERT INTO account_payment (payment_id, payment_plan_id, wallet_id, network_id, payout_byte_count, payout_nano_cents, subsidy_payout_nano_cents, min_sweep_time, completed, complete_time, canceled)
				SELECT payment_id, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 0, 0, 0, now() AT TIME ZONE 'UTC', true, (now() AT TIME ZONE 'UTC') - interval '60 days', false FROM paid
			)
			UPDATE transfer_escrow_sweep SET payment_id = paid.payment_id FROM paid WHERE transfer_escrow_sweep.contract_id = paid.contract_id`, ids[:filled/2])
		payments := testLegacyExportQuery[int64](self, `SELECT count(*) FROM account_payment`)
		if payments < filled/8 {
			t.Fatalf("only %d payments", payments)
		}
		self.analyze()
		self.must("prepare", "capture", "keep", "check")
		plan, _, err := contractLegacyExportPlanOfRun(self.ctx, "test", self.settings)
		if err != nil {
			t.Fatal(err)
		}
		missing, err := plan.paymentPass(self.ctx, "test")
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, missing, []string(nil))
		notKept := `
			SELECT sweep.contract_id FROM transfer_escrow_sweep AS sweep
			WHERE sweep.contract_id = ANY($1) AND NOT EXISTS (SELECT 1 FROM contract_legacy_export.keep_contract AS kept WHERE kept.contract_id = sweep.contract_id)
			ORDER BY sweep.contract_id LIMIT 1`
		// after the full read: a sweep given a payment with no row, and a payment
		// made pending again
		late := testLegacyExportQuery[Id](self, notKept, ids[filled/2:])
		self.exec(`UPDATE transfer_escrow_sweep SET payment_id = gen_random_uuid() WHERE contract_id = $1`, late)
		pending := testLegacyExportQuery[Id](self, notKept, ids[:filled/2])
		self.exec(`UPDATE account_payment SET completed = false, complete_time = NULL WHERE payment_id = (SELECT payment_id FROM transfer_escrow_sweep WHERE contract_id = $1)`, pending)
		var changes []string
		var read int64
		Tx(self.ctx, func(tx PgTx) {
			// the payments' rows and index entries read
			const readSql = `SELECT (pg_stat_get_xact_tuples_returned('public.account_payment'::regclass) + pg_stat_get_xact_tuples_fetched('public.account_payment'::regclass) + coalesce((SELECT sum(pg_stat_get_xact_tuples_returned(indexrelid)) FROM pg_index WHERE indrelid = 'public.account_payment'::regclass), 0))::bigint`
			var before, after int64
			Raise(tx.QueryRow(self.ctx, readSql).Scan(&before))
			changes = plan.lockedProblems(self.ctx, tx)
			Raise(tx.QueryRow(self.ctx, readSql).Scan(&after))
			read = after - before
		}, TxReadCommitted, OptNoRetry())
		for contract, reason := range map[Id]string{late: "payment_incomplete", pending: "payment_hold"} {
			if !slices.Contains(changes, fmt.Sprintf("%s is to be kept (%s) and is not in the keep set", contract, reason)) {
				t.Errorf("%s (%s) is not seen under the locks: %v", contract, reason, changes)
			}
		}
		if payments/4 <= read {
			t.Fatalf("the checks under the locks read %d rows and index entries of %d payments", read, payments)
		}
		// without the log, check refuses; keep makes it again
		self.exec(fmt.Sprintf(`DROP TRIGGER %s ON public.account_payment`, contractLegacyExportLogTrigger))
		self.refused("check without the payment log", self.run("check"), "the payment log is not in place")
		// check and swap keep both, and the swap takes the payments' trigger away
		self.must("keep", "check", "swap")
		places := self.places()
		connect.AssertEqual(t, places[late], testLegacyExportPlace{live: 1})
		connect.AssertEqual(t, places[pending], testLegacyExportPlace{live: 1})
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.account_payment'::regclass AND tgname = $1`, contractLegacyExportLogTrigger), int64(0))
	})
}

// A capture batch reads the legacy's key over a window of mint time at most:
// the key can hold the reaper's deletes that no vacuum has removed, which a
// count of rows does not bound (Main, 2026-12-04 19:32Z: batches of w20261116
// down to 1,000 rows each ran past the statement bound, the first batch's walk
// crossing about 50M of them). The capture still takes every live row.
func TestContractLegacyExportCaptureCrossesTheReapersDeletes(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		// the reaper's deletes over four days at the start of the first week,
		// and live contracts after them
		const deleted = 2000
		reaped := self.fill(self.fromWeek.Add(30*time.Minute), self.fromWeek.Add(4*testLegacyExportDay), deleted, "settled")
		live := self.fill(self.fromWeek.Add(4*testLegacyExportDay+time.Hour), self.fromWeek.Add(5*testLegacyExportDay), 50, "settled")
		self.analyze()
		self.must("prepare")
		// a snapshot from before the deletes keeps their index entries
		holding := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- partitionRegistryRun(func() {
				MaintenanceTx(self.ctx, func(tx PgTx) {
					var one int64
					Raise(tx.QueryRow(self.ctx, `SELECT 1`).Scan(&one))
					close(holding)
					<-release
				}, pgx.RepeatableRead, OptNoRetry())
			})
		}()
		<-holding
		for _, table := range []string{"contract_close_report", "contract_close", "transfer_escrow", "transfer_escrow_sweep", "contract_extender", "transfer_contract"} {
			self.exec(fmt.Sprintf(`DELETE FROM %s WHERE contract_id = ANY($1)`, quoteIdentifier(table)), reaped)
		}
		err := self.run("capture")
		close(release)
		if holdErr := <-done; holdErr != nil {
			t.Fatal(holdErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		// a batch's walk of the key and its read cover its id range: the most
		// deleted contracts one range held
		most := testLegacyExportQuery[int64](self, `
			SELECT coalesce(max(spanned), 0)::bigint FROM (
				SELECT count(reaped.id) AS spanned
				FROM contract_legacy_export.batch AS batch
				LEFT JOIN unnest($1::uuid[]) AS reaped (id) ON batch.lower_id <= reaped.id AND reaped.id < batch.upper_id
				WHERE batch.source = 'legacy'
				GROUP BY batch.lower_id
			) AS batches`, reaped)
		if deleted/4 <= most {
			t.Fatalf("a batch's range held %d of %d deleted contracts", most, deleted)
		}
		// every live contract is captured
		self.must("keep", "check", "swap", "verify")
		places := self.places()
		for _, id := range live {
			connect.AssertEqual(t, places[id], testLegacyExportPlace{archived: 1})
		}
	})
}

// A settled contract of exactly zero bytes is archived by nobody: the capture
// trigger skips it at its delete (ProviderUsageArchiveKeepsSql), and the export
// leaves it out. The export once staged it by its outcome alone. Deleted
// between its capture and the swap, it then came into the archive with no
// contract and no archived row behind it, and verify refused the export at
// every run (here "holds 21 rows, not the 18 rows", by the three deleted in
// between). One with a provider-work reservation is archived by both, once.
func TestContractLegacyExportLeavesOutWhatTheTriggerDoesNotArchive(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		// each in an hour of its own, away from the world's
		zeroByte := self.fill(self.fromWeek.Add(50*time.Hour+10*time.Minute), self.fromWeek.Add(56*time.Hour), 6, "zero_byte")
		world.gone = append(world.gone, zeroByte...)
		reserved := self.fill(self.fromWeek.Add(57*time.Hour), self.fromWeek.Add(59*time.Hour), 2, "zero_byte")
		self.exec(`
			INSERT INTO provider_work_reservation_original (contract_id, source_id, source_sequence, destination_id, destination_sequence, receipt_hash, original)
			SELECT contract_id, gen_random_uuid(), 1, gen_random_uuid(), 1, sha256(convert_to(contract_id::text, 'UTF8')), '\x01'
			FROM unnest($1::uuid[]) AS reserved (contract_id)`, reserved)
		world.captured = append(world.captured, reserved[0])
		reap := func(id Id) {
			world.gone = slices.DeleteFunc(world.gone, func(gone Id) bool { return gone == id })
			testReapContract(t, self.ctx, id)
		}
		self.analyze()
		self.must("prepare")
		reap(zeroByte[0])
		self.must("capture")
		// the first the capture has passed, the others at each step after it
		reap(zeroByte[1])
		testReapContract(t, self.ctx, reserved[1])
		world.reaped = append(world.reaped, reserved[1])
		self.must("keep")
		reap(zeroByte[2])
		self.must("check")
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) {
			if attempt == 1 {
				reap(zeroByte[3])
			}
		}
		self.must("swap")
		self.settings.Hooks.BeforeLock = nil
		self.check(world, true)
		self.must("verify", "drop", "finish")
		self.check(world, true)
		places := self.places()
		for _, id := range zeroByte {
			connect.AssertEqual(t, places[id], testLegacyExportPlace{})
		}
	})
}

// A run that verify refuses for good is undone with nothing lost. This is the
// state the export's former rule left: a zero-byte contract staged by its
// outcome and deleted before the swap. The first undo takes the swap back, with
// what was archived since; the second removes the captured rows, the stray one
// with them. A new run then goes to its end.
func TestContractLegacyExportUndoesARunThatVerifyRefuses(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		before := self.shape()
		stray := world.gone[len(world.gone)-1]
		self.must("prepare", "capture")
		// staged with its week's record, as the former capture did
		leaf := testLegacyExportQuery[string](self, `SELECT leaf FROM contract_legacy_export.week WHERE lower_id <= $1 AND $1 < upper_id`, stray)
		self.exec(fmt.Sprintf(`
			WITH staged AS (
				INSERT INTO contract_legacy_export.%[1]s SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE contract_id = $1
				RETURNING contract_id, outcome, close_time, provider_usage
			)
			UPDATE contract_legacy_export.week SET captured_rows = captured_rows + 1, captured_digest = captured_digest + (SELECT %[2]s FROM staged) WHERE leaf = '%[1]s'`,
			leaf, contractLegacyExportArchiveDigestSql("staged")), stray)
		world.gone = world.gone[:len(world.gone)-1]
		testReapContract(t, self.ctx, stray)
		self.must("keep", "check", "swap")
		connect.AssertEqual(t, self.places()[stray], testLegacyExportPlace{archived: 1})
		for range 2 {
			if err := self.run("verify"); !errors.Is(err, errContractLegacyExportMismatch) {
				t.Fatalf("verify over a row with no contract behind it: %v", err)
			}
		}
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		// archived while the run is blocked
		blocked := world.kept["payment_hold"]
		testReapContract(t, self.ctx, blocked)
		delete(world.kept, "payment_hold")
		world.reaped = append(world.reaped, blocked)

		undos := 0
		for self.stepNow() != "" {
			undos += 1
			self.must("undo")
			self.check(world, false)
			connect.AssertEqual(t, self.places()[stray], testLegacyExportPlace{})
		}
		connect.AssertEqual(t, undos, 2)
		if diff := testLegacyExportDiff(before, self.shape()); 0 < len(diff) {
			t.Errorf("the undo left the shape changed:\n%s", strings.Join(diff, "\n"))
		}
		self.must("prepare", "capture", "keep", "check", "swap", "verify", "drop", "finish")
		self.check(world, true)
		connect.AssertEqual(t, self.places()[stray], testLegacyExportPlace{})
	})
}

// The capture's check of an archive batch (differSql) finds the archived
// contracts still live by one key probe of the legacy each. With the batch's
// range on the legacy side too, the planner scanned that range of the legacy's
// key once per archived row, the equality only a join filter (Main,
// 2026-12-06: 4.2 s a batch on average and 47 s at most for 2,000 to 3,000
// rows, near the reaper's front, where the key holds the contracts it has just
// deleted).
func TestContractLegacyExportDifferProbesTheLegacyByKey(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		self.must("prepare")
		// the reaper's front: contracts deleted, which their deletes archive,
		// and whose index entries a snapshot from before the deletes keeps
		const reaped = 1000
		lower, upper := self.fromWeek.Add(time.Hour), self.fromWeek.Add(3*time.Hour)
		ids := self.fill(lower, upper, reaped, "settled")
		holding := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- partitionRegistryRun(func() {
				MaintenanceTx(self.ctx, func(tx PgTx) {
					var one int64
					Raise(tx.QueryRow(self.ctx, `SELECT 1`).Scan(&one))
					close(holding)
					<-release
				}, pgx.RepeatableRead, OptNoRetry())
			})
		}()
		<-holding
		for _, table := range []string{"contract_close_report", "contract_close", "transfer_escrow", "transfer_escrow_sweep", "contract_extender", "transfer_contract"} {
			self.exec(fmt.Sprintf(`DELETE FROM %s WHERE contract_id = ANY($1)`, quoteIdentifier(table)), ids)
		}
		archived := testLegacyExportQuery[int64](self, `SELECT count(*) FROM st_provider_usage_archive WHERE contract_id = ANY($1)`, ids)
		if archived < reaped/2 {
			t.Fatalf("only %d of %d deleted contracts archived", archived, reaped)
		}
		plan, _, err := contractLegacyExportPlanOfRun(self.ctx, "test", self.settings)
		if err != nil {
			t.Fatal(err)
		}
		var explained string
		Tx(self.ctx, func(tx PgTx) {
			// as the batch's transaction reads it
			for _, setting := range contractLegacyExportBitmapSql {
				RaisePgResult(tx.Exec(self.ctx, setting))
			}
			Raise(tx.QueryRow(self.ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+plan.differSql(plan.leaves[0]), ContractIdFloor(lower), ContractIdFloor(upper)).Scan(&explained))
		}, TxReadCommitted, OptNoRetry())
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var explains []struct {
			Plan          map[string]any `json:"Plan"`
			ExecutionTime float64        `json:"Execution Time"`
		}
		if err := json.Unmarshal([]byte(explained), &explains); err != nil || len(explains) != 1 {
			t.Fatalf("the plan does not parse (%v): %s", err, explained)
		}
		// every read of the legacy: a key probe by equality, not a range
		probes, blocks := 0, float64(0)
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "transfer_contract_legacy" {
				condition, _ := node["Index Cond"].(string)
				if condition == "" {
					// a bitmap heap scan, its bitmap's condition
					condition, _ = node["Recheck Cond"].(string)
				}
				equality := strings.Contains(condition, "contract_id = ") || strings.Contains(condition, "= contract_id")
				if !equality || strings.Contains(condition, ">=") || strings.Contains(condition, " < ") {
					t.Errorf("the legacy is read by %s %q, not a key probe by equality", node["Node Type"], condition)
				}
				probes += 1
				hit, _ := node["Shared Hit Blocks"].(float64)
				read, _ := node["Shared Read Blocks"].(float64)
				blocks += hit + read
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				if child, ok := child.(map[string]any); ok {
					walk(child)
				}
			}
		}
		walk(explains[0].Plan)
		if probes == 0 {
			t.Fatalf("the check does not read the legacy: %s", explained)
		}
		// a probe reads a few index pages and a page of the heap
		if float64(20*archived) < blocks {
			t.Errorf("the check read %g blocks of the legacy for %d archived rows", blocks, archived)
		}
		if 2000 < explains[0].ExecutionTime {
			t.Errorf("the check took %.0f ms for %d archived rows", explains[0].ExecutionTime, archived)
		}
	})
}

// Without an SN floor nothing starts: no epoch at all, an epoch whose window
// cannot be placed, a v2 epoch st_epoch does not hold. Without the SN25 owner's
// amended epoch every epoch not recorded counts as amended, so every contract
// closed since its window is to be kept: more than the bound.
func TestContractLegacyExportSnFloorRefuses(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		saved := []string{}
		for _, table := range []string{"st_epoch", "st_chain_sync"} {
			saved = append(saved, fmt.Sprintf(`CREATE TABLE public.zz_%[1]s AS SELECT * FROM %[1]s`, table))
		}
		for _, statement := range saved {
			self.exec(statement)
		}
		restore := func() {
			self.exec(`DELETE FROM st_epoch; INSERT INTO st_epoch SELECT * FROM zz_st_epoch; DELETE FROM st_chain_sync; INSERT INTO st_chain_sync SELECT * FROM zz_st_chain_sync; DELETE FROM st_ledger_v2_epoch_rows`)
		}
		self.exec(`DELETE FROM st_epoch`)
		self.refused("no epoch", self.run("prepare"), "SN floor", "missing")
		restore()
		self.exec(`DELETE FROM st_chain_sync`)
		self.refused("no anchor", self.run("prepare"), "SN floor", "no chain sync anchor")
		restore()
		self.exec(`INSERT INTO st_ledger_v2_epoch_rows (deployment_key, no_id, epoch, provider_chunks, create_time) VALUES ('964:0xtest', 1, 99, '{}', now())`)
		self.refused("an unknown v2 epoch", self.run("prepare"), "SN floor", "cannot be placed")
		restore()
		self.settings.SnAmendedFromEpoch = 0
		self.settings.MaxKeepContracts = 30
		self.refused("no amended epoch signed off", self.run("prepare"), "contracts to keep")
		self.settings.MaxKeepContracts = 20_000
		self.settings.SnAmendedFromEpoch = 5
		// the epochs' floor is the archive's own: a margin before the earliest
		// window not recorded
		inputs, err := ReadContractLegacyExportInputs(self.ctx)
		if err != nil {
			t.Fatal(err)
		}
		floor, earliest, problem := inputs.snAmendedFloor(0, providerUsageArchiveSnFloorMargin)
		if problem != "" {
			t.Fatal(problem)
		}
		connect.AssertEqual(t, floor.Format(partitionTimestampLayout), testLegacyExportQuery[string](self, fmt.Sprintf(`SELECT to_char((%s), 'YYYY-MM-DD HH24:MI:SS.US')`, providerUsageArchiveSnFloorSql))[:len(partitionTimestampLayout)])
		connect.AssertEqual(t, earliest, self.now.Add(-19*testLegacyExportDay))
		// refused, nothing was made
		connect.AssertEqual(t, self.stepNow() == "" || self.stepNow() == contractLegacyExportPreparing, true)
	})
}

// A contract closed inside an amended epoch's window that is not recorded, less
// the margin, stays live: the amended read needs its row.
func TestContractLegacyExportKeepsAmendedEpochs(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		// epoch 3 opened 12 days ago: with the amendment from it and a day's
		// margin, a contract closed 13 days ago or later stays
		self.settings.SnAmendedFromEpoch = 3
		boundary := self.now.Add(-13 * testLegacyExportDay)
		before := self.closedAt(self.fromWeek.Add(time.Hour), boundary.Add(-time.Microsecond))
		at := self.closedAt(self.fromWeek.Add(2*time.Hour), boundary)
		after := self.closedAt(self.fromWeek.Add(3*time.Hour), boundary.Add(time.Hour))
		self.analyze()
		self.must("prepare", "capture", "keep", "check", "swap", "verify")
		places := self.places()
		connect.AssertEqual(t, places[before], testLegacyExportPlace{archived: 1})
		connect.AssertEqual(t, places[at], testLegacyExportPlace{live: 1})
		connect.AssertEqual(t, places[after], testLegacyExportPlace{live: 1})
	})
}

// The horizon's boundary, to the microsecond of a close and the millisecond of a
// mint, as the reaper's: a contract closed at the horizon stays, one before it
// goes; one minted at the first id inside the horizon and its settle time stays,
// one before it goes. With the horizon dropped within, only the least close age
// holds.
func TestContractLegacyExportHorizonBoundary(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.settings.DropWithinHorizon = false
		self.settings.Horizon = 14 * testLegacyExportDay
		self.settings.CloseSettleTime = 2 * time.Hour
		plan := func() *contractLegacyExportPlan {
			inputs, err := ReadContractLegacyExportInputs(self.ctx)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := newContractLegacyExportPlan("test", self.settings, inputs)
			if err != nil {
				t.Fatal(err)
			}
			return plan
		}
		p := plan()
		horizon := p.inputs.now.Add(-14 * testLegacyExportDay)
		connect.AssertEqual(t, p.keepCloseTime, horizon)
		connect.AssertEqual(t, p.keepMintId, ContractIdFloor(horizon.Add(-2*time.Hour)))
		minted := horizon.Add(-30 * time.Hour)
		closedBefore := self.closedAt(minted, horizon.Add(-time.Microsecond))
		closedAt := self.closedAt(minted.Add(time.Minute), horizon)
		// ids at the mint boundary: closed long before the horizon
		mintBoundary := ContractIdFloor(horizon.Add(-2 * time.Hour))
		insert := func(id Id) {
			closed := horizon.Add(-time.Hour)
			self.exec(`INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time, close_time, outcome, provider_usage, usage_origin_is_source)
				VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, $2, $2, 'settled', '{"version":1,"byte_count":0,"providers":[]}', true)`, id, closed.UTC())
		}
		insert(mintBoundary)
		var below Id
		copy(below[:], mintBoundary[:])
		for i := 5; 0 <= i; i -= 1 {
			// the last id of the millisecond before
			if 0 < below[i] {
				below[i] -= 1
				break
			}
			below[i] = 0xff
		}
		for i := 6; i < 16; i += 1 {
			below[i] = 0xff
		}
		insert(below)
		kept := func() (ids []Id) {
			contracts, err := p.selectKeep(self.ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, contract := range contracts {
				ids = append(ids, contract.contractId)
			}
			return
		}
		ids := kept()
		for name, want := range map[string]struct {
			id   Id
			kept bool
		}{
			"closed before the horizon":     {closedBefore, false},
			"closed at the horizon":         {closedAt, true},
			"minted at the boundary":        {mintBoundary, true},
			"minted the millisecond before": {below, false},
		} {
			if slices.Contains(ids, want.id) != want.kept {
				t.Errorf("a contract %s is kept %t, want %t", name, !want.kept, want.kept)
			}
		}
		// F4: dropped within the horizon, down to the least close age
		self.settings.DropWithinHorizon = true
		p = plan()
		connect.AssertEqual(t, p.keepMintId, Id{})
		connect.AssertEqual(t, p.keepCloseTime, p.inputs.now.Add(-8*testLegacyExportDay))
		ids = kept()
		if slices.Contains(ids, closedAt) || slices.Contains(ids, mintBoundary) {
			t.Error("a contract inside the horizon is kept though the horizon is dropped within")
		}
		self.settings.MinCloseAge = 6 * testLegacyExportDay
		self.refused("a close age under the floor", self.run("prepare"), "least close age")
	})
}

// Shapes the swap could not carry over, or could not attach without a scan, are
// refused before anything is made.
func TestContractLegacyExportShapeRefuses(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		week := fmt.Sprintf("st_provider_usage_archive_w%s", self.fromWeek.Format("20060102"))
		for _, test := range []struct {
			name string
			do   string
			undo string
			says string
		}{
			{"a foreign key into a contract table", `CREATE TABLE zz_ref (contract_id uuid REFERENCES transfer_contract (contract_id))`, `DROP TABLE zz_ref`, "foreign keys"},
			{"a default partition of a contract table", `CREATE TABLE zz_default PARTITION OF contract_extender DEFAULT`, `DROP TABLE zz_default`, "a default partition"},
			{"a replica identity of a legacy leaf", `ALTER TABLE contract_close_legacy REPLICA IDENTITY FULL`, `ALTER TABLE contract_close_legacy REPLICA IDENTITY DEFAULT`, "a replica identity"},
			{"column options of a legacy leaf", `ALTER TABLE transfer_escrow_sweep_legacy ALTER COLUMN payment_id SET (n_distinct = 6000)`, `ALTER TABLE transfer_escrow_sweep_legacy ALTER COLUMN payment_id RESET (n_distinct)`, "column options"},
			{"TOAST options of a legacy leaf", `ALTER TABLE transfer_contract_legacy SET (toast.autovacuum_enabled = false)`, `ALTER TABLE transfer_contract_legacy RESET (toast.autovacuum_enabled)`, "TOAST options"},
			{"a statement trigger on the legacy leaf", `CREATE FUNCTION zz_trigger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'; CREATE TRIGGER zz AFTER DELETE ON contract_close_legacy FOR EACH STATEMENT EXECUTE FUNCTION zz_trigger()`, `DROP TRIGGER zz ON contract_close_legacy; DROP FUNCTION zz_trigger()`, "no attach carries over"},
			{"a row trigger on a week alone", fmt.Sprintf(`CREATE FUNCTION zz_trigger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'; CREATE TRIGGER zz AFTER INSERT ON %s FOR EACH ROW EXECUTE FUNCTION zz_trigger()`, week), fmt.Sprintf(`DROP TRIGGER zz ON %s; DROP FUNCTION zz_trigger()`, week), "no attach carries over"},
			{"a statistics object of a week", fmt.Sprintf(`CREATE STATISTICS zz_statistics ON outcome, close_time FROM %s`, week), `DROP STATISTICS zz_statistics`, "statistics objects"},
			{"a column statistics target of a week", fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN close_time SET STATISTICS 10`, week), fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN close_time SET STATISTICS DEFAULT`, week), "column statistics targets"},
			{"a row trigger on the legacy leaf alone", `CREATE FUNCTION zz_trigger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'; CREATE TRIGGER zz AFTER INSERT ON transfer_escrow_legacy FOR EACH ROW EXECUTE FUNCTION zz_trigger()`, `DROP TRIGGER zz ON transfer_escrow_legacy; DROP FUNCTION zz_trigger()`, "no attach carries over"},
			{"a statistics object outside the public schema", `CREATE SCHEMA zz_schema; CREATE STATISTICS zz_schema.zz_statistics ON outcome, dispute FROM transfer_contract_legacy`, `DROP SCHEMA zz_schema CASCADE`, "unexpected definition"},
			{"a disabled trigger", `ALTER TABLE transfer_contract_legacy DISABLE TRIGGER transfer_contract_usage_archive_truncate_guard`, `ALTER TABLE transfer_contract_legacy ENABLE TRIGGER transfer_contract_usage_archive_truncate_guard`, "is not enabled"},
			{"a view on the legacy leaf", `CREATE VIEW zz_view AS SELECT contract_id FROM contract_close_legacy`, `DROP VIEW zz_view`, "dependent views"},
			{"a row policy", `CREATE POLICY zz_policy ON transfer_contract_legacy USING (true)`, `DROP POLICY zz_policy ON transfer_contract_legacy`, "row policies"},
			{"an index of the leaf alone", `CREATE INDEX zz_index ON contract_close_legacy (close_time)`, `DROP INDEX zz_index`, "is not attached"},
			{"no legacy bound check", `ALTER TABLE contract_close_legacy DROP CONSTRAINT contract_close_legacy_bound`, fmt.Sprintf(`ALTER TABLE contract_close_legacy ADD CONSTRAINT contract_close_legacy_bound CHECK (contract_id < %s)`, contractIdLiteral(ContractIdFloor(self.cutover))), "legacy_bound is missing"},
			{"an exported week", fmt.Sprintf(`INSERT INTO st_provider_usage_archive_export (export_id, week_start, leaf_name, lower_contract_id, upper_contract_id, row_count, null_close_count, row_digest, copy_sha256, copy_bytes, file_name, file_sha256, file_bytes, location, export_host, snapshot_time, verified_time, create_time) VALUES (gen_random_uuid(), now(), '%s', gen_random_uuid(), gen_random_uuid(), 1, 0, 1, '', 1, '', 'zz', 1, '', '', now(), now(), now())`, week), `DELETE FROM st_provider_usage_archive_export`, "exports of the week"},
			{"a replica identity index of a legacy leaf", `ALTER TABLE contract_extender_legacy REPLICA IDENTITY USING INDEX contract_extender_pkey_l`, `ALTER TABLE contract_extender_legacy REPLICA IDENTITY DEFAULT`, "replica identity"},
			{"no TRUNCATE guard on a week", fmt.Sprintf(`DROP TRIGGER st_provider_usage_archive_truncate_guard ON %s`, week), fmt.Sprintf(`CREATE TRIGGER st_provider_usage_archive_truncate_guard BEFORE TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION st_provider_usage_archive_guard()`, week), "no TRUNCATE guard"},
		} {
			self.exec(test.do)
			self.refused(test.name, self.run("prepare"), test.says)
			self.exec(test.undo)
		}
		// a row of a captured week in the DEFAULT partition cannot be there while
		// the week's leaf is; a leaf past the validation's size is refused
		self.settings.MaxOfficialBytes = 1
		self.refused("a leaf too large to validate", self.run("prepare"), "already holds")
		self.settings.MaxOfficialBytes = 30 * gibibyte
		week2 := self.fromWeek
		self.settings.FromWeek = self.fromWeek.Add(testLegacyExportDay)
		self.refused("a first week that is not a Monday", self.run("prepare"), "not a Monday")
		self.settings.FromWeek = PartitionGranularityWeekly.RangeStart(self.now.Add(7 * testLegacyExportDay))
		self.refused("a first week past the cutover", self.run("prepare"), "below the cutover")
		self.settings.FromWeek = week2
		self.must("prepare", "undo")
		// a leaf another role reads; the owner's own grant to everyone is enough
		self.exec(`GRANT SELECT ON contract_close_legacy TO PUBLIC`)
		self.refused("grants on a legacy leaf", self.run("prepare"), "grants")
	})
}

// The host's and the database's gates: each refuses on its own, at each kind of
// step, and the refusal changes nothing.
func TestContractLegacyExportGatesRefuse(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		prepare := func(gates *ContractLegacyExportGates) error {
			return PrepareContractLegacyExport(self.ctx, self.settings, gates)
		}
		with := func(change func(*ContractLegacyExportGates)) *ContractLegacyExportGates {
			gates := self.gates()
			change(gates)
			return gates
		}
		for _, test := range []struct {
			name  string
			gates *ContractLegacyExportGates
			says  string
		}{
			{"no gates", nil, "not attested"},
			{"stale gates", with(func(g *ContractLegacyExportGates) { g.At = g.At.Add(-time.Hour) }), "read 1h"},
			{"gates from the future", with(func(g *ContractLegacyExportGates) { g.At = g.At.Add(time.Hour) }), "read -"},
			{"no deploy lock", with(func(g *ContractLegacyExportGates) { g.DeployLock = " " }), "no deploy lock"},
			{"unknown free space", with(func(g *ContractLegacyExportGates) { g.FreeBytes = 0 }), "free space is unknown"},
			{"free space under the floor", with(func(g *ContractLegacyExportGates) { g.FreeBytes = 1000*gibibyte - 1 }), "under the 1000 GiB floor"},
		} {
			self.refused(test.name, prepare(test.gates), test.says)
			connect.AssertEqual(t, self.stepNow(), "")
		}
		// the floor counts what the capture still writes
		self.settings.BytesPerRow = 100 * gibibyte
		self.refused("free space less the capture under the floor", self.run("prepare"), "still to write")
		self.settings.BytesPerRow = 393
		// which the statistics say: without them, nothing starts
		self.exec(`SELECT pg_clear_attribute_stats('public', 'transfer_contract_legacy', 'create_time', false)`)
		self.refused("no statistics", self.run("prepare"), "ANALYZE transfer_contract_legacy")
		connect.AssertEqual(t, self.stepNow(), "")
		self.analyze()

		for name, test := range map[string]struct {
			activity func(contractLegacyExportActivity) contractLegacyExportActivity
			says     string
		}{
			"a base backup":  {func(a contractLegacyExportActivity) contractLegacyExportActivity { a.backups = 1; return a }, "a backup or a replica"},
			"a replica":      {func(a contractLegacyExportActivity) contractLegacyExportActivity { a.replicas = 1; return a }, "a backup or a replica"},
			"a prepared one": {func(a contractLegacyExportActivity) contractLegacyExportActivity { a.prepared = 1; return a }, "prepared transactions"},
			"an index build": {func(a contractLegacyExportActivity) contractLegacyExportActivity { a.builds = 1; return a }, "index builds"},
			"a wraparound danger": {func(a contractLegacyExportActivity) contractLegacyExportActivity {
				a.xidAge = self.settings.DbXidAgeMax
				return a
			}, "transaction ids old"},
		} {
			contractLegacyExportActivityObserved = test.activity
			self.refused(name, self.run("prepare"), test.says)
			contractLegacyExportActivityObserved = nil
			connect.AssertEqual(t, self.stepNow(), "")
		}
		self.must("prepare")
		// a base backup that begins during the capture pauses it between batches
		batches := 0
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "batch_legacy" {
				batches += 1
			}
		}
		contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
			if 0 < batches {
				a.backups = 1
			}
			return a
		}
		self.refused("a capture under a base backup", self.run("capture"), "paused", "a backup or a replica")
		connect.AssertEqual(t, batches, 1)
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportPrepared)
		contractLegacyExportActivityObserved = nil
		self.settings.Hooks.Committed = nil
		self.exec(`SELECT pg_clear_attribute_stats('public', 'transfer_contract_legacy', 'create_time', false)`)
		self.refused("a capture without statistics", self.run("capture"), "ANALYZE transfer_contract_legacy")
		self.analyze()
		self.must("capture", "keep", "check")

		exclusive := func(gates *ContractLegacyExportGates) error {
			return SwapContractLegacyExport(self.ctx, self.settings, gates)
		}
		self.refused("a busy validator", exclusive(with(func(g *ContractLegacyExportGates) { g.ValidatorIdle = time.Minute })), "validator is idle")
		for _, test := range []struct {
			now  time.Time
			says string
		}{
			{time.Date(2026, 12, 5, 22, 0, 0, 0, time.UTC), "weekly payout"},
			{time.Date(2026, 12, 6, 15, 59, 0, 0, time.UTC), "weekly payout"},
			{time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC), "nightly deploy"},
			{time.Date(2026, 12, 3, 23, 45, 0, 0, time.UTC), "midnight"},
			{time.Date(2026, 12, 3, 0, 19, 0, 0, time.UTC), "midnight"},
		} {
			now := self.settings.Hooks.Now
			self.settings.Hooks.Now = func() time.Time { return test.now }
			self.refused(test.now.String(), exclusive(with(func(g *ContractLegacyExportGates) { g.At = test.now })), test.says)
			self.settings.Hooks.Now = now
		}
		for _, open := range []time.Time{
			time.Date(2026, 12, 5, 21, 59, 0, 0, time.UTC), time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC),
			time.Date(2026, 12, 3, 17, 59, 0, 0, time.UTC), time.Date(2026, 12, 3, 19, 30, 0, 0, time.UTC),
			time.Date(2026, 12, 3, 23, 44, 0, 0, time.UTC), time.Date(2026, 12, 3, 0, 20, 0, 0, time.UTC),
		} {
			if window := contractLegacyExportClosedWindow(open); window != "" {
				t.Errorf("%s is inside %s", open, window)
			}
		}
		contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
			a.oldest = self.settings.MaxTransactionAge + time.Second
			return a
		}
		self.refused("a long client transaction", self.run("swap"), "client transaction")
		contractLegacyExportActivityObserved = nil
		// a leaf past the transaction id age is left to its vacuum: skipped and
		// tried again until the attempts end
		self.settings.XidAgeMax = 1
		self.settings.SwapAttempts = 3
		self.refused("an aged leaf", self.run("swap"), "left to its vacuum", "after 3 attempts")
		self.settings.XidAgeMax = 2_000_000_000
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		self.settings.SwapAttempts = 200
		self.must("swap")

		// the undo of a swap and a drop are exclusive too
		self.must("verify")
		drop := self.drops()[0]
		for _, test := range []struct {
			name string
			run  func(gates *ContractLegacyExportGates) error
		}{
			{"undo", func(gates *ContractLegacyExportGates) error {
				return UndoContractLegacyExport(self.ctx, self.settings, gates)
			}},
			{"drop", func(gates *ContractLegacyExportGates) error {
				return DropContractLegacyExport(self.ctx, self.settings, gates, drop)
			}},
		} {
			self.refused(test.name+" beside a busy validator", test.run(with(func(g *ContractLegacyExportGates) { g.ValidatorIdle = time.Minute })), "validator is idle")
			self.refused(test.name+" without a deploy lock", test.run(with(func(g *ContractLegacyExportGates) { g.DeployLock = "" })), "no deploy lock")
			now := self.settings.Hooks.Now
			payout := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
			self.settings.Hooks.Now = func() time.Time { return payout }
			self.refused(test.name+" in the weekly payout", test.run(with(func(g *ContractLegacyExportGates) { g.At = payout })), "weekly payout")
			self.settings.Hooks.Now = now
		}
		contractLegacyExportActivityObserved = func(a contractLegacyExportActivity) contractLegacyExportActivity {
			a.backups = 1
			return a
		}
		self.refused("a drop under a base backup", DropContractLegacyExport(self.ctx, self.settings, self.gates(), drop), "a backup or a replica")
		contractLegacyExportActivityObserved = nil
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportVerified)
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export.verified WHERE dropped_time IS NOT NULL`), int64(0))

		// the steps that return space have no floor: a full disk is why they run
		low := with(func(g *ContractLegacyExportGates) { g.FreeBytes = 1 })
		if err := UndoContractLegacyExport(self.ctx, self.settings, low); err != nil {
			t.Fatalf("an undo with little free space: %v", err)
		}
		self.must("keep", "check", "swap", "verify")
		dropAll := with(func(g *ContractLegacyExportGates) { g.FreeBytes = 1 })
		if err := DropContractLegacyExport(self.ctx, self.settings, dropAll, self.drops()[0]); err != nil {
			t.Fatalf("a drop with little free space: %v", err)
		}
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export.verified WHERE dropped_time IS NOT NULL`), int64(1))
	})
}

// A run goes on with its own parameters, never the caller's: another first week
// is refused while it is prepared, another cutover at every step, and an undo of
// more changed rows than its bound changes nothing.
func TestContractLegacyExportKeepsItsParameters(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "stage" {
				panic(fmt.Errorf("%w after a stage", errTestLegacyExportKilled))
			}
		}
		if err := self.attempt("prepare"); !errors.Is(err, errTestLegacyExportKilled) {
			t.Fatal(err)
		}
		self.settings.Hooks.Committed = nil
		fromWeek := self.settings.FromWeek
		self.settings.FromWeek = PartitionGranularityWeekly.NextRangeStart(fromWeek)
		self.refused("a prepare with another first week", self.run("prepare"), "other parameters")
		self.settings.FromWeek = fromWeek
		self.must("prepare")
		self.refused("a second prepare", self.run("prepare"), "the run is at")
		// the floors only widen what is kept: a later clock, or wider parameters of
		// a later call, keep no less than the run was prepared to
		settings := self.settings
		prepared, run, err := contractLegacyExportPlanOfRun(self.ctx, "test", settings)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, prepared.keepCloseTime, run.KeepCloseTime)
		later := self.newSettings()
		later.Policy = settings.Policy
		later.MinCloseAge = 7 * testLegacyExportDay
		plan, _, err := contractLegacyExportPlanOfRun(self.ctx, "test", later)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, plan.keepCloseTime, run.KeepCloseTime)
		later.MinCloseAge = 9 * testLegacyExportDay
		if plan, _, err = contractLegacyExportPlanOfRun(self.ctx, "test", later); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, plan.keepCloseTime.Before(run.KeepCloseTime), true)
		// the run's mint bound holds when a later call asks for none
		self.exec(`UPDATE contract_legacy_export.run SET keep_mint_id = $1`, ContractIdFloor(self.cutover))
		if plan, _, err = contractLegacyExportPlanOfRun(self.ctx, "test", settings); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, plan.keepMintId, ContractIdFloor(self.cutover))
		self.exec(`UPDATE contract_legacy_export.run SET keep_mint_id = $1`, Id{})

		cutover := run.Cutover
		self.exec(`UPDATE contract_legacy_export.run SET cutover_id = $1`, ContractIdFloor(self.cutover.Add(testLegacyExportDay)))
		for _, step := range []string{"capture", "keep", "check", "swap", "verify"} {
			self.refused(step+" of a run for another cutover", self.run(step), "prepared for the cutover")
		}
		self.exec(`UPDATE contract_legacy_export.run SET cutover_id = $1`, cutover)
		self.must("capture", "keep", "check", "swap")
		self.exec(`UPDATE transfer_contract SET reap_time = now() AT TIME ZONE 'UTC' WHERE contract_id = ANY($1::uuid[])`, []Id{world.kept["unsettled"], world.kept["recent_close"], world.kept["payment_hold"]})
		self.snapshot(world)
		self.settings.MaxKeepDiffRows = 2
		self.refused("an undo of more changes than its bound", self.run("undo"), "changed since the swap")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		self.check(world, true)
		self.settings.MaxKeepDiffRows = 20_000
		self.must("undo")
		self.check(world, false)
	})
}

// The capture stops between batches once the space it was attested, less what
// it wrote, reaches the floor, and goes on when more is attested.
func TestContractLegacyExportSpaceFloorPausesTheCapture(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare")
		// 100 rows' worth of space above the floor, and no estimate of the rest
		self.settings.BytesPerRow = gibibyte
		gates := self.gates()
		gates.FreeBytes = self.settings.FloorBytes + 100*gibibyte
		// the step's own estimate would refuse: the batches judge what is written
		staged := func() int64 {
			return testLegacyExportQuery[int64](self, `SELECT coalesce(sum(staged_rows), 0)::bigint FROM contract_legacy_export.batch`)
		}
		self.refused("a capture larger than the space", CaptureContractLegacyExport(self.ctx, self.settings, gates), "floor")
		plan, _, err := contractLegacyExportPlanOfRun(self.ctx, "capture", self.settings)
		if err != nil {
			t.Fatal(err)
		}
		err = plan.capture(self.ctx, gates)
		var paused *ContractLegacyExportPaused
		if !errors.As(err, &paused) || !strings.Contains(paused.Reason, "floor") {
			t.Fatalf("the capture was not paused at the floor: %v", err)
		}
		if rows := staged(); rows < 100 || 100+self.settings.BatchRows < rows {
			t.Fatalf("the capture staged %d rows of 100", rows)
		}
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportPrepared)
		self.settings.BytesPerRow = 393
		self.must("capture", "keep", "check", "swap", "verify")
		self.check(world, true)
	})
}

// The swap's request never queues behind a transaction that holds a contract
// table: it waits without a lock until the attempts end, and then says who; once
// the holder ends, the next run swaps.
func TestContractLegacyExportSwapDoesNotQueue(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		self.populate()
		self.must("prepare", "capture", "keep", "check")
		self.settings.SwapAttempts = 3
		// younger holders are waited for under the lock's own bound
		self.settings.LockSettings.MaxTransactionAge = time.Millisecond
		requested := 0
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) { requested += 1 }
		for _, relation := range []string{"transfer_escrow", "contract_close_legacy", "st_provider_usage_archive_default"} {
			holding := make(chan uint32, 1)
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- contractPartitionTx(self.ctx, func(tx PgTx) {
					RaisePgResult(tx.Exec(self.ctx, fmt.Sprintf(`LOCK TABLE ONLY public.%s IN ACCESS SHARE MODE`, relation)))
					holding <- tx.Conn().PgConn().PID()
					<-release
				})
			}()
			<-holding
			err := self.run("swap")
			self.refused("a swap beside a holder of "+relation, err, "busy")
			var busy *ContractPartitionBusyError
			if !errors.As(err, &busy) && !contractPartitionLockBusy(err) {
				t.Errorf("a swap beside a holder of %s: %v", relation, err)
			}
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
			connect.AssertEqual(t, requested, 0)
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		self.settings.SwapAttempts = 200
		self.settings.LockSettings.MaxTransactionAge = contractStepMaxTransactionAge
		// routine autovacuums are cancelled when the operator says so; a VACUUM a
		// session runs is not
		self.settings.CancelRoutine = true
		self.must("swap")
		if requested == 0 {
			t.Error("the swap requested no lock")
		}
	})
}

// The swap and its undo refuse to start far from the database: each check under
// their locks is a round trip.
func TestContractLegacyExportRefusesAFarDatabase(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		near := self.settings.MaxRoundTrip
		locked := 0
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) { locked += 1 }
		self.settings.MaxRoundTrip = time.Nanosecond
		self.refused("a swap from afar", self.run("swap"), "round trip")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		connect.AssertEqual(t, locked, 0)
		self.settings.MaxRoundTrip = near
		self.must("swap")
		self.settings.MaxRoundTrip = time.Nanosecond
		self.refused("an undo from afar", self.run("undo"), "round trip")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportSwapped)
		self.settings.MaxRoundTrip = near
		self.must("undo")
		self.check(world, false)
	})
}

// Work that runs past its bound under the swap's locks ends with them, whatever
// it waits on: nothing changed, and an application statement that queued behind
// them is served within its own lock bound. The defaults leave it room.
func TestContractLegacyExportSwapOverrunEnds(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		defaults := DefaultContractLegacyExportSettings()
		self.settings.SwapLockTimeout = defaults.SwapLockTimeout
		self.settings.SwapWorkTimeout = defaults.SwapWorkTimeout
		self.settings.MaxLockedCheck = defaults.MaxLockedCheck
		for _, wait := range []string{"the client", "a statement"} {
			queued := make(chan error, 1)
			var waited time.Duration
			self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
				go func() {
					start := time.Now()
					err := contractPartitionTx(self.ctx, func(other PgTx) {
						RaisePgResult(other.Exec(self.ctx, contractLockTimeoutSql(PgLockTimeout)))
						var rows int64
						Raise(other.QueryRow(self.ctx, `SELECT count(*) FROM transfer_contract WHERE contract_id = $1`, world.captured[0]).Scan(&rows))
						if rows != 1 {
							panic(fmt.Errorf("%d rows", rows))
						}
					})
					// written before the send, so the receive orders the test's read after it
					waited = time.Since(start)
					queued <- err
				}()
				if wait == "the client" {
					time.Sleep(3 * time.Second)
				} else {
					RaisePgResult(tx.Exec(ctx, `SELECT pg_sleep(3)`))
				}
			}
			start := time.Now()
			err := self.run("swap")
			self.refused("a swap that waits on "+wait, err, "ran past", "nothing changed")
			self.settings.Hooks.UnderLock = nil
			if err := <-queued; err != nil {
				t.Fatalf("a statement queued behind the swap that waits on %s: %v", wait, err)
			}
			if PgLockTimeout <= waited {
				t.Errorf("a statement queued behind the swap that waits on %s waited %s", wait, waited)
			}
			t.Logf("the swap that waited on %s ended after %s; the queued statement waited %s", wait, time.Since(start), waited)
			connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
			self.check(world, false)
		}
		self.must("swap", "verify")
		self.check(world, true)
	})
}

// A rule whose contracts the clock lets go is only counted before the capture:
// more than the bound does not hold the capture up. The keep step refuses while
// it names them, and goes on once it does not.
func TestContractLegacyExportPendingBlockPointsWait(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		pending := *self.settings.Policy
		pending.BlockPointsWindowStarts = []time.Time{self.fromWeek}
		pending.BlockPointsWindowEnds = []time.Time{self.cutover}
		awarded := *self.settings.Policy
		awarded.BlockPointsWindowStarts = nil
		awarded.BlockPointsWindowEnds = nil
		self.settings.MaxKeepContracts = int64(len(world.kept)) + 20
		self.settings.Policy = &pending
		self.must("prepare")
		if !slices.ContainsFunc(self.logs, func(line string) bool {
			return strings.Contains(line, "the rule block_points names more than")
		}) {
			t.Errorf("prepare does not say what waits: %v", self.logs)
		}
		self.must("capture")
		self.refused("a keep while the block's points are pending", self.run("keep"), "contracts to keep, at the rule block_points")
		self.refused("a check while they are", self.run("check"), "the run is at")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportCaptured)
		self.settings.Policy = &awarded
		self.must("keep", "check", "swap", "verify")
		world.captured = append(world.captured, world.kept["block_points"])
		delete(world.kept, "block_points")
		self.check(world, true)
	})
}

// Contracts below the first week that the reaper has yet to delete are only
// counted before the capture, which never reads them. The keep step refuses
// while more than the bound are left, and goes on once the reaper deleted them;
// each reaped one is archived by the reaper, none kept.
func TestContractLegacyExportWaitsForTheReaperBelowTheFirstWeek(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		behind := self.fill(self.fromWeek.Add(-3*testLegacyExportDay), self.fromWeek.Add(-testLegacyExportDay), 30, "settled")
		self.settings.MaxKeepContracts = int64(len(world.kept)) + 20
		self.must("prepare")
		if !slices.ContainsFunc(self.logs, func(line string) bool {
			return strings.Contains(line, fmt.Sprintf("more than %d contracts minted before the first week are live now", self.settings.MaxKeepContracts))
		}) {
			t.Errorf("prepare does not say what waits: %v", self.logs)
		}
		self.must("capture")
		self.refused("a keep while the reaper is behind", self.run("keep"), "contracts to keep, at the rule below_first_week")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportCaptured)
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export.keep_contract WHERE reason = 'below_first_week'`), int64(0))
		// the reaper passes them, but for one it still holds
		for _, id := range behind[1:] {
			testReapContract(t, self.ctx, id)
			world.reaped = append(world.reaped, id)
		}
		world.kept["behind"] = behind[0]
		self.snapshot(world)
		self.must("keep", "check", "swap", "verify")
		connect.AssertEqual(t, testLegacyExportQuery[string](self, `SELECT reason FROM contract_legacy_export.keep_contract WHERE contract_id = $1`, behind[0]), "below_first_week")
		self.check(world, true)
	})
}

// A transaction whose snapshot predates the copies holds the swap back: after
// the swap it would miss the kept rows, whose copies are newer than its
// snapshot. It ends, and the swap goes on; its own reads stay whole.
func TestContractLegacyExportSwapWaitsForOlderSnapshots(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture")
		open := world.kept["open"]
		holding := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		var rows int64
		go func() {
			done <- partitionRegistryRun(func() {
				MaintenanceTx(self.ctx, func(tx PgTx) {
					var one int
					Raise(tx.QueryRow(self.ctx, `SELECT count(*) FROM network_client`).Scan(&one))
					close(holding)
					<-release
					Raise(tx.QueryRow(self.ctx, `SELECT count(*) FROM transfer_contract WHERE contract_id = $1`, open).Scan(&rows))
				}, pgx.RepeatableRead, OptNoRetry())
			})
		}()
		<-holding
		self.must("keep", "check")
		self.settings.SnapshotWait = 300 * time.Millisecond
		self.refused("a swap beside an older snapshot", self.run("swap"), "snapshots from before the last copy")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		// it ends while the swap waits
		self.settings.SnapshotWait = time.Minute
		waited := make(chan error, 1)
		go func() {
			waited <- self.run("swap")
		}()
		time.Sleep(200 * time.Millisecond)
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, rows, int64(1))
		self.check(world, true)
	})
}

// A kept contract that changes after its copy is never swapped stale: changed
// before the lock it is copied again, changed once the swap's rehearsal has
// passed it is found under the lock, and the attempt changes nothing. Its rows
// after the swap are the last ones written.
func TestContractLegacyExportKeptContractChangesAreNotLost(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		open, unresolved, unsettled := world.kept["open"], world.kept["unresolved"], world.kept["unsettled"]
		// before the lock: settled, with a new sweep
		self.exec(`UPDATE transfer_contract SET outcome = 'settled', close_time = now() AT TIME ZONE 'UTC', provider_usage = '{"version":1,"byte_count":7,"providers":[]}' WHERE contract_id = $1`, open)
		self.exec(`INSERT INTO transfer_escrow_sweep (contract_id, balance_id, network_id, payout_byte_count, payout_net_revenue_nano_cents) VALUES ($1, gen_random_uuid(), gen_random_uuid(), 3, 4)`, open)
		attempts := 0
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) {
			attempts += 1
			if attempts == 1 {
				// after the rehearsal, before the lock
				self.exec(`UPDATE transfer_escrow SET settled = true WHERE contract_id = $1`, unsettled)
				self.exec(`DELETE FROM contract_close WHERE contract_id = $1 AND party = 'destination'`, unresolved)
				self.exec(`INSERT INTO contract_close_report (contract_id, party, report_id, used_transfer_byte_count, checkpoint) VALUES ($1, 'destination', gen_random_uuid(), 9, true)`, unresolved)
			}
		}
		self.must("swap")
		self.settings.Hooks.BeforeLock = nil
		if attempts < 2 {
			t.Fatalf("the swap did not find the change under its lock: %d attempts", attempts)
		}
		self.snapshot(world)
		connect.AssertEqual(t, testLegacyExportQuery[string](self, `SELECT outcome || ' ' || (provider_usage->>'byte_count') FROM transfer_contract WHERE contract_id = $1`, open), "settled 7")
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM transfer_escrow_sweep WHERE contract_id = $1 AND payout_byte_count = 3`, open), int64(1))
		connect.AssertEqual(t, testLegacyExportQuery[bool](self, `SELECT settled FROM transfer_escrow WHERE contract_id = $1`, unsettled), true)
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_close WHERE contract_id = $1`, unresolved), int64(1))
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_close_report WHERE contract_id = $1`, unresolved), int64(2))
		// changed again after the swap, then undone: the detached rows take the
		// changes, and forward again
		self.exec(`UPDATE transfer_contract SET reap_time = now() AT TIME ZONE 'UTC' WHERE contract_id = $1`, unsettled)
		self.exec(`DELETE FROM transfer_escrow_sweep WHERE contract_id = $1`, unsettled)
		self.exec(`INSERT INTO contract_extender (contract_id, extender_id, party, client_id, network_id) VALUES ($1, gen_random_uuid(), 'destination', gen_random_uuid(), gen_random_uuid())`, unresolved)
		// a kept contract deleted after the swap, and archived: after the undo it
		// is archived, and live no more
		hold := world.kept["payment_hold"]
		testReapContract(t, self.ctx, hold)
		delete(world.kept, "payment_hold")
		world.reaped = append(world.reaped, hold)
		// and one of the days after the cutover, of the last week
		dayReaped := world.days[0]
		testReapContract(t, self.ctx, dayReaped)
		world.days = world.days[1:]
		world.daysReaped = append(world.daysReaped, dayReaped)
		self.snapshot(world)
		self.must("undo")
		self.check(world, false)
		self.must("keep", "check", "swap", "verify")
		self.check(world, true)
	})
}

// A kept row that changes between its copy and the comparison is copied again,
// as often as it changes but for a bound: keep then says so, and the run is not
// kept until a copy holds.
func TestContractLegacyExportKeepCopiesAChangedRowAgain(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture")
		unsettled := world.kept["unsettled"]
		copies, changes := 0, 1
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "keep_copy" {
				if copies += 1; copies <= changes {
					// the first table copied is transfer_contract
					self.exec(`UPDATE transfer_contract SET reap_time = now() AT TIME ZONE 'UTC' + $2 * interval '1 second' WHERE contract_id = $1`, unsettled, copies)
				}
			}
		}
		self.must("keep")
		connect.AssertEqual(t, copies, len(ContractPartitionTables)+changes)
		self.snapshot(world)
		copies, changes = 0, 1000
		self.refused("a keep of a row that never rests", self.run("keep"), "changed while they were copied", "run keep again")
		connect.AssertEqual(t, copies, contractLegacyExportKeepCopies)
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportCaptured)
		self.refused("a check of a keep that did not end", self.run("check"), "the run is at")
		self.settings.Hooks.Committed = nil
		self.must("keep", "check", "swap", "verify")
		self.snapshot(world)
		self.check(world, true)
	})
}

// What the swap and its undo do under their locks scans no captured, staged,
// archived or detached leaf, and not the DEFAULT partition: the checks prove
// each bound to its attach. Each holds up to a TiB. The kept leaves, which are
// small, are read whole once, to be compared.
func TestContractLegacyExportSwapScansNothing(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		// the sequential scans of the backend that are not reported yet, by leaf
		scans := func(ctx context.Context, tx PgTx) map[uint32]int64 {
			counts := map[uint32]int64{}
			result, err := tx.Query(ctx, `SELECT oid, pg_stat_get_xact_numscans(oid) FROM pg_class WHERE relkind = 'r' AND (relname LIKE '%\_legacy' OR relname LIKE 'st\_provider\_usage\_archive%')`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var oid uint32
					var count int64
					Raise(result.Scan(&oid, &count))
					counts[oid] = count
				}
			})
			return counts
		}
		locked, whole := map[uint32]int64{}, map[uint32]bool{}
		steps := map[string]int{}
		self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) {
			locked = scans(ctx, tx)
			whole = map[uint32]bool{}
			if step == "swap" {
				result, err := tx.Query(ctx, `SELECT oid FROM pg_class WHERE relkind = 'r' AND relnamespace = 'contract_legacy_export'::regnamespace AND relname LIKE '%\_legacy'`)
				WithPgResult(result, err, func() {
					for result.Next() {
						var oid uint32
						Raise(result.Scan(&oid))
						whole[oid] = true
					}
				})
				connect.AssertEqual(t, len(whole), len(ContractPartitionTables))
			}
		}
		self.settings.Hooks.BeforeCommit = func(ctx context.Context, tx PgTx, step string) {
			if step != "swap" && step != "undo" {
				return
			}
			steps[step] += 1
			for oid, count := range scans(ctx, tx) {
				allowed := int64(0)
				if whole[oid] {
					allowed = 1
				}
				if scanned := count - locked[oid]; allowed < scanned {
					var name string
					Raise(tx.QueryRow(ctx, `SELECT relnamespace::regnamespace || '.' || relname FROM pg_class WHERE oid = $1`, oid).Scan(&name))
					t.Errorf("the %s scans %s %d times under its locks", step, name, scanned)
				}
			}
		}
		self.must("swap")
		// what an undo carries back, too
		self.exec(`UPDATE transfer_contract SET reap_time = now() AT TIME ZONE 'UTC' WHERE contract_id = $1`, world.kept["unsettled"])
		testReapContract(t, self.ctx, world.kept["payment_hold"])
		world.reaped = append(world.reaped, world.kept["payment_hold"])
		delete(world.kept, "payment_hold")
		self.snapshot(world)
		self.must("undo")
		connect.AssertEqual(t, steps, map[string]int{"swap": 1, "undo": 1})
		self.settings.Hooks.BeforeCommit, self.settings.Hooks.UnderLock = nil, nil
		self.check(world, false)
	})
}

// Rows archived into the captured weeks while the export runs, by whatever
// deletes contracts: each is in the week's leaf after the swap, once, whether it
// was captured first or not. A deleter that never rests refuses the swap.
func TestContractLegacyExportTakesRowsArchivedMeanwhile(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		reap := func(id Id) {
			world.captured = slices.DeleteFunc(world.captured, func(captured Id) bool { return captured == id })
			world.reaped = append(world.reaped, id)
			testReapContract(t, self.ctx, id)
		}
		self.must("prepare")
		// deleted before any batch
		reap(world.captured[2])
		// deleted between batches: some captured already, some not yet
		batches := 0
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "batch_legacy" {
				batches += 1
				switch batches {
				case 2:
					reap(world.captured[1])
					reap(world.captured[len(world.captured)-30])
				}
			}
			if step == "batch_archive" && batches < 100 {
				batches = 100
				reap(world.captured[5])
			}
		}
		// the log holds more than one statement takes
		self.settings.LogRows = 1
		self.must("capture")
		self.settings.Hooks.Committed = nil
		connect.AssertEqual(t, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export.archive_log`), int64(0))
		reap(world.captured[7])
		// a kept contract that stops being held, is reaped before the keep step,
		// and one reaped after it
		hold := world.kept["payment_review"]
		testReapContract(t, self.ctx, hold)
		delete(world.kept, "payment_review")
		world.reaped = append(world.reaped, hold)
		self.must("keep")
		hold = world.kept["payment_recent"]
		testReapContract(t, self.ctx, hold)
		delete(world.kept, "payment_recent")
		world.reaped = append(world.reaped, hold)
		self.must("check")
		reap(world.captured[11])
		// one archived after the rehearsal, before the lock
		attempts := 0
		self.settings.Hooks.BeforeLock = func(ctx context.Context, step string, attempt int) {
			if attempts += 1; attempts == 1 {
				reap(world.captured[13])
			}
		}
		self.must("swap")
		self.settings.Hooks.BeforeLock = nil
		if attempts < 2 {
			t.Fatalf("the swap did not find the archived row under its lock: %d attempts", attempts)
		}
		self.check(world, true)
		self.must("verify")
		// archived after the swap, before and after verify
		reap = func(id Id) {
			testReapContract(t, self.ctx, id)
			for name, kept := range world.kept {
				if kept == id {
					delete(world.kept, name)
				}
			}
			world.reaped = append(world.reaped, id)
		}
		reap(world.kept["block_points"])
		self.must("verify", "drop", "finish")
		self.check(world, true)
	})
}

func TestContractLegacyExportSwapRefusesARestlessDeleter(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		self.settings.QuietTime = 50 * time.Millisecond
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; ; i += 1 {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
				if i < 150 {
					testReapContract(t, self.ctx, world.captured[i])
				}
			}
		}()
		err := self.run("swap")
		close(stop)
		<-done
		self.refused("a swap beside a deleter", err, "archived into the captured weeks")
		connect.AssertEqual(t, self.stepNow(), contractLegacyExportChecked)
		world.reaped = append(world.reaped, world.captured[:150]...)
		world.captured = world.captured[150:]
		self.must("swap", "verify")
		self.check(world, true)
	})
}

// A drop needs the verified step, the owner's go, the table's name twice and its
// verified row count, and the relation that was verified; the undo is refused
// from the first one on, finish until the last.
func TestContractLegacyExportDropNeedsItsConfirmation(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check")
		drop := ContractLegacyExportDrop{Table: "contract_legacy_export_old.contract_extender_legacy", ConfirmTable: "contract_legacy_export_old.contract_extender_legacy"}
		run := func(gates *ContractLegacyExportGates, drop ContractLegacyExportDrop) error {
			return DropContractLegacyExport(self.ctx, self.settings, gates, drop)
		}
		self.refused("a drop before the swap", run(self.gates(), drop), "not verified")
		self.must("swap")
		self.refused("a drop before verify", run(self.gates(), drop), "not verified")
		self.refused("finish before any drop", self.run("finish"), "nothing was dropped")
		self.must("verify")
		rows := testLegacyExportQuery[int64](self, `SELECT row_count FROM contract_legacy_export.verified WHERE relation = $1`, drop.Table)
		connect.AssertEqual(t, rows, testLegacyExportQuery[int64](self, `SELECT count(*) FROM contract_legacy_export_old.contract_extender_legacy`))
		if rows == 0 {
			t.Fatal("the extender leaf holds no rows")
		}
		drop.ConfirmRows = rows
		noGo := self.gates()
		noGo.OwnerGo = ""
		for name, test := range map[string]struct {
			gates *ContractLegacyExportGates
			drop  ContractLegacyExportDrop
			says  string
		}{
			"no owner go":         {noGo, drop, "no owner go"},
			"no gates":            {nil, drop, "no owner go"},
			"another row count":   {self.gates(), ContractLegacyExportDrop{Table: drop.Table, ConfirmTable: drop.Table, ConfirmRows: rows + 1}, "not the verified count"},
			"no row count":        {self.gates(), ContractLegacyExportDrop{Table: drop.Table, ConfirmTable: drop.Table, ConfirmRows: 0}, "not the verified count"},
			"another name":        {self.gates(), ContractLegacyExportDrop{Table: drop.Table, ConfirmTable: "contract_extender_legacy", ConfirmRows: rows}, "the confirmation names"},
			"a live table":        {self.gates(), ContractLegacyExportDrop{Table: "public.contract_extender_legacy", ConfirmTable: "public.contract_extender_legacy", ConfirmRows: rows}, "is not a detached table"},
			"a statement instead": {self.gates(), ContractLegacyExportDrop{Table: drop.Table + "; DROP TABLE x", ConfirmTable: drop.Table + "; DROP TABLE x", ConfirmRows: rows}, "is not a detached table"},
		} {
			self.refused("a drop with "+name, run(test.gates, test.drop), test.says)
		}
		connect.AssertEqual(t, testLegacyExportQuery[bool](self, `SELECT to_regclass($1) IS NOT NULL`, drop.Table), true)
		// another relation under the verified name
		self.exec(`ALTER TABLE contract_legacy_export_old.contract_extender_legacy RENAME TO zz_aside; CREATE TABLE contract_legacy_export_old.contract_extender_legacy (contract_id uuid)`)
		self.refused("a drop of another relation", run(self.gates(), drop), "not the relation that was verified")
		self.exec(`DROP TABLE contract_legacy_export_old.contract_extender_legacy; ALTER TABLE contract_legacy_export_old.zz_aside RENAME TO contract_extender_legacy`)

		if err := run(self.gates(), drop); err != nil {
			t.Fatal(err)
		}
		self.refused("a second drop", run(self.gates(), drop), "dropped already")
		self.refused("an undo after a drop", self.run("undo"), "can no longer be undone")
		self.refused("finish before the last drop", self.run("finish"), "is not dropped")
		connect.AssertEqual(t, testLegacyExportQuery[string](self, `SELECT owner_go FROM contract_legacy_export.verified WHERE relation = $1`, drop.Table), self.gates().OwnerGo)
		self.must("drop", "finish")
		self.check(world, true)
	})
}

// The server unlinks a dropped table's files inside its commit, after the
// commit record, so a TB-size table's commit can answer past PgCommitTimeout
// for a drop that is made (12-08). A drop whose commit answer is lost is made
// when the record says so; one that did not commit stays an error.
func TestContractLegacyExportDropCommitAnswerLost(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		self.must("prepare", "capture", "keep", "check", "swap", "verify")
		run := func(table string) error {
			rows := testLegacyExportQuery[int64](self, `SELECT row_count FROM contract_legacy_export.verified WHERE relation = $1`, table)
			return DropContractLegacyExport(self.ctx, self.settings, self.gates(), ContractLegacyExportDrop{Table: table, ConfirmTable: table, ConfirmRows: rows})
		}
		dropped := func(table string) bool {
			return testLegacyExportQuery[bool](self, `SELECT to_regclass($1) IS NULL AND (SELECT dropped_time IS NOT NULL FROM contract_legacy_export.verified WHERE relation = $1)`, table)
		}
		lost := 0
		self.settings.Hooks.AfterCommit = func(ctx context.Context, step string) error {
			lost += 1
			return fmt.Errorf("timeout: %w", context.DeadlineExceeded)
		}

		// committed, its answer lost: a made drop
		made := "contract_legacy_export_old.contract_extender_legacy"
		if err := run(made); err != nil {
			t.Fatalf("a committed drop whose commit answer was lost: %v\n%s", err, strings.Join(self.logs, "\n"))
		}
		connect.AssertEqual(t, lost, 1)
		connect.AssertEqual(t, dropped(made), true)

		// not committed: an error, and the table stays
		kept := "contract_legacy_export_old.contract_close_report_legacy"
		self.settings.Hooks.BeforeCommit = func(ctx context.Context, tx PgTx, step string) {
			if step == "drop" {
				panic(errors.New("the drop's transaction ends before its commit"))
			}
		}
		if err := run(kept); err == nil {
			t.Fatal("a drop that did not commit was taken as made")
		}
		connect.AssertEqual(t, lost, 1)
		connect.AssertEqual(t, testLegacyExportQuery[bool](self, `SELECT to_regclass($1) IS NOT NULL`, kept), true)
		connect.AssertEqual(t, testLegacyExportQuery[bool](self, `SELECT dropped_time IS NULL FROM contract_legacy_export.verified WHERE relation = $1`, kept), true)

		self.settings.Hooks.AfterCommit = nil
		self.settings.Hooks.BeforeCommit = nil
		self.must("drop", "finish")
		self.check(world, true)
	})
}

// The connection is cut inside a batch and inside the swap's locks: the server
// rolls both back, and the next run goes on.
func TestContractLegacyExportResumesAfterItsSessionIsKilled(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		killed := map[string]int{}
		kill := func(point string, tx PgTx) {
			if 1 < killed[point] {
				return
			}
			killed[point] += 1
			if err := contractPartitionTx(context.Background(), func(other PgTx) {
				RaisePgResult(other.Exec(context.Background(), `SELECT pg_terminate_backend($1)`, int32(tx.Conn().PgConn().PID())))
			}); err != nil {
				t.Error(err)
			}
		}
		self.settings.Hooks.BeforeCommit = func(ctx context.Context, tx PgTx, step string) { kill("inside "+step, tx) }
		self.settings.Hooks.UnderLock = func(ctx context.Context, tx PgTx, step string) { kill("locked "+step, tx) }
		for _, step := range []string{"prepare", "capture", "keep", "check", "swap", "verify", "drop", "finish"} {
			for tries := 0; ; tries += 1 {
				err := self.attempt(step)
				if err == nil || (self.pastStep(step) && step != "drop") {
					break
				}
				if step == "finish" && self.stepNow() == "" {
					step = "undo"
					continue
				}
				if 100 < tries {
					t.Fatalf("%s: %v", step, err)
				}
			}
		}
		self.settings.Hooks.BeforeCommit, self.settings.Hooks.UnderLock = nil, nil
		for _, point := range []string{"inside batch_legacy", "inside keep_copy", "locked swap", "inside swap", "inside verify", "inside drop"} {
			if killed[point] != 2 {
				t.Errorf("the session was killed %d times %s", killed[point], point)
			}
		}
		connect.AssertEqual(t, self.stepNow(), "")
		self.check(world, true)
	})
}

// Two runs of a step never overlap, and a dry run of any step changes nothing.
func TestContractLegacyExportRunsAloneAndDry(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		world := self.populate()
		before := self.shape()
		self.settings.DryRun = true
		for _, step := range []string{"prepare", "capture", "keep", "swap"} {
			self.logs = nil
			self.must(step)
			if len(self.logs) == 0 {
				t.Errorf("a dry run of %s printed nothing", step)
			}
			connect.AssertEqual(t, self.stepNow(), "")
		}
		connect.AssertEqual(t, testLegacyExportDiff(before, self.shape()), []string(nil))
		self.settings.DryRun = false
		inside := 0
		self.settings.Hooks.Committed = func(step string, count int) {
			if step == "batch_legacy" && inside == 0 {
				inside += 1
				other := self.newSettings()
				self.refused("a second run", CaptureContractLegacyExport(self.ctx, other, self.gates()), "another step of the export runs")
				self.refused("an undo beside a run", UndoContractLegacyExport(self.ctx, other, self.gates()), "another step of the export runs")
			}
		}
		self.must("prepare", "capture")
		self.settings.Hooks.Committed = nil
		connect.AssertEqual(t, inside, 1)
		self.must("keep", "check", "swap", "verify", "drop", "finish")
		self.check(world, true)
	})
}
