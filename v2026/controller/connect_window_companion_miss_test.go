package controller

// A window client hears its exit on the exit's return lane, a companion
// contract that answers the window's own forward contract. A client built
// before connect cf682f2d (2026-12-10) sent a network quality hint on that lane
// once its forward lane went idle: a companion contract request toward the
// exit, whose origin is a contract the exit holds open toward the window. An
// idle exit holds none, and the platform answered Reliability, on which that
// client's window retires the exit and excludes it from its next picks
// (multiClientWindow.contractStatusFromClient). Android sends the hint on every
// change of cell bars or type. These tests drive the real CreateContract
// against the test database with a real origin notification owner.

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

// Whether the window of a client built before connect cf682f2d retires its
// exit on this answer to a request toward it: Reliability, to a forward or a
// companion request alike (multiClientWindow.contractStatusFromClient at the
// 2026.11.28 release).
func oldWindowRetiresExit(result *protocol.CreateContractResult) bool {
	return result.Error != nil && *result.Error == protocol.ContractError_Reliability
}

// A window of a device: a client derived from the device's own client, as a
// multi-client window authenticates, which provides only on Stream, for its
// exit's return traffic.
func createWindowCompanionTestWindow(ctx context.Context, networkId server.Id, deviceId server.Id, deviceClientId server.Id) server.Id {
	windowId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		createTime := server.NowUtc()
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (
					client_id,
					network_id,
					device_id,
					description,
					create_time,
					auth_time,
					source_client_id
				)
				VALUES ($1, $2, $3, $4, $5, $5, $6)
			`,
			windowId,
			networkId,
			deviceId,
			"synthetic window",
			createTime,
			deviceClientId,
		))
	})
	model.SetProvide(ctx, windowId, map[model.ProvideMode][]byte{
		model.ProvideModeStream: bytes.Repeat([]byte{44}, 32),
	})
	return windowId
}

// An exit in a network of its own, providing in modes: publicly and on Stream,
// as a current provider does, when nil.
func createWindowCompanionTestExit(ctx context.Context, modes map[model.ProvideMode][]byte) server.Id {
	if modes == nil {
		modes = map[model.ProvideMode][]byte{
			model.ProvideModePublic: bytes.Repeat([]byte{41}, 32),
			model.ProvideModeStream: bytes.Repeat([]byte{42}, 32),
		}
	}
	exitNetworkId, exitId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, exitNetworkId, "window-companion-exit-"+exitNetworkId.String(), server.NewId())
	model.Testing_CreateDevice(ctx, exitNetworkId, server.NewId(), exitId, "synthetic exit", "synthetic")
	model.SetProvide(ctx, exitId, modes)
	return exitId
}

// One contract request with the given lane, decoded.
func createWindowCompanionTestContract(
	t testing.TB,
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
	companion bool,
	senderRole *protocol.SequenceRole,
) *protocol.CreateContractResult {
	t.Helper()
	frames, err := CreateContract(ctx, sourceId, &protocol.CreateContract{
		DestinationId:     destinationId.Bytes(),
		TransferByteCount: uint64(1024 * 1024),
		Companion:         companion,
		SenderRole:        senderRole,
	}, connect.DefaultContractManagerSettings())
	defer returnConnectControlFrames(frames)
	if err != nil || len(frames) != 1 {
		t.Fatalf("contract request failed: frames=%d err=%v", len(frames), err)
	}
	message, err := connect.FromFrame(frames[0])
	result, ok := message.(*protocol.CreateContractResult)
	if err != nil || !ok {
		t.Fatalf("contract result was not decoded: %v", err)
	}
	return result
}

func windowCompanionTestAnswer(result *protocol.CreateContractResult) string {
	switch {
	case result.Contract != nil:
		return "a contract"
	case result.Error == nil:
		return "nothing"
	default:
		return result.Error.String()
	}
}

// An idle window's network quality hint toward its exit, as a client built
// before connect cf682f2d sends it: a companion request, with the sender lane
// it reports and from a client that reports none. The exit holds no contract
// open toward the window, so there is no origin. The answer, the first and its
// repeat, from the recorded refusal without a read where the pair's bucket was
// acknowledged first, is Setup, on which no client version retires the exit.
// Before, it was Reliability. The controls
// keep Reliability: the exit's return traffic to a window with no forward
// contract, a window's forward request that falls back to a Stream companion
// with no origin, and a window's companion request toward an exit that was
// retired.
func TestCreateContractWindowCompanionMissLeavesItsExitToAnOldClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, closeOwner := newRouteRejectionOwnerContext(context.Background())
		defer closeOwner()
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()

		networkId, deviceId, deviceClientId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "window-companion-"+networkId.String(), server.NewId())
		model.Testing_CreateDevice(ctx, networkId, deviceId, deviceClientId, "synthetic device", "synthetic")
		server.Raise(model.AddBasicTransferBalance(ctx, networkId, 64*1024*1024, server.NowUtc(), server.NowUtc().Add(time.Hour)))
		exitId := createWindowCompanionTestExit(ctx, nil)

		// two windows with the exit: the first holds its forward contract, the
		// second none, and the exit holds nothing open toward either
		windowIds := []server.Id{}
		for i, senderRole := range []*protocol.SequenceRole{protocol.SequenceRole_SequenceRoleClient.Enum(), nil} {
			windowId := createWindowCompanionTestWindow(ctx, networkId, deviceId, deviceClientId)
			windowIds = append(windowIds, windowId)
			if i == 0 {
				if forward := createWindowCompanionTestContract(t, ctx, windowId, exitId, false, senderRole); forward.Contract == nil {
					t.Fatalf("the window's forward contract was refused: %s", windowCompanionTestAnswer(forward))
				}
				// once per owner and bucket: the second pair's may be the same
				awaitRouteRejectionBucket(t, ctx, windowId, exitId)
			}

			observed, statements, closeScope := observeRouteRejectionStatements(t, ctx)
			hint := createWindowCompanionTestContract(t, observed, windowId, exitId, true, senderRole)
			hintReads := statements.take()
			repeat := createWindowCompanionTestContract(t, observed, windowId, exitId, true, senderRole)
			repeatReads := statements.take()
			closeScope()
			for _, answer := range []*protocol.CreateContractResult{hint, repeat} {
				if answer.Contract != nil || answer.Error == nil || *answer.Error != protocol.ContractError_Setup || oldWindowRetiresExit(answer) {
					t.Fatalf("an idle window's companion request toward its exit (sender role %v) was answered %s, want Setup, on which no window retires its exit", senderRole, windowCompanionTestAnswer(answer))
				}
			}
			if len(hintReads) == 0 {
				t.Fatal("the first companion request read nothing")
			}
			// the first pair's bucket was acknowledged before its request, so its
			// refusal is recorded and the repeat is answered from it
			if _, recorded := model.GetContractOriginNotifications(ctx).RouteRejection(windowId, exitId, true); i == 0 && (!recorded || len(repeatReads) != 0) {
				t.Fatalf("the repeat was not answered from the recorded refusal: recorded=%t statements=%d", recorded, len(repeatReads))
			}
		}

		// the exit's return traffic rides the first window's forward contract
		if result := createWindowCompanionTestContract(t, ctx, exitId, windowIds[0], true, protocol.SequenceRole_SequenceRoleServer.Enum()); result.Contract == nil {
			t.Fatalf("the exit's companion request toward the window's forward contract was answered %s, want a contract", windowCompanionTestAnswer(result))
		}
		// and finds no origin toward the second, which is gone for it
		if result := createWindowCompanionTestContract(t, ctx, exitId, windowIds[1], true, protocol.SequenceRole_SequenceRoleServer.Enum()); !oldWindowRetiresExit(result) {
			t.Fatalf("the exit's companion request toward a window with no forward contract was answered %s, want Reliability", windowCompanionTestAnswer(result))
		}

		// a window's forward request to a destination providing only on Stream
		// falls back to a Stream companion, and finds no origin
		streamOnlyId := createWindowCompanionTestExit(ctx, map[model.ProvideMode][]byte{
			model.ProvideModeStream: bytes.Repeat([]byte{43}, 32),
		})
		if result := createWindowCompanionTestContract(t, ctx, windowIds[0], streamOnlyId, false, protocol.SequenceRole_SequenceRoleClient.Enum()); !oldWindowRetiresExit(result) {
			t.Fatalf("a window's forward request with no origin for its Stream fallback was answered %s, want Reliability", windowCompanionTestAnswer(result))
		}

		// a window's companion request toward an exit that was retired
		retiredId := createWindowCompanionTestExit(ctx, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_client
				SET active = false, deactivate_time = clock_timestamp() AT TIME ZONE 'UTC'
				WHERE client_id = $1
			`, retiredId))
		})
		if result := createWindowCompanionTestContract(t, ctx, windowIds[0], retiredId, true, protocol.SequenceRole_SequenceRoleClient.Enum()); !oldWindowRetiresExit(result) {
			t.Fatalf("a window's companion request toward a retired exit was answered %s, want Reliability", windowCompanionTestAnswer(result))
		}
	})
}
