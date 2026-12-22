//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted storage of the compute plans (DESIGN-COMPUTE §48.11) over the world's real EVS, GKM, API, ledger and
// stores: what TIER-26 to TIER-29 share. A GB is a megabyte of sealed bytes here (tierReserveGb), in the ledger's settings
// and in the uploading devices', so a case's 30 GB is 30 MB on the private stores and every credit figure is the case's
// own. taskworker's EVS jobs and the ledger's hourly jobs run through their shipped entry points, hour by hour, on a
// clock the test moves; the devices, the services and their tokens keep wall time.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const tierReserveGb = int64(1_000_000)

// How long evs gathers what a network stored and deleted before it reports it: short, so a case reads the count soon.
const tierReserveUsageWindow = 2 * time.Second

// The contents whose sealed segments are the case's GB: padding adds about 2.7 percent.
const (
	tierReserve10Gb = int64(9_730_000)
	tierReserve30Gb = int64(29_200_000)
	tierReserve40Gb = int64(38_900_000)
)

type tierReserveArgs struct {
	seed uint64
	// the file format's gate as sidecar.yml writes it
	format2 string
	// the bytes the ledger counts as a GB, zero for its own
	gbByteCount int64
	// more lines of sidecar.yml
	yaml []string
	// evs's own purge deletes, as on a store whose build passed the settle cases
	purges bool
}

// The world of a storage case.
type tierReserveWorld struct {
	*computeLedgerWorld
	space *sdk.NetworkSpace
	seed  uint64
	jobs  *tierReserveEvsJobs
	// writes made, which seed each one's content
	writeCount uint64
	// what no store, service or log may hold: each upload's path and the text its content starts with
	privacy *sidecartest.PrivacyCapture
}

// Opens the SDK's world with the compute routes mounted, and the ledger's jobs on the case's price. Its caller closes
// it, or releases it where something else closes the ledger's world.
func newTierReserveWorld(t testing.TB, args *tierReserveArgs) *tierReserveWorld {
	t.Helper()
	shared, space := newUserSdkWorld(t, func(settings *WorldSettings) {
		settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool {
			return strings.HasPrefix(line, "  format2:")
		})
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, args.format2,
			"  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, args.yaml...)
		settings.EvsUsageWindow = tierReserveUsageWindow
		if args.purges {
			settings.EvsStore = func(store sidecar.BlobStore) sidecar.BlobStore { return userStoreRetentionBlobs{store} }
		}
		configureComputeLedgerWorld(settings, "")
	})
	world := &tierReserveWorld{computeLedgerWorld: attachComputeLedgerWorld(t, shared), space: space, seed: args.seed}
	world.privacy = shared.T3().Net().Capture()
	if args.gbByteCount != 0 {
		world.settings.StorageGbByteCount = args.gbByteCount
	}
	jobSettings := work.DefaultComputeJobSettings()
	jobSettings.Ledger = world.settings
	world.closes = append(world.closes, work.InstallComputeJobDeps(&work.ComputeJobDeps{Settings: jobSettings, StorageSampler: tierReserveSampler{}}))
	jobs, err := newTierReserveEvsJobs(t.Context(), t, shared)
	if err != nil {
		world.Close()
		t.Fatalf("prepare taskworker's EVS jobs: %v", err)
	}
	world.jobs = jobs
	return world
}

// Ends what stands beside the ledger's world.
func (self *tierReserveWorld) release() {
	self.jobs.close()
	self.space.Close()
}

func (self *tierReserveWorld) close() {
	self.release()
	self.Close()
}

// The devices' price of the same scale as the ledger's.
func tierReserveDevice(_ string, settings *sidecar.SidecarSettings) {
	settings.UserRoot = userStoreLabelRoot
	if settings.Compute == nil {
		settings.Compute = sidecar.DefaultComputeClientSettings()
	}
	settings.Compute.StoragePrice.GbByteCount = tierReserveGb
}

// taskworker's sample of the hosted store, over the same model read.
type tierReserveSampler struct{}

