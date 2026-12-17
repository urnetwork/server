// A contract request that carries a request id (CreateContract.request_id) is
// created at most once per authenticated client and id while its record
// lives. The client keeps one id for one contract need: the transport resends a
// written request with the same bytes when its answer is lost, and the
// contract manager retries the same need with the same id after a request got
// no answer. Before the id, every copy created and escrowed a contract, and
// every copy but the one answered held the payer's balance until the expiry
// sweep closed it at zero.
//
// The record lives in Redis under the client and the id, on one key, and is
// claimed, recorded and given back through the Redis claim primitive
// (server/redis_claim.go), the one the API's idempotency keys use
// (router/idempotency.go), so the two keep one rule:
//   - A request claims the id with one SET NX GET before anything is read or
//     escrowed, for ClaimTimeout. A claimed request creates as before, then
//     replaces its claim with the created contract's facts for RecordTimeout,
//     right after the model committed it and before anything can still refuse
//     the response. The record is also written where nothing holds the id: a
//     claim that ended while its request still created, and that no other
//     request has taken since, so a repeat is answered with the contract
//     instead of creating a second one.
//   - A request that created nothing, refused, failed or panicked gives its
//     claim back, so a retry runs again, as before. This is where contracts
//     differ from the API's keys, which record a final refusal: a contract
//     refusal (too little balance, no permission) depends on state that
//     changes between the retries of one contract need, so a retry is decided
//     again (CODESTYLE, idempotent API requests; owner decision, 2026-12-11).
//   - From the escrow commit on, the work that completes the contract (its
//     stream join in newContract, and the record write) runs to its end when
//     the request ends first, for at least PostCommitTimeout: a request whose
//     client went away after the commit still records its contract, and a
//     repeat of its id is answered with it.
//   - A repeat whose id holds a created contract is answered with that contract,
//     signed as its creation was, from the destination's current provide
//     secret and metadata. Nothing is escrowed or written.
//   - A repeat whose id another request holds reads the record again until the
//     holder records or gives it back, for PendingWaitTimeout. A holder still
//     creating then is answered with a result that has neither contract nor
//     error, which tells the client to ask again with the same id.
//   - A repeat whose id names different request content (the fingerprint
//     excludes the id itself and the used contract ids, which change between a
//     need's retries) is refused as Invalid and creates nothing. The same
//     applies when the existing record cannot be decoded (QD-1965).
//
// The id makes a retry's answer repeatable; integrity does not rest on it. A
// second request for one need under another id, or with none (a client from
// before the id, or a new operation after a failed one's deadline), creates a
// second contract, and the model keeps every invariant for it: each contract
// is escrowed on its own, and the expiry sweep closes one left unused and
// returns its escrow (TestCreateContractTwoRequestsForOneNeedKeepEscrowInvariants).
//
// Without an id, with the record turned off, or when the first Redis call of
// a request fails, the request creates as before the id: availability over
// deduplication, since contract creation itself must not fail on this record.
// A claim whose call failed may still have landed with its reply lost, so it
// is never left to hold the id until ClaimTimeout: a request whose first claim
// failed records its contract under it, or where nothing holds the id, or
// gives it back when it creates nothing, and a repeat whose claim fails while
// it waits for another holder gives it back before it is answered.
// A committed contract is not recorded when its stream join fails or outlasts
// its bound, which gives the claim back, or when its record write fails or its
// process ends before the write, which leaves the claim until ClaimTimeout. A
// repeat after either creates a second contract, as before the id, and the
// first is left to the expiry sweep.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Tunables of the request id record. See the file comment.
type ContractCreateRequestSettings struct {
	// How long the record of a created contract answers a repeat of its id,
	// from the record's write. It outlasts a need's deadline on the client
	// (30 s from the need's first request: a send sequence's contract wait,
	// connect SendBufferSettings.CreateContractTimeout, and the id's own
	// bound, ContractManagerSettings.CreateContractRequestIdTimeout) plus the
	// 15 s budget of the last request sent before it, whose last copy leaves
	// within about 45 s of the first; after the deadline the client sends a
	// new id, never the old one. Redis
	// keeps one record of about 276 bytes per created contract for this long,
	// so the record's memory is in proportion to it: 1 minute holds half what
	// 2 minutes did. It stays well under the 12 minutes after which the expiry
	// sweep closes an unused contract (closeExpiredContractsCutoff), so a
	// repeat is never answered with a contract the sweep may have closed.
	// Non-positive turns the record off: every request creates.
	RecordTimeout time.Duration
	// How long a request holds its id while it creates. A holder that died, or
	// whose record write failed, holds the id until this ends: its repeats are
	// answered to ask again until then, and a repeat after it creates. So it
	// must stay well under the client's contract wait (connect
	// SendBufferSettings.CreateContractTimeout, 30 s), which leaves a sequence
	// whose holder died time to create after the claim ends instead of
	// spending its whole wait asked to ask again. It must also cover a slow
	// creation with its post-commit work (PostCommitTimeout) and record write
	// (RedisTimeout): a creation that holds the id longer can be created
	// twice, as before the id. Non-positive turns the record off.
	ClaimTimeout time.Duration
	// The least time the work after an escrow commit (the contract's stream
	// join, and the write of its record) has to finish once its request has
	// ended, from the commit; the request's own deadline bounds it when that
	// is later. Every creation runs that work this way, with or without an id.
	// 5 s is many times a stream join's few database writes, and stays well
	// inside ClaimTimeout, which must cover it. Non-positive ends that work
	// with its request, as before: a request canceled in its stream join
	// raises there and gives its claim back.
	PostCommitTimeout time.Duration
	// How long a repeat waits for the holder of its id to record or give it
	// back before it is answered to ask again. Short against the client's
	// 15 s budget for the request, which a resend after a lost answer has
	// mostly spent. Non-positive answers at once.
	PendingWaitTimeout time.Duration
	// The first wait between a waiting repeat's reads of the record. It doubles
	// per read up to PendingPollMaxInterval, a maximum below it keeping it
	// as is. 10 ms finds a holder that records within a typical creation's
	// tens of milliseconds early, and 200 ms bounds the 2 s wait to about 15
	// reads. Non-positive reads once more, when the wait ends.
	PendingPollInterval    time.Duration
	PendingPollMaxInterval time.Duration
	// Bounds each Redis call of the record. A claim that fails within it
	// creates without the record. 1 s is far above a Redis round trip, and
	// bounds what an unavailable record adds to a creation: this at its
	// claim, and this again at its record write or release. Non-positive
	// fails every call: every request creates without the record.
	RedisTimeout time.Duration

	// The Redis record's wire sizes in bytes. Only a new layout version
	// changes these. Keep them private so a caller setting timeouts cannot
	// change what the other readers of this key accept.
	recordFormat contractCreateRecordFormat

	// Runs once when a repeat finds its id held by another request, before it
	// waits. Nil in production.
	pendingForTest func()
	// Runs after each claim call with what the call returned, and returns what
	// the record sees: a test loses the reply of a claim that landed here. Nil
	// in production.
	afterClaimForTest func(previous []byte, claimed bool, err error) ([]byte, bool, error)
}

