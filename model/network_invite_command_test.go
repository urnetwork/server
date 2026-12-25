//go:build sidecar_pending

package model

// `ur login --invite` at api (network_invite_model.go), on Postgres with MG1 and MG6: the one-command token's accept
// and the key it gives, what a replay and a second command answer, whom each refuses, and what the consent page shows.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The invited person's session with a new one-command token.
func testInviteCommandSession(personal *session.ClientSession, now time.Time) *session.ClientSession {
	byJwt := *personal.ByJwt
	clientSession := session.Testing_CreateClientSession(personal.Ctx, &byJwt)
	clientSession.UnsignedIdentity = true
	clientSession.AdminCommand = &session.AdminCommandUse{
		NetworkId:  byJwt.NetworkId,
		MemberId:   byJwt.UserId,
		Jti:        "accept-" + server.NewId().String(),
		Cmd:        "a command digest",
		Scopes:     []string{networkInviteAdminScope},
		ExpireTime: now.Add(time.Hour),
	}
	return clientSession
}

func testInviteBearerSha256(bearer string) string {
	hash := sha256.Sum256([]byte(bearer))
	return hex.EncodeToString(hash[:])
}

func testInviteCommand(created *CreateNetworkMemberInviteResult) *AcceptNetworkMemberInviteArgs {
	inviteId := *created.InviteId
	return &AcceptNetworkMemberInviteArgs{InviteId: &inviteId, BearerSha256: testInviteBearerSha256(created.InviteBearer), HeaderBearer: created.InviteBearer}
}

func testInviteUseCount(t testing.TB, self *inviteFixture, clientSession *session.ClientSession) int {
	t.Helper()
	return testTeamCount(self.ctx, `SELECT COUNT(*) FROM admin_token_use WHERE jti = $1`, clientSession.AdminCommand.Jti)
}

