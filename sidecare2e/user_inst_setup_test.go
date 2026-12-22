//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-8 to INST-10: `ur setup` is `ur login`, then `ur install`, on a fresh computer, a signed-in one, one with no
// harness to set up, and one with no terminal.

package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst8Intro    = "ur setup is ur login, then ur install.\r\n"
	inst8StepOne  = "Step 1 of 2: ur login\r\n"
	inst8StepTwo  = "Step 2 of 2: ur install\r\n"
	inst8Help     = "ur setup is ur login, then ur install. Anything it does, those two do."
	inst10NoNames = "No terminal for the checklist: name the harnesses, or use --all --yes."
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

// The hash in ur's own record of an install, of a seal that names the computer's folders.
var inst8SealHash = regexp.MustCompile(`"seal_sha256":\s*\[[0-9,\s]+\]`)

// A computer's harness files with what is its own taken out: its folder, its device's ids, and the hash that follows
// from the two in ur's record of the install. The seal that hash is of is compared itself.
func inst8Shared(t testing.TB, laptop *inst7Laptop) map[string]string {
	t.Helper()
	own := strings.NewReplacer(laptop.profile.dir, "<computer>", laptop.Binding.SidecarId.String(), "<device>", laptop.Binding.ClientId.String(), "<client>")
	shared := map[string]string{}
	for path, content := range laptop.harnessFiles(t) {
		content = own.Replace(content)
		if strings.HasPrefix(path, filepath.Join("ur", "s5", "harness", "edits")+"/") {
			content = inst8SealHash.ReplaceAllString(content, `"seal_sha256":"<seal>"`)
		}
		shared[path] = content
	}
	return shared
}

