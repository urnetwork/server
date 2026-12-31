// The legacy export (server/db_contract_legacy_export.go) against what deletes
// contracts and what reads their usage: it keeps what the contract horizon
// reaper keeps and archives what its capture trigger archives, and an SN epoch
// reads the same usage at every step of it.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

// An export of a cut over database: the cutover two days back, the first
// captured week ten weeks back.
type legacyExportTest struct {
	t        testing.TB
	ctx      context.Context
	now      time.Time
	cutover  time.Time
	settings *server.ContractLegacyExportSettings
	logs     []string
}

func newLegacyExportTest(t testing.TB, ctx context.Context) *legacyExportTest {
	t.Helper()
	const day = 24 * time.Hour
	self := &legacyExportTest{t: t, ctx: ctx}
	server.Db(ctx, func(conn server.PgConn) {
		// the export's clock is the database's
		server.Raise(conn.QueryRow(ctx, `SELECT date_trunc('second', now() AT TIME ZONE 'UTC')`).Scan(&self.now))
	})
	self.now = self.now.UTC()
	self.cutover = server.ContractPartitionDayStart(self.now.Add(-2 * day))
	server.Testing_PartitionContractsFrom(ctx, self.cutover)
	settings := server.DefaultContractLegacyExportSettings()
	self.settings = settings
	settings.FromWeek = server.PartitionGranularityWeekly.RangeStart(self.now.Add(-70 * day))
	family := server.GetPartitionFamily("st_provider_usage_archive")
	for week := settings.FromWeek; week.Before(self.now); week = server.PartitionGranularityWeekly.NextRangeStart(week) {
		_, err := family.EnsureRangeFor(ctx, week)
		server.Raise(err)
	}
	// SN epochs 1 to 3, the last opened three days ago; the amendment begins at
	// the next
	server.Tx(ctx, func(tx server.PgTx) {
		const anchorBlock = 9_000_000
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO st_chain_sync (deployment_key, singleton_id, high_water_block, update_time, block_hash) VALUES ('964:0xtest', 1, $1, $2, '')`, anchorBlock, self.now))
		for epoch := int64(1); epoch <= 3; epoch += 1 {
			start := anchorBlock - 21_600 - (3-epoch)*50_400
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO st_epoch (deployment_key, epoch, start_block, commit_deadline_block, trails_deadline_block, finalize_block, status) VALUES ('964:0xtest', $1, $2::bigint, $2::bigint + 51600, $2::bigint + 51600, $2::bigint + 64800, 'open')`, epoch, start))
		}
	})
	settings.SnAmendedFromEpoch = 4
	settings.SnMargin = day
	settings.MaxRowsPerSecond = 1e9
	settings.LockRetryWait = 20 * time.Millisecond
	settings.SwapRetryWait = 20 * time.Millisecond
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
	settings.Hooks = &server.ContractLegacyExportHooks{Now: func() time.Time {
		return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	}}
	return self
}

func (self *legacyExportTest) step(step string) error {
	gates := &server.ContractLegacyExportGates{
		At: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), FreeBytes: 5000 << 30, DeployLock: "agent=test", ValidatorIdle: time.Hour, OwnerGo: "the test's owner",
	}
	switch step {
	case "prepare":
		return server.PrepareContractLegacyExport(self.ctx, self.settings, gates)
	case "capture":
		return server.CaptureContractLegacyExport(self.ctx, self.settings, gates)
	case "keep":
		return server.KeepContractLegacyExport(self.ctx, self.settings, gates)
	case "check":
		return server.CheckContractLegacyExport(self.ctx, self.settings)
	case "swap":
		return server.SwapContractLegacyExport(self.ctx, self.settings, gates)
	case "verify":
		return server.VerifyContractLegacyExport(self.ctx, self.settings)
	case "undo":
		return server.UndoContractLegacyExport(self.ctx, self.settings, gates)
	case "drop":
		drops := []server.ContractLegacyExportDrop{}
		server.MaintenanceDb(self.ctx, func(conn server.PgConn) {
			result, err := conn.Query(self.ctx, `SELECT relation, row_count FROM contract_legacy_export.verified WHERE dropped_time IS NULL ORDER BY relation`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var drop server.ContractLegacyExportDrop
					server.Raise(result.Scan(&drop.Table, &drop.ConfirmRows))
					drop.ConfirmTable = drop.Table
					drops = append(drops, drop)
				}
			})
		})
		for _, drop := range drops {
			if err := server.DropContractLegacyExport(self.ctx, self.settings, gates, drop); err != nil {
				return err
			}
		}
		return nil
	case "finish":
		return server.FinishContractLegacyExport(self.ctx, self.settings, gates)
	default:
		return fmt.Errorf("no step %s", step)
	}
}

