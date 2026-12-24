//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// Who allots a world's processes the writes of its file store: the loops the taskworker runs in production
// (taskworker/evs_budget_loop.go), one a metadata cluster for the write budget and one for the segment cluster's
// drives, on production's settings. A process that never had an allowance gets no funded P2 (DESIGN 11.13's fallback),
// so without them the fold a PATH_EPOCH push waits for, or the one that makes room in a ref past 255 pushes, is never
// paid for, and no person of a real deployment would see that.

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

// The one drive of a world's file store. Every write wears it by its price, as DESIGN 11.13's cost rows were measured,
// so the loops learn that a priced byte is a byte of the drive. A drive that reported no wear would have them allot four
// times what a cluster like production's takes.
type worldDrive struct {
	redis sidecar.Redis

	stateLock sync.Mutex
	// what each process has written on each cluster, which its report no longer tells once the process is gone
	clusterByteCounts map[string]map[string]int64
}

func newWorldDrive(redis sidecar.Redis) *worldDrive {
	return &worldDrive{redis: redis, clusterByteCounts: map[string]map[string]int64{}}
}

// See evsservice.DriveCounterSource.
func (self *worldDrive) ReadDriveCounters(ctx context.Context, clusterId string) (*evsservice.DriveCounterReading, error) {
	reports, err := evsservice.ReadWriteBudgetReports(ctx, self.redis, clusterId)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	processByteCounts := self.clusterByteCounts[clusterId]
	if processByteCounts == nil {
		processByteCounts = map[string]int64{}
		self.clusterByteCounts[clusterId] = processByteCounts
	}
	for _, report := range reports {
		written := report.P1ByteCount + report.UnfundedByteCount + report.FundedByteCount
		for _, byteCount := range report.P0ByteCounts {
			written += byteCount
		}
		processByteCounts[report.ProcessId] = max(processByteCounts[report.ProcessId], written)
	}
	drive := &evsservice.DriveCounter{DriveId: "world-drive"}
	for _, byteCount := range processByteCounts {
		drive.WrittenByteCount += uint64(byteCount)
	}
	return &evsservice.DriveCounterReading{Drives: []*evsservice.DriveCounter{drive}}, nil
}

// Production's settings for a store with the drives of a larger cluster, for a case that writes more in a burst than
// one drive's writes pay for.
func worldWriteBudgetOf(driveCount int64) *evsservice.BudgetLoopSettings {
	settings := evsservice.DefaultBudgetLoopSettings()
	settings.Budget.DriveByteCount *= driveCount
	return settings
}

// Runs the loops until the world closes, in place of those that run already, whose accounts they take over. settings nil
// takes production's.
func (self *World) AllotWrites(t testing.TB, settings *evsservice.BudgetLoopSettings) {
	t.Helper()
	self.writeBudgetLock.Lock()
	defer self.writeBudgetLock.Unlock()
	if self.stopWriteBudget != nil {
		// a loop gives its cluster's lease up as it ends, and the next takes it at once
		self.stopWriteBudget()
	}
	ctx, cancel := context.WithCancel(self.t3.Context())
	// as the taskworker's, whose gates read sidecar.yml's file_clusters
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Blobs: self.t3.Host().Blobs, ClockCheck: sidecartest.NewFakeClockCheck(nil)})
	if self.drive == nil {
		self.drive = newWorldDrive(host.Redis)
	}
	var loops sync.WaitGroup
	self.stopWriteBudget = func() {
		cancel()
		loops.Wait()
	}
	for _, clusterId := range host.Blobs.MetadataClusterIds() {
		loop, err := evsservice.NewBudgetLoop(host, clusterId, self.drive, nil, settings)
		if err != nil {
			t.Fatalf("the write budget's loop of %s: %v", clusterId, err)
		}
		loops.Go(func() { loop.Run(ctx) })
	}
	segments, err := host.Blobs.SegmentCluster()
	if err != nil {
		t.Fatalf("the segment cluster: %v", err)
	}
	loop, err := evsservice.NewHddLoop(host, segments.ClusterId(), self.drive, nil, nil)
	if err != nil {
		t.Fatalf("the hdd loop of %s: %v", segments.ClusterId(), err)
	}
	loops.Go(func() { loop.Run(ctx) })
}

