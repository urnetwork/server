//go:build sidecar_pending

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A device of a team's member whose log is at home, so api judges it by its own rows.
type testActDevice struct {
	networkId server.Id
	sidecarId server.Id
	key       *bridge.SigningSeamKey
}

// A device of member's that the team let in, with no key of its own. Its client counts as nobody's in what a removal ends.
func newTestActDevice(t testing.TB, ctx context.Context, member *model.NetworkMember) *testActDevice {
	t.Helper()
	self := newTestSignedUpDevice(t, ctx, member, 0)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_let_in (sidecar_id, network_id, user_id, way, browser, let_in_time)
				VALUES ($1, $2, $3, 'device', false, $4)
			`,
			self.sidecarId, member.NetworkId, member.UserId, server.NowUtc(),
		))
	})
	return self
}

// A device that a sign-in of member's signed up age ago, and that the team didn't let in.
func newTestSignedUpDevice(t testing.TB, ctx context.Context, member *model.NetworkMember, age time.Duration) *testActDevice {
	t.Helper()
	t.Cleanup(model.Testing_SetNetworkMemberActLog(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, bool, error) {
		return nil, true, nil
	}))
	clientId := server.NewId()
	self := &testActDevice{networkId: member.NetworkId, sidecarId: server.NewId()}
	self.key = bridge.TestSigningKey("member act " + self.sidecarId.String())
	model.Testing_CreateDevice(ctx, member.NetworkId, server.NewId(), clientId, "act-device", "test")
	enrolled := server.NowUtc().Add(-age)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_owner (client_id, owner_user_id) VALUES ($1, $2)`, clientId, member.UserId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, $4, $5, $6)
			`,
			self.sidecarId, member.NetworkId, self.key.PublicKey(), "mldsa65-ed25519", model.SidecarIdentityStatusActive, enrolled,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
				VALUES ($1, 1, $2, $3, $4, $5)
			`,
			self.sidecarId, clientId, make([]byte, 32), []byte{1}, enrolled,
		))
	})
	return self
}

