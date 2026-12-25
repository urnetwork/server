package controller

// A route refused for its payer's balance is answered again before the client
// state query, from a proof of the payer's grants made then
// (connect_control_balance_refusal.go). The creation path's refusal is made by
// newContract with its escrow creators replaced, and the proof and the
// client's control limit are replaced, so these tests run without a database:
// an answer that reached the state query or a read would not be prepared here.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One proof made before the state query.
type balanceRefusalProof struct {
	payerNetworkId server.Id
	payerClientId  server.Id
	requested      model.ByteCount
}

// Replaces the client's control limit, which admits every request, and the
// proof, which answers `refusal` and records each call. Starts and ends with
// no route recorded.
func withBalanceRefusalSeams(t *testing.T, refusal error) *[]balanceRefusalProof {
	t.Helper()
	proofs := &[]balanceRefusalProof{}
	previousAdmit, previousProve, previousIdFree := connectControlLimitAdmit, proveContractRefusalBeforeAdmission, contractCreateRequestIdFree
	connectControlLimitAdmit = func(context.Context, server.Id, model.ConnectControlLimitSettings, int64) (model.ConnectControlLimitResult, error) {
		return model.ConnectControlLimitResult{Allowed: true}, nil
	}
	proveContractRefusalBeforeAdmission = func(_ context.Context, payerNetworkId server.Id, payerClientId server.Id, requested model.ByteCount) error {
		*proofs = append(*proofs, balanceRefusalProof{payerNetworkId: payerNetworkId, payerClientId: payerClientId, requested: requested})
		return refusal
	}
	defaultContractBalanceRefusals.clear()
	t.Cleanup(func() {
		connectControlLimitAdmit, proveContractRefusalBeforeAdmission, contractCreateRequestIdFree = previousAdmit, previousProve, previousIdFree
		defaultContractBalanceRefusals.clear()
	})
	return proofs
}

// The refusal escrow admission makes for an exhausted payer.
func balanceRefusalExhausted() error {
	return fmt.Errorf("%w (%d).", model.ErrContractBalanceExhausted, 0)
}

// The context of a request from the api's HTTP control.
func balanceRefusalHttpContext(t *testing.T) context.Context {
	return context.WithValue(t.Context(), controlHttpIngressKey{}, true)
}

// Runs the creation path's escrow for a direct public contract from sourceId,
// whose network is sourceNetworkId, to destinationId, with its escrow
// answering escrowErr. Returns the creation path's error.
func balanceRefusalCreate(ctx context.Context, sourceId server.Id, sourceNetworkId server.Id, destinationId server.Id, companion bool, escrowErr error) error {
	calls := &zeroEscrowRoutingCalls{}
	restore := withZeroEscrowRoutingCreators(sourceNetworkId, server.NewId(), nil, escrowErr, nil, false, calls)
	defer restore()
	provideMode := model.ProvideModePublic
	if companion {
		provideMode = model.ProvideModeStream
	}
	_, _, _, _, err := newContract(ctx, sourceId, destinationId, nil, companion, !companion, model.Mib,
		provideMode, false, 0, connect.DefaultContractManagerSettings())
	return err
}

// The one CreateContractResult error of each frame of a control answer.
func balanceRefusalResults(t *testing.T, result *ConnectControlResult) []protocol.ContractError {
	t.Helper()
	if result == nil || result.Error != nil {
		t.Fatalf("the answer failed: %+v", result)
	}
	resultBytes, err := base64.StdEncoding.DecodeString(result.Pack)
	if err != nil {
		t.Fatal(err)
	}
	var resultPack protocol.Pack
	if err := proto.Unmarshal(resultBytes, &resultPack); err != nil {
		t.Fatal(err)
	}
	contractErrors := []protocol.ContractError{}
	for _, frame := range resultPack.Frames {
		message, err := connect.FromFrame(frame)
		contractResult, ok := message.(*protocol.CreateContractResult)
		if err != nil || !ok || contractResult.Contract != nil || contractResult.Error == nil {
			t.Fatalf("an answered frame was not a refusal: %+v %v", message, err)
		}
		contractErrors = append(contractErrors, *contractResult.Error)
	}
	return contractErrors
}

