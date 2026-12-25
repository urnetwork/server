// A client without a key history to serve is its own signed member of a
// validator's batch, never a failure of the batch. These tests run the real
// authenticated batch route (stClientKeyBatchTestEndpoint), SQL history, chain
// fixture, signatures and blob publication, read by the validator's own HTTP
// reader.
package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/validator"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

// A validator of one operator, and one provider network it measures. The chain
// fixture serves every boundary it was advanced to. Synthetic ids only.
type stClientKeyAbsenceTest struct {
	tb        testing.TB
	base      *stClientKeyHistoryRPCFixture
	transport *stClientKeyBatchRpcFixture
	endpoint  *httptest.Server
	validator *session.ByJwt
	reader    *validator.HTTPClientKeyHistoryReader
	// the provider network's account and devices, their keys registered at
	// block 100
	account   *session.ByJwt
	networkId server.Id
	userId    server.Id
	devices   []server.Id
	nonce     byte
}

func newStClientKeyAbsenceTest(tb testing.TB, deviceCount int) *stClientKeyAbsenceTest {
	tb.Helper()
	base, credential, cfg := newStClientKeyHistoryControllerFixture(tb)
	self := &stClientKeyAbsenceTest{tb: tb, base: base, validator: credential, networkId: server.NewId(), userId: server.NewId()}
	self.transport = &stClientKeyBatchRpcFixture{base: base, boundaries: map[common.Hash]protocol.ClientKeyEffectiveBoundary{}}
	service := rpc.NewServer()
	for _, name := range []string{"eth", "chain"} {
		if err := service.RegisterName(name, self.transport); err != nil {
			tb.Fatal(err)
		}
	}
	chain := httptest.NewServer(service)
	tb.Cleanup(func() { chain.Close(); service.Stop() })
	cfg.RpcUrls = []string{chain.URL}
	self.advance(100)
	model.Testing_CreateNetwork(tb.Context(), self.networkId, "key-absence-"+self.networkId.String(), self.userId)
	self.account = session.NewByJwt(self.networkId, self.userId, "key-absence", false, false)
	for index := range deviceCount {
		clientId := server.NewId()
		model.Testing_CreateDevice(tb.Context(), self.networkId, server.NewId(), clientId, "device", "test")
		self.devices = append(self.devices, clientId)
		self.setKey(clientId, byte(0x21+index))
	}
	self.endpoint = stClientKeyBatchTestEndpoint(tb)
	reader, err := validator.NewHTTPClientKeyHistoryReader(self.endpoint.URL, func() string { return credential.Testing_Sign() })
	if err != nil {
		tb.Fatal(err)
	}
	self.reader = reader
	return self
}

// The chain finalizes block; registrations and decisions now take it.
func (self *stClientKeyAbsenceTest) advance(block uint64) protocol.ClientKeyEffectiveBoundary {
	self.base.boundary = protocol.ClientKeyEffectiveBoundary{Block: block, Hash: [32]byte(common.BigToHash(new(big.Int).SetUint64(block)))}
	self.transport.boundaries[common.Hash(self.base.boundary.Hash)] = self.base.boundary
	return self.base.boundary
}

// The client's own registration, or its withdrawal for a zero fill.
func (self *stClientKeyAbsenceTest) setKey(clientId server.Id, fill byte) {
	self.tb.Helper()
	var publicKey []byte
	if fill != 0 {
		publicKey = bytes.Repeat([]byte{fill}, 32)
	}
	if err := SetClientKey(self.tb.Context(), clientId, &connectprotocol.ClientKey{PublicKey: publicKey}); err != nil {
		self.tb.Fatal(err)
	}
}

// The owner removes a device, as POST /network/remove-client does.
func (self *stClientKeyAbsenceTest) remove(clientId server.Id) {
	self.tb.Helper()
	ownerSession := session.Testing_CreateClientSession(self.tb.Context(), self.account)
	defer ownerSession.Cancel()
	result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: clientId}, ownerSession)
	if err != nil || result.Error != nil {
		self.tb.Fatalf("the device was not removed: %+v %v", result, err)
	}
}

