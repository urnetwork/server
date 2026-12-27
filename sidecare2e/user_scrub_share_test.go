//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-4, SCRUB-5 and SCRUB-12 across Dana's devices (DESIGN-COMPUTE §37.6, §37.9 and §37.11): what she decides on one
// of them holds on each, and what she redacts leaves her history on every device that keeps it, which her list says
// device by device. Each device runs its record's own component, as `ur daemon` and the app do.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long a decision may take to reach every device, with each device's own rewrite or purge behind it.
const userRedactShareWait = 90 * time.Second

// A device's log, which also prints why its pass over the vault did not finish, each time the reason changes: the list
// shows such a redaction as pending and names no reason.
type userRedactLog struct {
	sidecar.Logger
	stateLock sync.Mutex
	last      string
}

// Prints each new line about redaction for the case to read.
func (self *userRedactLog) Infof(format string, args ...any) {
	self.Logger.Infof(format, args...)
	if !strings.HasPrefix(format, "[redaction]") {
		return
	}
	line := fmt.Sprintf(format, args...)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if line != self.last {
		self.last = line
		fmt.Fprintf(os.Stderr, "%p %s\n", self, line)
	}
}

// The pass gives its reason at the first level alone.
func (self *userRedactLog) V(level int32) sidecar.Verbose {
	if level == 1 {
		return userRedactVerbose{Verbose: self.Logger.V(level)}
	}
	return self.Logger.V(level)
}

// The level the pass gives its reason at, which is on whatever the log is set to.
type userRedactVerbose struct{ sidecar.Verbose }

// Every level is logged.
func (self userRedactVerbose) Enabled() bool { return true }

// Has a device look at the vault again within seconds where no push woke it, in place of the product's minutes.
func userRedactSharing(settings *sidecar.SidecarSettings) {
	if _, ok := settings.Log.(*userRedactLog); !ok {
		log := settings.Log
		if log == nil {
			log = sidecar.NewNoopLogger()
		}
		settings.Log = &userRedactLog{Logger: log}
	}
	ingest, scrub := *settings.Ingest, sidecar.DefaultScrubSettings()
	scrub.ShareInterval, scrub.ShareRetryTimeout = 2*time.Second, time.Second
	ingest.Scrub, settings.Ingest = scrub, &ingest
}

// Runs the record's component on a computer of Dana's, which shares her list and takes what her other devices decided,
// and answers the app over its daemon.
func shareUserRedact(t testing.TB, machine *userParMachine) *sdk.Sidecar {
	t.Helper()
	if _, err := machine.core.AddComponent(sidecar.NewRecordComponent(machine.writer)); err != nil {
		t.Fatalf("run the record's component: %v", err)
	}
	return serveUserRedact(t, machine)
}

