//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Opens a normal durable run for the fixture.
func newUserSafeRun(ctx context.Context, t testing.TB, runs *sidecar.RunStore) sidecar.Id {
	t.Helper()
	id := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: id, Harness: sidecar.HarnessRunHarnessName}); err != nil {
		t.Fatal(err)
	}
	return id
}
