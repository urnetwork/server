package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

// reengagementWinbackBackfillCommand runs the one-time win-back backfill
// (owner, 2026-11-30, "One-time backfill"; campaigns review 2026-11-30, item
// 12): it opens a W episode, through the scan's own path, for each mailable
// past payer whose latest supporter window ended in [--ended-from,
// --ended-to) and who never had a W episode. Google Play payers are left out
// unless --include-play. --dry-run writes nothing and prints the counts, the
// split by store and the W test arms; run it first. Exit 2 for a usage error,
// 1 when the run is refused or fails.
func reengagementWinbackBackfillCommand(opts docopt.Opts, out io.Writer) int {
	parse := func(flag string) (time.Time, bool) {
		value, _ := opts.String(flag)
		t, err := time.Parse("2006-01-02", value)
		if err != nil {
			fmt.Fprintf(os.Stderr, "reengagement winback-backfill: %s must be YYYY-MM-DD\n", flag)
			return time.Time{}, false
		}
		return t.UTC(), true
	}
	endedFrom, ok := parse("--ended-from")
	if !ok {
		return 2
	}
	endedTo, ok := parse("--ended-to")
	if !ok {
		return 2
	}
	dryRun, _ := opts.Bool("--dry-run")
	includePlay, _ := opts.Bool("--include-play")

	ctx := context.Background()
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	result, err := controller.ReengagementWinbackBackfill(&controller.ReengagementWinbackBackfillArgs{
		EndedFrom:   endedFrom,
		EndedTo:     endedTo,
		IncludePlay: includePlay,
		DryRun:      dryRun,
	}, clientSession)
	if result != nil {
		encoded, encodeErr := json.MarshalIndent(result, "", "  ")
		if encodeErr != nil {
			fmt.Fprintf(os.Stderr, "reengagement winback-backfill: %s\n", encodeErr)
			return 1
		}
		fmt.Fprintf(out, "%s\n", encoded)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "reengagement winback-backfill: %s\n", err)
		return 1
	}
	return 0
}
