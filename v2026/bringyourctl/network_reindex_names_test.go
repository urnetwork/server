package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/search"
)

// `bringyourctl network reindex-names` (model/network_name_index_backfill.go).

// Pure: a dry run unless --commit, and --commit needs the dry run's digest;
// the options other commands share keep their meaning.
func TestNetworkReindexNamesCommandLine(t *testing.T) {
	parse := func(args []string) (docopt.Opts, error) {
		return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
	}
	after, through := server.NewId().String(), server.NewId().String()
	for _, args := range [][]string{
		{"network", "reindex-names"},
		{"network", "reindex-names", "--through=" + through},
		{"network", "reindex-names", "--after=" + after, "--through=" + through, "--batch=50", "--batch-pause=5s", "--max_networks=100"},
		{"network", "reindex-names", "--through=" + through, "--commit", "--expect=digest"},
	} {
		opts, err := parse(args)
		if err != nil {
			t.Fatal(args, err)
		}
		network, _ := opts.Bool("network")
		reindexNames, _ := opts.Bool("reindex-names")
		commit, _ := opts.Bool("--commit")
		expect, _ := opts.String("--expect")
		if !network || !reindexNames || commit != strings.Contains(strings.Join(args, " "), "--commit") || (expect == "digest") != commit {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"network", "reindex-names", "--commit"},
		{"network", "reindex-names", "--expect=digest"},
		{"network", "reindex-names", "--apply", "--expect=digest"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatal("accepted", args)
		}
	}
	// the options other commands share
	opts, err := parse([]string{"db", "scrub-network-create-secrets", "--after=" + after, "--through=" + through, "--batch=1000", "--batch-pause=5s"})
	if err != nil {
		t.Fatal(err)
	}
	if batch, err := opts.Int("--batch"); err != nil || batch != 1000 {
		t.Fatal("--batch changed", opts)
	}
	opts, err = parse([]string{"network", "cleanup-deleted", "--max_networks=7"})
	if err != nil {
		t.Fatal(err)
	}
	if maxNetworks, _ := opts.String("--max_networks"); maxNetworks != "7" {
		t.Fatal("--max_networks changed", opts)
	}
}

// Pure: the dry run's process is read only before it opens a database
// session, and main runs the command.
func TestNetworkReindexNamesDryRunProcessIsReadOnly(t *testing.T) {
	source, err := os.ReadFile("network_reindex_names.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	readOnly := strings.Index(text, "if !commit {\n\t\tserver.RequirePgReadOnly()\n\t}")
	run := strings.Index(text, "return runNetworkReindexNames(")
	if readOnly < 0 || run < readOnly {
		t.Fatal("the dry run opens a database session before its process is read only")
	}
	main, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(main), "os.Exit(networkReindexNamesCommand(opts))") {
		t.Fatal("main does not run the reindex-names command")
	}
}

