package main

// bringyourctl crash-reports: the crash and hang reports the apps sent when
// their users answered Send (server model/crash_report_model.go), read from
// MinIO with the host's vault (minio.yml `feedback_log_bucket`). Read only.
//
//	bringyourctl crash-reports list [--since=<since>] [--limit=<n>]
//	    one json object per line, the oldest first: report_id, platform,
//	    stored_day, key, byte_count
//	bringyourctl crash-reports get <report_id>
//	    the stored report, json: stored_day and report
//
// It prints the reports and their places, never a credential.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// the store and the clock, replaced by tests
var loadCrashReportStoreForCtl = model.LoadCrashReportStore
var crashReportsNow = time.Now

func crashReportsCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	store, ok := loadCrashReportStoreForCtl()
	if !ok {
		fmt.Fprintln(stderr, "crash report storage is off: vault minio.yml names no feedback_log_bucket")
		return 1
	}
	ctx := context.Background()
	settings := model.DefaultCrashReportSettings()
	if list, _ := opts.Bool("list"); list {
		return crashReportsList(ctx, store, opts, settings, stdout, stderr)
	}
	if get, _ := opts.Bool("get"); get {
		reportId, _ := opts.String("<report_id>")
		stored, err := model.GetCrashReport(ctx, store, reportId, settings)
		if errors.Is(err, model.ErrCrashReportNotFound) {
			fmt.Fprintf(stderr, "no crash report %q\n", reportId)
			return 2
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := json.NewEncoder(stdout).Encode(stored); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stderr, "usage: bringyourctl crash-reports list|get")
	return 2
}

func crashReportsList(
	ctx context.Context,
	store server.BlobStore,
	opts docopt.Opts,
	settings *model.CrashReportSettings,
	stdout io.Writer,
	stderr io.Writer,
) int {
	since := crashReportsNow().UTC().Add(-settings.Retention)
	if sinceText, _ := opts.String("--since"); sinceText != "" {
		parsed, err := parseCrashReportsSince(sinceText)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		since = parsed
	}
	limit := 0
	if limitText, _ := opts.String("--limit"); limitText != "" {
		n, err := strconv.Atoi(limitText)
		if err != nil || n < 0 {
			fmt.Fprintf(stderr, "--limit must be a whole number, not %q\n", limitText)
			return 2
		}
		limit = n
	}
	listings, err := model.ListCrashReports(ctx, store, since, limit)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	encoder := json.NewEncoder(stdout)
	for _, listing := range listings {
		if err := encoder.Encode(listing); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	return 0
}

// A day (YYYY-MM-DD) or an RFC 3339 time.
func parseCrashReportsSince(text string) (time.Time, error) {
	if day, err := time.Parse("2006-01-02", text); err == nil {
		return day, nil
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--since must be a day (YYYY-MM-DD) or an RFC 3339 time, not %q", text)
}
