//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-1 as its people do it in the app: Ana turns her own network into a team and buys the plan on her phone, invites
// Ben and Cleo by mail from it, and each opens the link on a phone of their own, signs in and joins with it as their
// first device, which Ana's phone lets in once she has read its number. She makes Ben an Admin there, and he gives Cleo
// another role on his. Every step is the Team screen's (sdk/sidecar_team.go) or the approvals'.
//
// user_team_create_test.go holds the shared repo, the directory, the vaults and the returning member's keys.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Ana creates and buys the team on her phone, three people sit in it for one seat's price, and the links she mailed
// admit only the people they were mailed to, once.
func TestE2eUserTeam1InTheApp(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-1", 2, computeLedgerStripeChildEnv)
	closing := newUserTierClose(t, "TEAM-1")
	var space *sdk.NetworkSpace
	storeClock := &directFixtureClock{}
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		return userTierStoreWorld(&space)(t, closing)
	}, storeClock, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserTeam1InTheApp(ctx, world, storeClock, closing, qualification)
	})
	if ranChild {
		reportUserTierClose(t, childOutput)
	}
}

// One person of the team as the app has them: their own network's phone, then the team's.
type userTeam1AppPerson struct {
	*WorldPerson
	member *WorldTeamMember
	phone  *userSdkPhone
	close  func()
	config *sidecar.ConfigClient
}

// The mail catcher: what Ana's mail to each address held.
type userTeam1Mail map[string]*WorldTeamInvite

