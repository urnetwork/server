//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-9 (INTEGRATION.md): the plugin for Claude Code, asked for by itself, and what the person's and the team's
// records say of the tasks a session took.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/plugin"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	userAttach9Write   = "write these changes to " + userFlClaude + "'s files and record its config seal?"
	userAttach9Remove  = "Apply these changes and remove the selected install metadata for this instance?"
	userAttach9Later   = "dana-claude-later"
	userAttach9Comment = "\n// Dana's own note.\n"
)

// Dana sets ur up for Claude Code on her laptop, declines the plugin beside it,
// then reads and accepts it by itself. A task from her phone and one an agent
// asked for each leave one entry in her own record, which says who asked and
// nothing of what. The team's half of it, as its Admin reads it, says neither.
// She edits a plugin file, which taints her next session, and the uninstall
// names the file it leaves.
func TestE2eUserAttach9(t *testing.T) {
	withUserAttachDesk(t, &userAttachDeskSettings{CaseId: "ATTACH-9"}, func(ctx context.Context, t testing.TB, desk *userAttachDesk) {
		ledger := openUserAttach9Ledger(ctx, t, desk)
		folder := userAttach9Install(ctx, t, desk)
		desk.laptop.install(t, ctx, userFlCodex)
		tasks := userAttach9Runs(ctx, t, desk)
		userAttach9Disclosed(ctx, t, desk, ledger, tasks)
		userAttach9Changed(ctx, t, desk, folder)
		desk.phone.awaitOffers(t, ctx)
	})
}

// The team's record, which Ana's device takes the members' deposits into and
// Ben, an Admin, reads.
type userAttach9Ledger struct {
	repoId sidecar.Id
	ana    *sidecar.SidecarRecord
	ben    *sidecar.SidecarRecord
}

// Has Ana's device take the members' deposits into the team's record, and Ben, an Admin, read it.
func openUserAttach9Ledger(ctx context.Context, t testing.TB, desk *userAttachDesk) *userAttach9Ledger {
	t.Helper()
	team, ana := desk.team.WorldTeam, desk.team.ana.t3
	ben, invite := userTeam3Admin(ctx, t, desk.world.World, team, ana)
	defer invite.invite.Erase()
	benDevice := userTeamIdpAdmitDevice(t, ctx, team, ben, invite)
	repoId := team.RecordId()
	if _, err := team.Grant(ctx, ana, repoId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("give Ana an ingester on the team's record: %v", err)
	}
	ledger := &userAttach9Ledger{repoId: repoId}
	version := ana.Follower().Client().Pin().GetVersion()
	for _, device := range []*sidecart3.T3Device{ana, benDevice} {
		if _, err := device.Follower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("%s follows the team's record: %v", device.Name, err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s did not receive the team record's key: %v", device.Name, err)
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evsFileModeEvs(t, device)); err != nil {
			t.Fatal(err)
		}
		if device != ana {
			ledger.ben = record
			continue
		}
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		if err := record.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: repoId, Confirmed: true}); err != nil {
			t.Fatalf("Ana turns the team's record on: %v", err)
		}
		ledger.ana = record
	}
	// from here on every entry of Dana's that has a team half deposits it
	for _, device := range []*userFlDevice{desk.phone.device, desk.laptop.device} {
		if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("%s follows the team's record: %v", device.Name, err)
		}
	}
	return ledger
}

