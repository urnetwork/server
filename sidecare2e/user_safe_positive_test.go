//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	safetyNoticeFirst   = "The triage team reads the submitted report."
	safetyNoticeRevised = "The triage team reads your submitted report."
	safetyNoticeChanged = "The triage team reads and keeps your submitted report for one day."
)

// A second device signs approval of the ordinary draft displayed to the member.
// Only that approved draft reaches the fixture's support provider.
func TestE2eUserSafe1ExplicitApproval(t *testing.T) {
	runUserSafetySupport(t, func(ctx context.Context, t testing.TB, f *userSafetySupportFixture) {
		laptop := f.laptop.device
		phone := f.phone.device
		if _, err := f.world.SaveAclPolicy(ctx, f.network, laptop, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		writer := bindUserMailApprovalRecord(ctx, t, laptop, f.vault)
		phoneRecord := bindUserMailApprovalRecord(ctx, t, phone, f.vault)
		gate, err := f.world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		safetySupportView(t, f.phone.app)
		if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatal(err)
		}
		awaitUserHelp(t, ctx, "read the person's disclosure acknowledgment", func() bool {
			return f.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en") == nil
		})
		initial := sendSafetySupportReport(ctx, t, f.service, f.phone, "The sample build paused on its final step.")
		if initial.Entry != userHelpEntry {
			t.Fatalf("the provider did not open the fixture conversation: %s", initial.Entry)
		}

		session := openUserHelpMcp(t, ctx, laptop, f.laptop.client, t.TempDir())
		const draft = "The sample build displays its progress correctly after a restart."
		ref, approvalId := queueUserHelpMcp(t, ctx, session, writer, draft, nil)
		if f.service.attemptCount(ref) != 0 || f.service.messageCount() != 1 {
			t.Fatal("the agent's draft reached support before a person decided")
		}
		decideUserHelpDraft(t, ctx, f.phone.app, writer, phoneRecord, gate, phone.Sidecar(), f.vault, approvalId, draft, false)
		awaitUserHelp(t, ctx, "send the person's approved draft", func() bool {
			_ = f.laptop.client.Wake(ctx)
			return f.service.message(ref) != nil
		})
		got := f.service.message(ref)
		if f.service.messageCount() != 2 || got.Entry != userHelpEntry || got.Body.Text != draft ||
			got.Tier != sidecar.SupportTierReleased || got.Approved != sidecar.SupportApprovedPerson {
			t.Fatalf("the provider did not receive one exact draft with the person's approval: %+v", got)
		}
	})
}

// The notice is read before support sends a report. A second device's
// acknowledgment covers the first device and survives a wording revision.
func TestE2eUserSafe2NoticeReadback(t *testing.T) {
	runUserSafetySupport(t, func(ctx context.Context, t testing.TB, f *userSafetySupportFixture) {
		assertBlocked := func(text string, version uint32, summary string, reports int) {
			t.Helper()
			answer := userHelpPersonSend(t, f.laptop.app, text)
			if answer.Result != nil || answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
				t.Fatalf("the unacknowledged report did not stop: %+v", answer)
			}
			err := f.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en")
			var required *sidecar.DisclosureRequiredError
			if !errors.As(err, &required) || required.Id != sidecar.SupportDisclosureId || required.Version != version ||
				required.Summary != summary || !strings.Contains(required.Fix(), "ur disclosures ack "+sidecar.SupportDisclosureId) {
				t.Fatalf("the unattended check did not name the notice and its acknowledgment: %v", err)
			}
			if err := f.laptop.client.Wake(ctx); err != nil {
				t.Fatal(err)
			}
			if f.service.messageCount() != reports {
				t.Fatal("a report reached the provider before the notice was acknowledged")
			}
		}

		assertBlocked("The sample compiler stopped.", 1, safetyNoticeFirst, 0)
		laptopView := safetySupportView(t, f.laptop.app)
		phoneView := safetySupportView(t, f.phone.app)
		if laptopView.Version != 1 || laptopView.Covered || laptopView.Acknowledged != 0 || !laptopView.Asks ||
			laptopView.Summary != safetyNoticeFirst || phoneView.Version != laptopView.Version ||
			phoneView.Covered || phoneView.TerminalText() != laptopView.TerminalText() ||
			!slices.Equal(laptopView.Exposed, []string{"Synthetic triage team reads the selected report and keeps it 0 days."}) ||
			!slices.Equal(laptopView.Private, []string{"Other workspace data stays on your device."}) {
			t.Fatalf("the two devices did not show the same signed notice: laptop %+v, phone %+v", laptopView, phoneView)
		}
		// Closing the notice without accepting leaves the report stopped.
		assertBlocked("The sample compiler stopped.", 1, safetyNoticeFirst, 0)
		if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatalf("acknowledge the displayed notice on the phone: %v", err)
		}
		awaitUserHelp(t, ctx, "read the phone's acknowledgment on the laptop", func() bool {
			view := safetySupportView(t, f.laptop.app)
			return view.Covered && view.Acknowledged == 1 && view.Scope == sidecar.ComputeDisclosureScopePerson
		})
		sendSafetySupportReport(ctx, t, f.service, f.laptop, "The sample compiler stopped.")

		f.publishNotice(t, 2, 1, 1, safetyNoticeRevised, "0 days")
		revised := safetySupportView(t, f.laptop.app)
		if revised.Version != 1 || revised.Revision != 1 || revised.Summary != safetyNoticeRevised ||
			!revised.Covered || revised.Acknowledged != 1 {
			t.Fatalf("a wording revision did not retain the acknowledgment: %+v", revised)
		}
		sendSafetySupportReport(ctx, t, f.service, f.laptop, "The sample compiler reported a missing build identifier.")

		f.publishNotice(t, 3, 2, 0, safetyNoticeChanged, "1 day")
		assertBlocked("The sample build identifier now appears.", 2, safetyNoticeChanged, 2)
		changed := safetySupportView(t, f.phone.app)
		if changed.Version != 2 || changed.Summary != safetyNoticeChanged || changed.Covered || changed.Acknowledged != 1 {
			t.Fatalf("the changed retention fact did not require the new notice: %+v", changed)
		}
		if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatalf("acknowledge the changed notice: %v", err)
		}
		awaitUserHelp(t, ctx, "read the new acknowledgment on the laptop", func() bool {
			view := safetySupportView(t, f.laptop.app)
			return view.Covered && view.Version == 2 && view.Acknowledged == 2
		})
		sendSafetySupportReport(ctx, t, f.service, f.laptop, "The sample build identifier now appears.")
		if f.service.messageCount() != 3 {
			t.Fatalf("the fixture kept %d reports, want 3", f.service.messageCount())
		}
	})
}

