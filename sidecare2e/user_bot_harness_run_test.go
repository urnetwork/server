//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-6 (INTEGRATION.md): a task from the person's phone runs in the Claude Code session open on her laptop, as that
// session's own turn. user_bot_harness_every_test.go has the other harnesses.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

const (
	// where a chaos run may lose EVS
	userBot6WhileQueued  = "while Dana's task waits behind the busy session"
	userBot6WhileAsked   = "after Dana answered the session's prompt"
	userBot6AfterClosing = "after a session closed on its task"

	userBot6SameFolder = "queued: it would write in the same folder"
	userBot6SiteFolder = "website"
	userBot6Site       = "dana-claude-website"
	userBot6Channel    = "dana-claude-channel"
	userBot6Text       = "Look at the build output."
	// Past the 75 minutes an offer stands without its laptop (§7.12).
	userBot6Slept = 76 * time.Minute
)

// A run's card as the phone's app lists it, with the controls it draws.
type userBot6Card struct {
	userFlCard
	Stopped   string `json:"stopped"`
	Stoppable bool   `json:"stoppable"`
	Steer     string `json:"steer"`
	Prompt    *struct {
		Id       string `json:"id"`
		Text     string `json:"text"`
		Device   string `json:"device"`
		Local    bool   `json:"local"`
		Personal bool   `json:"personal"`
		Relayed  bool   `json:"relayed"`
	} `json:"prompt"`
}

// Dana's phone and laptop in Ana's team.
type userBot6Desk struct {
	world   *teeComputeWorld
	closing *caseClose
	phone   *userFlPhone
	laptop  *userFlLaptop
	dana    *userFlMember
	// the tasks a session took, by who asked
	person, agent []string
}

// Waits for the phone's card of a run to pass ready, and answers it.
func (self *userBot6Desk) await(t testing.TB, ctx context.Context, run, what string, ready func(*userBot6Card) bool) *userBot6Card {
	t.Helper()
	var found *userBot6Card
	awaitUserHelp(t, ctx, "the phone's card of "+run+" "+what, func() bool {
		raw, err := self.phone.app.HarnessRuns().List()
		if err != nil {
			t.Fatalf("list the phone's runs: %v", err)
		}
		cards := []*userBot6Card{}
		if err := json.Unmarshal([]byte(raw), &cards); err != nil {
			t.Fatalf("read the phone's runs %s: %v", raw, err)
		}
		index := slices.IndexFunc(cards, func(card *userBot6Card) bool { return card.Id == run })
		if index < 0 {
			return false
		}
		found = cards[index]
		return ready(found)
	})
	return found
}

// Waits for the card to read state. The phone alone shows a task as queued from
// the start, so queued counts once the session's device has read the task.
func (self *userBot6Desk) awaitState(t testing.TB, ctx context.Context, run, state string) *userBot6Card {
	t.Helper()
	return self.await(t, ctx, run, "reads "+state, func(card *userBot6Card) bool {
		return card.State == state && (state != "queued" || card.Acknowledged)
	})
}

// Sends one request of the app's composer.
func (self *userBot6Desk) request(t testing.TB, request map[string]any) (run string, matches []string) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.phone.app.HarnessRuns().Start(string(raw))
	if err != nil {
		t.Fatalf("send a task from the app: %v", err)
	}
	var started struct {
		Run     string   `json:"run"`
		Matches []string `json:"matches"`
	}
	if err := json.Unmarshal([]byte(answer), &started); err != nil {
		t.Fatalf("read the app's answer %s: %v", answer, err)
	}
	return started.Run, started.Matches
}

// Sends a task to the one session named, by its offer.
func (self *userBot6Desk) send(t testing.TB, ctx context.Context, sessionId, task string) string {
	t.Helper()
	run, _ := self.request(t, map[string]any{"offer": userFlOfferOf(t, self.phone.offers(t), sessionId).Id, "task": task, "when_busy": "auto"})
	if run == "" {
		t.Fatalf("the task to %s opened no run", sessionId)
	}
	return run
}

// Has a busy session take a task at its turn's end, as its own next turn.
func (self *userBot6Desk) hand(t testing.TB, ctx context.Context, session *userFlSession, run, task string) {
	t.Helper()
	// a turn's end waits only for a task the laptop has read (§16.7)
	self.phone.awaitQueued(t, ctx, run)
	if handed := session.finish(t); !strings.Contains(handed, task) {
		t.Errorf("%s's next turn is not the task: %q", session.sessionId, handed)
		// a device that refused the task says why on its card
		t.Fatalf("the task's card reads %+v", self.await(t, ctx, run, "leaves the queue", func(card *userBot6Card) bool { return card.State != "queued" }))
	}
	self.took(run)
	self.awaitState(t, ctx, run, "started")
}

