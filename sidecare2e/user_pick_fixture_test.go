//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world the PICK cases share: Chutes' two open models behind the signed policy, engy's, and the two plan companies,
// on devices that differ only in what they are. A person's picker is what their app and their terminal show of it. The
// release's own figures come from user_pick_projections_test.go, and nothing here ranks, tags or refuses a row.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPickGib = 1024 * 1024 * 1024

	userPickProjected  = " · projected"
	userPickBestWhy    = "Most work for your money and time"
	userPickTeeWhy     = "Most private · In verified hardware"
	userPickNoTag      = "No tag yet"
	userPickOnDevice   = "On this device"
	userPickInTee      = "In verified hardware"
	userPickPlans      = "Your plans"
	userPickSeen       = "Providers that see your work"
	userPickLocalPrice = "Local · free"

	// The day of the one bench a case publishes.
	userPickMeasuredDate = "2026-12-14"
)

// Chutes' models as the policy, the broker's catalog and the picker name them, with their list prices in nano-USD a
// million tokens. Their ids at Chutes are the fixture's own.
var userPickTeeModels = []struct {
	name, model, id string
	input, output   int64
}{
	{userPickQwen, "qwen3.8-27b-tee", "1d2f7c1e-3a54-4d0e-9f7a-2c1d5e8f9a01", 30_000_000, 1_250_000_000},
	{userPickQwenBig, "qwen3.5-397b-tee", "1d2f7c1e-3a54-4d0e-9f7a-2c1d5e8f9a02", 600_000_000, 3_600_000_000},
}

// The models each company lists to a person signed in, by its own ids.
var userPickPlanModels = map[string][]string{
	sidecar.PlanIdChatGpt: {"gpt-6-luna", "gpt-6.2-sol", "gpt-6.2-astra"},
	sidecar.PlanIdGrok:    {"grok-4.3", "grok-4.7"},
}

// What a device is, as its local engine reports it.
var (
	userPickPhone   = sidecar.InferDeviceCapabilities{Platform: "ios/arm64", Class: sidecar.InferDeviceClassPhone, MemoryByteCount: 8 * userPickGib, UnifiedMemory: true}
	userPickLaptop  = sidecar.InferDeviceCapabilities{Platform: "linux/amd64", Class: sidecar.InferDeviceClassLaptop, MemoryByteCount: 16 * userPickGib}
	userPickDesktop = sidecar.InferDeviceCapabilities{Platform: "darwin/arm64", Class: sidecar.InferDeviceClassDesktop, MemoryByteCount: 64 * userPickGib, UnifiedMemory: true}
)

// A local engine of a device: every model the release ships, which the device's own memory then admits or not.
func newUserPickEngine(t testing.TB, device sidecar.InferDeviceCapabilities) *computetest.ScriptedModel {
	t.Helper()
	models := []*sidecar.InferManifestModel{}
	for _, row := range []struct {
		model string
		gib   int64
	}{{"gemma-4-26b-a4b", 48}, {"gemma-4-e4b", 16}, {"gemma-4-e2b", 6}} {
		model := computetest.ScriptedManifestModel(row.model)
		model.MinMemoryByteCount = row.gib * userPickGib
		models = append(models, model)
	}
	engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models, Device: &device})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// The world, with what answers for Chutes' models.
type userPickWorld struct {
	*userPlanWorld
	executable string
	chutes     *computetest.ScriptedModel
	engines    map[*userPlanDevice]*computetest.ScriptedModel
}

// Puts Chutes' two models on policy in place of the fixture's own.
func userPickPolicy(policy *sidecar.ComputePolicy) {
	provider := policy.Provider(userTeeProvider)
	provider.Models = []*sidecar.ComputePolicyModel{}
	for _, row := range userPickTeeModels {
		provider.Models = append(provider.Models, &sidecar.ComputePolicyModel{Model: row.model, Family: "qwen", ProviderModelId: row.id})
	}
}

