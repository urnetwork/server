//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-2 as Ana runs it from her phone: the company's identity provider and its directory, a newcomer who waits for
// her, and a leaver whose work stops at once.
//
// What a leaver's connections come to at their providers is DEC-15's: a removal by someone else ends the shared copy
// and asks a provider nothing (QD-1773), whatever TEAM-2's text says.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTeam2NotesSocket   = "ed-notes-fixture"
	userTeam2HandbookPath  = "staff/handbook.txt"
	userTeam2HandbookText  = "Synthetic staff handbook, for the people who work here."
	userTeam2StaffGroup    = "staff"
	userTeam2AuditorsGroup = "auditors"
)

// Ana connects the provider on her phone and may require it only once she herself comes in through it. Dee's first
// sign-in leaves her waiting; Ana invites the email the provider vouched for, reads Dee's safety number and admits her.
// The directory moves Dee between two groups, and Ana's signature changes the role. It deletes Ed, and his sign-in,
// client, listener and reads end, and his laptop says that it is out. Then the company leaves its provider: Ana reads on
// her phone whose access stays open without it before she takes it away.
func TestE2eUserTeam2MovesDeeAndCutsOffEd(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-2", 4, "")
	closing := newCaseClose(t, "TEAM-2", nil)
	closing.leaveOut("the case moves people and reads one small file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each signature in the network's own log", sidecartest.CaseCheckRecord)
	closing.leaveOut("each membership, role and removal is read where it lands", sidecartest.CaseCheckOnce)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
			settings.CaseClose = closing
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		// the provider sends people back to this world's api
		t.Setenv("WARP_DOMAIN", strings.TrimPrefix(world.apiOrigin(), "https://api."))
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "it-team", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "open Ana's team", err, nil)
		}
		leaver := &userTeam2Leaver{world: world, team: team, closing: closing, ana: team.Owner.Devices()[0], person: newCasePerson(closing, "ana", nil)}
		phone, closePhone := openUserDecTeamPhone(ctx, t, world, strings.TrimPrefix(team.Owner.Root, "Bearer "))
		defer closePhone()
		userFindAdmitPhone(ctx, t, leaver.ana, phone.app)
		leaver.phone, leaver.api = phone.app, phone.space.GetApi()
		leaver.signed("repo_create(directory) by Ana's laptop")
		leaver.signed("sidecar_admit by Ana's laptop")

		leaver.connect(ctx, t)
		dee := leaver.admitDee(ctx, t)
		defer dee.close()
		leaver.moveDee(ctx, t, dee, qualification)
		ed := leaver.startEd(ctx, t)
		leaver.deleteEd(ctx, t, dee, ed, qualification)
		leaver.replaceBearer(ctx, t, dee, ed)
		leaver.leaveProvider(ctx, t, dee, qualification)

		closing.expect(&caseNetwork{
			network: team.T3Network, client: leaver.ana.Follower().Client(), deviceNames: map[sidecar.Id]string{
				leaver.ana.Sidecar().Identity().SidecarId: "Ana's laptop", phone.app.Core().Identity().SidecarId: "Ana's phone",
				dee.phone.app.Core().Identity().SidecarId: "Dee's phone", ed.device.Sidecar().Identity().SidecarId: "Ed's laptop",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: leaver.statements,
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Ana's team, the IdP its people sign in through, the directory that says who they are, and what the case expects the
// team's log to hold.
type userTeam2Leaver struct {
	world   *World
	team    *WorldTeam
	closing *caseClose
	person  *casePerson
	// Ana's laptop, whose follower the case reads the log by, and her phone's app with the api it is signed in to
	ana   *sidecart3.T3Device
	phone *sdk.Sidecar
	api   *sdk.Api

	oidc     *userTeamIdp
	idpId    string
	scim     *sidecartest.ScimClient
	staff    *sidecartest.ScimGroup
	auditors *sidecartest.ScimGroup
	// every signature the case makes, in the log's order
	statements []string
}

// What the Team screen answers for the provider and the directory.
type userTeam2Answer struct {
	userDecTeamAnswer
	IdpId       string `json:"idp_id"`
	SsoRequired bool   `json:"sso_required"`
	ScimBearer  string `json:"scim_bearer"`
	ScimUrl     string `json:"scim_url"`
	ScimOn      bool   `json:"scim_on"`
}

// Reads the answer to something done in Ana's app, which has to have worked.
func userTeam2Act(t testing.TB, what string, answer string, err error) *userTeam2Answer {
	t.Helper()
	decoded := &userTeam2Answer{}
	if err != nil || json.Unmarshal([]byte(answer), decoded) != nil {
		t.Fatalf("%s was answered by %d bytes: %v", what, len(answer), err)
	}
	return decoded
}

// Expects one more statement in the team's log.
func (self *userTeam2Leaver) signed(statement string) {
	self.statements = append(self.statements, statement)
}

// An entry of the team's log, as Ana's app lists it.
type userTeam2AdminEvent struct {
	Action   string    `json:"action"`
	TargetId server.Id `json:"target_id"`
}

// The team's whole log on Ana's phone, oldest entry first, and the answer that held it.
func (self *userTeam2Leaver) adminEvents(t testing.TB) (string, []*userTeam2AdminEvent) {
	t.Helper()
	log, err := self.phone.Team().AdminEvents(`{"after":0,"limit":100}`)
	page := &struct {
		userDecTeamAnswer
		Events []*userTeam2AdminEvent `json:"events"`
		More   bool                   `json:"more"`
	}{}
	if err != nil || json.Unmarshal([]byte(log), page) != nil || !page.Ok || page.More {
		t.Fatalf("Ana's app does not read the team's log: %d bytes, %v", len(log), err)
	}
	return log, page.Events
}

// 1. The provider, the rule that everybody uses it, and the directory's bearer with two groups.
func (self *userTeam2Leaver) connect(ctx context.Context, t testing.TB) {
	t.Helper()
	require := func() *userTeam2Answer {
		answer, err := self.phone.Team().SetSsoRequired(`{"required":true}`)
		return userTeam2Act(t, "requiring the provider", answer, err)
	}
	if early := require(); early.Ok || early.Code != sdk.SidecarTeamErrorNoProvider {
		t.Errorf("Ana requires a provider she has not connected: ok %t, %s, %q", early.Ok, early.Code, early.Message)
	}
	self.oidc = newUserTeamIdp(t, self.world)
	request, err := json.Marshal(map[string]string{
		"issuer": self.oidc.issuer.Issuer(), "client_id": "synthetic-team-client",
		"client_auth": string(model.NetworkIdpClientAuthClientSecret), "client_secret": self.oidc.secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.phone.Team().AddIdp(string(request))
	added := userTeam2Act(t, "connecting the provider", answer, err)
	if !added.Ok || added.IdpId == "" {
		t.Fatalf("Ana connects the provider: %q, %s", added.Code, added.Message)
	}
	self.idpId = added.IdpId
	self.oidc.verifyDomain(ctx, t, self.team)
	// Ana hands api the secret in this one request, and nothing else may hold it
	capture := self.closing.currentCapture()
	capture.AddSecret("team_idp_client_secret", []byte(self.oidc.secret))
	if err := capture.ExpectCredential("team_idp_client_secret", sidecartest.PrivacyClassHandler, "api request body"); err != nil {
		t.Fatal(err)
	}

	// she would lock herself out of her own team
	if early := require(); early.Ok || early.Code != sdk.SidecarTeamErrorOwnSignInFirst {
		t.Errorf("Ana requires a provider she never came in through: ok %t, %s, %q", early.Ok, early.Code, early.Message)
	}
	self.oidc.signInOwner(t, ctx, self.team)
	if required := require(); !required.Ok || !required.SsoRequired {
		t.Fatalf("Ana requires the provider: %q, %s", required.Code, required.Message)
	}
	// this call made the rule: the team's log ends with it, and holds no other
	_, events := self.adminEvents(t)
	made := slices.DeleteFunc(slices.Clone(events), func(event *userTeam2AdminEvent) bool { return event.Action != model.AdminEventActionSsoRequiredOn })
	if len(made) != 1 || events[len(events)-1] != made[0] {
		t.Fatalf("the team's log holds the rule %d times, among %d entries", len(made), len(events))
	}
	shown := ""
	awaitUserDecTeam(ctx, t, self.phone, "that the team requires its provider", func(*userDecTeam) bool {
		shown, err = self.phone.Team().State()
		return err == nil && strings.Contains(shown, `"sso_required":true`)
	})
	self.closing.Screens().Showed("ana's phone", "Team", shown)
	self.closing.Screens().Says("ana's phone", "Team", `"sso_required":true`)

	answer, err = self.phone.Team().SetScimToken(`{}`)
	issued := userTeam2Act(t, "the directory's bearer", answer, err)
	target, parseErr := url.Parse(issued.ScimUrl)
	if !issued.Ok || !issued.ScimOn || issued.ScimBearer == "" || parseErr != nil {
		t.Fatalf("Ana makes the directory's bearer: %q, %s, %v", issued.Code, issued.Message, parseErr)
	}
	self.scim = sidecartest.NewScimClient(&sidecartest.ScimClientArgs{
		HttpClient: self.world.apiClient(), Url: self.world.apiOrigin() + target.Path, Bearer: issued.ScimBearer,
	})
	for _, group := range []struct {
		name string
		to   **sidecartest.ScimGroup
	}{{userTeam2StaffGroup, &self.staff}, {userTeam2AuditorsGroup, &self.auditors}} {
		if *group.to, err = self.scim.CreateGroup(ctx, group.name); err != nil {
			t.Fatalf("the directory makes the group %s: %v", group.name, err)
		}
	}
	userTeamIdpDesignateSigner(t, ctx, self.team, self.ana)
}

// A person of the company the provider knows, by a subject that is not their email, and by the address the company gave
// them, which is another than their own account's: the invitation goes to that one.
func (self *userTeam2Leaver) newPerson(ctx context.Context, t testing.TB, name string) *WorldPerson {
	t.Helper()
	person, err := self.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	person.Email = name + "@" + userTeamIdpStaffDomain
	if err := self.oidc.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: name, Subject: "synthetic-" + name + "-subject", Email: person.Email}); err != nil {
		t.Fatal(err)
	}
	return person
}

// A person's sign-in leaves them waiting, and Ana's invitation to the email the provider vouched for lets them in.
func (self *userTeam2Leaver) join(ctx context.Context, t testing.TB, person *WorldPerson) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	self.oidc.assertPending(t, ctx, self.team, self.ana, person)
	waiting := model.GetNetworkMemberOfUser(ctx, self.team.NetworkId, person.UserId)
	member, invite := self.oidc.admitPending(t, ctx, self.team, self.ana, person)
	self.signed("member_admit by Ana's laptop")
	if waiting == nil || member.MemberId != sidecar.Id(waiting.MemberId) {
		t.Fatalf("%s was let in as another membership than the one that waited", person.Name)
	}
	// Ana's phone lets a device of theirs in only once it has read their admission in the team's log
	log := self.ana.Follower().Client()
	if err := log.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	follower, err := self.phone.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := follower.WaitFor(ctx, log.Pin().GetVersion()); err != nil {
		t.Fatalf("Ana's phone does not read %s's admission: %v", person.Name, err)
	}
	return member, invite
}

// 2. Dee waits twice: for Ana's invitation, then with her phone until Ana has read its number on her own. Ana's yes signs
// the membership and lets the phone in.
func (self *userTeam2Leaver) admitDee(ctx context.Context, t testing.TB) *userTeam1AppPerson {
	t.Helper()
	dee := &userTeam1AppPerson{WorldPerson: self.newPerson(ctx, t, "dee"), close: func() {}}
	// the same email under another subject is nobody the team knows
	if err := self.oidc.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dee-email-alone", Subject: "synthetic-other-subject", Email: dee.Email}); err != nil {
		t.Fatal(err)
	}
	if alone := self.oidc.signIn(t, ctx, "dee-email-alone", ""); alone.Error != nil || !alone.LinkRequired || alone.Pending || alone.Linked || alone.ByJwt != "" {
		t.Errorf("an email alone signed in: %v", alone.Error)
	}
	self.oidc.assertPending(t, ctx, self.team, self.ana, dee.WorldPerson)
	waiting := model.GetNetworkMemberOfUser(ctx, self.team.NetworkId, dee.UserId)

	// Ana answers with an invitation to the email the provider vouched for, whose half after the # reaches no server
	invite := askUserTeam1Invite(t, self.phone, dee.WorldPerson, "member", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	bearer, secret, _ := strings.Cut(invite.Link, "#")
	self.closing.Plant(self.closing.currentCapture(), "the invitation's half after the #", secret)
	self.closing.Screens().Showed("dee's phone", "the invitation", invite.Link)
	self.closing.Screens().Says("dee's phone", "the invitation", bearer)
	keys := func() *s12SdkKeyStore {
		phone, closePhone := signInUserTeam1Phone(ctx, t, self.world, dee.PersonalRoot)
		defer closePhone()
		accepted := acceptUserTeam1Link(t, phone.app, invite.Link)
		if !accepted.Ok || accepted.NetworkId != self.team.NetworkId || !accepted.InviteKept {
			t.Fatalf("Dee accepts: ok %t, %s, kept %t", accepted.Ok, accepted.Message, accepted.InviteKept)
		}
		if waiting == nil || accepted.MemberId != waiting.MemberId {
			t.Fatal("Dee was let in as another membership than the one that waited")
		}
		dee.member = &WorldTeamMember{WorldPerson: dee.WorldPerson, MemberId: sidecar.Id(accepted.MemberId), Role: invite.Role}
		return phone.keyStore
	}()
	// the team takes no sign-in but its provider's, and her app joins on that one by the link it kept
	active := self.oidc.signIn(t, ctx, dee.Name, "")
	self.oidc.assertCredential(t, ctx, self.team, dee.member, active)
	dee.member.Root = "Bearer " + active.ByJwt
	dee.phone, dee.close = openUserTeam1TeamPhone(ctx, t, self.world, active.ByJwt, keys)
	if userTeam1KeepsLink(keys, invite.Link) {
		t.Error("Dee's phone keeps the link it joined by")
	}
	number := awaitUserTeam1Number(ctx, t, dee.phone.app, "Dee's phone")
	self.closing.Screens().Showed("dee's phone", "its number", number)
	self.closing.Screens().Says("dee's phone", "its number", number)
	self.person.approve(ctx, t, "ana's phone", self.phone, &casePersonCard{
		Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number, `"admit_role":"member"`},
	})
	self.signed("member_admit by Ana's phone")
	self.signed("sidecar_admit by Ana's phone")
	dee.config = userTeam1PhoneConfig(ctx, t, dee)
	requireUserTeam1Joined(ctx, t, self.team, dee, invite)
	if err := self.team.Sync(ctx, dee.config.Pin().GetVersion()); err != nil {
		t.Fatalf("the team's laptops follow Dee's admission: %v", err)
	}

	// the team's provider lets her into this team and into nothing else of hers
	switched := &controller.NetworkSwitchResult{}
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/auth/network-switch", dee.PersonalRoot,
		&controller.NetworkSwitchArgs{NetworkId: self.team.NetworkId}, http.StatusOK, switched)
	if switched.ByJwt != "" || switched.Error == nil || switched.Error.Message != model.ErrNetworkSsoRequired.Error() {
		t.Error("Dee's own password opened a team that requires its provider")
	}
	// her own network asks for her own sign-in
	back := &struct {
		Code string `json:"code"`
	}{}
	status, answer, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/auth/network-switch", dee.member.Root, &controller.NetworkSwitchArgs{NetworkId: dee.PersonalNetworkId})
	if err != nil || status != http.StatusForbidden || json.Unmarshal(answer, back) != nil || back.Code != session.OwnSignInCode {
		t.Errorf("the team's provider asked to open Dee's own network was answered %d %s, %v", status, answer, err)
	}
	return dee
}

