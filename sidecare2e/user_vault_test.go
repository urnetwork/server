//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A team member discloses a run with or without its vault content. Erasing the
// private entry and its team projection preserves the proof and its signed gap.

package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Answers the phone's one-shot erasure read on its SDK callback thread.
type userVaultErasuresCallback func(*sdk.SidecarErasures, error)

// Sends the SDK result back to the test without asserting on the callback thread.
func (self userVaultErasuresCallback) Result(result *sdk.SidecarErasures, err error) {
	self(result, err)
}

// Reads the current authenticated erasure list from the app's EVS component.
func readUserVaultErasures(t testing.TB, ctx context.Context, evs *sdk.SidecarEvs, logId sidecar.Id) *sdk.SidecarErasureList {
	t.Helper()
	repoId, err := sdk.ParseId(logId.String())
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		result *sdk.SidecarErasures
		err    error
	}
	answers := make(chan answer, 1)
	evs.Erasures(repoId, userVaultErasuresCallback(func(result *sdk.SidecarErasures, err error) {
		answers <- answer{result: result, err: err}
	}))
	select {
	case reply := <-answers:
		if reply.err != nil || reply.result == nil || !reply.result.Ok || reply.result.Erasures == nil {
			t.Fatalf("the phone could not read erasures for %s: %+v, %v", logId, reply.result, reply.err)
		}
		return reply.result.Erasures
	case <-ctx.Done():
		t.Fatalf("the phone's erasure read for %s timed out: %v", logId, ctx.Err())
		return nil
	}
}

// An erasure must name exactly one live entry and requires a person's decision.
func eraseUserVaultEntry(t testing.TB, ctx context.Context, record *sidecar.SidecarRecord, logId, entryId sidecar.Id) *sidecar.RecordEraseResult {
	t.Helper()
	eraser := record.Eraser()
	args := &sidecar.RecordEraseArgs{LogId: logId, EntryIds: []sidecar.Id{entryId}, Reason: sidecar.RecordErasureReasonPerson}
	plan, err := eraser.Plan(ctx, args)
	if err != nil || plan == nil || len(plan.Items) != 1 || plan.Items[0].EntryId != entryId || plan.Items[0].Erased || plan.Items[0].CopyCount != 1 {
		t.Fatalf("preview erasure of one live entry: %v", err)
	}
	if result, err := eraser.Erase(ctx, args); result != nil || !errors.Is(err, sidecar.ErrRecordEraseUnconfirmed) {
		t.Fatalf("the unconfirmed erasure was not refused: %v", err)
	}
	args.Confirmed = true
	result, err := eraser.Erase(ctx, args)
	if err != nil || result == nil || !slices.Equal(result.Erased, args.EntryIds) || len(result.Missing) != 0 || len(result.Keys) != 1 || result.Entry == nil {
		t.Fatalf("erase the confirmed entry in log %s: %v", logId, err)
	}
	return result
}
