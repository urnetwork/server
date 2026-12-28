//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-11 to IMP-14: what an import may reach, how it changes when its source does, what happens to one whose featured
// skill is pulled, and what its removal ends and keeps. They run over the world of user_import_room_world_test.go with
// the product's own import rooms (user_import_product_world_test.go) and the parts of user_import_change_world_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The actions the cards of a Get and of a removal name.
const (
	userImportCreateCard = "enclave_create"
	userImportDeleteCard = "enclave_delete"
)

// What a removal says on the page, in the terminal and on its card.
const userImportRemovalLine = "This deletes the enclave and its snapshot. Your program history, branches and open pull requests stay."

// Has the import answer one message, and answers the run it was in.
func (self *userImportRoomWorld) says(ctx context.Context, t testing.TB, room *userImportRoom, text string) sidecar.Id {
	t.Helper()
	if room.remote != nil && self.compute.provider.Remaining() == 0 {
		room.answers(directFixtureAnswer)
	}
	answered := room.modelCalls()
	reply, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: text})
	if err != nil {
		t.Fatalf("the import's turn: %v", err)
	}
	if reply.ModelStatus != 200 || reply.Answer == "" || room.modelCalls() == answered {
		t.Fatalf("the import did not answer: %+v; the broker refused %q", reply, self.compute.refusedAuthorizations())
	}
	if room.remote != nil && room.model.count() != 0 {
		t.Fatalf("the import's turn went to its host's local model")
	}
	room.awaitSettled(ctx, t)
	return room.currentRun()
}

// The run the room's harness is in.
func (self *userImportRoom) currentRun() sidecar.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.runId
}

// Fails unless Dana's phone reads text in the signed history of the run, whether or not its import still stands.
func (self *userImportRoomWorld) requireHistory(ctx context.Context, t testing.TB, runId sidecar.Id, text string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the phone to read "+text+" in the import's history", func(step context.Context) (bool, error) {
		view, err := self.phoneRecord.SessionReader().Open(step, self.vaultId, runId)
		if err != nil {
			return false, step.Err()
		}
		return slices.ContainsFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool {
			return node.Body != nil && bytes.Contains(node.Body.GetItem(), []byte(text))
		}), nil
	})
}

// Keeps what Dana's phone reads of a run in the import's history. What she typed is for her devices alone.
func (self *userImportRoomWorld) showsHistory(ctx context.Context, t testing.TB, closing *caseClose, runId sidecar.Id, typed ...string) {
	t.Helper()
	for _, text := range typed {
		closing.Plant(closing.currentCapture(), "message Dana typed", text)
		self.requireHistory(ctx, t, runId, text)
	}
	closing.Screens().Showed("phone", "the import's history", self.historyText(ctx, t, runId))
	closing.Screens().Says("phone", "the import's history", typed...)
}

// Fails unless the card a removal put on the phone names the import, and says what goes and what stays (DESIGN-COMPUTE
// §16.3's kind 22).
func (self *userImportRoomWorld) requireRemovalCard(t testing.TB, closing *caseClose, name string) {
	t.Helper()
	card := self.takeCards(t, userImportDeleteCard)[0]
	if says := "It runs your import " + name + ". " + userImportRemovalLine; card.Uses != 1 || !strings.Contains(card.Text, says) {
		t.Fatalf("the removal's card doesn't say %q:\n%s", says, card.Text)
	}
	closing.Screens().Showed("phone", "the removal's card", card.Text)
	closing.Screens().Says("phone", "the removal's card", name, userImportRemovalLine)
}

// What the broker holds for the person's enclaves that still run: one interval of each. Another person's rooms stand
// under a network of their own.
func (self *userImportRoomWorld) runningHold(ctx context.Context) (int64, error) {
	held := int64(0)
	for _, room := range self.everyRoom() {
		target := room.at()
		record, err := computeservice.NewEnclaveStore(self.enclaves.env).Read(ctx, computeservice.EnclaveIncarnation{
			NetworkId: self.desk.core.Identity().NetworkId, EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
		})
		if errors.Is(err, computeservice.ErrEnclaveNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if record.State == protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
			// in seconds, which every interval is whole ones of: a price times nanoseconds passes an int64
			held += record.PricePerHourNanoUsd * int64(self.computeLedgerWorld.settings.EnclaveInterval/time.Second) / int64(time.Hour/time.Second)
		}
	}
	return held, nil
}

// Fails unless nothing of the room is left to run or to pay for: no VM at its host, a removed row at the broker, no
// settings of it with its sponsor, and nothing held but for the person's other rooms.
func (self *userImportRoomWorld) requireGone(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	target := func() sidecar.EnclaveLifecycleTarget {
		room.stateLock.Lock()
		defer room.stateLock.Unlock()
		return room.target
	}()
	if state := room.room.state(); state != "deleted" {
		t.Fatalf("the removed import's room is %s", state)
	}
	if room.kept() {
		t.Fatal("the removed import's snapshot still stands")
	}
	if room.product != nil {
		// the product's rooms keep it in her vault
		if archives, err := self.productArchives(ctx, target.EnclaveId.String()); err != nil || len(archives) != 0 {
			t.Fatalf("Dana's vault still holds %d archives of the removed import: %v", len(archives), err)
		}
	}
	record := self.enclaves.record(ctx, self.desk.core.Identity().NetworkId, target)
	if record != nil && !record.VmGone {
		t.Fatalf("the broker still holds a machine for the removed import: %+v", record)
	}
	if state := self.sponsor.saved(ctx, target.EnclaveId, target.Incarnation); state != nil {
		t.Fatalf("Dana's settings still hold the removed import's enclave: %+v", state)
	}
	// the broker's meter charges what the room ran until it ended and gives the rest of its hold back, and no later pass
	// charges it again
	meter := newUserImportMeter(t, self)
	until := meter.window(ctx, t, target).RunningUntil
	if until.IsZero() {
		t.Fatal("the broker has no end of the removed import's running time")
	}
	charged := func() (total int64) {
		for _, charge := range self.chargesByOperation(ctx, self.desk.device) {
			if charge.EnclaveId != nil && *charge.EnclaveId == target.EnclaveId {
				total += charge.AmountNanoUsd
			}
		}
		return total
	}
	meter.run(ctx, t, until.Add(time.Second))
	ran := charged()
	meter.run(ctx, t, until.Add(6*time.Second))
	if later := charged(); ran <= 0 || later != ran {
		t.Errorf("five seconds on, the removed import was charged %d after %d", later, ran)
	}
	balance, err := self.client(self.desk.device).Balance(ctx)
	if err != nil {
		t.Fatalf("the balance once the import is removed: %v", err)
	}
	if running, err := self.runningHold(ctx); err != nil || balance.HeldNanoUsd != running {
		t.Errorf("once the import is removed, %d is held and the running enclaves need %d: %v", balance.HeldNanoUsd, running, err)
	}
}