// Notes a task the person sent that a session took.
func (self *userBot6Desk) took(run string) {
	self.person = append(self.person, run)
	self.closing.Effects().Did(userFlRunEffect, run)
}

// Ends the session's turn with nothing more for it, and reads the result.
func (self *userBot6Desk) result(t testing.TB, ctx context.Context, session *userFlSession, run string) *userBot6Card {
	t.Helper()
	if again := session.finish(t); again != "" {
		t.Fatalf("%s was handed another task: %q", session.sessionId, again)
	}
	card := self.awaitState(t, ctx, run, "finished")
	if !strings.Contains(card.Result, "Recorded answer from the ") || card.Prompt != nil || card.Stoppable || card.Steer != "" {
		t.Errorf("the finished task's card reads %+v", card)
	}
	return card
}

// Runs one of the phone's run commands, whose screen has to say each of says.
func (self *userBot6Desk) command(t testing.TB, ctx context.Context, answers []userFlAnswer, says []string, args ...string) string {
	t.Helper()
	ended := self.phone.cli.converse(ctx, answers, append([]string{"run"}, args...)...)
	if ended.err != nil {
		t.Fatalf("ur run %s: %v\n%s", args[0], ended.err, ended.output)
	}
	for _, text := range says {
		if !strings.Contains(ended.output, text) {
			t.Errorf("ur run %s does not say %q:\n%s", args[0], text, ended.output)
		}
	}
	return ended.output
}

// Shows a run on the phone as what, and has the case's close hold that screen
// to each of says.
func (self *userBot6Desk) shows(t testing.TB, ctx context.Context, what string, run string, says ...string) {
	t.Helper()
	self.closing.Screens().Showed("phone", what, self.command(t, ctx, nil, says, "show", run))
	self.closing.Screens().Says("phone", what, says...)
}

// Checks each run's signed origin in the record: Dana's own from her phone,
// and her agent's, which read other writers' words first, from her laptop.
func (self *userBot6Desk) checkOrigins(t testing.TB, ctx context.Context) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.dana.records[1]); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	origins, err := self.dana.attachedOrigins(ctx, self.dana.records[0])
	if err != nil {
		t.Fatal(err)
	}
	person, agent := []string{}, []string{}
	for _, origin := range origins {
		run := sidecar.AgentThreadId(origin.GetThreadId()).String()
		device := self.phone.device
		if origin.GetAgent() != "" {
			agent, device = append(agent, run), self.laptop.device
		} else {
			person = append(person, run)
		}
		if !slices.Equal(origin.GetSidecarId(), device.Sidecar().Identity().SidecarId.Bytes()) || !slices.Equal(origin.GetMemberId(), device.MemberId.Bytes()) ||
			origin.GetTainted() != (origin.GetAgent() != "") {
			t.Errorf("the record gives run %s the origin %v, which is not %s's", run, origin, device.Name)
		}
	}
	for _, check := range []struct{ got, want []string }{{got: person, want: self.person}, {got: agent, want: self.agent}} {
		slices.Sort(check.got)
		if want := slices.Sorted(slices.Values(check.want)); !slices.Equal(check.got, want) {
			t.Errorf("the record holds the runs %v, want %v", check.got, want)
		}
	}
}

