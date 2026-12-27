//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// PAY-2, PAY-3 and PAY-7 use the same hosted lifecycle. Only the machine,
// evidence roots, price sheet and enrolled device's readiness report are synthetic.
package sidecare2e

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/sidecart3"
)

const (
	payRoomShape = "cpu-2"
	payRoomImage = "computetest-1"
)

// One approved price for this sponsor's rooms. The sponsor reads the
// ledger and the orchestrator takes leases against the same private stores.
type payEnclaves struct {
	world    *computeLedgerWorld
	device   *sidecart3.T3Device
	shape    string
	hourly   int64
	rooms    *computeservice.EnclaveOrchestrator
	store    *computeservice.EnclaveStore
	provider *computetest.FakeEnclaveProvider
	settings *computeservice.EnclaveOrchestratorSettings
}

func newPayEnclaves(world *computeLedgerWorld, device *sidecart3.T3Device, hourly int64) *payEnclaves {
	world.t.Helper()
	return newPayEnclavesOfShape(world, device, payRoomShape, hourly)
}

// The same sponsor's rooms on another of the synthetic provider's shapes.
func newPayEnclavesOfShape(world *computeLedgerWorld, device *sidecart3.T3Device, shape string, hourly int64) *payEnclaves {
	world.t.Helper()
	redis, err := world.env.Redis()
	if err != nil {
		world.t.Fatal(err)
	}
	tee, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Clock: world.clock})
	if err != nil {
		world.t.Fatal(err)
	}
	world.closes = append(world.closes, tee.Close)
	settings := computetest.DefaultFakeEnclaveProviderSettings()
	settings.BootDelay = 0
	for _, shape := range settings.Shapes {
		shape.Label = sidecar.ComputeLabelNone
	}
	provider, err := computetest.NewFakeEnclaveProvider(&computetest.FakeEnclaveProviderArgs{
		Tee: tee, Seed: sidecar.NewId().String(), Settings: settings, ProviderId: computeservice.ComputeProviderIdCathedral,
	})
	if err != nil {
		world.t.Fatal(err)
	}
	world.closes = append(world.closes, provider.Close)
	enclaves := &payEnclaves{
		world: world, device: device, shape: shape, hourly: hourly, provider: provider,
		store: computeservice.NewEnclaveStore(world.env), settings: computeservice.DefaultEnclaveOrchestratorSettings(),
	}
	first, err := computeservice.NewEnclaveFirstIntervalAccounting(world.env, world.settings, enclaves.attribution)
	if err != nil {
		world.t.Fatal(err)
	}
	monthly, err := computeservice.NewEnclaveMonthReserveAccounting(world.env, world.settings)
	if err != nil {
		world.t.Fatal(err)
	}
	enclaves.rooms, err = computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
		Env: world.env, Redis: redis, Provider: provider.Provider(), Clock: world.clock,
		FirstHold: first, MonthReserve: monthly, Settings: enclaves.settings,
	})
	if err != nil {
		world.t.Fatal(err)
	}
	return enclaves
}

// The pinned attribution belongs to the sponsor and the committed request.
func (self *payEnclaves) attribution(ctx context.Context, ref computeservice.EnclaveIncarnation, at time.Time) (computeledger.ComputeEnclaveChargeSource, error) {
	identity := self.device.Sidecar().Identity()
	if identity.NetworkId != ref.NetworkId || at.IsZero() {
		return computeledger.ComputeEnclaveChargeSource{}, computeservice.ErrEnclaveConflict
	}
	version, priceRead := int64(3), int64(7)
	return computeledger.ComputeEnclaveChargeSource{
		NetworkId: ref.NetworkId, EnclaveId: ref.EnclaveId, Incarnation: int64(ref.Incarnation),
		SidecarId: identity.SidecarId, MemberId: &self.device.MemberId, CatalogId: self.shape,
		CatalogVersion: &version, PriceRead: &priceRead, Provider: int16(computeservice.ComputeProviderCodeCathedral),
	}, ctx.Err()
}

