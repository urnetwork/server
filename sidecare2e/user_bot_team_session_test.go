//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5's second member in a Team as each new one stands, with agent_requests in its first base (DESIGN 6.6): nobody asks
// for a teammate's whole device there, and a session is asked for once its person shows it. user_bot_remote_harness_test.go
// has the same member in a Team from before the feature.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot5ShownName  = "dana-shown"
	userBot5HiddenName = "dana-hidden"
)

// A new Team, whose member asks for a teammate's session.
type userBot5TeamSession struct {
	team    *WorldTeam
	desktop *sidecart3.T3Device
	laptop  *sidecart3.T3Device
	phone   *userSdkPhone
	link    *userBot5Link
	// each device's own reader of the record, by which the case hurries what its loop does
	desktopRecord *sidecar.SidecarRecord
	phoneRecord   *sidecar.SidecarRecord
	benRecord     *sidecar.SidecarRecord
	// Dana's announcements, and Ben's copy of them
	danaDirectory *sidecar.DirectoryClient
	benDirectory  *sidecar.DirectoryClient
	recordId      sidecar.Id
}

func newUserBot5TeamSession(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace) *userBot5TeamSession {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "dana-session-team"
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	self := &userBot5TeamSession{team: team, desktop: team.Owner.Devices()[0], recordId: team.RecordId()}
	if state := self.desktop.Follower().Client().State(); !state.AuthFeatureOn(sidecar.AuthFeatureAgentRequests) {
		t.Fatalf("a new Team's features are %s", state.AuthFeatures())
	}
	self.phone = openUserBot5Phone(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "))
	t.Cleanup(func() { self.phone.close(t) })
	userFindAdmitPhone(ctx, t, self.desktop, self.phone.app)
	if _, err := createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
		t.Fatal(err)
	}
	member, laptop := addUserBot5Member(ctx, t, world, team, self.desktop)
	self.laptop = laptop

	// a request to another member waits in the Team's record, where Dana's devices answer it and Ben reads the answer
	for _, grant := range []struct {
		memberId sidecar.Id
		role     protocol.RepoGrantRole
	}{
		{memberId: team.Owner.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER},
		{memberId: member.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_READER},
	} {
		if _, err := team.Grant(ctx, self.desktop, self.recordId, grant.memberId, grant.role); err != nil {
			t.Fatalf("grant the Team's record as %s: %v", grant.role, err)
		}
	}
	makeUserDayTeamVault(ctx, t, laptop, member.MemberId)
	self.sync(ctx, t)
	recordKey, err := worldKeysAwaitGeneration(ctx, self.desktop, self.recordId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, laptop, self.recordId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	phone := self.phone.app.Core()
	userBot4AwaitVaultGeneration(ctx, t, phone, phone.Identity().SidecarId, self.recordId, recordKey)
	self.desktopRecord, self.danaDirectory = userDayTeamRecord(ctx, t, self.desktop)
	self.phoneRecord = prepareUserBotFileRecord(ctx, t, phone)
	self.benRecord, self.benDirectory = userDayTeamRecord(ctx, t, laptop)

	registerUserBot5DaemonKey(ctx, t, self.desktop.Sidecar())
	registerUserBot5DaemonKey(ctx, t, laptop.Sidecar())
	// an endpoint opens for no device while the network's log moves on, which the desktop's own bridge waits out
	self.sync(ctx, t)
	self.link = newUserBot5Link(ctx, t, self.desktop.Sidecar())
	laptop.Sidecar().UseDeviceSshDialForTest(t, self.link.dial(laptop.Sidecar().Identity().SidecarId))
	return self
}

// Every device reads the network's log to its end.
func (self *userBot5TeamSession) sync(ctx context.Context, t testing.TB) {
	t.Helper()
	syncUserBot5(ctx, t, self.desktop.Sidecar(), self.phone.app.Core(), self.laptop.Sidecar())
}

// Ben's list of what teammates show, once it is what holds asks for. A refusal ends the wait.
func (self *userBot5TeamSession) benSees(ctx context.Context, t testing.TB, what string, holds func(list *sidecar.TeamAgents) bool) *sidecar.TeamAgents {
	t.Helper()
	var list *sidecar.TeamAgents
	awaitPassiveVaultT3(t, ctx, what, func(ctx context.Context) (bool, error) {
		if err := errors.Join(self.danaDirectory.Sync(ctx), self.benDirectory.Sync(ctx), self.laptop.Follower().Client().CatchUp(ctx)); err != nil {
			return false, err
		}
		var err error
		if list, err = self.laptop.Sidecar().TeamAgents(ctx); err != nil {
			return false, err
		}
		return holds(list), nil
	})
	return list
}

// Waits until Dana's phone has read that her desktop shows ref, and by what name. Until then the phone can't name the
// session of a request, and a device that can't may only refuse it (DESIGN 6.6).
func (self *userBot5TeamSession) phoneSees(ctx context.Context, t testing.TB, ref sidecar.TeamAgentRef, name string) {
	t.Helper()
	phone := self.phone.app.Core()
	awaitPassiveVaultT3(t, ctx, "what Dana's desktop shows, on her phone", func(ctx context.Context) (bool, error) {
		directory := phone.Directory()
		if directory == nil {
			return false, nil
		}
		if err := directory.Sync(ctx); err != nil {
			return false, err
		}
		list, err := phone.TeamAgents(ctx)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Agents, func(agent *sidecar.TeamAgent) bool { return agent.TeamAgentRef == ref && agent.Name == name }), nil
	})
}

