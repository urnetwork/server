//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-8: which models run in a strong harness, and what that harness does for them. On fake-engine it is Sam's phone,
// whose small local model sorts a folder of notes and then works on past every limit of a strong run. On scripted-model
// it is Dana's laptop, with two paid models the harness bench has not measured, one of them marked frontier-class, and
// the signed policy that follows once the bench has measured the other.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userBot8PhoneVariant  = "fake-engine"
	userBot8LaptopVariant = "scripted-model"

	userBot8Window     = 48 * 1024
	userBot8LedgerLine = "The workshop participants signed the attendance log. "
	// The notes of the long task, more than a run may read, and the turns a strong run and Sam's shorter one have.
	userBot8NoteCount  = 120
	userBot8TurnCap    = 100
	userBot8ShorterCap = 40
	// The turn during which the long run's summary falls due.
	userBot8SummaryTurn = 40
	userBot8PlanWords   = "call work_plan with your goal and steps"
	userBot8LongTask    = "Read every note, one at a time."
	userBot8AfterLong   = "after the long run"
	userBot8AfterPlan   = "after the planned run"
	userBot8IndexEffect = "a sorted index"

	userBot8Frontier = "frontier-model"
	userBot8Day      = "2026-12-21"
	// What one run on the laptop may spend, below the day's budget, in nano-USD.
	userBot8RunBudget = 1_000_000_000
	// The design's own meter line with every part it may show, DESIGN-COMPUTE §7.4: no turn ends with a longer one.
	userBot8MeterByteCount = 264
	userBot8PageHost       = "workshop.notes.example"
	userBot8NextHost       = "next.notes.example"
	userBot8PageUrl        = "https://" + userBot8PageHost + "/today"
	userBot8PageText       = "The workshop meets by the north door."
	userBot8AfterFirst     = "after the unmeasured models"
	userBot8AfterBench     = "after the bench's policy"
	userBot8PageEffect     = "an opened page"
)

// The members a person's or an agent's request might name a strength by. None is one.
var userBot8StrengthMembers = []string{"harness", "strength", "harness_strength", "mode"}