func (tierReserveSampler) StorageSample(ctx context.Context, after *operator.Id, limit int) (samples []*computeledger.ComputeStorageSample, returnErr error) {
	server.HandleError(func() {
		var serverAfter *server.Id
		if after != nil {
			id := server.Id(*after)
			serverAfter = &id
		}
		page, err := model.NetworkStorageChargeSampleNetworks(ctx, serverAfter, limit)
		if err != nil {
			returnErr = err
			return
		}
		for _, sample := range page {
			samples = append(samples, &computeledger.ComputeStorageSample{NetworkId: operator.Id(sample.NetworkId), StoredByteCount: sample.StoredByteCount})
		}
	}, func(err error) {
		returnErr = err
	})
	return
}

// What networkId's account and storage reserve hold in PostgreSQL after an hour.
type tierReserveHour struct {
	at        time.Time
	heldBytes int64
	target    int64
	amount    int64
	drawn     int64
	returned  int64
	settled   int64
}

func (self *tierReserveWorld) storageHour(ctx context.Context, networkId server.Id) tierReserveHour {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	hour := tierReserveHour{at: self.clock.Now()}
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		reserve, err := computemodel.ComputeStorageReserveInTx(self.env, ctx, tx, operator.Id(networkId))
		if err != nil {
			return err
		}
		account, err := computemodel.ComputeAccountInTx(self.env, ctx, tx, operator.Id(networkId))
		if err != nil || account == nil {
			return errors.Join(err, errors.New("the network has no compute account"))
		}
		hour.settled = account.SettledNanoUsd
		if reserve != nil {
			hour.amount, hour.drawn = reserve.AmountNanoUsd, reserve.DrawnNanoUsd
			if reserve.TargetNanoUsd != nil {
				hour.target = *reserve.TargetNanoUsd
			}
			if reserve.HeldBytes != nil {
				hour.heldBytes = *reserve.HeldBytes
			}
			if reserve.ReturnedNanoUsd != nil {
				hour.returned = *reserve.ReturnedNanoUsd
			}
		}
		return nil
	}); err != nil {
		self.t.Fatalf("read the account and its storage reserve: %v", err)
	}
	return hour
}

// Runs one of the ledger's jobs as taskworker does, until it has no more to do.
func (self *tierReserveWorld) runLedgerJob(ctx context.Context, name string, args []byte) {
	self.t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		self.t.Fatalf("no logic is registered for %s", name)
	}
	for {
		next, err := job.Run(ctx, args)
		if err != nil {
			self.t.Fatalf("run %s: %v", name, err)
		}
		if next == nil {
			return
		}
		args = next
	}
}

// Moves every job to the next full hour: EVS's jobs due by then, then the storage charge of the hour that ended and
// its settlement, twice each, since the queue may deliver a job again.
func (self *tierReserveWorld) nextHour(ctx context.Context, networkId server.Id) tierReserveHour {
	self.t.Helper()
	at := self.clock.Now().Truncate(time.Hour).Add(time.Hour)
	self.jobs.runTo(ctx, at)
	self.clock.AdvanceTo(at.Add(time.Minute))
	shard := work.ComputeSettleJobArgs(computemodel.ComputeOpShard(self.settings, operator.Id(networkId)))
	for range 2 {
		self.runLedgerJob(ctx, work.ComputeJobStorage, nil)
		self.runLedgerJob(ctx, work.ComputeJobSettle, shard)
	}
	return self.storageHour(ctx, networkId)
}

// Starts EVS's jobs and lets the first night count what is stored: the closing job asks for the count once its retry
// interval has passed.
func (self *tierReserveWorld) startNight(ctx context.Context) {
	self.t.Helper()
	self.jobs.start(ctx)
	self.jobs.runTo(ctx, self.clock.Now())
	self.clock.Advance(evsservice.DefaultNightlyPassSettings().NightlyCloseRetryInterval + time.Second)
	self.jobs.runTo(ctx, self.clock.Now())
}

// Meters amount of a device's inference at the ledger's time, wherever the case has moved it: Redis stamps the hold
// with its own.
func (self *tierReserveWorld) spend(ctx context.Context, device *sidecart3.T3Device, amount int64) {
	self.t.Helper()
	settlement, err := self.prepareInference(ctx, device, amount)
	if err != nil {
		self.t.Fatalf("hold %d nano-USD of inference: %v", amount, err)
	}
	self.clock.AdvanceTo(settlement.Outcome.EndTime)
	settlement.Outcome.EndTime, settlement.Outcome.SettleTime = self.clock.Now(), self.clock.Now()
	if err := self.reportInference(ctx, settlement, true); err != nil {
		self.t.Fatal(err)
	}
}

