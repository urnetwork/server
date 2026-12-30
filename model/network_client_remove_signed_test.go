//go:build sidecar_pending

package model

// POST /network/remove-client {signed} (network_client_remove_signed.go; §7.10's Community paragraph, D-TEAM-38,
// QD-1568) and an ephemeral reap on a Community network, on Postgres with the MG groups sidecar_pending links: a
// revocation its device signs removes the subject's clients at once, turns its identity revoked, owes its rev/ objects
// and keeps one admin event, a retry of the same bytes applying nothing twice; each refusal answers its code and
// changes nothing; a team's member removes only its own member's devices unless an Owner, Admin or IT admin, a
// MemberRevoke ends each of the member's devices, and a proposal's revocation is taken as its own; a reap revokes the
// identity only where the network's log is local. Each network here is free, Community's tier, with the rule on unless
// a test says otherwise.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A device of a network: a sidecar's client, minted with a sidecar's marks, bound to a sidecar of its own whose identity
// key signs its statements, and its token's session. It is top-level where a sign-in mints it, as a browser's is, and a
// device's child where the device's client does, as an app's is.
type testRemoveSignedDevice struct {
	clientId    server.Id
	sidecarId   server.Id
	identityKey *bridge.SigningSeamKey
	byJwt       *session.ByJwt
	session     *session.ClientSession
}

// A network in sidecar.yml's preview_networks, its log local by Community's rule.
func newTestRemoveSignedNetwork(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId)))
}

// A device minted under mintSession, ephemeral or not, and bound to a new sidecar.
func newTestRemoveSignedDevice(t testing.TB, ctx context.Context, mintSession *session.ClientSession, ephemeral bool) *testRemoveSignedDevice {
	t.Helper()
	return bindTestRemoveSignedDevice(t, ctx, mintSession, ephemeral, server.NewId(), nil, 1, nil)
}

// Mints a client and binds it as the given generation of the sidecar. boundAs, nil for the client's own member, is the
// member its row names while it binds: that puts another member's client on a sidecar as a server of before the rule of one
// member could (§5.8, "Whose identity goes on"), and such bindings stand.
func bindTestRemoveSignedDevice(t testing.TB, ctx context.Context, mintSession *session.ClientSession, ephemeral bool, sidecarId server.Id, identityKey *bridge.SigningSeamKey, generation int64, boundAs *server.Id) *testRemoveSignedDevice {
	t.Helper()
	return bindTestRemoveSignedMint(t, ctx, mintSession, &AuthNetworkClientArgs{SourceClientId: mintSession.ByJwt.ClientId, Ephemeral: ephemeral}, sidecarId, identityKey, generation, boundAs)
}

// An app's device whose sidecar's client, a child of the device's own (D-CORE-4), declares no egress.
func newTestRemoveSignedNoEgressApp(t testing.TB, ctx context.Context, mintSession *session.ClientSession) *testRemoveSignedDevice {
	t.Helper()
	parent, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "phone", DeviceSpec: "test"}, mintSession)
	if err != nil || parent.Error != nil || parent.ClientId == nil {
		t.Fatalf("mint a phone: %v %+v", err, parent)
	}
	return bindTestRemoveSignedMint(t, ctx, mintSession, &AuthNetworkClientArgs{SourceClientId: parent.ClientId, DeclaresNoEgress: true}, server.NewId(), nil, 1, nil)
}