// Every regular file under root by its path, with its mode and content.
func userAttach9Files(t testing.TB, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = info.Mode().String() + " " + string(data)
		return err
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// 1. The ordinary install leaves no plugin and says how to ask for it. A no to
// its preview writes nothing. A yes writes the files the preview showed and
// registers none of them. Answers the plugin's folder.
func userAttach9Install(ctx context.Context, t testing.TB, desk *userAttachDesk) string {
	t.Helper()
	laptop := desk.laptop
	folder := filepath.Join(laptop.cli.home, ".ur-claude-plugin")
	absent := func(when string) {
		t.Helper()
		if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s the plugin's folder is there: %v", when, err)
		}
	}
	if plain := laptop.install(t, ctx, userFlClaude); !strings.Contains(plain, "To stage a private, inactive plugin preview, run ur install claude --plugin.") ||
		strings.Contains(plain, folder) {
		t.Errorf("the ordinary install does not leave the plugin to a command of its own:\n%s", plain)
	}
	absent("after the ordinary install")

	before := userAttach9Files(t, laptop.cli.home)
	declined := laptop.cli.converse(ctx, []userFlAnswer{{question: userAttach9Write, reply: "n"}}, "install", userFlClaude, "--plugin")
	if declined.err != nil || !strings.Contains(declined.output, "nothing written") {
		t.Errorf("a no to the plugin ended %v:\n%s", declined.err, declined.output)
	}
	absent("after a no")
	if after := userAttach9Files(t, laptop.cli.home); !maps.Equal(after, before) {
		t.Error("a no to the plugin changed the laptop's files")
	}
	desk.closing.Screens().Showed("laptop", "the declined plugin", declined.output)

	accepted := laptop.install(t, ctx, userFlClaude, "--plugin")
	if !strings.Contains(accepted, "The private Claude plugin preview in ~/.ur-claude-plugin/ is inactive. Registration and activation are separate.") {
		t.Errorf("the plugin's install does not say that it is inactive:\n%s", accepted)
	}
	staged := userAttach9Files(t, folder)
	for _, name := range plugin.ClaudeFiles() {
		path := filepath.Join(folder, filepath.FromSlash(name))
		mode, text, found := strings.Cut(staged[path], " ")
		if !found || mode != "-rw-------" {
			t.Errorf("the accepted plugin's %s is %q", name, mode)
		}
		for _, preview := range []string{declined.output, accepted} {
			if !strings.Contains(preview, path) {
				t.Errorf("the preview does not name %s", path)
			}
			for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
				if !strings.Contains(preview, "+"+line) {
					t.Errorf("the preview does not show %s's line %q", name, line)
				}
			}
		}
	}
	if len(staged) != len(plugin.ClaudeFiles()) {
		t.Errorf("the plugin's folder holds %v", slices.Sorted(maps.Keys(staged)))
	}
	for path, file := range userAttach9Files(t, laptop.cli.home) {
		if !strings.HasPrefix(path, folder+string(filepath.Separator)) && strings.Contains(file, filepath.Base(folder)) {
			t.Errorf("%s registers the inactive plugin", path)
		}
	}
	desk.closing.Screens().Showed("laptop", "the accepted plugin", accepted)
	return folder
}

// One task a session took, and who the laptop has to say asked for it.
type userAttach9Task struct {
	text   string
	thread sidecar.AgentThreadId
	device *userFlDevice
	agent  string
}