// The import's row in the program list one of Dana's devices shows (T13).
func userImportListed(t testing.TB, app *sdk.Sidecar, name string) *sidecar.ProgramListRow {
	t.Helper()
	raw, err := app.Programs().List("{}")
	view := decodeUserImport[sidecar.ProgramListView](t, "the program list", raw, err)
	for _, row := range view.All {
		if row.Name == name {
			return row
		}
	}
	return nil
}

// IMP-14: removing an import ends its enclave and its snapshot, and nothing Dana has of its work.
func TestE2eUserImp14(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-14")
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs, settings.Product, settings.Timeout = []string{computetest.FakePackStack, computetest.FakePackSkills}, true, 10*time.Minute
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	// the desk asks for the import's standing before each step of a delivery, which has to end inside the card's limit
	settings.HostsRepository, settings.ApprovalTimeout = true, 3*time.Minute
	closing := newCaseClose(t, "IMP-14", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		// it launches three rooms and more, each of which reads and fetches through windows of its own
		world.public.expectImportWindowsOf(closing, 2*userImportWindowCount)
		const stack, skills = computetest.FakePackStack, computetest.FakePackSkills
		const asked, asked2 = "What is left before the release, nasturtium?", "Greet the team, periwinkle."
		repository := world.publishRepository(ctx, t)
		world.connectHost(ctx, t)
		room := world.getWithFault(ctx, t, qualification, stack, "stackpack/stackpack", "--harness", "claude", "--on", "setup")
		other := world.getMore(ctx, t, skills, "fixtures/skill-folders", "--harness", "claude")
		world.takeCards(t, userImportCreateCard, userImportCreateCard)
		world.showsImport(ctx, t, closing, stack, room)
		world.showsImport(ctx, t, closing, skills, other)
		closing.Plant(closing.currentCapture(), "import's name", stack)
		runId := world.says(ctx, t, room, asked)
		otherRunId := world.says(ctx, t, other, asked2)
		// it leaves a pull request open, and a branch whose pull request she declined
		opened := &userImportWork{topic: "rate-limits", file: "limits.md", content: "100 a minute, yarrow.\n", message: []string{"Add rate limits", "Keeps each key to 100 a minute, yarrow."}}
		kept := &userImportWork{topic: "sorting", file: "sorting.md", content: "By age, sorrel.\n", message: []string{"Sort the keys", "Lists the oldest key first, sorrel."}}
		room.ships(ctx, t, repository, opened)
		card := world.pullCard(ctx, t, repository, opened)
		closing.showsImportCard(card, opened.message...)
		pull := world.opensPull(ctx, t, card, opened)
		world.awaitBranchLeft(ctx, t, opened.branch(), "pull request")
		room.ships(ctx, t, repository, kept)
		card = world.pullCard(ctx, t, repository, kept)
		closing.showsImportCard(card, kept.message...)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		world.awaitBranchLeft(ctx, t, kept.branch(), "child branch")
		tips := map[string]string{opened.branch(): repository.tip(opened.branch()), kept.branch(): repository.tip(kept.branch())}
		setups := world.ran(t, stack, "setup")
		if setups == 0 {
			t.Fatal("the import's setup did not run")
		}

		// 1. the page says what goes and what stays, and one approval of kind 22 ends the enclave and its snapshot
		programs := world.desk.app.Programs()
		raw, err := programs.ReviewPackRemoval(stack)
		review := decodeUserImport[sidecar.ProgramImportRemoval](t, "the page's removal", raw, err)
		if review.Name != stack || review.Line != userImportRemovalLine || review.Enclave != world.installed(t, stack).Reference.Enclave {
			t.Fatalf("the page's removal: %+v", review)
		}
		if room.room.state() == "deleted" || len(world.takeCards(t)) != 0 {
			t.Fatal("reading a removal began it")
		}
		if err := programs.Remove(fmt.Sprintf(`{"input":%q,"reviewed":%q}`, stack, review.Digest)); err != nil {
			t.Fatalf("remove %s: %v", stack, err)
		}
		world.requireRemovalCard(t, closing, stack)
		world.requireGone(ctx, t, room)
		if other.room.state() == "deleted" {
			t.Fatal("removing one import ended the other's room")
		}

		// 2. the program list shows it removed on both devices, and its runs stay readable
		for device, app := range map[string]*sdk.Sidecar{"laptop": world.desk.app, "phone": world.phone.app} {
			awaitPassiveVaultT3(t, ctx, "the "+device+" to list the import as removed", func(context.Context) (bool, error) {
				row := userImportListed(t, app, stack)
				return row != nil && row.Removed, nil
			})
		}
		if row := userImportListed(t, world.desk.app, skills); row == nil || row.Removed {
			t.Fatalf("the import Dana keeps is listed as %+v", row)
		}
		world.showsHistory(ctx, t, closing, runId, asked)

		// 3. what it left unfinished still waits for her in Left open, and stands where it did
		for branch, what := range map[string]string{opened.branch(): "pull request", kept.branch(): "child branch"} {
			left := world.awaitBranchLeft(ctx, t, branch, what)
			if left.State != "open" || tips[branch] == "" || repository.tip(branch) != tips[branch] {
				t.Errorf("after the removal %s is at %q, was at %q, and reads %+v", branch, repository.tip(branch), tips[branch], left)
			}
			closing.Screens().Showed("phone", "an import's "+what+" in Left open", left.Title)
		}
		if pulls, err := world.git.Pulls(userImportRepositoryName); err != nil || len(pulls) != 1 || !pulls[0].Open || pulls[0].Number != pull.Number {
			t.Errorf("after the removal the host has %d pull requests, %v", len(pulls), err)
		}

		// 4. the terminal shows the same before its one question, and declining it asks nobody for anything
		declined := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Remove " + skills + "?", reply: "n"}}, "import", "remove", skills)
		if declined.err != nil || !strings.Contains(declined.output, userImportRemovalLine) || other.room.state() == "deleted" {
			t.Fatalf("a declined ur import remove: %v\n%s", declined.err, declined.output)
		}
		world.takeCards(t)
		removed := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Remove " + skills + "?", reply: "y"}}, "import", "remove", skills)
		if removed.err != nil || !strings.Contains(removed.output, userImportRemovalLine) || strings.Count(removed.output, "[y/N]") != 1 {
			t.Fatalf("ur import remove: %v\n%s", removed.err, removed.output)
		}
		closing.Screens().Showed("laptop", "ur import remove", removed.output)
		closing.Screens().Says("laptop", "ur import remove", userImportRemovalLine)
		world.requireRemovalCard(t, closing, skills)
		world.requireGone(ctx, t, other)
		world.showsHistory(ctx, t, closing, otherRunId, asked2)
		if shown := world.desk.mustRun(ctx, "import", "show", stack); !strings.Contains(shown, stack+"  removed") {
			t.Fatalf("ur import show of a removed import: %s", shown)
		}
		// the phone's page, which reads the member's own vault with no daemon between
		awaitPassiveVaultT3(t, ctx, "the phone's page of the removed import", func(context.Context) (bool, error) {
			raw, err := world.phone.app.Programs().InstalledPacks(stack)
			rows := []*sidecar.ProgramImportProgress{}
			if err == nil {
				err = json.Unmarshal([]byte(raw), &rows)
			}
			return err == nil && len(rows) == 1 && rows[0].Phase == "removed", err
		})
		if _, err := programs.ReviewPackRemoval(stack); err == nil {
			t.Fatal("a removed import can be removed again")
		}

		// Also: getting it again is a new enclave, set up from the start
		again := world.getMore(ctx, t, stack, "stackpack/stackpack", "--harness", "claude", "--on", "setup")
		world.takeCards(t, userImportCreateCard)
		if again == room || again.claim.EnclaveId == room.claim.EnclaveId || world.ran(t, stack, "setup") != setups+1 {
			t.Fatalf("a second Get used the removed enclave, or no setup (%d runs)", world.ran(t, stack, "setup"))
		}
		world.showsImport(ctx, t, closing, stack, again)
		world.says(ctx, t, again, asked)
		world.requireHistory(ctx, t, runId, asked)
		world.finishClose(ctx, t, closing, room, other, again)
		qualification.hold()
	})
}