// See the file's comment.
func runUserTeam1InTheApp(ctx context.Context, world *computeLedgerStripeFixture, storeClock *directFixtureClock, closing *caseClose, qualification *userTeamQualification) {
	t := world.t
	t.Helper()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats, SeatQuotas: []string{"data"},
	})()

	// 1. Ana signs in on her new phone, makes her network a team there and pays at Stripe's page.
	ana := &userTeam1AppPerson{}
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "ana-studio", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.Create = func(ctx context.Context, person *WorldPerson, networkName string) (*model.CreateNetworkTeamResult, error) {
		ana.WorldPerson = person
		ana.phone, ana.close = signInUserTeam1Phone(ctx, t, world.World, person.PersonalRoot)
		return createUserTeam1InTheApp(ctx, world, ana.phone, person, networkName), nil
	}
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("Ana's team: %v", err)
	}
	defer ana.close()
	laptop := team.Owner.Devices()[0]
	enrollUserSdkPhone(ctx, t, ana.phone)
	userFindAdmitPhone(ctx, t, laptop, ana.phone.app)
	ana.member = team.Owner
	ana.config = userTeam1PhoneConfig(ctx, t, ana)

	// 2. She invites Ben as an Admin and Cleo as a Member. Each opens the link on their own phone and joins.
	mail := userTeam1Mail{}
	ben, cleo := newUserTeam1AppPerson(ctx, t, world.World, "ben"), newUserTeam1AppPerson(ctx, t, world.World, "cleo")
	inviteUserTeam1InTheApp(ctx, t, closing, team, ana, ben, "admin", bridge.MemberRole_MEMBER_ROLE_ADMIN, mail)
	inviteUserTeam1InTheApp(ctx, t, closing, team, ana, cleo, "member", bridge.MemberRole_MEMBER_ROLE_MEMBER, mail)

	// Ben opens the link Cleo was sent, and an old one whose time is over.
	refuseUserTeam1Link(ctx, t, world.World, closing, ben, mail[cleo.Email].Link, "the forwarded link", "The invite is for another email address.")
	eli := newUserTeam1AppPerson(ctx, t, world.World, "eli")
	inviteUserTeam1InTheApp(ctx, t, closing, team, ana, eli, "member", bridge.MemberRole_MEMBER_ROLE_MEMBER, mail)
	server.Tx(ctx, func(tx server.PgTx) {
		result := server.RaisePgResult(tx.Exec(ctx, `UPDATE network_invite SET expire_time=$2 WHERE invite_id=$1`,
			server.Id(mail[eli.Email].InviteId), server.NowUtc().Add(-time.Second)))
		if result.RowsAffected() != 1 {
			t.Fatal("Eli's invitation has no row")
		}
	})
	refuseUserTeam1Link(ctx, t, world.World, closing, eli, mail[eli.Email].Link, "the old link", "The invite expired.")

	joinUserTeam1InTheApp(ctx, t, world.World, closing, team, ana, ben, mail)
	defer ben.close()
	changeUserTeam1RoleInTheApp(ctx, t, closing, team, ana, ben, "admin", "member", true, 2, model.NetworkMemberRoleAdmin)
	joinUserTeam1InTheApp(ctx, t, world.World, closing, team, ana, cleo, mail)
	defer func() { cleo.close() }()
	// The link used twice (§7.5): Cleo's own page hears of the same membership again, and Eli has no use of it.
	reopenUserTeam1Link(ctx, t, world.World, closing, team, cleo, mail[cleo.Email].Link)
	refuseUserTeam1Link(ctx, t, world.World, closing, eli, mail[cleo.Email].Link, "the link used again", "The invite is not valid.")

	qualification.checkpoint(t, world.World, userTeamApi)

	// 3. Three people for one seat's price, on both admins' screens and on the invoice.
	admins := map[string]*sdk.Sidecar{"Ana's phone": ana.phone.app, "Ben's phone": ben.phone.app}
	requireUserDecSeats(ctx, t, admins, userDecSeatsAsBilled(true, userPay6IncludedSeats))
	for device, app := range admins {
		// the screen leaves out what the server alone says until it has read it again after each entry of the team's log
		shown, seats := "", fmt.Sprintf(`"seats":{"paid":%d,"used":%d}`, userPay6IncludedSeats, userPay6IncludedSeats)
		awaitUserDecTeam(ctx, t, app, device+"'s seats", func(*userDecTeam) bool {
			var err error
			shown, err = app.Team().State()
			return err == nil && strings.Contains(shown, seats)
		})
		closing.Screens().Showed(device, "seats", shown)
		closing.Screens().Says(device, "seats", seats)
	}
	billUserTeam1Seats(ctx, t, world, storeClock, team, userPay6IncludedSeats, userPay6MonthlyCents)

	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "member"})
	// Ben, an Admin, gives the roles outside the admin set. Who is in it is Ana's to say, and nobody changes their own.
	refuseUserTeam1Role(ctx, t, closing, ben, cleo, "admin", sidecar.ErrMemberRoleOwner)
	refuseUserTeam1Role(ctx, t, closing, ben, ben, "member", sidecar.ErrMemberRoleSelf)
	refuseUserTeam1Role(ctx, t, closing, cleo, cleo, "admin", sidecar.ErrMemberRoleSigner)
	changeUserTeam1RoleInTheApp(ctx, t, closing, team, ben, cleo, "auditor", "member", false, 2, model.NetworkMemberRoleAuditor)
	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "auditor"})

	qualification.checkpoint(t, world.World, userTeamApi)

	// Also: Ben removes Cleo on his phone, reading first what that does, and Ana invites her again.
	left, oldPhone := cleo.member, cleo.phone.app.Core().Identity()
	removeUserTeam1InTheApp(ctx, t, closing, ben, cleo)
	userTeam1DeadNetworkCredential(t, ctx, world.World, left.Root)
	if err := ana.config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if state := ana.config.State(); state.Member(left.MemberId) != nil || state.SidecarRow(oldPhone.SidecarId).GetRevokedAt() == 0 ||
		model.GetNetworkClient(ctx, server.Id(oldPhone.ClientId)) != nil {
		t.Error("Cleo's membership or her phone outlived her removal")
	}
	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin"})
	inviteUserTeam1InTheApp(ctx, t, closing, team, ana, cleo, "member", bridge.MemberRole_MEMBER_ROLE_MEMBER, mail)
	cleo.close()
	cleo.close = func() {}
	joinUserTeam1InTheApp(ctx, t, world.World, closing, team, ana, cleo, mail)
	newPhone := cleo.phone.app.Core().Identity()
	if cleo.member.MemberId == left.MemberId || cleo.member.UserId != left.UserId || newPhone.SidecarId == oldPhone.SidecarId {
		t.Error("Cleo came back on her old membership")
	}
	userTeam1DeadNetworkCredential(t, ctx, world.World, left.Root)
	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "member"})

	// Cleo is an Admin for a while. With three of them, two sign who is one: Ana's yes to taking the role back waits for
	// Ben's.
	changeUserTeam1RoleInTheApp(ctx, t, closing, team, ana, cleo, "admin", "member", true, 3, model.NetworkMemberRoleAdmin)
	cosignUserTeam1RoleInTheApp(ctx, t, closing, team, ana, ben, cleo)
	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "member"})

	closing.leaveOut("the invoice and the seats are held to the cent as the case reads them", sidecartest.CaseCheckMoney)
	closing.leaveOut("each invitation, membership and removal is read where it lands", sidecartest.CaseCheckOnce)
	closing.expect(&caseNetwork{
		network: team.T3Network, client: laptop.Follower().Client(),
		deviceNames: map[sidecar.Id]string{
			laptop.Sidecar().Identity().SidecarId: "Ana's laptop", ana.phone.app.Core().Identity().SidecarId: "Ana's phone",
			ben.phone.app.Core().Identity().SidecarId: "Ben's phone", oldPhone.SidecarId: "Cleo's first phone", newPhone.SidecarId: "Cleo's new phone",
		},
		draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		statements: []string{
			"repo_create(directory) by Ana's laptop", "sidecar_admit by Ana's laptop",
			"member_admit by Ana's phone", "sidecar_admit by Ana's phone", "admin_set by Ana's phone",
			"member_admit by Ana's phone", "sidecar_admit by Ana's phone",
			"member_admit by Ben's phone", "member_revoke by Ben's phone",
			"member_admit by Ana's phone", "sidecar_admit by Ana's phone",
			"admin_set by Ana's phone", "authority_proposal by Ana's phone", "authority_cosign by Ben's phone",
		},
	})
	closing.finish(ctx, t)
	qualification.finish(t)
}

// A new phone signed in as root, its app open and not yet enrolled. As in the app, the person's sign-in stays beside the
// phone's own client and in the phone's store, where the app keeps the one a new team answers in its place.
func signInUserTeam1Phone(ctx context.Context, t testing.TB, world *World, root string) (*userSdkPhone, func()) {
	t.Helper()
	root = strings.TrimPrefix(root, "Bearer ")
	store := sdk.NewAsyncLocalState(t.TempDir())
	if err := store.GetLocalState().SetByJwt(root); err != nil {
		t.Fatal(err)
	}
	space := newUserStart5EntryPhoneSpace(t, world)
	space.GetApi().SetByJwt(root)
	phone := newUserSdkPhone(ctx, t, space, root, openUserSdkApp, sdk.SidecarComponentEvs)
	space.GetApi().SetNetworkCredentialStore(store.GetLocalState())
	phone.app.Team().SetApi(space.GetApi())
	return phone, func() {
		phone.close(t)
		space.Close()
		store.Close()
	}
}