// One tool's answer in a recorded session, as its model reads it.
func userBot6Tool(t testing.TB, session *userFlSession, tool string, args map[string]any) *harnessRunAnswer {
	t.Helper()
	reply := session.tool(t, tool, args)
	var result struct {
		IsError    bool              `json:"isError"`
		Structured *harnessRunAnswer `json:"structuredContent"`
	}
	if reply.Refusal != "" {
		t.Fatalf("%s %v was refused: %s", tool, args, reply.Refusal)
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil || result.IsError || result.Structured == nil {
		t.Fatalf("%s %v answered %s: %v", tool, args, reply.Result, err)
	}
	return result.Structured.runDigits(t)
}

// Dana says "on opus 5.5 max, fix the flaky test" on her phone. The task runs
// in the Claude Code session she has open on her laptop, on her own plan, as
// that session's own turn. Every prompt is hers to answer, and every end of a
// task reaches the phone.
func TestE2eUserBot6(t *testing.T) {
	schedule := readUserBotSchedule(t, "BOT-6", []string{"recorded-harnesses"}, []string{userBot6WhileQueued, userBot6WhileAsked, userBot6AfterClosing})
	t.Cleanup(func() { schedule.report(t) })
	closing := newUserFlRunClose(t, "BOT-6")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	closeChannel := sidecar.OpenAttachedPreviewForTest(t, strings.Repeat("6e", 20), sidecar.AttachedReleasePathForTest{
		Binary: userFlClaude, Version: userFlHarnessClients[userFlClaude].Version, Path: "channel"})
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		clock := newParClock()
		team := newUserFlTeam(t, ctx, world, executable)
		team.configure = func(name string, settings *sidecar.SidecarSettings) {
			if strings.HasPrefix(name, "dana-phone") {
				if settings.Skill == nil {
					settings.Skill = sidecar.DefaultSkillSettings()
				}
				settings.Skill.SetClockForTest(clock)
			}
		}
		devices := team.join(t, ctx, world, "dana", "dana-phone", "dana-laptop")
		dana := setUpUserFlMember(t, ctx, world, nil, devices...)
		dana.closeRuns(closing)
		desk := &userBot6Desk{world: world, closing: closing, dana: dana, phone: newUserFlPhone(t, ctx, executable, devices[0]),
			laptop: newUserFlLaptop(t, ctx, executable, devices[1], nil)}
		phone, laptop := desk.phone, desk.laptop
		gate, err := world.InstallApprovalGate(ctx, laptop.device.t3)
		if err != nil {
			t.Fatal(err)
		}
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		phone.teeOnly(t, false)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		reread := func(ctx context.Context) (string, error) {
			var body strings.Builder
			file, err := phone.device.Sidecar().EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
			if err != nil {
				return "", err
			}
			return file.PushId.String() + " " + body.String(), nil
		}

		claude := userBot6Offered(t, ctx, desk, team)
		userBot6Fix(t, ctx, desk, claude, func(checkpoint string) { schedule.at(ctx, t, world.World, checkpoint, reread) })
		userBot6Pick(t, ctx, desk, claude)
		userBot6AtTheLaptop(t, ctx, desk, claude, gate)
		userBot6Ends(t, ctx, desk, claude)
		schedule.at(ctx, t, world.World, userBot6AfterClosing, reread)
		last := userBot6Preview(t, ctx, desk, closeChannel)

		desk.checkOrigins(t, ctx)
		requireUserFlBrokerIdle(t, world)

		// Also: the laptop sleeps, and with nobody to refresh it the last open session's offer greys.
		clock.advance(userBot6Slept)
		awaitUserHelp(t, ctx, "the sleeping laptop's session greys", func() bool {
			rows := userFlHarnessRows(phone.picker(t, false))
			return len(rows) == 1 && rows[userFlClaudeName+laptop.device.Name] == "Session closed"
		})
		asleep := phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", userFlFixText)...)
		if asleep.err == nil || !strings.Contains(asleep.output, "no open matching session of Claude Code") {
			t.Errorf("the phone sent a task to a sleeping laptop: %v\n%s", asleep.err, asleep.output)
		}
		// awake again, Dana leaves Claude Code
		last.close(t)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// 1. The picker lists the open session. Dana accepts its harness's disclosure
// once, and nobody else sees the session or may send it anything.
func userBot6Offered(t testing.TB, ctx context.Context, desk *userBot6Desk, team *userFlTeam) *userFlSession {
	t.Helper()
	phone, laptop := desk.phone, desk.laptop
	claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
	offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, userFlClaudeSession), userFlClaudeSession)
	name := userFlClaudeName + laptop.device.Name
	if rows := userFlHarnessRows(phone.picker(t, false)); !maps.Equal(rows, map[string]string{name: ""}) {
		t.Errorf("the picker's sessions are %v, want %q", rows, name)
	}
	listed := phone.cli.converse(ctx, nil, "models", "--harness")
	if listed.err != nil || !strings.Contains(listed.output, "Opus 5.5") || !strings.Contains(listed.output, laptop.device.Name) {
		t.Errorf("ur models --harness does not list the session: %v\n%s", listed.err, listed.output)
	}

	if offer.Disclosure == nil || offer.Disclosure.Acknowledged || offer.Disclosure.Id != "harness:"+userFlClaude {
		t.Fatalf("the session is offered with the disclosure %+v", offer.Disclosure)
	}
	unread := map[string]any{"offer": offer.Id, "task": userFlFixText}
	raw, err := json.Marshal(unread)
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := phone.app.HarnessRuns().Start(string(raw)); err == nil || !strings.Contains(err.Error(), "disclosure_required") {
		t.Fatalf("a task left before Dana read the disclosure: %s, %v", answer, err)
	}
	if _, err := phone.app.Disclosures(); err != nil {
		t.Fatalf("open the disclosures: %v", err)
	}
	if err := phone.app.AckDisclosure(offer.Disclosure.Id); err != nil {
		t.Fatalf("accept Claude Code's disclosure: %v", err)
	}
	awaitUserHelp(t, ctx, "the accepted disclosure", func() bool {
		return userFlOfferOf(t, phone.offers(t), userFlClaudeSession).Disclosure.Acknowledged
	})

	// Ana owns the network and Dana's sessions are still not hers; a CI runner and the network's indexer have no person.
	ana := newUserFlPhone(t, ctx, team.anaCli.executable, team.ana)
	if seen, err := ana.app.HarnessRuns().Offers(); err == nil && strings.TrimSpace(seen) != "[]" && strings.TrimSpace(seen) != "null" {
		t.Errorf("another member sees Dana's sessions: %s", seen)
	}
	tagged, err := team.AddTagged(ctx, team.ana.t3, "ci", 2)
	if err != nil {
		t.Fatalf("add the tagged CI runner and the indexer: %v", err)
	}
	indexerId := tagged[1].Sidecar().Identity().SidecarId
	designateUserMailIndexer(ctx, t, desk.world.World, team.WorldTeam, team.ana.t3, indexerId)
	for _, device := range []*sidecart3.T3Device{tagged[1], laptop.device.t3} {
		awaitUserHelp(t, ctx, device.Name+" to know the network's indexer", func() bool {
			if err := device.Follower().Client().CatchUp(ctx); err != nil {
				return false
			}
			return slices.ContainsFunc(device.Follower().VerifiedState().Indexers(), func(indexer sidecar.ConfigIndexer) bool { return indexer.SidecarId == indexerId })
		})
	}
	senders := map[string]*userGatewayCli{"another member": ana.cli}
	for index, who := range []string{"a tagged sidecar", "the network's indexer"} {
		senders[who] = newUserModelPolicyCli(t, ctx, team.anaCli.executable, tagged[index].Sidecar(), userFlPersonMethods()...)
	}
	for who, cli := range senders {
		ended := cli.converse(ctx, nil, userFlRunArgs("opus 5.5", userFlFixText)...)
		if ended.err == nil || strings.Contains(ended.output, "[y/N]") || strings.Contains(ended.output, userFlClaudeSession) ||
			strings.Contains(ended.output, laptop.device.Name) {
			t.Errorf("%s's task was not refused at once: %v\n%s", who, ended.err, ended.output)
		}
		if who != "another member" && !strings.Contains(ended.output, "not_own_device") {
			t.Errorf("%s is not told why:\n%s", who, ended.output)
		}
	}
	// none holds the key the sessions' files are sealed under: what the indexer serves is the network's, not a member's vault
	for _, device := range []*sidecart3.T3Device{team.ana.t3, tagged[0], tagged[1]} {
		client, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Repo(desk.dana.vaultId).List(ctx, &sidecar.EvsReadArgs{Path: "offers", NoWait: true}); err == nil {
			t.Errorf("%s lists Dana's open sessions", device.Name)
		}
	}
	return claude
}

