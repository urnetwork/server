package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
)

// The settings and dry run of db contract-open-set-fill and db
// contract-close-set-complete from the command line, over
// server.DefaultContractHotCloseFillSettings.
func contractHotCloseFillOptions(opts docopt.Opts) (settings *server.ContractHotCloseFillSettings, dryRun bool, err error) {
	settings = server.DefaultContractHotCloseFillSettings()
	for _, option := range []struct {
		name  string
		least int
		set   func(int)
	}{
		{"--batch", 1, func(value int) { settings.CopyBatch = value }},
		{"--max-rows-per-second", 0, func(value int) { settings.MaxRowsPerSecond = value }},
		{"--max-copy", 0, func(value int) { settings.MaxCopy = int64(value) }},
	} {
		value, _ := opts.String(option.name)
		if value == "" {
			continue
		}
		number, parseErr := strconv.Atoi(value)
		if parseErr != nil || number < option.least {
			return nil, false, fmt.Errorf("%s must be a whole number of at least %d, not %q", option.name, option.least, value)
		}
		option.set(number)
	}
	if value, _ := opts.String("--settle-timeout"); value != "" {
		if settings.SettleTimeout, err = time.ParseDuration(value); err != nil {
			return nil, false, err
		}
		if settings.SettleTimeout < 0 {
			return nil, false, fmt.Errorf("--settle-timeout must not be negative: %q", value)
		}
	}
	dryRun, _ = opts.Bool("--dry-run")
	return
}

type contractHotCloseFillCommand func(ctx context.Context, dryRun bool, settings *server.ContractHotCloseFillSettings, logf func(string, ...any)) (*server.ContractHotCloseFillReport, error)

// dbContractHotCloseFill runs one of the operator's two copies into the side
// tables of a HOT contract close (docs/HOT-CONTRACT-CLOSE.md), each an owner
// gated step after the triggers.
//
// db contract-open-set-fill (server.FillContractOpenSet) copies the contracts
// that were open before the triggers, waits for the transactions older than the
// copy, proves the side tables equal to transfer_contract, and writes
// open_set_complete_time: every process reads the open set within 30 seconds of
// it. It takes no lock on a contract. Run beside no backup or export, whose
// transactions the wait would sit behind. --dry-run compares only, which is
// also the mirror check of a completed fill.
//
// db contract-close-set-complete (server.CompleteContractCloseSet) writes
// close_set_complete_time once the reaper has taken the contracts from before
// the triggers, copying the closes of the few it keeps longer (--max-copy); it
// refuses while more are missing.
//
// Both are safe to stop and run again: until the last statement no reader
// moves.
func dbContractHotCloseFill(opts docopt.Opts, run contractHotCloseFillCommand) {
	settings, dryRun, err := contractHotCloseFillOptions(opts)
	if err != nil {
		panic(err)
	}
	report, err := run(context.Background(), dryRun, settings, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
	if report != nil {
		for _, line := range contractHotCloseFillReportLines(report, dryRun) {
			fmt.Println(line)
		}
	}
	if err != nil {
		panic(err)
	}
}

func contractHotCloseFillReportLines(report *server.ContractHotCloseFillReport, dryRun bool) (lines []string) {
	for _, side := range report.Sides {
		lines = append(lines, fmt.Sprintf("%s copied %d repaired stale %d different %d missing %d; last compared %d rows and %d contracts: stale %d different %d missing %d",
			side.Table, side.Copied, side.Repaired.Stale, side.Repaired.Different, side.Repaired.Missing,
			side.Last.SideRows, side.Last.Contracts, side.Last.Stale, side.Last.Different, side.Last.Missing))
	}
	complete := "no"
	if report.CompleteTime != nil {
		complete = report.CompleteTime.UTC().Format(time.RFC3339)
	}
	captured := "never"
	if !report.CaptureTime.IsZero() {
		captured = report.CaptureTime.UTC().Format(time.RFC3339)
	}
	return append(lines, fmt.Sprintf("captured since %s dry run %t rounds %d waited %s already complete %t complete %s",
		captured, dryRun, report.Rounds, report.Settled.Round(time.Millisecond), report.AlreadyComplete, complete))
}