// Dana answers for one value in an app.
func userRedactDecides(t testing.TB, app *sdk.Sidecar, entryId, answer string) *sidecar.RedactionDecided {
	t.Helper()
	encoded, err := json.Marshal([]*sidecar.RedactionDecision{{EntryId: entryId, Answer: answer}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.Redactions().Decide(string(encoded))
	return userReviewJson[sidecar.RedactionDecided](t, raw, err)
}

// The one value the list asks about.
func userRedactAsked(t testing.TB, app *sdk.Sidecar) *sidecar.RedactionEntry {
	t.Helper()
	listed, encoded := userRedactList(t, app)
	open := userRedactOpen(listed)
	if len(open) != 1 || len(open[0].EntryIds) != 1 {
		t.Fatalf("the list asks %d questions, want one of one value: %s", len(open), encoded)
	}
	return userRedactEntry(listed, open[0].EntryIds[0])
}

// The entry of that id, nil without one.
func userRedactEntry(listed *sidecar.RedactionListView, entryId string) *sidecar.RedactionEntry {
	index := slices.IndexFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool { return entry.Id == entryId })
	if index < 0 {
		return nil
	}
	return listed.Entries[index]
}

// Waits until the list an app shows satisfies done.
func awaitUserRedactList(ctx context.Context, t testing.TB, app *sdk.Sidecar, what string, done func(listed *sidecar.RedactionListView) bool) *sidecar.RedactionListView {
	t.Helper()
	var listed *sidecar.RedactionListView
	encoded := ""
	defer func() {
		if t.Failed() {
			t.Logf("waited for %s; the list last read %s", what, encoded)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, userRedactShareWait, what, func(context.Context) (bool, error) {
		listed, encoded = userRedactList(t, app)
		return done(listed), nil
	})
	return listed
}

// What every device says once a value is gone from placeCount entries on all deviceCount devices.
func userRedactDone(placeCount, deviceCount int) string {
	noun := "places"
	if placeCount == 1 {
		noun = "place"
	}
	return fmt.Sprintf("Redacted from %d %s on %d devices", placeCount, noun, deviceCount)
}

// Waits until an app says text of how far one value's redaction came, and answers what it says.
func awaitUserRedactProgress(ctx context.Context, t testing.TB, app *sdk.Sidecar, where, entryId string, done func(progress *sidecar.RedactionProgress) bool) *sidecar.RedactionProgress {
	t.Helper()
	return awaitUserRedactList(ctx, t, app, "how far the redaction came, on "+where, func(listed *sidecar.RedactionListView) bool {
		progress := listed.Progress[entryId]
		return progress != nil && done(progress)
	}).Progress[entryId]
}

// Whether a redaction waits for exactly the devices of names.
func userRedactWaits(names ...string) func(progress *sidecar.RedactionProgress) bool {
	return func(progress *sidecar.RedactionProgress) bool {
		waiting := []string{}
		for _, holder := range progress.WaitingFor {
			waiting = append(waiting, holder.Name)
		}
		slices.Sort(waiting)
		return !progress.Done && slices.Equal(waiting, slices.Sorted(slices.Values(names)))
	}
}

// Every entry of the vault with its body opened, but for the redaction's own: what they hold no reader shows, and it goes
// to the list or shows as the body of the entry it replaces.
func userRedactEntries(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, vaultId sidecar.Id) []*userScrubEntry {
	t.Helper()
	kinds := []sidecar.RecordKind{}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the vault: %v", err)
	}
	for _, entry := range reader.Entries(vaultId) {
		switch kind := entry.Kind(); kind {
		case sidecar.RecordKindRedaction, sidecar.RecordKindRedacted, sidecar.RecordKindRedactionConfirm:
			if len(entry.BodyBytes()) != 0 {
				t.Errorf("a %s shows its body to a reader of the vault", kind)
			}
		default:
			if !slices.Contains(kinds, kind) {
				kinds = append(kinds, kind)
			}
		}
	}
	return userScrubEntries(ctx, t, reader, vaultId, kinds...)
}

// The signed bytes of every entry of the vault that holds the value, by the entry's id, as record's device reads them.
func (self *userRedactForms) held(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id) map[sidecar.Id][]byte {
	t.Helper()
	signed, kinds := map[sidecar.Id][]byte{}, []string{}
	for _, entry := range userRedactEntries(ctx, t, record.Reader(), vaultId) {
		if len(self.in(string(entry.Opened))) != 0 {
			signed[entry.EntryId] = bytes.Clone(entry.SignedBytes)
			kinds = append(kinds, entry.Kind().String())
		}
	}
	t.Logf("%d entries of the vault hold the value: %s", len(kinds), strings.Join(kinds, ", "))
	return signed
}

// Each entry of signed reads as its replacement on record's device, with the marker, under the header its writer signed,
// and an erasure of the redaction's reason ended each. No hash of a file as it was read stays in what replaced it.
func (self *userRedactForms) checkReplaced(ctx context.Context, t testing.TB, where string, record *sidecar.SidecarRecord, vaultId sidecar.Id,
	signed map[sidecar.Id][]byte, marker string, files ...string) {
	t.Helper()
	source := sidecar.RecordSourceApprover
	if self.ruled {
		source = sidecar.RecordSourceObserved
	}
	erased, found := map[sidecar.Id]bool{}, 0
	for _, entry := range userRedactEntries(ctx, t, record.Reader(), vaultId) {
		if held := self.in(string(entry.Opened)); len(held) != 0 {
			t.Errorf("a %s on %s still holds the value %v", entry.Kind(), where, held)
		}
		if entry.Kind() == sidecar.RecordKindErasure {
			body := &protocol.ErasureBody{}
			if err := proto.Unmarshal(entry.Opened, body); err != nil {
				t.Fatalf("read an erasure on %s: %v", where, err)
			}
			if sidecar.RecordErasureReason(body.GetReason()) != sidecar.RecordErasureReasonRedaction {
				t.Errorf("an erasure of reason %d on %s", body.GetReason(), where)
			}
			for _, entryId := range body.GetEntryIds() {
				id, err := sidecar.IdFromBytes(entryId)
				if err != nil {
					t.Fatal(err)
				}
				erased[id] = true
			}
		}
		before, held := signed[entry.EntryId]
		if !held {
			continue
		}
		found++
		if !bytes.Equal(entry.SignedBytes, before) {
			t.Errorf("a rewritten %s on %s has another header than its writer signed", entry.Kind(), where)
		}
		if entry.State != sidecar.RecordEntryRedacted || entry.Redacted == nil || entry.Redacted.Source != source {
			t.Errorf("a %s that held the value reads %s on %s, by %+v", entry.Kind(), entry.State, where, entry.Redacted)
			continue
		}
		body := entry.Opened
		if len(body) == 0 {
			body = entry.Redacted.Body
		}
		if entry.Kind() == sidecar.RecordKindCopy {
			// an opening proves its entry by the exact bytes, so one that held the value keeps its signed header alone
			copied := &protocol.CopyBody{}
			if err := proto.Unmarshal(body, copied); err != nil || !slices.ContainsFunc(copied.Entries, func(opening *protocol.Opening) bool {
				return len(opening.Header) != 0 && len(opening.Salt)+len(opening.Body) == 0
			}) {
				t.Errorf("a rewritten copy on %s holds no header without its body: %v", where, err)
			}
			continue
		}
		if !bytes.Contains(body, []byte(marker)) {
			t.Errorf("a rewritten %s on %s shows no marker", entry.Kind(), where)
		}
		for _, file := range files {
			hash := sha256.Sum256([]byte(file))
			if bytes.Contains(body, hash[:]) || bytes.Contains(bytes.ToLower(body), []byte(hex.EncodeToString(hash[:]))) {
				t.Errorf("a rewritten %s on %s names a file by the hash it had with the value in it", entry.Kind(), where)
			}
		}
	}
	if found != len(signed) {
		t.Errorf("%s holds %d of the %d entries the value was in", where, found, len(signed))
	}
	for entryId := range signed {
		if !erased[entryId] {
			t.Errorf("no erasure on %s names the entry %s", where, entryId)
		}
	}
}

// The run's model calls rebuilt from what replaced their context: unverifiable, and nothing to be alarmed at.
func checkUserRedactRebuilt(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id) {
	t.Helper()
	reader := record.SessionReader()
	view, err := reader.Open(ctx, vaultId, runId)
	if err != nil {
		t.Fatalf("open a rewritten run: %v", err)
	}
	unverifiable := 0
	for _, call := range view.Calls {
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call,
			OtherRun: func(ctx context.Context, runId sidecar.Id) (*sidecar.SessionRunView, error) {
				return reader.Open(ctx, vaultId, runId)
			}})
		if err != nil {
			t.Fatalf("rebuild a call of a rewritten run: %v", err)
		}
		if rebuilt.Fault != "" || rebuilt.Check == sidecar.SessionCheckAlarm {
			t.Errorf("a call of a rewritten run rebuilds as %s, %s", rebuilt.Check, rebuilt.Fault)
		}
		if rebuilt.Check == sidecar.SessionCheckUnverifiable {
			unverifiable++
		}
	}
	if unverifiable == 0 {
		t.Errorf("none of the %d calls of a rewritten run counts as unverifiable", len(view.Calls))
	}
}