// 2. The session is busy and the fix would write in its folder, so the task
// waits. It starts as the session's own turn, asks Dana on her phone before a
// command runs, takes her steer and returns its result.
func userBot6Fix(t testing.TB, ctx context.Context, desk *userBot6Desk, claude *userFlSession, at func(checkpoint string)) {
	t.Helper()
	phone, laptop := desk.phone, desk.laptop
	capture := desk.world.T3().Net().Capture()
	fix := userFlFixText + " " + capture.CanaryText("a started task")
	steer := "run it ten times too " + capture.CanaryText("a steer")
	file := filepath.Join(laptop.project, "flaky_test.txt")
	claude.prompt(t, userBot6Text)

	offer := userFlOfferOf(t, phone.offers(t), userFlClaudeSession)
	run := desk.send(t, ctx, userFlClaudeSession, fix)
	waiting := desk.awaitState(t, ctx, run, "queued")
	if waiting.Reason != userBot6SameFolder || waiting.Position != 1 || waiting.Device != laptop.device.Name || waiting.Project != userFlProject ||
		waiting.Session != userFlClaudeSession {
		t.Errorf("the waiting task's card reads %+v", waiting)
	}
	if shown := desk.command(t, ctx, nil, []string{userBot6SameFolder, "place 1"}, "show", run); !namesUserFlId(shown, run) {
		t.Errorf("ur run show names another run than %s:\n%s", run, shown)
	}
	at(userBot6WhileQueued)
	desk.hand(t, ctx, claude, run, fix)
	for _, thread := range userFlThreads(t, ctx, phone.device) {
		if request := thread.Messages[0].Message.Run; thread.Thread.String() == run &&
			(request.Model != "harness/"+userFlClaude+"/"+userFlOwnModels[userFlClaude] || request.Effort != offer.Effort) {
			t.Errorf("the task asks for %s at %s, not the model and effort Dana named", request.Model, request.Effort)
		}
	}

	// the command waits for Dana, and her answer is good for it alone
	ask := func(command string) *userBot6Card {
		t.Helper()
		claude.call(t, &userFlHarnessCall{Op: "guard", Text: command})
		card := desk.await(t, ctx, run, "shows the prompt", func(card *userBot6Card) bool { return card.State == "waiting" && card.Prompt != nil })
		if !card.Prompt.Relayed || !card.Prompt.Local || !card.Prompt.Personal || card.Prompt.Device != laptop.device.Name ||
			!strings.Contains(card.Prompt.Text, strconv.Quote(command)) || strings.Contains(card.Prompt.Text, "addRules") {
			t.Errorf("the phone shows the prompt %+v", card.Prompt)
		}
		return card
	}
	const write = "printf fixed > flaky_test.txt"
	first := ask(write)
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command ran before Dana answered: %v", err)
	}
	for _, standing := range []string{`"allow":true,"always":true`, `"decision":"always"`, `"allow":true,"remember":"session"`} {
		if err := phone.app.HarnessRuns().Answer(`{"run":"` + run + `","prompt":"` + first.Prompt.Id + `",` + standing + `}`); err == nil {
			t.Errorf("the phone takes the standing answer %s", standing)
		}
	}
	desk.command(t, ctx, []userFlAnswer{{question: "Confirm allow for this prompt only", reply: "y"}}, []string{write}, "answer", run, first.Prompt.Id, "allow")
	allowed := claude.call(t, &userFlHarnessCall{Op: "guarded"})
	if data, err := os.ReadFile(file); err != nil || string(data) != "fixed" || allowed.Decision != "allow" || allowed.ExitCode != 0 {
		t.Errorf("the allowed command ended %+v and left %q: %v", allowed, data, err)
	}
	claude.asks++
	desk.awaitState(t, ctx, run, "started")
	at(userBot6WhileAsked)

	second := ask("rm flaky_test.txt")
	if second.Prompt.Id == first.Prompt.Id {
		t.Error("the next command took the first one's prompt")
	}
	if err := phone.app.HarnessRuns().Answer(`{"run":"` + run + `","prompt":"` + first.Prompt.Id + `","allow":true}`); err == nil {
		t.Error("an answered prompt took another answer")
	}
	if err := phone.app.HarnessRuns().Answer(`{"run":"` + run + `","prompt":"` + second.Prompt.Id + `","allow":false}`); err != nil {
		t.Fatalf("deny the second command: %v", err)
	}
	if denied := claude.call(t, &userFlHarnessCall{Op: "guarded"}); denied.Decision != "deny" {
		t.Errorf("the denied command ended %+v", denied)
	}
	claude.asks++
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the denied command ran: %v", err)
	}
	if card := desk.awaitState(t, ctx, run, "started"); card.Steer != "after_turn" {
		t.Errorf("the running task's card reads %+v", card)
	}

	desk.command(t, ctx, []userFlAnswer{{question: "Send follow_up to run ", id: run, reply: "y"}}, nil, "steer", "--follow-up", run, steer)
	if handed := claude.finish(t); handed != steer {
		t.Errorf("the session's next turn is not Dana's steer: %q", handed)
	}
	card := desk.result(t, ctx, claude, run)
	transcript := claude.transcript(t)
	if strings.Count(transcript, fix) != 1 || strings.Count(transcript, steer) != 1 {
		t.Error("the session did not take the task and the steer once each")
	}
	desk.shows(t, ctx, "a finished task", run, "finished", card.Result)
	claude.show(t, desk.closing, fix, steer)
}

