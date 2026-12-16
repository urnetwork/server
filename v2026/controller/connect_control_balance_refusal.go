package controller

// A payer out of balance is refused on every contract it pays for until its
// balance changes, and its clients ask again on their own interval. From
// 2026-12-13 one free provider network's clients, about 1,100 of them asking
// for contracts to each other, drew up to about 11,000 such refusals a minute
// at the api. Each was a /connect/control request that ran its client state
// query, its request id claim and release, the route's relationship, provide
// mode, secret, metadata and lifecycle reads, and only then the balance proof
// that refused it (model/subscription_redis_exhaustion.go).
//
// The api records each route, a client and a destination, whose direct
// non-companion request escrow admission refused for the exhaustion of the
// payer, the client's own network (newContract), for RecordTimeout. A control
// request whose every frame repeats such a route, or a recorded route refusal
// (connect_control_refusal_replay.go), is answered after its credential's
// signature, claims and session checks and before its client state query,
// when a proof of the payer's grants made now refuses each such frame as
// escrow admission would (model.ProveContractRefusalBeforeAdmission). A frame
// that carries a request id is answered so only while the id holds no record:
// a repeat of an id is answered by the creation path, which needs the state
// query. Any other request, and any frame the proof does not refuse, runs the
// state query and the creation path as before.
//
// The answer is the creation path's for the frame now: the balance is read
// now, so a top-up is seen at once, InsufficientBalance is counted as the
// creation path counts it, and the payer's due contracts are requested closed.
// The record trades the route's other checks, the destination's lifecycle and
// provide modes and the source's credential state, for the reads it saves:
// they are those of the refusal it was recorded from, at most RecordTimeout
// old, as the route refusal ring's are for up to 60 s. The record is never
// renewed by an answer it makes, so each route runs the creation path at least
// once a RecordTimeout. A copy of a request that arrives while another copy of
// the same id creates is answered here without waiting for it; if that copy
// creates a contract, the contract is left to the expiry sweep, as a second
// request for one need under another id is (connect_contract_create_request.go).
//
// The answer grants nothing: it reports a refusal and creates nothing.
// urnetwork_connect_control_refusal_replays_total{cause="insufficient_balance"}
// counts the requests answered this way.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

type ContractBalanceRefusalSettings struct {
	// How long a route refused for its payer's balance is answered from its
	// record, from the refusal that recorded it. It bounds how old the
	// route's destination and source checks may be; 30 s is half the route
	// refusal ring's 60 s. Non-positive records nothing.
	RecordTimeout time.Duration
	// The most routes recorded. A full record drops its expired routes at most
	// once a RecordTimeout and otherwise adds none, so a route it cannot add
	// runs the creation path as before. About 100 bytes a route.
	MaxCount int
	// The most a proof made before the state query may take, out of the
	// credential check's own budget (session.AuthTimeout, 30 s). A proof that
	// runs out, or fails, refuses nothing, and the request runs the state
	// query and the creation path with the rest of the budget. A proof is one
	// indexed read of the payer's grants and one Redis pipeline a page.
	// Non-positive makes no proof, so nothing is answered from the record.
	ProofTimeout time.Duration
}

func DefaultContractBalanceRefusalSettings() *ContractBalanceRefusalSettings {
	return &ContractBalanceRefusalSettings{
		RecordTimeout: 30 * time.Second,
		MaxCount:      64 * 1024,
		ProofTimeout:  2 * time.Second,
	}
}

type contractBalanceRefusalKey struct {
	clientId      server.Id
	destinationId server.Id
}

type contractBalanceRefusal struct {
	payerNetworkId server.Id
	expireTime     time.Time
}

// The routes this process refused for their payer's balance. Safe for
// concurrent use.
type contractBalanceRefusals struct {
	settings *ContractBalanceRefusalSettings

	stateLock     sync.Mutex
	routeRefusals map[contractBalanceRefusalKey]contractBalanceRefusal
	pruneTime     time.Time
}

func newContractBalanceRefusals(settings *ContractBalanceRefusalSettings) *contractBalanceRefusals {
	return &contractBalanceRefusals{
		settings:      settings,
		routeRefusals: map[contractBalanceRefusalKey]contractBalanceRefusal{},
	}
}

// The process's record, read by the api's /connect/control and written by its
// creation path. The seams the tests replace: the record and the proof.
var (
	defaultContractBalanceRefusals      = newContractBalanceRefusals(DefaultContractBalanceRefusalSettings())
	proveContractRefusalBeforeAdmission = model.ProveContractRefusalBeforeAdmission
)

// A test environment reset starts the next environment with no route recorded.
func init() {
	server.OnReset(func() {
		defaultContractBalanceRefusals.clear()
	})
}