// 2. Dana's own task from her phone, and one Codex asked for on the laptop once
// it had read other writers' words, which she approved.
func userAttach9Runs(ctx context.Context, t testing.TB, desk *userAttachDesk) []*userAttach9Task {
	t.Helper()
	gate := desk.installGate(ctx, t)
	claude := desk.openClaude(ctx, t)
	capture := desk.world.T3().Net().Capture()
	tasks := []*userAttach9Task{
		{text: "Tidy the notes' index. " + capture.CanaryText("a started task"), device: desk.phone.device},
		{text: "Say how many notes there are. " + capture.CanaryText("an agent's task"), device: desk.laptop.device},
	}
	thread := func(run string) sidecar.AgentThreadId {
		t.Helper()
		id, err := sidecar.ParseAgentThreadId(run)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	claude.prompt(t, userBot6Text)
	run := desk.send(t, ctx, userFlClaudeSession, tasks[0].text)
	desk.hand(t, ctx, claude, run, tasks[0].text)
	desk.result(t, ctx, claude, run)
	tasks[0].thread = thread(run)

	codex := desk.laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
	desk.phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
	codex.prompt(t, "Have Claude Code count the notes.")
	if listed := userBot6Tool(t, codex, "harness_models", map[string]any{}); listed.Trust != mcp.McpTrustUntrusted {
		t.Errorf("harness_models answers as %s", listed.Trust)
	}
	args := map[string]any{"harness": userFlClaude, "model": "harness/" + userFlClaude + "/" + userFlOwnModels[userFlClaude],
		"task": tasks[1].text, "when_busy": "queue"}
	asked := userBot6Tool(t, codex, "harness_run", args)
	approvalId, err := sidecar.ParseId(asked.Data.ApprovalId)
	if err != nil || asked.Data.Outcome != "approval_pending" {
		t.Fatalf("the agent's task did not wait for Dana: %+v, %v", asked.Data, err)
	}
	if err := flushCaseRecord(ctx, desk.dana.records[1]); err != nil {
		t.Fatal(err)
	}
	item := awaitUserRecordApprovalItem(ctx, t, desk.phone.app.GetApprovals(), approvalId)
	userBot6Approve(ctx, t, desk.userBot6Desk, gate, item, approvalId, tasks[1].text)
	var sent *harnessRunAnswer
	awaitUserHelp(t, ctx, "the approved task leaves", func() bool {
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		sent = userBot6Tool(t, codex, "harness_run", args)
		return sent.Data.Outcome == "sent"
	})
	claude.prompt(t, userBot6Text)
	desk.phone.awaitQueued(t, ctx, sent.Data.Run)
	if handed := claude.finish(t); !strings.Contains(handed, tasks[1].text) {
		t.Errorf("the session's next turn is not the agent's task: %q", handed)
	}
	desk.agent = append(desk.agent, sent.Data.Run)
	desk.closing.Effects().Did(userFlRunEffect, sent.Data.Run)
	desk.result(t, ctx, claude, sent.Data.Run)
	tasks[1].thread = thread(sent.Data.Run)
	from := desk.thread(ctx, t, sent.Data.Run).Messages[0].Message.From
	if from.Person || from.Name == "" {
		t.Errorf("the agent's task came from %+v", from)
	}
	tasks[1].agent = string(from.Name)
	claude.show(t, desk.closing, tasks[0].text, tasks[1].text)
	codex.close(t)
	claude.close(t)
	return tasks
}

// 2. Dana's phone reads one entry for each task in her own record. It names the
// thread, the device, the member, the agent if one asked, and the taint. The
// team's half of the same entry, as Ben reads it, holds none of it, and no other
// entry there tells of a task but the approval of the agent's.
func userAttach9Disclosed(ctx context.Context, t testing.TB, desk *userAttachDesk, ledger *userAttach9Ledger, tasks []*userAttach9Task) {
	t.Helper()
	if err := flushCaseRecord(ctx, desk.dana.records[1]); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	reader := desk.dana.records[0].Reader()
	if err := reader.Sync(ctx, desk.dana.vaultId); err != nil {
		t.Fatalf("read Dana's record on her phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, desk.dana.vaultId, nil); err != nil {
		t.Fatalf("open Dana's record on her phone: %v", err)
	}
	laptopId := desk.laptop.device.Sidecar().Identity().SidecarId
	private := map[sidecar.Id]*userAttach9Task{}
	for _, entry := range reader.Entries(desk.dana.vaultId) {
		if entry.Kind() != sidecar.RecordKindContext {
			continue
		}
		body := &protocol.ContextBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("a context entry does not read: %v", err)
		}
		if body.GetRun() == nil {
			continue
		}
		index := slices.IndexFunc(tasks, func(task *userAttach9Task) bool { return bytes.Equal(body.GetRun().GetThreadId(), task.thread[:]) })
		if index < 0 {
			t.Errorf("the record holds a task nobody sent: %v", body)
			continue
		}
		task := tasks[index]
		// nothing else is in the entry, so no field of it could tell the task
		want := &protocol.ContextBody{Stage: 2, Harness: body.GetHarness(), Run: &protocol.AttachedRun{ThreadId: task.thread[:],
			SidecarId: task.device.Sidecar().Identity().SidecarId.Bytes(), MemberId: task.device.MemberId.Bytes(), Agent: task.agent, Tainted: task.agent != ""}}
		if !proto.Equal(body, want) || body.GetHarness() == "" || len(body.ProtoReflect().GetUnknown()) != 0 {
			t.Errorf("the record says of the task %v, want %v", body, want)
		}
		if !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), laptopId.Bytes()) || entry.State != sidecar.RecordEntryLive {
			t.Errorf("another device than the laptop wrote of the task: %v", entry.Header.Header)
		}
		private[entry.EntryId] = task
	}
	if len(private) != len(tasks) {
		t.Fatalf("the record holds %d entries of %d tasks", len(private), len(tasks))
	}

	// the team's half names the entry it is the half of
	halves := map[sidecar.Id]*protocol.ContextBody{}
	if _, err := desk.team.ana.Sidecar().ConfigFollower().Client().WaitFor(ctx, desk.laptop.device.configVersion()); err != nil {
		t.Fatalf("Ana's device follows the laptop: %v", err)
	}
	awaitUserHelp(t, ctx, "the tasks' halves in the team's record", func() bool {
		if err := ledger.ana.Ingester().Ingest(ctx, ledger.repoId); err != nil {
			t.Fatalf("Ana's device takes in the laptop's deposits: %v", err)
		}
		if err := flushCaseRecord(ctx, ledger.ana); err != nil {
			t.Fatalf("land the laptop's deposits: %v", err)
		}
		if err := ledger.ben.Reader().Sync(ctx, ledger.repoId); err != nil {
			t.Fatalf("Ben reads the team's record: %v", err)
		}
		if _, err := ledger.ben.Reader().FetchBodies(ctx, ledger.repoId, nil); err != nil {
			t.Fatalf("Ben opens the team's record: %v", err)
		}
		for _, entry := range ledger.ben.Reader().Entries(ledger.repoId) {
			refs := entry.Header.Header.GetContent()
			if entry.Kind() != sidecar.RecordKindContext || len(refs) != 1 {
				continue
			}
			entryId := sidecar.Id(refs[0].GetObjectId())
			if private[entryId] == nil {
				continue
			}
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || len(entry.Body) == 0 {
				t.Fatalf("Ben cannot open the half of a task's entry: %v", err)
			}
			halves[entryId] = body
		}
		return len(halves) == len(private)
	})
	for entryId, body := range halves {
		if want := (&protocol.ContextBody{Stage: 2, Harness: body.GetHarness()}); !proto.Equal(body, want) {
			t.Errorf("the team's record says of the task in %s: %v", private[entryId].thread, body)
		}
	}
	// An approval stands whole in the team's record, since an approver reads what
	// it is for (RECORD.md 4.2), so these four kinds may name the agent's task.
	approvals := []sidecar.RecordKind{sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalCancel, sidecar.RecordKindApprovalUse}
	for _, entry := range ledger.ben.Reader().Entries(ledger.repoId) {
		for _, task := range tasks {
			if task.agent != "" && slices.Contains(approvals, entry.Kind()) {
				continue
			}
			if bytes.Contains(entry.Body, task.thread[:]) || bytes.Contains(entry.Body, []byte(task.thread.String())) || bytes.Contains(entry.Body, []byte(task.text)) {
				t.Errorf("the team's %s entry tells of a task", entry.Kind())
			}
		}
	}
}