// The runs a search for query finds in an app of the device's member, once it reads the vault, and the runs it could not look into.
func userRedactSearch(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, device *sidecart3.T3Device, query string) (runIds, unread []sidecar.Id) {
	t.Helper()
	networkId, memberId := device.Sidecar().Identity().NetworkId.String(), device.MemberId.String()
	encoded, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	var found *sidecar.SessionSearchResult
	awaitPassiveVaultT3(t, ctx, "a search of the runs", func(context.Context) (bool, error) {
		raw, err := view.SearchRunsForMember(networkId, memberId, string(encoded))
		if err != nil {
			return false, err
		}
		found = &sidecar.SessionSearchResult{}
		if err := json.Unmarshal([]byte(raw), found); err != nil {
			return false, err
		}
		return found.Incomplete == nil || !found.Incomplete.HistoryUnavailable && !found.Incomplete.StoppedEarly, nil
	})
	for _, run := range found.Runs {
		runIds = append(runIds, run.RunId)
	}
	if found.Incomplete != nil {
		unread = found.Incomplete.NotSearched
	}
	return runIds, unread
}

// The Harness of app, the machine's desktop app on the person's network, whose search of the runs the machine's daemon
// serves as `ur daemon` does: to the person, never to a harness's own process.
func userRedactDesktopSearch(t testing.TB, machine *userParMachine, app *sdk.Sidecar) *sdk.SidecarHarness {
	t.Helper()
	if err := machine.git.daemon.RegisterMethod(sidecar.HarnessRunsSearchMemberDaemonMethod(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return machine.core.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	})); err != nil {
		t.Fatal(err)
	}
	view, err := app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open the machine's Harness from the desktop app: %v", err)
	}
	return view
}

// Dana's phone, with her record on it.
type userRedactPhone struct {
	*userSdkPhone
	desk   *userParDesk
	record *sidecar.SidecarRecord
}

// Enrolls the phone, admits it from the laptop, and waits until it reads her vault.
func openUserRedactPhone(ctx context.Context, t testing.TB, desk *userParDesk) *userRedactPhone {
	t.Helper()
	phone := &userRedactPhone{desk: desk, userSdkPhone: openUserSdkPhone(ctx, t, desk.space, desk.network.NetworkId, desk.network.OwnerUserId, sdk.SidecarComponentEvs)}
	userFindAdmitPhone(ctx, t, desk.laptop.device, phone.app)
	if _, err := desk.laptop.core.EvsClient().Repo(desk.vaultId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote)),
	}); err != nil {
		t.Fatalf("write a note in the vault: %v", err)
	}
	phone.record = userBot5ApprovalReplica(ctx, t, phone.app, desk.laptop.device, desk.vaultId)
	return phone
}

// The phone goes offline.
func (self *userRedactPhone) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("take the phone offline: %v", err)
	}
}

