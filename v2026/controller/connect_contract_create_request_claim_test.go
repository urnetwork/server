// The request id's record keeps the rule of the API's idempotency keys
// (router/idempotency.go) through the Redis claim primitive both use
// (server/redis_claim.go). A claim whose call failed, which may still have
// landed with its reply lost, is recorded under or given back, never left to
// hold the id until ClaimTimeout. A created contract is also recorded where
// nothing holds the id, as when its claim ended while it still created. Each
// test forces its ordering with a hook, not a sleep; a lost reply is a claim
// that landed and that the record is told failed (afterClaimForTest).
package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var errContractCreateRequestTestLostClaimReply = errors.New("synthetic reply lost after the claim landed")

// Loses the reply of the first claim that lands, as a reply is lost that
// comes after its call's deadline (RedisWithDeadline keeps late replies) or
// whose connection fails after Redis applied the write. onLost, when set,
// runs as that claim lands.
func contractCreateRequestTestLoseClaimReply(onLost func()) func([]byte, bool, error) ([]byte, bool, error) {
	var lost atomic.Bool
	return func(previous []byte, claimed bool, err error) ([]byte, bool, error) {
		if err == nil && claimed && !lost.Swap(true) {
			if onLost != nil {
				onLost()
			}
			return nil, false, errContractCreateRequestTestLostClaimReply
		}
		return previous, claimed, err
	}
}

// Sends the request, then sends it again, and returns both answers' contract
// ids, verified with the provider's secret.
func contractCreateRequestTestSendTwice(ctx context.Context, t testing.TB, sourceId server.Id, secret []byte, request *protocol.CreateContract) (firstId server.Id, resentId server.Id) {
	t.Helper()
	for i := range 2 {
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		contractId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if i == 0 {
			firstId = contractId
		} else {
			resentId = contractId
		}
	}
	return
}

// A creation that outlived its claim (its ClaimTimeout passed while it
// created: here its key is deleted) still records its contract while no other
// request holds the id, as a slow API handler records its answer
// (TestIdempotentSlowHandlerIsRecordedAfterItsClaimEnds): a repeat after it is
// answered with that contract and creates nothing. A record write that needed
// its claim to still hold the id left the id free, and the repeat created a
// second contract.
func TestCreateContractOutlivingItsClaimIsRecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		defer holder.close()
		requestId := server.NewId()
		request := contractCreateRequestTestCreate(destinationId, requestId)

		holder.sendFirst(ctx, sourceId, request)
		// the claim ends while the first copy creates
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		holder.release()
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		createdId := contractCreateRequestTestAnswer(t, firstResult.frames, secret, request)

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != createdId {
			t.Fatal("a creation that outlived its claim was not recorded: its repeat created another contract")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("a creation that outlived its claim and its repeat created %d contracts, want one", len(contractIds))
		}
	})
}

// A request whose claim failed without landing (here its call's deadline
// ends before it is sent) creates as before the id, then records its contract
// where nothing holds the id: its resend is answered with that contract and
// creates nothing. Without the record, the resend created a second contract.
// Redis answers again before the record's write: the escrow hook, which runs
// on the request's own goroutine, restores the deadline.
func TestCreateContractWhoseClaimFailedIsRecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		redisTimeout := settings.RedisTimeout
		// the claim's call ends at its deadline before it is sent
		settings.RedisTimeout = time.Nanosecond
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		previous := createTransferEscrow
		defer func() { createTransferEscrow = previous }()
		createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
			settings.RedisTimeout = redisTimeout
			return previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count)
		}

		createdId, resentId := contractCreateRequestTestSendTwice(ctx, t, sourceId, secret, request)
		if resentId != createdId {
			t.Fatal("the resend of a request whose claim failed was not answered with its contract")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("a request whose claim failed and its resend created %d contracts, want one", len(contractIds))
		}
	})
}

// A request whose claim landed but whose reply was lost creates as before the
// id, and records its contract under that claim: its resend is answered with
// the contract and creates nothing. A claim left behind answered every resend
// to ask again until ClaimTimeout, after which a resend created a second
// contract. The API's keys do the same
// (TestIdempotentClaimWithLostReplyDoesNotHoldItsKey).
func TestCreateContractClaimWithLostReplyIsRecordedUnderIt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		// a held id is answered at once: no copy is in flight here
		settings.PendingWaitTimeout = 0
		settings.afterClaimForTest = contractCreateRequestTestLoseClaimReply(nil)
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())

		createdId, resentId := contractCreateRequestTestSendTwice(ctx, t, sourceId, secret, request)
		if resentId != createdId {
			t.Fatal("the resend of a request whose claim reply was lost was not answered with its contract")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("a request whose claim reply was lost and its resend created %d contracts, want one", len(contractIds))
		}
	})
}