// In an app, which runs its own core, Ben's tap is enough to look at the session of ref. It waits, and he may do no more.
func (self *userBot5TeamSession) benLooks(ctx context.Context, t testing.TB, ref sidecar.TeamAgentRef) {
	t.Helper()
	ben := self.laptop.Sidecar()
	defer ben.UseMemberReplicaForTest(t)()
	use, err := ben.TeamAgentUse(ctx, ref)
	if err != nil {
		t.Fatalf("with Dana's yes Ben's app asked her session: %v", err)
	}
	if use.Work != sidecar.TeamAgentWaits || use.CanSend || use.CanStop {
		t.Fatalf("with Dana's yes her session tells Ben's app %q (he may give it tasks: %t, stop it: %t)", use.Work, use.CanSend, use.CanStop)
	}
}

// Nothing of the session of ref is Ben's to use.
func requireUserBot5NoUse(ctx context.Context, t testing.TB, ben *sidecar.Sidecar, ref sidecar.TeamAgentRef, when string) {
	t.Helper()
	use, err := ben.TeamAgentUse(ctx, ref)
	if err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if use.Work != sidecar.TeamAgentOver {
		t.Fatalf("%s: the session tells Ben %q", when, use.Work)
	}
}

// The list has ref alone, as the session of Dana's that she shows.
func requireUserBot5Shown(t testing.TB, list *sidecar.TeamAgents, ref sidecar.TeamAgentRef, ownerId sidecar.Id) *sidecar.TeamAgent {
	t.Helper()
	if len(list.Agents) != 1 || list.Closed || list.Agents[0].TeamAgentRef != ref || list.Agents[0].Name != userBot5ShownName ||
		list.Agents[0].MemberId != ownerId || list.Agents[0].Own {
		t.Fatalf("Ben is shown %+v, not Dana's one session", list.Agents)
	}
	return list.Agents[0]
}