// The device's statement about subject for the next minutes, which edit may change before it is signed.
func (self *testActDevice) sign(t testing.TB, subject *sidecar.MemberActSubject, edit func(act *protocol.MemberAct)) []byte {
	t.Helper()
	act := &protocol.MemberAct{
		NetworkId: self.networkId.Bytes(), SidecarId: self.sidecarId.Bytes(), Kind: subject.Kind,
		Nonce: server.NewId().Bytes(), NotAfterMs: server.NowUtc().Add(5 * time.Minute).UnixMilli(),
	}
	if len(subject.ClientIds) != 0 {
		clientsSha256, clientCount := subject.Clients()
		act.ClientsSha256, act.ClientCount = clientsSha256, clientCount
	} else {
		act.MemberId = subject.MemberId.Bytes()
	}
	if edit != nil {
		edit(act)
	}
	body, err := proto.Marshal(act)
	if err != nil {
		t.Fatal(err)
	}
	signedBytes, err := proto.Marshal(&bridge.Signed{
		Type: uint32(bridge.SignedType_SIGNED_MEMBER_ACT), Body: body, SignerId: self.sidecarId.Bytes(),
		Signature: self.key.Sign(sidecar.MemberActPurpose, bridge.SignedType_SIGNED_MEMBER_ACT, body),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signedBytes
}

// The statement that clientSession's person signs about memberId on a device of theirs.
func signedMemberAct(t testing.TB, kind protocol.MemberActKind, memberId server.Id, clientSession *session.ClientSession) []byte {
	t.Helper()
	caller := model.GetNetworkMemberOfUser(clientSession.Ctx, clientSession.ByJwt.NetworkId, clientSession.ByJwt.UserId)
	if caller == nil {
		t.Fatal("the caller is no member")
	}
	return newTestActDevice(t, clientSession.Ctx, caller).sign(t, &sidecar.MemberActSubject{Kind: kind, MemberId: sidecar.Id(memberId)}, nil)
}

// A removal as clientSession's person sends it: signed.
func signedRemoval(t testing.TB, memberId server.Id, clientSession *session.ClientSession) *RemoveNetworkMemberArgs {
	t.Helper()
	return &RemoveNetworkMemberArgs{MemberId: memberId, Statement: signedMemberAct(t, protocol.MemberActKind_MEMBER_ACT_KIND_REMOVE, memberId, clientSession)}
}

const (
	testActRemove  = protocol.MemberActKind_MEMBER_ACT_KIND_REMOVE
	testActSuspend = protocol.MemberActKind_MEMBER_ACT_KIND_SUSPEND
	testActRestore = protocol.MemberActKind_MEMBER_ACT_KIND_RESTORE
	testActClients = protocol.MemberActKind_MEMBER_ACT_KIND_REMOVE_CLIENTS
)

// Sends the act with statement and answers its refusal's code, "" for done.
func (self *memberRemoveFixture) act(t testing.TB, caller *session.ClientSession, subject *sidecar.MemberActSubject, statement []byte) string {
	t.Helper()
	var err error
	code := ""
	memberId := server.Id(subject.MemberId)
	switch subject.Kind {
	case testActRemove:
		var result *RemoveNetworkMemberResult
		if result, err = RemoveNetworkMember(&RemoveNetworkMemberArgs{MemberId: memberId, Statement: statement}, caller); err == nil && result.Error != nil {
			code = result.Error.Code
		}
	case testActSuspend, testActRestore:
		call := SuspendNetworkMember
		if subject.Kind == testActRestore {
			call = RestoreNetworkMember
		}
		var result *SuspendNetworkMemberResult
		if result, err = call(&SuspendNetworkMemberArgs{MemberId: memberId, Statement: statement}, caller); err == nil && result.Error != nil {
			code = result.Error.Code
		}
	default:
		clientIds := []server.Id{}
		for _, clientId := range subject.ClientIds {
			clientIds = append(clientIds, server.Id(clientId))
		}
		var result *model.RemoveNetworkClientsResult
		if result, err = RemoveNetworkClients(&model.RemoveNetworkClientsArgs{ClientIds: clientIds, Statement: statement}, caller); err == nil && result.Error != nil {
			code = result.Error.Code
		}
		if err == nil && len(clientIds) == 1 && code != "" {
			// one alone by the other route is refused alike
			one, oneErr := RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: clientIds[0], Statement: statement}, caller)
			if oneErr != nil || one.Error == nil || one.Error.Code != code {
				t.Errorf("one client alone: %+v %v, want %s", one, oneErr, code)
			}
		}
	}
	if err != nil {
		t.Fatalf("%s: %v", subject.Kind, err)
	}
	return code
}

func testActAbout(kind protocol.MemberActKind, id server.Id) *sidecar.MemberActSubject {
	if kind == testActClients {
		return &sidecar.MemberActSubject{Kind: kind, ClientIds: []sidecar.Id{sidecar.Id(id)}}
	}
	return &sidecar.MemberActSubject{Kind: kind, MemberId: sidecar.Id(id)}
}