func (self *stClientKeyAbsenceTest) requests(decision protocol.ClientKeyEffectiveBoundary, clientIds ...server.Id) []protocol.ClientKeyObservationRequest {
	self.nonce++
	requests := make([]protocol.ClientKeyObservationRequest, len(clientIds))
	for index, clientId := range clientIds {
		requests[index] = protocol.ClientKeyObservationRequest{ClientID: [16]byte(clientId), ValidatorHotkey: [32]byte{6}, NativeBlock: decision.Block + 1, NativeHash: [32]byte{7}, NativeEpoch: 2, DecisionBoundary: decision, Nonce: [32]byte{self.nonce, byte(index + 1)}}
	}
	slices.SortFunc(requests, func(a, b protocol.ClientKeyObservationRequest) int {
		return bytes.Compare(a.ClientID[:], b.ClientID[:])
	})
	return requests
}

// One client's verified member of a batch.
type stClientKeyMemberTest struct {
	body []byte
	// the served head's key, or why there is no history
	publicKey [32]byte
	reason    string
}

// The validator's own batch read at a decision. Every member must answer its
// own request under the operator root, and its evidence must be published.
func (self *stClientKeyAbsenceTest) observe(decision protocol.ClientKeyEffectiveBoundary, clientIds ...server.Id) map[server.Id]stClientKeyMemberTest {
	self.tb.Helper()
	requests := self.requests(decision, clientIds...)
	bodies, err := self.reader.ReadBatch(self.tb.Context(), requests, protocol.MaxClientKeyObservationBatchResponseBytes)
	if err != nil {
		self.tb.Fatalf("one client's state failed the validator's whole batch: %v", err)
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		self.tb.Fatal("the operator's evidence store is not configured")
	}
	members := map[server.Id]stClientKeyMemberTest{}
	for index, body := range bodies {
		request := requests[index]
		member, err := protocol.DecodeClientKeyObservationMember(body, uint64(len(body)))
		if err != nil {
			self.tb.Fatal(err)
		}
		verified := stClientKeyMemberTest{body: body}
		var evidence []byte
		current, err := model.GetClientPublicKey(self.tb.Context(), server.Id(request.ClientID))
		if err != nil {
			self.tb.Fatal(err)
		}
		if member.Absence != nil {
			evidence = member.Absence.Absence
			envelope, err := protocol.DecodeClientKeyEvidence(evidence, self.base.domain, protocol.ClientKeyAbsenceEvidenceKind)
			if err != nil {
				self.tb.Fatal(err)
			}
			absence, err := protocol.DecodeClientKeyAbsenceObservation(envelope.Payload)
			if err != nil {
				self.tb.Fatal(err)
			}
			if err := absence.Verify(self.base.domain, request, self.base.root); err != nil {
				self.tb.Fatal(err)
			}
			verified.reason = absence.Reason
			// only a superseded client is absent while GET /key/<client_id>
			// answers with a key
			if (absence.Reason == protocol.ClientKeyAbsenceSuperseded) != (len(current) != 0) {
				self.tb.Fatalf("an absence (%s) was signed against the public current key read (%x)", absence.Reason, current)
			}
		} else if member.Unserved != nil {
			evidence = member.Unserved.Unserved
			envelope, err := protocol.DecodeClientKeyEvidence(evidence, self.base.domain, protocol.ClientKeyUnservedEvidenceKind)
			if err != nil {
				self.tb.Fatal(err)
			}
			unserved, err := protocol.DecodeClientKeyUnservedObservation(envelope.Payload)
			if err != nil {
				self.tb.Fatal(err)
			}
			if err := unserved.Verify(self.base.domain, request, self.base.root); err != nil {
				self.tb.Fatal(err)
			}
			verified.reason = unserved.Reason
			if len(current) == 0 {
				self.tb.Fatalf("a client without a current key is unserved (%s), not absent", unserved.Reason)
			}
		} else {
			evidence = member.History.Observation
			envelope, err := protocol.DecodeClientKeyEvidence(evidence, self.base.domain, protocol.ClientKeyObservationEvidenceKind)
			if err != nil {
				self.tb.Fatal(err)
			}
			observation, err := protocol.DecodeClientKeyObservation(envelope.Payload)
			if err != nil {
				self.tb.Fatal(err)
			}
			wrapper := member.History.History[len(member.History.History)-1]
			head, err := protocol.DecodeClientKeyEvidence(wrapper, self.base.domain, protocol.ClientKeyRegistrationEvidenceKind)
			if err != nil {
				self.tb.Fatal(err)
			}
			registration, err := protocol.DecodeClientKeyRegistration(head.Payload)
			if err != nil {
				self.tb.Fatal(err)
			}
			if err := observation.VerifyRegistration(registration, self.base.domain, request, self.base.root, self.base.root); err != nil {
				self.tb.Fatal(err)
			}
			verified.publicKey = registration.PublicKey
		}
		if _, err := startifact.PrepareClientKeyEvidence(evidence, stClientKeyEvidenceHashTest(self.tb, evidence)); err != nil {
			self.tb.Fatal(err)
		}
		key, err := startifact.EvidenceContentKey(store, stClientKeyEvidenceHashTest(self.tb, evidence))
		if err != nil {
			self.tb.Fatal(err)
		}
		stored, err := store.Get(self.tb.Context(), key)
		if err != nil {
			self.tb.Fatalf("the member's evidence was not published: %v", err)
		}
		published, err := io.ReadAll(stored)
		stored.Close()
		if err != nil || !bytes.Equal(published, evidence) {
			self.tb.Fatalf("the published evidence differs from the member's: %v", err)
		}
		members[server.Id(request.ClientID)] = verified
	}
	return members
}

