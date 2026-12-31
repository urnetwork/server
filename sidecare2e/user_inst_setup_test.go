//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-9 and INST-10: `ur setup` is `ur login`, then `ur install`, on a signed-in computer, one with no harness to set up,
// and one with no terminal. INST-8's fresh computer is in user_inst_8_test.go.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst8Intro    = "ur setup is ur login, then ur install.\r\n"
	inst8StepOne  = "Step 1 of 2: ur login\r\n"
	inst8StepTwo  = "Step 2 of 2: ur install\r\n"
	inst10NoNames = "No terminal for the checklist: name the harnesses, or use --all --yes."
	// what ur asks of an invitation before it uses a sign-in (DESIGN §7.5; cli/cmd_login_invite_review.go)
	userInviteQuestion = "Join this team with your URnetwork sign-in? [y/N] "
	// who lets an invited person's first computer in, which has no other device of theirs beside it (DESIGN §7.5)
	inst9InvitedWay = "The person who invited you lets this device in, once you've both compared its safety number.\n"
	// the same where the network's log names the person as a member already, so ur knows by it who can sign
	inst9WaitsWay = "An admin lets it in, if their device shows the same number\n" + inst9InvitedWay
	// step 2 on a computer with OpenCode alone
	inst9NoHarness = inst8StepTwo + "No harness this release sets up was found.\r\n" +
		"Also found: opencode. ur install doesn't set them up. To use ur's models in them:\r\nur gateway config opencode\r\n"
)

// Claude Code as its own installer leaves it, with Dana's settings.
func inst7Claude() *computetest.FakeHomeHarness {
	return &computetest.FakeHomeHarness{Name: userFlClaude, Form: computetest.FakeHomeNative,
		Version: userFlHarnessClients[userFlClaude].Version, Configured: true}
}

// Codex as npm leaves it, with Dana's settings.
func inst7Codex() *computetest.FakeHomeHarness {
	return &computetest.FakeHomeHarness{Name: userFlCodex, Form: computetest.FakeHomeNpm,
		Version: userFlHarnessClients[userFlCodex].Version, Configured: true}
}

// The line of a signed-in instance's step 1, and the step after it.
func inst9Skipped(ctx context.Context, t testing.TB, world *userVariantWorld) string {
	t.Helper()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("Step 1 of 2: ur login: already signed in to %s on %s; skipped\n", inst7Label(ctx, t, world), host)
}

// A new person called name, a member of team by an invitation of its Owner's first device, which admits them.
func inst9Invited(ctx context.Context, t testing.TB, world *inst7World, team *WorldTeam, name string, role bridge.MemberRole) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	person, err := world.World.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, role)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	t.Cleanup(invite.invite.Erase)
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	return member, invite
}