type userSafetySupportDevice struct {
	device *sidecart3.T3Device
	app    *sdk.Sidecar
	client *sidecar.SupportClient
	check  *sidecar.ComputeDisclosureCheck
}

type userSafetySupportFixture struct {
	world   *World
	network *WorldNetwork
	vault   sidecar.Id
	laptop  userSafetySupportDevice
	phone   userSafetySupportDevice
	service *userHelpService
	release *computetest.FakeComputePolicy
	policy  *sidecar.ComputePolicyStore
}

func runUserSafetySupport(t *testing.T, run func(context.Context, testing.TB, *userSafetySupportFixture), setup ...func(testing.TB, *userSafetySupportFixture) func(*sidecar.SupportClientArgs)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-safety", 2, nil)
		if err != nil {
			t.Fatal(err)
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
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, vault, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatal(err)
			}
		}
		release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "user-safety-support", Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		device, err := release.NewDevice(nil)
		if err != nil {
			t.Fatal(err)
		}
		service, httpClient := openUserHelpService(t)
		f := &userSafetySupportFixture{
			world: world, network: network, vault: vault, service: service, release: release, policy: device.Store,
		}
		f.publishNotice(t, 1, 1, 0, safetyNoticeFirst, "0 days")
		var configure []func(*sidecar.SupportClientArgs)
		for _, prepare := range setup {
			configure = append(configure, prepare(t, f))
		}
		registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: f.policy})
		if err != nil {
			t.Fatal(err)
		}
		open := func(device *sidecart3.T3Device, name string) userSafetySupportDevice {
			acks, check := userHelpDisclosure(t, device, registry)
			client, _ := openUserHelpClient(t, ctx, device.Sidecar(), f.policy, check, httpClient, name, configure...)
			app := openUserHelpApp(t, ctx, device.Sidecar(), client, registry, acks, check)
			return userSafetySupportDevice{device: device, app: app, client: client, check: check}
		}
		f.laptop = open(network.Owner(), "laptop")
		f.phone = open(network.Clients[1], "phone")
		defer f.laptop.client.Close()
		defer f.phone.client.Close()
		run(ctx, t, f)
	})
}

func (f *userSafetySupportFixture) publishNotice(t testing.TB, policyVersion uint64, version, revision uint32, summary, retention string) {
	t.Helper()
	policy := f.release.NewPolicy(policyVersion)
	notice := policy.Disclosure(sidecar.SupportDisclosureId)
	notice.Version, notice.Revision, notice.GraceDays = version, revision, 0
	notice.Locales[0].Summary = summary
	notice.Locales[0].Exposed = []string{"Synthetic triage team reads the selected report and keeps it " + retention + "."}
	notice.Locales[0].Private = []string{"Other workspace data stays on your device."}
	support, err := json.Marshal(sidecar.SupportPolicyLine{
		Host: userHelpHost,
		Subprocessors: []*sidecar.SupportSubprocessor{
			{Name: "Synthetic triage team", Purpose: "review sample reports", Retention: retention, Hosts: []string{"model.example.com"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy.Support = support
	signed, err := f.release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if verified, err := f.policy.Offer(signed.Document, signed.Signature); err != nil || verified.Version != policyVersion {
		t.Fatalf("install verified policy %d: %v", policyVersion, err)
	}
}

func safetySupportView(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeDisclosureView {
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
		if view.Id == sidecar.SupportDisclosureId {
			return view
		}
	}
	t.Fatal("the app did not list the support disclosure")
	return nil
}

func sendSafetySupportReport(ctx context.Context, t testing.TB, service *userHelpService, device userSafetySupportDevice, text string) *userHelpPost {
	t.Helper()
	answer := userHelpPersonSend(t, device.app, text)
	if answer.Result == nil || answer.Result.Outcome != sidecar.SupportOutcomeQueued || answer.Result.ClientRef == "" {
		t.Fatalf("the acknowledged report did not queue: %+v", answer)
	}
	ref := answer.Result.ClientRef
	awaitUserHelp(t, ctx, "send the acknowledged report to the fixture", func() bool {
		_ = device.client.Wake(ctx)
		return service.message(ref) != nil
	})
	post := service.message(ref)
	if post.Body.Text != text || !post.Body.Sender.Person || post.Tier != sidecar.SupportTierHuman {
		t.Fatalf("the fixture did not receive the person's report: %+v", post)
	}
	return post
}
