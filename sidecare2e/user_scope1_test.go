//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-1 (QD-1629, QD-1659 to QD-1661, QD-1663): a team's member connects a service on one platform and ends it from
// another, by Disconnect, by Replace and by her own Leave. An admin's removal of a member ends nothing at a provider,
// tells the admin so, and leaves the sign-ins to lapse on each provider's clock.
//
// A phone's own redirects are reached here by naming the fixture's phone Android and its tablet iOS to their connected
// services. Microsoft's Android client takes the claimed App Link. Google gives an Android app none (CO-35), so Google
// signs in through the tablet's callback, the desk's loopback and the phone's AuthorizationClient.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userScope1Google        = "google"
	userScope1Outlook       = "outlook"
	userScope1MicrosoftUser = "dana-work"
	userScope1GoogleNote    = "Green for the shutters."
	userScope1OutlookNote   = "Seating, music, rain."
	userScope1GoogleEvent   = "Lantern fitting"
	userScope1OutlookEvent  = "Courtyard walk-through"
	userScope1ConsentPage   = "https://" + computetest.FakeMicrosoftLoginHost + "/consent/manage"
)

// The tools her agents use a connection with.
var userScope1Tools = []string{sidecar.ServiceToolCall, sidecar.CalendarToolList}

// Dana, a Member of a studio's team, and those who can remove her.
type userScope1Team struct {
	*WorldTeam
	owner     *sidecart3.T3Device
	ben       *WorldTeamMember
	benLaptop *sidecart3.T3Device
	// Dana's credential, her desk, and the old laptop she loses.
	danaRoot string
	desk     *sidecart3.T3Device
	old      *sidecart3.T3Device
}

// Opens the team: its owner, Ben, an Admin, and Dana with two computers. It answers her computers as the network the
// world's desk is on, with her credential.
func openUserScope1Team(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*userScope1Team, *WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "studio", 1, nil
	settings.OwnerDeviceSettings = configure
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create the studio", err, nil)
	}
	self := &userScope1Team{WorldTeam: team, owner: team.Owner.Devices()[0]}
	self.ben, self.benLaptop = enrollUserTeam4Member(ctx, t, world.World, team, self.owner, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if _, err := team.SetAdmins(ctx, self.owner, []*WorldTeamMember{self.ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, self.ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}

	person, err := world.NewPerson(ctx, "dana")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, self.owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	dana, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, self.owner, dana); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana", Root: dana.Root, MemberId: dana.MemberId, Count: 2, Settings: configure})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, dana, invite, devices); err != nil {
		t.Fatal(err)
	}
	self.danaRoot, self.desk, self.old = strings.TrimPrefix(dana.Root, "Bearer "), devices[0], devices[1]
	world.awaitApiProjection(ctx, self.desk)
	return self, &WorldNetwork{T3Network: team.T3Network, Clients: devices}, self.danaRoot
}

// The case as it runs: Dana's devices, her two services and what each keeps for her.
type userScope1 struct {
	t        testing.TB
	world    *userToolWorld
	team     *userScope1Team
	services *userToolServices
	phone    *userToolStation
	tablet   *userToolStation
	// Her browser on each device, signed in to each provider.
	phoneGoogle, phoneMicrosoft   *userToolBrowser
	tabletGoogle, tabletMicrosoft *userToolBrowser
	// The day her two events are on.
	day time.Time
}

// Dana ends her connections from the platform that did not make them, three ways, and an admin's removal of a new
// member ends none.
func TestE2eUserScope1(t *testing.T) {
	qualification := readUserToolQualification(t, "SCOPE-1")
	settings := userTool4Settings("studio")
	settings.Close = "SCOPE-1"
	settings.PhonePlatform = sidecar.DeviceSealPlatformAndroid
	// her desk serves the calendar links beside the connections, as ur daemon does
	settings.DeskMethods = userTool3Settings(settings.Name).DeskMethods
	settings.ConfigureWorld = func(world *WorldSettings) {
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	}
	var team *userScope1Team
	settings.Person = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
		opened, network, root := openUserScope1Team(ctx, t, world, configure)
		team = opened
		return network, root
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		tablet := openUserSdkPhoneWithApp(ctx, t, world.space, team.danaRoot,
			openUserSdkAppOn(sidecar.DeviceSealPlatformIos), sdk.SidecarComponentEvs)
		defer tablet.close(t)
		userFindAdmitPhone(ctx, t, world.desk.device, tablet.app)
		// what she acknowledges and connects there is kept in her vault, whose key her desk sends once the tablet stands
		awaitNoticeRepoKey(ctx, t, "tablet", tablet.app.Core(), world.vaultId)
		world.public.awaitPolicy(ctx, tablet.app.Core())
		self := openUserScope1(ctx, t, world, team, tablet.app)
		self.closeOpens()

		self.disconnectElsewhere(ctx)
		world.readLastRun(ctx, t, qualification)
		self.replaceElsewhere(ctx)
		self.leave(ctx)
		self.removeFresh(ctx)

		self.services.requireNoSecret(world.desk.events.shown(), self.phone.events.shown(), self.tablet.events.shown())
		private := self.services.secrets()
		private["Google's note"], private["Microsoft's note"] = userScope1GoogleNote, userScope1OutlookNote
		private["Google's event"], private["Microsoft's event"] = userScope1GoogleEvent, userScope1OutlookEvent
		world.requirePrivate(t, private)
		self.phone.model.check(t)
		self.tablet.model.check(t)
		self.closes()
		qualification.hold()
	})
}

const (
	userScope1Tablet = "tablet"
	userScope1Old    = "old laptop"
	userScope1Owner  = "the owner's computer"
	userScope1Ben    = "Ben's computer"
	userScope1Admin  = "Ben's phone"
	userScope1Cleo   = "Cleo's computer"
	userScope1Joined = "Cleo's phone"
)