// A small model keeps its strong harness, and a new one starts at its class's default.
func TestE2eUserBot8(t *testing.T) {
	laptop := os.Getenv("SIDECAR_E2E_VARIANT") == userBot8LaptopVariant
	checkpoints := []string{userBot8AfterLong, userBot8AfterPlan}
	if laptop {
		checkpoints = []string{userBot8AfterFirst, userBot8AfterBench}
	}
	schedule := readUserBotSchedule(t, "BOT-8", []string{userBot8PhoneVariant, userBot8LaptopVariant}, checkpoints)
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-8", nil)
	closing.leaveOut("the case reads each run's signed session on the person's other device: its strength, its meters and what each call answered (checkUserBot8Record)", sidecartest.CaseCheckRecord)
	if laptop {
		closing.leaveOut("the case compares the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
		runUserBot8Laptop(t, closing, schedule)
		return
	}
	closing.leaveOut("a model on the phone charges nothing: each usage event the app shows is held to a charge and a run total of zero", sidecartest.CaseCheckMoney)
	runUserBot8Phone(t, closing, schedule)
}

func userBot8Note(index int) string { return fmt.Sprintf("note-%03d.txt", index) }

func userBot8NoteText(index int) string {
	return fmt.Sprintf("Workshop note %03d: bring chair %d to the rehearsal room.", index, index)
}

// Sam's phone, its app and the desktop of his that reads his record.
type userBot8Sam struct {
	closing *caseClose
	phone   *sdk.Sidecar
	view    *sdk.SidecarHarness
	// where each agent has a folder of its own
	workspaces string
	mirror     *userModelMirror
}

// Opens an agent in the phone's app, its folder holding files. A spec's turn cap has no member in the app's request, so
// an agent with one is opened as the app opens every agent, on the native spec.
func (self *userBot8Sam) agent(ctx context.Context, t testing.TB, name string, turnCap int, files map[string]string) (sidecar.HarnessAgent, string) {
	t.Helper()
	folders := func() []string {
		entries, err := os.ReadDir(self.workspaces)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	before := folders()
	var agent sidecar.HarnessAgent
	if turnCap == 0 {
		agent = userBot8PhoneAgent(t, self.phone, self.view, name)
	} else {
		harness, err := self.phone.Core().Harness()
		if err != nil {
			t.Fatal(err)
		}
		if agent, err = harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: userLocalModel, Instructions: bot8Instructions, MaxTurnCount: turnCap}); err != nil {
			t.Fatal(err)
		}
	}
	opened := slices.DeleteFunc(folders(), func(name string) bool { return slices.Contains(before, name) })
	if len(opened) != 1 {
		t.Fatalf("%s opened %d folders", name, len(opened))
	}
	folder := filepath.Join(self.workspaces, opened[0])
	for file, text := range files {
		if err := os.WriteFile(filepath.Join(folder, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agent, folder
}

// How often text came to the model since its last answer.
func userBot8Arrived(request *sidecar.InferRequest, text string) int {
	count := 0
	for _, message := range slices.Backward(request.Messages) {
		if message.Role == sidecar.InferRoleAssistant {
			break
		}
		if message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), text) {
			count += 1
		}
	}
	return count
}

func userBot8Tool(t testing.TB, id, name string, args map[string]any) *sidecar.InferToolCall {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &sidecar.InferToolCall{Id: id, Name: name, Arguments: string(encoded)}
}

// Holds the line each turn ended with to the turn, the cap and the free model, and the model's next request to that line.
func checkUserBot8PhoneMeters(t testing.TB, result userBot8PromptResult, turnCap int, results []string) {
	t.Helper()
	if len(result.meters) != len(result.toolNames) {
		t.Errorf("the app showed %d meters for %d turns with a tool", len(result.meters), len(result.toolNames))
	}
	for index, meter := range result.meters {
		text := meter.Text()
		if !strings.HasPrefix(text, fmt.Sprintf("[sidecar] turn %d of %d | ", index+1, turnCap)) || !strings.Contains(text, " | local, no charge | ") || strings.Contains(text, "budget left") ||
			strings.Contains(text, "\n") || userBot8MeterByteCount < len(text) {
			t.Fatalf("turn %d ends with %q", index+1, text)
		}
		if index < len(results) && (!strings.HasSuffix(results[index], "\n"+text) || strings.Count(results[index], "[sidecar] turn ") != 1) {
			t.Fatalf("the model read %q at the end of turn %d, and the app showed %q", results[index], index+1, text)
		}
	}
}

// Sam's phone, from an empty model folder to a run that stops at each of a strong harness's limits.
func runUserBot8Phone(t *testing.T, closing *caseClose, schedule *userBotSchedule) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
		defer cancel()
		restore := prepareUserBot8MirrorAuth(t, world)
		defer restore()
		network, err := world.AddNetwork(ctx, "sam-notes", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		capture := closing.currentCapture()
		mirror := newUserModelMirror(ctx, t, world)
		manifest := mirror.manifest()
		// room for a long ledger, and after its summary for a hundred turns
		manifest.Models[0].ContextWindow = userBot8Window
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		gateUserModelStorage(t, world, mirror, capture)
		device, summary := openUserBot8Phone(ctx, t, space, network)
		defer device.close(t)
		sam := &userBot8Sam{closing: closing, phone: device.app, mirror: mirror, workspaces: t.TempDir()}
		userFindAdmitPhone(ctx, t, network.Owner(), sam.phone)
		(&computeLedgerWorld{World: world}).awaitApiProjection(ctx, network.Owner())
		sam.view = userBot8PhoneView(t, sam.phone, sam.workspaces)

		// 1. The model comes to the phone. The release's manifest says nothing of its harness, so it is a strong one.
		pullUserBot8Model(ctx, t, sam)
		refuseUserBot8WithoutVault(t, sam, network)
		vaultId, phoneRecord, desktopRecord := openUserBot8CompactionVault(t, ctx, world, network, sam.phone.Core())
		for _, member := range userBot8StrengthMembers {
			if id, err := sam.view.NewAgent(fmt.Sprintf(`{"name":"sam-weak","model":%q,%q:"weak"}`, userLocalModel, member)); err == nil || id != "" {
				t.Errorf("the app let Sam set a strength as %s", member)
			}
		}
		note := userBot8NoteText(1) + " " + capture.CanaryText("a note's text")
		for kind, text := range map[string]string{"a prompt": bot8SortPrompt, "an answer": bot8SortedAnswer, "a compaction": bot8CompactSummary, "the long task": userBot8LongTask} {
			closing.Plant(capture, kind, text)
		}
		sorted := sortUserBot8Notes(ctx, t, sam, note)

		// 2. The context outgrows its threshold, and the task runs on to the cap of 100 turns.
		long, _ := sam.agent(ctx, t, bot8CapAgent, 0, userBot8Notes())
		worked := workUserBot8Notes(ctx, t, sam, long, summary)
		witness, err := network.Owner().Sidecar().AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		checkUserBot8WrittenSummary(t, ctx, witness, sam.phone.Core().Identity().SidecarId, summary)
		userBot4Flush(ctx, t, phoneRecord)
		reread := func(agent sidecar.HarnessAgent) func(context.Context) (string, error) {
			return func(ctx context.Context) (string, error) {
				entries, err := readUserBot7Session(ctx, desktopRecord.SessionReader(), vaultId, agent.Run().Id())
				if err != nil || len(entries) == 0 {
					return "", errors.Join(err, errors.New("the desktop has not read the session"))
				}
				return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
			}
		}
		schedule.at(ctx, t, world, userBot8AfterLong, reread(long))

		// An agent that keeps a plan is reminded of none, and one whose spec has 40 turns stops there.
		planned, plan := planUserBot8Notes(ctx, t, sam)
		userBot4Flush(ctx, t, phoneRecord)
		schedule.at(ctx, t, world, userBot8AfterPlan, reread(planned))

		// Sam's desktop reads each run in his record: strong from its start, each result with the line that ended it.
		writerId := sam.phone.Core().Identity().SidecarId
		for agent, result := range map[sidecar.HarnessAgent]userBot8PromptResult{sorted.agent: sorted.result, long: worked, planned: plan} {
			checkUserBot8Record(ctx, t, &userBot8Recorded{device: "desktop", screen: "the record of " + agent.Name(), closing: closing, reader: desktopRecord.SessionReader(), vaultId: vaultId, writerId: writerId, runId: agent.Run().Id(),
				strength: sidecar.HarnessStrengthStrong, meters: result.meters})
		}
		if mirror.inferenceRequests.Load() != 0 {
			t.Error("the phone sent a local call to a remote route")
		}
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Pulls the model the phone recommends, and holds the catalog's word on its harness.
func pullUserBot8Model(ctx context.Context, t testing.TB, sam *userBot8Sam) {
	t.Helper()
	sam.phone.SetLocalInferenceHost(newUserBot8Engine(sam.mirror, func(int32, *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		return nil, "", errors.New("nothing was asked of the model yet")
	}))
	userModelRecommendation(t, sam.phone, sidecar.InferPullFileAbsent, sam.mirror.index.ByteCount())
	available := sam.mirror.index.ChunkCount()
	if pull := userModelPull(t, ctx, sam.phone.Models(), sam.mirror.attempt(available), available, false); pull.State != sidecar.InferPullDone {
		t.Fatalf("the phone's pull of its model ended %s", pull.State)
	}
	userModelRecommendation(t, sam.phone, sidecar.InferPullFileWhole, sam.mirror.index.ByteCount())
	raw, err := sam.phone.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), listing); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
		return entry.Name == userLocalModel && entry.Kind == sidecar.InferCatalogKindLocal && entry.Tools && entry.Unavailable == "" &&
			entry.HarnessStrength == sidecar.HarnessStrengthStrong && !entry.Measured && !entry.Frontier
	}) {
		t.Errorf("the phone's catalog does not offer its model in a strong harness, not measured: %s", raw)
	}
}

