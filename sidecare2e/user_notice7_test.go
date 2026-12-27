//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-7 (QD-1716, QD-1722, QD-2014): a person's own account, a membership and a Team end separately. A change of
// sign-in is told to that person alone and ends only their sessions. A removal leaves nobody without a network of their
// own, made once and in the removal's transaction. Deleting an account keeps the Team, and only an Owner deletes that.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// what each account of the fixture is made with (model.Testing_CreateNetwork)
	notice7Password = "password"
	// where the first Owner's app says what to do before the account can go
	notice7BenScreen = "Ben's app"
	// what a first Owner reads on her laptop until she is removed
	notice7AnaScreen = "Ana's laptop"
	notice7NotePath  = "rota.txt"
	notice7Note      = "Ben opens the shop on Monday, Ana on Tuesday."
)

// The name of a network a removal gives a person left with none.
var notice7GivenName = regexp.MustCompile(`^network-[0-9a-f]{16}$`)

// Takes the API's messages in place of a mail provider: the newest code sent to each address, and what else was sent.
type notice7Mailbox struct {
	stateLock sync.Mutex
	codes     map[string]string
	sent      []string
}

// Keeps the codes that an account's mails bring, by their address.
func (self *notice7Mailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch message := template.(type) {
	case *controller.AuthEmailChangeCodeTemplate:
		self.codes[recipient] = message.Code
	case *controller.AuthPasswordResetTemplate:
		self.codes[recipient] = message.ResetCode
	default:
		self.sent = append(self.sent, template.Name()+" to "+recipient)
	}
	return nil
}

// The code last sent to address, which is read once.
func (self *notice7Mailbox) code(t testing.TB, address string) string {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	code := self.codes[address]
	delete(self.codes, address)
	if code == "" {
		t.Fatalf("no code reached %s", address)
	}
	return code
}

// The messages of one template sent since the last call, in address order.
func (self *notice7Mailbox) take(template string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	taken := []string{}
	for _, message := range self.sent {
		if strings.HasPrefix(message, template+" to ") {
			taken = append(taken, message)
		}
	}
	self.sent = nil
	slices.Sort(taken)
	return taken
}

// NOTICE-7's world with its mailbox, and the notices already read.
type notice7World struct {
	*World
	api     *sidecart3.T3Api
	mailbox *notice7Mailbox
	// the account notices already read (notices)
	readNoticeIds []server.Id
}

// A Team that a person's own network became, with a second Owner who keeps a personal network.
type notice7Team struct {
	*WorldTeam
	ana       *WorldTeamMember
	anaDevice *sidecart3.T3Device
	ben       *WorldTeamMember
	// the synthetic account the Team's network belongs to
	ownerOfRecord server.Id
}

// Makes a Team of Ana's with Ben in it.
func (self *notice7World) newTeam(ctx context.Context, t testing.TB, name string, benDeviceCount int) *notice7Team {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = name
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	made, err := self.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.FailProgress(t, "create the Team "+name, err, nil)
	}
	team := &notice7Team{WorldTeam: made, ana: made.Owner, anaDevice: made.Owner.Devices()[0]}
	if team.ownerOfRecord, err = worldNetworkOwnerOfRecord(ctx, made.NetworkId); err != nil {
		t.Fatal(err)
	}
	if networks := notice7Networks(ctx, team.ana.UserId); len(networks) != 0 || team.ownerOfRecord == team.ana.UserId {
		t.Fatalf("%s's first Owner still has networks of her own: %v", name, networks)
	}
	team.ben = self.addMember(ctx, t, team, name+"-ben", benDeviceCount)
	if _, err := team.FileStatement(ctx, team.anaDevice, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
		Owners: [][]byte{team.ana.MemberId.Bytes(), team.ben.MemberId.Bytes()}, Threshold: 1,
	}); err != nil {
		t.Fatalf("make Ben an Owner of %s: %v", name, err)
	}
	if err := team.AwaitServerRole(ctx, team.ben, model.NetworkMemberRoleOwner); err != nil {
		t.Fatal(err)
	}
	return team
}

