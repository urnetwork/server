//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GPLAN-1 to GPLAN-5: Dana's Google AI plan, run by the Antigravity on a computer of hers. No device can reach another's
// Antigravity in this build, so the cases themselves don't run. What a person meets today does: the plan's whole
// disclosure, the refusal behind it on each of her devices, and the gateway that never offers the plan. An Antigravity
// is installed on her laptop all the while, and nothing starts it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The laptop's `agy` is this binary, started again by the script that installs it.
func init() { computetest.RunFakeAntigravity() }

// What stands between GPLAN-1 to GPLAN-5 and a run, whatever else each needs.
const userGplanLinkMissing = "requires the authenticated session link of a managed Google plan (DESIGN-COMPUTE 46.7 to 46.9), which belongs to the " +
	"attached-session host: no production type implements sidecar.GooglePlanLink or GooglePlanManagement, nothing calls " +
	"InstallGooglePlanLink, NewGooglePlanMachine, NewGooglePlanDesktop or RunGooglePlanTask, no release has a GooglePlanCodec, and " +
	"googlePlanReleaseEnabled stays false for owner items 13 and 14"

const (
	userGplanModel    = "google-gemini-4-carbon-high"
	userGplanQuestion = "Connect your Google AI plan on this machine?"
)

// GPLAN-1 signs in on the laptop and runs a task there from the phone.
func TestE2eUserGplan1(t *testing.T) {
	t.Skip("GPLAN-1 " + userGplanLinkMissing + ". Its run also requires an ur mcp that takes the --run its session names")
}

// GPLAN-2's thirty agent runs and the prompts Antigravity was sent. TestE2eUserGplan2Gateway holds its first two steps.
func TestE2eUserGplan2(t *testing.T) {
	t.Skip("GPLAN-2 " + userGplanLinkMissing + ". Its thirty runs also require harness_run to reach the plan's machine")
}

// GPLAN-3 answers Antigravity's own permission prompts from the phone.
func TestE2eUserGplan3(t *testing.T) {
	t.Skip("GPLAN-3 " + userGplanLinkMissing + ". Its prompts also require a card for them on the asking device and in Needs you")
}

// GPLAN-4 spends the plan's window and carries on elsewhere.
func TestE2eUserGplan4(t *testing.T) {
	t.Skip("GPLAN-4 " + userGplanLinkMissing + ". Its limit also requires the card that moves a stopped run to another model")
}

// GPLAN-5 runs the plan in Sam's agents' enclave.
func TestE2eUserGplan5(t *testing.T) {
	t.Skip("GPLAN-5 " + userGplanLinkMissing + ". Its enclave also requires the plan's own container: the only production " +
		"sidecar.GooglePlanRuntime is the desktop's, which refuses InstallPlanContainer and DeletePlanContainer (46.12)")
}

// The laptop's Antigravity, where a shell finds it, and the Google it would call.
type userGplanLaptop struct {
	antigravity *computetest.FakeAntigravity
	watch       *computetest.FakeAntigravityWatch
	google      *computetest.FakeAntigravityGoogle
}

// Installs Antigravity on Dana's laptop. She has not signed in to it.
func installUserGplanAntigravity(t testing.TB, cli *userGatewayCli) *userGplanLaptop {
	t.Helper()
	google, err := computetest.NewFakeAntigravityGoogle("gplan " + os.Getenv(worldBurstSeedEnv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(google.Close)
	antigravity, err := computetest.NewFakeAntigravity(&computetest.FakeAntigravityArgs{Directory: t.TempDir(), Google: google})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(antigravity.Close)
	if err := os.Symlink(antigravity.Binary(), filepath.Join(filepath.Dir(cli.executable), "agy")); err != nil {
		t.Fatal(err)
	}
	// the laptop's daemon is this process, so it would find her Antigravity here
	t.Setenv("PATH", filepath.Dir(antigravity.Binary())+string(os.PathListSeparator)+os.Getenv("PATH"))
	watch, err := antigravity.Watch()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watch.Close() })
	return &userGplanLaptop{antigravity: antigravity, watch: watch, google: google}
}

