//go:build sidecar_pending

package computet3

// ENC-M14-04's Cathedral orchestrator on the private PostgreSQL and Redis (DESIGN-COMPUTE §11.6, §14.2, §14.4):
// computeservice's EnclaveStore statements on MG-C3's compute_enclave and compute_enclave_event, its ownership lease
// through sidecarhost's Redis adapter, and its first hold and transfer through BAL-M14-01's controller entry points,
// with an in-memory provider in place of Cathedral's API (computeservice's own tests cover that adapter over HTTP).
// The broker routes that will call the orchestrator (ENC-M14-05) are unbuilt, so the tests call its exported methods
// as those routes will.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Cathedral's room calls in memory: a create makes one running room, a delete removes it at once.
type computeT3EnclaveProvider struct {
	computeservice.ComputeProviderBase

	stateLock   sync.Mutex
	rooms       map[string]computeservice.ComputeVmState
	createCount int
	deleteCount int
	// The next create makes no room and its answer is lost.
	loseCreate bool
}

func (self *computeT3EnclaveProvider) CreateVm(ctx context.Context, spec *computeservice.ComputeVmSpec) (*computeservice.ComputeVm, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.createCount++
	if self.loseCreate {
		self.loseCreate = false
		return nil, errors.New("the synthetic create's answer was lost")
	}
	roomId := "t3-room-" + server.NewId().String()
	self.rooms[roomId] = computeservice.ComputeVmRunning
	return &computeservice.ComputeVm{VmId: roomId, State: computeservice.ComputeVmRunning}, nil
}

func (self *computeT3EnclaveProvider) VmStatus(ctx context.Context, vmId string) (*computeservice.ComputeVm, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	state, ok := self.rooms[vmId]
	if !ok {
		state = computeservice.ComputeVmDeleted
	}
	return &computeservice.ComputeVm{VmId: vmId, State: state}, nil
}

func (self *computeT3EnclaveProvider) DeleteVm(ctx context.Context, vmId string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deleteCount++
	delete(self.rooms, vmId)
	return nil
}

func (self *computeT3EnclaveProvider) ListVms(ctx context.Context) ([]*computeservice.ComputeVm, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	vms := []*computeservice.ComputeVm{}
	for vmId, state := range self.rooms {
		vms = append(vms, &computeservice.ComputeVm{VmId: vmId, State: state})
	}
	return vms, nil
}

func (self *computeT3EnclaveProvider) counts() (int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.createCount, self.deleteCount
}

// The wall clock moved forward by offset, for a sweeper that sees the removed rows' retention as passed.
type computeT3LaterClock struct {
	sidecar.RealClock
	offset time.Duration
}

func (self computeT3LaterClock) Now() time.Time {
	return self.RealClock.Now().Add(self.offset)
}

// One network's orchestrator over the test's own stores, its ledger funded with credit.
type computeT3Enclave struct {
	*computeT3Ledger
	memberId     server.Id
	provider     *computeT3EnclaveProvider
	accounting   *computeservice.EnclaveFirstIntervalAccounting
	orchestrator *computeservice.EnclaveOrchestrator
	store        *computeservice.EnclaveStore
	// The orchestrator's settings; settings is the ledger's.
	enclaveSettings *computeservice.EnclaveOrchestratorSettings
}

const (
	computeT3EnclaveShapeId = "cpu-2"
	// 36,000 nano USD an hour reserves 6,000 for the default ten-minute interval.
	computeT3EnclavePricePerHourNanoUsd = int64(36_000)
)

func newComputeT3Enclave(t3 *computeT3, credit int64) *computeT3Enclave {
	t3.t.Helper()
	if !server.SidecarMgC3Linked() {
		t3.t.Fatal("this binary links no MG-C3: build it under sidecar_pending")
	}
	ledger := newComputeT3Ledger(t3)
	start := ledger.redisNow().Add(-time.Hour)
	if 0 < credit {
		ledger.credit(model.ComputeLotKindPurchase, credit, start, nil)
	}
	ledger.rebuildFromLedger()
	fixture := &computeT3Enclave{
		computeT3Ledger: ledger,
		memberId:        server.NewId(),
		provider: &computeT3EnclaveProvider{
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdCathedral},
			rooms:               map[string]computeservice.ComputeVmState{},
		},
		enclaveSettings: computeservice.DefaultEnclaveOrchestratorSettings(),
		store:           computeservice.NewEnclaveStore(t3.env),
	}
	accounting, err := computeservice.NewEnclaveFirstIntervalAccounting(t3.env, ledger.settings, fixture.attribution)
	if err != nil {
		t3.t.Fatal(err)
	}
	fixture.accounting = accounting
	fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
	return fixture
}

