//go:build sidecar_pending

package model

// Who counts as let in where a store of the network's own holds the log (sidecar_let_in_model.go), on Postgres: a team
// whose plan ended, its devices each with an identity of its own, judged on both ways to end somebody else's access, a
// signed removal of a device and a member act.

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A team whose log is at home, with people whose devices signed up while it was paid for.
type testLetInTeam struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	now       time.Time
	members   map[server.Id]*NetworkMember
}

func newTestLetInTeam(t testing.TB) *testLetInTeam {
	t.Helper()
	ctx := t.Context()
	networkId, _ := newTestSignInTeam(t, ctx, false)
	payTestTeam(t, ctx, networkId)
	newTestRemoveSignedNetwork(t, ctx, networkId)
	t.Cleanup(Testing_SetNetworkMemberActLog(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, bool, error) {
		return nil, true, nil
	}))
	return &testLetInTeam{t: t, ctx: ctx, networkId: networkId, now: server.NowUtc(), members: map[server.Id]*NetworkMember{}}
}

func (self *testLetInTeam) person(role NetworkMemberRole) (*NetworkMember, *session.ClientSession) {
	self.t.Helper()
	member, signIn := newTestTeamPerson(self.t, self.ctx, self.networkId, role)
	self.members[member.UserId] = member
	return member, signIn
}

func (self *testLetInTeam) device(signIn *session.ClientSession) *testRemoveSignedDevice {
	self.t.Helper()
	return newTestRemoveSignedDevice(self.t, self.ctx, signIn, false)
}

// What api answers of letIn, sent by device at now.
func (self *testLetInTeam) post(device *testRemoveSignedDevice, letIn *SidecarLetInArgs, now time.Time) SidecarLetInRefusal {
	self.t.Helper()
	refusal, err := PostSidecarLetIn(letIn, device.session, now)
	if err != nil {
		self.t.Fatal(err)
	}
	return refusal
}

func (self *testLetInTeam) mustPost(device *testRemoveSignedDevice, letIn *SidecarLetInArgs) {
	self.t.Helper()
	if refusal := self.post(device, letIn, self.now); refusal != "" {
		self.t.Fatalf("not taken: %s", refusal)
	}
}

// signer's admission of device as the member's.
func (self *testLetInTeam) admission(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, member *NetworkMember, capabilities uint32) []byte {
	self.t.Helper()
	return testRemoveSignedSign(self.t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SIDECAR_ADMIT, self.admit(device, member, capabilities))
}

// admission as signer signed it at position at of the log.
func (self *testLetInTeam) admissionAt(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, member *NetworkMember, capabilities uint32, at uint64) []byte {
	self.t.Helper()
	admit := self.admit(device, member, capabilities)
	admit.Header.At = &bridge.AuthPin{Version: at, Chain: make([]byte, 32)}
	return testRemoveSignedSign(self.t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit)
}

func (self *testLetInTeam) admit(device *testRemoveSignedDevice, member *NetworkMember, capabilities uint32) *protocol.SidecarAdmit {
	return &protocol.SidecarAdmit{
		Header: testRemoveSignedHeader(self.t, self.networkId), NetworkId: self.networkId.Bytes(), SidecarId: device.sidecarId.Bytes(),
		IdentityPublicKey: device.identityKey.PublicKey(), IdentityAlg: SidecarIdentityAlgDouble, MemberId: member.MemberId.Bytes(), Capabilities: capabilities,
	}
}