// What the shared close reads of the studio as Dana's devices find it: who let whom in.
func (self *userScope1) closeOpens() {
	closing, team := self.world.closing, self.team
	id := func(device *sidecart3.T3Device) sidecar.Id { return device.Sidecar().Identity().SidecarId }
	closing.inTeam(map[sidecar.Id]string{id(team.owner): userScope1Owner, id(team.benLaptop): userScope1Ben, id(team.desk): userToolLaptop, id(team.old): userScope1Old},
		"repo_create(directory) by "+userScope1Owner,
		"member_admit by "+userScope1Owner, "sidecar_admit by "+userScope1Owner, "admin_set by "+userScope1Owner,
		"member_admit by "+userScope1Owner, "sidecar_admit by "+userScope1Owner, "sidecar_admit by "+userToolLaptop)
	closing.admitted(self.tablet.core, userScope1Tablet)
	// each connection and each calendar link stands once in the phone's list, and none is left at the end
	closing.connections(self.world.phone.app)
	closing.reached = true
}

// What the shared close reads at the end, beyond what each step said.
func (self *userScope1) closes() {
	closing := self.world.closing
	closing.plant(map[string]string{
		"Google's note": userScope1GoogleNote, "Microsoft's note": userScope1OutlookNote, "Google's event": userScope1GoogleEvent, "Microsoft's event": userScope1OutlookEvent,
	})
	closing.shows(userToolPhone, "the phone's own agent", self.phone.events.shown(), "You have phone-outlook.", "You have phone-google.")
	closing.shows(userScope1Tablet, "the tablet's own agent", self.tablet.events.shown(), "You have tablet-google.", "You have replaced-google.", "You have replaced-outlook.")
	closing.disconnected(userScope1Google)
	closing.disconnected(userScope1Outlook)
	studio := self.team.T3Network
	// a connection is no compute, and every agent's model is its own device's
	closing.caseClose.computeLedger(studio).MovesNothing("inference "+studio.Name, studio.Name)
	closing.asksThePerson(self.t)
}

// Opens the services to Dana's devices, with an account at each provider that keeps a note and an event.
func openUserScope1(ctx context.Context, t testing.TB, world *userToolWorld, team *userScope1Team, tablet *sdk.Sidecar) *userScope1 {
	t.Helper()
	services := startUserToolServices(t, world.public)
	for _, core := range []*sidecar.Sidecar{world.desk.core, world.phone.app.Core(), tablet.Core()} {
		services.install(ctx, core)
	}
	self := &userScope1{
		t: t, world: world, team: team, services: services,
		phone: openUserToolHandheld(t, world.phone.app), tablet: openUserToolHandheld(t, tablet),
		day: time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 2),
	}
	handheld := func(user string) *userToolBrowser {
		browser := services.browser(&computetest.FakeOauthConsent{User: user})
		browser.handheld = true
		return browser
	}
	self.phoneGoogle, self.phoneMicrosoft = handheld("dana"), handheld(userScope1MicrosoftUser)
	self.tabletGoogle, self.tabletMicrosoft = handheld("dana"), handheld(userScope1MicrosoftUser)
	if err := errors.Join(
		services.google.AddUser(&computetest.FakeOauthUserArgs{Name: "dana"}),
		services.microsoft.AddUser(&computetest.FakeOauthUserArgs{Name: userScope1MicrosoftUser}),
		services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarGoogle, Name: "dana"}),
		services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarMicrosoft, Name: userScope1MicrosoftUser}),
	); err != nil {
		t.Fatal(err)
	}
	services.googleNotes.keep("Paint", userScope1GoogleNote)
	services.microsoftNotes.keep("Agenda", userScope1OutlookNote)
	for _, held := range []struct {
		account string
		title   string
		put     func(account string, calendarId string, event []byte) (string, string, error)
	}{
		{account: "dana", title: userScope1GoogleEvent, put: services.calendar.PutGoogleEvent},
		{account: userScope1MicrosoftUser, title: userScope1OutlookEvent, put: services.calendar.PutGraphEvent},
	} {
		calendarId, err := services.calendar.AddCalendar(held.account, &computetest.FakeCalendarArgs{Name: "Work", TimeZone: "UTC", Default: true})
		if err != nil {
			t.Fatal(err)
		}
		event := map[string]any{}
		start, end := self.day.Add(9*time.Hour), self.day.Add(10*time.Hour)
		if held.account == "dana" {
			event["summary"] = held.title
			event["start"], event["end"] = map[string]any{"dateTime": start.Format(time.RFC3339)}, map[string]any{"dateTime": end.Format(time.RFC3339)}
		} else {
			const graphTime = "2006-01-02T15:04:05"
			event["subject"] = held.title
			event["start"], event["end"] = map[string]any{"dateTime": start.Format(graphTime), "timeZone": "UTC"}, map[string]any{"dateTime": end.Format(graphTime), "timeZone": "UTC"}
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := held.put(held.account, calendarId, encoded); err != nil {
			t.Fatalf("keep %s: %v", held.title, err)
		}
	}
	return self
}