// The synthetic provider accepts paid launches during the lifecycle checks.
func (self *computeT3Enclave) Standing(ctx context.Context) (bool, error) {
	return false, ctx.Err()
}

// The same stop reader applies to a replica taking over an incarnation.
func (self *computeT3Enclave) newOrchestrator(clock sidecar.Clock) *computeservice.EnclaveOrchestrator {
	self.t3.t.Helper()
	orchestrator, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
		Env: self.t3.env, Redis: self.t3.redis, Provider: self.provider, FirstHold: self.accounting, Clock: clock,
		Settings: self.enclaveSettings, ChainStop: self,
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return orchestrator
}

// The attribution admission pinned: the same for every replay of one incarnation.
func (self *computeT3Enclave) attribution(ctx context.Context, ref computeservice.EnclaveIncarnation, requested time.Time) (controller.ComputeEnclaveChargeSource, error) {
	version, priceRead := int64(3), int64(7)
	memberId := self.memberId
	return controller.ComputeEnclaveChargeSource{
		NetworkId: ref.NetworkId, EnclaveId: ref.EnclaveId, Incarnation: int64(ref.Incarnation), SidecarId: self.sidecarId,
		MemberId: &memberId, CatalogId: computeT3EnclaveShapeId, CatalogVersion: &version, PriceRead: &priceRead,
		Provider: int16(computeservice.ComputeProviderCodeCathedral),
	}, nil
}

// A first incarnation's launch, as the broker's create route prepares it, for a new enclave of the network.
func (self *computeT3Enclave) launch() *computeservice.EnclaveLaunchRequest {
	self.t3.t.Helper()
	ref := computeservice.EnclaveIncarnation{NetworkId: self.networkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
	role := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
	request := &computeservice.EnclaveLaunchRequest{
		NetworkId: self.networkId, SidecarId: self.sidecarId, Role: role,
		PricePerHourNanoUsd: computeT3EnclavePricePerHourNanoUsd,
		Authorization: &computeservice.EnclaveAuthorization{
			ApprovalId: server.NewId(),
		},
		Shape: &computeservice.ComputeProviderShape{ShapeId: computeT3EnclaveShapeId, Label: sidecar.ComputeLabelNone},
		Spec:  self.launchSpec(ref, self.sidecarId, role),
	}
	self.approveLaunch(request)
	return request
}

// Resolve the month once at approval and bind those bytes to this effect.
func (self *computeT3Enclave) approveLaunch(request *computeservice.EnclaveLaunchRequest) {
	self.t3.t.Helper()
	fields := &protocol.EnclaveFields{EnclaveId: request.Spec.EnclaveId.Bytes(), Incarnation: request.Spec.Incarnation,
		Provider: sidecar.EnclaveProviderCathedral, Shape: request.Shape.ShapeId, PricePerHour: uint64(request.PricePerHourNanoUsd)}
	if err := sidecar.SetEnclaveReserveChoice(fields, request.ReserveMonth, request.Role == protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, request.Kept); err != nil {
		self.t3.t.Fatal(err)
	}
	stored, err := sidecartest.EnclaveLaunchApproval(request.NetworkId, fields, request.Role)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	request.ApprovedAction = stored.Bytes
	approvalId := request.Authorization.ApprovalId
	request.Authorization.EffectKey = sidecar.ApprovalEffectKey(approvalId, stored.ActionId(approvalId))
}

func (self *computeT3Enclave) launchSpec(ref computeservice.EnclaveIncarnation, sidecarId server.Id, role protocol.EnclaveRole) *computeservice.ComputeVmSpec {
	self.t3.t.Helper()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: ref.EnclaveId, Incarnation: ref.Incarnation, NetworkId: ref.NetworkId, SidecarId: sidecarId, Role: role,
		ImageVersion: "synthetic", BrokerUrl: "https://compute.example", PayloadRootSha256: make([]byte, sha256.Size),
	}, self.enclaveSettings.Enclave.Formats)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	bootstrapSha256 := sidecar.EnclaveBootstrapSha256(bootstrap)
	return &computeservice.ComputeVmSpec{
		EnclaveId: ref.EnclaveId, Incarnation: ref.Incarnation, ShapeId: computeT3EnclaveShapeId, ImageVersion: "synthetic",
		Bootstrap: bootstrap, BootstrapSha256: bootstrapSha256[:], VmToken: []byte("synthetic-vm-token"),
	}
}

