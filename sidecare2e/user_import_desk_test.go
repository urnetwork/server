//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk an IMP case's terminal works at: the review world (user_import_review_world_test.go) with an enrolled import
// provider beside it, the terminal programs that take keys, and the phone's cards of what Dana asked for.
//
// The provider goes as far as the person's decision and no further: it prices a room, says what the room image holds
// and which switches the release read for a pack, and files each Get on Dana's phone. It opens no room, so a case that
// needs one running takes the import world's instead.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The skills the room image ships, one of a name the collisions pack also uses.
var userImportImageSkills = []string{"browse", "review"}

var errUserImportNoRoom = errors.New("this desk's provider opens no room")

// The review world with this file's provider in it, and what the case expects of Dana and of her network's log.
type userImportDesk struct {
	*userImportWorld
	provider *userImportProvider
	closing  *caseClose
	// How many imports Dana said yes to at her terminal and answered on her phone.
	answered int
	// What her laptop signed in the network's log beyond the setup, each "<type> by <device>" in the log's order.
	statements []string
}

// Runs a case at the desk, with the provider in place of the world's price alone, and ends it with the shared close.
func runUserImportDesk(t *testing.T, caseId string, settings *userImportWorldSettings, run func(ctx context.Context, t testing.TB, desk *userImportDesk)) {
	t.Helper()
	if settings.HourNanoUsd != 0 || settings.ConfigureWorld != nil || settings.ConfigureComputer != nil {
		t.Fatal("the desk's provider sets its own price, and its close joins the world")
	}
	closing := newCaseClose(t, caseId, nil)
	settings.ConfigureWorld = closing.join
	// ur daemon has a provider from its start, and lists the featured skills with no price where its settings name none. This
	// desk's own is installed once its world stands, and until then nobody opens a room
	settings.ConfigureComputer = func(_ string, device *sidecar.SidecarSettings) {
		device.Enclave.Client.Provision = func(*sidecar.Sidecar) (sidecar.EnclaveProvisionSource, *sidecar.EnclaveLifecycle, error) {
			return nil, nil, sidecar.ErrEnclaveNoProvider
		}
	}
	runUserImportWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportWorld) {
		defer func() {
			if t.Failed() {
				t.Logf("the resolvers were asked for %q; the exits dialed %+v", world.public.asked(), world.public.siteDials())
			}
		}()
		// the phone asks the same provider its price, and makes no room of its own
		remove, err := world.phone.app.Core().InstallEnclaveLaunchHost(userImportQuotes(enclaveWorldHourNanoUsd))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(remove)
		world.public.expectImportWindows(closing)
		desk := &userImportDesk{userImportWorld: world, provider: installUserImportProvider(ctx, t, world.desk), closing: closing}
		run(ctx, t, desk)
		desk.finishClose(ctx, t)
	})
}

// Makes skills what the release features in this process, whatever its builder would have refused.
func (self *userImportDesk) feature(t testing.TB, skills ...*computetest.FakeFeaturedSkill) *computetest.FakeFeaturedRelease {
	t.Helper()
	release, err := computetest.NewFakeFeaturedRelease(&computetest.FakeFeaturedArgs{Release: "0.4.2-1", ReadOn: self.today, Skills: skills})
	if err != nil {
		t.Fatal(err)
	}
	restore, err := release.Install()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return release
}

// A fixture on the git host as a release pins it: the commit its default branch is at.
func (self *userImportDesk) pinned(name string) *computetest.FakeFeaturedSkill {
	return &computetest.FakeFeaturedSkill{Pack: self.packs[name], Commit: self.commits[name]}
}

// The ur a test stamps into any release, without which the case is not run.
func requireUserImportReleaseUr(t testing.TB) *computetest.FakeReleaseUr {
	t.Helper()
	kit, err := computetest.FindFakeReleaseUr()
	if errors.Is(err, computetest.ErrFakeReleaseUrAbsent) {
		t.Skipf("not run: %v (build it with sidecar's sidecartest/cmd/releaseur and name it in %s)", err, computetest.FakeReleaseUrVariable)
	}
	if err != nil {
		t.Fatal(err)
	}
	return kit
}