func (self *contractBalanceRefusals) record(clientId server.Id, destinationId server.Id, payerNetworkId server.Id, now time.Time) {
	timeout := self.settings.RecordTimeout
	if timeout <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	key := contractBalanceRefusalKey{clientId: clientId, destinationId: destinationId}
	if _, ok := self.routeRefusals[key]; !ok && self.settings.MaxCount <= len(self.routeRefusals) {
		if now.Before(self.pruneTime.Add(timeout)) {
			return
		}
		self.pruneTime = now
		for routeKey, refusal := range self.routeRefusals {
			if !now.Before(refusal.expireTime) {
				delete(self.routeRefusals, routeKey)
			}
		}
		if self.settings.MaxCount <= len(self.routeRefusals) {
			return
		}
	}
	self.routeRefusals[key] = contractBalanceRefusal{
		payerNetworkId: payerNetworkId,
		expireTime:     now.Add(timeout),
	}
}

// The payer the route was refused for, while its record lives.
func (self *contractBalanceRefusals) payer(clientId server.Id, destinationId server.Id, now time.Time) (server.Id, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	key := contractBalanceRefusalKey{clientId: clientId, destinationId: destinationId}
	refusal, ok := self.routeRefusals[key]
	if !ok {
		return server.Id{}, false
	}
	if !now.Before(refusal.expireTime) {
		delete(self.routeRefusals, key)
		return server.Id{}, false
	}
	return refusal.payerNetworkId, true
}

func (self *contractBalanceRefusals) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.routeRefusals)
	self.pruneTime = time.Time{}
}

// Records a route the creation path refused for its payer's exhaustion: a
// direct request (`direct`: not a companion, not settled as one, and with no
// intermediary) from the api's HTTP control, whose source's network pays.
func noteContractBalanceRefusal(ctx context.Context, sourceId server.Id, destinationId server.Id, payerNetworkId server.Id, direct bool, err error) {
	if !direct || sourceId == ControlId || destinationId == ControlId || ctx.Err() != nil {
		return
	}
	if !errors.Is(err, model.ErrContractBalanceExhausted) {
		return
	}
	if httpIngress, _ := ctx.Value(controlHttpIngressKey{}).(bool); !httpIngress {
		return
	}
	defaultContractBalanceRefusals.record(sourceId, destinationId, payerNetworkId, time.Now())
}

// Whether the frame's request id holds no record, read without claiming it.
// False when the read fails: the creation path then decides.
var contractCreateRequestIdFree = func(ctx context.Context, clientId server.Id, createContract *protocol.CreateContract) bool {
	if len(createContract.RequestId) == 0 {
		return true
	}
	requestId, err := server.IdFromBytes(createContract.RequestId)
	if err != nil {
		// the creation path creates such a request without a record
		return true
	}
	settings := contractCreateRequestSettingsFromContext(ctx)
	if settings.RecordTimeout <= 0 || settings.ClaimTimeout <= 0 {
		return true
	}
	free := false
	server.HandleError(func() {
		server.Redis(ctx, func(client server.RedisClient) {
			_, err := client.Get(ctx, contractCreateRequestKey(clientId, requestId)).Bytes()
			if errors.Is(err, redis.Nil) {
				free = true
				return
			}
			server.Raise(err)
		})
	})
	return free
}

// The refusal the creation path would answer now for a frame repeating a route
// refused for its payer's balance: nil unless the route's record lives, the
// frame is a direct non-companion request with a free request id, and a proof
// of the payer's grants refuses it.
func prepareContractBalanceRefusal(ctx context.Context, clientId server.Id, destinationId server.Id, createContract *protocol.CreateContract) error {
	payerNetworkId, ok := defaultContractBalanceRefusals.payer(clientId, destinationId, time.Now())
	if !ok || createContract.Companion || len(createContract.IntermediaryIds) != 0 {
		return nil
	}
	if !contractCreateRequestIdFree(ctx, clientId, createContract) {
		return nil
	}
	timeout := defaultContractBalanceRefusals.settings.ProofTimeout
	if timeout <= 0 {
		return nil
	}
	// the escrow newContract would request for it
	requested := min(
		max(MinContractTransferByteCount, model.ByteCount(createContract.TransferByteCount)),
		MaxContractTransferByteCount,
	)
	proofCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// a read that raises refuses nothing: the credential check goes on
	var refusal error
	server.HandleError(func() {
		refusal = proveContractRefusalBeforeAdmission(proofCtx, payerNetworkId, clientId, requested)
	})
	return refusal
}

// Whether a frame may be answered from the route's balance record, before the
// proof: the record lives and the frame is a direct non-companion request.
func contractBalanceRefusalCandidate(clientId server.Id, destinationId server.Id, createContract *protocol.CreateContract) bool {
	if createContract.Companion || len(createContract.IntermediaryIds) != 0 {
		return false
	}
	_, ok := defaultContractBalanceRefusals.payer(clientId, destinationId, time.Now())
	return ok
}
