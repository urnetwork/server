//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	safetyModelSummary  = "The fixture provider reads requests outside a TEE."
	safetyModelRevision = "The fixture provider reads your requests outside a TEE."
	safetyModelFact     = "Attached documents are also readable by the fixture provider."
)

// Two devices of one member exercise the verified disclosures through the
// stock SDK control methods, the Harness terminal and the inference router.
func TestE2eSafe2ModelAndListenerDisclosures(t *testing.T) {
	requireUserSdkFixture(t)
	notice := readSafetyListenerDisclosureFixture(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		runSafetyDisclosureRoutes(ctx, t, world, notice)
	})
}

// The app and terminal show the same localized text for a custom connection.
// The terminal's confirmation reaches the other device through the member vault.
func TestE2eSafe2CustomConnectorDisclosure(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		checkSafetyCustomConnectorDisclosure(ctx, t, world, executable)
	})
}

// Runs a case in the direct compute world, with nothing added to it but these lines of sidecar.yml.
func runSafetyDisclosureWorld(t *testing.T, run func(context.Context, testing.TB, *directComputeWorld), sidecarYamlLines ...string) {
	t.Helper()
	runExtendedSafetyDisclosureWorld(t, &directComputeExtension{}, run, sidecarYamlLines...)
}

// The same world with what extension adds.
func runExtendedSafetyDisclosureWorld(t *testing.T, extension *directComputeExtension, run func(context.Context, testing.TB, *directComputeWorld), sidecarYamlLines ...string) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.CaseClose = caseCloseRunning.Load()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, sidecarYamlLines...)
		if extension.world != nil {
			extension.world(settings)
		}
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, t, newExtendedDirectComputeWorld(t, ctx, world, &directFixtureClock{}, extension))
	})
}

func addSafetyDisclosurePair(ctx context.Context, t testing.TB, world *directComputeWorld, name string) (*WorldNetwork, sidecar.Id) {
	t.Helper()
	return addSafetyDisclosureDevices(ctx, t, world, name, 2)
}

// One member's network of count devices and the vault her acknowledgments are kept in.
func addSafetyDisclosureDevices(ctx context.Context, t testing.TB, world *directComputeWorld, name string, count int) (*WorldNetwork, sidecar.Id) {
	t.Helper()
	network := world.addNetwork(ctx, name, count, world.configureDirectDevice)
	sidecarIds := map[sidecar.Id]bool{}
	for _, device := range network.Clients {
		sidecarIds[device.Sidecar().Identity().SidecarId] = true
		if device.MemberId != network.Owner().MemberId {
			t.Fatal("the disclosures require devices of one member")
		}
	}
	if len(sidecarIds) != count {
		t.Fatalf("the disclosures require %d separately enrolled devices, got %d", count, len(sidecarIds))
	}
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	vault, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, network, vault)
	return network, vault
}

