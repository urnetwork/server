package main

import (
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The drop's command parses, and its options override only what they name.
func TestDropEscrowBalanceIndexCommandParses(t *testing.T) {
	opts, err := docopt.ParseArgs(bringyourctlUsage, []string{"db", "drop-escrow-balance-index", "--dry-run"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	settings, dryRun, err := dropEscrowBalanceIndexOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, dryRun, true)
	connect.AssertEqual(t, *settings, *server.DefaultContractParentIndexDropSettings())

	opts, err = docopt.ParseArgs(bringyourctlUsage, []string{"db", "drop-escrow-balance-index", "--lock-wait=300ms", "--attempts=3", "--retry-interval=1m"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	settings, dryRun, err = dropEscrowBalanceIndexOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, dryRun, false)
	connect.AssertEqual(t, settings.LockWait, 300*time.Millisecond)
	connect.AssertEqual(t, settings.Attempts, 3)
	connect.AssertEqual(t, settings.RetryInterval, time.Minute)
	connect.AssertEqual(t, settings.LockSettings, server.DefaultContractParentIndexDropSettings().LockSettings)
}