func computeT3EnclaveRef(request *computeservice.EnclaveLaunchRequest) computeservice.EnclaveIncarnation {
	return computeservice.EnclaveIncarnation{NetworkId: request.NetworkId, EnclaveId: request.Spec.EnclaveId, Incarnation: request.Spec.Incarnation}
}

// The incarnation's journal in sequence order, one state number each, comma separated.
func (self *computeT3Enclave) journal(ref computeservice.EnclaveIncarnation) string {
	t3 := self.t3
	t3.t.Helper()
	var states string
	err := t3.db.Db(t3.ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(t3.ctx, `
			SELECT coalesce(string_agg(state::text, ',' ORDER BY state_sequence), '')
			FROM compute_enclave_event WHERE enclave_id = $1 AND incarnation = $2
		`, ref.EnclaveId, int64(ref.Incarnation))
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			if err := rows.Scan(&states); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	if err != nil {
		t3.t.Fatal(err)
	}
	return states
}

func computeT3EnclaveJournal(states ...protocol.EnclaveState) string {
	words := make([]string, 0, len(states))
	for _, state := range states {
		words = append(words, fmt.Sprint(int16(state)))
	}
	return strings.Join(words, ",")
}

// Takes a created room through its provisioning to its sponsor's report that it is ready.
func (self *computeT3Enclave) ready(request *computeservice.EnclaveLaunchRequest, created *computeservice.EnclaveRecord) *computeservice.EnclaveRecord {
	t3, ref := self.t3, computeT3EnclaveRef(request)
	t3.t.Helper()
	for _, to := range []protocol.EnclaveState{
		protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED,
		protocol.EnclaveState_ENCLAVE_STATE_JOINING,
	} {
		record, err := self.orchestrator.Transition(t3.ctx, ref, to)
		if err != nil || record == nil || record.State != to {
			t3.t.Fatalf("transition to %v: %+v, %v", to, record, err)
		}
	}
	running, err := self.orchestrator.Ready(t3.ctx, &computeservice.ComputeCaller{
		NetworkId: self.networkId, SidecarId: request.SidecarId, MemberId: self.memberId, Consented: true,
	}, computeservice.EnclaveReadinessReport{
		Ref: ref, Role: request.Role, BootstrapSha256: created.BootstrapSha256,
		Health: sidecar.EnclaveReadiness{HarnessServing: true, CardsTakenOver: true}, HostKeyVerified: true,
	})
	if err != nil || running == nil || running.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
		t3.t.Fatalf("readiness: %+v, %v", running, err)
	}
	return running
}

// The interval row the first hold keyed to the incarnation's requested time.
func (self *computeT3Enclave) firstInterval(record *computeservice.EnclaveRecord) *model.ComputeOp {
	self.t3.t.Helper()
	key, _, err := controller.ComputeOpKeyForInterval(self.settings, record.Ref.EnclaveId, int64(record.Ref.Incarnation), record.CreatedTime)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return self.op(key)
}