func runSafetyDisclosureRoutes(ctx context.Context, t testing.TB, world *directComputeWorld, listenerNotice *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	network, vault := addSafetyDisclosurePair(ctx, t, world, "dana-disclosure-routes")
	laptop, phone := network.Owner(), network.Clients[1]
	world.ledger.allowNetwork(network.NetworkId)
	world.paidLot(ctx, network.NetworkId, directFixtureFunding)
	world.awaitCaller(ctx, laptop)
	keeps := &directFixtureEvents{}
	policyClock := &directFixtureClock{}
	openPolicy := func(running *sidecar.Sidecar, sources []sidecar.ComputePolicySource) *computetest.FakePolicyDevice {
		t.Helper()
		store, err := running.LocalStore().Directory("attest", "attest")
		if err != nil {
			t.Fatal(err)
		}
		policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Store: store, Sources: sources, Clock: policyClock,
		})
		if err != nil {
			t.Fatal(err)
		}
		return policy
	}
	sources := []sidecar.ComputePolicySource{world.tickets}
	laptopPolicy, phonePolicy := openPolicy(laptop.Sidecar(), sources), openPolicy(phone.Sidecar(), sources)

	initial := safetyRoutePolicy(t, world, 2, listenerNotice, func(disclosure *sidecar.ComputePolicyDisclosure) {
		disclosure.Version, disclosure.GraceDays = 2, 0
	})
	publishSafetyRoutePolicy(ctx, t, world, initial, laptopPolicy, phonePolicy)
	infer := attachUserModelRunnerPolicy(t, world, laptop.Sidecar(), world.apiClient(), keeps, laptopPolicy)
	attachUserModelRunnerPolicy(t, world, phone.Sidecar(), world.apiClient(), nil, phonePolicy)
	laptopApp, phoneApp := checkSafetyListenerDisclosure(ctx, t, laptop, phone, vault, listenerNotice)

	caller := &directComputeCaller{device: laptop, EnrolledDirectInferTest: infer, keeps: keeps}
	refuseModel := func(version uint32, delivered int) {
		t.Helper()
		reply := callDirect(ctx, caller, directFixtureRequest())
		refusal := requireDirectInferError(t, reply.err, sidecar.InferErrorDisclosureRequired, sidecar.InferDisclosureReasonUnacknowledged)
		if refusal.DisclosureId != directFixtureDisclosure || refusal.DisclosureVersion != version ||
			!strings.Contains(refusal.Message, "ur disclosures ack "+directFixtureDisclosure) {
			t.Fatalf("the unattended caller did not receive the current notice and next action: %+v", refusal)
		}
		requireUserDirectCalls(t, world, delivered)
		world.heldDirect(ctx, caller, 0)
	}
	refuseModel(2, 0)
	laptopView := safetyRouteView(t, laptopApp, directFixtureDisclosure)
	phoneView := safetyRouteView(t, phoneApp, directFixtureDisclosure)
	if laptopView.Version != 2 || !laptopView.Asks || laptopView.Covered || phoneView.Covered ||
		laptopView.Summary != safetyModelSummary || laptopView.TerminalText() != phoneView.TerminalText() ||
		!slices.Equal(laptopView.Exposed, []string{userDirectExposure}) || !slices.Equal(laptopView.Private, []string{userDirectPrivacy}) {
		t.Fatalf("the two apps did not show the same signed model notice: %+v, %+v", laptopView, phoneView)
	}
	declineSafetyModelNotice(ctx, t, caller, laptopView)
	refuseModel(2, 0)
	if err := phoneApp.AckDisclosure(directFixtureDisclosure); err != nil {
		t.Fatalf("acknowledge the displayed model notice on the phone: %v", err)
	}
	awaitUserHelp(t, ctx, "read the first model acknowledgment on the laptop", func() bool {
		view := safetyRouteView(t, laptopApp, directFixtureDisclosure)
		return view.Covered && view.Acknowledged == 2
	})

	takeModel := func(count int) {
		t.Helper()
		world.provider.Script(directFixtureTurn())
		reply := callDirect(ctx, caller, directFixtureRequest())
		if reply.err != nil || reply.text != directFixtureAnswer {
			t.Fatalf("the acknowledged private model reply: %+v", reply)
		}
		requireUserDirectCalls(t, world, count)
		call := world.keptDirectCall(caller, count)
		if settled := world.settleReceipt(ctx, call); settled.State != computeledger.ComputeSettleSettled {
			t.Fatalf("the fixture provider request did not settle: %+v", settled)
		}
		world.book(ctx, network.NetworkId, 1)
		world.heldDirect(ctx, caller, 0)
	}
	takeModel(1)

	revision := safetyRoutePolicy(t, world, 3, listenerNotice, func(disclosure *sidecar.ComputePolicyDisclosure) {
		disclosure.Version, disclosure.Revision, disclosure.GraceDays = 2, 1, 0
		disclosure.Locales[0].Summary = safetyModelRevision
	})
	publishSafetyRoutePolicy(ctx, t, world, revision, laptopPolicy, phonePolicy)
	if revised := safetyRouteView(t, laptopApp, directFixtureDisclosure); revised.Summary != safetyModelRevision ||
		revised.Version != 2 || revised.Revision != 1 || revised.Acknowledged != 2 || !revised.Covered {
		t.Fatalf("the wording revision lost the existing acknowledgment: %+v", revised)
	}
	if err := infer.Router.Check(ctx, directFixtureRequest()); err != nil {
		t.Fatalf("the wording revision paused the ordinary model: %v", err)
	}

	since := policyClock.Now().Truncate(time.Millisecond)
	changed := safetyRoutePolicy(t, world, 4, listenerNotice, func(disclosure *sidecar.ComputePolicyDisclosure) {
		disclosure.Version, disclosure.GraceDays, disclosure.SinceMs = 3, 1, since.UnixMilli()
		text := disclosure.Locales[0]
		text.Summary = safetyModelRevision
		text.Exposed = append(text.Exposed, safetyModelFact)
	})
	publishSafetyRoutePolicy(ctx, t, world, changed, laptopPolicy, phonePolicy)
	check, err := laptop.Sidecar().ComputeDisclosureCheck()
	if err != nil {
		t.Fatal(err)
	}
	within, err := check.Check(ctx, directFixtureDisclosure)
	if err != nil || !within.Covered || !within.InGrace || within.Acknowledged != 2 || within.Version != 3 ||
		!within.GraceEnd.Equal(since.Add(24*time.Hour)) {
		t.Fatalf("the model's signed grace interval: %+v, %v", within, err)
	}
	takeModel(2)
	policyClock.Advance(24 * time.Hour)
	refuseModel(3, 2)

	updated := safetyRouteView(t, phoneApp, directFixtureDisclosure)
	if updated.Version != 3 || updated.Covered || !slices.Contains(updated.Exposed, safetyModelFact) {
		t.Fatalf("the phone did not show the changed exposure: %+v", updated)
	}
	if err := phoneApp.AckDisclosure(directFixtureDisclosure); err != nil {
		t.Fatalf("acknowledge the changed fact on the phone: %v", err)
	}
	awaitUserHelp(t, ctx, "read the new model acknowledgment on the laptop", func() bool {
		view := safetyRouteView(t, laptopApp, directFixtureDisclosure)
		return view.Covered && view.Acknowledged == 3
	})
	takeModel(3)

	replacement := safetyRoutePolicy(t, world, 5, listenerNotice, func(disclosure *sidecar.ComputePolicyDisclosure) {
		disclosure.Version, disclosure.GraceDays = 4, 0
		disclosure.Locales[0].Summary = "The fixture provider keeps a copy of each request for one day."
	})
	if verified, err := laptopPolicy.Verifier.Verify(replacement.Document, replacement.Signature, policyClock.Now()); err != nil ||
		verified.Version != replacement.Version {
		t.Fatalf("verify the replacement document with its own signature: %v", err)
	}
	requireVerifiedNotice := func(name string, policy *computetest.FakePolicyDevice, app *sdk.Sidecar) {
		t.Helper()
		held := policy.Store.Newest()
		if held == nil || held.Version != changed.Version || !bytes.Equal(held.Document(), changed.Document) ||
			!bytes.Equal(held.Signature(), changed.Signature) || policy.Store.HighestSeen() != changed.Version {
			t.Fatalf("%s did not hold the verified policy %d after the signature refusal", name, changed.Version)
		}
		view := safetyRouteView(t, app, directFixtureDisclosure)
		if view.TerminalText() != updated.TerminalText() || view.Locale != updated.Locale || view.Version != updated.Version ||
			view.Revision != updated.Revision || !view.Asks || !view.Covered ||
			view.Scope != sidecar.ComputeDisclosureScopePerson || view.Acknowledged != updated.Version {
			t.Fatalf("%s did not show the verified notice and its personal acknowledgment: %+v", name, view)
		}
	}
	for _, policy := range []*computetest.FakePolicyDevice{laptopPolicy, phonePolicy} {
		taken, err := policy.Store.Offer(replacement.Document, changed.Signature)
		if taken != nil || !errors.Is(err, sidecar.ErrComputePolicyRefused) {
			t.Fatalf("offer policy %d with the previous release's signature: %v", replacement.Version, err)
		}
	}
	requireVerifiedNotice(laptop.Name, laptopPolicy, laptopApp)
	requireVerifiedNotice(phone.Name, phonePolicy, phoneApp)

	laptopApp.Close()
	before := laptop.Sidecar()
	identity := before.Identity()
	if err := laptop.Restart(ctx); err != nil {
		t.Fatalf("reopen the laptop from its kept state: %v", err)
	}
	reopened := laptop.Sidecar()
	if got := reopened.Identity(); reopened == before || got == nil ||
		got.SidecarId != identity.SidecarId || got.ClientId != identity.ClientId || got.NetworkId != identity.NetworkId {
		t.Fatal("the laptop did not reopen its original enrollment on a fresh Sidecar")
	}
	if _, err := laptop.EvsClient(); err != nil {
		t.Fatalf("reopen the laptop's EVS client: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, laptop, vault, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("reopen the laptop's member vault: %v", err)
	}

	// The saved attestation state is the restarted laptop's only policy source.
	reopenedPolicy := openPolicy(reopened, nil)
	attachUserModelRunnerPolicy(t, world, reopened, world.apiClient(), nil, reopenedPolicy)
	reopenedApp := net6SdkApp(t, ctx, reopened, sidecar.DaemonComputeDisclosureMethods(nil))
	requireVerifiedNotice(laptop.Name+" after restart", reopenedPolicy, reopenedApp)
	requireVerifiedNotice(phone.Name, phonePolicy, phoneApp)
	t.Logf("both SDKs kept policy %d and acknowledgment %d after refusing policy %d and reopening the laptop",
		changed.Version, updated.Version, replacement.Version)
}