// device's registration of key for itself.
func (self *testLetInTeam) registers(device *testRemoveSignedDevice, member *NetworkMember, key *sidecartest.FixturePresenceKey) []byte {
	self.t.Helper()
	body, err := key.RegisterBody(&protocol.KeyRegister{
		Header: testRemoveSignedHeader(self.t, self.networkId), MemberId: member.MemberId.Bytes(), NotAfter: self.now.Add(30 * 24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	return testRemoveSignedSignBody(self.t, device.sidecarId, device.identityKey, bridge.SignedType_SIGNED_KEY_REGISTER, body)
}

// signedBytes with key's confirmation, none for nil.
func testConfirmedBy(t testing.TB, key *sidecartest.FixturePresenceKey, purpose string, signedBytes []byte) []byte {
	t.Helper()
	if key == nil {
		return signedBytes
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(signedBytes, signed); err != nil {
		t.Fatal(err)
	}
	if err := key.Countersign(signed.GetSignerId(), []*sidecartest.FixturePresenceStatement{{Purpose: purpose, Signed: signed}}); err != nil {
		t.Fatal(err)
	}
	confirmed, err := proto.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	return confirmed
}

// The refusals of both ways to end somebody else's access that device tries for its person, confirmed by key: a member act
// about about, and a signed removal of subject, "" for one that is taken.
func (self *testLetInTeam) ends(device *testRemoveSignedDevice, key *sidecartest.FixturePresenceKey, about *NetworkMember, subject *testRemoveSignedDevice) (act string, remove string) {
	self.t.Helper()
	body, err := proto.Marshal(&protocol.MemberAct{
		NetworkId: self.networkId.Bytes(), SidecarId: device.sidecarId.Bytes(), Kind: protocol.MemberActKind_MEMBER_ACT_KIND_SUSPEND,
		MemberId: about.MemberId.Bytes(), Nonce: server.NewId().Bytes(), NotAfterMs: self.now.Add(5 * time.Minute).UnixMilli(),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	statement, err := proto.Marshal(&bridge.Signed{
		Type: uint32(bridge.SignedType_SIGNED_MEMBER_ACT), Body: body, SignerId: device.sidecarId.Bytes(),
		Signature: device.identityKey.Sign(sidecar.MemberActPurpose, bridge.SignedType_SIGNED_MEMBER_ACT, body),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	checked := CheckNetworkMemberAct(self.ctx, self.members[device.byJwt.UserId], &sidecar.MemberActSubject{
		Kind: protocol.MemberActKind_MEMBER_ACT_KIND_SUSPEND, MemberId: sidecar.Id(about.MemberId),
	}, testConfirmedBy(self.t, key, sidecar.MemberActPurpose, statement), self.now)
	if checked.refusal != nil {
		act = checked.refusal.Code
	}
	revoke := device.sidecarRevoke(self.t, self.networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED)
	result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: testConfirmedBy(self.t, key, bridge.SignedPurposeAuthority, revoke)}, device.session)
	if err != nil {
		self.t.Fatal(err)
	}
	if result.Error != nil {
		remove = result.Error.Code
	}
	clientActive, identityActive := subject.standing(self.t, self.ctx)
	if clientActive != (remove != "") || identityActive != (remove != "") {
		self.t.Errorf("the removal answered %q, and the device's client is active %t, its identity %t", remove, clientActive, identityActive)
	}
	return act, remove
}

func (self *testLetInTeam) wantEnds(name string, device *testRemoveSignedDevice, key *sidecartest.FixturePresenceKey, about *NetworkMember, subject *testRemoveSignedDevice, wantAct string, wantRemove string) {
	self.t.Helper()
	if act, remove := self.ends(device, key, about, subject); act != wantAct || remove != wantRemove {
		self.t.Errorf("%s: a member act %q, want %q; a removal %q, want %q", name, act, wantAct, remove, wantRemove)
	}
}

// Whoever has the Owner's sign-in can sign a device or a browser up with it, with a passkey of its own, and none of them
// ends anybody else's access: not at once, not after weeks, not by saying that it stands or that one let another in. The
// Owner's own device, which began the team, does. So does the one that it let in.
func TestADeviceOfAStolenSignInEndsNobodysAccess(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, phone := self.device(ownerSignIn), self.device(ownerSignIn)
		thief, browser := self.device(ownerSignIn), self.device(ownerSignIn)
		first, second := self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)

		if refusal := self.post(first, &SidecarLetInArgs{Stands: true, Began: true}, self.now); refusal != SidecarLetInWait {
			t.Errorf("a member's device before the first: %q", refusal)
		}
		if refusal := self.post(phone, &SidecarLetInArgs{Stands: true}, self.now); refusal != SidecarLetInWait {
			t.Errorf("the Owner's second device before the first: %q", refusal)
		}
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		// a repeat does nothing
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Browser: true})
		letsPhone := self.admission(laptop, phone, owner, 0)
		later := self.now.Add(60 * 24 * time.Hour)
		passkey := sidecartest.NewFixturePresenceKey("a thief's passkey", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
		passkey.Origin = sidecartest.FixturePresenceKeyOrigin
		for _, device := range []*testRemoveSignedDevice{thief, browser} {
			for _, test := range []struct {
				name string
				sent *SidecarLetInArgs
				at   time.Time
				want SidecarLetInRefusal
			}{
				{"it stands", &SidecarLetInArgs{Stands: true, Browser: device == browser}, self.now, SidecarLetInWait},
				{"it began the team", &SidecarLetInArgs{Stands: true, Began: true}, self.now, SidecarLetInWait},
				{"it stands, weeks later", &SidecarLetInArgs{Stands: true, Browser: device == browser}, later, SidecarLetInWait},
				{"it lets itself in", &SidecarLetInArgs{Signed: self.admission(device, device, owner, 0)}, self.now, SidecarLetInNotLetIn},
				{"it lets its other in", &SidecarLetInArgs{Signed: self.admission(device, phone, owner, 0)}, self.now, SidecarLetInNotLetIn},
				{"what the laptop signed", &SidecarLetInArgs{Signed: letsPhone}, self.now, SidecarLetInNotLetIn},
				{"its passkey", &SidecarLetInArgs{Signed: self.registers(device, owner, passkey)}, self.now, SidecarLetInNotLetIn},
				{"nothing", &SidecarLetInArgs{}, self.now, SidecarLetInInvalid},
				{"both at once", &SidecarLetInArgs{Signed: letsPhone, Stands: true}, self.now, SidecarLetInInvalid},
				{"it began the team and doesn't stand", &SidecarLetInArgs{Signed: letsPhone, Began: true}, self.now, SidecarLetInInvalid},
			} {
				if refusal := self.post(device, test.sent, test.at); refusal != test.want {
					t.Errorf("%s: %q, want %q", test.name, refusal, test.want)
				}
			}
			self.wantEnds("a stolen sign-in's device", device, nil, member, first, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
			self.wantEnds("with its own passkey", device, passkey, member, first, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
			requireRemoveSignedRefused(t, "the whole member", &RemoveNetworkClientArgs{Signed: device.memberRevoke(t, self.networkId, member.MemberId)}, device.session, RemoveClientSignedCodeNotLetIn)
		}
		if refusal := self.post(laptop, &SidecarLetInArgs{Signed: self.admission(thief, phone, owner, 0)}, self.now); refusal != SidecarLetInInvalid {
			t.Errorf("the thief's statement from the laptop: %q", refusal)
		}

		self.wantEnds("the Owner's device", laptop, nil, member, first, "", "")
		self.wantEnds("one that nobody handed in yet", phone, nil, member, second, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: letsPhone})
		self.wantEnds("the one that the laptop let in", phone, nil, member, second, "", "")
	})
}

// A device counts by itself once its person has had no other that counts for 7 days, and it signed up as long ago: when all
// of theirs are lost, and when recovery words let it in, which no other device can say. While one stands it never does.
func TestADeviceCountsByItselfAWeekAfterThePersonsLastOther(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		_, ownerSignIn := self.person(NetworkMemberRoleOwner)
		admin, adminSignIn := self.person(NetworkMemberRoleAdmin)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		began, laptop, back := self.device(ownerSignIn), self.device(adminSignIn), self.device(adminSignIn)
		first, second := self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(began, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(began, &SidecarLetInArgs{Signed: self.admission(began, laptop, admin, 0)})

		stands := &SidecarLetInArgs{Stands: true}
		if refusal := self.post(back, stands, self.now.Add(30*24*time.Hour)); refusal != SidecarLetInWait {
			t.Errorf("while their laptop stands: %q", refusal)
		}
		self.wantEnds("while their laptop stands", back, nil, member, first, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)

		// they say that the laptop is lost, which one's own devices need nobody's word for
		back.remove(t, back.sidecarRevoke(t, self.networkId, laptop.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
		for _, at := range []time.Duration{0, 6 * 24 * time.Hour} {
			if refusal := self.post(back, stands, self.now.Add(at)); refusal != SidecarLetInWait {
				t.Errorf("%s after the laptop's end: %q", at, refusal)
			}
		}
		if refusal := self.post(laptop, stands, self.now.Add(30*24*time.Hour)); refusal != SidecarLetInCallerRefused {
			t.Errorf("the lost laptop: %q", refusal)
		}
		self.wantEnds("the days after", back, nil, member, first, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
		if refusal := self.post(back, stands, self.now.Add(8*24*time.Hour)); refusal != "" {
			t.Fatalf("a week after the laptop's end: %q", refusal)
		}
		self.wantEnds("a week after", back, nil, member, first, "", "")

		// a new device of a person who never had one that counts waits from its own sign-up, and one that somebody lets in doesn't
		if refusal := self.post(second, stands, self.now.Add(6*24*time.Hour)); refusal != SidecarLetInWait {
			t.Errorf("a new device: %q", refusal)
		}
		self.mustPost(began, &SidecarLetInArgs{Signed: self.admission(began, second, member, 0)})
		self.mustPost(second, stands)
	})
}

// A device of signIn's person that came by an auth key of theirs, for maxUses uses within lifetime, and that key.
func (self *testLetInTeam) computer(signIn *session.ClientSession, maxUses int, lifetime time.Duration) (device *testRemoveSignedDevice, authKeyId server.Id) {
	self.t.Helper()
	created, err := CreateAuthKey(&CreateAuthKeyArgs{DurationSeconds: int64(lifetime / time.Second), MaxUses: maxUses}, signIn)
	if err != nil || created.Error != nil || created.AuthKeyId == nil {
		self.t.Fatalf("an auth key: %v %+v", err, created)
	}
	device = self.device(signIn)
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_client_owner SET auth_key_id = $2 WHERE client_id = $1`, device.clientId, *created.AuthKeyId))
	})
	return device, *created.AuthKeyId
}

// A computer that signed in as `ur login` does it.
func (self *testLetInTeam) login(signIn *session.ClientSession) *testRemoveSignedDevice {
	self.t.Helper()
	device, _ := self.computer(signIn, 1, 5*time.Minute)
	return device
}

// A person begins their network with `ur login` on a NAS: it counts, so our servers take its word for the laptop and the phone,
// and the laptop's for the storage that moves to it. The laptop came by such a key too, and says as well that it began the
// network, first of all: it wasn't there first.
func TestTheComputerThatBeganTheNetworkCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		nas, laptop, phone := self.login(ownerSignIn), self.login(ownerSignIn), self.device(ownerSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		began := &SidecarLetInArgs{Stands: true, Began: true}
		wantHolder := func(name string, by *testRemoveSignedDevice, holder *testRemoveSignedDevice, want string, from ...server.Id) {
			t.Helper()
			code := ""
			if refusal := by.postStorageHolder(t, by.storageHolder(t, self.networkId, holder.sidecarId, nil), from...); refusal != nil {
				code = refusal.Code
			}
			if code != want {
				t.Errorf("%s: %q, want %q", name, code, want)
			}
		}

		if refusal := self.post(laptop, began, self.now); refusal != SidecarLetInNotLetIn {
			t.Errorf("the second computer, while nobody counts: %q", refusal)
		}
		if refusal := self.post(nas, &SidecarLetInArgs{Stands: true}, self.now); refusal != SidecarLetInNotLetIn {
			t.Errorf("the first computer, which doesn't say that it began the network: %q", refusal)
		}
		self.wantLetIn("before the first says it", false, nas, laptop, phone)
		wantHolder("the first computer before it counts", nas, nas, RemoveClientSignedCodeNotLetIn)

		if refusal := self.post(nas, began, self.now); refusal != "" {
			t.Fatalf("the first computer: %q", refusal)
		}
		self.mustPost(nas, began)
		if refusal := self.post(laptop, began, self.now.Add(30*24*time.Hour)); refusal != SidecarLetInNotLetIn {
			t.Errorf("the second computer, once the first counts: %q", refusal)
		}
		self.wantLetIn("the first", true, nas)
		self.wantLetIn("the others", false, laptop, phone)
		wantHolder("the first computer", nas, nas, "")
		wantHolder("the second computer, which nobody let in", laptop, laptop, RemoveClientSignedCodeNotLetIn, nas.sidecarId)

		self.mustPost(nas, &SidecarLetInArgs{Signed: self.admission(nas, laptop, owner, 0)})
		self.mustPost(nas, &SidecarLetInArgs{Signed: self.admission(nas, phone, owner, 0)})
		self.wantLetIn("all of them", true, nas, laptop, phone)
		wantHolder("the second computer, once the first let it in", laptop, laptop, "", nas.sidecarId)
	})
}

// What a computer that came by an auth key says of itself counts only where our own rows bear it out. One that they don't
// is refused, and no wait helps it.
func TestAComputerDidntBeginTheNetworkByItsWordAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		began := &SidecarLetInArgs{Stands: true, Began: true}
		for _, c := range []struct {
			name string
			// the computer, in a team of its own whose plan hasn't ended yet, and what comes before its word once it has
			computer func(self *testLetInTeam) (computer *testRemoveSignedDevice, before func())
			want     SidecarLetInRefusal
		}{
			{name: "it was first, by the key of ur login", want: "", computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				return self.login(signIn), nil
			}},
			{name: "a key for two uses", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				computer, _ := self.computer(signIn, 2, 5*time.Minute)
				return computer, nil
			}},
			{name: "a key that lives a second longer", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				computer, _ := self.computer(signIn, 1, 5*time.Minute+time.Second)
				return computer, nil
			}},
			{name: "a key that is gone", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				computer, authKeyId := self.computer(signIn, 1, 5*time.Minute)
				return computer, func() {
					server.Tx(self.ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_auth_key WHERE auth_key_id = $1`, authKeyId))
					})
				}
			}},
			{name: "after a device that is removed", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				phone := self.device(signIn)
				return self.login(signIn), func() {
					phone.remove(self.t, phone.sidecarRevoke(self.t, self.networkId, phone.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED))
				}
			}},
			{name: "an Admin's", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleAdmin)
				return self.login(signIn), nil
			}},
			{name: "a later device counts already", want: SidecarLetInNotLetIn, computer: func(self *testLetInTeam) (*testRemoveSignedDevice, func()) {
				_, signIn := self.person(NetworkMemberRoleOwner)
				computer, phone := self.login(signIn), self.device(signIn)
				return computer, func() { self.mustPost(phone, began) }
			}},
		} {
			self := newTestLetInTeam(t)
			computer, before := c.computer(self)
			lapseTestTeam(self.ctx, self.networkId)
			if before != nil {
				before()
			}
			for _, after := range []time.Duration{0, 30 * 24 * time.Hour} {
				if refusal := self.post(computer, began, self.now.Add(after)); refusal != c.want {
					t.Errorf("%s, after %s: %q, want %q", c.name, after, refusal, c.want)
				}
			}
			self.wantLetIn(c.name, c.want == "", computer)
		}
	})
}