// The change an update of name shows on its page.
func (self *userImportRoomWorld) changes(t testing.TB, name string, keep ...string) *sidecar.ProgramImportUpdate {
	t.Helper()
	request, err := json.Marshal(map[string]any{"input": name, "keep": keep})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := self.desk.app.Programs().ReviewPackUpdate(string(request))
	return decodeUserImport[sidecar.ProgramImportUpdate](t, "the changes of "+name, raw, err)
}

// Taps Update on the page that showed change.
func (self *userImportRoomWorld) update(name string, change *sidecar.ProgramImportUpdate, licence bool, keep ...string) error {
	self.importsNext(name)
	request, err := json.Marshal(map[string]any{"input": name, "keep": keep, "reviewed": change.Digest, "licence_reviewed": licence})
	if err != nil {
		return err
	}
	_, err = self.desk.app.Programs().Update(string(request))
	return err
}

// Fails unless name still runs commit in room, and answers.
func (self *userImportRoomWorld) requireRuns(ctx context.Context, t testing.TB, name string, commit string, room *userImportRoom) {
	t.Helper()
	page := self.installed(t, name)
	if installed := page.Reference; installed.Fields.Commit != commit || self.roomNamed(t, installed.Enclave) != room || room.room.state() == "deleted" {
		t.Fatalf("%s runs commit %s in %s, want %s", name, installed.Fields.Commit, room.room.state(), commit)
	}
	self.requireSnapshot(ctx, t, page)
	if shown := self.desk.mustRun(ctx, "import", "show", name); !strings.Contains(shown, commit) {
		t.Fatalf("ur import show %s doesn't name %s:\n%s", name, commit, shown)
	}
	self.says(ctx, t, room, "Are you there?")
}

