//go:build sidecar_pending

package model

// §8.6's one switch at api, driven from the log: a Suspend, a cascade's park and
// a revocation that landed end what their subject still holds at the servers,
// its open contracts and, for a Suspend, its 15-minute tokens (§7.8), once an
// entry, whatever else happened to the process or to the subject since.

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// The effects' log with a network's other two clients, and contracts of the
// bound device's client.
type testSuspendEffects struct {
	*testEffectsLog
	rev                     *testRevStore
	counterparty, bystander server.Id
}

func newTestSuspendEffects(t testing.TB) *testSuspendEffects {
	t.Helper()
	rev := installTestRevStore(t)
	self := &testSuspendEffects{testEffectsLog: newTestEffectsLog(t), rev: rev, counterparty: server.NewId(), bystander: server.NewId()}
	for _, clientId := range []server.Id{self.counterparty, self.bystander} {
		Testing_CreateDevice(self.ctx, self.networkId, server.NewId(), clientId, "", "")
	}
	return self
}

// An open contract between two clients of the network, which forwards.
func (self *testSuspendEffects) contract(t testing.TB, sourceId server.Id, destinationId server.Id) {
	t.Helper()
	if _, err := CreateContractNoEscrow(self.ctx, self.networkId, sourceId, self.networkId, destinationId, 1024); err != nil {
		t.Fatalf("a contract: %v", err)
	}
	if !HasOpenContractHole(self.ctx, sourceId, destinationId) {
		t.Fatal("a new contract forwards nothing")
	}
}

// Lands a statement of the owner's.
func (self *testSuspendEffects) land(t testing.TB, signed []byte) *bridge.AuthPin {
	t.Helper()
	pin, err := self.post(signed)
	if err != nil {
		t.Fatalf("the statement: %v", err)
	}
	return pin
}

func (self *testSuspendEffects) unsuspend(t testing.TB, subjectId server.Id, suspendId sidecar.Id) {
	t.Helper()
	self.land(t, self.world.SignAsOwner(bridge.SignedType_SIGNED_UNSUSPEND, &bridge.Unsuspend{
		Header: self.world.Header(), Subject: subjectId.Bytes(), SuspendId: suspendId.Bytes(),
	}))
}

func (self *testSuspendEffects) suspend(t testing.TB, subjectId server.Id) (suspendId sidecar.Id) {
	t.Helper()
	suspendId = sidecar.NewId()
	self.land(t, self.world.SignAsOwner(bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{
		Header: self.world.Header(), Subject: subjectId.Bytes(), SuspendId: suspendId.Bytes(),
	}))
	return
}

// One run of a fresh process, and how many entries' effects it applied.
func (self *testSuspendEffects) run(t testing.TB) int {
	t.Helper()
	result, err := ApplyConfigLogEffects(self.ctx, self.freshSequencer(), self.networkId, DefaultConfigLogEffectsSettings())
	if err != nil {
		t.Fatal(err)
	}
	return result.AppliedCount
}

// The second closes the effects scheduled, with when each runs.
func (self *testSuspendEffects) secondCloses(t testing.TB) (closes []*CloseConfigLogSubjectContractsArgs, runAts []time.Time) {
	t.Helper()
	for _, pending := range task.GetTasks(self.ctx, task.ListPendingTasks(self.ctx)...) {
		if !strings.HasSuffix(pending.FunctionName, "CloseConfigLogSubjectContractsTask") {
			continue
		}
		args := &CloseConfigLogSubjectContractsArgs{}
		if err := json.Unmarshal([]byte(pending.ArgsJson), args); err != nil {
			t.Fatal(err)
		}
		closes, runAts = append(closes, args), append(runAts, pending.RunAt)
	}
	return
}