// The command joins the invited person and gives one key of their own for the team: untagged, one use, five minutes.
// The same token again answers the same without a key, and holds none in store. Another command gives another key of the
// same membership, five in all.
func TestAnInviteCommandJoinsAndGivesAKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, inviteeUserId, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		created := self.invite(t, inviteeEmail, NetworkMemberRoleAuditor)
		accept := func(clientSession *session.ClientSession) *AcceptNetworkMemberInviteResult {
			t.Helper()
			result, err := self.invites.accept(testInviteCommand(created), clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		first := testInviteCommandSession(invitee, self.now)
		joined := accept(first)
		if joined.Error != nil || joined.AuthKey == "" {
			t.Fatalf("the command: %+v", joined.Error)
		}
		member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, inviteeUserId)
		connect.AssertEqual(t, member.MemberId, *joined.MemberId)
		connect.AssertEqual(t, *joined.NetworkId, self.teamNetworkId)
		connect.AssertEqual(t, joined.InvitedRole, NetworkMemberRoleAuditor)
		connect.AssertEqual(t, strings.Contains(fmt.Sprintf("%v %+v %#v", joined, joined, joined), joined.AuthKey), false)

		var authKey *NetworkAuthKey
		server.Tx(self.ctx, func(tx server.PgTx) {
			var err error
			authKey, err = ConsumeAuthKeyInTx(self.ctx, tx, joined.AuthKey)
			server.Raise(err)
		})
		connect.AssertEqual(t, authKey.NetworkId, self.teamNetworkId)
		connect.AssertEqual(t, authKey.CreatorUserId, inviteeUserId)
		connect.AssertEqual(t, len(authKey.TagIds), 0)
		connect.AssertEqual(t, authKey.Ephemeral || authKey.PreApproved, false)
		connect.AssertEqual(t, authKey.MaxUses, 1)
		connect.AssertEqual(t, authKey.ExpireTime.Sub(authKey.CreateTime), 5*time.Minute)
		server.Tx(self.ctx, func(tx server.PgTx) {
			if _, err := ConsumeAuthKeyInTx(self.ctx, tx, joined.AuthKey); err == nil {
				t.Error("the key enrolled twice")
			}
		})

		replay := accept(first)
		connect.AssertEqual(t, replay.AuthKey, "")
		connect.AssertEqual(t, replay.Error == nil, true)
		connect.AssertEqual(t, *replay.MemberId, *joined.MemberId)
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM admin_token_use WHERE convert_from(result, 'UTF8') LIKE '%auth_key%'`), 0)

		keys := map[string]bool{joined.AuthKey: true}
		for range self.invites.settings.AcceptKeyLimit - 1 {
			again := accept(testInviteCommandSession(invitee, self.now))
			if again.Error != nil || again.AuthKey == "" || keys[again.AuthKey] || *again.MemberId != *joined.MemberId {
				t.Fatalf("another command: %+v", again.Error)
			}
			keys[again.AuthKey] = true
		}
		last := testInviteCommandSession(invitee, self.now)
		for range 2 {
			refused := accept(last)
			connect.AssertEqual(t, refused.Error.Message, networkInviteKeysUsedMessage)
			connect.AssertEqual(t, refused.AuthKey, "")
		}
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1`, self.teamNetworkId), 5)
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_member WHERE network_id = $1 AND user_id = $2`, self.teamNetworkId, inviteeUserId), 1)
	})
}

// A command accepts the one invite it was consented to for, with that invite's bearer and in the header alone; anything
// else is refused with nothing joined and no use spent. No refusal names an address or a bearer.
func TestAnInviteCommandAcceptsNothingElse(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")
		created, other := self.invite(t, inviteeEmail, NetworkMemberRoleMember), self.invite(t, inviteeEmail, NetworkMemberRoleAdmin)
		for _, c := range []struct {
			name    string
			person  *session.ClientSession
			edit    func(args *AcceptNetworkMemberInviteArgs)
			message string
		}{
			{name: "another invite's bearer", edit: func(args *AcceptNetworkMemberInviteArgs) { args.HeaderBearer = other.InviteBearer }},
			{name: "another invite's bearer and hash", edit: func(args *AcceptNetworkMemberInviteArgs) {
				args.HeaderBearer, args.BearerSha256 = other.InviteBearer, testInviteBearerSha256(other.InviteBearer)
			}},
			{name: "another invite's id", edit: func(args *AcceptNetworkMemberInviteArgs) { args.InviteId = other.InviteId }},
			{name: "no invite id", edit: func(args *AcceptNetworkMemberInviteArgs) { args.InviteId = nil }},
			{name: "no hash", edit: func(args *AcceptNetworkMemberInviteArgs) { args.BearerSha256 = "" }},
			{name: "an uppercase hash", edit: func(args *AcceptNetworkMemberInviteArgs) { args.BearerSha256 = strings.ToUpper(args.BearerSha256) }},
			{name: "no header", edit: func(args *AcceptNetworkMemberInviteArgs) { args.HeaderBearer = "" }},
			{name: "the bearer in the body", edit: func(args *AcceptNetworkMemberInviteArgs) {
				args.InviteBearer, args.HeaderBearer = created.InviteBearer, ""
			}},
			{name: "the bearer in both", edit: func(args *AcceptNetworkMemberInviteArgs) { args.InviteBearer = created.InviteBearer }},
			{name: "another person", person: stranger, message: networkInviteOtherEmailMessage},
		} {
			person, message := c.person, c.message
			if person == nil {
				person, message = invitee, networkInviteInvalidMessage
			}
			args := testInviteCommand(created)
			if c.edit != nil {
				c.edit(args)
			}
			command := testInviteCommandSession(person, self.now)
			result, err := self.invites.accept(args, command)
			if err != nil || result.Error == nil || result.Error.Message != message || result.AuthKey != "" {
				t.Errorf("%s: %v %+v", c.name, err, result.Error)
			}
			if count := testInviteUseCount(t, self, command); count != 0 {
				t.Errorf("%s spent the token", c.name)
			}
		}
		for name, edit := range map[string]func(clientSession *session.ClientSession){
			"a narrower scope":            func(c *session.ClientSession) { c.AdminCommand.Scopes = []string{"auth_keys"} },
			"an identity with no command": func(c *session.ClientSession) { c.AdminCommand = nil },
			"an API key":                  func(c *session.ClientSession) { c.ApiKeyAuthenticated = true },
			"a client":                    func(c *session.ClientSession) { clientId := server.NewId(); c.ByJwt.ClientId = &clientId },
		} {
			command := testInviteCommandSession(invitee, self.now)
			edit(command)
			if _, err := self.invites.accept(testInviteCommand(created), command); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Errorf("%s: %v", name, err)
			}
		}
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_member WHERE network_id = $1`, self.teamNetworkId), 1)
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1`, self.teamNetworkId), 0)

		// a person who is a member through another invite, which ended this one; one made for them since; and that one
		// past its end
		if result, err := self.invites.accept(testInviteCommand(other), testInviteCommandSession(invitee, self.now)); err != nil || result.Error != nil {
			t.Fatalf("the other invite: %v %+v", err, result)
		}
		result, err := self.invites.accept(testInviteCommand(created), testInviteCommandSession(invitee, self.now))
		if err != nil || result.Error == nil || result.Error.Message != networkInviteInvalidMessage {
			t.Errorf("an invite that the join ended: %v %+v", err, result)
		}
		since := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		result, err = self.invites.accept(testInviteCommand(since), testInviteCommandSession(invitee, self.now))
		if err != nil || result.Error == nil || result.Error.Message != networkInviteAlreadyMemberMessage {
			t.Errorf("a member through another invite: %v %+v", err, result)
		}
		self.now = self.now.Add(8 * 24 * time.Hour)
		result, err = self.invites.accept(testInviteCommand(since), testInviteCommandSession(invitee, self.now))
		if err != nil || result.Error == nil || result.Error.Message != networkInviteExpiredMessage {
			t.Errorf("past its end: %v %+v", err, result)
		}
	})
}

// Every paid seat taken: the command joins the person, who waits, and gives no key, whether it runs once or again. Once
// a seat is there, another command gives the key, for the same membership.
func TestAnInviteCommandGivesNoKeyWhileWaitingForASeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		// the Owner holds the one seat
		testPutTeamSeats(self.ctx, self.teamNetworkId, 1, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		created := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		accept := func(clientSession *session.ClientSession) *AcceptNetworkMemberInviteResult {
			t.Helper()
			result, err := self.invites.accept(testInviteCommand(created), clientSession)
			if err != nil || result.Error != nil {
				t.Fatalf("the command: %v %+v", err, result.Error)
			}
			return result
		}
		first := testInviteCommandSession(invitee, self.now)
		joined := accept(first)
		connect.AssertEqual(t, joined.WaitingForSeat, true)
		for _, command := range []*session.ClientSession{first, testInviteCommandSession(invitee, self.now)} {
			again := accept(command)
			connect.AssertEqual(t, again.WaitingForSeat, true)
			connect.AssertEqual(t, again.AuthKey, "")
			connect.AssertEqual(t, *again.MemberId, *joined.MemberId)
			connect.AssertEqual(t, testInviteUseCount(t, self, command), 1)
		}
		connect.AssertEqual(t, joined.AuthKey, "")
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1`, self.teamNetworkId), 0)
		connect.AssertEqual(t, testMessageCount(self.ctx, self.teamNetworkId, TeamSeatWaitTemplateName), 1)
		// the person's own sign-in is told the same
		signedIn, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
		if err != nil || signedIn.Error != nil || !signedIn.WaitingForSeat {
			t.Fatalf("the signed-in accept again: %v %+v", err, signedIn.Error)
		}

		testPutTeamSeats(self.ctx, self.teamNetworkId, 2, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		server.Tx(self.ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, len(AdmitWaitingTeamMembersInTx(self.ctx, tx, self.teamNetworkId, self.now)), 1)
		})
		seated := accept(testInviteCommandSession(invitee, self.now))
		connect.AssertEqual(t, seated.WaitingForSeat, false)
		connect.AssertEqual(t, *seated.MemberId, *joined.MemberId)
		if seated.AuthKey == "" {
			t.Fatal("no key for a member who has a seat")
		}
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_member WHERE network_id = $1`, self.teamNetworkId), 2)
	})
}

// A person removed from the team gets nothing for the invite they once accepted, whose row goes with them.
func TestARemovedPersonsInviteGivesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		created := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		used := testInviteCommandSession(invitee, self.now)
		joined, err := self.invites.accept(testInviteCommand(created), used)
		if err != nil || joined.Error != nil {
			t.Fatalf("the command: %v %+v", err, joined)
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.Raise(removeConfigMemberInTx(self.ctx, tx, self.teamNetworkId, *joined.MemberId, self.now, newTestMemberRemovalEvent(self.teamNetworkId, *joined.MemberId)))
		})
		found, _, _, _ := self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, found, false)
		for name, command := range map[string]*session.ClientSession{"the token again": used, "another token": testInviteCommandSession(invitee, self.now)} {
			result, err := self.invites.accept(testInviteCommand(created), command)
			if err != nil || result.Error == nil || result.Error.Message != networkInviteInvalidMessage || result.AuthKey != "" {
				t.Errorf("%s: %v %+v", name, err, result)
			}
		}
	})
}

// The consent page shows an accept's body, so a command with anything in it but the invite's id and the bearer's hash is
// refused before the browser opens.
func TestAnInviteCommandShowsNoBearer(t *testing.T) {
	const inviteId = "01234567-89ab-cdef-0123-456789abcdef"
	hash := testInviteBearerSha256("synthetic")
	for body, allowed := range map[string]bool{
		fmt.Sprintf(`{"invite_id":%q,"bearer_sha256":%q}`, inviteId, hash):                           true,
		fmt.Sprintf(`{"invite_id":%q,"bearer_sha256":%q,"invite_bearer":"x"}`, inviteId, hash):       false,
		fmt.Sprintf(`{"invite_bearer":%q}`, "synthetic"):                                             false,
		fmt.Sprintf(`{"invite_id":%q}`, inviteId):                                                    false,
		fmt.Sprintf(`{"bearer_sha256":%q}`, hash):                                                    false,
		fmt.Sprintf(`{"invite_id":%q,"bearer_sha256":%q}`, inviteId, "synthetic"):                    false,
		fmt.Sprintf(`{"invite_id":%q,"bearer_sha256":%q}`, inviteId, strings.ToUpper("ab"+hash[2:])): false,
		"": false,
	} {
		err := session.CheckAdminCommandBody(http.MethodPost, "/network/member-invite-accept", []byte(body))
		if (err == nil) != allowed {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// An invite for a team other than the one the credential is for is refused before anything is written.
func TestAnInviteNamesItsTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		args := &CreateNetworkMemberInviteArgs{Email: "synthetic@example.com", Role: NetworkMemberRoleMember, ExpireDays: 1}
		another := server.NewId()
		args.NetworkId = &another
		result, err := self.invites.create(args, self.owner)
		if err != nil || result.Error == nil || result.Error.Message != networkInviteOtherNetworkMessage {
			t.Errorf("another team's: %v %+v", err, result)
		}
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_invite WHERE network_id = $1`, self.teamNetworkId), 0)
		args.NetworkId = &self.teamNetworkId
		if result, err := self.invites.create(args, self.owner); err != nil || result.Error != nil {
			t.Errorf("its own: %v %+v", err, result)
		}
	})
}

// The sweep takes an invite at its end, whether or not somebody accepted it, and no other.
func TestInvitesGoAtTheirEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		accepted := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		if result, err := self.invites.accept(testInviteCommand(accepted), testInviteCommandSession(invitee, self.now)); err != nil || result.Error != nil {
			t.Fatalf("the command: %v %+v", err, result)
		}
		waiting := self.invite(t, "synthetic@example.com", NetworkMemberRoleMember)
		self.now = self.now.Add(time.Hour)
		later := self.invite(t, "later@example.com", NetworkMemberRoleMember)
		held := func() (count int) {
			for _, created := range []*CreateNetworkMemberInviteResult{accepted, waiting, later} {
				if found, _, _, _ := self.inviteRow(t, *created.InviteId); found {
					count += 1
				}
			}
			return
		}
		RemoveExpiredNetworkInvites(self.ctx, waiting.ExpireTime.Add(-time.Microsecond))
		connect.AssertEqual(t, held(), 3)
		RemoveExpiredNetworkInvites(self.ctx, *waiting.ExpireTime)
		connect.AssertEqual(t, held(), 1)
	})
}
