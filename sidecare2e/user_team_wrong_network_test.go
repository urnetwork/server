//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-1 for a person of two Teams. Ben is an Admin of the harbor's Team and of the lighthouse's, and his laptop, a stock
// `ur`, is in the harbor's alone. The issuer takes no network from `ur`: its token is for the Team his browser is signed
// in to. Whenever that is the lighthouse's, a command with a half in the daemon does nothing in either Team, and says
// which one he signed in to and which one the laptop acts on (DESIGN.md 7.8).
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam1CrossedLaptop = "Ben's laptop"
	// whom Ben invites to the harbor's Team
	userTeam1CrossedEmail = "gus@harbor.example"
	userTeam1StartOver    = "start over as a new device? [y/N] "
	// the exit code of a command that did not do what it was asked
	userTeam1CrossedExit = 1
)

var userTeam1RevokeLanded = regexp.MustCompile(`the MemberRevoke landed at (\d+)`)

// One of Ben's two Teams.
type userTeam1Side struct {
	name string
	team *WorldTeam
	// its Owner's device, which reads the Team's log
	owner *sidecart3.T3Device
	// Ben's own membership in it
	ben *WorldTeamMember
}

// Ben at his laptop, and his two Teams.
type userTeam1Crossed struct {
	closing            *caseClose
	base               *userVariantWorld
	harbor, lighthouse *userTeam1Side
	laptop             *userVariantNative
}