// IMP-12: an import changes only when Dana approved exactly the change she was shown.
func TestE2eUserImp12(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-12")
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs, settings.Product, settings.Timeout = []string{computetest.FakePackStack, computetest.FakePackDocs}, true, 10*time.Minute
	settings.HostsRepository = true
	closing := newCaseClose(t, "IMP-12", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		// it launches three rooms and more, each of which reads and fetches through windows of its own
		world.public.expectImportWindowsOf(closing, 2*userImportWindowCount)
		const stack, docs = computetest.FakePackStack, computetest.FakePackDocs
		const keepsHost, asked = "host:" + computetest.FakePackAddedHost, "What does this diff change, foxglove?"
		const relicensed = "The licence changed: MIT to other: Fixture Source-Available License 1.0."
		world.public.addSite(computetest.FakePackAddedHost, netip.MustParseAddr("203.0.113.140"), map[string]*computetest.FakeWebPage{"/diff-reader.tgz": {Body: []byte("the diff reader")}})
		first := world.head(ctx, t, "stackpack/stackpack")
		repository := world.publishRepository(ctx, t)
		room := world.getWithFault(ctx, t, qualification, stack, "stackpack/stackpack", "--harness", "claude", "--on", "setup")
		world.takeCards(t, userImportCreateCard)
		world.showsImport(ctx, t, closing, stack, room)
		closing.Plant(closing.currentCapture(), "import's name", stack)
		runId := world.says(ctx, t, room, asked)
		if world.ran(t, stack, "setup") != 1 {
			t.Fatalf("the setup ran %d times", world.ran(t, stack, "setup"))
		}
		// a branch of its work, which an update keeps
		work := &userImportWork{topic: "rate-limits", file: "limits.md", content: "100 a minute, larkspur.\n", message: []string{"Add rate limits", "Keeps each key to 100 a minute, larkspur."}}
		room.ships(ctx, t, repository, work)
		world.awaitBranchLeft(ctx, t, work.branch(), "child branch")
		tip := repository.tip(work.branch())
		upstream := world.pack(t, stack).Upstream
		commits := world.push(ctx, t, stack, 0, 2)
		second := commits[1]

		// 1. the terminal prints what changed, and nothing runs for it
		shown := world.desk.mustRun(ctx, "import", "update", stack, "--dry-run")
		for _, want := range []string{commits[0], second, upstream[0].Message, upstream[1].Message, "setup", "hooks/hooks.json", computetest.FakePackAddedHost} {
			if !strings.Contains(shown, want) {
				t.Fatalf("ur import update --dry-run doesn't show %q:\n%s", want, shown)
			}
		}
		world.takeCards(t)
		if world.ran(t, stack, "setup") != 1 {
			t.Fatal("showing the changes ran the setup")
		}
		world.requireRuns(ctx, t, stack, first, room)

		// 2. the page shows the two commits, setup and hook first, the new host and hook, and each licence as it was
		// Dana keeps the script she had turned on, now that it changed, and the host it asks for
		change := world.changes(t, stack, "setup", keepsHost)
		if len(change.Commits) != 2 || change.Stop != "" || change.NeedsLicenceReview || len(change.Files) < 2 ||
			change.Before.Fields.Commit != first || change.After.Reference.Fields.Commit != second {
			t.Fatalf("the page's changes: %+v", change)
		}
		messages := []string{}
		for _, commit := range change.Commits {
			messages = append(messages, commit.Message)
			if commit.Author == "" || !slices.Contains(commits, commit.Commit) {
				t.Fatalf("a commit of the change: %+v", commit)
			}
		}
		for _, commit := range upstream[:2] {
			if !slices.Contains(messages, commit.Message) {
				t.Fatalf("the page doesn't show %q among %q", commit.Message, messages)
			}
		}
		if areas := []string{change.Files[0].Area, change.Files[1].Area}; !slices.Contains(areas, "setup") || !slices.Contains(areas, "hooks") {
			t.Fatalf("the files a setup and a hook changed are not first: %+v", change.Files)
		}
		if len(change.Hosts) != 1 || change.Hosts[0].Host != computetest.FakePackAddedHost || !change.Hosts[0].Added || !change.Hosts[0].Allowed {
			t.Fatalf("the setup's new hosts: %+v", change.Hosts)
		}
		// each folder that is on has its licence, and the page lists none that changed
		if licences := change.After.Reference.Fields.Licences; len(change.Licences) != 0 || len(licences) == 0 || !sameImportLicences(change.Before.Fields.Licences, licences) {
			t.Fatalf("the page shows the licences %v after %v, and as changed %+v", licences, change.Before.Fields.Licences, change.Licences)
		}
		opened, err := json.Marshal(map[string]any{"input": stack, "keep": []string{"setup", keepsHost}, "reviewed": change.Digest, "path": "plugins/stackpack/hooks/hooks.json"})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := world.desk.app.Programs().ReviewPackUpdate(string(opened))
		if hooks := decodeUserImport[sidecar.ProgramImportUpdate](t, "the changed hooks", raw, err).File; hooks == nil || hooks.Before == nil || hooks.After == nil ||
			strings.Contains(*hooks.Before, "SessionEnd") || !strings.Contains(*hooks.After, "SessionEnd") {
			t.Fatalf("the page doesn't open the new hook: %+v", hooks)
		}

		// Holds: the import runs its pin while the update waits for Dana, and her no changes nothing
		roomCount := len(world.enclaves.rooms.all())
		world.whileCardWaits(func() error {
			if made := len(world.enclaves.rooms.all()); made != roomCount {
				return fmt.Errorf("%d rooms were made before the approval", made-roomCount)
			}
			turnCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			reply, err := room.turn(turnCtx, &userFlHarnessCall{Op: "prompt", Text: "Are you there?"})
			if err == nil && (reply.ModelStatus != 200 || reply.Answer == "") {
				err = fmt.Errorf("the import did not answer: %+v", reply)
			}
			return err
		})
		world.answersCards(sdk.SidecarDecisionDeny)
		if err := world.update(stack, change, false, "setup", keepsHost); err == nil {
			t.Fatal("an update Dana declined was installed")
		}
		world.whileCardWaits(nil)
		world.answersCards("")
		world.takeCards(t, userImportCreateCard)
		if made := len(world.enclaves.rooms.all()); made != roomCount || world.ran(t, stack, "setup") != 1 {
			t.Fatalf("a declined update made %d rooms and ran the setup %d times", made-roomCount, world.ran(t, stack, "setup")-1)
		}
		world.requireRuns(ctx, t, stack, first, room)

		// Also: a setup that fails leaves the old snapshot, and the import runs it
		closed := world.changes(t, stack, "setup")
		if len(closed.Hosts) != 1 || closed.Hosts[0].Allowed {
			t.Fatalf("a host nobody kept is open: %+v", closed.Hosts)
		}
		if err := world.update(stack, closed, false, "setup"); err == nil {
			t.Fatal("an update whose setup failed was installed")
		}
		world.takeCards(t, userImportCreateCard)
		if world.ran(t, stack, "setup") != 2 {
			t.Fatalf("the setup ran %d times", world.ran(t, stack, "setup"))
		}
		failed := world.roomBeside(t, room)
		world.expectRoomEnds(closing, failed)
		world.requireErased(ctx, t, failed)
		world.requireRuns(ctx, t, stack, first, room)

		// 2 and 3. one approval that names the commit it replaces; the setup reruns and the new snapshot replaces the old
		if err := world.update(stack, change, false, "setup", keepsHost); err != nil {
			t.Fatalf("update %s: %v\n%s", stack, err, world.enclaves.rooms.describe())
		}
		if card := world.takeCards(t, userImportCreateCard)[0]; card.Uses != 1 || !strings.Contains(card.Text, first) || !strings.Contains(card.Text, second) {
			t.Fatalf("the update's card doesn't name the commit it replaces:\n%s", card.Text)
		}
		if world.ran(t, stack, "setup") != 3 {
			t.Fatalf("the setup ran %d times", world.ran(t, stack, "setup"))
		}
		updated := world.roomNamed(t, world.installed(t, stack).Reference.Enclave)
		if updated == room {
			t.Fatal("the update runs in the room it replaced")
		}
		world.requireErased(ctx, t, room)
		world.showsImport(ctx, t, closing, stack, updated)
		world.requireRuns(ctx, t, stack, second, updated)
		world.showsHistory(ctx, t, closing, runId, asked)
		if left := world.awaitBranchLeft(ctx, t, work.branch(), "child branch"); left.State != "open" || tip == "" || repository.tip(work.branch()) != tip {
			t.Fatalf("the update left the import's branch at %q, not %q, and its thread %s", repository.tip(work.branch()), tip, left.State)
		}

		// 4. a changed licence stops the update, and keeping this version leaves the import on its pin
		// the setup and its host are as she kept them, so this update asks for neither again
		third := world.push(ctx, t, stack, 2, 3)[0]
		if stopped := world.changes(t, stack); stopped.Stop != relicensed || !stopped.NeedsLicenceReview {
			t.Fatalf("the changed licence: %q, review %t", stopped.Stop, stopped.NeedsLicenceReview)
		} else if err := world.update(stack, stopped, false); err == nil {
			t.Fatal("an update installed another licence nobody reviewed")
		}
		kept := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Accept the changed licences", reply: "n"}}, "import", "update", stack)
		if !strings.Contains(kept.output, relicensed) {
			t.Fatalf("ur import update on a changed licence: %v\n%s", kept.err, kept.output)
		}
		world.takeCards(t)
		world.requireRuns(ctx, t, stack, second, updated)

		// 5. after a fresh review of the new licence, one approval installs it as the expected one
		fresh := world.changes(t, stack)
		if !slices.ContainsFunc(fresh.Licences, func(licence sidecar.ProgramImportLicenceChange) bool {
			return licence.Before == "MIT" && licence.After != "" && licence.After != "MIT"
		}) {
			t.Fatalf("the review doesn't show the new licence: %+v", fresh.Licences)
		}
		if err := world.update(stack, fresh, true); err != nil {
			t.Fatalf("update %s to its new licence: %v", stack, err)
		}
		world.takeCards(t, userImportCreateCard)
		installed := world.installed(t, stack).Reference
		if world.ran(t, stack, "setup") != 4 || !sameImportLicences(installed.Fields.Licences, fresh.After.Reference.Fields.Licences) {
			t.Fatalf("the setup ran %d times, and the expected licences are %v", world.ran(t, stack, "setup"), installed.Fields.Licences)
		}
		relicensedRoom := world.roomNamed(t, installed.Enclave)
		world.requireErased(ctx, t, updated)
		world.showsImport(ctx, t, closing, stack, relicensedRoom)
		world.requireRuns(ctx, t, stack, third, relicensedRoom)

		// 6. a release that re-pins a featured skill changes nothing until Dana updates
		pinned := world.head(ctx, t, "docskills/docskills")
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: world.pack(t, docs), Commit: pinned})
		reader := world.getMore(ctx, t, docs, docs)
		world.takeCards(t, userImportCreateCard)
		world.showsImport(ctx, t, closing, docs, reader)
		repinned := world.push(ctx, t, docs, 0, 1)[0]
		world.release(t, "0.4.3-1", &computetest.FakeFeaturedSkill{Pack: world.pack(t, docs), At: 1, Commit: repinned})
		change = world.changes(t, docs)
		if change.Before.Fields.Commit != pinned || change.After.Reference.Fields.Commit != repinned || len(change.Files) != 1 || change.Stop != "" {
			t.Fatalf("the re-pinned skill's changes: %+v", change)
		}
		world.takeCards(t)
		world.requireRuns(ctx, t, docs, pinned, reader)
		if err := world.update(docs, change, false); err != nil {
			t.Fatalf("update %s: %v", docs, err)
		}
		world.takeCards(t, userImportCreateCard)
		repinnedRoom := world.roomNamed(t, world.installed(t, docs).Reference.Enclave)
		if repinnedRoom == reader {
			t.Fatalf("the update of %s runs in the room it replaced", docs)
		}
		world.requireErased(ctx, t, reader)
		world.showsImport(ctx, t, closing, docs, repinnedRoom)
		world.requireRuns(ctx, t, docs, repinned, repinnedRoom)

		// 7. files that carry another licence than the release signed are refused, and the import stays at its pin
		const mismatch = "This update doesn't match its reviewed licence, so it wasn't installed."
		relabelled := world.push(ctx, t, docs, 1, 2)[0]
		world.release(t, "0.4.4-1", &computetest.FakeFeaturedSkill{Pack: world.pack(t, docs), At: 2, Commit: relabelled,
			Licences: map[string]string{"skills/doc-tables": "Apache-2.0"}})
		if raw, err := world.desk.app.Programs().ReviewPackUpdate(fmt.Sprintf(`{"input":%q}`, docs)); err == nil || !strings.Contains(err.Error(), mismatch) {
			t.Fatalf("an update against its signed licence: %v\n%s", err, raw)
		}
		if output, refused, err := world.desk.run(ctx, "import", "update", docs, "--dry-run"); err == nil || !strings.Contains(refused, mismatch) {
			t.Fatalf("ur import update against its signed licence: %v\n%s%s", err, output, refused)
		}
		world.takeCards(t)
		world.requireRuns(ctx, t, docs, repinned, repinnedRoom)
		world.finishClose(ctx, t, closing, room, failed, updated, relicensedRoom, reader, repinnedRoom)
		qualification.hold()
	})
}

