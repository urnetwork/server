//go:build sidecar_pending

package model

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The way home is open for a network whose log is here and whose plan keeps nothing with us, and for no other: not
// where the log is with the network, not while a plan stores here, and not once the log has moved.
func TestStorageGoesHomeOncePlanKeepsNothingHere(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
		networkId := testingSidecarLimitNetwork(t, ctx)
		open := func() bool {
			limits := &sidecar.QuotaLimits{}
			answer := NetworkStorageHomeLimits(ctx, networkId, limits)
			connect.AssertEqual(t, limits.StorageHomeOpen, false)
			return answer.StorageHomeOpen
		}
		connect.AssertEqual(t, open(), false)
		connect.AssertEqual(t, Testing_HoldNetworkLog(ctx, networkId), nil)
		// its log itself, which is what a move takes home
		chain := sha256.Sum256(append([]byte("hosted log "), networkId.Bytes()...))
		advanced, err := AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, advanced, true)
		connect.AssertEqual(t, open(), true)
		// Pro keeps its own storage too
		now := server.NowUtc()
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		connect.AssertEqual(t, open(), true)

		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: false})
		connect.AssertEqual(t, open(), false)
		restore()

		moved, err := SetNetworkLogMoved(ctx, networkId, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, moved, true)
		connect.AssertEqual(t, open(), false)
		connect.AssertEqual(t, NetworkStorageHomeLimits(ctx, networkId, nil) == nil, true)
	})
}
