package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func parseCrashReportsArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

func TestCrashReportsCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{"crash-reports", "list"},
		{"crash-reports", "list", "--since=2026-12-01"},
		{"crash-reports", "list", "--since=2026-12-01T00:00:00Z", "--limit=5"},
		{"crash-reports", "get", "0123456789abcdef0123456789abcdef"},
	} {
		opts, err := parseCrashReportsArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		if crashReports, _ := opts.Bool("crash-reports"); !crashReports {
			t.Fatal("not crash-reports", args)
		}
	}
	for _, args := range [][]string{
		{"crash-reports"},
		{"crash-reports", "get"},
		{"crash-reports", "list", "extra"},
		{"crash-reports", "delete", "0123456789abcdef0123456789abcdef"},
	} {
		if _, err := parseCrashReportsArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// list prints one json object per stored report, the oldest first, and get
// prints the stored report; neither prints anything of the store's
// configuration.
func TestCrashReportsCommandOutput(t *testing.T) {
	ctx := context.Background()
	store := server.NewLocalBlobStore(t.TempDir(), model.CrashReportKeyPrefix)
	previousStore, previousNow := loadCrashReportStoreForCtl, crashReportsNow
	loadCrashReportStoreForCtl = func() (server.BlobStore, bool) { return store, true }
	crashReportsNow = func() time.Time { return time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC) }
	defer func() { loadCrashReportStoreForCtl, crashReportsNow = previousStore, previousNow }()

	settings := model.DefaultCrashReportSettings()
	signal := 11
	ids := []string{"00000000000000000000000000000001", "00000000000000000000000000000002"}
	for i, id := range ids {
		report, err := model.NormalizeCrashReport(&model.CrashReport{
			ReportId: id, Platform: "ios", Source: model.CrashReportSourceMetricKit, Kind: model.CrashReportKindCrash,
			AppVersion: "2026.12.8", Signal: &signal,
		}, settings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := model.StoreCrashReport(ctx, store, report, settings, time.Date(2026, 12, 7+i, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}

	run := func(args ...string) (int, string, string) {
		t.Helper()
		opts, err := parseCrashReportsArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := crashReportsCommand(opts, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	code, stdout, stderr := run("crash-reports", "list")
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if code != 0 || stderr != "" || len(lines) != 2 {
		t.Fatalf("list: %d %q %q", code, stdout, stderr)
	}
	var first model.CrashReportListing
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first.ReportId != ids[0] || first.StoredDay != "2026-12-07" || first.Platform != "ios" || first.Key != "crash/2026-12-07/ios/"+ids[0]+".json" {
		t.Fatalf("list's first line: %s", lines[0])
	}

	code, stdout, _ = run("crash-reports", "list", "--since=2026-12-08")
	if code != 0 || strings.Count(stdout, "\n") != 1 || !strings.Contains(stdout, ids[1]) {
		t.Fatalf("list since: %d %q", code, stdout)
	}
	code, stdout, _ = run("crash-reports", "list", "--limit=1")
	if code != 0 || strings.Count(stdout, "\n") != 1 || !strings.Contains(stdout, ids[0]) {
		t.Fatalf("list limit: %d %q", code, stdout)
	}
	if code, _, _ := run("crash-reports", "list", "--since=yesterday"); code != 2 {
		t.Fatalf("a bad --since: %d", code)
	}

	code, stdout, stderr = run("crash-reports", "get", ids[1])
	if code != 0 || stderr != "" {
		t.Fatalf("get: %d %q", code, stderr)
	}
	var stored model.StoredCrashReport
	if err := json.Unmarshal([]byte(stdout), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.StoredDay != "2026-12-08" || stored.Report.ReportId != ids[1] || stored.Report.AppVersion != "2026.12.8" {
		t.Fatalf("get: %s", stdout)
	}
	if code, _, _ := run("crash-reports", "get", "ffffffffffffffffffffffffffffffff"); code != 2 {
		t.Fatalf("get of an unknown report: %d", code)
	}

	loadCrashReportStoreForCtl = func() (server.BlobStore, bool) { return nil, false }
	if code, _, stderr := run("crash-reports", "list"); code != 1 || !strings.Contains(stderr, "storage is off") {
		t.Fatalf("storage off: %d %q", code, stderr)
	}
}
