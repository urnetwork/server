//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-1 as its people do it in the app: Ana turns her own network into a team and buys the plan on her phone, invites
// Ben and Cleo by mail from it, and each opens the link on a phone of their own, signs in and joins. Every step is the
// Team screen's (sdk/sidecar_team.go). Two parts stand in for what the app does not do yet: the link's client-only
// fragment, which the app's invite leaves out, is appended here at Ana's phone, and her phone signs the memberships and
// the admissions, which the app has no button for.
//
// user_team_create_test.go holds the shared repo, the directory, the vaults and the returning member's keys.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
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

func runUserTeam1InTheApp(ctx context.Context, world *computeLedgerStripeFixture, storeClock *directFixtureClock, closing *caseClose, qualification *userTeamQualification) {
	t := world.t
	t.Helper()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats,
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
	fileUserTeam1SdkStatement(ctx, t, world.World, team, ana.phone.app.Core(), ana.config, bridge.SignedType_SIGNED_ADMIN_SET,
		func(header *bridge.StatementHeader) proto.Message {
			return &protocol.AdminSet{Header: header, Owners: [][]byte{team.Owner.MemberId.Bytes()}, Admins: [][]byte{ben.member.MemberId.Bytes()}, Threshold: 1}
		})
	if err := team.AwaitServerRole(ctx, ben.member, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	joinUserTeam1InTheApp(ctx, t, world.World, closing, team, ana, cleo, mail)
	defer func() { cleo.close() }()
	// The link used twice (§7.5): Cleo's own page hears of the same membership again, and Eli has no use of it.
	reopenUserTeam1Link(ctx, t, world.World, closing, team, cleo, mail[cleo.Email].Link)
	refuseUserTeam1Link(ctx, t, world.World, closing, eli, mail[cleo.Email].Link, "the link used again", "The invite is not valid.")

	qualification.checkpoint(t, world.World)

	// 3. Three people for one seat's price, on both admins' screens and on the invoice.
	admins := map[string]*sdk.Sidecar{"Ana's phone": ana.phone.app, "Ben's phone": ben.phone.app}
	requireUserDecSeats(ctx, t, admins, userDecSeatsAsBilled(true, userPay6IncludedSeats))
	for device, app := range admins {
		shown, err := app.Team().State()
		if err != nil {
			t.Fatalf("%s's Team screen: %v", device, err)
		}
		closing.Screens().Showed(device, "seats", shown)
		closing.Screens().Says(device, "seats", fmt.Sprintf(`"seats":{"paid":%d,"used":%d}`, userPay6IncludedSeats, userPay6IncludedSeats))
	}
	billUserTeam1Seats(ctx, t, world, storeClock, team, userPay6IncludedSeats, userPay6MonthlyCents)

	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "member"})
	changeUserTeam1Role(ctx, t, world.World, team, ben.phone.app.Core(), ben.config, cleo.member.MemberId)
	if err := team.AwaitServerRole(ctx, cleo.member, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	requireUserTeam1Table(ctx, t, admins, closing, map[*userTeam1AppPerson]string{ana: "owner", ben: "admin", cleo: "auditor"})

	qualification.checkpoint(t, world.World)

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

func newUserTeam1AppPerson(ctx context.Context, t testing.TB, world *World, name string) *userTeam1AppPerson {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return &userTeam1AppPerson{WorldPerson: person}
}

func userTeam1PhoneConfig(ctx context.Context, t testing.TB, person *userTeam1AppPerson) *sidecar.ConfigClient {
	t.Helper()
	config, err := person.phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("%s's phone follows the team: %v", person.Name, err)
	}
	return config
}