func stClientKeyEvidenceHashTest(tb testing.TB, evidence []byte) string {
	tb.Helper()
	var envelope startifact.EvidenceEnvelope
	if err := json.Unmarshal(evidence, &envelope); err != nil {
		tb.Fatal(err)
	}
	return envelope.ContentHash
}

// The batch of a validator built before these members: the same request with no
// members header.
func (self *stClientKeyAbsenceTest) observeWithoutMembers(requests []protocol.ClientKeyObservationRequest) (status int, body []byte) {
	self.tb.Helper()
	encoded, err := json.Marshal(protocol.ClientKeyObservationBatchRequest{Requests: requests, MaximumResponseBytes: protocol.MaxClientKeyObservationBatchResponseBytes})
	if err != nil {
		self.tb.Fatal(err)
	}
	request, err := http.NewRequestWithContext(self.tb.Context(), http.MethodPost, self.endpoint.URL+"/sn/client-key/observations", bytes.NewReader(encoded))
	if err != nil {
		self.tb.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.validator.Testing_Sign())
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		self.tb.Fatal(err)
	}
	defer response.Body.Close()
	body, err = io.ReadAll(response.Body)
	if err != nil {
		self.tb.Fatal(err)
	}
	return response.StatusCode, bytes.TrimSuffix(body, []byte{'\n'})
}

func (self *stClientKeyAbsenceTest) requireKeyless(members map[server.Id]stClientKeyMemberTest, clientId server.Id, reason string) {
	self.tb.Helper()
	if member := members[clientId]; member.reason != reason {
		self.tb.Fatalf("the client's member is %q (key %x), not %q", member.reason, member.publicKey[:1], reason)
	}
}

func (self *stClientKeyAbsenceTest) requireKey(members map[server.Id]stClientKeyMemberTest, clientId server.Id, fill byte) {
	self.tb.Helper()
	if member := members[clientId]; member.reason != "" || member.publicKey != [32]byte(bytes.Repeat([]byte{fill}, 32)) {
		self.tb.Fatalf("the client's member is %q (key %x), not its key %x", member.reason, member.publicKey[:1], fill)
	}
}

// A bound device its owner removed mid-epoch is still named by the epoch's
// later passes. Its member is a signed absence, and the other bound
// devices are observed.
func TestStClientKeyAbsenceRemovedDeviceKeepsTheBatch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 3)
		decision := test.advance(1000)
		members := test.observe(decision, test.devices...)
		for index, clientId := range test.devices {
			test.requireKey(members, clientId, byte(0x21+index))
		}

		before := testutil.ToFloat64(stClientKeyMemberOutcomeCounter.WithLabelValues(protocol.ClientKeyAbsenceNoCurrentKey))
		test.remove(test.devices[1])
		// removed after the pass took its decision, and at every later pass
		for _, decision := range []protocol.ClientKeyEffectiveBoundary{decision, test.advance(1360)} {
			members = test.observe(decision, test.devices...)
			test.requireKey(members, test.devices[0], 0x21)
			test.requireKeyless(members, test.devices[1], protocol.ClientKeyAbsenceNoCurrentKey)
			test.requireKey(members, test.devices[2], 0x23)
		}
		if signed := testutil.ToFloat64(stClientKeyMemberOutcomeCounter.WithLabelValues(protocol.ClientKeyAbsenceNoCurrentKey)); signed != before+2 {
			tb.Fatalf("%v absences were counted", signed-before)
		}
	})
}

