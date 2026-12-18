// Exercise fresh databases, partially reconciled incidents and changes
// between admissions. No request here opens a database.
package server

import (
	"context"
	"errors"
	"testing"
)

// Only exact incident markers authorize a recovery step. Every incomplete
// or ambiguous suffix leaves both classes held.
func TestSidecarRecoveryMarker(t *testing.T) {
	const legacy = "sidecar-restore incident=dec18_A.2"
	for _, test := range []struct {
		comment  string
		id       string
		compute  bool
		feedback bool
	}{
		{"", "", false, false},
		{"ordinary database", "", false, false},
		{legacy, "dec18_A.2", true, true},
		{legacy + " quarantine=compute,feedback", "dec18_A.2", true, true},
		{legacy + " quarantine=compute", "dec18_A.2", true, false},
		{legacy + " quarantine=feedback", "dec18_A.2", false, true},
		{legacy + " quarantine=none", "dec18_A.2", false, false},
		{legacy + " quarantine=feedback,compute", "", true, true},
		{legacy + " quarantine=none,compute", "", true, true},
		{legacy + " quarantine=none ", "", true, true},
		{legacy + " quarantine=compute quarantine=none", "", true, true},
		{legacy + "\n", "", true, true},
		{" " + legacy, "", true, true},
		{"sidecar-restore incident= quarantine=none", "", true, true},
		{"SIDECAR-RESTORE incident=a quarantine=none", "", true, true},
		{"sidecar-restore incident=bad/id", "", true, true},
	} {
		if id := SidecarRestoreIncident(test.comment); id != test.id {
			t.Errorf("comment %q names %q, want %q", test.comment, id, test.id)
		}
		read := func(context.Context) (string, error) { return test.comment, nil }
		for service, want := range map[string]bool{"compute": test.compute, "feedback": test.feedback} {
			if got := sidecarRecoveryHeld(t.Context(), service, &SidecarConfig{}, read); got != want {
				t.Errorf("%s held %t with %q, want %t", service, got, test.comment, want)
			}
		}
	}
}

// A global clear must never clear either unresolved class, and a failed
// lookup or canceled request can never grant access.
func TestSidecarRecoveryAdmission(t *testing.T) {
	reads := 0
	comment := ""
	var readErr error
	read := func(ctx context.Context) (string, error) {
		reads++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded admission")
		}
		return comment, readErr
	}
	for _, config := range []*SidecarConfig{nil, {failedFirstRead: true}, {restoreHold: true}} {
		if !sidecarRecoveryHeld(t.Context(), "compute", config, read) {
			t.Fatal("unavailable host authority opened admission")
		}
	}
	config := &SidecarConfig{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !sidecarRecoveryHeld(ctx, "compute", config, read) || !sidecarRecoveryHeld(t.Context(), "other", config, read) || !sidecarRecoveryHeld(t.Context(), "feedback", config, nil) || reads != 0 {
		t.Fatal("an ineligible admission reached the primary or opened")
	}
	held := func() bool { return sidecarRecoveryHeld(t.Context(), "compute", config, read) }
	if held() {
		t.Fatal("fresh database held")
	}
	comment = "sidecar-restore incident=A quarantine=compute,feedback"
	if !held() || !held() {
		t.Fatal("quarantine lost after a previous admission")
	}
	comment = "sidecar-restore incident=A quarantine=feedback"
	if held() {
		t.Fatal("independently reconciled class held")
	}
	readErr = errors.New("lookup failed")
	if !held() || reads != 5 {
		t.Fatalf("lookup failure or stale authority, reads %d", reads)
	}
}

// A failed refresh preserves the previously accepted hold, including for
// a running host that admitted work earlier.
func TestSidecarRecoveryRefresh(t *testing.T) {
	defer Testing_PushSidecarConfig("sidecar:\n  restore_hold: false\n")()
	read := func(context.Context) (string, error) { return "", nil }
	if sidecarRecoveryHeld(t.Context(), "feedback", CurrentSidecarConfig(), read) {
		t.Fatal("initial clear refused")
	}
	defer Testing_RereadSidecarConfig("sidecar:\n  restore_hold: true\n")()
	if !sidecarRecoveryHeld(t.Context(), "feedback", CurrentSidecarConfig(), read) {
		t.Fatal("late hold ignored")
	}
	defer Testing_RereadSidecarConfig("sidecar: [")()
	if !sidecarRecoveryHeld(t.Context(), "feedback", CurrentSidecarConfig(), read) {
		t.Fatal("failed refresh cleared a hold")
	}
	defer Testing_RereadSidecarConfig("sidecar:\n  restore_hold: false\n")()
	if sidecarRecoveryHeld(t.Context(), "feedback", CurrentSidecarConfig(), read) {
		t.Fatal("authorized host clear ignored")
	}
}
