package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/evidencemove"
)

// The move's command line parses to the defaults overridden by each option;
// a run that removes objects needs its checkpoint, and values the move
// refuses are refused before anything is read.
func TestEvidenceMoveFlatCommandParses(t *testing.T) {
	defaults := evidencemove.DefaultSettings()
	for _, test := range []struct {
		args       []string
		checkpoint string
		journal    string
		check      func(settings evidencemove.Settings) bool
	}{
		{
			args:       []string{"--checkpoint=/tmp/move.json"},
			checkpoint: "/tmp/move.json",
			check: func(settings evidencemove.Settings) bool {
				return settings == defaults
			},
		},
		{
			args:       []string{"--checkpoint=/tmp/move.json", "--journal=/tmp/journal.jsonl", "--objects-per-second=50", "--workers=8", "--batch-rows=200", "--max-moves=10000"},
			checkpoint: "/tmp/move.json",
			journal:    "/tmp/journal.jsonl",
			check: func(settings evidencemove.Settings) bool {
				return settings.ObjectsPerSecond == 50 && settings.Workers == 8 && settings.BatchRows == 200 && settings.MaxMoves == 10000 && !settings.DryRun
			},
		},
		{
			args: []string{"--dry-run", "--max-moves=500"},
			check: func(settings evidencemove.Settings) bool {
				return settings.DryRun && settings.MaxMoves == 500
			},
		},
		{
			args:       []string{"--checkpoint=/tmp/move.json", "--until-created=2026-11-16T18:00:00Z"},
			checkpoint: "/tmp/move.json",
			check: func(settings evidencemove.Settings) bool {
				return settings.UntilCreated.Equal(time.Date(2026, 11, 16, 18, 0, 0, 0, time.UTC))
			},
		},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"evidence", "move-flat"}, test.args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if command, _ := opts.Bool("move-flat"); !command {
			t.Fatalf("%v: not the move command", test.args)
		}
		settings, checkpoint, journal, err := evidenceMoveFlatOptions(opts)
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if checkpoint != test.checkpoint || journal != test.journal || !test.check(settings) {
			t.Fatalf("%v: %+v %q %q", test.args, settings, checkpoint, journal)
		}
	}
	for _, args := range [][]string{
		{},
		{"--max-moves=10"},
		{"--checkpoint=/tmp/move.json", "--objects-per-second=0"},
		{"--checkpoint=/tmp/move.json", "--objects-per-second=fast"},
		{"--checkpoint=/tmp/move.json", "--workers=0"},
		{"--checkpoint=/tmp/move.json", "--workers=many"},
		{"--checkpoint=/tmp/move.json", "--batch-rows=0"},
		{"--checkpoint=/tmp/move.json", "--max-moves=-1"},
		{"--checkpoint=/tmp/move.json", "--until-created=2026-11-16"},
		{"--checkpoint=/tmp/move.json", "--until-created=soon"},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"evidence", "move-flat"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if _, _, _, err := evidenceMoveFlatOptions(opts); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	for _, args := range [][]string{
		{"evidence", "move-flat-verify", "--journal=/tmp/journal.jsonl", "--checkpoint=/tmp/move.json", "--fallback-sample=10"},
		{"evidence", "flat-census", "--sample-rows=100"},
	} {
		if _, err := docopt.ParseArgs(bringyourctlUsage, args, "synthetic"); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

// Pure: every evidence command makes its process read only before it opens a
// database session, so PostgreSQL refuses any write it might attempt, and
// main runs each command.
func TestEvidenceCommandsAreReadOnly(t *testing.T) {
	source, err := os.ReadFile("evidence_move_flat.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, command := range []struct {
		function string
		// the first database read of the command
		read string
	}{
		{"func evidenceMoveFlatCommand(", "mover.Run(ctx)"},
		{"func evidenceMoveFlatVerifyCommand(", "ClientKeyHistorySource{}).Next("},
		{"func evidenceFlatCensusCommand(", "ClientKeyHistoryRowEstimate("},
		{"func evidenceSnapshotHashesCommand(", "evidencemove.ExportSnapshotPages("},
		{"func evidenceRemoveVerifyCommand(", "evidencemove.VerifyRemoved("},
	} {
		start := strings.Index(text, command.function)
		if start < 0 {
			t.Fatalf("%s is missing", command.function)
		}
		body := text[start:]
		if end := strings.Index(body[1:], "\nfunc "); 0 <= end {
			body = body[:end+1]
		}
		readOnly := strings.Index(body, "evidenceReadOnlyDb(")
		read := strings.Index(body, command.read)
		if readOnly < 0 || read < 0 || read < readOnly {
			t.Fatalf("%s reads the database before its process is read only", command.function)
		}
	}
	if !strings.Contains(text, "server.RequirePgReadOnly()") {
		t.Fatal("evidenceReadOnlyDb does not make the process read only")
	}
	main, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"evidenceMoveFlatCommand(opts)", "evidenceMoveFlatVerifyCommand(opts)", "evidenceFlatCensusCommand(opts)", "evidenceSnapshotHashesCommand(opts)", "evidenceRemoveVerifyCommand(opts)"} {
		if !strings.Contains(string(main), call) {
			t.Fatalf("main does not run %s", call)
		}
	}
}

// The snapshot's command line parses to the defaults overridden by each
// option (the usage requires --out), and refused values are refused before
// anything is read. move-flat takes a snapshot that exists as its source.
func TestEvidenceSnapshotCommandParses(t *testing.T) {
	defaults := evidencemove.DefaultSnapshotSettings()
	for _, test := range []struct {
		args           []string
		pagesPerSecond float64
		batchPages     int
	}{
		{args: []string{"--out=/tmp/hashes.bin"}, pagesPerSecond: defaults.PagesPerSecond, batchPages: defaults.BatchPages},
		{args: []string{"--out=/tmp/hashes.bin", "--pages-per-second=4000", "--batch-pages=2000"}, pagesPerSecond: 4000, batchPages: 2000},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"evidence", "snapshot-hashes"}, test.args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		settings, out, err := evidenceSnapshotOptions(opts)
		if err != nil || out != "/tmp/hashes.bin" || settings.PagesPerSecond != test.pagesPerSecond || settings.BatchPages != test.batchPages {
			t.Fatalf("%v: %+v %q %v", test.args, settings, out, err)
		}
	}
	for _, args := range [][]string{
		{"--out=/tmp/hashes.bin", "--pages-per-second=0"},
		{"--out=/tmp/hashes.bin", "--pages-per-second=fast"},
		{"--out=/tmp/hashes.bin", "--batch-pages=0"},
		{"--out=/tmp/hashes.bin", "--batch-pages=100000"},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"evidence", "snapshot-hashes"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if _, _, err := evidenceSnapshotOptions(opts); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	snapshot := t.TempDir() + "/hashes.bin"
	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for snapshotPath, valid := range map[string]bool{snapshot: true, snapshot + ".missing": false} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, []string{"evidence", "move-flat", "--checkpoint=/tmp/move.json", "--snapshot=" + snapshotPath}, "synthetic")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := evidenceMoveFlatOptions(opts); (err == nil) != valid {
			t.Fatalf("--snapshot=%s gave %v", snapshotPath, err)
		}
	}
}

