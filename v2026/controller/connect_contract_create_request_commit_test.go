// A request whose client goes away after its contract's escrow committed (its
// socket closed mid-creation) leaves a committed contract. The work after the
// commit, the contract's stream join and the record of its request id, runs
// to its end anyway (newContract's committed context), so the retry of the id
// is answered with that contract instead of creating a second one. The stream
// join used to run under the request's context: canceled there, it raised,
// gave the id back, and the retry created again. Each test cancels the request
// in a hook right after the escrow commits, not after a sleep.
package controller

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Runs a request whose context the test cancels right after its escrow
// commits. It must not be answered; before the committed context it raised in
// its stream join, which is recovered here so the retry can show its effect.
func contractCreateRequestTestCanceledAfterCommit(t testing.TB, requestCtx context.Context, clientId server.Id, request *protocol.CreateContract) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Logf("the canceled request raised: %v", recovered)
		}
	}()
	frames, err := CreateContract(requestCtx, clientId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
	returnConnectControlFrames(frames)
	if err == nil {
		t.Error("the canceled request was answered")
	}
}

// The signed contract of a one-frame answer, whose frames go back to the pool.
func contractCreateRequestTestStored(t testing.TB, frames []*protocol.Frame) *protocol.StoredContract {
	t.Helper()
	result := contractCreateRequestTestResultOf(t, frames)
	if result.Error != nil || result.Contract == nil {
		t.Fatal("the answer is not a contract")
	}
	stored := &protocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

// A public contract without a stream: nothing runs between its commit and its
// record but the record write itself, which keeps running when its request
// was canceled. The retry is answered with the contract.
func TestCreateContractCanceledAfterCommitIsRecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		previous := createTransferEscrow
		defer func() { createTransferEscrow = previous }()
		createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
			escrow, err := previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count)
			// committed: the client goes away before the answer
			cancel()
			return escrow, err
		}
		contractCreateRequestTestCanceledAfterCommit(t, requestCtx, sourceId, request)
		createTransferEscrow = previous

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		answeredId := contractCreateRequestTestAnswer(t, frames, secret, request)
		contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId)
		if len(contractIds) != 1 || contractIds[0] != answeredId {
			t.Fatalf("a retry after a request canceled past its commit: answered %s, contracts %v", answeredId, contractIds)
		}
	})
}

// A same-network contract joins its pair's stream after its escrow commits. A
// request canceled there leaves a committed contract, and the retry of its id
// is answered with it rather than creating a second one.
func TestCreateContractCanceledInNetworkStreamJoinCreatesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newNetworkEscrowFixture(t, true, 64*MinContractTransferByteCount)
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		request := contractCreateRequestTestCreate(f.providerId, server.NewId())
		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		previous := createTransferEscrow
		defer func() { createTransferEscrow = previous }()
		createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
			escrow, err := previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count)
			// committed: the client goes away before the stream join
			cancel()
			return escrow, err
		}
		contractCreateRequestTestCanceledAfterCommit(t, requestCtx, f.windowId, request)
		createTransferEscrow = previous

		frames, err := CreateContract(ctx, f.windowId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		stored := contractCreateRequestTestStored(t, frames)
		contractIds := contractCreateRequestTestContracts(ctx, t, f.windowId, f.providerId)
		if len(contractIds) != 1 {
			t.Fatalf("a retry after a request canceled in its stream join: %d contracts, want one", len(contractIds))
		}
		if server.Id(stored.ContractId) != contractIds[0] {
			t.Fatal("the retry was not answered with the canceled request's contract")
		}
	})
}