// The directory moves Dee from one group to the other. Nothing of hers changes until an admin signs the role.
func (self *userTeam2Leaver) moveDee(ctx context.Context, t testing.TB, dee *userTeam1AppPerson, qualification *userTeamQualification) {
	t.Helper()
	if err := self.scim.AddMembers(ctx, self.staff.Id, dee.member.MemberId.String()); err != nil {
		t.Fatalf("the directory puts Dee in %s: %v", self.staff.DisplayName, err)
	}
	if err := self.scim.MoveMember(ctx, dee.member.MemberId.String(), self.staff.Id, self.auditors.Id); err != nil {
		t.Fatalf("the directory moves Dee to %s: %v", self.auditors.DisplayName, err)
	}
	answer, err := self.phone.Team().ScimChanges(`{}`)
	queued := struct {
		userDecTeamAnswer
		Changes []*struct {
			Kind     string `json:"kind"`
			MemberId string `json:"member_id"`
		} `json:"changes"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), &queued) != nil || !queued.Ok || len(queued.Changes) == 0 {
		t.Fatalf("Ana's phone shows no change of the directory's: %s, %v", answer, err)
	}
	self.closing.Screens().Showed("ana's phone", "directory changes", answer)
	if held := model.GetNetworkMemberOfUser(ctx, self.team.NetworkId, dee.UserId); held == nil || held.Role != model.NetworkMemberRoleMember {
		t.Error("the directory changed Dee's role by itself")
	}
	// Ana gives her the group's role on the same phone, once she has read there what that does
	page := openUserTeam1RolePage("ana's phone", self.phone, self.api, dee.member.MemberId)
	defer page.Close()
	planned, shown := page.plan(ctx, t, "auditor")
	if planned.FromRoleId != "member" || planned.SignaturesNeeded != 1 || planned.NeedsOwner || planned.NeededBefore != 0 || planned.NeededAfter != 0 ||
		!planned.CanConfirm {
		t.Fatalf("Ana reads what making Dee an auditor does: %s", shown)
	}
	self.closing.Screens().Showed("ana's phone", "the role change", shown)
	self.closing.Screens().Says("ana's phone", "the role change", `"to_role_id":"auditor"`)
	// api's answer to the role she signed is lost: her phone says that it is pending and posts it again
	pending := qualification.falls()
	lost := func() {}
	if pending {
		lost = qualification.put(t, self.world, userLostStatement(self.phone.Core().Identity().ClientId))
	}
	signed := page.confirm(ctx, t, planned)
	lost()
	want := sdk.SidecarTeamSignatureDone
	if pending {
		want = sdk.SidecarTeamSignaturePending
	}
	if signed.SignatureId != want {
		t.Fatalf("Ana makes Dee an auditor with the answer lost %t: the signature is %s, want %s", pending, signed.SignatureId, want)
	}
	if pending {
		userPostAgain(ctx, t, self.phone.Core())
	}
	entryVersion := userTeamTip(ctx, t, self.ana)
	dee.member.Role = bridge.MemberRole_MEMBER_ROLE_AUDITOR
	self.signed("member_admit by Ana's phone")
	if err := self.team.Sync(ctx, entryVersion); err != nil {
		t.Fatalf("the team's laptops follow Dee's new role: %v", err)
	}
	if err := self.team.AwaitServerRole(ctx, dee.member, model.NetworkMemberRoleAuditor); err != nil {
		t.Error(err)
	}
	state, err := dee.config.WaitFor(ctx, entryVersion)
	if err != nil {
		t.Fatalf("Dee's phone follows her new role: %v", err)
	}
	if state.Member(dee.member.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR {
		t.Error("Dee's own phone does not read her new role")
	}
}

// What Ed has at work when the directory lets him go.
type userTeam2Ed struct {
	member   *WorldTeamMember
	device   *sidecart3.T3Device
	repo     *sidecar.EvsRepo
	listener *sidecar.SocketListener
	flow     *userTeam4SocketFlow
}

// Puts Ed to work: in the directory's staff group, with a laptop in the team, the handbook he may read, and a socket
// of notes that Ana has open.
func (self *userTeam2Leaver) startEd(ctx context.Context, t testing.TB) *userTeam2Ed {
	t.Helper()
	member, invite := self.join(ctx, t, self.newPerson(ctx, t, "ed"))
	if err := self.scim.AddMembers(ctx, self.staff.Id, member.MemberId.String()); err != nil {
		t.Fatalf("the directory puts Ed in %s: %v", self.staff.DisplayName, err)
	}
	ed := &userTeam2Ed{member: member, device: userTeamIdpAdmitDevice(t, ctx, self.team, member, invite)}
	self.signed("sidecar_admit by Ana's laptop")

	repo, err := self.team.CreateRepo(ctx, self.ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	self.signed("repo_create by Ana's laptop")
	if _, err := self.team.Grant(ctx, self.ana, repo.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatal(err)
	}
	self.signed("repo_grant by Ana's laptop")
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userTeam2HandbookPath, Content: strings.NewReader(userTeam2HandbookText), Size: int64(len(userTeam2HandbookText))}); err != nil {
		t.Fatal(err)
	}
	self.closing.Plant(self.closing.currentCapture(), "the staff handbook", userTeam2HandbookText)
	if _, err := worldKeysAwaitGeneration(ctx, ed.device, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	evs, err := ed.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	ed.repo = evs.Repo(repo.RepoId())
	page, err := ed.read(ctx)
	if err != nil {
		t.Fatalf("Ed reads the handbook: %v", err)
	}
	self.closing.Screens().Showed("ed's laptop", "the handbook", page)
	self.closing.Screens().Says("ed's laptop", "the handbook", userTeam2HandbookText)

	installUserTeam4SocketKey(ctx, t, self.team, self.ana)
	rules, err := json.Marshal(map[string]any{"grants": []map[string]any{
		{"src": []string{"sidecar:" + ed.device.Sidecar().Identity().SidecarId.String()}, "dst": []string{"sock:" + userTeam2NotesSocket}, "allow": []string{"listen"}},
		{"src": []string{"sidecar:" + self.ana.Sidecar().Identity().SidecarId.String()}, "dst": []string{"sock:" + userTeam2NotesSocket}, "allow": []string{"dial"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.team.SaveAclPolicy(ctx, self.ana, string(rules)); err != nil {
		t.Fatalf("Ana lets Ed serve his notes: %v", err)
	}
	for _, device := range []*sidecart3.T3Device{self.ana, ed.device} {
		if err := self.world.StartSockets(ctx, device); err != nil {
			t.Fatalf("start %s's sockets: %v", device.Name, err)
		}
	}
	if ed.listener, err = self.world.Listen(ctx, ed.device, userTeam2NotesSocket, nil, nil); err != nil {
		t.Fatalf("Ed serves his notes: %v", err)
	}
	t.Cleanup(func() { ed.listener.Close() })
	ed.flow = openUserTeam4Socket(ctx, t, self.ana, ed.listener, userTeam2NotesSocket)
	ed.flow.exchange(t, "before Ed leaves")
	requireUserTeam2Account(t, ctx, self.world, member.Root, member.UserId)
	return ed
}

// The handbook as evs gives it to Ed's laptop now, and not a copy it kept.
func (self *userTeam2Ed) read(ctx context.Context) (string, error) {
	var body bytes.Buffer
	if _, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userTeam2HandbookPath, Fresh: true}, &body); err != nil {
		return "", err
	}
	return body.String(), nil
}

// The directory deletes Ed. The server refuses him from that answer on; the signature Ana's laptop makes by itself
// follows, ends what he had open and tells his laptop. A chaos run loses the answer to the one or the other: either way
// Ed is out from that request on, and the second one changes nothing more.
func (self *userTeam2Leaver) deleteEd(ctx context.Context, t testing.TB, dee *userTeam1AppPerson, ed *userTeam2Ed, qualification *userTeamQualification) {
	t.Helper()
	identity := ed.device.Sidecar().Identity()
	self.team.Retire(ed.device)
	self.expectEdGone(t, ed)
	asksAgain := func() {}
	if qualification.falls() {
		lost := qualification.put(t, self.world, sidecart3.T3ApiFault{Method: http.MethodDelete, Count: 1})
		err := self.scim.DeleteUser(ctx, ed.member.MemberId.String())
		var refused *sidecartest.ScimError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("the directory deletes Ed and hears %v, and the answer was lost", err)
		}
		lost()
		asksAgain = func() {
			// a directory takes the user it deletes for deleted where nobody knows him
			if err := self.scim.DeleteUser(ctx, ed.member.MemberId.String()); !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
				t.Errorf("the directory deletes Ed again: %v", err)
			}
		}
	} else if err := self.scim.DeleteUser(ctx, ed.member.MemberId.String()); err != nil {
		t.Fatalf("the directory deletes Ed: %v", err)
	}
	userTeamIdpApi(t, ctx, self.world, http.MethodGet, "/network/user", ed.member.Root, nil, http.StatusForbidden, nil)
	if model.GetNetworkMember(ctx, server.Id(ed.member.MemberId)) != nil || model.GetNetworkClient(ctx, server.Id(identity.ClientId)) != nil {
		t.Error("Ed's membership or his laptop's client outlived his deletion")
	}
	again := self.oidc.signIn(t, ctx, "ed", "")
	if again.ByJwt != "" {
		t.Error("the provider signed Ed in again after the directory deleted him")
	}
	asksAgain()
	// and to the directory he is nobody from then on, while his removal still waits for Ana's signature (RFC 7644 §3.6)
	if _, err := self.scim.User(ctx, ed.member.MemberId.String()); sidecartest.ScimStatusOf(err) != http.StatusNotFound {
		t.Errorf("the directory reads Ed after it deleted him: %v", err)
	}

	signSettings := sidecar.DefaultConfigScimSignerSettings()
	signSettings.PollInterval = 0
	signer := sidecar.NewConfigScimSigner(ctx, self.ana.Sidecar(), self.ana.Sidecar().NewScimChangeSource(signSettings), signSettings)
	defer signer.Close()
	signing := qualification.disturb(t, self.world, userLostStatement(self.ana.Sidecar().Identity().ClientId))
	pass, err := signer.Pass(ctx)
	signing()
	if err != nil || pass == nil || !pass.Designated || !slices.Equal(pass.Signed, []sidecar.Id{ed.member.MemberId}) {
		t.Fatalf("Ana's laptop did not sign Ed's removal: %+v, %v", pass, err)
	}
	userPostAgain(ctx, t, self.ana.Sidecar())
	self.signed("member_revoke by Ana's laptop")
	signedAt := time.Now()
	log := self.ana.Follower().Client()
	if err := log.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.team.Sync(ctx, log.Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if state, err := dee.config.WaitFor(ctx, log.Pin().GetVersion()); err != nil || state.Member(ed.member.MemberId) != nil || state.SidecarRow(identity.SidecarId).GetRevokedAt() == 0 {
		t.Errorf("Dee's phone still counts Ed's laptop in the team: %v", err)
	}

	// his open stream ends for Ana, whose laptop reads a peer's standing again each PingTimeout while streams run (§6.7).
	// His client is gone already, so a frame her laptop still sends it may fail first, which ends the stream by that name
	bound := sidecar.DefaultSidecarProtocolSettings().PingTimeout + 5*time.Second
	if err := ed.flow.dialer.SetReadDeadline(signedAt.Add(bound)); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	var reset *sidecar.SocketCodeError
	if count, err := ed.flow.dialer.Read(data[:]); count != 0 || !errors.As(err, &reset) ||
		reset.ResetCode != protocol.StreamResetCode_RST_REVOKED && reset.ResetCode != protocol.StreamResetCode_RST_TRANSFER_FAILED {
		t.Errorf("Ana's open stream to Ed's laptop did not end as revoked or undeliverable within %s of the signature: %d bytes, %v", bound, count, err)
	}
	// nothing reaches his listener again, and he cannot open another
	denyUserTeam4Socket(ctx, t, self.ana, userTeam2NotesSocket)
	listenCtx, cancelListen := context.WithTimeout(ctx, 10*time.Second)
	defer cancelListen()
	if listener, err := ed.device.Sidecar().Listen(listenCtx, userTeam2NotesSocket, nil); err == nil {
		listener.Close()
		t.Error("Ed's laptop serves again after his deletion")
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRead()
	if _, err := ed.read(readCtx); err == nil {
		t.Error("Ed's laptop reads the handbook again after his deletion")
	}

	// The directory's removal ended his laptop's client before Ana signed, so it cannot read her signature: once connect's
	// lease lapses it says by itself that it is out, and never that a signature it did not read says so (§5.6)
	awaitPassiveVaultWithinT3(t, ctx, session.AuthorizationLeaseDuration+35*time.Second, "Ed's laptop to say that it is out", func(context.Context) (bool, error) {
		state := ed.device.Sidecar().Status().State
		return state == sidecar.SidecarStateUnenrolled || state == sidecar.SidecarStateRevoked, nil
	})
	verified, err := ed.device.Sidecar().VerifyRevocationClaim(ctx)
	status := ed.device.Sidecar().Status()
	t.Logf("Ed's laptop stands at %s (%s), its removal verified: %t, %v", status.State, status.Reason, verified, err)
	if err != nil || verified != (status.State == sidecar.SidecarStateRevoked) || (verified && status.Reason != sidecar.SidecarReasonSigned) {
		t.Errorf("Ed's laptop stands at %s (%s) with its removal verified: %t, %v", status.State, status.Reason, verified, err)
	}
	if row := ed.device.Follower().VerifiedState().SidecarRow(identity.SidecarId); verified != (row.GetRevokedAt() != 0) {
		t.Errorf("Ed's laptop says %t of a signed removal that its log puts at %d", verified, row.GetRevokedAt())
	}
}

// What a leaver's laptop raises and connect logs of it once its client is gone.
func (self *userTeam2Leaver) expectEdGone(t testing.TB, ed *userTeam2Ed) {
	t.Helper()
	clientId := ed.device.Sidecar().Identity().ClientId.String()
	expectUserStartGone(t, self.closing, "Ed's laptop", clientId)
	for _, surprise := range []struct {
		reason  string
		kind    sidecartest.CaseSurpriseKind
		pattern string
	}{
		{"Ed's laptop is refused and has no signature that says why", sidecartest.CaseSurpriseAlarm, "^" + string(sidecar.SidecarEventRefused) + "$"},
	} {
		if err := self.closing.Surprises().Expect(surprise.reason, surprise.kind, surprise.pattern, 0, 2); err != nil {
			t.Fatal(err)
		}
	}
}

// Also: Ana makes a new bearer, and the old one is refused from that answer on. The directory reads Dee under the new
// one, and Ed no more.
func (self *userTeam2Leaver) replaceBearer(ctx context.Context, t testing.TB, dee *userTeam1AppPerson, ed *userTeam2Ed) {
	t.Helper()
	if _, err := self.scim.Users(ctx); err != nil {
		t.Fatalf("the directory reads its users: %v", err)
	}
	answer, err := self.phone.Team().SetScimToken(`{}`)
	issued := userTeam2Act(t, "the directory's new bearer", answer, err)
	if !issued.Ok || issued.ScimBearer == "" {
		t.Fatalf("Ana replaces the directory's bearer: %q, %s", issued.Code, issued.Message)
	}
	if _, err := self.scim.Users(ctx); sidecartest.ScimStatusOf(err) != http.StatusUnauthorized {
		t.Errorf("the old bearer after its replacement: %v", err)
	}
	self.scim.SetBearer(issued.ScimBearer)
	users, err := self.scim.Users(ctx)
	lists := func(member *WorldTeamMember) bool {
		return slices.ContainsFunc(users, func(user *sidecartest.ScimUser) bool { return user.Id == member.MemberId.String() })
	}
	if err != nil || !lists(dee.member) || lists(ed.member) {
		t.Errorf("the directory under its new bearer: %d users, Dee %t, Ed %t, %v", len(users), lists(dee.member), lists(ed.member), err)
	}
}

// What the Team screen answers of a provider's removal, before it and after.
type userTeam2Removal struct {
	userDecTeamAnswer
	Removed     bool              `json:"removed"`
	SsoRequired bool              `json:"sso_required"`
	Providers   []json.RawMessage `json:"providers"`
	ScimRemoved bool              `json:"scim_removed"`
	OpenCount   int               `json:"open_count"`
	Members     []struct {
		MemberId             server.Id `json:"member_id"`
		Email                string    `json:"email"`
		Access               string    `json:"access"`
		ReauthDeadlineMillis int64     `json:"reauth_deadline_millis"`
	} `json:"members"`
}

// The company leaves its provider, and no other takes its place. Dee can't take it away. Ana can: the team's last provider
// takes the rule that everybody uses it with it (DESIGN 7.6). Its removal leaves nothing that would end the access of who
// signs in there, had the provider ended them unseen: the plan names Dee to Ana, and Ana herself, who came in through it
// before she required it, each with the end they had, and changes nothing. The removal names them again, and so does the
// team's log, which is where Ana reads it when the removal's answer is lost. The directory's bearer goes with it.
func (self *userTeam2Leaver) leaveProvider(ctx context.Context, t testing.TB, dee *userTeam1AppPerson, qualification *userTeamQualification) {
	t.Helper()
	request := fmt.Sprintf(`{"idp_id":%q}`, self.idpId)
	act := func(what string, run func(requestJson string) (string, error)) *userTeam2Removal {
		t.Helper()
		answer, err := run(request)
		decoded := &userTeam2Removal{}
		if err != nil || json.Unmarshal([]byte(answer), decoded) != nil {
			t.Fatalf("%s was answered by %d bytes: %v", what, len(answer), err)
		}
		return decoded
	}
	// the longest away from the provider first
	bounds := []*model.NetworkMember{}
	for _, member := range []*WorldTeamMember{self.team.Owner, dee.member} {
		bound := model.GetNetworkMember(ctx, server.Id(member.MemberId))
		if bound == nil || bound.ReauthDeadline == nil {
			t.Fatalf("%s's sign-in at the provider has no end", member.Name)
		}
		bounds = append(bounds, bound)
	}
	if !bounds[0].ReauthDeadline.Before(*bounds[1].ReauthDeadline) {
		t.Fatalf("Ana signed in before Dee, and their access ends at %s and %s", bounds[0].ReauthDeadline, bounds[1].ReauthDeadline)
	}
	for _, required := range []bool{false, true} {
		answer, err := self.phone.Team().SetSsoRequired(fmt.Sprintf(`{"required":%t}`, required))
		if changed := userTeam2Act(t, "changing the rule", answer, err); !changed.Ok || changed.SsoRequired != required {
			t.Fatalf("Ana sets that the team requires the provider to %t: %q, %s", required, changed.Code, changed.Message)
		}
	}
	if refused := act("Dee's removal", dee.phone.app.Team().RemoveIdp); refused.Ok || refused.Code != "role" {
		t.Errorf("Dee takes the team's provider away: %+v", refused)
	}

	named := func(what string, answer *userTeam2Removal, removed bool) {
		t.Helper()
		// the rule stands as long as the provider does
		if !answer.Ok || answer.Removed != removed || answer.SsoRequired == removed || (len(answer.Providers) == 0) != removed || !answer.ScimRemoved || answer.OpenCount != len(bounds) || len(answer.Members) != len(bounds) {
			t.Fatalf("%s: %+v", what, answer)
		}
		for i, bound := range bounds {
			if member := answer.Members[i]; member.MemberId != bound.MemberId || !strings.EqualFold(member.Email, []string{self.team.Owner.Email, dee.Email}[i]) ||
				member.Access != model.NetworkIdpRemoveAccessOpen || member.ReauthDeadlineMillis != bound.ReauthDeadline.UnixMilli() {
				t.Fatalf("%s names %+v at %d", what, member, i)
			}
		}
	}
	named("Ana's plan", act("Ana's plan", self.phone.Team().PlanRemoveIdp), false)
	if _, err := self.scim.Users(ctx); err != nil {
		t.Errorf("the directory after a plan: %v", err)
	}
	for _, bound := range bounds {
		if held := model.GetNetworkMember(ctx, bound.MemberId); held == nil || held.ReauthDeadline == nil || !held.ReauthDeadline.Equal(*bound.ReauthDeadline) {
			t.Errorf("a plan moved the end of %s's access", bound.MemberId)
		}
	}
	if qualification.falls() {
		// api takes the provider away and its answer is lost: her phone does not say that it stayed
		lost := qualification.put(t, self.world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/idp-remove", Count: 1})
		unanswered := act("Ana's removal nobody answered", self.phone.Team().RemoveIdp)
		lost()
		if unanswered.Ok || unanswered.Removed || unanswered.Code != "ambiguous" || !strings.Contains(unanswered.Message, "may be removed already") {
			t.Fatalf("Ana takes the provider away and no answer comes: %+v", unanswered)
		}
	} else {
		named("Ana's removal", act("Ana's removal", self.phone.Team().RemoveIdp), true)
	}
	if _, err := self.scim.Users(ctx); sidecartest.ScimStatusOf(err) != http.StatusUnauthorized {
		t.Errorf("the directory's bearer after the provider's removal: %v", err)
	}
	for _, bound := range bounds {
		if held := model.GetNetworkMember(ctx, bound.MemberId); held == nil || held.ReauthDeadline != nil {
			t.Errorf("%s's access still ends with a provider nobody can sign in at", bound.MemberId)
		}
	}
	if again := act("Ana's second removal", self.phone.Team().RemoveIdp); again.Ok || again.Code != sdk.SidecarTeamErrorProviderGone {
		t.Errorf("Ana's second removal: %+v", again)
	}

	awaitUserDecTeam(ctx, t, self.phone, "that the team has no provider", func(*userDecTeam) bool {
		shown, err := self.phone.Team().State()
		return err == nil && strings.Contains(shown, `"connected":false`) && !strings.Contains(shown, self.idpId) && !strings.Contains(shown, `"sso_required":true`)
	})
	log, events := self.adminEvents(t)
	last := events[max(len(events)-5, 0):]
	if len(last) != 5 || last[0].Action != model.AdminEventActionIdpRemove || last[1].Action != model.AdminEventActionScimTokenRemove ||
		last[2].Action != model.AdminEventActionMemberReauthClear || last[2].TargetId != bounds[0].MemberId ||
		last[3].Action != model.AdminEventActionMemberReauthClear || last[3].TargetId != bounds[1].MemberId || last[4].Action != model.AdminEventActionSsoRequiredOff {
		t.Errorf("the team's log does not end with the removal, the bearer's end, Ana's and Dee's names and the rule's end: %+v", last)
	}
	self.closing.Screens().Showed("ana's phone", "the team's log", log)
	self.closing.Screens().Says("ana's phone", "the team's log", model.AdminEventActionIdpRemove)
}