// Mints mint as a sidecar's client and binds it as the given generation of the sidecar, boundAs as
// bindTestRemoveSignedDevice reads it.
func bindTestRemoveSignedMint(t testing.TB, ctx context.Context, mintSession *session.ClientSession, mint *AuthNetworkClientArgs, sidecarId server.Id, identityKey *bridge.SigningSeamKey, generation int64, boundAs *server.Id) *testRemoveSignedDevice {
	t.Helper()
	mint.Description, mint.DeviceSpec, mint.AdminRefused, mint.StrictExp = "device", "test", true, true
	result, err := AuthNetworkClient(mint, mintSession)
	if err != nil || result.Error != nil || result.ByClientJwt == nil || result.ClientId == nil {
		t.Fatalf("mint: %v %+v", err, result)
	}
	byJwt, err := session.ParseByJwt(ctx, *result.ByClientJwt)
	if err != nil {
		t.Fatal(err)
	}
	if identityKey == nil {
		identityKey = bridge.TestSigningKey("remove-signed " + sidecarId.String())
	}
	record := testSidecarBindingRecord(t, mintSession.ByJwt.NetworkId, sidecarId, identityKey.PublicKey(), generation)
	record.ClientId = *result.ClientId
	setRowMember := func(memberId *server.Id) {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET member_id = $2 WHERE client_id = $1`, record.ClientId, memberId))
		})
	}
	if boundAs != nil {
		setRowMember(boundAs)
	}
	if outcome, _ := BindSidecarIdentity(ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
		t.Fatalf("bind: %s", outcome)
	}
	if boundAs != nil {
		setRowMember(mintSession.ByJwt.MemberId)
	}
	deviceSession := session.Testing_CreateClientSession(ctx, byJwt)
	t.Cleanup(deviceSession.Cancel)
	return &testRemoveSignedDevice{
		clientId:    *result.ClientId,
		sidecarId:   sidecarId,
		identityKey: identityKey,
		byJwt:       byJwt,
		session:     deviceSession,
	}
}

// A statement header naming networkId, as a device signs one.
func testRemoveSignedHeader(t testing.TB, networkId server.Id) *bridge.StatementHeader {
	t.Helper()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return &bridge.StatementHeader{
		NetworkId:  networkId.Bytes(),
		Nonce:      nonce,
		NotAfterMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	}
}

// The Signed bytes of body as signedType, signed by key under signerId (§6.9's identity signer: no key_id).
func testRemoveSignedSign(t testing.TB, signerId server.Id, key *bridge.SigningSeamKey, signedType bridge.SignedType, body proto.Message) []byte {
	t.Helper()
	bodyBytes, err := proto.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return testRemoveSignedSignBody(t, signerId, key, signedType, bodyBytes)
}

func testRemoveSignedSignBody(t testing.TB, signerId server.Id, key *bridge.SigningSeamKey, signedType bridge.SignedType, bodyBytes []byte) []byte {
	t.Helper()
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		t.Fatalf("no purpose for %s", signedType)
	}
	signed := &bridge.Signed{
		Type:      uint32(signedType),
		Body:      bodyBytes,
		SignerId:  signerId.Bytes(),
		Signature: key.Sign(purpose, signedType, bodyBytes),
	}
	if sidecar.SignedCarriesSignerKey(signedType) {
		signed.PublicKey = key.PublicKey()
	}
	signedBytes, err := proto.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	return signedBytes
}

// The device's own SidecarRevoke of subjectId in networkId, for reason.
func (self *testRemoveSignedDevice) sidecarRevoke(t testing.TB, networkId server.Id, subjectId server.Id, reason bridge.SidecarRevokeReason) []byte {
	t.Helper()
	return testRemoveSignedSign(t, self.sidecarId, self.identityKey, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		Header:    testRemoveSignedHeader(t, networkId),
		SidecarId: subjectId.Bytes(),
		Reason:    reason,
	})
}

// The device's own MemberRevoke of memberId in networkId.
func (self *testRemoveSignedDevice) memberRevoke(t testing.TB, networkId server.Id, memberId server.Id) []byte {
	t.Helper()
	return testRemoveSignedSign(t, self.sidecarId, self.identityKey, bridge.SignedType_SIGNED_MEMBER_REVOKE, &bridge.MemberRevoke{
		Header:   testRemoveSignedHeader(t, networkId),
		MemberId: memberId.Bytes(),
	})
}

// The device's own AuthorityProposal in networkId carrying statement as statementType.
func (self *testRemoveSignedDevice) proposal(t testing.TB, networkId server.Id, statementType bridge.SignedType, statement proto.Message) []byte {
	t.Helper()
	statementBytes, err := proto.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	return testRemoveSignedSign(t, self.sidecarId, self.identityKey, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, &protocol.AuthorityProposal{
		Header:        testRemoveSignedHeader(t, networkId),
		StatementType: uint32(statementType),
		Statement:     statementBytes,
	})
}

// Posts signed as the device, requiring the removal to be taken.
func (self *testRemoveSignedDevice) remove(t testing.TB, signed []byte) {
	t.Helper()
	result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signed}, self.session)
	if err != nil || result == nil || result.Error != nil {
		t.Fatalf("remove: %v %+v", err, result)
	}
}

// Posts args as clientSession, requiring a refusal with code.
func requireRemoveSignedRefused(t testing.TB, name string, args *RemoveNetworkClientArgs, clientSession *session.ClientSession, code string) {
	t.Helper()
	result, err := RemoveNetworkClient(args, clientSession)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if result == nil || result.Error == nil || result.Error.Code != code || result.Error.Message == "" {
		t.Fatalf("%s: %+v, want %s", name, result, code)
	}
}

// The network's signed removals' events.
func testRemoveSignedEvents(t testing.TB, ctx context.Context, networkId server.Id) []*NetworkAdminEvent {
	t.Helper()
	events := []*NetworkAdminEvent{}
	for _, event := range GetNetworkAdminEvents(ctx, networkId, 0, 1000) {
		if event.Action == AdminEventActionClientRemoveSigned {
			events = append(events, event)
		}
	}
	return events
}

// Whether the device's client is active and its identity active.
func (self *testRemoveSignedDevice) standing(t testing.TB, ctx context.Context) (clientActive bool, identityActive bool) {
	t.Helper()
	return testEffectsClientActive(t, ctx, self.clientId), testEffectsIdentityStatus(t, ctx, self.sidecarId) == SidecarIdentityStatusActive
}

// A Community owner's device revokes another of the owner's: at once its client is inactive, its identity revoked, its
// token refused by the state check, its rev/ owed, and one admin event names the signer and the subject; the same
// bytes again apply nothing twice, and the signer's own device stands.
func TestRemoveClientSignedRemovesTheSubjectAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed"})
		t.Cleanup(owner.Cancel)
		signer := newTestRemoveSignedDevice(t, ctx, owner, false)
		subject := newTestRemoveSignedDevice(t, ctx, owner, false)
		connect.AssertEqual(t, session.ValidateByJwtState(ctx, subject.byJwt, true), nil)

		signed := signer.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)
		signer.remove(t, signed)

		clientActive, identityActive := subject.standing(t, ctx)
		connect.AssertEqual(t, clientActive, false)
		connect.AssertEqual(t, identityActive, false)
		if session.ValidateByJwtState(ctx, subject.byJwt, true) == nil {
			t.Fatal("the removed client's token passes the state check")
		}
		if len(pendingRevWrites(t, ctx, subject.sidecarId)) == 0 {
			t.Fatal("no rev/ object owed for the revoked sidecar")
		}
		clientActive, identityActive = signer.standing(t, ctx)
		connect.AssertEqual(t, clientActive, true)
		connect.AssertEqual(t, identityActive, true)

		events := testRemoveSignedEvents(t, ctx, networkId)
		connect.AssertEqual(t, len(events), 1)
		event := events[0]
		connect.AssertEqual(t, event.ActorKind, AdminEventActorSidecar)
		connect.AssertEqual(t, *event.ActorId, signer.sidecarId)
		connect.AssertEqual(t, event.TargetKind, AdminEventTargetSidecar)
		connect.AssertEqual(t, *event.TargetId, subject.sidecarId)
		connect.AssertEqual(t, event.Result, AdminEventResultOk)
		if event.RequestId == nil {
			t.Fatal("the event has no request id")
		}

		// the device's retry after a lost answer
		signer.remove(t, signed)
		connect.AssertEqual(t, len(testRemoveSignedEvents(t, ctx, networkId)), 1)
	})
}

// Two devices end the lost one that had the network's storage, each for another copy, at the same moment: one of them is
// first, the other one removes nothing and hears which, and so does whoever comes later. The same answer once more is the
// same. Once the first one is removed itself, another goes on in its place.
func TestOneDeviceGoesOnWithALostOnesStorage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "storage-to", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "storage-to"})
		t.Cleanup(owner.Cancel)
		holder := newTestRemoveSignedDevice(t, ctx, owner, false)
		signers := []*testRemoveSignedDevice{newTestRemoveSignedDevice(t, ctx, owner, false), newTestRemoveSignedDevice(t, ctx, owner, false)}
		copies := []*testRemoveSignedDevice{newTestRemoveSignedDevice(t, ctx, owner, false), newTestRemoveSignedDevice(t, ctx, owner, false)}
		lost := bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST

		signed := [][]byte{}
		for i, signer := range signers {
			signed = append(signed, signer.sidecarRevoke(t, networkId, holder.sidecarId, lost))
			for name, args := range map[string]*RemoveNetworkClientArgs{
				"the lost device itself":     {Signed: signed[i], StorageTo: &holder.sidecarId},
				"no device of the network's": {Signed: signed[i], StorageTo: &networkId},
				"a member's removal":         {Signed: signer.memberRevoke(t, networkId, userId), StorageTo: &copies[i].sidecarId},
			} {
				result, err := RemoveNetworkClient(args, signer.session)
				if err != nil || result.Error == nil {
					t.Fatalf("%s: %v %+v", name, err, result)
				}
			}
		}
		if clientActive, identityActive := holder.standing(t, ctx); !clientActive || !identityActive {
			t.Fatal("a refused word on the storage removed the device that has it")
		}

		results, ended := make([]*RemoveNetworkClientResult, len(signers)), make(chan error, len(signers))
		for i, signer := range signers {
			go func() {
				var err error
				results[i], err = RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signed[i], StorageTo: &copies[i].sidecarId}, signer.session)
				ended <- err
			}()
		}
		for range signers {
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
		}
		first, second := 0, 1
		if results[first].Error != nil {
			first, second = second, first
		}
		requireTaken := func(name string, result *RemoveNetworkClientResult, by server.Id) {
			t.Helper()
			if result.Error == nil || result.Error.Code != RemoveClientSignedCodeStorageTaken || result.Error.SuccessorId == nil || *result.Error.SuccessorId != by {
				t.Fatalf("%s: %+v, want %s first", name, result.Error, by)
			}
		}
		if results[first].Error != nil {
			t.Fatalf("nobody goes on with the storage: %+v and %+v", results[first].Error, results[second].Error)
		}
		requireTaken("the second one", results[second], copies[first].sidecarId)
		connect.AssertEqual(t, len(testRemoveSignedEvents(t, ctx, networkId)), 1)
		if clientActive, identityActive := holder.standing(t, ctx); clientActive || identityActive {
			t.Fatal("the lost device stands")
		}

		post := func(signer *testRemoveSignedDevice, signed []byte, storageTo server.Id) *RemoveNetworkClientResult {
			t.Helper()
			result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signed, StorageTo: &storageTo}, signer.session)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		// the same bytes after a lost answer, and another person's word for the same copy
		connect.AssertEqual(t, post(signers[first], signed[first], copies[first].sidecarId).Error == nil, true)
		connect.AssertEqual(t, post(signers[second], signers[second].sidecarRevoke(t, networkId, holder.sidecarId, lost), copies[first].sidecarId).Error == nil, true)
		requireTaken("the same bytes for another copy", post(signers[first], signed[first], copies[second].sidecarId), copies[first].sidecarId)
		requireTaken("a later one", post(signers[second], signers[second].sidecarRevoke(t, networkId, holder.sidecarId, lost), copies[second].sidecarId), copies[first].sidecarId)

		// the one that went on is lost too: whoever still looks at the first holder goes on in its place, once
		signers[second].remove(t, signers[second].sidecarRevoke(t, networkId, copies[first].sidecarId, lost))
		connect.AssertEqual(t, post(signers[second], signers[second].sidecarRevoke(t, networkId, holder.sidecarId, lost), copies[second].sidecarId).Error == nil, true)
		requireTaken("one that looks at the first holder", post(signers[first], signers[first].sidecarRevoke(t, networkId, holder.sidecarId, lost), signers[first].sidecarId), copies[second].sidecarId)
		requireTaken("one that looks at the second", post(signers[first], signers[first].sidecarRevoke(t, networkId, copies[first].sidecarId, lost), signers[first].sidecarId), copies[second].sidecarId)
	})
}

// A device that came by an auth key restores an old export, whose holder is gone, while a later device has the storage: it
// removes nothing, and hears which one that is for as long as that one is signed in. Nobody else hears it.
func TestAnAuthKeysDeviceHearsWhoHasTheStorage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _ := newTestSignInTeam(t, ctx, false)
		payTestTeam(t, ctx, networkId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		_, ownerSession := newTestTeamPerson(t, ctx, networkId, NetworkMemberRoleOwner)
		_, adminSession := newTestTeamPerson(t, ctx, networkId, NetworkMemberRoleAdmin)
		byAuthKey := func(signIn *session.ClientSession) *testRemoveSignedDevice {
			device := newTestRemoveSignedDevice(t, ctx, signIn, false)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET auth_key_id = $2 WHERE client_id = $1`, device.clientId, server.NewId()))
			})
			return device
		}
		nas, later := newTestRemoveSignedDevice(t, ctx, ownerSession, false), newTestRemoveSignedDevice(t, ctx, ownerSession, false)
		laptop, admins := byAuthKey(ownerSession), byAuthKey(adminSession)
		lapseTestTeam(ctx, networkId)
		letTestDevicesIn(ctx, networkId, nas, later, laptop, admins)

		otherId, otherUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, otherId, "another-network", otherUserId)
		newTestRemoveSignedNetwork(t, ctx, otherId)
		otherSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: otherId, UserId: otherUserId, NetworkName: "another-network"})
		t.Cleanup(otherSession.Cancel)
		others := byAuthKey(otherSession)

		requireUntold := func(name string, device *testRemoveSignedDevice, networkId server.Id, lostId server.Id, successorId server.Id) {
			t.Helper()
			if refusal := device.takeStorage(t, networkId, lostId, successorId); refusal == nil || refusal.Code != RemoveClientSignedCodeCallerAuthKey || refusal.SuccessorId != nil {
				t.Fatalf("%s: %+v", name, refusal)
			}
		}
		requireUntold("nothing was said of a holder", laptop, networkId, nas.sidecarId, laptop.sidecarId)
		if refusal := later.takeStorage(t, networkId, nas.sidecarId, later.sidecarId); refusal != nil {
			t.Fatalf("the later device goes on: %+v", refusal)
		}
		eventCount := len(testRemoveSignedEvents(t, ctx, networkId))
		for _, name := range []string{"the restore", "the same once more"} {
			refusal := laptop.takeStorage(t, networkId, nas.sidecarId, laptop.sidecarId)
			if refusal == nil || refusal.Code != RemoveClientSignedCodeStorageTaken || refusal.SuccessorId == nil || *refusal.SuccessorId != later.sidecarId {
				t.Fatalf("%s: %+v, want %s", name, refusal, later.sidecarId)
			}
		}
		requireUntold("an Admin's device", admins, networkId, nas.sidecarId, admins.sidecarId)
		requireUntold("another network's device", others, otherId, nas.sidecarId, others.sidecarId)
		requireUntold("the holder is the one to go", laptop, networkId, later.sidecarId, laptop.sidecarId)
		requireUntold("the holder goes on", laptop, networkId, nas.sidecarId, later.sidecarId)
		requireRemoveSignedRefused(t, "nobody is to go on", &RemoveNetworkClientArgs{
			Signed: laptop.sidecarRevoke(t, networkId, nas.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST),
		}, laptop.session, RemoveClientSignedCodeCallerAuthKey)

		// nothing was written: the later device stands and has the storage still
		connect.AssertEqual(t, len(testRemoveSignedEvents(t, ctx, networkId)), eventCount)
		if clientActive, identityActive := later.standing(t, ctx); !clientActive || !identityActive {
			t.Fatalf("the later device's client is active %v, its identity active %v", clientActive, identityActive)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if holder := lockStorageHolderInTx(ctx, tx, networkId); holder == nil || holder.sidecarId != later.sidecarId {
				t.Errorf("the storage's holder is %+v, want %s", holder, later.sidecarId)
			}
		})

		// taken out at ur.io, where its identity may stand on, it isn't named again
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, later.clientId))
		})
		requireUntold("its client is gone", laptop, networkId, nas.sidecarId, laptop.sidecarId)
	})
}

