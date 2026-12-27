//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The model a provider runs, for the human-only input cases where it matters who read a value. The compute service,
// its signed policy and listing, the phone's router and its checks are the product's. The provider itself is outside
// URnetwork: ScriptedModel answers in its place, behind one instance's synthetic evidence.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a person reads of a copy a provider's model took, for a provider at label AP.
const userHumanProviderCaveat = "The trusted TEE platform could have kept a copy."

// Starts the network's compute service, which lists one provider's model with room for a whole run.
func (self *userHumanWorld) openCompute(ctx context.Context, t testing.TB) {
	t.Helper()
	self.compute = newDirectComputeWorld(t, ctx, attachComputeLedgerWorld(t, self.world))
	installBotHiringTee(t, ctx, self.compute)
	publishUserReviewBudget(t, ctx, self.compute)
	self.compute.awaitBroker(ctx)
}

// Puts model at the provider, reached by the phone's own router through the service's listing.
func (self *userHumanWorld) installProvider(t testing.TB, model *computetest.ScriptedModel) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), userHumanWait)
	defer cancel()
	phone := self.phone.app.Core()
	self.compute.ledger.allowNetwork(self.network.NetworkId)
	self.compute.awaitApiProjection(ctx, self.owner)
	self.compute.awaitCaller(ctx, self.owner)
	policy, err := self.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: self.compute.policy, Sources: []sidecar.ComputePolicySource{self.compute.tickets},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	router, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: phone, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.compute.apiClient(),
		Egress:        &directFixtureEgress{provider: self.compute.provider, exitId: sidecar.NewId()},
		ProviderRoots: self.compute.provider.RootCAs(), Marks: directFixtureMarks{device: phone},
		TeePath: &userHumanProviderPath{model: model},
	})
	if err != nil {
		t.Fatalf("route the phone's calls to the provider: %v", err)
	}
	if err := router.InstallOnDevice(); err != nil {
		t.Fatalf("install the phone's route to the provider: %v", err)
	}
}

// The provider's end of every call the phone's router sends it.
type userHumanProviderPath struct{ model *computetest.ScriptedModel }

// Says which instance answers, then plays the script's next turn.
func (self *userHumanProviderPath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	provider := call.Policy.Provider(call.Entry.Provider)
	if call.Name != userPolicyTee || provider == nil || len(provider.Profiles) != 1 {
		return &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.Name, Message: "the fixture provider does not run this model"}
	}
	profile := provider.Profiles[0]
	evidence, key := sha256.Sum256([]byte(userTeeEvidence)), sha256.Sum256([]byte(userTeeKeyLabel))
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
		Provider: provider.Id, Label: string(provider.Label), Scheme: userTeeScheme, Cpu: profile.Cpu,
		ProfileId: profile.Id, ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidence[:],
		KeySha256: key[:], InstanceId: userTeeInstance, VerifiedMillis: time.Now().UnixMilli(), Verifier: "fixture",
		ProviderModelId: provider.ProviderModelId(call.Entry.Model),
	}})
	return self.model.Generate(ctx, call, emit)
}