// A client whose payer is out of balance asks again for the route it was just
// refused. The repeat is answered InsufficientBalance before the client state
// query, from one proof of the payer's grants for the request's escrow, and
// counted as the creation path counts the refusal. Before, nothing was
// prepared for it, so every repeat ran the state query, the request id claim,
// the route's reads and then the same proof.
func TestARouteRefusedForBalanceIsAnsweredBeforeTheStateQuery(t *testing.T) {
	proofs := withBalanceRefusalSeams(t, balanceRefusalExhausted())
	ctx := balanceRefusalHttpContext(t)
	clientId, networkId, destinationId := server.NewId(), server.NewId(), server.NewId()
	if err := balanceRefusalCreate(ctx, clientId, networkId, destinationId, false, balanceRefusalExhausted()); !errors.Is(err, model.ErrContractBalanceExhausted) {
		t.Fatalf("the creation path did not refuse the exhausted payer: %v", err)
	}

	failuresBefore := refusalReplayCounter(t, "urnetwork_connect_contract_failures_total", map[string]string{"cause": "insufficient_balance", "companion": "false"})
	rejectionsBefore := refusalReplayCounter(t, "urnetwork_connect_contract_rejections_total", map[string]string{"ingress": "http", "cause": "insufficient_balance", "companion": "false"})
	replaysBefore := refusalReplayCounter(t, "urnetwork_connect_control_refusal_replays_total", map[string]string{"cause": "insufficient_balance"})
	answer, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, refusalReplayCreate(destinationId, false)))
	if !ok {
		t.Fatal("a repeat of a route refused for its payer's balance was not answered before the state query")
	}
	result, err := ReplyConnectControl(ctx, answer)
	if err != nil {
		t.Fatal(err)
	}
	if contractErrors := balanceRefusalResults(t, result); len(contractErrors) != 1 || contractErrors[0] != protocol.ContractError_InsufficientBalance {
		t.Fatalf("answered %v, want one InsufficientBalance", contractErrors)
	}
	requested := min(max(MinContractTransferByteCount, model.Mib), MaxContractTransferByteCount)
	if len(*proofs) != 1 || (*proofs)[0] != (balanceRefusalProof{payerNetworkId: networkId, payerClientId: clientId, requested: requested}) {
		t.Fatalf("proofs %+v, want one for the client's network, the client and %d bytes", *proofs, requested)
	}
	if failures := refusalReplayCounter(t, "urnetwork_connect_contract_failures_total", map[string]string{"cause": "insufficient_balance", "companion": "false"}); failures != failuresBefore+1 {
		t.Fatalf("insufficient balance failures rose by %v, want 1", failures-failuresBefore)
	}
	if rejections := refusalReplayCounter(t, "urnetwork_connect_contract_rejections_total", map[string]string{"ingress": "http", "cause": "insufficient_balance", "companion": "false"}); rejections != rejectionsBefore+1 {
		t.Fatalf("insufficient balance rejections rose by %v, want 1", rejections-rejectionsBefore)
	}
	if replays := refusalReplayCounter(t, "urnetwork_connect_control_refusal_replays_total", map[string]string{"cause": "insufficient_balance"}); replays != replaysBefore+1 {
		t.Fatalf("answered requests rose by %v, want 1", replays-replaysBefore)
	}
}

// The balance is read again for every repeat: a proof that does not refuse,
// as after a top-up or a closed contract's escrow coming back, leaves the
// request to the state query and the creation path.
func TestABalanceRefusalIsAnsweredOnlyWhenTheProofRefusesAgain(t *testing.T) {
	proofs := withBalanceRefusalSeams(t, nil)
	ctx := balanceRefusalHttpContext(t)
	clientId, destinationId := server.NewId(), server.NewId()
	balanceRefusalCreate(ctx, clientId, server.NewId(), destinationId, false, balanceRefusalExhausted())
	if _, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, refusalReplayCreate(destinationId, false))); ok {
		t.Fatal("a request the proof did not refuse was answered before the state query")
	}
	if len(*proofs) != 1 {
		t.Fatalf("%d proofs, want 1", len(*proofs))
	}
}