// Ana's two taps: the team, then its plan at Stripe's own page, which her invoice pays.
func createUserTeam1InTheApp(ctx context.Context, world *computeLedgerStripeFixture, phone *userSdkPhone, person *WorldPerson, networkName string) *model.CreateNetworkTeamResult {
	t := world.t
	t.Helper()
	requireUserHomeDowngradeTier(ctx, t, person.PersonalNetworkId, model.NetworkTierFree)
	created := struct {
		userDecTeamAnswer
		NetworkId   server.Id `json:"network_id"`
		NetworkName string    `json:"network_name"`
		MemberId    server.Id `json:"member_id"`
		Role        string    `json:"role"`
	}{}
	answer, err := phone.app.Team().CreateTeam(`{"network_name":"` + networkName + `"}`)
	if err != nil || json.Unmarshal([]byte(answer), &created) != nil || !created.Ok {
		t.Fatalf("Ana creates the team in the app: %s, %v", answer, err)
	}
	if created.NetworkId != person.PersonalNetworkId || created.MemberId != person.UserId || created.Role != "owner" {
		t.Fatalf("the app's team is network %s with Ana as %s %s, not her own network and she its owner", created.NetworkId, created.Role, created.MemberId)
	}
	awaitUserDecTeam(ctx, t, phone.app, "Ana's new team", func(team *userDecTeam) bool { return team.Team })
	func() {
		// the first invoice writes a team credit, which api sells only once every draw site orders it last
		defer model.Testing_SetEscrowDrawOrder(true)()
		payUserPay6TeamInvoiceFrom(ctx, world, created.NetworkId, func() (*controller.TeamCheckoutResult, error) {
			result := struct {
				userDecTeamAnswer
				controller.TeamCheckoutResult
			}{}
			answer, err := phone.app.Team().Checkout(`{}`)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal([]byte(answer), &result); err != nil {
				return nil, err
			}
			if !result.Ok {
				return nil, fmt.Errorf("the app's Checkout answered code %q: %s", result.Code, result.Message)
			}
			return &result.TeamCheckoutResult, nil
		})
	}()
	requireUserHomeDowngradeTier(ctx, t, created.NetworkId, model.NetworkTierTeam)
	return &model.CreateNetworkTeamResult{NetworkId: &created.NetworkId, NetworkName: created.NetworkName, MemberId: &created.MemberId, Role: model.NetworkMemberRoleOwner}
}

// A person who has signed up, with no phone yet.
func newUserTeam1AppPerson(ctx context.Context, t testing.TB, world *World, name string) *userTeam1AppPerson {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return &userTeam1AppPerson{WorldPerson: person}
}

// The network's configuration as the phone has verified it.
func userTeam1PhoneConfig(ctx context.Context, t testing.TB, person *userTeam1AppPerson) *sidecar.ConfigClient {
	t.Helper()
	config, err := person.phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("%s's phone follows the team: %v", person.Name, err)
	}
	return config
}

// The link the app gives Ana to send, whose half after the # her phone made, in the invitee's mail.
func inviteUserTeam1InTheApp(ctx context.Context, t testing.TB, closing *caseClose, team *WorldTeam, ana, invitee *userTeam1AppPerson,
	role string, bridgeRole bridge.MemberRole, mail userTeam1Mail,
) {
	t.Helper()
	invite := askUserTeam1Invite(t, ana.phone.app, invitee.WorldPerson, role, bridgeRole)
	// the half after the # reaches no server, in a request or in what one keeps
	_, secret, _ := strings.Cut(invite.Link, "#")
	closing.Plant(closing.currentCapture(), "the invitation's half after the #", secret)
	mail[invitee.Email] = invite
}

// The link an app answers its person who invites invitee.
func askUserTeam1Invite(t testing.TB, app *sdk.Sidecar, invitee *WorldPerson, role string, bridgeRole bridge.MemberRole) *WorldTeamInvite {
	t.Helper()
	answer, err := app.Team().Invite(`{"email":"` + invitee.Email + `","role":"` + role + `"}`)
	invited := userDecTeamAct(t, "the invitation of "+invitee.Name, answer, err)
	if !invited.Ok || invited.Link == "" {
		t.Fatalf("the app's invitation of %s answered code %q: %s", invitee.Name, invited.Code, invited.Message)
	}
	return keepUserTeam1Invite(t, invitee, bridgeRole, invited.Link)
}

// A link as the test holds it, whole.
func keepUserTeam1Invite(t testing.TB, invitee *WorldPerson, role bridge.MemberRole, link string) *WorldTeamInvite {
	t.Helper()
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil || invite.Fragment() == nil {
		t.Fatalf("the invitation of %s carries no client-only half: %v", invitee.Name, err)
	}
	t.Cleanup(invite.Erase)
	return &WorldTeamInvite{Email: invitee.Email, Role: role, InviteId: invite.InviteId(), Link: link, invite: invite}
}

// What accepting a link in the app answers.
type userTeam1Accepted struct {
	userDecTeamAnswer
	NetworkId   server.Id `json:"network_id"`
	MemberId    server.Id `json:"member_id"`
	InvitedRole string    `json:"invited_role"`
	InviteKept  bool      `json:"invite_kept"`
	ByJwt       string    `json:"by_jwt"`
	Role        string    `json:"role"`
}

