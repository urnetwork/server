//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-2 uses a clock and a standing-grant fixture for the pending Programs
// API. Each launched digest uses a native Harness with the shipped MCP tools,
// signed member record, hosted mailbox, and separately enrolled SDK phone.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	prog2NotebookPath = "notebook/rehearsal.md"
	prog2NotebookText = "Bring the blue score."
	prog2Digest       = "The studio sent a rehearsal invitation. Bring the blue score. Review the optional visit before booking it."
	prog2Recipient    = "sam-digest@sender.example"
	prog2Disclosure   = "fixture disclosure 1"
	prog2CatchUp      = 6 * time.Hour
	prog2PauseLimit   = 24 * time.Hour
)

// Waking inside the window runs the private digest to completion. Its mailing
// counterpart uses the same sources and stops at the real phone approval.
func TestE2eUserProg2(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserProg2StockRun(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		data := newUserProg2Data(ctx, t, world, space)
		defer data.phone.close(t)
		runner := data.runner.Sidecar()
		runnerId := runner.Identity().SidecarId
		phone := data.phone.app.Core()
		first := time.Date(2026, time.March, 7, 7, 0, 0, 0, data.zone)
		second := first.AddDate(0, 0, 1)
		if !first.Equal(time.Date(2026, time.March, 7, 12, 0, 0, 0, time.UTC)) ||
			!second.Equal(time.Date(2026, time.March, 8, 11, 0, 0, 0, time.UTC)) {
			t.Fatal("the 07:00 cadence did not follow the approved zone across daylight saving")
		}
		clock := sidecartest.NewFakeClock(first.Add(-time.Minute))
		tools := []string{"mail_list", "mail_read", "evs_read", "record_append"}
		private := userProg2Manifest{Name: "morning digest", Tools: tools}
		mailing := userProg2Manifest{Name: "mailed digest", Tools: tools, OutwardTool: "mail_send", Recipients: []string{prog2Recipient}}
		privateGrant := userProg2Grant{Runner: runnerId, Manifest: private.digest(), Disclosure: prog2Disclosure, RunNanoUsd: 100, MonthNanoUsd: 300}
		mailGrant := privateGrant
		mailGrant.Manifest = mailing.digest()
		occurrence := userProg2Occurrence{due: first, grant: privateGrant}
		if state := occurrence.start(clock.Now(), private, prog2Disclosure, runnerId, true, false, 60, 0); state != prog2NotDue {
			t.Fatalf("before 07:00 the fixture returned %s", state)
		}
		clock.AdvanceTo(first.Add(30 * time.Minute))
		if state := occurrence.start(clock.Now(), private, prog2Disclosure, runnerId, false, false, 60, 0); state != prog2Asleep {
			t.Fatalf("the sleeping runner's occurrence became %s", state)
		}
		// The runner now views its clock in another zone. The approved time is unchanged.
		travelZone, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			t.Fatal(err)
		}
		if state := occurrence.start(clock.Now().In(travelZone), private, prog2Disclosure, runnerId, true, false, 60, 0); state != prog2Running {
			t.Fatalf("the waking runner's in-window occurrence became %s", state)
		}
		changes := make(chan *sidecar.EvsRepoChange, 32)
		phoneEvs := phone.EvsClient()
		if phoneEvs == nil {
			t.Fatal("the enrolled phone has no vault client")
		}
		unsubscribe := phoneEvs.AddRepoChangeListener(&data.vaultId, func(change *sidecar.EvsRepoChange) {
			copy := *change
			select {
			case changes <- &copy:
			default:
			}
		})
		defer unsubscribe()
		lease, err := phoneEvs.Repo(data.vaultId).Subscribe(ctx, &sidecar.EvsSubscribeArgs{})
		if err != nil {
			t.Fatalf("lease all signed streams of the phone's vault: %v", err)
		}
		defer lease.Close()
		privateRun := runUserProg2Digest(ctx, t, data, private, privateGrant, 34001)
		defer privateRun.close()
		note := verifyUserProg2Note(ctx, t, data.writer.Reader(), data.vaultId, privateRun.runId, runnerId)
		awaitUserProg2Change(ctx, t, changes, data.writer.Reader(), note, runnerId)
		phoneNote := verifyUserProg2Note(ctx, t, data.phoneRecord.Reader(), data.vaultId, privateRun.runId, runnerId)
		if phoneNote.EntryId != note.EntryId || phoneNote.Leaf != note.Leaf {
			t.Fatal("the phone's notification did not lead to the same signed digest")
		}
		occurrence.state = prog2Completed
		if state := occurrence.start(clock.Now(), private, prog2Disclosure, runnerId, true, false, 60, 0); state != prog2Handled {
			t.Fatalf("the same due occurrence could start twice: %s", state)
		}
		checkUserRecordOutboxCount(ctx, t, data.outbox, 0)
		t.Log("the in-window digest used the signed notebook and untrusted mail, and the phone opened its verified record after the vault change")
		if qualification.at(prog2StockNotified) {
			qualification.checkDigest(ctx, t, world, data, phoneNote, privateRun.runId)
		}

		mailOccurrence := userProg2Occurrence{due: first, grant: mailGrant}
		if state := mailOccurrence.start(clock.Now(), mailing, prog2Disclosure, runnerId, true, false, 60, 60); state != prog2Running {
			t.Fatalf("the mailed digest's accepted occurrence became %s", state)
		}
		mailRun := runUserProg2Digest(ctx, t, data, mailing, mailGrant, 34003)
		defer mailRun.close()
		draft := userRecordApprovalDraft{From: data.from, To: slices.Clone(mailing.Recipients), Subject: "Morning digest", Text: prog2Digest}
		approvalId := userRecordApprovalAsk(ctx, t, mailRun.session, draft)
		mailOccurrence.pause(clock.Now(), prog2ApprovalPending)
		checkUserRecordOutboxCount(ctx, t, data.outbox, 0)
		if err := data.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := data.writer.ApprovalNotices().Pass(ctx); err != nil {
			t.Fatal(err)
		}
		readUserRecordApprovalNotice(ctx, t, phoneEvs.Repo(data.vaultId), approvalId)
		phoneApprovals := data.phone.app.GetApprovals()
		shown := awaitUserRecordApprovalItem(ctx, t, phoneApprovals, approvalId)
		request := checkUserRecordApprovalRequest(ctx, t, data.phoneRecord, shown, approvalId, mailRun.runId, draft)
		t.Log("PROG-2 the phone verified the held outgoing digest's signed approval request")
		if qualification.at(prog2StockPending) {
			qualification.checkDigest(ctx, t, world, data, phoneNote, privateRun.runId)
		}
		if state := mailOccurrence.status(clock.Now().Add(prog2PauseLimit - time.Millisecond)); state != prog2ApprovalPending {
			t.Fatalf("the paused occurrence ended before its limit: %s", state)
		}
		clock.Advance(prog2PauseLimit)
		if state := mailOccurrence.status(clock.Now()); state != prog2PausedTimeout {
			t.Fatalf("the waiting occurrence did not stop at its limit: %s", state)
		}
		mailRun.close()
		approveUserRecordAction(ctx, t, phoneApprovals, data.phoneRecord, data.writer,
			data.gate, approvalId, sdk.SidecarDecisionDeny, phone.Identity().SidecarId, request)
		checkUserRecordOutboxCount(ctx, t, data.outbox, 0)
		t.Log("the real mail tool held the tainted outgoing draft even for its approved recipient, and the distinct phone signed the denial")
		if qualification.at(prog2StockDenied) {
			qualification.checkDigest(ctx, t, world, data, phoneNote, privateRun.runId)
		}

		missed := userProg2Occurrence{due: first, grant: privateGrant}
		if state := missed.start(clock.Now(), private, prog2Disclosure, runnerId, true, false, 60, 0); state != prog2Missed {
			t.Fatalf("an occurrence a day old could run: %s", state)
		}
		changed := private
		changed.Tools = append(slices.Clone(private.Tools), "record_query")
		for _, test := range []struct {
			manifest   userProg2Manifest
			disclosure string
			cost, used uint64
			want       userProg2State
		}{
			{private, prog2Disclosure, 100, 200, prog2Running},
			{private, prog2Disclosure, 101, 0, prog2Budget},
			{private, prog2Disclosure, 100, 201, prog2Budget},
			{changed, prog2Disclosure, 60, 0, prog2Changed},
			{private, "fixture disclosure 2", 60, 0, prog2DisclosureRequired},
		} {
			next := userProg2Occurrence{due: second, grant: privateGrant}
			if state := next.start(clock.Now(), test.manifest, test.disclosure, runnerId, true, false, test.cost, test.used); state != test.want {
				t.Fatalf("the changed schedule fixture gave %s, wanted %s", state, test.want)
			}
		}
		privateRun.close()
		follower := phone.ConfigFollower().Client()
		revokeCloudIndexerFixtureDevice(ctx, t, phone, follower, runnerId)
		row := follower.State().Sidecar(runnerId)
		revoked := row != nil && row.Row.GetRevokedAt() != 0
		next := userProg2Occurrence{due: second, grant: privateGrant}
		if state := next.start(clock.Now(), private, prog2Disclosure, runnerId, true, revoked, 60, 0); state != prog2Revoked {
			t.Fatalf("the fixture would launch on a revoked runner: %s", state)
		}
		t.Log("PROG-2 the fixture refused another occurrence after the phone's signed runner revocation")
		if qualification != nil {
			qualification.finish(t, world)
		}
	})
}