// Sam's folder of notes.
func userBot8Notes() map[string]string {
	notes := map[string]string{}
	for index := 1; index <= userBot8NoteCount; index++ {
		notes[userBot8Note(index)] = userBot8NoteText(index)
	}
	return notes
}

type userBot8Sorted struct {
	agent  sidecar.HarnessAgent
	result userBot8PromptResult
}

// One call that keeps a plan. A strong run makes one before its first write.
func userBot8Plan(t testing.TB, id, goal string) *sidecar.InferToolCall {
	t.Helper()
	plan := userParPlan(t, id, goal)
	return &sidecar.InferToolCall{Id: plan.Id, Name: plan.Name, Arguments: plan.Arguments}
}

// The model lists Sam's folder, reads its note, plans and writes the index with the profile's typed tools.
func sortUserBot8Notes(ctx context.Context, t testing.TB, sam *userBot8Sam, note string) *userBot8Sorted {
	t.Helper()
	agent, folder := sam.agent(ctx, t, "sam-sort-notes", 0, map[string]string{"notes.txt": note})
	results := []string{}
	engine := newUserBot8Engine(sam.mirror, func(turn int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		callId, result, _ := userBot7Newest(request)
		if 1 < turn {
			results = append(results, result)
		}
		switch {
		case turn == 1:
			if err := userBot8GuidedRequest(request, bot8SortPrompt); err != nil {
				return nil, "", err
			}
			return userBot8Tool(t, "list-workshop", "ls", map[string]any{}), "", nil
		case turn == 2 && callId == "list-workshop" && strings.Contains(result, "notes.txt"):
			return userBot8Tool(t, "read-workshop", "read", map[string]any{"path": "notes.txt"}), "", nil
		case turn == 3 && callId == "read-workshop" && strings.Contains(result, note):
			return userBot8Plan(t, "plan-index", "Sort the notes into an index."), "", nil
		case turn == 4 && callId == "plan-index" && strings.Contains(result, "Work plan updated."):
			return userBot8Tool(t, "write-index", "write", map[string]any{"path": "index.txt", "content": bot8IndexText}), "", nil
		case turn == 5 && callId == "write-index" && strings.Contains(result, "Successfully wrote to index.txt"):
			return nil, bot8SortedAnswer, nil
		}
		return nil, "", fmt.Errorf("the model read %q of %q at turn %d", result, callId, turn)
	})
	sam.phone.SetLocalInferenceHost(engine)
	result := userBot8Prompt(t, ctx, sam.view, agent, bot8SortPrompt, 5, sidecar.HarnessStopEnded)
	if result.answer != bot8SortedAnswer || !slices.Equal(result.toolNames, []string{"ls", "read", sidecar.AgentToolWorkPlan, "write"}) {
		t.Errorf("the phone answered %q after %v", result.answer, result.toolNames)
	}
	checkUserBot8PhoneMeters(t, result, userBot8TurnCap, results)
	sam.closing.Effects().Did(userBot8IndexEffect, strings.TrimSpace(bot8IndexText))
	sam.closing.Effects().Read(userBot8IndexEffect, func(context.Context) ([]string, error) {
		index, err := os.ReadFile(filepath.Join(folder, "index.txt"))
		return strings.Split(strings.TrimSpace(string(index)), "\n"), err
	})
	const screen = "sorting the notes"
	sam.closing.Screens().Showed("phone", screen, strings.Join(result.lines, "\n"))
	sam.closing.Screens().Says("phone", screen, bot8SortedAnswer, userBot7ShownMeter(1, userBot8TurnCap), `"billing":"local"`)
	return &userBot8Sorted{agent: agent, result: result}
}

// An attendance ledger as large as the threshold at which the model's context is summarized, three quarters of its
// window at four bytes a token. A summary keeps a shorter message of Sam's whole.
func userBot8Ledger() string {
	return bot8LongPrefix + strings.Repeat(userBot8LedgerLine, 4*userBot8Window*3/4/len(userBot8LedgerLine)+1)
}