// Only a direct request the client's own network pays for, refused by escrow
// admission for the payer's exhaustion on the api's HTTP control, is recorded.
// A companion, a data cap or test drain refusal that only shares the message,
// any other failure, a granted contract and another ingress record nothing,
// so the next request is not answered before the state query and no proof is
// made.
func TestOnlyAnExhaustedPayersDirectRouteIsRecorded(t *testing.T) {
	proofs := withBalanceRefusalSeams(t, balanceRefusalExhausted())
	for _, c := range []struct {
		name      string
		http      bool
		companion bool
		escrowErr error
	}{
		{name: "companion", http: true, companion: true, escrowErr: balanceRefusalExhausted()},
		{name: "data cap message", http: true, escrowErr: errors.New("Insufficient balance (0).")},
		{name: "other failure", http: true, escrowErr: errors.New("synthetic escrow failure")},
		{name: "another ingress", escrowErr: balanceRefusalExhausted()},
	} {
		ctx := t.Context()
		if c.http {
			ctx = balanceRefusalHttpContext(t)
		}
		clientId, destinationId := server.NewId(), server.NewId()
		balanceRefusalCreate(ctx, clientId, server.NewId(), destinationId, c.companion, c.escrowErr)
		if _, ok := PrepareConnectControl(balanceRefusalHttpContext(t), clientId, refusalReplayArgs(t, refusalReplayCreate(destinationId, c.companion))); ok {
			t.Errorf("%s: answered before the state query", c.name)
		}
	}
	if len(*proofs) != 0 {
		t.Fatalf("%d proofs for routes that were never recorded", len(*proofs))
	}
}

// A recorded route answers only the exact repeat: not another client, the
// companion lane, a request through an intermediary, a pack with another
// frame or an unrecorded route, a request id that holds a record, or a record
// past its timeout. None of them is proven.
func TestABalanceRefusalAnswersOnlyARepeatOfItsRoute(t *testing.T) {
	proofs := withBalanceRefusalSeams(t, balanceRefusalExhausted())
	ctx := balanceRefusalHttpContext(t)
	clientId, networkId, destinationId := server.NewId(), server.NewId(), server.NewId()
	balanceRefusalCreate(ctx, clientId, networkId, destinationId, false, balanceRefusalExhausted())

	viaIntermediary := refusalReplayCreate(destinationId, false)
	viaIntermediary.IntermediaryIds = [][]byte{server.NewId().Bytes()}
	for _, c := range []struct {
		name     string
		clientId server.Id
		args     *ConnectControlArgs
	}{
		{name: "another client", clientId: server.NewId(), args: refusalReplayArgs(t, refusalReplayCreate(destinationId, false))},
		{name: "the companion lane", clientId: clientId, args: refusalReplayArgs(t, refusalReplayCreate(destinationId, true))},
		{name: "through an intermediary", clientId: clientId, args: refusalReplayArgs(t, viaIntermediary)},
		{name: "with another message", clientId: clientId, args: refusalReplayArgs(t, refusalReplayCreate(destinationId, false), &protocol.CloseContract{ContractId: server.NewId().Bytes()})},
		{name: "with an unrecorded route", clientId: clientId, args: refusalReplayArgs(t, refusalReplayCreate(destinationId, false), refusalReplayCreate(server.NewId(), false))},
	} {
		if _, ok := PrepareConnectControl(ctx, c.clientId, c.args); ok {
			t.Errorf("%s: answered before the state query", c.name)
		}
	}
	if len(*proofs) != 0 {
		t.Fatalf("%d proofs for requests that repeat no recorded route", len(*proofs))
	}

	contractCreateRequestIdFree = func(context.Context, server.Id, *protocol.CreateContract) bool { return false }
	withId := refusalReplayCreate(destinationId, false)
	withId.RequestId = server.NewId().Bytes()
	if _, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, withId)); ok {
		t.Error("a request whose id holds a record was answered before the state query")
	}
	if len(*proofs) != 0 {
		t.Fatalf("%d proofs for a request whose id holds a record", len(*proofs))
	}

	defaultContractBalanceRefusals.clear()
	defaultContractBalanceRefusals.record(clientId, destinationId, networkId, time.Now().Add(-defaultContractBalanceRefusals.settings.RecordTimeout))
	if _, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, refusalReplayCreate(destinationId, false))); ok {
		t.Error("a route past its record's timeout was answered before the state query")
	}
}

