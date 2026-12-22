//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What BOT-8's journeys run on: Sam's phone with the bundled-engine seam, and the scripted answers of its model
// (user_bot_strong_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	bot8Instructions   = "Preserve the headings in Sam's notes."
	bot8SortPrompt     = "Sort the workshop notes into the topic index."
	bot8SortedAnswer   = "I wrote the workshop topic index."
	bot8IndexText      = "Topic: rehearsal\n"
	bot8LongPrefix     = "Workshop attendance ledger. "
	bot8CompactSummary = "The workshop is in the rehearsal room."
	bot8CapAgent       = "sam-long-notes"
)

// Supplies a controllable clock and write notifications for one phone.
type userBot8SummaryFixture struct {
	clock  *sidecartest.FakeClock
	writes <-chan error
}

// Enrolls the ordinary SDK phone with a clock for its own status writer.
func openUserBot8Phone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork) (*userSdkPhone, userBot8SummaryFixture) {
	t.Helper()
	skill := sidecar.DefaultSkillSettings()
	interval := sidecar.AgentSummaryInterval(skill.SummaryMinutes, skill)
	clock := sidecartest.NewFakeClock(time.Now().UTC().Add(-interval))
	writes := make(chan error, 1)
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings,
			func(settings *sidecar.SidecarSettings) {
				settings.Skill = skill
				sidecar.UseAgentStatusWriterForTest(t, skill, clock, func(name sidecar.AgentName, err error) {
					if name == bot8CapAgent {
						select {
						case writes <- err:
						default:
						}
					}
				})
			})
		if err != nil {
			t.Fatalf("open the SDK phone with its status clock: %v", err)
		}
		return app
	}, sdk.SidecarComponentEvs)
	return phone, userBot8SummaryFixture{clock: clock, writes: writes}
}

// Mounts the authenticated MODEL-1 API handlers on this world's private ingress.
func prepareUserBot8MirrorAuth(t testing.TB, world *World) func() {
	t.Helper()
	env, err := core.NewEnv(world.T3().Host(), &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	previous := operator.GlobalEnv()
	operator.SetGlobalEnv(env)
	restore := func() { operator.SetGlobalEnv(previous) }
	apiHost := *world.T3().Host()
	for _, part := range controller.ApiRoutesInstallParts(&apiHost, &controller.ApiRoutesInstallDeps{
		Clusters: func(context.Context) (sidecar.BlobStore, func(), error) {
			return world.clusters(), func() {}, nil
		},
	}) {
		if part.Name == controller.InstallPartApiAuthorization {
			remove := part.Install(world.T3().Context())
			if controller.ApiAuthorizationCache() == nil {
				remove()
				restore()
				t.Fatal("the private model API did not install its authorization view")
			}
			return func() {
				remove()
				restore()
			}
		}
	}
	restore()
	t.Fatal("the private model API did not have an authorization install part")
	return restore
}

// The existing local host verifies the weights. Only inference answers vary.
type userBot8Engine struct {
	*userLocalModelHost
	reply       func(int32, *sidecar.InferRequest) (*sidecar.InferToolCall, string, error)
	compactions atomic.Int32
}

// Gives the app the same platform and memory as the model-download fixture.
func newUserBot8Engine(mirror *userModelMirror, reply func(int32, *sidecar.InferRequest) (*sidecar.InferToolCall, string, error)) *userBot8Engine {
	return &userBot8Engine{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}, reply: reply}
}