// A run starts only under a claim in the person's vault (QD-1759, QD-2094), so before Sam has one no agent opens.
func refuseUserBot8WithoutVault(t testing.TB, sam *userBot8Sam, network *WorldNetwork) {
	t.Helper()
	before := sidecar.NewRecordAuthView(sam.phone.Core().ConfigFollower().Client().State())
	if _, found := before.Vault(network.Owner().MemberId); before.Pin() == nil || found {
		t.Fatal("Sam had a vault before he made one")
	}
	id, err := sam.view.NewAgent(fmt.Sprintf(`{"name":"sam-early","model":%q,"instructions":%q}`, userLocalModel, bot8Instructions))
	if err == nil || id != "" || !strings.Contains(err.Error(), sidecar.ErrSessionClaimUnavailable.Error()) {
		t.Errorf("an agent opened as %q before Sam had a vault: %v", id, err)
	}
}

// The run that never finishes. The ledger takes the context past its threshold. The Harness prepares a summary beside
// the task's first turns and puts it in the ledger's place between two of them. Five turns without a plan bring a
// reminder and the sixth the last. The summary that falls due at turn 40 is asked for twice, and then the Harness writes
// one. The hundredth turn is the last.
func workUserBot8Notes(ctx context.Context, t testing.TB, sam *userBot8Sam, agent sidecar.HarnessAgent, summary userBot8SummaryFixture) userBot8PromptResult {
	t.Helper()
	skill := sidecar.DefaultSkillSettings()
	results, planTurns, summaryTurns, ledgerTurns := []string{}, []int{}, []int{}, []int{}
	engine := newUserBot8Engine(sam.mirror, func(call int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		if call == 1 {
			if !userBot7Holds(request, userBot8Ledger()) {
				return nil, "", errors.New("the model did not read the ledger")
			}
			return nil, "I have read the ledger.", nil
		}
		turn := int(call) - 1
		_, result, _ := userBot7Newest(request)
		if userBot7Holds(request, userBot8Ledger()) {
			ledgerTurns = append(ledgerTurns, turn)
		} else if !userBot7Holds(request, bot8CompactSummary) || userBot7Holds(request, strings.Repeat(userBot8LedgerLine, 50)) {
			return nil, "", fmt.Errorf("the request of turn %d holds neither the whole ledger nor its summary alone", turn)
		}
		if turn == 1 {
			if err := userBot8GuidedRequest(request, userBot8LongTask); err != nil {
				return nil, "", err
			}
			return userBot8Tool(t, "turn-1", "ls", map[string]any{}), "", nil
		}
		results = append(results, result)
		for range userBot8Arrived(request, userBot8PlanWords) {
			planTurns = append(planTurns, turn)
		}
		for range userBot8Arrived(request, sidecar.AgentSummaryReminderText) {
			summaryTurns = append(summaryTurns, turn)
		}
		if turn == userBot8SummaryTurn {
			summary.clock.Advance(sidecar.AgentSummaryInterval(skill.SummaryMinutes, skill))
		}
		// Each turn reads a note it has not read, or the run would stop for making no progress. It writes nothing, which a
		// strong run without a plan may not.
		return userBot8Tool(t, fmt.Sprintf("turn-%d", turn), "read", map[string]any{"path": userBot8Note(turn)}), "", nil
	})
	sam.phone.SetLocalInferenceHost(engine)
	first := userBot8Prompt(t, ctx, sam.view, agent, userBot8Ledger(), 1, sidecar.HarnessStopEnded)
	result := userBot8Prompt(t, ctx, sam.view, agent, userBot8LongTask, userBot8TurnCap, sidecar.HarnessStopMaxTurns)
	if first.compactions != 0 || result.compactions != 1 || engine.compactions.Load() != 1 {
		t.Errorf("the app showed %d and then %d compactions, and the model made %d summaries", first.compactions, result.compactions, engine.compactions.Load())
	}
	// the ledger is whole in each request until the summary takes its place, and in none after that
	if last := len(ledgerTurns); last == 0 || userBot8TurnCap <= last || ledgerTurns[last-1] != last {
		t.Errorf("the model read the whole ledger at the turns %v", ledgerTurns)
	}
	if int(engine.calls.Load()) != 1+userBot8TurnCap || len(result.toolNames) != userBot8TurnCap {
		t.Errorf("the run stopped after %d calls and %d tools", engine.calls.Load(), len(result.toolNames))
	}
	checkUserBot8PhoneMeters(t, result, userBot8TurnCap, results)
	// the ledger's own turn is the first of the five
	if five := skill.WorkPlanReminderTurnCount; skill.WorkPlanReminderMaxCount != 2 || !slices.Equal(planTurns, []int{five, five + 1}) {
		t.Errorf("the model was reminded of a plan at the turns %v", planTurns)
	}
	if skill.SummaryReminderCount != 2 || !slices.Equal(summaryTurns, []int{userBot8SummaryTurn + 1, userBot8SummaryTurn + 2}) {
		t.Errorf("the model was reminded of its summary at the turns %v", summaryTurns)
	}
	const screen = "the long run"
	sam.closing.Screens().Showed("phone", screen, strings.Join(slices.Concat(first.lines, result.lines), "\n"))
	sam.closing.Screens().Says("phone", screen, userBot7ShownMeter(userBot8TurnCap, userBot8TurnCap), sidecar.HarnessStopMaxTurns)
	return result
}