// The public twin: a public contract with a forced stream starts its stream
// after its escrow commits. A request canceled there still starts the stream,
// and the retry of its id is answered with the contract and its stream.
func TestCreateContractCanceledInForcedStreamJoinCreatesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newNetworkEscrowFixture(t, false, 64*MinContractTransferByteCount)
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		request := contractCreateRequestTestCreate(f.providerId, server.NewId())
		forceStream := true
		request.ForceStream = &forceStream
		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		previous := createTransferEscrow
		defer func() { createTransferEscrow = previous }()
		createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
			escrow, err := previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count)
			// committed: the client goes away before the stream starts
			cancel()
			return escrow, err
		}
		contractCreateRequestTestCanceledAfterCommit(t, requestCtx, f.windowId, request)
		createTransferEscrow = previous

		frames, err := CreateContract(ctx, f.windowId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		stored := contractCreateRequestTestStored(t, frames)
		contractIds := contractCreateRequestTestContracts(ctx, t, f.windowId, f.providerId)
		if len(contractIds) != 1 {
			t.Fatalf("a retry after a request canceled as its forced stream started: %d contracts, want one", len(contractIds))
		}
		if server.Id(stored.ContractId) != contractIds[0] {
			t.Fatal("the retry was not answered with the canceled request's contract")
		}
		streamId, _, ok := model.GetStream(ctx, contractIds[0])
		if !ok || len(stored.StreamId) == 0 || server.Id(stored.StreamId) != streamId {
			t.Fatal("the canceled request's contract did not start its stream, or the retry's answer lost it")
		}
	})
}

// A companion contract joins its origin's stream after its escrow commits. A
// request canceled there still joins, and the retry of its id is answered with
// the companion and the origin's stream.
func TestCreateContractCanceledInCompanionStreamJoinCreatesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic companion cancel "+networkId.String(), server.NewId())
		server.Raise(model.AddBasicTransferBalance(ctx, networkId, 1024*1024*1024, server.NowUtc(), server.NowUtc().Add(time.Hour)))
		provider, consumer := server.NewId(), server.NewId()
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), provider, "synthetic provider", "provider")
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), consumer, "synthetic consumer", "consumer")
		// the consumer provides only Stream, so the reply settles as a
		// companion, not a network contract
		model.SetProvide(ctx, consumer, map[model.ProvideMode][]byte{
			model.ProvideModeStream: []byte("synthetic-companion-cancel-key00"),
		})
		originContractId, err := model.CreateContractNoEscrow(ctx, networkId, consumer, networkId, provider, model.ByteCount(1024*1024))
		if err != nil {
			t.Fatal(err)
		}
		originStreamId := model.AddToStream(ctx, originContractId, consumer, provider, nil)

		streamVersion := uint32(connect.DefaultStreamVersion)
		request := &protocol.CreateContract{
			DestinationId:     consumer.Bytes(),
			TransferByteCount: uint64(MinContractTransferByteCount),
			Companion:         true,
			StreamVersion:     &streamVersion,
			RequestId:         server.NewId().Bytes(),
		}
		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		previous := createCompanionTransferEscrow
		defer func() { createCompanionTransferEscrow = previous }()
		createCompanionTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount, originCloseLinger time.Duration) (*model.TransferEscrow, error) {
			escrow, err := previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count, originCloseLinger)
			// committed: the client goes away before the stream join
			cancel()
			return escrow, err
		}
		contractCreateRequestTestCanceledAfterCommit(t, requestCtx, provider, request)
		createCompanionTransferEscrow = previous

		frames, err := CreateContract(ctx, provider, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		stored := contractCreateRequestTestStored(t, frames)
		contractIds := contractCreateRequestTestContracts(ctx, t, provider, consumer)
		if len(contractIds) != 1 {
			t.Fatalf("a retry after a companion request canceled in its stream join: %d companions, want one", len(contractIds))
		}
		if server.Id(stored.ContractId) != contractIds[0] {
			t.Fatal("the retry was not answered with the canceled request's companion")
		}
		if server.Id(stored.StreamId) != originStreamId {
			t.Fatal("the canceled request's companion did not join its origin's stream, or the retry's answer lost it")
		}
	})
}