func checkSafetyCustomConnectorDisclosure(ctx context.Context, t testing.TB, world *directComputeWorld, executable string) {
	t.Helper()
	const (
		id       = sidecar.ServiceCustomDisclosure
		version  = 2
		revision = 1
		prompt   = `type "I understand" to acknowledge it, or anything else for Not now: `
	)
	english := &sidecar.ComputePolicyDisclosureText{
		Locale:  "en",
		Summary: "Your connected service can read the account data you share.",
		Exposed: []string{"Your service receives the account fields you select."},
		Private: []string{"Files you do not share stay private."},
	}
	french := &sidecar.ComputePolicyDisclosureText{
		Locale:  "fr",
		Summary: "Le service connecté peut lire les données que vous lui envoyez.",
		Exposed: []string{"Votre service reçoit les champs du compte que vous sélectionnez."},
		Private: []string{"Les fichiers que vous ne partagez pas restent privés."},
	}

	network, vault := addSafetyDisclosurePair(ctx, t, world, "dana-custom-disclosure")
	laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
	laptopPolicy, _ := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, world.clock)
	phonePolicy, phoneInfer := installUserModelRunnerPolicy(t, ctx, world, phone, world.apiClient(), nil, world.clock)
	policy := world.fakePolicy.NewPolicy(2)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	disclosure := policy.Disclosure(id)
	disclosure.Version, disclosure.Revision, disclosure.GraceDays = version, revision, 0
	disclosure.Locales = []*sidecar.ComputePolicyDisclosureText{english, french}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, phonePolicy)

	laptopApp := net6SdkApp(t, ctx, laptop, sidecar.DaemonComputeDisclosureMethods(nil))
	phoneApp := net6SdkApp(t, ctx, phone, sidecar.DaemonComputeDisclosureMethods(nil))
	phoneApp.SetDisclosureLocale("fr-CA")
	requireView := func(app *sdk.Sidecar, text *sidecar.ComputePolicyDisclosureText, acknowledged uint32) *sidecar.ComputeDisclosureView {
		t.Helper()
		view := safetyRouteView(t, app, id)
		if view.Locale != text.Locale || view.Version != version || view.Revision != revision ||
			view.Summary != text.Summary || !slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) ||
			!view.Asks || view.Scope != sidecar.ComputeDisclosureScopePerson || view.Network != nil ||
			view.Acknowledged != acknowledged || view.Covered != (acknowledged == version) {
			t.Fatalf("the %s app's custom connection disclosure with acknowledgment %d: %+v", text.Locale, acknowledged, view)
		}
		return view
	}
	fullText := strings.TrimSpace(requireView(phoneApp, french, 0).TerminalText())

	laptopConfig, err := laptop.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	requireUnacknowledged := func() {
		t.Helper()
		requireView(laptopApp, english, 0)
		requireView(phoneApp, french, 0)
		read, err := laptopConfig.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, found := read.Key("compute", "disclosures", id); found || read.VaultId != vault || read.Gap != "" {
			t.Fatalf("the member vault before acknowledgment: %+v", read)
		}
	}

	cli := newUserGatewayCli(t, ctx, executable, phone, phoneInfer.Router)
	cli.env = append(cli.env, "LC_ALL=fr_CA.UTF-8")
	decline := cli.command(ctx, cli.executable, "disclosures", "ack", id)
	var diagnostics bytes.Buffer
	decline.Stderr = &diagnostics
	if output, err := answerUserCliPrompt(t, decline, fullText, prompt, sidecar.HarnessUiDisclosureDecline, requireUnacknowledged); err == nil ||
		len(output) != 0 || !strings.Contains(diagnostics.String(), "not acknowledged: nothing was recorded") {
		t.Fatalf("decline the custom connection disclosure: %q, %v, %s", output, err, diagnostics.String())
	}
	requireUnacknowledged()

	accept := cli.command(ctx, cli.executable, "disclosures", "ack", id)
	diagnostics.Reset()
	accept.Stderr = &diagnostics
	output, err := answerUserCliPrompt(t, accept, fullText, prompt, sidecar.HarnessDisclosureAcknowledgment, requireUnacknowledged)
	if receipt := fmt.Sprintf("acknowledged %s version %d", id, version); err != nil || strings.TrimSpace(string(output)) != receipt {
		t.Fatalf("confirm the custom connection disclosure: %q, %v, %s", output, err, diagnostics.String())
	}
	requireView(phoneApp, french, version)
	awaitUserHelp(t, ctx, "read the custom connection acknowledgment on the laptop", func() bool {
		view := safetyRouteView(t, laptopApp, id)
		return view.Covered && view.Acknowledged == version
	})
	requireView(laptopApp, english, version)
	read, err := laptopConfig.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, held := read.Key("compute", "disclosures", id)
	var acknowledged uint32
	if !held || json.Unmarshal(raw, &acknowledged) != nil || acknowledged != version ||
		read.Source != sidecar.MemberHarnessConfigSourceFile || read.Gap != "" || read.VaultId != vault ||
		read.Version == 0 || read.WriterSidecarId != phone.Identity().SidecarId {
		t.Fatalf("the laptop did not verify the phone's acknowledgment in the member vault: %+v", read)
	}
	requireUserDirectCalls(t, world, 0)
}