// Chutes' rows in the broker's catalog.
func userPickRows(_ context.Context, world *directComputeWorld) []*protocol.InferCatalogModel {
	provider := world.policy.Policy.Provider(userTeeProvider)
	rows := []*protocol.InferCatalogModel{}
	for _, row := range userPickTeeModels {
		rows = append(rows, &protocol.InferCatalogModel{
			Provider: provider.Id, Model: row.model, ProviderModelId: row.id,
			Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(provider.Label),
			ServingCodeUnmeasured: provider.Label == sidecar.ComputeLabelAp, Efforts: []string{"high"}, DefaultEffort: "high",
			ContextWindow: 200 * 1024, MaxOutput: 4096, Tools: true, Modalities: []string{"text"},
			InputNanoUsdPerMillion: row.input, OutputNanoUsdPerMillion: row.output,
		})
	}
	return rows
}

// Runs one case in the world, on a build that ships the fixture's projections and with each person's network on a compute
// plan. The signed policy carries more beside the plans' disclosures.
func runUserPick(t *testing.T, closing *caseClose, run func(ctx context.Context, t testing.TB, world *userPickWorld), more ...*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	runUserPickOn(t, sidecart3.T3WorldStoreHosted, closing, run, more...)
}

// Runs one case as runUserPick does, in a world whose networks are of store's plan. On T3WorldStoreLocal a person joins
// with enrollCommunity.
func runUserPickOn(t *testing.T, store sidecart3.T3WorldStore, closing *caseClose, run func(ctx context.Context, t testing.TB, world *userPickWorld), more ...*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	sidecar.UseInferReleaseManifestForTest(t, newUserPickEngine(t, userPickDesktop).Manifest())
	sidecar.UseInferReleaseProjectionsForTest(t, userPickRelease())
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		// a case saves several policies, and names its devices, within a minute
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 60
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		configureComputeLedgerWorld(settings, "")
		settings.T3.NetworkStore = store
		// a device whose clock a case moves on reads api's time from its answers, as from any http server's
		settings.T3.Sidecar.DateAnswers = true
		closing.join(settings)
		ledger := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		direct := newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{policy: userPickPolicy, models: userPickRows})
		companies := newUserPlanCompanies(t, direct, func(kind computetest.FakePlanKind) []computetest.FakePlanModel {
			id := sidecar.PlanIdChatGpt
			if kind == computetest.FakePlanGrok {
				id = sidecar.PlanIdGrok
			}
			models := []computetest.FakePlanModel{}
			for _, model := range userPickPlanModels[id] {
				models = append(models, computetest.FakePlanModel{Id: model, Visible: true, ContextWindow: 200 * 1024, Efforts: []string{"high"}})
			}
			return models
		})
		policy := direct.fakePolicy.NewPolicy(1)
		policy.Direct.Providers = []*sidecar.ComputePolicyDirect{direct.provider.PolicyDirect()}
		userPickPolicy(policy)
		companies.addPlans(t, direct, policy, func(id string) []sidecar.PlanModelFamily {
			families := []sidecar.PlanModelFamily{}
			for _, model := range userPickPlanModels[id] {
				families = append(families, sidecar.PlanModelFamily{ModelId: model, Family: map[string]string{sidecar.PlanIdGrok: "grok", sidecar.PlanIdChatGpt: "gpt"}[id]})
			}
			return families
		})
		policy.Disclosures = append(policy.Disclosures, more...)
		publishUserPlanPolicy(t, direct, policy)
		chutes, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		world := &userPickWorld{userPlanWorld: openUserPlanWorld(t, ctx, direct, companies), executable: executable, chutes: chutes,
			engines: map[*userPlanDevice]*computetest.ScriptedModel{}}
		world.teePath = &parTeeModels{clock: direct.clock, model: chutes}
		run(ctx, t, world)
	})
}

// Holds that no server, push or log sees any of these texts, whose kind says what they are.
func (self *userPickWorld) forbid(kind string, texts ...string) {
	for _, text := range texts {
		self.T3().Net().Capture().Forbid(kind, []byte(text))
	}
}

// A person alone on a Community network, with count devices. They pay for no plan, and hold the credit a case buys them.
func (self *userPickWorld) enrollCommunity(t testing.TB, ctx context.Context, name string, count int) *userPlanPerson {
	t.Helper()
	network, err := self.AddNetworkBeforeMove(ctx, name, count, self.configure)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, network, false, nil); err != nil {
		t.Fatal(err)
	}
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("%s's network is on %s, want Community", name, tier)
	}
	self.ledger.allowNetwork(network.Owner().Sidecar().Identity().NetworkId)
	return self.settle(t, ctx, &userPlanPerson{network: network}, network.Clients, nil)
}

