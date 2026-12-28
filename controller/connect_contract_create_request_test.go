// A contract request whose answer is lost is sent again: by the transport, with
// the same bytes, or by the contract manager, as a retry of the same need. Each
// copy used to create and escrow its own contract, which held the payer's
// balance until the expiry sweep closed it. A request id makes every copy
// after the first answer with the first copy's contract. These tests use only
// the protocol and the public client, so they also run against a platform or
// a client without the id.
package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A request for a minimum public contract from the payer to the provider of
// committedExpirationTestClients.
func contractCreateRequestTestCreate(destinationId server.Id, requestId server.Id) *protocol.CreateContract {
	streamVersion := uint32(connect.DefaultStreamVersion)
	return &protocol.CreateContract{
		DestinationId:     destinationId.Bytes(),
		TransferByteCount: uint64(MinContractTransferByteCount),
		StreamVersion:     &streamVersion,
		RequestId:         requestId.Bytes(),
	}
}

// The contracts the source holds to the destination.
func contractCreateRequestTestContracts(ctx context.Context, t testing.TB, sourceId server.Id, destinationId server.Id) []server.Id {
	t.Helper()
	contractIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT contract_id FROM transfer_contract WHERE source_id = $1 AND destination_id = $2`, sourceId, destinationId)
		server.Raise(err)
		defer rows.Close()
		for rows.Next() {
			var contractId server.Id
			server.Raise(rows.Scan(&contractId))
			contractIds = append(contractIds, contractId)
		}
		server.Raise(rows.Err())
	})
	return contractIds
}

// The contract id of a one-frame answer, verified with the provider's secret.
// The frames go back to the pool.
func contractCreateRequestTestAnswer(t testing.TB, frames []*protocol.Frame, secret []byte, request *protocol.CreateContract) server.Id {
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
	if !ok || result.Error != nil || result.Contract == nil {
		t.Fatalf("the answer is not a contract: %v", message)
	}
	if !connect.VerifyStoredContract(connect.DefaultContractManagerSettings(), secret, result.Contract.StoredContractBytes, result.Contract.StoredContractHmac) {
		t.Fatal("the answered contract is not signed with the provider's secret")
	}
	if !proto.Equal(result.CreateContract, request) {
		t.Fatal("the answer does not echo its request")
	}
	stored := &protocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil {
		t.Fatal(err)
	}
	contractId, err := server.IdFromBytes(stored.ContractId)
	if err != nil {
		t.Fatal(err)
	}
	return contractId
}

// The root cause: the transport sends a written request again, with the same
// bytes, when its answer is lost (a pooled socket that went silent and was
// closed by the HTTP/2 health check). The first copy was executed. Without a
// request id the platform created a second contract for the resend; with it,
// the resend is answered with the first copy's contract and exactly one
// contract exists.
func TestCreateContractResentRequestCreatesOneContract(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		request := contractCreateRequestTestCreate(destinationId, server.NewId())
		frame, err := connect.ToFrame(request, connect.DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		defer connect.MessagePoolReturn(frame.MessageBytes)

		// written and executed; the answer is lost on the way back
		lost, err := ConnectControlFrames(ctx, sourceId, []*protocol.Frame{frame}, connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(lost)
			t.Fatal(err)
		}
		createdId := contractCreateRequestTestAnswer(t, lost, secret, request)

		// the transport's resend: the same frame bytes
		resent, err := ConnectControlFrames(ctx, sourceId, []*protocol.Frame{frame}, connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(resent)
			t.Fatal(err)
		}
		answeredId := contractCreateRequestTestAnswer(t, resent, secret, request)

		contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId)
		if len(contractIds) != 1 {
			t.Fatalf("a resent request created %d contracts, want one", len(contractIds))
		}
		if answeredId != createdId || contractIds[0] != createdId {
			t.Fatal("the resend was not answered with the contract its first copy created")
		}
	})
}

// A device's out-of-band control that runs each request's frames through the
// real control dispatch, in process, as the device's client. The answer to
// the first contract request is lost after the request ran. Each callback
// returns before its request is published as done.
type contractCreateRequestTestOob struct {
	ctx      context.Context
	clientId server.Id

	stateLock  sync.Mutex
	requestIds [][]byte
	lostCount  int

	done    chan error
	running sync.WaitGroup
}

var errContractCreateRequestTestLostAnswer = errors.New("synthetic lost contract answer")

// Takes the frames.
func (self *contractCreateRequestTestOob) SendControl(frames []*protocol.Frame, callback connect.OobResultFunction) {
	creates := false
	for _, frame := range frames {
		if frame.MessageType != protocol.MessageType_TransferCreateContract {
			continue
		}
		creates = true
		request := &protocol.CreateContract{}
		if err := proto.Unmarshal(frame.MessageBytes, request); err == nil {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.requestIds = append(self.requestIds, request.RequestId)
			}()
		}
	}
	if !creates {
		for _, frame := range frames {
			connect.MessagePoolReturn(frame.MessageBytes)
		}
		callback(nil, nil)
		return
	}
	lose := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.lostCount += 1
		return self.lostCount == 1
	}()
	self.running.Add(1)
	go func() {
		defer self.running.Done()
		// the database raises a canceled test's end, which nothing else on this goroutine takes
		resultFrames, err := server.HandleError2(func() ([]*protocol.Frame, error) {
			return ConnectControlFrames(self.ctx, self.clientId, frames, connect.DefaultContractManagerSettings())
		}, func(err error) ([]*protocol.Frame, error) {
			return nil, err
		})
		for _, frame := range frames {
			connect.MessagePoolReturn(frame.MessageBytes)
		}
		// the answer travels as a pack, as over the api
		resultPack := &protocol.Pack{}
		packBytes, marshalErr := proto.Marshal(&protocol.Pack{Frames: resultFrames})
		returnConnectControlFrames(resultFrames)
		if marshalErr == nil {
			marshalErr = proto.Unmarshal(packBytes, resultPack)
		}
		err = errors.Join(err, marshalErr)
		if lose && err == nil {
			callback(nil, errContractCreateRequestTestLostAnswer)
		} else {
			callback(resultPack.Frames, err)
		}
		self.done <- err
	}()
}

// The caller's retry: the contract manager asks again for the same contract
// need after its request got no answer, here a lost answer. The device's real
// contract manager keeps the need's request id for the retry, and the platform
// answers it with the contract the lost request created, which the device then
// takes. One contract exists. A request for the need's successor is new.
func TestCreateContractCallerRetryCreatesOneContract(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, _ := committedExpirationTestClients(ctx, t)

		clientCtx, cancel := context.WithCancel(ctx)
		oob := &contractCreateRequestTestOob{
			ctx:      ctx,
			clientId: sourceId,
			done:     make(chan error, 8),
		}
		client := connect.NewClient(clientCtx, connect.Id(sourceId), oob, connect.DefaultClientSettings())
		defer func() {
			client.Cancel()
			cancel()
			oob.running.Wait()
		}()
		manager := client.ContractManager()
		key := connect.ContractKey{Destination: connect.DestinationId(connect.Id(destinationId))}
		byteCount := connect.ByteCount(MinContractTransferByteCount)
		awaitRequest := func(what string) error {
			t.Helper()
			select {
			case err := <-oob.done:
				return err
			case <-time.After(30 * time.Second):
				t.Fatalf("timed out waiting for %s", what)
				return nil
			}
		}

		manager.CreateContract(key, 0, byteCount)
		if err := awaitRequest("the request whose answer is lost"); err != nil {
			t.Fatal(err)
		}
		// the sequence's next wait asks again for the same need
		manager.CreateContract(key, 0, byteCount)
		if err := awaitRequest("the retry"); err != nil {
			t.Fatal(err)
		}

		contract := manager.TakeContract(ctx, key, 0)
		if contract == nil {
			t.Fatal("the retry delivered no contract")
		}
		stored := &protocol.StoredContract{}
		if err := proto.Unmarshal(contract.StoredContractBytes, stored); err != nil {
			t.Fatal(err)
		}
		contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId)
		if len(contractIds) != 1 {
			t.Fatalf("a retried contract need created %d contracts, want one", len(contractIds))
		}
		if server.Id(stored.ContractId) != contractIds[0] {
			t.Fatal("the retry delivered a contract other than the one the lost request created")
		}

		// the next need is a new request, and creates
		manager.CreateContract(key, 1, byteCount)
		if err := awaitRequest("the successor's request"); err != nil {
			t.Fatal(err)
		}
		// the request ids of the contract requests sent so far, in order
		requestIds := func() [][]byte {
			oob.stateLock.Lock()
			defer oob.stateLock.Unlock()
			return append([][]byte{}, oob.requestIds...)
		}()
		if len(requestIds) != 3 {
			t.Fatalf("%d contract requests, want three", len(requestIds))
		}
		if len(requestIds[0]) != 16 || string(requestIds[1]) != string(requestIds[0]) {
			t.Fatal("the retry did not carry the lost request's id")
		}
		if len(requestIds[2]) != 16 || string(requestIds[2]) == string(requestIds[0]) {
			t.Fatal("the successor's request reused the retried need's id")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 2 {
			t.Fatalf("the successor's request created %d contracts in all, want two", len(contractIds))
		}
	})
}