// The shared prefix and the variable parts of the request record versions.
type contractCreateRecordFormat struct {
	headerByteCount  int
	claimByteCount   int
	createdByteCount int
	sealsByteCount   int
}

// A new instance on every call.
func DefaultContractCreateRequestSettings() *ContractCreateRequestSettings {
	// All versions begin with the version, state and fingerprint. A claim
	// adds its token. A creation adds its facts, followed in versions 2 and 3 by
	// two optional ids, the class and a window delegation presence byte.
	headerByteCount := 2 + 16
	return &ContractCreateRequestSettings{
		RecordTimeout:          1 * time.Minute,
		ClaimTimeout:           20 * time.Second,
		PostCommitTimeout:      5 * time.Second,
		PendingWaitTimeout:     2 * time.Second,
		PendingPollInterval:    10 * time.Millisecond,
		PendingPollMaxInterval: 200 * time.Millisecond,
		RedisTimeout:           1 * time.Second,
		recordFormat: contractCreateRecordFormat{
			headerByteCount:  headerByteCount,
			claimByteCount:   headerByteCount + 16,
			createdByteCount: headerByteCount + 16 + 8 + 4 + 8 + 8 + 1 + 16,
			sealsByteCount:   1 + 16 + 1 + 16 + 4 + 1,
		},
	}
}