// A removal's command line parses its cutoff and journal sampling, and
// refuses a cutoff that does not parse or is younger than the minimum age;
// --sample needs a dry run over a snapshot; remove-verify parses.
func TestEvidenceMoveFlatRemovalOptionsParse(t *testing.T) {
	snapshot := t.TempDir() + "/hashes.bin"
	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	parse := func(args ...string) docopt.Opts {
		t.Helper()
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"evidence", "move-flat"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return opts
	}
	opts := parse("--checkpoint=/tmp/remove.json", "--snapshot="+snapshot, "--remove-created-before=2026-11-01T00:00:00Z", "--journal-removed-every=1000")
	settings, checkpoint, _, err := evidenceMoveFlatOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !settings.Removing() || !settings.RemoveCreatedBefore.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || settings.JournalRemovedEvery != 1000 || checkpoint != "/tmp/remove.json" {
		t.Fatalf("%+v %q", settings, checkpoint)
	}
	if sample, inHistory, err := evidenceMoveFlatSample(opts, settings); err != nil || sample != 0 || inHistory {
		t.Fatalf("no --sample gave %d, %v, %v", sample, inHistory, err)
	}
	for _, args := range [][]string{
		{"--checkpoint=/tmp/remove.json", "--remove-created-before=2026-11-01"},
		{"--checkpoint=/tmp/remove.json", "--remove-created-before=soon"},
		// younger than the minimum age
		{"--checkpoint=/tmp/remove.json", "--remove-created-before=" + time.Now().UTC().Format(time.RFC3339)},
		{"--checkpoint=/tmp/remove.json", "--remove-created-before=2026-11-01T00:00:00Z", "--journal-removed-every=0"},
	} {
		if _, _, _, err := evidenceMoveFlatOptions(parse(args...)); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	opts = parse("--dry-run", "--snapshot="+snapshot, "--remove-created-before=2026-11-01T00:00:00Z", "--sample=20000")
	settings, _, _, err = evidenceMoveFlatOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	if sample, inHistory, err := evidenceMoveFlatSample(opts, settings); err != nil || sample != 20000 || inHistory {
		t.Fatalf("--sample=20000 gave %d, %v, %v", sample, inHistory, err)
	}
	// a removal canary over sampled rows still in the history
	opts = parse("--checkpoint=/tmp/canary.json", "--snapshot="+snapshot, "--remove-created-before=2026-11-01T00:00:00Z", "--sample=3000", "--sample-in-history")
	settings, _, _, err = evidenceMoveFlatOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	if sample, inHistory, err := evidenceMoveFlatSample(opts, settings); err != nil || sample != 3000 || !inHistory {
		t.Fatalf("--sample=3000 --sample-in-history gave %d, %v, %v", sample, inHistory, err)
	}
	for _, args := range [][]string{
		{"--dry-run", "--sample=100"},
		// a move may not take a sample
		{"--checkpoint=/tmp/remove.json", "--snapshot=" + snapshot, "--sample=100"},
		{"--dry-run", "--snapshot=" + snapshot, "--sample=0"},
		{"--dry-run", "--snapshot=" + snapshot, "--sample-in-history"},
	} {
		opts := parse(args...)
		settings, _, _, err := evidenceMoveFlatOptions(opts)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if _, _, err := evidenceMoveFlatSample(opts, settings); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	if _, err := docopt.ParseArgs(bringyourctlUsage, []string{"evidence", "remove-verify", "--journal=/tmp/journal.jsonl", "--sample=50"}, "synthetic"); err != nil {
		t.Fatal(err)
	}
}