// An ordinary member with a personal network, who joined by the first Owner's invitation.
func (self *notice7World) addMember(ctx context.Context, t testing.TB, team *notice7Team, name string, deviceCount int) *WorldTeamMember {
	t.Helper()
	person, err := self.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := team.Invite(ctx, team.ana, team.anaDevice, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invitation.invite.Erase()
	member, err := team.Accept(ctx, person, invitation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, team.anaDevice, member); err != nil {
		t.Fatal(err)
	}
	if 0 < deviceCount {
		if _, err := team.AddMemberDevices(ctx, member, invitation, deviceCount); err != nil {
			t.Fatal(err)
		}
	}
	return member
}

// The networks userId administers, by their ids: a Team's belong to its owner of record.
func notice7Networks(ctx context.Context, userId server.Id) map[server.Id]string {
	networks := map[server.Id]string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT network_id, network_name FROM network WHERE admin_user_id = $1`, userId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var name string
				server.Raise(result.Scan(&networkId, &name))
				networks[networkId] = name
			}
		})
	})
	return networks
}

// What signs userId in and what its sessions are held to, as one line.
func notice7Account(ctx context.Context, userId server.Id) (account string) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT concat_ws('|', auth_type, COALESCE(user_auth, 'none'), credential_change_time, (
				SELECT COALESCE(string_agg(concat_ws(',', user_auth, verified, encode(password_hash, 'hex')), ';' ORDER BY user_auth), 'no password')
				FROM network_user_auth_password WHERE network_user_auth_password.user_id = network_user.user_id
			))
			FROM network_user WHERE user_id = $1
		`, userId).Scan(&account))
	})
	return
}

