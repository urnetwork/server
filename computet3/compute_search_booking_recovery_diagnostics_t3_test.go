//go:build sidecar_pending && sidecar_testhooks && sidecar_ledger_diagnostics

package computet3

import "testing"

// The committed search should leave no unsettled fee after the booking worker
// resumes with its existing projection.
func TestSearchBookingRecoversAfterCommitWithRetainedRedisOnT3(t *testing.T) {
	runSearchBookingRecoveryT3(t, "compute_book.commit.after", false)
}

// A rebuilt projection should serve repeated reports and recognize a finished
// search attempt without adding another reservation.
func TestSearchBookingRecoversAfterCommitWithRebuiltRedisOnT3(t *testing.T) {
	runSearchBookingRecoveryT3(t, "compute_book.commit.after", true)
}