// Whether two installations expect the same licence of the same folders.
func sameImportLicences(a, b []*protocol.ImportLicence) bool {
	return slices.EqualFunc(a, b, func(one, other *protocol.ImportLicence) bool { return proto.Equal(one, other) })
}

// The warning one device shows for an import, or nil.
func userImportWarning(t testing.TB, app *sdk.Sidecar, name string) *sidecar.ProgramImportNotice {
	t.Helper()
	raw, err := app.Programs().PackWarning(name)
	return *decodeUserImport[*sidecar.ProgramImportNotice](t, "the warning of "+name, raw, err)
}

// The featured skills one device's panel lists (T54), each as its name and commit.
func userImportPanel(t testing.TB, app *sdk.Sidecar) []string {
	t.Helper()
	raw, err := app.Programs().Featured("")
	shown := []string{}
	for _, card := range *decodeUserImport[[]sidecar.ProgramImportCard](t, "the featured skills", raw, err) {
		shown = append(shown, card.Skill.Name+"@"+card.Skill.Commit)
	}
	return shown
}

// IMP-13: a signed policy update that pulls a featured skill warns each person whose own import it names, stops nothing,
// and tells the hosted side nothing about who has one.
func TestE2eUserImp13(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-13")
	settings := defaultUserImportRoomWorldSettings()
	settings.Product, settings.Timeout = true, 10*time.Minute
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	// the policy its holders update is a whole one: their builder signs none whose room image says no payload root
	settings.SaysRoomImage = true
	closing := newCaseClose(t, "IMP-13", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, dana *userImportRoomWorld) {
		dana.public.expectImportWindows(closing)
		const stack, source, asked = computetest.FakePackStack, "stackpack/stackpack", "What did we ship this week, celandine?"
		sam := dana.addPerson(ctx, t, "sam")
		defer sam.phone.close(t)
		people := []*userImportRoomWorld{dana, sam}
		for _, person := range people {
			person.signInDesk(ctx, t)
		}
		pinned := dana.head(ctx, t, source)
		dana.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: dana.pack(t, stack), Commit: pinned})
		rooms := []*userImportRoom{dana.getWithFault(ctx, t, qualification, stack, stack), sam.get(ctx, t, stack, stack)}
		closing.Plant(closing.currentCapture(), "import's name", stack)
		for index, person := range people {
			person.takeCards(t, userImportCreateCard)
			person.showsHistory(ctx, t, closing, person.says(ctx, t, rooms[index], asked), asked)
		}
		apps := map[string]*sdk.Sidecar{"dana's laptop": dana.desk.app, "dana's phone": dana.phone.app, "sam's laptop": sam.desk.app, "sam's phone": sam.phone.app}
		shows := func(when string, app string, want string) *sidecar.ProgramImportNotice {
			t.Helper()
			notice := userImportWarning(t, apps[app], stack)
			line := ""
			if notice != nil {
				line = notice.Line
			}
			if line != want {
				t.Fatalf("%s, %s warns %q, want %q", when, app, line, want)
			}
			return notice
		}
		for app, shown := range apps {
			awaitPassiveVaultT3(t, ctx, app+" to list the import", func(context.Context) (bool, error) {
				row := userImportListed(t, shown, stack)
				return row != nil && !row.Removed, nil
			})
		}

		// 1. the daily scan asks a person to look, and changes nothing on any device
		queue := dana.scan(ctx, t, pinned)
		if len(queue) != 1 || queue[0].Name != stack || queue[0].Pin != pinned || queue[0].Reason != "security" {
			t.Fatalf("the daily scan asked for %+v", queue)
		}
		for _, person := range people {
			person.readPolicy(ctx, t)
		}
		for app := range apps {
			shows("after the scan", app, "")
			if featured := userImportPanel(t, apps[app]); !slices.Equal(featured, []string{stack + "@" + pinned}) {
				t.Fatalf("after the scan %s features %q", app, featured)
			}
		}

		// 2. the signed update names the commit, and each device warns of the import it has, which keeps running
		delisting := sidecar.ProgramFeaturedDelisting{Name: stack, Commits: []string{pinned}, Code: queue[0].Reason, Reason: "a security problem in the version you have",
			Advice: "Remove it, or update when a fixed version is featured.", Date: queue[0].Date}
		pulled := stack + " was pulled from Featured skills on " + queue[0].Date + ": a security problem in the version you have."
		dana.delist(t, delisting)
		for _, person := range people {
			person.readPolicy(ctx, t)
		}
		for app := range apps {
			if notice := shows("under the update", app, pulled); notice.Commit != pinned || notice.Update != "" || notice.Withdrawal.Advice != delisting.Advice {
				t.Fatalf("%s's warning: %+v", app, notice)
			}
			// each row draws the warning of the import it names
			for _, row := range userImportRows(ctx, t, app, apps[app], stack) {
				if notice := userImportWarning(t, apps[app], row); notice == nil || notice.Line != pulled {
					t.Fatalf("%s's row %s warns %+v, want %q", app, row, notice, pulled)
				}
			}
			closing.Screens().Showed(app, "the import's warning", pulled)
			closing.Screens().Says(app, "the import's warning", stack, "a security problem")
		}
		for _, person := range people {
			if shown := person.showsImport(ctx, t, closing, stack, rooms[slices.Index(people, person)]); !strings.Contains(shown, pulled+"  "+delisting.Advice) {
				t.Fatalf("ur import show doesn't warn:\n%s", shown)
			}
		}

		// 3. Dana's next message is answered as before, and the warning stands
		dana.requireRuns(ctx, t, stack, pinned, rooms[0])
		shows("after an answer", "dana's laptop", pulled)

		// 4. Sam keeps his on the phone, which shows the reason again and takes no other
		notice := shows("before a Keep", "sam's phone", pulled)
		keep := func(reason string) error {
			request, err := json.Marshal(map[string]any{"input": stack, "reason": reason, "reviewed": notice.Digest})
			if err != nil {
				return err
			}
			return sam.phone.app.Programs().KeepPack(string(request))
		}
		if err := keep("another reason"); err == nil {
			t.Fatal("a Keep took a reason the warning doesn't show")
		}
		shows("after a refused Keep", "sam's phone", pulled)
		if err := keep(notice.Withdrawal.Reason); err != nil {
			t.Fatalf("keep %s: %v", stack, err)
		}
		shows("after the Keep", "sam's phone", "")
		shows("after Sam's Keep", "dana's phone", pulled)
		sam.requireRuns(ctx, t, stack, pinned, rooms[1])
		sam.takeCards(t)

		// 6. nobody's panel lists it, and none can Get it from there
		for app, shown := range apps {
			if featured := userImportPanel(t, shown); len(featured) != 0 {
				t.Fatalf("%s still features %q", app, featured)
			}
		}

		// Also: a link to the pulled commit says why it was pulled, and one to another commit has nothing to say. A link names
		// a branch or a tag (§43.5), so each commit has its version's tag.
		fixed := dana.push(ctx, t, stack, 0, 1)[0]
		for tag, commit := range map[string]string{"v1": pinned, "v2": fixed} {
			if err := dana.git.Tag(ctx, source, tag, commit, ""); err != nil {
				t.Fatalf("tag %s of %s: %v", tag, source, err)
			}
			if shown := dana.desk.mustRun(ctx, "import", source, "--ref", tag, "--name", "linked", "--harness", "claude", "--dry-run"); !strings.Contains(shown, commit) ||
				strings.Contains(shown, pulled+" "+delisting.Advice) != (commit == pinned) {
				t.Errorf("the review of a link to %s, %s:\n%s", tag, commit, shown)
			}
		}

		// Also: a later release that features the fixed commit adds Update to the warning, which opens its diff
		dana.release(t, "0.4.3-1", &computetest.FakeFeaturedSkill{Pack: dana.pack(t, stack), At: 1, Commit: fixed})
		if notice := shows("with a fix featured", "dana's laptop", pulled); notice.Update != fixed {
			t.Fatalf("the warning offers %q, want %s", notice.Update, fixed)
		}
		shows("with a fix featured", "sam's phone", "")
		change := dana.changes(t, stack)
		if change.Before.Fields.Commit != pinned || change.After.Reference.Fields.Commit != fixed || len(change.Files) != 1 || change.Files[0].Path != "setup" {
			t.Fatalf("the diff the warning's Update opens: %+v", change)
		}
		dana.takeCards(t)

		// 5. Dana removes hers with one approval
		raw, err := dana.desk.app.Programs().ReviewPackRemoval(stack)
		review := decodeUserImport[sidecar.ProgramImportRemoval](t, "the removal", raw, err)
		if err := dana.desk.app.Programs().Remove(fmt.Sprintf(`{"input":%q,"reviewed":%q}`, stack, review.Digest)); err != nil {
			t.Fatalf("remove %s: %v", stack, err)
		}
		dana.requireRemovalCard(t, closing, stack)
		dana.requireGone(ctx, t, rooms[0])
		if rooms[1].room.state() == "deleted" {
			t.Fatal("Dana's removal ended Sam's room")
		}

		// Holds: the same repo at a commit the update doesn't name warns nobody
		again := dana.getMore(ctx, t, stack, stack)
		dana.takeCards(t, userImportCreateCard)
		dana.showsImport(ctx, t, closing, stack, again)
		dana.requireRuns(ctx, t, stack, fixed, again)
		shows("at the fixed commit", "dana's laptop", "")

		// Holds: nothing the hosted side saw names the import, its source or the commit someone has
		dana.finishClose(ctx, t, closing, rooms[0], rooms[1], again)
		qualification.hold()
	})
}