func (self *legacyExportTest) must(steps ...string) {
	self.t.Helper()
	for _, step := range steps {
		policy, err := ContractLegacyExportPolicyAt(self.ctx, self.now)
		if err != nil {
			self.t.Fatal(err)
		}
		self.settings.Policy = policy
		if err := self.step(step); err != nil {
			self.t.Fatalf("%s: %v\n%s", step, err, strings.Join(self.logs, "\n"))
		}
	}
}

func (self *legacyExportTest) analyze() {
	self.t.Helper()
	server.MaintenanceDb(self.ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(self.ctx, `ANALYZE transfer_contract_legacy`))
	})
}

// Two columns of a query, as a map.
func legacyExportTestMap(t testing.TB, ctx context.Context, sql string, args ...any) map[server.Id]string {
	t.Helper()
	values := map[server.Id]string{}
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var id server.Id
				var value string
				server.Raise(result.Scan(&id, &value))
				values[id] += value
			}
		})
	})
	return values
}

// The export's bounds that the server package cannot read from this one.
func TestContractLegacyExportBoundsAreTheReapers(t *testing.T) {
	settings := server.DefaultContractLegacyExportSettings()
	reaper := DefaultContractHorizonSettings()
	connect.AssertEqual(t, settings.CloseSettleTime, reaper.CloseSettleTime)
	if settings.MinCloseAge <= CompletedContractExpiration {
		t.Errorf("a contract goes %s after its close; its payment is discharged %s after it completes", settings.MinCloseAge, CompletedContractExpiration)
	}
}

