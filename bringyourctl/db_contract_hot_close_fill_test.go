package main

import (
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

func contractHotCloseFillTestOptions(t *testing.T, args ...string) (*server.ContractHotCloseFillSettings, bool, error) {
	t.Helper()
	opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db"}, args...), "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	return contractHotCloseFillOptions(opts)
}

// Both commands parse, and their options override only what they name.
func TestContractHotCloseFillCommandsParse(t *testing.T) {
	for _, command := range []string{"contract-open-set-fill", "contract-close-set-complete"} {
		settings, dryRun, err := contractHotCloseFillTestOptions(t, command)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, dryRun, false)
		connect.AssertEqual(t, settings, server.DefaultContractHotCloseFillSettings())

		settings, dryRun, err = contractHotCloseFillTestOptions(t, command, "--dry-run", "--batch=50", "--max-rows-per-second=0", "--settle-timeout=90s")
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, dryRun, true)
		connect.AssertEqual(t, settings.CopyBatch, 50)
		connect.AssertEqual(t, settings.MaxRowsPerSecond, 0)
		connect.AssertEqual(t, settings.SettleTimeout, 90*time.Second)
		connect.AssertEqual(t, settings.MaxCopy, server.DefaultContractHotCloseFillSettings().MaxCopy)
	}
	settings, _, err := contractHotCloseFillTestOptions(t, "contract-close-set-complete", "--max-copy=0")
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, settings.MaxCopy, int64(0))
}

// A value the command cannot use is refused before it touches a database.
func TestContractHotCloseFillCommandsRefuseBadValues(t *testing.T) {
	for _, option := range []string{"--batch=0", "--batch=many", "--max-rows-per-second=-1", "--settle-timeout=-1s", "--settle-timeout=soon"} {
		if _, _, err := contractHotCloseFillTestOptions(t, "contract-open-set-fill", option); err == nil {
			t.Errorf("%s was accepted", option)
		}
	}
	if _, _, err := contractHotCloseFillTestOptions(t, "contract-close-set-complete", "--max-copy=-1"); err == nil {
		t.Error("--max-copy=-1 was accepted")
	}
}

// The report names what each side table lacked and whether the state row was
// written.
func TestContractHotCloseFillReportLines(t *testing.T) {
	complete := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	report := &server.ContractHotCloseFillReport{
		CaptureTime: complete.Add(-2 * time.Hour),
		Sides: []*server.ContractHotCloseSideReport{{
			Table:    "synthetic_side",
			Copied:   7,
			Repaired: server.ContractHotCloseFindings{Stale: 2, Different: 1, Missing: 3},
			Last:     server.ContractHotCloseFindings{SideRows: 11, Contracts: 12},
		}},
		Rounds:       2,
		Settled:      1500 * time.Millisecond,
		CompleteTime: &complete,
	}
	connect.AssertEqual(t, contractHotCloseFillReportLines(report, false), []string{
		"synthetic_side copied 7 repaired stale 2 different 1 missing 3; last compared 11 rows and 12 contracts: stale 0 different 0 missing 0",
		"captured since 2026-01-02T01:04:05Z dry run false rounds 2 waited 1.5s already complete false complete 2026-01-02T03:04:05Z",
	})
	connect.AssertEqual(t, contractHotCloseFillReportLines(&server.ContractHotCloseFillReport{}, true), []string{
		"captured since never dry run true rounds 0 waited 0s already complete false complete no",
	})
}
