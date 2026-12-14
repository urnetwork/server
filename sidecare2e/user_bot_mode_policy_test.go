//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// BOT-8's mode-less policy and signed mode update must cross the same monotonic store used by the router.
// Guided behavior on the actual Harness is covered by the separately named phone and desktop controls.
func TestE2eUserBot8(t *testing.T) {
	fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "bot8-guided-policy"})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := fake.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	backing := sidecartest.NewFakeStore()
	open := func() *sidecar.ComputePolicyStore {
		t.Helper()
		args := &sidecar.ComputePolicyStoreArgs{
			Store: backing.Root(), Verifier: verifier, Settings: fake.Settings().Attest, Clock: fake.Clock(),
		}
		// Reopening must read the committed policy, not fall back to the same version embedded in the build.
		args.SetReleaseCopyForTest(nil, nil)
		store, err := sidecar.NewComputePolicyStore(args)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	sign := func(version uint64) *computetest.FakeSignedPolicy {
		t.Helper()
		signed, err := fake.Sign(fake.NewPolicy(version), computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	requireHeld := func(store *sidecar.ComputePolicyStore, signed *computetest.FakeSignedPolicy) {
		t.Helper()
		held := store.Newest()
		if held == nil || held.Version != signed.Version || store.HighestSeen() != signed.Version ||
			!bytes.Equal(held.Document(), signed.Document) || !bytes.Equal(held.Signature(), signed.Signature) {
			t.Fatalf("the policy store did not hold the exact signed mode-less v%d", signed.Version)
		}
	}
	offer := func(store *sidecar.ComputePolicyStore, signed *computetest.FakeSignedPolicy) {
		t.Helper()
		taken, err := store.Offer(signed.Document, signed.Signature)
		if err != nil || taken == nil || taken.Version != signed.Version {
			t.Fatalf("offer the ordinary signed v%d: %v", signed.Version, err)
		}
		requireHeld(store, signed)
	}

	store := open()
	baseline, next := sign(1), sign(2)
	offer(store, baseline)

	// These are the provider and model used by the desktop control's private catalog.
	const providerName, modelName = "chutes", "testmodel"
	provider, baselineProvider := next.Policy.Provider(providerName), baseline.Policy.Provider(providerName)
	if provider == nil || baselineProvider == nil {
		t.Fatal("the signed policy controls did not list the desktop's provider")
	}
	providerModelId := provider.ProviderModelId(modelName)
	if providerModelId == "" || baselineProvider.ProviderModelId(modelName) != providerModelId {
		t.Fatal("the signed policy controls did not list the same desktop test model")
	}
	model := []byte(fmt.Sprintf("\"model\":%q,\"provider_model_id\":%q", modelName, providerModelId))
	if bytes.Count(next.Document, model) != 1 {
		t.Fatal("signed v2 did not have one identifiable test model")
	}
	withMode := []byte(fmt.Sprintf("\"model\":%q,\"mode\":\"lean\",\"provider_model_id\":%q", modelName, providerModelId))
	lean := bytes.Replace(next.Document, model, withMode, 1)
	signature, err := fake.SignBytes(lean, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}

	taken, err := store.Offer(lean, signature)
	if err == nil {
		t.Fatal("the policy store now accepts signed model modes: exercise the same model's native guided-to-lean transition before qualifying BOT-8")
	}
	if taken != nil || !errors.Is(err, sidecar.ErrComputePolicyRefused) ||
		!strings.HasSuffix(err.Error(), "providers[].models[] has a member this format does not know") {
		t.Fatalf("the signed mode update did not reach the unsupported model-member refusal: %v", err)
	}
	requireHeld(store, baseline)
	reopened := open()
	requireHeld(reopened, baseline)

	// A valid policy of that same update version is still admissible, so the refusal was not a version conflict.
	offer(reopened, next)
	reopened = open()
	requireHeld(reopened, next)
	if taken, err := reopened.Offer(baseline.Document, baseline.Signature); taken != nil || !errors.Is(err, sidecar.ErrComputePolicyStale) {
		t.Fatalf("the mode-less v2 did not prevent rollback to its predecessor: %v", err)
	}
	requireHeld(reopened, next)
	requireHeld(open(), next)
	t.Log("signed mode update v2 was refused without changing committed v1. Ordinary signed v2 committed, reopened, and blocked rollback.")
	t.Skip("BOT-8 requires signed model mode selection and per-run mode recording, trusted tool-result meter text, and work-plan reminders")
}
