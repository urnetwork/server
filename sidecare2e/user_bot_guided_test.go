//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-8 uses the phone's bundled-engine seam and a scripted desktop model.
// The Harness builds every request, runs the file tools and records summaries.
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
	bot8Instructions     = "Preserve the headings in Sam's notes."
	bot8SortPrompt       = "Sort the workshop notes into the topic index."
	bot8SortedAnswer     = "I wrote the workshop topic index."
	bot8IndexText        = "Topic: rehearsal\n"
	bot8LongPrefix       = "Workshop attendance ledger. "
	bot8CompactSummary   = "The workshop is in the rehearsal room."
	bot8AfterCompaction  = "Which room holds the workshop?"
	bot8CapAgent         = "sam-guided-cap"
	bot8UnmeasuredPrompt = "Tell me where the workshop meets."
	bot8UnmeasuredAnswer = "The workshop meets in the rehearsal room."
)

// Exercises the shipped phone prompt, tools, compaction, summaries and limits.
func TestE2eUserBot8GuidedPhone(t *testing.T) {
	runUserBot8GuidedPhone(t)
}

// Observes the existing request shape for a model without mode metadata.
func TestE2eUserBot8UnmeasuredScript(t *testing.T) {
	runUserBot8UnmeasuredScript(t)
}