// One database, judged twice: the export's keep set, of every rule at the
// 18-day horizon, is what the reaper leaves at that horizon, each by the same
// reason, and its staged rows are what the reaper's deletes archive, to the
// byte. Neither takes or keeps one that the other does not.
func TestContractLegacyExportKeepsWhatTheReaperKeeps(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		const day = 24 * time.Hour
		self := newLegacyExportTest(t, ctx)
		now := self.now
		usePayoutTransitionAt(t, now.Add(-65*day).Truncate(time.Second))
		f := newNetEscrowOrderingTestFixture(t, ctx)
		minted := now.Add(-60 * day)
		next := func() time.Time {
			minted = minted.Add(7 * time.Hour)
			return minted
		}
		payment := func(payment horizonTestPayment) *server.Id {
			id := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, payment)
			return &id
		}
		contract := func(outcome string, change func(contract *horizonTestContract)) *horizonTestContract {
			contract := newHorizonTestContract(next(), outcome)
			if change != nil {
				change(contract)
			}
			return contract
		}
		completedOld := payment(horizonTestPayment{completed: true, completeTime: horizonTestPointer(now.Add(-16 * day))})
		missing := server.NewId()
		openBlock := operatorBlockStart(pointsBlockOf(now))
		awardHorizonTestBlock(t, ctx, pointsBlockOf(now)-2)

		eligible := []*horizonTestContract{
			contract("settled", func(c *horizonTestContract) { c.paymentId = completedOld }),
			contract("settled", func(c *horizonTestContract) { c.unswept = true }),
			contract("settled", nil),
			contract("canceled", nil),
			contract("dispute_resolved_to_source", nil),
			contract("dispute_resolved_to_destination", nil),
			// stamping left pending by a former release holds nothing
			contract("settled", func(c *horizonTestContract) {
				c.paymentId = payment(horizonTestPayment{completed: true, completeTime: horizonTestPointer(now.Add(-16 * day)), retentionPending: true})
			}),
			contract("settled", func(c *horizonTestContract) { c.paymentId = payment(horizonTestPayment{canceled: true}) }),
			// settled in an awarded block
			contract("settled", func(c *horizonTestContract) {
				c.sweepTime = horizonTestPointer(operatorBlockStart(pointsBlockOf(now) - 2).Add(time.Hour))
			}),
			// paid, settled in the open block
			contract("settled", func(c *horizonTestContract) {
				c.paymentId = completedOld
				c.sweepTime = horizonTestPointer(openBlock.Add(now.Sub(openBlock) / 2))
			}),
			// closed just outside the horizon
			contract("settled", func(c *horizonTestContract) { c.closeTime = horizonTestPointer(now.Add(-18*day - 10*time.Minute)) }),
			// of zero bytes: neither archives it
			contract("settled", func(c *horizonTestContract) { c.zeroByte = true }),
			contract("dispute_resolved_to_source", func(c *horizonTestContract) { c.zeroByte = true }),
		}
		protected := map[string][]*horizonTestContract{
			contractHorizonProtectedOpen: {contract("", func(c *horizonTestContract) { c.closeTime, c.settled = nil, false })},
			contractHorizonProtectedUnresolved: {
				contract("", func(c *horizonTestContract) { c.dispute = true }),
			},
			contractHorizonProtectedUnsettled: {
				contract("settled", func(c *horizonTestContract) { c.settled, c.paymentId = false, completedOld }),
				contract("canceled", func(c *horizonTestContract) { c.settled = false }),
			},
			contractHorizonProtectedPaymentHold: {
				contract("settled", func(c *horizonTestContract) { c.paymentId = payment(horizonTestPayment{}) }),
				contract("settled", func(c *horizonTestContract) {
					c.paymentId = payment(horizonTestPayment{canceled: true, paymentRecord: horizonTestPointer("synthetic-record")})
				}),
			},
			contractHorizonProtectedPaymentIncomplete: {contract("settled", func(c *horizonTestContract) { c.paymentId = &missing })},
			contractHorizonProtectedPaymentRecent: {contract("settled", func(c *horizonTestContract) {
				c.paymentId = payment(horizonTestPayment{completed: true, completeTime: horizonTestPointer(now.Add(-2 * day))})
			})},
			"payment_review": {contract("settled", func(c *horizonTestContract) {
				c.paymentId = payment(horizonTestPayment{completed: true, completeTime: horizonTestPointer(now.Add(-16 * day)), attributionReview: true})
			})},
			contractHorizonProtectedRecentClose: {
				contract("settled", func(c *horizonTestContract) {
					c.closeTime, c.paymentId = horizonTestPointer(now.Add(-10*day)), completedOld
				}),
				// resolved and never closed
				contract("canceled", func(c *horizonTestContract) { c.closeTime = nil }),
				// closed just inside the horizon
				contract("settled", func(c *horizonTestContract) { c.closeTime = horizonTestPointer(now.Add(-18*day + 10*time.Minute)) }),
			},
			"block_points": {contract("settled", func(c *horizonTestContract) {
				c.sweepTime = horizonTestPointer(openBlock.Add(now.Sub(openBlock) / 2))
			})},
		}
		// minted inside the horizon, so the reaper does not reach them
		notReached := []*horizonTestContract{
			newHorizonTestContract(now.Add(-13*day), "canceled"),
			newHorizonTestContract(now.Add(-17*day), "settled"),
			newHorizonTestContract(now.Add(-18*day-time.Hour), "settled"),
		}
		// after the cutover: not the export's
		after := newHorizonTestContract(now.Add(-time.Hour), "settled")
		all := append(slices.Clone(eligible), notReached...)
		for _, contracts := range protected {
			all = append(all, contracts...)
		}
		insertHorizonTestContracts(t, ctx, f, append(slices.Clone(all), after)...)
		self.analyze()

		// the export's judgment
		self.must("prepare", "capture", "keep", "check")
		connect.AssertEqual(t, self.settings.Policy.PaymentDischargeTime, now.Add(-CompletedContractExpiration))
		if windows := len(self.settings.Policy.BlockPointsWindowStarts); windows == 0 || windows != len(self.settings.Policy.BlockPointsWindowEnds) {
			t.Errorf("%d pending operator blocks", windows)
		}
		kept := legacyExportTestMap(t, ctx, `SELECT contract_id, reason FROM contract_legacy_export.keep_contract`)
		staged := map[server.Id]string{}
		for week := self.settings.FromWeek; week.Before(self.cutover); week = server.PartitionGranularityWeekly.NextRangeStart(week) {
			maps.Copy(staged, legacyExportTestMap(t, ctx, fmt.Sprintf(`SELECT contract_id, md5(ROW(contract_id, outcome, close_time, provider_usage)::text) FROM contract_legacy_export.st_provider_usage_archive_w%s`, week.Format("20060102"))))
		}
		self.must("undo")

		// The reaper's, with every copy kept. The export copies what credits, also
		// of an epoch that is recorded, whose usage the reaper no longer copies
		// (contract_usage_final.go): more than anything reads, never less.
		setHorizonTestControl(t, ctx, map[string]string{horizonTestDaysField: "18", ContractHorizonControlFieldFinalUsage: ContractHorizonFinalUsageKeep})
		report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, horizonTestSettings())
		if err != nil {
			t.Fatal(err)
		}
		live := legacyExportTestMap(t, ctx, `SELECT contract_id, 'live' FROM transfer_contract`)
		archived := legacyExportTestMap(t, ctx, `SELECT contract_id, md5(ROW(contract_id, outcome, close_time, provider_usage)::text) FROM st_provider_usage_archive`)
		names := map[server.Id]string{}
		for i, contract := range eligible {
			names[contract.contractId] = fmt.Sprintf("eligible %d", i)
		}
		for reason, contracts := range protected {
			for i, contract := range contracts {
				names[contract.contractId] = fmt.Sprintf("%s %d", reason, i)
			}
		}
		for i, contract := range notReached {
			names[contract.contractId] = fmt.Sprintf("not reached %d", i)
		}
		for _, contract := range all {
			id := contract.contractId
			if _, isKept := kept[id]; isKept != (live[id] != "") {
				t.Errorf("%s: the export keeps it (%q) is %t, the reaper leaves it is %t", names[id], kept[id], isKept, live[id] != "")
			}
			if staged[id] != archived[id] {
				t.Errorf("%s: the export stages %q, the reaper archives %q", names[id], staged[id], archived[id])
			}
			if contract.zeroByte && archived[id] != "" {
				t.Errorf("%s: the reaper archives a contract of zero bytes", names[id])
			}
		}
		connect.AssertEqual(t, len(kept)+len(eligible), len(all))
		connect.AssertEqual(t, len(staged), len(archived))
		for _, contract := range eligible {
			if live[contract.contractId] != "" {
				t.Errorf("%s: the reaper left it", names[contract.contractId])
			}
		}
		// each by the same reason
		for reason, contracts := range protected {
			for _, contract := range contracts {
				want := reason
				if reason == contractHorizonProtectedRecentClose && contract.closeTime == nil {
					want = "no_close_time"
				}
				if kept[contract.contractId] != want {
					t.Errorf("%s: the export keeps it by %q", names[contract.contractId], kept[contract.contractId])
				}
			}
			connect.AssertEqual(t, report.Protected[reason], int64(len(contracts)))
		}
		for _, contract := range notReached {
			// closed inside the horizon too, or minted inside it alone
			if reason := kept[contract.contractId]; reason != "not_reached" && reason != contractHorizonProtectedRecentClose {
				t.Errorf("%s: the export keeps it by %q", names[contract.contractId], reason)
			}
		}
		connect.AssertEqual(t, report.Eligible, int64(len(eligible)))
	})
}