// Create, replay, readiness, the first interval's transfer, stop, delete and the retention sweep, each committed with
// its journal row on PostgreSQL under the lease Redis holds.
func TestComputeEnclaveOrchestratorLifecycleOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 20_000)
		request := fixture.launch()
		ref := computeT3EnclaveRef(request)

		created, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil || created == nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING ||
			created.VmId == "" || created.VmGone || created.Ref != ref {
			t3.t.Fatalf("create: %+v, %v", created, err)
		}
		if creates, deletes := fixture.provider.counts(); creates != 1 || deletes != 0 {
			t3.t.Fatalf("provider calls after create: %d creates, %d deletes", creates, deletes)
		}
		hold := fixture.firstInterval(created)
		if hold == nil || hold.State != model.ComputeOpStateOpen || hold.Kind != model.ComputeChargeKindEnclaveRun ||
			hold.ReserveNanoUsd != 6_000 || hold.MemberId == nil || *hold.MemberId != fixture.memberId {
			t3.t.Fatalf("first interval hold: %+v", hold)
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("projection after the first hold: %+v", projection)
		}
		if fence := t3.queryInt(`SELECT lease_fence FROM compute_enclave WHERE enclave_id = $1 AND incarnation = 1`, ref.EnclaveId); fence < 1 {
			t3.t.Fatalf("the lease fence did not advance: %d", fence)
		}

		replay, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil || replay == nil || replay.VmId != created.VmId || replay.State != created.State ||
			!replay.CreatedTime.Equal(created.CreatedTime) {
			t3.t.Fatalf("replayed create: %+v, %v", replay, err)
		}
		changed := *request
		changed.SidecarId = server.NewId()
		changed.Spec = fixture.launchSpec(ref, changed.SidecarId, request.Role)
		if _, err := fixture.orchestrator.Create(t3.ctx, &changed); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("another device reused the effect key: %v", err)
		}
		if creates, _ := fixture.provider.counts(); creates != 1 || fixture.read().HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("a replay called the provider or held again: %d creates", creates)
		}
		if rows := t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE network_id = $1`, fixture.networkId); rows != 1 {
			t3.t.Fatalf("enclave rows after the replays: %d", rows)
		}

		running := fixture.ready(request, created)
		window, err := fixture.store.ReadRunWindow(t3.ctx, ref)
		if err != nil || window.RunningFrom.IsZero() || !window.RunningUntil.IsZero() ||
			window.PricePerHourNanoUsd != computeT3EnclavePricePerHourNanoUsd || !window.CreatedTime.Equal(created.CreatedTime) {
			t3.t.Fatalf("open run window: %+v, %v", window, err)
		}
		if err := fixture.orchestrator.Observe(t3.ctx, ref); err != nil {
			t3.t.Fatalf("observe: %v", err)
		}
		observed, err := fixture.store.Read(t3.ctx, ref)
		if err != nil || !observed.LastSeenTime.After(running.LastSeenTime) || fixture.orchestrator.Unreachable(observed) {
			t3.t.Fatalf("observed: %+v, %v", observed, err)
		}

		transfer, err := fixture.orchestrator.TransferFirstInterval(t3.ctx, ref)
		if err != nil || transfer == nil || transfer.State != model.ComputeFirstIntervalTransferred || transfer.HoldNanoUsd != 6_000 {
			t3.t.Fatalf("first interval transfer: %+v, %v", transfer, err)
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("projection after the transfer: %+v", projection)
		}

		stopped, err := fixture.orchestrator.Stop(t3.ctx, ref)
		if err != nil || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !stopped.VmGone || stopped.VmId != created.VmId {
			t3.t.Fatalf("stop: %+v, %v", stopped, err)
		}
		if _, deletes := fixture.provider.counts(); deletes != 1 {
			t3.t.Fatalf("room deletes after stop: %d", deletes)
		}
		closed, err := fixture.store.ReadRunWindow(t3.ctx, ref)
		if err != nil || !closed.RunningFrom.Equal(window.RunningFrom) || closed.RunningUntil.IsZero() ||
			closed.RunningUntil.Before(closed.RunningFrom) {
			t3.t.Fatalf("closed run window: %+v, %v", closed, err)
		}

		deleted, err := fixture.orchestrator.Delete(t3.ctx, ref)
		if err != nil || deleted.State != protocol.EnclaveState_ENCLAVE_STATE_DELETED || deleted.RemovedTime.IsZero() {
			t3.t.Fatalf("delete: %+v, %v", deleted, err)
		}
		if _, deletes := fixture.provider.counts(); deletes != 1 {
			t3.t.Fatalf("a gone room was deleted again: %d", deletes)
		}
		want := computeT3EnclaveJournal(
			protocol.EnclaveState_ENCLAVE_STATE_REQUESTED, protocol.EnclaveState_ENCLAVE_STATE_CREATING,
			protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED,
			protocol.EnclaveState_ENCLAVE_STATE_JOINING, protocol.EnclaveState_ENCLAVE_STATE_RUNNING,
			protocol.EnclaveState_ENCLAVE_STATE_STOPPING, protocol.EnclaveState_ENCLAVE_STATE_STOPPED,
			protocol.EnclaveState_ENCLAVE_STATE_DELETING, protocol.EnclaveState_ENCLAVE_STATE_DELETED,
		)
		if got := fixture.journal(ref); got != want {
			t3.t.Fatalf("journal: got %s, want %s", got, want)
		}
		if again, err := fixture.orchestrator.Stop(t3.ctx, ref); err != nil || again.State != protocol.EnclaveState_ENCLAVE_STATE_DELETED {
			t3.t.Fatalf("a stop after removal: %+v, %v", again, err)
		}

		if swept, err := fixture.orchestrator.SweepRemoved(t3.ctx); err != nil || swept != 0 {
			t3.t.Fatalf("a sweep inside retention: %d, %v", swept, err)
		}
		later := fixture.newOrchestrator(computeT3LaterClock{offset: fixture.enclaveSettings.RemovedRetention + time.Hour})
		if swept, err := later.SweepRemoved(t3.ctx); err != nil || swept != 1 {
			t3.t.Fatalf("a sweep past retention: %d, %v", swept, err)
		}
		if rows := t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id = $1`, ref.EnclaveId); rows != 0 {
			t3.t.Fatalf("swept enclave rows: %d", rows)
		}
		if events := t3.queryInt(`SELECT count(*) FROM compute_enclave_event WHERE enclave_id = $1`, ref.EnclaveId); events != 0 {
			t3.t.Fatalf("swept journal rows: %d", events)
		}
	})
}