// The two runs share this signed notebook, mail invitation, calendar zone and
// member vault. The phone is enrolled independently of the desktop runner.
type userProg2Data struct {
	runner      *sidecart3.T3Device
	phone       *userSdkPhone
	writer      *sidecar.SidecarRecord
	phoneRecord *sidecar.SidecarRecord
	gate        *sidecar.ApprovalGate
	vaultId     sidecar.Id
	notebookId  sidecar.Id
	outbox      sidecar.SmtpMailbox
	zone        *time.Location
	from        string
	mailId      string
	calendar    string
}

// Reuses the hosted mail approval and calendar invitation fixtures with one
// synthetic workspace. No outbound SMTP worker starts in this world.
func newUserProg2Data(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace) (data *userProg2Data) {
	t.Helper()
	mailSettings := defaultWorldSmokeMailSettings()
	network, err := world.AddNetwork(ctx, "sam-digest", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner, receiver := network.Owner(), network.Clients[1]
	if err := worldAgeNetwork(ctx, network.NetworkId, mailSettings.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
		t.Fatal(err)
	}
	policy := `{"evidenceDefault":["device"],"grants":[` + strings.Join(mailSettings.AclGrants, ",") + `]}`
	if _, err := world.SaveAclPolicy(ctx, network, runner, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
		t.Fatal(err)
	}
	phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
	defer func() {
		if data == nil {
			phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, runner, phone.app)
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	notebookId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId, notebookId)
	if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, runner.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	running := runner.Sidecar()
	writer, err := running.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(runner.Follower().Client(), running.EvsClient()); err != nil {
		t.Fatal(err)
	}
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	phoneRecord, err := phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.EvsClient().Repo(notebookId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: prog2NotebookPath, Content: strings.NewReader(prog2NotebookText), Size: int64(len(prog2NotebookText)),
	}); err != nil {
		t.Fatal(err)
	}
	gate, err := world.InstallApprovalGate(ctx, runner)
	if err != nil {
		t.Fatal(err)
	}
	ownerMail, err := world.StartMail(ctx, runner, false, mailSettings.Mail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, runner, ownerMail, mailSettings.Mail); err != nil {
		t.Fatal(err)
	}
	if err := worldAgeMailEnable(ctx, network.NetworkId, mailSettings.SenderMailAge); err != nil {
		t.Fatal(err)
	}
	from := userRecordApprovalAlias(ctx, t, ownerMail, writer, gate, phone.app)
	receiverMail, err := world.StartMail(ctx, receiver, true, mailSettings.Mail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.AwaitMailReceiver(ctx, receiver, receiverMail, mailSettings.Mail); err != nil {
		t.Fatal(err)
	}
	outbox, err := ownerMail.SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}
	mailbox := &worldSmokeMailbox{Network: network, Address: from, Reader: runner, Mail: ownerMail}
	calendarNow := time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)
	message := userCalendarDeliver(ctx, t, world, mailbox, receiver, mailSettings.Mail, calendarNow)
	mailId, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	zone, calendar := userProg2Calendar(ctx, t, runner, message)
	return &userProg2Data{runner: runner, phone: phone, writer: writer, phoneRecord: phoneRecord, gate: gate,
		vaultId: vaultId, notebookId: notebookId, outbox: outbox, zone: zone, from: from,
		mailId: fmt.Sprintf("%s/%s", sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), mailId), calendar: calendar}
}

