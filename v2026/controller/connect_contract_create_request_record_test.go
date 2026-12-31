// The request id record's own behavior: a copy that arrives while another
// holds the id, an id reused for other content, a refusal or a failure that
// must not hold the id, a holder whose claim ended while it still created,
// and a record that is unavailable. Where an ordering matters, a hook in the
// escrow creation forces it, not a sleep.
package controller

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

type contractCreateRequestTestResult struct {
	frames []*protocol.Frame
	err    error
}

// The answer's result, whose frames the test returns.
func contractCreateRequestTestResultOf(t testing.TB, frames []*protocol.Frame) *protocol.CreateContractResult {
	t.Helper()
	defer returnConnectControlFrames(frames)
	if len(frames) != 1 {
		t.Fatalf("answer frames=%d", len(frames))
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*protocol.CreateContractResult)
	if !ok {
		t.Fatalf("the answer is %T", message)
	}
	return result
}

// Every contract rejection counted so far, of any cause, ingress and companion
// mode.
func contractCreateRequestTestRejectionCount(t testing.TB) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	rejectionCount := 0.0
	for _, family := range families {
		if family.GetName() != "urnetwork_connect_contract_rejections_total" {
			continue
		}
		for _, sample := range family.Metric {
			rejectionCount += sample.GetCounter().GetValue()
		}
	}
	return rejectionCount
}

// The request id counter's count of `result` so far.
func contractCreateRequestTestResultCount(result string) float64 {
	return testutil.ToFloat64(contractCreateRequestCounter.WithLabelValues(result))
}

// Holds the first escrow creation, before it reserves anything, until
// released, and runs the first copy of a request in the background. With
// firstErr set, the held creation fails with it once released instead of
// creating.
type contractCreateRequestTestHolder struct {
	entered   chan struct{}
	release   func()
	creations atomic.Int32
	firstErr  error
	// the first copy's answer, read once by firstAnswer or close
	first   chan contractCreateRequestTestResult
	sent    bool
	taken   bool
	restore func()
}

func newContractCreateRequestTestHolder() *contractCreateRequestTestHolder {
	releaseC := make(chan struct{})
	holder := &contractCreateRequestTestHolder{
		entered: make(chan struct{}),
		release: sync.OnceFunc(func() { close(releaseC) }),
		first:   make(chan contractCreateRequestTestResult, 1),
	}
	previous := createTransferEscrow
	holder.restore = func() { createTransferEscrow = previous }
	createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
		if holder.creations.Add(1) == 1 {
			close(holder.entered)
			<-releaseC
			if holder.firstErr != nil {
				return nil, holder.firstErr
			}
		}
		return previous(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, count)
	}
	return holder
}

// Sends the first copy, which the holder holds in its escrow creation.
func (self *contractCreateRequestTestHolder) sendFirst(ctx context.Context, sourceId server.Id, request *protocol.CreateContract) {
	self.sent = true
	go func() {
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		self.first <- contractCreateRequestTestResult{frames: frames, err: err}
	}()
	<-self.entered
}

// Releases the first copy and joins it, then restores the escrow creation.
// Deferred, so a failed assertion still joins the held copy before teardown.
func (self *contractCreateRequestTestHolder) close() {
	self.release()
	if self.sent && !self.taken {
		result := <-self.first
		returnConnectControlFrames(result.frames)
	}
	self.restore()
}

// The first copy's answer, after its release. The caller owns its frames.
func (self *contractCreateRequestTestHolder) firstAnswer() contractCreateRequestTestResult {
	self.taken = true
	return <-self.first
}

// Ends the claim of a request id, as its ClaimTimeout would: deletes its key.
func expireContractCreateRequestTestClaim(ctx context.Context, t testing.TB, clientId server.Id, requestId server.Id) {
	t.Helper()
	server.Redis(ctx, func(r server.RedisClient) {
		if err := r.Del(ctx, contractCreateRequestKey(clientId, requestId)).Err(); err != nil {
			t.Fatal(err)
		}
	})
}