// Reads the actual engine ABI and returns one scripted response or tool call.
func (self *userBot8Engine) Generate(handle int64, requestJson string, listener sdk.SidecarLocalInferenceListener) error {
	if handle != 1 {
		return errors.New("the SDK used a model handle the fixture did not load")
	}
	request := &sidecar.InferRequest{}
	if err := json.Unmarshal([]byte(requestJson), request); err != nil || len(request.Messages) == 0 {
		return fmt.Errorf("the SDK sent an invalid local request: %v", err)
	}
	events := []*sidecar.InferEvent{}
	last := request.Messages[len(request.Messages)-1]
	if strings.Contains(last.Text(), userBot7Summarize) {
		if !userBot8HasText(request, sidecar.InferRoleUser, bot8LongPrefix) {
			return errors.New("the compaction request lost the synthetic long notebook")
		}
		self.compactions.Add(1)
		events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: bot8CompactSummary})
	} else {
		call, text, err := self.reply(self.calls.Add(1), request)
		if err != nil {
			return err
		}
		if call == nil {
			events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: text})
		} else {
			events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventToolCallStart, ToolCall: call},
				&sidecar.InferEvent{Kind: sidecar.InferEventToolCallArgs, ToolCall: call},
				&sidecar.InferEvent{Kind: sidecar.InferEventToolCallEnd, ToolCall: call})
		}
	}
	events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 20, OutputTokens: 8}},
		&sidecar.InferEvent{Kind: sidecar.InferEventEnd})
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		listener.OnEvent(string(data))
	}
	return nil
}

// Checks the real recURd skill, instructions and ordinary profile tools.
func userBot8GuidedRequest(request *sidecar.InferRequest, prompt string) error {
	if err := userBot8GuidedText(request, prompt); err != nil {
		return err
	}
	for _, name := range []string{"ls", "read", "write", "find", "agent_summary"} {
		if !slices.ContainsFunc(request.Tools, func(tool *sidecar.InferTool) bool {
			return tool != nil && tool.Name == name && len(tool.Schema) != 0
		}) {
			return fmt.Errorf("the guided local profile omitted %s", name)
		}
	}
	if slices.ContainsFunc(request.Tools, func(tool *sidecar.InferTool) bool { return tool != nil && tool.Name == "bash" }) {
		return errors.New("the local profile offered a shell")
	}
	return nil
}

// Checks the full system guidance and the person's prompt in the model's input.
func userBot8GuidedText(request *sidecar.InferRequest, prompt string) error {
	if !userBot8HasText(request, sidecar.InferRoleSystem, "who you are: an agent of your person") ||
		!userBot8HasText(request, sidecar.InferRoleSystem, "Your summaries stay in your person's") ||
		!userBot8HasText(request, sidecar.InferRoleSystem, "Only your person") ||
		!userBot8HasText(request, sidecar.InferRoleSystem, bot8Instructions) ||
		!userBot8HasText(request, sidecar.InferRoleUser, prompt) {
		return errors.New("the request omitted the guided skill, agent instructions or person's prompt")
	}
	return nil
}

// Independently reads the signed summary through the enrolled desktop.
func checkUserBot8WrittenSummary(t testing.TB, ctx context.Context, witness *sidecar.AgentsClient, phoneId sidecar.Id, fixture userBot8SummaryFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		read, err := witness.Summary(ctx, bot8CapAgent)
		if err != nil {
			t.Fatalf("the desktop could not authenticate the phone agent's summary: %v", err)
		}
		if read.Summary != nil {
			if read.Summary.Source != sidecar.AgentSummarySourceHarness || read.WriterSidecarId != phoneId ||
				read.Version == 0 || !read.Trusted || len(read.PassedOver) != 0 {
				t.Fatal("the desktop did not see a trusted mechanical summary signed by the phone")
			}
			return
		}
		// The prompt is idle. Advance the writer's private clock once it arms a timer for pending status.
		timers, added := fixture.clock.WatchTimers()
		if len(timers) != 0 {
			fixture.clock.AdvanceTo(timers[0])
		}
		select {
		case err := <-fixture.writes:
			if err != nil {
				t.Fatalf("publish the phone summary: %v", err)
			}
		case <-added:
		case <-ctx.Done():
			t.Fatalf("wait for the phone's mechanical summary: %v", ctx.Err())
		}
	}
}