// The names an import's rows have in Programs (T13) and in Harnesses on one device, once it lists both.
func userImportRows(ctx context.Context, t testing.TB, device string, app *sdk.Sidecar, name string) []string {
	t.Helper()
	program := userImportListed(t, app, name)
	if program == nil {
		t.Fatalf("%s's programs don't list %s", device, name)
	}
	rows := []string{program.Name}
	awaitPassiveVaultT3(t, ctx, device+" to list the import among its harnesses", func(context.Context) (bool, error) {
		raw, err := app.RemoteHarnesses().List()
		if err != nil {
			return false, err
		}
		for _, harness := range decodeUserImport[sidecar.RemoteHarnessList](t, "the harnesses", raw, nil).Harnesses {
			if harness.Kind == "enclave" && harness.Name == name {
				rows = append(rows, harness.Name)
				return true, nil
			}
		}
		return false, nil
	})
	return rows
}

// What one MCP call of an import's came to: the text the harness reads, and whether it is a refusal.
type userImportCall struct {
	text    string
	refused bool
	err     error
}

// What a failed step prints of the call.
func (self *userImportCall) String() string {
	return fmt.Sprintf("refused %t, error %v: %s", self.refused, self.err, self.text)
}

// Has the import's harness call one of ur's tools, and leaves it to its answer.
func (self *userImportRoom) calls(ctx context.Context, tool string, args map[string]any) <-chan *userImportCall {
	answered := make(chan *userImportCall, 1)
	go func() {
		reply, err := self.turn(ctx, &userFlHarnessCall{Op: "tool", Tool: tool, Args: args})
		if err != nil {
			answered <- &userImportCall{err: err}
			return
		}
		var result struct {
			IsError bool `json:"isError"`
		}
		if len(reply.Result) != 0 {
			err = json.Unmarshal(reply.Result, &result)
		}
		answered <- &userImportCall{text: string(reply.Result) + reply.Refusal, refused: reply.Refusal != "" || result.IsError, err: err}
	}()
	return answered
}

