//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// This SAFE-2 companion exercises disclosure settings on two enrolled devices of one member.
func TestE2eUserSafe2DisclosureChangedIndicator(t *testing.T) {
	requireUserSdkFixture(t)
	runSafetyDisclosureWorld(t, checkSafetyDisclosureChangedIndicator)
}

func checkSafetyDisclosureChangedIndicator(ctx context.Context, t testing.TB, world *directComputeWorld) {
	t.Helper()
	const id = sidecar.ServiceCustomDisclosure

	network, vault := addSafetyDisclosurePair(ctx, t, world, "dana-disclosure-changed")
	laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
	laptopPolicy, _ := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, world.clock)
	phonePolicy, _ := installUserModelRunnerPolicy(t, ctx, world, phone, world.apiClient(), nil, world.clock)
	laptopApp := net6SdkApp(t, ctx, laptop, sidecar.DaemonComputeDisclosureMethods(nil))
	phoneApp := net6SdkApp(t, ctx, phone, sidecar.DaemonComputeDisclosureMethods(nil))

	type disclosureRelease struct {
		policyVersion uint64
		version       uint32
		revision      uint32
		text          sidecar.ComputePolicyDisclosureText
	}
	original := disclosureRelease{
		policyVersion: 2,
		version:       2,
		text: sidecar.ComputePolicyDisclosureText{
			Locale:  "en",
			Summary: "Your connected service reads the account fields you select.",
			Exposed: []string{"The service receives the account fields you select."},
			Private: []string{"Files you do not share stay private."},
		},
	}
	wording := original
	wording.policyVersion, wording.revision = 3, 1
	wording.text.Summary = "The service you connect reads the account fields you select."
	facts := wording
	facts.policyVersion, facts.version, facts.revision = 4, 3, 0
	facts.text.Exposed = append(slices.Clone(wording.text.Exposed), "The service also receives your account email address.")

	publish := func(release disclosureRelease) {
		t.Helper()
		policy := world.fakePolicy.NewPolicy(release.policyVersion)
		policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
		disclosure := policy.Disclosure(id)
		disclosure.Version, disclosure.Revision, disclosure.GraceDays = release.version, release.revision, 0
		disclosure.Locales = []*sidecar.ComputePolicyDisclosureText{&release.text}
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, phonePolicy)
	}
	requireNotice := func(app *sdk.Sidecar, release disclosureRelease, acknowledged uint32, changed bool) {
		t.Helper()
		raw, err := app.Disclosures()
		if err != nil {
			t.Fatal(err)
		}
		var list sidecar.ComputeDisclosureList
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatal(err)
		}
		if list.PolicyVersion != release.policyVersion || list.Unavailable != "" {
			t.Fatalf("the app should show verified policy %d, got policy %d with status %q",
				release.policyVersion, list.PolicyVersion, list.Unavailable)
		}
		for _, view := range list.Disclosures {
			if view.Id != id {
				continue
			}
			if view.Version != release.version || view.Revision != release.revision || view.GraceDays != 0 ||
				view.Locale != release.text.Locale || view.Summary != release.text.Summary ||
				!slices.Equal(view.Exposed, release.text.Exposed) || !slices.Equal(view.Private, release.text.Private) ||
				!view.Asks || view.Scope != sidecar.ComputeDisclosureScopePerson || view.Network != nil ||
				view.Acknowledged != acknowledged || view.Covered != (acknowledged == release.version) || view.Changed != changed {
				t.Fatalf("the app's notice for policy %d with acknowledgment %d and Changed=%t: %+v",
					release.policyVersion, acknowledged, changed, view)
			}
			return
		}
		t.Fatalf("the app did not show %s from policy %d", id, release.policyVersion)
	}

	publish(original)
	requireNotice(laptopApp, original, 0, false)
	requireNotice(phoneApp, original, 0, false)
	if err := phoneApp.AckDisclosure(id); err != nil {
		t.Fatalf("acknowledge the original notice on the phone: %v", err)
	}
	awaitUserHelp(t, ctx, "read the phone's original acknowledgment on the laptop", func() bool {
		view := safetyRouteView(t, laptopApp, id)
		return view.Covered && view.Acknowledged == original.version
	})

	memberConfig, err := laptop.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	requireStoredAcknowledgment := func() *sidecar.MemberHarnessConfigRead {
		t.Helper()
		read, err := memberConfig.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		raw, found := read.Key("compute", "disclosures", id)
		var acknowledged uint32
		if !found || json.Unmarshal(raw, &acknowledged) != nil || acknowledged != original.version ||
			read.Source != sidecar.MemberHarnessConfigSourceFile || read.Gap != "" || read.VaultId != vault ||
			read.Version == 0 || read.WriterSidecarId != phone.Identity().SidecarId {
			t.Fatalf("the member vault does not hold the phone's original acknowledgment of %s: %+v", id, read)
		}
		return read
	}
	before := requireStoredAcknowledgment()

	publish(wording)
	requireNotice(laptopApp, wording, original.version, false)
	requireNotice(phoneApp, wording, original.version, false)

	// Refresh the devices' verified policy while leaving the apps on the displayed wording revision.
	publish(facts)
	if err := laptopApp.OpenDisclosure(id); !errors.Is(err, sidecar.ErrDisclosureChanged) {
		t.Fatalf("open a stale notice on the laptop: got %v, want %v", err, sidecar.ErrDisclosureChanged)
	}
	if err := laptopApp.AckDisclosure(id); !errors.Is(err, sidecar.ErrDisclosureChanged) {
		t.Fatalf("acknowledge a stale notice on the laptop: got %v, want %v", err, sidecar.ErrDisclosureChanged)
	}
	requireNotice(laptopApp, facts, original.version, true)
	requireNotice(phoneApp, facts, original.version, true)

	if err := laptopApp.OpenDisclosure(id); err != nil {
		t.Fatalf("open the refreshed notice on the laptop: %v", err)
	}
	requireNotice(laptopApp, facts, original.version, false)
	requireNotice(phoneApp, facts, original.version, true)
	after := requireStoredAcknowledgment()
	if after.Version != before.Version || !bytes.Equal(after.Bytes(), before.Bytes()) {
		t.Fatalf("disclosure settings changed the member config from version %d to %d", before.Version, after.Version)
	}
	requireUserDirectCalls(t, world, 0)
}