// Reuses the private MODEL-1 mirror and verified-file SDK engine boundary.
func runUserBot8GuidedPhone(t *testing.T) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		restore := prepareUserBot8MirrorAuth(t, world)
		defer restore()
		network, err := world.AddNetwork(ctx, "sam-guided-notes", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		privacy := sidecartest.NewPrivacyCapture()
		mirror := newUserModelMirror(ctx, t, world)
		manifest := mirror.manifest()
		// The guided profile's full tool set fits this fixture's model window.
		manifest.Models[0].ContextWindow = 32768
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		gateUserModelStorage(t, world, mirror, privacy)
		device, summary := openUserBot8Phone(ctx, t, space, network)
		defer device.close(t)
		phone := device.app
		userFindAdmitPhone(ctx, t, network.Owner(), phone)
		(&computeLedgerWorld{World: world}).awaitApiProjection(ctx, network.Owner())

		note := "Classify this note under rehearsal. " + privacy.CanaryText("local workshop note")
		sortEngine := newUserBot8Engine(mirror, func(turn int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
			last := request.Messages[len(request.Messages)-1]
			switch turn {
			case 1:
				if err := userBot8GuidedRequest(request, bot8SortPrompt); err != nil {
					return nil, "", err
				}
				return &sidecar.InferToolCall{Id: "list-workshop", Name: "ls", Arguments: `{}`}, "", nil
			case 2:
				if last.Role == sidecar.InferRoleTool && last.ToolCallId == "list-workshop" && strings.Contains(last.Text(), "notes.txt") {
					return &sidecar.InferToolCall{Id: "read-workshop", Name: "read", Arguments: `{"path":"notes.txt"}`}, "", nil
				}
			case 3:
				if last.Role == sidecar.InferRoleTool && last.ToolCallId == "read-workshop" && strings.Contains(last.Text(), note) {
					return &sidecar.InferToolCall{Id: "write-index", Name: "write", Arguments: `{"path":"index.txt","content":"Topic: rehearsal\n"}`}, "", nil
				}
			case 4:
				if last.Role == sidecar.InferRoleTool && last.ToolCallId == "write-index" && strings.Contains(last.Text(), "Successfully wrote to index.txt") {
					return nil, bot8SortedAnswer, nil
				}
			}
			return nil, "", fmt.Errorf("the notebook script did not receive the expected input at turn %d", turn)
		})
		phone.SetLocalInferenceHost(sortEngine)
		userModelRecommendation(t, phone, sidecar.InferPullFileAbsent, mirror.index.ByteCount())
		available := mirror.index.ChunkCount()
		pull := userModelPull(t, ctx, phone.Models(), mirror.attempt(available), available, false)
		if pull.State != sidecar.InferPullDone {
			t.Fatal("the phone did not finish the verified model pull")
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())
		raw, err := phone.Models().Catalog()
		if err != nil {
			t.Fatal(err)
		}
		listing := &sidecar.InferModelsListing{}
		if err := json.Unmarshal([]byte(raw), listing); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
			return entry.Name == userLocalModel && entry.Kind == sidecar.InferCatalogKindLocal && entry.Tools && entry.Unavailable == ""
		}) {
			t.Fatal("the phone catalog did not offer the verified local tool model")
		}

		func() {
			workspace := t.TempDir()
			view := userBot8PhoneView(t, phone, workspace)
			if id, err := view.NewAgent(fmt.Sprintf(`{"name":"override-mode","model":%q,"mode":"lean"}`, userLocalModel)); err == nil || id != "" {
				t.Fatal("the SDK let the person choose a model mode")
			}
			agent := userBot8PhoneAgent(t, phone, view, "sam-sort-notes")
			defer agent.Close()
			items, err := os.ReadDir(workspace)
			if err != nil || len(items) != 1 || !items[0].IsDir() {
				t.Fatalf("look up the phone's private workspace: %v", err)
			}
			notesPath := filepath.Join(workspace, items[0].Name(), "notes.txt")
			if err := os.WriteFile(notesPath, []byte(note), 0600); err != nil {
				t.Fatal(err)
			}
			result := userBot8Prompt(t, ctx, view, agent, bot8SortPrompt, 4, sidecar.HarnessStopEnded)
			index, err := os.ReadFile(filepath.Join(filepath.Dir(notesPath), "index.txt"))
			if err != nil || string(index) != bot8IndexText || result.answer != bot8SortedAnswer ||
				!slices.Equal(result.toolNames, []string{"ls", "read", "write"}) || sortEngine.loads.Load() != 1 || sortEngine.calls.Load() != 4 {
				t.Fatalf("the phone did not settle the real notebook tool sequence: %v, tools %v", err, result.toolNames)
			}
		}()
		checkUserBot8Compaction(t, ctx, world, network, phone, mirror)
		checkUserBot8Caps(t, ctx, phone, network.Owner().Sidecar(), mirror, summary)
		if mirror.inferenceRequests.Load() != 0 {
			t.Fatal("the phone sent local inference to a remote route")
		}
		for _, finding := range privacy.Scan() {
			t.Errorf("a service exposed %s as %s in %s", finding.Needle, finding.Form, finding.Class)
		}
		t.Log("the phone checked its native guidance, local tools, zero-charge usage, compaction, summaries and turn caps")
	})
}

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
	if len(request.Tools) == 0 && strings.HasPrefix(last.Text(), "Summarize the conversation above") {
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

// Runs through both caps with a model that always requests another real tool.
func checkUserBot8Caps(t testing.TB, ctx context.Context, phone *sdk.Sidecar, witness *sidecar.Sidecar,
	mirror *userModelMirror, fixture userBot8SummaryFixture) {
	t.Helper()
	core := phone.Core()
	status, err := core.AgentStatus()
	if err != nil {
		t.Fatalf("open the phone's owning status writer: %v", err)
	}
	skill := status.Settings()
	interval := sidecar.AgentSummaryInterval(skill.SummaryMinutes, skill)

	const capPrompt = "Keep checking the workshop folder."
	view := userBot8PhoneView(t, phone, t.TempDir())
	engine := newUserBot8Engine(mirror, func(turn int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		if turn == 1 {
			fixture.clock.Advance(interval)
		}
		want := min(int(turn)-1, skill.SummaryReminderCount)
		if got := userBot8SummaryReminders(request); got != want {
			return nil, "", fmt.Errorf("turn %d received %d summary reminders, want %d", turn, got, want)
		}
		return &sidecar.InferToolCall{Id: fmt.Sprintf("check-%d", turn), Name: "ls", Arguments: `{}`}, "", nil
	})
	phone.SetLocalInferenceHost(engine)
	agent := userBot8PhoneAgent(t, phone, view, bot8CapAgent)
	defer agent.Close()
	result := userBot8Prompt(t, ctx, view, agent, capPrompt, 100, sidecar.HarnessStopMaxTurns)
	if engine.calls.Load() != 100 || len(result.toolNames) != 100 {
		t.Fatal("the default limit did not stop after 100 real model and tool turns")
	}
	witnessClient, err := witness.AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	checkUserBot8WrittenSummary(t, ctx, witnessClient, core.Identity().SidecarId, fixture)

	// The native spec exposes MaxTurnCount. The phone view still prompts and observes the real cap.
	override := newUserBot8Engine(mirror, func(turn int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		return &sidecar.InferToolCall{Id: fmt.Sprintf("check-%d", turn), Name: "ls", Arguments: `{}`}, "", nil
	})
	phone.SetLocalInferenceHost(override)
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	limited, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "sam-guided-forty", Model: userLocalModel, Instructions: bot8Instructions, MaxTurnCount: 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer limited.Close()
	result = userBot8Prompt(t, ctx, view, limited, capPrompt, 40, sidecar.HarnessStopMaxTurns)
	if override.calls.Load() != 40 || len(result.toolNames) != 40 {
		t.Fatal("the per-agent spec did not stop after 40 real model and tool turns")
	}
}

// Counts actual reminder messages seen by the model.
func userBot8SummaryReminders(request *sidecar.InferRequest) int {
	count := 0
	for _, message := range request.Messages {
		if message.Role == sidecar.InferRoleUser && message.Text() == sidecar.AgentSummaryReminderText {
			count++
		}
	}
	return count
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

// Drives the signed private MODEL-4 catalog and native desktop Harness with ScriptedModel.
func runUserBot8UnmeasuredScript(t *testing.T) {
	t.Helper()
	requireUserSdkFixture(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		script, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			userBot4Turn(userPolicyTee, bot8UnmeasuredPrompt, bot8UnmeasuredAnswer),
		}})
		if err != nil {
			t.Fatal(err)
		}
		path := &userBot8ScriptedTeePath{
			evidence: installBotHiringTee(t, ctx, world),
			model:    script,
			policy:   world.policy,
		}
		dana := world.addCallers(ctx, "dana-guided-notes", 1)[0]
		core := dana.device.Sidecar()
		infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
			Device: core, Policy: dana.policyDevice.Gate, PolicyStore: dana.policyDevice.Store,
			BrokerHttp: world.apiClient(), Egress: dana.egress, ProviderRoots: world.provider.RootCAs(),
			Marks: directFixtureMarks{device: core}, TeePath: path,
		})
		if err == nil {
			err = infer.InstallOnDevice()
		}
		if err != nil {
			t.Fatalf("install the private signed inference catalog: %v", err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		listing, err := core.InferModels(ctx, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
			return entry.Name == userPolicyTee && entry.Kind == sidecar.InferCatalogKindTee &&
				entry.Label == sidecar.ComputeLabelAp && entry.Signed && entry.Unavailable == ""
		}) {
			t.Fatal("the desktop catalog did not offer the signed model without a bench mode")
		}
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-unmeasured", Model: userPolicyTee, Instructions: bot8Instructions})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		events := make(chan *sidecar.HarnessEvent, 16)
		unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
			switch event.Type {
			case sidecar.HarnessEventMessageEnd, sidecar.HarnessEventAttestation, sidecar.HarnessEventAgentSettled:
				select {
				case events <- event:
				case <-ctx.Done():
				}
			}
		})
		defer unsubscribe()
		userBot4Prompt(ctx, t, agent, bot8UnmeasuredPrompt)
		calls := userBot4ModelCalls(t, "the signed mode-less ScriptedModel", script, 1)
		if script.Remaining() != 0 || calls[0].Request.Model != userPolicyTee || path.evidence.invokes.Load() != 1 {
			t.Fatal("the desktop did not use the selected signed model")
		}
		if err := userBot8GuidedText(calls[0].Request, bot8UnmeasuredPrompt); err != nil {
			t.Fatal(err)
		}
		checkUserBot8ScriptedAnswer(t, ctx, events)
		requireUserDirectCalls(t, world, 0)
		t.Log("the desktop sent native guided instructions to the model listed by the verified mode-less policy")
	})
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