// Gives Dana's terminal the release's own ur, whose list of featured skills is part of the program.
func (self *userImportDesk) takeReleaseUr(t testing.TB, kit *computetest.FakeReleaseUr, release *computetest.FakeFeaturedRelease) {
	t.Helper()
	program, err := kit.Program(&computetest.FakeReleaseUrArgs{Featured: release})
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(t.TempDir(), "ur")
	if err := os.WriteFile(executable, program.Ur, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := *self.desk.cli
	cli.executable = executable
	self.desk.cli = cli.with("PATH", filepath.Dir(executable))
}

// The same terminal with one variable of its own.
func (self *userGatewayCli) with(name, value string) *userGatewayCli {
	cli := *self
	cli.env = append(slices.DeleteFunc(slices.Clone(self.env), func(pair string) bool { return strings.HasPrefix(pair, name+"=") }), name+"="+value)
	return &cli
}

// The same terminal as a program that takes keys one at a time sees it.
func (self *userGatewayCli) withKeys() *userGatewayCli { return self.with("TERM", "xterm-256color") }

// Runs a command of Dana's on a terminal wide and tall enough that nothing is cut.
func openUserImportTerminal(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) *userToolTerminal {
	t.Helper()
	return startUserToolTerminalSized(t, cli.command(ctx, cli.executable, args...), &pty.Winsize{Rows: 160, Cols: 240})
}

// The release's featured skills with their prices, as the desk's terminal lists them.
func (self *userImportDesk) featuredCards(ctx context.Context, t testing.TB, flags ...string) []sidecar.ProgramImportCard {
	t.Helper()
	cards := []sidecar.ProgramImportCard{}
	shown := self.desk.mustRun(ctx, append([]string{"import", "featured", "--json"}, flags...)...)
	if err := json.Unmarshal([]byte(shown), &cards); err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		self.shows("ur import featured", shown, card.Skill.Name, card.Skill.Repo)
	}
	return cards
}

// A budget or a month's cost as the terminal prints it, in cents.
func userImportUsd(nanoUsd uint64) string { return fmt.Sprintf("$%.2f", float64(nanoUsd)/1e9) }

// A price as the terminal prints it: every digit it has, and at least the cents.
func userImportPrice(nanoUsd uint64) string {
	digits := fmt.Sprintf("%09d", nanoUsd%1e9)
	return fmt.Sprintf("$%d.%s", nanoUsd/1e9, digits[:2]+strings.TrimRight(digits[2:], "0"))
}

// Every import that waits on the phone.
func (self *userImportDesk) importCards(t testing.TB) []*sdk.SidecarApprovalItem {
	t.Helper()
	pending := self.phone.app.GetApprovals().GetPending()
	if pending == nil {
		return nil
	}
	cards := []*sdk.SidecarApprovalItem{}
	for index := range pending.Len() {
		if item := pending.Get(index); item.Kind == sdk.SidecarApprovalKindRequest && item.Action == userImportAction {
			cards = append(cards, item)
		}
	}
	return cards
}

// Waits until count imports wait on the phone at once.
func (self *userImportDesk) awaitImportCards(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("%d imports to wait on the phone", count), func(context.Context) (bool, error) {
		waiting := len(self.importCards(t))
		if count < waiting {
			return false, fmt.Errorf("%d imports wait", waiting)
		}
		return waiting == count, nil
	})
}

// Fails unless exactly count Gets were ever filed, and none led to a room.
func (self *userImportDesk) requireRequests(t testing.TB, count int) {
	t.Helper()
	if filed, rooms := len(self.provider.requests()), self.provider.rooms(); filed != count || rooms != 0 {
		t.Fatalf("%d imports were filed, want %d, and %d led to a room", filed, count, rooms)
	}
}