// The epoch's usage as JSON, read as an SN close reads it.
func (self *legacyExportTest) usage(start time.Time, end time.Time) (string, error) {
	self.t.Helper()
	usages, err := GetStEpochProviderUsage(self.ctx, start, end)
	if err != nil {
		return "", err
	}
	slices.SortFunc(usages, func(a *StProviderUsage, b *StProviderUsage) int {
		return strings.Compare(a.ClientId.String(), b.ClientId.String())
	})
	wire, err := json.Marshal(usages)
	server.Raise(err)
	return string(wire), nil
}

// Contracts of two providers, closed over ten days that end two days before the
// cutover.
func (self *legacyExportTest) closedWindow() (start time.Time, end time.Time, contracts []*horizonTestContract) {
	self.t.Helper()
	const day = 24 * time.Hour
	end = self.cutover.Add(-8 * day)
	start = end.Add(-10 * day)
	for provider := range 2 {
		f := newNetEscrowOrderingTestFixture(self.t, self.ctx)
		made := []*horizonTestContract{}
		for i := range 40 {
			outcome := "settled"
			if i%9 == 8 {
				outcome = "canceled"
			}
			// each at a time of its own, so the statistics hold a histogram
			made = append(made, newHorizonTestContract(start.Add(time.Duration(i)*6*time.Hour+time.Duration(provider)*time.Minute), outcome))
		}
		insertHorizonTestContracts(self.t, self.ctx, f, made...)
		contracts = append(contracts, made...)
	}
	self.analyze()
	return
}

