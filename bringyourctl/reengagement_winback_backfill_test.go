package main

import (
	"bytes"
	"testing"

	"github.com/docopt/docopt-go"
)

func TestReengagementWinbackBackfillUsageParses(t *testing.T) {
	opts, err := docopt.ParseArgs(bringyourctlUsage, []string{"reengagement", "winback-backfill", "--ended-from=2026-09-01", "--ended-to=2026-10-17", "--dry-run"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if backfill, _ := opts.Bool("winback-backfill"); !backfill {
		t.Fatal("winback-backfill not set")
	}
	from, _ := opts.String("--ended-from")
	to, _ := opts.String("--ended-to")
	dryRun, _ := opts.Bool("--dry-run")
	includePlay, _ := opts.Bool("--include-play")
	if from != "2026-09-01" || to != "2026-10-17" || !dryRun || includePlay {
		t.Fatalf("parsed from=%q to=%q dry_run=%t include_play=%t", from, to, dryRun, includePlay)
	}

	opts, err = docopt.ParseArgs(bringyourctlUsage, []string{"reengagement", "winback-backfill", "--ended-from=2026-09-01", "--ended-to=2026-10-17", "--include-play"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if includePlay, _ := opts.Bool("--include-play"); !includePlay {
		t.Fatal("--include-play not set")
	}
	if dryRun, _ := opts.Bool("--dry-run"); dryRun {
		t.Fatal("--dry-run set without the flag")
	}
}

func TestReengagementWinbackBackfillUsageNeedsBothEnds(t *testing.T) {
	parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	if _, err := parser.ParseArgs(bringyourctlUsage, []string{"reengagement", "winback-backfill", "--ended-from=2026-09-01", "--dry-run"}, "synthetic"); err == nil {
		t.Fatal("parsed without --ended-to")
	}
}

// A malformed date is a usage error (2), decided before anything reads Main.
func TestReengagementWinbackBackfillRejectsBadDates(t *testing.T) {
	for _, args := range [][]string{
		{"reengagement", "winback-backfill", "--ended-from=09/01/2026", "--ended-to=2026-10-17", "--dry-run"},
		{"reengagement", "winback-backfill", "--ended-from=2026-09-01", "--ended-to=mid-october", "--dry-run"},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, args, "synthetic")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if code := reengagementWinbackBackfillCommand(opts, &out); code != 2 {
			t.Fatalf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Fatalf("%v: printed %q", args, out.String())
		}
	}
}