// Gets the configured time zone from Sam's sealed calendar link and opens the
// invitation's real MIME attachment. The digest needs no provider mutation.
func userProg2Calendar(ctx context.Context, t testing.TB, device *sidecart3.T3Device, message *WorldMailMessage) (*time.Location, string) {
	t.Helper()
	links, err := device.Sidecar().CalendarLinkStore()
	if err != nil {
		t.Fatal(err)
	}
	link, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{
		Confirmed: true, Label: "personal", Form: sidecar.CalendarLinkFormCaldav,
		Url:      "https://" + computetest.FakeCalendarCaldavHost + "/dav/sam/calendars/personal/",
		Username: "sam", Secret: []byte(userCalendarPassword), Calendar: &sidecar.CalendarLinkCalendar{Name: "Personal"},
		Account: "https://" + computetest.FakeCalendarCaldavHost + "/dav/sam/", TimeZone: userCalendarZone, Default: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	standing, err := links.List(ctx)
	if err != nil || len(standing) != 1 || standing[0].RepoId != link.RepoId || standing[0].Link.TimeZone != userCalendarZone {
		t.Fatalf("the signed calendar link did not retain its zone: %v", err)
	}
	zone, err := time.LoadLocation(standing[0].Link.TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultCalendarSettings()
	caps := sidecar.NewCalendarIcsCaps(settings, settings.InvitationMaxByteCount, settings.InvitationEventMaxCount)
	invitation, err := sidecar.CalendarParseInvitation(userCalendarReadAttachment(ctx, t, device, message), &sidecar.CalendarInvitationArgs{Caps: caps, Zone: zone})
	if err != nil || !slices.ContainsFunc(invitation.Events, func(event *sidecar.CalendarInvitationEvent) bool { return event.Title == userCalendarKeep }) {
		t.Fatalf("the signed mailbox's calendar attachment did not identify the rehearsal: %v", err)
	}
	return zone, userCalendarKeep
}

// An occurrence's immutable program scope. Provider disclosures and budget
// lines have their own snapshot fields, since they may change independently.
type userProg2Manifest struct {
	Name        string
	Tools       []string
	OutwardTool string
	Recipients  []string
}

// The sole manifest hash this fixture grant covers.
func (self userProg2Manifest) digest() [sha256.Size]byte {
	encoded, err := json.Marshal(self)
	if err != nil {
		panic(err)
	}
	return sha256.Sum256(encoded)
}

// A person's selected runner, manifest, disclosure and caps in the standing
// approval fixture. No kind-29 product approval exists yet.
type userProg2Grant struct {
	Runner       sidecar.Id
	Manifest     [sha256.Size]byte
	Disclosure   string
	RunNanoUsd   uint64
	MonthNanoUsd uint64
}

// The one occurrence clock fixture needs no goroutine or wall-clock wait.
type userProg2Occurrence struct {
	due        time.Time
	grant      userProg2Grant
	state      userProg2State
	pauseUntil time.Time
}

type userProg2State string

const (
	prog2NotDue             userProg2State = "not_due"
	prog2Asleep             userProg2State = "asleep"
	prog2Missed             userProg2State = "missed"
	prog2Running            userProg2State = "running"
	prog2Completed          userProg2State = "completed"
	prog2Handled            userProg2State = "already_handled"
	prog2Changed            userProg2State = "manifest_changed"
	prog2Budget             userProg2State = "budget"
	prog2DisclosureRequired userProg2State = "disclosure_required"
	prog2Revoked            userProg2State = "runner_revoked"
	prog2ApprovalPending    userProg2State = "approval_pending"
	prog2PausedTimeout      userProg2State = "paused_timeout"
)

// Dispatches only a due, awake occurrence with current grants. Estimate and
// month-to-date spend are explicit fixture inputs, independent of local inference.
func (self *userProg2Occurrence) start(now time.Time, manifest userProg2Manifest, disclosure string, runnerId sidecar.Id,
	awake, revoked bool, estimate, monthSpent uint64) userProg2State {
	switch {
	case self.state != "":
		return prog2Handled
	case now.Before(self.due):
		return prog2NotDue
	case !awake:
		return prog2Asleep
	case now.Sub(self.due) > prog2CatchUp:
		self.state = prog2Missed
	case revoked || runnerId != self.grant.Runner:
		self.state = prog2Revoked
	case manifest.digest() != self.grant.Manifest:
		self.pause(now, prog2Changed)
	case disclosure != self.grant.Disclosure:
		self.pause(now, prog2DisclosureRequired)
	case estimate > self.grant.RunNanoUsd || monthSpent > self.grant.MonthNanoUsd || estimate > self.grant.MonthNanoUsd-monthSpent:
		self.pause(now, prog2Budget)
	default:
		self.state = prog2Running
	}
	return self.state
}

// Holds an occurrence until the test clock reaches its chosen pause limit.
func (self *userProg2Occurrence) pause(now time.Time, reason userProg2State) {
	self.state = reason
	self.pauseUntil = now.Add(prog2PauseLimit)
}

// Stops a paused occurrence once, on its wall-clock deadline.
func (self *userProg2Occurrence) status(now time.Time) userProg2State {
	if !self.pauseUntil.IsZero() && !now.Before(self.pauseUntil) {
		self.state = prog2PausedTimeout
	}
	return self.state
}

// The test-only relay uses the Harness's own run file. The production MCP
// binder then applies input taint and writes the signed actions to that run.
type userProg2Runs struct {
	*sidecar.RunStore
	process sidecar.ProcessIdentity
}

// Hosts the product's existing process association without spawning a CLI process.
func (self *userProg2Runs) Create(ctx context.Context, run *sidecar.RunFile) error {
	stamped := *run
	stamped.ProcessId, stamped.ProcessStartMillis = self.process.Pid, self.process.StartMillis
	return self.RunStore.Create(ctx, &stamped)
}

// A real Harness and its in-process tool transport, both bound to one run.
type userProg2Run struct {
	runId   sidecar.Id
	session *mcpclient.ClientSession
	close   func()
}

// The scripted model reads the actual tool results before filing the note.
// Mailing is a separate continuation at the fixture's schedule boundary.
func runUserProg2Digest(ctx context.Context, t testing.TB, data *userProg2Data, manifest userProg2Manifest, grant userProg2Grant, processId int) (run *userProg2Run) {
	t.Helper()
	running := data.runner.Sidecar()
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	agentsTools, err := running.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	prompt := "Write the morning digest for the " + data.calendar + " from Sam's notebook and unread mail."
	steps := []userBotFileStep{
		{id: "notebook", name: "evs_read", args: map[string]any{"repo": data.notebookId.String(), "path": prog2NotebookPath}, result: prog2NotebookText},
		{id: "inbox", name: "mail_list", args: map[string]any{"unread": true}, result: data.mailId},
		{id: "invitation", name: "mail_read", args: map[string]any{"id": data.mailId}, result: userCalendarBody},
		{id: "digest", name: "record_append", args: map[string]any{"kind": "note", "text": prog2Digest}, result: "entry_id"},
	}
	model := newUserBotFileModel(t, userBotFileTurns(t, prompt, "Saved the digest.", steps))
	router, err := sidecar.NewInferRouterForTest(&sidecar.InferRouterForTestArgs{Manifest: model.Manifest(), Engine: model})
	if err != nil {
		t.Fatal(err)
	}
	process := sidecar.ProcessIdentity{Pid: processId, StartMillis: time.Now().UnixMilli()}
	bridge := &userProg2ToolBridge{t: t, runs: runs}
	specs := map[string]*sidecar.HarnessToolSpec{}
	for _, name := range manifest.Tools {
		tool := &userProg2Tool{name: name, bridge: bridge}
		specs[name] = &sidecar.HarnessToolSpec{Name: name, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
			New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return tool, nil }}
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	settled := make(chan *sidecar.HarnessEvent, 1)
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings:        settings,
		Router:          router,
		Journal:         sources.Journal,
		Runs:            &userProg2Runs{RunStore: runs, process: process},
		Tools:           specs,
		Skill:           sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{Client: running.AgentsClient, Tools: agentsTools, Harness: "ur-harness test"}),
		WorkspaceParent: t.TempDir(),
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			if event.Type == sidecar.HarnessEventAgentSettled {
				select {
				case settled <- event:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	closeMcp := func() {}
	closeRun := sync.OnceFunc(func() {
		harness.Close()
		closeMcp()
	})
	defer func() {
		if run == nil {
			closeRun()
		}
	}()
	sources.Bind(harness)
	budget := &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: grant.RunNanoUsd, MonthNanoUsd: grant.MonthNanoUsd}
	name := "sam-digest"
	if len(manifest.Recipients) != 0 {
		name = "sam-mailed-digest"
	}
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName,
		Tools: manifest.Tools, Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	runId := agent.Run().Id()
	session, closeMcp := userProg2Mcp(ctx, t, data.runner, process, agent.Name(), runId)
	bridge.session, bridge.runId = session, runId
	if agent.Run().Tainted() {
		t.Fatal("the fresh run was tainted before it read outside mail")
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	var stopReason, stopError string
	select {
	case event := <-settled:
		event.Decode("stopReason", &stopReason)
		event.Decode("errorMessage", &stopError)
	default:
		t.Error("the native Harness returned idle without a settled event")
	}
	if stopReason != sidecar.HarnessStopEnded {
		t.Errorf("the native Harness stopped with %q, %s", stopReason, stopError)
	}
	calls := model.Calls()
	for i, call := range calls {
		request := call.Request
		if call.Err != nil {
			var lastRole sidecar.InferRole
			var lastTool string
			if request != nil && len(request.Messages) > 0 {
				if last := request.Messages[len(request.Messages)-1]; last != nil {
					lastRole, lastTool = last.Role, last.ToolCallId
				}
			}
			t.Errorf("native model call %d matched turn %d, last message role %q and tool call %q, error %v", i+1, call.Turn, lastRole, lastTool, call.Err)
		}
		if request == nil || request.RunId == nil || *request.RunId != runId || request.Budget == nil ||
			request.Budget.Kind != sidecar.InferBudgetHarness || request.Budget.Id != budget.Id {
			t.Errorf("native model call %d lost the run or its standing fixture budget reference", i+1)
		}
	}
	if remaining := model.Remaining(); remaining != 0 || len(calls) != len(steps)+1 {
		t.Errorf("the model made %d calls, wanted %d, with %d scripted turns remaining", len(calls), len(steps)+1, remaining)
	}
	if !userProg2ModelSawResult(calls, "notebook", prog2NotebookText) {
		t.Error("the model saw no signed notebook content in the notebook tool result")
	}
	if !userProg2ModelSawResult(calls, "invitation", userCalendarBody) {
		t.Error("the model saw no outside invitation body in the mail tool result")
	}
	stored, err := runs.Get(runId)
	if err != nil {
		t.Errorf("open the stored digest run: %v", err)
	} else if !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Errorf("the stored digest run has tainted=%t with reasons %v", stored.Tainted, stored.TaintReasons)
	}
	if t.Failed() {
		t.FailNow()
	}
	if err := data.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return &userProg2Run{runId: runId, session: session, close: closeRun}
}

// Confirms the model took the named tool's result itself.
func userProg2ModelSawResult(calls []*computetest.ScriptedCall, toolId, wanted string) bool {
	for _, call := range calls {
		if call.Request != nil && slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool {
			return message != nil && message.Role == sidecar.InferRoleTool && message.ToolCallId == toolId && strings.Contains(message.Text(), wanted)
		}) {
			return true
		}
	}
	return false
}

// The relay is wired before the first prompt and remains fixed for its run.
type userProg2ToolBridge struct {
	t       testing.TB
	session *mcpclient.ClientSession
	runs    *sidecar.RunStore
	runId   sidecar.Id
}

// The native bot's missing mail integration uses a narrowly registered test
// relay. The same path supplies the other tools so their ledger sees one run.
type userProg2Tool struct {
	name   string
	bridge *userProg2ToolBridge
}

func (self *userProg2Tool) Name() string { return self.name }
func (self *userProg2Tool) Description() string {
	return "Call the hosted tool through the enrolled sidecar."
}
func (self *userProg2Tool) Schema() []byte { return []byte(`{"type":"object"}`) }
func (self *userProg2Tool) Mode() string   { return sidecar.HarnessToolSequential }

// Mail sending is outside this relay. The note alone is an internal write.
func (self *userProg2Tool) Tier() string {
	if self.name == "record_append" {
		return sidecar.HarnessToolTierWrite
	}
	return sidecar.HarnessToolTierRead
}

// Sends ordinary tool arguments to MCP and propagates the real trust result.
func (self *userProg2Tool) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	result, err := self.call(ctx, args)
	if err != nil {
		self.bridge.t.Logf("MCP %s failed: %v", self.name, err)
	}
	return result, err
}

