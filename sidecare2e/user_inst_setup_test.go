//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-9 and INST-10: `ur setup` is `ur login`, then `ur install`, on a signed-in computer, one with no harness to set up,
// and one with no terminal. INST-8's fresh computer is in user_inst_8_test.go.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst8Intro    = "ur setup is ur login, then ur install.\r\n"
	inst8StepOne  = "Step 1 of 2: ur login\r\n"
	inst8StepTwo  = "Step 2 of 2: ur install\r\n"
	inst10NoNames = "No terminal for the checklist: name the harnesses, or use --all --yes."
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

// Sam's Team, acme, whose Admin Ben has a phone. Answers Sam's own side of the world: his session in the Team's network.
func inst9Acme(ctx context.Context, t testing.TB, world *inst7World) (*WorldTeam, *WorldTeamMember, *WorldTeamInvite, *userSdkPhone, *userVariantWorld) {
	t.Helper()
	team, phone := inst9Team(ctx, t, world, func(root string) *userSdkPhone {
		phone := openUserSdkPhoneWithRoot(ctx, t, world.Space, root, sdk.SidecarComponentEvs)
		t.Cleanup(func() { phone.close(t) })
		return phone
	})
	for _, member := range team.Members() {
		if member != team.Owner {
			// Ben's phone made it before anybody else joins
			awaitWorldMemberVault(ctx, t, team.Owner.Devices()[0].Follower(), member.MemberId)
		}
	}
	sam, samInvite := inst9Invited(ctx, t, world, team, "sam", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	return team, sam, samInvite, phone, inst9Side(world, team, sam.Root)
}

// The Team acme and its Admin Ben, with a computer and the phone openPhone opens on his sign-in.
func inst9Team(ctx context.Context, t testing.TB, world *inst7World, openPhone func(root string) *userSdkPhone) (*WorldTeam, *userSdkPhone) {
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
	phone := openPhone(strings.TrimPrefix(ben.Root, "Bearer "))
	userFindAdmitPhone(ctx, t, benDevices[0], phone.app)
	return team, phone
}

// Sam's laptop, which his invitation's link let into the Team. Only that link lets a member's first device in; an Admin's
// yes lets in the ones after it.
func inst9FirstDevice(ctx context.Context, t testing.TB, team *WorldTeam, sam *WorldTeamMember, invite *WorldTeamInvite) *sidecart3.T3Device {
	t.Helper()
	devices, err := team.AddMemberDevices(ctx, sam, invite, 1)
	if err != nil {
		t.Fatalf("Sam's laptop joins by his invitation: %v", err)
	}
	return devices[0]
}

// The names of the Team's devices in its record, with Sam's laptop where he has one.
func inst9DeviceNames(team *WorldTeam, ben *userSdkPhone, samsLaptop *sidecart3.T3Device) map[sidecar.Id]string {
	names := map[sidecar.Id]string{ben.app.Core().Identity().SidecarId: "Ben's phone"}
	for _, member := range team.Members() {
		for _, device := range member.Devices() {
			names[device.Sidecar().Identity().SidecarId] = map[bool]string{true: "acme's first device", false: "Ben's computer"}[member == team.Owner]
		}
	}
	if samsLaptop != nil {
		names[samsLaptop.Sidecar().Identity().SidecarId] = "Sam's laptop"
	}
	return names
}

// What the Team's devices signed where Sam joined by his laptop and Ben's phone then let his desktop in.
func inst9Statements() []string {
	return []string{
		"repo_create(directory) by acme's first device", "member_admit by acme's first device", "sidecar_admit by acme's first device",
		"admin_set by acme's first device", "sidecar_admit by Ben's computer", "repo_create(vault) by Ben's phone",
		"member_admit by acme's first device", "sidecar_admit by acme's first device", "sidecar_admit by Ben's phone",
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

		// 2 and 3. Sam's new desktop, which has OpenCode alone. He accepted acme's invitation, whose link let his laptop in
		// as his first device; ur setup --invite, which does both, has a case of its own below.
		team, sam, samInvite, ben, side := inst9Acme(ctx, t, world)
		samsLaptop := inst9FirstDevice(ctx, t, team, sam, samInvite)
		desktop := newInst7Laptop(t, side, "desktop", &computetest.FakeHomeHarness{Name: "opencode", Form: computetest.FakeHomeOnPath, Version: "1.9.0", Configured: true})
		files := desktop.harnessFiles(t)
		terminal = desktop.Terminal(ctx, t, "setup")
		terminal.Await(inst8Intro + inst8StepOne)
		_, number := desktop.signInWaiting(ctx, t, terminal)
		world.signInCount += 1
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
		unread := "network " + sidecar.Id(team.NetworkId).String() + ": record_required is not known here, since this device opens no config head yet; run ur install again once it does"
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

		// 4. Ben compares the numbers and approves on his phone. Sam's laptop warns him of it, as of any device under his name
		// that none of his own let in.
		if err := world.closing.Surprises().Expect("Sam's laptop warns of the desktop that Ben let in under his name, which none of his own signed (DESIGN.md 5.6)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		approvalId, err := ben.app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{SidecarId: desktop.Binding.SidecarId, MemberId: sam.MemberId, IdentityPublicKey: desktop.Binding.IdentityPublicKey})
		if err != nil {
			t.Fatalf("put Sam's desktop on Ben's list: %v", err)
		}
		approvals := ben.app.GetApprovals()
		pending := approvals.GetPending()
		var request *sdk.SidecarApprovalItem
		for i := range pending.Len() {
			if item := pending.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
				request = item
			}
		}
		if request == nil || request.Kind != sdk.SidecarApprovalKindAdmission || request.SafetyNumber != number {
			t.Fatalf("Ben's phone shows %+v, and Sam's desktop the number %s", request, number)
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
		names := inst9DeviceNames(team, ben, samsLaptop)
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

// The person's half of the browser sign-in that `ur setup --invite` opens: the page is signed in as the invited person, in
// the network of their own, and asks for one command, the acceptance of the invitation, by its id and its bearer's hash.
// Neither half of the link is in the page's address. Answers the code the page shows.
func acceptInst9Invitation(ctx context.Context, t testing.TB, desktop *inst7Laptop, person *WorldPerson, link string) string {
	t.Helper()
	address := desktop.openedAddress(ctx, t)
	bearer, secret, _ := strings.Cut(link, "#")
	for _, half := range []string{bearer, secret} {
		if half == "" || strings.Contains(address, half) || strings.Contains(address, url.QueryEscape(half)) {
			t.Fatal("the browser is opened on an address with a half of the invitation in it")
		}
	}
	return answerUserCommandConsent(ctx, t, desktop.world, desktop.Name, address, strings.TrimPrefix(person.PersonalRoot, "Bearer "), userTerminalAcceptPath, true)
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
		team, ben := inst9Team(ctx, t, world, func(root string) *userSdkPhone {
			phone, closePhone := openUserDecTeamPhone(ctx, t, world.World, root)
			t.Cleanup(closePhone)
			return phone
		})
		owner := team.Owner.Devices()[0]
		sam, err := world.World.NewPerson(ctx, "sam")
		if err != nil {
			t.Fatal(err)
		}

		// Ben invites Sam in the app, whose answer is the link he sends.
		answer, err := ben.app.Team().Invite(`{"email":"` + sam.Email + `","role":"member"}`)
		invited := &struct {
			userDecTeamAnswer
			Fragment bool `json:"fragment"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), invited) != nil || !invited.Ok || !invited.Fragment {
			t.Fatalf("Ben's phone makes no invitation link: code %q, %s, %v", invited.Code, invited.Message, err)
		}
		// the half after the # is Ben's phone's and Sam's desktop's: it reaches no server, in a request or in what one keeps
		link := invited.Invite
		bearer, secret, found := strings.Cut(link, "#")
		if !found || secret == "" || !strings.HasPrefix(bearer, "ur-invite-") {
			t.Fatal("the link is not the invitation's bearer with a half of its own after the #")
		}
		world.closing.Plant(world.closing.currentCapture(), "the invitation's half after the #", secret)
		world.closing.Screens().Showed("Ben's phone", "the invitation", link)
		world.closing.Screens().Says("Ben's phone", "the invitation", bearer)

		// 2 and 3. Sam's new desktop, which has OpenCode alone, and his browser, signed in to his own network.
		side := inst9Side(world, team, sam.PersonalRoot)
		desktop := newInst7Laptop(t, side, "desktop", &computetest.FakeHomeHarness{Name: "opencode", Form: computetest.FakeHomeOnPath, Version: "1.9.0", Configured: true})
		files := desktop.harnessFiles(t)
		disturbed := world.run.DisturbDevice(t, side, 0, 1, userVariantFault{Device: desktop.Name, Service: "evs"})
		terminal := desktop.Terminal(ctx, t, "setup", "--invite", link)
		terminal.Await(inst8Intro + inst8StepOne)
		// before any sign-in ur says what the invitation is for, and asks
		review := terminal.Await("Join this team with your URnetwork sign-in? [y/N] ")
		for _, want := range []string{"an invitation to the team ", ", as member", "\n  from "} {
			if !strings.Contains(review, want) {
				t.Fatalf("ur setup --invite does not say %q of the invitation: %q", want, review)
			}
		}
		terminal.Answer("yes")
		_, number := desktop.signInWaitingWith(ctx, t, terminal, "The person who invited you lets this device in", func() string {
			return acceptInst9Invitation(ctx, t, desktop, sam, link)
		})
		// the accept's answer holds the desktop's key once, and api keeps none of it, so it counts as no kept sign-in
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
		if request.MemberId == nil {
			t.Fatal("the request of Sam's desktop names no member")
		}
		memberId := sidecar.Id(request.MemberId.Bytes())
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

		names := inst9DeviceNames(team, ben, nil)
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
		state := filepath.Join(laptop.profile.dir, "ur", "s5", "sidecar.json")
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
			// a daemon that starts makes the instance's own key, where it keeps one, and no network comes with it
			var document struct {
				Networks []json.RawMessage `json:"networks"`
			}
			if data, err := os.ReadFile(state); err == nil {
				if err := json.Unmarshal(data, &document); err != nil {
					t.Fatal(err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if len(document.Networks) != 0 {
				t.Fatalf("a declined ur %s left an instance signed in to %d networks", command, len(document.Networks))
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