// Reads and accepts at the terminal the two texts that come before a first import, each once.
func (self *userImportDesk) acknowledges(terminal *userToolTerminal) {
	terminal.t.Helper()
	for _, id := range []string{userImportDisclosure, userImportLaunchDisclosure} {
		if text := terminal.expect("or anything else for Not now: "); !strings.Contains(text, id) {
			terminal.t.Fatalf("the text before the import is not %s's:\n%s", id, text)
		}
		terminal.answer(sidecar.HarnessDisclosureAcknowledgment)
	}
}

// Dana finds the one card of reference on her phone, which must also say each of reads, and declines it.
func (self *userImportDesk) declines(ctx context.Context, t testing.TB, reference *sidecar.ProgramImportReference, reads ...string) {
	t.Helper()
	fields := reference.Fields
	reads = append([]string{"sealed_detail.name: " + reference.Name, "sealed_detail.import.source: " + fields.Source,
		"sealed_detail.import.commit: " + fields.Commit, "sealed_detail.import.budget_month: " + userImportUsd(fields.BudgetMonth)}, reads...)
	item := newCasePerson(self.closing, "dana", nil).decline(ctx, t, "phone", self.phone.app,
		&casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: userImportAction, Reads: reads})
	self.closing.Screens().Says("phone", "approval", reads...)
	self.closing.Effects().Did("import request", item.ApprovalId.String())
	self.answered += 1
}

// Dana reads the review args ask for at her terminal and says yes there, then no on her phone, whose card must say each
// of reads. Nothing is imported.
func (self *userImportDesk) declinesImport(ctx context.Context, t testing.TB, args []string, reads ...string) {
	t.Helper()
	before := len(self.provider.requests())
	reference := self.review(ctx, t, args[0], args[1:]...).Reference
	terminal := openUserImportTerminal(ctx, t, self.desk.cli, append([]string{"import"}, args...)...)
	self.acknowledges(terminal)
	terminal.expect("Import " + reference.Name + " into its own enclave? [y/N] ")
	terminal.answer("y")
	terminal.expect(reference.Name + ": waiting for your approval")
	self.declines(ctx, t, reference, reads...)
	self.requireDeclined(t, terminal)
	self.requireRequests(t, before+1)
	self.requireNothingFiled(ctx, t)
}

// Fails unless the terminal that asked for an import ends saying that Dana declined it and what that leaves.
func (self *userImportDesk) requireDeclined(t testing.TB, terminal *userToolTerminal) {
	t.Helper()
	text, err := terminal.wait()
	if err == nil {
		t.Fatalf("a declined import ended well:\n%s", text)
	}
	self.shows("a declined import", text, sidecar.ErrProgramImportDeclined.Error())
	if !strings.Contains(text, sidecar.ErrProgramImportDeclined.Error()) {
		t.Fatalf("the terminal does not say that the import was declined:\n%s", text)
	}
}

// In a chaos run, makes the case's one fault and counts it.
func (self *userToolQualification) interrupt(cut func()) {
	if self != nil && self.chaos {
		cut()
		self.faults += 1
	}
}

// The name of the request's action, as the phone's list carries it.
const userImportAction = "enclave_create"

// The device's half of an import no deployment fills yet (sidecar/program_import_provider.go), up to the decision.
type userImportProvider struct {
	desk *userToolDesk
	root sidecar.ProgramSha256

	stateLock sync.Mutex
	skills    []string
	switches  []sidecar.ProgramImportSwitchesForTest
	// each request filed on Dana's devices, in order, and each room asked for after a yes
	filed    []sidecar.Id
	reserved []sidecar.ProgramImportClaimForTest
}