// Publishes a catalog with nothing in it, without which the API answers no plan.
func (self *tierReserveWorld) publishCatalog(ctx context.Context) {
	self.t.Helper()
	publishEnclaveFixtureCatalog(ctx, &computeLedgerStripeFixture{computeLedgerWorld: self.computeLedgerWorld})
}

// The segments an act adds to a repo, by key.
func (self *tierReserveWorld) added(ctx context.Context, repoId sidecar.Id, act func()) map[string]int64 {
	self.t.Helper()
	before := userStoreRetentionSegments(ctx, self.t, &self.jobs.host, repoId)
	act()
	after := userStoreRetentionSegments(ctx, self.t, &self.jobs.host, repoId)
	maps.DeleteFunc(after, func(key string, _ int64) bool {
		_, stood := before[key]
		return stood
	})
	if len(after) == 0 {
		self.t.Fatal("the act stored no segment")
	}
	return after
}

func tierReserveByteCount(segments map[string]int64) int64 {
	sum := int64(0)
	for _, byteCount := range segments {
		sum += byteCount
	}
	return sum
}

// What ur prints before an upload of gb, at the price of the bytes the store then took: the padding of an upload's
// segments moves the credits a little from one seed to the next.
func (self *tierReserveWorld) estimate(gb int64, added map[string]int64) string {
	self.t.Helper()
	price := sidecar.DefaultComputeStoragePrice()
	price.GbByteCount = tierReserveGb
	text := price.EstimateText(price.Estimate(tierReserveByteCount(added)))
	if !strings.HasPrefix(text, fmt.Sprintf("This adds about %d GB: ", gb)) {
		self.t.Fatalf("the upload stored %d bytes, not the case's %d GB", tierReserveByteCount(added), gb)
	}
	return text
}

// The reserve a count of held bytes needs (§48.11): 0.05 credits a GB-month for 720 of 730 hours.
func (self *tierReserveWorld) storageTarget(byteCount int64) int64 {
	return self.settings.StorageRetentionTargetNanoUsd(byteCount)
}

// Waits until the usage batches of every committed push have reached the network's stored count.
func (self *tierReserveWorld) awaitStored(ctx context.Context, networkId server.Id) int64 {
	self.t.Helper()
	return self.awaitStoredBeside(ctx, networkId, 0)
}

// awaitStored once a night has counted unadopted bytes no push refers to, which the read of the stores leaves out.
func (self *tierReserveWorld) awaitStoredBeside(ctx context.Context, networkId server.Id, unadopted int64) int64 {
	self.t.Helper()
	nightly, err := newWorldNightlyCount(self.World)
	if err != nil {
		self.t.Fatal(err)
	}
	defer nightly.close()
	stored, counted := int64(0), int64(0)
	if err := controlPlaneAwait(ctx, time.Minute, 200*time.Millisecond, func() (bool, error) {
		var err error
		if stored, err = worldNetworkStoredByteCount(ctx, networkId); err != nil {
			return false, err
		}
		if counted, err = nightly.storedByteCount(ctx, networkId); err != nil {
			return false, err
		}
		return 0 < stored && stored == counted+unadopted, nil
	}); err != nil {
		self.t.Fatalf("the usage count of %d bytes never met the %d the stores hold: %v", stored, counted+unadopted, err)
	}
	return stored
}

// Uploads size bytes nothing compresses, from the case's seed.
func (self *tierReserveWorld) upload(ctx context.Context, repo *sidecar.EvsRepo, path string, size int64, versioning string) ([]byte, *sidecar.EvsWriteResult, error) {
	body := self.content(size)
	written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: size, Versioning: versioning})
	return body, written, err
}

func (self *tierReserveWorld) content(size int64) []byte {
	self.writeCount += 1
	var seed [32]byte
	copy(seed[:], fmt.Appendf(nil, "%d/%d", self.seed, self.writeCount))
	body := make([]byte, size)
	// a seeded generator, so a failing seed replays the same bytes
	if _, err := rand.NewChaCha8(seed).Read(body); err != nil {
		self.t.Fatal(err)
	}
	copy(body, self.privacy.CanaryText("uploaded content"))
	return body
}