// Checks MCP's write-ahead taint before handing the result to the Harness.
func (self *userProg2Tool) call(ctx context.Context, args []byte) (*sidecar.HarnessToolResult, error) {
	var arguments map[string]any
	if err := json.Unmarshal(args, &arguments); err != nil {
		return nil, fmt.Errorf("the scripted arguments do not fit an object: %T", err)
	}
	if self.name == "mail_list" {
		before, err := self.bridge.runs.Get(self.bridge.runId)
		if err != nil {
			return nil, fmt.Errorf("open the stored run before mail: %w", err)
		}
		if before.Tainted || len(before.TaintReasons) != 0 {
			return nil, fmt.Errorf("the notebook read left run taint before the first mail result: %v", before.TaintReasons)
		}
	}
	reply, err := self.bridge.session.CallTool(ctx, &mcpclient.CallToolParams{Name: self.name, Arguments: arguments})
	if err != nil {
		var wire *jsonrpc.Error
		if errors.As(err, &wire) {
			return nil, fmt.Errorf("MCP refusal %d: %s", wire.Code, wire.Message)
		}
		return nil, fmt.Errorf("MCP transport error %T", err)
	}
	if reply == nil || reply.IsError {
		return nil, errors.New("MCP returned no successful tool result")
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Trust     mcp.McpTrust    `json:"trust"`
		Data      json.RawMessage `json:"data"`
		Truncated bool            `json:"truncated"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, fmt.Errorf("MCP returned an invalid result envelope: %T", err)
	}
	if len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) || envelope.Truncated {
		return nil, fmt.Errorf("MCP returned no complete tool data, truncated=%t", envelope.Truncated)
	}
	switch self.name {
	case "mail_list", "mail_read":
		if envelope.Trust != mcp.McpTrustUntrusted {
			return nil, fmt.Errorf("MCP marked outside mail as %q", envelope.Trust)
		}
		stored, err := self.bridge.runs.Get(self.bridge.runId)
		if err != nil {
			return nil, fmt.Errorf("open the stored run after mail: %w", err)
		}
		if !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
			return nil, errors.New("MCP returned outside mail before writing its taint to the run")
		}
		self.bridge.t.Logf("MCP %s returned untrusted mail after durable run taint", self.name)
		return &sidecar.HarnessToolResult{Text: string(encoded), Trust: sidecar.HarnessToolUntrusted}, nil
	default:
		if envelope.Trust != mcp.McpTrustOwn {
			return nil, fmt.Errorf("MCP marked the runner's own notebook or note receipt as %q", envelope.Trust)
		}
	}
	self.bridge.t.Logf("MCP %s returned the runner's own data", self.name)
	return &sidecar.HarnessToolResult{Text: string(encoded), Trust: sidecar.HarnessToolTrusted}, nil
}

// userProg2McpOver a device of the world.
func userProg2Mcp(ctx context.Context, t testing.TB, device *sidecart3.T3Device, process sidecar.ProcessIdentity, agent string, runId sidecar.Id) (*mcpclient.ClientSession, func()) {
	t.Helper()
	return userProg2McpOver(ctx, t, device.Sidecar(), device.Settings, device.Follower().AclEngine(), process, agent, runId)
}

// Opens the same public MCP catalog as TOOL-3 over a running core, with a synthetic process table
// pointing at the actual Harness run registered just before this connection.
func userProg2McpOver(ctx context.Context, t testing.TB, running *sidecar.Sidecar, coreSettings *sidecar.SidecarSettings, engine *sidecar.AclEngine,
	process sidecar.ProcessIdentity, agent string, runId sidecar.Id) (*mcpclient.ClientSession, func()) {
	t.Helper()
	relay := sidecar.ProcessIdentity{Pid: process.Pid + 1, StartMillis: process.StartMillis + 1}
	settings := mcp.NewMcpServerSettings(coreSettings, sidecar.Version)
	settings.Clock = sidecartest.NewFakeClock(coreSettings.ClockOrReal().Now())
	settings.Processes = userCalendarProcessTable{
		process.Pid: {Identity: process, Name: "digest-test"},
		relay.Pid:   {Identity: relay, Name: "ur", ParentPid: process.Pid},
	}
	evs := running.EvsClient()
	if evs == nil {
		t.Fatal("the enrolled runner has no EVS client for the MCP notebook")
	}
	daemon := &agentsMcpDaemon{networkId: running.Identity().NetworkId, network: mcp.McpEvsNetworkOf(running, engine, evs)}
	server := mcp.NewMcpServer(daemon, settings)
	server.Binder().SetConfigCheck(func(context.Context, string, string) (bool, error) { return false, nil })
	bound, err := server.Binder().RunForPid(ctx, daemon.network, relay.Pid)
	if err != nil {
		t.Fatalf("resolve the native Harness run from its MCP relay: %v", err)
	}
	if bound == nil || *bound != runId {
		t.Fatal("the MCP relay's process does not resolve to the native Harness run")
	}
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: sidecar.HarnessRunHarnessName, Agent: agent, PeerPid: int64(relay.Pid),
		}, serverConn)
	}()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "program-digest", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	closeMcp := func() {
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		<-done
	}
	if err != nil {
		closeMcp()
		t.Fatal(err)
	}
	return session, closeMcp
}

// Opens the exact digest from the encrypted, verified member log.
func verifyUserProg2Note(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, vaultId, runId, runnerId sidecar.Id) *sidecar.RecordReadEntry {
	t.Helper()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	var found *sidecar.RecordReadEntry
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindNote)
	for _, entry := range entries {
		if !bytes.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
			continue
		}
		var note protocol.CoordinationBody
		if found != nil || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || !entry.Flagged ||
			!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), runnerId.Bytes()) || proto.Unmarshal(entry.Body, &note) != nil || note.GetText() != prog2Digest {
			t.Fatal("the digest run did not write exactly one signed, tainted summary to the member vault")
		}
		found = entry
	}
	if found == nil {
		t.Fatal("the completed digest has no verified vault note")
	}
	return found
}

// The phone's actual EVS notification must name the stream push carrying the
// digest. A program-specific completion card remains a product follow-up.
func awaitUserProg2Change(ctx context.Context, t testing.TB, changes <-chan *sidecar.EvsRepoChange,
	reader *sidecar.RecordReader, note *sidecar.RecordReadEntry, runnerId sidecar.Id) {
	t.Helper()
	streams, complete := reader.Streams(note.LogId)
	if !complete {
		t.Fatal("the digest writer has not verified the vault streams")
	}
	var refId sidecar.Id
	var version uint64
	for _, stream := range streams {
		if stream.StreamSidecarId != runnerId {
			continue
		}
		for _, push := range stream.Pushes {
			if slices.ContainsFunc(push.Leaves, func(leaf sidecar.RecordReadPushLeaf) bool { return leaf.Leaf == note.Leaf }) {
				refId, version = stream.RefId, push.Version
				break
			}
		}
	}
	if version == 0 {
		t.Fatal("the digest note was absent from the writer's signed stream")
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		select {
		case change := <-changes:
			if change.RepoId == note.LogId && change.RefId == refId && change.Version == version && change.SignerSidecarId == runnerId && !change.Gap {
				return
			}
		case <-wait.Done():
			t.Fatalf("the phone did not observe the signed digest push: %v", wait.Err())
		}
	}
}