// Makes the provider the device's own for the length of the test. What needs a running room answers that this desk
// opens none.
func installUserImportProvider(ctx context.Context, t testing.TB, desk *userToolDesk) *userImportProvider {
	t.Helper()
	self := &userImportProvider{desk: desk, root: sidecar.ProgramSha256{0: 0x1e, 31: 0x15}, skills: userImportImageSkills}
	store, err := desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	absent := func(context.Context, sidecar.EnclaveLifecycleTarget, []byte) error { return errUserImportNoRoom }
	uninstall, err := desk.core.InstallEnclaveProvisioner(sidecar.NewProgramImportSourceForTest(t, self, self), &sidecar.EnclaveLifecycle{
		Sidecar: desk.core, Store: store,
		Keeper: &sidecar.EnclaveKeeper{Store: store, Clock: sidecar.RealClock{},
			Observe: func(context.Context, sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
				return nil, errUserImportNoRoom
			}},
		DecideRemoval: self.Decide, Revoke: absent, Retire: absent,
		Status: func(context.Context, sidecar.EnclaveLifecycleTarget) (sidecar.EnclaveRemovalStatus, error) {
			return sidecar.EnclaveRemovalStatus{}, errUserImportNoRoom
		},
	})
	if err != nil {
		t.Fatalf("install the import provider: %v", err)
	}
	t.Cleanup(uninstall)
	return self
}

// Adds what the release read of a pack's own reports and checks, at one tree.
func (self *userImportProvider) reviewed(switches sidecar.ProgramImportSwitchesForTest) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.switches = append(self.switches, switches)
}

// The requests filed so far, in order.
func (self *userImportProvider) requests() []sidecar.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.filed)
}

// How many rooms a yes on the phone led to.
func (self *userImportProvider) rooms() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.reserved)
}

// Three sizes, each at the world's one price.
func (self *userImportProvider) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	shapes := []*sidecar.EnclaveShape{}
	for _, shape := range []string{"cpu-2", "cpu-4", "cpu-8"} {
		shapes = append(shapes, &sidecar.EnclaveShape{Provider: sidecar.EnclaveProviderCathedral, ShapeId: shape, HourNanoUsd: enclaveWorldHourNanoUsd})
	}
	return shapes, ctx.Err()
}

// This provider sells no indexer.
func (self *userImportProvider) QuoteIndexer(context.Context, sidecar.Id, bool) (sidecar.EnclaveIndexerQuote, error) {
	return sidecar.EnclaveIndexerQuote{}, sidecar.ErrEnclaveIndexerUnavailable
}

// The world's one price, whatever room the review asks for.
func (self *userImportProvider) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	return sidecar.EnclaveLaunchQuote{Provider: sidecar.EnclaveProviderCathedral, HourNanoUsd: enclaveWorldHourNanoUsd,
		StoppedIncarnation: review.Incarnation - 1, Store: review.Store}, ctx.Err()
}

// The world's image under this provider's root, with a profile that lasts a month.
func (self *userImportProvider) RoomImage(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveRoomImage, error) {
	return sidecar.EnclaveRoomImage{Version: enclaveWorldImage, PayloadRootSha256: self.root,
		ProfileExpiresMs: time.Now().Add(30 * 24 * time.Hour).UnixMilli()}, ctx.Err()
}

// No room runs here, so none has a peer.
func (self *userImportProvider) RoomPeer(context.Context, sidecar.EnclaveLifecycleTarget) (*sidecar.Subprotocol, sidecar.Id, error) {
	return nil, sidecar.Id{}, errUserImportNoRoom
}

// No room runs here, so none has a host key.
func (self *userImportProvider) RoomHostKey(context.Context, sidecar.EnclaveLifecycleTarget) ([]byte, error) {
	return nil, errUserImportNoRoom
}

// No room runs here, so none has a harness to configure.
func (self *userImportProvider) RoomHarnessConfig(context.Context, sidecar.EnclaveLaunchReview) ([]byte, error) {
	return nil, errUserImportNoRoom
}