// The invitation the app gives Ana to send, with her phone's half of the link, in the invitee's mail.
func inviteUserTeam1InTheApp(ctx context.Context, t testing.TB, closing *caseClose, team *WorldTeam, ana, invitee *userTeam1AppPerson,
	role string, bridgeRole bridge.MemberRole, mail userTeam1Mail,
) {
	t.Helper()
	answer, err := ana.phone.app.Team().Invite(`{"email":"` + invitee.Email + `","role":"` + role + `"}`)
	invited := userDecTeamAct(t, "the invitation of "+invitee.Name, answer, err)
	if !invited.Ok || invited.Invite == "" {
		t.Fatalf("the app's invitation of %s answered code %q: %s", invitee.Name, invited.Code, invited.Message)
	}
	core := ana.phone.app.Core()
	identity := core.Identity()
	anchor, err := core.Anchor()
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := sidecar.NewMemberInviteFragment(anchor.GenesisSha256, ana.config.Pin(), identity.SidecarId, identity.IdentityPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	link, err := sidecar.FormatMemberInvite(invited.Invite, fragment)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(invite.Erase)
	// the half after the # reaches no server, in a request or in what one keeps
	_, secret, found := strings.Cut(link, "#")
	if !found || secret == "" {
		t.Fatal("the link carries no client-only half")
	}
	closing.Plant(closing.currentCapture(), "the invitation's half after the #", secret)
	mail[invitee.Email] = &WorldTeamInvite{Email: invitee.Email, Role: bridgeRole, InviteId: invite.InviteId(), Link: link, invite: invite}
}

// What accepting a link in the app answers.
type userTeam1Accepted struct {
	userDecTeamAnswer
	NetworkId   server.Id `json:"network_id"`
	MemberId    server.Id `json:"member_id"`
	InvitedRole string    `json:"invited_role"`
	ByJwt       string    `json:"by_jwt"`
	Role        string    `json:"role"`
}

func acceptUserTeam1Link(t testing.TB, phone *userSdkPhone, link string) *userTeam1Accepted {
	t.Helper()
	request, err := json.Marshal(map[string]string{"invite": link})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := phone.app.Team().AcceptInvite(string(request))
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
	refused := acceptUserTeam1Link(t, phone, link)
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
	again := acceptUserTeam1Link(t, phone, link)
	if !again.Ok || again.NetworkId != team.NetworkId || sidecar.Id(again.MemberId) != person.member.MemberId {
		t.Errorf("%s opens the link again: ok %t, %q, member %s, want %s", person.Name, again.Ok, again.Message, again.MemberId, person.member.MemberId)
	}
	closing.Screens().Showed(person.Name+"'s phone", "the invitation", link)
}

// The invitee's own phone: the link, the sign-in to the team it answers, then the device, which Ana's phone admits.
func joinUserTeam1InTheApp(ctx context.Context, t testing.TB, world *World, closing *caseClose, team *WorldTeam, ana, person *userTeam1AppPerson, mail userTeam1Mail) {
	t.Helper()
	invite := mail[person.Email]
	closing.Screens().Showed(person.Name+"'s phone", "the invitation", invite.Link)
	bearer, _, _ := strings.Cut(invite.Link, "#")
	closing.Screens().Says(person.Name+"'s phone", "the invitation", bearer)
	received, err := sidecar.ParseMemberInvite(invite.Link, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer received.Erase()
	wantRole, _ := worldTeamServerRole(invite.Role)
	member, root := func() (*WorldTeamMember, string) {
		phone, closePhone := signInUserTeam1Phone(ctx, t, world, person.PersonalRoot)
		defer closePhone()
		accepted := acceptUserTeam1Link(t, phone, invite.Link)
		if !accepted.Ok || accepted.NetworkId != team.NetworkId || accepted.InvitedRole != string(wantRole) {
			t.Fatalf("%s accepts: ok %t, %s, role %s", person.Name, accepted.Ok, accepted.Message, accepted.InvitedRole)
		}
		member := &WorldTeamMember{WorldPerson: person.WorldPerson, MemberId: sidecar.Id(accepted.MemberId), Role: invite.Role}
		// an Admin's membership is signed as a member's first, and the AdminSet makes the Admin
		fileUserTeam1SdkStatement(ctx, t, world, team, ana.phone.app.Core(), ana.config, bridge.SignedType_SIGNED_MEMBER_ADMIT,
			func(header *bridge.StatementHeader) proto.Message {
				return &protocol.MemberAdmit{Header: header, MemberId: member.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER}
			})
		answer, err := phone.app.Team().SwitchNetwork(`{"network_id":"` + team.NetworkId.String() + `"}`)
		switched := &userTeam1Accepted{}
		if err != nil || json.Unmarshal([]byte(answer), switched) != nil || !switched.Ok || switched.ByJwt == "" ||
			switched.NetworkId != team.NetworkId || switched.MemberId != accepted.MemberId {
			t.Fatalf("%s signs in to the team: ok %t, %s, %v", person.Name, switched.Ok, switched.Message, err)
		}
		return member, switched.ByJwt
	}()
	member.Root = "Bearer " + root
	person.member = member
	person.phone, person.close = openUserDecTeamPhone(ctx, t, world, root)
	person.config, _ = admitUserTeam1Phone(ctx, t, team, member, invite, received, person.phone, func(admit *protocol.SidecarAdmit) *bridge.AuthPin {
		pin, _ := fileUserTeam1SdkStatement(ctx, t, world, team, ana.phone.app.Core(), ana.config, bridge.SignedType_SIGNED_SIDECAR_ADMIT,
			func(header *bridge.StatementHeader) proto.Message {
				admit.Header = header
				return admit
			})
		return pin
	})
}

// What the processor bills for people at work, by the seats the meter reported to it.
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