// Dana opens the app again.
func (self *userRedactPhone) back(ctx context.Context, t testing.TB) {
	t.Helper()
	self.app = openUserSdkApp(t, self.userSdkPhone)
	s12SdkResult(ctx, t, "unlock the phone's app again", func(callback sdk.SidecarResultCallback) { self.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, self.app, sidecar.SidecarStateOnline, "")
	awaitPassiveVaultT3(t, ctx, "EVS and the network's policy on the phone's reopened app", func(context.Context) (bool, error) {
		evs, follower := self.app.Core().EvsClient(), self.app.Core().ConfigFollower()
		if evs == nil || !evs.Format2Admitted() || follower == nil {
			return false, nil
		}
		engine, _ := follower.StandingPolicy()
		return engine != nil && engine.State() != nil, nil
	})
	self.record = userBot5ApprovalReplica(ctx, t, self.app, self.desk.laptop.device, self.desk.vaultId)
}

// SCRUB-4's rewrite. Dana kept a deploy token, which was sealed as written in ten runs, the one that asked her about it
// first and one of them her enclave's: in what they read, in a thread, in a call she denied and in a prompt her memory keeps. She redacts it with
// her phone away. Each place reads as its marker on the laptop and the enclave meanwhile, the list says that it waits for
// the phone, and once the phone is back and confirms, no device holds a form of the token. An old desktop that never
// confirmed is waited for until she removes it.
func TestE2eUserScrub4Devices(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-4")
	const (
		laptopName, enclaveName, phoneName, desktopName = "dana-laptop", "dana-build", "dana-phone", "dana-desktop"
		rules, staging                                  = "AGENTS.md", "staging.log"
	)
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Close: closing, Build: container, Models: userBot12Models()[:1], Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-4", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, build, model := desk.laptop, desk.build, userParDeskModelName(userBot12Cheap)
		app, buildApp := shareUserRedact(t, laptop), shareUserRedact(t, build)
		gate, err := desk.world.InstallApprovalGate(ctx, laptop.device)
		if err != nil {
			t.Fatalf("give the laptop its approval gate: %v", err)
		}
		phone := openUserRedactPhone(ctx, t, desk)
		defer phone.close(t)
		(&userHumanWorld{owner: laptop.device, phone: phone.userSdkPhone}).nameDevices(ctx, t, map[sidecar.Id]string{
			laptop.core.Identity().SidecarId: laptopName, build.core.Identity().SidecarId: enclaveName,
			phone.app.Core().Identity().SidecarId: phoneName, desk.witness.Sidecar().Identity().SidecarId: desktopName,
		})

		// Dana keeps the token the first time a run reads it
		token := userScrubListToken("nine runs")
		forms := newUserRedactForms(t, token)
		desk.private(token)
		line := func(index int) string { return fmt.Sprintf("12:00:%02d deploy used %s for the push\n", index, token) }
		met := userRedactReads(ctx, t, laptop, "deploy-0", model, "push.log", line(0))
		met.finish(t)
		asked := userRedactAsked(t, app)
		marker := userScrubListMarker(asked)
		userRedactDecides(t, app, asked.Id, sidecar.RedactionAnswerKeep)
		kept := func(listed *sidecar.RedactionListView) bool {
			entry := userRedactEntry(listed, asked.Id)
			return entry != nil && entry.State == sidecar.RedactionStateKept && len(userRedactOpen(listed)) == 0
		}
		awaitUserRedactList(ctx, t, buildApp, "what Dana kept, on the enclave", kept)
		awaitUserRedactList(ctx, t, phone.app, "what Dana kept, on the phone", kept)

		// six runs more that read it, and the enclave's own
		runs, files := []sidecar.Id{met.redactRunId()}, []string{line(0)}
		for index := 1; index <= 6; index++ {
			agent := userRedactReads(ctx, t, laptop, fmt.Sprintf("deploy-%d", index), model, "push.log", line(index))
			agent.finish(t)
			runs, files = append(runs, agent.redactRunId()), append(files, line(index))
		}
		files = append(files, line(7))
		if err := os.WriteFile(filepath.Join(container.root, staging), []byte(line(7)), 0o644); err != nil {
			t.Fatal(err)
		}
		const staged = "Read what staging pushed with."
		worker := build.open(ctx, t, "staging", model)
		desk.script(t, worker.told(staged, userBot12Does(userParRead("staging-read", staging))), worker.then("staging-read", userBot12Said("It pushed.")))
		worker.settled(t, worker.prompt(t, staged))
		runs = append(runs, worker.redactRunId())
		worker.finish(t)

		// a thread that names it, and a change to a shared repo's rules that Dana denies on her phone
		repoId := desk.repo(ctx, t, map[string]string{rules: desk.canary("Ask before each push") + "\n"})
		base := desk.versions(ctx, t, repoId, rules)[rules]
		keeper := laptop.open(ctx, t, "keeper", model)
		const noting = "Note how deploys push."
		desk.planned(t, keeper.prompted(noting, parDeskCall(t, "thread", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{{
			"kind": "work", "title": "Rotate what deploys push with", "why": "Deploys push with " + token}}})),
			keeper.then("thread", userBot12Does(userParEvsWrite("rule", repoId, rules, "Deploys push with "+token+"\n", base))),
			keeper.then("rule", userBot12Said("The rule waits on you.")))
		from := keeper.prompt(t, noting)
		parked := keeper.checkApproval(t, from, "rule", sidecar.HarnessToolEvsWrite, "K-29")
		keeper.settled(t, from)
		desk.script(t, keeper.told("the person denied it", userBot12Said("I left the rules as they were.")))
		from = len(keeper.feed.shown())
		(&userParTeam{gate: gate, phone: phone.userSdkPhone, answers: phone.record}).answer(ctx, t, desk, parked.ApprovalId, sdk.SidecarDecisionDeny)
		if resumed, _ := keeper.awaitParked(t, from, sidecar.HarnessEventCallResumed, "rule"); resumed.Outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the denied change came out as %+v", resumed)
		}
		keeper.settled(t, from)
		runs = append(runs, keeper.redactRunId())
		keeper.finish(t)

		// a prompt with it, which the run's card shows and Dana's memory keeps
		weekly := (&userBot12Dana{desk: desk, orchard: token}).week(ctx, t, 48, "")
		runs = append(runs, weekly.id)
		awaitUserBot12Memory(ctx, t, laptop.view, "the weekly run in Dana's memory", func(memory *sidecar.HarnessMemory) bool {
			return len(userBot12Of(memory, weekly)) == 1
		})
		memory := desk.read(ctx, t, desk.vaultId, userBot12Path)

		// the phone reads all of it, and goes offline
		userBot4Flush(ctx, t, laptop.writer)
		userBot4Flush(ctx, t, build.writer)
		userBot4Flush(ctx, t, phone.record)
		recorded := forms.recorded(ctx, t, phone.record, desk.vaultId)
		for _, runId := range runs {
			if recorded[runId.String()] == 0 {
				t.Errorf("run %s, which met the token, is not sealed as written", runId)
			}
		}
		if recorded[""] == 0 || len(recorded) != len(runs)+1 {
			t.Errorf("the token stands in %d runs and %d threads, want %d runs and a thread", len(recorded)-1, recorded[""], len(runs))
		}
		signed := forms.held(ctx, t, phone.record, desk.vaultId)
		if found, unread := userRedactSearch(ctx, t, userBot4PhoneView(t, phone.app), laptop.device, token); !slices.Contains(found, weekly.id) {
			t.Errorf("a search on the phone for the token Dana kept finds the runs %v and could not look into %v, want the weekly run %s", found, unread, weekly.id)
		}
		// the laptop's desktop app has its Harness in ur daemon, which searches for it
		desktop := userRedactDesktopSearch(t, laptop, app)
		// a search reads what the laptop holds, and a run is held whole once it was opened there
		userRedactTerminal(ctx, t, laptop.cli, "harness", "show", weekly.id.String())
		if found, unread := userRedactSearch(ctx, t, desktop, laptop.device, token); !slices.Contains(found, weekly.id) {
			t.Errorf("a search in the desktop app for the token Dana kept finds the runs %v and could not look into %v, want the weekly run %s", found, unread, weekly.id)
		}
		// and searches for Dana alone, whoever the app says it is for
		if answer, err := desktop.SearchRunsForMember(laptop.core.Identity().NetworkId.String(), sidecar.NewId().String(), userBot4Json(t, map[string]string{"query": token})); err == nil {
			t.Errorf("the laptop's daemon searched for a member who is not enrolled on it: %d bytes", len(answer))
		}
		desk.outage(ctx, t, repoId, rules)
		phone.leave(ctx, t)
		callCount := len(desk.model.Calls())

		// 1. Redact, on the laptop. Every place it can reach reads as the marker while it waits
		decided := userRedactDecides(t, app, asked.Id, sidecar.RedactionAnswerRedact)
		// two calls had it in their arguments, and what a call was given may have gone anywhere: it is not said to have stayed
		if !decided.HistoryRewritePending || decided.NeverLeft || len(decided.Caveats) != 0 {
			t.Errorf("the redaction of a token two calls were given says %+v", decided)
		}
		waits := awaitUserRedactProgress(ctx, t, app, laptopName, asked.Id, func(progress *sidecar.RedactionProgress) bool {
			return userRedactWaits(phoneName, desktopName)(progress) && len(signed) < progress.PlaceCount
		})
		// the memory's one note is the last place
		if waits.PlaceCount != len(signed)+1 || waits.LeftCount != 0 {
			t.Errorf("the token was in %d places, %d of them out of reach, want the %d entries and the memory's note", waits.PlaceCount, waits.LeftCount, len(signed))
		}
		for where, record := range map[string]*sidecar.SidecarRecord{laptopName: laptop.writer, enclaveName: build.writer} {
			forms.checkReplaced(ctx, t, where, record, desk.vaultId, signed, marker, files...)
		}

		// Also: the old desktop, removed before it confirmed, counts as done
		if _, err := desk.network.FileStatement(ctx, laptop.device, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: desk.witness.Sidecar().Identity().SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		}); err != nil {
			t.Fatalf("remove the old desktop: %v", err)
		}
		const waiting = "Redacting: waits for " + phoneName
		for where, shown := range map[string]*sdk.Sidecar{laptopName: app, enclaveName: buildApp} {
			if progress := awaitUserRedactProgress(ctx, t, shown, where, asked.Id, userRedactWaits(phoneName)); progress.Text() != waiting {
				t.Errorf("%s says %q, want %q", where, progress.Text(), waiting)
			}
		}
		if shown := userRedactTerminal(ctx, t, laptop.cli, "redactions"); !strings.Contains(shown, waiting) || len(forms.in(shown)) != 0 {
			t.Errorf("ur redactions with the phone away shows\n%s", shown)
		}

		// 3. The phone comes back, takes its copies away and confirms
		phone.back(ctx, t)
		done := fmt.Sprintf("Redacted from %d places on 3 devices", len(signed)+1)
		for where, shown := range map[string]*sdk.Sidecar{laptopName: app, enclaveName: buildApp, phoneName: phone.app} {
			if progress := awaitUserRedactProgress(ctx, t, shown, where, asked.Id, func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != done {
				t.Errorf("%s says %q, want %q", where, progress.Text(), done)
			}
			if listed, _ := userRedactList(t, shown); listed.HistoryRewritePending || listed.DeviceOnly {
				t.Errorf("%s still has earlier history to rewrite: %t, or keeps the list to itself: %t", where, listed.HistoryRewritePending, listed.DeviceOnly)
			}
			raw, err := shown.Redactions().Preview([]byte(token))
			if preview := userReviewJson[sidecar.RedactionPreview](t, raw, err); !preview.PlacesCounted || preview.PlaceCount != 0 || preview.Listed != sidecar.RedactionStateRedact {
				t.Errorf("%s finds the redacted token in %d places: %s", where, preview.PlaceCount, raw)
			}
		}
		if shown := userRedactTerminal(ctx, t, laptop.cli, "redactions"); !strings.Contains(shown, done) || strings.Contains(shown, "waits for") {
			t.Errorf("ur redactions once every device confirmed shows\n%s", shown)
		}

		// 4. no device holds a form of it, and the store's older copies do not open
		forms.checkReplaced(ctx, t, phoneName, phone.record, desk.vaultId, signed, marker, files...)
		for where, view := range map[string]*sdk.SidecarHarness{laptopName: laptop.view, enclaveName: build.view} {
			raw, err := view.Memory()
			if err != nil {
				t.Fatalf("read Dana's memory on %s: %v", where, err)
			}
			forms.checkMasked(t, "Dana's memory on "+where, raw)
		}
		old := &bytes.Buffer{}
		_, err = laptop.core.EvsClient().Repo(desk.vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot12Path, Version: memory.info.Version, Fresh: true}, old)
		if !errors.Is(err, sidecar.ErrEvsErased) || len(forms.in(old.String())) != 0 {
			t.Errorf("the memory's version with the token in it still opens to %d bytes: %v", old.Len(), err)
		}

		// 2. a search on the phone and in the desktop app finds the token nowhere, and each run is drawn from what replaced it, and rebuilds without an alarm
		// opened at the terminal first, which the desktop's search reads it by
		forms.checkMasked(t, "the weekly run at the terminal", userRedactTerminal(ctx, t, laptop.cli, "harness", "show", weekly.id.String()))
		if found, unread := userRedactSearch(ctx, t, userBot4PhoneView(t, phone.app), laptop.device, token); len(found) != 0 || len(unread) != 0 {
			t.Errorf("a search on the phone for the redacted token finds the runs %v and could not look into %v", found, unread)
		}
		if found, unread := userRedactSearch(ctx, t, desktop, laptop.device, token); len(found) != 0 || slices.Contains(unread, weekly.id) {
			t.Errorf("a search in the desktop app for the redacted token finds the runs %v and could not look into %v", found, unread)
		}
		checkUserRedactRebuilt(ctx, t, laptop.writer, desk.vaultId, runs[0])
		checkUserRedactRebuilt(ctx, t, phone.record, desk.vaultId, weekly.id)
		if calls := len(desk.model.Calls()); calls != callCount {
			t.Errorf("a model was asked %d times while the token was redacted", calls-callCount)
		}
	})
}

