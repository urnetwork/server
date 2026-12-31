package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The root cause for a crash report resent across midnight (utc): a report is
// keyed by the day it was stored, so its resend, whose first send's answer was
// lost seconds before midnight, met no key the next day and was stored again.
// It is stored once.
func TestCrashReportResentAcrossMidnightIsStoredOnce(t *testing.T) {
	ctx := context.Background()
	store := server.NewLocalBlobStore(t.TempDir(), CrashReportKeyPrefix)
	settings := DefaultCrashReportSettings()
	report, err := NormalizeCrashReport(crashReportTestReport(crashReportTestId), settings)
	if err != nil {
		t.Fatal(err)
	}
	beforeMidnight := time.Date(2026, 12, 7, 23, 59, 58, 0, time.UTC)

	created, err := StoreCrashReport(ctx, store, report, settings, beforeMidnight)
	if err != nil || !created {
		t.Fatal("store", created, err)
	}
	// the resend, its first send's answer lost
	created, err = StoreCrashReport(ctx, store, report, settings, beforeMidnight.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	objects, err := store.List(ctx, store.Prefix()+"/")
	if err != nil {
		t.Fatal(err)
	}
	storedCount := 0
	for _, object := range objects {
		if strings.HasSuffix(object.Key, "/"+report.ReportId+".json") {
			storedCount += 1
		}
	}
	if storedCount != 1 || created {
		t.Fatalf("a report sent on both sides of midnight was stored %d times (created again %t), want once", storedCount, created)
	}
}