// Nothing started Antigravity, opened its settings or called Google. Call it last, once.
func (self *userGplanLaptop) checkUntouched(t testing.TB) {
	t.Helper()
	starts, err := self.antigravity.Starts()
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 0 || self.antigravity.SignedIn() {
		t.Errorf("Antigravity was started as %+v, signed in %t", starts, self.antigravity.SignedIn())
	}
	if err := self.watch.Check(); err != nil {
		t.Error(err)
	}
	if requests := self.google.Requests(); len(requests) != 0 {
		t.Errorf("Google was sent %+v", requests)
	}

	// each would have shown: the agy this process finds, and a look into its settings
	version := exec.CommandContext(t.Context(), "agy", "--version")
	version.Env = append(os.Environ(), "HOME="+self.antigravity.Home())
	if output, err := version.CombinedOutput(); err != nil {
		t.Fatalf("agy --version: %v\n%s", err, output)
	}
	if starts, err := self.antigravity.Starts(); err != nil || len(starts) != 1 {
		t.Fatalf("one start of agy was recorded as %+v, %v", starts, err)
	}
	if _, err := os.ReadDir(self.antigravity.SettingsFolder()); err != nil {
		t.Fatal(err)
	}
	if self.watch.Check() == nil {
		t.Fatal("the watch missed a look into Antigravity's settings")
	}
}

// The plan's disclosure as a release signs it.
func readUserGplanDisclosure(t *testing.T) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	disclosures := readSafetyDisclosures(t)
	index := slices.IndexFunc(disclosures, func(entry *sidecar.ComputePolicyDisclosure) bool { return entry.Id == sidecar.GooglePlanSession })
	if index < 0 {
		t.Fatalf("no authored disclosure %s", sidecar.GooglePlanSession)
	}
	return disclosures[index]
}

// Signs the next policy with the Google plan on and its disclosure, beside the plans it already carries.
func publishUserGplanPolicy(t testing.TB, world *directComputeWorld, disclosure *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	policy := *world.policy.Policy
	policy.Version++
	entry := *disclosure
	entry.SinceMs = policy.Disclosures[0].SinceMs
	policy.Disclosures = slices.Concat(policy.Disclosures, []*sidecar.ComputePolicyDisclosure{&entry})
	lines := []map[string]any{}
	if err := json.Unmarshal(policy.Plans, &lines); err != nil {
		t.Fatal(err)
	}
	lines = append(lines, map[string]any{"id": sidecar.PlanIdGoogle, "name": "Google AI", "on": true, "runtime": "agy",
		"least_version": computetest.FakeAntigravityLeast, "text": sidecar.GooglePlanSession})
	raw, err := json.Marshal(lines)
	if err != nil {
		t.Fatal(err)
	}
	if definitions, err := sidecar.ParsePlanDefinitions(raw, policy.Version, nil); err != nil || definitions.Get(sidecar.PlanIdGoogle) == nil {
		t.Fatalf("the policy's Google plan: %v", err)
	}
	policy.Plans = raw
	publishUserPlanPolicy(t, world, &policy)
}

