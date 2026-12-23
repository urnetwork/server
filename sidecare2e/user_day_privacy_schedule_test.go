//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// A burned burner still counts toward the Free plan's rolling creation limit.
func requireUserDay3BurnerQuota(ctx context.Context, t testing.TB, mail *sidecar.MailClient, burned, live, third *sidecar.MailBurnerCreated) {
	t.Helper()
	result, err := mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://fourth-shelf.example/"})
	var limit *sidecar.MailBurnerLimitError
	if result != nil || !errors.As(err, &limit) || limit.Limit != "mail_burner_creates_per_day" || limit.Value != 3 || limit.Count != 3 {
		t.Fatalf("the fourth burner did not receive the Free plan's typed refusal at three creations: %v", err)
	}
	want := map[string]protocol.MailBurnerState{
		burned.Label: protocol.MailBurnerState_MAIL_BURNER_BURNED,
		live.Label:   protocol.MailBurnerState_MAIL_BURNER_LIVE,
		third.Label:  protocol.MailBurnerState_MAIL_BURNER_LIVE,
	}
	rows, err := mail.Burners(ctx)
	if err != nil || len(rows) != len(want) {
		t.Fatalf("the refused burner changed the number of signed rows: %d rows, %v", len(rows), err)
	}
	for _, row := range rows {
		if state, ok := want[row.Label]; !ok || row.State != state {
			t.Fatal("the refused burner changed Sam's existing signed rows")
		}
		delete(want, row.Label)
	}
	t.Log("verified the Free plan's burner creation cap and the unchanged live and retired rows")
}

type userDay3Review struct {
	day      int
	message  *sidecar.MailReadArgs
	body     string
	spam     bool
	decision string
	canary   string
	query    string
}

func (self *userDay3Review) due() time.Time {
	return time.Date(2026, time.November, self.day, 7, 0, 0, 0, time.UTC)
}

func (self *userDay3Review) notePrefix() string {
	return "Sam's mail review for " + self.due().Format(time.DateOnly) + ". "
}

func (self *userDay3Review) mailId() string {
	return fmt.Sprintf("%s/%s", self.message.Month, self.message.Id)
}

func (self *userDay3Review) note() string {
	return self.notePrefix() + self.decision + " " + self.canary + " Mail " + self.mailId()
}

// The device the reviews run on: its open core, which a restart replaces, with the settings and configuration it runs
// with.
type userDay3Runner struct {
	Core     func() *sidecar.Sidecar
	Settings func() *sidecar.SidecarSettings
	Follower func() *sidecar.SidecarConfigFollower
}

// The runner's own record, which signs its reviews.
func (self *userDay3Runner) record(t testing.TB) *sidecar.SidecarRecord {
	t.Helper()
	record, err := self.Core().Record()
	if err != nil {
		t.Fatalf("the reviews' record: %v", err)
	}
	return record
}

// The fixture supplies dispatch dates and holder availability. The runner
// uses the native Harness and MCP, and checks the independently read signed
// vault for that day before launching. Each launch opens a fresh Harness.
type userDay3MailSchedule struct {
	clock      *sidecartest.FakeClock
	runner     *userDay3Runner
	witness    *sidecar.RecordReader
	phoneId    sidecar.Id
	vaultId    sidecar.Id
	mailboxId  sidecar.Id
	flagPushId sidecar.Id
	reviews    []*userDay3Review
	proved     map[int]*sidecar.RecordReadEntry
}

func newUserDay3MailSchedule(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, mailboxId sidecar.Id,
	runner, phone *sidecart3.T3Device, reviews []*userDay3Review) *userDay3MailSchedule {
	t.Helper()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create Sam's private review vault: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	bind := func(device *sidecart3.T3Device) *sidecar.SidecarRecord {
		t.Helper()
		core := device.Sidecar()
		record, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), core.EvsClient()); err != nil {
			t.Fatal(err)
		}
		return record
	}
	writer, witness := bind(runner), bind(phone)
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare Sam's review writer: %v", err)
	}
	return newUserDay3MailScheduleOn(&userDay3Runner{
		Core: runner.Sidecar, Settings: func() *sidecar.SidecarSettings { return runner.Settings }, Follower: runner.Follower,
	}, witness.Reader(), phone.Sidecar().Identity().SidecarId, vaultId, mailboxId, reviews)
}