// Each device made one of the connections, and the phone also uses the tablet's by a sign-in of its own. The phone
// disconnects what the tablet made, and the desk what the phone made.
func (self *userScope1) disconnectElsewhere(ctx context.Context) {
	t := self.t
	t.Helper()
	desk, google, microsoft := self.world.desk, self.services.google, self.services.microsoft
	self.connectOnTablet(ctx)
	self.connectOnPhone(ctx)
	self.link(self.tablet.app, userScope1Google, sidecar.CalendarLinkFormGoogle)
	self.link(self.phone.app, userScope1Outlook, sidecar.CalendarLinkFormMicrosoft)
	closing := self.world.closing
	closing.sealed(userScope1Tablet, userToolPhone, userScope1Tablet, userToolPhone)

	self.awaitLinked(ctx, self.phone.core, userScope1Google)
	here := self.services.signInApp(ctx, self.phone.app, self.phoneGoogle, func(connections *sdk.SidecarConnections, listener sdk.SidecarConnectListener) error {
		self.acknowledge(self.phone.app, "connect:google")
		return connections.UseHere(userScope1Google, listener)
	})
	if here.Refusal != nil || here.Connection == nil || here.Connection.Label != userScope1Google {
		t.Fatalf("Google on Dana's phone ended as %+v", here)
	}
	if authorizations := google.Authorizations(); !authorizations[len(authorizations)-1].Android {
		t.Fatal("Dana's phone signed in to Google through a page")
	}

	tabletAgent := self.tablet.openAgent("slate", userScope1Tools...)
	phoneAgent := self.phone.openAgent("pocket", userScope1Tools...)
	closing.registered(userScope1Tablet, userToolPhone, userToolLaptop)
	self.use(ctx, self.tablet, tabletAgent, userScope1Google, "tablet-google")
	self.use(ctx, self.phone, phoneAgent, userScope1Outlook, "phone-outlook")
	self.use(ctx, self.phone, phoneAgent, userScope1Google, "phone-google")
	self.awaitLinked(ctx, desk.core, userScope1Outlook)
	self.acknowledge(desk.app, "connect:microsoft")
	self.use(ctx, desk.userToolStation, desk.newAgent(ctx, "clerk", userScope1Tools...), userScope1Outlook, "desk-outlook")

	// Google: the tablet's token at its endpoint, and the phone's own grant through Play services.
	standing := self.standing(google, "dana")
	if len(standing) != 2 || standing[0].Platform == standing[1].Platform {
		t.Fatalf("Google holds %+v for the tablet and the phone", standing)
	}
	if err := self.phone.app.Connections().Disconnect(userScope1Google); err != nil {
		t.Fatalf("disconnect Google on the phone: %v", err)
	}
	self.requireEnded(google, standing, computetest.FakeOauthGrantRevoked)
	self.awaitGone(ctx, userScope1Google)
	// the connection and its calendar link, which the tablet made, so the phone first made itself an admin of each
	closing.signed("repo_admin by "+userToolPhone, "repo_delete by "+userToolPhone, "repo_admin by "+userToolPhone, "repo_delete by "+userToolPhone)
	self.refused(ctx, self.tablet, tabletAgent, userScope1Google, "tablet-gone")

	// Microsoft ends no single token, so the terminal sends Dana to the page where she removes the app.
	standing = self.standing(microsoft, userScope1MicrosoftUser)
	if len(standing) != 1 {
		t.Fatalf("Microsoft holds %d grants of Dana's, want the one her devices share", len(standing))
	}
	terminal := startUserToolTerminal(t, desk.cli.command(ctx, desk.cli.executable, "disconnect", userScope1Outlook))
	terminal.expect("Disconnect " + userScope1Outlook + ", so no agent's tool reaches it? [y/N] ")
	terminal.answer("y")
	screen, err := terminal.wait()
	self.services.show(screen)
	for _, want := range []string{"disconnected " + userScope1Outlook, "removes the calendar link " + userScope1Outlook, "remove the app at " + userScope1ConsentPage} {
		if err != nil || !strings.Contains(screen, want) {
			t.Errorf("ur disconnect %s does not say %q: %v\n%s", userScope1Outlook, want, err, screen)
		}
	}
	closing.shows(userToolLaptop, "ur disconnect", screen, "disconnected "+userScope1Outlook, "remove the app at "+userScope1ConsentPage)
	if err := self.phoneMicrosoft.removeApp(userScope1ConsentPage); err != nil {
		t.Fatal(err)
	}
	self.requireEnded(microsoft, standing, computetest.FakeOauthGrantEndedByProvider)
	self.awaitGone(ctx, userScope1Outlook)
	// both were the phone's to make
	closing.signed("repo_admin by "+userToolLaptop, "repo_delete by "+userToolLaptop, "repo_admin by "+userToolLaptop, "repo_delete by "+userToolLaptop)
	self.refused(ctx, self.phone, phoneAgent, userScope1Outlook, "phone-gone")
}

