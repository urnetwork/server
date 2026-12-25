package handlers

import (
	"testing"

	"github.com/urfoundation/sn/v2026/validator"
)

// The api's validator authority gauges (api/reserved_upload_authority_metrics.go)
// read the running lane through the production constructor's admission: after
// its first refresh it reports the finalized native head it read, at that
// head's chain time, and the runtime there as admitted. A testnet lane loads no
// production approval, so it has no approval window.
func TestSnReservedAttemptUploadReportsItsNativeStatus(t *testing.T) {
	authority := newSnReservedAttemptAuthority(t)
	owner := authority.start(t, 1)
	status := owner.NativeStatus()
	if status.HeadBlock != 101 || !status.HeadTime.Equal(authority.chainNow()) {
		t.Fatalf("head %d at %s, want 101 at %s", status.HeadBlock, status.HeadTime, authority.chainNow())
	}
	if !status.RuntimeAdmitted || status.Runtime != authority.deployment.NativeRuntime.Version || status.RuntimeObserved.IsZero() {
		t.Fatalf("runtime %+v admitted %v at %s, want the approved %+v admitted", status.Runtime, status.RuntimeAdmitted, status.RuntimeObserved, authority.deployment.NativeRuntime.Version)
	}
	if window, ok := owner.ApprovalWindow(); ok || window != (validator.ValidatorUploadApprovalWindow{}) {
		t.Fatalf("a testnet lane reports an approval window %+v", window)
	}
}