// Dana's run on her Grok plan, whose company sealed its reasoning, as SCRUB-15 has it.
type userRedactReasoned struct {
	running *sidecar.Sidecar
	record  *sidecar.SidecarRecord
	vaultId sidecar.Id
	runId   sidecar.Id
	// what the company sealed, which goes back to it alone, its summary, and what the model answered beside both
	opaque  string
	summary string
	answer  string
}

// Connects the plan on a computer of Dana's and has an agent answer her prompt on it, with its run sealed.
func newUserRedactReasoned(ctx context.Context, t testing.TB, world *directComputeWorld, prompt string) *userRedactReasoned {
	t.Helper()
	companies := newUserReviewCompanies(t, world)
	companies.install(t, world, false)
	sidecar.UseInferReleaseManifestForTest(t, newUserBotFileModel(t, nil).Manifest())
	caller := world.addCallers(ctx, "dana-reasons", 1)[0]
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	self := &userRedactReasoned{running: caller.device.Sidecar(), answer: "The staging desk answered.",
		opaque: "opaque-" + sidecar.NewId().String(), summary: "Private summary of the staging desk."}
	companies.connect(t, ctx, caller.EnrolledDirectInferTest, self.running)
	self.record = bindUserPay7Record(t, caller)
	vaultId, err := self.record.ResolveLog(sidecar.RecordLogNameVault)
	if err != nil {
		t.Fatal(err)
	}
	self.vaultId = vaultId
	router, err := self.running.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	harness, agent := newUserDirectHarness(t, ctx, self.running, router, self.record.Writer())
	defer harness.UiBroker().AttachPerson(agent.Run().Id())()
	if err := agent.SetModel(userPlanGrokModel); err != nil {
		t.Fatalf("pick the plan's model: %v", err)
	}
	if err := companies.grok.Script(computetest.FakePlanTurn{Model: "judge", Reasoning: self.summary, EncryptedReasoning: self.opaque, TextDeltas: []string{self.answer},
		Usage: computetest.FakeInferenceUsage{InputTokens: 60, OutputTokens: 14, ReasoningTokens: 6}}); err != nil {
		t.Fatal(err)
	}
	userBot4Prompt(ctx, t, agent, prompt)
	if companies.grok.Remaining() != 0 {
		t.Fatal("the plan was not asked")
	}
	userBot4Flush(ctx, t, self.record)
	self.runId = agent.Run().Id()
	if !strings.Contains(self.sealed(ctx, t), `"sidecarPlanReasoning"`) {
		t.Fatal("the sealed run holds none of the plan's private reasoning, so there is nothing to leave out")
	}
	return self
}