// The schedule on devices whose records are bound to the member's vault already, the phone the one that reads and
// flags beside the runner.
func newUserDay3MailScheduleOn(runner *userDay3Runner, witness *sidecar.RecordReader, phoneId sidecar.Id, vaultId sidecar.Id,
	mailboxId sidecar.Id, reviews []*userDay3Review) *userDay3MailSchedule {
	return &userDay3MailSchedule{
		clock: sidecartest.NewFakeClock(reviews[0].due().Add(-time.Minute)), runner: runner,
		witness: witness, phoneId: phoneId, vaultId: vaultId, mailboxId: mailboxId,
		reviews: reviews, proved: map[int]*sidecar.RecordReadEntry{},
	}
}

func (self *userDay3MailSchedule) start(ctx context.Context, t testing.TB) {
	t.Helper()
	review := self.reviews[0]
	if self.dispatch(ctx, t, review, true) || self.readReview(ctx, t, self.witness, review) != nil {
		t.Fatal("the month began before the first review was due")
	}
	self.clock.AdvanceTo(review.due())
	if !self.dispatch(ctx, t, review, true) {
		t.Fatal("the first scheduled review did not run")
	}
}

// The caller has withdrawn the real NAS file listener before advancing time. holdsRecord says that the NAS holds the
// record's store too, so the witness is refused its sync and reads what it had.
func (self *userDay3MailSchedule) away(ctx context.Context, t testing.TB, holdsRecord bool) {
	t.Helper()
	review := self.reviews[1]
	self.clock.AdvanceTo(review.due())
	read := self.readReview
	if holdsRecord {
		if err := self.witness.Sync(ctx, self.vaultId); !errors.Is(err, sidecar.ErrEvsHolderOffline) {
			t.Fatalf("the review vault's sync while its holder was away answered %v, want %v", err, sidecar.ErrEvsHolderOffline)
		}
		read = self.heldReview
	}
	if self.dispatch(ctx, t, review, false) || read(ctx, t, self.witness, review) != nil {
		t.Fatal("a review landed while the NAS holder was away")
	}
	self.requireSameEntry(t, self.reviews[0], read(ctx, t, self.witness, self.reviews[0]))
}

func (self *userDay3MailSchedule) resume(ctx context.Context, t testing.TB, phone, runner *sidecar.MailClient) {
	t.Helper()
	first, review := self.reviews[0], self.reviews[1]
	self.clock.Advance(30 * time.Minute)
	// Rechecking the previous day reads the verified record again. The
	// duplicate guard in dispatch has no dependency on the first Harness.
	if self.dispatch(ctx, t, first, true) || !self.dispatch(ctx, t, review, true) || self.dispatch(ctx, t, review, true) {
		t.Fatal("resume did not complete only the next due review")
	}
	self.requireSameReview(ctx, t, self.witness, first)
	// Sam applies the model's filed recommendation via the stock IMAP store.
	store, err := phone.ImapStore()
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := store.Select(ctx, sidecar.MailImapFolderInbox)
	if err != nil {
		t.Fatal(err)
	}
	messages := slices.DeleteFunc(slices.Clone(inbox.Messages), func(message *sidecar.MailImapMessage) bool {
		return message.Key.RepoId != self.mailboxId || message.Key.Month != review.message.Month || message.Key.Id != review.message.Id
	})
	if len(messages) != 1 || messages[0].Flags == nil || messages[0].Flags.Flagged {
		t.Fatal("Sam's phone did not select the exact unflagged burner receipt")
	}
	if err := store.SetFlags(ctx, sidecar.MailImapFolderInbox, messages, []*sidecar.MailImapFlagChange{{Flag: sidecar.MailImapFlagFlagged, Set: true}}); err != nil {
		t.Fatalf("flag the selected receipt: %v", err)
	}
	self.flagPushId = self.requireFlagPush(ctx, t, self.runner.Core().EvsClient())
	self.requireMailboxReview(ctx, t, runner)
	t.Log("the resumed local review recommended the new burner receipt, and the second device read Sam's synced flag")
}