// A computer and an app say at the same moment that they began the network. The computer's word waits until the app's is
// in, and then it is no first one's.
func TestTwoThatSayAtOnceThatTheyBeganTheNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		_, ownerSignIn := self.person(NetworkMemberRoleOwner)
		computer, app := self.login(ownerSignIn), self.device(ownerSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		ctx, cancel := context.WithTimeout(self.ctx, time.Minute)
		defer cancel()

		type answer struct {
			refusal SidecarLetInRefusal
			err     error
		}
		answers := make(chan answer, 1)
		waited := false
		server.Tx(ctx, func(tx server.PgTx) {
			lock := "sidecar-let-in:" + self.networkId.String()
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lock))
			putSidecarLetInInTx(ctx, tx, self.networkId, app.sidecarId, app.byJwt.UserId, sidecarLetInFirst, nil, false, true, new(false), 0, self.now)
			go func() {
				refusal, err := PostSidecarLetIn(&SidecarLetInArgs{Stands: true, Began: true}, computer.session, self.now)
				answers <- answer{refusal: refusal, err: err}
			}()
			for !waited && len(answers) == 0 && ctx.Err() == nil {
				server.Raise(tx.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM pg_locks
						WHERE locktype = 'advisory' AND NOT granted AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)
					)
				`, lock).Scan(&waited))
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		select {
		case got := <-answers:
			if got.err != nil || got.refusal != SidecarLetInNotLetIn {
				t.Errorf("the computer: %q, %v", got.refusal, got.err)
			}
		case <-ctx.Done():
			t.Fatal("the computer got no answer")
		}
		if !waited {
			t.Error("the computer's word didn't wait for the app's")
		}
		self.wantLetIn("the app", true, app)
		self.wantLetIn("the computer", false, computer)
	})
}

// A server, which came by an auth key, never stops the seven days of its own person's new device, whether it began the network or
// one of theirs let it in, and neither does its end (owner decision 1634). What stops them is a device of the person's own
// sign-in, as before, and nobody's days depend on another person's devices.
func TestAServerStopsNobodysWait(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		_, ownerSignIn := self.person(NetworkMemberRoleOwner)
		admin, adminSignIn := self.person(NetworkMemberRoleAdmin)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		_, otherSignIn := self.person(NetworkMemberRoleMember)
		nas, phone := self.login(ownerSignIn), self.device(ownerSignIn)
		adminLaptop, adminServer, adminNew := self.device(adminSignIn), self.login(adminSignIn), self.device(adminSignIn)
		memberServer, memberNew := self.login(memberSignIn), self.device(memberSignIn)
		others := self.device(otherSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(nas, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(nas, &SidecarLetInArgs{Signed: self.admission(nas, adminLaptop, admin, 0)})
		self.mustPost(adminLaptop, &SidecarLetInArgs{Signed: self.admission(adminLaptop, adminServer, admin, 0)})
		self.mustPost(nas, &SidecarLetInArgs{Signed: self.admission(nas, memberServer, member, 0)})
		self.wantLetIn("before anybody waited", true, nas, adminLaptop, adminServer, memberServer)

		const day = 24 * time.Hour
		want := func(name string, device *testRemoveSignedDevice, after time.Duration, want SidecarLetInRefusal) {
			t.Helper()
			if refusal := self.post(device, &SidecarLetInArgs{Stands: true}, self.now.Add(after)); refusal != want {
				t.Errorf("%s, after %s: %q, want %q", name, after, refusal, want)
			}
		}
		for _, after := range []time.Duration{0, 6 * day} {
			want("the Owner's phone beside the NAS", phone, after, SidecarLetInWait)
			want("one with no device but this", others, after, SidecarLetInWait)
		}
		want("the Owner's phone beside the NAS", phone, 8*day, "")
		want("one with no device but this", others, 8*day, "")

		// the laptop of the Admin's own sign-in stops their new device for as long as it stands, and seven days more
		want("the Admin's new device beside the laptop", adminNew, 30*day, SidecarLetInWait)
		adminNew.remove(t, adminNew.sidecarRevoke(t, self.networkId, adminLaptop.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
		want("the Admin's new device after the laptop's end", adminNew, 6*day, SidecarLetInWait)
		want("the Admin's new device after the laptop's end", adminNew, 8*day, "")

		// the member's new device signed up long ago, and their server ends today
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE sidecar_identity SET create_time = $2 WHERE sidecar_id = $1`, memberNew.sidecarId, self.now.Add(-30*day)))
		})
		memberNew.remove(t, memberNew.sidecarRevoke(t, self.networkId, memberServer.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST))
		want("the member's new device after their server's end", memberNew, day, "")
	})
}