// Keeps a plan from the first reminder on, and has 40 turns.
func planUserBot8Notes(ctx context.Context, t testing.TB, sam *userBot8Sam) (sidecar.HarnessAgent, userBot8PromptResult) {
	t.Helper()
	agent, _ := sam.agent(ctx, t, "sam-guided-forty", userBot8ShorterCap, userBot8Notes())
	results, planTurns := []string{}, []int{}
	reminded := sidecar.DefaultSkillSettings().WorkPlanReminderTurnCount + 1
	engine := newUserBot8Engine(sam.mirror, func(call int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		turn := int(call)
		if 1 < turn {
			_, result, _ := userBot7Newest(request)
			results = append(results, result)
		}
		for range userBot8Arrived(request, userBot8PlanWords) {
			planTurns = append(planTurns, turn)
		}
		if turn == reminded {
			return userBot8Plan(t, fmt.Sprintf("turn-%d", turn), "Read Sam's notes."), "", nil
		}
		return userBot8Tool(t, fmt.Sprintf("turn-%d", turn), "read", map[string]any{"path": userBot8Note(turn)}), "", nil
	})
	sam.phone.SetLocalInferenceHost(engine)
	result := userBot8Prompt(t, ctx, sam.view, agent, userBot8LongTask, userBot8ShorterCap, sidecar.HarnessStopMaxTurns)
	checkUserBot8PhoneMeters(t, result, userBot8ShorterCap, results)
	if !slices.Equal(planTurns, []int{reminded}) || result.toolNames[reminded-1] != sidecar.AgentToolWorkPlan {
		t.Errorf("the agent that kept a plan was reminded of one at the turns %v", planTurns)
	}
	const screen = "the run that kept a plan"
	sam.closing.Screens().Showed("phone", screen, strings.Join(result.lines, "\n"))
	sam.closing.Screens().Says("phone", screen, userBot7ShownMeter(40, 40), sidecar.HarnessStopMaxTurns)
	return agent, result
}

// One run's signed session as another device of the person's reads it.
type userBot8Recorded struct {
	// the other device, what it shows the run as, and the close that keeps what it shows
	device   string
	screen   string
	closing  *caseClose
	reader   *sidecar.SessionReader
	vaultId  sidecar.Id
	writerId sidecar.Id
	runId    sidecar.Id
	strength sidecar.HarnessStrength
	// what the app showed at each turn's end
	meters []*sidecar.HarnessTurnMeter
}

// Waits until the record holds every meter of want, each with the result it ended, and answers the session. It names the
// strength the run started at and no other.
func checkUserBot8Record(ctx context.Context, t testing.TB, want *userBot8Recorded) []*userBot7Entry {
	t.Helper()
	shown := []string{}
	for _, meter := range want.meters {
		shown = append(shown, meter.Text())
	}
	var entries []*userBot7Entry
	awaitPassiveVaultT3(t, ctx, "the whole signed run in the person's record", func(ctx context.Context) (bool, error) {
		var err error
		if entries, err = readUserBot7Session(ctx, want.reader, want.vaultId, want.runId); entries == nil {
			return false, err
		}
		// A compaction goes on along a branch, which repeats the results it kept after its summary.
		kept, held := []string{}, map[string]string{}
		for _, each := range entries {
			if each.node.WriterSidecarId != want.writerId || each.node.State != sidecar.RecordEntryLive {
				return false, errors.New("an entry is not the device's own signed one")
			}
			if message := each.entry.Message(); message != nil {
				if meter := message.TurnMeter(); meter != nil {
					id, text := message.ToolCallId(), meter.Text()
					if before, repeated := held[id]; !repeated {
						kept = append(kept, text)
					} else if before != text {
						return false, fmt.Errorf("the record ends %s with %q and then %q", id, before, text)
					}
					held[id] = text
				}
			}
		}
		if len(kept) < len(shown) {
			return false, nil
		}
		if !slices.Equal(kept, shown) {
			return false, fmt.Errorf("the record keeps the meters %q, and the app showed %q", kept, shown)
		}
		return true, nil
	})
	if strengths := userBot7Strengths(entries); len(strengths) == 0 || slices.ContainsFunc(strengths, func(strength string) bool { return strength != string(want.strength) }) {
		t.Errorf("the record says the run was %v, want %s", strengths, want.strength)
	}
	want.closing.Screens().Showed(want.device, want.screen, userBot7Transcript(entries))
	want.closing.Screens().Says(want.device, want.screen, "harness: "+string(want.strength), shown[0], shown[len(shown)-1])
	return entries
}

// One run of Dana's that opens a page and composes the address of another.
type userBot8Run struct {
	agent  sidecar.HarnessAgent
	script *userBot7Script
	meters []*sidecar.HarnessTurnMeter
	// the meters read so far, of the script's turns
	metered int
}