func (self *userDay3MailSchedule) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	review := self.reviews[2]
	self.clock.AdvanceTo(review.due())
	if !self.dispatch(ctx, t, review, true) || self.dispatch(ctx, t, review, true) {
		t.Fatal("the last review did not keep the retired burner's receipt exactly once")
	}
}

func (self *userDay3MailSchedule) verifyRecovered(ctx context.Context, t testing.TB, phone *sidecar.Sidecar, mail *sidecar.MailClient) {
	t.Helper()
	var reader *sidecar.RecordReader
	userRecoveryWait(ctx, t, "the fresh phone's three signed mail reviews", func() (bool, error) {
		record, err := phone.Record()
		if err != nil {
			return false, err
		}
		reader = record.Reader()
		if err := reader.Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		entries, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindNote)
		return len(entries) >= len(self.reviews), nil
	})
	for _, review := range self.reviews {
		self.requireSameReview(ctx, t, reader, review)
	}
	if freshPush := self.requireFlagPush(ctx, t, phone.EvsClient()); freshPush != self.flagPushId {
		t.Fatal("the recovered phone did not verify the same signed flag push")
	}
	self.requireMailboxReview(ctx, t, mail)
	t.Log("the fresh SDK phone opened all three exact signed local reviews and the selected receipt's synced flag")
}

func (self *userDay3MailSchedule) requireMailboxReview(ctx context.Context, t testing.TB, mail *sidecar.MailClient) {
	t.Helper()
	checks := []struct {
		name    string
		review  *userDay3Review
		flagged bool
	}{
		{name: "flagged follow-up receipt", review: self.reviews[1], flagged: true},
		{name: "unchanged Spam sample", review: self.reviews[0]},
		{name: "retired burner's receipt", review: self.reviews[2]},
	}
	userRecoveryWait(ctx, t, "the three signed mailbox rows on the other device", func() (bool, error) {
		// A first page reloads flags for an already cached message month.
		page, err := mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: 12})
		if err != nil || page == nil {
			return false, errors.Join(errors.New("refresh the other device's mailbox"), err)
		}
		if page.Unreadable != 0 {
			return false, fmt.Errorf("the refreshed mailbox reported %d unreadable rows", page.Unreadable)
		}
		var mismatches []error
		for _, check := range checks {
			index := slices.IndexFunc(page.Entries, func(entry *sidecar.MailViewEntry) bool {
				return entry.RepoId == self.mailboxId && bytes.Equal(entry.Entry.GetId(), check.review.message.Id.Bytes())
			})
			if index < 0 {
				mismatches = append(mismatches, fmt.Errorf("%s absent from the refreshed mailbox", check.name))
				continue
			}
			entry := page.Entries[index]
			flagsMatch := entry.Flags != nil && entry.Flags.Flagged == check.flagged
			if !flagsMatch || entry.Spam != check.review.spam {
				mismatches = append(mismatches, fmt.Errorf("%s list flags match=%t spam match=%t", check.name, flagsMatch, entry.Spam == check.review.spam))
				continue
			}
			read, err := mail.Read(ctx, check.review.message)
			if err != nil || read == nil {
				mismatches = append(mismatches, fmt.Errorf("read the %s by its original ID: %v", check.name, err))
				continue
			}
			flagsMatch = read.Flags != nil && read.Flags.Flagged == check.flagged
			bodyMatches := strings.TrimSuffix(read.Text, "\n") == check.review.body
			if read.RepoId != self.mailboxId || !flagsMatch || read.Spam != check.review.spam || !bodyMatches {
				mismatches = append(mismatches, fmt.Errorf("%s read mailbox match=%t flags match=%t spam match=%t body match=%t",
					check.name, read.RepoId == self.mailboxId, flagsMatch, read.Spam == check.review.spam, bodyMatches))
			}
		}
		return len(mismatches) == 0, errors.Join(mismatches...)
	})
}