type contractCreateRequestSettingsKey struct{}

// Settings for the CreateContract calls under ctx. Tests set their own.
func withContractCreateRequestSettings(ctx context.Context, settings *ContractCreateRequestSettings) context.Context {
	return context.WithValue(ctx, contractCreateRequestSettingsKey{}, settings)
}

// The settings under ctx, else the defaults.
func contractCreateRequestSettingsFromContext(ctx context.Context) *ContractCreateRequestSettings {
	if settings, ok := ctx.Value(contractCreateRequestSettingsKey{}).(*ContractCreateRequestSettings); ok && settings != nil {
		// A caller that supplied only timeouts still uses the same format.
		if settings.recordFormat == (contractCreateRecordFormat{}) {
			resolved := *settings
			resolved.recordFormat = DefaultContractCreateRequestSettings().recordFormat
			return &resolved
		}
		return settings
	}
	return DefaultContractCreateRequestSettings()
}

var contractCreateRequestResults = []string{
	"claimed", "repeat", "in_progress", "conflict", "unrecorded", "malformed",
	"recorded", "record_failed", "released", "release_failed",
}

var contractCreateRequestCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_contract_create_requests_total",
	Help: "CreateContract requests that carry a request id, by what the id's record did: claimed (created under the id), repeat (answered with the contract the id created), in_progress (answered to ask again while another copy held the id), conflict (the id named other request content or an unreadable record), unrecorded (the record was off or unavailable, so it created without holding the id; a failed claim, which may have landed, is then recorded under or given back), malformed (an id that is not 16 bytes, created without a record), recorded and record_failed (the write of a created contract's record), released and release_failed (a claim given back without a contract).",
}, []string{"result"})

func init() {
	for _, result := range contractCreateRequestResults {
		contractCreateRequestCounter.WithLabelValues(result)
	}
	prometheus.MustRegister(contractCreateRequestCounter)
}

// What a request found for its id.
type contractCreateClaim int

const (
	// no id, or no record: create as before the id
	contractCreateUnrecorded contractCreateClaim = iota
	// this request holds the id: create, then record
	contractCreateClaimed
	// the id created a contract: answer with it
	contractCreateRepeat
	// another request still holds the id: answer to ask again
	contractCreateInProgress
	// Refuse an id with different request content or an unreadable record.
	contractCreateConflict
)

// The facts of a committed contract that its signed result is made from.
type contractCreated struct {
	contractId        server.Id
	transferByteCount model.ByteCount
	streamId          *server.Id
	expirationTime    time.Time
	provideMode       model.ProvideMode
	// C13's seals, as the creation signed them (D-PROTO-19). A repeat of the
	// id signs the same. The window delegation is not recorded: a repeat's
	// own request carries it, the creation's by the fingerprint.
	seals contractSeals
}

const contractCreateRecordVersion = 1

// The layout of a created contract's record that also holds its seals
// (contractCreated.seals) after the version 1 facts. A creation with no
// seals writes version 1 instead.
const contractCreateRecordSealedVersion = 2

// A created record with the same layout as version 2 and a marked sidecar
// subject (QD-1965). Unmarked creations keep the earlier encodings.
const contractCreateRecordSidecarVersion = 3

const (
	contractCreateRecordClaimed = 1
	contractCreateRecordCreated = 2
)

// Whether the seals seal nothing.
func (self contractSeals) empty() bool {
	return self.sourceSubjectClientId == nil && !self.sourceSubjectSidecarHeld && self.sourceNetworkId == nil &&
		self.contractClass == protocol.ContractClass_ContractClassUnset && len(self.windowDelegation) == 0
}