// 3. Two sessions offer the model, and Dana picks one. She takes back a task
// that still waits.
func userBot6Pick(t testing.TB, ctx context.Context, desk *userBot6Desk, claude *userFlSession) {
	t.Helper()
	phone := desk.phone
	place := *desk.laptop
	place.project = filepath.Join(filepath.Dir(desk.laptop.project), userBot6SiteFolder)
	if err := os.MkdirAll(place.project, 0o700); err != nil {
		t.Fatal(err)
	}
	site := place.open(t, ctx, userFlClaude, userBot6Site, "claude")
	offers := phone.awaitOffers(t, ctx, userFlClaudeSession, userBot6Site)
	run, matches := desk.request(t, map[string]any{"model": "opus 5.5", "effort": "max", "task": "name the slow pages"})
	want := []string{}
	number := 0
	for _, offer := range offers {
		want = append(want, offer.Id)
		if offer.Session == userBot6Site {
			number = len(want)
		}
	}
	slices.Sort(want)
	slices.Sort(matches)
	if run != "" || !slices.Equal(matches, want) {
		t.Errorf("a task two sessions could take opened %q and offered %v, want %v", run, matches, want)
	}
	picked := phone.runInSession(t, ctx, site, "opus 5.5", "name the slow pages",
		userFlAnswer{question: "Opus 5.5 · Claude Code · " + userBot6SiteFolder, until: "Choose one session by number  ", reply: strconv.Itoa(number)},
		userFlAnswer{question: "Send a task to ", reply: "y"})
	if picked.Session != userBot6Site || picked.Project != userBot6SiteFolder || strings.Contains(claude.transcript(t), "name the slow pages") {
		t.Errorf("the task did not go to the session Dana picked: %+v", picked)
	}
	desk.took(picked.Id)

	claude.prompt(t, userBot6Text)
	waiting := desk.send(t, ctx, userFlClaudeSession, "rename the test")
	desk.awaitState(t, ctx, waiting, "queued")
	desk.command(t, ctx, []userFlAnswer{{question: "Stop or withdraw run ", id: waiting, reply: "y"}}, nil, "stop", waiting)
	if card := desk.awaitState(t, ctx, waiting, "stopped"); card.Stopped != "withdrawn" || card.Result != "" {
		t.Errorf("the withdrawn task's card reads %+v", card)
	}
	if handed := claude.finish(t); handed != "" {
		t.Errorf("the session received a withdrawn task: %q", handed)
	}
	desk.closing.Effects().Refused(userFlRunEffect, waiting)
	site.close(t)
	phone.awaitOffers(t, ctx, userFlClaudeSession)
}