// An app's sidecar has a child of its device's client, and removes another app's as a daemon's top-level one does; a
// client of that device which no sidecar is bound to removes nothing.
func TestRemoveClientSignedIsTakenFromAnApp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed-app", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed-app"})
		t.Cleanup(owner.Cancel)
		signer, subject := newTestRemoveSignedNoEgressApp(t, ctx, owner), newTestRemoveSignedNoEgressApp(t, ctx, owner)
		signed := signer.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)

		window, err := AuthNetworkClient(&AuthNetworkClientArgs{SourceClientId: &signer.clientId, Description: "window", DeviceSpec: "test"}, owner)
		if err != nil || window.Error != nil || window.ByClientJwt == nil {
			t.Fatalf("mint a window: %v %+v", err, window)
		}
		windowJwt, err := session.ParseByJwt(ctx, *window.ByClientJwt)
		if err != nil {
			t.Fatal(err)
		}
		windowSession := session.Testing_CreateClientSession(ctx, windowJwt)
		t.Cleanup(windowSession.Cancel)
		requireRemoveSignedRefused(t, "a client no sidecar is bound to", &RemoveNetworkClientArgs{Signed: signed}, windowSession, RemoveClientSignedCodeCallerRefused)

		signer.remove(t, signed)
		clientActive, identityActive := subject.standing(t, ctx)
		connect.AssertEqual(t, clientActive, false)
		connect.AssertEqual(t, identityActive, false)
		clientActive, identityActive = signer.standing(t, ctx)
		connect.AssertEqual(t, clientActive, true)
		connect.AssertEqual(t, identityActive, true)
	})
}

