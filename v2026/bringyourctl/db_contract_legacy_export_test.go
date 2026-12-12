package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
)

// The legacy export's command line: each step and option parses to its setting;
// the defaults are the tool's; an unknown step, a value that does not parse, a
// plan or a prepare without its first week, a drop without its table, and the
// inputs file of a step that reads the database are refused.
func TestContractLegacyExportCommandParses(t *testing.T) {
	parse := func(args ...string) (*contractLegacyExportCommand, error) {
		t.Helper()
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db", "contract-legacy-export"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if command, _ := opts.Bool("contract-legacy-export"); !command {
			t.Fatalf("%v: not the legacy export command", args)
		}
		return contractLegacyExportOptions(opts)
	}
	for _, step := range contractLegacyExportSteps {
		args := []string{step, "--from-week=2026-11-16"}
		if step == "drop" {
			args = append(args, "--table=contract_legacy_export_old.contract_close_legacy")
		}
		command, err := parse(args...)
		if err != nil || command.step != step || !command.settings.FromWeek.Equal(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s: %+v %v", step, command, err)
		}
	}
	command, err := parse("status")
	defaults := server.DefaultContractLegacyExportSettings()
	if err != nil || command.settings.DropWithinHorizon || command.settings.DryRun || command.settings.CancelRoutine || command.settings.SnAmendedFromEpoch != 0 ||
		command.settings.Horizon != defaults.Horizon || command.settings.SnMargin != defaults.SnMargin || command.settings.MaxKeepContracts != defaults.MaxKeepContracts ||
		command.gates.FreeBytes != 0 || !command.gates.At.IsZero() || command.gates.OwnerGo != "" {
		t.Fatalf("defaults: %+v %v", command, err)
	}
	command, err = parse("drop", "--table=contract_legacy_export_old.contract_close_legacy", "--confirm-table=contract_legacy_export_old.contract_close_legacy", "--confirm-rows=2983504203", "--owner-go=go for the drop, 2026-12-06 10:00Z, relayed by the coordinator",
		"--free-bytes=3338000000000", "--gates-at=2026-12-06T10:00:00Z", "--deploy-lock=agent=fallback1207", "--validator-idle=40m", "--dry-run")
	if err != nil || command.drop.ConfirmRows != 2983504203 || command.drop.ConfirmTable != command.drop.Table || !strings.HasPrefix(command.gates.OwnerGo, "go for the drop") ||
		command.gates.FreeBytes != 3338000000000 || command.gates.DeployLock != "agent=fallback1207" || command.gates.ValidatorIdle != 40*time.Minute ||
		!command.gates.At.Equal(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)) || !command.settings.DryRun {
		t.Fatalf("drop: %+v %v", command, err)
	}
	command, err = parse("prepare", "--from-week=2026-11-16", "--drop-within-horizon", "--sn-amended-from-epoch=9", "--sn-margin=48h", "--min-close-age=200h", "--horizon=432h", "--max-keep=5000", "--max-rows-per-second=40000", "--export-batch-rows=100000", "--max-duration=10m", "--cancel-routine-vacuums")
	settings := command.settings
	if err != nil || !settings.DropWithinHorizon || settings.SnAmendedFromEpoch != 9 || settings.SnMargin != 48*time.Hour || settings.MinCloseAge != 200*time.Hour || settings.Horizon != 432*time.Hour ||
		settings.MaxKeepContracts != 5000 || settings.MaxRowsPerSecond != 40000 || settings.BatchRows != 100000 || settings.MaxDuration != 10*time.Minute || !settings.CancelRoutine {
		t.Fatalf("prepare: %+v %v", settings, err)
	}
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	command, err = parse("undo", "--swap-lock-timeout=800ms", "--swap-work-timeout=1100ms", "--max-locked-check=900ms")
	if err != nil || command.settings.SwapLockTimeout != 800*time.Millisecond || command.settings.SwapWorkTimeout != 1100*time.Millisecond || command.settings.MaxLockedCheck != 900*time.Millisecond {
		t.Fatalf("undo: %+v %v", command, err)
	}
	for _, args := range [][]string{
		{"everything"},
		{"plan"},
		{"prepare"},
		{"prepare", "--from-week=soon"},
		{"capture", "--max-duration=a while"},
		{"capture", "--max-rows-per-second=many"},
		{"capture", "--free-bytes=lots"},
		{"swap", "--gates-at=now"},
		{"swap", "--swap-work-timeout=long"},
		{"status", "--inputs=x"},
		{"drop"},
		{"drop", "--table=contract_legacy_export_old.contract_close_legacy", "--confirm-rows=all"},
	} {
		if command, err := parse(args...); err == nil {
			t.Errorf("%v was accepted: %+v", args, command)
		}
	}
}