// Every item and part of the run, as its device reads them from the vault.
func (self *userRedactReasoned) sealed(ctx context.Context, t testing.TB) string {
	t.Helper()
	view, err := self.record.SessionReader().Open(ctx, self.vaultId, self.runId)
	if err != nil {
		t.Fatal(err)
	}
	sealed := &strings.Builder{}
	for _, node := range view.Nodes {
		sealed.Write(node.Body.GetItem())
		for _, part := range node.PartBytes {
			sealed.Write(part)
		}
	}
	return sealed.String()
}

// SCRUB-4's encrypted reasoning. Dana's run on her Grok plan had words of hers in its prompt, and the company sealed its
// reasoning about them, in which nothing of Dana's can look for a word. Redacting them takes that reasoning out of the
// run too, and the result says so. The answer beside it stays.
func TestE2eUserScrub4Reasoning(t *testing.T) {
	requireLoopbackOnly(t, "SCRUB-4's plan")
	run := newUserVariantRun(t, "SCRUB-4", "default")
	runUserPlanCompute(t, "SCRUB-4", func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		const phrase = "orchard lantern"
		reasoned := newUserRedactReasoned(ctx, t, world, "Ask the staging desk about the "+phrase+".")
		if _, err := reasoned.running.AddComponent(sidecar.NewRecordComponent(reasoned.record)); err != nil {
			t.Fatalf("run the record's component: %v", err)
		}
		forms := newUserRedactForms(t, phrase)
		signed := forms.held(ctx, t, reasoned.record, reasoned.vaultId)
		if len(signed) == 0 {
			t.Fatal("the sealed run holds none of Dana's words")
		}
		decided, err := reasoned.running.RedactValue(ctx, []byte(phrase))
		if err != nil || len(decided.EntryIds) != 1 {
			t.Fatalf("redact her words: %+v, %v", decided, err)
		}
		outageUserScrub15(ctx, t, world.World, reasoned.record, reasoned.vaultId, run)
		list, err := reasoned.running.Redactions()
		if err != nil {
			t.Fatal(err)
		}
		var progress *sidecar.RedactionProgress
		awaitPassiveVaultWithinT3(t, ctx, userRedactShareWait, "the redaction to be done", func(context.Context) (bool, error) {
			listed, err := list.List()
			if err != nil {
				return false, err
			}
			progress = listed.Progress[decided.EntryIds[0]]
			return progress != nil && progress.Done, nil
		})
		if progress.DeviceCount != 1 || progress.PlaceCount != len(signed) || progress.ReasoningCount == 0 || !strings.Contains(progress.ReasoningText(), "encrypted reasoning was dropped") {
			t.Errorf("the result says %q and %q, want %d places and the reasoning dropped", progress.Text(), progress.ReasoningText(), len(signed))
		}
		sealed := reasoned.sealed(ctx, t)
		forms.checkMasked(t, "the rewritten run", sealed)
		if strings.Contains(sealed, reasoned.opaque) || !strings.Contains(sealed, reasoned.answer) {
			t.Errorf("the rewritten run keeps the company's reasoning %t and its answer %t", strings.Contains(sealed, reasoned.opaque), strings.Contains(sealed, reasoned.answer))
		}
		checkUserScrub15Absent(t, "the rewritten run", reasoned.opaque, []byte(sealed))
	})
	run.Complete()
}