// Opens the first flag segment through an independent EVS client and checks
// the signed push and its one flag operation on the selected receipt.
func (self *userDay3MailSchedule) requireFlagPush(ctx context.Context, t testing.TB, evs *sidecar.EvsClient) sidecar.Id {
	t.Helper()
	if evs == nil {
		t.Fatal("the other device has no independent EVS flag reader")
	}
	receipt := self.reviews[1].message
	var raw bytes.Buffer
	file, err := evs.Repo(self.mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{
		Path: sidecar.MailFlagPath(receipt.Month, 0), MaxByteCount: 1024, Fresh: true,
	}, &raw)
	if err != nil || file == nil || file.SignerSidecarId != self.phoneId || file.PushId == (sidecar.Id{}) {
		t.Fatalf("the other device did not verify the original phone's signed flag segment: %v", err)
	}
	var flags protocol.MailFlagSegment
	if err := proto.Unmarshal(raw.Bytes(), &flags); err != nil {
		t.Fatal("the independent device could not parse the signed flag segment")
	}
	var flagged *protocol.MailFlagOp
	for _, op := range flags.GetOps() {
		if op.GetOp() != protocol.MailFlagKind_MAIL_FLAG_FLAGGED || !bytes.Equal(op.GetMessageId(), receipt.Id.Bytes()) {
			continue
		}
		if flagged != nil {
			t.Fatal("the signed flag segment contained duplicate operations for the selected receipt")
		}
		flagged = op
	}
	if flagged == nil || !flagged.GetSet() || flagged.GetHlc() == 0 || !bytes.Equal(flagged.GetSidecarId(), self.phoneId.Bytes()) {
		t.Fatal("the signed flag segment did not star the exact resumed burner receipt")
	}
	return file.PushId
}

func (self *userDay3MailSchedule) dispatch(ctx context.Context, t testing.TB, review *userDay3Review, available bool) bool {
	t.Helper()
	if self.clock.Now().Before(review.due()) || !available || self.readReview(ctx, t, self.witness, review) != nil {
		return false
	}
	runId, receiptId := self.runReview(ctx, t, review)
	var entry *sidecar.RecordReadEntry
	userRecoveryWait(ctx, t, fmt.Sprintf("the independent phone's signed day %d review", review.day), func() (bool, error) {
		entry = self.readReview(ctx, t, self.witness, review)
		if entry == nil {
			if _, found := self.witness.Entry(self.vaultId, receiptId); found {
				t.Fatalf("the independent phone opened day %d's exact issued entry with a different body", review.day)
			}
		}
		return entry != nil, nil
	})
	if entry.EntryId != receiptId || !bytes.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
		t.Fatalf("the independent phone could not verify day %d's exact issued entry and run", review.day)
	}
	self.proved[review.day] = entry
	t.Logf("verified day %d's exact signed local review and its model calls", review.day)
	return true
}

func (self *userDay3MailSchedule) requireSameReview(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, review *userDay3Review) {
	t.Helper()
	self.requireSameEntry(t, review, self.readReview(ctx, t, reader, review))
}