// Makes a person's device what it is.
func (self *userPickWorld) equip(t testing.TB, device *userPlanDevice, capabilities sidecar.InferDeviceCapabilities) {
	t.Helper()
	engine := newUserPickEngine(t, capabilities)
	if err := device.Sidecar().SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	self.engines[device] = engine
}

// What a person holds in their hand or sits at: one device, its app and its name in the case.
type userPickSeat struct {
	name    string
	world   *userPickWorld
	closing *caseClose
	device  *userPlanDevice
	app     *sdk.Sidecar
}

// Seats a person at one of their devices.
func (self *userPickWorld) seat(t testing.TB, ctx context.Context, closing *caseClose, name string, device *userPlanDevice, capabilities sidecar.InferDeviceCapabilities) *userPickSeat {
	t.Helper()
	self.equip(t, device, capabilities)
	return &userPickSeat{name: name, world: self, closing: closing, device: device, app: device.app(t, ctx)}
}

// The picker the app shows for task.
func (self *userPickSeat) picker(t testing.TB, task sidecar.PickerTask, all bool) *sidecar.InferPicker {
	t.Helper()
	return readUserBotAgentsJson[sidecar.InferPicker](t, func() (string, error) { return self.app.Models().Picker(string(task), all) })
}

// Waits until the app's picker lists each of ids, as a device's first catalogs reach it.
func (self *userPickSeat) awaitRows(t testing.TB, ctx context.Context, ids ...string) {
	t.Helper()
	userRecoveryWait(ctx, t, self.name+"'s models", func() (bool, error) {
		raw, err := self.app.Models().Picker(string(sidecar.PickerChat), false)
		if err != nil {
			return false, err
		}
		view := &sidecar.InferPicker{}
		if err := json.Unmarshal([]byte(raw), view); err != nil {
			return false, err
		}
		missing := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return view.Entry(id) != nil })
		if 0 < len(missing) {
			return false, fmt.Errorf("the picker lacks %v and lists %v", missing, userPickIds(view.Rows))
		}
		return true, nil
	})
}

// Has the person read on this device's app what the plan's company receives, and take it.
func (self *userPickSeat) acceptPlan(name, id string) error {
	if texts, err := self.app.Disclosures(); err != nil || !strings.Contains(texts, name+" receives the synthetic task, answer and evidence.") {
		return fmt.Errorf("the app does not show what %s receives: %v: %s", name, err, texts)
	}
	if err := self.app.AckDisclosure(sidecar.PlanDisclosureId(id)); err != nil {
		return fmt.Errorf("take %s's disclosure: %w", name, err)
	}
	return nil
}

// Signs the person in to ChatGPT at this device's app, as Connect does: what OpenAI receives is read first.
func (self *userPickSeat) connectChatGpt(t testing.TB, ctx context.Context) error {
	t.Helper()
	plans := self.world.userPlanWorld
	if err := plans.companies.browser.SetVisitor(plans.companies.name); err != nil {
		return err
	}
	if err := self.acceptPlan("ChatGPT", sidecar.PlanIdChatGpt); err != nil {
		return err
	}
	self.app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
		return "", plans.approveBrowser(ctx, page.Url, plans.companies.name)
	}})
	return self.app.Plans().Connect(sidecar.PlanIdChatGpt, "")
}

// Signs the person in to Grok at this device's app: they take what xAI receives and whose page it is, and type the app's
// code there.
func (self *userPickSeat) connectGrok(t testing.TB, ctx context.Context) error {
	t.Helper()
	plans := self.world.userPlanWorld
	if err := self.acceptPlan("Grok", sidecar.PlanIdGrok); err != nil {
		return err
	}
	self.app.Plans().AcceptGrokNotice()
	self.app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
		return "", plans.answerCode(ctx, page.Url, page.UserCode, plans.companies.name, "approve")
	}})
	return self.app.Plans().Connect(sidecar.PlanIdGrok, "")
}

// The person's saved picks as Settings › Models reads them.
func (self *userPickSeat) picks(t testing.TB) map[string]string {
	t.Helper()
	return readUserBotAgentsJson[sidecar.InferModelsSettings](t, func() (string, error) { return self.app.Models().Settings() }).Picks
}

