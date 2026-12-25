//go:build sidecar_pending

package model

// §7.5's joins (network_invite_join_model.go), on Postgres with MG1 and MG6: what an invited device's proof becomes,
// who may send one and who may read it, and each way a row goes.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The team of the invite tests with one invited person's phone, bound to a sidecar as any device is.
type inviteJoinFixture struct {
	*inviteFixture
	joins *networkInviteJoins
	// the person's own network, and the phone
	personalNetworkId server.Id
	phone             *inviteJoinDevice
}

type inviteJoinDevice struct {
	member    *NetworkMember
	person    *session.ClientSession
	client    *session.ClientSession
	clientId  server.Id
	sidecarId server.Id
	key       []byte
}

func newInviteJoinFixture(t testing.TB) *inviteJoinFixture {
	t.Helper()
	self := &inviteJoinFixture{inviteFixture: newInviteFixture(t)}
	// a device's client is made for a network of the preview alone
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", self.teamNetworkId)))
	self.joins = newNetworkInviteJoins()
	self.joins.now = func() time.Time { return self.now }
	self.joins.tierOf = self.invites.tierOf
	personalNetworkId, userId, _, _ := testTeamPersonalNetwork(t, self.ctx, "join-person")
	self.personalNetworkId = personalNetworkId
	member, person := joinTestTeamMember(t, self.ctx, self.teamNetworkId, userId, NetworkMemberRoleMember)
	self.phone = self.device(t, member, person)
	return self
}

// A new device of the member in the team, its client bound to a sidecar of its own.
func (self *inviteJoinFixture) device(t testing.TB, member *NetworkMember, person *session.ClientSession) *inviteJoinDevice {
	t.Helper()
	device := &inviteJoinDevice{member: member, person: person, sidecarId: server.NewId(), key: testSidecarKey(t)}
	self.bind(t, device, 1)
	return device
}

// Gives the device a new client, as its next generation, with the marks that the core asks for a sidecar's own.
func (self *inviteJoinFixture) bind(t testing.TB, device *inviteJoinDevice, generation int64) {
	t.Helper()
	authResult, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "synthetic", DeviceSpec: "synthetic", StrictExp: true}, device.person)
	if err != nil || authResult.Error != nil || authResult.ByClientJwt == nil {
		t.Fatalf("the device's client: %v %+v %+v", err, authResult, authResult.Error)
	}
	byJwt, err := session.ParseByJwt(self.ctx, *authResult.ByClientJwt)
	if err != nil {
		t.Fatal(err)
	}
	record := testSidecarBindingRecord(t, self.teamNetworkId, device.sidecarId, device.key, generation)
	record.ClientId = *byJwt.ClientId
	if outcome, _ := BindSidecarIdentity(self.ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
		t.Fatalf("bind: %s", outcome)
	}
	device.clientId = *byJwt.ClientId
	device.client = session.Testing_CreateClientSession(self.ctx, byJwt)
}

func testInviteJoinMac(b byte) []byte {
	return slices.Repeat([]byte{b}, networkInviteJoinMacByteCount)
}

// The phone's post of a proof for a new invite's id.
func (self *inviteJoinFixture) post(t testing.TB, device *inviteJoinDevice) *NetworkMemberInviteJoinArgs {
	t.Helper()
	args := &NetworkMemberInviteJoinArgs{InviteId: server.NewId(), SidecarId: device.sidecarId, Mac: testInviteJoinMac(7)}
	if _, err := self.joins.post(args, device.client); err != nil {
		t.Fatalf("the join: %v", err)
	}
	return args
}

