//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	safe2TerminalGoogleNotice    = "connect:google"
	safe2TerminalMicrosoftNotice = "connect:microsoft"
	safe2TerminalConsentPrompt   = `type "I understand" to acknowledge it, or anything else for Not now: `
)

// The stock terminal can acknowledge only the version it displayed. The
// public connector definitions here are signed metadata in a private fixture.
func TestE2eUserSafe2TerminalStaleConnectorConsent(t *testing.T) {
	requireUserSdkFixture(t)
	services, definitions, original := readSafetyPublicConnectorFixtures(t)
	if len(original) != 2 || original[0].Id != safe2TerminalGoogleNotice || original[0].Version != 1 ||
		original[0].English() == nil || original[1].Id != safe2TerminalMicrosoftNotice || original[1].Version != 1 || original[1].English() == nil {
		t.Fatal("the fixture requires the authored Google and Microsoft version 1 disclosures")
	}
	executable := buildUserGatewayUr(t)

	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, vault := addSafetyDisclosurePair(ctx, t, world, "dana-terminal-connector-consent")
		laptop := newSafe2TerminalConsentDevice(ctx, t, world, executable, "laptop", network.Owner().Sidecar(), vault)
		phone := newSafe2TerminalConsentDevice(ctx, t, world, executable, "phone", network.Clients[1].Sidecar(), vault)
		devices := []*safe2TerminalConsentDevice{laptop, phone}

		publish := func(policyVersion uint64, notices []*sidecar.ComputePolicyDisclosure) {
			t.Helper()
			policy := world.fakePolicy.NewPolicy(policyVersion)
			policy.Services, policy.Disclosures = services, notices
			signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
			if err != nil {
				t.Fatal(err)
			}
			publishSafetyRoutePolicy(ctx, t, world, signed, laptop.policy, phone.policy)
			for _, device := range devices {
				verified := device.policy.Store.Newest()
				if verified == nil || verified.Version != signed.Version || !bytes.Equal(verified.Document(), signed.Document) ||
					!bytes.Equal(verified.Signature(), signed.Signature) {
					t.Fatalf("%s did not verify the current signed connector release", device.name)
				}
				current, err := device.services.ServiceDefinitions()
				if err != nil || current == nil || current.PolicyVersion != signed.Version || len(current.List()) != len(definitions) {
					t.Fatalf("%s did not read the verified connector definitions: %v", device.name, err)
				}
				for index, definition := range definitions {
					if !reflect.DeepEqual(current.Get(definition.Id), definition) ||
						!reflect.DeepEqual(verified.Disclosure(definition.Disclosure), notices[index]) {
						t.Fatalf("%s did not verify the signed notice linked to %s", device.name, definition.Id)
					}
				}
			}
		}

		basePolicy := world.policy.Version + 1
		publish(basePolicy, original)
		before := laptop.readVault(ctx, t, vault)
		requireUnchanged := func(policyVersion uint64, notices []*sidecar.ComputePolicyDisclosure) {
			t.Helper()
			for _, device := range devices {
				raw, err := device.app.Disclosures()
				if err != nil {
					t.Fatalf("read the %s's disclosure settings: %v", device.name, err)
				}
				requireSafetyPublicConnectorNotices(t, device.name+" SDK", []byte(raw), policyVersion, notices)
				after := device.readVault(ctx, t, vault)
				_, google := after.config.Key("compute", "disclosures", safe2TerminalGoogleNotice)
				_, microsoft := after.config.Key("compute", "disclosures", safe2TerminalMicrosoftNotice)
				if google || microsoft || after.config.Source != before.config.Source || after.config.Version != before.config.Version ||
					after.config.WriterSidecarId != before.config.WriterSidecarId || !bytes.Equal(after.config.Bytes(), before.config.Bytes()) ||
					!reflect.DeepEqual(after.history, before.history) {
					t.Fatalf("%s did not see the unchanged signed vault predecessor with both acknowledgments absent", device.name)
				}
			}
			requireUserDirectCalls(t, world, 0)
		}
		requireUnchanged(basePolicy, original)
		originalText := safe2TerminalNotice(t, laptop, 1)

		updated := *original[0]
		updated.Version, updated.Revision, updated.GraceDays = 2, 0, 0
		updated.SinceMs = world.clock.Now().UnixMilli()
		english := *original[0].English()
		english.Exposed = append(slices.Clone(english.Exposed), "The fixture connector also receives the selected synthetic workspace label.")
		updated.Locales = []*sidecar.ComputePolicyDisclosureText{&english}
		current := []*sidecar.ComputePolicyDisclosure{&updated, original[1]}
		output, diagnostic, err := laptop.answer(ctx, t, originalText, sidecar.HarnessDisclosureAcknowledgment, func() {
			publish(basePolicy+1, current)
			requireUnchanged(basePolicy+1, current)
			t.Log("SAFE-2 saw the complete Google version 1 terminal prompt, then both devices verified the signed version 2 fact before confirmation.")
		})
		changed := sidecar.ComputeDisclosureCodeChanged + ": connect:google changed while it was shown, so nothing was recorded; run ur disclosures ack connect:google again"
		if err == nil || len(output) != 0 || !strings.Contains(diagnostic, changed) {
			t.Fatalf("the stale terminal confirmation did not produce the typed disclosure_changed refusal: stdout %q (%v), stderr %q", output, err, diagnostic)
		}
		requireUnchanged(basePolicy+1, current)
		t.Log("SAFE-2 stale confirmation returned disclosure_changed and both devices verified unchanged signed vault history with both acknowledgments absent.")

		currentText := safe2TerminalNotice(t, laptop, 2)
		output, diagnostic, err = laptop.answer(ctx, t, currentText, sidecar.HarnessUiDisclosureDecline, func() {
			requireUnchanged(basePolicy+1, current)
		})
		if err == nil || len(output) != 0 || !strings.Contains(diagnostic, "not acknowledged: nothing was recorded") {
			t.Fatalf("the refreshed terminal's decline did not leave consent unrecorded: stdout %q (%v), stderr %q", output, err, diagnostic)
		}
		requireUnchanged(basePolicy+1, current)
		t.Log("SAFE-2 displayed the exact signed Google version 2 text and Not now left both acknowledgments absent on both devices.")

		output, diagnostic, err = phone.answer(ctx, t, safe2TerminalNotice(t, phone, 2), sidecar.HarnessDisclosureAcknowledgment, func() {
			requireUnchanged(basePolicy+1, current)
		})
		if err != nil || strings.TrimSpace(string(output)) != "acknowledged connect:google version 2" {
			t.Fatalf("the second device did not acknowledge the current terminal disclosure: stdout %q (%v), stderr %q", output, err, diagnostic)
		}
		awaitUserHelp(t, ctx, "read the phone's signed Google version 2 acknowledgment on the laptop", func() bool {
			view := safetyRouteView(t, laptop.app, safe2TerminalGoogleNotice)
			return view.Version == 2 && view.Covered && view.Acknowledged == 2
		})
		var predecessor []*sidecar.EvsHistoryVersion
		if before.history != nil {
			predecessor = before.history.Versions
		}
		var accepted *safe2TerminalVaultRead
		for _, device := range devices {
			google := safetyRouteView(t, device.app, safe2TerminalGoogleNotice)
			microsoft := safetyRouteView(t, device.app, safe2TerminalMicrosoftNotice)
			if google.Version != 2 || google.Acknowledged != 2 || !google.Covered || google.Scope != sidecar.ComputeDisclosureScopePerson ||
				google.Network != nil || microsoft.Version != 1 || microsoft.Acknowledged != 0 || microsoft.Covered {
				t.Fatalf("%s did not show personal Google version 2 consent and unacknowledged Microsoft version 1", device.name)
			}
			read := device.readVault(ctx, t, vault)
			raw, found := read.config.Key("compute", "disclosures", safe2TerminalGoogleNotice)
			_, other := read.config.Key("compute", "disclosures", safe2TerminalMicrosoftNotice)
			var version uint32
			if !found || json.Unmarshal(raw, &version) != nil || version != 2 || other || read.config.Source != sidecar.MemberHarnessConfigSourceFile ||
				read.config.Version <= before.config.Version || read.config.WriterSidecarId != phone.core.Identity().SidecarId ||
				read.history == nil || read.history.Versions[0].ClientId != phone.core.Identity().ClientId {
				t.Fatalf("%s did not verify a single signed version 2 acknowledgment from the phone", device.name)
			}
			if (before.history == nil || before.config.Source == sidecar.MemberHarnessConfigSourceMissing) && !read.history.Versions[0].Created {
				t.Fatalf("%s did not verify the phone created the signed config file", device.name)
			}
			if !slices.EqualFunc(read.history.Versions[1:], predecessor, func(got, want *sidecar.EvsHistoryVersion) bool {
				return reflect.DeepEqual(got, want)
			}) {
				t.Fatalf("%s did not verify that the phone's consent preserved the preceding signed history", device.name)
			}
			if accepted != nil && (!bytes.Equal(accepted.config.Bytes(), read.config.Bytes()) || !reflect.DeepEqual(accepted.history, read.history)) {
				t.Fatal("the two devices did not verify the same signed consent bytes and history")
			}
			accepted = read
		}
		requireUserDirectCalls(t, world, 0)
		t.Log("SAFE-2 both devices verified the phone's one signed Google version 2 acknowledgment and Microsoft stayed unacknowledged. The fixture observed zero inference calls, authorizations and signatures.")
	})
}