// The Owner removes somebody else's device as before: one touch where their device has a key, none where it has none, and in
// a browser always the passkey that ur.io's key origin asked for. No other key does, nor one that was given back.
func TestALetInDeviceConfirmsARemovalWithItsOwnKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, browser, phone := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		theirs := []*testRemoveSignedDevice{}
		for range 4 {
			theirs = append(theirs, self.device(memberSignIn))
		}
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, browser, owner, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_BROWSER))})

		self.wantEnds("a computer with no key", laptop, nil, member, theirs[0], "", "")
		self.wantEnds("a browser with no passkey", browser, nil, member, theirs[1], NetworkMemberActCodePresence, RemoveClientSignedCodePresence)

		chip := sidecartest.NewFixturePresenceKey("the laptop's key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		passkey := sidecartest.NewFixturePresenceKey("the browser's passkey", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
		if refusal := self.post(browser, &SidecarLetInArgs{Signed: self.registers(browser, owner, passkey)}, self.now); refusal != SidecarLetInInvalid {
			t.Errorf("a passkey that the page made: %q", refusal)
		}
		passkey.Origin = sidecartest.FixturePresenceKeyOrigin
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.registers(laptop, owner, chip)})
		self.mustPost(browser, &SidecarLetInArgs{Signed: self.registers(browser, owner, passkey)})
		other := sidecartest.NewFixturePresenceKey("somebody's key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		if refusal := self.post(laptop, &SidecarLetInArgs{Signed: self.registers(laptop, owner, other)}, self.now); refusal != SidecarLetInPresence {
			t.Errorf("a second key with no confirmation by the first: %q", refusal)
		}
		if refusal := self.post(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, phone, owner, 0)}, self.now); refusal != SidecarLetInPresence {
			t.Errorf("a device let in with no confirmation: %q", refusal)
		}

		for _, key := range []*sidecartest.FixturePresenceKey{nil, other, passkey} {
			self.wantEnds("the laptop with no key of its own", laptop, key, member, theirs[1], NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
		}
		self.wantEnds("the laptop's own key", laptop, chip, member, theirs[1], "", "")
		passkey.Origin = sidecartest.FixturePresenceOrigin
		self.wantEnds("the passkey, asked for by the page", browser, passkey, member, theirs[2], NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
		passkey.Origin = sidecartest.FixturePresenceKeyOrigin
		self.wantEnds("the passkey", browser, passkey, member, theirs[2], "", "")

		revoke := testRemoveSignedSign(t, laptop.sidecarId, laptop.identityKey, bridge.SignedType_SIGNED_KEY_REVOKE, &protocol.KeyRevoke{Header: testRemoveSignedHeader(t, self.networkId), KeyId: passkey.KeyId})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: testConfirmedBy(t, chip, bridge.SignedPurposeAuthority, revoke)})
		self.wantEnds("a passkey that was given back", browser, passkey, member, theirs[3], NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
		if refusal := self.post(browser, &SidecarLetInArgs{Signed: self.registers(browser, owner, passkey)}, self.now); refusal != "" {
			t.Errorf("the same one again: %q", refusal)
		}
		self.wantEnds("and handed in again", browser, passkey, member, theirs[3], NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
	})
}

// People let their own devices in, Owners and Admins anybody's, and IT admins anybody's but an Owner's or Admin's, as in the
// log. A device that isn't the person's whom the statement names is let in by nobody, nor one with another identity key.
func TestWhoLetsADeviceIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		admin, adminSignIn := self.person(NetworkMemberRoleAdmin)
		itAdmin, itAdminSignIn := self.person(NetworkMemberRoleItAdmin)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		began, ownersNew := self.device(ownerSignIn), self.device(ownerSignIn)
		admins, adminsNew := self.device(adminSignIn), self.device(adminSignIn)
		itAdmins := self.device(itAdminSignIn)
		members, membersNew, membersNext, third := self.device(memberSignIn), self.device(memberSignIn), self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(began, &SidecarLetInArgs{Stands: true, Began: true})
		for _, let := range []struct {
			device *testRemoveSignedDevice
			member *NetworkMember
		}{{admins, admin}, {itAdmins, itAdmin}, {members, member}} {
			self.mustPost(began, &SidecarLetInArgs{Signed: self.admission(began, let.device, let.member, 0)})
		}
		otherKey := *membersNext
		otherKey.identityKey = members.identityKey
		for _, test := range []struct {
			name   string
			signer *testRemoveSignedDevice
			device *testRemoveSignedDevice
			member *NetworkMember
			want   SidecarLetInRefusal
		}{
			{"a Member's of an Admin", members, adminsNew, admin, SidecarLetInForbidden},
			{"an IT admin's of an Owner", itAdmins, ownersNew, owner, SidecarLetInForbidden},
			{"an IT admin's of an Admin", itAdmins, adminsNew, admin, SidecarLetInForbidden},
			{"a device in another person's name", began, membersNext, admin, SidecarLetInNoSubject},
			{"another identity key", began, &otherKey, member, SidecarLetInNoSubject},
			{"a Member's own", members, membersNew, member, ""},
			{"an IT admin's of a Member", itAdmins, membersNext, member, ""},
			{"an Admin's of an Owner", admins, ownersNew, owner, ""},
			{"an Owner's of an Admin", began, adminsNew, admin, ""},
		} {
			if refusal := self.post(test.signer, &SidecarLetInArgs{Signed: self.admission(test.signer, test.device, test.member, 0)}, self.now); refusal != test.want {
				t.Errorf("%s: %q, want %q", test.name, refusal, test.want)
			}
		}
		// what the team agreed on counts from each who signed it
		proposal := admins.proposal(t, self.networkId, bridge.SignedType_SIGNED_SIDECAR_ADMIT, self.admit(third, member, 0))
		proposalId, err := sidecar.ProposalId(proposal)
		if err != nil {
			t.Fatal(err)
		}
		cosign := testRemoveSignedSign(t, began.sidecarId, began.identityKey, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{
			Header: testRemoveSignedHeader(t, self.networkId), ProposalId: proposalId[:],
		})
		if refusal := self.post(began, &SidecarLetInArgs{Signed: cosign}, self.now); refusal != SidecarLetInInvalid {
			t.Errorf("a cosign with no proposal: %q", refusal)
		}
		self.mustPost(began, &SidecarLetInArgs{Signed: cosign, Proposal: proposal})
		self.mustPost(admins, &SidecarLetInArgs{Signed: proposal})
		if device, userId := self.letIn(third); device == nil || userId != member.UserId {
			t.Errorf("the device of a proposal: %+v of %s", device, userId)
		}

		// one that was removed says nothing more, and one that it let in goes on
		began.remove(t, began.sidecarRevoke(t, self.networkId, members.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED))
		if device, _ := self.letIn(members); device != nil {
			t.Error("a removed device counts")
		}
		if refusal := self.post(members, &SidecarLetInArgs{Signed: self.admission(members, membersNext, member, 0)}, self.now); refusal != SidecarLetInCallerRefused {
			t.Errorf("a removed device's word: %q", refusal)
		}
		if device, _ := self.letIn(membersNew); device == nil {
			t.Error("the device that a removed one let in counts no more")
		}
	})
}

// signer's removal of device as compromised, signed at position at of the log.
func (self *testLetInTeam) compromise(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, at uint64) []byte {
	self.t.Helper()
	header := testRemoveSignedHeader(self.t, self.networkId)
	header.At = &bridge.AuthPin{Version: at, Chain: make([]byte, 32)}
	return testRemoveSignedSign(self.t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		Header: header, SidecarId: device.sidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE, SinceN: 2,
	})
}

// signer's confirmation of device, signed at position at of the log.
func (self *testLetInTeam) confirm(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, at uint64) []byte {
	self.t.Helper()
	header := testRemoveSignedHeader(self.t, self.networkId)
	header.At = &bridge.AuthPin{Version: at, Chain: make([]byte, 32)}
	return testRemoveSignedSign(self.t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_ADMISSION_CONFIRM, &protocol.AdmissionConfirm{
		Header: header, SidecarId: device.sidecarId.Bytes(),
	})
}