// An app: the network's own client that mintSession mints for its device, and the sidecar whose client is that one's child.
func newTestRemoveSignedApp(t testing.TB, ctx context.Context, mintSession *session.ClientSession) (device *session.ClientSession, app *testRemoveSignedDevice) {
	t.Helper()
	device = newTestRemoveSignedAppClient(t, ctx, mintSession)
	return device, newTestRemoveSignedDevice(t, ctx, device, false)
}

func newTestRemoveSignedAppClient(t testing.TB, ctx context.Context, mintSession *session.ClientSession) *session.ClientSession {
	t.Helper()
	result, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "device", DeviceSpec: "test"}, mintSession)
	if err != nil || result.Error != nil || result.ByClientJwt == nil || result.ClientId == nil {
		t.Fatalf("mint: %v %+v", err, result)
	}
	return testRemoveSignedSessionOf(t, ctx, *result.ByClientJwt)
}

func testRemoveSignedSessionOf(t testing.TB, ctx context.Context, signed string) *session.ClientSession {
	t.Helper()
	byJwt, err := session.ParseByJwt(ctx, signed)
	if err != nil {
		t.Fatal(err)
	}
	clientSession := session.Testing_CreateClientSession(ctx, byJwt)
	t.Cleanup(clientSession.Cancel)
	return clientSession
}