// Checks that after is the entry first verified for the review.
func (self *userDay3MailSchedule) requireSameEntry(t testing.TB, review *userDay3Review, after *sidecar.RecordReadEntry) {
	t.Helper()
	before := self.proved[review.day]
	if before == nil || after == nil || before.EntryId != after.EntryId || before.Leaf != after.Leaf || !bytes.Equal(before.SignedBytes, after.SignedBytes) {
		t.Fatalf("day %d's review did not retain its exact verified entry", review.day)
	}
}

func (self *userDay3MailSchedule) readReview(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, review *userDay3Review) *sidecar.RecordReadEntry {
	t.Helper()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("sync the independent signed review vault: %v", err)
	}
	if _, complete := reader.Streams(self.vaultId); !complete {
		t.Fatal("the independent reader could not verify the complete review vault")
	}
	return self.heldReview(ctx, t, reader, review)
}

// The review among the entries the reader holds, with no sync, so with no word on whether they are all there are.
func (self *userDay3MailSchedule) heldReview(_ context.Context, t testing.TB, reader *sidecar.RecordReader, review *userDay3Review) *sidecar.RecordReadEntry {
	t.Helper()
	entries, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindNote, sidecar.RecordKindModelCall)
	var found *sidecar.RecordReadEntry
	for _, entry := range entries {
		if entry.Kind() != sidecar.RecordKindNote {
			continue
		}
		var body protocol.CoordinationBody
		if err := proto.Unmarshal(entry.Body, &body); err != nil || len(entry.Body) == 0 || entry.BodyInvalid {
			t.Fatal("the independent reader could not open a review note")
		}
		if !strings.HasPrefix(body.GetText(), review.notePrefix()) {
			continue
		}
		self.requireReviewSignature(t, entry)
		if found != nil || review.message == nil || !entry.Flagged || body.GetText() != review.note() ||
			sidecar.RecordSource(entry.Header.Header.GetSource()) != sidecar.RecordSourceAgent || len(entry.Header.Header.GetRunId()) != len(sidecar.Id{}) {
			t.Fatalf("day %d did not have exactly one matching tainted review", review.day)
		}
		found = entry
	}
	if found != nil {
		modelCalls := 0
		for _, entry := range entries {
			if entry.Kind() != sidecar.RecordKindModelCall || !bytes.Equal(entry.Header.Header.GetRunId(), found.Header.Header.GetRunId()) {
				continue
			}
			self.requireReviewSignature(t, entry)
			var call protocol.ModelCallBody
			if err := proto.Unmarshal(entry.Body, &call); err != nil || sidecar.RecordSource(entry.Header.Header.GetSource()) != sidecar.RecordSourceObserved ||
				call.GetModel() != computetest.ScriptedModelDefaultName ||
				call.GetRoute() != sidecar.RecordModelCallRouteLocal || call.GetReportedMicroUsd() != 0 || call.GetAttestation() != nil || call.GetInputTokens() == 0 {
				t.Fatalf("day %d's signed model call did not report a local zero-charge turn", review.day)
			}
			modelCalls++
		}
		if modelCalls != 3 {
			t.Fatalf("day %d has %d signed model calls, want 3", review.day, modelCalls)
		}
	}
	return found
}

func (self *userDay3MailSchedule) requireReviewSignature(t testing.TB, entry *sidecar.RecordReadEntry) {
	t.Helper()
	writerId := self.runner.Core().Identity().SidecarId
	if entry.LogId != self.vaultId || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || entry.BodyInvalid ||
		!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) || len(entry.Copies) != 1 || entry.Copies[0].StreamSidecarId != writerId {
		t.Fatal("the reader did not verify the enrolled task runner's signed vault entry")
	}
}

