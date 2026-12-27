//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An enclave sold as a deployment sells one: the broker's installation comes from compute_enclaves.yml through
// computehost.NewEnclaveInstallation, so the product's own authority, offer, charge terms and policy check answer each
// launch, over the world's Postgres, policy and provider row. Only Cathedral's API stands in.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/computehost"
)

// Publishes the world's first catalog version where it has none: an offer names the newest one beside its price's read.
func (self *computeEnclaveWorld) publishFirstCatalog() {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, nil)
	versions, err := store.Newest(self.t.Context(), 1)
	if err != nil {
		self.t.Fatal(err)
	}
	if len(versions) != 0 {
		return
	}
	now := self.clock.Now().UTC().Truncate(time.Millisecond)
	if err := store.Publish(self.t.Context(), &computeservice.ComputeCatalogVersion{Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli()}}); err != nil {
		self.t.Fatal(err)
	}
}

// Runs the world's broker again on the installation its configuration describes.
func (self *computeEnclaveWorld) installDeployment() {
	self.t.Helper()
	self.publishFirstCatalog()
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

// Lets target run for two whole seconds before a case stops it: a run that holds none is charged nothing, so its meter
// would have nothing to show.
func (self *computeEnclaveWorld) awaitTwoSecondsRun(ctx context.Context, sponsor *enclaveSponsor, target sidecar.EnclaveLifecycleTarget) {
	self.t.Helper()
	store := computeservice.NewEnclaveStore(self.env)
	awaitPassiveVaultT3(self.t, ctx, "two seconds of the enclave's running time", func(ctx context.Context) (bool, error) {
		window, err := store.ReadRunWindow(ctx, computeservice.EnclaveIncarnation{
			NetworkId: sponsor.networkId(), EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
		})
		return err == nil && window != nil && !window.RunningFrom.IsZero() && 2*time.Second <= time.Since(window.RunningFrom), err
	})
}

// Runs the enclave meter's job as the taskworker installs it, twice, and fails unless the network is charged once for the
// whole seconds the stopped incarnation ran, at the price its approval pinned.
func (self *computeEnclaveWorld) requireMeteredOnce(ctx context.Context, sponsor *enclaveSponsor, stopped sidecar.EnclaveLifecycleTarget) {
	t := self.t
	t.Helper()
	window, err := computeservice.NewEnclaveStore(self.env).ReadRunWindow(ctx, computeservice.EnclaveIncarnation{
		NetworkId: sponsor.networkId(), EnclaveId: stopped.EnclaveId, Incarnation: stopped.Incarnation,
	})
	if err != nil || window == nil || window.RunningFrom.IsZero() || window.RunningUntil.IsZero() {
		t.Fatalf("the stopped incarnation's running time: %+v, %v", window, err)
	}
	// the ledger's clock stands still here until a case moves it
	self.clock.AdvanceTo(window.RunningUntil.Add(time.Second))
	job := work.RegisteredJob(work.ComputeJobEnclaveMeter)
	if job == nil {
		t.Fatal("the enclave meter is no job of the task worker's")
	}
	defer work.InstallComputeEnclaveMeter(func(ctx context.Context) error {
		return computeservice.RunComputeEnclaveMeter(ctx, self.env, self.settings)
	})()
	for range 2 {
		awaitPassiveVaultT3(t, ctx, "the enclave meter's pass", func(ctx context.Context) (bool, error) {
			_, err := job.Run(ctx, nil)
			if errors.Is(err, computeservice.ErrEnclaveLease) {
				// the broker has the enclave's lease just then, and the next pass meters it
				return false, nil
			}
			return err == nil, err
		})
		self.bookNetworks(ctx, sponsor.networkId())
	}
	var seconds, slots int64
	for id, charge := range self.chargesByOperation(ctx, sponsor.device) {
		want := charge.Units.Seconds * self.hourNanoUsd() / int64(time.Hour/time.Second)
		if charge.Kind != sidecar.ComputeChargeKindEnclaveRun || charge.EnclaveId == nil || *charge.EnclaveId != stopped.EnclaveId ||
			charge.MemberId == nil || *charge.MemberId != sponsor.device.MemberId || charge.AmountNanoUsd < want || want+1 < charge.AmountNanoUsd {
			t.Fatalf("the charge %s is none of the enclave's time at its pinned price: %+v", id, charge)
		}
		seconds += charge.Units.Seconds
		slots++
	}
	// a part of a second at either end of the run is the only difference
	ran := int64(window.RunningUntil.Sub(window.RunningFrom) / time.Second)
	if slots == 0 || seconds < ran-1 || ran+1 < seconds {
		t.Fatalf("%d seconds charged in %d intervals of a run of %d", seconds, slots, ran)
	}
}

// A person's enclave launches, stops and starts again under the product's own authority: the approval, the seller's
// stored price, the member and the price's read its charges name are all the broker's own reading, and the taskworker's
// meter charges the run from them. A new account runs one at a time, so a second launch beside it makes no room.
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
			if err != nil || source.MemberId == nil || *source.MemberId != laptop.device.MemberId || source.PriceRead == nil || *source.PriceRead <= 0 ||
				source.CatalogVersion == nil || *source.CatalogVersion != 1 {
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

		world.awaitTwoSecondsRun(ctx, laptop, first)
		laptop.change(ctx, first, false)
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		world.requireMeteredOnce(ctx, laptop, first)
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