// Appends the seal fields shared by versions 2 and 3.
func appendContractCreateRecordSeals(value []byte, seals contractSeals) []byte {
	for _, id := range []*server.Id{seals.sourceSubjectClientId, seals.sourceNetworkId} {
		if id != nil {
			value = append(value, 1)
			value = append(value, id.Bytes()...)
		} else {
			value = append(value, 0)
			value = append(value, make([]byte, 16)...)
		}
	}
	value = binary.BigEndian.AppendUint32(value, uint32(seals.contractClass))
	if 0 < len(seals.windowDelegation) {
		value = append(value, 1)
	} else {
		value = append(value, 0)
	}
	return value
}

// Reads the seals of a version 2 or 3 record, the window delegation from the
// repeat's own request, which the fingerprint makes the creation's.
func parseContractCreateRecordSeals(version byte, facts []byte, createContract *protocol.CreateContract) contractSeals {
	seals := contractSeals{sourceSubjectSidecarHeld: version == contractCreateRecordSidecarVersion}
	if facts[0] == 1 {
		subjectClientId := server.Id(facts[1:17])
		seals.sourceSubjectClientId = &subjectClientId
	}
	if facts[17] == 1 {
		networkId := server.Id(facts[18:34])
		seals.sourceNetworkId = &networkId
	}
	seals.contractClass = protocol.ContractClass(int32(binary.BigEndian.Uint32(facts[34:38])))
	if facts[38] == 1 {
		seals.windowDelegation = createContract.WindowDelegation
	}
	return seals
}

// The record's key: one per client and id, on the client's slot.
func contractCreateRequestKey(clientId server.Id, requestId server.Id) string {
	return fmt.Sprintf("contract_create_request:{%s}:%s", clientId, requestId)
}

// One CreateContract's use of its request id. Owned by that one call, so not
// safe for concurrent use. A nil record does nothing. The key carries the
// request id, an idempotency key, so it is never logged; logs name the client.
type contractCreateRecord struct {
	settings    *ContractCreateRequestSettings
	clientId    server.Id
	key         string
	fingerprint [16]byte
	// the claim this request wrote, or may have written when its call failed,
	// and still holds; nil once recorded or given back
	claimValue []byte
}

