//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5's second member at his own terminal and in his app, in a Team as each new one stands (DESIGN 6.6, 16.6): what they
// say of a teammate's whole device, of a request that a newer one takes the place of, and of the one session that he may
// look at. user_bot_team_session_test.go holds the core of the same rule and what a person stops showing, and
// user_bot_remote_harness_test.go the member of a Team from before agent_requests.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// a session that Dana never shows to her team
const userBot5UnshownName = "dana-unshown"

// Dana shows one of her desktop's sessions to her team. device learns of it from the Team's directory, and of no other
// session of hers.
func awaitUserBot5Shown(ctx context.Context, t testing.TB, device *sidecar.Sidecar, directory *sidecar.DirectoryClient, ref sidecar.TeamAgentRef) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the session that Dana shows", func(ctx context.Context) (bool, error) {
		if err := directory.Sync(ctx); err != nil {
			return false, err
		}
		team, err := device.TeamAgents(ctx)
		if err != nil || len(team.Agents) == 0 {
			return false, err
		}
		if len(team.Agents) != 1 || team.Agents[0].TeamAgentRef != ref || team.Agents[0].Name != userBot5AgentName || team.Agents[0].Given != nil {
			return false, fmt.Errorf("the team's sessions read %+v", team.Agents)
		}
		return true, nil
	})
}

// Dana's phone shows whose device asks for which session, once no other request of Ben's waits, and Dana approves it.
func approveUserBot5Session(ctx context.Context, t testing.TB, phone *sdk.Sidecar, record *sidecar.SidecarRecord,
	approvalId, teamRecordId, requesterId sidecar.Id, ref sidecar.TeamAgentRef) (*sidecar.StoredApprovalRequest, string) {
	t.Helper()
	shown := awaitUserRecordApprovalItem(ctx, t, phone.GetApprovals(), approvalId)
	if shown.Agent == nil || shown.Agent.AgentName != userBot5AgentName || shown.Agent.LevelId != string(sidecar.TeamAgentLevelLook) {
		t.Fatalf("Dana's phone did not show which session Ben asks for: %+v, session %+v", shown, shown.Agent)
	}
	return approveUserBot5Request(ctx, t, phone, record, approvalId, teamRecordId, requesterId,
		"to see whether agent "+ref.AgentId.String(), "They see nothing of what it works on.")
}

// On his computer, which runs ur daemon with no app's replica, another member gets nothing of Dana's desktop the way that her
// yes opens there (owner decision 1734): ur harness ls lists nothing of hers, and by the daemon's own methods each of refs,
// her sessions, tells him nothing, takes no task and is not stopped.
func refuseUserBot5Daemon(ctx context.Context, t testing.TB, member *sidecar.Sidecar, methods []*sidecar.DaemonMethod, refs []sidecar.TeamAgentRef, when string) {
	t.Helper()
	if member.MemberReplica() != nil {
		t.Fatalf("%s another member's computer has an app's replica", when)
	}
	list, err := member.DaemonHarnessSnapshot(ctx, "", false)
	if err != nil || len(list.Harnesses) != 0 {
		t.Fatalf("%s another member's computer lists Dana's desktop: %+v, %v", when, list, err)
	}
	call := func(name string, params any) (any, error) {
		t.Helper()
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range methods {
			if method.Name == name {
				return method.Handler(ctx, &sidecar.DaemonCall{Hello: &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, PeerPid: int64(os.Getpid())},
					NetworkId: member.Identity().NetworkId, Sidecar: member, Params: encoded, Confirmed: true})
			}
		}
		t.Fatalf("the daemon has no %s", name)
		return nil, nil
	}
	for _, ref := range refs {
		answer, err := call(sidecar.DaemonMethodTeamAgentUse, &sidecar.DaemonTeamAgentParams{Ref: &ref})
		if use, ok := answer.(*sidecar.TeamAgentUse); err != nil || !ok || use.Work != sidecar.TeamAgentOver || use.CanSend || use.CanStop || use.Answer != nil {
			t.Fatalf("%s another member's computer reads Dana's session %s as %+v, %v", when, ref, answer, err)
		}
		if _, err := call(sidecar.DaemonMethodTeamAgentTask, &sidecar.DaemonTeamAgentTaskParams{Ref: ref, TaskId: sidecar.NewId(), Text: "Write a note."}); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("%s another member's computer gave Dana's session %s a task: %v", when, ref, err)
		}
		if _, err := call(sidecar.DaemonMethodTeamAgentStop, &sidecar.DaemonTeamAgentParams{Ref: &ref}); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("%s another member's computer stopped Dana's session %s: %v", when, ref, err)
		}
	}
}