// The inputs of a cut over database of synthetic sizes, as the inputs' SELECT
// returns them: a legacy of 1.2B contracts minted from 2026-11-13, three archive
// weeks, one of them exported, and two SN epochs that are not recorded.
func contractLegacyExportTestInputs(t *testing.T) []byte {
	t.Helper()
	const gib = int64(1) << 30
	date := func(month time.Month, day int) time.Time {
		return time.Date(2026, month, day, 0, 0, 0, 0, time.UTC)
	}
	cutover := server.ContractIdFloor(date(11, 25))
	inputs := &server.ContractLegacyExportInputs{
		Now:           "2026-12-03T02:43:33Z",
		ServerVersion: "18.7",
		Settings:      map[string]string{"shared_buffers": "128MB"},
		Archive: server.ContractLegacyExportArchive{
			Relkind: "p", DefaultLeaf: "st_provider_usage_archive_default", DefaultRows: 1000, DefaultBytes: gib, CaptureDefined: true,
		},
		Statistics: server.ContractLegacyExportStatistics{
			Outcomes: []string{"settled", "canceled"}, OutcomeFreqs: []float64{0.999, 0.001}, PaymentNullFraction: 0.99, PaymentDistinct: 12, ArchivedWidth: 200,
		},
	}
	for i := 0; i <= 12; i += 1 {
		inputs.Statistics.CreateTime = append(inputs.Statistics.CreateTime, date(11, 13).Add(time.Duration(i)*24*time.Hour).Format("2006-01-02T15:04:05.999999"))
	}
	for _, table := range server.ContractPartitionTables {
		leaf := server.ContractLegacyPartitionName(table)
		trigger := server.ContractLegacyExportTrigger{Name: table + "_row_guard", Definition: "CREATE TRIGGER", Cloned: true, Row: true, Enabled: "O", Function: "guard()"}
		inputs.Tables = append(inputs.Tables, server.ContractLegacyExportTable{
			Table: table, Relkind: "p", Leaf: leaf, Bound: "FOR VALUES FROM (MINVALUE) TO ('" + cutover.String() + "')",
			HeapBytes: 100 * gib, IndexBytes: 50 * gib, Reltuples: 1.2e9, LiveRows: 1_200_000_000, XidAge: 1_000_000, Persistence: "p",
			Columns:       []server.ContractLegacyExportColumn{{Name: "contract_id", Type: "uuid", NotNull: true, Statistics: -1}},
			PrimaryKey:    []string{"contract_id"},
			Indexes:       []server.ContractLegacyExportIndex{{Name: leaf + "_pkey", Definition: "CREATE UNIQUE INDEX " + leaf + "_pkey ON public." + leaf + " USING btree (contract_id)", Primary: true, Unique: true, Valid: true, Bytes: 10 * gib, Parent: table + "_pkey"}},
			ParentIndexes: []string{table + "_pkey"},
			Checks:        []server.ContractLegacyExportCheck{{Name: table + "_legacy_bound", Definition: "CHECK ((contract_id < '" + cutover.String() + "'::uuid))", Valid: true}},
			Triggers:      []server.ContractLegacyExportTrigger{trigger},
			Partitions:    12,
		})
	}
	for i, week := range []time.Time{date(11, 9), date(11, 16), date(11, 23)} {
		leaf := "st_provider_usage_archive_w" + week.Format("20060102")
		inputs.Archive.Leaves = append(inputs.Archive.Leaves, server.ContractLegacyExportLeaf{
			Leaf:  leaf,
			Bound: "FOR VALUES FROM ('" + server.ContractIdFloor(week).String() + "') TO ('" + server.ContractIdFloor(week.Add(7*24*time.Hour)).String() + "')",
			Triggers: []server.ContractLegacyExportTrigger{{
				Name: "st_provider_usage_archive_truncate_guard", Truncate: true, Enabled: "O", Function: "guard()",
				Definition: "CREATE TRIGGER st_provider_usage_archive_truncate_guard BEFORE TRUNCATE ON public." + leaf + " FOR EACH STATEMENT EXECUTE FUNCTION st_provider_usage_archive_guard()",
			}},
			Exports: int64(i / 2),
		})
	}
	for epoch := int64(6); epoch <= 8; epoch += 1 {
		open := time.Date(2026, 11, 20, 18, 33, 41, 0, time.UTC).Add(time.Duration(epoch-7) * 7 * 24 * time.Hour)
		inputs.Epochs = append(inputs.Epochs, server.ContractLegacyExportEpoch{Deployment: 1, Epoch: epoch, StartBlock: 1_000_000 + epoch*50_400, WindowStart: open.Format("2006-01-02T15:04:05.999999"), Recorded: epoch < 7, Latest: epoch == 8})
	}
	document, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// A plan from a file reads no database: the inputs a psql wrote, the statements
// of every step with their locks, and the refusals.
func TestContractLegacyExportPlanFromAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inputs.json")
	if err := os.WriteFile(path, contractLegacyExportTestInputs(t), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := docopt.ParseArgs(bringyourctlUsage, []string{"db", "contract-legacy-export", "plan", "--from-week=2026-11-16", "--inputs=" + path, "--drop-within-horizon", "--sn-amended-from-epoch=9", "--sn-margin=48h"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	command, err := contractLegacyExportOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runContractLegacyExport(context.Background(), &stdout, &stderr, command); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	for _, text := range []string{
		"legacy export plan of 2026-12-03T02:43:33Z",
		"REFUSES: st_provider_usage_archive_w20261123: 1 exports of the week are recorded",
		"SN epoch 7 is not recorded: its window opens 2026-11-20T18:33:41Z; amended false",
		"WAITS (by the statistics): about 300000000 contracts minted before the first week 2026-11-16: live below the first week, past the keep step's bound of 20000 until the reaper has deleted them",
		"  2026-11-16 about 100000000",
		"horizon: about 988642361 contracts minted inside the 432h0m0s horizon go too (owner decision F4)",
		"space: the staged leaves take about 329.4 GiB (900000000 rows at 393 bytes), and 1000.0 GiB must stay free after them: start with at least 1329.4 GiB free",
		"== 1 prepare",
		"== 2 capture",
		"== 5 swap",
		"== 5u undo of the swap",
		"== 7 drop",
		"INSERT INTO \"contract_legacy_export\".\"st_provider_usage_archive_w20261116\" AS staged",
		"LOCK TABLE ONLY public.\"transfer_contract\"",
		"ALTER TABLE public.\"transfer_contract\" DETACH PARTITION public.\"transfer_contract_legacy\";",
		"DROP TABLE contract_legacy_export_old.transfer_contract_legacy;",
	} {
		if !strings.Contains(stdout.String(), text) {
			t.Errorf("the plan does not say %q", text)
		}
	}
	// the one SELECT is one line, and only a SELECT
	stdout.Reset()
	opts, err = docopt.ParseArgs(bringyourctlUsage, []string{"db", "contract-legacy-export", "inputs-sql"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if command, err = contractLegacyExportOptions(opts); err != nil {
		t.Fatal(err)
	}
	if code := runContractLegacyExport(context.Background(), &stdout, &stderr, command); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	sql := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(sql, "SELECT json_build_object(") || strings.Contains(sql, ";") || strings.Contains(sql, "\n") {
		t.Fatalf("the inputs' statement is not one SELECT line: %.80s", sql)
	}
	for _, word := range []string{"INSERT ", "UPDATE ", "DELETE ", "LOCK ", "ALTER ", "CREATE ", "DROP "} {
		if strings.Contains(sql, word) {
			t.Errorf("the inputs' statement holds %q", word)
		}
	}
}
