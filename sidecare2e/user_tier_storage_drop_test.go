//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A dropped history's last days, for the TIER storage cases: the app's preview and confirmation, then the worker's
// evacuation and drop job at the case's own time. The store's objects, holds and tables are the running evs's.

package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"

	"github.com/urnetwork/server/sidecart3"
)

// The worker that evacuates and deletes for one network's repos.
type userTierStorageRetention struct {
	t         testing.TB
	world     *userTierStorageWorld
	worker    *evsConcurrencyWorker
	host      sidecar.ServiceHost
	locks     evsservice.DropLockView
	format2   evsservice.Format2Gate
	table     *evsservice.DropTable
	settings  *evsservice.EvsSettings
	closeGate func()
	stop      func()
}

// Opens the worker over the world's stores with its write budget running.
func newUserTierStorageRetention(ctx context.Context, t testing.TB, world *userTierStorageWorld) *userTierStorageRetention {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world.World)
	if err != nil {
		t.Fatal(err)
	}
	budget, stop := userStoreRetentionBudget(ctx, t, worker)
	gate, closeGate, err := world.T3().AddGate("tier-storage-retention")
	if err != nil {
		t.Fatal(err)
	}
	self := &userTierStorageRetention{t: t, world: world, worker: worker, host: *worker.host, settings: evsservice.DefaultEvsSettings(),
		locks: evsservice.NewAclDropLocks(gate), closeGate: closeGate, stop: stop}
	self.host.Budget = budget
	self.host.Blobs = userStoreRetentionBlobs{self.host.Blobs}
	self.format2 = evsservice.NewFormat2Gate(&self.host)
	if self.format2.DropMode() != sidecar.Format2On {
		t.Fatal("the retention worker does not see the drop gate on")
	}
	if self.table, err = evsservice.NewDropTable(&self.host, evsservice.NewBudgetedBlobs(self.host.Blobs), nil, nil); err != nil {
		t.Fatal(err)
	}
	return self
}

// Ends the gate, the jobs and their worker.
func (self *userTierStorageRetention) close() {
	self.closeGate()
	self.stop()
	self.worker.close()
}

// The worker's host at the ledger's time, so evs and the ledger live the same day.
func (self *userTierStorageRetention) hostNow() *sidecar.ServiceHost {
	host := self.host
	host.Clock = userStoreRetentionClock{offset: time.Until(self.world.clock.Now())}
	return &host
}

