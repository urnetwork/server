//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A phone that reaches the private broker and provider. The app, its core, its
// member vault, the broker and the ledger are the regular ones. The signed
// policy and the way out to the provider are the direct fixture's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the phone's remote models read at most, 100 times the fixture's 1500 with the answer.
const userModelPhoneWindow = 149_500

// One directFixtureTurn at the phone world's prices, a hundredth of the
// fixture's for a hundred times its tokens.
const userModelPhoneCharge = directFixtureCharge / 100

// A person's phone beside the laptop that admitted it.
type userModelPhone struct {
	*userSdkPhone
	world   *directComputeWorld
	network *WorldNetwork
	core    *sidecar.Sidecar
	policy  *computetest.FakePolicyDevice
	egress  *directFixtureEgress
	direct  *sidecar.EnrolledDirectInferTest
	keeps   *directFixtureEvents
}

// Runs a case in a world where the SDK reaches the broker at its own host.
func runUserModelPhoneCase(t *testing.T, run func(context.Context, *directComputeWorld, *sdk.NetworkSpace)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		base, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.CaseClose = caseCloseRunning.Load()
			configureComputeLedgerWorld(settings, "")
		})
		defer space.Close()
		ledger := attachComputeLedgerWorld(t, base)
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{catalog: widenDirectFixtureModel}), space)
	})
}

// Lists model as one an agent can use: an agent declares its tools and its skill, which a model of a thousand tokens
// cannot carry. The larger window is priced so that a call's worst case stays the fixture's.
func widenDirectFixtureModel(model *protocol.InferCatalogModel) {
	size := model.ContextWindow + model.MaxOutput
	model.Tools, model.ContextWindow = true, userModelPhoneWindow
	widened := model.ContextWindow + model.MaxOutput
	model.InputNanoUsdPerMillion = model.InputNanoUsdPerMillion * size / widened
	model.OutputNanoUsdPerMillion = model.OutputNanoUsdPerMillion * size / widened
}

// Enrolls the laptop and the phone, creates the member vault both read, and
// puts the signed fixture policy behind the phone's own core. Credit is on
// sale to the network, which has none yet.
func openUserModelPhone(ctx context.Context, t testing.TB, world *directComputeWorld, space *sdk.NetworkSpace, name string) *userModelPhone {
	t.Helper()
	account, err := world.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
		t.Fatal(err)
	}
	network, err := world.addNetworkDevices(ctx, account, 1, world.configureDirectDevice)
	if err != nil {
		t.Fatal(err)
	}
	owner := network.Owner()
	networkId := owner.Sidecar().Identity().NetworkId
	world.ledger.allowNetwork(networkId)
	// the process keeps each registration, and a counted run opens the same phone again on another network
	computeledger.RegisterComputeSpendableService("model-phone-"+name+"-"+networkId.String(), computeLedgerStripeBuyer{networkId: networkId})
	device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
	phone := &userModelPhone{userSdkPhone: device, world: world, network: network, core: device.app.Core(), keeps: &directFixtureEvents{}}
	ready := false
	defer func() {
		if !ready {
			phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, owner, device.app)
	if _, err := owner.EvsClient(); err != nil {
		t.Fatal(err)
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
	if err := phone.core.ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, owner)
	world.awaitCaller(ctx, owner)

	phone.policy, err = world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: world.policy, Sources: []sidecar.ComputePolicySource{world.tickets},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	phone.egress = &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}
	phone.direct, err = sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: phone.core, Policy: phone.policy.Gate, PolicyStore: phone.policy.Store, BrokerHttp: world.apiClient(),
		Egress: phone.egress, ProviderRoots: world.provider.RootCAs(), Settlement: phone.keeps, Reporter: phone.keeps,
		Marks: directFixtureMarks{device: phone.core},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.direct.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	ready = true
	return phone
}

// The app's own model list.
func (self *userModelPhone) catalog(t testing.TB) *sidecar.InferModelsListing {
	t.Helper()
	raw, err := self.app.Models().Catalog()
	listing := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal([]byte(raw), listing) != nil {
		t.Fatalf("the phone did not read its models: %v, %s", err, raw)
	}
	return listing
}

// The provider's disclosure as the app shows it.
func (self *userModelPhone) disclosure(t testing.TB) *sidecar.ComputeDisclosureView {
	t.Helper()
	raw, err := self.app.Disclosures()
	list := &sidecar.ComputeDisclosureList{}
	if err != nil || json.Unmarshal([]byte(raw), list) != nil {
		t.Fatalf("the phone did not read its disclosures: %v, %s", err, raw)
	}
	for _, view := range list.Disclosures {
		if view.Id == directFixtureDisclosure {
			return view
		}
	}
	t.Fatalf("the phone shows no text for %s: %s", directFixtureDisclosure, raw)
	return nil
}

// The balance the app's compute screen shows.
func (self *userModelPhone) balance(t testing.TB) *sidecar.ComputeBalance {
	t.Helper()
	raw, err := self.app.Compute().Balance()
	balance := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal([]byte(raw), balance) != nil {
		t.Fatalf("the phone did not read its balance: %v, %s", err, raw)
	}
	return balance
}

