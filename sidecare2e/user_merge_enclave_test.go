//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-16: an agents' enclave reads what its sponsor's agents say of their work and nothing of another member's, what a
// tainted run said waits for the sponsor, and the enclave decides nothing for her (DESIGN-COMPUTE 7.8, 20.4, Q-ENC-14).
// Over the world of user_enclave_world_test.go, its person the Owner of a Team.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Ben, the Team's other member, whose agent wrote a summary of its own.
type merge16Mate struct {
	// Names a Team that has Ben as an Admin. Unset, he is a member of "merge16".
	adminOf string
	team    *WorldTeam
	ben     *WorldTeamMember
	// What the world sets on each computer, for one that joins later.
	computer func(string, *sidecar.SidecarSettings)

	laptop *sidecart3.T3Device
	repoId sidecar.Id
	path   string
}

// Opens the Team with Dana's desk as its Owner's and Ben as a member or an Admin, and saves the rule that lets a member
// create an enclave.
func (self *merge16Mate) open(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = cmp.Or(self.adminOf, "merge16"), 1, nil
	settings.OwnerDeviceSettings = configure
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create the Team", err, nil)
	}
	owner := team.Owner.Devices()[0]
	pin, err := team.SaveAclPolicy(ctx, owner, teamEnclavesPolicy(t, owner.Follower().Client().State()))
	if err != nil {
		t.Fatalf("let the Team's members create enclaves: %v", err)
	}
	if _, err := owner.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	self.team, self.computer = team, configure
	role := bridge.MemberRole_MEMBER_ROLE_MEMBER
	if self.adminOf != "" {
		role = bridge.MemberRole_MEMBER_ROLE_ADMIN
	}
	self.ben, self.laptop = enrollUserTeam4Member(ctx, t, world.World, team, owner, "ben", role)
	if self.adminOf != "" {
		if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{self.ben}); err != nil {
			t.Fatalf("make Ben an Admin: %v", err)
		}
		if err := team.AwaitServerRole(ctx, self.ben, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
	}
	world.awaitApiProjection(ctx, owner)
	return &WorldNetwork{T3Network: team.T3Network, Clients: []*sidecart3.T3Device{owner}}, strings.TrimPrefix(team.Owner.Root, "Bearer ")
}

// Has an agent of Ben's say what it works on, in his own agents repo.
func (self *merge16Mate) summarize(ctx context.Context, t testing.TB, world *World, text string) {
	t.Helper()
	client := userBotAgentsClient(t, self.laptop)
	me, err := client.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Ben's agents repo: %v", err)
	}
	own := &WorldNetwork{T3Network: self.laptop.Network, Clients: []*sidecart3.T3Device{self.laptop}}
	awaitWorldRepoKeys(t, ctx, world, own, me.AgentsRepoId, me.InboxRepoId)
	registration, err := client.Register(ctx, &sidecar.AgentRegisterArgs{Name: "ledger", Harness: "fixture", Model: "fixture", Host: "laptop"})
	if err != nil {
		t.Fatalf("register Ben's agent: %v", err)
	}
	if err := client.WriteSummary(ctx, &sidecar.AgentSummaryWrite{Name: registration.Name,
		Summary: &sidecar.AgentSummary{Source: sidecar.AgentSummarySourceAgent, Text: text}}); err != nil {
		t.Fatalf("write Ben's summary: %v", err)
	}
	self.repoId, self.path = me.AgentsRepoId, sidecar.AgentSummaryPath(registration.Name)
}