// A refused request whose claim landed but whose reply was lost gives the
// claim back, as a refusal gives back a claim it saw: asked again once the
// refusal no longer holds, the same id creates. A claim left behind answered
// the retry to ask again until ClaimTimeout.
func TestCreateContractRefusalWithLostClaimReplyGivesItsIdBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		_, providerId, _, payerId := companionOriginTestSetup(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		// a held id is answered at once: no copy is in flight here
		settings.PendingWaitTimeout = 0
		settings.afterClaimForTest = contractCreateRequestTestLoseClaimReply(nil)
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(providerId, server.NewId())

		// the provider provides nothing yet
		frames, err := CreateContract(ctx, payerId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.GetError() != protocol.ContractError_NoPermission {
			t.Fatal("a request to a provider that provides nothing was not refused")
		}

		secret := []byte("synthetic-request-id-lost-reply0")
		model.SetProvide(ctx, providerId, map[model.ProvideMode][]byte{model.ProvideModePublic: secret})
		frames, err = CreateContract(ctx, payerId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		createdId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if contractIds := contractCreateRequestTestContracts(ctx, t, payerId, providerId); len(contractIds) != 1 || contractIds[0] != createdId {
			t.Fatal("the id a refused request with a lost claim reply gave back did not create its contract")
		}
	})
}

// A request whose client went away as its claim landed, the claim's reply
// lost, creates nothing and gives the claim back: its resend creates. A claim
// left behind answered the resend to ask again until ClaimTimeout. The API's
// keys do the same (TestIdempotentClaimWithLostReplyOfAnEndedRequestIsGivenBack).
func TestCreateContractClaimWithLostReplyOfAnEndedRequestIsGivenBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		// a held id is answered at once: no copy is in flight here
		settings.PendingWaitTimeout = 0
		ctx = withContractCreateRequestSettings(ctx, settings)
		endedCtx, end := context.WithCancel(ctx)
		defer end()
		// the request's client goes away as its claim lands
		settings.afterClaimForTest = contractCreateRequestTestLoseClaimReply(end)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())

		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Logf("the ended request raised: %v", recovered)
				}
			}()
			frames, err := CreateContract(endedCtx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
			if err == nil {
				if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil {
					t.Fatal("the ended request created a contract")
				}
			} else {
				returnConnectControlFrames(frames)
			}
		}()
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 0 {
			t.Fatalf("the ended request created %d contracts", len(contractIds))
		}

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		resentId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 || contractIds[0] != resentId {
			t.Fatalf("the resend of an ended request whose claim reply was lost: answered %s, contracts %v", resentId, contractIds)
		}
	})
}

// A copy that waited for the holder of its id, then claimed the freed id and
// lost the claim's reply, gives the claim back and is answered to ask again:
// the holder may have created meanwhile, so creating now could create twice,
// and a claim left behind answered the next resend to ask again until
// ClaimTimeout. The holder fails here, giving its own claim back, so the next
// resend creates. The API's keys do the same
// (TestIdempotentWaitingCopyWhoseClaimReplyIsLostGivesItBack).
func TestCreateContractWaitingCopyWhoseClaimReplyIsLostGivesItBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		holder.firstErr = errors.New("synthetic escrow failure")
		defer holder.close()
		settings := DefaultContractCreateRequestSettings()
		// bounds, not timings: the copy waits until the holder gives the id back
		settings.PendingWaitTimeout = time.Minute
		settings.PendingPollInterval = time.Millisecond
		settings.PendingPollMaxInterval = time.Millisecond
		var loseNextClaimReply atomic.Bool
		settings.afterClaimForTest = func(previous []byte, claimed bool, err error) ([]byte, bool, error) {
			if err == nil && claimed && loseNextClaimReply.Swap(false) {
				return nil, false, errContractCreateRequestTestLostClaimReply
			}
			return previous, claimed, err
		}
		settings.pendingForTest = func() {
			// the copy's next claim, once the holder gave the id back, loses its reply
			loseNextClaimReply.Store(true)
			holder.release()
		}
		request := contractCreateRequestTestCreate(destinationId, server.NewId())

		holder.sendFirst(withContractCreateRequestSettings(ctx, settings), sourceId, request)
		frames, err := CreateContract(withContractCreateRequestSettings(ctx, settings), sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil || result.Error != nil {
			t.Fatal("the copy whose claim reply was lost was not answered to ask again")
		}
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		if result := contractCreateRequestTestResultOf(t, firstResult.frames); result.Contract != nil || result.Error == nil {
			t.Fatal("the holder's failed creation was not refused")
		}

		noWait := DefaultContractCreateRequestSettings()
		noWait.PendingWaitTimeout = 0
		frames, err = CreateContract(withContractCreateRequestSettings(ctx, noWait), sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		resentId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 || contractIds[0] != resentId {
			t.Fatalf("the next resend after the copy's lost claim reply: answered %s, contracts %v", resentId, contractIds)
		}
	})
}