// Dana connects both again, Google at the desk this time, and loses her old laptop, which held a copy of every token.
// The tablet, which made neither connection, replaces both.
func (self *userScope1) replaceElsewhere(ctx context.Context) {
	t := self.t
	t.Helper()
	desk, google, microsoft := self.world.desk, self.services.google, self.services.microsoft
	browser := self.services.browser(&computetest.FakeOauthConsent{User: "dana"})
	if screen, err := self.services.signInAtDesk(ctx, desk, browser, "connect", "google"); err != nil || !strings.Contains(screen, "connected   "+userScope1Google+": ") {
		t.Fatalf("connect Google at the desk: %v\n%s", err, screen)
	}
	terminal := startUserToolTerminal(t, desk.cli.command(ctx, desk.cli.executable, "calendar", "link", "set", userScope1Google, "--google", "--connection="+userScope1Google))
	terminal.expect("Save this link? [y/N] ")
	terminal.answer("y")
	if screen, err := terminal.wait(); err != nil || !strings.Contains(screen, "saved       "+userScope1Google+": Work") {
		t.Fatalf("ur calendar link set: %v\n%s", err, screen)
	}
	self.connectOnPhone(ctx)
	self.link(self.phone.app, userScope1Outlook, sidecar.CalendarLinkFormMicrosoft)
	for _, label := range []string{userScope1Google, userScope1Outlook} {
		self.awaitLinked(ctx, self.tablet.core, label)
	}

	closing := self.world.closing
	closing.sealed(userToolLaptop, userToolLaptop, userToolPhone, userToolPhone)

	// her other devices may be at something for the old laptop as it goes
	expectUserStartGone(t, closing.caseClose, "her lost old laptop", self.team.old.Sidecar().Identity().ClientId.String())
	self.team.Retire(self.team.old)
	lost := self.team.old.Sidecar().Identity().SidecarId
	userLifeRevokePhone(ctx, t, self.phone.app, lost)
	closing.signed("sidecar_revoke by " + userToolPhone)
	self.awaitOffers(ctx, lost, userScope1Google, userScope1Outlook)

	copied := map[*computetest.FakeOauthIssuer][]*computetest.FakeOauthGrant{
		google: self.standing(google, "dana"), microsoft: self.standing(microsoft, userScope1MicrosoftUser),
	}
	if len(copied[google]) != 1 || copied[google][0].Platform != computetest.FakeOauthPlatformDesktop || len(copied[microsoft]) != 1 {
		t.Fatalf("before the replacements Google holds %+v and Microsoft %+v", copied[google], copied[microsoft])
	}
	self.acknowledge(self.tablet.app, "connect:microsoft")
	for _, replaced := range []struct {
		label    string
		issuer   *computetest.FakeOauthIssuer
		user     string
		browser  *userToolBrowser
		reason   string
		redirect string
	}{
		{label: userScope1Google, issuer: google, user: "dana", browser: self.tabletGoogle, reason: computetest.FakeOauthGrantRevoked},
		{label: userScope1Outlook, issuer: microsoft, user: userScope1MicrosoftUser, browser: self.tabletMicrosoft,
			reason: computetest.FakeOauthGrantEndedByProvider, redirect: computetest.FakeMicrosoftIosRedirect},
	} {
		ended := self.services.signInApp(ctx, self.tablet.app, replaced.browser, func(connections *sdk.SidecarConnections, listener sdk.SidecarConnectListener) error {
			return connections.Replace(replaced.label, listener)
		})
		if ended.Refusal != nil || ended.Connection == nil || ended.Connection.Label != replaced.label || ended.Connection.State != sidecar.ConnectionStateActive {
			t.Fatalf("replacing %s on the tablet ended as %+v", replaced.label, ended)
		}
		self.requireEnded(replaced.issuer, copied[replaced.issuer], replaced.reason)
		standing := self.standing(replaced.issuer, replaced.user)
		if len(standing) != 1 || standing[0].Created.Before(self.grant(replaced.issuer, copied[replaced.issuer][0].Id).EndedAt) {
			t.Errorf("%s was replaced before the copies of it ended: %+v", replaced.label, standing)
		}
		if authorizations := replaced.issuer.Authorizations(); replaced.redirect != "" && authorizations[len(authorizations)-1].RedirectUri != replaced.redirect {
			t.Errorf("%s was replaced through %s", replaced.label, authorizations[len(authorizations)-1].RedirectUri)
		}
		// what the lost laptop copied opens nothing
		if refused := presentUserScope1(ctx, t, replaced.issuer, copied[replaced.issuer][0]); refused != computetest.FakeOauthInvalidGrant {
			t.Errorf("the old laptop's copy of %s's token was answered %q", replaced.label, refused)
		}
	}
	if !slices.Equal(self.tabletMicrosoft.removedAt, []string{userScope1ConsentPage}) || len(self.tabletGoogle.removedAt) != 0 {
		t.Errorf("the tablet sent Dana to %v and %v first", self.tabletMicrosoft.removedAt, self.tabletGoogle.removedAt)
	}
	self.awaitOffers(ctx, lost)

	agent := self.tablet.openAgent("slate-again", userScope1Tools...)
	closing.registered(userScope1Tablet)
	self.use(ctx, self.tablet, agent, userScope1Google, "replaced-google")
	self.use(ctx, self.tablet, agent, userScope1Outlook, "replaced-outlook")
	// the desk's own platform must sign in once more before its agents use Google again
	self.services.awaitConnection(ctx, desk.core, userScope1Google, func(view *sidecar.ConnectionView) bool {
		return !slices.ContainsFunc(view.Features, func(feature sidecar.ConnectionFeature) bool { return feature.On })
	})
}