// One command takes a fresh laptop from no account on it to its first recorded run, and does nothing the two commands
// it names don't: a second laptop set up by those two ends the same.
func TestE2eUserInst8(t *testing.T) {
	runInst7World(t, "INST-8", func(ctx context.Context, t testing.TB, world *inst7World) {
		prompt := "Read the release notes. " + world.privacy.Capture.CanaryText("what Dana asked Claude Code")

		// 2. ur setup, which signs in first. Nothing on this computer ran ur before.
		laptop := newInst7Laptop(t, world.userVariantWorld, "laptop", inst7Claude())
		if running := laptop.daemons(); len(running) != 0 {
			t.Fatalf("a fresh laptop runs daemons %v", running)
		}
		untouched := laptop.harnessFiles(t)
		terminal := laptop.Terminal(ctx, t, "setup")
		terminal.Await(inst8Intro + inst8StepOne)
		laptop.signIn(ctx, t, terminal)

		// 3. The checklist follows by itself, and one yes sets Claude Code up.
		terminal.Await(inst8StepTwo)
		checklist, preview := laptop.approveChecklist(t, terminal)
		if !strings.Contains(checklist, "ur install found 1 harnesses on this computer. Pick the ones to set up:") ||
			!strings.Contains(checklist, "1 [x] claude") || !strings.Contains(checklist, "not set up") {
			t.Fatalf("the checklist does not offer Claude Code: %q", checklist)
		}
		if !strings.Contains(preview, "Write these changes to 1 harness's files and seal them?") {
			t.Fatalf("the preview asks something else: %q", preview)
		}
		if words := terminal.Finish(); !strings.Contains(words, "claude set up, sealed ") || !strings.Contains(words, "start a new claude session to use ur") {
			t.Fatalf("setup does not end with Claude Code set up: %q", words)
		}
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

		session := laptop.open(ctx, t, userFlClaude, "dana-first-session", laptop.project(t, "site"))
		session.prompt(t, prompt)
		session.finish(t)
		session.close(t)
		world.awaitRun(ctx, t, laptop, session.sessionId, func(run *inst7Run) error {
			if !slices.Contains(run.prompts, prompt) || !strings.Contains(run.transcript, "Recorded answer from the Claude plan.") {
				return fmt.Errorf("the run holds the prompts %q and %d bytes of transcript", run.prompts, len(run.transcript))
			}
			if run.configChanged {
				t.Fatal("the first run reads as one of a changed config")
			}
			return nil
		})

		// 4. The two commands by themselves, on a second new laptop, with the same answers.
		second := newInst7Laptop(t, world.userVariantWorld, "second laptop", inst7Claude())
		second.login(ctx, t)
		installing := second.Terminal(ctx, t, "install")
		if again, _ := second.approveChecklist(t, installing); again != checklist {
			t.Fatalf("ur install's checklist differs from ur setup's:\n%q\n%q", again, checklist)
		}
		installing.Finish()
		if second.Binding.SidecarId == laptop.Binding.SidecarId || slices.Equal(second.Binding.IdentityPublicKey, laptop.Binding.IdentityPublicKey) {
			t.Fatal("the two laptops share a device")
		}
		first, other := inst8Shared(t, laptop), inst8Shared(t, second)
		if changed := inst7Changed(first, other); len(changed) != 0 {
			for _, path := range changed {
				t.Logf("%s by ur setup:\n%s\nby the two commands:\n%s", path, first[path], other[path])
			}
			t.Fatalf("the two laptops' harness files differ in %v", changed)
		}
		if changed := inst7Changed(untouched, laptop.harnessFiles(t)); !slices.ContainsFunc(changed, func(path string) bool { return strings.HasSuffix(path, "/.claude/settings.json") }) {
			t.Fatalf("the setup left Claude Code's settings alone: %v", changed)
		}
		firstSettings, err := laptop.run(ctx, "models")
		if err != nil {
			t.Fatal(err)
		}
		if otherSettings, err := second.run(ctx, "models"); err != nil || otherSettings != firstSettings {
			t.Fatalf("the two laptops' settings differ: %v\n%s\n%s", err, firstSettings, otherSettings)
		}
		if ran, err := laptop.home.Ran(); err != nil || len(ran) != 0 {
			t.Fatalf("setting up ran %v: %v", ran, err)
		}

		// Also: the help says what it is.
		if help := laptop.script(ctx, t, "setup", "--help"); help.code != 0 || !strings.Contains(help.stdout, inst8Help) {
			t.Fatalf("ur setup --help: %+v", help)
		}
	})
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

// Sam's Team, acme, whose Admin Ben has a phone. Answers Sam's own side of the world: his session in the Team's network.
func inst9Acme(ctx context.Context, t testing.TB, world *inst7World) (*WorldTeam, *WorldTeamMember, *userSdkPhone, *userVariantWorld) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	invited := func(name string, role bridge.MemberRole) (*WorldTeamMember, *WorldTeamInvite) {
		person, err := world.World.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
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
	ben, benInvite := invited("ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	benDevices, err := team.AddMemberDevices(ctx, ben, benInvite, 1)
	if err != nil {
		t.Fatalf("admit Ben's computer: %v", err)
	}
	if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{ben}); err != nil {
		t.Fatalf("make Ben an Admin: %v", err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	phone := openUserSdkPhoneWithRoot(ctx, t, world.Space, strings.TrimPrefix(ben.Root, "Bearer "), sdk.SidecarComponentEvs)
	t.Cleanup(func() { phone.close(t) })
	userFindAdmitPhone(ctx, t, benDevices[0], phone.app)
	sam, _ := invited("sam", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	side := *world.userVariantWorld
	side.Network, side.Credential, side.Phone = team.WorldNetwork.T3Network, strings.TrimPrefix(sam.Root, "Bearer "), nil
	return team, sam, phone, &side
}

// What is done already is skipped and said, and what isn't there to set up is named: neither stops ur setup.
func TestE2eUserInst9(t *testing.T) {
	runInst7World(t, "INST-9", func(ctx context.Context, t testing.TB, world *inst7World) {
		// 1. Dana's laptop, signed in before.
		laptop := newInst7Laptop(t, world.userVariantWorld, "laptop", inst7Claude())
		laptop.login(ctx, t)
		terminal := laptop.Terminal(ctx, t, "setup")
		terminal.Await(inst8Intro + strings.ReplaceAll(inst9Skipped(ctx, t, world.userVariantWorld), "\n", "\r\n") + inst8StepTwo)
		laptop.approveChecklist(t, terminal)
		if words := terminal.Finish(); !strings.Contains(words, "claude set up, sealed ") {
			t.Fatalf("a signed-in laptop's setup does not end with Claude Code set up: %q", words)
		}
		if _, err := os.Stat(laptop.address); !os.IsNotExist(err) {
			t.Fatalf("a signed-in laptop's setup opened a browser: %v", err)
		}
		if again := readUserStartSelectionBinding(ctx, t, laptop.s5NativeUr, world.Network.NetworkId, laptop.Name); again.SidecarId != laptop.Binding.SidecarId {
			t.Fatal("a signed-in laptop's setup enrolled it again")
		}

		// 2 and 3. Sam's new desktop, which has OpenCode alone. He accepted acme's invitation; ur setup --invite, which
		// does that too, has a case of its own below.
		team, sam, ben, side := inst9Acme(ctx, t, world)
		desktop := newInst7Laptop(t, side, "desktop", &computetest.FakeHomeHarness{Name: "opencode", Form: computetest.FakeHomeOnPath, Version: "1.9.0", Configured: true})
		files := desktop.harnessFiles(t)
		terminal = desktop.Terminal(ctx, t, "setup")
		terminal.Await(inst8Intro + inst8StepOne)
		_, number := desktop.signInWaiting(ctx, t, terminal)
		if words, want := terminal.Finish(), inst8StepTwo+"No harness this release sets up was found.\r\n"+
			"Also found: opencode. ur install doesn't set them up. To use ur's models in them:\r\nur gateway config opencode\r\n"; words != want {
			t.Fatalf("with no harness to set up, step 2 says %q, not %q", words, want)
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
		if words := terminal.Finish(); !strings.Contains(words, "codex set up, sealed ") {
			t.Fatalf("a waiting desktop's setup does not end with Codex set up: %q", words)
		}
		if admitted() {
			t.Fatal("setting Codex up admitted Sam's desktop")
		}

		// 4. Ben compares the numbers and approves on his phone.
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
		// His phone signs the admission itself: its Approve button for another member's device is the case below.
		bens := *side
		bens.Phone = ben
		bens.FileStatement(ctx, t, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			NetworkId: team.NetworkId.Bytes(), SidecarId: desktop.Binding.SidecarId.Bytes(), IdentityPublicKey: desktop.Binding.IdentityPublicKey,
			IdentityAlg: model.SidecarIdentityAlgDouble, MemberId: sam.MemberId.Bytes(),
		})
		desktop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if !admitted() {
			t.Fatal("Ben's yes did not admit Sam's desktop")
		}
		if after := desktop.script(ctx, t, "install", userFlCodex, "--dry-run"); after.code != 0 || strings.Contains(after.stdout+after.stderr, "is not known here") {
			t.Fatalf("an admitted desktop still can't read acme's rule: %+v", after)
		}

		// Also: ur install's options are ur install's.
		files = laptop.harnessFiles(t)
		refused := laptop.script(ctx, t, "setup", "--gateway")
		if refused.code == 0 || refused.stdout != "" || !strings.Contains(refused.stderr, "ur setup takes no install options; run ur install with them afterward.") {
			t.Fatalf("ur setup --gateway: %+v", refused)
		}
		if changed := inst7Changed(files, laptop.harnessFiles(t)); len(changed) != 0 {
			t.Fatalf("ur setup --gateway wrote %v", changed)
		}
	})
}

// INST-9's step 2 as written: the invitation's own link in the command, which accepts it, signs Sam in to the Team
// and puts his desktop before its Admin.
func TestE2eUserInst9Invite(t *testing.T) {
	t.Skip("ur login --invite answers that joining a Team is not built yet (TEAM-M6-04), and ur setup --invite hands it the link")
}

// INST-9's step 4 as written: Ben taps Approve on the request his phone shows, after comparing its number.
func TestE2eUserInst9Approve(t *testing.T) {
	t.Skip("Approvals admits only a device of the member's own: Decide answers APPROVAL_NOT_ELIGIBLE to an Admin for another member's (sidecarAdmissionEligible), though the log takes the Admin's one signature")
}

// What differs from one sign-in to the next: the address and the code.
var (
	inst10Address = regexp.MustCompile(`https://\S+`)
	inst10Code    = regexp.MustCompile(`(shows this code:\n\n  )\S+`)
)

func inst10SignIn(text string) string {
	return inst10Code.ReplaceAllString(inst10Address.ReplaceAllString(text, "<address>"), "${1}<code>")
}

// Each step without a terminal ends as its own command does alone, and nothing is written.
func TestE2eUserInst10(t *testing.T) {
	runInst7World(t, "INST-10", func(ctx context.Context, t testing.TB, world *inst7World) {
		laptop := newInst7Laptop(t, world.userVariantWorld, "laptop", inst7Codex())
		files := laptop.harnessFiles(t)
		state := filepath.Join(laptop.profile.dir, "ur", "s5", "sidecar.json")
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
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("a declined ur %s left an instance signed in: %v", command, err)
			}
			laptop.stopDaemons(t)
			return ended
		}
		setup, login := declined("setup"), declined("login")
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
		laptop.login(ctx, t)
		laptop.stopDaemons(t)
		requireNothing("ur login")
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