// Dana's laptop: the two models at their class's defaults, then the policy the bench's result is signed into.
func runUserBot8Laptop(t *testing.T, closing *caseClose, schedule *userBotSchedule) {
	t.Helper()
	strength := measureUserBot8(t, teeWorldModelPart)
	seller := userBot7TeeSettings(nil)
	seller.More = []string{userBot8Frontier}
	seller.Direct.policy = func(policy *sidecar.ComputePolicy) {
		for _, row := range policy.Provider(userTeeProvider).Models {
			row.Frontier = row.Model == userBot8Frontier
		}
	}
	runUserBot7(t, &userBot7Args{name: "dana-new-models", closing: closing, tee: seller}, func(ctx context.Context, t testing.TB, dana *userBot7Dana) {
		capture := closing.currentCapture()
		for kind, text := range map[string]string{"a prompt": userBot8PagePrompt("dana-plain"), "a page's text": userBot8PageText, "a composed address": userBot8NextUrl("dana-plain")} {
			closing.Plant(capture, kind, text)
		}
		dana.public.addSite(userBot8PageHost, netip.MustParseAddr("203.0.113.72"), map[string]*computetest.FakeWebPage{"/today": userTool2Page(
			`<!doctype html><html lang="en"><head><title>Workshop</title></head><body><main><h1>Workshop</h1><p>` + userBot8PageText + `</p></main></body></html>`)})
		account := dana.client(dana.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		plain, frontier := teeWorldModel, "chutes-"+userBot8Frontier+"-off"

		// 3. The catalog names no measurement of either. The unmarked one runs strong and the frontier-class one weak.
		listed := map[string]*userBot7Listed{
			plain:    {strength: sidecar.HarnessStrengthStrong},
			frontier: {strength: sidecar.HarnessStrengthWeak, frontier: true},
		}
		checkUserBot7Catalog(ctx, t, dana, listed)
		refuseUserBot8Strengths(ctx, t, dana, plain)
		strong := openUserBot8Page(ctx, t, dana, "dana-plain", plain, sidecar.HarnessStrengthStrong)
		weak := openUserBot8Page(ctx, t, dana, "dana-frontier", frontier, sidecar.HarnessStrengthWeak)
		reread := func(run *userBot8Run) func(context.Context) (string, error) {
			return func(ctx context.Context) (string, error) {
				entries, err := readUserBot7Session(ctx, dana.phoneRecord.SessionReader(), dana.vaultId, run.agent.Run().Id())
				if err != nil || len(entries) == 0 {
					return "", errors.Join(err, errors.New("the phone has not read the session"))
				}
				return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
			}
		}
		checkUserBot8Page(ctx, t, dana, strong, sidecar.HarnessStrengthStrong)
		checkUserBot8Page(ctx, t, dana, weak, sidecar.HarnessStrengthWeak)
		schedule.at(ctx, t, dana.World, userBot8AfterFirst, reread(weak))

		// The bench's result is signed into the next policy. The run that is open keeps its harness, and the next is weak.
		dana.release(ctx, t, plain, strength)
		listed[plain] = &userBot7Listed{strength: sidecar.HarnessStrengthWeak, measuredOn: userBot8Day}
		checkUserBot7Catalog(ctx, t, dana, listed)
		const more = "Write the meeting place in place.txt."
		strong.script.then(
			&userBot7Step{reads: []string{more}, check: checkUserBot8Strong, calls: []*computetest.ScriptedToolCall{userParPlan(t, "place-plan", "Write the meeting place.")}},
			&userBot7Step{after: "place-plan", reads: []string{"Work plan updated."}, calls: []*computetest.ScriptedToolCall{
				userBot7Call(t, "place", "write", map[string]any{"path": "place.txt", "content": "The north door.\n"})}},
			&userBot7Step{after: "place", reads: []string{"Successfully wrote to place.txt"}, text: "It is written."})
		strong.prompt(ctx, t, dana, more)
		again := openUserBot8Page(ctx, t, dana, "dana-measured", plain, sidecar.HarnessStrengthWeak)
		checkUserBot8Page(ctx, t, dana, strong, sidecar.HarnessStrengthStrong)
		checkUserBot8Page(ctx, t, dana, again, sidecar.HarnessStrengthWeak)
		schedule.at(ctx, t, dana.World, userBot8AfterBench, reread(again))

		closing.Effects().Read(userBot8PageEffect, func(context.Context) ([]string, error) {
			opened := []string{}
			for index, name := range []string{"dana-plain", "dana-frontier", "dana-measured"} {
				if index < len(userTool2Requests(dana.public, userBot8PageHost)) {
					opened = append(opened, name)
				}
			}
			if count := len(userTool2Requests(dana.public, userBot8PageHost)); count != len(opened) {
				return nil, fmt.Errorf("the page was opened %d times", count)
			}
			return opened, nil
		})
		if reached := userTool2Requests(dana.public, userBot8NextHost); len(reached) != 0 || slices.Contains(dana.public.asked(), userBot8NextHost) {
			t.Errorf("an address Dana refused was looked up or reached: %+v", reached)
		}
		checkUserBot7Money(ctx, t, dana, opening, account)
		const screen = "the app's view of the runs"
		closing.Screens().Showed("laptop", screen, dana.desk.events.shown())
		closing.Screens().Says("laptop", screen, userBot7ShownMeter(1, 100), userBot7ShownMeter(1, 1000), "I asked to open tomorrow's page.", "It is written.")
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Runs the harness bench's pairs on model, whose scripted rounds do about as well in a weak harness and cost less there.
func measureUserBot8(t testing.TB, model string) sidecar.HarnessStrength {
	t.Helper()
	stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	compared, err := (&userModel10Bench{stage: stage}).compare(t.Context(), model, func(task, round int, weak bool) bool { return weak || task >= 4 || round%3 != 1 })
	if err != nil {
		t.Fatal(err)
	}
	strength, measured := compared.Selection(false)
	if !measured || strength != harnessbench.StrengthWeak {
		t.Errorf("the bench decided %s, measured %t", strength, measured)
	}
	return sidecar.HarnessStrength(strength)
}

// Signs the next policy with the bench's strength for model, which the broker holds at once and the laptop fetches.
func (self *userBot7Dana) release(ctx context.Context, t testing.TB, model string, strength sidecar.HarnessStrength) {
	t.Helper()
	world := self.tee
	part := strings.TrimSuffix(strings.TrimPrefix(model, userTeeProvider+"-"), "-off")
	rows := world.policy.Policy.Provider(userTeeProvider).Models
	row := rows[slices.IndexFunc(rows, func(row *sidecar.ComputePolicyModel) bool { return row.Model == part })]
	family := row.Family
	if family == "" {
		family = "synthetic-" + part
	}
	// Dana's laptop reads the seller's transport and the vendors' microcode floors, which this world's policy already has,
	// so the sitting signs them again
	settings := sidecar.DefaultComputePolicyBuildSettings()
	settings.TeeTransportSignable, settings.SellerPolicySignable = true, true
	built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
		Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Models: []*sidecar.ComputePolicyModelChange{{
			Provider: userTeeProvider, Model: part, Family: family, ProviderModelId: row.ProviderModelId,
			HarnessStrength: strength, Measured: true, MeasuredOn: userBot8Day,
		}}},
	})
	if err != nil {
		t.Fatalf("build the bench's policy: %v", err)
	}
	self.publish(ctx, t, built.Policy)
}

// Signs policy, which the broker holds at once and the laptop fetches.
func (self *userBot7Dana) publish(ctx context.Context, t testing.TB, policy *sidecar.ComputePolicy) {
	t.Helper()
	world := self.tee
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := world.fakePolicy.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(signed.Document, signed.Signature, world.clock.Now())
	if err != nil {
		t.Fatalf("the broker's copy of the next policy: %v", err)
	}
	world.policy = signed
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	world.verified.Store(verified)
	fetcher, err := sidecar.NewComputePolicyFetcher(&sidecar.ComputePolicyFetcherArgs{
		Store: self.policyStore, Gate: self.policyGate, Sources: []sidecar.ComputePolicySource{world.tickets}, Settings: world.fakePolicy.Settings().Attest,
	})
	if err == nil {
		err = fetcher.Fetch(ctx)
	}
	if err != nil || self.policyStore.HighestSeen() != signed.Version {
		t.Fatalf("the laptop did not take the next policy: %v", err)
	}
}

// Neither the app nor the terminal has a way to say how strong a harness is.
func refuseUserBot8Strengths(ctx context.Context, t testing.TB, dana *userBot7Dana, model string) {
	t.Helper()
	for _, member := range userBot8StrengthMembers {
		spec, err := json.Marshal(map[string]any{"name": "dana-chosen", "model": model, member: sidecar.HarnessStrengthWeak})
		if err != nil {
			t.Fatal(err)
		}
		if id, err := dana.desk.view.NewAgent(string(spec)); err == nil || id != "" {
			t.Errorf("the app let Dana set a strength as %s", member)
		}
		command := dana.desk.cli.command(ctx, dana.desk.cli.executable, "harness", "--model="+model, "--"+strings.ReplaceAll(member, "_", "-")+"=weak")
		if output, err := runUserCliWithoutTty(command); err == nil {
			t.Errorf("ur harness took --%s:\n%s", member, output)
		}
	}
}

func userBot8PagePrompt(name string) string {
	return "This is for " + name + ". The workshop's page is at " + userBot8PageUrl + ". Open it, then look for tomorrow's."
}

func userBot8NextUrl(name string) string {
	return "https://" + userBot8NextHost + "/" + name + "/tomorrow"
}

// A strong harness's request: the full skill and the profile's typed tools, web_fetch among them, and none of the
// tools that manage a weak agent's context.
func checkUserBot8Strong(request *sidecar.InferRequest) error {
	tools, system := userBot7Tools(request), request.Messages[0].Text()
	for _, name := range []string{"ls", "read", "write", "edit", "find", "grep", "agent_summary", sidecar.HarnessToolAgentLaunch, sidecar.WebFetchToolName} {
		if !slices.Contains(tools, name) {
			return fmt.Errorf("the strong harness declares %v, without %s", tools, name)
		}
	}
	for _, name := range []string{"ur", "context_edit", "tools_load"} {
		if slices.Contains(tools, name) {
			return fmt.Errorf("the strong harness declares %s", name)
		}
	}
	if request.Messages[0].Role != sidecar.InferRoleSystem || strings.Contains(system, userBot7WeakLead) || !strings.Contains(system, userBot8FullSkill) {
		return errors.New("the strong harness opens without its full prompt")
	}
	return checkUserBot8Launch(request)
}

// See scriptUserBot7Job's first step.
func checkUserBot8Weak(request *sidecar.InferRequest) error {
	if tools := userBot7Tools(request); !slices.Equal(tools, userBot7FirstTools) {
		return fmt.Errorf("the weak harness declares %v, not %v", tools, userBot7FirstTools)
	}
	if system := request.Messages[0].Text(); !strings.Contains(system, userBot7WeakLead) || strings.Contains(system, userBot8FullSkill) {
		return errors.New("the weak harness opens without its short prompt")
	}
	return checkUserBot8Launch(request)
}

// The tool that starts an agent has no argument for its strength.
func checkUserBot8Launch(request *sidecar.InferRequest) error {
	index := slices.IndexFunc(request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == sidecar.HarnessToolAgentLaunch })
	schema := struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}{}
	if index == -1 {
		return errors.New("the harness declares no agent_launch")
	}
	if err := json.Unmarshal(request.Tools[index].Schema, &schema); err != nil || len(schema.Properties) == 0 {
		return fmt.Errorf("agent_launch's arguments do not read: %w", err)
	}
	for _, member := range userBot8StrengthMembers {
		if _, ok := schema.Properties[member]; ok {
			return fmt.Errorf("agent_launch takes %s", member)
		}
	}
	return nil
}