// In a new Team each person is asked for one session at a time (DESIGN 6.6, 16.6; DESIGN-COMPUTE 7.10). Dana has two on
// her desktop. While she shows none, none is named to Ben, and her whole desktop is nobody's to ask for. She shows one, and
// Ben sees that one alone and asks to look at it at his own terminal, which gives him nothing until Dana says yes on her
// phone. Then he learns whether it works, gives it no task, and reaches neither the other session nor the desktop, until
// Dana ends it. Once she stops showing it, it is named to him no more.
func TestE2eUserBot5TeamSession(t *testing.T) {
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
		session := newUserBot5TeamSession(ctx, t, world, space)
		core, ben := session.desktop.Sidecar(), session.laptop.Sidecar()

		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		refs := map[string]sidecar.TeamAgentRef{}
		runs := map[string]sidecar.Id{}
		for _, name := range []string{userBot5ShownName, userBot5HiddenName} {
			agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName})
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Close()
			refs[name] = sidecar.TeamAgentRef{DeviceId: core.Identity().SidecarId, AgentId: agent.Id()}
			runs[name] = agent.Run().Id()
		}
		shown, hidden := refs[userBot5ShownName], refs[userBot5HiddenName]

		gate, err := world.InstallApprovalGate(ctx, session.laptop)
		if err != nil {
			t.Fatal(err)
		}
		defer sidecar.NewAclGrantFiler(ben, session.laptop.Follower().AclEngine()).Register()()
		hosted := func() []sidecar.DaemonNetwork {
			return []sidecar.DaemonNetwork{{NetworkId: ben.Identity().NetworkId, Sidecar: ben}}
		}
		ur, benDaemon := newUserModelPolicyDaemon(t, ctx, executable, ben, append(userCacheRunHarnessMethods(ben), sidecar.DaemonTeamAgentsMethods(hosted)...)...)
		benPerson := &dueHostPerson{}
		benDaemon.SetPersonUnlock(benPerson)

		// Dana shows nothing yet: both her sessions are open, and none is named to Ben, who can't ask for one he knows either
		if list := session.benSees(ctx, t, "Ben's list of the Team's sessions", func(*sidecar.TeamAgents) bool { return true }); len(list.Agents) != 0 || list.Closed {
			t.Fatalf("before Dana shows one Ben is shown %+v (asking is closed: %v)", list.Agents, list.Closed)
		}
		ask := func(ref sidecar.TeamAgentRef) error {
			_, err := ben.AskTeamAgent(ctx, &sidecar.TeamAgentAskArgs{Ref: ref, Level: sidecar.TeamAgentLevelLook,
				UntilMillis: time.Now().Add(time.Hour).UnixMilli(), Confirmed: true})
			return err
		}
		if err := ask(shown); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("Ben asked for a session that nobody showed him: %v", err)
		}
		// her whole desktop is asked for by nobody
		device := "--device=" + shown.DeviceId.String()
		if said, err := askUserBot5Management(ctx, t, ur, device, "--for=30m"); err == nil || strings.Contains(said, "(approval ") ||
			!strings.Contains(said, "this network's rules don't let you ask to manage device "+shown.DeviceId.String()) ||
			!strings.Contains(said, "a teammate's own device is asked for one session at a time") {
			t.Fatalf("Ben asked for all of Dana's desktop: %v\n%s", err, said)
		}
		// Dana's harness is her own under the first document, whatever she shows
		phoneHarness := "device:" + shown.DeviceId.String()
		refuseUserBot5Member(ctx, t, ben, phoneHarness, runs[userBot5ShownName], "before Dana shows a session")

		if err := core.ShowTeamAgent(ctx, &sidecar.TeamAgentShowArgs{AgentId: shown.AgentId, Shown: true, Confirmed: true}); err != nil {
			t.Fatalf("show Dana's session to the Team: %v", err)
		}
		list := session.benSees(ctx, t, "the session that Dana shows", func(list *sidecar.TeamAgents) bool { return len(list.Agents) != 0 })
		if agent := requireUserBot5Shown(t, list, shown, session.team.Owner.MemberId); !agent.Open || agent.Given != nil || agent.Request != nil || agent.Work != "" {
			t.Fatalf("Ben reads what Dana shows as %+v", agent)
		}
		if err := ask(hidden); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("Ben asked for the session that Dana doesn't show: %v", err)
		}

		// Ben asks at his terminal; a chaos run loses evs's answer to it in the Team's record, where Dana must find it once
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, session.recordId))
		said, err := askUserBot5Terminal(ctx, t, ur, "agents", "ask", shown.String(), "--for=1h", "--reason=to see the rehearsal")
		asked := regexp.MustCompile(`asked: request ([0-9a-f-]+)\.`).FindStringSubmatch(said)
		if err != nil || asked == nil || !strings.Contains(said, "You could see whether it's working") {
			t.Fatalf("Ben's request for Dana's session: %v\n%s", err, said)
		}
		requestId, err := sidecar.ParseId(asked[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := session.benRecord.Flush(ctx); err != nil {
			t.Fatalf("send Ben's request: %v", err)
		}
		disturbed()
		if err := errors.Join(session.desktopRecord.Ingester().Ingest(ctx, session.recordId), session.desktopRecord.Flush(ctx)); err != nil {
			t.Fatalf("take Ben's request into the Team's record: %v", err)
		}
		// nothing is his before Dana answers
		list = session.benSees(ctx, t, "Ben's own request", func(list *sidecar.TeamAgents) bool { return len(list.Agents) == 1 && list.Agents[0].Request != nil })
		if agent := requireUserBot5Shown(t, list, shown, session.team.Owner.MemberId); agent.Given != nil || agent.Request.State != sidecar.DirectoryRequestPending ||
			agent.Request.RequestId != requestId || agent.Request.Level != sidecar.TeamAgentLevelLook {
			t.Fatalf("before Dana answers Ben reads %+v, %+v", agent, agent.Request)
		}
		requireUserBot5NoUse(ctx, t, ben, shown, "before Dana answers")
		refuseUserBot5Member(ctx, t, ben, phoneHarness, runs[userBot5ShownName], "before Dana answers")

		session.phoneSees(ctx, t, shown, userBot5ShownName)
		_, card := approveUserBot5Request(ctx, t, session.phone.app, session.phoneRecord, requestId, session.recordId, ben.Identity().SidecarId,
			"works or waits", "nothing of what it works on", shown.AgentId.String())
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		// Ben's device files the access by itself once it reads the yes
		list = session.benSees(ctx, t, "the access that Dana gave", func(list *sidecar.TeamAgents) bool { return len(list.Agents) == 1 && list.Agents[0].Given != nil })
		given := requireUserBot5Shown(t, list, shown, session.team.Owner.MemberId).Given
		if given.Level != sidecar.TeamAgentLevelLook || given.LimitNanoUsd != 0 || time.UnixMilli(given.UntilMillis).After(time.Now().Add(time.Hour)) {
			t.Fatalf("Dana gave a look for an hour, and Ben has %+v", given)
		}
		session.sync(ctx, t)
		if devices := benPerson.linked(); len(devices) != 0 {
			t.Fatalf("Ben's computer asked for his unlock for %q before he used anything", devices)
		}
		// he looks at his terminal, whose daemon opens the way to another's device with his computer's unlock alone
		looked, err := askUserBot5Terminal(ctx, t, ur, "agents", "use", shown.String())
		if err != nil || !strings.Contains(looked, "it waits for a task") {
			t.Fatalf("with Dana's yes her session tells Ben at his terminal: %v\n%s", err, looked)
		}
		if devices := benPerson.linked(); !slices.Equal(devices, []string{shown.DeviceId.String()}) {
			t.Fatalf("Ben's computer asked for his unlock for %q, not once for Dana's desktop", devices)
		}
		session.benLooks(ctx, t, shown)
		if err := ben.SendTeamAgentTask(ctx, &sidecar.TeamAgentTaskArgs{Ref: shown, TaskId: sidecar.NewId(), Text: "Go on.", Confirmed: true}); !errors.Is(err, sidecar.ErrTeamAgentLevel) {
			t.Fatalf("Ben may look, and his task was answered %v", err)
		}
		// it is that one session's alone
		requireUserBot5NoUse(ctx, t, ben, hidden, "Dana's other session, which she never gave")
		requireUserBot5OneManaged(ctx, t, ben, phoneHarness, shown.AgentId)
		for name, runId := range runs {
			if attached, err := ben.AttachRemoteHarness(ctx, phoneHarness, runId); err == nil {
				attached.Close()
				t.Fatalf("a look at one session let Ben attach to %s", name)
			}
		}
		if said, err := askUserBot5Management(ctx, t, ur, device, "--for=30m"); err == nil || !strings.Contains(said, "a teammate's own device is asked for one session at a time") {
			t.Fatalf("with one session given Ben asked for all of Dana's desktop: %v\n%s", err, said)
		}

		// Dana ends it at the desktop, whose session it is
		if err := core.EndTeamAgentAccess(ctx, &sidecar.TeamAgentEndArgs{GrantKey: given.GrantKey, Confirmed: true}); err != nil {
			t.Fatalf("end Ben's access: %v", err)
		}
		session.sync(ctx, t)
		requireUserBot5NoUse(ctx, t, ben, shown, "after Dana ended it")
		refuseUserBot5Member(ctx, t, ben, phoneHarness, runs[userBot5ShownName], "after Dana ended it")

		// she stops showing it: what was announced of it leaves Ben's list, and he can't ask for it any more
		if err := core.ShowTeamAgent(ctx, &sidecar.TeamAgentShowArgs{AgentId: shown.AgentId, Shown: false, Confirmed: true}); err != nil {
			t.Fatalf("stop showing Dana's session to the Team: %v", err)
		}
		if list := session.benSees(ctx, t, "nothing of Dana's", func(list *sidecar.TeamAgents) bool { return len(list.Agents) == 0 }); list.Closed {
			t.Fatal("asking for a session closed as Dana stopped showing hers")
		}
		if err := ask(shown); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("Ben asked for a session that Dana shows no longer: %v", err)
		}

		const opened = "run opened on the desktop"
		closing.Effects().Did(opened, userBot5ShownName)
		closing.Effects().Did(opened, userBot5HiddenName)
		closing.Effects().Read(opened, func(context.Context) ([]string, error) {
			names := []string{}
			for _, agent := range harness.Agents() {
				names = append(names, agent.Name())
			}
			return names, nil
		})
		// what Dana shows is the Team's to read, and what she doesn't is hers alone
		plantUserBotWords(closing, map[string][]string{"a session that Dana doesn't show": {userBot5HiddenName}})
		closing.Screens().Reads("desktop", "Dana's own sessions", func(ctx context.Context) (string, error) {
			states, err := json.Marshal(harness.AgentStates(ctx))
			return string(states), err
		})
		closing.Screens().Says("desktop", "Dana's own sessions", userBot5ShownName, userBot5HiddenName)
		showUserBotOutput(closing, "phone", "what Ben asks for", card, "works or waits", "nothing of what it works on")
		showUserBotOutput(closing, "laptop", "Ben's request at his terminal", said, userBot5ShownName, "You could see whether it's working")
		showUserBotOutput(closing, "laptop", "Dana's session at his terminal", looked, userBot5ShownName, "it waits for a task")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// With one session given, Dana's desktop names that one to Ben and no other, by its id and state.
func requireUserBot5OneManaged(ctx context.Context, t testing.TB, ben *sidecar.Sidecar, harness string, agentId sidecar.Id) {
	t.Helper()
	defer ben.UseMemberReplicaForTest(t)()
	view, err := ben.OpenHarnessManagement(ctx, harness)
	if err != nil {
		t.Fatalf("ask Dana's desktop for the session she gave: %v", err)
	}
	defer view.Close()
	agents, err := view.Agents(ctx)
	if err != nil || len(agents) != 1 || agents[0].Id != agentId || agents[0].Name != "" {
		t.Fatalf("Dana's desktop names to Ben %s, %v", userBot5AgentsText(agents), err)
	}
}

func userBot5AgentsText(agents []sidecar.HarnessManageAgent) string {
	lines := []string{}
	for _, agent := range agents {
		lines = append(lines, fmt.Sprintf("%s %q", agent.Id, agent.Name))
	}
	return "[" + strings.Join(lines, ", ") + "]"
}