// The devices of a cascade, none of them a browser.
func testCascade(parks []*testRemoveSignedDevice, stands ...*testRemoveSignedDevice) *sidecar.LetInCascade {
	cascade := &sidecar.LetInCascade{}
	for _, device := range parks {
		cascade.Parks = append(cascade.Parks, sidecar.LetInParked{SidecarId: sidecar.Id(device.sidecarId)})
	}
	for _, device := range stands {
		cascade.Stands = append(cascade.Stands, sidecar.Id(device.sidecarId))
	}
	return cascade
}

func (self *testLetInTeam) wantLetIn(name string, want bool, devices ...*testRemoveSignedDevice) {
	self.t.Helper()
	for i, device := range devices {
		if letIn, _ := self.letIn(device); (letIn != nil) != want {
			self.t.Errorf("%s: device %d counts: %t", name, i, letIn != nil)
		}
	}
}

// An Admin's computer was open to a thief, who let a device of theirs in from it, which let in another that the team's log
// never held. Once the Owner removes the computer as compromised none of these ends anybody's access or lets anybody in,
// however long they wait, and what the Admin let in before goes on. A lift that was signed later brings one back, an older
// one doesn't, and the removal handed in again changes nothing.
func TestWhatACompromiseParksCountsNoMore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		_, ownerSignIn := self.person(NetworkMemberRoleOwner)
		admin, adminSignIn := self.person(NetworkMemberRoleAdmin)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		began := self.device(ownerSignIn)
		computer, phone, thief, hidden, unheard, third := self.device(adminSignIn), self.device(adminSignIn), self.device(adminSignIn), self.device(adminSignIn), self.device(adminSignIn), self.device(adminSignIn)
		theirs := []*testRemoveSignedDevice{}
		for range 4 {
			theirs = append(theirs, self.device(memberSignIn))
		}
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(began, &SidecarLetInArgs{Stands: true, Began: true})
		for _, let := range []struct{ signer, device *testRemoveSignedDevice }{{began, computer}, {computer, phone}, {computer, thief}, {thief, hidden}} {
			self.mustPost(let.signer, &SidecarLetInArgs{Signed: self.admission(let.signer, let.device, admin, 0)})
		}
		// it confirms the other at a position that the log doesn't have yet
		self.mustPost(thief, &SidecarLetInArgs{Signed: self.confirm(thief, hidden, 1<<40)})
		chip := sidecartest.NewFixturePresenceKey("the thief's key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		self.mustPost(thief, &SidecarLetInArgs{Signed: self.registers(thief, admin, chip)})
		self.wantEnds("the thief's before the removal", thief, chip, member, theirs[0], "", "")

		removal, cascade := self.compromise(began, computer, 10), testCascade([]*testRemoveSignedDevice{thief, unheard}, phone)
		result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: removal, Cascade: cascade}, began.session)
		if err != nil || result.Error != nil {
			t.Fatalf("the removal: %+v %v", result, err)
		}
		self.wantLetIn("let in before", true, began, phone)
		self.wantLetIn("parked", false, computer, thief, hidden, unheard)
		later := self.now.Add(60 * 24 * time.Hour)
		for _, device := range []*testRemoveSignedDevice{thief, hidden, unheard} {
			self.wantEnds("a parked one", device, chip, member, theirs[1], NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
			for _, sent := range []*SidecarLetInArgs{
				{Stands: true}, {Stands: true, Began: true}, {Signed: self.admission(device, third, admin, 0)}, {Signed: self.confirm(device, thief, 1<<40)},
			} {
				if refusal := self.post(device, sent, later); refusal != SidecarLetInNotLetIn {
					t.Errorf("a parked one says %+v: %q", sent, refusal)
				}
			}
		}
		// whoever let it in says so again
		self.mustPost(began, &SidecarLetInArgs{Signed: self.admission(began, thief, admin, 0)})
		self.mustPost(began, &SidecarLetInArgs{Signed: self.confirm(began, thief, 10)})
		self.wantLetIn("a confirmation from before the removal", false, thief)

		self.mustPost(began, &SidecarLetInArgs{Signed: self.confirm(began, thief, 11)})
		self.mustPost(began, &SidecarLetInArgs{Signed: removal, Cascade: cascade})
		self.wantLetIn("lifted, and the removal handed in again", true, thief, phone)
		self.wantLetIn("not lifted", false, hidden, unheard)
		if device, _ := self.letIn(thief); device == nil || len(device.Keys) != 0 {
			t.Errorf("the keys of a park: %+v", device)
		}
		self.wantEnds("a lifted one", thief, nil, member, theirs[1], "", "")
		self.mustPost(thief, &SidecarLetInArgs{Signed: self.registers(thief, admin, chip)})
		self.wantEnds("with its key handed in again", thief, chip, member, theirs[2], "", "")

		// the lift comes before the removal that it lifts
		self.mustPost(began, &SidecarLetInArgs{Signed: self.confirm(began, phone, 21)})
		self.mustPost(began, &SidecarLetInArgs{Signed: self.compromise(began, computer, 20), Cascade: testCascade([]*testRemoveSignedDevice{phone, thief})})
		self.wantLetIn("lifted already", true, phone)
		self.wantLetIn("parked again", false, thief)
	})
}

// A stolen device counts no more from the statement that it is compromised on, also where api hasn't ended it yet, as when
// the signer came by an auth key and api takes no removal of it. So it can't take what it let in out of the park again. The
// word of a person who has no say over a device ends nothing.
func TestACompromisedDeviceCountsNoMoreBeforeItsRemoval(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, phone, thief, members := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, phone, owner, 0)})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, members, member, 0)})
		self.mustPost(phone, &SidecarLetInArgs{Signed: self.admission(phone, thief, owner, 0)})
		self.mustPost(members, &SidecarLetInArgs{Signed: self.compromise(members, laptop, 4), Cascade: testCascade(nil)})
		self.wantLetIn("a Member says that the Owner's is compromised", true, laptop, phone, thief, members)

		removal := self.compromise(laptop, phone, 5)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: removal, Cascade: testCascade(nil)})
		self.wantLetIn("the stolen one, and what it let in", false, phone, thief)
		for _, sent := range []*SidecarLetInArgs{
			{Stands: true}, {Signed: self.confirm(phone, thief, 1<<40)}, {Signed: self.compromise(phone, laptop, 1<<40), Cascade: testCascade(nil)},
		} {
			if refusal := self.post(phone, sent, self.now.Add(60*24*time.Hour)); refusal != SidecarLetInNotLetIn {
				t.Errorf("the stolen one says %+v: %q", sent, refusal)
			}
		}
		self.wantLetIn("after what the stolen one says", false, phone, thief)
		self.wantLetIn("the others", true, laptop, members)

		if result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: removal, Cascade: testCascade(nil)}, laptop.session); err != nil || result.Error != nil {
			t.Fatalf("the removal after it: %+v %v", result, err)
		}
		self.wantLetIn("removed", false, phone, thief)
	})
}

