//go:build sidecar_pending

package model

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The device's own word that holderId has the storage of networkId, a start of enclaveId where one is given.
func (self *testRemoveSignedDevice) storageHolder(t testing.TB, networkId server.Id, holderId server.Id, enclaveId *server.Id) []byte {
	t.Helper()
	statement := &protocol.IndexerSet{
		Header: testRemoveSignedHeader(t, networkId), SidecarId: holderId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, Store: true,
	}
	if enclaveId != nil {
		statement.EnclaveId = enclaveId.Bytes()
	}
	body, err := proto.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	signedType := bridge.SignedType_SIGNED_INDEXER_SET
	signedBytes, err := proto.Marshal(&bridge.Signed{
		Type: uint32(signedType), Body: body, SignerId: self.sidecarId.Bytes(), Signature: self.identityKey.Sign("storage-holder", signedType, body),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signedBytes
}

func (self *testRemoveSignedDevice) postStorageHolder(t testing.TB, signed []byte, from ...server.Id) *SidecarStorageHolderError {
	t.Helper()
	result, err := PostSidecarStorageHolder(&SidecarStorageHolderArgs{Signed: signed, From: from}, self.session)
	if err != nil {
		t.Fatal(err)
	}
	return result.Error
}

// The device's removal of lostId, whose storage copyId goes on with.
func (self *testRemoveSignedDevice) takeStorage(t testing.TB, networkId server.Id, lostId server.Id, copyId server.Id) *RemoveNetworkClientError {
	t.Helper()
	result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{
		Signed: self.sidecarRevoke(t, networkId, lostId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST), StorageTo: &copyId,
	}, self.session)
	if err != nil {
		t.Fatal(err)
	}
	return result.Error
}

type testStorageHolderNet struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	owner     *session.ClientSession
}

func newTestStorageHolderNet(t testing.TB, name string) *testStorageHolderNet {
	t.Helper()
	ctx, networkId, userId := t.Context(), server.NewId(), server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, userId)
	newTestRemoveSignedNetwork(t, ctx, networkId)
	owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name})
	t.Cleanup(owner.Cancel)
	return &testStorageHolderNet{t: t, ctx: ctx, networkId: networkId, owner: owner}
}

func (self *testStorageHolderNet) device() *testRemoveSignedDevice {
	self.t.Helper()
	return newTestRemoveSignedDevice(self.t, self.ctx, self.owner, false)
}

func (self *testStorageHolderNet) stands(device *testRemoveSignedDevice) bool {
	self.t.Helper()
	clientActive, identityActive := device.standing(self.t, self.ctx)
	return clientActive && identityActive
}

func (self *testStorageHolderNet) holderId() (holderId server.Id) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		if holder := lockStorageHolderInTx(self.ctx, tx, self.networkId); holder != nil {
			holderId = holder.sidecarId
		}
	})
	return holderId
}

// The storage moved from A to B while a full copy C was off, whose log still names A. C's Owner says yes to it in A's place
// while A and B are off: our servers name B, and A stays signed in. It may move back to A, and then C goes on in A's place, but
// not in B's. A device that still takes A for the holder, and one that repeats itself, change nothing.
func TestACopyThatWasOffDuringAMoveDoesntGoOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		net := newTestStorageHolderNet(t, "storage-moved")
		a, b, c, d, phone := net.device(), net.device(), net.device(), net.device(), net.device()
		named := func(by *testRemoveSignedDevice, holder *testRemoveSignedDevice, from ...server.Id) *SidecarStorageHolderError {
			t.Helper()
			return by.postStorageHolder(t, by.storageHolder(t, net.networkId, holder.sidecarId, nil), from...)
		}
		requireHolder := func(step string, holder *testRemoveSignedDevice) {
			t.Helper()
			if holderId := net.holderId(); holderId != holder.sidecarId {
				t.Fatalf("%s: %s has the storage, want %s", step, holderId, holder.sidecarId)
			}
		}
		if refusal := named(phone, a); refusal != nil {
			t.Fatalf("before the first move: %+v", refusal)
		}
		requireHolder("before the first move", a)
		signed := b.storageHolder(t, net.networkId, b.sidecarId, nil)
		for range 2 {
			if refusal := b.postStorageHolder(t, signed, a.sidecarId); refusal != nil {
				t.Fatalf("the move to B: %+v", refusal)
			}
		}
		requireHolder("after the move", b)

		refusal := phone.takeStorage(t, net.networkId, a.sidecarId, c.sidecarId)
		if refusal == nil || refusal.Code != RemoveClientSignedCodeStorageTaken || refusal.SuccessorId == nil || *refusal.SuccessorId != b.sidecarId {
			t.Fatalf("a yes to C in A's place: %+v, want B named", refusal)
		}
		if !net.stands(a) || !net.stands(b) {
			t.Fatal("a refused yes signed a device out")
		}
		for name, stale := range map[string]*SidecarStorageHolderError{
			"a move from A on a device that missed the one to B": named(d, d, a.sidecarId),
			"a first word on A": named(phone, a),
		} {
			if stale == nil || stale.Code != RemoveClientSignedCodeStorageTaken || stale.SuccessorId == nil || *stale.SuccessorId != b.sidecarId {
				t.Fatalf("%s: %+v, want B named", name, stale)
			}
		}
		requireHolder("after what was refused", b)

		if refusal := named(a, a, b.sidecarId); refusal != nil {
			t.Fatalf("the move back to A: %+v", refusal)
		}
		requireHolder("after the move back", a)
		refusal = phone.takeStorage(t, net.networkId, b.sidecarId, c.sidecarId)
		if refusal == nil || refusal.Code != RemoveClientSignedCodeStorageTaken || refusal.SuccessorId == nil || *refusal.SuccessorId != a.sidecarId || !net.stands(b) {
			t.Fatalf("a yes to C in B's place: %+v, want A named and B signed in", refusal)
		}
		if refusal := phone.takeStorage(t, net.networkId, a.sidecarId, c.sidecarId); refusal != nil {
			t.Fatalf("a yes to C in A's place, which has the storage again: %+v", refusal)
		}
		requireHolder("after the yes to C", c)
		if net.stands(a) {
			t.Fatal("the lost device is still signed in")
		}
		// one that was signed out is nobody's holder any more
		if refusal := named(phone, a, c.sidecarId); refusal == nil || refusal.Code != RemoveClientSignedCodeStorageTo {
			t.Fatalf("a device that was signed out has the storage again: %+v", refusal)
		}
	})
}

