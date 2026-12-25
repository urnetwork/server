//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An agents' enclave's own calls at the broker (DESIGN-COMPUTE §9.7, §14.3; IMP-6, IMP-20, IMP-22): a room the person
// launched runs a remote model with its incarnation's own key, on its sponsor's credits, and reaches nothing else of
// theirs. The world is an import's (user_import_room_world_test.go), whose broker serves both the rooms and the direct
// provider; the room here is the person's own agents' enclave, and its direct call the shipped device path's.
package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// What an enclave's agents call is its sponsor's spend, and the enclave reaches nothing else of theirs.
func TestComputeEnclaveCallsAreItsSponsorsSpend(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs = "enclave-calls", nil
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		desk := world.compute.attachDirectCore(ctx, world.desk.core, world.desk.device.Settings.Infer)
		if err := desk.acknowledge(ctx); err != nil {
			t.Fatalf("accept the provider's disclosure at the desk: %v", err)
		}
		world.readsNotice(t, userImportRoomProviderText)
		room := world.launchAgents(ctx, t, "studio")
		core := room.room.guest.Sidecar()
		incarnation, sponsor := core.Identity(), world.desk.core.Identity()
		if incarnation.NetworkId != sponsor.NetworkId || incarnation.SidecarId == sponsor.SidecarId {
			t.Fatalf("the room's sidecar %+v is not one of its sponsor's network %+v", incarnation, sponsor)
		}
		keeps := &directFixtureEvents{}
		caller, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
			Device: core, Policy: desk.policyDevice.Gate, PolicyStore: desk.policyDevice.Store, BrokerHttp: world.compute.apiClient(),
			Egress: desk.egress, ProviderRoots: world.compute.provider.RootCAs(), Reporter: keeps, SettleAtBroker: true,
			Marks: directFixtureMarks{device: core},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil := func(what string, check func() (bool, error)) {
			t.Helper()
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				done, err := check()
				if done {
					return
				}
				select {
				case <-tick.C:
				case <-ctx.Done():
					t.Fatalf("wait for %s: %v, %v", what, ctx.Err(), err)
				}
			}
		}

		// the enclave's own call, from its hold to the charge
		world.compute.provider.Script(directFixtureTurn())
		answer := callDirect(ctx, &directComputeCaller{core: core, EnrolledDirectInferTest: caller}, directFixtureRequest())
		if answer.err != nil || answer.text != directFixtureAnswer {
			t.Fatalf("the enclave's call answered %s; the broker refused %q", answer, world.compute.refusedAuthorizations())
		}
		waitUntil("the enclave's call to settle", func() (bool, error) { return len(caller.Settlements.Kept()) == 0, nil })
		waitUntil("the enclave's charge", func() (bool, error) {
			world.enclaves.bookNetworks(ctx, sponsor.NetworkId)
			charges, err := world.enclaves.client(world.desk.device).Charges(ctx, "")
			if err != nil {
				return false, err
			}
			index := slices.IndexFunc(charges.Charges, func(row *sidecar.ComputeChargeViewRow) bool {
				return row.Charge.Kind == sidecar.ComputeChargeKindInference
			})
			if index < 0 {
				return false, nil
			}
			row := charges.Charges[index].Charge
			if row.SidecarId != incarnation.SidecarId || row.MemberId == nil || *row.MemberId != world.desk.device.MemberId || row.AmountNanoUsd != directFixtureCharge {
				t.Fatalf("the enclave's call was charged %+v, want %d to its sponsor", row, int64(directFixtureCharge))
			}
			hold, ok := world.compute.ledger.hold(sidecar.Id(row.ChargeId))
			if !ok || !hold.Tagged || hold.SidecarId != incarnation.SidecarId || hold.MemberId == nil || *hold.MemberId != world.desk.device.MemberId {
				t.Fatalf("the enclave's call was held as %+v", hold)
			}
			return true, nil
		})

		// what else is its sponsor's stays theirs
		refused := func(what string, err error) {
			t.Helper()
			var broker *sidecar.ComputeServiceError
			if !errors.As(err, &broker) || broker.Code != string(computeservice.ComputeRefusalScope) {
				t.Errorf("%s answered the enclave %v, want %s", what, err, computeservice.ComputeRefusalScope)
			}
		}
		refused("the network's enclaves", caller.Broker.Get(ctx, "/v1/enclaves", &protocol.EnclaveList{}, 0))
		client, err := core.ComputeClient()
		if err != nil {
			t.Fatal(err)
		}
		if balance, err := client.Balance(ctx); err == nil {
			t.Errorf("the enclave read its sponsor's balance: %+v", balance)
		}
		if charges, err := client.Charges(ctx, ""); err == nil {
			t.Errorf("the enclave read its sponsor's charges: %+v", charges)
		}
	})
}