// A validator built before these members, against this api. Its batches of
// served devices are answered in the only member form it decodes, with the
// same histories a new validator is served. A batch naming a removed device
// still fails whole, as it did before, and never carries an unknown member.
func TestStClientKeyAbsenceEarlierValidatorKeepsItsContract(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 3)
		decision := test.advance(1000)
		members := test.observe(decision, test.devices...)
		requests := test.requests(decision, test.devices...)
		status, body := test.observeWithoutMembers(requests)
		if status != http.StatusOK {
			tb.Fatalf("an earlier validator's batch of served devices was refused: %d", status)
		}
		var response protocol.ClientKeyObservationBatchResponse
		if err := json.Unmarshal(body, &response); err != nil || len(response.Responses) != len(requests) {
			tb.Fatalf("the earlier batch body differs: %v", err)
		}
		for index, encoded := range response.Responses {
			// the earlier validator's own member decoder
			history, err := protocol.DecodeClientKeyHistoryResponse(encoded, protocol.MaxClientKeyHistoryResponseBytes)
			if err != nil {
				tb.Fatalf("an earlier validator cannot decode a served member: %v", err)
			}
			served, err := protocol.DecodeClientKeyHistoryResponse(members[server.Id(requests[index].ClientID)].body, protocol.MaxClientKeyHistoryResponseBytes)
			if err != nil || !slices.EqualFunc(history.History, served.History, bytes.Equal) {
				tb.Fatalf("the two contracts serve different histories: %v", err)
			}
		}

		test.remove(test.devices[1])
		status, body = test.observeWithoutMembers(test.requests(decision, test.devices...))
		if status == http.StatusOK || bytes.Contains(body, []byte(`"responses"`)) {
			tb.Fatalf("an earlier validator was answered a member form it cannot decode: %d %s", status, body)
		}
	})
}

// A key rotated between the decision and the read is superseded: neither the
// bound key nor the new one is stated for that decision, however often it
// rotates, also when it rotates back, and when it is then removed. The absence
// costs that decision alone: at the next one the device's current key is
// served, so a device bound again under it counts.
func TestStClientKeyAbsenceSupersededKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 2)
		steady, rotated := test.devices[0], test.devices[1]
		decision := test.advance(1000)
		// to a second key, to a third, and back to the bound one
		for index, fill := range []byte{0x72, 0x73, 0x22} {
			test.advance(1010 + uint64(10*index))
			test.setKey(rotated, fill)
			members := test.observe(decision, steady, rotated)
			test.requireKey(members, steady, 0x21)
			test.requireKeyless(members, rotated, protocol.ClientKeyAbsenceSuperseded)
		}
		next := test.advance(1360)
		test.requireKey(test.observe(next, steady, rotated), rotated, 0x22)

		// one rotation in the normal course: this decision only
		test.advance(1370)
		test.setKey(rotated, 0x74)
		test.requireKeyless(test.observe(next, steady, rotated), rotated, protocol.ClientKeyAbsenceSuperseded)
		test.requireKey(test.observe(test.advance(1720), steady, rotated), rotated, 0x74)

		// rotated, then withdrawn or removed: no current key
		last := test.advance(1730)
		test.advance(1740)
		test.setKey(rotated, 0x75)
		test.setKey(rotated, 0)
		test.requireKeyless(test.observe(last, steady, rotated), rotated, protocol.ClientKeyAbsenceNoCurrentKey)
		test.remove(rotated)
		members := test.observe(last, steady, rotated)
		test.requireKey(members, steady, 0x21)
		test.requireKeyless(members, rotated, protocol.ClientKeyAbsenceNoCurrentKey)
	})
}

