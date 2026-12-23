//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3, `ur enclave held` and `ur enclave release`: what an untrusted run wrote to a shared repo stays out of the
// enclave's container until Dana releases that version at her computer, over the world of user_enclave_world_test.go.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func TestE2eUserEnc3Held(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	closing := newCaseClose(t, "ENC-3", nil)
	settings := newUserEncSettings("dana-enc3-held")
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.SignsAgents = newUserTeeEnclaves(t), true
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name    = "studio"
			path    = "notes/hem.txt"
			invited = "The hyssop canary: the tailor's fitting"
			first   = "The sorrel canary: the hem goes up."
			second  = "The lovage canary: the hem goes down."
			written = "It is written."
		)
		desk := world.desk
		world.public.expectImportWindows(closing)
		closing.currentCapture().Forbid("calendar password", []byte(userCalendarPassword))
		world.registerAgents(ctx, t)
		calendar := keepUserTool3(ctx, t, world.userToolWorld, startUserToolServices(t, world.public))
		calendar.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		if err := calendar.writeInApp(userTool3Label, "", &userTool3Event{Uid: "fitting@tailor.example", Title: invited,
			Start: calendar.days.at(1, 10, 0), End: calendar.days.at(1, 11, 0)}); err != nil {
			t.Fatal(err)
		}
		calendar.awaitLink(ctx, desk.core, userTool3Label)
		week := map[string]any{"calendar": userTool3Label, "start": calendar.days.text(0, 0, 0), "end": calendar.days.text(3, 0, 0)}
		repoId, err := world.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}

		touch := world.approveAtDesk(ctx, t)
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		phone := world.manage(ctx, t, room, name)
		reader := phone.launch(ctx, t, "reader")
		readThere := func(id string) *userToolCall {
			t.Helper()
			ask := "Read the hem note, take " + id + "."
			if err := phone.model.Script(
				// after the ask a long run is reminded of its plan
				parDeskCalls(&computetest.ScriptedMatch{AfterUserText: ask}, parDeskCall(t, id, sidecar.HarnessToolEvsRead, map[string]any{"repo": repoId.String(), "path": path})),
				parDeskText(&computetest.ScriptedMatch{AfterToolCallId: id}, "That is all."),
			); err != nil {
				t.Fatal(err)
			}
			return phone.ask(ctx, t, reader, ask).call(t, id)
		}
		held := func() []string {
			t.Helper()
			printed := desk.mustRun(ctx, "enclave", "held", name)
			if strings.Contains(printed, "canary") {
				t.Errorf("the list of held versions shows what they say:\n%s", printed)
			}
			return slices.DeleteFunc(strings.Split(strings.TrimSpace(printed), "\n"), func(line string) bool { return !strings.Contains(line, path) })
		}
		if lines := held(); len(lines) != 0 {
			t.Errorf("nothing was written, and these are held: %q", lines)
		}

		// A run at her desktop reads the stranger's invitation, and then writes a note to the repo her devices share.
		const note = "Put what the tailor says in the hem note."
		clerk := desk.newAgent(ctx, "clerk", sidecar.AgentToolWorkPlan, sidecar.CalendarToolList, sidecar.HarnessToolEvsWrite)
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: note}, parDeskCall(t, "week", sidecar.CalendarToolList, week)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "week"}, parDeskCall(t, "note", sidecar.HarnessToolEvsWrite,
				map[string]any{"repo": repoId.String(), "path": path, "content": first, "base_version": 0})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "note"}, written),
		)...)
		turn := desk.prompt(ctx, clerk, note)
		if saved := turn.call(t, "note"); saved.failed || turn.answer != written || !clerk.Run().Tainted() {
			t.Fatalf("the desktop's run wrote %s, then %q, untrusted %t", saved.text, turn.answer, clerk.Run().Tainted())
		}

		// No program and no unmarked run of the enclave reads it, and Dana sees whose it is.
		if refused := readThere("before"); !refused.failed || strings.Contains(refused.text, "sorrel") || !strings.Contains(refused.text, "held") {
			t.Errorf("the enclave's agent read a version Dana had not released: %s", refused.text)
		}
		lines := held()
		if len(lines) != 1 || !strings.Contains(lines[0], "tainted, writer "+desk.core.Identity().SidecarId.String()) || !strings.Contains(lines[0], clerk.Run().Id().String()) {
			t.Fatalf("ur enclave held shows %q", lines)
		}
		ref := strings.Fields(lines[0])[0]
		question := "Request a separate release approval for 1 held versions on " + name
		if kept := desk.cli.converse(ctx, []userFlAnswer{{question: question, reply: "n"}}, "enclave", "release", name, ref); kept.err != nil ||
			!strings.Contains(kept.output, "Versions remain held.") || len(world.pending(t)) != 0 {
			t.Errorf("the release Dana declined: %v\n%s", kept.err, kept.output)
		}

		// She releases it with her touch at the computer that wrote it. Her phone cannot read the version its card names.
		// Her yes holds for the network as it stood when she was asked: where one of her devices changed it meanwhile she is
		// told, the version stays held, and she releases it again.
		pin := func() uint64 { return desk.core.ConfigFollower().Client().State().Pin().GetVersion() }
		touches := 0
		for released := false; !released; {
			stood := pin()
			releasing := desk.cli.converseAside(ctx, []userFlAnswer{{question: question, reply: "y"}}, "enclave", "release", name, ref)
			asked := world.askedAtDesk(ctx, t, releasing)
			if asked.Render == nil || asked.Refused != "" || !strings.Contains(asked.Render.Text(), first) || !strings.Contains(asked.Render.Text(), path) ||
				asked.Channel != protocol.ApprovalChannel_APPROVAL_CHANNEL_PRESENCE {
				t.Fatalf("the desk shows the release as %+v", asked)
			}
			card, err := world.awaitCard(ctx, func(item *sdk.SidecarApprovalItem) bool {
				return item.Action == userEncSendCard && item.ApprovalId.String() == asked.ApprovalId.String()
			})
			if err != nil {
				t.Fatalf("the release on Dana's phone: %v", err)
			}
			if strings.Contains(card.Text, "sorrel") {
				t.Errorf("the phone shows a version it did not read:\n%s", card.Text)
			}
			if approved := desk.cli.converse(ctx, []userFlAnswer{{question: "approve it?", reply: "y"}}, "approve", asked.ApprovalId.String()); approved.err != nil || !strings.Contains(approved.output, first) {
				t.Fatalf("approve the release at the desk: %v\n%s", approved.err, approved.output)
			}
			touches += 1
			ended := world.endedAtDesk(ctx, t, releasing)
			if told := fmt.Sprint(ended.err, "\n", ended.output); ended.err != nil && strings.Contains(told, "changed before it was released") && pin() != stood && touches < 3 {
				t.Logf("Dana's network changed from %d to %d while she was asked: %s", stood, pin(), told)
				if lines := held(); len(lines) != 1 {
					t.Errorf("after a release that did not happen these are held: %q", lines)
				}
				continue
			}
			if ended.err != nil || !strings.Contains(ended.output, "Release submitted for enclave") {
				t.Fatalf("release the version: %v\n%s", ended.err, ended.output)
			}
			released = true
		}
		if count := touch.AssertCount() - userHumanRegisterTouches; count != touches {
			t.Errorf("%d releases asked for Dana's touch %d times", touches, count)
		}
		if lines := held(); len(lines) != 0 {
			t.Errorf("after its release these are held: %q", lines)
		}
		awaitPassiveVaultT3(t, ctx, "the release in the enclave", func(step context.Context) (bool, error) {
			read, err := userEncReleasedThere(step, room, repoId, path)
			return read, err
		})
		userEncRestartVaults(t, world.World, qualification)
		if read := readThere("after"); read.failed || !strings.Contains(read.text, "sorrel canary") {
			t.Errorf("the enclave's agent read the released version as %s", read.text)
		}

		// Her yes was for that version. The next one waits for its own, and the enclave goes on reading the first.
		const again = "Now write that it goes down."
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: again}, parDeskCall(t, "next", sidecar.HarnessToolEvsWrite,
				map[string]any{"repo": repoId.String(), "path": path, "content": second, "base_version": userEncVersionThere(ctx, t, desk.core, repoId, path)})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "next"}, written),
		)...)
		if turn := desk.prompt(ctx, clerk, again); turn.call(t, "next").failed || turn.answer != written {
			t.Fatalf("the desktop's run wrote %s, then %q", turn.call(t, "next").text, turn.answer)
		}
		if lines := held(); len(lines) != 1 || strings.HasPrefix(lines[0], ref) {
			t.Errorf("after the next version these are held: %q", lines)
		}
		if read := readThere("next"); read.failed || !strings.Contains(read.text, "sorrel canary") || strings.Contains(read.text, "lovage") {
			t.Errorf("beside a held version the enclave's agent read %s", read.text)
		}
		phone.check(t)
		runId := clerk.Run().Id()
		world.requireHistory(ctx, t, runId, second)
		userEncShowed(closing, "phone", "the desktop's run", world.historyText(ctx, t, runId),
			map[string]string{"invitation": "hyssop canary", "released note": "sorrel canary", "held note": "lovage canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}

// Has Dana's computer take its own requests on her touch there, as `ur approve` asks for it. Answers the key she
// touches.
func (self *userEncWorld) approveAtDesk(ctx context.Context, t testing.TB) *sidecartest.FixturePresenceProvider {
	t.Helper()
	desk := self.desk
	touch := sidecartest.NewFixturePresenceProvider("dana's desk", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
	if _, err := desk.core.RegisterPresenceKey(ctx, touch, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("register Dana's touch at her computer: %v", err)
	}
	desk.daemon.SetPresenceProvider(touch)
	methods := []*sidecar.DaemonMethod{sidecar.DaemonApprovalListMethod(desk.core.PendingApprovals)}
	for _, method := range append(methods, sidecar.DaemonApprovalRequestMethods(&sidecar.DaemonApprovalRequests{
		Pending: func(ctx context.Context) ([]*sidecar.SidecarRequestItem, error) {
			approver, err := desk.core.ApprovalApprover()
			if err != nil {
				return nil, err
			}
			return approver.Pending(ctx)
		},
		Decide: func(ctx context.Context, approvalId sidecar.Id, decision *sidecar.SidecarRequestDecision) error {
			approver, err := desk.core.ApprovalApprover()
			if err != nil {
				return err
			}
			return approver.Decide(ctx, approvalId, decision, sidecar.SidecarActConfirmed, desk.daemon.PresencePrompt(desk.core))
		},
		Cancel: func(ctx context.Context, approvalId sidecar.Id) error {
			approver, err := desk.core.ApprovalApprover()
			if err != nil {
				return err
			}
			return approver.Cancel(ctx, approvalId, sidecar.SidecarActConfirmed)
		},
	})...) {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
	return touch
}

// The request that waits at Dana's computer, asked by the release she started there. A release that ends before it has
// asked anything fails with what its terminal says.
func (self *userEncWorld) askedAtDesk(ctx context.Context, t testing.TB, releasing <-chan *userFlTerminal) *sidecar.SidecarRequestItem {
	t.Helper()
	approver, err := self.desk.core.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	var asked *sidecar.SidecarRequestItem
	awaitPassiveVaultWithinT3(t, ctx, 30*time.Second, "the release's request at the desk", func(step context.Context) (bool, error) {
		select {
		case ended := <-releasing:
			return false, fmt.Errorf("the release ended before Dana was asked: %v\n%s", ended.err, ended.output)
		default:
		}
		// the desk of this world sends its record when it is told to, as ur's daemon does by itself
		if err := self.desk.record.Flush(step); err != nil {
			return false, err
		}
		waiting, err := approver.Pending(step)
		if 0 < len(waiting) {
			asked = waiting[0]
		}
		return asked != nil, err
	})
	return asked
}

// What the terminal of the release Dana has answered says once it ends, with her answer sent as ur's daemon sends it.
func (self *userEncWorld) endedAtDesk(ctx context.Context, t testing.TB, releasing <-chan *userFlTerminal) *userFlTerminal {
	t.Helper()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := self.desk.record.Flush(ctx); err != nil {
			t.Fatalf("send the desk's record: %v", err)
		}
		select {
		case ended := <-releasing:
			return ended
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the release did not end: %v", ctx.Err())
		}
	}
}

// Whether the enclave reads its sponsor's settings with path's version released.
func userEncReleasedThere(ctx context.Context, room *userImportRoom, repoId sidecar.Id, path string) (bool, error) {
	settings, err := userEncSettingsThere(ctx, room)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(settings.Released, func(released *sidecar.EnclaveReleasedVersion) bool {
		return released.RepoId == repoId && released.Path == path
	}), nil
}

// The sponsor's settings of the enclave as its own daemon reads them. The enclave is no device of the member's by its
// row, so the store a device reads them with answers it nothing.
func userEncSettingsThere(ctx context.Context, room *userImportRoom) (*sidecar.EnclaveSettingsFile, error) {
	guest := room.room.guest.Sidecar()
	read, err := guest.EnclaveDaemonSponsorReader(room.at().EnclaveId, guest.Identity().SidecarId)
	if err != nil {
		return nil, err
	}
	settings, err := read(ctx)
	if err != nil {
		return nil, err
	}
	return settings.Enclave, nil
}

// The newest version of a path as a device reads it.
func userEncVersionThere(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, path string) uint64 {
	t.Helper()
	history, err := core.EvsClient().Repo(repoId).History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil || len(history.Versions) == 0 {
		t.Fatalf("read the versions of %s: %+v, %v", path, history, err)
	}
	return history.Versions[0].Version
}