// How one of Dana's apps shows the plan's disclosure.
func readUserGplanShown(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeDisclosureView {
	t.Helper()
	answer, err := app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	var list sidecar.ComputeDisclosureList
	if err := json.Unmarshal([]byte(answer), &list); err != nil {
		t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == sidecar.GooglePlanSession {
			return view
		}
	}
	t.Fatalf("the app shows no %s: %s", sidecar.GooglePlanSession, answer)
	return nil
}

// No list on this device names the plan's models, and no plan is connected.
func checkUserGplanUnlisted(t testing.TB, name string, app *sdk.Sidecar) {
	t.Helper()
	answer, err := app.Models().Catalog()
	if err != nil {
		t.Fatalf("%s's models: %v", name, err)
	}
	var listing sidecar.InferModelsListing
	if err := json.Unmarshal([]byte(answer), &listing); err != nil {
		t.Fatalf("%s's models: %v", name, err)
	}
	if len(listing.Entries) == 0 {
		t.Errorf("%s lists no model at all", name)
	}
	for _, entry := range listing.Entries {
		if entry.Provider == sidecar.PlanIdGoogle || entry.ManagedHost != "" {
			t.Errorf("%s lists %s, %q on %q", name, entry.Name, entry.PlanName, entry.ManagedHost)
		}
	}
	plans, err := app.Plans().List()
	if err != nil {
		t.Fatalf("%s's plans: %v", name, err)
	}
	var views []*sidecar.PlanView
	if err := json.Unmarshal([]byte(plans), &views); err != nil {
		t.Fatalf("%s's plans: %v", name, err)
	}
	if len(views) != 0 {
		t.Errorf("%s shows the plans %s", name, plans)
	}
}

// GPLAN-1's first step as far as this build goes. Dana reads the plan's whole disclosure before anything else, on her
// laptop's terminal, and may say Not now. Once she acknowledged it, Connect is refused with the reason on every device,
// and neither her Antigravity nor Google hears of any of it.
func TestE2eUserGplan1Disclosure(t *testing.T) {
	stock := newUserVariantRun(t, "GPLAN-1", "default")
	closing := closeUserGplan(t, "GPLAN-1", "an acknowledgment is signed by its push to Dana's vault, which both of her devices then read")
	closing.leaveOut("an acknowledgment is one version of one text, which the case reads on both devices after each answer", sidecartest.CaseCheckOnce)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana reads a public text and answers it"
	requireUserSdkFixture(t)
	disclosure := readUserGplanDisclosure(t)
	executable := buildUserGatewayUr(t)
	runUserGatePlanCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		publishUserGplanPolicy(t, world, disclosure)
		publishUserGateCatalog(t, ctx, world)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-google", nil)
		laptop := installUserGplanAntigravity(t, desk.cli)
		desk.attachRouter(desk.phone, nil)
		phoneApp := net6SdkApp(t, ctx, desk.phone.device.Sidecar(), slices.Concat(userPlanMethods(ctx), sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})))
		apps := map[string]*sdk.Sidecar{"the laptop": desk.app, "the phone": phoneApp}

		for _, app := range apps {
			hearCaseApp(t, app)
		}

		text := disclosure.English()
		for name, app := range apps {
			view := readUserGplanShown(t, app)
			if view.Version != disclosure.Version || view.Acknowledged != 0 || !view.Asks || view.Label != sidecar.ComputeLabelNone ||
				view.Summary != text.Summary || !slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) {
				t.Fatalf("%s shows the unread disclosure as %+v", name, view)
			}
			checkUserGplanUnlisted(t, name, app)
		}

		// 1. The terminal shows every line before it asks. Not now leaves everything as it was.
		read := func(answers ...userFlAnswer) *userFlTerminal {
			t.Helper()
			return desk.cli.converse(ctx, answers, "plan", "connect", "google")
		}
		reading := userFlAnswer{question: "plan:google · version 1", until: "or anything else for Not now: ", reply: "not now"}
		declined := read(reading)
		if declined.err == nil || strings.Contains(declined.output, userGplanQuestion) {
			t.Fatalf("Not now went on to connect: %v\n%s", declined.err, declined.output)
		}
		showUserBotOutput(closing, irevDesktop, "ur plan connect google, then Not now", declined.output, text.Summary, sidecar.HarnessDisclosureAcknowledgment)
		shown, _, asked := strings.Cut(declined.output, "type \""+sidecar.HarnessDisclosureAcknowledgment+"\"")
		for _, line := range slices.Concat([]string{text.Summary}, text.Exposed, text.Private) {
			if !asked || !strings.Contains(shown, line) {
				t.Errorf("the terminal asked before it showed %q", line)
			}
		}
		if view := readUserGplanShown(t, desk.app); view.Acknowledged != 0 {
			t.Fatalf("Not now acknowledged version %d", view.Acknowledged)
		}

		// 2. Acknowledged, the terminal asks once more, and the connection is refused with its reason.
		// A chaos run loses evs's answer to the push that signs what she acknowledged.
		disturbed := desk.losePush(stock, 1)
		reading.reply = sidecar.HarnessDisclosureAcknowledgment
		refused := read(reading, userFlAnswer{question: userGplanQuestion, reply: "y"})
		if refused.err == nil || !strings.Contains(refused.output, sidecar.ErrPlanSigninDark.Error()) {
			t.Fatalf("ur plan connect google ended with %v\n%s", refused.err, refused.output)
		}
		showUserBotOutput(closing, irevDesktop, "ur plan connect google, acknowledged", refused.output, userGplanQuestion, sidecar.ErrPlanSigninDark.Error())
		if view := desk.disclosure(sidecar.GooglePlanSession); view.Acknowledged != disclosure.Version {
			t.Fatalf("the laptop reads the acknowledged disclosure as %+v", view)
		}
		awaitPassiveVaultT3(t, ctx, "the phone to show what Dana acknowledged on her laptop", func(context.Context) (bool, error) {
			return readUserGplanShown(t, phoneApp).Acknowledged == disclosure.Version, nil
		})
		disturbed()
		sayUserReview(irevPhone, "the text she acknowledged on her laptop", readUserGplanShown(t, phoneApp).TerminalText(), text.Summary)

		// 3. Every control of the plan's machines gives that one reason, in the app and from the phone.
		machine := desk.laptop.device.Sidecar().Identity().SidecarId.String()
		const code = "4/fixture-code-nobody-issued"
		for name, app := range apps {
			plans := app.Plans()
			_, listed := plans.Machines()
			for action, err := range map[string]error{
				"list machines": listed, "Connect": plans.Connect(sidecar.PlanIdGoogle, machine), "send a code": plans.SendCode(sidecar.PlanIdGoogle, machine, code),
				"Set up": plans.SetupMachine(sidecar.PlanIdGoogle, machine), "turn the sandbox off": plans.SetMachineSandbox(sidecar.PlanIdGoogle, machine, false),
				"Disconnect": plans.DisconnectMachine(sidecar.PlanIdGoogle, machine),
			} {
				if !errors.Is(err, sidecar.ErrPlanSigninDark) {
					t.Errorf("%s on %s: %v, want %v", action, name, err, sidecar.ErrPlanSigninDark)
				}
			}
			checkUserGplanUnlisted(t, name, app)
		}
		for _, args := range [][]string{{"plan", "ls"}, {"models", "--all"}} {
			if output, err := desk.ur(args...); err != nil || strings.Contains(output, "Google AI") || strings.Contains(output, "google-") {
				t.Errorf("ur %v: %v\n%s", args, err, output)
			}
		}

		// Nothing ran, nothing was charged and nobody but Dana's devices heard of it.
		laptop.checkUntouched(t)
		requireUserDirectCalls(t, world, 0)
		desk.checkLedger(0, 0)
		if findings := world.serviceLog.Scan(); len(findings) != 0 {
			t.Errorf("URnetwork's logs hold %v", findings)
		}
		closing.finish(ctx, t)
	})
	stock.Complete()
}