// A NAS that signed in with ur login removes the stolen phone as compromised. api takes no removal of another device from a
// computer that came by an auth key, so the phone's client and identity go on there, and the network's log alone, whose word
// the NAS hands in, says that the phone is out. From then on it ends nobody's access, lets nobody in and serves no program
// page of its person's, however long it waits and whoever hands in again that it was let in before.
func TestADeviceThatTheLogRemovedAsCompromisedCountsNoMore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		nas := self.login(ownerSignIn)
		phone, tablet, thiefs := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		members, first, second := self.device(memberSignIn), self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(nas, &SidecarLetInArgs{Stands: true, Began: true})
		letsPhone := &SidecarLetInArgs{Signed: self.admission(nas, phone, owner, 0)}
		self.mustPost(nas, letsPhone)
		self.mustPost(nas, &SidecarLetInArgs{Signed: self.admission(nas, members, member, 0)})
		self.mustPost(phone, &SidecarLetInArgs{Signed: self.admission(phone, tablet, owner, 0)})
		chip := sidecartest.NewFixturePresenceKey("the phone's key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		self.mustPost(phone, &SidecarLetInArgs{Signed: self.registers(phone, owner, chip)})

		// nobody but its own person, or who may remove it, says it of the phone
		self.mustPost(members, &SidecarLetInArgs{Signed: self.compromise(members, phone, 4), Cascade: testCascade(nil)})
		self.wantLetIn("named by a Member", true, nas, phone, tablet)
		self.wantServe("named by a Member", map[*testRemoveSignedDevice]*NetworkMember{nas: owner, phone: owner, tablet: owner})
		self.wantEnds("the phone before its removal", phone, chip, member, first, "", "")

		// the log holds the tablet as standing on
		removal := self.compromise(nas, phone, 5)
		cascade := testCascade(nil, tablet)
		requireRemoveSignedRefused(t, "the NAS's removal", &RemoveNetworkClientArgs{Signed: removal, Cascade: cascade}, nas.session, RemoveClientSignedCodeCallerAuthKey)
		self.mustPost(nas, &SidecarLetInArgs{Signed: removal, Cascade: cascade})
		if clientActive, identityActive := phone.standing(t, self.ctx); !clientActive || !identityActive {
			t.Fatalf("the phone's client is active %t and its identity %t, and this test is about one that api didn't end", clientActive, identityActive)
		}
		for _, again := range []string{"removed by the log", "with the old admission handed in again"} {
			self.wantLetIn(again, false, phone)
			self.wantLetIn(again, true, nas, tablet)
			self.wantServe(again, map[*testRemoveSignedDevice]*NetworkMember{nas: owner, tablet: owner})
			self.wantEnds(again, phone, chip, member, second, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
			for _, sent := range []*SidecarLetInArgs{
				{Stands: true}, {Stands: true, Began: true}, {Signed: self.admission(phone, thiefs, owner, 0)}, {Signed: self.confirm(phone, phone, 1<<40)},
			} {
				if refusal := self.post(phone, sent, self.now.Add(60*24*time.Hour)); refusal != SidecarLetInNotLetIn {
					t.Errorf("%s, the phone says %+v: %q", again, sent, refusal)
				}
			}
			self.mustPost(nas, letsPhone)
		}
	})
}

// Only a device that counts, whose key confirmed, stops others from counting, and only those that its person has a say
// over: whoever has a stolen sign-in can't make the person's devices count for nothing without the person seeing it.
func TestWhoParksADevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		itAdmin, itAdminSignIn := self.person(NetworkMemberRoleItAdmin)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, phone, tablet, thief, thiefsOther := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		itAdmins, itAdminsLost := self.device(itAdminSignIn), self.device(itAdminSignIn)
		members, membersLost := self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		for _, let := range []struct {
			device *testRemoveSignedDevice
			member *NetworkMember
		}{{phone, owner}, {tablet, owner}, {itAdmins, itAdmin}, {itAdminsLost, itAdmin}, {members, member}, {membersLost, member}} {
			self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, let.device, let.member, 0)})
		}
		all := testCascade([]*testRemoveSignedDevice{laptop, phone, members})
		remove := func(name string, device *testRemoveSignedDevice, signed []byte) {
			t.Helper()
			result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signed, Cascade: all}, device.session)
			if err != nil || result.Error != nil {
				t.Fatalf("%s: %+v %v", name, result, err)
			}
		}
		remove("a stolen sign-in's own", thief, self.compromise(thief, thiefsOther, 10))
		if refusal := self.post(thief, &SidecarLetInArgs{Signed: self.compromise(thief, tablet, 10), Cascade: all}, self.now); refusal != SidecarLetInNotLetIn {
			t.Errorf("handed in by a stolen sign-in's: %q", refusal)
		}
		self.wantLetIn("named by a stolen sign-in's device", true, laptop, phone, members)
		remove("a Member's own", members, self.compromise(members, membersLost, 10))
		remove("an IT admin's own", itAdmins, self.compromise(itAdmins, itAdminsLost, 10))
		self.wantLetIn("an Owner's, named by a Member and an IT admin", true, laptop, phone)
		self.wantLetIn("a Member's, named by an IT admin", false, members)

		chip := sidecartest.NewFixturePresenceKey("the laptop's key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.registers(laptop, owner, chip)})
		unconfirmed := self.compromise(laptop, tablet, 12)
		remove("the laptop's own, unconfirmed", laptop, unconfirmed)
		self.wantLetIn("named without the laptop's key", true, phone)
		if refusal := self.post(laptop, &SidecarLetInArgs{Signed: unconfirmed, Cascade: all}, self.now); refusal != SidecarLetInPresence {
			t.Errorf("handed in without the laptop's key: %q", refusal)
		}
		self.mustPost(laptop, &SidecarLetInArgs{Signed: testConfirmedBy(t, chip, bridge.SignedPurposeAuthority, unconfirmed), Cascade: all})
		self.wantLetIn("named with it", false, phone)
		self.wantLetIn("the signer itself", true, laptop)
		for name, sent := range map[string]*SidecarLetInArgs{
			"a cascade alone":          {Cascade: all},
			"beside that it stands":    {Stands: true, Cascade: all},
			"beside a removal as lost": {Signed: testConfirmedBy(t, chip, bridge.SignedPurposeAuthority, laptop.sidecarRevoke(t, self.networkId, phone.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)), Cascade: all},
		} {
			if refusal := self.post(laptop, sent, self.now); refusal != SidecarLetInInvalid {
				t.Errorf("%s: %q", name, refusal)
			}
		}
	})
}

func (self *testLetInTeam) letIn(device *testRemoveSignedDevice) (letIn *sidecar.LetInDevice, userId server.Id) {
	server.Db(self.ctx, func(conn server.PgConn) {
		letIn, userId = getSidecarLetInDeviceInTx(self.ctx, conn, self.networkId, device.sidecarId)
	})
	return
}