// Claims the request's id, or reads what holds it. The record is nil unless
// this request holds the claim, or may hold it: an unrecorded request whose
// first claim failed creates with a record, which records under that claim or
// gives it back. `created` is set for a repeat.
func beginContractCreateRecord(
	ctx context.Context,
	clientId server.Id,
	createContract *protocol.CreateContract,
) (record *contractCreateRecord, claim contractCreateClaim, created contractCreated, returnErr error) {
	if len(createContract.RequestId) == 0 {
		return nil, contractCreateUnrecorded, contractCreated{}, nil
	}
	requestId, err := server.IdFromBytes(createContract.RequestId)
	if err != nil {
		contractCreateRequestCounter.WithLabelValues("malformed").Inc()
		return nil, contractCreateUnrecorded, contractCreated{}, nil
	}
	settings := contractCreateRequestSettingsFromContext(ctx)
	if settings.RecordTimeout <= 0 || settings.ClaimTimeout <= 0 {
		contractCreateRequestCounter.WithLabelValues("unrecorded").Inc()
		return nil, contractCreateUnrecorded, contractCreated{}, nil
	}
	key := contractCreateRequestKey(clientId, requestId)
	// The request content the id names: the request without the id itself and
	// the used contract ids, which a need's retries may change.
	fingerprint := func() [16]byte {
		content := proto.Clone(createContract).(*protocol.CreateContract)
		content.RequestId = nil
		content.UsedContractIds = nil
		contentBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(content)
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(contentBytes)
		return [16]byte(sum[:16])
	}()
	// the claim, with a token of this request's own for the compare-and-set
	claimValue := make([]byte, 0, settings.recordFormat.claimByteCount)
	claimValue = append(claimValue, contractCreateRecordVersion, contractCreateRecordClaimed)
	claimValue = append(claimValue, fingerprint[:]...)
	claimValue = append(claimValue, server.NewId().Bytes()...)

	// Reads a record value: its state and fingerprint, and the created
	// contract when it holds one.
	parse := func(value []byte) (state byte, recordFingerprint [16]byte, recordCreated contractCreated, err error) {
		if len(value) < settings.recordFormat.headerByteCount {
			err = errors.New("contract create request record has an unknown format")
			return
		}
		createdLength := settings.recordFormat.createdByteCount
		version := value[0]
		switch version {
		case contractCreateRecordVersion:
		case contractCreateRecordSealedVersion, contractCreateRecordSidecarVersion:
			createdLength += settings.recordFormat.sealsByteCount
		default:
			err = errors.New("contract create request record has an unknown format")
			return
		}
		state = value[1]
		copy(recordFingerprint[:], value[2:settings.recordFormat.headerByteCount])
		switch state {
		case contractCreateRecordClaimed:
			if len(value) != settings.recordFormat.claimByteCount {
				err = errors.New("contract create request claim is malformed")
			}
		case contractCreateRecordCreated:
			if len(value) != createdLength {
				err = errors.New("contract create request record is malformed")
				return
			}
			facts := value[settings.recordFormat.headerByteCount:]
			recordCreated.contractId = server.Id(facts[0:16])
			recordCreated.transferByteCount = model.ByteCount(binary.BigEndian.Uint64(facts[16:24]))
			// facts[24:28] held the contract's priority: zero since contracts
			// carry no paid status (transfer.proto, StoredContract field 6)
			recordCreated.expirationTime = time.UnixMilli(int64(binary.BigEndian.Uint64(facts[28:36]))).UTC()
			recordCreated.provideMode = model.ProvideMode(int64(binary.BigEndian.Uint64(facts[36:44])))
			if facts[44] == 1 {
				streamId := server.Id(facts[45:61])
				recordCreated.streamId = &streamId
			}
			if version != contractCreateRecordVersion {
				recordCreated.seals = parseContractCreateRecordSeals(version, value[settings.recordFormat.createdByteCount:], createContract)
			}
		default:
			err = errors.New("contract create request record has an unknown state")
		}
		return
	}

	// the record of a claim this request holds, or may hold
	newRecord := func() *contractCreateRecord {
		return &contractCreateRecord{
			settings:    settings,
			clientId:    clientId,
			key:         key,
			fingerprint: fingerprint,
			claimValue:  claimValue,
		}
	}

	waitEnd := time.Now().Add(settings.PendingWaitTimeout)
	pollInterval := settings.PendingPollInterval
	pendingObserved := false
	for {
		previous, claimed, err := func() ([]byte, bool, error) {
			redisCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
			defer cancel()
			return server.RedisClaim(redisCtx, key, claimValue, settings.ClaimTimeout)
		}()
		if settings.afterClaimForTest != nil {
			previous, claimed, err = settings.afterClaimForTest(previous, claimed, err)
		}
		if err != nil {
			// The claim may have landed with its reply lost. It is recorded
			// under or given back, never left to hold the id until
			// ClaimTimeout.
			if !pendingObserved {
				// The first call failed: create without holding the id, as
				// before the id. Creation itself does not wait on this record.
				// The record writes the contract under the claim, or where
				// nothing holds the id, or gives the claim back.
				if glog.V(1) {
					glog.Infof("[contract][request]%s record unavailable = %v\n", clientId, err)
				}
				contractCreateRequestCounter.WithLabelValues("unrecorded").Inc()
				return newRecord(), contractCreateUnrecorded, contractCreated{}, nil
			}
			// A repeat that waited for another holder gives its claim back,
			// then is answered as before.
			ctxErr := ctx.Err()
			newRecord().finish(ctx)
			if ctxErr != nil {
				return nil, contractCreateUnrecorded, contractCreated{}, ctxErr
			}
			// Another request held the id: creating now could create twice.
			contractCreateRequestCounter.WithLabelValues("in_progress").Inc()
			return nil, contractCreateInProgress, contractCreated{}, nil
		}
		if claimed {
			contractCreateRequestCounter.WithLabelValues("claimed").Inc()
			return newRecord(), contractCreateClaimed, contractCreated{}, nil
		}
		state, recordFingerprint, recordCreated, err := parse(previous)
		// An unreadable record already holds the id. Creating again would
		// lose its seals and could reserve a second contract (QD-1965).
		if err != nil || recordFingerprint != fingerprint {
			contractCreateRequestCounter.WithLabelValues("conflict").Inc()
			return nil, contractCreateConflict, contractCreated{}, nil
		}
		if state == contractCreateRecordCreated {
			contractCreateRequestCounter.WithLabelValues("repeat").Inc()
			return nil, contractCreateRepeat, recordCreated, nil
		}
		// another request holds the id
		if !pendingObserved {
			pendingObserved = true
			if settings.pendingForTest != nil {
				settings.pendingForTest()
			}
		}
		remaining := time.Until(waitEnd)
		if remaining <= 0 {
			contractCreateRequestCounter.WithLabelValues("in_progress").Inc()
			return nil, contractCreateInProgress, contractCreated{}, nil
		}
		wait := remaining
		if 0 < pollInterval {
			wait = min(pollInterval, remaining)
			pollInterval = min(2*pollInterval, max(pollInterval, settings.PendingPollMaxInterval))
		}
		select {
		case <-ctx.Done():
			return nil, contractCreateUnrecorded, contractCreated{}, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Replaces the claim with the created contract, for repeats of the id, or
// writes the contract where nothing holds the id: a claim that ended while
// the request created, or one whose call failed and that never landed. Runs
// right after the model committed the contract, even when the request has
// ended since, so a repeat of a request whose answer is refused or lost from
// here on is answered with this contract.
func (self *contractCreateRecord) created(ctx context.Context, created contractCreated) {
	if self == nil || self.claimValue == nil {
		return
	}
	claimValue := self.claimValue
	self.claimValue = nil
	version := byte(contractCreateRecordVersion)
	length := self.settings.recordFormat.createdByteCount
	if !created.seals.empty() {
		version = contractCreateRecordSealedVersion
		if created.seals.sourceSubjectSidecarHeld {
			version = contractCreateRecordSidecarVersion
		}
		length += self.settings.recordFormat.sealsByteCount
	}
	value := make([]byte, 0, length)
	value = append(value, version, contractCreateRecordCreated)
	value = append(value, self.fingerprint[:]...)
	value = append(value, created.contractId.Bytes()...)
	value = binary.BigEndian.AppendUint64(value, uint64(created.transferByteCount))
	// where the contract's priority was, kept zero so layout version 1 reads
	// as before
	value = binary.BigEndian.AppendUint32(value, 0)
	value = binary.BigEndian.AppendUint64(value, uint64(created.expirationTime.UnixMilli()))
	value = binary.BigEndian.AppendUint64(value, uint64(int64(created.provideMode)))
	if created.streamId != nil {
		value = append(value, 1)
		value = append(value, created.streamId.Bytes()...)
	} else {
		value = append(value, 0)
		value = append(value, make([]byte, 16)...)
	}
	if version != contractCreateRecordVersion {
		value = appendContractCreateRecordSeals(value, created.seals)
	}
	redisCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.RedisTimeout)
	defer cancel()
	replaced, err := server.RedisRecordClaim(redisCtx, self.key, claimValue, value, self.settings.RecordTimeout)
	if err != nil || !replaced {
		// The claim, where it landed, stays until ClaimTimeout, and a repeat
		// then creates, as before the id; or another request took the id
		// after the claim ended, and answers its repeats.
		if glog.V(1) {
			glog.Infof("[contract][request]%s record of %s failed (replaced=%t) = %v\n", self.clientId, created.contractId, replaced, err)
		}
		contractCreateRequestCounter.WithLabelValues("record_failed").Inc()
		return
	}
	contractCreateRequestCounter.WithLabelValues("recorded").Inc()
}

// Gives back a claim this request holds, or may hold, without a created
// contract, so the id's next request runs again; a refusal too (see the file
// comment). A recorded claim stays.
func (self *contractCreateRecord) finish(ctx context.Context) {
	if self == nil || self.claimValue == nil {
		return
	}
	claimValue := self.claimValue
	self.claimValue = nil
	redisCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.RedisTimeout)
	defer cancel()
	if err := server.RedisReleaseClaim(redisCtx, self.key, claimValue); err != nil {
		// the claim ends at ClaimTimeout
		contractCreateRequestCounter.WithLabelValues("release_failed").Inc()
		return
	}
	contractCreateRequestCounter.WithLabelValues("released").Inc()
}