// A copy that arrives while the first copy holds the id and is still creating
// waits for it, and is answered with the contract it created. The holder is
// released by the copy's wait, so the copy cannot have claimed the id or read
// the record first. A copy that created on its own instead (the claim
// regressed) is still joined and fails, rather than leaving the holder held.
func TestCreateContractRepeatWaitsForCopyInFlight(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		defer holder.close()
		settings := DefaultContractCreateRequestSettings()
		// a bound, not a timing: the holder is released when the copy waits
		settings.PendingWaitTimeout = time.Minute
		var pending atomic.Bool
		settings.pendingForTest = func() {
			pending.Store(true)
			holder.release()
		}
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())

		holder.sendFirst(ctx, sourceId, request)
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		// a no-op when the copy waited; otherwise the first copy still holds
		holder.release()
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		repeatId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if !pending.Load() {
			t.Fatal("the copy did not find the id held by the first copy")
		}
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		createdId := contractCreateRequestTestAnswer(t, firstResult.frames, secret, request)

		if repeatId != createdId {
			t.Fatal("the copy was not answered with the contract the first copy created")
		}
		if count := holder.creations.Load(); count != 1 {
			t.Fatalf("two copies of one request ran %d escrow creations", count)
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("two copies of one request created %d contracts", len(contractIds))
		}
	})
}

// A copy that finds the id still held when its wait ends is answered with a
// result that has neither contract nor error, which asks for it again with the
// same id; it creates nothing, and is counted as in progress, never as a
// rejection. Asked again after the holder recorded, it gets the holder's
// contract.
func TestCreateContractRepeatAnsweredInProgressWhileHeld(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		defer holder.close()
		settings := DefaultContractCreateRequestSettings()
		settings.PendingWaitTimeout = 0
		var pending atomic.Bool
		settings.pendingForTest = func() { pending.Store(true) }
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())

		holder.sendFirst(ctx, sourceId, request)
		// the held first copy counts nothing until it is released
		rejectionsBefore := contractCreateRequestTestRejectionCount(t)
		inProgressBefore := contractCreateRequestTestResultCount("in_progress")
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil || result.Error != nil {
			t.Fatal("a copy of a held request was answered with a contract or an error")
		}
		if !pending.Load() {
			t.Fatal("the copy did not find the id held")
		}
		if contractCreateRequestTestRejectionCount(t) != rejectionsBefore {
			t.Fatal("an in-progress answer was counted as a rejection")
		}
		if contractCreateRequestTestResultCount("in_progress") != inProgressBefore+1 {
			t.Fatal("an in-progress answer was not counted as in progress")
		}

		holder.release()
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		createdId := contractCreateRequestTestAnswer(t, firstResult.frames, secret, request)
		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != createdId {
			t.Fatal("the copy asked again was not answered with the holder's contract")
		}
		if count := holder.creations.Load(); count != 1 {
			t.Fatalf("one request ran %d escrow creations", count)
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("one request created %d contracts", len(contractIds))
		}
	})
}

// An id that created a contract, sent again with other content, is refused as
// Invalid and creates nothing; it is never answered with the other request's
// contract, and the refusal is counted as a conflict, never as a rejection.
// The used contract ids are not content: a retry may change them.
func TestCreateContractRequestIdNamesItsContent(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		createdId := contractCreateRequestTestAnswer(t, frames, secret, request)

		retry := proto.Clone(request).(*protocol.CreateContract)
		retry.UsedContractIds = [][]byte{createdId.Bytes()}
		frames, err = CreateContract(ctx, sourceId, retry, connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, retry); repeatId != createdId {
			t.Fatal("a retry that changed only its used contract ids was not answered with the id's contract")
		}

		other := proto.Clone(request).(*protocol.CreateContract)
		other.TransferByteCount += 1024
		rejectionsBefore := contractCreateRequestTestRejectionCount(t)
		conflictBefore := contractCreateRequestTestResultCount("conflict")
		frames, err = CreateContract(ctx, sourceId, other, connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		result := contractCreateRequestTestResultOf(t, frames)
		if result.Contract != nil || result.GetError() != protocol.ContractError_Invalid {
			t.Fatal("an id sent with other content was not refused as invalid")
		}
		if contractCreateRequestTestRejectionCount(t) != rejectionsBefore {
			t.Fatal("a conflicting request id was counted as a rejection")
		}
		if contractCreateRequestTestResultCount("conflict") != conflictBefore+1 {
			t.Fatal("a conflicting request id was not counted as a conflict")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("an id sent with other content created %d contracts in all, want one", len(contractIds))
		}
	})
}

