//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCOPE-12: a new network starts with agent repos, the compute policy, listeners, enclaves and the formats that came to
// them since on, with nobody asked to turn them on; what a person consents to still waits for that person; and a format a later release adds is an Admin's
// to turn on, which holds a device whose release lacks it until it updates (DESIGN-COMPUTE §16.6; QD-1672, QD-1675,
// QD-1676).
//
// The later format is a test one this process alone names (AddLaterAuthFeatureForTest), so the services, Ana's and
// Ben's computers and both phones are the later release, and the stock `ur` on Sam's new desktop is the older.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the later release's format, and what a release without its name calls its bit, far above those that releases take in
	// their order
	userScope12Format = "berth_plans"
	userScope12Bit    = sidecar.AuthFeature(1 << 30)
	userScope12Lacks  = "bit30"

	userScope12PlanPath  = "plan.md"
	userScope12LaterPath = "later.md"
	// an agent's instructions, which no agent changes without its person (DESIGN §16.6)
	userScope12RulesPath = "AGENTS.md"
	userScope12Provider  = "inference:engy"

	userScope12Ana   = "Ana's computer"
	userScope12Ben   = "Ben's computer"
	userScope12Phone = "Ben's phone"
	userScope12Sam   = "Sam's phone"
	userScope12Desk  = "Sam's desktop"
)

// The formats a network's first head turns on (DESIGN §7.9): all but implicit_tag_owners and address_moves, each of which
// an act of its own turns on.
var userScope12Defaults = []string{"agent_repos", "compute_policy", "listeners", "enclaves", "team_roles", "agent_requests", "enclave_mail",
	"publish_until_ended", "mail_rules"}