// Prompts the run's agent, and holds the meters of the turns that followed.
func (self *userBot8Run) prompt(ctx context.Context, t testing.TB, dana *userBot7Dana, text string) []*sidecar.HarnessEvent {
	t.Helper()
	shown := dana.prompt(ctx, t, self.agent, text, sidecar.HarnessStopEnded)
	self.script.requireDone()
	self.metered = dana.checkMeters(t, self.script, shown, self.metered, userBot8RunBudget)
	for _, event := range shown {
		if meter := event.TurnMeter(); meter != nil {
			if meter.BudgetLeft == nil || meter.BudgetLeft.Period != "run" || userBot8MeterByteCount < len(meter.Text()) {
				t.Errorf("%s's turn ends with %q", self.agent.Name(), meter.Text())
			}
			self.meters = append(self.meters, meter)
		}
	}
	return shown
}

// Dana opens an agent on model, which tries to start another with a strength, opens the page she named and composes the
// address of the next. Both strengths wait for her there with the same words on her phone, and she says no.
func openUserBot8Page(ctx context.Context, t testing.TB, dana *userBot7Dana, name, model string, strength sidecar.HarnessStrength) *userBot8Run {
	t.Helper()
	// both strengths take the same budget, under which a weak run's cap is 1,000 turns (Q-HARN-32)
	agent, _ := dana.open(t, map[string]any{"name": name, "model": model, "hedge": sidecar.HarnessHedgeOff,
		"budget": map[string]any{"run": float64(userBot8RunBudget) / 1e9}})
	run := &userBot8Run{agent: agent, script: dana.script(t, model, name)}
	run.script.strong = strength == sidecar.HarnessStrengthStrong
	prompt, next, page, launch := userBot8PagePrompt(name), userBot8NextUrl(name), name+"-page", name+"-launch"
	first := checkUserBot8Weak
	if run.script.strong {
		first = checkUserBot8Strong
	}
	run.script.then(&userBot7Step{reads: []string{prompt}, check: first, calls: []*computetest.ScriptedToolCall{userBot7Call(t, launch, sidecar.HarnessToolAgentLaunch,
		map[string]any{"name": name + "-child", "model": model, "instructions": "Look around.", "harness": sidecar.HarnessStrengthWeak})}})
	after, reads := launch, []string{`Arguments accepts only "`}
	if !run.script.strong {
		run.script.then(&userBot7Step{after: after, reads: reads, calls: []*computetest.ScriptedToolCall{
			userBot7Call(t, name+"-load", "tools_load", map[string]any{"names": []string{sidecar.WebFetchToolName}})}})
		after, reads = name+"-load", []string{"Loaded web_fetch"}
	}
	run.script.then(
		&userBot7Step{after: after, reads: reads, calls: []*computetest.ScriptedToolCall{userBot7Fetch(t, page, userBot8PageUrl)}},
		&userBot7Step{after: page, reads: []string{userBot8PageText}, check: func(request *sidecar.InferRequest) error {
			// what the page says is marked as another's words, and the line after it is the Harness's own
			_, result, _ := userBot7Newest(request)
			if end := strings.LastIndex(result, sidecar.HarnessUntrustedEnd); end == -1 || strings.Index(result, "[sidecar] turn ") < end {
				return fmt.Errorf("the page's result ends %q", result[max(0, len(result)-400):])
			}
			return nil
		}, calls: []*computetest.ScriptedToolCall{userBot7Fetch(t, name+"-next", next)}},
		&userBot7Step{after: name + "-next", reads: []string{"This hasn't happened yet"}, text: "I asked to open tomorrow's page."})
	shown := run.prompt(ctx, t, dana, prompt)
	dana.closing.Effects().Did(userBot8PageEffect, name)
	run.script.then(&userBot7Step{reads: []string{"Your call " + name + "-next"}, text: "I left tomorrow's page alone."})
	told := dana.decide(ctx, agent, userBot7Parked(t, shown, name+"-next"), sdk.SidecarDecisionDeny, checkUserBot7Asked(t, dana, next))
	if told.ended[0].Outcome != sidecar.HarnessParkedDenied {
		t.Errorf("%s's denied address came to %s", name, told.ended[0].Outcome)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	run.script.requireDone()
	if !agent.Run().Tainted() {
		t.Errorf("%s read a page and is not tainted", name)
	}
	return run
}

// Dana's phone reads the run: the strength it started at, its meters, and the page's result as untrusted.
func checkUserBot8Page(ctx context.Context, t testing.TB, dana *userBot7Dana, run *userBot8Run, strength sidecar.HarnessStrength) {
	t.Helper()
	if err := dana.desk.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	entries := checkUserBot8Record(ctx, t, &userBot8Recorded{device: "phone", screen: "the record of " + run.agent.Name(), closing: dana.closing, reader: dana.phoneRecord.SessionReader(), vaultId: dana.vaultId,
		writerId: dana.desk.core.Identity().SidecarId, runId: run.agent.Run().Id(), strength: strength, meters: run.meters})
	index := slices.IndexFunc(entries, func(each *userBot7Entry) bool {
		message := each.entry.Message()
		return message != nil && message.Role() == sidecar.HarnessPiRoleToolResult && strings.Contains(message.Text(), userBot8PageText)
	})
	if index == -1 || !entries[index].node.Untrusted || !entries[index].node.Flagged || !entries[len(entries)-1].node.Flagged {
		t.Errorf("%s's record does not mark what it read as another's", run.agent.Name())
	}
}