// Whoever our servers have as the holder is ended by a signed removal of its id, also where the signer's log never named it, and
// the yes that it refused goes through then. Where that holder had nothing yet, the device that signed the removal says who has the
// storage, and a copy that missed the move before is refused by that one's name.
func TestAHolderEndsByTheRemovalOfItsId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, isKept := range []bool{false, true} {
			net := newTestStorageHolderNet(t, fmt.Sprintf("storage-holder-ends-%t", isKept))
			x, a, b, c, phone := net.device(), net.device(), net.device(), net.device(), net.device()
			for _, move := range []struct{ holder, from *testRemoveSignedDevice }{{x, x}, {a, x}, {b, a}} {
				if refusal := move.holder.postStorageHolder(t, move.holder.storageHolder(t, net.networkId, move.holder.sidecarId, nil), move.from.sidecarId); refusal != nil {
					t.Fatalf("a move: %+v", refusal)
				}
			}
			refusal := phone.takeStorage(t, net.networkId, x.sidecarId, c.sidecarId)
			if refusal == nil || refusal.SuccessorId == nil || *refusal.SuccessorId != b.sidecarId {
				t.Fatalf("a yes to C in X's place: %+v, want B named", refusal)
			}
			phone.remove(t, phone.sidecarRevoke(t, net.networkId, b.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
			if !isKept {
				if refusal := phone.takeStorage(t, net.networkId, x.sidecarId, c.sidecarId); refusal != nil || net.holderId() != c.sidecarId || net.stands(b) {
					t.Fatalf("the same yes after B's removal: %+v, %s has the storage", refusal, net.holderId())
				}
				continue
			}
			if refusal := phone.postStorageHolder(t, phone.storageHolder(t, net.networkId, a.sidecarId, nil)); refusal != nil || net.holderId() != a.sidecarId {
				t.Fatalf("A still has it: %+v, %s has the storage", refusal, net.holderId())
			}
			refusal = phone.takeStorage(t, net.networkId, x.sidecarId, c.sidecarId)
			if refusal == nil || refusal.Code != RemoveClientSignedCodeStorageTaken || refusal.SuccessorId == nil || *refusal.SuccessorId != a.sidecarId || !net.stands(x) {
				t.Fatalf("a yes to C in X's place after B's removal: %+v, want A named", refusal)
			}
		}
	})
}

// The same into an enclave, which may only be locked. Each of its starts goes on from any earlier one of the same enclave, also
// from one that never opened, and from no other enclave's.
func TestACopyThatWasOffDuringAMoveIntoAnEnclaveDoesntGoOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		net := newTestStorageHolderNet(t, "storage-enclave")
		a, c, phone := net.device(), net.device(), net.device()
		first, unopened, next, other := net.device(), net.device(), net.device(), net.device()
		enclaveId, otherEnclaveId := server.NewId(), server.NewId()
		named := func(start *testRemoveSignedDevice, enclaveId server.Id, from ...server.Id) *SidecarStorageHolderError {
			t.Helper()
			return phone.postStorageHolder(t, phone.storageHolder(t, net.networkId, start.sidecarId, &enclaveId), from...)
		}
		requireTaken := func(name string, code string, by *server.Id, want *testRemoveSignedDevice) {
			t.Helper()
			if code != RemoveClientSignedCodeStorageTaken || by == nil || *by != want.sidecarId {
				t.Fatalf("%s: %q by %v, want %s", name, code, by, want.sidecarId)
			}
		}
		if refusal := phone.postStorageHolder(t, phone.storageHolder(t, net.networkId, a.sidecarId, nil)); refusal != nil {
			t.Fatalf("%+v", refusal)
		}
		for i, start := range []*testRemoveSignedDevice{first, unopened, next} {
			// the disk's log goes on naming the first start until a later one opens it
			from := []server.Id{first.sidecarId, enclaveId}
			if i == 0 {
				from = []server.Id{a.sidecarId}
			}
			if refusal := named(start, enclaveId, from...); refusal != nil {
				t.Fatalf("start %d: %+v", i, refusal)
			}
			refusal := phone.takeStorage(t, net.networkId, a.sidecarId, c.sidecarId)
			if refusal == nil {
				t.Fatalf("start %d: a copy goes on beside the enclave", i)
			}
			requireTaken("a yes to the copy", refusal.Code, refusal.SuccessorId, start)
		}
		if !net.stands(a) {
			t.Fatal("a refused yes signed the device from before out")
		}
		refusal := named(other, otherEnclaveId, first.sidecarId, otherEnclaveId)
		if refusal == nil {
			t.Fatal("another enclave goes on from this one's start of before")
		}
		requireTaken("another enclave", refusal.Code, refusal.SuccessorId, next)
	})
}