// Sam's Team, acme, whose Admin Ben has a phone, with the invitation Ben made there, which Sam has accepted: his first
// device joins by its link, and Ben's phone alone lets it in. Answers Sam's own side of the world too: his session in the
// Team's network.
func inst9Acme(ctx context.Context, t testing.TB, world *inst7World) (*WorldTeam, *WorldTeamMember, *WorldTeamInvite, *userSdkPhone, *userVariantWorld) {
	t.Helper()
	team, phone := inst9Team(ctx, t, world)
	for _, member := range team.Members() {
		if member != team.Owner {
			// Ben's phone made it before anybody else joins
			awaitWorldMemberVault(ctx, t, team.Owner.Devices()[0].Follower(), member.MemberId)
		}
	}
	person, err := world.World.NewPerson(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	invite := askUserTeam1Invite(t, phone.app, person, "member", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	sam, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("sam accepts: %v", err)
	}
	if _, err := team.AdmitMember(ctx, team.Owner.Devices()[0], sam); err != nil {
		t.Fatalf("admit sam: %v", err)
	}
	return team, sam, invite, phone, inst9Side(world, team, sam.Root)
}

// The Team acme and its Admin Ben, with a computer and a phone, whose app his sign-in lets invite people.
func inst9Team(ctx context.Context, t testing.TB, world *inst7World) (*WorldTeam, *userSdkPhone) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	ben, benInvite := inst9Invited(ctx, t, world, team, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	benDevices, err := team.AddMemberDevices(ctx, ben, benInvite, 1)
	if err != nil {
		t.Fatalf("admit Ben's computer: %v", err)
	}
	if _, err := team.SetAdmins(ctx, team.Owner.Devices()[0], []*WorldTeamMember{ben}); err != nil {
		t.Fatalf("make Ben an Admin: %v", err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	phone, closePhone := openUserDecTeamPhone(ctx, t, world.World, strings.TrimPrefix(ben.Root, "Bearer "))
	t.Cleanup(closePhone)
	userFindAdmitPhone(ctx, t, benDevices[0], phone.app)
	return team, phone
}

// The team's Admin, Ben, whose phone writes the invitations.
func inst9Admin(t testing.TB, team *WorldTeam) *WorldTeamMember {
	t.Helper()
	for _, member := range team.Members() {
		if member.Role == bridge.MemberRole_MEMBER_ROLE_ADMIN {
			return member
		}
	}
	t.Fatal("the team has no Admin")
	return nil
}

// The names of the Team's devices in its record, less those of the person who joins in the case.
func inst9DeviceNames(team *WorldTeam, ben *userSdkPhone) map[sidecar.Id]string {
	names := map[sidecar.Id]string{ben.app.Core().Identity().SidecarId: "Ben's phone"}
	for _, member := range team.Members() {
		for _, device := range member.Devices() {
			names[device.Sidecar().Identity().SidecarId] = map[bool]string{true: "acme's first device", false: "Ben's computer"}[member == team.Owner]
		}
	}
	return names
}

// What the Team's devices signed where Sam accepted the invitation that Ben's phone made, and Ben's phone then let his
// first device in (inst9Acme).
func inst9Statements() []string {
	return []string{
		"repo_create(directory) by acme's first device", "member_admit by acme's first device", "sidecar_admit by acme's first device",
		"admin_set by acme's first device", "sidecar_admit by Ben's computer", "repo_create(vault) by Ben's phone",
		"member_admit by acme's first device", "sidecar_admit by Ben's phone",
	}
}

// A person's own side of the world: their session, which root signs in, in the Team's network.
func inst9Side(world *inst7World, team *WorldTeam, root string) *userVariantWorld {
	side := *world.userVariantWorld
	side.Network, side.Credential, side.Phone = team.WorldNetwork.T3Network, strings.TrimPrefix(root, "Bearer "), nil
	return &side
}

// What is done already is skipped and said, and what isn't there to set up is named: neither stops ur setup.
func TestE2eUserInst9(t *testing.T) {
	runInst7World(t, "INST-9", func(ctx context.Context, t testing.TB, world *inst7World) {
		// 1. Dana's laptop, signed in before.
		laptop := world.newLaptop(t, inst7Claude())
		disturbed := world.disturb(t)
		laptop.login(ctx, t)
		disturbed()
		terminal := laptop.Terminal(ctx, t, "setup")
		terminal.Await(inst8Intro + strings.ReplaceAll(inst9Skipped(ctx, t, world.userVariantWorld), "\n", "\r\n") + inst8StepTwo)
		laptop.approveChecklist(t, terminal)
		words := terminal.Finish()
		if !strings.Contains(words, "claude set up, sealed ") {
			t.Fatalf("a signed-in laptop's setup does not end with Claude Code set up: %q", words)
		}
		laptop.showed("ur setup", words, "claude set up, sealed ")
		if _, err := os.Stat(laptop.address); !os.IsNotExist(err) {
			t.Fatalf("a signed-in laptop's setup opened a browser: %v", err)
		}
		if again := readUserStartSelectionBinding(ctx, t, laptop.s5NativeUr, world.Network.NetworkId, laptop.Name); again.SidecarId != laptop.Binding.SidecarId {
			t.Fatal("a signed-in laptop's setup enrolled it again")
		}

		// 2 and 3. Sam's new desktop, which has OpenCode alone. He accepted Ben's invitation before; a case of its own below
		// has him accept it in the sign-in that ur setup --invite opens.
		team, _, invite, ben, side := inst9Acme(ctx, t, world)
		desktop := newInst7Laptop(t, side, "desktop", &computetest.FakeHomeHarness{Name: "opencode", Form: computetest.FakeHomeOnPath, Version: "1.9.0", Configured: true})
		files := desktop.harnessFiles(t)
		terminal = desktop.Terminal(ctx, t, "setup", "--invite", invite.Link)
		terminal.Await(inst8Intro + inst8StepOne)
		desktop.acceptInvite(t, terminal, team, inst9Admin(t, team).WorldPerson, invite.Link, true)
		// his browser is signed in to the Team, as the member that the invitation has made him
		_, number := desktop.signInWaitingWith(ctx, t, terminal, inst9WaitsWay, func() string { return acceptInst9Invitation(ctx, t, desktop, side.Credential, invite.Link) })
		if words := terminal.Finish(); words != inst9NoHarness {
			t.Fatalf("with no harness to set up, step 2 says %q, not %q", words, inst9NoHarness)
		}
		if changed := inst7Changed(files, desktop.harnessFiles(t)); len(changed) != 0 {
			t.Fatalf("a setup that found nothing wrote %v", changed)
		}
		admitted := func() bool {
			client := ben.app.Core().ConfigFollower().Client()
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			return client.State().SidecarRow(desktop.Binding.SidecarId) != nil
		}
		if admitted() {
			t.Fatal("acme admitted Sam's desktop with nobody's yes")
		}

		// The desktop still waits when Sam gets Codex. Step 2 sets it up, and names the Team's rule it can't read yet.
		if err := desktop.home.Install(inst7Codex()); err != nil {
			t.Fatal(err)
		}
		unread := "network " + sidecar.Id(team.NetworkId).String() + ": this device can't read yet whether it requires recording. Run ur install again once the device is approved there."
		terminal = desktop.Terminal(ctx, t, "setup")
		terminal.Await(strings.ReplaceAll(inst9Skipped(ctx, t, side), "\n", "\r\n") + inst8StepTwo)
		if _, preview := desktop.approveChecklist(t, terminal); !strings.Contains(preview, unread) {
			t.Fatalf("a waiting desktop's install does not name the rule it can't read: %q", preview)
		}
		words = terminal.Finish()
		if !strings.Contains(words, "codex set up, sealed ") {
			t.Fatalf("a waiting desktop's setup does not end with Codex set up: %q", words)
		}
		desktop.showed("ur setup", words, "codex set up, sealed ")
		if admitted() {
			t.Fatal("setting Codex up admitted Sam's desktop")
		}

		// 4. Ben compares the numbers and approves on his phone.
		request := awaitInst9Request(ctx, t, ben.app, desktop.Binding.SidecarId)
		if request.SafetyNumber != number {
			t.Fatalf("Ben's phone shows the number %s and Sam's desktop %s", request.SafetyNumber, number)
		}
		world.closing.Screens().Showed("Ben's phone", "the request of Sam's desktop", request.SafetyNumber)
		world.closing.Screens().Says("Ben's phone", "the request of Sam's desktop", number)
		bens := *side
		bens.Phone = ben
		decideUserStart2(ctx, t, &bens, request, sdk.SidecarDecisionApprove)
		desktop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if !admitted() {
			t.Fatal("Ben's yes did not admit Sam's desktop")
		}
		if after := desktop.script(ctx, t, "install", userFlCodex, "--dry-run"); after.code != 0 || strings.Contains(after.stdout+after.stderr, "is not known here") {
			t.Fatalf("an admitted desktop still can't read acme's rule: %+v", after)
		}
		names := inst9DeviceNames(team, ben)
		names[desktop.Binding.SidecarId] = "Sam's desktop"
		world.others = append(world.others, &caseNetwork{
			network: side.Network, client: ben.app.Core().ConfigFollower().Client(), deviceNames: names,
			draws:      map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: inst9Statements(),
		})

		// Also: ur install's options are ur install's.
		files = laptop.harnessFiles(t)
		refused := laptop.script(ctx, t, "setup", "--gateway")
		if refused.code == 0 || refused.stdout != "" || !strings.Contains(refused.stderr, "ur setup takes no install options; run ur install with them afterward.") {
			t.Fatalf("ur setup --gateway: %+v", refused)
		}
		world.closing.Screens().Showed("laptop", "ur setup --gateway", refused.stderr)
		world.closing.Screens().SaysError("laptop", "ur setup --gateway", "ur setup takes no install options", "run ur install with them afterward")
		if changed := inst7Changed(files, laptop.harnessFiles(t)); len(changed) != 0 {
			t.Fatalf("ur setup --gateway wrote %v", changed)
		}
	})
}

// The person's half of the browser sign-in that `ur setup --invite` opens, signed in there with credential, in a network of
// their own or in the Team already: the one command it asks for accepts the invitation of link, which the address and the
// page name by its id and its bearer's hash alone (DESIGN 7.5). Answers the code the page shows.
func acceptInst9Invitation(ctx context.Context, t testing.TB, desktop *inst7Laptop, credential string, link string) string {
	t.Helper()
	address := desktop.openedAddress(ctx, t)
	bearer, secret, found := strings.Cut(link, "#")
	if !found {
		t.Fatal("the invitation's link has no half after the #")
	}
	for _, half := range []string{bearer, secret} {
		if half == "" || strings.Contains(address, half) || strings.Contains(address, url.QueryEscape(half)) {
			t.Fatal("the address that ur opens the browser on holds a part of the invitation's link")
		}
	}
	var asked oauth.ConsentResult
	site1LoginCall(t, ctx, desktop.world.World.T3().Api(), http.MethodPost, "/oauth/consent", "Bearer "+credential, userCommandConsentRequest(t, address), &asked)
	if !acceptsUserInvitation(asked.AdminCommand, link) {
		t.Fatalf("the page is asked for another command than the acceptance of the invitation: %+v", asked.AdminCommand)
	}
	return answerUserCommandConsent(ctx, t, desktop.world, desktop.Name, address, credential, userTerminalAcceptPath, true)
}

// Whether command is the one that accepts the invitation of link: its body is the invitation's id and its bearer's hash.
func acceptsUserInvitation(command *oauth.UrcliConsent, link string) bool {
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil || command == nil {
		return false
	}
	hash := sha256.Sum256([]byte(invite.Bearer()))
	body := map[string]string{}
	return command.Method == http.MethodPost && command.Path == userTerminalAcceptPath && json.Unmarshal(command.Body, &body) == nil &&
		maps.Equal(body, map[string]string{"invite_id": invite.InviteId().String(), "bearer_sha256": hex.EncodeToString(hash[:])})
}

// The person's membership of the Team, as their browser reads it once they open the Team there.
func inst9Membership(ctx context.Context, t testing.TB, world *inst7World, team *WorldTeam, person *WorldPerson) sidecar.Id {
	t.Helper()
	switched := &controller.NetworkSwitchResult{}
	site1LoginCall(t, ctx, world.World.T3().Api(), http.MethodPost, "/auth/network-switch", person.PersonalRoot, &controller.NetworkSwitchArgs{NetworkId: team.NetworkId}, switched)
	if switched.Error != nil || switched.ByJwt == "" || switched.MemberId == nil {
		t.Fatalf("%s's sign-in to the Team they joined: %+v", person.Name, switched.Error)
	}
	return sidecar.Id(*switched.MemberId)
}

// Sam reads what the invitation of link is for, and says yes. ur names the team, the role, who invites him, and until
// when he can accept it or that he has, shows no part of the link, and opens no browser before his answer.
func (self *inst7Laptop) acceptInvite(t testing.TB, terminal *userVariantTerminal, team *WorldTeam, inviter *WorldPerson, link string, accepted bool) {
	t.Helper()
	words := terminal.Await(userInviteQuestion)
	says := []string{"an invitation to the team " + team.networkName + ", as member\r\n", "  from " + inviter.Email + "\r\n"}
	if accepted {
		says = append(says, "  you've accepted it: this signs in one more device\r\n")
	} else {
		says = append(says, "  until ")
	}
	for _, says := range says {
		if !strings.Contains(words, says) {
			t.Fatalf("ur does not say %q of the invitation before it asks: %q", says, words)
		}
	}
	bearer, secret, _ := strings.Cut(link, "#")
	if strings.Contains(words, bearer) || strings.Contains(words, secret) {
		t.Fatal("ur shows a part of the invitation's link")
	}
	if _, err := os.Stat(self.address); !os.IsNotExist(err) {
		t.Fatalf("ur opened a browser before Sam's yes to the invitation: %v", err)
	}
	self.showed("ur setup --invite", words, "an invitation to the team "+team.networkName+", as member", "from "+inviter.Email)
	terminal.Answer("y")
}

// The request of a device that waits, once the phone's approvals list shows it by itself.
func awaitInst9Request(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) *sdk.SidecarApprovalItem {
	t.Helper()
	var request *sdk.SidecarApprovalItem
	userRecoveryWait(ctx, t, "the waiting desktop on the phone", func() (bool, error) {
		pending := app.GetApprovals().GetPending()
		for i := range pending.Len() {
			if item := pending.Get(i); item.Kind == sdk.SidecarApprovalKindAdmission && item.SidecarId != nil && item.SidecarId.String() == sidecarId.String() {
				request = item
			}
		}
		return request != nil, fmt.Errorf("it shows %d requests, none of them the desktop's", pending.Len())
	})
	return request
}

// INST-9's step 2 as written: the invitation's own link in the command. Sam accepts it in the browser sign-in that
// `ur setup --invite` opens, and his desktop signs in to the Team and proves the invitation to Ben's phone, which made
// it, so the phone alone asks about the desktop, though nobody in the Team has heard of Sam and the Team lets each
// member admit their own.
func TestE2eUserInst9Invite(t *testing.T) {
	runInst7World(t, "INST-9", func(ctx context.Context, t testing.TB, world *inst7World) {
		team, ben := inst9Team(ctx, t, world)
		owner := team.Owner.Devices()[0]
		sam, err := world.World.NewPerson(ctx, "sam")
		if err != nil {
			t.Fatal(err)
		}

		// Ben invites Sam in the app, whose answer is the link he sends.
		answer, err := ben.app.Team().Invite(`{"email":"` + sam.Email + `","role":"member"}`)
		invited := &struct {
			userDecTeamAnswer
			InviteId sidecar.Id `json:"invite_id"`
			Fragment bool       `json:"fragment"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), invited) != nil || !invited.Ok || !invited.Fragment {
			t.Fatalf("Ben's phone makes no invitation link: code %q, %s, %v", invited.Code, invited.Message, err)
		}
		// the half after the # is Ben's phone's and Sam's desktop's: it reaches no server, in a request or in what one keeps
		bearer, secret, found := strings.Cut(invited.Invite, "#")
		link, err := sidecar.ParseMemberInvite(invited.Invite, nil)
		if err != nil || !found || secret == "" || link.Bearer() != bearer || link.InviteId() != invited.InviteId {
			t.Fatalf("the link is not the invitation's bearer with a half of its own after the #: %v", err)
		}
		world.closing.Plant(world.closing.currentCapture(), "the invitation's half after the #", secret)
		world.closing.Screens().Showed("Ben's phone", "the invitation", invited.Invite)
		world.closing.Screens().Says("Ben's phone", "the invitation", bearer)

		// 2 and 3. Sam's new desktop, which has OpenCode alone, and his browser, signed in to his own network.
		side := inst9Side(world, team, sam.PersonalRoot)
		desktop := newInst7Laptop(t, side, "desktop", &computetest.FakeHomeHarness{Name: "opencode", Form: computetest.FakeHomeOnPath, Version: "1.9.0", Configured: true})
		files := desktop.harnessFiles(t)
		disturbed := world.run.DisturbDevice(t, side, 0, 1, userVariantFault{Device: desktop.Name, Service: "evs"})
		terminal := desktop.Terminal(ctx, t, "setup", "--invite", invited.Invite)
		terminal.Await(inst8Intro + inst8StepOne)
		desktop.acceptInvite(t, terminal, team, inst9Admin(t, team).WorldPerson, invited.Invite, false)
		// a device of acme's signs his membership into the log only after he accepted, so whether ur knows of an admin who can
		// let him in too depends on which comes first
		_, number := desktop.signInWaitingWith(ctx, t, terminal, inst9InvitedWay, func() string { return acceptInst9Invitation(ctx, t, desktop, side.Credential, invited.Invite) })
		memberId := inst9Membership(ctx, t, world, team, sam)
		if words := terminal.Finish(); words != inst9NoHarness {
			t.Fatalf("after an invited sign-in, step 2 says %q, not %q", words, inst9NoHarness)
		}
		if changed := inst7Changed(files, desktop.harnessFiles(t)); len(changed) != 0 {
			t.Fatalf("a setup that found nothing wrote %v", changed)
		}

		// 4. The desktop's request reaches Ben's phone by itself. He compares the numbers and approves.
		request := awaitInst9Request(ctx, t, ben.app, desktop.Binding.SidecarId)
		if request.SafetyNumber != number {
			t.Fatalf("Ben's phone shows the number %s and Sam's desktop %s", request.SafetyNumber, number)
		}
		if request.MemberId == nil || !bytes.Equal(request.MemberId.Bytes(), memberId.Bytes()) {
			t.Fatalf("the request of Sam's desktop names the member %v, not the one the invitation made him, %s", request.MemberId, memberId)
		}
		world.closing.Screens().Showed("Ben's phone", "the request of Sam's desktop", request.SafetyNumber)
		world.closing.Screens().Says("Ben's phone", "the request of Sam's desktop", number)
		client := ben.app.Core().ConfigFollower().Client()
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if client.State().SidecarRow(desktop.Binding.SidecarId) != nil || client.State().Member(memberId) != nil {
			t.Fatal("acme admitted Sam or his desktop with nobody's yes")
		}
		bens := *side
		bens.Phone = ben
		decideUserStart2(ctx, t, &bens, request, sdk.SidecarDecisionApprove)
		desktop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		disturbed()
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		row, member := client.State().SidecarRow(desktop.Binding.SidecarId), client.State().Member(memberId)
		if row == nil || member == nil {
			t.Fatal("Ben's yes did not admit Sam and his desktop")
		}
		if role := member.GetRole(); role != bridge.MemberRole_MEMBER_ROLE_MEMBER || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) {
			t.Fatalf("Sam is in the Team as %s, and his desktop is member %x's, not that of the member Ben invited, %s", role, row.GetMemberId(), memberId)
		}
		if row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) == 0 {
			t.Fatalf("the desktop's admission does not say that its invitation was proven: capabilities %x", row.GetCapabilities())
		}
		// the Owner's own computer, which did not make the invitation, asked nobody about it
		asked, err := owner.Sidecar().PendingApprovals()
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range asked {
			if item.SidecarId != nil && *item.SidecarId == desktop.Binding.SidecarId {
				t.Fatal("the Owner's computer asked about a desktop that Ben's invitation let in")
			}
		}

		names := inst9DeviceNames(team, ben)
		names[desktop.Binding.SidecarId] = "Sam's desktop"
		world.others = append(world.others, &caseNetwork{
			network: side.Network, client: client, deviceNames: names, draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by acme's first device", "member_admit by acme's first device", "sidecar_admit by acme's first device",
				"admin_set by acme's first device", "sidecar_admit by Ben's computer", "member_admit by Ben's phone", "sidecar_admit by Ben's phone",
			},
		})
	})
}

// What differs from one sign-in to the next: the address and the code.
var (
	inst10Address = regexp.MustCompile(`https://\S+`)
	inst10Code    = regexp.MustCompile(`(shows this code:\n\n  )\S+`)
)

// The sign-in's text without its address and code, which differ on every run.
func inst10SignIn(text string) string {
	return inst10Code.ReplaceAllString(inst10Address.ReplaceAllString(text, "<address>"), "${1}<code>")
}

// Each step without a terminal ends as its own command does alone, and nothing is written.
func TestE2eUserInst10(t *testing.T) {
	runInst7World(t, "INST-10", func(ctx context.Context, t testing.TB, world *inst7World) {
		laptop := world.newLaptop(t, inst7Codex())
		files := laptop.harnessFiles(t)
		// ur login asks its daemon about an app of this computer before anything else, and a daemon that keeps its keys on
		// disk writes its file before its first network: what the file names is what a sign-in leaves (DESIGN 5.9, 16.9)
		state := filepath.Join(laptop.profile.dir, "ur", "s5", "sidecar.json")
		signedIn := func() string {
			t.Helper()
			encoded, err := os.ReadFile(state)
			if os.IsNotExist(err) {
				return ""
			}
			document := map[string]json.RawMessage{}
			if err != nil || json.Unmarshal(encoded, &document) != nil {
				t.Fatalf("read %s: %v\n%s", state, err, encoded)
			}
			if networks, ok := document["networks"]; !ok {
				t.Fatalf("%s says nothing of its networks: %s", state, encoded)
			} else if text := string(bytes.TrimSpace(networks)); text != "[]" && text != "null" {
				return text
			}
			return ""
		}
		// every device of Dana's network, as her app's list shows it
		devices := func() []string {
			t.Helper()
			listed := []string{}
			for _, device := range (&userOffWorld{userVariantWorld: world.userVariantWorld}).Devices(ctx, t) {
				if device.ClientId != nil {
					listed = append(listed, device.ClientId.String())
				}
			}
			slices.Sort(listed)
			return listed
		}
		had := devices()
		requireNothing := func(what string) {
			t.Helper()
			if changed := inst7Changed(files, laptop.harnessFiles(t)); len(changed) != 0 {
				t.Fatalf("%s wrote %v", what, changed)
			}
		}

		// 1. A sign-in that is declined, in ur setup and then in ur login on the same computer as it was.
		declined := func(command string) *inst7Ended {
			t.Helper()
			wait := laptop.scriptAside(ctx, t, command)
			code := laptop.answerConsent(ctx, t, world.Credential, false)
			ended := wait()
			if !strings.Contains(ended.stderr, "shows this code:\n\n  "+code+"\n") {
				t.Fatalf("ur %s shows another code than the page's %q: %s", command, code, ended.stderr)
			}
			requireNothing("a declined ur " + command)
			if networks := signedIn(); networks != "" {
				t.Fatalf("a declined ur %s left an instance signed in: %s", command, networks)
			}
			laptop.stopDaemons(t)
			return ended
		}
		setup, login := declined("setup"), declined("login")
		if now := devices(); !slices.Equal(now, had) {
			t.Fatalf("a declined sign-in changed Dana's devices from %v to %v", had, now)
		}
		if login.code == 0 || setup.code != login.code {
			t.Fatalf("a declined ur setup exits %d, and ur login %d", setup.code, login.code)
		}
		if want := "ur setup is ur login, then ur install.\nStep 1 of 2: ur login\n" + login.stdout; setup.stdout != want {
			t.Fatalf("ur setup's first step says %q, not ur login's own %q", setup.stdout, want)
		}
		// 3. The log names ur doctor beside the step that failed.
		shown, reason, ok := strings.Cut(inst10SignIn(login.stderr), "ur login: ")
		if want := shown + "ur setup: ur login: " + strings.TrimSuffix(reason, "\n") + ", or run ur doctor\n"; !ok || inst10SignIn(setup.stderr) != want {
			t.Fatalf("ur setup's failure reads %q, not ur login's own with ur doctor beside it: %q", inst10SignIn(setup.stderr), want)
		}

		// 2. The same computer signed in. Its daemon has gone since, as an idle one does.
		disturbed := world.disturb(t)
		laptop.login(ctx, t)
		disturbed()
		laptop.stopDaemons(t)
		requireNothing("ur login")
		if now := devices(); len(now) != len(had)+1 || !slices.Contains(now, laptop.Binding.ClientId.String()) {
			t.Fatalf("an approved sign-in changed Dana's devices from %v to %v", had, now)
		}
		if signedIn() == "" {
			t.Fatal("the file of a computer that is signed in names no network")
		}
		setup, install := laptop.script(ctx, t, "setup"), laptop.script(ctx, t, "install")
		skipped := "ur setup is ur login, then ur install.\n" + inst9Skipped(ctx, t, world.userVariantWorld) + "Step 2 of 2: ur install\n"
		if setup.stdout != skipped+install.stdout {
			t.Fatalf("a signed-in ur setup says %q, not %q and ur install's own %q", setup.stdout, skipped, install.stdout)
		}
		if setup.code != 1 || install.code != 1 {
			t.Fatalf("with no terminal ur setup exits %d and ur install %d", setup.code, install.code)
		}
		if !strings.Contains(install.stdout, "codex: ur install codex\n") || !strings.Contains(install.stderr, inst10NoNames) {
			t.Fatalf("ur install does not list codex with its command: %+v", install)
		}
		if want := "ur setup: " + strings.TrimSuffix(install.stderr, "\n") + " Or run ur doctor.\n"; setup.stderr != want {
			t.Fatalf("ur setup's failure reads %q, not %q", setup.stderr, want)
		}
		laptop.showed("ur setup with no terminal", setup.stdout+setup.stderr, inst10NoNames, "Or run ur doctor.")
		requireNothing("ur setup with no terminal")

		// Also: a yes is ur install's to take.
		if refused := laptop.script(ctx, t, "setup", "--yes"); refused.code == 0 || refused.stdout != "" || !strings.Contains(refused.stderr, "ur install --all --yes") {
			t.Fatalf("ur setup --yes: %+v", refused)
		}
		requireNothing("ur setup --yes")
		if ran, err := laptop.home.Ran(); err != nil || len(ran) != 0 {
			t.Fatalf("looking for harnesses ran %v: %v", ran, err)
		}
	})
}