// Dana leaves by her own act at the desk's terminal, which made neither standing sign-in. It names what it ends before it
// asks her, and ends nothing before her yes.
func (self *userScope1) leave(ctx context.Context) {
	t := self.t
	t.Helper()
	desk, google, microsoft := self.world.desk, self.services.google, self.services.microsoft
	standing, shared := self.standing(google, "dana"), self.standing(microsoft, userScope1MicrosoftUser)
	const question = "End all of these on all your devices, as you leave this network? [y/N] "
	terminal := startUserToolTerminal(t, desk.cli.command(ctx, desk.cli.executable, "disconnect", "--all"))
	terminal.expect(question)
	if len(self.standing(google, "dana")) != len(standing) || len(self.standing(microsoft, userScope1MicrosoftUser)) != len(shared) {
		t.Error("a sign-in ended before Dana said yes to leaving")
	}
	terminal.answer("y")
	screen, err := terminal.wait()
	self.services.show(screen)
	asked, ended, _ := strings.Cut(screen, question)
	page := "remove the app at " + userScope1ConsentPage
	said := map[string][]string{asked: {page}, ended: {page, "You are still a member of this network until an Admin removes you."}}
	for _, label := range []string{userScope1Google, userScope1Outlook} {
		said[asked] = append(said[asked], "disconnect  "+label+": ", "removes the calendar link "+label+" (")
		said[ended] = append(said[ended], "disconnected "+label, "removed the calendar link "+label)
	}
	for text, wants := range said {
		for _, want := range wants {
			if err != nil || strings.Count(text, want) != 1 {
				t.Errorf("ur disconnect --all does not say %q once: %v\n%s", want, err, screen)
			}
		}
	}
	self.requireEnded(google, standing, computetest.FakeOauthGrantRevoked)
	if err := self.phoneMicrosoft.removeApp(userScope1ConsentPage); err != nil {
		t.Fatal(err)
	}
	self.requireEnded(microsoft, shared, computetest.FakeOauthGrantEndedByProvider)
	for issuer, user := range map[*computetest.FakeOauthIssuer]string{google: "dana", microsoft: userScope1MicrosoftUser} {
		if standing := self.standing(issuer, user); len(standing) != 0 {
			t.Errorf("%s still holds %d grants once Dana left", issuer.Mode(), len(standing))
		}
	}
	self.awaitGone(ctx, userScope1Google, userScope1Outlook)
	closing := self.world.closing
	closing.shows(userToolLaptop, "ur disconnect --all", screen, "disconnected "+userScope1Google, "You are still a member of this network until an Admin removes you.")
	// the laptop's own connection and its link, then the phone's, of which it first made itself an admin
	closing.signed("repo_delete by "+userToolLaptop, "repo_delete by "+userToolLaptop)
	closing.signed(slices.Repeat([]string{"repo_admin by " + userToolLaptop, "repo_delete by " + userToolLaptop}, 2)...)
}