// A day's failed tries are the ones that never ran, which URnetwork pays for (DESIGN-COMPUTE §11.6, §11.13). A machine
// lost while it ran leaves its owner's next start open; a room that failed before it ran counts, and past the limit the
// next is refused before the provider is asked.
func TestComputeEnclaveFailedTriesNeverRanOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 60_000)
		limits := *fixture.enclaveSettings.Enclave.Tiers.Community
		limits.FailedTryMaxCountPerDay = 1
		fixture.enclaveSettings.Enclave.Tiers.Community = &limits
		fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
		request := fixture.launch()
		created, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil {
			t3.t.Fatalf("create: %+v, %v", created, err)
		}
		fixture.ready(request, created)
		if err := fixture.provider.DeleteVm(t3.ctx, created.VmId); err != nil {
			t3.t.Fatal(err)
		}
		lost, err := fixture.orchestrator.Reconcile(t3.ctx, computeT3EnclaveRef(request))
		if err != nil || lost.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || lost.StateCause != computeservice.EnclaveCauseProviderLost {
			t3.t.Fatalf("a machine lost while it ran: %+v, %v", lost, err)
		}

		request = fixture.launch()
		if created, err = fixture.orchestrator.Create(t3.ctx, request); err != nil {
			t3.t.Fatalf("a create after a machine was lost: %+v, %v", created, err)
		}
		failed, err := fixture.orchestrator.Transition(t3.ctx, computeT3EnclaveRef(request), protocol.EnclaveState_ENCLAVE_STATE_FAILED)
		if err != nil || failed.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED {
			t3.t.Fatalf("a room that never ran: %+v, %v", failed, err)
		}
		creates, _ := fixture.provider.counts()
		if past, err := fixture.orchestrator.Create(t3.ctx, fixture.launch()); !errors.Is(err, computeservice.ErrEnclaveLimit) {
			t3.t.Fatalf("a create past the day's failed tries: %+v, %v", past, err)
		}
		if again, _ := fixture.provider.counts(); again != creates {
			t3.t.Fatalf("a create past the day's failed tries asked for a room: %d, then %d", creates, again)
		}
	})
}

// An enclave may be the first thing a network's credits pay for. Its first hold rebuilds the absent projection from
// the ledger, where it once failed the incarnation with no call to rebuild for it.
func TestComputeEnclaveOrchestratorFirstHoldRebuildsAnAbsentProjectionOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 20_000)
		if err := t3.redis.Delete(t3.ctx, []string{model.ComputeProjectionKey(fixture.networkId)}); err != nil {
			t3.t.Fatal(err)
		}
		if projection := fixture.read(); projection.Present {
			t3.t.Fatalf("the projection was not lost: %+v", projection)
		}
		created, err := fixture.orchestrator.Create(t3.ctx, fixture.launch())
		if err != nil || created == nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("a first enclave on an absent projection: %+v, %v", created, err)
		}
		if creates, _ := fixture.provider.counts(); creates != 1 {
			t3.t.Fatalf("provider calls: %d creates", creates)
		}
		if projection := fixture.read(); !projection.Present || projection.SettledNanoUsd != 20_000 || projection.HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("projection after the first hold: %+v", projection)
		}
	})
}