// The account notices owed since the last call, as "<template> to <address> of <network>", sorted.
func (self *notice7World) notices(ctx context.Context) []string {
	notices := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT message_id, template_name, user_auth, network_id FROM account_message_outbox
			WHERE template_name = ANY($1) AND NOT message_id = ANY($2)
		`, []string{model.SecuritySignInTemplateName, model.AuthPasswordSetTemplateName}, self.readNoticeIds)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var messageId server.Id
				var template, address string
				var networkId *server.Id
				server.Raise(result.Scan(&messageId, &template, &address, &networkId))
				self.readNoticeIds = append(self.readNoticeIds, messageId)
				notices = append(notices, fmt.Sprintf("%s to %s of %s", template, address, networkId))
			}
		})
	})
	slices.Sort(notices)
	return notices
}

// Signs in as a person's app does, and names the network and the membership the sign-in is for.
func (self *notice7World) signIn(ctx context.Context, t testing.TB, email string, password string) (bearer string, signedIn *session.ByJwt) {
	t.Helper()
	var result model.AuthLoginWithPasswordResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/login-with-password", "",
		&model.AuthLoginWithPasswordArgs{UserAuth: email, Password: password}, &result)
	if result.Error != nil || result.Network == nil || result.Network.ByJwt == nil {
		t.Fatalf("%s could not sign in: %+v", email, result.Error)
	}
	signedIn, err := session.ParseByJwt(ctx, *result.Network.ByJwt)
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + *result.Network.ByJwt, signedIn
}

// Holds that the email and the password sign nobody in.
func (self *notice7World) requireNoSignIn(ctx context.Context, t testing.TB, when string, email string, password string) {
	t.Helper()
	status, body, err := self.api.Call(ctx, http.MethodPost, "/auth/login-with-password", "",
		&model.AuthLoginWithPasswordArgs{UserAuth: email, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	result := &model.AuthLoginWithPasswordResult{}
	if status == http.StatusOK && json.Unmarshal(body, result) == nil && result.Network != nil {
		t.Errorf("%s: %s still signs in", when, email)
	}
}

// The person's own way from the network of one sign-in to another they belong to; "" where the API names no such access.
func (self *notice7World) switchTo(ctx context.Context, t testing.TB, bearer string, networkId server.Id) string {
	t.Helper()
	var result controller.NetworkSwitchResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/network-switch", bearer, &controller.NetworkSwitchArgs{NetworkId: networkId}, &result)
	if result.Error != nil || result.ByJwt == "" {
		return ""
	}
	return "Bearer " + result.ByJwt
}

// Whether the API still takes each session, held to want.
func (self *notice7World) requireSessions(ctx context.Context, t testing.TB, when string, want bool, sessions map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(sessions)) {
		status, _, err := self.api.Call(ctx, http.MethodGet, "/network/user", sessions[name], nil)
		if err != nil {
			t.Fatal(err)
		}
		if signedIn := status == http.StatusOK; signedIn != want || !want && status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Errorf("%s: %s answers HTTP %d, want signed in %t", when, name, status, want)
		}
	}
}

// Moves the person of bearer to a new address, confirmed at both, and says whether the API answered that their other
// sessions there ended.
func (self *notice7World) changeEmail(ctx context.Context, t testing.TB, bearer string, email string, newEmail string) bool {
	t.Helper()
	var started controller.AuthEmailChangeResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/email-change", bearer, &controller.AuthEmailChangeArgs{NewEmail: newEmail}, &started)
	if started.Error != nil {
		t.Fatalf("the change of %s was refused: %+v", email, started.Error)
	}
	var confirmed controller.AuthEmailChangeConfirmResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/email-change/confirm", bearer, &controller.AuthEmailChangeConfirmArgs{
		CurrentCode: self.mailbox.code(t, email), NewCode: self.mailbox.code(t, newEmail),
	}, &confirmed)
	if confirmed.Error != nil || !confirmed.Complete || confirmed.Email != newEmail {
		t.Fatalf("the change of %s to %s: %+v, %+v", email, newEmail, confirmed, confirmed.Error)
	}
	return confirmed.OtherSessionsSignedOut
}

// The code to reset a password with, sent to email.
func (self *notice7World) resetCode(ctx context.Context, t testing.TB, email string) string {
	t.Helper()
	var reset controller.AuthPasswordResetResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/password-reset", "",
		&controller.AuthPasswordResetArgs{UserAuth: email, ResultErrors: true}, &reset)
	if reset.Error != nil {
		t.Fatalf("no reset code for %s: %+v", email, reset.Error)
	}
	return self.mailbox.code(t, email)
}

// Resets the password with the code sent to email.
func (self *notice7World) resetPassword(ctx context.Context, t testing.TB, email string, password string) {
	t.Helper()
	code := self.resetCode(ctx, t, email)
	var set controller.AuthPasswordSetResult
	site1LoginCall(t, ctx, self.api, http.MethodPost, "/auth/password-set", "",
		&model.AuthPasswordSetArgs{ResetCode: code, Password: password}, &set)
	if set.Error != nil {
		t.Fatalf("the password of %s was not reset: %+v", email, set.Error)
	}
}

// The same reset at the next point of the case. Where a chaos run loses the answer to the new password, the code that set it
// sets nothing more: the case goes on with one change, one notice and one mail.
func (self *notice7World) resetPasswordOnce(ctx context.Context, t testing.TB, qualification *userReviewQualification, email string, password string) {
	t.Helper()
	code := ""
	status, body, lost := qualification.loseAnswer(t, self.World, "/auth/password-set", func() (int, []byte, error) {
		if code == "" {
			code = self.resetCode(ctx, t, email)
		}
		return self.api.Call(ctx, http.MethodPost, "/auth/password-set", "", &model.AuthPasswordSetArgs{ResetCode: code, Password: password})
	})
	if !lost {
		self.resetPassword(ctx, t, email, password)
		return
	}
	if status != http.StatusBadRequest {
		t.Errorf("the code that had set %s's password was taken again: HTTP %d %s", email, status, body)
	}
}

// What an Owner confirms to delete the Team.
func (self *notice7Team) deletion(member *WorldTeamMember) *model.DeleteNetworkTeamArgs {
	return &model.DeleteNetworkTeamArgs{NetworkId: self.NetworkId, NetworkName: self.networkName, MemberId: server.Id(member.MemberId)}
}

// Asks for the Team's deletion as member confirms it on their screen.
func (self *notice7World) deleteTeam(ctx context.Context, t testing.TB, team *notice7Team, member *WorldTeamMember) (int, *controller.NetworkRemoveResult) {
	t.Helper()
	defer serveNoticeStripe(t, team.NetworkId)()
	status, body, err := self.api.Call(ctx, http.MethodPost, "/network/team-delete", member.Root, team.deletion(member))
	if err != nil {
		t.Fatal(err)
	}
	result := &controller.NetworkRemoveResult{}
	if status == http.StatusOK {
		if err := json.Unmarshal(body, result); err != nil {
			t.Fatal(err)
		}
	}
	return status, result
}

// The memberships the server holds in the Team, each by its role.
func (self *notice7Team) roles(ctx context.Context, t testing.TB) map[server.Id]string {
	t.Helper()
	roles, err := worldNetworkMemberRoles(ctx, self.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	return roles
}

// Refuses the commit of the first removal that gives a person a network, and only at the commit.
func refuseNotice7Network(ctx context.Context) (restore func()) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE FUNCTION notice7_refuse_commit() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'the case refuses this commit' USING ERRCODE = 'P0001'; END $$
		`))
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE CONSTRAINT TRIGGER notice7_refuse_commit AFTER INSERT ON network
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION notice7_refuse_commit()
		`))
	})
	return func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DROP TRIGGER notice7_refuse_commit ON network`))
			server.RaisePgResult(tx.Exec(ctx, `DROP FUNCTION notice7_refuse_commit()`))
		})
	}
}