// A path no service may read.
func (self *tierReserveWorld) path(folder string) string {
	return folder + "/" + self.privacy.CanaryText("uploaded path") + ".bin"
}

// Nothing a server stored, carried or logged holds a path or a content of the case.
func (self *tierReserveWorld) requirePrivate() {
	self.t.Helper()
	for _, finding := range self.privacy.Scan() {
		self.t.Errorf("privacy: %v", finding)
	}
}

// taskworker's EVS jobs over the world's stores: the nightly pass with its count and orphan collection, the hourly
// evacuation with its sweep, the daily reconcile and the shreds it queues, each as its task's function runs it. The
// clock their eligibility reads can move ahead of wall time; pacing and lease waits keep real time.
type tierReserveEvsJobs struct {
	t      testing.TB
	host   sidecar.ServiceHost
	clock  *tierReserveJobClock
	tasks  *sidecartest.FakeTasks
	errs   chan error
	closes []func()
}

// Wall time with an offset the test raises between runs.
type tierReserveJobClock struct {
	sidecar.RealClock
	offset atomic.Int64
}

func (self *tierReserveJobClock) Now() time.Time {
	return self.RealClock.Now().Add(time.Duration(self.offset.Load()))
}

func newTierReserveEvsJobs(ctx context.Context, t testing.TB, world *World) (_ *tierReserveEvsJobs, returnErr error) {
	t.Helper()
	clock := &tierReserveJobClock{}
	self := &tierReserveEvsJobs{t: t, clock: clock, errs: make(chan error, 64)}
	defer func() {
		if returnErr != nil {
			self.close()
		}
	}()
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		return nil, err
	}
	self.closes = append(self.closes, worker.close)
	quota, endQuota, err := world.blockQuota(server.InternalGateCallerEvs)
	if err != nil {
		return nil, err
	}
	self.closes = append(self.closes, endQuota)
	gate, closeGate, err := world.T3().AddGate("tier-evs-jobs")
	if err != nil {
		return nil, err
	}
	self.closes = append(self.closes, closeGate)
	budget, stopBudget := userStoreRetentionBudget(ctx, t, worker.host)
	self.closes = append(self.closes, stopBudget)
	self.tasks = sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)
	self.host = *worker.host
	self.host.Clock, self.host.Tasks, self.host.Budget, self.host.Quota = clock, self.tasks, budget, quota
	self.host.Blobs = userStoreRetentionBlobs{worker.host.Blobs}

	host, settings, deletions := &self.host, evsservice.DefaultEvsSettings(), evsservice.NewAclEvsAuthState(gate, nil)
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	self.register(evsservice.EvsNightlyTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunNightlyPass(ctx, host, &evsservice.NightlyPassDeps{EvsSettings: settings}, args)
		return err
	})
	self.register(evsservice.EvsNightlyCloseTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunNightlyClose(ctx, host, &evsservice.NightlyCloseDeps{Counts: tierReserveNightlyCounts{}}, args)
		return err
	})
	self.register(evsservice.EvsEvacuateTaskName, func(ctx context.Context, args []byte) error {
		deps := &evsservice.EvacuatorDeps{EvsSettings: settings, Format2: evsservice.NewFormat2Gate(host)}
		if len(args) == 0 {
			_, err := evsservice.RunEvacuation(ctx, host, deps, args)
			return err
		}
		usage, err := sidecar.NewQuotaUsageBatcher(ctx, host, sidecar.QuotaProducerTaskworker, nil)
		if err != nil {
			return err
		}
		defer usage.Close()
		deps.Usage = usage
		if deps.Drops, err = evsservice.NewDropTable(host, evsservice.NewBudgetedBlobs(host.Blobs), nil, nil); err != nil {
			return err
		}
		if _, err = evsservice.RunEvacuation(ctx, host, deps, args); err != nil {
			return err
		}
		return usage.Drain(ctx)
	})
	self.register(evsservice.EvsSweepTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunSweepTask(ctx, host, &evsservice.SweepDeps{EvsSettings: settings, Format2: evsservice.NewFormat2Gate(host)}, args)
		return err
	})
	self.register(evsservice.EvsReconcileTaskName, func(ctx context.Context, args []byte) error {
		if err := self.tasks.Schedule(ctx, &sidecar.TaskRequest{
			Name: evsservice.EvsReconcileTaskName, OnceKey: evsservice.EvsReconcileTaskName, RunAt: clock.Now().Add(24 * time.Hour),
		}); err != nil {
			return err
		}
		_, err := evsservice.RunReconcile(ctx, host, &evsservice.EvsReconcileDeps{Deletions: deletions, Settings: settings})
		return err
	})
	self.register(evsservice.EvsShredTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunShred(ctx, host, &evsservice.EvsShredDeps{
			ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
				return gkmservice.ShredGroup(ctx, host, cluster, repoId, final, nil)
			},
			Deletions: deletions,
			Settings:  settings,
		}, args)
		return err
	})
	return self, nil
}