// Keeps MODEL-4's private evidence handling and supplies generation through ScriptedModel.
type userBot8ScriptedTeePath struct {
	evidence *userModelTeePath
	model    *computetest.ScriptedModel
	policy   *computetest.FakeSignedPolicy
}

// Checks the router's admitted policy, then forwards fixture evidence and the scripted stream.
func (self *userBot8ScriptedTeePath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if call.Policy == nil || call.Policy.Version != 1 || !bytes.Equal(call.Policy.Document(), self.policy.Document) {
		return errors.New("the native router did not pass the fixture's verified mode-less policy")
	}
	if err := self.evidence.Infer(ctx, call, func(event *sidecar.InferEvent) {
		if event.Kind == sidecar.InferEventAttestation {
			emit(event)
		}
	}); err != nil {
		return err
	}
	return self.model.Generate(ctx, call, emit)
}

// Finds actual text delivered under the requested role.
func userBot8HasText(request *sidecar.InferRequest, role sidecar.InferRole, text string) bool {
	return slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool {
		return message != nil && message.Role == role && strings.Contains(message.Text(), text)
	})
}

// Opens the phone application's ordinary Harness view.
func userBot8PhoneView(t testing.TB, phone *sdk.Sidecar, workspace string) *sdk.SidecarHarness {
	t.Helper()
	view, err := phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, workspace))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// Returns the SDK-created agent so the test can wait for its journal to settle.