// Saves the access policy of a person alone on their network, and waits until each of their devices has it.
func (self *userPickWorld) savePolicy(t testing.TB, ctx context.Context, person *userPlanPerson, source string) {
	t.Helper()
	pin, err := self.SaveAclPolicy(ctx, person.network, person.network.Owner(), source)
	if err != nil {
		t.Fatalf("save the policy %s: %v", source, err)
	}
	for _, device := range person.devices {
		if _, err := device.T3Device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
	}
}

// Names the person's phone, which founded their network, and their desktop, and puts ur into Claude Code on the desktop,
// so that the sessions they open there join the pickers of both.
func (self *userPickWorld) attach(t testing.TB, ctx context.Context, phone, desktop *userPickSeat, phoneName, desktopName string) *userFlLaptop {
	t.Helper()
	devices := userFlDevicesOf(t, phone.device.T3Device, desktop.device.T3Device)
	nameUserFlDevices(t, ctx, devices[0], []string{phoneName, desktopName}, devices...)
	for _, device := range devices {
		awaitUserHelp(t, ctx, device.Name+"'s signed file format", device.Sidecar().EvsClient().Format2Admitted)
	}
	agents, err := phone.device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatalf("open the person's agents: %v", err)
	}
	me, err := agents.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("register the person's own agent: %v", err)
	}
	awaitUserFlKeys(t, ctx, devices, me.AgentsRepoId, me.InboxRepoId)
	laptop := newUserFlLaptop(t, ctx, self.executable, devices[1], nil)
	laptop.install(t, ctx, userFlClaude)
	return laptop
}

// Waits until the app's picker lists exactly these attached sessions, each name to why it is grey. A list that never
// comes to that is told whole, with what Show all says of each session.
func (self *userPickSeat) awaitSessions(t testing.TB, ctx context.Context, when string, want map[string]string) {
	t.Helper()
	userRecoveryWait(ctx, t, self.name+"'s attached sessions "+when, func() (bool, error) {
		got := userFlHarnessRows(self.picker(t, sidecar.PickerChat, false))
		if maps.Equal(got, want) {
			return true, nil
		}
		told := []string{}
		for _, row := range self.picker(t, sidecar.PickerChat, true).Rows {
			if row.Worker != nil && row.Worker.Attached != nil {
				told = append(told, fmt.Sprintf("%s: %q, unavailable %q by %q, disclosure %t", row.Name, row.Disabled, row.Worker.Unavailable, row.Worker.RefusedBy,
					row.Worker.Attached.Disclosure != nil))
			}
		}
		return false, fmt.Errorf("the picker lists %v, want %v; Show all has %v", got, want, told)
	})
}

// The rows' models, in their order.
func userPickIds(rows []*sidecar.InferPickerRow) []string {
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.Id)
	}
	return ids
}

// The ids of the rows in group, in the order the picker shows them.
func userPickGroup(view *sidecar.InferPicker, group string) []string {
	return userPickIds(slices.DeleteFunc(slices.Clone(view.Rows), func(row *sidecar.InferPickerRow) bool { return row.Group != group }))
}

// One recommended row as a person reads it.
type userPickCard struct {
	id, tag, why string
}