// Joins by an invitation's link in the app.
func acceptUserTeam1Link(t testing.TB, app *sdk.Sidecar, link string) *userTeam1Accepted {
	t.Helper()
	request, err := json.Marshal(map[string]string{"invite": link})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := app.Team().AcceptInvite(string(request))
	accepted := &userTeam1Accepted{}
	if err != nil || json.Unmarshal([]byte(answer), accepted) != nil {
		t.Fatalf("the app opens an invitation: %q, %v", answer, err)
	}
	return accepted
}

// A person's app refuses a link and says why.
func refuseUserTeam1Link(ctx context.Context, t testing.TB, world *World, closing *caseClose, person *userTeam1AppPerson, link, what, message string) {
	t.Helper()
	phone, closePhone := signInUserTeam1Phone(ctx, t, world, person.PersonalRoot)
	defer closePhone()
	refused := acceptUserTeam1Link(t, phone.app, link)
	if refused.Ok || refused.Message != message || refused.MemberId != (server.Id{}) {
		t.Errorf("%s opens %s: ok %t, %q, want %q", person.Name, what, refused.Ok, refused.Message, message)
	}
	device := person.Name + "'s phone"
	closing.Screens().Showed(device, "the invitation", link)
	closing.Screens().Showed(device, what, refused.Message)
	closing.Screens().Says(device, what, message)
}

// A member opens the link they joined by again: their app answers the membership it made, and changes nothing.
func reopenUserTeam1Link(ctx context.Context, t testing.TB, world *World, closing *caseClose, team *WorldTeam, person *userTeam1AppPerson, link string) {
	t.Helper()
	phone, closePhone := signInUserTeam1Phone(ctx, t, world, person.PersonalRoot)
	defer closePhone()
	again := acceptUserTeam1Link(t, phone.app, link)
	if !again.Ok || again.NetworkId != team.NetworkId || sidecar.Id(again.MemberId) != person.member.MemberId {
		t.Errorf("%s opens the link again: ok %t, %q, member %s, want %s", person.Name, again.Ok, again.Message, again.MemberId, person.member.MemberId)
	}
	closing.Screens().Showed(person.Name+"'s phone", "the invitation", link)
}

// The invitee's own phone: they open the link, their sign-in goes to the team, and the app stops. Started again it is
// the team's, and joins by the link it kept, which is then gone from it. The phone that made the link asks Ana.
func joinUserTeam1InTheApp(ctx context.Context, t testing.TB, world *World, closing *caseClose, team *WorldTeam, ana, person *userTeam1AppPerson, mail userTeam1Mail) {
	t.Helper()
	invite, device := mail[person.Email], person.Name+"'s phone"
	closing.Screens().Showed(device, "the invitation", invite.Link)
	bearer, _, _ := strings.Cut(invite.Link, "#")
	closing.Screens().Says(device, "the invitation", bearer)
	joinUserTeam1Phone(ctx, t, world, team, person, invite, func(number string, _ sidecar.Id) {
		closing.Screens().Showed(device, "its number", number)
		closing.Screens().Says(device, "its number", number)
		approveUserTeam1InTheApp(ctx, t, closing, "Ana", ana.phone.app, number)
	})
}

// The person's yes on the phone that made the link, once they have read there the number the new phone shows.
func approveUserTeam1InTheApp(ctx context.Context, t testing.TB, closing *caseClose, name string, app *sdk.Sidecar, number string) {
	t.Helper()
	// an Admin's membership is signed as a member's first, and the AdminSet makes the Admin
	newCasePerson(closing, name, nil).approve(ctx, t, name+"'s phone", app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number, `"joins_as":"member"`},
	})
}

// joinUserTeam1InTheApp's steps on the invitee's phone. admit is the inviting person's answer on the device that made
// the link, given the number the new phone shows.
func joinUserTeam1Phone(ctx context.Context, t testing.TB, world *World, team *WorldTeam, person *userTeam1AppPerson, invite *WorldTeamInvite,
	admit func(number string, sidecarId sidecar.Id),
) {
	t.Helper()
	wantRole, _ := worldTeamServerRole(invite.Role)
	root, keys := func() (string, *s12SdkKeyStore) {
		phone, closePhone := signInUserTeam1Phone(ctx, t, world, person.PersonalRoot)
		defer closePhone()
		accepted := acceptUserTeam1Link(t, phone.app, invite.Link)
		if !accepted.Ok || accepted.NetworkId != team.NetworkId || accepted.InvitedRole != string(wantRole) || !accepted.InviteKept {
			t.Fatalf("%s accepts: ok %t, %s, role %s, kept %t", person.Name, accepted.Ok, accepted.Message, accepted.InvitedRole, accepted.InviteKept)
		}
		root := switchUserTeam1App(t, phone.app, team, accepted)
		person.member = &WorldTeamMember{
			WorldPerson: person.WorldPerson, MemberId: sidecar.Id(accepted.MemberId), Role: invite.Role, Root: "Bearer " + root,
		}
		return root, phone.keyStore
	}()
	if !userTeam1KeepsLink(keys, invite.Link) {
		t.Fatalf("%s's app stopped and holds no link to join by", person.Name)
	}
	person.phone, person.close = openUserTeam1TeamPhone(ctx, t, world, root, keys)
	if userTeam1KeepsLink(keys, invite.Link) {
		t.Errorf("%s's phone keeps the link it joined by", person.Name)
	}
	admit(awaitUserTeam1Number(ctx, t, person.phone.app, person.Name+"'s phone"), person.phone.app.Core().Identity().SidecarId)
	person.config = userTeam1PhoneConfig(ctx, t, person)
	requireUserTeam1Joined(ctx, t, team, person, invite)
	if admission := readUserTeam1Admission(t, person.phone.app); !admission.Admitted || admission.Waiting || admission.SafetyNumber != "" {
		t.Errorf("%s's app still says they wait: %+v", person.Name, admission)
	}
}