func (self *userDay3MailSchedule) runReview(ctx context.Context, t testing.TB, review *userDay3Review) (sidecar.Id, sidecar.Id) {
	t.Helper()
	core, record := self.runner.Core(), self.runner.record(t)
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	agentsTools, err := core.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	messageId := review.mailId()
	prompt := "Read Sam's selected mail for " + review.due().Format(time.DateOnly) + " and file the disposition in the private vault. Query " + review.query
	encodedBody, err := json.Marshal(review.body)
	if err != nil {
		t.Fatal(err)
	}
	// The engine sees escaped text inside the fenced MCP JSON result.
	matchBody := string(encodedBody[1 : len(encodedBody)-1])
	steps := []userBotFileStep{
		{id: "mail", name: "mail_read", args: map[string]any{"id": messageId}, result: matchBody},
		{id: "save", name: "record_append", args: map[string]any{"kind": "note", "text": review.note()}, result: "entry_id"},
	}
	model := newUserBotFileModel(t, userBotFileTurns(t, prompt, "Filed privately.", steps))
	router, err := sidecar.NewInferRouterForTest(&sidecar.InferRouterForTestArgs{Manifest: model.Manifest(), Engine: model})
	if err != nil {
		t.Fatal(err)
	}
	spool, err := core.Spool()
	if err != nil {
		t.Fatal(err)
	}
	process := sidecar.ProcessIdentity{Pid: 48000 + 2*review.day, StartMillis: time.Now().UnixMilli()}
	bridge := &userProg2ToolBridge{t: t, runs: runs}
	tools := map[string]*sidecar.HarnessToolSpec{}
	for _, step := range steps {
		tool := &userProg2Tool{name: step.name, bridge: bridge}
		tools[step.name] = &sidecar.HarnessToolSpec{Name: step.name, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
			New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return tool, nil }}
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: record.Writer(), Redactor: spool.Redactor(), Runs: runs, Version: sidecar.Version,
		Clock: self.runner.Settings().ClockOrReal(), Catalog: router.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	skill := sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{Client: core.AgentsClient, Tools: agentsTools, Harness: "ur-harness test"})
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings: settings, Router: router, Journal: sources.Journal, Observer: sources.Observer, Skill: skill,
		Runs: &userProg2Runs{RunStore: runs, process: process}, Tools: tools, WorkspaceParent: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "sam-mail-review", Model: computetest.ScriptedModelDefaultName, Tools: []string{"mail_read", "record_append"},
	})
	if err != nil {
		t.Fatal(err)
	}
	runId := agent.Run().Id()
	session, closeMcp := userProg2McpOver(ctx, t, core, self.runner.Settings(), self.runner.Follower().AclEngine(), process, agent.Name(), runId)
	defer closeMcp()
	bridge.session, bridge.runId = session, runId
	if agent.Run().Tainted() {
		t.Fatal("the new review was tainted before its mail read")
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for day %d's local review: %v", review.day, err)
	}
	calls := model.Calls()
	if len(calls) != len(steps)+1 || model.Remaining() != 0 {
		t.Fatalf("day %d had %d local model calls with %d turns remaining", review.day, len(calls), model.Remaining())
	}
	for _, call := range calls {
		if call.Err != nil || call.Request == nil || call.Request.RunId == nil || *call.Request.RunId != runId {
			t.Fatalf("day %d had an unsuccessful model call or one outside its run", review.day)
		}
	}
	self.requireModelMail(t, review, messageId, calls[1].Request.Messages)
	receiptId := self.modelReviewReceipt(t, review, calls[2].Request.Messages)
	stored, err := runs.Get(runId)
	if err != nil || !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Fatalf("day %d's mail read did not durably taint its run: %v", review.day, err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatalf("flush day %d's signed review: %v", review.day, err)
	}
	return runId, receiptId
}