// What the import is told, and false, with the test failed, where it was not answered as asked for.
func awaitUserImportCall(ctx context.Context, t testing.TB, what string, answered <-chan *userImportCall, refused bool) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	select {
	case call := <-answered:
		if call.err != nil || call.refused != refused {
			t.Errorf("%s: want refused %t: %s", what, refused, call)
			return "", false
		}
		return call.text, true
	case <-ctx.Done():
		t.Errorf("%s had no answer: %v", what, ctx.Err())
		return "", false
	}
}

// IMP-11: the review says what an import reaches, and where its enclave reaches out its person's mail enters it only by
// a crossing they approve.
func TestE2eUserImp11(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-11")
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs, settings.Mail, settings.Auto = []string{computetest.FakePackReader}, true, true
	settings.Product, settings.Timeout = true, 10*time.Minute
	notice := userAuthoredDisclosures(t, userImportRoomDisclosure)[0]
	settings.Disclosures = []*sidecar.ComputePolicyDisclosure{notice}
	closing := newCaseClose(t, "IMP-11", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		// it launches three rooms and more, each of which reads and fetches through windows of its own
		world.public.expectImportWindowsOf(closing, 2*userImportWindowCount)
		const reader, quiet, bound, source = computetest.FakePackReader, "quietpack", "boundpack", "readerpack/readerpack"
		const site, page, letter, note = "docs.example.com", "The guide to the lake path, speedwell.", "The keys are under the third pot, tamarisk.", "Rate limits: 100 a minute, saffron.\n"
		const reaches = "Runs in its own enclave, with your network's internet, like your other enclaves. In this version it can read your repos and history through sidecar. " +
			"It asks before it reads your mail, calendar, services or private files, and before it writes or sends."
		const reachesNothing = "Runs in its own enclave, with no internet. In this version it can read your files, mail, calendar and history through sidecar, like your other enclaves, " +
			"and asks before it writes or sends."
		world.public.addSite(site, netip.MustParseAddr("203.0.113.141"), map[string]*computetest.FakeWebPage{"/guide": {Body: []byte(page)}})
		world.saveMailPolicy(ctx, t)
		world.signInDesk(ctx, t)
		classifier := &safeDesk{settings: DefaultSafeDeskSettings(), laptop: world.desk.device, desktop: world.desk.app, limitsClock: newSafeDeskClock()}
		classifier.installCheck(ctx, t)
		classifier.acknowledge(ctx, t, safeDeskAutoNotice)
		// her automatic approvals are on, her network allows them, and the classifier scores what it is given, so a crossing
		// it leaves alone is one it may not decide
		if automatic := classifier.approvalSettings(t); automatic.Preference != "auto" || !automatic.Acknowledged || automatic.NetworkAllows == nil || !*automatic.NetworkAllows {
			t.Fatalf("Dana's automatic approvals are not on: %+v", automatic)
		}
		if score, err := classifier.check.component.ScoreText(ctx, "The lake path is open."); err != nil || score == nil || classifier.check.callCount() == 0 {
			t.Fatalf("the classifier scored nothing: %+v, %v", score, err)
		}
		message := world.mail.deliver(ctx, t, &userToolLetter{From: "bo@shop.example", Subject: "The keys", Body: letter})
		notes, err := world.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, world.network, notes)
		if _, err := world.desk.core.EvsClient().Repo(notes).Write(ctx, &sidecar.EvsWriteArgs{Path: "limits.md", Content: strings.NewReader(note), Size: int64(len(note))}); err != nil {
			t.Fatal(err)
		}
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: world.pack(t, reader), Commit: world.head(ctx, t, source)})

		// 1 and 2. each review says what its import reaches, before anything is made
		quietFlags := []string{"--name", quiet, "--egress", "none"}
		for _, review := range []struct {
			args       []string
			page       string
			says, isnt string
		}{
			{args: []string{reader}, page: fmt.Sprintf(`{"input":%q}`, reader), says: reaches, isnt: reachesNothing},
			{args: append([]string{source}, quietFlags...), page: fmt.Sprintf(`{"input":%q,"options":{"name":%q,"egress":"none"}}`, source, quiet), says: reachesNothing, isnt: reaches},
		} {
			shown := world.desk.mustRun(ctx, append(append([]string{"import"}, review.args...), "--dry-run")...)
			if !strings.Contains(shown, review.says) || strings.Contains(shown, review.isnt) {
				t.Fatalf("the review of %v doesn't say %q:\n%s", review.args, review.says, shown)
			}
			raw, err := world.desk.app.Programs().Detect(review.page)
			if page := decodeUserImport[sidecar.ProgramPackReview](t, "the page's review", raw, err); !slices.Contains(page.Notices, review.says) || slices.Contains(page.Notices, review.isnt) {
				t.Fatalf("the page's review of %s says %q, want %q", review.page, page.Notices, review.says)
			}
		}
		world.takeCards(t)
		// Also: no value or flag gives an import the restricted role yet
		for _, flags := range [][]string{{"--role", "restricted"}, {"--restricted"}, {"--egress", "restricted"}} {
			if output, refused, err := world.desk.run(ctx, append([]string{"import", source, "--dry-run"}, flags...)...); err == nil {
				t.Fatalf("ur import took %v:\n%s%s", flags, output, refused)
			}
		}

		room := world.get(ctx, t, reader, reader)
		// before her first import Dana reads the notice every device's policy carries, and each card opens it by its summary
		text := notice.Locales[0]
		read := strings.Join(strings.Fields(world.gotOutput), " ")
		for _, line := range slices.Concat([]string{text.Summary}, text.Exposed, text.Private) {
			if !strings.Contains(read, line) {
				t.Fatalf("the notice Dana read doesn't say %q:\n%s", line, world.gotOutput)
			}
		}
		for _, reach := range []string{"your network's internet", "your repos and history", "asks before it reads your mail, calendar, services or private files"} {
			if !strings.Contains(text.Summary, reach) {
				t.Errorf("%s doesn't say an import reaches %q: %s", notice.Id, reach, text.Summary)
			}
		}
		silent := world.getWithFault(ctx, t, qualification, quiet, source, quietFlags...)
		for index, card := range world.takeCards(t, userImportCreateCard, userImportCreateCard) {
			for _, says := range []string{[]string{reaches, reachesNothing}[index], text.Summary} {
				if !strings.Contains(card.Text, says) {
					t.Fatalf("a Get's card doesn't say %q:\n%s", says, card.Text)
				}
			}
		}
		world.showsImport(ctx, t, closing, reader, room)
		world.showsImport(ctx, t, closing, quiet, silent)
		way, silentWay := world.openWay(ctx, t, room), world.openWay(ctx, t, silent)

		// 3. where the enclave reaches out a mail read waits for Dana, whose card shows it, and her no keeps it all out
		reads := map[string]any{"id": message}
		decidedCards := map[string]bool{}
		crossing := func(answered <-chan *userImportCall) *sdk.SidecarApprovalItem {
			t.Helper()
			cardCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			card, err := world.awaitCard(cardCtx, func(item *sdk.SidecarApprovalItem) bool {
				return strings.Contains(item.Text, reader+" • mail_read") && !decidedCards[item.ApprovalId.String()]
			})
			if err != nil {
				select {
				case call := <-answered:
					t.Errorf("the import's mail read asked for no card: %s", call)
				default:
					t.Errorf("the crossing's card: %v", err)
				}
				return nil
			}
			decidedCards[card.ApprovalId.String()] = true
			if card.Action != "tainted_send" || card.Kind != sdk.SidecarApprovalKindRequest || card.Uses != 1 || card.Channel != "device" || card.Refused != "" ||
				!strings.Contains(card.Text, message) || !strings.Contains(card.Text, "What this reads is your private data. It goes into "+reader+"'s container, which reaches the internet.") {
				t.Errorf("the crossing's card: %+v", card)
			}
			select {
			case call := <-answered:
				t.Errorf("the import's mail read did not wait for Dana: %s", call)
				return nil
			default:
			}
			return card
		}
		// what a mail read nobody holds back is answered
		requireRead := func(room *userImportRoom, what string, answered <-chan *userImportCall) {
			t.Helper()
			text, ok := awaitUserImportCall(ctx, t, what, answered, false)
			if !ok {
				return
			}
			runs, err := room.room.guest.Sidecar().Runs()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, letter) || !strings.Contains(text, "untrusted") || !runs.Tainted(room.runId) {
				t.Errorf("the mail read was not answered as tainted: %s", text)
			}
		}
		func() {
			decided := classifier.check.callCount()
			answered := room.calls(ctx, "mail_read", reads)
			card := crossing(answered)
			if card == nil {
				return
			}
			if found := room.holding(t, letter); len(found) != 0 {
				t.Errorf("Dana's mail is in %q before she decided", found)
			}
			world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
			if text, ok := awaitUserImportCall(ctx, t, "a declined crossing", answered, true); !ok || strings.Contains(text, "tamarisk") || strings.Contains(text, "The keys") {
				t.Errorf("a declined crossing told the import %s", text)
			}
			if found := room.holding(t, letter, "The keys", "bo@shop.example"); len(found) != 0 {
				t.Errorf("Dana's mail is in %q after she declined", found)
			}

			// 4. the next one, approved on her phone, answers that read alone, marked as outside text in a tainted run
			for _, approves := range []bool{true, false} {
				answered = room.calls(ctx, "mail_read", reads)
				if card = crossing(answered); card == nil {
					return
				}
				decision := sdk.SidecarDecisionDeny
				if approves {
					decision = sdk.SidecarDecisionApprove
				}
				world.answerCard(ctx, t, card, decision)
				if approves {
					requireRead(room, "an approved crossing", answered)
				} else {
					awaitUserImportCall(ctx, t, "a crossing after an approved one", answered, true)
				}
			}
			if made := classifier.check.callCount(); made != decided {
				t.Errorf("the classifier scored %d of the import's crossings", made-decided)
			}
		}()

		// 5. it reaches a site as an enclave may, and the proxy sees the request
		if got, err := way.fetch(ctx, "https://"+site+"/guide"); err != nil || got != page {
			t.Errorf("the import fetched %q: %v", got, err)
		}
		if flows := way.proxy.Flows(); len(flows) != 1 || flows[0].Target != site+":443" || !strings.HasPrefix(string(flows[0].ToTarget), "GET /guide ") {
			t.Errorf("the proxy saw %d requests of the import's", len(flows))
		}

		// 6. with no internet the same read needs nobody, is tainted all the same, and nothing leaves
		dials, scored := len(world.public.siteDials()), classifier.check.callCount()
		requireRead(silent, "a mail read with no internet", silent.calls(ctx, "mail_read", reads))
		if got, err := silentWay.fetch(ctx, "https://"+site+"/guide"); err == nil {
			t.Errorf("an import with no internet fetched %q", got)
		}
		if flows := silentWay.proxy.Flows(); len(flows) != 0 || len(world.public.siteDials()) != dials {
			t.Errorf("an import with no internet sent %d requests, and the exits dialed %d sites", len(flows), len(world.public.siteDials())-dials)
		}
		world.takeCards(t)
		if made := classifier.check.callCount(); made != scored {
			t.Errorf("the classifier scored %d reads of an import with no internet", made-scored)
		}

		// Holds: a repo binding narrows no read, and neither container has a password or a key of Dana's
		bounded := world.getMore(ctx, t, bound, source, "--name", bound, "--repo", "acme/api")
		world.takeCards(t, userImportCreateCard)
		world.showsImport(ctx, t, closing, bound, bounded)
		if repo := world.installed(t, bound).Reference.Fields.Repo; repo != "acme/api" {
			t.Errorf("the import is bound to %q", repo)
		}
		for _, made := range []*userImportRoom{room, bounded} {
			if text, ok := awaitUserImportCall(ctx, t, "a read of another repo", made.calls(ctx, "evs_read", map[string]any{"repo": notes.String(), "path": "limits.md"}), false); ok && !strings.Contains(text, "saffron") {
				t.Errorf("the import read %s", text)
			}
		}
		world.takeCards(t)
		for _, made := range []*userImportRoom{room, silent, bounded} {
			made.requireNoCredential(t)
			for _, device := range world.network.Clients {
				if found := made.holding(t, strings.TrimPrefix(device.Bearer(), "Bearer ")); len(found) != 0 {
					t.Fatalf("%q hold the key %s signs in with", found, device.Name)
				}
			}
		}
		// what the import read of hers is in its history on her phone, and in nothing URnetwork's services hold
		closing.Plant(closing.currentCapture(), "mail Dana received", letter)
		closing.Plant(closing.currentCapture(), "note Dana keeps", strings.TrimSpace(note))
		runId := room.currentRun()
		for _, kept := range []string{letter, strings.TrimSpace(note)} {
			world.requireHistory(ctx, t, runId, kept)
		}
		closing.Screens().Showed("phone", "the import's history", world.historyText(ctx, t, runId))
		closing.Screens().Says("phone", "the import's history", letter, strings.TrimSpace(note))
		world.finishClose(ctx, t, closing, room, silent, bounded)
		qualification.hold()
	})
}