// The devices whose joins the server holds for the network, in id order, whatever their age.
func testInviteJoinSidecarIds(ctx context.Context, networkId server.Id) []server.Id {
	sidecarIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT sidecar_id FROM network_invite_join WHERE network_id = $1 ORDER BY sidecar_id`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				sidecarIds = append(sidecarIds, sidecarId)
			}
		})
	})
	return sidecarIds
}

func requireInviteJoinStatus(t testing.TB, name string, err error, status string) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), status+" ") {
		t.Errorf("%s: %v, want %s", name, err, status)
	}
}

// The device's proof reaches the team's Owner as the device sent it, called unverified, in no event and no text of the
// values that hold it. A device has one join: another proof for the same invite replaces it and gains no time, and one
// for another invite starts anew.
func TestAnInvitedDevicesProofIsCarried(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		start := self.now.UTC().Truncate(time.Microsecond)
		actions := self.eventActions(t)
		inviteId := server.NewId()
		read := func() *UnverifiedNetworkInviteJoin {
			t.Helper()
			result, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, self.owner)
			if err != nil || len(result.UnverifiedJoins) != 1 || result.More {
				t.Fatalf("the Owner's read: %v %+v", err, result)
			}
			return result.UnverifiedJoins[0]
		}
		for _, c := range []struct {
			after      time.Duration
			inviteId   server.Id
			mac        []byte
			createTime time.Time
		}{
			{inviteId: inviteId, mac: testInviteJoinMac(1), createTime: start},
			{after: time.Hour, inviteId: inviteId, mac: testInviteJoinMac(2), createTime: start},
			{after: 2 * time.Hour, inviteId: server.NewId(), mac: testInviteJoinMac(3), createTime: start.Add(2 * time.Hour)},
		} {
			self.now = start.Add(c.after)
			args := &NetworkMemberInviteJoinArgs{InviteId: c.inviteId, SidecarId: self.phone.sidecarId, Mac: c.mac}
			result, err := self.joins.post(args, self.phone.client)
			if err != nil || !result.ExpireTime.Equal(c.createTime.Add(30*24*time.Hour)) {
				t.Fatalf("after %s: %v %+v", c.after, err, result)
			}
			join := read()
			connect.AssertEqual(t, join.SidecarId, self.phone.sidecarId)
			connect.AssertEqual(t, join.MemberId, self.phone.member.MemberId)
			connect.AssertEqual(t, join.InviteId, c.inviteId)
			connect.AssertEqual(t, join.Mac, c.mac)
			connect.AssertEqual(t, join.CreateTime.Equal(c.createTime), true)
			for _, text := range []string{fmt.Sprintf("%v", args), fmt.Sprintf("%+v", args), fmt.Sprintf("%#v", args), fmt.Sprintf("%v", join), fmt.Sprintf("%+v", join), fmt.Sprintf("%#v", join)} {
				if !strings.Contains(text, "join of") || strings.Contains(text, "Mac") || strings.Contains(text, "mac") {
					t.Errorf("a join's text: %s", text)
				}
			}
		}
		connect.AssertEqual(t, self.eventActions(t), actions)
	})
}

// Only the device a join names sends it, with its own client's token: nobody for it, no tagged device, no person whose
// membership stands no more. A proof is 32 bytes and names an invite. A person sends PostLimit in a day.
func TestAJoinIsSentByItsOwnDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		_, otherUserId, _, _ := testTeamPersonalNetwork(t, self.ctx, "join-other")
		otherMember, otherPerson := joinTestTeamMember(t, self.ctx, self.teamNetworkId, otherUserId, NetworkMemberRoleAdmin)
		other := self.device(t, otherMember, otherPerson)
		join := func(mac []byte) *NetworkMemberInviteJoinArgs {
			return &NetworkMemberInviteJoinArgs{InviteId: server.NewId(), SidecarId: self.phone.sidecarId, Mac: mac}
		}
		copied := func(edit func(clientSession *session.ClientSession)) *session.ClientSession {
			byJwt := *self.phone.client.ByJwt
			clientSession := session.Testing_CreateClientSession(self.ctx, &byJwt)
			edit(clientSession)
			return clientSession
		}
		strayClientId := server.NewId()
		for _, c := range []struct {
			name   string
			args   *NetworkMemberInviteJoinArgs
			caller *session.ClientSession
			status string
		}{
			{name: "the person's own sign-in", args: join(testInviteJoinMac(1)), caller: self.phone.person, status: "403"},
			{name: "another member's device", args: join(testInviteJoinMac(1)), caller: other.client, status: "403"},
			{name: "an unbound client", args: join(testInviteJoinMac(1)), caller: copied(func(c *session.ClientSession) { c.ByJwt.ClientId = &strayClientId }), status: "403"},
			{name: "an API key", args: join(testInviteJoinMac(1)), caller: copied(func(c *session.ClientSession) { c.ApiKeyAuthenticated = true }), status: "403"},
			{name: "a token that names no member", args: join(testInviteJoinMac(1)), caller: copied(func(c *session.ClientSession) { c.ByJwt.MemberId = nil }), status: "403"},
			{name: "a token of another member", args: join(testInviteJoinMac(1)), caller: copied(func(c *session.ClientSession) { c.ByJwt.MemberId = &otherMember.MemberId }), status: "403"},
			{name: "a token of another network", args: join(testInviteJoinMac(1)), caller: copied(func(c *session.ClientSession) { c.ByJwt.NetworkId = self.personalNetworkId }), status: "403"},
			{name: "a short proof", args: join(testInviteJoinMac(1)[1:]), caller: self.phone.client, status: "400"},
			{name: "a long proof", args: join(append(testInviteJoinMac(1), 1)), caller: self.phone.client, status: "400"},
			{name: "no invite", args: &NetworkMemberInviteJoinArgs{SidecarId: self.phone.sidecarId, Mac: testInviteJoinMac(1)}, caller: self.phone.client, status: "400"},
			{name: "no device", args: &NetworkMemberInviteJoinArgs{InviteId: server.NewId(), Mac: testInviteJoinMac(1)}, caller: self.phone.client, status: "400"},
			{name: "nothing", caller: self.phone.client, status: "400"},
		} {
			_, err := self.joins.post(c.args, c.caller)
			requireInviteJoinStatus(t, c.name, err, c.status)
		}
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), 0)

		setOwner := func(tagged bool, ephemeral bool) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_client_owner SET tagged = $2, ephemeral = $3 WHERE client_id = $1`,
					self.phone.clientId, tagged, ephemeral))
			})
		}
		setOwner(true, false)
		_, err := self.joins.post(join(testInviteJoinMac(1)), self.phone.client)
		requireInviteJoinStatus(t, "a tagged device", err, "403")
		setOwner(false, true)
		_, err = self.joins.post(join(testInviteJoinMac(1)), self.phone.client)
		requireInviteJoinStatus(t, "an ephemeral device", err, "403")
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), 0)
		setOwner(false, false)

		// a device that moved on to another client sends with that one alone
		earlier := self.phone.client
		self.bind(t, self.phone, 2)
		_, err = self.joins.post(join(testInviteJoinMac(1)), earlier)
		requireInviteJoinStatus(t, "its earlier client", err, "403")

		for i := range self.joins.settings.PostLimit {
			if _, err := self.joins.post(join(testInviteJoinMac(1)), self.phone.client); err != nil {
				t.Fatalf("post %d of the day: %v", i+1, err)
			}
		}
		_, err = self.joins.post(join(testInviteJoinMac(1)), self.phone.client)
		requireInviteJoinStatus(t, "one more than the day's", err, "429")
		// another person's day is its own
		self.post(t, other)
	})
}