// In a Team another member tries. The Team's document leaves Dana's own devices to one another until it turns that off
// (DESIGN-COMPUTE 7.10, QD-2006): her desktop answers her phone, and Ben's laptop never. Once a rule lets members ask, nobody
// asks for all of her desktop: ur harness request says so and files nothing. Ben asks with ur agents ask for the one
// session that Dana shows her team, which opens nothing until Dana, whose desktop it is, approves it on her phone. Then
// Ben sees that session's id and state, of her other session nothing, and may launch nothing, give no task and attach to
// nothing (QD-2083), until Dana takes it back.
func TestE2eUserBot5OneSession(t *testing.T) {
	run := newUserVariantRun(t, "BOT-5", "node")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-5", nil)
	executable := buildUserGatewayUr(t)
	closing.leaveOut("two members' devices write the Team's log, each statement of which the case waits for on every device (syncUserBot5)", sidecartest.CaseCheckRecord)
	closing.leaveOut("no agent of the case is prompted and no file of it is metered", sidecartest.CaseCheckMoney)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-bot5-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		desktop := team.Owner.Devices()[0]
		core := desktop.Sidecar()
		phone := openUserBot5Phone(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "))
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		if _, err := createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
			t.Fatal(err)
		}
		member, laptop := addUserBot5Member(ctx, t, world, team, desktop)
		ben := laptop.Sidecar()

		// a request to another member waits in the Team's record: Dana's devices take it in and answer there, and Ben
		// reads the answer
		teamRecordId := team.RecordId()
		for _, grant := range []struct {
			memberId sidecar.Id
			role     protocol.RepoGrantRole
		}{
			{memberId: team.Owner.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER},
			{memberId: member.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_READER},
		} {
			if _, err := team.Grant(ctx, desktop, teamRecordId, grant.memberId, grant.role); err != nil {
				t.Fatalf("grant the Team's record as %s: %v", grant.role, err)
			}
		}
		makeUserDayTeamVault(ctx, t, laptop, member.MemberId)
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		recordKey, err := worldKeysAwaitGeneration(ctx, desktop, teamRecordId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, teamRecordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		userBot4AwaitVaultGeneration(ctx, t, phone.app.Core(), phone.app.Core().Identity().SidecarId, teamRecordId, recordKey)
		desktopRecord, _ := userDayTeamRecord(ctx, t, desktop)
		phoneRecord := prepareUserBotFileRecord(ctx, t, phone.app.Core())
		benRecord, benDirectory := userDayTeamRecord(ctx, t, laptop)

		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: userBot5AgentName, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		runId := agent.Run().Id()
		unshown, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: userBot5UnshownName, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		defer unshown.Close()

		registerUserBot5DaemonKey(ctx, t, core)
		link := newUserBot5Link(ctx, t, core)
		phoneView := newUserBot5Device(ctx, t, phone.app, link.desktopId)
		registerUserBot5DaemonKey(ctx, t, ben)
		for _, device := range []*sidecar.Sidecar{phone.app.Core(), ben} {
			device.UseDeviceSshDialForTest(t, link.dial(device.Identity().SidecarId))
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)

		// the Team's document stands from its first device on, and leaves Dana's own devices to one another (QD-2006)
		acl, err := core.ConfigFollower().Client().State().Acl()
		if err != nil || !acl.HasDocument() {
			t.Fatalf("the Team has no document of its own: %v", err)
		}
		hosted := func() []sidecar.DaemonNetwork {
			return []sidecar.DaemonNetwork{{NetworkId: ben.Identity().NetworkId, Sidecar: ben}}
		}
		methods := append(userCacheRunHarnessMethods(ben), sidecar.DaemonTeamAgentsMethods(hosted)...)
		ref := sidecar.TeamAgentRef{DeviceId: link.desktopId, AgentId: agent.Id()}
		refs := []sidecar.TeamAgentRef{ref, {DeviceId: link.desktopId, AgentId: unshown.Id()}}
		refused := func(when string) {
			t.Helper()
			refuseUserBot5Daemon(ctx, t, ben, methods, refs, when)
			refuseUserBot5Member(ctx, t, ben, phoneView.harness, runId, when)
		}
		refused("under the Team's first document")
		session, err := phoneView.core.AttachRemoteHarness(ctx, phoneView.harness, runId)
		if err != nil {
			t.Fatalf("a Team's document that says nothing of attaching took Dana's phone from her desktop: %v", err)
		}
		session.Close()

		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		defer sidecar.NewAclGrantFiler(ben, laptop.Follower().AclEngine()).Register()()

		// the Team lets a member ask the owner of a device, and no longer lets Dana's own devices in unasked
		policy := userBot4Json(t, map[string]any{"requests": []map[string]any{{
			"src": []string{"autogroup:member"}, "dst": []string{"sidecar:" + link.desktopId.String()}, "allow": []string{"ssh"},
			"approver": []string{"autogroup:dst-owner"}, "evidence": []string{"device"}, "maxExpiry": "1h",
		}}, "compute": map[string]any{"harness": map[string]any{"own_devices": false}}})
		if _, err := team.SaveAclPolicy(ctx, desktop, policy); err != nil {
			t.Fatalf("save the Team's rule for managing a device's agents: %v", err)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		refused("before Ben asks")
		if session, err := phoneView.core.AttachRemoteHarness(ctx, phoneView.harness, runId); err == nil {
			session.Close()
			t.Fatal("Dana's phone attached to her desktop under a policy that turns it off")
		}
		// nobody asks for all of a person's device, at the terminal or in the app, and nothing is filed for it
		ur, benDaemon := newUserModelPolicyDaemon(t, ctx, executable, ben, methods...)
		benPerson := &dueHostPerson{}
		benDaemon.SetPersonUnlock(benPerson)
		whole := []string{"harness", "request", "--device=" + link.desktopId.String()}
		if output, err := runUserCliWithoutTty(ur.command(ctx, ur.executable, whole...)); err == nil {
			t.Fatalf("a script asked for Ben: %s", output)
		}
		if said, err := askUserBot5Terminal(ctx, t, ur, append(whole, "--for=30m")...); err == nil || strings.Contains(said, "[y/N]") ||
			!strings.Contains(said, "nothing was asked") || !strings.Contains(said, "you ask for one session at a time") {
			t.Fatalf("Ben asked for all of Dana's desktop: %v\n%s", err, said)
		}
		app, err := net6SdkApp(t, ctx, ben, userCacheRunHarnessMethods(ben)).NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		for _, untilMillis := range []int64{0, time.Now().Add(30 * time.Minute).UnixMilli()} {
			answer, err := app.RequestManagement(link.desktopId.String(), untilMillis)
			stands := &sidecar.HarnessManagementRequest{}
			if err != nil || json.Unmarshal([]byte(answer), stands) != nil || *stands != (sidecar.HarnessManagementRequest{
				Device: link.desktopId.String(), State: sidecar.HarnessManagementBySession}) {
				t.Fatalf("Ben's app asks for all of Dana's desktop: %s, %v", answer, err)
			}
		}

		// Dana shows her team one of her two sessions, which gives nobody anything
		if list, err := askUserBot5Terminal(ctx, t, ur, "agents", "team"); err != nil || !strings.Contains(list, "nobody shares a session yet") {
			t.Fatalf("Ben's terminal shows sessions that Dana did not: %v\n%s", err, list)
		}
		if err := core.ShowTeamAgent(ctx, &sidecar.TeamAgentShowArgs{AgentId: agent.Id(), Shown: true, Confirmed: true}); err != nil {
			t.Fatalf("show the team one of Dana's sessions: %v", err)
		}
		if err := flushCaseRecord(ctx, desktopRecord); err != nil {
			t.Fatalf("publish the session that Dana shows: %v", err)
		}
		phoneDirectory, _ := openUserTeam6Phone(ctx, t, phone.app)
		awaitUserBot5Shown(ctx, t, phone.app.Core(), phoneDirectory, ref)
		awaitUserBot5Shown(ctx, t, ben, benDirectory, ref)
		refused("once Dana shows a session")

		// Ben asks from his own terminal, and only there
		if output, err := runUserCliWithoutTty(ur.command(ctx, ur.executable, "agents", "ask", ref.String())); err == nil {
			t.Fatalf("a script asked for Ben: %s", output)
		}
		if said, err := askUserBot5Terminal(ctx, t, ur, "agents", "use", ref.String()); err == nil || !strings.Contains(said, "you have no access to "+userBot5AgentName) {
			t.Fatalf("Ben uses a session that he was not given: %v\n%s", err, said)
		}
		ask := func(duration string) sidecar.Id {
			t.Helper()
			said, err := askUserBot5Terminal(ctx, t, ur, "agents", "ask", ref.String(), "--for="+duration)
			asked := regexp.MustCompile(`asked: request ([0-9a-f-]+)\. .+ decides on it`).FindStringSubmatch(said)
			if err != nil || asked == nil || !strings.Contains(said, "You could see whether it's working, until ") {
				t.Fatalf("Ben's request did not wait for Dana: %v\n%s", err, said)
			}
			approvalId, err := sidecar.ParseId(asked[1])
			if err != nil {
				t.Fatal(err)
			}
			if err := flushCaseRecord(ctx, benRecord); err != nil {
				t.Fatalf("send Ben's request: %v", err)
			}
			return approvalId
		}
		take := func() {
			t.Helper()
			if err := desktopRecord.Ingester().Ingest(ctx, teamRecordId); err != nil {
				t.Fatalf("take Ben's request into the Team's record: %v", err)
			}
			if err := flushCaseRecord(ctx, desktopRecord); err != nil {
				t.Fatal(err)
			}
			refused("before Dana answers")
			if said, err := askUserBot5Terminal(ctx, t, ur, "agents", "team"); err != nil ||
				!strings.Contains(said, "you asked to see whether it's working: waiting for an answer until ") || strings.Contains(said, "you may ") {
				t.Fatalf("Ben's terminal shows his request as: %v\n%s", err, said)
			}
		}
		first := ask("20m")
		take()
		// asked again, the request that waited is taken back for the new one: Dana is asked one thing. A chaos run loses
		// evs's answer to it in the Team's record, where she must find it once
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, teamRecordId))
		approvalId := ask("30m")
		disturbed()
		if approvalId == first {
			t.Fatal("Ben's second request has the first one's id")
		}
		take()
		request, card := approveUserBot5Session(ctx, t, phone.app, phoneRecord, approvalId, teamRecordId, ben.Identity().SidecarId, ref)
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		// Ben's device files the grant that Dana's yes allows once it has read it, and no other
		grantId := sidecar.AclGrantId(approvalId, request.Action.PayloadSha256())
		var given *sidecar.TeamAgentGiven
		awaitPassiveVaultT3(t, ctx, "what Dana gave Ben", func(ctx context.Context) (bool, error) {
			if err := ben.ConfigFollower().Client().CatchUp(ctx); err != nil {
				return false, err
			}
			team, err := ben.TeamAgents(ctx)
			if err != nil {
				return false, err
			}
			if len(team.Agents) != 1 || team.Agents[0].TeamAgentRef != ref {
				return false, fmt.Errorf("the team's sessions read %+v", team.Agents)
			}
			given = team.Agents[0].Given
			return given != nil, nil
		})
		if given.GrantKey != hex.EncodeToString(grantId[:]) || given.Level != sidecar.TeamAgentLevelLook || given.LimitNanoUsd != 0 ||
			given.UntilMillis != request.Action.Action.GetExpiresMillis() {
			t.Fatalf("Ben was given %+v by Dana's yes to %s", given, approvalId)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)

		// Ben sees whether that session works, and nothing more: at his terminal, on a computer that runs ur daemon alone,
		// which asks for no unlock (owner decision 1734)
		if said, err := askUserBot5Terminal(ctx, t, ur, "agents", "team"); err != nil || !strings.Contains(said, userBot5AgentName) ||
			!strings.Contains(said, ref.String()) || !strings.Contains(said, "you may see whether it's working, until ") ||
			!strings.Contains(said, "; it waits for a task") || strings.Contains(said, userBot5UnshownName) || strings.Contains(said, unshown.Id().String()) {
			t.Fatalf("Ben's terminal shows Dana's approval as: %v\n%s", err, said)
		}
		if said, err := askUserBot5Terminal(ctx, t, ur, "agents", "use", ref.String(), "Write a note."); err == nil || strings.Contains(said, "[y/N]") ||
			!strings.Contains(said, "you can only see whether it's working") {
			t.Fatalf("Ben gave a session a task that he may only look at: %v\n%s", err, said)
		}
		refuseUserBot5Daemon(ctx, t, ben, methods, refs[1:], "with Dana's approval for the other session")
		if devices := benPerson.linked(); len(devices) != 0 {
			t.Fatalf("Ben's computer asked for his unlock for %q", devices)
		}
		// as Ben's app asks from here on, which reaches the desktop with the member's own scope. Not earlier: his terminal's
		// way must not need it
		closeApp := ben.UseMemberReplicaForTest(t)
		defer closeApp()
		view, err := ben.OpenHarnessManagement(ctx, phoneView.harness)
		if err != nil {
			t.Fatalf("look at Dana's session with her approval: %v", err)
		}
		defer view.Close()
		agents, err := view.Agents(ctx)
		if err != nil || len(agents) != 1 || agents[0] != (sidecar.HarnessManageAgent{Id: agent.Id(), Status: agents[0].Status}) {
			t.Fatalf("Ben sees more than the id and state of the session that Dana gave him: %+v, %v", agents, err)
		}
		// nor does the link that her yes opened carry a task or a stop, for this session or for the one he knows nothing of
		for _, id := range []sidecar.Id{agent.Id(), unshown.Id()} {
			for operation, text := range map[string]string{
				sidecar.HarnessRpcPrompt: "Write a note.", sidecar.HarnessRpcSteer: "Write a note.", sidecar.HarnessRpcAbort: "",
			} {
				if err := view.Command(ctx, id, operation, text); err == nil {
					t.Fatalf("a %s of Ben's reached session %s on Dana's desktop", operation, id)
				}
			}
		}
		if calls := model.Calls(); len(calls) != 0 {
			t.Fatalf("Dana's model was sent %d calls for Ben", len(calls))
		}
		if id, err := view.Launch(ctx, &sidecar.HarnessAgentSpec{Name: "ben-visitor", Model: computetest.ScriptedModelDefaultName}); err == nil {
			t.Fatalf("Ben launched %s on Dana's desktop", id)
		}
		if session, err := ben.AttachRemoteHarness(ctx, phoneView.harness, runId); err == nil {
			session.Close()
			t.Fatal("Dana's approval let Ben attach to the run")
		}
		if list, err := ben.DaemonHarnessSnapshot(ctx, "", false); err != nil || len(list.Harnesses) != 0 {
			t.Fatalf("Dana's approval listed her devices to Ben: %+v, %v", list, err)
		}

		if agents, err := view.Agents(ctx); err != nil || len(agents) != 1 {
			t.Fatalf("what was refused ended the view that Dana's approval opened: %+v, %v", agents, err)
		}

		// Dana takes it back: the open view ends too
		if err := core.EndTeamAgentAccess(ctx, &sidecar.TeamAgentEndArgs{GrantKey: given.GrantKey, Confirmed: true}); err != nil {
			t.Fatalf("take back what Ben was given: %v", err)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		if agents, err := view.Agents(ctx); err == nil {
			t.Fatalf("the view Ben had open still answers: %+v", agents)
		}
		view.Close()
		closeApp()
		refused("after Dana took it back")
		if said, err := askUserBot5Terminal(ctx, t, ur, "agents", "use", ref.String()); err == nil || !strings.Contains(said, "you have no access to "+userBot5AgentName) {
			t.Fatalf("Ben's terminal shows what Dana took back as: %v\n%s", err, said)
		}
		const opened = "run opened on the desktop"
		closing.Effects().Did(opened, userBot5AgentName)
		closing.Effects().Did(opened, userBot5UnshownName)
		closing.Effects().Refused(opened, "ben-visitor")
		closing.Effects().Read(opened, func(context.Context) ([]string, error) {
			names := []string{}
			for _, agent := range harness.Agents() {
				names = append(names, agent.Name())
			}
			return names, nil
		})
		plantUserBotWords(closing, map[string][]string{"an agent's name": {userBot5AgentName, userBot5UnshownName}})
		showUserBotAgents(closing, "desktop", "Dana's own agents", []string{agent.Name(), unshown.Name()}, userBot5AgentName, userBot5UnshownName)
		showUserBotOutput(closing, "phone", "what Ben asks for", card, "to see whether agent "+agent.Id().String(), "They see nothing of what it works on.", strings.ReplaceAll(link.desktopId.String(), "-", ""))
		closing.finish(ctx, t)
		run.Complete()
	})
}