// What an app says of its own device's place in the team.
type userTeam1Admission struct {
	userDecTeamAnswer
	Admitted     bool   `json:"admitted"`
	Waiting      bool   `json:"waiting"`
	SafetyNumber string `json:"safety_number"`
}

// What the app says of its device's admission.
func readUserTeam1Admission(t testing.TB, app *sdk.Sidecar) *userTeam1Admission {
	t.Helper()
	answer, err := app.Team().DeviceAdmission()
	admission := &userTeam1Admission{}
	if err != nil || json.Unmarshal([]byte(answer), admission) != nil || !admission.Ok {
		t.Fatalf("the app says where its device stands: %q, %v", answer, err)
	}
	return admission
}

// The number a new device's app shows while it waits to be let in.
func awaitUserTeam1Number(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string) string {
	t.Helper()
	number := ""
	userRecoveryWait(ctx, t, "the number "+device+" shows while it waits", func() (bool, error) {
		admission := readUserTeam1Admission(t, app)
		if admission.Admitted {
			return false, errors.New(device + " is in the team before anybody answered")
		}
		number = admission.SafetyNumber
		return admission.Waiting && number != "", nil
	})
	return number
}

// The person's sign-in to the team they just joined, as their app changes to it.
func switchUserTeam1App(t testing.TB, app *sdk.Sidecar, team *WorldTeam, accepted *userTeam1Accepted) string {
	t.Helper()
	answer, err := app.Team().SwitchNetwork(`{"network_id":"` + team.NetworkId.String() + `"}`)
	switched := &userTeam1Accepted{}
	if err != nil || json.Unmarshal([]byte(answer), switched) != nil || !switched.Ok || switched.ByJwt == "" ||
		switched.NetworkId != team.NetworkId || switched.MemberId != accepted.MemberId {
		t.Fatalf("the app signs in to the team: ok %t, %s, %v", switched.Ok, switched.Message, err)
	}
	return switched.ByJwt
}

// Whether an app's own store holds the half of a link that no server was sent.
func userTeam1KeepsLink(keys *s12SdkKeyStore, link string) bool {
	_, secret, _ := strings.Cut(link, "#")
	keys.mu.Lock()
	defer keys.mu.Unlock()
	for _, encoded := range keys.values {
		if value, err := base64.StdEncoding.DecodeString(encoded); err == nil && bytes.Contains(value, []byte(secret)) {
			return true
		}
	}
	return false
}

// The team's app on a phone whose store an earlier app of the person's left: signed in as root, enrolled and running.
func openUserTeam1TeamPhone(ctx context.Context, t testing.TB, world *World, root string, keys *s12SdkKeyStore) (*userSdkPhone, func()) {
	t.Helper()
	space := newUserStart5EntryPhoneSpace(t, world)
	phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.keyStore = keys
		return openUserSdkApp(t, phone)
	}, sdk.SidecarComponentEvs)
	// the phone's own client registered with this space; the person's sign-in is what the Team routes take
	space.GetApi().SetByJwt(root)
	phone.app.Team().SetApi(space.GetApi())
	return phone, func() {
		phone.close(t)
		space.Close()
	}
}

// The new phone stands in the log the link names, as its person's own first device, let in on the link.
func requireUserTeam1Joined(ctx context.Context, t testing.TB, team *WorldTeam, person *userTeam1AppPerson, invite *WorldTeamInvite) {
	t.Helper()
	core, identity := person.phone.app.Core(), person.phone.app.Core().Identity()
	userRecoveryWait(ctx, t, person.Name+"'s phone to find itself admitted", func() (bool, error) { return core.Admitted(), nil })
	state := person.config.State()
	row := state.SidecarRow(identity.SidecarId)
	if row == nil || !bytes.Equal(row.GetMemberId(), person.member.MemberId.Bytes()) || row.GetRevokedAt() != 0 ||
		row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) {
		t.Fatalf("%s's phone stands in the team as %+v", person.Name, row)
	}
	if member := state.Member(person.member.MemberId); member.GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Errorf("%s joined as %s", person.Name, member.GetRole())
	}
	fragment := invite.invite.Fragment()
	anchor, err := core.Anchor()
	if err != nil || !bytes.Equal(anchor.GenesisSha256, fragment.GenesisSha256) || !state.OnChain(fragment.Pin()) {
		t.Errorf("%s's phone follows another network than the link names: %v", person.Name, err)
	}
	if err := core.TrustFirstUse(make([]byte, sha256.Size)); !errors.Is(err, sidecar.ErrSidecarAnchorMismatch) {
		t.Errorf("%s's phone would follow another network: %v", person.Name, err)
	}
	acl, err := state.Acl()
	if err != nil || !acl.ConsentedFor(identity.SidecarId, person.member.MemberId) || acl.ConsentedFor(identity.SidecarId, team.Owner.MemberId) {
		t.Errorf("%s's phone lacks its own member's consent: %v", person.Name, err)
	}
	devices := person.phone.app.GetApprovals().GetDevices()
	if devices == nil || devices.Len() != 1 || !devices.Get(0).This || devices.Get(0).State != sdk.SidecarDeviceLive {
		t.Errorf("%s's phone does not show itself as their one device", person.Name)
	}
}