// A Suspend that landed voids the subject's tokens issued before it and closes
// its open contracts, a sidecar's and a plain client's alike, and leaves the
// client active, a bystander's contract standing and one admin event that names
// the subject. A contract a gate allowed on the state before the entry falls to
// the second close, and a later run closes nothing again.
func TestASuspendEndsItsSubjectsContractsAndTokens(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, plainClient := range []bool{false, true} {
			self := newTestSuspendEffects(t)
			subjectId, clientId := self.removal.sidecarId, self.removal.clientId
			kind, otherKind, target := sidecar.RevocationKindSidecar, sidecar.RevocationKindClient, AdminEventTargetSidecar
			if plainClient {
				clientId = server.NewId()
				Testing_CreateDevice(self.ctx, self.networkId, server.NewId(), clientId, "", "")
				subjectId = clientId
				kind, otherKind, target = sidecar.RevocationKindClient, sidecar.RevocationKindSidecar, AdminEventTargetClient
			}
			self.contract(t, clientId, self.counterparty)
			self.contract(t, self.counterparty, clientId)
			self.contract(t, self.counterparty, self.bystander)

			startTime := server.NowUtc()
			suspendId := self.suspend(t, subjectId)
			suspendedAt := self.world.Clock().Now()
			connect.AssertEqual(t, self.run(t), 1)

			if HasOpenContractHole(self.ctx, clientId, self.counterparty) || HasOpenContractHole(self.ctx, self.counterparty, clientId) {
				t.Fatalf("a suspended %s's open contract still forwards", kind)
			}
			if !HasOpenContractHole(self.ctx, self.counterparty, self.bystander) {
				t.Fatal("a bystander's contract stopped")
			}
			record := self.rev.held(t, &SidecarRevocation{NetworkId: self.networkId, Kind: kind, SubjectId: subjectId})
			if record == nil || record.Reason != sidecar.RevocationReasonSuspended || record.NotBefore.Before(suspendedAt) {
				t.Fatalf("the suspended %s's rev/ object: %+v", kind, record)
			}
			if self.rev.held(t, &SidecarRevocation{NetworkId: self.networkId, Kind: otherKind, SubjectId: subjectId}) != nil {
				t.Fatalf("a suspended %s owes a %s's rev/ object", kind, otherKind)
			}
			// a Suspend is no removal: an Unsuspend gives everything back
			connect.AssertEqual(t, testEffectsClientActive(t, self.ctx, clientId), true)
			connect.AssertEqual(t, testEffectsIdentityStatus(t, self.ctx, self.removal.sidecarId), SidecarIdentityStatusActive)
			events := testEffectsEvents(t, self.ctx, self.networkId)
			if len(events) != 1 || events[0].Action != AdminEventActionConfigPrefix+"suspend" || events[0].TargetKind != target || *events[0].TargetId != subjectId ||
				events[0].ActorKind != AdminEventActorSidecar || *events[0].ActorId != server.Id(self.world.OwnerSidecarId()) {
				t.Fatalf("the admin events: %+v", events)
			}

			// a gate that read the heads before the entry allowed this one
			closes, runAts := self.secondCloses(t)
			var second *CloseConfigLogSubjectContractsArgs
			for i, args := range closes {
				if args.NetworkId == self.networkId {
					if second != nil || runAts[i].Before(startTime.Add(sidecar.DefaultAclContractGateSettings().HeadsInterval)) {
						t.Fatalf("the second close, one of %d, runs at %v, the Suspend at %v", len(closes), runAts[i], startTime)
					}
					second = args
				}
			}
			if second == nil || len(second.SubjectIds) != 1 || second.SubjectIds[0] != subjectId {
				t.Fatalf("the second close: %+v", second)
			}
			self.contract(t, clientId, self.counterparty)
			if err := CloseConfigLogSubjectContracts(self.ctx, self.freshSequencer(), second.NetworkId, second.SubjectIds); err != nil {
				t.Fatal(err)
			}
			if HasOpenContractHole(self.ctx, clientId, self.counterparty) {
				t.Fatal("the contract a late gate allowed still forwards")
			}
			if !HasOpenContractHole(self.ctx, self.counterparty, self.bystander) {
				t.Fatal("the second close stopped a bystander's contract")
			}

			// lifted before it ran, the second close leaves what the subject
			// opened since
			self.unsuspend(t, subjectId, suspendId)
			self.contract(t, clientId, self.counterparty)
			if err := CloseConfigLogSubjectContracts(self.ctx, self.freshSequencer(), second.NetworkId, second.SubjectIds); err != nil {
				t.Fatal(err)
			}
			if !HasOpenContractHole(self.ctx, clientId, self.counterparty) {
				t.Fatal("the second close ended a contract made after the Suspend was lifted")
			}

			connect.AssertEqual(t, self.run(t), 0)
			closes, _ = self.secondCloses(t)
			count := 0
			for _, args := range closes {
				if args.NetworkId == self.networkId {
					count += 1
				}
			}
			connect.AssertEqual(t, count, 1)
		}
	})
}