// A harness that takes no answer from elsewhere waits at the laptop, and the
// phone says so. An agent that read other writers' words asks for a task only
// as Dana approves it.
func userBot6AtTheLaptop(t testing.TB, ctx context.Context, desk *userBot6Desk, claude *userFlSession, gate *sidecar.ApprovalGate) {
	t.Helper()
	phone, laptop := desk.phone, desk.laptop
	codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
	offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession), userFlCodexSession)
	if offer.Disclosure == nil || offer.Disclosure.Acknowledged {
		t.Errorf("Claude Code's disclosure stands for Codex: %+v", offer.Disclosure)
	}
	codex.prompt(t, userBot6Text)
	run := phone.start(t, offer, "check the lint")
	desk.hand(t, ctx, codex, run, "check the lint")
	codex.call(t, &userFlHarnessCall{Op: "guard", Text: "printf clean > lint.txt"})
	card := desk.await(t, ctx, run, "shows the prompt", func(card *userBot6Card) bool { return card.State == "waiting" && card.Prompt != nil })
	if card.Prompt.Relayed || card.Prompt.Device != laptop.device.Name || !strings.Contains(card.Prompt.Text, "lint.txt") {
		t.Errorf("Codex's prompt reads %+v on the phone", card.Prompt)
	}
	desk.shows(t, ctx, "a prompt at the laptop", run, "It waits for your answer at "+laptop.device.Name)
	if err := phone.app.HarnessRuns().Answer(`{"run":"` + run + `","prompt":"` + card.Prompt.Id + `","allow":true}`); err == nil {
		t.Error("the phone answered a prompt Codex can't relay")
	}
	if held := codex.call(t, &userFlHarnessCall{Op: "guarded"}); !held.Waiting || held.Decision != "" {
		t.Errorf("Codex's prompt was answered without Dana: %+v", held)
	}
	if done := codex.call(t, &userFlHarnessCall{Op: "guarded", Text: "allow"}); done.Decision != "allow" || done.ExitCode != 0 {
		t.Errorf("the command Dana allowed at the laptop ended %+v", done)
	}
	desk.await(t, ctx, run, "goes on", func(card *userBot6Card) bool { return card.State != "waiting" && card.Prompt == nil })
	desk.result(t, ctx, codex, run)

	// Codex reads the sessions' own words, which taint its run, and then asks Claude Code
	codex.prompt(t, "Have Claude Code check the test.")
	listed := userBot6Tool(t, codex, "harness_models", map[string]any{})
	model := "harness/" + userFlClaude + "/" + userFlOwnModels[userFlClaude]
	if listed.Trust != mcp.McpTrustUntrusted || !slices.ContainsFunc(listed.Data.Models, func(row *mcp.McpHarnessModel) bool { return row.Model == model }) {
		t.Errorf("harness_models lists %+v as %s", listed.Data.Models, listed.Trust)
	}
	const task = "Read flaky_test.txt and say whether it holds."
	args := map[string]any{"harness": userFlClaude, "model": model, "task": task, "when_busy": "queue"}
	asked := userBot6Tool(t, codex, "harness_run", args)
	if asked.Data.Outcome != "approval_pending" || asked.Data.ApprovalId == "" || asked.Data.Run != "" {
		t.Fatalf("a tainted run's task did not wait for Dana: %+v", asked.Data)
	}
	claude.prompt(t, userBot6Text)
	if handed := claude.finish(t); handed != "" {
		t.Errorf("the session received a task Dana has not approved: %q", handed)
	}
	if err := flushCaseRecord(ctx, desk.dana.records[1]); err != nil {
		t.Fatal(err)
	}
	approvalId, err := sidecar.ParseId(asked.Data.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	item := awaitUserRecordApprovalItem(ctx, t, phone.app.GetApprovals(), approvalId)
	userBot6Approve(ctx, t, desk, gate, item, approvalId, task)
	var sent *harnessRunAnswer
	awaitUserHelp(t, ctx, "the approved task leaves", func() bool {
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		sent = userBot6Tool(t, codex, "harness_run", args)
		return sent.Data.Outcome == "sent"
	})
	claude.prompt(t, userBot6Text)
	phone.awaitQueued(t, ctx, sent.Data.Run)
	if handed := claude.finish(t); !strings.Contains(handed, task) || !strings.Contains(handed, mcp.McpUntrustedBegin) {
		t.Errorf("the agent's task reached the session as Dana's own words: %q", handed)
	}
	desk.agent = append(desk.agent, sent.Data.Run)
	desk.closing.Effects().Did(userFlRunEffect, sent.Data.Run)
	if again := claude.finish(t); again != "" {
		t.Errorf("the session was handed another task: %q", again)
	}
	if done := userBot6Tool(t, codex, "harness_run_wait", map[string]any{"run": sent.Data.Run, "timeout": 20}); done.Data.State != "done" ||
		!strings.Contains(done.Data.Result, "Recorded answer from the Claude plan.") {
		t.Errorf("the agent reads its task's end as %+v", done.Data)
	}
	if handed := codex.finish(t); handed != "" {
		t.Fatalf("Codex was handed %q", handed)
	}
	codex.close(t)
	phone.awaitOffers(t, ctx, userFlClaudeSession)
}