// Binds a job, keeping what a run answers: the queue retries an error, and the case must not pass on one.
func (self *tierReserveEvsJobs) register(name string, run func(ctx context.Context, args []byte) error) {
	self.tasks.Register(name, func(ctx context.Context, args []byte) error {
		err := run(ctx, args)
		if err != nil {
			select {
			case self.errs <- fmt.Errorf("%s at %s: %w", name, self.clock.Now().UTC().Format(time.RFC3339), err):
			default:
			}
		}
		return err
	})
}

// Queues each chain's first run now, as taskworker does at its start.
func (self *tierReserveEvsJobs) start(ctx context.Context) {
	self.t.Helper()
	now := self.clock.Now()
	for _, request := range []*sidecar.TaskRequest{
		evsservice.EvsNightlyStartTaskRequest(now),
		evsservice.EvsEvacuateStartTaskRequest(now),
		{Name: evsservice.EvsReconcileTaskName, OnceKey: evsservice.EvsReconcileTaskName, RunAt: now},
	} {
		if err := self.tasks.Schedule(ctx, request); err != nil {
			self.t.Fatal(err)
		}
	}
}

// Runs every job due by at with the jobs' clock there.
func (self *tierReserveEvsJobs) runTo(ctx context.Context, at time.Time) {
	self.t.Helper()
	if offset := time.Until(at); time.Duration(self.clock.offset.Load()) < offset {
		self.clock.offset.Store(int64(offset))
	}
	for {
		count, err := self.tasks.RunDue(ctx)
		if err != nil {
			self.t.Fatalf("run the EVS jobs due at %s: %v", at, err)
		}
		select {
		case err := <-self.errs:
			self.t.Fatal(err)
		default:
		}
		if count == 0 {
			return
		}
	}
}

func (self *tierReserveEvsJobs) close() {
	for _, close := range slices.Backward(self.closes) {
		close()
	}
	self.closes = nil
}

// The nightly closing job's counts, as taskworker writes them.
type tierReserveNightlyCounts struct{}

func (tierReserveNightlyCounts) SetStoredByteCount(ctx context.Context, networkId sidecar.Id, storedByteCount int64) (returnErr error) {
	server.HandleError(func() {
		returnErr = model.SetNetworkStoredByteCount(ctx, server.Id(networkId), storedByteCount)
	}, func(err error) { returnErr = err })
	return
}

func (tierReserveNightlyCounts) NetworkIdsWithStoredByteCount(ctx context.Context, after *sidecar.Id, limit int) (networkIds []sidecar.Id, returnErr error) {
	server.HandleError(func() {
		var serverAfter *server.Id
		if after != nil {
			id := server.Id(*after)
			serverAfter = &id
		}
		page, err := model.NetworkIdsWithStoredByteCount(ctx, serverAfter, limit)
		returnErr = err
		for _, networkId := range page {
			networkIds = append(networkIds, sidecar.Id(networkId))
		}
	}, func(err error) { returnErr = err })
	return
}