// Cleo joins and connects both. Ben, an Admin, reads what a removal leaves and removes her: the providers hear nothing,
// no device keeps a copy to end later, and each sign-in lapses unused on its provider's clock.
func (self *userScope1) removeFresh(ctx context.Context) {
	t := self.t
	t.Helper()
	world, services, team := self.world, self.services, self.team
	cleo, laptop := enrollUserTeam4Member(ctx, t, world.World, team.WorldTeam, team.owner, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	phone := openUserSdkPhoneWithApp(ctx, t, world.space, strings.TrimPrefix(cleo.Root, "Bearer "), openUserSdkAppOn(sidecar.DeviceSealPlatformIos), sdk.SidecarComponentEvs)
	defer phone.close(t)
	userFindAdmitPhone(ctx, t, laptop, phone.app)
	vaultId, err := createDeviceMemberVault(ctx, laptop.Sidecar(), cleo.MemberId)
	if err != nil {
		t.Fatalf("create Cleo's vault: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, laptop, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	world.public.awaitPolicy(ctx, phone.app.Core())
	services.install(ctx, phone.app.Core())
	closing := world.closing
	closing.deviceNames[laptop.Sidecar().Identity().SidecarId], closing.deviceNames[phone.app.Core().Identity().SidecarId] = userScope1Cleo, userScope1Joined
	closing.signed("member_admit by "+userScope1Owner, "sidecar_admit by "+userScope1Owner, "sidecar_admit by "+userScope1Cleo)

	grants, repoIds := map[*computetest.FakeOauthIssuer]*computetest.FakeOauthGrant{}, []sidecar.Id{}
	for _, issuer := range []*computetest.FakeOauthIssuer{services.google, services.microsoft} {
		user, service := "cleo-"+string(issuer.Mode()), string(issuer.Mode())
		if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: user}); err != nil {
			t.Fatal(err)
		}
		browser := services.browser(&computetest.FakeOauthConsent{User: user})
		browser.handheld = true
		ended := services.connectInApp(ctx, phone.app, browser, `{"service":"`+service+`","features":["notes"]}`, "connect:"+service)
		if ended.Refusal != nil || ended.Connection == nil {
			t.Fatalf("%s ended as %+v on Cleo's phone", service, ended)
		}
		standing := self.standing(issuer, user)
		if len(standing) != 1 {
			t.Fatalf("%s holds %d grants of Cleo's", service, len(standing))
		}
		grants[issuer], repoIds = standing[0], append(repoIds, ended.Connection.RepoId)
	}
	closing.lostVaults(ctx, t, laptop.Follower().Client(), cleo.MemberId)

	benPhone, closeBen := openUserDecTeamPhone(ctx, t, world.World, strings.TrimPrefix(team.ben.Root, "Bearer "))
	defer closeBen()
	userFindAdmitPhone(ctx, t, team.benLaptop, benPhone.app)
	closing.deviceNames[benPhone.app.Core().Identity().SidecarId] = userScope1Admin
	closing.sealed(userScope1Joined, userScope1Joined)
	closing.signed("sidecar_admit by " + userScope1Ben)
	asked := map[*computetest.FakeOauthIssuer]int{}
	for issuer := range grants {
		asked[issuer] = len(issuer.Requests())
	}
	request := `{"member_id":"` + cleo.MemberId.String() + `"}`
	var planned struct {
		Ok   bool `json:"ok"`
		Plan struct {
			PlanId    string   `json:"plan_id"`
			DeviceIds []string `json:"device_ids"`
			Notice    string   `json:"notice"`
		} `json:"plan"`
	}
	answer, err := benPhone.app.Team().PlanRemoveMember(request)
	if err != nil || json.Unmarshal([]byte(answer), &planned) != nil || !planned.Ok || planned.Plan.PlanId == "" || len(planned.Plan.DeviceIds) != 2 {
		t.Fatalf("Ben's app planned Cleo's removal as %s: %v", answer, err)
	}
	for _, want := range []string{"Google and Microsoft are not told", "Google after six months", "Microsoft after 90 days"} {
		if !strings.Contains(planned.Plan.Notice, want) {
			t.Errorf("the removal's notice does not say %q: %s", want, planned.Plan.Notice)
		}
	}
	closing.shows(userScope1Admin, "the removal's notice", planned.Plan.Notice, "Google and Microsoft are not told", "Microsoft after 90 days")
	func() {
		cleo.stateLock.Lock()
		defer cleo.stateLock.Unlock()
		cleo.removed = true
	}()
	// Her devices' own clients, held from before: a device that has read of its removal names none any more, and what the
	// store then answers its keys is what counts here.
	held := map[string]*sidecar.EvsClient{"laptop": laptop.Sidecar().EvsClient(), "phone": phone.app.Core().EvsClient()}
	for name, evs := range held {
		if evs == nil {
			t.Fatalf("Cleo's %s has no client before her removal", name)
		}
	}
	team.Retire(laptop)
	var removed struct {
		Ok         bool `json:"ok"`
		Denied     bool `json:"denied"`
		Revocation *struct {
			ProposalId string `json:"proposal_id"`
		} `json:"revocation"`
	}
	answer, err = benPhone.app.Team().RemoveMember(userTeamPlannedRemoval(cleo.MemberId, planned.Plan.PlanId))
	if err != nil || json.Unmarshal([]byte(answer), &removed) != nil || !removed.Ok || !removed.Denied || removed.Revocation == nil || removed.Revocation.ProposalId != "" {
		t.Fatalf("Ben's app removed Cleo as %s: %v", answer, err)
	}
	closing.signed("member_revoke by " + userScope1Admin)

	// The network's copy is out of her devices' reach, and nobody else's device has one to act on.
	for name, evs := range held {
		for _, repoId := range repoIds {
			awaitPassiveVaultT3(t, ctx, "Cleo's "+name+" to be cut off from her sign-ins", func(step context.Context) (bool, error) {
				var body bytes.Buffer
				_, err := evs.Repo(repoId).ReadHead(step, &sidecar.EvsReadArgs{Path: "connection.json", Fresh: true, MaxByteCount: 1024 * 1024}, &body)
				return err != nil && body.Len() == 0, nil
			})
		}
	}
	for name, core := range map[string]*sidecar.Sidecar{"the owner's computer": team.owner.Sidecar(), "Ben's phone": benPhone.app.Core()} {
		if views, err := sidecar.SettledConnectionRead(ctx, core, core.ConnectionViews); err != nil || len(views) != 0 {
			t.Errorf("%s lists %d connections after the removal: %v", name, len(views), err)
		}
		replace, err := core.ConnectionReplace()
		if err != nil {
			t.Fatal(err)
		}
		if offers, err := sidecar.SettledConnectionRead(ctx, core, replace.Offers); err != nil || len(offers) != 0 {
			t.Errorf("%s keeps %d of Cleo's connections to end: %v", name, len(offers), err)
		}
	}

	// Each provider's own clock: Microsoft at 90 days, Google at six months unused.
	const day = 24 * time.Hour
	unheard := func(when string) {
		t.Helper()
		for issuer, grant := range grants {
			if count := len(issuer.Requests()) - asked[issuer]; count != 0 {
				t.Errorf("%s heard %d requests %s", issuer.Mode(), count, when)
			}
			if grant := self.grant(issuer, grant.Id); grant.Ended {
				t.Errorf("%s ended Cleo's sign-in %s: %s", issuer.Mode(), when, grant.EndReason)
			}
		}
	}
	unheard("at her removal")
	services.providerClock.Advance(90 * day)
	unheard("in the 90 days after it")
	if refused := presentUserScope1(ctx, t, services.microsoft, grants[services.microsoft]); refused != computetest.FakeOauthInvalidGrant {
		t.Errorf("Microsoft answered a sign-in unused for 90 days with %q", refused)
	}
	services.providerClock.Advance(90 * day)
	if refused := presentUserScope1(ctx, t, services.google, grants[services.google]); refused != computetest.FakeOauthInvalidGrant {
		t.Errorf("Google answered a sign-in unused for six months with %q", refused)
	}
	if grant := self.grant(services.google, grants[services.google].Id); !grant.Ended || grant.EndReason != computetest.FakeOauthGrantIdle {
		t.Errorf("Google holds Cleo's sign-in as %+v after six months", grant)
	}
	for issuer := range grants {
		if count := len(issuer.Requests()) - asked[issuer]; count != 1 {
			t.Errorf("%s heard %d requests since the removal, want the test's one", issuer.Mode(), count)
		}
	}
}

// Connects Google on the tablet, through its system's callback.
func (self *userScope1) connectOnTablet(ctx context.Context) {
	t := self.t
	t.Helper()
	self.acknowledge(self.tablet.app, "connect:google")
	ended := self.services.connectInApp(ctx, self.tablet.app, self.tabletGoogle, `{"service":"google","label":"google","features":["calendar","notes"]}`, "")
	self.requireConnected(ended, userScope1Google, "google")
	client, _ := self.services.google.Client(computetest.FakeOauthPlatformIos)
	authorizations := self.services.google.Authorizations()
	if last := authorizations[len(authorizations)-1]; last.ClientId != client.Id || last.RedirectUri != client.RedirectUris[0] {
		t.Fatalf("the tablet signed in to Google as %s through %s", last.ClientId, last.RedirectUri)
	}
}

// Connects Microsoft on the phone, through the App Link the app claims.
func (self *userScope1) connectOnPhone(ctx context.Context) {
	t := self.t
	t.Helper()
	self.acknowledge(self.phone.app, "connect:microsoft")
	ended := self.services.connectInApp(ctx, self.phone.app, self.phoneMicrosoft,
		`{"service":"microsoft","label":"outlook","features":["calendar","notes"],"app_link":true}`, "")
	self.requireConnected(ended, userScope1Outlook, "microsoft")
	authorizations := self.services.microsoft.Authorizations()
	if last := authorizations[len(authorizations)-1]; last.RedirectUri != computetest.FakeMicrosoftAppLinkRedirect {
		t.Fatalf("the phone signed in to Microsoft through %s", last.RedirectUri)
	}
}

// Holds that the service is connected under label with every feature on.
func (self *userScope1) requireConnected(ended *userToolSignedIn, label string, service string) {
	self.t.Helper()
	if ended.Refusal != nil || ended.Connection == nil || ended.Connection.Label != label || len(ended.FeaturesOff) != 0 {
		self.t.Fatalf("%s ended as %+v", label, ended)
	}
	checkUserTool4View(self.t, ended.Connection, service, map[string]bool{"calendar": true, "notes": true})
}

// Dana reads what connecting shares and acknowledges it, where this device has not shown it to her.
func (self *userScope1) acknowledge(app *sdk.Sidecar, disclosure string) {
	self.t.Helper()
	if safetyRouteView(self.t, app, disclosure).Covered {
		return
	}
	if err := app.AckDisclosure(disclosure); err != nil {
		self.t.Fatalf("acknowledge %s: %v", disclosure, err)
	}
}

// Links the connection's one calendar in the app, under the connection's own label.
func (self *userScope1) link(app *sdk.Sidecar, label string, form sidecar.CalendarLinkForm) {
	t := self.t
	t.Helper()
	request := map[string]any{"label": label, "form": form, "connection": label}
	encode := func() string {
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	text, err := app.Calendar().CheckLink(encode())
	check := &sidecar.CalendarLinkCheck{}
	if err != nil || json.Unmarshal([]byte(text), check) != nil || len(check.Calendars) != 1 || !check.Calendars[0].Writable {
		t.Fatalf("the app checked %s's calendars as %s: %v", label, text, err)
	}
	request["calendar"] = check.Calendars[0].Id
	if err := app.Calendar().SetLink(encode()); err != nil {
		t.Fatalf("link %s's calendar in the app: %v", label, err)
	}
}

// Waits until core lists label's connection and its calendar link.
func (self *userScope1) awaitLinked(ctx context.Context, core *sidecar.Sidecar, label string) {
	self.t.Helper()
	self.services.awaitConnection(ctx, core, label, nil)
	awaitPassiveVaultT3(self.t, ctx, "the calendar link "+label+" on another device", func(step context.Context) (bool, error) {
		links, err := sidecar.SettledConnectionRead(step, core, core.CalendarLinks)
		if err != nil && churnLoadTransient(err) != "" {
			return false, nil
		}
		return slices.ContainsFunc(links, func(link *sidecar.CalendarLinkView) bool { return link.Label == label }), err
	})
}

// An agent reads Dana's calendar and a note through label. Whatever reached the provider for it left by the one exit
// the connection keeps, on whichever device the agent runs.
func (self *userScope1) use(ctx context.Context, station *userToolStation, agent sidecar.HarnessAgent, label string, id string) {
	t := self.t
	t.Helper()
	origin, event, note := userTool4GoogleOrigin, userScope1GoogleEvent, userScope1GoogleNote
	hosts := append(self.services.google.Hosts(), userToolGoogleApiHost, computetest.FakeCalendarGoogleHost)
	if label == userScope1Outlook {
		origin, event, note = userTool4MicrosoftOrigin, userScope1OutlookEvent, userScope1OutlookNote
		hosts = append(self.services.microsoft.Hosts(), userToolMicrosoftApiHost, computetest.FakeCalendarGraphHost)
	}
	from := len(self.world.public.exitDials())
	ask := "What does " + label + " have for me? This is " + id + "."
	station.script(
		userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, id+"-agenda", sidecar.CalendarToolList, map[string]any{
			"calendar": label, "start": self.day.Format(time.RFC3339), "end": self.day.AddDate(0, 0, 1).Format(time.RFC3339),
		})),
		userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: id + "-agenda", ToolResultText: event}, id+"-note", label, http.MethodGet, origin+"/v1/notes/note-1", nil),
		userTool4Answered(id+"-note", note, "You have "+id+"."),
	)
	turn := station.prompt(ctx, agent, ask)
	if agenda := turn.call(t, id+"-agenda"); agenda.failed || turn.answer != "You have "+id+"." {
		t.Fatalf("%s's calendar read %s, and the agent answered %q", label, agenda.text, turn.answer)
	}
	userTool4Details(t, turn, id+"-note", http.StatusOK)

	exit := self.exit(ctx, station.core, label)
	addresses := self.world.public.addressesOf(hosts...)
	dials := 0
	for _, dial := range self.world.public.exitDials()[from:] {
		if !addresses[dial.Address.Addr().Unmap()] {
			continue
		}
		dials++
		if dial.ExitClientId != exit {
			t.Errorf("%s was reached at %s through %s, not the exit %s it keeps", label, dial.Address, dial.ExitClientId, exit)
		}
	}
	if dials == 0 {
		t.Errorf("%s reached %s through no exit", id, label)
	}
}