// Whoever may create an invite reads the joins and nobody else, in every role and every state of the membership: the
// two routes ask one function.
func TestWhoMayInviteReadsTheJoins(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		self.post(t, self.phone)
		_, readerUserId, _, readerPersonal := testTeamPersonalNetwork(t, self.ctx, "join-reader")
		reader, caller := joinTestTeamMember(t, self.ctx, self.teamNetworkId, readerUserId, NetworkMemberRoleMember)
		past, ahead := self.now.Add(-time.Minute).UTC(), self.now.Add(time.Hour).UTC()
		agree := func(name string, caller *session.ClientSession) (permitted bool) {
			t.Helper()
			_, createErr := self.invites.create(&CreateNetworkMemberInviteArgs{Email: "synthetic@example.com", Role: NetworkMemberRoleMember, ExpireDays: 1}, caller)
			result, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, caller)
			if (createErr == nil) != (err == nil) {
				t.Errorf("%s: creates an invite: %v; reads the joins: %v", name, createErr, err)
			}
			if err != nil {
				requireInviteJoinStatus(t, name, err, "403")
				return false
			}
			connect.AssertEqual(t, len(result.UnverifiedJoins), 1)
			return true
		}
		readers := []NetworkMemberRole{}
		for _, role := range []NetworkMemberRole{
			NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin,
			NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
		} {
			for _, state := range []struct {
				name           string
				pending        bool
				reauthDeadline *time.Time
				stands         bool
			}{
				{name: "", stands: true},
				{name: ", to sign in again later", reauthDeadline: &ahead, stands: true},
				{name: ", to sign in again", reauthDeadline: &past},
				{name: ", waiting for its admission", pending: true},
			} {
				server.Tx(self.ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						self.ctx,
						`UPDATE network_member SET role = $2, pending = $3, reauth_deadline = $4 WHERE member_id = $1`,
						reader.MemberId, string(role), state.pending, state.reauthDeadline,
					))
				})
				permitted := agree(string(role)+state.name, caller)
				if permitted && !state.stands {
					t.Errorf("%s%s reads the joins", role, state.name)
				}
				if permitted && state.name == "" {
					readers = append(readers, role)
				}
			}
		}
		connect.AssertEqual(t, readers, []NetworkMemberRole{NetworkMemberRoleOwner, NetworkMemberRoleAdmin})

		// the Owner's credential in another form, or for another network, reads nothing
		owner := func(edit func(clientSession *session.ClientSession)) *session.ClientSession {
			byJwt := *self.owner.ByJwt
			clientSession := session.Testing_CreateClientSession(self.ctx, &byJwt)
			edit(clientSession)
			return clientSession
		}
		clientId := server.NewId()
		for name, caller := range map[string]*session.ClientSession{
			"an API key":                   owner(func(c *session.ClientSession) { c.ApiKeyAuthenticated = true }),
			"an unsigned identity":         owner(func(c *session.ClientSession) { c.UnsignedIdentity = true }),
			"a client":                     owner(func(c *session.ClientSession) { c.ByJwt.ClientId = &clientId }),
			"a sign-in with no membership": owner(func(c *session.ClientSession) { c.ByJwt.MemberId = nil }),
			"another network's owner":      readerPersonal,
		} {
			_, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, caller)
			requireInviteJoinStatus(t, name, err, "403")
		}
		_, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, owner(func(c *session.ClientSession) {
			c.UnsignedIdentity = true
			c.AdminCommand = &session.AdminCommandUse{NetworkId: self.teamNetworkId, MemberId: self.ownerMemberId, Scopes: []string{networkInviteAdminScope}}
		}))
		requireInviteJoinStatus(t, "an admin token", err, "403")
	})
}