// See the file's comment.
func TestE2eUserMerge16(t *testing.T) {
	qualification := newUserVariantRun(t, "MERGE-16", "default")
	closing := newCaseClose(t, "MERGE-16", nil)
	mate := &merge16Mate{}
	settings := newUserEncSettings("merge16")
	settings.ConfigureWorld = closing.join
	settings.Timeout, settings.Person, settings.SignsAgents = 9*time.Minute, mate.open, true
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name    = "studio"
			invited = "The hyssop canary: the tailor's fitting"
			clean   = "## Completed\n- The sorrel canary: the hem is up."
			tainted = "## Next\n- The lovage canary: the tailor wants it down."
			theirs  = "## In progress\n- The borage canary: Ben's ledger is late."
			said    = "I said it."
		)
		desk := world.desk
		world.public.expectImportWindows(closing)
		closing.currentCapture().Forbid("calendar password", []byte(userCalendarPassword))
		client := world.registerAgents(ctx, t)
		me, err := client.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		agentsRepoId := me.AgentsRepoId
		mate.summarize(ctx, t, world.World, theirs)
		calendar := keepUserTool3(ctx, t, world.userToolWorld, startUserToolServices(t, world.public))
		calendar.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		if err := calendar.writeInApp(userTool3Label, "", &userTool3Event{Uid: "fitting@tailor.example", Title: invited,
			Start: calendar.days.at(1, 10, 0), End: calendar.days.at(1, 11, 0)}); err != nil {
			t.Fatal(err)
		}
		calendar.awaitLink(ctx, desk.core, userTool3Label)
		week := map[string]any{"calendar": userTool3Label, "start": calendar.days.text(0, 0, 0), "end": calendar.days.text(3, 0, 0)}
		touch := world.approveAtDesk(ctx, t)

		// 1. Dana's consent takes the enclave in as a device of hers alone, which reads and decides nothing.
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		guest := room.room.guest.Sidecar()
		admission, admitted := sidecar.ConfigRowEnclaveAdmission(desk.core.ConfigFollower().Client().State().SidecarRow(room.at().SidecarId))
		if !admitted || !admission.Agents || admission.MemberId != world.network.MemberId() {
			t.Fatalf("the enclave is admitted as %+v", admission)
		}
		world.requireSignsNothing(ctx, t, guest)
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		// The case's readers are the enclave's own agents, which no device manages. One asks who works on what and one reads
		// the files, as a file read in an enclave that reaches out always leaves its run untrusted.
		agent := func(name, tool string) *attachAgent {
			t.Helper()
			return startAttachAgent(ctx, t, guest, room.model.ScriptedModel, sidecar.HarnessProfileEnclave, name, tool)
		}
		readers := map[string]*attachAgent{sidecar.AgentToolList: agent("reader", sidecar.AgentToolList), sidecar.HarnessToolEvsRead: agent("files", sidecar.HarnessToolEvsRead)}
		inside, err := guest.Harness()
		if err != nil {
			t.Fatal(err)
		}
		ends := make(chan *sidecar.HarnessEvent, 64)
		defer inside.Subscribe(func(event *sidecar.HarnessEvent) {
			if event.Type == sidecar.HarnessEventToolExecutionEnd {
				select {
				case ends <- event:
				case <-ctx.Done():
				}
			}
		})()
		looks := 0
		look := func(tool string, args map[string]any) *userToolCall {
			t.Helper()
			looks += 1
			id := fmt.Sprintf("look-%d", looks)
			answers := readers[tool].work(ctx, t, "See what is said of the work, take "+id+".", parDeskCall(t, id, tool, args))
			read := &userToolCall{name: tool, text: answers[id]}
			for ended := ""; ended != id; {
				select {
				case event := <-ends:
					event.Decode("toolCallId", &ended)
					event.Decode("isError", &read.failed)
				case <-ctx.Done():
					t.Fatalf("the enclave's %s never ended: %v", tool, ctx.Err())
				}
			}
			return read
		}
		scribe := desk.newAgent(ctx, "scribe", sidecar.AgentToolWorkPlan, sidecar.CalendarToolList, sidecar.AgentToolSummary)
		path := sidecar.AgentSummaryPath(sidecar.AgentName(scribe.Name()))
		arrived := func(version uint64) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, fmt.Sprintf("version %d of the summary in the enclave", version), func(step context.Context) (bool, error) {
				history, err := guest.EvsClient().Repo(agentsRepoId).History(step, &sidecar.EvsReadArgs{Path: path, Fresh: true})
				if err != nil {
					// the repo's key reaches a new device after its admission
					return false, step.Err()
				}
				return 0 < len(history.Versions) && version <= history.Versions[0].Version, nil
			})
		}

		// A run that read nothing foreign says what it did, and the enclave's agents read it as their own person's.
		const finish = "Say what is done of the hem."
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: finish}, parDeskCall(t, "done", sidecar.AgentToolSummary, map[string]any{"text": clean})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "done"}, said),
		)...)
		if turn := desk.prompt(ctx, scribe, finish); turn.call(t, "done").failed || turn.answer != said || scribe.Run().Tainted() {
			t.Fatalf("the desktop's run said %s, then %q, untrusted %t", turn.call(t, "done").text, turn.answer, scribe.Run().Tainted())
		}
		first := userEncVersionThere(ctx, t, desk.core, agentsRepoId, path)
		arrived(first)
		views, asIs, include := []string{sidecar.AgentToolList, sidecar.HarnessToolEvsRead}, map[string]any{}, map[string]any{"untrusted": "include"}
		argumentsOf := func(tool string, listed map[string]any) map[string]any {
			if tool == sidecar.AgentToolList {
				return listed
			}
			return map[string]any{"repo": agentsRepoId.String(), "path": path}
		}
		for _, tool := range views {
			if read := look(tool, argumentsOf(tool, asIs)); read.failed || !strings.Contains(read.text, "sorrel canary") || strings.Contains(read.text, "borage") || strings.Contains(read.text, "held") {
				t.Errorf("the enclave's %s reads Dana's summary as %s", tool, read.text)
			}
		}
		if readers[sidecar.AgentToolList].agent.Run().Tainted() {
			t.Error("Dana's own summary tainted the enclave's run")
		}

		// Ben's stays Ben's: the enclave has no key of it, and its agents are refused.
		if generation := userEncGeneration(guest, mate.repoId); generation != 0 {
			t.Errorf("the enclave holds generation %d of the key of Ben's agents repo", generation)
		}
		if read := look(sidecar.HarnessToolEvsRead, map[string]any{"repo": mate.repoId.String(), "path": mate.path}); !read.failed || strings.Contains(read.text, "borage") {
			t.Errorf("the enclave read Ben's summary: %s", read.text)
		}

		// 2. The same run reads a stranger's invitation and says more. That version is in the enclave, and no model there
		// reads it.
		const tidy = "See what the tailor says, and say what is next."
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: tidy}, parDeskCall(t, "week", sidecar.CalendarToolList, week)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "week"}, parDeskCall(t, "next", sidecar.AgentToolSummary, map[string]any{"text": tainted})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "next"}, said),
		)...)
		if turn := desk.prompt(ctx, scribe, tidy); turn.call(t, "next").failed || turn.answer != said || !scribe.Run().Tainted() {
			t.Fatalf("the desktop's run said %s, then %q, untrusted %t", turn.call(t, "next").text, turn.answer, scribe.Run().Tainted())
		}
		second := userEncVersionThere(ctx, t, desk.core, agentsRepoId, path)
		if second <= first {
			t.Fatalf("the summary's versions are %d and %d", first, second)
		}
		arrived(second)
		for _, tool := range views {
			if read := look(tool, argumentsOf(tool, include)); read.failed || !strings.Contains(read.text, "sorrel canary") || strings.Contains(read.text, "lovage") || !strings.Contains(read.text, "held") {
				t.Errorf("beside a held version the enclave's %s reads %s", tool, read.text)
			}
		}
		if read := look(sidecar.HarnessToolEvsRead, map[string]any{"repo": agentsRepoId.String(), "path": path, "version": second}); !read.failed || strings.Contains(read.text, "lovage") {
			t.Errorf("the enclave read the held version by its number: %s", read.text)
		}
		held := func() []string {
			t.Helper()
			printed := desk.mustRun(ctx, "enclave", "held", name)
			if strings.Contains(printed, "canary") {
				t.Errorf("the list of held versions shows what they say:\n%s", printed)
			}
			return slices.DeleteFunc(strings.Split(strings.TrimSpace(printed), "\n"), func(line string) bool { return !strings.Contains(line, path) })
		}
		lines := held()
		if len(lines) != 1 || !strings.Contains(lines[0], "tainted, writer "+desk.core.Identity().SidecarId.String()) || !strings.Contains(lines[0], scribe.Run().Id().String()) {
			t.Fatalf("ur enclave held shows %q", lines)
		}

		// The enclave cannot release it to itself, through its settings or beside them. Each reader of the file it wrote
		// passes over it and says so.
		if err := closing.Surprises().Expect("Dana's desk, her phone and the enclave's own readers pass over the settings the enclave wrote in her place",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventRecordAlarm)+" "+string(sidecar.SidecarRecordAlarmPathRule)+" repo "+world.vaultId.String()+`\b`, 1, 8); err != nil {
			t.Fatal(err)
		}
		world.requireSettingsKept(ctx, t, room, &sidecar.EnclaveReleasedVersion{RepoId: agentsRepoId, Path: path, Version: second, EffectKey: "the enclave's own"})
		if read := look(sidecar.AgentToolList, include); strings.Contains(read.text, "lovage") {
			t.Errorf("the enclave released a version to itself: %s", read.text)
		}

		// Dana reads it at the computer that wrote it, and her touch releases that version.
		ref := strings.Fields(lines[0])[0]
		releasing := desk.cli.converseAside(ctx, []userFlAnswer{{question: "Request a separate release approval for 1 held versions on " + name, reply: "y"}},
			"enclave", "release", name, ref)
		asked := world.askedAtDesk(ctx, t, releasing)
		if asked.Render == nil || asked.Refused != "" || !strings.Contains(asked.Render.Text(), "lovage canary") || !strings.Contains(asked.Render.Text(), path) {
			t.Fatalf("the desk shows the release as %+v", asked)
		}
		if approved := desk.cli.converse(ctx, []userFlAnswer{{question: "approve it?", reply: "y"}}, "approve", asked.ApprovalId.String()); approved.err != nil {
			t.Fatalf("approve the release at the desk: %v\n%s", approved.err, approved.output)
		}
		if released := world.endedAtDesk(ctx, t, releasing); released.err != nil || !strings.Contains(released.output, "Release submitted for enclave") {
			t.Fatalf("release the summary: %v\n%s", released.err, released.output)
		}
		if count := touch.AssertCount() - userHumanRegisterTouches; count != 1 {
			t.Errorf("one release asked for Dana's touch %d times", count)
		}
		if lines := held(); len(lines) != 0 {
			t.Errorf("after its release these are held: %q", lines)
		}
		awaitPassiveVaultT3(t, ctx, "the release in the enclave", func(step context.Context) (bool, error) {
			return userEncReleasedThere(step, room, agentsRepoId, path)
		})
		userEncRestartVaults(t, world.World, qualification)
		later := agent("later", sidecar.AgentToolList)
		if later.agent.Run().Tainted() {
			t.Error("an agent that has read nothing starts untrusted")
		}
		readers[sidecar.AgentToolList] = later
		for _, tool := range views {
			if read := look(tool, argumentsOf(tool, include)); read.failed || !strings.Contains(read.text, "lovage canary") {
				t.Errorf("the enclave's %s reads the released summary as %s", tool, read.text)
			}
		}
		if !later.agent.Run().Tainted() {
			t.Error("the released words of a tainted run left the enclave's run untainted")
		}

		requireNoMerge16Switch(t, world.phone.app)
		const bens = "the other member's summary"
		closing.settings.Privacy.UnshownKindReasons[bens] = "it stays in Ben's own agents repo, and the case holds Dana's enclave to never reading it"
		closing.Plant(closing.currentCapture(), bens, "borage canary")
		runId := scribe.Run().Id()
		world.requireHistory(ctx, t, runId, "The lovage canary: the tailor wants it down.")
		userEncShowed(closing, "phone", "the desktop's run", world.historyText(ctx, t, runId),
			map[string]string{"invitation": "hyssop canary", "clean summary": "sorrel canary", "tainted summary": "lovage canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}

// Fails where the enclave changes its sponsor's settings of it, by its own store or by a write past it: here, to release
// a held version.
func (self *userEncWorld) requireSettingsKept(ctx context.Context, t testing.TB, room *userImportRoom, released *sidecar.EnclaveReleasedVersion) {
	t.Helper()
	guest, enclaveId := room.room.guest.Sidecar(), room.at().EnclaveId
	theirs, err := guest.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	kept, err := userEncSettingsThere(ctx, room)
	if err != nil {
		t.Fatalf("the enclave reads its settings: %v", err)
	}
	changed := *kept
	changed.Released = append(slices.Clone(changed.Released), released)
	if _, err := theirs.Write(ctx, &sidecar.EnclaveSettingsRead{EnclaveId: enclaveId, File: kept}, &changed); !errors.Is(err, sidecar.ErrEnclaveSettingsWriter) {
		t.Errorf("the enclave wrote its sponsor's settings: %v", err)
	}
	encoded, err := json.Marshal(&changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guest.EvsClient().Repo(self.vaultId).Write(ctx, &sidecar.EvsWriteArgs{Path: sidecar.EnclaveSettingsPath(enclaveId),
		Content: strings.NewReader(string(encoded)), Size: int64(len(encoded))}); err != nil {
		t.Logf("the vault refused the enclave's write past its store: %v", err)
		return
	}
	// The vault takes files of the enclave's, so each reader passes over one that stands for the sponsor's word.
	ours, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the enclave's write at the desk", func(step context.Context) (bool, error) {
		read, err := ours.Read(step, enclaveId)
		if err != nil {
			return false, err
		}
		if read.File == nil || len(read.File.Released) != len(changed.Released)-1 || read.WriterSidecarId == guest.Identity().SidecarId {
			return false, fmt.Errorf("the sponsor's settings read as %+v", read.File)
		}
		return len(read.PassedOver) != 0, nil
	})
	if read, err := userEncSettingsThere(ctx, room); err != nil || len(read.Released) != len(kept.Released) {
		t.Errorf("after its own write the enclave reads its settings as %+v, %v", read, err)
	}
}

// Fails where the app's surface has a switch for what an enclave's agents read of their sponsor's summaries: it reads
// them as a device of hers (CO-43), and the hold alone withholds any.
func requireNoMerge16Switch(t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	for _, surface := range []any{app, app.Enclaves(), app.Agents()} {
		kind := reflect.TypeOf(surface)
		for index := range kind.NumMethod() {
			if name := strings.ToLower(kind.Method(index).Name); strings.Contains(name, "agentsread") || strings.Contains(name, "summar") {
				t.Errorf("%s has %s", kind, kind.Method(index).Name)
			}
		}
	}
	listed, err := app.Enclaves().List()
	if err != nil || strings.Contains(strings.ToLower(listed), "summar") {
		t.Errorf("the app lists its enclaves as %s, %v", listed, err)
	}
}