// The exit label's connection keeps, as core reads its record.
func (self *userScope1) exit(ctx context.Context, core *sidecar.Sidecar, label string) sidecar.Id {
	t := self.t
	t.Helper()
	store, err := core.ConnectionStore()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Connection.Label != label {
			continue
		}
		if entry.Connection.Exit == nil || !self.world.public.isExit(entry.Connection.Exit.ClientId) {
			t.Fatalf("%s keeps no exit of the volunteers': %+v", label, entry.Connection.Exit)
		}
		return entry.Connection.Exit.ClientId
	}
	t.Fatalf("no connection %s to read the exit of", label)
	return sidecar.Id{}
}

// The addresses names resolve to beyond the exits.
func (self *userPublicNet) addressesOf(names ...string) map[netip.Addr]bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	addresses := map[netip.Addr]bool{}
	for _, name := range names {
		for _, address := range self.answers[strings.ToLower(name)] {
			addresses[address] = true
		}
	}
	return addresses
}

// An agent on a device that used label is refused, and nothing reaches the provider for it.
func (self *userScope1) refused(ctx context.Context, station *userToolStation, agent sidecar.HarnessAgent, label string, id string) {
	t := self.t
	t.Helper()
	issuer, api, origin := self.services.google, self.services.googleNotes, userTool4GoogleOrigin
	if label == userScope1Outlook {
		issuer, api, origin = self.services.microsoft, self.services.microsoftNotes, userTool4MicrosoftOrigin
	}
	requests, calls := len(issuer.Requests()), len(api.taken())
	ask := "Read my " + label + " note once more. This is " + id + "."
	station.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: ask}, id, label, http.MethodGet, origin+"/v1/notes/note-1", nil),
		userTool4Answered(id, string(sidecar.ServiceCodeNoConnection), "It is disconnected."),
	)
	if gone := station.prompt(ctx, agent, ask).call(t, id); !gone.failed {
		t.Errorf("the disconnected %s answered %s", label, gone.text)
	}
	if len(issuer.Requests()) != requests || len(api.taken()) != calls {
		t.Errorf("the disconnected %s was asked again: %d sign-in requests and %d calls", label, len(issuer.Requests())-requests, len(api.taken())-calls)
	}
}