// What Codex asks the plan's model, a call that is never let through.
const userGplanCodexAsks = "Just the next token."

// GPLAN-2's first two steps. Codex goes through the gateway and is never offered the plan's models or let call one, and
// no switch turns that on: the terminal, the app and the phone each give Google's terms as the reason.
func TestE2eUserGplan2Gateway(t *testing.T) {
	stock := newUserVariantRun(t, "GPLAN-2", "default")
	closing := closeUserGplan(t, "GPLAN-2", "every switch is refused before it signs anything")
	closing.leaveOut("the case reads after each refusal that Codex's grant holds no plan", sidecartest.CaseCheckOnce)
	requireUserSdkFixture(t)
	disclosure := readUserGplanDisclosure(t)
	executable := buildUserGatewayUr(t)
	runUserGatePlanCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		publishUserGplanPolicy(t, world, disclosure)
		publishUserGateCatalog(t, ctx, world)
		// a chaos run loses the broker's answer to a catalog that names the plan's models, and Codex is still offered none
		disturbed := stock.Disturb(t, world.World, 0, 1, userLostCatalog())
		desk := newUserGateDesk(t, ctx, world, executable, "dana-google-codex", nil)
		laptop := installUserGplanAntigravity(t, desk.cli)
		phone := desk.phone.device.Sidecar()
		phoneApp := net6SdkApp(t, ctx, phone, userPlanMethods(ctx))

		hearCaseApp(t, desk.app)
		hearCaseApp(t, phoneApp)

		desk.setModels("codex", userGateLocalModel, "model")
		desk.cli.confirm(t, ctx, "write these changes", "install", "codex")
		desk.installGateway("codex")
		codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		closed := func(when string) {
			t.Helper()
			models := codex.models()
			if len(models) == 0 || slices.ContainsFunc(models, func(name string) bool { return strings.HasPrefix(name, "google-") || strings.Contains(name, "gemini") }) {
				t.Errorf("Codex is offered %v %s", models, when)
			}
			request := &userGateResponse{model: userGplanModel, prompt: userGplanCodexAsks}
			codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}).refused(t, http.StatusForbidden, string(sidecar.InferErrorModelRefused))
			if plans := desk.grant("codex").Grant.Plans; len(plans) != 0 {
				t.Errorf("Codex's grant holds the plans %v %s", plans, when)
			}
		}
		closed("before anyone asked for it")
		disturbed()

		// Dana's terminal refuses each switch without a question, for every harness.
		terms := sidecar.ErrGooglePlanGateway.Error()
		if !strings.Contains(terms, "Google's terms") {
			t.Fatalf("the refusal reads %q", terms)
		}
		for _, harness := range []string{"codex", "claude"} {
			for _, state := range []string{"on", "off"} {
				ended := desk.cli.converse(ctx, nil, "plan", "gateway", "google", "--harness="+harness, state)
				if ended.err == nil || !strings.Contains(ended.output, terms) || strings.Contains(ended.output, "[y/N]") {
					t.Errorf("ur plan gateway google --harness=%s %s: %v\n%s", harness, state, ended.err, ended.output)
				}
				showUserBotOutput(closing, irevDesktop, "ur plan gateway google --harness="+harness+" "+state, ended.output, terms)
			}
		}
		for name, app := range map[string]*sdk.Sidecar{"the laptop": desk.app, "the phone": phoneApp} {
			if warning := app.Plans().GatewayWarning(sidecar.PlanIdGoogle, "codex"); warning != "" {
				t.Errorf("%s offers the switch with %q", name, warning)
			}
			if err := app.Plans().SetGateway(sidecar.PlanIdGoogle, "codex", true); !errors.Is(err, sidecar.ErrGooglePlanGateway) {
				t.Errorf("%s's switch answered %v", name, err)
			} else {
				showUserBotOutput(closing, map[string]string{"the laptop": irevDesktop, "the phone": irevPhone}[name], "the plan's switch for Codex", err.Error(), terms)
			}
		}
		// a program that skips the screens meets the same refusal in the core
		for name, core := range map[string]*sidecar.Sidecar{"the laptop": desk.laptop.device.Sidecar(), "the phone": phone} {
			if err := core.SetPlanGateway(ctx, sidecar.SidecarActConfirmed, &sidecar.DaemonPlanGatewayParams{Plan: sidecar.PlanIdGoogle, Harness: "codex", On: true}); err == nil {
				t.Errorf("%s's core turned the plan on for Codex", name)
			}
		}
		closed("after each switch was tried")

		laptop.checkUntouched(t)
		requireUserDirectCalls(t, world, 0)
		desk.checkLedger(0, 0)
		const asks = "what Codex asks"
		closing.settings.Privacy.UnshownKindReasons[asks] = "the gateway refuses the call, and no screen shows what a refused call said"
		closing.Plant(closing.currentCapture(), asks, userGplanCodexAsks)
		closing.finish(ctx, t)
	})
	stock.Complete()
}