// An app's sidecar is the child of its device's client, and its removals land as a top-level one's do. The removed app's
// own client goes with its sidecar, also where neither carries a session, so it mints no other; a sidecar that removes
// itself leaves its app's client.
func TestRemoveClientSignedByAnAppsSidecar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed-app", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed-app"})
		t.Cleanup(owner.Cancel)
		signerDevice, signer := newTestRemoveSignedApp(t, ctx, owner)
		subjectDevice, subject := newTestRemoveSignedApp(t, ctx, owner)

		signer.remove(t, signer.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
		if clientActive, identityActive := subject.standing(t, ctx); clientActive || identityActive {
			t.Errorf("the removed sidecar's client active %v, its identity active %v", clientActive, identityActive)
		}
		for name, byJwt := range map[string]*session.ByJwt{"sidecar": subject.byJwt, "app": subjectDevice.ByJwt} {
			if session.ValidateByJwtState(ctx, byJwt, true) == nil {
				t.Errorf("the removed device's %s token passes the state check", name)
			}
		}
		if clientActive, identityActive := signer.standing(t, ctx); !clientActive || !identityActive || !testEffectsClientActive(t, ctx, *signerDevice.ByJwt.ClientId) {
			t.Errorf("the signer's client active %v, its identity active %v, or its app's client gone", clientActive, identityActive)
		}

		// an app that turns its own sidecar off stays signed in
		leavingDevice, leaving := newTestRemoveSignedApp(t, ctx, owner)
		leaving.remove(t, leaving.sidecarRevoke(t, networkId, leaving.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED))
		if clientActive, _ := leaving.standing(t, ctx); clientActive || !testEffectsClientActive(t, ctx, *leavingDevice.ByJwt.ClientId) {
			t.Errorf("a sidecar that removed itself is active %v, or its app's client gone", clientActive)
		}
	})
}