// Checks that the actual desktop events report proof, the scripted answer and normal settlement.
func checkUserBot8ScriptedAnswer(t testing.TB, ctx context.Context, events <-chan *sidecar.HarnessEvent) {
	t.Helper()
	attested, answered := false, false
	for {
		select {
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventAttestation:
				attested = true
			case sidecar.HarnessEventMessageEnd:
				message := event.Message()
				if message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == bot8UnmeasuredAnswer {
					if !attested {
						t.Fatal("the scripted answer appeared before the private fixture evidence")
					}
					answered = true
				}
			case sidecar.HarnessEventAgentSettled:
				var stop string
				if !event.Decode("stopReason", &stop) || stop != sidecar.HarnessStopEnded || !answered {
					t.Fatalf("the mode-less desktop run settled with %q and answer observed=%t", stop, answered)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("observe the desktop's scripted run: %v", ctx.Err())
		}
	}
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
					!event.Decode("result", &summary) || summary.Summary != bot8CompactSummary ||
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

// Exercises the same large prompt before and after the member provisions a vault.
func checkUserBot8Compaction(t testing.TB, ctx context.Context, world *World, network *WorldNetwork,
	phone *sdk.Sidecar, mirror *userModelMirror) {
	t.Helper()
	engine := newUserBot8Engine(mirror, func(turn int32, request *sidecar.InferRequest) (*sidecar.InferToolCall, string, error) {
		switch turn {
		case 1:
			if userBot8HasText(request, sidecar.InferRoleUser, bot8LongPrefix) {
				return nil, "I have read the ledger.", nil
			}
		case 2:
			if userBot8HasText(request, sidecar.InferRoleUser, bot8AfterCompaction) &&
				!userBot8HasText(request, sidecar.InferRoleUser, bot8LongPrefix) &&
				slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool {
					return strings.Contains(message.Text(), bot8CompactSummary)
				}) {
				return nil, bot8UnmeasuredAnswer, nil
			}
		}
		return nil, "", errors.New("the model did not receive the expected notebook context")
	})
	phone.SetLocalInferenceHost(engine)
	view := userBot8PhoneView(t, phone, t.TempDir())
	agent := userBot8PhoneAgent(t, phone, view, "sam-long-notes")
	defer agent.Close()
	longPrompt := bot8LongPrefix + strings.Repeat("The workshop participants signed the attendance log. ", 2000)
	core := phone.Core()
	before := sidecar.NewRecordAuthView(core.ConfigFollower().Client().State())
	if existing, found := before.Vault(network.Owner().MemberId); before.Pin() == nil || found || existing != (sidecar.Id{}) {
		t.Fatal("the phone's verified member configuration did not start without a vault")
	}
	blocked := observeUserBot8Prompt(t, ctx, view, agent, longPrompt, userBot8PromptExpectation{
		starts: 1, stop: sidecar.HarnessStopError,
		errorMessage: fmt.Sprintf("the context did not journal, so nothing is sent: %v: /message/content", sidecar.ErrSessionJournalSpooled),
	})
	if engine.loads.Load() != 0 || engine.calls.Load() != 0 || engine.compactions.Load() != 0 ||
		blocked.answer != "" || len(blocked.toolNames) != 0 || blocked.compactions != 0 {
		t.Fatal("the phone used the oversized prompt before its context could be journaled")
	}
	t.Log("the SDK refused the oversized prompt before the first vault, with zero engine calls")

	vaultId, phoneRecord, desktopRecord := openUserBot8CompactionVault(t, ctx, world, network, core)
	first := userBot8Prompt(t, ctx, view, agent, longPrompt, 1, sidecar.HarnessStopEnded)
	followup := userBot8Prompt(t, ctx, view, agent, bot8AfterCompaction, 1, sidecar.HarnessStopEnded)
	if first.compactions != 0 || followup.compactions != 1 || engine.compactions.Load() != 1 || engine.calls.Load() != 2 ||
		followup.answer != bot8UnmeasuredAnswer {
		t.Fatal("the SDK did not replace the long context with the engine's summary")
	}
	userBot4Flush(ctx, t, phoneRecord)
	signedRun, calls := userBot4Rebuild(ctx, t, desktopRecord, vaultId, agent.Run().Id(), core.Identity().SidecarId, userLocalModel, 2)
	if len(calls) != 2 {
		t.Fatalf("the desktop opened %d signed calls from the repaired phone session, want two", len(calls))
	}
	userBot4Compaction(t, signedRun, bot8CompactSummary)
	userBot4CallContains(t, calls[0], []string{longPrompt}, nil)
	userBot4CallContains(t, calls[1], []string{bot8CompactSummary, bot8AfterCompaction}, []string{bot8LongPrefix})
	t.Log("the desktop verified signed phone requests for the full oversized prompt and its compacted follow-up")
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