// See the file's comment.
func TestE2eUserScope12(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-12", 2)
	closing := newCaseClose(t, "SCOPE-12", nil)
	// before the world, whose services say in sidecar.yml what they implement
	defer sidecar.AddLaterAuthFeatureForTest(userScope12Format, userScope12Bit)()
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the devices close before the stores go
		t := &inst1Scope{TB: outer}
		defer t.close()
		settings := DefaultUserVariantSettings(userVariantHosted)
		world := newUserVariantBase(t, settings)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		// 1. Ana makes acme, Ben is its Admin, and Sam, whose phone joined by his invitation, adds a desktop from it.
		team, sam, invite, ben, side := inst9Acme(ctx, t, &inst7World{userVariantWorld: world})
		ana := team.Owner.Devices()[0]
		benComputer := userScope12Computer(t, team, ben)
		phone := openUserSdkPhoneWithRoot(ctx, t, world.Space, strings.TrimPrefix(sam.Root, "Bearer "), sdk.SidecarComponentEvs)
		t.Cleanup(func() { phone.close(t) })
		phoneIdentity := phone.app.Core().Identity()
		letInUserByInvite(ctx, t, newCasePerson(closing, "ben", nil), userScope12Phone, ben.app, invite.Link, sam, phone.app.Core())
		if _, err := phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("Sam's phone does not stand: %v", err)
		}
		// where his devices keep what waits for him
		awaitWorldMemberVault(ctx, t, phone.app.Core().ConfigFollower(), sam.MemberId)
		desktop := side.openNative(ctx, t, "desktop")
		// Sam's yes is signed and the answer to it is lost: his phone posts it again, and the log holds one admission
		admitted := qualification.disturb(t, world.World, userLostStatement(phoneIdentity.ClientId))
		admitUserScope12Desktop(ctx, t, closing, phone.app, sam, desktop)
		admitted()
		userPostAgain(ctx, t, phone.app.Core())
		desktop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

		screens := closing.Screens()
		requireUserScope12Head(t, ana)
		for name, app := range map[string]*sdk.Sidecar{userScope12Phone: ben.app, userScope12Sam: phone.app} {
			requireUserScope12App(ctx, t, screens, name, app)
		}
		shown, err := desktop.run(ctx, "admin", "settings")
		if err != nil {
			t.Fatalf("ur admin settings on the new desktop: %v", err)
		}
		for _, name := range userScope12Defaults {
			if !strings.Contains(shown, fmt.Sprintf("  %-15s on\n", name+":")) {
				t.Errorf("the new desktop does not show %s on, with nothing to turn on:\n%s", name, shown)
			}
		}
		screens.Showed(userScope12Desk, "the network's settings", shown)
		screens.Says(userScope12Desk, "the network's settings", "agent_repos:", "compute_policy:", "listeners:", "enclaves:")

		// 2. What a person consents to waits for that person. No device publishes its listeners before its yes.
		waits := "publishes nothing until it is"
		if err := s5Wait(ctx, func() error {
			var err error
			if shown, err = desktop.run(ctx, "listeners"); err != nil || !strings.Contains(shown, waits) {
				return fmt.Errorf("ur listeners on the new desktop: %v\n%s", err, shown)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		screens.Showed(userScope12Desk, "its listeners", shown)
		screens.Says(userScope12Desk, "its listeners", waits)
		notes, plan := userScope12Notes(ctx, t, world.World, team, ana, sam)
		requireUserScope12Asks(ctx, t, screens, desktop, notes, plan)
		requireUserScope12Notices(ctx, t, screens, world.World, team, benComputer)

		// 3. The later format was in no first head. Ben turns it on from his phone, which names who will pause. api lists
		// them to a device as it comes online and then hourly, and Sam's desktop is newer than what Ben's phone last read.
		reopenUserScope12App(ctx, t, ben.app)
		offered := awaitUserScope12Format(ctx, t, ben.app, func(feature *sdk.SidecarAuthFeature) bool {
			return feature.MayTurnOn && feature.PausingKnown && 0 < feature.PausingSidecarIds.Len()
		})
		if offered.On || offered.PausingSidecarIds.Len() != 1 || offered.PausingSidecarIds.Get(0).String() != desktop.Binding.SidecarId.String() || offered.PausingMore {
			t.Errorf("Ben's phone offers %+v, pausing %v, not Sam's desktop alone", offered, userScope12Ids(offered.PausingSidecarIds))
		}
		if member := awaitUserScope12Format(ctx, t, phone.app, func(feature *sdk.SidecarAuthFeature) bool { return feature.SupportKnown }); member.MayTurnOn || member.AdminMemberIds.Len() == 0 {
			t.Errorf("a Member's phone is offered the turning on, or not told who can: %+v", member)
		}
		if _, err := phone.app.TurnOnAuthFeature(userScope12Format); err == nil {
			t.Error("a Member turned the later format on")
		}
		if qualification.falls() {
			// api turned it on and its answer is lost: Ben's phone either finds it on or tells him no, and he asks again
			base := userLostConfigBase()
			base.Match = userAskedBy(ben.app.Core().Identity().ClientId)
			lost := qualification.put(t, world.World, base)
			if unheard, err := ben.app.TurnOnAuthFeature(userScope12Format); err == nil && !unheard.On {
				t.Errorf("Ben's phone says of %s, whose answer was lost: %+v", userScope12Format, unheard)
			}
			lost()
		}
		on, err := ben.app.TurnOnAuthFeature(userScope12Format)
		if err != nil || !on.On {
			t.Fatalf("Ben turns %s on: %+v, %v", userScope12Format, on, err)
		}
		holds := func(when string) {
			t.Helper()
			held := "the network turned on " + userScope12Lacks + ", which this ur does not know, so it signs and approves nothing here; run ur update"
			if err := s5Wait(ctx, func() error {
				var err error
				if shown, err = desktop.run(ctx, "status"); err != nil || !strings.Contains(shown, held) {
					return fmt.Errorf("ur status %s: %v\n%s", when, err, shown)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			screens.Showed(userScope12Desk, "its status "+when, shown)
			screens.SaysError(userScope12Desk, "its status "+when, "the network turned on "+userScope12Lacks, "run ur update")
		}
		holds("while it lacks the format")
		requireUserScope12Held(ctx, t, screens, desktop, notes, plan)

		// a restart ends nothing: only an update does, as ur says under each command (owner decision 1264)
		desktop.profile.stays = "ur: this network needs a newer version of URnetwork: ur update\n"
		desktop.Stop()
		desktop.Start(ctx, t)
		holds("after a restart")

		// the devices that have the format go on
		later := world.World.T3().Net().Capture().CanaryText("a plan made after the format")
		if _, err := notes.Write(ctx, &sidecar.EvsWriteArgs{Path: userScope12LaterPath, Content: strings.NewReader(later), Size: int64(len(later))}); err != nil {
			t.Fatalf("Ana's computer writes under the later format: %v", err)
		}
		repoId, err := sdk.ParseId(notes.RepoId().String())
		if err != nil {
			t.Fatal(err)
		}
		read := userFindRead(ctx, t, phone.app.GetEvs(), repoId, userScope12LaterPath, 0)
		if string(read.Data) != later {
			t.Error("Sam's phone reads another plan than Ana wrote under the later format")
		}
		screens.Showed(userScope12Sam, "the later plan", string(read.Data))
		screens.Says(userScope12Sam, "the later plan", later)
		if feature := awaitUserScope12Format(ctx, t, phone.app, func(feature *sdk.SidecarAuthFeature) bool { return feature.On }); feature.Name != userScope12Format {
			t.Errorf("Sam's phone shows %+v", feature)
		}

		client := ana.Follower().Client()
		closing.expect(&caseNetwork{
			network: team.WorldNetwork.T3Network, client: client, reached: true,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: userScope12Ana, benComputer.Sidecar().Identity().SidecarId: userScope12Ben,
				ben.app.Core().Identity().SidecarId: userScope12Phone, phoneIdentity.SidecarId: userScope12Sam, desktop.Binding.SidecarId: userScope12Desk,
			},
			files: []*caseRepoFile{
				{repo: notes, path: userScope12PlanPath, versions: []*caseFileWrite{{deviceName: userScope12Desk, byteCount: len(plan)}}},
				{repo: notes, path: userScope12LaterPath, versions: []*caseFileWrite{{deviceName: userScope12Ana, byteCount: len(later)}}},
			},
			statements: []string{
				"repo_create(directory) by " + userScope12Ana, "member_admit by " + userScope12Ana, "sidecar_admit by " + userScope12Ana,
				"admin_set by " + userScope12Ana, "sidecar_admit by " + userScope12Ben, "repo_create(vault) by " + userScope12Phone,
				"member_admit by " + userScope12Ana, "sidecar_admit by " + userScope12Phone, "repo_create(vault) by " + userScope12Sam,
				"sidecar_admit by " + userScope12Sam, "repo_create by " + userScope12Ana, "repo_grant by " + userScope12Ana,
			},
		})
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// Ben's one computer: the Team's other Admin device is the phone app.
func userScope12Computer(t testing.TB, team *WorldTeam, phone *userSdkPhone) *sidecart3.T3Device {
	t.Helper()
	row := team.Owner.Devices()[0].Follower().Client().State().SidecarRow(phone.app.Core().Identity().SidecarId)
	for _, member := range team.Members() {
		if string(member.MemberId.Bytes()) == string(row.GetMemberId()) && len(member.Devices()) == 1 {
			return member.Devices()[0]
		}
	}
	t.Fatal("Ben has no computer of his own")
	return nil
}

// The formats on in the log Ana's computer verified, which only the first head has set so far: its defaults, and no other.
func requireUserScope12Head(t testing.TB, device *sidecart3.T3Device) {
	t.Helper()
	features, want := device.Follower().Client().State().AuthFeatures(), sidecar.ParseAuthFeatureNames(strings.Join(userScope12Defaults, ","))
	if features != want {
		t.Errorf("a new network's head turns on %s, not %s", features, want)
	}
}

// What an app shows of the formats: the defaults on and none of them to turn on, and every other one off.
func requireUserScope12App(ctx context.Context, t testing.TB, screens *sidecartest.CaseScreens, name string, app *sdk.Sidecar) {
	t.Helper()
	awaitUserScope12Format(ctx, t, app, func(feature *sdk.SidecarAuthFeature) bool { return feature.SupportKnown })
	features, err := app.GetAuthFeatures()
	if err != nil {
		t.Fatalf("the formats on %s: %v", name, err)
	}
	words := []string{}
	for i := range features.Len() {
		feature := features.Get(i)
		if on := slices.Contains(userScope12Defaults, feature.Name); feature.On != on || on && feature.MayTurnOn {
			t.Errorf("%s shows %s on %t, to turn on %t", name, feature.Name, feature.On, feature.MayTurnOn)
		}
		words = append(words, fmt.Sprintf("%s on %t", feature.Name, feature.On))
	}
	if features.Len() < len(userScope12Defaults)+1 {
		t.Errorf("%s lists %d formats", name, features.Len())
	}
	screens.Showed(name, "the network's formats", strings.Join(words, "\n"))
	screens.Says(name, "the network's formats", "agent_repos on true", userScope12Format+" on false")
}

// Sam compares the number of his new desktop's own key with the one on his phone's card, and approves the desktop there.
func admitUserScope12Desktop(ctx context.Context, t testing.TB, closing *caseClose, app *sdk.Sidecar, sam *WorldTeamMember, desktop *userVariantNative) {
	t.Helper()
	anchor, err := app.Core().LogAnchor()
	if err != nil {
		t.Fatal(err)
	}
	number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(desktop.Binding.IdentityPublicKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{SidecarId: desktop.Binding.SidecarId, MemberId: sam.MemberId, IdentityPublicKey: desktop.Binding.IdentityPublicKey}); err != nil {
		t.Fatalf("put the desktop on the phone's list: %v", err)
	}
	card := newCasePerson(closing, "sam", nil).approve(ctx, t, userScope12Sam, app, &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number}})
	if card.SidecarId == nil || card.SidecarId.String() != desktop.Binding.SidecarId.String() {
		t.Fatalf("the card with the desktop's number is another device's: %v", card.SidecarId)
	}
}

// The person puts the app away, which ends its connection, and opens it again.
func reopenUserScope12App(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	app.SetForeground(false)
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOffline, "")
	app.SetForeground(true)
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOnline, "")
}

// The later format as app shows it, once ready holds: api's answer reaches a device a moment after it stands.
func awaitUserScope12Format(ctx context.Context, t testing.TB, app *sdk.Sidecar, ready func(feature *sdk.SidecarAuthFeature) bool) *sdk.SidecarAuthFeature {
	t.Helper()
	var shown *sdk.SidecarAuthFeature
	if err := s5Wait(ctx, func() error {
		features, err := app.GetAuthFeatures()
		if err != nil {
			return err
		}
		if shown = features.Feature(userScope12Format); shown == nil || !ready(shown) {
			return fmt.Errorf("the later format reads %+v", shown)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return shown
}

// The Ids of a list as text.
func userScope12Ids(ids *sdk.IdList) []string {
	texts := []string{}
	for i := range ids.Len() {
		texts = append(texts, ids.Get(i).String())
	}
	return texts
}

// The Team's notes, which Sam may write, and the plan his desktop will keep there.
func userScope12Notes(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device, sam *WorldTeamMember) (*sidecar.EvsRepo, string) {
	t.Helper()
	network := team.WorldNetwork.T3Network
	repo, err := network.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := network.Grant(ctx, ana, repo.RepoId(), sam.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	return repo, world.T3().Net().Capture().CanaryText("Sam's plan of the berths")
}

// Sam's agent on the new desktop: it writes a plain file at once, and its own instructions only once Sam has said so.
func requireUserScope12Asks(ctx context.Context, t testing.TB, screens *sidecartest.CaseScreens, desktop *userVariantNative, notes *sidecar.EvsRepo, plan string) {
	t.Helper()
	written := &userRecordHarnessWriteReply{}
	if err := s5Wait(ctx, func() error {
		// the repo's key reaches a new device a moment after its grant
		refusal, err := callUserStartSelectionMcp(ctx, desktop.s5NativeUr, desktop.dir, "evs_write", map[string]any{
			"repo": notes.RepoId().String(), "path": userScope12PlanPath, "content": plan, "base_version": 0,
		}, written)
		if err != nil || refusal != nil {
			return fmt.Errorf("%v %+v", err, refusal)
		}
		return nil
	}); err != nil || written.Status != "written" {
		t.Fatalf("Sam's agent keeps a plan: %+v, %v", written, err)
	}
	// one session, as a harness keeps it: a request is asked once a run
	session, closeSession := openUserBot3LaptopMcp(ctx, t, desktop.s5NativeUr)
	defer closeSession()
	ask := func() *userRecordHarnessWriteReply {
		t.Helper()
		asked := &userRecordHarnessWriteReply{}
		readUserRecordMcp(ctx, t, session, "evs_write", map[string]any{
			"repo": notes.RepoId().String(), "path": userScope12RulesPath, "content": "Answer in short sentences.\n", "base_version": 0,
		}, asked)
		if asked.Status != "approval_pending" || asked.ApprovalId == "" {
			t.Fatalf("an agent's change of its own instructions answers %+v", asked)
		}
		return asked
	}
	asked := ask()
	if again := ask(); again.ApprovalId != asked.ApprovalId {
		t.Errorf("the same call asks twice: %s, then %s", asked.ApprovalId, again.ApprovalId)
	}
	if _, err := notes.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userScope12RulesPath, Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Errorf("the instructions changed before Sam's yes: %v", err)
	}
	waiting := ""
	if err := s5Wait(ctx, func() error {
		// his record shows the request a moment after it is filed
		var err error
		if waiting, err = desktop.run(ctx, "approve"); err != nil || !strings.Contains(waiting, asked.ApprovalId) {
			return fmt.Errorf("ur approve on Sam's desktop does not list what waits for him: %v\n%s", err, waiting)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	screens.Showed(userScope12Desk, "what waits for Sam", waiting)
	screens.Says(userScope12Desk, "what waits for Sam", asked.ApprovalId)
}

// What a provider sees is each person's to accept: with the release's policy on Ben's computer his app lists every
// notice unaccepted, a use of a provider is refused by its name, and his yes to one opens that one alone.
func requireUserScope12Notices(ctx context.Context, t testing.TB, screens *sidecartest.CaseScreens, world *World, team *WorldTeam, computer *sidecart3.T3Device) {
	t.Helper()
	// the vault Ben's phone made, whose key his computer keeps his yes with
	vaultId := awaitWorldMemberVault(ctx, t, computer.Follower(), computer.MemberId)
	awaitWorldRepoKeys(t, ctx, world, &WorldNetwork{T3Network: team.WorldNetwork.T3Network, Clients: []*sidecart3.T3Device{computer}}, vaultId)
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "scope-12", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(nil)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(2), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.Store.Offer(signed.Document, signed.Signature); err != nil {
		t.Fatalf("install the release's policy: %v", err)
	}
	acks, check := userHelpDisclosure(t, computer, registry)
	app := net6SdkApp(t, ctx, computer.Sidecar(), sidecar.DaemonComputeDisclosureMethods(&sidecar.DaemonComputeDisclosureBackends{
		List: func(ctx context.Context, _ *sidecar.Sidecar, locale string) (*sidecar.ComputeDisclosureList, error) {
			list, err := registry.List(locale)
			if err != nil {
				return nil, err
			}
			for _, view := range list.Disclosures {
				verdict, err := check.Check(ctx, view.Id)
				if err != nil {
					return nil, err
				}
				view.Covered, view.Acknowledged, view.Scope = verdict.Covered, verdict.Acknowledged, verdict.Scope
			}
			return list, nil
		},
		Ack: func(ctx context.Context, _ *sidecar.Sidecar, args *sidecar.ComputeDisclosureAckArgs) error {
			return acks.Ack(ctx, args)
		},
	}))
	app.SetDisclosureLocale("en")
	// the notices that ask, and of them those accepted
	listed := func() (asking []string, accepted []string) {
		t.Helper()
		shown, err := app.Disclosures()
		if err != nil {
			t.Fatalf("Ben's notices: %v", err)
		}
		list := &sidecar.ComputeDisclosureList{}
		if err := json.Unmarshal([]byte(shown), list); err != nil {
			t.Fatal(err)
		}
		for _, view := range list.Disclosures {
			if !view.Asks {
				continue
			}
			asking = append(asking, view.Id)
			if view.Covered || view.Acknowledged != 0 {
				accepted = append(accepted, view.Id)
			}
		}
		screens.Showed(userScope12Ben, "the notices", shown)
		return asking, accepted
	}
	asking, accepted := listed()
	if len(accepted) != 0 || !slices.Contains(asking, userScope12Provider) || !slices.Contains(asking, "listeners:publish") {
		t.Errorf("a new network's notices ask for %v, with %v accepted by nobody", asking, accepted)
	}
	for _, id := range asking {
		if err := check.Require(ctx, id, "en"); !errors.Is(err, sidecar.ErrDisclosureRequired) {
			t.Errorf("a use of %s before Ben's yes: %v", id, err)
		}
	}
	if err := app.AckDisclosure(userScope12Provider); err != nil {
		t.Fatalf("Ben accepts %s: %v", userScope12Provider, err)
	}
	if err := check.Require(ctx, userScope12Provider, "en"); err != nil {
		t.Errorf("Ben's yes to %s does not open it: %v", userScope12Provider, err)
	}
	if _, accepted = listed(); !slices.Equal(accepted, []string{userScope12Provider}) {
		t.Errorf("Ben's yes to %s accepted %v", userScope12Provider, accepted)
	}
	screens.Says(userScope12Ben, "the notices", userScope12Provider, "listeners:publish")
}

// The desktop that lacks the format: it writes nothing, and what it holds stays readable. The tool tells an agent no
// reason, so the reason is that nothing else changed: the same tool wrote the same repo a moment before the hold
// (requireUserScope12Asks), which `ur status` now names.
func requireUserScope12Held(ctx context.Context, t testing.TB, screens *sidecartest.CaseScreens, desktop *userVariantNative, notes *sidecar.EvsRepo, plan string) {
	t.Helper()
	const path = "held.md"
	wrote := &userRecordHarnessWriteReply{}
	refusal, err := callUserStartSelectionMcp(ctx, desktop.s5NativeUr, desktop.dir, "evs_write", map[string]any{
		"repo": notes.RepoId().String(), "path": path, "content": "A plan of the held desktop\n", "base_version": 0,
	}, wrote)
	if err == nil && refusal == nil {
		t.Errorf("a held desktop's write answers %+v", wrote)
	}
	t.Logf("the held desktop's write: %v %+v", err, refusal)
	if _, err := notes.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Errorf("a held desktop's write reached the repo: %v", err)
	}
	// Sam's own read: an agent's waits too, since the device cannot say what the network's models rule is now
	exported := filepath.Join(t.TempDir(), "notes.git")
	if report, err := desktop.run(ctx, "evs", "export", notes.RepoId().String(), exported); err != nil {
		t.Fatalf("Sam exports his notes on the held desktop: %v\n%s", err, report)
	}
	read, err := exec.CommandContext(ctx, "git", "-C", exported, "show", sidecar.EvsGitRefOfName(sidecar.EvsMainRefName)+":"+userScope12PlanPath).Output()
	if err != nil || string(read) != plan {
		t.Errorf("a held desktop cannot read what it holds: %v", err)
	}
	screens.Showed(userScope12Desk, "its plan while it is held", string(read))
	screens.Says(userScope12Desk, "its plan while it is held", plan)
}
