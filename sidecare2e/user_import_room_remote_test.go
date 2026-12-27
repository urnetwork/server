//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Rooms that run the approved model itself: a direct model of the compute fixture, which each room's own Sidecar asks
// the broker for with its incarnation's key, on Dana's credits (DESIGN-COMPUTE §9.7, §43.7). A case takes it with
// userImportRoomWorldSettings.RemoteModel; the other cases over these rooms keep the host's local model.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a harness's own words, its tools and its answer need of the direct model, in tokens.
const (
	userImportRemoteWindow = 64 * 1024
	userImportRemoteOutput = 4096
)

// Makes room for a harness in the direct model an import runs on.
func (self *userImportRoomWorld) widenRemoteModel(extension *directComputeExtension) {
	if !self.settings.RemoteModel {
		return
	}
	extension.provider = func(args *computetest.FakeInferenceProviderArgs) {
		for _, model := range args.Models {
			if model.ModelId == directFixtureModelPart {
				model.ContextWindow, model.MaxOutput = userImportRemoteWindow, userImportRemoteOutput
			}
		}
	}
	extension.catalog = func(model *protocol.InferCatalogModel) {
		if model.Model == directFixtureModelPart {
			model.ContextWindow, model.MaxOutput, model.Tools = userImportRemoteWindow, userImportRemoteOutput, true
		}
	}
}

// The model an import's review picks, and the one Dana's harness tiers name, which her rooms' gateways serve.
func (self *userImportRoomWorld) importModels() (approved string, tier string) {
	if self.settings.RemoteModel {
		return directFixtureModel, directFixtureModel
	}
	return userPolicyTee, userImportRoomModelName
}

// Gives a room's own Sidecar the shipped path to a direct model, settled at the broker, beside its host's local one.
func (self *userImportRoomWorld) openRemoteModel(ctx context.Context, room *userImportRoom, core *sidecar.Sidecar) error {
	policy, err := self.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: self.compute.policy, Sources: []sidecar.ComputePolicySource{self.compute.tickets},
	})
	if err != nil {
		return err
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		return fmt.Errorf("the room's policy: %w", err)
	}
	remote, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.compute.apiClient(),
		Egress:        &directFixtureEgress{provider: self.compute.provider, exitId: sidecar.NewId()},
		ProviderRoots: self.compute.provider.RootCAs(), Marks: directFixtureMarks{device: core}, Reporter: &directFixtureEvents{},
		Engine: room.model, SettleAtBroker: true,
	})
	if err != nil {
		return err
	}
	if err := errors.Join(remote.InstallOnDevice(), remote.InstallBroker()); err != nil {
		return fmt.Errorf("the room's direct model: %w", err)
	}
	room.remote = remote
	return nil
}

// Has the room's Sidecar charge the import's model calls to the import's billing agent, as the enclave's daemon does once
// the owner has said which one that is.
func (self *userImportRoomWorld) bindRemoteBilling(binding sidecar.ProgramImportBindingForTest) error {
	if !self.settings.RemoteModel {
		return nil
	}
	for _, room := range self.everyRoom() {
		target := room.at()
		if target.EnclaveId != binding.EnclaveId || target.Incarnation != binding.Incarnation {
			continue
		}
		if binding.BillingAgentId != room.billingAgentId() {
			return errors.New("the binding names another billing agent than the one its Get reserved")
		}
		return room.room.guest.Sidecar().BindImportBilling(binding.BillingAgentId)
	}
	return errors.New("the binding names no room")
}

// The agent whose budget the import's machine and model spend. One of the product's rooms says it itself, while it runs.
func (self *userImportRoom) billingAgentId() sidecar.Id {
	if self.product != nil {
		return sidecar.ProgramImportBillingForTest(self.world.t, self.room.guest.Sidecar())
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.claim.AgentId
}

// Has the import's model answer its next turn with text.
func (self *userImportRoom) answers(text string) {
	if self.remote == nil {
		self.model.says(text)
		return
	}
	turn := directFixtureTurn()
	turn.Deltas = []string{text}
	self.world.compute.provider.Script(turn)
}

// How many calls reached the model the import's turns are to reach.
func (self *userImportRoom) modelCalls() int {
	if self.remote == nil {
		return self.model.count()
	}
	return len(self.world.compute.provider.Calls())
}

// Waits until every model call of the room's is settled at the broker, whose charge the ledger's next booking takes in.
func (self *userImportRoom) awaitSettled(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.remote == nil {
		return
	}
	waiting, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for 0 < len(self.remote.Settlements.Kept()) {
		select {
		case <-tick.C:
		case <-waiting.Done():
			t.Fatalf("%d model calls of %s never settled; the broker refused %q", len(self.remote.Settlements.Kept()), self.room.id, self.world.compute.refusedAuthorizations())
		}
	}
}

// Fails unless charge is one model call of the enclave's own, at the direct model's price: its sponsor's spend, by the
// enclave's sidecar, on the budget of the agent named.
func (self *userImportRoomWorld) requireModelCharge(t testing.TB, charge *sidecar.ComputeChargeRow, sidecarId sidecar.Id, agentId sidecar.Id) {
	t.Helper()
	if charge.Kind != sidecar.ComputeChargeKindInference || charge.AmountNanoUsd != directFixtureCharge || charge.SidecarId != sidecarId ||
		charge.MemberId == nil || *charge.MemberId != self.desk.device.MemberId || charge.AgentId == nil || *charge.AgentId != agentId ||
		charge.EnclaveId != nil || charge.Provider != int16(computeservice.ComputeProviderCodeEngy) || charge.AbsorbedNanoUsd != 0 || charge.OverrunNanoUsd != 0 {
		t.Fatalf("an enclave's model call was charged %+v, want %d to its sponsor by %s on the budget of %s", charge, int64(directFixtureCharge), sidecarId, agentId)
	}
	hold, ok := self.compute.ledger.hold(charge.ChargeId)
	if !ok || !hold.Tagged || hold.SidecarId != sidecarId || hold.MemberId == nil || *hold.MemberId != self.desk.device.MemberId {
		t.Fatalf("an enclave's model call was held as %+v", hold)
	}
}

// One call of an agents' enclave of Dana's own to the same model, for an agent of its own, whose id it answers.
func (self *userImportRoom) asksModel(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	core := self.room.guest.Sidecar()
	agentId, err := core.ResolveAgentId("claude")
	if err != nil {
		t.Fatal(err)
	}
	self.answers(directFixtureAnswer)
	request := directFixtureRequest()
	request.AgentId = &agentId
	if answer := callDirect(ctx, &directComputeCaller{core: core, EnrolledDirectInferTest: self.remote}, request); answer.err != nil || answer.text != directFixtureAnswer {
		t.Fatalf("the enclave's call answered %s; the broker refused %q", answer, self.world.compute.refusedAuthorizations())
	}
	self.awaitSettled(ctx, t)
	return agentId
}