// A person's own device, `ur`'s daemon's above all, reads the joins for the invites that person made, while their role
// may invite and the device stands. It reads no join for another admin's invite or for one the server doesn't have.
func TestADeviceReadsTheJoinsOfItsOwnInvites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		_, adminUserId, _, _ := testTeamPersonalNetwork(t, self.ctx, "join-admin")
		admin, adminPerson := joinTestTeamMember(t, self.ctx, self.teamNetworkId, adminUserId, NetworkMemberRoleAdmin)
		computer := self.device(t, admin, adminPerson)
		invite := func(caller *session.ClientSession) server.Id {
			t.Helper()
			created, err := self.invites.create(&CreateNetworkMemberInviteArgs{Email: "synthetic@example.com", Role: NetworkMemberRoleMember, ExpireDays: 7}, caller)
			if err != nil || created.Error != nil {
				t.Fatalf("the invite: %v %+v", err, created)
			}
			return *created.InviteId
		}
		joinFor := func(inviteId server.Id) server.Id {
			t.Helper()
			device := self.device(t, self.phone.member, self.phone.person)
			args := &NetworkMemberInviteJoinArgs{InviteId: inviteId, SidecarId: device.sidecarId, Mac: testInviteJoinMac(7)}
			if _, err := self.joins.post(args, device.client); err != nil {
				t.Fatalf("the join: %v", err)
			}
			return device.sidecarId
		}
		own := joinFor(invite(adminPerson))
		joinFor(invite(self.owner))
		joinFor(server.NewId())

		result, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, computer.client)
		if err != nil || len(result.UnverifiedJoins) != 1 || result.UnverifiedJoins[0].SidecarId != own {
			t.Fatalf("the admin's computer: %v %+v", err, result)
		}
		if result, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, adminPerson); err != nil || len(result.UnverifiedJoins) != 3 {
			t.Errorf("the admin, signed in: %v %+v", err, result)
		}
		requireRefused := func(name string, device *inviteJoinDevice) {
			t.Helper()
			_, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, device.client)
			requireInviteJoinStatus(t, name, err, "403")
		}
		requireRefused("a member's device", self.phone)

		setRole := func(role NetworkMemberRole) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, admin.MemberId, string(role)))
			})
		}
		setRole(NetworkMemberRoleItAdmin)
		requireRefused("the computer of a person who may no longer invite", computer)
		setRole(NetworkMemberRoleAdmin)
		if _, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, computer.client); err != nil {
			t.Errorf("the same computer once they may again: %v", err)
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.Raise(removeConfigSidecarInTx(self.ctx, tx, self.teamNetworkId, computer.sidecarId, sidecar.RevocationReasonRemoved, self.now))
		})
		requireRefused("a computer the log removed", computer)
	})
}