// The other clients a binding can name: another client's child, a deleted
// client, a deleted network's client, an id no client has, and one with a key
// but no signed history in the domain. None fails the batch, and the ones that
// have a key are unserved, never absent. The child's result is the unsigned
// client's, so it does not name it a child.
func TestStClientKeyAbsenceOtherKeylessClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 2)
		steady, deleted := test.devices[0], test.devices[1]
		other := newStClientKeyObservationOtherNetwork(tb)
		gone := newStClientKeyObservationOtherNetwork(tb)
		unsigned, unknown := server.NewId(), server.NewId()
		model.Testing_CreateDevice(tb.Context(), test.networkId, server.NewId(), unsigned, "device", "test")
		model.SetClientPublicKey(tb.Context(), unsigned, bytes.Repeat([]byte{0x61}, 32))
		test.remove(deleted)
		server.Tx(tb.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(tb.Context(), `DELETE FROM network_client WHERE client_id = $1`, deleted))
		})
		if removed, _ := model.RemoveNetwork(tb.Context(), gone.networkId, &gone.userId); !removed {
			tb.Fatal("the network was not removed")
		}

		// a deleted network's clients keep their keys until its cleanup runs,
		// and until then both reads still answer with them
		test.requireKey(test.observe(test.advance(1000), steady, gone.parent), gone.parent, 21)
		settings := model.DefaultDeletedNetworkCleanupSettings()
		settings.RunBudget = 10 * time.Minute
		if cleanup := model.RemoveDeletedNetworkData(tb.Context(), &model.DeletedNetwork{NetworkId: gone.networkId, UserIds: []server.Id{gone.userId}}, server.NowUtc(), settings); cleanup.NetworkExists || cleanup.More {
			tb.Fatalf("the network's cleanup did not finish: %+v", cleanup)
		}

		decision := test.advance(1100)
		members := test.observe(decision, steady, deleted, other.parent, other.child, gone.parent, unsigned, unknown)
		test.requireKey(members, steady, 0x21)
		test.requireKey(members, other.parent, 21)
		test.requireKeyless(members, deleted, protocol.ClientKeyAbsenceNoCurrentKey)
		test.requireKeyless(members, gone.parent, protocol.ClientKeyAbsenceNoCurrentKey)
		test.requireKeyless(members, unknown, protocol.ClientKeyAbsenceNoCurrentKey)
		test.requireKeyless(members, other.child, protocol.ClientKeyUnservedNoServedHistory)
		test.requireKeyless(members, unsigned, protocol.ClientKeyUnservedNoServedHistory)
		for _, secret := range [][]byte{[]byte(other.networkId.String()), []byte("child"), []byte("source")} {
			if bytes.Contains(members[other.child].body, secret) {
				tb.Fatalf("the child's result discloses %q", secret)
			}
		}
	})
}

// A device added back under the same id is stated again: an absence is never
// remembered past its own decision.
func TestStClientKeyAbsenceEndsWhenTheClientReturns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 2)
		decision := test.advance(1000)
		test.remove(test.devices[1])
		test.requireKeyless(test.observe(decision, test.devices...), test.devices[1], protocol.ClientKeyAbsenceNoCurrentKey)
		server.Tx(tb.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(tb.Context(), `UPDATE network_client SET active = true, deactivate_time = NULL WHERE client_id = $1`, test.devices[1]))
		})
		test.requireKey(test.observe(test.advance(1360), test.devices...), test.devices[1], 0x22)
	})
}

// A failed read is never an absence. The chain authority cannot be read, so
// nothing is signed for the removed device, and the batch fails to be retried.
func TestStClientKeyAbsenceFailedReadSignsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, 1)
		decision := test.advance(1000)
		test.remove(test.devices[0])
		before := testutil.ToFloat64(stClientKeyMemberOutcomeCounter.WithLabelValues(protocol.ClientKeyAbsenceNoCurrentKey))
		test.base.fault = "chain"
		if bodies, err := test.reader.ReadBatch(tb.Context(), test.requests(decision, test.devices...), protocol.MaxClientKeyObservationBatchResponseBytes); err == nil {
			tb.Fatalf("an absence was signed without the decision's operator authority: %d members", len(bodies))
		}
		if signed := testutil.ToFloat64(stClientKeyMemberOutcomeCounter.WithLabelValues(protocol.ClientKeyAbsenceNoCurrentKey)); signed != before {
			tb.Fatal("a failed batch signed an absence")
		}
	})
}