// No room runs here to take a command.
func (self *userImportProvider) RunAdminCommand(context.Context, *sidecar.AdminCommand) ([]byte, error) {
	return nil, errUserImportNoRoom
}

// See sidecar.EnclaveProvisionSource: files the action where the desk files every request, and answers what Dana
// decides, whenever that is.
func (self *userImportProvider) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
	stored, err := sidecar.ParseStoredCanonicalAction(canonical)
	if err != nil {
		return nil, err
	}
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskHigh, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = enclaveUnapprovedEffect{}
	var pending *sidecar.ApprovalPendingError
	if err := self.desk.core.Authorize(ctx, action, nil); !errors.As(err, &pending) {
		return nil, fmt.Errorf("the desk decided an import by itself: %w", err)
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.filed = append(self.filed, pending.ApprovalId)
	}()
	if err := self.desk.record.Flush(ctx); err != nil {
		return nil, err
	}
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		decision, err := self.desk.record.Approvals().Decision(ctx, pending.ApprovalId)
		if err == nil {
			return decision.Signed, nil
		}
		// the log answers so until her answer is in it
		if !errors.Is(err, sidecar.ErrRecordApprovalPending) {
			return nil, err
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// What the room image holds, with every switch the release has read so far.
func (self *userImportProvider) ImportImage() *sidecar.ProgramImportImageForTest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return &sidecar.ProgramImportImageForTest{Root: self.root, Skills: slices.Clone(self.skills), Switches: slices.Clone(self.switches)}
}

// Notes the room a yes asked for, and opens none.
func (self *userImportProvider) ReserveImport(ctx context.Context, claim sidecar.ProgramImportClaimForTest) (sidecar.ProgramImportLeaseForTest, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reserved = append(self.reserved, claim)
	return nil, errUserImportNoRoom
}

// No room runs here, so no import has a guest in one.
func (self *userImportProvider) ImportGuest(context.Context, sidecar.EnclaveLifecycleTarget, sidecar.Id) (sidecar.ProgramImportEnclave, error) {
	return nil, errUserImportNoRoom
}

// No room runs here to look at.
func (self *userImportProvider) ObserveImport(context.Context, sidecar.EnclaveLifecycleTarget, string) (*sidecar.ProgramImportObservationForTest, error) {
	return nil, errUserImportNoRoom
}

// No room runs here to take an archive from.
func (self *userImportProvider) ImportArchive(context.Context, sidecar.EnclaveLifecycleTarget, sidecar.Id, sidecar.ProgramSha256, int64) ([]byte, error) {
	return nil, errUserImportNoRoom
}

// No room runs here to restore an import in.
func (self *userImportProvider) RestoreImport(context.Context, sidecar.EnclaveLifecycleTarget, sidecar.ProgramSha256) (sidecar.ProgramSha256, error) {
	return sidecar.ProgramSha256{}, errUserImportNoRoom
}

// No room runs here to erase an import in.
func (self *userImportProvider) EraseImport(context.Context, sidecar.EnclaveLifecycleTarget, sidecar.ProgramSha256) error {
	return errUserImportNoRoom
}

// No room runs here to pay for.
func (self *userImportProvider) BindImportPayments(context.Context, sidecar.ProgramImportBindingForTest, sidecar.ProgramImportPaymentsForTest) error {
	return errUserImportNoRoom
}

// No room runs here to run a program in.
func (self *userImportProvider) BindImportRuntime(context.Context, sidecar.ProgramImportBindingForTest, *sidecar.ProgramSettings) error {
	return errUserImportNoRoom
}

// No room runs here to hold a repository.
func (self *userImportProvider) ImportRepository(context.Context, sidecar.ProgramImportBindingForTest, sidecar.Id) (sidecar.ProgramImportRepositoryForTest, error) {
	return nil, errUserImportNoRoom
}