type safe2TerminalConsentDevice struct {
	name     string
	core     *sidecar.Sidecar
	policy   *computetest.FakePolicyDevice
	services sidecar.ServiceDefinitionSource
	app      *sdk.Sidecar
	cli      *userGatewayCli
	config   *sidecar.MemberHarnessConfig
	repo     *sidecar.EvsRepo
}

func newSafe2TerminalConsentDevice(ctx context.Context, t testing.TB, world *directComputeWorld, executable, name string,
	core *sidecar.Sidecar, vault sidecar.Id) *safe2TerminalConsentDevice {
	t.Helper()
	policy, infer := installUserModelRunnerPolicy(t, ctx, world, core, world.apiClient(), nil, world.clock)
	services, err := core.ServiceDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	app := net6SdkApp(t, ctx, core, sidecar.DaemonComputeDisclosureMethods(nil))
	app.SetDisclosureLocale("en-US")
	cli := newUserGatewayCli(t, ctx, executable, core, infer.Router)
	cli.env = append(cli.env, "LC_ALL=en_US.UTF-8")
	config, err := core.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	return &safe2TerminalConsentDevice{name: name, core: core, policy: policy, services: services, app: app, cli: cli,
		config: config, repo: core.EvsClient().Repo(vault)}
}

type safe2TerminalVaultRead struct {
	config  *sidecar.MemberHarnessConfigRead
	history *sidecar.EvsHistory
}

