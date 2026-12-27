//go:build sidecar_pending

// The push sender's token store on a private database with MG8 (SDK-M8-10; §18.7's step 4): a vendor's rejection
// tombstones the row at the revision read, and a store that cannot be reached answers an error on the sender's own
// worker, which nothing above it recovers.
package taskworker

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestWakeTokenStoreAnswersAnEndedContextWithAnError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, clientId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "wakestore", server.NewId())
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
		set, err := model.SetPushToken(ctx, clientId, pushservice.WakePlatformApns, "synthetic-apns-token", nil)
		if err != nil {
			t.Fatal(err)
		}
		store := wakeTokenStore{}

		ended, cancel := context.WithCancel(ctx)
		cancel()
		tombstoned, err := store.TombstoneIfRevision(ended, connect.Id(clientId), set.Row.Rev)
		if tombstoned || err == nil {
			t.Fatalf("an ended context answered %t, %v", tombstoned, err)
		}
		if row, err := model.GetPushToken(ctx, clientId); err != nil || row.Tombstone() || row.Rev != set.Row.Rev {
			t.Fatalf("the row after it: %v, %v", row, err)
		}

		// the same rejection, with the store there
		if tombstoned, err := store.TombstoneIfRevision(ctx, connect.Id(clientId), set.Row.Rev); err != nil || !tombstoned {
			t.Fatalf("the rejection answered %t, %v", tombstoned, err)
		}
		if row, err := model.GetPushToken(ctx, clientId); err != nil || !row.Tombstone() {
			t.Fatalf("the row after the rejection: %v, %v", row, err)
		}
	})
}
