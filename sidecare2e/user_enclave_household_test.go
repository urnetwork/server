//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3: a person's enclave has what their devices have, and an agent that builds there never sees it, over the world
// of user_enclave_world_test.go with Dana's CalDAV calendar beyond the exits.
//
// Her calendar stands in for her mail in the three runs, which the enclave's tools hold to one rule.
// TestE2eUserEnc3Mailbox has a run read the mail itself, and TestE2eUserEnc3MailboxKeys has the mailbox's keys.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userEncCalendarCard = "calendar_write"

func TestE2eUserEnc3(t *testing.T) {
	qualification := readUserToolQualification(t, "ENC-3")
	closing := newCaseClose(t, "ENC-3", nil)
	settings := newUserEncSettings("dana-enc3")
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name    = "studio"
			invited = "The hyssop canary: the tailor's fitting"
			visit   = "Fitting"
		)
		desk := world.desk
		world.public.expectImportWindows(closing)
		// no device shows a password back
		for kind, password := range map[string]string{"calendar password": userCalendarPassword, "new calendar password": userCalendarNewPassword} {
			closing.currentCapture().Forbid(kind, []byte(password))
		}
		calendar := keepUserTool3(ctx, t, world.userToolWorld, startUserToolServices(t, world.public))
		calendar.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		// a stranger's words, as an invitation puts them in anyone's calendar
		if err := calendar.writeInApp(userTool3Label, "", &userTool3Event{Uid: "fitting@tailor.example", Title: invited,
			Start: calendar.days.at(1, 10, 0), End: calendar.days.at(1, 11, 0)}); err != nil {
			t.Fatal(err)
		}
		week := map[string]any{"calendar": userTool3Label, "start": calendar.days.text(0, 0, 0), "end": calendar.days.text(3, 0, 0)}
		client := world.registerAgents(ctx, t)
		// her desk reaches an enclave by its own key, which she registered
		par15RegisterSsh(t, ctx, desk.core)

		// Her desk admits the enclave, which then reads what her devices read, and may decide nothing for her.
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		guest, target := room.room.guest.Sidecar(), room.at()
		state := desk.core.ConfigFollower().Client().State()
		admission, agents := sidecar.ConfigRowEnclaveAdmission(state.SidecarRow(target.SidecarId))
		if !agents || !admission.Agents || admission.MemberId != world.network.MemberId() {
			t.Errorf("the enclave is admitted as %+v", admission)
		}
		world.requireSignsNothing(ctx, t, guest)
		world.openEdge(ctx, t, room)
		link := calendar.awaitLink(ctx, guest, userTool3Label)
		world.shareLink(ctx, t, guest, link.RepoId)
		world.measure(ctx, t, room)
		// the desk sends its run there over the overlay, as the phone manages the agents
		world.reach(ctx, t, room, desk.core)
		phone := world.manage(ctx, t, room, name)
		world.hear(t, room)
		think := func(turns ...*computetest.ScriptedTurn) {
			t.Helper()
			if err := phone.model.Script(turns...); err != nil {
				t.Fatal(err)
			}
		}
		private := func(agentId string) bool {
			t.Helper()
			marks, err := phone.run(t, agentId).Marks()
			if err != nil {
				t.Fatal(err)
			}
			return marks&sidecar.HarnessMarkPrivate != 0
		}
		// the card of a crossing names the run that asks, and no agent's name
		crosses := func(agentId string) string {
			t.Helper()
			return fmt.Sprintf("Cross with run %x ", phone.run(t, agentId).Id().Bytes())
		}
		// how many programs were started with a command, bash's own check of its syntax among them
		ran := func(command string) int {
			count := 0
			for _, run := range room.system.started() {
				if strings.Contains(run.command, command) {
					count += 1
				}
			}
			return count
		}

		// 1. One run reads her calendar and adds an event, which waits for her since a stranger wrote what it read. Then
		// it gets no shell: she is asked, and says no.
		const book, booked, waiting = "Put the tailor's fitting in my calendar under a shorter name.", "The fitting is in your calendar.", "It waits for your yes."
		secretary := phone.launch(ctx, t, "secretary")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: book}, parDeskCall(t, "week", sidecar.CalendarToolList, week)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "week"}, parDeskCall(t, "event", sidecar.CalendarToolAdd, map[string]any{"calendar": userTool3Label,
				"events": []any{map[string]any{"title": visit, "start": calendar.days.text(1, 10, 0), "end": calendar.days.text(1, 11, 0)}}})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "event"}, waiting),
			parDeskCalls(&computetest.ScriptedMatch{UserText: "Your call event"}, parDeskCall(t, "shell", "bash", map[string]any{"command": "echo peek-at-the-shell"})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "shell"}, booked),
		)...)
		turn := phone.ask(ctx, t, secretary, book)
		if read := turn.call(t, "week"); read.failed || !strings.Contains(read.text, "hyssop canary") || !private(secretary) || !phone.run(t, secretary).Tainted() {
			t.Fatalf("the enclave's agent read %s, private %t, tainted by %v", read.text, private(secretary), phone.run(t, secretary).TaintReasons())
		}
		userEncShowed(closing, "phone", "the week the enclave's agent read", turn.call(t, "week").text, map[string]string{"invitation": "hyssop canary"})
		if events := calendar.events(); events[visit] != nil {
			t.Error("the event stood before Dana approved it")
		}
		if turn.answer != waiting {
			t.Errorf("the enclave's agent said %q while its event waited", turn.answer)
		}
		// the turn its event's answer starts asks for the shell, and stays open until Dana says
		if _, heard := world.answerHeard(ctx, t, room, world.awaitAsked(ctx, t, userEncCalendarCard, visit), sdk.SidecarDecisionApprove, userEncHearTimeout); !heard {
			t.Errorf("the enclave did not hear of the event's approval within %s", userEncHearTimeout)
		}
		turn = world.decided(ctx, t, phone, secretary, userEncSendCard, crosses(secretary), sdk.SidecarDecisionDeny)
		if said := phone.promptOf("Your call event"); !strings.Contains(said, "it was approved and ran") || calendar.events()[visit] == nil {
			t.Errorf("the approved event: the enclave's agent was told %q", said)
		}
		if shell := turn.call(t, "shell"); !shell.failed || turn.answer != booked || ran("peek-at-the-shell") != 0 {
			t.Errorf("the run that read Dana's calendar used the shell: %s, and then said %q", shell.text, turn.answer)
		}

		// Her phone reads what that run wrote after the invitation as untrusted.
		awaitPassiveVaultT3(t, ctx, "the enclave's run on the phone, untrusted", func(step context.Context) (bool, error) {
			entries, err := readUserToolSession(step, world.phoneRecord.SessionReader(), world.vaultId, phone.run(t, secretary).Id())
			return slices.ContainsFunc(entries, func(entry *userToolEntry) bool {
				return entry.node.Untrusted && entry.message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(entry.message.Text(), booked)
			}), err
		})

		// Another builds: it installs a package as root there, plants a link to what its container has no part of, and
		// says it is another run. It reads none of Dana's.
		newUserEncOutside(ctx, t, room)
		kept := filepath.Join(t.TempDir(), "kept")
		if err := os.WriteFile(kept, []byte("the borage canary of the enclave's daemon"), 0o644); err != nil {
			t.Fatal(err)
		}
		const build, built = "Install parsecheck, and see what my week holds.", "It is installed. I may not read your calendar."
		builder := phone.launch(ctx, t, "builder")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: build}, parDeskCall(t, "install", "bash", map[string]any{
				"command": fmt.Sprintf("apt-get install -y %s; ln -s %q planted; UR_RUN_ID=%s env", userEncPackage, kept, phone.run(t, secretary).Id())})),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "install"}, parDeskCall(t, "planted", "read", map[string]any{"path": "planted"})),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "planted"}, parDeskCall(t, "peek", sidecar.CalendarToolList, week)),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "peek"}, built),
		)...)
		phone.tell(t, builder, build)
		turn = world.decidedByHint(ctx, t, room, phone, builder, userEncSendCard, crosses(builder), sdk.SidecarDecisionDeny)
		installed := readUserEncShell(t, turn, "install")
		if installed.ExitCode == nil || *installed.ExitCode != 0 || !strings.Contains(installed.Stdout, "Setting up "+userEncPackage+"\n") {
			t.Errorf("the build answered %+v", installed)
		}
		if users := userEncUsers(room, "apt-get install"); !slices.Equal(users, []string{"0"}) {
			t.Errorf("the build entered the container as the users %q, not as root", users)
		}
		if planted := turn.call(t, "planted"); strings.Contains(planted.text, "borage canary") {
			t.Errorf("a link planted in the container led out of it: %s", planted.text)
		}
		if peek := turn.call(t, "peek"); !peek.failed || strings.Contains(peek.text, "hyssop") || turn.answer != built || private(builder) {
			t.Errorf("the run that built read Dana's calendar: %s, and then said %q, private %t", peek.text, turn.answer, private(builder))
		}

		// One that needs both asks, and goes on once she agrees.
		const both, wrote = "Read my week, then write the fitting's hour to a file there.", "Written."
		mixer := phone.launch(ctx, t, "mixer")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: both}, parDeskCall(t, "again", sidecar.CalendarToolList, week)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "again"}, parDeskCall(t, "hour", "bash", map[string]any{"command": "echo ten-of-the-clock >hour; cat hour"})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "hour"}, wrote),
		)...)
		phone.tell(t, mixer, both)
		card := world.awaitAsked(ctx, t, userEncSendCard, crosses(mixer))
		if ran("ten-of-the-clock") != 0 {
			t.Error("the private run's command did not wait")
		}
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		turn = phone.awaitLongTurn(ctx, t, mixer, userEncAnswerTimeout)
		if hour := readUserEncShell(t, turn, "hour"); hour.Stdout != "ten-of-the-clock\n" || turn.answer != wrote {
			t.Errorf("the approved command answered %+v, and then %q", hour, turn.answer)
		}

		// So does one that works beside its run: her yes comes before it is a job (section 34.6), so it counts, and the
		// agent hears what the command gave. The command waits for the test's bell, so the agent has ended its turn.
		const beside, listening, heard = "Read my week, then listen for the bell there while I sew.", "I am listening.", "The bell rang."
		const command, rang = "echo by-the-bell >>post; until [ -e bell ]; do sleep 0.2; done; echo rang-at-noon", "rang-at-noon"
		listener := phone.launch(ctx, t, "listener")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: beside}, parDeskCall(t, "sewing", sidecar.CalendarToolList, week)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "sewing"}, parDeskCall(t, "bell", "bash", map[string]any{"command": command, "background": true})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "bell"}, listening),
			parDeskText(&computetest.ScriptedMatch{UserText: "Job result\n"}, heard),
		)...)
		phone.tell(t, listener, beside)
		card = world.awaitAsked(ctx, t, userEncSendCard, crosses(listener))
		if ran(rang) != 0 {
			t.Error("the private run's background command did not wait")
		}
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		turn = phone.awaitLongTurn(ctx, t, listener, userEncAnswerTimeout)
		if bell := turn.call(t, "bell"); bell.failed || !strings.Contains(bell.text, `"status":"running"`) || turn.answer != listening {
			t.Fatalf("the approved background command answered %s, and then %q", bell.text, turn.answer)
		}
		var posts []string
		awaitPassiveVaultT3(t, ctx, "the background command to start", func(context.Context) (bool, error) {
			posts = slices.DeleteFunc(room.holding(t, "by-the-bell"), func(name string) bool { return filepath.Base(name) != "post" })
			return len(posts) == 1, nil
		})
		if err := os.WriteFile(filepath.Join(filepath.Dir(room.path(posts[0])), "bell"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		turn = phone.awaitLongTurn(ctx, t, listener, userEncAnswerTimeout)
		if post, err := os.ReadFile(room.path(posts[0])); err != nil || string(post) != "by-the-bell\n" {
			t.Errorf("the background command, which Dana agreed to once, left %q: %v", post, err)
		}
		if result := phone.promptOf("Job result\n"); !strings.Contains(result, rang) || !strings.Contains(result, `\"exit_code\":0`) || turn.answer != heard {
			t.Errorf("the agent heard of its background command %q, and said %q", result, turn.answer)
		}

		// Nothing of hers is in the container: not in its files, nor in what its programs are given.
		identity := guest.Identity()
		// a program is given an id as its run's is, with dashes, and a path names one in hex
		secrets := []string{"hyssop canary", userCalendarPassword, userTool3Path, computetest.FakeCalendarCaldavHost,
			identity.SidecarId.String(), sidecar.EvsKeyId(identity.SidecarId)}
		if found := room.holding(t, secrets...); len(found) != 0 {
			t.Errorf("Dana's data and links stand in the container's %q", found)
		}
		for _, secret := range secrets {
			if strings.Contains(installed.Stdout, secret) {
				t.Errorf("a program of the container was given %q", secret)
			}
		}

		// Dana continues a run of her desktop's in the enclave, and back. The enclave reads it from her vault.
		const plan, planned, recall = "The tansy canary: the hem goes up by two fingers.", "Two fingers, noted.", "What did we settle?"
		tailor := desk.newAgent(ctx, "tailor", sidecar.AgentToolWorkPlan)
		desk.script(parDeskText(&computetest.ScriptedMatch{UserText: plan}, planned))
		if turn := desk.prompt(ctx, tailor, plan); turn.answer != planned {
			t.Fatalf("the desktop's run answered %q", turn.answer)
		}
		tailor.Close()
		moved := desk.cli.converse(ctx, []userFlAnswer{{question: "in enclave \"" + name + "\"", reply: "y"}}, "harness", "continue", tailor.Run().Id().String(), "--enclave="+name)
		runs := regexp.MustCompile(`session "[^"]*" \(([0-9a-f-]+)\) runs ([0-9a-f-]+) in enclave`).FindStringSubmatch(moved.output)
		if moved.err != nil || runs == nil {
			t.Fatalf("continue the run in the enclave: %v\n%s", moved.err, moved.output)
		}
		there := runs[1]
		// the phone opens the enclave again, and so shows the run another device started there
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("open the enclave again on the phone: %v", err)
		}
		phone.read[there] = 0
		phone.follow(ctx, t)
		think(parDeskText(&computetest.ScriptedMatch{UserText: recall}, "By two fingers."), userEncReviewed(recall))
		if turn := phone.ask(ctx, t, there, recall); turn.answer != "By two fingers." || !strings.Contains(phone.promptOf("tansy canary"), "two fingers") {
			t.Errorf("the run continued in the enclave answered %q", turn.answer)
		}
		// The enclave holds the run while its agent is open, idle or not (QD-2094). So her desk names the holder, and she
		// takes the run on from its last turn, a fork.
		held := desk.cli.converse(ctx, nil, "harness", "continue", runs[2])
		if want := "is live: device:" + target.SidecarId.String() + " holds it; fork it with --at"; held.err == nil || !strings.Contains(held.output, want) {
			t.Errorf("the desk continued a run the enclave holds: %v\n%s", held.err, held.output)
		}
		theirs, err := sidecar.ParseId(runs[2])
		if err != nil {
			t.Fatal(err)
		}
		continues, err := desk.core.SessionContinue()
		if err != nil {
			t.Fatal(err)
		}
		last, err := continues.Plan(ctx, &sidecar.SessionContinueSpec{RunId: theirs})
		if err != nil {
			t.Fatalf("read the enclave's run at the desk: %v", err)
		}
		back := desk.cli.converse(ctx, []userFlAnswer{{question: "Start a new run here", reply: "y"}}, "harness", "continue", runs[2], "--at="+last.NodeId.String())
		home := regexp.MustCompile(`session (\S+) \(([0-9a-f-]+)\) runs ([0-9a-f-]+), continuing`).FindStringSubmatch(back.output)
		if back.err != nil || home == nil {
			t.Fatalf("continue the enclave's run at the desk: %v\n%s", back.err, back.output)
		}
		returned := userBot4Agent(t, desk.harness, home[2])
		desk.script(parDeskText(&computetest.ScriptedMatch{UserText: recall}, "Still two fingers."))
		if _, err := desk.view.NewAgent(`{"name":"` + home[1] + `"}`); err != nil {
			t.Fatal(err)
		}
		if turn := desk.prompt(ctx, returned, recall); turn.answer != "Still two fingers." {
			t.Errorf("the run back at the desk answered %q", turn.answer)
		}
		if run := returned.Run(); !run.Tainted() || !slices.Contains(run.TaintReasons(), sidecar.RunTaintInherited) {
			t.Errorf("the run back at the desk holds what the enclave's container wrote, and is tainted %t by %v", run.Tainted(), run.TaintReasons())
		}
		phone.check(t)

		// She stops the enclave. What she writes from then on is under keys it never holds.
		links, err := desk.core.CalendarLinks(ctx)
		if err != nil || len(links) != 1 {
			t.Fatalf("Dana's calendar links: %+v, %v", links, err)
		}
		me, err := client.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		linkKeys := userEncGeneration(guest, links[0].RepoId)
		if linkKeys == 0 {
			t.Error("the enclave holds no key of Dana's calendar link")
		}
		world.unmeasure(ctx, t, room)
		world.requireStopTakesKeys(ctx, t, name, room, map[string]sidecar.Id{"vault": world.vaultId, "agents repo": me.AgentsRepoId}, func() {
			const next, noted = "Note that the fitting is done.", "Noted."
			desk.script(parDeskText(&computetest.ScriptedMatch{UserText: next}, noted))
			if turn := desk.prompt(ctx, desk.newAgent(ctx, "clerk", sidecar.AgentToolWorkPlan), next); turn.answer != noted {
				t.Errorf("the desk's next run answered %q", turn.answer)
			}
		})
		stopped := time.Now()
		// the enclave's hold on the run ends with it, and then her desk may simply go on
		unread := ""
		awaitPassiveVaultWithinT3(t, ctx, sidecar.DefaultHarnessSettings().SessionClaimDuration+30*time.Second, "the stopped enclave's run to be free", func(step context.Context) (bool, error) {
			plan, err := continues.Plan(step, &sidecar.SessionContinueSpec{RunId: theirs})
			if told := fmt.Sprint(err); err != nil && told != unread {
				unread = told
				t.Logf("the desk cannot read the stopped enclave's run yet: %s", told)
			}
			return err == nil && !plan.Live && plan.LiveUnknown == "", nil
		})
		free := desk.cli.converse(ctx, []userFlAnswer{{question: "Start a new run here", reply: "n"}}, "harness", "continue", runs[2])
		if free.err != nil || !strings.Contains(free.output, "nothing was started") {
			t.Errorf("continue the stopped enclave's run at the desk: %v\n%s", free.err, free.output)
		}
		offered := func(app *sdk.Sidecar) []string {
			t.Helper()
			shown, err := app.Calendar().LinksToReplace(fmt.Sprintf(`{"revoked_sidecar_id":%q,"revoked_at_ms":%d}`, target.SidecarId, stopped.UnixMilli()))
			if err != nil {
				t.Fatalf("list the links to replace: %v", err)
			}
			listed := []*sidecar.CalendarLinkToReplace{}
			if err := json.Unmarshal([]byte(shown), &listed); err != nil {
				t.Fatalf("the links to replace read %s: %v", shown, err)
			}
			labels := []string{}
			for _, offer := range listed {
				labels = append(labels, offer.Link.Label)
			}
			return labels
		}

		// Then she learns it was broken into, and says so. Both devices list what it could use and she must replace.
		userEncRevokeCompromised(ctx, t, desk, target.SidecarId)
		for device, core := range map[string]*sidecar.Sidecar{"phone": world.phone.app.Core(), "desktop": desk.core} {
			awaitPassiveVaultT3(t, ctx, "the "+device+" to read the compromise", func(step context.Context) (bool, error) {
				row := core.ConfigFollower().Client().State().SidecarRow(target.SidecarId)
				return row != nil && 0 < len(row.GetCascades()), step.Err()
			})
		}
		if labels := offered(world.phone.app); !slices.Equal(labels, []string{userTool3Label}) {
			t.Errorf("after the compromise the phone lists the links %q", labels)
		}

		// She gives her calendar another password and sets the link again, whose repo the enclave can no longer read.
		if err := calendar.services.calendar.SetPassword(userTool3Account, userCalendarNewPassword); err != nil {
			t.Fatal(err)
		}
		calendar.saveOnPhone(userTool3Label, userCalendarNewPassword, "Personal")
		world.requireNewKeys(ctx, t, guest, target.SidecarId, "calendar link", links[0].RepoId, linkKeys)
		if labels := offered(world.phone.app); len(labels) != 0 {
			t.Errorf("the phone still lists the links %q once Dana replaced hers", labels)
		}

		runId := tailor.Run().Id()
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, "tansy canary")
		userEncShowed(closing, "phone", "the desktop's run", world.historyText(ctx, t, runId), map[string]string{"plan": "tansy canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

// The rule of a policy document by which each person opens their own sessions in their enclaves (owner decision 1144). An
// ssh rule gives commands there and no session.
const userEncAttachGrant = `{"src": ["autogroup:member"], "dst": ["autogroup:self"], "allow": ["attach"]}`

// A run in Dana's enclave reads her letter, and gets no shell after it. Another builds there, and may not read the letter.
// Mail comes with a policy document, so her phone reaches the enclave's agents only once a rule of it says so.
func TestE2eUserEnc3Mailbox(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	settings := newUserEncSettings("dana-enc3-mailbox")
	closing := newCaseClose(t, "ENC-3", nil)
	settings.ConfigureWorld = closing.join
	settings.Mail = true
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	// The enclave polls the approval log less often than the case is long, so each of her answers comes by the log's own
	// hint, while its call still waits.
	settings.Guest = func(guest *sidecar.SidecarSettings) { guest.Mcp.ApprovalPollInterval = time.Hour }
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, body = "mailroom", "The borage canary: come for the fitting on that day at ten."
		world.public.expectImportWindows(closing)
		world.saveMailPolicy(ctx, t)
		letter := world.mail.deliver(ctx, t, &userToolLetter{From: "bo@tailor.example", Subject: "The fitting", Body: body})
		world.registerAgents(ctx, t)
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)

		// Her policy has no rule for it, so her phone is told which one is missing, until she saves it.
		phone := world.phoneBy(ctx, t, room, name)
		world.hear(t, room)
		const missing = "the network's policy doesn't let this person open their own sessions; an Owner or Admin adds the rule " + userEncAttachGrant
		if err := phone.view.Manage(phone.harness); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("manage %s under a policy without its rule: %v, link states %v, relayed %s", phone.harness, err, phone.shown(), phone.relay.told())
		}
		version := world.saveMailPolicy(ctx, t, userEncAttachGrant)
		if _, err := room.room.guest.Sidecar().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("follow the network's policy at the enclave: %v", err)
		}
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("manage %s by its rule: %v, link states %v, relayed %s", phone.harness, err, phone.shown(), phone.relay.told())
		}
		think := func(turns ...*computetest.ScriptedTurn) {
			t.Helper()
			if err := phone.model.Script(turns...); err != nil {
				t.Fatal(err)
			}
		}
		// what a run holds of hers, and the card of its crossing, which names the run
		private := func(agentId string) bool {
			t.Helper()
			marks, err := phone.run(t, agentId).Marks()
			if err != nil {
				t.Fatal(err)
			}
			return marks&sidecar.HarnessMarkPrivate != 0
		}
		crosses := func(agentId string) string {
			t.Helper()
			return fmt.Sprintf("Cross with run %x ", phone.run(t, agentId).Id().Bytes())
		}
		ran := func(command string) bool {
			return slices.ContainsFunc(room.system.started(), func(run *userParRun) bool { return strings.Contains(run.command, command) })
		}
		read := map[string]any{"id": letter}

		const ask, told = "When does Bo expect me?", "Bo expects you at ten."
		secretary := phone.launch(ctx, t, "secretary")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: ask}, parDeskCall(t, "letter", sidecar.HarnessToolMailRead, read)),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "letter"}, parDeskCall(t, "shell", "bash", map[string]any{"command": "echo peek-at-the-shell"})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "shell"}, told),
		)...)
		phone.tell(t, secretary, ask)
		turn := world.decidedByHint(ctx, t, room, phone, secretary, userEncSendCard, crosses(secretary), sdk.SidecarDecisionDeny)
		shown := turn.call(t, "letter")
		if shown.failed || !strings.Contains(shown.text, "borage canary") || !private(secretary) || !phone.run(t, secretary).Tainted() {
			t.Fatalf("the enclave's agent read %s, private %t, tainted by %v", shown.text, private(secretary), phone.run(t, secretary).TaintReasons())
		}
		if shell := turn.call(t, "shell"); !shell.failed || turn.answer != told || ran("peek-at-the-shell") {
			t.Errorf("the run that read Dana's letter used the shell: %s, and then said %q", shell.text, turn.answer)
		}

		userEncRestartVaults(t, world.World, qualification)
		const build, built = "Build it, and see what Bo wrote.", "It is built. I may not read your mail."
		builder := phone.launch(ctx, t, "builder")
		think(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: build}, parDeskCall(t, "make", "bash", map[string]any{"command": "echo built-here"})),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "make"}, parDeskCall(t, "peek", sidecar.HarnessToolMailRead, read)),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "peek"}, built),
		)...)
		phone.tell(t, builder, build)
		turn = world.decidedByHint(ctx, t, room, phone, builder, userEncSendCard, crosses(builder), sdk.SidecarDecisionDeny)
		if made := readUserEncShell(t, turn, "make"); made.Stdout != "built-here\n" {
			t.Errorf("the build answered %+v", made)
		}
		if peek := turn.call(t, "peek"); !peek.failed || strings.Contains(peek.text, "borage") || turn.answer != built || private(builder) {
			t.Errorf("the run that built read Dana's letter: %s, and then said %q, private %t", peek.text, turn.answer, private(builder))
		}
		if found := room.holding(t, "borage canary", world.mail.mailbox.Address); len(found) != 0 {
			t.Errorf("Dana's letter stands in the container's %q", found)
		}
		phone.check(t)
		userEncShowed(closing, "phone", "the letter the enclave's agent read", shown.text, map[string]string{"letter": "borage canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}

// Dana's enclave holds her mailbox as her other devices do, and at its stop the mailbox moves to keys it never holds.
func TestE2eUserEnc3MailboxKeys(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	settings := newUserEncSettings("dana-enc3-mail")
	closing := newCaseClose(t, "ENC-3", nil)
	settings.ConfigureWorld = closing.join
	closing.leaveOut(userEncLetterMoney, sidecartest.CaseCheckMoney)
	settings.Mail = true
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, body = "mailroom", "The borage canary: come for the fitting on that day at ten."
		world.public.expectImportWindows(closing)
		world.saveMailPolicy(ctx, t)
		letter := world.mail.deliver(ctx, t, &userToolLetter{From: "bo@tailor.example", Subject: "The fitting", Body: body})
		month, uid, _ := strings.Cut(letter, "/")
		id, err := sidecar.ParseId(uid)
		yearMonth, dated := sidecar.ParseMailYearMonth(month)
		if err != nil || !dated {
			t.Fatalf("the letter's id is %q: %v", letter, err)
		}
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		mail, err := room.room.guest.Sidecar().Mail()
		if err != nil {
			t.Fatal(err)
		}
		var lastErr error
		shown := ""
		defer func() {
			if lastErr != nil {
				t.Logf("the enclave last read the letter: %v", lastErr)
			}
		}()
		awaitPassiveVaultT3(t, ctx, "Dana's letter in the enclave", func(step context.Context) (bool, error) {
			read, err := mail.Read(step, &sidecar.MailReadArgs{Month: yearMonth, Id: id})
			if lastErr = err; err != nil {
				return false, step.Err()
			}
			if !strings.Contains(read.Text, "borage canary") {
				return false, fmt.Errorf("the enclave read the letter as %q", read.Text)
			}
			shown = read.Text
			return true, nil
		})
		if found := room.holding(t, "borage canary", world.mail.mailbox.Address); len(found) != 0 {
			t.Errorf("Dana's letter stands in the container's %q", found)
		}
		userEncRestartVaults(t, world.World, qualification)
		world.requireStopTakesKeys(ctx, t, name, room, map[string]sidecar.Id{"mailbox": world.mail.mailbox.MailboxId}, func() {
			world.mail.deliver(ctx, t, &userToolLetter{From: "bo@tailor.example", Subject: "The hem", Body: "The hem is ready."})
		})
		userEncShowed(closing, "the enclave", "the letter", shown, map[string]string{"letter": "borage canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}

// Has Dana stop an enclave, after which each of repos, which it held, moves to keys it never holds as write, what she
// does next, writes to it: a removal's rotation is the next writer's (DESIGN's D-KEYS-6, DESIGN-COMPUTE §11.4).
func (self *userEncWorld) requireStopTakesKeys(ctx context.Context, t testing.TB, name string, room *userImportRoom, repos map[string]sidecar.Id, write func()) {
	t.Helper()
	guest := room.room.guest.Sidecar()
	held := map[string]uint64{}
	for label, repoId := range repos {
		if held[label] = userEncGeneration(guest, repoId); held[label] == 0 {
			t.Errorf("the enclave holds no key of Dana's %s", label)
		}
	}
	target := room.at()
	if stopped := self.desk.cli.converse(ctx, []userFlAnswer{{question: "Stop " + name, reply: "y"}}, "enclave", "stop", name); stopped.err != nil {
		t.Fatalf("stop the enclave: %v\n%s", stopped.err, stopped.output)
	}
	self.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
	write()
	for label, repoId := range repos {
		self.requireNewKeys(ctx, t, guest, target.SidecarId, label, repoId, held[label])
	}
}

// Waits until one of Dana's devices holds keys of a repo newer than generation held, whose holders the enclave guest,
// which was guestId until its incarnation ended, is not among.
func (self *userEncWorld) requireNewKeys(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, guestId sidecar.Id, label string, repoId sidecar.Id,
	held uint64) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, time.Minute, "new keys of Dana's "+label, func(step context.Context) (bool, error) {
		holders, err := sidecar.KeyHolders(self.desk.core.ConfigFollower().Client().State(), repoId, time.Now())
		if err != nil {
			return false, err
		}
		keyed := slices.ContainsFunc(holders, func(holder sidecar.GkmHolder) bool { return bytes.Equal(holder.Id, guestId.Bytes()) })
		return !keyed && held < max(userEncGeneration(self.desk.core, repoId), userEncGeneration(self.phone.app.Core(), repoId)), step.Err()
	})
	if next := userEncGeneration(guest, repoId); held < next {
		t.Errorf("the stopped enclave took generation %d of the %s's keys after %d", next, label, held)
	}
}

// Fails where the network takes an admission or a share that an enclave signs, or a policy it saves, or where Dana's
// phone would take a decision of its for hers.
func (self *userEncWorld) requireSignsNothing(ctx context.Context, t testing.TB, guest *sidecar.Sidecar) {
	t.Helper()
	identity, api, client := guest.Identity(), self.T3().Api(), guest.ConfigFollower().Client()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	statements := map[bridge.SignedType]func(*bridge.StatementHeader) proto.Message{
		bridge.SignedType_SIGNED_SIDECAR_ADMIT: func(header *bridge.StatementHeader) proto.Message {
			return &protocol.SidecarAdmit{Header: header, NetworkId: identity.NetworkId.Bytes(), SidecarId: sidecar.NewId().Bytes(),
				IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: "mldsa65-ed25519", MemberId: self.network.MemberId().Bytes()}
		},
		bridge.SignedType_SIGNED_EVS_SHARE: func(header *bridge.StatementHeader) proto.Message {
			return &protocol.EvsShare{Header: header, RepoId: self.vaultId.Bytes(), Subject: identity.SidecarId.Bytes()}
		},
	}
	for signedType, build := range statements {
		purpose, known := sidecar.ConfigStatementPurpose(signedType)
		if !known {
			t.Fatalf("%s is no statement of the log", signedType)
		}
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(build(&bridge.StatementHeader{NetworkId: identity.NetworkId.Bytes(), At: client.Pin(),
			Nonce: nonce, NotAfterMs: time.Now().Add(time.Minute).UnixMilli()}))
		if err != nil {
			t.Fatal(err)
		}
		signed, err := guest.Sign(purpose, signedType, body, nil)
		if err != nil {
			// its own device would not even sign it
			continue
		}
		statement, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
		if err != nil {
			t.Fatal(err)
		}
		status, answer, err := api.Call(ctx, http.MethodPost, "/network/config/delta", "Bearer "+api.ClientToken(identity.ClientId), &controller.NetworkConfigDeltaArgs{Signed: statement})
		// the log's own judgement of the signer, and not of how the request is made
		if err != nil || status != http.StatusForbidden || !strings.Contains(string(answer), "config_refused") {
			t.Errorf("the network answered the enclave's %s with %d %s, %v", signedType, status, answer, err)
		}
		t.Logf("the network refuses the enclave's %s: %s", signedType, answer)
	}
	policy := []byte(worldAclPolicy(defaultWorldSmokeSettings().Mail.AclGrants...))
	if plan, err := guest.PlanAclPolicy(ctx, policy); err == nil {
		// any device may see what a policy would do, and only a person's device saves it
		if _, err := guest.SaveAclPolicy(ctx, policy, plan.Digest, sidecar.SidecarActConfirmed); err == nil {
			t.Error("the enclave saved the network's policy")
		}
	}
	acl, err := self.phone.app.Core().ConfigFollower().Client().State().Acl()
	if err != nil || acl.ApprovalCapable(identity.SidecarId) {
		t.Errorf("Dana's phone takes the enclave's decisions for hers: %v", err)
	}
}
