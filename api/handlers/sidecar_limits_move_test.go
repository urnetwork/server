//go:build sidecar_pending

package handlers

// GET /sidecar/limits of a network whose log a device moved to our servers: whether its files are taken yet, and what
// they wait for. A log that has always been with us, and a move that isn't through, say nothing of it.

import (
	"net/http"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestSidecarLimitsRouteSaysWhatAMoveWaitsFor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "limits-move", userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
		byJwt := session.NewByJwt(networkId, userId, "limits-move", false, false)
		read := func() *sidecar.QuotaLimits {
			t.Helper()
			status, limits, _ := testSidecarLimitsCall(t, ctx, "Bearer "+byJwt.Client(deviceId, clientId).Testing_Sign())
			connect.AssertEqual(t, status, http.StatusOK)
			return limits
		}
		if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 3, make([]byte, 32), false); err != nil {
			t.Fatal(err)
		}
		if limits := read(); limits.Move != nil || limits.StorageHosted == nil || !*limits.StorageHosted {
			t.Errorf("a log that no device moved: %+v", limits)
		}
		if read().StorageMoveOpen {
			t.Error("a move is open with storage_move off")
		}
		func() {
			defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
			defer server.Testing_PushSidecarConfig("sidecar:\n  storage_move: {enabled: true}\n")()
			if !read().StorageMoveOpen {
				t.Error("no move is open with storage_move on")
			}
		}()
		arrival := func(state model.NetworkLogArrivalState) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_log_arrival (network_id, move_id, state, sidecar_id, genesis_sha256, version, chain, state_time)
					VALUES ($1, $2, $3, $4, $5, 3, $5, $6)
					ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state
				`, networkId, server.NewId(), int16(state), server.NewId(), make([]byte, 32), server.NowUtc()))
			})
		}
		arrival(model.NetworkLogArrivalWriting)
		if limits := read(); limits.Move != nil {
			t.Errorf("a move that isn't through: %+v", limits.Move)
		}
		arrival(model.NetworkLogArrivalAdopted)
		if move := read().Move; move == nil || move.Files || move.Wait != sidecar.QuotaStorageMoveWaitPayment {
			t.Errorf("a moved log of a network without a plan: %+v", move)
		}
	})
}

// Files are taken with a plan and the credit for what it does not include, and the first of the two that lacks is named.
func TestNetworkStorageCreditNamesWhatAMoveWaitsFor(t *testing.T) {
	for _, test := range []struct {
		credit model.NetworkStorageCredit
		wait   string
	}{
		{credit: model.NetworkStorageCredit{MissingNanoUsd: 5}, wait: sidecar.QuotaStorageMoveWaitPayment},
		{credit: model.NetworkStorageCredit{Paid: true, MissingNanoUsd: 5}, wait: sidecar.QuotaStorageMoveWaitCredit},
		{credit: model.NetworkStorageCredit{Paid: true, RoomByteCount: 7}},
	} {
		move := test.credit.Move()
		if move.Wait != test.wait || move.Files != (test.wait == "") || move.MissingNanoUsd != test.credit.MissingNanoUsd || move.RoomByteCount != test.credit.RoomByteCount {
			t.Errorf("%+v: %+v", test.credit, move)
		}
	}
}