// Who stood in the log that api held counts from the moment it moves home, with the keys that it had there, and nobody else
// does: also nobody who says then that they began the team. What is asked of api alone, while it holds the log, isn't kept.
func TestTheLogsDevicesCountWhenItMovesHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		stood, browser, thief, theirs := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(memberSignIn)
		parked, earlier, paired := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		if _, err := AdvanceNetworkAclHead(self.ctx, self.networkId, 3, make([]byte, 32), false); err != nil {
			t.Fatal(err)
		}
		if refusal := self.post(stood, &SidecarLetInArgs{Stands: true}, self.now); refusal != SidecarLetInNotLocal {
			t.Errorf("while api holds the log: %q", refusal)
		}

		chip := sidecartest.NewFixturePresenceKey("moved key", bridge.KeyAlg_KEY_ALG_ECDSA_P256_SHA256)
		row := chip.KeyRow(owner.MemberId.Bytes(), stood.sidecarId.Bytes(), 1)
		row.NotAfter = self.now.Add(24 * time.Hour).UnixMilli()
		lapseTestTeam(self.ctx, self.networkId)
		testingLogMoved(t, self.ctx, self.networkId)
		seed := func(at uint64, seeds ...*sidecarLetInSeed) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				seedSidecarLetInsInTx(self.ctx, tx, self.networkId, seeds, at, self.now)
			})
		}
		// a device that api has no row of is none
		seed(5, &sidecarLetInSeed{sidecarId: stood.sidecarId, consented: true, keys: []*bridge.KeyRow{row}}, &sidecarLetInSeed{sidecarId: browser.sidecarId, browser: true},
			&sidecarLetInSeed{sidecarId: server.NewId()}, &sidecarLetInSeed{sidecarId: earlier.sidecarId})
		self.wantLetIn("stood in the log", true, stood, browser, earlier)
		self.wantServe("the log named one as its person's own", map[*testRemoveSignedDevice]*NetworkMember{stood: owner})
		if refusal := self.post(thief, &SidecarLetInArgs{Stands: true, Began: true}, self.now.Add(30*24*time.Hour)); refusal != SidecarLetInWait {
			t.Errorf("the thief says that they began the team: %q", refusal)
		}
		self.wantEnds("a thief's", thief, nil, member, theirs, NetworkMemberActCodeDevice, RemoveClientSignedCodeNotLetIn)
		self.wantEnds("a browser with no passkey", browser, nil, member, theirs, NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
		self.wantEnds("one with a key, unconfirmed", stood, nil, member, theirs, NetworkMemberActCodePresence, RemoveClientSignedCodePresence)
		self.wantEnds("one that stood", stood, chip, member, theirs, "", "")

		// it was api's again and the key was gone there when it came home
		seed(9, &sidecarLetInSeed{sidecarId: stood.sidecarId, consented: true}, &sidecarLetInSeed{sidecarId: parked.sidecarId, parked: true}, &sidecarLetInSeed{sidecarId: browser.sidecarId, parked: true},
			&sidecarLetInSeed{sidecarId: paired.sidecarId, parked: true, limited: true})
		if device, _ := self.letIn(stood); device == nil || len(device.Keys) != 0 {
			t.Errorf("after the second move: %+v", device)
		}
		// nobody goes on whom the log parked, or doesn't hold any more, until somebody confirms them at home
		self.wantLetIn("parked, or not in the log", false, parked, browser, earlier)
		if refusal := self.post(parked, &SidecarLetInArgs{Stands: true}, self.now.Add(30*24*time.Hour)); refusal != SidecarLetInNotLetIn {
			t.Errorf("a parked one says that it stands: %q", refusal)
		}
		self.mustPost(stood, &SidecarLetInArgs{Signed: self.confirm(stood, parked, 8)})
		self.wantLetIn("confirmed before the move", false, parked)
		self.mustPost(stood, &SidecarLetInArgs{Signed: self.confirm(stood, parked, 9)})
		self.mustPost(stood, &SidecarLetInArgs{Signed: self.confirm(stood, paired, 9)})
		self.wantLetIn("confirmed at home", true, parked, paired)
		self.wantServe("confirmed at home, one of them paired in the log", map[*testRemoveSignedDevice]*NetworkMember{stood: owner, parked: owner})
		// what was parked before the move and lifted in the log since isn't parked by the old removal
		self.mustPost(stood, &SidecarLetInArgs{Signed: self.compromise(stood, thief, 7), Cascade: testCascade([]*testRemoveSignedDevice{parked})})
		self.wantLetIn("an old removal", true, parked)

		server.Tx(self.ctx, func(tx server.PgTx) {
			removeSidecarLetInsInTx(self.ctx, tx, self.networkId)
			var rows, keys int
			server.Raise(tx.QueryRow(self.ctx, `SELECT (SELECT COUNT(*) FROM sidecar_let_in WHERE network_id = $1), (SELECT COUNT(*) FROM sidecar_presence_key WHERE sidecar_id = $2)`, self.networkId, stood.sidecarId).Scan(&rows, &keys))
			if rows != 0 || keys != 0 {
				t.Errorf("after the network's end: %d devices, %d keys", rows, keys)
			}
		})
	})
}

// Which of devices the listen facts name as serving their person's program pages, each by its own person and key.
func (self *testLetInTeam) wantServe(name string, devices map[*testRemoveSignedDevice]*NetworkMember) {
	self.t.Helper()
	facts, err := GetTlsListenFacts(self.ctx, self.networkId, self.now)
	if err != nil {
		self.t.Fatal(err)
	}
	found := map[server.Id]bool{}
	for _, served := range facts.ProgramShareDevices {
		found[server.Id(served.SidecarId)] = true
		known := false
		for device, member := range devices {
			known = known || device.sidecarId == server.Id(served.SidecarId) && member.MemberId == server.Id(served.MemberId) &&
				bytes.Equal(device.identityKey.PublicKey(), served.IdentityPublicKey)
		}
		if !known {
			self.t.Errorf("%s: %s of %s serves", name, served.SidecarId, served.MemberId)
		}
	}
	for device, member := range devices {
		if !found[device.sidecarId] {
			self.t.Errorf("%s: %s of %s doesn't serve", name, device.sidecarId, member.MemberId)
		}
	}
}

// A person's program pages are served by the devices that the person's own let in, an invited person's first among them, and
// by nobody's that an Owner put under their name, came by itself or only reads. Removing one as compromised ends what it let
// in, until one of the person's own confirms it (DESIGN-COMPUTE §29.11, QD-1984).
func TestWhichDevicesServeTheirPersonsPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, phone, tablet, reader, thief := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		members, membersNew, planted := self.device(memberSignIn), self.device(memberSignIn), self.device(memberSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		// the log went home after the plan, so the team takes new devices still
		server.Tx(self.ctx, func(tx server.PgTx) {
			Testing_SetNetworkLogMovedInTx(self.ctx, tx, self.networkId, self.now)
		})
		serve := map[*testRemoveSignedDevice]*NetworkMember{}
		self.wantServe("nobody was let in", serve)
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, phone, owner, 0)})
		self.mustPost(phone, &SidecarLetInArgs{Signed: self.admission(phone, tablet, owner, 0)})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, reader, owner, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY))})
		serve[laptop], serve[phone], serve[tablet] = owner, owner, owner
		self.wantServe("the Owner's own", serve)

		invited := uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, members, member, invited)})
		self.mustPost(members, &SidecarLetInArgs{Signed: self.admission(members, membersNew, member, 0)})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, planted, member, invited)})
		self.wantLetIn("all of them", true, laptop, phone, tablet, reader, members, membersNew, planted)
		serve[members], serve[membersNew] = member, member
		self.wantServe("an invited person's first, and what it let in", serve)
		if refusal := self.post(thief, &SidecarLetInArgs{Stands: true}, self.now.Add(30*24*time.Hour)); refusal != "" && refusal != SidecarLetInWait {
			t.Errorf("one that waits: %q", refusal)
		}
		self.wantServe("one that waited", serve)

		// late is one whose admission nobody handed in before the removal parked it
		late, lateReader := self.device(ownerSignIn), self.device(ownerSignIn)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.compromise(laptop, phone, 5), Cascade: testCascade([]*testRemoveSignedDevice{tablet, reader, late, lateReader})})
		delete(serve, phone)
		delete(serve, tablet)
		self.wantServe("after a compromise", serve)
		self.wantLetIn("the removed one itself", false, phone)
		for _, device := range []*testRemoveSignedDevice{tablet, reader, late, lateReader} {
			self.mustPost(laptop, &SidecarLetInArgs{Signed: self.confirm(laptop, device, 6)})
		}
		self.wantLetIn("confirmed", true, tablet, reader, late, lateReader)
		serve[tablet] = owner
		self.wantServe("confirmed by the person's own, but for one that only reads or may", serve)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, late, owner, 0)})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, lateReader, owner, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED))})
		serve[late] = owner
		self.wantServe("the admission of each handed in after", serve)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, reader, owner, 0)})
		self.wantServe("limited, and an admission that doesn't say when it was signed", serve)
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admissionAt(laptop, reader, owner, 0, 7)})
		self.wantServe("limited by one that doesn't say when it was signed", serve)

		// paired, let in whole under the same id, left by the store and paired again: the one signed last counts, whichever
		// comes here last
		paired := uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED)
		joined := self.device(ownerSignIn)
		for _, said := range []struct {
			name         string
			capabilities uint32
			at           uint64
			serves       bool
		}{
			{name: "paired", capabilities: paired, at: 7},
			{name: "let in whole later", at: 8, serves: true},
			{name: "the old pairing once more", capabilities: paired, at: 7, serves: true},
			{name: "paired after the store left it", capabilities: paired, at: 10},
			{name: "the old admission once more", at: 8},
			{name: "both at one position", at: 10},
			{name: "let in whole again", at: 12, serves: true},
		} {
			self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admissionAt(laptop, joined, owner, said.capabilities, said.at)})
			delete(serve, joined)
			if said.serves {
				serve[joined] = owner
			}
			self.wantServe(said.name, serve)
		}

		laptop.remove(t, laptop.sidecarRevoke(t, self.networkId, membersNew.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED))
		delete(serve, membersNew)
		self.wantServe("after a removal", serve)
	})
}