func readSafetyListenerDisclosureFixture(t *testing.T) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	for _, notice := range readSafetySettingsDisclosureFixture(t) {
		if notice.Id == net6Disclosure && notice.Version == 1 && notice.English() != nil {
			return notice
		}
	}
	t.Fatal("the authored policy fixture is missing the version 1 listener notice")
	return nil
}

// NET-6 and SAFE-2 show the full verified notice on two enrolled devices. Each
// act uses the same default daemon methods and changes only its own scope.
func checkSafetyListenerDisclosure(ctx context.Context, t testing.TB, laptop, phone *sidecart3.T3Device, vault sidecar.Id, notice *sidecar.ComputePolicyDisclosure) (*sdk.Sidecar, *sdk.Sidecar) {
	t.Helper()
	laptopCore, phoneCore := laptop.Sidecar(), phone.Sidecar()
	laptopIdentity, phoneIdentity := laptopCore.Identity(), phoneCore.Identity()
	if laptopIdentity == nil || phoneIdentity == nil || !laptopCore.Admitted() || !phoneCore.Admitted() ||
		laptop.MemberId == (sidecar.Id{}) || laptop.MemberId != phone.MemberId || laptopIdentity.SidecarId == phoneIdentity.SidecarId {
		t.Fatal("the listener notice requires two independently enrolled devices of the same member")
	}
	laptopApp := net6SdkApp(t, ctx, laptopCore, sidecar.DaemonComputeDisclosureMethods(nil))
	phoneApp := net6SdkApp(t, ctx, phoneCore, sidecar.DaemonComputeDisclosureMethods(nil))
	text := notice.English()
	laptopApp.SetDisclosureLocale(text.Locale)
	phoneApp.SetDisclosureLocale(text.Locale)

	check, err := laptopCore.ComputeDisclosureCheck()
	if err != nil {
		t.Fatal(err)
	}
	var missing *sidecar.DisclosureRequiredError
	if err := check.Require(ctx, notice.Id, text.Locale); !errors.As(err, &missing) ||
		missing.Id != notice.Id || missing.Version != notice.Version || missing.Summary != text.Summary ||
		missing.Scope != sidecar.ComputeDisclosureScopePerson {
		t.Fatalf("the listener publication notice gate: %v", err)
	}
	if err := laptopApp.AckNetworkDisclosure(notice.Id); err == nil {
		t.Fatal("the SDK acknowledged the network notice without showing it")
	}
	if err := phoneApp.AckDisclosure(notice.Id); err == nil {
		t.Fatal("the SDK acknowledged the personal notice without showing it")
	}
	requireView := func(app *sdk.Sidecar, acknowledged uint32, network *sidecar.ComputeNetworkDisclosure) {
		t.Helper()
		view := safetyRouteView(t, app, notice.Id)
		if view.Version != notice.Version || view.Revision != notice.Revision || view.SinceMs != notice.SinceMs ||
			view.GraceDays != notice.GraceDays || view.Locale != text.Locale || view.Summary != text.Summary ||
			!slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) || !view.Asks ||
			view.Scope != sidecar.ComputeDisclosureScopePerson || view.Acknowledged != acknowledged ||
			view.Covered != (acknowledged == notice.Version) {
			t.Fatalf("the SDK did not show the complete listener notice with personal acknowledgment %d: %+v", acknowledged, view)
		}
		if (view.Network == nil) != (network == nil) || (network != nil && *view.Network != *network) {
			t.Fatalf("the SDK showed network listener acknowledgment %+v, want %+v", view.Network, network)
		}
	}
	requireView(laptopApp, 0, nil)
	requireView(phoneApp, 0, nil)
	if err := phoneApp.AckDisclosure(notice.Id); err != nil {
		t.Fatalf("acknowledge the listener notice on the phone: %v", err)
	}
	acks, err := laptopCore.ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	if err := acks.Await(ctx, notice.Id, notice.Version); err != nil {
		t.Fatalf("the laptop did not receive the phone's listener acknowledgment: %v", err)
	}
	if err := check.Require(ctx, notice.Id, text.Locale); err != nil {
		t.Fatalf("the listener gate did not take the personal acknowledgment: %v", err)
	}
	requireView(laptopApp, notice.Version, nil)
	requireView(phoneApp, notice.Version, nil)
	memberConfig, err := laptopCore.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	read, err := memberConfig.Read(ctx)
	if err != nil || read == nil {
		t.Fatalf("read the listener acknowledgment from the member vault: %v", err)
	}
	raw, found := read.Key("compute", "disclosures", notice.Id)
	var acknowledged uint32
	if !found || json.Unmarshal(raw, &acknowledged) != nil || acknowledged != notice.Version ||
		read.Source != sidecar.MemberHarnessConfigSourceFile || read.VaultId != vault || read.Gap != "" ||
		read.Version == 0 || read.WriterSidecarId != phoneIdentity.SidecarId {
		t.Fatalf("the laptop did not verify the phone's signed personal acknowledgment in the member vault: %+v", read)
	}

	ownerConfig := laptop.Follower().Client()
	if err := ownerConfig.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	before := ownerConfig.Pin().GetVersion()
	if err := laptopApp.AckNetworkDisclosure(notice.Id); err != nil {
		t.Fatalf("the owner acknowledges the displayed listener notice for the network: %v", err)
	}
	if err := ownerConfig.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	ackPin := ownerConfig.Pin()
	after := ackPin.GetVersion()
	if after <= before {
		t.Fatalf("the network acknowledgment did not advance the signed config from %d", before)
	}
	phoneFollower := phone.Follower()
	phoneConfig := phoneFollower.Client()
	if err := phoneConfig.CatchUp(ctx); err != nil {
		t.Fatalf("follow the owner's signed network acknowledgment: %v", err)
	}
	phoneState, err := phoneConfig.WaitFor(ctx, after)
	if err != nil || phoneState == nil {
		t.Fatalf("the phone did not verify the acknowledgment's config base: %v", err)
	}
	if _, err := phoneState.StateAt(ackPin); err != nil {
		t.Fatalf("the phone did not verify the owner's acknowledgment config pin: %v", err)
	}
	disclosures, err := phoneCore.ComputeNetworkDisclosures()
	if err != nil {
		t.Fatal(err)
	}
	// The signed base can reach the engine before its local policy reaches
	// the SDK. Wait for the entry, but do not wait past a refused entry.
	acl := phoneFollower.AclFollower()
	var network *sidecar.ComputeNetworkDisclosure
	for {
		_, changed := acl.Local()
		network, err = disclosures.Entry(ctx, notice.Id)
		if err == nil && network != nil {
			break
		}
		if err != nil && !errors.Is(err, sidecar.ErrComputePolicyUnread) {
			t.Fatalf("read the phone's signed network acknowledgment: %v", err)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the phone did not install the network acknowledgment from config %d: %v", after, ctx.Err())
		}
	}
	if !network.Taken || !network.Stands || network.InGrace ||
		network.Version != notice.Version || network.Revision != notice.Revision || network.Locale != text.Locale ||
		network.SidecarId != laptopIdentity.SidecarId || network.MemberId != laptop.MemberId ||
		network.PinVersion < before || network.PinVersion >= after || network.SignedAtMs <= 0 {
		t.Fatalf("the phone did not verify the owner's signed network acknowledgment: %+v", network)
	}
	requireView(phoneApp, notice.Version, network)
	afterRead, err := memberConfig.Read(ctx)
	if err != nil || afterRead == nil || afterRead.Version != read.Version || !bytes.Equal(afterRead.Bytes(), read.Bytes()) {
		t.Fatalf("the network acknowledgment changed the personal vault: %v", err)
	}
	t.Log("the SDK showed the complete signed listener notice, and the enrolled peers verified separate personal and network acknowledgments")
	return laptopApp, phoneApp
}