// What the app shows of a role change, and what signing it answered.
type userTeam1RoleAnswer struct {
	userDecTeamAnswer
	Plan *struct {
		Role           string `json:"role"`
		NewRole        string `json:"new_role"`
		AdminSet       bool   `json:"admin_set"`
		Signatures     int    `json:"signatures"`
		AdminCount     int    `json:"admin_count"`
		AdminThreshold int    `json:"admin_threshold"`
	} `json:"plan"`
	Role   string `json:"role"`
	Change *struct {
		EntryVersion uint64 `json:"entry_version"`
		ProposalId   string `json:"proposal_id"`
		Pending      bool   `json:"pending"`
	} `json:"change"`
}

// Asks the app to change a member's role, and answers its text as well.
func askUserTeam1Role(t testing.TB, act func(string) (string, error), memberId sidecar.Id, role string) (*userTeam1RoleAnswer, string) {
	t.Helper()
	text, err := act(`{"member_id":"` + memberId.String() + `","role":"` + role + `"}`)
	answer := &userTeam1RoleAnswer{}
	if err != nil || json.Unmarshal([]byte(text), answer) != nil {
		t.Fatalf("the app answers a change of role to %s: %q, %v", role, text, err)
	}
	return answer, text
}

// admin reads on their phone what giving person the role does, one signature being enough, and confirms it. admins is
// how many Owners and Admins it leaves. closing is nil for a case that reads no screens.
func changeUserTeam1RoleInTheApp(ctx context.Context, t testing.TB, closing *caseClose, team *WorldTeam, admin, person *userTeam1AppPerson,
	role string, wantRole string, adminSet bool, admins int, serverRole model.NetworkMemberRole,
) {
	t.Helper()
	threshold := 1
	if 2 < admins {
		threshold = 2
	}
	device := admin.Name + "'s phone"
	planned, shown := askUserTeam1Role(t, admin.phone.app.Team().PlanChangeRole, person.member.MemberId, role)
	if plan := planned.Plan; !planned.Ok || plan == nil || plan.Role != wantRole || plan.NewRole != role || plan.AdminSet != adminSet ||
		plan.Signatures != 1 || plan.AdminCount != admins || plan.AdminThreshold != threshold {
		t.Fatalf("%s reads what making %s %s does: %s", admin.Name, person.Name, role, shown)
	}
	if closing != nil {
		closing.Screens().Showed(device, "the role change", shown)
		closing.Screens().Says(device, "the role change", `"new_role":"`+role+`"`)
	}
	changed, text := askUserTeam1Role(t, admin.phone.app.Team().ChangeRole, person.member.MemberId, role)
	if !changed.Ok || changed.Role != role || changed.Change == nil || changed.Change.EntryVersion == 0 || changed.Change.ProposalId != "" || changed.Change.Pending {
		t.Fatalf("%s makes %s %s: %s", admin.Name, person.Name, role, text)
	}
	for _, each := range []*userTeam1AppPerson{admin, person} {
		state, err := each.config.WaitFor(ctx, changed.Change.EntryVersion)
		if err != nil {
			t.Fatalf("%s's phone follows the role %s signed: %v", each.Name, admin.Name, err)
		}
		if got := state.Member(person.member.MemberId).GetRole(); got.String() != "MEMBER_ROLE_"+strings.ToUpper(role) {
			t.Errorf("%s's phone reads %s as %s", each.Name, person.Name, got)
		}
	}
	if err := team.AwaitServerRole(ctx, person.member, serverRole); err != nil {
		t.Fatal(err)
	}
}

// The changes to the team's people an app shows its person, and what signing one answered.
type userTeam1Proposal struct {
	ProposalId string `json:"proposal_id"`
	Moves      []*struct {
		MemberId string `json:"member_id"`
		Role     string `json:"role"`
		NewRole  string `json:"new_role"`
	} `json:"moves"`
	AdminCount     int      `json:"admin_count"`
	AdminThreshold int      `json:"admin_threshold"`
	SignedBy       []string `json:"signed_by"`
	Signatures     int      `json:"signatures"`
	MaySign        bool     `json:"may_sign"`
	Effect         string   `json:"effect"`
}

// The proposals that wait in the app, and the app's own text.
func readUserTeam1Proposals(t testing.TB, app *sdk.Sidecar) ([]*userTeam1Proposal, string) {
	t.Helper()
	text, err := app.Team().MemberProposals()
	answer := struct {
		userDecTeamAnswer
		Proposals []*userTeam1Proposal `json:"proposals"`
	}{}
	if err != nil || json.Unmarshal([]byte(text), &answer) != nil || !answer.Ok {
		t.Fatalf("the app lists the changes to the team's people: %q, %v", text, err)
	}
	return answer.Proposals, text
}

// A decision's answer where the Team asks for a second Admin.
type userTeam1Cosigned struct {
	userDecTeamAnswer
	Cosign *struct {
		EntryVersion uint64 `json:"entry_version"`
		Pending      bool   `json:"pending"`
		Completes    bool   `json:"completes"`
	} `json:"cosign"`
}

// Signs a proposal in the app for effect, and answers its text as well.
func signUserTeam1Proposal(t testing.TB, app *sdk.Sidecar, proposalId string, effect string) (*userTeam1Cosigned, string) {
	t.Helper()
	text, err := app.Team().ApproveMemberProposal(`{"proposal_id":"` + proposalId + `","effect":"` + effect + `"}`)
	answer := &userTeam1Cosigned{}
	if err != nil || json.Unmarshal([]byte(text), answer) != nil {
		t.Fatalf("the app signs a change to the team's people: %q, %v", text, err)
	}
	return answer, text
}