// Whoever holds the Owner's sign-in and nothing else ends nobody's access, gives none back and removes none of the
// others' devices: not with no statement, not with one by a device they just enrolled with it, nor with one that another
// person's device signed or that a wrong key did. The Owner's own device does each.
func TestAStolenSignInDoesNoneOfTheFourActs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "stolen")
		owner, target := self.members[model.NetworkMemberRoleOwner], self.members[model.NetworkMemberRoleMember]
		signIn := self.sessions[model.NetworkMemberRoleOwner]
		deviceClientId := self.addClient(t, target, false)
		teamServer := self.addClient(t, target, true)
		device := newTestActDevice(t, self.ctx, owner)
		enrolled, waited := newTestSignedUpDevice(t, self.ctx, owner, 0), newTestSignedUpDevice(t, self.ctx, owner, 60*24*time.Hour)
		others := newTestActDevice(t, self.ctx, self.members[model.NetworkMemberRoleAdmin])
		forged := *device
		forged.key = enrolled.key

		eventCount := len(self.eventActions())
		for _, kind := range []protocol.MemberActKind{testActRemove, testActSuspend, testActRestore, testActClients} {
			about := testActAbout(kind, target.MemberId)
			if kind == testActClients {
				about = testActAbout(kind, deviceClientId)
			}
			for _, test := range []struct {
				name      string
				statement []byte
				want      string
			}{
				{"nothing", nil, model.NetworkMemberActCodeNeeded},
				{"no statement", []byte("synthetic"), model.NetworkMemberActCodeInvalid},
				{"a device enrolled by the same sign-in", enrolled.sign(t, about, nil), model.NetworkMemberActCodeDevice},
				{"one enrolled by it weeks ago", waited.sign(t, about, nil), model.NetworkMemberActCodeDevice},
				{"somebody else's device", others.sign(t, about, nil), model.NetworkMemberActCodeDevice},
				{"another key than the device's", forged.sign(t, about, nil), model.NetworkMemberActCodeInvalid},
			} {
				if code := self.act(t, signIn, about, test.statement); code != test.want {
					t.Errorf("%s with %s answered %q, want %q", kind, test.name, code, test.want)
				}
			}
		}
		if code := self.act(t, signIn, testActAbout(testActClients, teamServer), nil); code != model.NetworkMemberActCodeNeeded {
			t.Errorf("a server of the team's: %q", code)
		}
		if member := model.GetNetworkMember(self.ctx, target.MemberId); member == nil || member.Pending ||
			!self.clientActive(t, deviceClientId) || !self.clientActive(t, teamServer) || len(self.eventActions()) != eventCount {
			t.Fatal("a refused act changed the team")
		}

		for _, about := range []*sidecar.MemberActSubject{
			testActAbout(testActClients, deviceClientId), testActAbout(testActSuspend, target.MemberId),
			testActAbout(testActRestore, target.MemberId), testActAbout(testActRemove, target.MemberId),
		} {
			if code := self.act(t, signIn, about, device.sign(t, about, nil)); code != "" {
				t.Errorf("%s with the Owner's device: %q", about.Kind, code)
			}
		}
		if model.GetNetworkMember(self.ctx, target.MemberId) != nil || self.clientActive(t, deviceClientId) {
			t.Error("the Owner's device removed nobody")
		}
	})
}