// The member reader verifies the authorized config bytes. A fresh signed EVS
// history read also observes an unexpected write the config reader might skip.
func (device *safe2TerminalConsentDevice) readVault(ctx context.Context, t testing.TB, vault sidecar.Id) *safe2TerminalVaultRead {
	t.Helper()
	read, err := device.config.Read(ctx)
	if err != nil || read == nil || read.VaultId != vault || read.Gap != "" || len(read.PassedOver) != 0 ||
		(read.Source != sidecar.MemberHarnessConfigSourceFile && read.Source != sidecar.MemberHarnessConfigSourceMissing) {
		t.Fatalf("%s could not verify the member vault config: %v", device.name, err)
	}
	history, err := device.repo.History(ctx, &sidecar.EvsReadArgs{Path: sidecar.MemberHarnessConfigPath, Fresh: true})
	if errors.Is(err, sidecar.ErrEvsPathAbsent) {
		if read.Source != sidecar.MemberHarnessConfigSourceMissing || read.Version != 0 || len(read.Bytes()) != 0 {
			t.Fatalf("%s read an absent signed path with a nonempty config predecessor", device.name)
		}
		return &safe2TerminalVaultRead{config: read}
	}
	if err != nil || history == nil || !history.Whole || len(history.Versions) == 0 {
		t.Fatalf("%s could not verify the signed config path history: %v", device.name, err)
	}
	newest := history.Versions[0]
	if newest.Version != read.Version || newest.SignerSidecarId != read.WriterSidecarId || newest.Ignored ||
		newest.Removed != (read.Source == sidecar.MemberHarnessConfigSourceMissing) || newest.PushId == (sidecar.Id{}) {
		t.Fatalf("%s's verified config does not match the newest signed state", device.name)
	}
	return &safe2TerminalVaultRead{config: read, history: history}
}

func safe2TerminalNotice(t testing.TB, device *safe2TerminalConsentDevice, version uint32) string {
	t.Helper()
	view := safetyRouteView(t, device.app, safe2TerminalGoogleNotice)
	if view.Version != version || view.Acknowledged != 0 || view.Covered || view.Scope != sidecar.ComputeDisclosureScopePerson || view.Network != nil {
		t.Fatalf("%s must show the unacknowledged personal Google disclosure version %d", device.name, version)
	}
	lines := strings.Split(strings.TrimRight(view.TerminalText(), "\n"), "\n")
	for i := range lines {
		lines[i] = sidecar.HarnessSanitizeLine(lines[i])
	}
	return strings.Join(lines, "\n")
}

func (device *safe2TerminalConsentDevice) answer(ctx context.Context, t testing.TB, text, answer string, beforeAnswer func()) ([]byte, string, error) {
	t.Helper()
	command := device.cli.command(ctx, device.cli.executable, "disclosures", "ack", safe2TerminalGoogleNotice)
	var diagnostic bytes.Buffer
	command.Stderr = &diagnostic
	output, err := answerUserCliPrompt(t, command, text, safe2TerminalConsentPrompt, answer, beforeAnswer)
	return output, diagnostic.String(), err
}