// A page holds ReadLimit joins in sidecar_id order and says when others follow.
func TestJoinsAreReadAPageAtATime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		self.joins.settings.ReadLimit = 2
		for range 3 {
			self.post(t, self.device(t, self.phone.member, self.phone.person))
		}
		want := testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)
		read := []server.Id{}
		args := &GetNetworkMemberInviteJoinsArgs{}
		for _, page := range []struct {
			count int
			more  bool
		}{{count: 2, more: true}, {count: 1}} {
			result, err := self.joins.get(args, self.owner)
			if err != nil || len(result.UnverifiedJoins) != page.count || result.More != page.more {
				t.Fatalf("after %v: %v %+v", args.After, err, result)
			}
			for _, join := range result.UnverifiedJoins {
				read = append(read, join.SidecarId)
			}
			args.After = &read[len(read)-1]
		}
		connect.AssertEqual(t, read, want)
	})
}

// A member's removal takes its devices' joins in its own write, whether the server denied the member at once or the
// log's MemberRevoke landed first, and the removed member's device sends no other. Another member's join stays.
func TestJoinsGoWithTheirMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		remove := map[string]func(tx server.PgTx, member *NetworkMember) error{
			"the server's denial": func(tx server.PgTx, member *NetworkMember) error {
				_, err := DenyNetworkMemberInTx(self.ctx, tx, &NetworkMemberDenial{
					NetworkId: self.teamNetworkId, MemberId: member.MemberId, Time: self.now, Event: newTestMemberRemovalEvent(self.teamNetworkId, member.MemberId),
				})
				return err
			},
			"the log's removal": func(tx server.PgTx, member *NetworkMember) error {
				return removeConfigMemberInTx(self.ctx, tx, self.teamNetworkId, member.MemberId, self.now, newTestMemberRemovalEvent(self.teamNetworkId, member.MemberId))
			},
		}
		self.post(t, self.phone)
		for name, removeInTx := range remove {
			_, userId, _, _ := testTeamPersonalNetwork(t, self.ctx, "join-leaver")
			member, person := joinTestTeamMember(t, self.ctx, self.teamNetworkId, userId, NetworkMemberRoleMember)
			device := self.device(t, member, person)
			args := self.post(t, device)
			connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), 2)
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(removeInTx(tx, member))
			})
			if held := testInviteJoinSidecarIds(self.ctx, self.teamNetworkId); !slices.Equal(held, []server.Id{self.phone.sidecarId}) {
				t.Errorf("%s leaves %v", name, held)
			}
			_, err := self.joins.post(args, device.client)
			requireInviteJoinStatus(t, name+", then another join", err, "403")
		}
	})
}