// The balance the app reads, as T7 does.
func tierReserveAppBalance(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeBalance {
	t.Helper()
	answer, err := app.Compute().Balance()
	if err != nil {
		t.Fatalf("read the balance in the app: %v", err)
	}
	balance := &sidecar.ComputeBalance{}
	if err := json.Unmarshal([]byte(answer), balance); err != nil {
		t.Fatalf("decode the app's balance %s: %v", answer, err)
	}
	return balance
}

// Every storage charge row the app lists, newest page first.
func tierReserveAppStorageCharges(t testing.TB, app *sdk.Sidecar) []*sidecar.ComputeChargeRow {
	t.Helper()
	charges := []*sidecar.ComputeChargeRow{}
	cursor := ""
	for {
		request, err := json.Marshal(map[string]string{"cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := app.Compute().Charges(string(request))
		if err != nil {
			t.Fatalf("read the charges in the app: %v", err)
		}
		view := &sidecar.ComputeChargesView{}
		if err := json.Unmarshal([]byte(answer), view); err != nil {
			t.Fatalf("decode the app's charges: %v", err)
		}
		for _, row := range view.Charges {
			if row.Charge.Kind == sidecar.ComputeChargeKindStorage {
				charges = append(charges, row.Charge)
			}
		}
		if view.NextCursor == "" || view.NextCursor == cursor {
			return charges
		}
		cursor = view.NextCursor
	}
}

// A device whose power fails between its upload and its push: every segment reaches EVS and the push never does.
func (self *tierReserveWorld) uploadWithoutPush(parent context.Context, repo *sidecar.EvsRepo, path string, size int64) {
	self.t.Helper()
	ctx, powerFails := context.WithCancel(parent)
	defer powerFails()
	block := self.Block(WorldBlockEvs)
	lb := &worldLb{block: block}
	api := self.T3().Api()
	stopped := make(chan struct{}, 1)
	serve := func(handler http.Handler) {
		self.t.Helper()
		if err := api.ServeService(block.service, nil); err != nil {
			self.t.Fatal(err)
		}
		if err := api.ServeService(block.service, handler); err != nil {
			self.t.Fatal(err)
		}
	}
	serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/push") {
			select {
			case stopped <- struct{}{}:
			default:
			}
			powerFails()
			http.Error(w, "the device went away", http.StatusBadGateway)
			return
		}
		lb.ServeHTTP(w, r)
	}))
	defer serve(lb)
	if _, written, err := self.upload(ctx, repo, path, size, ""); err == nil {
		self.t.Fatalf("the interrupted upload committed: %+v", written)
	}
	select {
	case <-stopped:
	default:
		self.t.Fatal("the upload ended before the device reached its push")
	}
}

// Reads a scheduled run of a case, nil outside the runner.
type tierReserveQualification struct {
	id    string
	seed  uint64
	chaos bool
}

func readTierReserveQualification(t *testing.T, id string) *tierReserveQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &tierReserveQualification{seed: 1}
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || chaos != "0" || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the stack in its default variant, without chaos, from a canonical decimal seed", id)
	}
	return &tierReserveQualification{id: id, seed: seed}
}

func (self *tierReserveQualification) report(t *testing.T) {
	t.Helper()
	if self.id == "" || t.Failed() || t.Skipped() {
		return
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":"%d","chaos":false,"faults":0}`, self.id, self.seed)
}

// The device's repo client.
func tierReserveRepo(t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id) *sidecar.EvsRepo {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return client.Repo(repoId)
}

// The refusal a write gets where the balance cannot fund its storage, on the device or at EVS.
func requireTierReserveUnfunded(t testing.TB, written *sidecar.EvsWriteResult, err error) {
	t.Helper()
	refused, ok := sidecar.EvsErrorOf(err)
	if written != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota.GetLimitKey() != "compute_balance" || !refused.Quota.GetUpgrade() || !strings.Contains(refused.Error(), "insufficient_quota") {
		t.Fatalf("the write was not refused by the compute balance: %+v, %v", written, err)
	}
}

func readTierReserveBalance(ctx context.Context, t testing.TB, client *sidecar.ComputeClient) *sidecar.ComputeBalance {
	t.Helper()
	balance, err := client.BalanceView(ctx)
	if err != nil {
		t.Fatalf("read the balance: %v", err)
	}
	return balance
}

// A member of a Team with a laptop.
func addTierReserveMember(ctx context.Context, t testing.TB, team *WorldTeam, name string, role bridge.MemberRole, configure func(string, *sidecar.SidecarSettings)) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := team.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], person.Email, role)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s joins: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, team.Owner.Devices()[0], member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: member.Root, MemberId: member.MemberId, Count: 1, Name: name, Settings: configure})
	if err != nil {
		t.Fatalf("enroll %s's laptop: %v", name, err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatalf("admit %s's laptop: %v", name, err)
	}
	return member, devices[0]
}