// Waits until none of Dana's devices lists the connections or a calendar link of them, each read as an app reads it:
// again where the network's state moved under it, as the disconnection itself moves it.
func (self *userScope1) awaitGone(ctx context.Context, labels ...string) {
	self.t.Helper()
	for name, core := range map[string]*sidecar.Sidecar{"desk": self.world.desk.core, "phone": self.phone.core, "tablet": self.tablet.core} {
		awaitPassiveVaultT3(self.t, ctx, "the "+name+" to let go of "+strings.Join(labels, " and "), func(step context.Context) (bool, error) {
			views, viewsErr := sidecar.SettledConnectionRead(step, core, core.ConnectionViews)
			links, linksErr := sidecar.SettledConnectionRead(step, core, core.CalendarLinks)
			if err := errors.Join(viewsErr, linksErr); err != nil {
				if churnLoadTransient(err) != "" {
					return false, nil
				}
				return false, err
			}
			return !slices.ContainsFunc(views, func(view *sidecar.ConnectionView) bool { return slices.Contains(labels, view.Label) }) &&
				!slices.ContainsFunc(links, func(link *sidecar.CalendarLinkView) bool { return slices.Contains(labels, link.Label) }), nil
		})
	}
}

// Waits until the tablet offers exactly labels to replace for the lost device.
func (self *userScope1) awaitOffers(ctx context.Context, lost sidecar.Id, labels ...string) {
	self.t.Helper()
	replace, err := self.tablet.core.ConnectionReplace()
	if err != nil {
		self.t.Fatal(err)
	}
	awaitPassiveVaultT3(self.t, ctx, "the tablet to offer "+strings.Join(labels, " and ")+" to replace", func(step context.Context) (bool, error) {
		offers, err := sidecar.SettledConnectionRead(step, self.tablet.core, replace.Offers)
		if err != nil {
			return false, err
		}
		offered := []string{}
		for _, offer := range offers {
			if offer.SidecarId != lost {
				return false, errors.New("a connection is offered to replace for a device Dana kept")
			}
			offered = append(offered, offer.Label)
		}
		slices.Sort(offered)
		return slices.Equal(offered, slices.Sorted(slices.Values(labels))), nil
	})
}

// The grants of user's that stand at issuer.
func (self *userScope1) standing(issuer *computetest.FakeOauthIssuer, user string) []*computetest.FakeOauthGrant {
	return slices.DeleteFunc(issuer.Grants(), func(grant *computetest.FakeOauthGrant) bool { return grant.User != user || grant.Ended })
}

// A grant as issuer holds it now.
func (self *userScope1) grant(issuer *computetest.FakeOauthIssuer, id string) *computetest.FakeOauthGrant {
	self.t.Helper()
	grants := issuer.Grants()
	index := slices.IndexFunc(grants, func(grant *computetest.FakeOauthGrant) bool { return grant.Id == id })
	if index < 0 {
		self.t.Fatalf("%s holds no grant %s", issuer.Mode(), id)
	}
	return grants[index]
}

// Fails where one of grants still stands at issuer, or ended another way.
func (self *userScope1) requireEnded(issuer *computetest.FakeOauthIssuer, grants []*computetest.FakeOauthGrant, reason string) {
	self.t.Helper()
	if len(grants) == 0 {
		self.t.Fatalf("%s held no grant to end", issuer.Mode())
	}
	for _, held := range grants {
		if grant := self.grant(issuer, held.Id); !grant.Ended || grant.EndReason != reason {
			self.t.Errorf("%s holds the %s grant as ended %t by %q, want %q", issuer.Mode(), grant.Platform, grant.Ended, grant.EndReason, reason)
		}
	}
}

// Presents grant's refresh token as whoever copied it would. It answers the issuer's error, empty where it was taken.
func presentUserScope1(ctx context.Context, t testing.TB, issuer *computetest.FakeOauthIssuer, grant *computetest.FakeOauthGrant) string {
	t.Helper()
	form := url.Values{"grant_type": {computetest.FakeOauthGrantRefreshToken}, "refresh_token": {grant.RefreshToken}, "client_id": {grant.ClientId}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer.TokenEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := issuer.HttpClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var answer struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	return answer.Error
}