// One chat on the phone, with its events as the app's view receives them.
type userModelPhoneChat struct {
	view   *sdk.SidecarHarness
	agent  string
	events chan string
	// the device whose agent this is, where the case holds it
	device *sidecar.Sidecar
}

// Opens a chat on the phone with model.
func (self *userModelPhone) chat(ctx context.Context, t testing.TB, name string, model string) *userModelPhoneChat {
	t.Helper()
	return openUserModelPhoneChat(ctx, t, self.app, name, model)
}

// Opens a chat in an app, over a folder of the test's.
func openUserModelPhoneChat(ctx context.Context, t testing.TB, app *sdk.Sidecar, name string, model string) *userModelPhoneChat {
	t.Helper()
	return openUserModelPhoneChatIn(ctx, t, app, t.TempDir(), name, model)
}

// The same in workspace, for a case that puts files there.
func openUserModelPhoneChatIn(ctx context.Context, t testing.TB, app *sdk.Sidecar, workspace string, name string, model string) *userModelPhoneChat {
	t.Helper()
	view, err := app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, workspace))
	if err != nil {
		t.Fatal(err)
	}
	return listenUserModelPhoneChat(ctx, t, app.Core(), view, name, model)
}

// The same through any view of an app, a desktop's over its daemon among them, whose agent runs on device.
func listenUserModelPhoneChat(ctx context.Context, t testing.TB, device *sidecar.Sidecar, view *sdk.SidecarHarness, name string, model string) *userModelPhoneChat {
	t.Helper()
	return listenUserModelPhoneChatSpec(ctx, t, device, view, fmt.Sprintf(`{"name":%q,"model":%q}`, name, model))
}

// The same with the agent the app's own spec names.
func listenUserModelPhoneChatSpec(ctx context.Context, t testing.TB, device *sidecar.Sidecar, view *sdk.SidecarHarness, spec string) *userModelPhoneChat {
	t.Helper()
	agent, err := view.NewAgent(spec)
	if err != nil {
		t.Fatalf("open the app's chat %s: %v", spec, err)
	}
	chat := &userModelPhoneChat{view: view, agent: agent, events: make(chan string, 512), device: device}
	listener := view.AddListener(userModelHarnessListener(func(event string) {
		select {
		case chat.events <- event:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(listener.Close)
	return chat
}

// One event of the chat, with the fields the cases read and its whole line.
type userModelPhoneEvent struct {
	Type              sidecar.HarnessEventType `json:"type"`
	Id                string                   `json:"id"`
	Method            sidecar.HarnessUiKind    `json:"method"`
	Title             string                   `json:"title"`
	Options           []string                 `json:"options"`
	DisclosureId      string                   `json:"disclosureId"`
	DisclosureVersion uint32                   `json:"disclosureVersion"`
	StopReason        string                   `json:"stopReason"`
	ErrorMessage      string                   `json:"errorMessage"`
	line              string
}

// The next event of kind. A turn that settles first ends the wait.
func (self *userModelPhoneChat) await(ctx context.Context, t testing.TB, kind sidecar.HarnessEventType) *userModelPhoneEvent {
	t.Helper()
	for {
		select {
		case line := <-self.events:
			event := &userModelPhoneEvent{line: line}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			if event.Type == kind {
				if kind == sidecar.HarnessEventAgentSettled {
					self.idle(ctx, t)
				}
				return event
			}
			if event.Type == sidecar.HarnessEventAgentSettled {
				t.Fatalf("the phone's turn settled before its %s: %s", kind, line)
			}
		case <-ctx.Done():
			t.Fatalf("wait for the phone's %s: %v", kind, ctx.Err())
		}
	}
}

// Waits until the agent takes the next prompt. Its app shows a turn settled just before the turn's journal closes,
// which no person outruns.
func (self *userModelPhoneChat) idle(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.device == nil {
		return
	}
	harness, err := self.device.Harness()
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(self.agent)
	if err != nil {
		t.Fatal(err)
	}
	if agent, ok := harness.Agent(id); ok {
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatalf("wait for the settled chat to be idle: %v", err)
		}
	}
}

// Answers what the chat asks its person.
func (self *userModelPhoneChat) respond(t testing.TB, event *userModelPhoneEvent, answer string) {
	t.Helper()
	if err := self.view.RespondUi(event.Id, answer); err != nil {
		t.Fatalf("answer the phone's %s: %v", event.Method, err)
	}
}

// Declines each choice the app offers until the turn settles.
func (self *userModelPhoneChat) settle(ctx context.Context, t testing.TB) {
	t.Helper()
	for {
		select {
		case line := <-self.events:
			event := &userModelPhoneEvent{line: line}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventUiRequest:
				self.respond(t, event, `{"cancelled":true}`)
			case sidecar.HarnessEventAgentSettled:
				self.idle(ctx, t)
				return
			}
		case <-ctx.Done():
			t.Fatalf("wait for the app's turn to settle: %v", ctx.Err())
		}
	}
}