func userBot8PhoneAgent(t testing.TB, phone *sdk.Sidecar, view *sdk.SidecarHarness, name string) sidecar.HarnessAgent {
	t.Helper()
	rawId, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"instructions":%q}`, name, userLocalModel, bot8Instructions))
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(rawId)
	if err != nil {
		t.Fatal(err)
	}
	harness, err := phone.Core().Harness()
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := harness.Agent(id)
	if !ok {
		t.Fatal("the SDK did not open the native agent")
	}
	return agent
}

// The public events used to verify a prompt and its tool effects.
type userBot8PromptResult struct {
	answer      string
	toolNames   []string
	compactions int
	// the line each turn that called a tool ended with
	meters []*sidecar.HarnessTurnMeter
	// every event the app showed of the agent
	lines []string
}

// Checks a completed prompt's terminal event, tool completions and local usage.
func userBot8Prompt(t testing.TB, ctx context.Context, view *sdk.SidecarHarness, agent sidecar.HarnessAgent,
	prompt string, wantTurns int, wantStop string) userBot8PromptResult {
	t.Helper()
	return observeUserBot8Prompt(t, ctx, view, agent, prompt, userBot8PromptExpectation{
		starts: wantTurns, completed: wantTurns, stop: wantStop,
	})
}

// The public events expected when a phone prompt settles.
type userBot8PromptExpectation struct {
	starts       int
	completed    int
	stop         string
	errorMessage string
}

// Observes settlement even when journaling stops the prompt before a model call.
func observeUserBot8Prompt(t testing.TB, ctx context.Context, view *sdk.SidecarHarness, agent sidecar.HarnessAgent,
	prompt string, want userBot8PromptExpectation) userBot8PromptResult {
	t.Helper()
	id := agent.Id().String()
	events := make(chan string, 256)
	listener := view.AddListener(userModelHarnessListener(func(line string) {
		select {
		case events <- line:
		case <-ctx.Done():
		}
	}))
	defer listener.Close()
	if err := view.Prompt(id, prompt); err != nil {
		t.Fatal(err)
	}
	starts, ends, usageCount := 0, 0, 0
	result := userBot8PromptResult{}
	for {
		select {
		case line := <-events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			if event.Agent != id {
				continue
			}
			result.lines = append(result.lines, line)
			switch event.Type {
			case sidecar.HarnessEventTurnStart:
				starts++
			case sidecar.HarnessEventTurnEnd:
				ends++
			case sidecar.HarnessEventUsage:
				var input, charge, total uint64
				if !event.Decode("inputTokens", &input) || input == 0 || !event.Decode("chargeNanoUsd", &charge) ||
					!event.Decode("runNanoUsd", &total) || charge != 0 || total != 0 {
					t.Fatal("the SDK usage event did not show real input and zero local charge")
				}
				usageCount++
				if meter := event.TurnMeter(); meter != nil {
					result.meters = append(result.meters, meter)
				}
			case sidecar.HarnessEventToolExecutionEnd:
				var name string
				var failed bool
				if !event.Decode("toolName", &name) || !event.Decode("isError", &failed) || failed {
					t.Fatalf("the native workspace tool did not complete: %s", line)
				}
				result.toolNames = append(result.toolNames, name)
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
					result.answer = message.Text()
				}
			case sidecar.HarnessEventCompactionEnd:
				var reason string
				var summary sidecar.HarnessCompactionResult
				if !event.Decode("reason", &reason) || reason != sidecar.HarnessCompactionThreshold ||
					!event.Decode("result", &summary) || !strings.HasPrefix(summary.Summary, bot8CompactSummary) ||
					summary.EstimatedTokensAfter >= summary.TokensBefore {
					t.Fatalf("the SDK did not report successful threshold compaction: %s", line)
				}
				result.compactions++
			case sidecar.HarnessEventUiRequest, sidecar.HarnessEventAutoRetryStart:
				t.Fatalf("the local guided run entered recovery or asked for intervention: %s", line)
			case sidecar.HarnessEventAgentSettled:
				var stop, message string
				var aborted bool
				event.Decode("errorMessage", &message)
				if !event.Decode("stopReason", &stop) || stop != want.stop || !event.Decode("aborted", &aborted) ||
					aborted || starts != want.starts || ends != want.completed || usageCount != want.completed ||
					message != want.errorMessage {
					t.Fatalf("settled with %q, aborted=%t, starts=%d, ends=%d, usage=%d: %s", stop, aborted, starts, ends, usageCount, line)
				}
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
				return result
			}
		case <-ctx.Done():
			t.Fatalf("wait for the SDK's guided turn: %v", ctx.Err())
		}
	}
}

// Provisions the owner's vault and opens the phone's verified writer and the desktop's independent reader.
func openUserBot8CompactionVault(t testing.TB, ctx context.Context, world *World, network *WorldNetwork,
	phone *sidecar.Sidecar) (sidecar.Id, *sidecar.SidecarRecord, *sidecar.SidecarRecord) {
	t.Helper()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("provision the member's hosted vault: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	desktop := network.Owner()
	key, err := desktop.Gkm.CurrentRepoKey(ctx, vaultId)
	if err != nil || key == nil {
		t.Fatalf("read the vault's signed key commitment: %v", err)
	}
	if err := phone.ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the owner's signed vault authorization on the phone: %v", err)
	}
	after := sidecar.NewRecordAuthView(phone.ConfigFollower().Client().State())
	if visible, found := after.Vault(desktop.MemberId); after.Pin() == nil || !found || visible != vaultId {
		t.Fatal("the phone's verified record route did not select the owner's new vault")
	}
	userBot4AwaitVaultGeneration(ctx, t, phone, phone.Identity().SidecarId, vaultId, key)

	phoneRecord := userBot4Record(t, phone)
	if err := phoneRecord.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the phone's verified vault writer: %v", err)
	}
	if err := phoneRecord.DrainSpool(ctx); err != nil {
		t.Fatalf("drain the phone's earlier journal entries into its vault: %v", err)
	}
	userBot4Flush(ctx, t, phoneRecord)
	desktopRecord := userBot4Record(t, desktop.Sidecar())
	if err := desktopRecord.BindMemberReplica(desktop.Follower().Client(), desktop.Sidecar().EvsClient()); err != nil {
		t.Fatalf("bind the desktop's verified vault reader: %v", err)
	}
	return vaultId, phoneRecord, desktopRecord
}