// A Suspend lifted before the effects ran, as after an outage of the worker,
// closes no contract its subject made since, and still voids the tokens issued
// before it.
func TestALiftedSuspendClosesNoContract(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSuspendEffects(t)
		suspendId := self.suspend(t, self.removal.sidecarId)
		self.unsuspend(t, self.removal.sidecarId, suspendId)
		self.contract(t, self.removal.clientId, self.counterparty)

		connect.AssertEqual(t, self.run(t), 1)
		if !HasOpenContractHole(self.ctx, self.removal.clientId, self.counterparty) {
			t.Fatal("a lifted Suspend closed the contract its subject made after it")
		}
		if closes, _ := self.secondCloses(t); len(closes) != 0 {
			t.Fatalf("a lifted Suspend owes %d closes", len(closes))
		}
		record := self.rev.held(t, &SidecarRevocation{NetworkId: self.networkId, Kind: sidecar.RevocationKindSidecar, SubjectId: self.removal.sidecarId})
		if record == nil || record.Reason != sidecar.RevocationReasonSuspended {
			t.Fatalf("the lifted Suspend's rev/ object: %+v", record)
		}
	})
}

// A site loss takes rev/ with it, and the restored rows hold the Suspend's event:
// the restore owes the subject's object again, a sidecar's and a plain client's
// alike, and none for a Suspend older than any token.
func TestARestoreVoidsASuspendedSubjectsTokensAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, plainClient := range []bool{false, true} {
			self := newTestSuspendEffects(t)
			subjectId, kind := self.removal.sidecarId, sidecar.RevocationKindSidecar
			if plainClient {
				subjectId, kind = server.NewId(), sidecar.RevocationKindClient
				Testing_CreateDevice(self.ctx, self.networkId, server.NewId(), subjectId, "", "")
			}
			self.suspend(t, subjectId)
			appliedAt := server.NowUtc()
			connect.AssertEqual(t, self.run(t), 1)

			subject := &SidecarRevocation{NetworkId: self.networkId, Kind: kind, SubjectId: subjectId}
			settings := DefaultSidecarRevSettings()
			restored := installTestRevStore(t)
			if _, err := RecreateRecentRevocations(self.ctx, server.NowUtc(), settings); err != nil {
				t.Fatal(err)
			}
			record := restored.held(t, subject)
			if record == nil || record.Reason != sidecar.RevocationReasonSuspended || record.NotBefore.Before(appliedAt) {
				t.Fatalf("the suspended %s's rev/ object after a site loss: %+v", kind, record)
			}

			later := installTestRevStore(t)
			if _, err := RecreateRecentRevocations(self.ctx, server.NowUtc().Add(settings.DeleteAfter+time.Minute), settings); err != nil {
				t.Fatal(err)
			}
			if record := later.held(t, subject); record != nil {
				t.Fatalf("a %s suspended before any live token owes an object: %+v", kind, record)
			}
		}
	})
}

// A tick activates every proposal whose window ran, so one entry may suspend two
// subjects: each has its event, and a restore owes each its rev/ object again.
func TestARestoreVoidsEverySubjectOneEntrySuspended(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSuspendEffects(t)
		effect := &configLogEntryEffect{
			n:      7,
			chain:  sha256.Sum256([]byte("synthetic tick")),
			timeMs: self.world.Clock().Now().UnixMilli(),
			action: AdminEventActionConfigPrefix + "tick",
			suspendedSubjects: []configLogSuspendedSubject{
				{kind: sidecar.RevocationKindSidecar, subjectId: self.removal.sidecarId},
				{kind: sidecar.RevocationKindClient, subjectId: self.counterparty},
			},
		}
		for i := range 2 {
			server.Tx(self.ctx, func(tx server.PgTx) {
				applied, _, err := applyConfigLogEntryEffectInTx(self.ctx, tx, self.networkId, effect)
				server.Raise(err)
				connect.AssertEqual(t, applied, i == 0)
			})
		}
		connect.AssertEqual(t, len(testEffectsEvents(t, self.ctx, self.networkId)), len(effect.suspendedSubjects))

		restored := installTestRevStore(t)
		if _, err := RecreateRecentRevocations(self.ctx, server.NowUtc(), DefaultSidecarRevSettings()); err != nil {
			t.Fatal(err)
		}
		for _, subject := range effect.suspendedSubjects {
			record := restored.held(t, &SidecarRevocation{NetworkId: self.networkId, Kind: subject.kind, SubjectId: subject.subjectId})
			if record == nil || record.Reason != sidecar.RevocationReasonSuspended {
				t.Fatalf("the %s one tick suspended has no rev/ object after a site loss: %+v", subject.kind, record)
			}
		}
	})
}

