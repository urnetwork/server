// A client never contracts with itself (errContractSelfPair).
package controller

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A request whose destination is the requesting client is refused as Invalid,
// and nothing is created or escrowed. The client provides every mode and its
// network holds a balance, so each request would otherwise create a contract
// whose source, destination and payer are one client and network: a direct
// one, a force-stream one and a companion one.
func TestCreateContractRefusesSelfPair(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		networkId, clientId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "self-pair-fixture-"+networkId.String(), server.NewId())
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "self-pair", "fixture")
		model.SetProvide(ctx, clientId, map[model.ProvideMode][]byte{
			model.ProvideModeNetwork: bytes.Repeat([]byte{41}, 32),
			model.ProvideModePublic:  bytes.Repeat([]byte{42}, 32),
			model.ProvideModeStream:  bytes.Repeat([]byte{43}, 32),
		})
		server.Raise(model.AddBasicTransferBalance(ctx, networkId, 16*1024*1024, server.NowUtc(), server.NowUtc().Add(time.Hour)))

		forceStream := true
		streamVersion := uint32(connect.DefaultStreamVersion)
		for _, createContract := range []*protocol.CreateContract{
			{DestinationId: clientId.Bytes(), TransferByteCount: 1024 * 1024, StreamVersion: &streamVersion, RequestId: server.NewId().Bytes()},
			{DestinationId: clientId.Bytes(), TransferByteCount: 1024 * 1024, StreamVersion: &streamVersion, ForceStream: &forceStream},
			{DestinationId: clientId.Bytes(), TransferByteCount: 1024 * 1024, Companion: true},
		} {
			companion := "false"
			if createContract.Companion {
				companion = "true"
			}
			before := rejectionCount(t, "internal", "self_pair", companion)
			frames, err := CreateContract(ctx, clientId, createContract, connect.DefaultContractManagerSettings())
			if err != nil || len(frames) != 1 {
				t.Fatalf("self-pair request (companion=%s) did not get one answer: %v", companion, err)
			}
			message, err := connect.FromFrame(frames[0])
			returnConnectControlFrames(frames)
			if err != nil {
				t.Fatal(err)
			}
			result, ok := message.(*protocol.CreateContractResult)
			if !ok {
				t.Fatalf("self-pair request (companion=%s) was answered %T", companion, message)
			}
			if result.Contract != nil {
				t.Fatalf("self-pair request (companion=%s) created a contract", companion)
			}
			if result.Error == nil || *result.Error != protocol.ContractError_Invalid {
				t.Fatalf("self-pair request (companion=%s) was answered %v, want Invalid", companion, result.Error)
			}
			if got := rejectionCount(t, "internal", "self_pair", companion); got != before+1 {
				t.Fatalf("self-pair refusal (companion=%s) was not counted: %v -> %v", companion, before, got)
			}
		}

		var contractCount int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM transfer_contract WHERE source_id = $1 OR destination_id = $1`,
				clientId,
			).Scan(&contractCount))
		})
		if contractCount != 0 {
			t.Fatalf("self-pair requests left %d contracts", contractCount)
		}
		if openByteCount := model.GetOpenTransferByteCount(ctx, networkId); openByteCount != 0 {
			t.Fatalf("self-pair requests escrowed %d bytes", openByteCount)
		}
	})
}