// Dana reads the task and where it goes in the app, and approves it once.
func userBot6Approve(ctx context.Context, t testing.TB, desk *userBot6Desk, gate *sidecar.ApprovalGate, item *sdk.SidecarApprovalItem, approvalId sidecar.Id, task string) {
	t.Helper()
	pending, err := desk.dana.records[0].Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(pending, func(row *sidecar.RecordPendingApproval) bool {
		return row.Request != nil && row.Request.ApprovalId() == approvalId
	})
	if index < 0 || pending[index].Refused != nil {
		t.Fatalf("the phone holds no signed request of the approval it shows: %+v", item)
	}
	if !strings.Contains(item.Text, task) {
		t.Errorf("the phone's approval does not show the task:\n%s", item.Text)
	}
	approveUserRecordAction(ctx, t, desk.phone.app.GetApprovals(), desk.dana.records[0], desk.dana.records[1], gate, approvalId, sdk.SidecarDecisionApprove,
		desk.phone.device.Sidecar().Identity().SidecarId, pending[index].Request)
}

// Also: the plan's limit ends a task, and the result says so. The session
// closes on a running task and on one behind it, and with none left Dana is
// told which harness would take the model.
func userBot6Ends(t testing.TB, ctx context.Context, desk *userBot6Desk, claude *userFlSession) {
	t.Helper()
	phone := desk.phone
	claude.prompt(t, userBot6Text)
	limited := desk.send(t, ctx, userFlClaudeSession, "profile the test")
	desk.hand(t, ctx, claude, limited, "profile the test")
	claude.call(t, &userFlHarnessCall{Op: "limit"})
	if card := desk.awaitState(t, ctx, limited, "finished"); card.Stopped != "limit" || card.Reason != "rate_limit" || !strings.Contains(card.Result, userBot6LimitText) {
		t.Errorf("the task the plan's limit ended reads %+v", card)
	}
	desk.shows(t, ctx, "a task the plan's limit ended", limited, "rate_limit", "limit", userBot6LimitText)

	claude.prompt(t, userBot6Text)
	cut := desk.send(t, ctx, userFlClaudeSession, "rewrite the test")
	desk.hand(t, ctx, claude, cut, "rewrite the test")
	behind := desk.send(t, ctx, userFlClaudeSession, "document the test")
	desk.awaitState(t, ctx, behind, "queued")
	claude.close(t)
	if card := desk.awaitState(t, ctx, cut, "stopped"); card.Stopped != "session_closed" || card.Result != "" || card.Stoppable {
		t.Errorf("the task its session closed under reads %+v", card)
	}
	if card := desk.awaitState(t, ctx, behind, "failed"); !strings.Contains(card.Reason, "The session closed before it reached this task.") {
		t.Errorf("the task behind the closed session reads %+v", card)
	}
	desk.closing.Effects().Refused(userFlRunEffect, behind)
	phone.awaitOffers(t, ctx)
	none := phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", userFlFixText)...)
	if none.err == nil || !strings.Contains(none.output, "no open matching session of Claude Code") || strings.Contains(none.output, "[y/N]") {
		t.Errorf("Dana is not told which harness offers the model: %v\n%s", none.err, none.output)
	}
	desk.closing.Screens().Showed("phone", "no session offers the model", none.output)
	desk.closing.Screens().Says("phone", "no session offers the model", "no open matching session of Claude Code")
}

