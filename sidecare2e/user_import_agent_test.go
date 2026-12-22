//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-6 to IMP-10: what an import does once it runs, over the world of user_import_room_world_test.go. IMP-1 to IMP-5
// are in user_import_test.go.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The world itself: a Get of the fixture pack reaches a running room whose harness has a tainted run of its own.
func TestE2eUserImportRoomWorld(t *testing.T) {
	runUserImportRoomWorld(t, defaultUserImportRoomWorldSettings(), func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		reply, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "What can you do here?"})
		if err != nil {
			t.Fatal(err)
		}
		if reply.ModelStatus != 200 || reply.Answer == "" || room.model.count() == 0 {
			t.Fatalf("the import's turn got no answer from its room's model: %+v", reply)
		}
		runs, err := room.room.guest.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if room.runId == (sidecar.Id{}) || !runs.Tainted(room.runId) {
			t.Fatal("the import's run is not tainted")
		}
	})
}