func (self *payEnclaves) rates(ctx context.Context, row computeledger.ComputeEnclaveChargeSource, at time.Time) (int64, int64, error) {
	if row.PriceRead == nil || *row.PriceRead != 7 || row.CatalogVersion == nil || *row.CatalogVersion != 3 ||
		at.IsZero() || row.CatalogId != self.shape || row.SidecarId != self.device.Sidecar().Identity().SidecarId {
		return 0, 0, errors.New("interval did not pin the sponsor's offer")
	}
	return self.hourly, self.hourly / 2, ctx.Err()
}

// Construct a fresh approval for the exact purpose, price and incarnation.
func (self *payEnclaves) request(ref computeservice.EnclaveIncarnation, role protocol.EnclaveRole, reserve bool) (*computeservice.EnclaveLaunchRequest, error) {
	identity := self.device.Sidecar().Identity()
	if identity.NetworkId != ref.NetworkId {
		return nil, computeservice.ErrEnclaveConflict
	}
	root := self.provider.Image(payRoomImage).PayloadRootSha256()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: ref.EnclaveId, Incarnation: ref.Incarnation, NetworkId: ref.NetworkId,
		SidecarId: identity.SidecarId, Role: role, ImageVersion: payRoomImage,
		PayloadRootSha256: root[:], BrokerUrl: "https://compute.example",
	}, self.settings.Enclave.Formats)
	if err != nil {
		return nil, err
	}
	digest := sidecar.EnclaveBootstrapSha256(bootstrap)
	fields := &protocol.EnclaveFields{
		EnclaveId: ref.EnclaveId.Bytes(), Incarnation: ref.Incarnation, Provider: sidecar.EnclaveProviderCathedral,
		Shape: self.shape, PricePerHour: uint64(self.hourly),
	}
	if err := sidecar.SetEnclaveReserveChoice(fields, &reserve, role == protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, false); err != nil {
		return nil, err
	}
	stored, err := sidecartest.EnclaveLaunchApproval(ref.NetworkId, fields, role)
	if err != nil {
		return nil, err
	}
	approvalId := sidecar.NewId()
	return &computeservice.EnclaveLaunchRequest{
		NetworkId: ref.NetworkId, SidecarId: identity.SidecarId, Role: role, PricePerHourNanoUsd: self.hourly,
		Authorization: &computeservice.EnclaveAuthorization{
			ApprovalId: approvalId, EffectKey: sidecar.ApprovalEffectKey(approvalId, stored.ActionId(approvalId)),
		},
		ApprovedAction: stored.Bytes, ReserveMonth: &reserve,
		Shape: &computeservice.ComputeProviderShape{ShapeId: self.shape, Label: sidecar.ComputeLabelNone},
		Spec: &computeservice.ComputeVmSpec{
			EnclaveId: ref.EnclaveId, Incarnation: ref.Incarnation, ShapeId: self.shape, ImageVersion: payRoomImage,
			Bootstrap: bootstrap, BootstrapSha256: digest[:], VmToken: []byte("private-vm-token"),
		},
	}, nil
}

func (self *payEnclaves) launch(ctx context.Context, role protocol.EnclaveRole, reserve bool) *computeservice.EnclaveRecord {
	t := self.world.t
	t.Helper()
	ref := computeservice.EnclaveIncarnation{
		NetworkId: self.device.Sidecar().Identity().NetworkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1,
	}
	request, err := self.request(ref, role, reserve)
	if err != nil {
		t.Fatal(err)
	}
	created, err := self.rooms.Create(ctx, request)
	if err != nil || created == nil || created.Ref != ref || created.Role != role {
		t.Fatalf("create the sponsor's enclave: %+v, %v", created, err)
	}
	return self.ready(ctx, created)
}