// An SN epoch reads the same usage of the contracts that the export moves,
// whether they are live, captured, archived by the swap, or the only copy left;
// so do the weeks around it. Undone, it is as it was.
func TestContractLegacyExportUsageReadsTheSame(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		const day = 24 * time.Hour
		self := newLegacyExportTest(t, t.Context())
		self.settings.DropWithinHorizon = true
		start, end, contracts := self.closedWindow()
		// the reaper's work before: part of the window is archived already
		server.Tx(self.ctx, func(tx server.PgTx) {
			for _, contract := range contracts[:7] {
				for _, table := range []string{"contract_close_report", "contract_close", "transfer_escrow", "transfer_escrow_sweep", "contract_extender", "transfer_contract"} {
					server.RaisePgResult(tx.Exec(self.ctx, fmt.Sprintf(`DELETE FROM %s WHERE contract_id = $1`, table), contract.contractId))
				}
			}
		})
		windows := [][2]time.Time{{start, end}, {start.Add(-day), start.Add(3 * day)}, {start.Add(25 * time.Hour), start.Add(5 * day)}, {self.cutover.Add(-8 * day), self.cutover}}
		read := func() (usages []string) {
			t.Helper()
			for _, window := range windows {
				usage, err := self.usage(window[0], window[1])
				if err != nil {
					t.Fatalf("%s: %v", window, err)
				}
				usages = append(usages, usage)
			}
			return
		}
		before := read()
		if !strings.Contains(before[0], "1024") && len(before[0]) < 100 {
			t.Fatalf("the window holds no usage: %s", before[0])
		}
		for _, step := range []string{"prepare", "capture", "keep", "check", "swap", "undo", "keep", "check", "swap", "verify", "drop", "finish"} {
			self.must(step)
			connect.AssertEqual(t, read(), before)
		}
		// and it is the archive's now
		connect.AssertEqual(t, len(legacyExportTestMap(t, self.ctx, `SELECT contract_id, '' FROM transfer_contract`)), 0)
		live := 0
		for _, contract := range contracts {
			if contract.outcome != "canceled" {
				live += 1
			}
		}
		connect.AssertEqual(t, len(legacyExportTestMap(t, self.ctx, `SELECT contract_id, '' FROM st_provider_usage_archive`)), live)
	})
}

// Why the capture is staged: rows captured straight into the archive while
// their contracts are live (the first outline) stop the SN epoch's read of them
// and every delete of them, and cannot be taken back.
func TestContractLegacyExportDirectCaptureWouldStopItsReaders(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		self := newLegacyExportTest(t, t.Context())
		start, end, contracts := self.closedWindow()
		if _, err := self.usage(start, end); err != nil {
			t.Fatal(err)
		}
		victim := contracts[0].contractId
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO st_provider_usage_archive (contract_id, outcome, close_time, provider_usage) SELECT contract_id, outcome, close_time, provider_usage FROM transfer_contract WHERE contract_id = $1`, victim))
		})
		if _, err := self.usage(start, end); err == nil || !strings.Contains(err.Error(), "has both live and archived usage") {
			t.Errorf("an SN epoch read of a contract captured into the archive while it is live: %v", err)
		}
		remove := func(sql string) (err error) {
			defer func() {
				if r := recover(); r != nil {
					err, _ = r.(error)
				}
			}()
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, sql, victim))
			}, server.TxReadCommitted, server.OptNoRetry())
			return nil
		}
		var pgErr *pgconn.PgError
		if err := remove(`DELETE FROM transfer_contract WHERE contract_id = $1`); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Errorf("a delete of it: %v", err)
		}
		if err := remove(`DELETE FROM st_provider_usage_archive WHERE contract_id = $1`); err == nil {
			t.Error("the archive let its row go")
		}
	})
}