// An old approval of the person's own, which their device hands in again at every start, gives no consent back that a pairing
// or a removal ended since, though an Admin has let the device in again or confirmed it. A new one does, whichever comes here
// first.
func TestAnOldApprovalServesNoPagesAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		admin, adminSignIn := self.person(NetworkMemberRoleAdmin)
		laptop, office, stolen := self.device(ownerSignIn), self.device(adminSignIn), self.device(ownerSignIn)
		paired, early, parked := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		server.Tx(self.ctx, func(tx server.PgTx) {
			Testing_SetNetworkLogMovedInTx(self.ctx, tx, self.networkId, self.now)
		})
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, office, admin, 0)})
		serve := map[*testRemoveSignedDevice]*NetworkMember{laptop: owner}
		self.wantServe("the Owner's first, and an Admin's that the Owner's let in", serve)

		pairing := uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED)
		admits := func(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, capabilities uint32, at uint64) *SidecarLetInArgs {
			return &SidecarLetInArgs{Signed: self.admissionAt(signer, device, owner, capabilities, at)}
		}
		confirms := func(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, at uint64) *SidecarLetInArgs {
			return &SidecarLetInArgs{Signed: self.confirm(signer, device, at)}
		}
		for _, said := range []struct {
			name   string
			signer *testRemoveSignedDevice
			letIn  *SidecarLetInArgs
			device *testRemoveSignedDevice
			serves bool
		}{
			{name: "let in whole", signer: laptop, letIn: admits(laptop, paired, 0, 4), device: paired, serves: true},
			{name: "only paired since", signer: laptop, letIn: admits(laptop, paired, pairing, 6), device: paired},
			{name: "let in whole by an Admin", signer: office, letIn: admits(office, paired, 0, 8), device: paired},
			{name: "the old approval once more", signer: laptop, letIn: admits(laptop, paired, 0, 4), device: paired},
			{name: "the old pairing once more", signer: laptop, letIn: admits(laptop, paired, pairing, 6), device: paired},
			{name: "a confirmation from before the Admin's word", signer: laptop, letIn: confirms(laptop, paired, 7), device: paired},
			{name: "the person's new yes", signer: laptop, letIn: confirms(laptop, paired, 9), device: paired, serves: true},
			{name: "the old pairing after the new yes", signer: laptop, letIn: admits(laptop, paired, pairing, 6), device: paired, serves: true},

			// the Admin's word is the first that comes here, and the person's own were signed before it
			{name: "an Admin's alone", signer: office, letIn: admits(office, early, 0, 8), device: early},
			{name: "the person's own, from before it", signer: laptop, letIn: admits(laptop, early, 0, 4), device: early, serves: true},
			{name: "the pairing between the two", signer: laptop, letIn: admits(laptop, early, pairing, 6), device: early},
			{name: "the person's own once more", signer: laptop, letIn: admits(laptop, early, 0, 4), device: early},

			{name: "let in whole, not parked yet", signer: laptop, letIn: admits(laptop, parked, 0, 4), device: parked, serves: true},
			{name: "parked with the stolen one", signer: laptop, letIn: &SidecarLetInArgs{
				Signed: self.compromise(laptop, stolen, 5), Cascade: testCascade([]*testRemoveSignedDevice{parked}),
			}, device: parked},
			{name: "confirmed by an Admin", signer: office, letIn: confirms(office, parked, 6), device: parked},
			{name: "the approval from before the removal", signer: laptop, letIn: admits(laptop, parked, 0, 4), device: parked},
			{name: "confirmed by the person's own too", signer: laptop, letIn: confirms(laptop, parked, 7), device: parked, serves: true},
		} {
			self.mustPost(said.signer, said.letIn)
			delete(serve, said.device)
			if said.serves {
				serve[said.device] = owner
			}
			self.wantServe(said.name, serve)
		}
		self.wantLetIn("each counts all the while", true, paired, early, parked)

		// the log's own word as it moves home is behind what was signed before
		seeds := []*sidecarLetInSeed{}
		for _, device := range []*testRemoveSignedDevice{laptop, office, paired, early, parked} {
			seeds = append(seeds, &sidecarLetInSeed{sidecarId: device.sidecarId, consented: device == laptop})
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			seedSidecarLetInsInTx(self.ctx, tx, self.networkId, seeds, 12, self.now)
		})
		serve = map[*testRemoveSignedDevice]*NetworkMember{laptop: owner}
		self.wantServe("the log knows of no yes to any of them", serve)
		self.mustPost(laptop, admits(laptop, early, 0, 4))
		self.wantServe("an approval from before the log came home", serve)
		self.mustPost(laptop, confirms(laptop, early, 12))
		serve[early] = owner
		self.wantServe("a yes at home", serve)
	})
}

// An agents' enclave serves its person's pages from the word of a device of theirs until its end, stands for nothing else,
// and goes once it is removed as compromised itself or the device that let it in is, by somebody who has a say over it.
func TestAPersonsEnclaveServesTheirPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLetInTeam(t)
		owner, ownerSignIn := self.person(NetworkMemberRoleOwner)
		member, memberSignIn := self.person(NetworkMemberRoleMember)
		laptop, phone, members := self.device(ownerSignIn), self.device(ownerSignIn), self.device(memberSignIn)
		// whose sign-in the enclave's client came from says nothing
		enclave, second, third := self.device(ownerSignIn), self.device(ownerSignIn), self.device(ownerSignIn)
		lapseTestTeam(self.ctx, self.networkId)
		self.mustPost(laptop, &SidecarLetInArgs{Stands: true, Began: true})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, phone, owner, 0)})
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.admission(laptop, members, member, 0)})
		admission := func(signer *testRemoveSignedDevice, device *testRemoveSignedDevice, member *NetworkMember, until time.Time) *SidecarLetInArgs {
			admit := self.admit(device, member, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE))
			admit.NotAfter = until.UnixMilli()
			for _, tagId := range []sidecar.Id{sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(sidecar.NewId())} {
				admit.TagIds = append(admit.TagIds, tagId.Bytes())
			}
			slices.SortFunc(admit.TagIds, bytes.Compare)
			return &SidecarLetInArgs{Signed: testRemoveSignedSign(t, signer.sidecarId, signer.identityKey, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit)}
		}
		end := self.now.Add(24 * time.Hour)
		if refusal := self.post(members, admission(members, enclave, member, end), self.now); refusal != SidecarLetInForbidden {
			t.Errorf("by a device that its person's own didn't let in: %q", refusal)
		}
		if refusal := self.post(laptop, admission(laptop, enclave, member, end), self.now); refusal == "" {
			t.Error("another person's enclave was taken")
		}
		unknown := *enclave
		unknown.sidecarId = server.NewId()
		if refusal := self.post(laptop, admission(laptop, &unknown, owner, end), self.now); refusal != SidecarLetInNoSubject {
			t.Errorf("one that api doesn't know: %q", refusal)
		}
		self.mustPost(laptop, admission(laptop, enclave, owner, end))
		self.mustPost(phone, admission(phone, second, owner, end))
		self.mustPost(laptop, admission(laptop, third, owner, end))
		serve := map[*testRemoveSignedDevice]*NetworkMember{laptop: owner, phone: owner, enclave: owner, second: owner, third: owner}
		self.wantServe("all enclaves", serve)
		self.wantLetIn("an enclave for anything else", false, enclave, second, third)

		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.compromise(laptop, third, 3), Cascade: testCascade(nil)})
		delete(serve, third)
		self.wantServe("an enclave that is compromised itself", serve)
		for _, named := range []*testRemoveSignedDevice{enclave, laptop} {
			self.mustPost(members, &SidecarLetInArgs{Signed: self.compromise(members, named, 4), Cascade: testCascade([]*testRemoveSignedDevice{phone})})
			self.wantServe("the Owner's named by a Member", serve)
		}
		self.mustPost(laptop, &SidecarLetInArgs{Signed: self.compromise(laptop, phone, 5), Cascade: testCascade(nil)})
		delete(serve, phone)
		delete(serve, second)
		self.wantServe("after a compromise", serve)
		self.now = end
		delete(serve, enclave)
		self.wantServe("at its end", serve)
	})
}
