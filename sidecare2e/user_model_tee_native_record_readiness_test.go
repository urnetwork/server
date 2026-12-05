//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An explicit, unscheduled readiness probe for the native one-shot record.
package sidecare2e

import (
	"context"
	"strings"
	"testing"
)

// After the one-shot terminal answers, the call's signed model receipt
// must preserve its attestation for the independently enrolled reader.
func TestE2eUserModel4NativeTeeRecordReadiness(t *testing.T) {
	runUserModel4SelectionFixture(t, func(t testing.TB, ctx context.Context, fixture *userModel4SelectionFixture) {
		if entries := fixture.readCalls(t, ctx); len(entries) != 0 {
			t.Fatalf("the peer read %d prior model calls", len(entries))
		}
		path := fixture.newPath(t, ctx, nil)
		fixture.install(t, path)
		output, err := fixture.infer(ctx, userPolicyTee)
		if err != nil || !strings.Contains(output, userTeeAnswer) {
			t.Fatalf("the selected fixture model did not answer through the native terminal: %q, %v", output, err)
		}
		checkUserModel4EvidenceTrace(t, path, 1, nil)
		fixture.requireNoSpend(t, ctx)
		entries := fixture.readCalls(t, ctx)
		t.Log("MODEL-4 native record witness: scripted evidence accepted by fixture, native answer observed, zero spend")
		if len(entries) != 1 || strings.Contains(output, "was not recorded") {
			t.Fatalf("one-shot infer must preserve one signed TEE model call: peer read %d, terminal output %q", len(entries), output)
		}
		runId := fixture.checkRecord(t, entries[0], nil)
		runs, err := fixture.owner.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		run, err := runs.Get(runId)
		if err != nil || run == nil || run.RunId != runId || run.Harness != "ur-infer" {
			t.Fatalf("the peer record did not name the terminal's own one-shot run: %v", err)
		}
	})
}