// SCRUB-5's second computer. What Dana kept on her laptop, by an answer or by dropping the question, her desktop's agent
// is never asked about: it reads the value, seals it as written and may share it. Redacted later from the desktop, the
// first leaves the history of both, and the second stays.
func TestE2eUserScrub5Devices(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-5")
	const name, path = "deploys", "deploy.md"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}, Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-5", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, model := desk.laptop, userParDeskModelName(name)
		gitBinary, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		desktop := newUserParMachine(ctx, t, desk, desk.witness, nil)
		desktop.serve(ctx, t, gitBinary, laptop.cli.executable)
		defer desktop.app.Close()
		app, desktopApp := shareUserRedact(t, laptop), shareUserRedact(t, desktop)

		// 1. and 3. the laptop asks about each, and Dana keeps one and drops the question about the other
		ids := []string{}
		tokens := []string{userScrubListToken("kept on the laptop"), userScrubListToken("dropped on the laptop")}
		values := []*userRedactForms{}
		for index, token := range tokens {
			desk.private(token)
			values = append(values, newUserRedactForms(t, token))
			userRedactReads(ctx, t, laptop, fmt.Sprintf("laptop-%d", index), model, "push.log", "deploy used "+token+" for the push\n").finish(t)
			asked := userRedactAsked(t, app)
			forbidUserScrub18Entry(desk, t, token, asked)
			ids = append(ids, asked.Id)
			if index == 0 {
				userRedactDecides(t, app, asked.Id, sidecar.RedactionAnswerKeep)
			} else if _, err := app.Redactions().Drop(asked.AskId); err != nil {
				t.Fatalf("drop the question: %v", err)
			}
		}

		// 2. the desktop has both, and asks about neither
		listed := awaitUserRedactList(ctx, t, desktopApp, "what Dana kept, on the desktop", func(listed *sidecar.RedactionListView) bool {
			return !slices.ContainsFunc(ids, func(id string) bool {
				entry := userRedactEntry(listed, id)
				return entry == nil || entry.State != sidecar.RedactionStateKept
			})
		})
		for index, how := range []string{sidecar.RedactionDecidedCard, sidecar.RedactionDecidedDropped} {
			if entry := userRedactEntry(listed, ids[index]); entry.DecidedBy != sidecar.RedactionDeciderYou || entry.DecidedHow != how {
				t.Errorf("the desktop has the laptop's value kept by %q, %q, want her own answer %q", entry.DecidedBy, entry.DecidedHow, how)
			}
		}
		if shown := userRedactTerminal(ctx, t, desktop.cli, "redactions"); strings.Count(shown, "kept by you") != 2 || !strings.Contains(shown, "no open questions") {
			t.Errorf("ur redactions on the desktop shows\n%s", shown)
		}
		runs := []*userParAgent{}
		for index, token := range tokens {
			agent := userRedactReads(ctx, t, desktop, fmt.Sprintf("desktop-%d", index), model, "push.log", "deploy used "+token+" again\n")
			agent.finish(t)
			runs = append(runs, agent)
		}
		repoId := desk.repo(ctx, t, map[string]string{"round.md": desk.canary("the deploys' round") + "\n"})
		sharer := desktop.open(ctx, t, "sharer", model)
		const share = "Write down what deploys push with."
		desk.planned(t, sharer.prompted(share, userParEvsWrite("share", repoId, path, "Deploys push with "+tokens[1]+"\n", 0)),
			sharer.then("share", userBot12Said("It is in deploy.md.")))
		events := sharer.settled(t, sharer.prompt(t, share))
		if call := userParCallOf(t, events, 0, "share"); call.failed {
			t.Errorf("the desktop may not share a value Dana kept: %s", call.text)
		}
		sharer.finish(t)
		if listed, encoded := userRedactList(t, desktopApp); len(userRedactOpen(listed)) != 0 || len(listed.Entries) != 2 || listed.DeviceOnly {
			t.Errorf("after the desktop's runs its list reads %s", encoded)
		}
		userBot4Flush(ctx, t, desktop.writer)
		for index, forms := range values {
			if recorded := forms.recorded(ctx, t, laptop.writer, desk.vaultId); recorded[runs[index].redactRunId().String()] == 0 {
				t.Errorf("the desktop's run %s is not sealed as written: %v", runs[index].Name(), recorded)
			}
		}
		desk.outage(ctx, t, repoId, "round.md")

		// 4. redacted later, on the desktop
		signed := values[0].held(ctx, t, laptop.writer, desk.vaultId)
		userRedactDecides(t, desktopApp, ids[0], sidecar.RedactionAnswerRedact)
		done := fmt.Sprintf("Redacted from %d places on 2 devices", len(signed))
		marker := "[REDACTED:" + userScrub18Rule + ":" + ids[0][:8] + "]"
		for where, device := range map[string]struct {
			app     *sdk.Sidecar
			machine *userParMachine
		}{"the laptop": {app: app, machine: laptop}, "the desktop": {app: desktopApp, machine: desktop}} {
			if progress := awaitUserRedactProgress(ctx, t, device.app, where, ids[0], func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != done {
				t.Errorf("%s says %q, want %q", where, progress.Text(), done)
			}
			values[0].checkReplaced(ctx, t, where, device.machine.writer, desk.vaultId, signed, marker)
			if recorded := values[1].recorded(ctx, t, device.machine.writer, desk.vaultId); recorded[runs[1].redactRunId().String()] == 0 {
				t.Errorf("the value Dana keeps left the history on %s with the one she redacted", where)
			}
		}

		// Dana fears the key that marks her values leaked, and starts a new one at the laptop's terminal (37.6). What she
		// decided stands on both under the old key, and what she names from then on is listed under the new one, which the
		// desktop has as well: it could not list the value else
		rotated := laptop.cli.converse(ctx, []userFlAnswer{{question: "Start a new redaction key?", reply: "y"}}, "redactions", "rotate")
		if rotated.err != nil || !strings.Contains(rotated.output, "The old key still matches what was decided before.") {
			t.Fatalf("ur redactions rotate: %v\n%s", rotated.err, rotated.output)
		}
		phrase := desk.canary("the deploys' spoken word")
		if _, err := app.Redactions().Redact([]byte(phrase)); err != nil {
			t.Fatalf("redact the phrase in the laptop's app: %v", err)
		}
		awaitUserRedactList(ctx, t, desktopApp, "the phrase, listed on the desktop under the new key", func(listed *sidecar.RedactionListView) bool {
			at := slices.IndexFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool { return !slices.Contains(ids, entry.Id) })
			old := userRedactEntry(listed, ids[1])
			return 0 <= at && old != nil && listed.Entries[at].State == sidecar.RedactionStateRedact && listed.Entries[at].Epoch != old.Epoch && old.State == sidecar.RedactionStateKept
		})
		spoken := newUserRedactForms(t, phrase)
		reader := userRedactReads(ctx, t, desktop, "desktop-spoken", model, "door.log", "the crew says "+phrase+" and then "+tokens[1]+"\n")
		reader.finish(t)
		userBot4Flush(ctx, t, desktop.writer)
		if recorded := spoken.recorded(ctx, t, laptop.writer, desk.vaultId); recorded[reader.redactRunId().String()] != 0 {
			t.Errorf("the desktop sealed what Dana named under the new key: %v", recorded)
		}
		if recorded := values[1].recorded(ctx, t, laptop.writer, desk.vaultId); recorded[reader.redactRunId().String()] == 0 {
			t.Errorf("the value kept under the old key is masked on the desktop after the new one: %v", recorded)
		}
		forbidUserScrub18Keys(t, desk, 2)
	})
}