// A refused device's join goes when its client is removed, and when the log revokes it. The client a device left behind
// takes nothing with it.
func TestJoinsGoWithTheirDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		removeClient := func(clientId server.Id) {
			t.Helper()
			result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, self.phone.person)
			if err != nil || result.Error != nil {
				t.Fatalf("remove: %v %+v", err, result)
			}
		}
		earlierClientId := self.phone.clientId
		self.bind(t, self.phone, 2)
		self.post(t, self.phone)
		removeClient(earlierClientId)
		connect.AssertEqual(t, testInviteJoinSidecarIds(self.ctx, self.teamNetworkId), []server.Id{self.phone.sidecarId})
		removeClient(self.phone.clientId)
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), 0)

		laptop := self.device(t, self.phone.member, self.phone.person)
		self.post(t, laptop)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.Raise(removeConfigSidecarInTx(self.ctx, tx, self.teamNetworkId, laptop.sidecarId, sidecar.RevocationReasonRemoved, self.now))
		})
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), 0)
	})
}

// A team's deletion takes its joins and leaves another team's, and a person's own deletion takes theirs.
func TestJoinsGoWithTheirNetworkAndPerson(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		removed, kept := newInviteJoinFixture(t), newInviteJoinFixture(t)
		removed.post(t, removed.phone)
		kept.post(t, kept.phone)
		if done, _ := RemoveNetwork(removed.ctx, removed.teamNetworkId, nil); !done {
			t.Fatal("the team was not removed")
		}
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(removed.ctx, removed.teamNetworkId)), 0)
		connect.AssertEqual(t, testInviteJoinSidecarIds(kept.ctx, kept.teamNetworkId), []server.Id{kept.phone.sidecarId})
		if done, _ := RemoveNetwork(kept.ctx, kept.personalNetworkId, nil); !done {
			t.Fatal("the person's network was not removed")
		}
		connect.AssertEqual(t, len(testInviteJoinSidecarIds(kept.ctx, kept.teamNetworkId)), 0)
	})
}

// A join lives 30 days from the device's first proof for its invite: from then on no read answers it, and the sweep
// deletes it.
func TestJoinsLastThirtyDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteJoinFixture(t)
		start := self.now.UTC().Truncate(time.Microsecond)
		self.post(t, self.phone)
		for _, c := range []struct {
			age   time.Duration
			count int
		}{
			{age: 30*24*time.Hour - time.Microsecond, count: 1},
			{age: 30 * 24 * time.Hour, count: 0},
		} {
			self.now = start.Add(c.age)
			result, err := self.joins.get(&GetNetworkMemberInviteJoinsArgs{}, self.owner)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(result.UnverifiedJoins), c.count)
			RemoveExpiredNetworkInviteJoins(self.ctx, self.now.Add(-self.joins.settings.MaxAge))
			connect.AssertEqual(t, len(testInviteJoinSidecarIds(self.ctx, self.teamNetworkId)), c.count)
		}
	})
}

// A run of the log's effects drops the join of a device the log admits, in the run after its admission landed and in a
// fresh process, and records no event for it. The join of a device that still waits stays.
func TestJoinsGoWhenTheirDeviceIsAdmitted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestEffectsLog(t)
		waiting, memberId := server.NewId(), server.NewId()
		add := func(sidecarId server.Id) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					self.ctx,
					`INSERT INTO network_invite_join (sidecar_id, network_id, member_id, invite_id, mac, create_time) VALUES ($1, $2, $3, $4, $5, $6)`,
					sidecarId, self.networkId, memberId, server.NewId(), testInviteJoinMac(9), server.NowUtc(),
				))
			})
		}
		run := func(sequencer *ConfigLogSequencer) {
			t.Helper()
			if _, err := ApplyConfigLogEffects(self.ctx, sequencer, self.networkId, DefaultConfigLogEffectsSettings()); err != nil {
				t.Fatal(err)
			}
		}
		held := func() []server.Id {
			return testInviteJoinSidecarIds(self.ctx, self.networkId)
		}
		add(self.removal.sidecarId)
		add(waiting)
		run(self.sequencer)
		connect.AssertEqual(t, held(), []server.Id{waiting})
		add(self.removal.sidecarId)
		run(self.freshSequencer())
		connect.AssertEqual(t, held(), []server.Id{waiting})
		if _, err := self.post(self.ownerDeviceAdmit(t, sidecar.Id(waiting))); err != nil {
			t.Fatalf("the waiting device's admission: %v", err)
		}
		run(self.sequencer)
		connect.AssertEqual(t, len(held()), 0)
		connect.AssertEqual(t, len(testEffectsEvents(t, self.ctx, self.networkId)), 0)
	})
}
