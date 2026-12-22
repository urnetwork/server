//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An enclave sold as a deployment sells one: the broker's installation comes from compute_enclaves.yml through
// computehost.NewEnclaveInstallation, so the product's own authority, offer, charge terms and policy check answer each
// launch, over the world's Postgres, policy and provider row. Only Cathedral's API stands in.

package sidecare2e

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server/computehost"
)

// Runs the world's broker again on the installation its configuration describes.
func (self *computeEnclaveWorld) installDeployment() {
	self.t.Helper()
	// JSON is YAML, and names each value as the operator's file does
	config, err := json.Marshal(map[string]any{"cathedral": map[string]any{
		"api_base_url": self.cathedral.ApiBaseUrl, "dedicated_host": self.cathedral.DedicatedHotel,
		"chip_id": self.cathedral.ChipId, "room_images": self.cathedral.RoomImages,
	}})
	if err != nil {
		self.t.Fatal(err)
	}
	self.install = func() *computeservice.ComputeEnclaveInstallation {
		installation, err := computehost.NewEnclaveInstallation(&computehost.EnclaveInstallationArgs{
			Policy: self.verified.Load, Config: func() ([]byte, error) { return config, nil }, Env: self.env, Settings: self.broker,
		})
		if err != nil || installation == nil {
			self.t.Errorf("the deployment's installation: %+v, %v", installation, err)
		}
		return installation
	}
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatalf("run the broker on its configuration: %v", err)
	}
}

// A person's enclave launches, stops and starts again under the product's own authority: the approval, the seller's
// stored price, the member and the price's read its charges name are all the broker's own reading. A new account runs one
// at a time, so a second launch beside it makes no room.
func TestComputeEnclaveDeploymentInstallation(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		world.installDeployment()
		laptop, _ := world.addSponsor(ctx, "enclave-deployment")
		laptop.acknowledge(ctx)

		first := laptop.mustLaunch(ctx, laptop.newSpec("deployed-bench"))
		charges, err := computeservice.NewEnclaveChargeRows(world.env)
		if err != nil {
			t.Fatal(err)
		}
		terms := func(target sidecar.EnclaveLifecycleTarget) {
			t.Helper()
			record := world.record(ctx, laptop.networkId(), target)
			source, err := charges.Attribution(ctx, record.Ref, record.CreatedTime)
			if err != nil || source.MemberId == nil || *source.MemberId != laptop.device.MemberId || source.PriceRead == nil || *source.PriceRead <= 0 {
				t.Fatalf("what incarnation %d's charges name: %+v, %v", target.Incarnation, source, err)
			}
			price, cost, err := charges.PinnedRates(ctx, source, record.CreatedTime)
			if err != nil || price != world.hourNanoUsd() || cost != world.cathedral.Templates[0].HourNanoUsd {
				t.Fatalf("incarnation %d's pinned price %d and cost %d: %v", target.Incarnation, price, cost, err)
			}
		}
		terms(first)

		launchCtx, cancelLaunch := context.WithTimeout(ctx, enclaveWorldLaunchWait)
		defer cancelLaunch()
		if _, err := laptop.launch(launchCtx, laptop.newSpec("second-bench")); err == nil {
			t.Fatal("a new account ran two enclaves at once")
		}
		if rooms := world.rooms.all(); len(rooms) != 1 {
			t.Fatalf("a launch past a new account's limit made a room: %d in all", len(rooms))
		}

		laptop.change(ctx, first, false)
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		startCtx, cancelStart := context.WithTimeout(ctx, enclaveWorldStartTimeout)
		defer cancelStart()
		second, err := laptop.lifecycle.Start(startCtx, first, sidecar.SidecarActConfirmed)
		if err != nil {
			t.Fatalf("start the stopped enclave: %v\n%s", err, world.rooms.describe())
		}
		terms(laptop.requireRunning(ctx, second.EnclaveId, second.Incarnation))
		if len(world.authority.refusals) != 0 {
			t.Fatalf("the stand-in authority was asked: %v", world.authority.refusals)
		}
	})
}