// One evacuation pass over the repo's cluster at the case's time, as the worker makes through the day.
func (self *userTierStorageRetention) evacuate(ctx context.Context, repoId sidecar.Id) {
	self.t.Helper()
	clusterId, err := self.worker.repoClusterId(ctx, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	evacuator, err := evsservice.NewEvacuator(self.hostNow(), &evsservice.EvacuatorDeps{EvsSettings: self.settings, Format2: self.format2, Drops: self.table})
	if err != nil {
		self.t.Fatal(err)
	}
	if result, err := evacuator.Run(ctx, clusterId); err != nil || result == nil {
		self.t.Fatalf("evacuate the store's batches: %+v, %v", result, err)
	}
}

// One run of the repo's drop job at the case's time.
func (self *userTierStorageRetention) runDrops(ctx context.Context, repoId sidecar.Id) *evsservice.DropJobResult {
	self.t.Helper()
	clusterId, err := self.worker.repoClusterId(ctx, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	host := self.hostNow()
	resolver, err := evsservice.NewDropResolve(host, &evsservice.DropResolveDeps{EvsSettings: self.settings})
	if err != nil {
		self.t.Fatal(err)
	}
	marker, err := evsservice.NewDropMark(host, &evsservice.DropMarkDeps{EvsSettings: self.settings})
	if err != nil {
		self.t.Fatal(err)
	}
	deleter, err := evsservice.NewDropDelete(host, &evsservice.DropDeleteDeps{EvsSettings: self.settings, Format2: self.format2})
	if err != nil {
		self.t.Fatal(err)
	}
	job, err := evsservice.NewDropJob(host, &evsservice.DropJobDeps{
		Resolver: resolver, Marker: marker, Verifier: userStoreRetentionVerifier{}, Deleter: deleter,
		Locks: self.locks, Format2: self.format2, EvsSettings: self.settings,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	result, err := job.Run(ctx, clusterId, repoId)
	if err != nil || result == nil {
		self.t.Fatalf("run the repo's drop job: %+v, %v", result, err)
	}
	return result
}

// Drops path's history as the person does in the app: the preview the store answers, then its typed confirmation.
// Returns the drop and what the preview said it frees.
func (self *userTierStorageRetention) drop(ctx context.Context, phone *userSdkPhone, repoId sidecar.Id, path string, versionCount int64) (sidecar.Id, *sdk.SidecarDropPreview) {
	self.t.Helper()
	appId := userTierStorageAppId(self.t, repoId)
	evs := phone.app.GetEvs()
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := self.worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
		finished <- err
	}()
	callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
	evs.DropHistoryPreview(appId, path, false, callback)
	preview := userStoreAwait(ctx, self.t, "preview the history to drop", reply)
	close(done)
	if err := <-finished; err != nil {
		self.t.Fatalf("run the store's dry runs: %v", err)
	}
	if preview == nil || !preview.Ok || !preview.ListMatch || preview.PreviewId == nil || preview.VersionCount != versionCount || preview.SharedBytes != 0 {
		self.t.Fatalf("the app's preview of %s: %+v", path, preview)
	}
	confirmed, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	evs.DropHistory(appId, preview.PreviewId, preview.ConfirmPath, false, confirmed)
	return userStoreRetentionDropId(self.t, userStoreAwait(ctx, self.t, "confirm the drop", result)), preview
}

// Writes count versions of one path on device, each a whole file of the case's size with its own content.
func (self *userTierStorageWorld) writeVersions(ctx context.Context, device *sidecart3.T3Device, repoId sidecar.Id, path string, seed byte, count int) {
	self.t.Helper()
	for index := range count {
		self.writeFile(ctx, device, repoId, path, seed, byte(index))
	}
}

// Runs the repo's evacuation and drop job every hour after cutoff until the drop's deletions end or meet a hold, as
// the worker's chain does, and answers that run. The bytes must be gone within the design's day after the window.
func (self *userTierStorageWorld) collectDrop(ctx context.Context, t testing.TB, retention *userTierStorageRetention, repoId sidecar.Id, cutoff time.Time) *evsservice.DropJobResult {
	t.Helper()
	const horizon = 52 * time.Hour
	// what the job waited for, each once as it came
	waits := []string{}
	for !self.clock.Now().After(cutoff.Add(horizon)) {
		retention.evacuate(ctx, repoId)
		result := retention.runDrops(ctx, repoId)
		if result.Moved[evsservice.DropStateDone] != 0 || result.Moved[evsservice.DropStateHeld] != 0 {
			t.Logf("the drop's segments left the count %s after its window", self.clock.Now().Sub(cutoff).Truncate(time.Minute))
			return result
		}
		now := self.clock.Now().Sub(cutoff).Truncate(time.Minute)
		if waited := fmt.Sprintf("round %d waits for %q, moved %v", result.Round, result.Waiting, result.Moved); len(waits) == 0 || !strings.HasSuffix(waits[len(waits)-1], waited) {
			waits = append(waits, fmt.Sprintf("%s: %s", now, waited))
		}
		self.clock.AdvanceTo(self.clock.Now().Add(time.Hour))
	}
	t.Fatalf("the drop deleted nothing within %s of its window:\n%s", horizon, strings.Join(waits, "\n"))
	return nil
}

// The app's id of a repo.
func userTierStorageAppId(t testing.TB, repoId sidecar.Id) *sdk.Id {
	t.Helper()
	id, err := sdk.ParseId(repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}