// Holds what a person left with no network was given to one empty network of their own, where each sign-in lands and
// from which nothing of the old Team opens.
func (self *notice7World) requireGivenNetwork(ctx context.Context, t testing.TB, how string, team *notice7Team, anaId sidecar.Id) {
	t.Helper()
	ana := team.ana
	networks := notice7Networks(ctx, ana.UserId)
	if len(networks) != 1 {
		t.Fatalf("%s left Ana with the networks %v, want one", how, networks)
	}
	given := slices.Collect(maps.Keys(networks))[0]
	if given == team.NetworkId || !notice7GivenName.MatchString(networks[given]) {
		t.Errorf("%s gave Ana the network %s %q", how, given, networks[given])
	}
	held := ""
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT format('%s clients, %s members, %s admin events, %s balances',
				(SELECT count(*) FROM network_client WHERE network_id = $1),
				(SELECT count(*) FROM network_member WHERE network_id = $1),
				(SELECT count(*) FROM network_admin_event WHERE network_id = $1),
				(SELECT count(*) FROM transfer_balance WHERE network_id = $1))
		`, given).Scan(&held))
	})
	if held != "0 clients, 0 members, 0 admin events, 0 balances" || model.GetNetworkTeam(ctx, given) != nil {
		t.Errorf("the network %s gave Ana is not empty: %s", how, held)
	}
	if head, err := model.GetNetworkAclHead(ctx, given); err != nil || head != nil {
		t.Errorf("the network %s gave Ana has a config: %+v, %v", how, head, err)
	}

	// Two sign-ins land in the one network, and neither reaches the Team.
	for range 2 {
		bearer, signedIn := self.signIn(ctx, t, ana.Email, notice7Password)
		if signedIn.NetworkId != given || signedIn.MemberId != nil || signedIn.UserId != ana.UserId {
			t.Errorf("after %s Ana's sign-in is for network %s, membership %v", how, signedIn.NetworkId, signedIn.MemberId)
		}
		if self.switchTo(ctx, t, bearer, team.NetworkId) != "" {
			t.Errorf("after %s Ana switched back to the old Team", how)
		}
		status, _, err := self.api.Call(ctx, http.MethodGet, "/sidecar/identity/"+anaId.String(), bearer, nil)
		if err != nil || status == http.StatusOK {
			t.Errorf("after %s Ana read her old device in the Team: HTTP %d, %v", how, status, err)
		}
	}
	if again := notice7Networks(ctx, ana.UserId); !maps.Equal(again, networks) {
		t.Errorf("signing in after %s moved Ana's networks from %v to %v", how, networks, again)
	}
}

// One way a Team's first Owner loses her membership by another's act.
type notice7Removal struct {
	how string
	// a device of Ben's signs it
	signed bool
	// asks once, and says whether the server did it
	ask func(ctx context.Context, t testing.TB, world *notice7World, team *notice7Team) bool
}

// Every way a device's access to a network ends.
func newNotice7Removals() []*notice7Removal {
	return []*notice7Removal{{
		how:    "the Owner's removal",
		signed: true,
		ask: func(ctx context.Context, t testing.TB, world *notice7World, team *notice7Team) bool {
			return team.DenyMember(ctx, team.ben, team.ana) == nil
		},
	}, {
		how: "the directory's removal",
		ask: func(ctx context.Context, t testing.TB, world *notice7World, team *notice7Team) bool {
			t.Helper()
			var token model.NetworkScimTokenResult
			site1LoginCall(t, ctx, world.api, http.MethodPost, "/network/scim-token", team.ben.Root, &model.NetworkScimTokenArgs{}, &token)
			if token.Error != nil || token.ScimBearer == "" {
				t.Fatalf("no directory credential for the Team: %+v", token.Error)
			}
			status, _, err := world.api.Call(ctx, http.MethodPatch,
				"/scim/v2/"+team.NetworkId.String()+"/Users/"+team.ana.MemberId.String(), "Bearer "+token.ScimBearer, map[string]any{
					"schemas":    []string{userTeamScimPatchSchema},
					"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
				})
			if err != nil {
				t.Fatal(err)
			}
			return status == http.StatusOK
		},
	}, {
		// Ana is an ordinary member by then
		how:    "the signed removal",
		signed: true,
		ask: func(ctx context.Context, t testing.TB, world *notice7World, team *notice7Team) bool {
			t.Helper()
			benDevice := team.ben.Devices()[0]
			if _, err := team.FileStatement(ctx, benDevice, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
				Owners: [][]byte{team.ben.MemberId.Bytes()}, Threshold: 1,
			}); err != nil {
				t.Fatalf("Ben could not sign himself the only Owner: %v", err)
			}
			if err := team.AwaitServerRole(ctx, team.ana, model.NetworkMemberRoleMember); err != nil {
				t.Fatal(err)
			}
			if _, err := team.RevokeMember(ctx, benDevice, team.ana); err != nil {
				t.Fatalf("Ben could not sign Ana's removal: %v", err)
			}
			awaitUserHelp(t, ctx, "the server's row of Ana's membership after the signed removal", func() bool {
				return model.GetNetworkMember(ctx, server.Id(team.ana.MemberId)) == nil
			})
			return true
		},
	}, {
		how: "the Team's deletion",
		ask: func(ctx context.Context, t testing.TB, world *notice7World, team *notice7Team) bool {
			status, result := world.deleteTeam(ctx, t, team, team.ben)
			return status == http.StatusOK && result.Error == nil
		},
	}}
}

// Another Owner, an ordinary member and the first Owner of a network that became a Team.
func TestE2eUserNotice7(t *testing.T) {
	qualification := qualifyUserReview(t, "NOTICE-7", 3)
	closing := newCaseClose(t, "NOTICE-7", nil)
	closing.leaveOut("the case counts each notice, session, membership and network by its row", sidecartest.CaseCheckOnce)
	closing.leaveOut("nobody in the case spends or is charged", sidecartest.CaseCheckMoney)
	closing.leaveOut("a deleted Team's signed log goes with it", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		world := &notice7World{World: NewWorld(t, settings), mailbox: &notice7Mailbox{codes: map[string]string{}}, readNoticeIds: []server.Id{}}
		defer world.Close()
		world.api = world.T3().Api()
		previousSender := controller.GetAWSMessageSender()
		controller.SetMessageSender(world.mailbox)
		defer controller.SetMessageSender(previousSender)
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		// each sign-in is a session of its own, so that a change can end the others and keep the one it was made in
		defer session.Testing_SetSessionCreationEnabled(true)()

		// 1. Cleo has a network of her own beside the Team, Ana's own network is the Team, and Uri knows none of them.
		team := world.newTeam(ctx, t, "notice-fields", 1)
		ana, ben := team.ana, team.ben
		cleo := world.addMember(ctx, t, team, "notice-cleo", 0)
		// step 2 removes Dov, who joins now: Ana's new password signs out the laptop she admits people on
		dov := world.addMember(ctx, t, team, "notice-dov", 0)
		uri, err := world.NewPerson(ctx, "notice-uri")
		if err != nil {
			t.Fatal(err)
		}
		signIn := func(who string, person *WorldPerson, networkId server.Id, memberId *server.Id) string {
			t.Helper()
			bearer, signedIn := world.signIn(ctx, t, person.Email, notice7Password)
			if signedIn.NetworkId != networkId || (signedIn.MemberId == nil) != (memberId == nil) || memberId != nil && *signedIn.MemberId != *memberId {
				t.Fatalf("%s's sign-in is for network %s, membership %v", who, signedIn.NetworkId, signedIn.MemberId)
			}
			return bearer
		}
		anaMemberId := server.Id(ana.MemberId)
		cleoHome := signIn("Cleo", cleo.WorldPerson, cleo.PersonalNetworkId, nil)
		cleoOther := map[string]string{"Cleo's other session at home": signIn("Cleo", cleo.WorldPerson, cleo.PersonalNetworkId, nil)}
		cleoTeam := world.switchTo(ctx, t, cleoHome, team.NetworkId)
		anaTeam := signIn("Ana", ana.WorldPerson, team.NetworkId, &anaMemberId)
		anaOther := map[string]string{"Ana's other session in the Team": signIn("Ana", ana.WorldPerson, team.NetworkId, &anaMemberId)}
		benHome := signIn("Ben", ben.WorldPerson, ben.PersonalNetworkId, nil)
		others := map[string]string{
			"Ben's session at home": benHome, "Ben's session in the Team": world.switchTo(ctx, t, benHome, team.NetworkId),
			"Uri's session": signIn("Uri", uri, uri.PersonalNetworkId, nil),
		}
		world.requireSessions(ctx, t, "before any change", true, others)
		world.requireSessions(ctx, t, "before any change", true, map[string]string{"Cleo in the Team": cleoTeam, "Ana in the Team": anaTeam})
		bystanders := map[string]server.Id{"the owner of record": team.ownerOfRecord, "Ben": ben.UserId, "Uri": uri.UserId}
		before := map[string]string{}
		for who, userId := range bystanders {
			before[who] = notice7Account(ctx, userId)
		}
		if owner := before["the owner of record"]; !strings.HasPrefix(owner, string(model.AuthTypeTeamOwnerOfRecord)+"|none|") || !strings.HasSuffix(owner, "|no password") {
			t.Errorf("the Team's owner of record has a sign-in: %q", owner)
		}
		requireBystanders := func(when string) {
			t.Helper()
			world.requireSessions(ctx, t, when, true, others)
			for _, who := range slices.Sorted(maps.Keys(bystanders)) {
				if after := notice7Account(ctx, bystanders[who]); after != before[who] {
					t.Errorf("%s: %s's account changed from %q to %q", when, who, before[who], after)
				}
			}
		}
		requireNotices := func(when string, want ...string) {
			t.Helper()
			slices.Sort(want)
			if notices := world.notices(ctx); !slices.Equal(notices, want) {
				t.Errorf("%s: the notices are %q, want %q", when, notices, want)
			}
		}
		notice := func(template string, address string, networkId server.Id) string {
			return fmt.Sprintf("%s to %s of %s", template, address, networkId)
		}
		requireNotices("before any change")

		const cleoNew, anaNew = "cleo@notice7.example", "ana@notice7.example"
		const cleoPassword, anaPassword = "Cleo7-harbour-lamp", "Ana7-meadow-stile"
		if !world.changeEmail(ctx, t, cleoHome, cleo.Email, cleoNew) {
			t.Error("Cleo's change of address left her other session at home signed in")
		}
		requireNotices("Cleo's new address",
			notice(model.SecuritySignInTemplateName, cleo.Email, cleo.PersonalNetworkId), notice(model.SecuritySignInTemplateName, cleoNew, cleo.PersonalNetworkId))
		world.requireSessions(ctx, t, "after Cleo's new address", true, map[string]string{"the session she changed it in": cleoHome})
		world.requireSessions(ctx, t, "after Cleo's new address", false, cleoOther)
		requireBystanders("after Cleo's new address")

		// Ana's sign-in belongs to the Team's network. Its sessions are everyone's there, so what the answer says of
		// her other one has to be what happened to it.
		ended := world.changeEmail(ctx, t, anaTeam, ana.Email, anaNew)
		requireNotices("Ana's new address",
			notice(model.SecuritySignInTemplateName, ana.Email, team.NetworkId), notice(model.SecuritySignInTemplateName, anaNew, team.NetworkId))
		world.requireSessions(ctx, t, "after Ana's new address", true, map[string]string{"the session she changed it in": anaTeam, "Cleo's session at home": cleoHome})
		world.requireSessions(ctx, t, fmt.Sprintf("after Ana's new address, whose answer says that her other sessions ended: %t", ended), !ended, anaOther)
		requireBystanders("after Ana's new address")

		world.resetPasswordOnce(ctx, t, qualification, cleoNew, cleoPassword)
		requireNotices("Cleo's new password", notice(model.AuthPasswordSetTemplateName, cleoNew, cleo.PersonalNetworkId))
		world.requireSessions(ctx, t, "after Cleo's new password", false, map[string]string{"Cleo at home": cleoHome, "Cleo in the Team": cleoTeam})
		world.requireSessions(ctx, t, "after Cleo's new password", true, map[string]string{"Ana in the Team": anaTeam})
		requireBystanders("after Cleo's new password")
		world.resetPassword(ctx, t, anaNew, anaPassword)
		requireNotices("Ana's new password", notice(model.AuthPasswordSetTemplateName, anaNew, team.NetworkId))
		maps.Copy(anaOther, map[string]string{"the session Ana changed her address in": anaTeam})
		world.requireSessions(ctx, t, "after Ana's new password", false, anaOther)
		requireBystanders("after Ana's new password")

		// The mail goes to the same two addresses, and only the new sign-ins work.
		mailSession := session.Testing_CreateClientSession(ctx, nil)
		defer mailSession.Cancel()
		if _, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mailSession); err != nil {
			t.Fatal(err)
		}
		if sent, want := world.mailbox.take(model.AuthPasswordSetTemplateName), []string{
			model.AuthPasswordSetTemplateName + " to " + anaNew, model.AuthPasswordSetTemplateName + " to " + cleoNew,
		}; !slices.Equal(sent, want) {
			t.Errorf("the password mail went as %q, want %q", sent, want)
		}
		world.requireNoSignIn(ctx, t, "after both changes", cleo.Email, notice7Password)
		world.requireNoSignIn(ctx, t, "after both changes", cleoNew, notice7Password)
		world.requireNoSignIn(ctx, t, "after both changes", anaNew, notice7Password)
		cleoHome, signedIn := world.signIn(ctx, t, cleoNew, cleoPassword)
		if signedIn.NetworkId != cleo.PersonalNetworkId || signedIn.MemberId != nil {
			t.Errorf("Cleo's new sign-in is for network %s", signedIn.NetworkId)
		}
		if cleo.Root = world.switchTo(ctx, t, cleoHome, team.NetworkId); cleo.Root == "" {
			t.Fatal("Cleo's new sign-in no longer reaches the Team")
		}
		ana.Root, signedIn = world.signIn(ctx, t, anaNew, anaPassword)
		if signedIn.NetworkId != team.NetworkId || signedIn.MemberId == nil || *signedIn.MemberId != anaMemberId {
			t.Errorf("Ana's new sign-in is for network %s, membership %v", signedIn.NetworkId, signedIn.MemberId)
		}
		t.Log("Each change was told to that person's own addresses, and each new password ended that person's sessions in every network and nobody else's.")

		// 2. Each way another person's act ends the first Owner's membership, each in a Team of its own.
		for i, removal := range newNotice7Removals() {
			benDeviceCount := 0
			if removal.signed {
				benDeviceCount = 1
			}
			old := world.newTeam(ctx, t, fmt.Sprintf("notice-left-%d", i), benDeviceCount)
			anaId, anaMember := old.anaDevice.Sidecar().Identity().SidecarId, server.Id(old.ana.MemberId)
			// a note of the Team's, which her laptop opens while she belongs to it
			notes, err := old.CreateRepo(ctx, old.anaDevice, protocol.RepoKind_REPO_KIND_GENERAL)
			if err != nil {
				t.Fatal(err)
			}
			writeUserLife4File(ctx, t, notes, notice7NotePath, notice7Note, false)
			readUserLife4File(ctx, t, notes, notice7NotePath, notice7Note)
			closing.Screens().Showed(notice7AnaScreen, "the Team's note", notice7Note)
			left, _ := world.signIn(ctx, t, old.ana.Email, notice7Password)
			leaving := map[string]string{"Ana's session in the Team": left}
			benNetworks := notice7Networks(ctx, old.ben.UserId)
			if i == 0 {
				// the first ask fails at its commit
				roles := old.roles(ctx, t)
				restore := refuseNotice7Network(ctx)
				if removal.ask(ctx, t, world, old) {
					t.Errorf("%s answered that it was done when its commit failed", removal.how)
				}
				restore()
				if after := old.roles(ctx, t); !maps.Equal(after, roles) {
					t.Errorf("the failed commit moved the Team's memberships from %v to %v", roles, after)
				}
				if networks := notice7Networks(ctx, old.ana.UserId); len(networks) != 0 {
					t.Errorf("the failed commit left Ana the networks %v", networks)
				}
				world.requireSessions(ctx, t, "after the failed commit", true, leaving)
				requireUserLife4Identity(ctx, t, world.api, anaId, old.anaDevice.Bearer(), true)
			}
			if !removal.ask(ctx, t, world, old) {
				t.Fatalf("%s was refused", removal.how)
			}
			if model.GetNetworkMember(ctx, anaMember) != nil {
				t.Errorf("%s left Ana's membership in place", removal.how)
			}
			world.requireSessions(ctx, t, "after "+removal.how, false, leaving)
			// a read token lives 15 minutes (§7.8), and she is given no other
			requireUserLife4ReadRefused(ctx, t, world.api, old.anaDevice, notes, notice7NotePath)
			requireUserLife4Identity(ctx, t, world.api, anaId, old.anaDevice.Bearer(), false)
			world.requireGivenNetwork(ctx, t, removal.how, old, anaId)
			if after := notice7Networks(ctx, old.ben.UserId); len(after) != 1 || !maps.Equal(after, benNetworks) {
				t.Errorf("%s moved Ben's own networks from %v to %v", removal.how, benNetworks, after)
			}
			if deleted, want := model.IsNetworkDeleted(ctx, old.NetworkId), i == len(newNotice7Removals())-1; deleted != want {
				t.Errorf("after %s the Team is deleted: %t", removal.how, deleted)
			}
		}
		// a member who has a network keeps it and is given none
		dovNetworks := notice7Networks(ctx, dov.UserId)
		dovRemoval, err := team.RemovalArgs(ctx, ben, dov)
		if err != nil {
			t.Fatal(err)
		}
		if status, body, lost := qualification.loseAnswer(t, world.World, "/network/member-remove", func() (int, []byte, error) {
			return world.api.Call(ctx, http.MethodPost, "/network/member-remove", ben.Root, dovRemoval)
		}); lost {
			// Ben asks again and hears that nobody is left to remove
			again := &controller.RemoveNetworkMemberResult{}
			if status != http.StatusOK || json.Unmarshal(body, again) != nil || again.Error == nil || again.Error.Message != model.ErrNetworkMemberNotFound.Error() {
				t.Errorf("Dov's removal asked again answered HTTP %d %s", status, body)
			}
			if model.GetNetworkMember(ctx, server.Id(dov.MemberId)) != nil {
				t.Error("the removal whose answer was lost left Dov's membership in place")
			}
		} else if err := team.DenyMember(ctx, ben, dov); err != nil {
			t.Fatal(err)
		}
		if after := notice7Networks(ctx, dov.UserId); len(after) != 1 || !maps.Equal(after, dovNetworks) {
			t.Errorf("Dov's removal moved his own networks from %v to %v", dovNetworks, after)
		}
		t.Log("Each removal of a first Owner gave her one empty network, in the removal's transaction, where every sign-in lands. Ben and Dov kept their own.")

		// 3. Cleo is no Owner: she cannot delete the Team, and her own account goes without it.
		roles := team.roles(ctx, t)
		if status, result := world.deleteTeam(ctx, t, team, cleo); status != http.StatusForbidden || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Errorf("a member's deletion of the Team answered HTTP %d, %+v", status, result)
		}
		if after := team.roles(ctx, t); !maps.Equal(after, roles) || len(roles) != 3 {
			t.Errorf("a member's deletion of the Team moved its memberships from %v to %v", roles, after)
		}
		gone := deleteNoticeAccount(ctx, t, world.api, cleo.PersonalNetworkId, cleo.Root)
		if gone.Error != nil || gone.DeletedNetworkId == nil || *gone.DeletedNetworkId != cleo.PersonalNetworkId {
			t.Fatalf("Cleo's deletion of her account from the Team: %+v, %+v", gone, gone.Error)
		}
		delete(roles, server.Id(cleo.MemberId))
		if after := team.roles(ctx, t); !maps.Equal(after, roles) || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Errorf("Cleo's own deletion left the Team the memberships %v, want %v", after, roles)
		}
		if model.GetNetworkUser(ctx, cleo.UserId) != nil || !model.IsNetworkDeleted(ctx, cleo.PersonalNetworkId) {
			t.Error("Cleo's account or her own network outlived her deletion")
		}
		world.requireSessions(ctx, t, "after Cleo's deletion", false, map[string]string{"Cleo at home": cleoHome, "Cleo in the Team": cleo.Root})
		world.requireNoSignIn(ctx, t, "after Cleo's deletion", cleoNew, cleoPassword)

		// Ana goes while Ben is an Owner too. Her own network is the Team, which stays, and no other is made for her.
		if gone := deleteNoticeAccount(ctx, t, world.api, team.NetworkId, ana.Root); gone.Error != nil || gone.DeletedNetworkId != nil {
			t.Fatalf("Ana's deletion of her account: %+v, %+v", gone, gone.Error)
		}
		if model.GetNetworkUser(ctx, ana.UserId) != nil || len(notice7Networks(ctx, ana.UserId)) != 0 || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Error("Ana's deletion did not take her account alone")
		}
		requireBystanders("after both deletions")

		// Ben is the last Owner. The refusal changes nothing and says what to do first.
		refused := deleteNoticeAccount(ctx, t, world.api, ben.PersonalNetworkId, others["Ben's session in the Team"])
		if refused.Error == nil || refused.Error.Code != "last_team_owner" || refused.Error.TeamNetworkId == nil || *refused.Error.TeamNetworkId != team.NetworkId ||
			refused.Error.TeamNetworkName != team.networkName || refused.DeletedNetworkId != nil {
			t.Fatalf("the last Owner's deletion answered %+v, %+v", refused, refused.Error)
		}
		screens := closing.Screens()
		screens.Says(notice7AnaScreen, "the Team's note", notice7Note)
		closing.Plant(world.T3().Net().Capture(), "Team note", notice7Note)
		screens.Showed(notice7BenScreen, "the refused deletion", refused.Error.Message)
		screens.SaysError(notice7BenScreen, "the refused deletion", "last Owner", "Make another member Owner")
		if model.GetNetworkUser(ctx, ben.UserId) == nil || model.IsNetworkDeleted(ctx, ben.PersonalNetworkId) || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Error("the refused deletion removed something")
		}
		requireBystanders("after the refused deletion")

		// He takes the other way it names: the Team first, by its own confirmation, then his account.
		ben.Root = others["Ben's session in the Team"]
		if qualification.losesDeletion(ctx, t, world.World, team.NetworkId, ben.Root, "/network/team-delete", team.deletion(ben)) {
			if !model.IsNetworkDeleted(ctx, team.NetworkId) {
				t.Fatal("the Team outlived the deletion whose answer was lost")
			}
		} else if status, result := world.deleteTeam(ctx, t, team, ben); status != http.StatusOK || result.Error != nil || !model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatalf("the Owner's deletion of the Team answered HTTP %d, %+v", status, result.Error)
		}
		if model.GetNetworkUser(ctx, ben.UserId) == nil || len(notice7Networks(ctx, ben.UserId)) != 1 {
			t.Error("the Team's deletion took Ben's own account or network")
		}
		if gone := deleteNoticeAccount(ctx, t, world.api, ben.PersonalNetworkId, benHome); gone.Error != nil || gone.DeletedNetworkId == nil || *gone.DeletedNetworkId != ben.PersonalNetworkId {
			t.Fatalf("Ben's deletion once the Team was gone: %+v, %+v", gone, gone.Error)
		}
		world.requireSessions(ctx, t, "at the end", true, map[string]string{"Uri's session": others["Uri's session"]})
		if after := notice7Account(ctx, uri.UserId); after != before["Uri"] {
			t.Errorf("Uri's account changed from %q to %q", before["Uri"], after)
		}
		t.Log("Members' own deletions kept the Team. The last Owner was told what to do first, and only an Owner deleted it.")
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