// A statement is good for its own person, act and team alone, for some minutes, and for one use: sent again it answers
// what it did and does nothing, also after somebody took that back.
func TestASignedActIsGoodForItselfAloneAndOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "once")
		signIn := self.sessions[model.NetworkMemberRoleOwner]
		target, other := self.members[model.NetworkMemberRoleMember], self.members[model.NetworkMemberRoleAuditor]
		device := newTestActDevice(t, self.ctx, self.members[model.NetworkMemberRoleOwner])
		about := testActAbout(testActSuspend, target.MemberId)
		for _, test := range []struct {
			name string
			says *sidecar.MemberActSubject
			edit func(act *protocol.MemberAct)
			want string
		}{
			{"another person", testActAbout(testActSuspend, other.MemberId), nil, model.NetworkMemberActCodeOther},
			{"another act", testActAbout(testActRemove, target.MemberId), nil, model.NetworkMemberActCodeOther},
			{"another team", about, func(act *protocol.MemberAct) { act.NetworkId = server.NewId().Bytes() }, model.NetworkMemberActCodeOther},
			{"too late", about, func(act *protocol.MemberAct) { act.NotAfterMs = server.NowUtc().Add(-time.Second).UnixMilli() }, model.NetworkMemberActCodeLate},
			{"for an hour", about, func(act *protocol.MemberAct) { act.NotAfterMs = server.NowUtc().Add(time.Hour).UnixMilli() }, model.NetworkMemberActCodeLate},
		} {
			if code := self.act(t, signIn, about, device.sign(t, test.says, test.edit)); code != test.want {
				t.Errorf("%s answered %q, want %q", test.name, code, test.want)
			}
		}
		pending := func() bool { return model.GetNetworkMember(self.ctx, target.MemberId).Pending }
		if pending() {
			t.Fatal("a refused statement ended the access")
		}

		statement := device.sign(t, about, nil)
		if code := self.act(t, signIn, about, statement); code != "" || !pending() {
			t.Fatalf("the act: %q, ended %t", code, pending())
		}
		back := testActAbout(testActRestore, target.MemberId)
		if code := self.act(t, signIn, back, device.sign(t, back, nil)); code != "" || pending() {
			t.Fatalf("giving it back: %q, ended %t", code, pending())
		}
		eventCount := len(self.eventActions())
		if code := self.act(t, signIn, about, statement); code != "" || pending() || len(self.eventActions()) != eventCount {
			t.Errorf("the same statement again: %q, ended %t", code, pending())
		}
		if code := self.act(t, self.sessions[model.NetworkMemberRoleAdmin], about, statement); code != model.NetworkMemberActCodeDevice || pending() {
			t.Errorf("the same statement by another person: %q, ended %t", code, pending())
		}

		// a device that was removed signs nothing more
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE sidecar_identity SET status = 'revoked' WHERE sidecar_id = $1`, device.sidecarId))
		})
		if code := self.act(t, signIn, about, device.sign(t, about, nil)); code != model.NetworkMemberActCodeDevice || pending() {
			t.Errorf("a removed device: %q, ended %t", code, pending())
		}
	})
}

// People end their own devices from any sign-in with no statement, a limited one too. Others' take the right to the team's
// devices and a statement that names every one of them; a limited sign-in never does. A network of one person asks nothing.
func TestOnlyOthersClientsTakeAStatement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "clients")
		member, owner := self.members[model.NetworkMemberRoleMember], self.members[model.NetworkMemberRoleOwner]
		memberSignIn, signIn := self.sessions[model.NetworkMemberRoleMember], self.sessions[model.NetworkMemberRoleOwner]
		limitedJwt := *signIn.ByJwt
		limitedJwt.Limited = true
		limited := session.Testing_CreateClientSession(self.ctx, &limitedJwt)
		device := newTestActDevice(t, self.ctx, owner)

		own, ownToo := self.addClient(t, owner, false), self.addClient(t, owner, false)
		if code := self.act(t, signIn, testActAbout(testActClients, own), nil); code != "" || self.clientActive(t, own) {
			t.Errorf("one's own: %q", code)
		}
		if code := self.act(t, limited, testActAbout(testActClients, ownToo), nil); code != "" || self.clientActive(t, ownToo) {
			t.Errorf("one's own by a limited sign-in: %q", code)
		}

		theirs, another, mine := self.addClient(t, member, false), self.addClient(t, member, false), self.addClient(t, owner, false)
		all := &sidecar.MemberActSubject{Kind: testActClients, ClientIds: []sidecar.Id{sidecar.Id(theirs), sidecar.Id(mine)}}
		more := &sidecar.MemberActSubject{Kind: testActClients, ClientIds: []sidecar.Id{sidecar.Id(theirs), sidecar.Id(mine), sidecar.Id(another)}}
		if _, err := RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: theirs, Statement: device.sign(t, testActAbout(testActClients, theirs), nil)}, limited); err == nil || !strings.Contains(err.Error(), session.SignInAgainRequired().Error()) {
			t.Errorf("another's by a limited sign-in: %v", err)
		}
		if _, err := RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: mine}, memberSignIn); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Errorf("the Owner's by a Member: %v", err)
		}
		if code := self.act(t, signIn, all, nil); code != model.NetworkMemberActCodeNeeded {
			t.Errorf("one's own and another's: %q", code)
		}
		if code := self.act(t, signIn, more, device.sign(t, all, nil)); code != model.NetworkMemberActCodeOther {
			t.Errorf("one more than was signed: %q", code)
		}
		if !self.clientActive(t, theirs) || !self.clientActive(t, mine) || !self.clientActive(t, another) {
			t.Fatal("a refused removal removed a device")
		}
		statement := device.sign(t, all, nil)
		for range 2 {
			if code := self.act(t, signIn, all, statement); code != "" || self.clientActive(t, theirs) || self.clientActive(t, mine) || !self.clientActive(t, another) {
				t.Errorf("the signed removal: %q", code)
			}
		}

		_, userId, personal := testSwitchPersonalNetwork(t, self.ctx, fmt.Sprintf("alone-%s", strings.ToLower(server.NewId().String()[:8])))
		clientId := server.NewId()
		model.Testing_CreateDevice(self.ctx, personal.ByJwt.NetworkId, server.NewId(), clientId, "alone", "test")
		if result, err := RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: clientId}, personal); err != nil || result.Error != nil || self.clientActive(t, clientId) {
			t.Errorf("a network of %s alone: %+v %v", userId, result, err)
		}
	})
}