// A refused request created nothing and gives its id back: asked again once
// the refusal no longer holds, the same id creates, and is not held or
// answered with the refusal.
func TestCreateContractRefusalGivesItsIdBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		_, providerId, _, payerId := companionOriginTestSetup(ctx, t)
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

		secret := []byte("synthetic-request-id-refusal-key")
		model.SetProvide(ctx, providerId, map[model.ProvideMode][]byte{model.ProvideModePublic: secret})
		frames, err = CreateContract(ctx, payerId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		createdId := contractCreateRequestTestAnswer(t, frames, secret, request)
		if contractIds := contractCreateRequestTestContracts(ctx, t, payerId, providerId); len(contractIds) != 1 || contractIds[0] != createdId {
			t.Fatal("the id given back by a refusal did not create its contract")
		}
	})
}

// A creation that did not commit is not recorded: the transport's resend of
// the refused request is run again and creates, and is never answered with a
// contract that does not exist.
func TestCreateContractFailedCreationIsNotRecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		previous := createTransferEscrow
		defer func() { createTransferEscrow = previous }()
		createTransferEscrow = func(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId server.Id, count model.ByteCount) (*model.TransferEscrow, error) {
			return nil, errors.New("synthetic escrow failure")
		}
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil || result.Error == nil {
			t.Fatal("a failed creation was not refused")
		}
		createTransferEscrow = previous
		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		answeredId := contractCreateRequestTestAnswer(t, frames, secret, request)
		contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId)
		if len(contractIds) != 1 || contractIds[0] != answeredId {
			t.Fatalf("the resend of a refused request was answered with %s; contracts %v", answeredId, contractIds)
		}
	})
}

// A holder whose claim ended while it was still creating (its ClaimTimeout
// passed: here its key is deleted) loses the id to the next copy, which
// creates and records its own contract. The late holder then commits, and
// its record write, which compares its claim first, leaves the takeover's
// record: a repeat is answered with the contract the takeover recorded, the
// one its copies were already answered with.
func TestCreateContractExpiredClaimRecordLeavesTakeoverRecord(t *testing.T) {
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
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		takeoverId := contractCreateRequestTestAnswer(t, frames, secret, request)

		holder.release()
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		lateId := contractCreateRequestTestAnswer(t, firstResult.frames, secret, request)
		if lateId == takeoverId {
			t.Fatal("the late holder was answered with the takeover's contract")
		}

		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != takeoverId {
			t.Fatal("a holder whose claim had ended replaced the record of the request that took its id over")
		}
	})
}

// A holder whose claim ended while it was still creating loses the id to the
// next copy, which creates and records its own contract. The late holder then
// fails, and the release of its claim, which compares its claim first, leaves
// the takeover's record: a repeat is answered with that contract, and creates
// nothing.
func TestCreateContractExpiredClaimReleaseLeavesTakeoverRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		holder.firstErr = errors.New("synthetic escrow failure")
		defer holder.close()
		requestId := server.NewId()
		request := contractCreateRequestTestCreate(destinationId, requestId)

		holder.sendFirst(ctx, sourceId, request)
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		takeoverId := contractCreateRequestTestAnswer(t, frames, secret, request)

		holder.release()
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		if result := contractCreateRequestTestResultOf(t, firstResult.frames); result.Contract != nil || result.Error == nil {
			t.Fatal("the late holder's failed creation was not refused")
		}

		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != takeoverId {
			t.Fatal("a holder whose claim had ended gave back the record of the request that took its id over")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 || contractIds[0] != takeoverId {
			t.Fatalf("one created contract, want only the takeover's: %v", contractIds)
		}
	})
}