// Whoever holds a client that the network handed out can mint a sidecar as its child and bind it, but removes no device by
// it: not an adopted device's, not an agent key's. Nor does the child of a sidecar's client, even bound to a sidecar.
func TestRemoveClientSignedByNoClientHandedOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed-handed-out", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed-handed-out"})
		t.Cleanup(owner.Cancel)
		_, subject := newTestRemoveSignedApp(t, ctx, owner)

		visitor := session.Testing_CreateClientSession(ctx, nil)
		t.Cleanup(visitor.Cancel)
		code, err := DeviceCreateAdoptCode(&DeviceCreateAdoptCodeArgs{DeviceName: "adopted", DeviceSpec: "test"}, visitor)
		if err != nil || code.Error != nil {
			t.Fatalf("adopt code: %+v, %v", code, err)
		}
		if added, err := DeviceAdd(&DeviceAddArgs{Code: code.AdoptCode}, owner); err != nil || added.Error != nil {
			t.Fatalf("add: %+v, %v", added, err)
		}
		confirmed, err := DeviceConfirmAdopt(&DeviceConfirmAdoptArgs{AdoptCode: code.AdoptCode, AdoptSecret: code.AdoptSecret, AssociatedNetworkName: "remove-signed-handed-out"}, visitor)
		if err != nil || confirmed.Error != nil || confirmed.ByClientJwt == "" {
			t.Fatalf("adopt: %+v, %v", confirmed, err)
		}
		adopted := newTestRemoveSignedDevice(t, ctx, testRemoveSignedSessionOf(t, ctx, confirmed.ByClientJwt), false)

		// as a mint by an agent key records its client
		keyDevice := newTestRemoveSignedAppClient(t, ctx, owner)
		child := newTestRemoveSignedDevice(t, ctx, owner, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO account_api_key_client (client_id, api_key_id, network_id, create_time) VALUES ($1, $2, $3, $4)`,
				*keyDevice.ByJwt.ClientId,
				server.NewId(),
				networkId,
				server.NowUtc(),
			))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, child.clientId, subject.clientId))
		})
		key := newTestRemoveSignedDevice(t, ctx, keyDevice, false)

		for name, device := range map[string]*testRemoveSignedDevice{"an adopted device's child": adopted, "an agent key's client's child": key, "a sidecar's child": child} {
			requireRemoveSignedRefused(t, name, &RemoveNetworkClientArgs{
				Signed: device.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
			}, device.session, RemoveClientSignedCodeCallerRefused)
		}
		if clientActive, identityActive := subject.standing(t, ctx); !clientActive || !identityActive {
			t.Errorf("the owner's sidecar's client active %v, its identity active %v", clientActive, identityActive)
		}
		connect.AssertEqual(t, len(testRemoveSignedEvents(t, ctx, networkId)), 0)
	})
}

// Each refusal answers its code in the 200 and changes nothing: a client_id beside signed, a network credential, a
// tagged or ephemeral client, bytes that are no statement, another sidecar's signature, a signature that does not
// verify, another type, another network, a proposal carrying another type, an unpairing (alone and in a proposal),
// and a subject the network does not hold.
func TestRemoveClientSignedRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed-refusals", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed-refusals"})
		t.Cleanup(owner.Cancel)
		signer := newTestRemoveSignedDevice(t, ctx, owner, false)
		subject := newTestRemoveSignedDevice(t, ctx, owner, false)
		tagged := newTestRemoveSignedDevice(t, ctx, owner, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET tagged = true, owner_user_id = NULL, member_id = NULL WHERE client_id = $1`, tagged.clientId))
		})
		ephemeral := newTestRemoveSignedDevice(t, ctx, owner, true)

		valid := signer.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED)
		for _, test := range []struct {
			name   string
			offset int
		}{
			{name: "a bad Ed25519 half", offset: 0},
			{name: "a bad ML-DSA-65 half", offset: bridge.SigningSignatureSize - 1},
		} {
			var corrupted bridge.Signed
			if err := proto.Unmarshal(valid, &corrupted); err != nil {
				t.Fatal(err)
			}
			if len(corrupted.GetSignature()) != bridge.SigningSignatureSize {
				t.Fatalf("signature length = %d, want %d", len(corrupted.GetSignature()), bridge.SigningSignatureSize)
			}
			corrupted.Signature[test.offset] ^= 1
			corruptedBytes, err := proto.Marshal(&corrupted)
			if err != nil {
				t.Fatal(err)
			}
			requireRemoveSignedRefused(t, test.name, &RemoveNetworkClientArgs{Signed: corruptedBytes}, signer.session, RemoveClientSignedCodeSignedInvalid)
		}

		requireRemoveSignedRefused(t, "a client_id beside signed", &RemoveNetworkClientArgs{ClientId: subject.clientId, Signed: valid}, signer.session, RemoveClientSignedCodeBadRequest)
		requireRemoveSignedRefused(t, "the network credential", &RemoveNetworkClientArgs{Signed: valid}, owner, RemoveClientSignedCodeCallerRefused)
		for _, device := range []*testRemoveSignedDevice{tagged, ephemeral} {
			signed := device.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED)
			requireRemoveSignedRefused(t, "a tagged or ephemeral caller", &RemoveNetworkClientArgs{Signed: signed}, device.session, RemoveClientSignedCodeCallerRefused)
		}

		otherNetworkId := server.NewId()
		forged := testRemoveSignedSign(t, signer.sidecarId, subject.identityKey, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header:    testRemoveSignedHeader(t, networkId),
			SidecarId: subject.sidecarId.Bytes(),
			Reason:    bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		suspend := testRemoveSignedSign(t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{
			Header:    testRemoveSignedHeader(t, networkId),
			Subject:   subject.sidecarId.Bytes(),
			SuspendId: server.NewId().Bytes(),
		})
		for name, signed := range map[string][]byte{
			"bytes that are no statement":   []byte("no statement"),
			"another sidecar's signature":   subject.sidecarRevoke(t, networkId, signer.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
			"a signature that fails":        forged,
			"another type":                  suspend,
			"another network":               signer.sidecarRevoke(t, otherNetworkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
			"a proposal of another type":    signer.proposal(t, networkId, bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{Header: testRemoveSignedHeader(t, networkId), Subject: subject.sidecarId.Bytes()}),
			"a proposal of another network": signer.proposal(t, otherNetworkId, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{Header: testRemoveSignedHeader(t, networkId), SidecarId: subject.sidecarId.Bytes()}),
		} {
			requireRemoveSignedRefused(t, name, &RemoveNetworkClientArgs{Signed: signed}, signer.session, RemoveClientSignedCodeSignedInvalid)
		}
		// the owner's other device posting the signer's statement: the signer is the caller's own sidecar alone
		requireRemoveSignedRefused(t, "a statement of the caller's other device", &RemoveNetworkClientArgs{Signed: valid}, subject.session, RemoveClientSignedCodeSignedInvalid)

		unpaired := &bridge.SidecarRevoke{
			Header:    testRemoveSignedHeader(t, networkId),
			SidecarId: subject.sidecarId.Bytes(),
			Reason:    bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_UNPAIRED,
		}
		requireRemoveSignedRefused(t, "an unpairing", &RemoveNetworkClientArgs{
			Signed: testRemoveSignedSign(t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SIDECAR_REVOKE, unpaired),
		}, signer.session, RemoveClientSignedCodeUnpaired)
		requireRemoveSignedRefused(t, "an unpairing in a proposal", &RemoveNetworkClientArgs{
			Signed: signer.proposal(t, networkId, bridge.SignedType_SIGNED_SIDECAR_REVOKE, unpaired),
		}, signer.session, RemoveClientSignedCodeUnpaired)

		requireRemoveSignedRefused(t, "a sidecar the network does not hold", &RemoveNetworkClientArgs{
			Signed: signer.sidecarRevoke(t, networkId, server.NewId(), bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
		}, signer.session, RemoveClientSignedCodeNoSubject)
		requireRemoveSignedRefused(t, "a member the network does not hold", &RemoveNetworkClientArgs{
			Signed: signer.memberRevoke(t, networkId, server.NewId()),
		}, signer.session, RemoveClientSignedCodeNoSubject)

		for _, device := range []*testRemoveSignedDevice{signer, subject} {
			clientActive, identityActive := device.standing(t, ctx)
			connect.AssertEqual(t, clientActive, true)
			connect.AssertEqual(t, identityActive, true)
		}
		connect.AssertEqual(t, len(testRemoveSignedEvents(t, ctx, networkId)), 0)
	})
}

// A team on Community's tier, a lapsed Team: a Member's device removes its own member's other device and is refused
// another member's; an Admin's removes any, by a SidecarRevoke inside an AuthorityProposal too; an IT admin's
// MemberRevoke ends each device of the member and leaves the member's row and the other members' devices; and a Member's
// MemberRevoke of another member is refused.
func TestRemoveClientSignedTeamRoles(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _ := newTestSignInTeam(t, ctx, false)
		payTestTeam(t, ctx, networkId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		memberSession := func(role NetworkMemberRole) (*NetworkMember, *session.ClientSession) {
			return newTestTeamPerson(t, ctx, networkId, role)
		}
		_, adminSession := memberSession(NetworkMemberRoleAdmin)
		_, itAdminSession := memberSession(NetworkMemberRoleItAdmin)
		memberA, memberASession := memberSession(NetworkMemberRoleMember)
		memberB, memberBSession := memberSession(NetworkMemberRoleMember)
		admin := newTestRemoveSignedDevice(t, ctx, adminSession, false)
		itAdmin := newTestRemoveSignedDevice(t, ctx, itAdminSession, false)
		a1 := newTestRemoveSignedDevice(t, ctx, memberASession, false)
		a2 := newTestRemoveSignedDevice(t, ctx, memberASession, false)
		a3 := newTestRemoveSignedDevice(t, ctx, memberASession, false)
		b1 := newTestRemoveSignedDevice(t, ctx, memberBSession, false)
		b2 := newTestRemoveSignedDevice(t, ctx, memberBSession, false)
		formerBinding := newTestRemoveSignedDevice(t, ctx, memberASession, false)
		currentBinding := bindTestRemoveSignedDevice(t, ctx, memberBSession, false, formerBinding.sidecarId, formerBinding.identityKey, 2, &memberA.MemberId)
		// the devices came while the team was paid for; now it lapses, and its log is with its devices by Community's rule
		lapseTestTeam(ctx, networkId)
		letTestDevicesIn(ctx, networkId, admin, itAdmin, a1)

		requireRemoveSignedRefused(t, "another member's device", &RemoveNetworkClientArgs{
			Signed: a1.sidecarRevoke(t, networkId, b1.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
		}, a1.session, RemoveClientSignedCodeForbidden)
		requireRemoveSignedRefused(t, "another member", &RemoveNetworkClientArgs{
			Signed: a1.memberRevoke(t, networkId, memberB.MemberId),
		}, a1.session, RemoveClientSignedCodeForbidden)
		requireRemoveSignedRefused(t, "a former member's sidecar", &RemoveNetworkClientArgs{
			Signed: a1.sidecarRevoke(t, networkId, currentBinding.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
		}, a1.session, RemoveClientSignedCodeForbidden)
		requireRemoveSignedRefused(t, "a superseded caller binding", &RemoveNetworkClientArgs{
			Signed: formerBinding.sidecarRevoke(t, networkId, a3.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED),
		}, formerBinding.session, RemoveClientSignedCodeCallerRefused)

		a1.remove(t, a1.sidecarRevoke(t, networkId, a2.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
		clientActive, identityActive := a2.standing(t, ctx)
		connect.AssertEqual(t, clientActive || identityActive, false)

		admin.remove(t, admin.proposal(t, networkId, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header:    testRemoveSignedHeader(t, networkId),
			SidecarId: b2.sidecarId.Bytes(),
			Reason:    bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE,
		}))
		clientActive, identityActive = b2.standing(t, ctx)
		connect.AssertEqual(t, clientActive || identityActive, false)

		itAdmin.remove(t, itAdmin.memberRevoke(t, networkId, memberA.MemberId))
		for _, device := range []*testRemoveSignedDevice{a1, a3} {
			clientActive, identityActive := device.standing(t, ctx)
			connect.AssertEqual(t, clientActive || identityActive, false)
		}
		for _, device := range []*testRemoveSignedDevice{admin, itAdmin, b1, currentBinding} {
			clientActive, identityActive := device.standing(t, ctx)
			connect.AssertEqual(t, clientActive && identityActive, true)
		}
		// api keeps the membership: member-remove ends a member's row, never a signed removal
		connect.AssertEqual(t, GetNetworkMember(ctx, memberA.MemberId) != nil, true)

		events := testRemoveSignedEvents(t, ctx, networkId)
		connect.AssertEqual(t, len(events), 3)
		connect.AssertEqual(t, events[2].TargetKind, AdminEventTargetMember)
		connect.AssertEqual(t, *events[2].TargetId, memberA.MemberId)
		connect.AssertEqual(t, *events[2].ActorId, itAdmin.sidecarId)
	})
}

// A person of the team in role, and their sign-in to it.
func newTestTeamPerson(t testing.TB, ctx context.Context, networkId server.Id, role NetworkMemberRole) (*NetworkMember, *session.ClientSession) {
	t.Helper()
	userId := server.NewId()
	Testing_CreateNetwork(ctx, server.NewId(), "personal-"+userId.String(), userId)
	member := addTestSignInMember(t, ctx, networkId, userId, role, false)
	signIn := ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil || *signIn.MemberId != member.MemberId {
		t.Fatalf("sign-in: %+v", signIn)
	}
	clientSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", NewNetworkSignInByJwt(signIn, false))
	t.Cleanup(clientSession.Cancel)
	return member, clientSession
}

// The team's plan ends.
func lapseTestTeam(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1 AND tier = 'team'`, networkId, server.NowUtc().Add(-time.Minute)))
	})
}

// The devices stood in the team's log when it moved home (sidecar_let_in_model.go).
func letTestDevicesIn(ctx context.Context, networkId server.Id, devices ...*testRemoveSignedDevice) {
	seeds := []*sidecarLetInSeed{}
	for _, device := range devices {
		seeds = append(seeds, &sidecarLetInSeed{sidecarId: device.sidecarId})
	}
	server.Tx(ctx, func(tx server.PgTx) {
		seedSidecarLetInsInTx(ctx, tx, networkId, seeds, 1, server.NowUtc())
	})
}

// A read of whether the log is local that fails answers 503, which the device asks again past, and removes nothing.
func TestRemoveClientSignedUnreadableRuleAnswersUnavailable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "remove-signed-unreadable", userId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "remove-signed-unreadable"})
		t.Cleanup(owner.Cancel)
		signer := newTestRemoveSignedDevice(t, ctx, owner, false)
		subject := newTestRemoveSignedDevice(t, ctx, owner, false)
		previous := removeClientSignedLogLocal
		removeClientSignedLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) {
			return false, false, fmt.Errorf("the tier is unreadable")
		}
		defer func() { removeClientSignedLogLocal = previous }()

		_, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signer.sidecarRevoke(t, networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED)}, signer.session)
		if err == nil || !strings.HasPrefix(err.Error(), "503 ") {
			t.Fatalf("err = %v", err)
		}
		clientActive, identityActive := subject.standing(t, ctx)
		connect.AssertEqual(t, clientActive && identityActive, true)
	})
}

// An ephemeral reap revokes the reaped client's identity where the network's log is local: a free network's, and a
// paid one's whose upgrade has not adopted its log (no head). On a paid network whose log api holds, the reap
// deactivates the client alone, as before, and the tick's effects revoke the identity later.
func TestRemoveClientEphemeralReapRevokesTheIdentityOnCommunity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		newNetwork := func(name string, paid bool, head bool, moved bool) *session.ClientSession {
			networkId, userId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, name, userId)
			t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId)))
			if paid {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour))
				UpdateProNetwork(ctx, networkId)
			}
			if head {
				if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, make([]byte, 32), false); err != nil {
					t.Fatal(err)
				}
				if moved {
					testingLogMoved(t, ctx, networkId)
				}
			}
			owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name})
			t.Cleanup(owner.Cancel)
			return owner
		}
		reap := func(device *testRemoveSignedDevice) (identityActive bool) {
			t.Helper()
			reaped, err := ReapEphemeralClient(ctx, device.clientId)
			if err != nil || !reaped {
				t.Fatalf("reap: %t %v", reaped, err)
			}
			clientActive, identityActive := device.standing(t, ctx)
			connect.AssertEqual(t, clientActive, false)
			return identityActive
		}

		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true})()
		free := newTestRemoveSignedDevice(t, ctx, newNetwork("reap-free", false, false, false), true)
		connect.AssertEqual(t, reap(free), false)
		if len(pendingRevWrites(t, ctx, free.sidecarId)) == 0 {
			t.Fatal("no rev/ object owed for the reaped sidecar")
		}
		reboundOwner := newNetwork("reap-rebound", false, false, false)
		older := newTestRemoveSignedDevice(t, ctx, reboundOwner, true)
		newer := bindTestRemoveSignedDevice(t, ctx, reboundOwner, true, older.sidecarId, older.identityKey, 2, nil)
		connect.AssertEqual(t, reap(older), true)
		clientActive, identityActive := newer.standing(t, ctx)
		connect.AssertEqual(t, clientActive && identityActive, true)
		connect.AssertEqual(t, reap(newer), false)

		inGrace := newTestRemoveSignedDevice(t, ctx, newNetwork("reap-grace", false, true, true), true)
		connect.AssertEqual(t, reap(inGrace), false)
		unadopted := newTestRemoveSignedDevice(t, ctx, newNetwork("reap-unadopted", true, false, false), true)
		connect.AssertEqual(t, reap(unadopted), false)
		// its log at api since before the rule: api's tick revokes, as on a hosted plan
		stays := newTestRemoveSignedDevice(t, ctx, newNetwork("reap-stays", false, true, false), true)
		connect.AssertEqual(t, reap(stays), true)
		hosted := newTestRemoveSignedDevice(t, ctx, newNetwork("reap-hosted", true, true, false), true)
		connect.AssertEqual(t, reap(hosted), true)
	})
}