// Also: Claude Code's channels preview takes a task while the session is idle.
// Once the preview breaks, the same session takes the next one at its turn's end.
func userBot6Preview(t testing.TB, ctx context.Context, desk *userBot6Desk, closeChannel func()) *userFlSession {
	t.Helper()
	claude := desk.laptop.open(t, ctx, userFlClaude, userBot6Channel, "claude", userBot6ChannelFlag, userBot6ChannelServer)
	desk.phone.awaitOffers(t, ctx, userBot6Channel)
	pushed := desk.send(t, ctx, userBot6Channel, "count the tests")
	claude.asks++
	if took := claude.call(t, &userFlHarnessCall{Op: "pushed"}); !strings.Contains(took.Task, "count the tests") {
		t.Fatalf("the channel pushed %q", took.Task)
	}
	desk.took(pushed)
	desk.awaitState(t, ctx, pushed, "started")
	desk.result(t, ctx, claude, pushed)

	closeChannel()
	claude.prompt(t, userBot6Text)
	// the prompt's hook leaves within its 300 ms, and the laptop offers the session on its other path once it is through
	desk.phone.awaitBusy(t, ctx, userBot6Channel)
	run := desk.send(t, ctx, userBot6Channel, "list the tests")
	desk.hand(t, ctx, claude, run, "list the tests")
	desk.result(t, ctx, claude, run)
	if transcript := claude.transcript(t); strings.Count(transcript, "count the tests") != 1 || strings.Count(transcript, "list the tests") != 1 {
		t.Error("the session did not take each task once")
	}
	return claude
}
