package model

// Where a network's log is while the plan's rows do not read: an error to whoever asks and 503 on the log's routes, never
// a raise, which a device was answered 500 for, and never one of the two answers. A binary that links no group of the
// sidecar's reads the plan first, so there a store that does not answer meets this at once.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
)

func TestNetworkLogLocalIsAnErrorWhereThePlanDoesNotRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "log-local-unread", server.NewId())
		if local, _, err := NetworkLogLocal(ctx, networkId); err != nil || !local {
			t.Fatalf("a network that keeps its own log: local %t, %v", local, err)
		}
		defer forceTableUnavailable(ctx, "transfer_balance")()

		var local, inGrace bool
		var err error
		checks := map[string]error{}
		if r := server.HandleError(func() {
			local, inGrace, err = NetworkLogLocal(ctx, networkId)
			checks["an append"] = ConfigLogAppendLocalCheck(ctx, networkId)
			checks["a read"] = ConfigLogReadLocalCheck(ctx, networkId)
		}); r != nil {
			t.Fatalf("a plan that does not read is raised to whoever asks: %v", r)
		}
		if err == nil || local || inGrace {
			t.Errorf("a plan that does not read: local %t, in grace %t, %v", local, inGrace, err)
		}
		for what, check := range checks {
			var refusal *ConfigLogError
			if !errors.As(check, &refusal) || refusal.Status != http.StatusServiceUnavailable || refusal.Code != "unavailable" {
				t.Errorf("%s while the plan does not read: %v, want 503 unavailable", what, check)
			}
		}
	})
}
