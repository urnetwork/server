package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// A plain directory, such as an encrypted dataset's mount point while the
// dataset is not mounted, is refused.
func TestRequireOwnMountRefusesAPlainDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "usage-archive")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := requireOwnMount(dir); err == nil {
		t.Fatal("a plain directory passed as a mount point")
	}
}

// The resource needs its user, authority and db; a missing file fails.
func TestConnectNeedsTheResourceFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pg.yml")
	if err := os.WriteFile(path, []byte("user: u\npassword: p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(t.Context(), path); err == nil {
		t.Fatal("a resource without authority and db connected")
	}
	if _, err := connect(t.Context(), filepath.Join(dir, "absent.yml")); err == nil {
		t.Fatal("a missing resource connected")
	}
}

// The export runs under --floor=rolling, as the backup host's unit sets it: no
// date, so it copies every week that ended 25 days before now (42 before
// 2026-11-23). A date still binds once it is the earlier; a time or anything
// else is refused, so the unit fails rather than copy under a floor nobody
// set.
func TestExportFloor(t *testing.T) {
	now := time.Date(2026, 11, 21, 22, 30, 0, 0, time.UTC)
	floor, effective, err := exportFloor("rolling", now)
	if err != nil || !floor.Equal(usagearchive.RollingCloseTimeFloor) || !effective.Equal(time.Date(2026, 10, 27, 22, 30, 0, 0, time.UTC)) {
		t.Fatalf("rolling: floor %s, in force %s, %v", floor, effective, err)
	}
	// the unit's floor until 2026-11-21, 2026-11-05: 25 days bind it on
	// 11-21, the date from 2026-11-30
	for _, test := range []struct {
		now       time.Time
		effective time.Time
	}{
		{now, time.Date(2026, 10, 27, 22, 30, 0, 0, time.UTC)},
		{time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)},
		{time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)},
		{time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)},
	} {
		floor, effective, err := exportFloor("2026-11-05", test.now)
		if err != nil || !floor.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) || !effective.Equal(test.effective) {
			t.Fatalf("2026-11-05 at %s: floor %s, in force %s, %v", test.now, floor, effective, err)
		}
	}
	for _, value := range []string{"", "Rolling", "2026-11-05T00:00:00Z", "11/05/2026"} {
		if _, _, err := exportFloor(value, now); err == nil {
			t.Fatalf("--floor=%q was accepted", value)
		}
	}
}

// A run that stopped at --max-duration inside a week succeeds when it kept
// parts of the week, which the next run resumes after: a week bigger than one
// run's time takes several runs, and each must not fail (UsageArchiveExportFailed)
// or leave the last success to age into a page (UsageArchiveExportStale). One
// that kept nothing fails, as does any other error.
func TestKeptPartsAtDeadline(t *testing.T) {
	kept := fmt.Errorf("export st_provider_usage_archive_w20261116: %w", &usagearchive.ExportStopped{Parts: 3, PartsThisRun: 2})
	if !keptPartsAtDeadline(kept) {
		t.Fatal("a run that kept parts at its deadline failed")
	}
	none := fmt.Errorf("export st_provider_usage_archive_w20261116: %w", &usagearchive.ExportStopped{Parts: 3, PartsThisRun: 0})
	if keptPartsAtDeadline(none) {
		t.Fatal("a run that kept no part at its deadline succeeded")
	}
	for _, err := range []error{nil, usagearchive.ErrExportDeadline, errors.New("the batch's lock timed out")} {
		if keptPartsAtDeadline(err) {
			t.Fatalf("%v counted as parts kept", err)
		}
	}
}