// Registers count more keys for the client, each at a block of its own from
// block on, and returns the last block and key.
func (self *stClientKeyAbsenceTest) rotate(clientId server.Id, block uint64, count int) (uint64, byte) {
	fill := byte(0)
	for index := range count {
		block += 10
		fill = byte(0x51 + index%2)
		self.advance(block)
		self.setKey(clientId, fill)
	}
	return block, fill
}

func stClientKeyOutcomesTest(outcomes ...string) (counts []float64) {
	for _, outcome := range outcomes {
		counts = append(counts, testutil.ToFloat64(stClientKeyMemberOutcomeCounter.WithLabelValues(outcome)))
	}
	return counts
}

// One client with dozens of rotations costs more chain reads than one batch
// makes. It affects no other client. A long history that fits is served whole.
// One that does not fit even a batch of its own is that client's own signed
// result, and not an absence, since the client has a key.
func TestStClientKeyAbsenceOftenRotatedKeyCostsOnlyItsClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, protocol.ClientKeyObservationFallbackBatchClients+1)
		// the census is asked for in client order, so the first two share the
		// first small batch with fourteen others
		ordered := slices.Clone(test.devices)
		slices.SortFunc(ordered, func(a, b server.Id) int { return bytes.Compare(a[:], b[:]) })
		tooLarge, long := ordered[0], ordered[1]
		block, longFill := test.rotate(long, 200, 27)
		block, _ = test.rotate(tooLarge, block, stClientKeySmallBatchBoundaries)
		decision := test.advance(block + 100)

		outcomes := []string{stClientKeyCrowdedOutcome, protocol.ClientKeyUnservedHistoryTooLarge}
		before := stClientKeyOutcomesTest(outcomes...)
		members := test.observe(decision, test.devices...)
		for index, clientId := range test.devices {
			switch clientId {
			case tooLarge:
				test.requireKeyless(members, clientId, protocol.ClientKeyUnservedHistoryTooLarge)
			case long:
				test.requireKey(members, clientId, longFill)
			default:
				test.requireKey(members, clientId, byte(0x21+index))
			}
		}
		history, err := protocol.DecodeClientKeyHistoryResponse(members[long].body, protocol.MaxClientKeyHistoryResponseBytes)
		if err != nil || len(history.History) != 28 {
			tb.Fatalf("a long history was not served whole: %v", err)
		}
		// crowded once beside the others, and decided only in a batch of its own
		if after := stClientKeyOutcomesTest(outcomes...); after[0] != before[0]+1 || after[1] != before[1]+1 {
			tb.Fatalf("outcomes %v moved from %v to %v", outcomes, before, after)
		}
	})
}

// Honest clients with a few rotations each fill a batch between them. The ones
// that do not fit it are asked for alone, and every one is served its key.
func TestStClientKeyAbsenceCrowdedClientsAreStillServed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		test := newStClientKeyAbsenceTest(tb, protocol.ClientKeyObservationFallbackBatchClients)
		block := uint64(200)
		fills := map[server.Id]byte{}
		for _, clientId := range test.devices {
			block, fills[clientId] = test.rotate(clientId, block, 5)
		}
		decision := test.advance(block + 100)
		outcomes := []string{stClientKeyCrowdedOutcome, protocol.ClientKeyUnservedHistoryTooLarge, protocol.ClientKeyAbsenceNoCurrentKey, protocol.ClientKeyAbsenceSuperseded}
		before := stClientKeyOutcomesTest(outcomes...)
		members := test.observe(decision, test.devices...)
		for _, clientId := range test.devices {
			test.requireKey(members, clientId, fills[clientId])
		}
		after := stClientKeyOutcomesTest(outcomes...)
		if after[0] <= before[0] || !slices.Equal(after[1:], before[1:]) {
			tb.Fatalf("outcomes %v moved from %v to %v, want only crowded ones", outcomes, before, after)
		}
	})
}