// A compromise revocation closes the open contracts of the device it names and
// of the device that one admitted, which it parks: parked is no removal, so its
// client stays active and its tokens stand, its rights gone with the log.
func TestACascadeEndsTheContractsOfWhatItParks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSuspendEffects(t)
		// the second device, with a client of its own, admits a third
		thief, thiefKey := server.NewId(), bridge.TestSigningKey("synthetic second device")
		thiefClientId := server.NewId()
		Testing_CreateDevice(self.ctx, self.networkId, server.NewId(), thiefClientId, "", "")
		record := testSidecarBindingRecord(t, self.networkId, thief, testSidecarKey(t), 1)
		record.ClientId = thiefClientId
		if outcome, _ := BindSidecarIdentity(self.ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
			t.Fatalf("bind: %s", outcome)
		}
		admit := func(sidecarId server.Id, identityPublicKey []byte) *protocol.SidecarAdmit {
			return &protocol.SidecarAdmit{
				Header:            self.world.Header(),
				NetworkId:         self.networkId.Bytes(),
				SidecarId:         sidecarId.Bytes(),
				IdentityPublicKey: identityPublicKey,
				IdentityAlg:       "mldsa65-ed25519",
				MemberId:          self.world.OwnerMemberId().Bytes(),
			}
		}
		thiefAdmitted := self.land(t, self.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit(thief, thiefKey.PublicKey())))
		accomplice := server.NewId()
		accompliceClientId := server.NewId()
		Testing_CreateDevice(self.ctx, self.networkId, server.NewId(), accompliceClientId, "", "")
		record = testSidecarBindingRecord(t, self.networkId, accomplice, testSidecarKey(t), 1)
		record.ClientId = accompliceClientId
		if outcome, _ := BindSidecarIdentity(self.ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
			t.Fatalf("bind: %s", outcome)
		}
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(admit(accomplice, testAdmissionIdentityKey(t)))
		if err != nil {
			t.Fatal(err)
		}
		purpose, ok := sidecar.ConfigStatementPurpose(bridge.SignedType_SIGNED_SIDECAR_ADMIT)
		connect.AssertEqual(t, ok, true)
		signed := &bridge.Signed{
			Body:      body,
			SignerId:  thief.Bytes(),
			Signature: thiefKey.Sign(purpose, bridge.SignedType_SIGNED_SIDECAR_ADMIT, body),
			Type:      uint32(bridge.SignedType_SIGNED_SIDECAR_ADMIT),
		}
		if sidecar.SignedCarriesSignerKey(bridge.SignedType_SIGNED_SIDECAR_ADMIT) {
			signed.PublicKey = thiefKey.PublicKey()
		}
		signedBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
		if err != nil {
			t.Fatal(err)
		}
		self.land(t, signedBytes)
		// what landed so far carries no effect here
		connect.AssertEqual(t, self.run(t), 0)

		self.contract(t, thiefClientId, self.counterparty)
		self.contract(t, self.counterparty, accompliceClientId)
		self.contract(t, self.removal.clientId, self.counterparty)
		self.land(t, self.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header:    self.world.Header(),
			SidecarId: thief.Bytes(),
			Reason:    bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE,
			SinceN:    thiefAdmitted.GetVersion(),
		}))
		if state := self.sequencerState(t); !state.Parked(sidecar.Id(accomplice)) || state.Parked(sidecar.Id(self.removal.sidecarId)) {
			t.Fatal("the compromise did not park the device the thief's admitted, and it alone")
		}
		connect.AssertEqual(t, self.run(t), 1)

		if HasOpenContractHole(self.ctx, thiefClientId, self.counterparty) {
			t.Error("the revoked device's open contract still forwards")
		}
		if HasOpenContractHole(self.ctx, self.counterparty, accompliceClientId) {
			t.Error("the parked device's open contract still forwards")
		}
		if !HasOpenContractHole(self.ctx, self.removal.clientId, self.counterparty) {
			t.Error("the cascade closed a contract of a device outside it")
		}
		connect.AssertEqual(t, testEffectsClientActive(t, self.ctx, thiefClientId), false)
		connect.AssertEqual(t, testEffectsClientActive(t, self.ctx, accompliceClientId), true)
		closes, _ := self.secondCloses(t)
		if len(closes) != 1 || len(closes[0].SubjectIds) != 2 {
			t.Fatalf("the second closes: %+v", closes)
		}
	})
}