// Provider boot alone must not start the billing clock.
func (self *payEnclaves) ready(ctx context.Context, created *computeservice.EnclaveRecord) *computeservice.EnclaveRecord {
	t := self.world.t
	t.Helper()
	if created == nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || created.VmId == "" || created.VmGone {
		t.Fatalf("missing the registered machine: %+v", created)
	}
	vm, err := self.provider.VmStatus(ctx, created.VmId)
	if err != nil || vm == nil || vm.State != computeservice.ComputeVmRunning {
		t.Fatalf("synthetic machine failed to boot: %+v, %v", vm, err)
	}
	ref := created.Ref
	for _, state := range []protocol.EnclaveState{
		protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED,
		protocol.EnclaveState_ENCLAVE_STATE_JOINING,
	} {
		row, err := self.rooms.Transition(ctx, ref, state)
		if err != nil || row == nil || row.State != state {
			t.Fatalf("enclave transition to %v: %+v, %v", state, row, err)
		}
	}
	window, err := self.store.ReadRunWindow(ctx, ref)
	if err != nil || window == nil || !window.RunningFrom.IsZero() {
		t.Fatalf("unexpected pre-readiness run window: %+v, %v", window, err)
	}
	agents := created.Role == protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
	running, err := self.rooms.Ready(ctx, &computeservice.ComputeCaller{
		NetworkId: ref.NetworkId, SidecarId: self.device.Sidecar().Identity().SidecarId, MemberId: self.device.MemberId, Consented: true,
	}, computeservice.EnclaveReadinessReport{
		Ref: ref, Role: created.Role, BootstrapSha256: created.BootstrapSha256, HostKeyVerified: agents,
		Health: sidecar.EnclaveReadiness{HarnessServing: agents, CardsTakenOver: agents, MailReceiverUp: !agents, SearchUp: !agents},
	})
	if err != nil || running == nil || running.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
		t.Fatalf("sponsor readiness: %+v, %v", running, err)
	}
	transfer, err := self.rooms.TransferFirstInterval(ctx, ref)
	if err != nil || transfer == nil || transfer.State != computemodel.ComputeFirstIntervalTransferred || transfer.HoldNanoUsd <= 0 {
		t.Fatalf("first interval transfer: %+v, %v", transfer, err)
	}
	return running
}

// Run the registered job with this fixture's ledger, lifecycle and fixed price.
func (self *payEnclaves) meter(ctx context.Context) {
	t := self.world.t
	t.Helper()
	meter, err := computeservice.NewEnclaveIntervalMeter(&computeservice.EnclaveIntervalMeterArgs{
		Rooms: self.rooms, PinnedRates: self.rates, Budgets: self.world.inferenceBudgets,
		BalanceStopTime: self.store.BalanceStopTime, ScheduleBalanceStop: self.store.ScheduleBalanceStop,
		ReconcileBalanceStops: self.rooms.ReconcileBalanceStops,
	})
	if err != nil {
		t.Fatal(err)
	}
	job := work.RegisteredJob(work.ComputeJobEnclaveMeter)
	if job == nil {
		t.Fatal("the enclave interval meter is missing from the work registry")
	}
	defer work.InstallComputeEnclaveMeter(meter.Run)()
	if next, err := job.Run(ctx, nil); err != nil || next != nil {
		t.Fatalf("registered enclave interval pass returned %q, %v", next, err)
	}
}

// Stop the fake machine inside the first slot. The ledger must observe the
// same UTC key after a fresh installation and a second pass.
func (self *payEnclaves) closeFirstSlot(ctx context.Context, running *computeservice.EnclaveRecord, elapsed time.Duration) sidecar.Id {
	t := self.world.t
	t.Helper()
	settings := self.world.settings
	key, start, err := computeledger.ComputeOpKeyForInterval(settings, running.Ref.EnclaveId, int64(running.Ref.Incarnation), running.StateTime)
	if err != nil || !running.StateTime.Add(elapsed).Before(start.Add(settings.EnclaveInterval)) {
		t.Fatalf("interval not inside the first UTC slot: %v", err)
	}
	self.world.clock.AdvanceTo(running.StateTime.Add(elapsed))
	stopped, err := self.rooms.Stop(ctx, running.Ref)
	if err != nil || stopped == nil || !stopped.VmGone || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
		t.Fatalf("stop the approved machine: %+v, %v", stopped, err)
	}
	window, err := self.store.ReadRunWindow(ctx, running.Ref)
	if err != nil || window == nil || !window.RunningFrom.Equal(running.StateTime) || !window.RunningUntil.Equal(running.StateTime.Add(elapsed)) {
		t.Fatalf("committed running window: %+v, %v", window, err)
	}
	self.meter(ctx)
	self.meter(ctx)
	return key
}