// Ana takes Cleo's Admin role back on her phone, one signature of the two it needs. Until Ben's nothing changes and no
// second change starts. Cleo's phone shows it to her and signs nothing about herself, and Ben's signs what it showed
// him and nothing else.
func cosignUserTeam1RoleInTheApp(ctx context.Context, t testing.TB, closing *caseClose, team *WorldTeam, ana, ben, cleo *userTeam1AppPerson) {
	t.Helper()
	planned, shown := askUserTeam1Role(t, ana.phone.app.Team().PlanChangeRole, cleo.member.MemberId, "member")
	if plan := planned.Plan; !planned.Ok || plan == nil || plan.Role != "admin" || plan.NewRole != "member" || !plan.AdminSet ||
		plan.Signatures != 2 || plan.AdminCount != 2 || plan.AdminThreshold != 1 {
		t.Fatalf("Ana reads what making Cleo a member again does: %s", shown)
	}
	closing.Screens().Showed("Ana's phone", "the role change", shown)
	closing.Screens().Says("Ana's phone", "the role change", `"signatures":2`)
	proposed, text := askUserTeam1Role(t, ana.phone.app.Team().ChangeRole, cleo.member.MemberId, "member")
	if !proposed.Ok || proposed.Change == nil || len(proposed.Change.ProposalId) != 2*sha256.Size || proposed.Change.EntryVersion != 0 || proposed.Change.Pending {
		t.Fatalf("Ana's phone proposes making Cleo a member again: %s", text)
	}
	proposalId := proposed.Change.ProposalId

	awaitProposal := func(person *userTeam1AppPerson, maySign bool) *userTeam1Proposal {
		t.Helper()
		device, listed := person.Name+"'s phone", ""
		var open *userTeam1Proposal
		userRecoveryWait(ctx, t, "Ana's proposal on "+device, func() (bool, error) {
			var proposals []*userTeam1Proposal
			proposals, listed = readUserTeam1Proposals(t, person.phone.app)
			if len(proposals) == 1 {
				open = proposals[0]
			}
			return open != nil, nil
		})
		if open.ProposalId != proposalId || len(open.Moves) != 1 || open.Moves[0].MemberId != cleo.member.MemberId.String() ||
			open.Moves[0].Role != "admin" || open.Moves[0].NewRole != "member" || open.AdminCount != 2 || open.AdminThreshold != 1 ||
			len(open.SignedBy) != 1 || open.SignedBy[0] != ana.member.MemberId.String() || open.Signatures != 2 || open.MaySign != maySign {
			t.Fatalf("%s shows Ana's proposal as %s", device, listed)
		}
		closing.Screens().Showed(device, "the changes to the team's people", listed)
		closing.Screens().Says(device, "the changes to the team's people", proposalId)
		return open
	}
	about, read := awaitProposal(cleo, false), awaitProposal(ben, true)
	refuseUserTeam1Role(ctx, t, closing, ana, ben, "member", sidecar.ErrMemberRolePending)
	before := ben.config.Pin().GetVersion()
	for _, refusal := range []struct {
		person *userTeam1AppPerson
		effect string
		why    error
	}{
		{person: cleo, effect: about.Effect, why: sidecar.ErrMemberProposalSigner},
		{person: ana, effect: read.Effect, why: sidecar.ErrMemberProposalSigner},
		{person: ben, effect: strings.Repeat("0", 2*sha256.Size), why: sidecar.ErrMemberProposalChanged},
	} {
		if refused, text := signUserTeam1Proposal(t, refusal.person.phone.app, proposalId, refusal.effect); refused.Ok || !strings.Contains(refused.Message, refusal.why.Error()) {
			t.Errorf("%s signs Ana's proposal: %s, want %q", refusal.person.Name, text, refusal.why)
		}
	}
	if err := ben.config.CatchUp(ctx); err != nil || ben.config.Pin().GetVersion() != before {
		t.Errorf("a refused signature moved the log past %d: %v", before, err)
	}
	if role := ben.config.State().Member(cleo.member.MemberId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_ADMIN {
		t.Fatalf("one signature of two made Cleo %s", role)
	}

	signed, text := signUserTeam1Proposal(t, ben.phone.app, proposalId, read.Effect)
	if !signed.Ok || signed.Cosign == nil || !signed.Cosign.Completes || signed.Cosign.EntryVersion == 0 || signed.Cosign.Pending {
		t.Fatalf("Ben signs Ana's proposal on his phone: %s", text)
	}
	for _, person := range []*userTeam1AppPerson{ana, ben, cleo} {
		state, err := person.config.WaitFor(ctx, signed.Cosign.EntryVersion)
		if err != nil {
			t.Fatalf("%s's phone follows Ben's signature: %v", person.Name, err)
		}
		if role := state.Member(cleo.member.MemberId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_MEMBER {
			t.Errorf("%s's phone reads Cleo as %s", person.Name, role)
		}
		if open, listed := readUserTeam1Proposals(t, person.phone.app); len(open) != 0 {
			t.Errorf("%s's phone still shows the change that landed: %s", person.Name, listed)
		}
	}
	if err := team.AwaitServerRole(ctx, cleo.member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
}

// person's app says why they cannot make a change of role, and nothing is signed.
func refuseUserTeam1Role(ctx context.Context, t testing.TB, closing *caseClose, person, of *userTeam1AppPerson, role string, why error) {
	t.Helper()
	before := person.config.Pin().GetVersion()
	for what, act := range map[string]func(string) (string, error){
		"plans": person.phone.app.Team().PlanChangeRole, "confirms": person.phone.app.Team().ChangeRole,
	} {
		if refused, text := askUserTeam1Role(t, act, of.member.MemberId, role); refused.Ok || !strings.Contains(refused.Message, why.Error()) {
			t.Errorf("%s %s making %s %s: %s, want %q", person.Name, what, of.Name, role, text, why)
		} else {
			closing.Screens().Showed(person.Name+"'s phone", "the refused role change", refused.Message)
			closing.Screens().Says(person.Name+"'s phone", "the refused role change", why.Error())
		}
	}
	if err := person.config.CatchUp(ctx); err != nil || person.config.Pin().GetVersion() != before {
		t.Errorf("a refused change of role moved the log past %d: %v", before, err)
	}
}

// What the processor bills for the seats the team bought, which its people at work hold.
func billUserTeam1Seats(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, storeClock *directFixtureClock, team *WorldTeam, seats int64, cents int64) {
	t.Helper()
	now := server.NowUtc()
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), seats)
	subscription := model.GetLiveTeamSubscription(ctx, team.NetworkId)
	if subscription == nil {
		t.Fatal("the team Ana bought has no live subscription")
	}
	account, err := world.stripe.OpenPaygoAccount(&computetest.FakeStripePaygoArgs{
		CustomerId: subscription.CustomerId, TeamNetworkId: team.NetworkId.String(), Seats: 1,
		TeamSubscriptionId: subscription.SubscriptionId, TeamPeriodEnd: subscription.AnchorTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := account.SetSeats(seats); err != nil {
		t.Fatal(err)
	}
	storeClock.Advance(max(0, account.PeriodEnd().Sub(storeClock.Now())))
	if _, err := account.Renew(); err != nil {
		t.Fatal(err)
	}
	invoices := account.Invoices()
	if invoice := invoices[len(invoices)-1]; invoice.Seats != seats || invoice.Amount != cents {
		t.Errorf("the invoice bills %d seats at %d cents, want %d at %d", invoice.Seats, invoice.Amount, seats, cents)
	}
}

// One row of the app's members table.
type userTeam1Row struct {
	MemberId   string `json:"member_id"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	RoleSigned bool   `json:"role_signed"`
	ServerRole string `json:"server_role"`
	Pending    bool   `json:"pending"`
}

// Both admins' tables show these people alone, each at the role the config signs, which is the server's too.
func requireUserTeam1Table(ctx context.Context, t testing.TB, admins map[string]*sdk.Sidecar, closing *caseClose, want map[*userTeam1AppPerson]string) {
	t.Helper()
	for device, app := range admins {
		last := ""
		userRecoveryWait(ctx, t, device+"'s members table", func() (bool, error) {
			answer, err := app.Team().Members(`{}`)
			page := struct {
				userDecTeamAnswer
				Members []*userTeam1Row `json:"members"`
			}{}
			if err != nil || json.Unmarshal([]byte(answer), &page) != nil || !page.Ok || len(page.Members) != len(want) {
				last = answer
				return false, err
			}
			rows := map[string]*userTeam1Row{}
			for _, row := range page.Members {
				rows[row.MemberId] = row
			}
			last = answer
			for person, role := range want {
				row := rows[person.member.MemberId.String()]
				if row == nil || row.Role != role || !row.RoleSigned || row.ServerRole != "" || row.Pending {
					return false, nil
				}
			}
			return true, nil
		})
		closing.Screens().Showed(device, "members", last)
	}
}

// Ben reads what the removal ends, and confirms it.
func removeUserTeam1InTheApp(ctx context.Context, t testing.TB, closing *caseClose, ben, cleo *userTeam1AppPerson) {
	t.Helper()
	request := `{"member_id":"` + cleo.member.MemberId.String() + `"}`
	planned := struct {
		userDecTeamAnswer
		Plan *struct {
			Role       string   `json:"role"`
			AdminSet   bool     `json:"admin_set"`
			Signatures int      `json:"signatures"`
			DeviceIds  []string `json:"device_ids"`
		} `json:"plan"`
	}{}
	answer, err := ben.phone.app.Team().PlanRemoveMember(request)
	if err != nil || json.Unmarshal([]byte(answer), &planned) != nil || !planned.Ok || planned.Plan == nil {
		t.Fatalf("the app plans Cleo's removal: %s, %v", answer, err)
	}
	if plan := planned.Plan; plan.Role != "auditor" || plan.AdminSet || plan.Signatures != 1 || len(plan.DeviceIds) != 1 ||
		plan.DeviceIds[0] != cleo.phone.app.Core().Identity().SidecarId.String() {
		t.Errorf("the removal's plan reads %s", answer)
	}
	closing.Screens().Showed("Ben's phone", "the removal", answer)
	removed := struct {
		userDecTeamAnswer
		Denied     bool `json:"denied"`
		Revocation *struct {
			EntryVersion uint64 `json:"entry_version"`
			Pending      bool   `json:"pending"`
		} `json:"revocation"`
	}{}
	answer, err = ben.phone.app.Team().RemoveMember(request)
	if err != nil || json.Unmarshal([]byte(answer), &removed) != nil || !removed.Ok || !removed.Denied ||
		removed.Revocation == nil || removed.Revocation.EntryVersion == 0 {
		t.Fatalf("Ben removes Cleo in the app: %s, %v", answer, err)
	}
}