// A claim's token, not only its content, decides whose claim it is. A holder
// whose claim ended while it was still creating loses the id to a takeover,
// which claims it with a token of its own: both claims name the same request
// content, so only their tokens tell them apart. The late holder commits while
// the takeover is still creating, and its record write, which compares its own
// claim with the key's, leaves the takeover's claim. A copy that arrives then
// is answered that the id is still being created, not with the late holder's
// contract, and once the takeover records, a repeat is answered with the
// takeover's contract. The late holder's contract is the second contract that
// a claim ending mid-creation costs (ClaimTimeout).
func TestCreateContractExpiredClaimRecordLeavesTakeoverClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		// bounds, not timings: the takeover's claim lasts the test, and a copy
		// that finds the id held is answered at once
		settings.ClaimTimeout = time.Minute
		settings.PendingWaitTimeout = 0
		var pending atomic.Bool
		settings.pendingForTest = func() { pending.Store(true) }
		ctx = withContractCreateRequestSettings(ctx, settings)
		requestId := server.NewId()
		request := contractCreateRequestTestCreate(destinationId, requestId)

		late := newContractCreateRequestTestHolder()
		defer late.close()
		late.sendFirst(ctx, sourceId, request)
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		// holds the next escrow creation, the takeover's
		takeover := newContractCreateRequestTestHolder()
		defer takeover.close()
		takeover.sendFirst(ctx, sourceId, request)

		late.release()
		lateResult := late.firstAnswer()
		if lateResult.err != nil {
			returnConnectControlFrames(lateResult.frames)
			t.Fatal(lateResult.err)
		}
		lateId := contractCreateRequestTestAnswer(t, lateResult.frames, secret, request)

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil || result.Error != nil || !pending.Load() {
			t.Fatal("a late holder whose claim had ended replaced the claim of the request that took its id over")
		}

		takeover.release()
		takeoverResult := takeover.firstAnswer()
		if takeoverResult.err != nil {
			returnConnectControlFrames(takeoverResult.frames)
			t.Fatal(takeoverResult.err)
		}
		takeoverId := contractCreateRequestTestAnswer(t, takeoverResult.frames, secret, request)
		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != takeoverId || repeatId == lateId {
			t.Fatal("a repeat was not answered with the contract of the request that held the id")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 2 {
			t.Fatalf("the late holder and the takeover created %d contracts, want two", len(contractIds))
		}
	})
}

// The release twin: the late holder fails while the takeover is still
// creating, and the release of its claim, which compares its own claim with
// the key's, leaves the takeover's claim. A copy that arrives then is answered
// that the id is still being created instead of creating a second contract,
// and once the takeover records, a repeat is answered with its contract, the
// only one.
func TestCreateContractExpiredClaimReleaseLeavesTakeoverClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		// bounds, not timings: the takeover's claim lasts the test, and a copy
		// that finds the id held is answered at once
		settings.ClaimTimeout = time.Minute
		settings.PendingWaitTimeout = 0
		var pending atomic.Bool
		settings.pendingForTest = func() { pending.Store(true) }
		ctx = withContractCreateRequestSettings(ctx, settings)
		requestId := server.NewId()
		request := contractCreateRequestTestCreate(destinationId, requestId)

		late := newContractCreateRequestTestHolder()
		late.firstErr = errors.New("synthetic escrow failure")
		defer late.close()
		late.sendFirst(ctx, sourceId, request)
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		// holds the next escrow creation, the takeover's
		takeover := newContractCreateRequestTestHolder()
		defer takeover.close()
		takeover.sendFirst(ctx, sourceId, request)

		late.release()
		lateResult := late.firstAnswer()
		if lateResult.err != nil {
			returnConnectControlFrames(lateResult.frames)
			t.Fatal(lateResult.err)
		}
		if result := contractCreateRequestTestResultOf(t, lateResult.frames); result.Contract != nil || result.Error == nil {
			t.Fatal("the late holder's failed creation was not refused")
		}

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if result := contractCreateRequestTestResultOf(t, frames); result.Contract != nil || result.Error != nil || !pending.Load() {
			t.Fatal("a late holder whose claim had ended gave back the claim of the request that took its id over")
		}

		takeover.release()
		takeoverResult := takeover.firstAnswer()
		if takeoverResult.err != nil {
			returnConnectControlFrames(takeoverResult.frames)
			t.Fatal(takeoverResult.err)
		}
		takeoverId := contractCreateRequestTestAnswer(t, takeoverResult.frames, secret, request)
		frames, err = CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != takeoverId {
			t.Fatal("a repeat was not answered with the contract of the request that held the id")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 || contractIds[0] != takeoverId {
			t.Fatalf("one created contract, want only the takeover's: %v", contractIds)
		}
	})
}

// A record that cannot be read or written does not fail creation: each
// request creates, as before the id. Here every Redis call of the record ends
// at its deadline before it is sent.
func TestCreateContractCreatesWithoutRecordWhenRecordUnavailable(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		settings := DefaultContractCreateRequestSettings()
		settings.RedisTimeout = time.Nanosecond
		ctx = withContractCreateRequestSettings(ctx, settings)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		for range 2 {
			frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
			if err != nil {
				returnConnectControlFrames(frames)
				t.Fatal(err)
			}
			contractCreateRequestTestAnswer(t, frames, secret, request)
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 2 {
			t.Fatalf("without the record two copies created %d contracts, want two", len(contractIds))
		}
	})
}