// Checks what a picker recommends: these rows in this order, each with its tag and its line of why.
func checkUserPickCards(t testing.TB, where string, view *sidecar.InferPicker, want ...userPickCard) {
	t.Helper()
	got := []userPickCard{}
	for _, id := range view.Recommendations {
		if row := view.Entry(id); row == nil {
			t.Errorf("%s recommends %s, which it does not list", where, id)
		} else {
			got = append(got, userPickCard{id: row.Id, tag: row.Tag.Display, why: row.Why})
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s recommends\n%+v, want\n%+v", where, got, want)
	}
}

// value cut to two significant figures, by its digits alone, as a person who has the published figure would.
func userPickShown(value float64) string {
	places := 1 - int(math.Floor(math.Log10(value)))
	digits := strconv.FormatFloat(value, 'f', 12, 64)
	whole, fraction, _ := strings.Cut(digits, ".")
	if 0 < places {
		return whole + "." + fraction[:places] + "×"
	}
	return whole[:2] + strings.Repeat("0", len(whole)-2) + "×"
}

// Holds every row of a picker to the rules no type or device changes: a tag is the release's figure, cut and never
// rounded up, labeled projected, with its baseline named; below half the baseline's success a row has none; and in a
// group tagged rows come first, highest first, then the others by name, the device's own model before them all.
func checkUserPickRows(t testing.TB, where string, view *sidecar.InferPicker) {
	t.Helper()
	if view.Baseline != "Tags compare with "+userPickBaselineName+" working alone" || view.Title != "Recommended for "+view.Task.Label() {
		t.Errorf("%s is headed %q and %q", where, view.Title, view.Baseline)
	}
	last := map[string]*sidecar.InferPickerRow{}
	for _, row := range view.Rows {
		figure, tag := userPickFigureOf(view.Task, row.Id), row.Tag
		recommended := slices.Contains(view.Recommendations, row.Id)
		switch {
		case figure == nil:
			if tag.Display != "" || tag.Projected || recommended {
				t.Errorf("%s: %s has no figure and shows %+v, recommended %t", where, row.Id, tag, recommended)
			}
		case figure.successPct*2 < userPickBaselinePcts[view.Task]:
			if tag.Display != "" || recommended || row.Rank != 0 {
				t.Errorf("%s: %s is below the gate and shows %q, ranked %d, recommended %t", where, row.Id, tag.Display, row.Rank, recommended)
			}
		default:
			if want := userPickShown(figure.ratio) + userPickProjected; tag.Display != want || !tag.Projected || tag.Baseline != userPickBaselineName {
				t.Errorf("%s: %s shows %q against %q, want %q", where, row.Id, tag.Display, tag.Baseline, want)
			}
			if recommended && figure.ratio < 1 {
				t.Errorf("%s recommends %s, which does less than the baseline alone", where, row.Id)
			}
		}
		if before := last[row.Group]; before != nil {
			if row.Own {
				t.Errorf("%s lists the device's own model below %s", where, before.Id)
			}
			above, below := before.Tag.Display, tag.Display
			if !before.Own && below != "" && (above == "" || above != below && before.Tag.Ratio < tag.Ratio) {
				t.Errorf("%s lists %s (%q) above %s (%q)", where, before.Id, above, row.Id, below)
			}
			if !before.Own && above == "" && below == "" && row.Name < before.Name {
				t.Errorf("%s lists %s above %s, and neither has a tag", where, before.Name, row.Name)
			}
		}
		last[row.Group] = row
	}
}

// Sends the agent's next prompt and answers every event until it settles.
func (self *userPlanChat) pickTurn(ctx context.Context, text string) ([]*sidecar.HarnessEvent, error) {
	if err := self.view.Prompt(self.id, text); err != nil {
		return nil, fmt.Errorf("%s: %w", self.name, err)
	}
	events := []*sidecar.HarnessEvent{}
	for {
		event, err := self.next(ctx)
		if err != nil {
			return events, err
		}
		events = append(events, event)
		switch event.Type {
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			return events, fmt.Errorf("%s asked something with %s: %s", self.name, event.Type, userPlanQuestion(event))
		case sidecar.HarnessEventAgentSettled:
			reason := ""
			event.Decode("stopReason", &reason)
			if reason != sidecar.HarnessStopEnded {
				return events, errors.Join(fmt.Errorf("%s ended %q", self.name, reason), self.idle(ctx))
			}
			return events, self.idle(ctx)
		}
	}
}

// What the turn's events say aloud: each finished message, and the warning of the card that opened it.
func userPickSaid(events []*sidecar.HarnessEvent) (said []string, warnings []string) {
	for _, event := range events {
		warning := ""
		if event.Decode("pick_warning", &warning) && warning != "" {
			warnings = append(warnings, warning)
		}
		if message := event.Message(); event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() != "" {
			said = append(said, message.Text())
		}
	}
	return said, warnings
}

// Gives the device's Harness a private workspace, and answers its parent folder.
func (self *userPickSeat) workspace(t testing.TB) string {
	t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	harness.SetHost(userBotFileWorkspace(parent))
	return parent
}

// Asks the app for an agent of task, on model or, where that is empty, on the person's pick for the type.
func (self *userPickSeat) newAgent(t testing.TB, ctx context.Context, name string, task sidecar.PickerTask, model string) (*userPlanChat, error) {
	t.Helper()
	parent := self.workspace(t)
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"task":%q,"tools":["read"]}`, name, model, task))
	if err != nil {
		return nil, err
	}
	return &userPlanChat{name: name, parent: parent, view: view, id: id, events: events}, nil
}

// Opens an agent as newAgent does, which must open.
func (self *userPickSeat) agent(t testing.TB, ctx context.Context, name string, task sidecar.PickerTask, model string) *userPlanChat {
	t.Helper()
	chat, err := self.newAgent(t, ctx, name, task, model)
	if err != nil {
		t.Fatalf("open %s on %s: %v", name, self.name, err)
	}
	return chat
}

// One tap on a row, with what it discloses read.
func (self *userPickSeat) pick(task sidecar.PickerTask, row *sidecar.InferPickerRow) error {
	if row == nil {
		return errors.New("no such row")
	}
	return self.app.Models().SetPick(string(task), row.Id, row.Acknowledge)
}

// Sends the agent text with a canary of kind in it, which must end in answer. Answers what the turn's cards warned.
func (self *userPickSeat) exchange(t testing.TB, ctx context.Context, chat *userPlanChat, kind, text, answer string) []string {
	t.Helper()
	text += " " + self.world.T3().Net().Capture().CanaryText(kind)
	events, err := chat.pickTurn(ctx, text)
	said, warnings := userPickSaid(events)
	if err != nil || len(said) == 0 || said[len(said)-1] != answer {
		t.Fatalf("%s said %q, want %q: %v", chat.name, said, answer, err)
	}
	self.closing.Screens().Showed(self.name, chat.name, strings.Join(slices.Concat([]string{text}, warnings, said), "\n"))
	self.closing.Screens().Says(self.name, chat.name, slices.Concat(warnings, []string{answer})...)
	return warnings
}

// The device's terminal: the released ur over its own daemon, with the Harness that daemon hosts.
func (self *userPickSeat) terminal(t testing.TB, ctx context.Context) *userGatewayCli {
	t.Helper()
	core := self.device.Sidecar()
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: core.Identity().NetworkId, Sidecar: core}}
	}
	return newUserModelPolicyCli(t, ctx, self.world.executable, core, slices.Concat(userPlanMethods(ctx), sidecar.HarnessDaemonMethods(hosted))...)
}

// One turn of ur harness at the terminal: the person types text with a canary in it, reads answer and quits.
func (self *userPickSeat) console(t testing.TB, ctx context.Context, cli *userGatewayCli, answer, text string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	text += " " + self.world.T3().Net().Capture().CanaryText("a prompt at the terminal")
	transcript, err := cli.planConverse(t, ctx, []userPlanStep{
		{prompt: "Type to prompt", answer: text}, {prompt: answer}, {prompt: "$0.00 this run", answer: "/quit"},
	}, append([]string{"harness"}, args...)...)
	return text + "\n" + transcript, err
}

// Shows the case's close the rows of view as the person reads them.
func (self *userPickSeat) show(t testing.TB, what string, view *sidecar.InferPicker) {
	t.Helper()
	lines := []string{view.Title, view.Baseline}
	for _, row := range view.Rows {
		words := slices.DeleteFunc([]string{row.Group, row.Name, row.Price, row.Privacy, row.Tag.Display, row.Tag.Status, row.Why, row.Disabled},
			func(word string) bool { return word == "" })
		lines = append(lines, strings.Join(words, " · "))
	}
	self.closing.Screens().Showed(self.name, what, strings.Join(lines, "\n"))
}

// Has Chutes' model answer its next call with text.
func (self *userPickWorld) answer(t testing.TB, model, text string) {
	t.Helper()
	if err := self.chutes.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, Text: []string{text},
		Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
		t.Fatal(err)
	}
}

// Has the ChatGPT plan's model, by OpenAI's own id, answer its next call with text.
func (self *userPickWorld) answerPlan(t testing.TB, model, text string) {
	t.Helper()
	if err := self.companies.chat.Script(computetest.FakePlanTurn{Model: model, TextDeltas: []string{text},
		Usage: computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
		t.Fatal(err)
	}
}

// Publishes a bench of task in which combination passed none of its runs, and has each device verify it.
func (self *userPickWorld) measureNoPass(t testing.TB, ctx context.Context, task sidecar.PickerTask, combination string, devices ...*userPlanDevice) {
	t.Helper()
	const bench, taskCount, roundCount = "pick-fixture-bench", 8, 3
	results := &sidecar.PickerResults{Bench: bench}
	name := func(task sidecar.PickerTask, index int) string { return fmt.Sprintf("%s-%d", task, index) }
	for _, each := range sidecar.PickerTasks() {
		for index := range taskCount {
			digest := sha256.Sum256([]byte(name(each, index)))
			results.Commitments = append(results.Commitments, sidecar.PickerCommitment{Id: name(each, index), Task: each, Digest: hex.EncodeToString(digest[:])})
		}
	}
	for _, id := range []string{userPickBaseline, combination} {
		provider, _, _ := strings.Cut(id, "-")
		cell := sidecar.PickerMeasurement{Task: task, Combination: id, Bench: bench, Date: userPickMeasuredDate,
			Worker: sidecar.PickerSetup{Provider: provider, Serving: "fixture", Quantization: "fixture", Effort: "high", Strength: "weak"}}
		for index := range taskCount * roundCount {
			counts := sidecar.PickerCounts{Passed: id == userPickBaseline, ElapsedMs: 10_000,
				Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 1000, Output: 100}, ActiveMs: 5000}}
			if counts.Passed {
				counts.Useful = sidecar.PickerUseful{Tokens: sidecar.PickerClasses{Fresh: 500, Output: 50}, Calls: 2, ActiveMs: 2500}
			}
			cell.Trials = append(cell.Trials, sidecar.PickerTrial{TaskId: name(task, index%taskCount), Round: int64(index/taskCount + 1), BudgetNanoUsd: 1_000_000_000, Counts: counts})
		}
		results.Cells = append(results.Cells, cell)
	}
	policy := *self.policy.Policy
	policy.Version++
	policy.Tags = results
	publishUserPlanPolicy(t, self.directComputeWorld, &policy)
	for _, device := range devices {
		if err := device.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("%s verifies the bench's results: %v", device.Name, err)
		}
	}
}

// The network's compute balance does not move in these cases: a plan's call carries no price, and Chutes' stand-in
// answers past the broker. Answers a check that nothing was authorized, held or spent.
func (self *userPickWorld) watchBalance(t testing.TB, ctx context.Context, device *userPlanDevice) func() {
	t.Helper()
	self.paidLot(ctx, device.Sidecar().Identity().NetworkId, directFixtureFunding)
	before, err := self.client(device.T3Device).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		after, err := self.client(device.T3Device).Balance(ctx)
		if err != nil || after.BalanceNanoUsd != before.BalanceNanoUsd || after.HeldNanoUsd != before.HeldNanoUsd {
			t.Errorf("the balance went from %+v to %+v: %v", before, after, err)
		}
		if count := self.authorizeCount.Load(); count != 0 || len(self.provider.Calls()) != 0 {
			t.Errorf("the broker authorized %d calls and engy took %d", count, len(self.provider.Calls()))
		}
	}
}

// The answered model calls of the person's record, as device reads them once every device has sent its own: each ran on the
// model and route want names, in that order. The close reads them again and holds each to once.
func (self *userPickWorld) checkCalls(t testing.TB, ctx context.Context, closing *caseClose, device *userPlanDevice, vault sidecar.Id, want ...string) {
	t.Helper()
	const effect = "answered model call"
	read := func(ctx context.Context) ([]string, error) {
		calls := []string{}
		for _, call := range device.modelCalls(t, ctx, vault) {
			if 0 < call.GetOutputTokens() {
				calls = append(calls, fmt.Sprintf("%d %s %s", len(calls)+1, call.GetModel(), call.GetRoute()))
			}
		}
		return calls, nil
	}
	for _, writer := range self.devices {
		record, err := writer.Sidecar().Record()
		if err == nil {
			err = record.Flush(ctx)
		}
		if err != nil {
			t.Fatalf("send %s's record: %v", writer.Name, err)
		}
	}
	numbered := []string{}
	for index, call := range want {
		numbered = append(numbered, fmt.Sprintf("%d %s", index+1, call))
		closing.Effects().Did(effect, numbered[index])
	}
	closing.Effects().Read(effect, read)
	if calls, err := read(ctx); err != nil || !slices.Equal(calls, numbered) {
		t.Errorf("the record on %s holds the calls %q, want %q: %v. %s", device.Name, calls, numbered, err, device.recorded(vault, self.devices...))
	}
}