// Ends the loops, at the world's close.
func (self *World) endWriteBudget() {
	self.writeBudgetLock.Lock()
	defer self.writeBudgetLock.Unlock()
	if self.stopWriteBudget != nil {
		self.stopWriteBudget()
		self.stopWriteBudget = nil
	}
}

// How long the parts of TestE2eWorldAllotsItsWrites may be.
type worldWriteBudgetCase struct {
	// one device's pushes before anything else, and pushes onto a ref another device moved since the pusher read it
	FirstCount int
	MovedCount int
	// one device's pushes past the 255 a ref takes with nothing of it folded
	PushCount int
	// the paths the pushes write again and again
	PathCount int
	// each push, the first after a device left among them
	PushTimeout time.Duration
	Timeout     time.Duration
}

func defaultWorldWriteBudgetCase() *worldWriteBudgetCase {
	return &worldWriteBudgetCase{FirstCount: 40, MovedCount: 20, PushCount: 300, PathCount: 60, PushTimeout: 20 * time.Second, Timeout: 5 * time.Minute}
}

// Waits until the names of the repo's main ref stand in epoch, which a PATH_EPOCH push turns them to once its fold of
// every version before it is paid for. path is a file of the repo.
func awaitWorldPathEpoch(ctx context.Context, t testing.TB, limit time.Duration, device *sidecart3.T3Device, repoId sidecar.Id, path string, epoch uint64) time.Duration {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	awaitPassiveVaultWithinT3(t, ctx, limit, "the repo's names to turn", func(ctx context.Context) (bool, error) {
		// the status tells the head this device last read, and a mapper's push alone reads none
		if _, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard); err != nil {
			return false, err
		}
		status, err := client.Repo(repoId).PathEpochStatus(ctx, sidecar.EvsMainRefName)
		if err != nil {
			return false, err
		}
		return epoch <= status.Current, nil
	})
	return time.Since(started)
}

// A world funds what production funds: the repo's names turn in seconds after a device left, though the PATH_EPOCH push
// waits for a fold of every version before it, and a ref takes more pushes than it holds unfolded.
func TestE2eWorldAllotsItsWrites(t *testing.T) {
	settings := defaultWorldWriteBudgetCase()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, DefaultWorldSettings())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "w", 3, nil)
		if err != nil {
			world.FailProgress(t, "the network", err, nil)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the shared repo", err, nil)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoId)
		push := func(device *sidecart3.T3Device, number int) time.Duration {
			t.Helper()
			client, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			pushing, pushed := context.WithTimeout(ctx, settings.PushTimeout)
			defer pushed()
			content := fmt.Sprintf("%s's page, written %d times\n", device.Name, number)
			started := time.Now()
			if _, err := client.Repo(repoId).Write(pushing, &sidecar.EvsWriteArgs{
				Path: fmt.Sprintf("%s/page-%d.txt", device.Name, number%settings.PathCount), Content: strings.NewReader(content), Size: int64(len(content)),
			}); err != nil {
				world.FailProgress(t, fmt.Sprintf("%s's push %d after %s", device.Name, number, time.Since(started).Round(time.Millisecond)), err, nil)
			}
			return time.Since(started)
		}
		owner, other := network.Clients[0], network.Clients[1]
		shown := func(what string, took []time.Duration) {
			slices.Sort(took)
			t.Logf("%s: %d pushes, the middle one %s, the slowest %s", what, len(took), took[len(took)/2].Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond))
		}
		written := 0
		alone := func(count int) (took []time.Duration) {
			for range count {
				took = append(took, push(owner, written))
				written += 1
			}
			return took
		}
		shown("one device alone", alone(settings.FirstCount))
		moved := []time.Duration{}
		for number := range settings.MovedCount {
			alone(1)
			moved = append(moved, push(other, number))
		}
		shown("onto a ref the other device moved", moved)
		// the next write after a device's removal turns the repo's key, and the writer then turns its names
		leaver := network.Clients[2]
		if _, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: leaver.Sidecar().Identity().SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		}); err != nil {
			world.FailProgress(t, "the third device's removal", err, nil)
		}
		written = settings.PathCount - 1
		shown("a new file after a device left", alone(1))
		t.Logf("the repo's names turned %s after it", awaitWorldPathEpoch(ctx, t, settings.PushTimeout, owner, repoId, owner.Name+"/page-0.txt", 2).Round(time.Millisecond))
		shown("more than a ref holds unfolded", alone(settings.PushCount))
	})
}