// 1. Dana adds a line of her own to a plugin file. The session before it had no
// changed config, and the next one's run is tainted by it. The uninstall names
// the file, and takes away the rest.
func userAttach9Changed(ctx context.Context, t testing.TB, desk *userAttachDesk, folder string) {
	t.Helper()
	laptop := desk.laptop
	run := func(sessionId string) *sidecar.RunFile {
		t.Helper()
		runs, err := laptop.runs.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(runs, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, sessionId) })
		if index < 0 {
			t.Fatalf("the laptop has no run of the session %s", sessionId)
		}
		return runs[index]
	}
	if before := run(userFlClaudeSession); slices.Contains(before.TaintReasons, sidecar.RunTaintConfigChanged) {
		t.Errorf("the session under the accepted plugin is tainted by %v", before.TaintReasons)
	}
	changed := filepath.Join(folder, "mod.js")
	data, err := os.ReadFile(changed)
	if err != nil {
		t.Fatal(err)
	}
	edited := string(data) + userAttach9Comment
	if err := os.WriteFile(changed, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	later := laptop.open(t, ctx, userFlClaude, userAttach9Later, "claude")
	later.prompt(t, userBot6Text)
	if handed := later.finish(t); handed != "" {
		t.Errorf("the later session was handed %q", handed)
	}
	if after := run(userAttach9Later); !after.Tainted || !slices.Contains(after.TaintReasons, sidecar.RunTaintConfigChanged) {
		t.Errorf("the session under the changed plugin is tainted %t by %v", after.Tainted, after.TaintReasons)
	}
	later.close(t)

	removed := laptop.cli.converse(ctx, []userFlAnswer{{question: userAttach9Remove, reply: "y"}}, "uninstall", userFlClaude)
	if removed.err != nil || strings.Count(removed.output, "keeping changed Claude plugin file ") != 1 ||
		!strings.Contains(removed.output, "keeping changed Claude plugin file \""+changed+"\"") {
		t.Errorf("the uninstall ended %v and does not name the changed file alone:\n%s", removed.err, removed.output)
	}
	if left := userAttach9Files(t, folder); !maps.Equal(left, map[string]string{changed: "-rw------- " + edited}) {
		t.Errorf("the uninstall left %v", slices.Sorted(maps.Keys(left)))
	}
	desk.closing.Screens().Showed("laptop", "the uninstall", removed.output)
}