// Pure: the scope and pace, with the defaults, and the command line that runs
// them again.
func TestNetworkReindexNamesOptions(t *testing.T) {
	defaults := model.DefaultNetworkNameIndexBackfillSettings()
	options, err := parseNetworkReindexNamesOptions("", "", "", "", "", false)
	if err != nil || options.after != nil || options.through != nil || *options.settings != *defaults {
		t.Fatal("defaults", options, err)
	}
	if flags := networkReindexNamesFlags(options); flags != "" {
		t.Fatal("default flags", flags)
	}

	after, through := server.NewId(), server.NewId()
	options, err = parseNetworkReindexNamesOptions(after.String(), through.String(), "50", "500ms", "100", true)
	if err != nil || *options.after != after || *options.through != through || options.settings.BatchSize != 50 || options.settings.BatchPause != 500*time.Millisecond || options.settings.MaxNetworks != 100 {
		t.Fatal("parsed", options, err)
	}
	if flags := networkReindexNamesFlags(options); flags != " --after="+after.String()+" --through="+through.String()+" --batch=50 --batch-pause=500ms --max_networks=100" {
		t.Fatal("flags", flags)
	}

	for _, bad := range []struct {
		after       string
		through     string
		batch       string
		batchPause  string
		maxNetworks string
		commit      bool
	}{
		{after: "not-an-id"},
		{through: "not-an-id"},
		// the commit runs the scope the dry run printed
		{commit: true},
		{batch: "0"},
		{batch: "201"},
		{batch: "many"},
		{batchPause: "-1s"},
		{batchPause: "soon"},
		{maxNetworks: "0"},
		{maxNetworks: "all"},
	} {
		if _, err := parseNetworkReindexNamesOptions(bad.after, bad.through, bad.batch, bad.batchPause, bad.maxNetworks, bad.commit); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// Pure: the census report prints the scope, the count of each class, the
// networks to index and the first of them by id, the rows to write and the
// digest.
func TestNetworkReindexNamesCensusReport(t *testing.T) {
	through := server.NewId()
	networkIds := []server.Id{}
	classes := []model.NetworkNameIndexClass{}
	for i := range 12 {
		networkIds = append(networkIds, server.NewId())
		if i%2 == 0 {
			classes = append(classes, model.NetworkNameIndexClassStale)
		} else {
			classes = append(classes, model.NetworkNameIndexClassMissing)
		}
	}
	census := &model.NetworkNameIndexBackfillCensus{
		Through: through,
		ClassCounts: map[model.NetworkNameIndexClass]int{
			model.NetworkNameIndexClassCurrent: 100,
			model.NetworkNameIndexClassStale:   6,
			model.NetworkNameIndexClassMissing: 6,
			model.NetworkNameIndexClassGuest:   40,
			model.NetworkNameIndexClassDrawn:   30,
			model.NetworkNameIndexClassProber:  2,
		},
		NetworkIds:         networkIds,
		Classes:            classes,
		ValueRowCount:      12,
		ProjectionRowCount: 120,
		UpdateRowCount:     12,
		Digest:             "synthetic-digest",
	}
	var out bytes.Buffer
	writeNetworkReindexNamesCensus(&out, census)
	want := strings.Join([]string{
		"scope: network ids after start through " + through.String(),
		"networks read: 184",
		"  current: 100 (indexed under its name)",
		"  stale: 6 (indexed under another name: to index)",
		"  missing: 6 (not indexed: to index)",
		"  guest: 40 (a guest's, never indexed: left)",
		"  drawn: 30 (a seedphrase sign-up's drawn name, which sign-up does not index: left)",
		"  prober: 2 (a prober's machine network: left)",
		"networks to index: 12 (stale 6, missing 6)",
		"rows to write: 144 (search_value 12, search_projection 120, search_value_update 12)",
		"  " + networkIds[0].String() + " stale",
		"  " + networkIds[1].String() + " missing",
	}, "\n") + "\n"
	if !strings.HasPrefix(out.String(), want) {
		t.Fatalf("the report begins\n%s\nwant\n%s", out.String(), want)
	}
	if !strings.Contains(out.String(), "  "+networkIds[9].String()+" missing\n  ... and 2 more\ndigest: synthetic-digest\n") || strings.Contains(out.String(), networkIds[10].String()) {
		t.Fatalf("the report lists the networks to index as\n%s", out.String())
	}
}

// The command end to end: the dry run's process is read only, writes nothing,
// and prints the networks to index by id, never by name; the commit of its
// digest indexes them; a dry run after it finds nothing to index.
func TestNetworkReindexNamesDryRunThenCommit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		staleId := server.NewId()
		model.Testing_CreateNetwork(ctx, staleId, "command-created-name", server.NewId())
		networkNameSearch.Add(ctx, "command-created-name", staleId, 0)
		// a rename before renames reindexed
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET network_name = 'command-renamed-name' WHERE network_id = $1`, staleId))
		})
		missingId := server.NewId()
		model.Testing_CreateNetwork(ctx, missingId, "command-missing-name", server.NewId())

		options, err := parseNetworkReindexNamesOptions("", missingId.String(), "", "0s", "", false)
		if err != nil {
			t.Fatal(err)
		}
		options.settings.ScanPause = 0

		server.RequirePgReadOnly()
		t.Cleanup(server.Testing_ReleasePgReadOnly)
		var stdout, stderr bytes.Buffer
		code := runNetworkReindexNames(ctx, &stdout, &stderr, options, false, "")
		// the process really was read only: a write on its path fails
		writeRefused := false
		func() {
			defer func() {
				writeRefused = recover() != nil
			}()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET network_name = network_name WHERE network_id = $1`, missingId))
			}, server.OptNoRetry())
		}()
		server.Testing_ReleasePgReadOnly()
		if code != 0 {
			t.Fatalf("dry run exit %d\n%s%s", code, stdout.String(), stderr.String())
		}
		if !writeRefused {
			t.Fatal("the dry run's process accepted a write")
		}
		dryRun := stdout.String()
		for _, line := range []string{
			"network reindex-names DRY RUN: nothing was changed\n",
			"networks to index: 2 (stale 1, missing 1)\n",
			"  " + staleId.String() + " stale\n",
			"  " + missingId.String() + " missing\n",
		} {
			if !strings.Contains(dryRun, line) {
				t.Fatalf("the dry run lacks %q:\n%s", line, dryRun)
			}
		}
		for _, networkName := range []string{"command-created-name", "command-renamed-name", "command-missing-name"} {
			if strings.Contains(dryRun+stderr.String(), networkName) {
				t.Fatalf("the dry run printed a network's name:\n%s", dryRun)
			}
		}
		// the database index, which every process's in-memory index follows
		storedSearch := search.NewSearchDb("network_name", search.SearchTypeFull)
		if storedSearch.AnyAround(ctx, "command-missing-name", 0) {
			t.Fatal("the dry run indexed a network")
		}
		commandPrefix := "to index exactly these: bringyourctl network reindex-names --through=" + missingId.String() + " --batch-pause=0s --commit --expect="
		i := strings.Index(dryRun, commandPrefix)
		if i < 0 {
			t.Fatalf("the dry run prints no commit command:\n%s", dryRun)
		}
		digest := strings.TrimSpace(dryRun[i+len(commandPrefix):])

		commitOptions, err := parseNetworkReindexNamesOptions("", missingId.String(), "", "0s", "", true)
		if err != nil {
			t.Fatal(err)
		}
		commitOptions.settings.ScanPause = 0
		stdout.Reset()
		stderr.Reset()
		if code := runNetworkReindexNames(ctx, &stdout, &stderr, commitOptions, true, digest); code != 0 {
			t.Fatalf("commit exit %d\n%s%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "network reindex-names COMMIT: indexed 2 of 2 networks in ") ||
			!strings.Contains(stdout.String(), "[audit]network reindex-names digest="+digest+" after=start through="+missingId.String()+" indexed=2\n") {
			t.Fatalf("the commit printed\n%s", stdout.String())
		}
		for _, networkName := range []string{"command-renamed-namx", "command-missing-namx"} {
			if !storedSearch.AnyAround(ctx, networkName, 1) {
				t.Errorf("after the commit the search misses a name one edit from %q", networkName)
			}
		}

		stdout.Reset()
		stderr.Reset()
		if code := runNetworkReindexNames(ctx, &stdout, &stderr, options, false, ""); code != 0 {
			t.Fatalf("second dry run exit %d\n%s%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "networks to index: 0 (stale 0, missing 0)\n") {
			t.Fatalf("the dry run after the commit printed\n%s", stdout.String())
		}
	})
}