// A pack of a recorded route refusal and a route refused for its payer's
// balance is answered whole: Reliability for the first, InsufficientBalance
// for the second, counted as mixed.
func TestARouteRefusalAndABalanceRefusalAreAnsweredTogether(t *testing.T) {
	withBalanceRefusalSeams(t, balanceRefusalExhausted())
	ctx := newRefusalReplayOwnerContext(t)
	ctx = context.WithValue(ctx, controlHttpIngressKey{}, true)
	owner := model.GetContractOriginNotifications(ctx)
	clientId, retiredId, paidId := server.NewId(), server.NewId(), server.NewId()
	owner.RecordRouteRejection(clientId, retiredId, false, refusalReplayInactive(), nil)
	balanceRefusalCreate(ctx, clientId, server.NewId(), paidId, false, balanceRefusalExhausted())

	replaysBefore := refusalReplayCounter(t, "urnetwork_connect_control_refusal_replays_total", map[string]string{"cause": "mixed"})
	answer, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, refusalReplayCreate(retiredId, false), refusalReplayCreate(paidId, false)))
	if !ok {
		t.Fatal("the pack was not answered before the state query")
	}
	result, err := ReplyConnectControl(ctx, answer)
	if err != nil {
		t.Fatal(err)
	}
	contractErrors := balanceRefusalResults(t, result)
	if len(contractErrors) != 2 || contractErrors[0] != protocol.ContractError_Reliability || contractErrors[1] != protocol.ContractError_InsufficientBalance {
		t.Fatalf("answered %v, want Reliability then InsufficientBalance", contractErrors)
	}
	if replays := refusalReplayCounter(t, "urnetwork_connect_control_refusal_replays_total", map[string]string{"cause": "mixed"}); replays != replaysBefore+1 {
		t.Fatalf("mixed answers rose by %v, want 1", replays-replaysBefore)
	}
}

// A proof that raises, as a read can under load, refuses nothing: the request
// goes on to the state query instead of failing its credential check.
func TestABalanceProofThatRaisesLeavesTheRequestToTheStateQuery(t *testing.T) {
	withBalanceRefusalSeams(t, nil)
	proveContractRefusalBeforeAdmission = func(context.Context, server.Id, server.Id, model.ByteCount) error {
		server.Raise(errors.New("synthetic grant read failure"))
		return nil
	}
	ctx := balanceRefusalHttpContext(t)
	clientId, destinationId := server.NewId(), server.NewId()
	balanceRefusalCreate(ctx, clientId, server.NewId(), destinationId, false, balanceRefusalExhausted())
	if _, ok := PrepareConnectControl(ctx, clientId, refusalReplayArgs(t, refusalReplayCreate(destinationId, false))); ok {
		t.Fatal("a request whose proof raised was answered before the state query")
	}
}

// The record is bounded: a full record drops its expired routes at most once
// a timeout and otherwise records nothing new.
func TestContractBalanceRefusalsAreBounded(t *testing.T) {
	refusals := newContractBalanceRefusals(&ContractBalanceRefusalSettings{RecordTimeout: 30 * time.Second, MaxCount: 2, ProofTimeout: time.Second})
	start := time.Unix(1_000_000, 0)
	clientId, payerId := server.NewId(), server.NewId()
	first, second, third := server.NewId(), server.NewId(), server.NewId()
	refusals.record(clientId, first, payerId, start)
	refusals.record(clientId, second, payerId, start.Add(time.Second))
	refusals.record(clientId, third, payerId, start.Add(2*time.Second))
	if _, ok := refusals.payer(clientId, third, start.Add(2*time.Second)); ok {
		t.Fatal("a full record added a route")
	}
	// that full record pruned at 2 s, so it prunes again only from 32 s, even
	// though the first route expired at 30 s
	refusals.record(clientId, third, payerId, start.Add(31*time.Second))
	if len(refusals.routeRefusals) != 2 {
		t.Fatal("a full record pruned twice within a timeout")
	}
	refusals.record(clientId, third, payerId, start.Add(32*time.Second))
	if payer, ok := refusals.payer(clientId, third, start.Add(32*time.Second)); !ok || payer != payerId {
		t.Fatal("a record with expired routes did not add a route")
	}
	if _, ok := refusals.payer(clientId, second, start.Add(32*time.Second)); ok {
		t.Fatal("a route outlived its record's timeout")
	}
}