// Ben removes Cleo and invites Gus with his browser signed in to the lighthouse's Team, and nothing comes of it in either
// Team; signed in to the harbor's, both land once. Then the laptop loses its keys, and both ways to sign in again refuse
// the lighthouse's sign-in before they start anything over, so that the right one still finds the device it replaces.
func TestE2eUserTeam1SignsInToTheOtherTeam(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-1", 2, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.leaveOut("the case enrolls devices and moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each Team's people and devices in its own log", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		base := newUserVariantBase(t, variant)
		defer installSite1DeviceGrant(t)()
		world := base.World
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		crossed := &userTeam1Crossed{closing: closing, base: base}
		cleo := crossed.open(ctx, t)
		harbor, lighthouse, laptop := crossed.harbor, crossed.lighthouse, crossed.laptop
		harborId := harbor.team.NetworkId
		untouched := lighthouse.standing(ctx, t)
		crossed.expectEffects(ctx, cleo)

		// 1. Signed in to the lighthouse's Team, he removes Cleo in his browser and invites Gus by a code.
		before := harbor.standing(ctx, t)
		removing := crossed.remove(ctx, t, cleo)
		crossed.approve(ctx, t, removing, lighthouse, "/network/member-remove")
		crossed.requireRefused(t, removing, "ur admin members remove in the other Team")
		crossed.requireStanding(ctx, t, "the refused removal", before, untouched)
		inviting := laptop.Terminal(ctx, t, "admin", "members", "invite", userTeam1CrossedEmail, "--device")
		crossed.approveInvite(ctx, t, inviting, lighthouse)
		crossed.requireRefused(t, inviting, "ur admin members invite in the other Team")
		crossed.requireStanding(ctx, t, "the refused invitation", before, untouched)

		// 2. Signed in to the harbor's, both land. A chaos run loses api's answer to one of them, and ur asks again with the
		// same token: the invitation is made once, its bearer gone with the answer, and the removal runs once.
		lost, over := qualification.falls(), func() {}
		if lost {
			over = qualification.put(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/member-invite", Count: 1})
		}
		inviting = laptop.Terminal(ctx, t, "admin", "members", "invite", userTeam1CrossedEmail, "--device")
		crossed.approveInvite(ctx, t, inviting, harbor)
		crossed.requireInvited(ctx, t, inviting.Finish(), lost)
		over()
		over = qualification.disturb(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/member-remove", Count: 1})
		removing = crossed.remove(ctx, t, cleo)
		crossed.approve(ctx, t, removing, harbor, "/network/member-remove")
		crossed.requireRemoved(ctx, t, removing.Finish(), cleo)
		over()

		// 3. The laptop loses the network's keys. Neither sign-in to the lighthouse's Team starts it over or makes a key.
		device := laptop.Binding.SidecarId
		crossed.loseKeys(ctx, t)
		status, files := crossed.kept(ctx, t)
		before = harbor.standing(ctx, t)
		requireKept := func(after string) {
			t.Helper()
			statusNow, filesNow := crossed.kept(ctx, t)
			if statusNow != status {
				t.Errorf("after %s the daemon holds %+v, and held %+v", after, statusNow, status)
			}
			if !userDecSameFiles(files, filesNow) {
				t.Errorf("%s changed what the laptop keeps of the network", after)
			}
			crossed.requireStanding(ctx, t, after, before, untouched)
		}
		recovering := crossed.signIn(ctx, t, "--recover")
		crossed.approve(ctx, t, recovering, lighthouse, "/network/auth-keys")
		crossed.requireRefused(t, recovering, "ur login --recover in the other Team")
		if words := recovering.screen(); strings.Contains(words, "recovery code (12 words)") {
			t.Errorf("ur login --recover asks for the code after the wrong sign-in: %q", words)
		}
		requireKept("the refused ur login --recover")
		naming := crossed.signIn(ctx, t, "--network="+harborId.String(), "--device")
		browser, userCode, shown := crossed.typeCode(t, naming, lighthouse)
		browser.ConsentLogin(ctx, t, userTeam1CrossedLaptop, userCode, shown)
		crossed.requireRefused(t, naming, "ur login --network in the other Team")
		requireKept("the refused ur login --network")

		// 4. Signed in to the harbor's he starts over: ur names the device that he had, and Ana lets the new one in.
		again := crossed.signIn(ctx, t)
		crossed.approve(ctx, t, again, harbor, "/network/auth-keys")
		words := again.FinishDeclining(userOffLoginOffers...)
		closing.Screens().Showed(userTeam1CrossedLaptop, "ur login in its own Team", words)
		closing.Screens().Says(userTeam1CrossedLaptop, "ur login in its own Team", "ur devices revoke "+device.String())
		laptop.Binding = readUserStartSelectionBinding(ctx, t, laptop.s5NativeUr, harborId, laptop.Name)
		if laptop.Binding.SidecarId == device {
			t.Fatal("the laptop signed in again as the device whose keys it lost")
		}
		approveUserStartSelectionDevice(ctx, t, harbor.owner, laptop.Binding, harbor.ben.MemberId)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if now := lighthouse.standing(ctx, t); !maps.EqualFunc(untouched, now, slices.Equal) {
			t.Errorf("the lighthouse's Team stands at %v at the end, and stood at %v", now, untouched)
		}

		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Makes both Teams with Ben an Admin of each, Cleo a member of the harbor's, and Ben's laptop in the harbor's. Ana's
// device there lets the laptop in. Answers Cleo, who has no device.
func (self *userTeam1Crossed) open(ctx context.Context, t testing.TB) *WorldTeamMember {
	t.Helper()
	world := self.base.World
	person, err := world.NewPerson(ctx, "ben")
	if err != nil {
		t.Fatal(err)
	}
	self.harbor = self.join(ctx, t, "harbor", person, func(side *userTeam1Side, invite *WorldTeamInvite) {
		bearer, secret, _ := strings.Cut(invite.Link, "#")
		self.closing.Plant(self.closing.currentCapture(), "the invitation's half after the #", secret)
		self.closing.Screens().Showed(userTeam1CrossedLaptop, "the invitation", invite.Link)
		self.closing.Screens().Says(userTeam1CrossedLaptop, "the invitation", bearer)
		handles := *self.base
		handles.Network, handles.Credential = side.team.T3Network, strings.TrimPrefix(side.ben.Root, "Bearer ")
		self.laptop = handles.openNative(ctx, t, "ben-laptop")
		// ur's own sign-in is an OAuth client, which trusts Go's system roots alone
		self.laptop.trustIngress()
		// the laptop is his first device there: it asks by the invitation, and Ana's device that made it lets it in
		if _, err := side.team.LetInAsked(ctx, side.ben, invite, self.laptop.Name, self.laptop.Binding.SidecarId, func() error {
			return self.laptop.callConfirmed(ctx, sidecar.DaemonMethodMembersJoinAsk,
				&sidecar.DaemonMembersJoinAskParams{Link: invite.Link, MemberId: side.ben.MemberId}, nil)
		}); err != nil {
			t.Fatal(err)
		}
		self.laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	})
	self.lighthouse = self.join(ctx, t, "lighthouse", person, func(side *userTeam1Side, invite *WorldTeamInvite) {
		if _, err := side.team.AddMemberDevices(ctx, side.ben, invite, 1); err != nil {
			t.Fatal(err)
		}
	})
	cleo := joinTeamAuditMember(ctx, t, world, self.harbor.team, self.harbor.owner, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 0)
	self.laptop.AwaitConfig(ctx, t, userTeamTip(ctx, t, self.harbor.owner))
	return cleo
}

// A new Team called name that Ben joins by invitation, enrolls his device in, and is made an Admin of.
func (self *userTeam1Crossed) join(ctx context.Context, t testing.TB, name string, ben *WorldPerson, enroll func(side *userTeam1Side, invite *WorldTeamInvite)) *userTeam1Side {
	t.Helper()
	world := self.base.World
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = name, 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create the "+name+"'s Team", err, nil)
	}
	side := &userTeam1Side{name: name, team: team, owner: team.Owner.Devices()[0]}
	invite, err := team.Invite(ctx, team.Owner, side.owner, ben.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	if side.ben, err = team.Accept(ctx, ben, invite); err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, side.owner, side.ben); err != nil {
		t.Fatal(err)
	}
	enroll(side, invite)
	if _, err := team.SetAdmins(ctx, side.owner, []*WorldTeamMember{side.ben}); err != nil {
		t.Fatal(err)
	}
	// api goes by its own row of a role, which a task writes from the log
	if err := team.AwaitServerRole(ctx, side.ben, model.NetworkMemberRoleAdmin); err != nil {
		world.FailProgress(t, "Ben's role in the "+name+"'s Team at api", err, nil)
	}
	return side
}

// Ben's sign-in to the Team in a browser, just now.
func (self *userTeam1Side) signIn() string {
	return strings.TrimPrefix(worldTeamCredential(self.team.NetworkId, self.team.networkName, self.ben.UserId, server.Id(self.ben.MemberId)), "Bearer ")
}

// What a command that did nothing leaves alone in the Team: its members, invitations, keys and admins' acts at api, and
// the people and devices of its log as the Owner's device verifies it.
func (self *userTeam1Side) standing(ctx context.Context, t testing.TB) map[string][]string {
	t.Helper()
	networkId := self.team.NetworkId
	roles, err := worldNetworkMemberRoles(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	standing := map[string][]string{
		"invitations at api": {strconv.Itoa(userDecInviteCount(ctx, networkId))},
		"keys at api":        slices.Sorted(slices.Values(userDecAuthKeyRows(ctx, networkId))),
	}
	add := func(what string, format string, arguments ...any) {
		standing[what] = append(standing[what], fmt.Sprintf(format, arguments...))
	}
	for _, memberId := range slices.SortedFunc(maps.Keys(roles), server.Id.Cmp) {
		add("members at api", "%s %s", memberId, roles[memberId])
	}
	for _, event := range model.GetNetworkAdminEvents(ctx, networkId, 0, 0) {
		// an entry of the log has its own event once a task ran it: the log is read below
		if !strings.HasPrefix(event.Action, model.AdminEventActionConfigPrefix) {
			add("acts at api", "%s %v", event.Action, event.TargetId)
		}
	}
	userTeamTip(ctx, t, self.owner)
	state := self.owner.Follower().Client().State()
	for _, memberId := range state.MemberIds() {
		add("members in the log", "%s %s", memberId, state.Member(memberId).GetRole())
	}
	for _, sidecarId := range state.SidecarIds() {
		add("devices in the log", "%s revoked at %d", sidecarId, state.SidecarRow(sidecarId).GetRevokedAt())
	}
	return standing
}

// Both Teams stand as they did before what.
func (self *userTeam1Crossed) requireStanding(ctx context.Context, t testing.TB, what string, harbor map[string][]string, lighthouse map[string][]string) {
	t.Helper()
	for _, each := range []struct {
		side   *userTeam1Side
		before map[string][]string
	}{{self.harbor, harbor}, {self.lighthouse, lighthouse}} {
		if now := each.side.standing(ctx, t); !maps.EqualFunc(each.before, now, slices.Equal) {
			t.Fatalf("after %s the %s's Team stands at %v, and stood at %v", what, each.side.name, now, each.before)
		}
	}
}

// `ur admin members remove` of member on the laptop, which Ben says yes to.
func (self *userTeam1Crossed) remove(ctx context.Context, t testing.TB, member *WorldTeamMember) *userVariantTerminal {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, "admin", "members", "remove", member.MemberId.String())
	terminal.Await("remove the member? [y/N] ")
	terminal.Answer("yes")
	return terminal
}

// `ur login` on the laptop that lost its keys, where Ben agrees to start over.
func (self *userTeam1Crossed) signIn(ctx context.Context, t testing.TB, arguments ...string) *userVariantTerminal {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, append([]string{"login"}, arguments...)...)
	terminal.Await(userTeam1StartOver)
	terminal.Answer("yes")
	return terminal
}

// The terminal names the harbor's network before it sends Ben to sign in.
func (self *userTeam1Crossed) requireNamed(t testing.TB, terminal *userVariantTerminal) {
	t.Helper()
	_, after, _ := strings.Cut(terminal.screen(), "Sign in to the network this computer acts on:\r\n\r\n")
	if named, _, _ := strings.Cut(after, "\r\n"); !strings.Contains(named, self.harbor.team.NetworkId.String()) {
		t.Fatalf("%s does not say which network to sign in to: %q", terminal.name, terminal.screen())
	}
}

// Ben allows the terminal's one command, at path, by its code, with his browser signed in to side's Team.
func (self *userTeam1Crossed) approve(ctx context.Context, t testing.TB, terminal *userVariantTerminal, side *userTeam1Side, path string) {
	t.Helper()
	browser, userCode, shown := self.typeCode(t, terminal, side)
	browser.consentDevice(ctx, t, userTeam1CrossedLaptop, userCode, shown, func(command *oauth.UrcliConsent) bool { return command.Path == path })
}

// Ben's browser, signed in to side's Team, at the page where he types the terminal's code, with the code and the one that
// the page must show.
func (self *userTeam1Crossed) typeCode(t testing.TB, terminal *userVariantTerminal, side *userTeam1Side) (browser *userVariantWorld, userCode string, shown string) {
	t.Helper()
	userCode, shown = terminal.awaitDeviceCodes()
	self.requireNamed(t, terminal)
	signedIn := *self.base
	signedIn.Network, signedIn.Credential = side.team.T3Network, side.signIn()
	return &signedIn, userCode, shown
}

// Ben allows the terminal's invitation of Gus by its code, with his browser signed in to side's Team.
func (self *userTeam1Crossed) approveInvite(ctx context.Context, t testing.TB, terminal *userVariantTerminal, side *userTeam1Side) {
	t.Helper()
	browser, userCode, shown := self.typeCode(t, terminal, side)
	browser.consentDevice(ctx, t, userTeam1CrossedLaptop, userCode, shown, func(command *oauth.UrcliConsent) bool {
		var invite model.CreateNetworkMemberInviteArgs
		return command.Method == http.MethodPost && command.Path == "/network/member-invite" && json.Unmarshal(command.Body, &invite) == nil &&
			invite.Email == userTeam1CrossedEmail
	})
}

// The command ended with its exit code, and says that nothing was done, where Ben signed in, where the laptop acts and
// what to do.
func (self *userTeam1Crossed) requireRefused(t testing.TB, terminal *userVariantTerminal, what string) {
	t.Helper()
	_, err := terminal.End()
	words := terminal.screen()
	if err == nil {
		t.Fatalf("%s went on after a sign-in to the other Team:\n%s", terminal.name, words)
	}
	if code := terminal.command.ProcessState.ExitCode(); code != userTeam1CrossedExit {
		t.Errorf("%s ended with %d, not %d: %v", terminal.name, code, userTeam1CrossedExit, err)
	}
	signedIn := "nothing was done: you signed in to the network " + self.lighthouse.team.NetworkId.String() + ", and this computer would act on "
	_, after, said := strings.Cut(words, signedIn)
	acts, next, _ := strings.Cut(after, "; ")
	if !said || !strings.Contains(acts, self.harbor.team.NetworkId.String()) || !strings.HasPrefix(next, "run this again and sign in to that one") {
		t.Fatalf("%s does not name both networks:\n%s", terminal.name, words)
	}
	self.closing.Screens().Showed(userTeam1CrossedLaptop, what, words)
	self.closing.Screens().Says(userTeam1CrossedLaptop, what, signedIn, self.harbor.team.NetworkId.String(), "run this again and sign in to that one")
}

// Gus is invited to the harbor's Team once. words, the terminal's, give his link, which this laptop admits by; where the
// answer with the bearer was lost they say that he has to be invited again.
func (self *userTeam1Crossed) requireInvited(ctx context.Context, t testing.TB, words string, lost bool) {
	t.Helper()
	inviteIds, err := worldNetworkInviteIds(ctx, self.harbor.team.NetworkId, userTeam1CrossedEmail)
	if err != nil {
		t.Fatal(err)
	}
	if len(inviteIds) != 1 {
		t.Fatalf("the harbor's Team has the invitations %v of Gus, and Ben's terminal says:\n%s", inviteIds, words)
	}
	_, after, linked := strings.Cut(words, "Send this link to them and to nobody else. It isn't shown again:\r\n\r\n")
	if lost {
		if linked || !strings.Contains(words, "the invite was made, but the answer with its link was lost. Invite "+userTeam1CrossedEmail+" again. The lost one ends unused") {
			t.Fatalf("an invitation whose answer was lost:\n%s", words)
		}
		return
	}
	if !strings.Contains(words, userTeam1CrossedEmail+" is invited as member, until ") {
		t.Errorf("Ben's terminal does not say whom he invited, and as what:\n%s", words)
	}
	link, _, _ := strings.Cut(after, "\r\n")
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil {
		t.Fatalf("Gus's link does not read: %v", err)
	}
	defer invite.Erase()
	if invite.InviteId() != sidecar.Id(inviteIds[0]) || invite.Fragment().InviterSidecarId != self.laptop.Binding.SidecarId {
		t.Fatalf("Gus's link is of the invitation %s by %s", invite.InviteId(), invite.Fragment().InviterSidecarId)
	}
}

// Cleo is out of the harbor's Team, at api and in its log.
func (self *userTeam1Crossed) requireRemoved(ctx context.Context, t testing.TB, words string, cleo *WorldTeamMember) {
	t.Helper()
	landed := userTeam1RevokeLanded.FindStringSubmatch(words)
	if landed == nil || !strings.Contains(words, "the server denied member "+cleo.MemberId.String()) {
		t.Fatalf("Ben's removal of Cleo says:\n%s", words)
	}
	version, err := strconv.ParseUint(landed[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.harbor.team.Sync(ctx, version); err != nil {
		t.Fatal(err)
	}
	if model.GetNetworkMemberOfUser(ctx, self.harbor.team.NetworkId, cleo.UserId) != nil {
		t.Error("Cleo is still a member at api")
	}
	if self.harbor.owner.Follower().Client().State().Member(cleo.MemberId) != nil {
		t.Errorf("Cleo is still a member in the log at %d", version)
	}
}

// Where the laptop's `ur` keeps what it holds.
func (self *userTeam1Crossed) stateDirectory() string {
	return filepath.Join(self.laptop.dir, "ur", "s5")
}

// The file that opens the harbor's keys goes while the laptop is off, and its daemon says so once Ben unlocks it.
func (self *userTeam1Crossed) loseKeys(ctx context.Context, t testing.TB) {
	t.Helper()
	self.laptop.Stop()
	if err := os.Remove(filepath.Join(self.stateDirectory(), "net", self.harbor.team.NetworkId.String(), "keychain.wrap")); err != nil {
		t.Fatalf("lose the harbor's keys: %v", err)
	}
	self.laptop.Start(ctx, t)
	if err := s5Wait(ctx, func() error {
		status, err := self.networkStatus(ctx)
		if err != nil {
			return err
		}
		if status.State != string(sidecar.SidecarStateUnenrolled) || status.Reason != string(sidecar.SidecarReasonKeystoreLost) {
			return fmt.Errorf("the network is %s %s", status.State, status.Reason)
		}
		return nil
	}); err != nil {
		t.Fatalf("the laptop does not say that its keys are gone: %v\n%s", err, self.laptop.recentLog())
	}
}

// What the laptop's daemon says of its one network.
type userTeam1NetworkStatus struct {
	NetworkId  string `json:"network_id"`
	SidecarId  string `json:"sidecar_id"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	Generation int64  `json:"generation"`
}

func (self *userTeam1Crossed) networkStatus(ctx context.Context) (status userTeam1NetworkStatus, returnErr error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := self.laptop.dial(callCtx)
	if err != nil {
		return status, err
	}
	defer client.Close()
	reply := struct {
		Networks []userTeam1NetworkStatus `json:"networks"`
	}{}
	if err := client.Call(callCtx, "status", struct{}{}, false, &reply); err != nil {
		return status, err
	}
	if len(reply.Networks) != 1 {
		return status, errors.New("the laptop is in " + strconv.Itoa(len(reply.Networks)) + " networks")
	}
	return reply.Networks[0], nil
}

// What the laptop holds of the harbor's network without its keys: how it stands at the daemon, and its files, those that
// a start over would set aside among them.
func (self *userTeam1Crossed) kept(ctx context.Context, t testing.TB) (status userTeam1NetworkStatus, files map[string][]byte) {
	t.Helper()
	status, err := self.networkStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files = map[string][]byte{}
	for _, tree := range []string{filepath.Join("net", self.harbor.team.NetworkId.String()), "retained-net"} {
		for path, content := range userDecFiles(t, filepath.Join(self.stateDirectory(), tree)) {
			files[filepath.Join(tree, path)] = content
		}
	}
	return status, files
}

// Holds the close to what lands from here on, once and in the harbor's Team alone: the invitation, the removal and the
// key of the last sign-in.
func (self *userTeam1Crossed) expectEffects(ctx context.Context, cleo *WorldTeamMember) {
	const invitation, removal, key = "invitation of Gus", "removal of Cleo", "key made by a sign-in"
	effects := self.closing.Effects()
	for _, kind := range []string{invitation, removal, key} {
		effects.Did(kind, self.harbor.name)
		effects.Refused(kind, self.lighthouse.name)
	}
	sides := []*userTeam1Side{self.harbor, self.lighthouse}
	keysBefore := map[string]int{}
	for _, side := range sides {
		keysBefore[side.name] = len(userDecAuthKeyRows(ctx, side.team.NetworkId))
	}
	effects.Read(invitation, func(ctx context.Context) (landed []string, err error) {
		for _, side := range sides {
			inviteIds, err := worldNetworkInviteIds(ctx, side.team.NetworkId, userTeam1CrossedEmail)
			if err != nil {
				return nil, err
			}
			landed = append(landed, slices.Repeat([]string{side.name}, len(inviteIds))...)
		}
		return landed, nil
	})
	effects.Read(removal, func(ctx context.Context) (landed []string, err error) {
		for _, side := range sides {
			count, err := worldNetworkAdminEventCount(ctx, side.team.NetworkId, model.AdminEventActionMemberRemove, server.Id(cleo.MemberId))
			if err != nil {
				return nil, err
			}
			landed = append(landed, slices.Repeat([]string{side.name}, count)...)
		}
		return landed, nil
	})
	effects.Read(key, func(ctx context.Context) (landed []string, err error) {
		for _, side := range sides {
			made := len(userDecAuthKeyRows(ctx, side.team.NetworkId)) - keysBefore[side.name]
			landed = append(landed, slices.Repeat([]string{side.name}, max(made, 0))...)
		}
		return landed, nil
	})
}