// A stop before readiness destroys the room and releases the first hold, and a replay of the same create then
// neither calls the provider nor holds again.
func TestComputeEnclaveOrchestratorStopBeforeReadinessOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 20_000)
		request := fixture.launch()
		ref := computeT3EnclaveRef(request)

		created, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || fixture.read().HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("create: %+v, %v", created, err)
		}
		stopped, err := fixture.orchestrator.Stop(t3.ctx, ref)
		if err != nil || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !stopped.VmGone {
			t3.t.Fatalf("stop: %+v, %v", stopped, err)
		}
		if hold := fixture.firstInterval(created); hold == nil || hold.State != model.ComputeOpStateVoid {
			t3.t.Fatalf("the first hold after a stop before readiness: %+v", hold)
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != 0 {
			t3.t.Fatalf("projection after the release: %+v", projection)
		}
		replay, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil || replay.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || replay.VmId != created.VmId {
			t3.t.Fatalf("replayed create after the stop: %+v, %v", replay, err)
		}
		if creates, deletes := fixture.provider.counts(); creates != 1 || deletes != 1 || fixture.read().HoldsNanoUsd != 0 {
			t3.t.Fatalf("provider calls: %d creates, %d deletes", creates, deletes)
		}
		want := computeT3EnclaveJournal(
			protocol.EnclaveState_ENCLAVE_STATE_REQUESTED, protocol.EnclaveState_ENCLAVE_STATE_CREATING,
			protocol.EnclaveState_ENCLAVE_STATE_STOPPING, protocol.EnclaveState_ENCLAVE_STATE_STOPPED,
		)
		if got := fixture.journal(ref); got != want {
			t3.t.Fatalf("journal: got %s, want %s", got, want)
		}
	})
}

// A create whose answer was lost keeps its enclave from starting and counts against the network's limit until the
// provider's list settles it: never while a room nobody owns is listed, and beside a running enclave whose own room is.
func TestComputeEnclaveOrchestratorSettlesALostCreateOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 40_000)
		fixture.provider.loseCreate = true
		lostRequest := fixture.launch()
		lost, err := fixture.orchestrator.Create(t3.ctx, lostRequest)
		if !errors.Is(err, computeservice.ErrEnclaveRoomUnknown) || lost.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || lost.VmGone {
			t3.t.Fatalf("the lost create: %+v, %v", lost, err)
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != 0 {
			t3.t.Fatalf("the lost create still holds: %+v", projection)
		}
		ref := computeT3EnclaveRef(lostRequest)
		read := func() *computeservice.EnclaveRecord {
			t3.t.Helper()
			record, err := fixture.store.Read(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			return record
		}
		// before the wait has passed
		if standing, err := fixture.orchestrator.ReconcileRoomList(t3.ctx); err != nil || len(standing) != 0 || read().VmGone {
			t3.t.Fatalf("a create still on its way was settled: %v, %v, %+v", standing, err, read())
		}

		later := fixture.newOrchestrator(computeT3LaterClock{offset: fixture.enclaveSettings.LostRoomWait + time.Minute})
		func() {
			fixture.provider.stateLock.Lock()
			defer fixture.provider.stateLock.Unlock()
			fixture.provider.rooms["t3-unowned-room"] = computeservice.ComputeVmRunning
		}()
		if _, err := later.ReconcileRoomList(t3.ctx); err != nil || read().VmGone {
			t3.t.Fatalf("a create was settled beside a room nobody owns: %v, %+v", err, read())
		}
		if err := fixture.provider.DeleteVm(t3.ctx, "t3-unowned-room"); err != nil {
			t3.t.Fatal(err)
		}
		if standing, err := later.ReconcileRoomList(t3.ctx); err != nil || len(standing) != 0 {
			t3.t.Fatalf("the list: %v, %v", standing, err)
		}
		if settled := read(); !settled.VmGone || settled.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || settled.VmId != "" {
			t3.t.Fatalf("the lost create is still open: %+v", settled)
		}
		removed, err := fixture.orchestrator.Delete(t3.ctx, ref)
		if err != nil || removed.State != protocol.EnclaveState_ENCLAVE_STATE_DELETED || removed.RemovedTime.IsZero() {
			t3.t.Fatalf("the removal after it: %+v, %v", removed, err)
		}
		if creates, deletes := fixture.provider.counts(); creates != 1 || deletes != 1 {
			t3.t.Fatalf("provider calls: %d creates, %d deletes", creates, deletes)
		}
	})
}