// SCRUB-12. A token stands in two open consoles of the laptop, and in what `ur harness --json` printed in one of the
// terminals before its console opened. Dana redacts it on her phone: it leaves both consoles and their own scrollback,
// the desktop's app and the phone draw the run again, and nothing clears a terminal's history. A console that was closed
// meanwhile never paints it. TestE2eUserScrub12Laptop holds what the terminal says of the places ur cannot reach, and
// TestE2eUserScrub12Tmux what a console inside tmux leaves there.
func TestE2eUserScrub12(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-12")
	const name = "closing"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}, Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-12", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop := desk.laptop
		app := shareUserRedact(t, laptop)
		phone := desk.openPhone(ctx, t)
		defer phone.close(t)
		forms := newUserRedactForms(t, desk.stores.CanaryText("the closing token"))
		desk.unreadable.Forbid("the closing token", []byte(forms.value))
		const (
			openingLine = "First, the panel takes "
			endingLine  = "Last of all, the panel takes "
			prompt      = "Walk me through the closing round."
		)
		lines := []string{openingLine + forms.value}
		for step := 1; step <= 90; step++ {
			lines = append(lines, fmt.Sprintf("Step %d of the closing round.", step))
		}

		agent := laptop.open(ctx, t, "closing-round", userParDeskModelName(name))
		phone.follow(t)
		watched := *agent
		watched.feed = newUserParFeed(ctx, desk.settings, agent.id)
		defer phone.view.AddListener(watched.feed).Close()
		ur := laptop.cli.executable
		console := func() *userPar12Console {
			return openUserPar12Console(ctx, t, agent.Name(), laptop.cli.command(ctx, ur, "harness", "--agent", agent.Name()))
		}
		first := console()
		// the second terminal: raw events on its main screen, then a console in the same window
		second := startUserPar12Console(t, laptop.cli.command(ctx, "/bin/sh", "-c", `"$0" harness --json --agent="$1"; exec "$0" harness --agent="$1"`, ur, agent.Name()), agent.Name())
		second.redactAwaitSent(ctx, t, "Type to prompt")
		agent.redactScript(t, desk, prompt, strings.Join(append(lines, endingLine+forms.value), "\n\n"))
		first.enter(ctx, t, prompt)
		agent.settled(t, 0)
		second.redactAwaitSent(ctx, t, forms.value)
		second.press(t, "/quit\n")
		for what, window := range map[string]*userPar12Console{"first": first, "second": second} {
			window.await(ctx, t, "the token in the "+what+" console", func(screen *userPar12Screen) bool { return screen.holds(endingLine + forms.value) })
		}
		watched.feed.await(t, "the token on the phone", func(events []*sidecar.HarnessEvent) bool {
			return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool {
				encoded, err := event.Json()
				return err == nil && strings.Contains(string(encoded), forms.value)
			})
		})

		// 1. Dana redacts it on the phone
		raw, err := phone.app.Redactions().Redact([]byte(forms.value))
		decided := userReviewJson[sidecar.RedactionDecided](t, raw, err)
		if len(decided.EntryIds) != 1 || len(forms.in(raw)) != 0 {
			t.Fatalf("the phone redacted %s", raw)
		}
		if decided.Unreached != userRedactOutside {
			t.Errorf("the phone's result names %q as out of reach, want %q", decided.Unreached, userRedactOutside)
		}
		for _, window := range []*userPar12Console{first, second} {
			window.await(ctx, t, "the marker in the token's place", func(screen *userPar12Screen) bool { return screen.holds(endingLine + userRedactMarker) })
			window.redactPage(ctx, t, "\x1b[5~", openingLine+userRedactMarker)
			window.redactPage(ctx, t, "\x1b[6~", endingLine+userRedactMarker)
		}
		// 3. the phone, and the desktop's app beside the consoles
		forms.checkMasked(t, "the phone's view, drawn again", watched.redactRedrawn(t, phone.app, forms))
		forms.checkMasked(t, "the desktop app's view, drawn again", agent.redactRedrawn(t, app, forms))
		if listed, encoded := userRedactList(t, app); len(listed.Entries) != 1 || listed.Entries[0].Id != decided.EntryIds[0] ||
			listed.Entries[0].State != sidecar.RedactionStateRedact || len(forms.in(encoded)) != 0 {
			t.Errorf("the laptop's list holds what the phone redacted as %s", encoded)
		}
		// Also: a view that was away draws the run with the marker from its first frame
		away := console()
		away.await(ctx, t, "the run in a console opened later", func(screen *userPar12Screen) bool { return screen.holds(endingLine + userRedactMarker) })
		away.redactPage(ctx, t, "\x1b[5~", openingLine+userRedactMarker)
		if held := forms.in(away.sentWhole()); len(held) != 0 {
			t.Errorf("a console opened after the redaction painted the token %v", held)
		}
		// 2.
		for what, window := range map[string]*userPar12Console{"the first": first, "the second": second, "the later": away} {
			sent := window.sentWhole()
			_, after, _ := strings.Cut(sent, userRedactMarker)
			if held := forms.in(after); len(held) != 0 {
				t.Errorf("%s console painted the token %v again after its marker", what, held)
			}
			if strings.Contains(sent, "\x1b[3J") {
				t.Errorf("%s console cleared its terminal's own scrollback", what)
			}
		}
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"round.md": desk.canary("the closing round") + "\n"}), "round.md")
		for _, window := range []*userPar12Console{first, second, away} {
			window.leave(ctx, t)
		}
		agent.finish(t)
	})
}