func (self *userDay3MailSchedule) requireModelMail(t testing.TB, review *userDay3Review, messageId string, messages []*sidecar.InferMessage) {
	t.Helper()
	for _, message := range messages {
		if message == nil || message.Role != sidecar.InferRoleTool || message.ToolCallId != "mail" {
			continue
		}
		var result struct {
			Trust mcp.McpTrust `json:"trust"`
			Data  struct {
				Id   string `json:"id"`
				Repo string `json:"repo"`
				Text string `json:"text"`
				Spam bool   `json:"spam"`
			} `json:"data"`
		}
		outer, opened := strings.CutPrefix(userDay3ToolResult(t, review, message), sidecar.HarnessUntrustedBegin+" (from tool mail_read)\n")
		outer, ended := strings.CutSuffix(outer, "\n"+sidecar.HarnessUntrustedEnd)
		if !opened || !ended {
			t.Fatalf("day %d's model result omitted the outer tool fence", review.day)
		}
		if err := json.Unmarshal([]byte(outer), &result); err != nil {
			t.Fatalf("day %d's model saw an invalid mail tool result", review.day)
		}
		// The outer fence breaks the nested MCP markers before rendering.
		innerBegin := strings.ReplaceAll(mcp.McpUntrustedBegin, " ", "_")
		innerEnd := strings.ReplaceAll(mcp.McpUntrustedEnd, " ", "_")
		body, fenced := strings.CutPrefix(result.Data.Text, innerBegin+"\n")
		body, closed := strings.CutSuffix(body, "\n"+innerEnd)
		trustMatches := result.Trust == mcp.McpTrustUntrusted
		idMatches := result.Data.Id == messageId
		repoMatches := result.Data.Repo == self.mailboxId.String()
		bodyMatches := strings.TrimSuffix(body, "\n") == review.body
		if !trustMatches || !idMatches || !repoMatches || !fenced || !closed || !bodyMatches || result.Data.Spam != review.spam {
			t.Fatalf("day %d's model result disagreed: trust=%t id=%t mailbox=%t inner_fence=%t body=%t spam=%t want_spam=%t",
				review.day, trustMatches, idMatches, repoMatches, fenced && closed, bodyMatches, result.Data.Spam, review.spam)
		}
		return
	}
	t.Fatalf("day %d's model reached its next turn without the mail tool result", review.day)
}

// A tool's result as the model read it, without the one line the Harness ends a turn's last result with: what the turn
// cost and how much of the context it fills. Nothing else may follow the result.
func userDay3ToolResult(t testing.TB, review *userDay3Review, message *sidecar.InferMessage) string {
	t.Helper()
	text := message.Text()
	end := strings.LastIndex(text, "\n")
	if end == -1 || !strings.HasPrefix(text[end+1:], "[sidecar] turn ") {
		t.Fatalf("day %d's %s result does not end with the Harness's line on its turn", review.day, message.ToolCallId)
	}
	return text[:end]
}

// The final model call must see the actual unspooled receipt in the member's vault.
func (self *userDay3MailSchedule) modelReviewReceipt(t testing.TB, review *userDay3Review, messages []*sidecar.InferMessage) sidecar.Id {
	t.Helper()
	for _, message := range messages {
		if message == nil || message.Role != sidecar.InferRoleTool || message.ToolCallId != "save" {
			continue
		}
		var result struct {
			Trust mcp.McpTrust `json:"trust"`
			Data  struct {
				EntryId string `json:"entry_id"`
				LogId   string `json:"log"`
				Spooled bool   `json:"spooled"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(userDay3ToolResult(t, review, message)), &result); err != nil || result.Trust != mcp.McpTrustOwn ||
			result.Data.LogId != hex.EncodeToString(self.vaultId.Bytes()) || result.Data.Spooled {
			t.Fatalf("day %d's model did not receive an issued note receipt in its own vault", review.day)
		}
		value, err := hex.DecodeString(result.Data.EntryId)
		if err != nil {
			t.Fatalf("day %d's note receipt did not carry a hex entry ID", review.day)
		}
		id, err := sidecar.IdFromBytes(value)
		if err != nil || id == (sidecar.Id{}) {
			t.Fatalf("day %d's note receipt had no exact entry ID", review.day)
		}
		return id
	}
	t.Fatalf("day %d's model settled without a receipt for its note", review.day)
	return sidecar.Id{}
}