// A first hold the balance cannot cover fails the incarnation before any provider call; the network's enclave limit
// refuses a second launch before its row; and another owner's Redis lease keeps a transition from committing.
func TestComputeEnclaveOrchestratorRefusalsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 1_000)
		unfunded := fixture.launch()
		failed, err := fixture.orchestrator.Create(t3.ctx, unfunded)
		if !errors.Is(err, computeservice.ErrEnclaveFirstHold) || errors.Is(err, computeservice.ErrEnclaveConflict) ||
			failed == nil || failed.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !failed.VmGone ||
			failed.StateCause != computeservice.EnclaveCauseFirstHold || failed.VmId != "" {
			t3.t.Fatalf("an unfunded create: %+v, %v", failed, err)
		}
		if creates, _ := fixture.provider.counts(); creates != 0 || fixture.read().HoldsNanoUsd != 0 {
			t3.t.Fatalf("an unfunded create reached the provider or held: %d creates", creates)
		}
		if hold := fixture.firstInterval(failed); hold != nil && hold.State != model.ComputeOpStateVoid {
			t3.t.Fatalf("the refused hold's row: %+v", hold)
		}

		fixture.credit(model.ComputeLotKindPurchase, 20_000, fixture.redisNow().Add(-time.Hour), nil)
		fixture.rebuildFromLedger()
		first := fixture.launch()
		first.AccountCpuMaxCount = 1
		created, err := fixture.orchestrator.Create(t3.ctx, first)
		if err != nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("a create within the limit: %+v, %v", created, err)
		}
		second := fixture.launch()
		second.AccountCpuMaxCount = 1
		if _, err := fixture.orchestrator.Create(t3.ctx, second); !errors.Is(err, computeservice.ErrEnclaveLimit) {
			t3.t.Fatalf("a create past the account's limit: %v", err)
		}
		if rows := t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id = $1`, second.Spec.EnclaveId); rows != 0 {
			t3.t.Fatalf("a refused create left %d rows", rows)
		}
		if creates, _ := fixture.provider.counts(); creates != 1 || fixture.read().HoldsNanoUsd != 6_000 {
			t3.t.Fatalf("a refused create reached the provider or held: %d creates", creates)
		}

		ref := computeT3EnclaveRef(first)
		key := computeservice.ComputeEnclaveRedisKey(ref.EnclaveId) + ":lease"
		other := []byte("another broker replica")
		if held, err := t3.redis.SetIfAbsent(t3.ctx, key, other, fixture.enclaveSettings.LeaseLifetime); err != nil || !held {
			t3.t.Fatalf("plant the other owner's lease: %v, %v", held, err)
		}
		if _, err := fixture.orchestrator.Transition(t3.ctx, ref, protocol.EnclaveState_ENCLAVE_STATE_ATTESTING); !errors.Is(err, computeservice.ErrEnclaveLease) {
			t3.t.Fatalf("a transition under another owner's lease: %v", err)
		}
		if record, err := fixture.orchestrator.Read(t3.ctx, ref); err != nil || record.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("the record under another owner's lease: %+v, %v", record, err)
		}
		if deleted, err := t3.redis.CompareAndDelete(t3.ctx, key, other); err != nil || !deleted {
			t3.t.Fatalf("drop the other owner's lease: %v, %v", deleted, err)
		}
		if attesting, err := fixture.orchestrator.Transition(t3.ctx, ref, protocol.EnclaveState_ENCLAVE_STATE_ATTESTING); err != nil ||
			attesting.State != protocol.EnclaveState_ENCLAVE_STATE_ATTESTING {
			t3.t.Fatalf("a transition once the lease is free: %+v, %v", attesting, err)
		}
		if lease, found, err := t3.redis.Get(t3.ctx, key); err != nil || found {
			t3.t.Fatalf("the orchestrator left its lease: %q, %v", lease, err)
		}
	})
}