// Only an Owner's device that the network let in says who has the storage, with its own signature under this purpose alone, and
// only while the storage is with the network's own devices.
func TestOnlyAnOwnersDeviceSaysWhoHasTheStorage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _ := newTestSignInTeam(t, ctx, false)
		payTestTeam(t, ctx, networkId)
		newTestRemoveSignedNetwork(t, ctx, networkId)
		devices := map[NetworkMemberRole]*testRemoveSignedDevice{}
		for _, role := range []NetworkMemberRole{NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleItAdmin, NetworkMemberRoleMember} {
			_, signIn := newTestTeamPerson(t, ctx, networkId, role)
			devices[role] = newTestRemoveSignedDevice(t, ctx, signIn, false)
		}
		lapseTestTeam(ctx, networkId)
		owner, admin, itAdmin, member := devices[NetworkMemberRoleOwner], devices[NetworkMemberRoleAdmin], devices[NetworkMemberRoleItAdmin], devices[NetworkMemberRoleMember]
		require := func(name string, refusal *SidecarStorageHolderError, code string) {
			t.Helper()
			if refusal == nil || refusal.Code != code {
				t.Fatalf("%s: %+v, want %s", name, refusal, code)
			}
		}
		require("an Owner's device that nobody let in", owner.postStorageHolder(t, owner.storageHolder(t, networkId, owner.sidecarId, nil)), RemoveClientSignedCodeNotLetIn)
		letTestDevicesIn(ctx, networkId, owner, admin, itAdmin, member)
		for _, device := range []*testRemoveSignedDevice{admin, itAdmin, member} {
			require("no Owner's device", device.postStorageHolder(t, device.storageHolder(t, networkId, device.sidecarId, nil)), RemoveClientSignedCodeForbidden)
			require("another's signature", device.postStorageHolder(t, owner.storageHolder(t, networkId, device.sidecarId, nil)), RemoveClientSignedCodeSignedInvalid)
		}
		for name, signed := range map[string][]byte{
			"another network": owner.storageHolder(t, server.NewId(), owner.sidecarId, nil),
			"a statement of the log's": testRemoveSignedSign(t, owner.sidecarId, owner.identityKey, bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
				Header: testRemoveSignedHeader(t, networkId), SidecarId: owner.sidecarId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, Store: true,
			}),
			"no statement": []byte("no statement"),
		} {
			require(name, owner.postStorageHolder(t, signed), RemoveClientSignedCodeSignedInvalid)
		}
		require("no device of the network's", owner.postStorageHolder(t, owner.storageHolder(t, networkId, server.NewId(), nil)), RemoveClientSignedCodeStorageTo)
		// an Admin removes a device, but doesn't say who goes on with the storage
		if refusal := admin.takeStorage(t, networkId, admin.sidecarId, member.sidecarId); refusal == nil || refusal.Code != RemoveClientSignedCodeForbidden {
			t.Fatalf("an Admin's word on the storage: %+v", refusal)
		}

		held := removeClientSignedLogLocal
		defer func() { removeClientSignedLogLocal = held }()
		for name, standing := range map[string][2]bool{"our servers have it": {false, false}, "a plan ended, and they have it still": {true, true}} {
			removeClientSignedLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) {
				return standing[0], standing[1], nil
			}
			require(name, owner.postStorageHolder(t, owner.storageHolder(t, networkId, owner.sidecarId, nil)), RemoveClientSignedCodeNotLocal)
			if refusal := owner.takeStorage(t, networkId, member.sidecarId, owner.sidecarId); refusal == nil || refusal.Code != RemoveClientSignedCodeNotLocal {
				t.Fatalf("%s, and a copy goes on: %+v", name, refusal)
			}
		}
		removeClientSignedLogLocal = held
		if refusal := owner.postStorageHolder(t, owner.storageHolder(t, networkId, owner.sidecarId, nil)); refusal != nil {
			t.Fatalf("an Owner's device that the network let in: %+v", refusal)
		}
		clientActive, identityActive := member.standing(t, ctx)
		connect.AssertEqual(t, clientActive && identityActive, true)
	})
}