func declineSafetyModelNotice(ctx context.Context, t testing.TB, caller *directComputeCaller, view *sidecar.ComputeDisclosureView) {
	t.Helper()
	running := caller.device.Sidecar()
	record, err := running.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient()); err != nil {
		t.Fatal(err)
	}
	harness, agent := newUserDirectHarness(t, ctx, running, caller.Router, record.Writer())
	defer harness.Close()
	defer harness.UiBroker().AttachPerson(agent.Run().Id())()
	events := make(chan *sidecar.HarnessEvent, 256)
	defer agent.Subscribe(func(event *sidecar.HarnessEvent) { events <- event })()
	if err := agent.SetModel(directFixtureModel); err != nil {
		t.Fatal(err)
	}
	promptUserDirectHarness(t, ctx, agent, directFixturePrompt)
	dialog := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest)
	request := dialog.UiRequest()
	if request == nil || request.Method != sidecar.HarnessUiDisclosure ||
		request.DisclosureId != view.Id || request.DisclosureVersion != view.Version {
		t.Fatalf("the first use in the Harness did not show the model notice: %+v", request)
	}
	var screen bytes.Buffer
	renderer := sidecar.NewHarnessTerminalRenderer(&sidecar.HarnessTerminalRendererArgs{
		Out: &screen, Disclosures: caller.Disclosures.HarnessTexts("en"),
	})
	renderer.Render(ctx, dialog)
	if shown := strings.ReplaceAll(screen.String(), "\n  ", "\n"); !strings.Contains(shown, strings.TrimSpace(view.TerminalText())) {
		t.Fatalf("the terminal rendered different text from the SDK: %q", shown)
	}
	// An answer over the run's own channel can only decline: it never stands for the person's acknowledgment.
	accepted, confirmed := sidecar.HarnessDisclosureAcknowledgment, true
	for _, answer := range []*sidecar.HarnessUiResponse{
		{Id: request.Id, Acknowledged: true}, {Id: request.Id, Value: &accepted}, {Id: request.Id, Confirmed: &confirmed},
	} {
		if err := harness.UiBroker().Respond(answer); !errors.Is(err, sidecar.ErrHarnessUiAnswerRefused) {
			t.Fatalf("an answer over the run's channel to the model notice: %v", err)
		}
	}
	declined := renderer.Answer(ctx, sidecar.HarnessUiDisclosureDecline, nil)
	if declined == nil || declined.Response == nil {
		t.Fatal("the terminal did not offer Not now")
	}
	if err := harness.UiBroker().Respond(declined.Response); err != nil {
		t.Fatal(err)
	}
	choice := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
	if choice == nil || choice.Method != sidecar.HarnessUiSelect {
		t.Fatalf("the declined call did not offer a different model or exit: %+v", choice)
	}
	if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: choice.Id, Cancelled: true}); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

func safetyRoutePolicy(t testing.TB, world *directComputeWorld, version uint64, listenerNotice *sidecar.ComputePolicyDisclosure, editModel func(*sidecar.ComputePolicyDisclosure)) *computetest.FakeSignedPolicy {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(version)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	model := policy.Disclosure(directFixtureDisclosure)
	model.Locales[0].Summary = safetyModelSummary
	model.Locales[0].Exposed = []string{userDirectExposure}
	model.Locales[0].Private = []string{userDirectPrivacy}
	editModel(model)
	*policy.Disclosure(net6Disclosure) = *listenerNotice
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func publishSafetyRoutePolicy(ctx context.Context, t testing.TB, world *directComputeWorld, signed *computetest.FakeSignedPolicy, devices ...*computetest.FakePolicyDevice) {
	t.Helper()
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	for _, device := range devices {
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func safetyRouteView(t testing.TB, app *sdk.Sidecar, id string) *sidecar.ComputeDisclosureView {
	t.Helper()
	raw, err := app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	var list sidecar.ComputeDisclosureList
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == id {
			return view
		}
	}
	t.Fatalf("the app did not show %s", id)
	return nil
}
