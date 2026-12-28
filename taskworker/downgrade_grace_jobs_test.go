package taskworker

// storage-grace-delete's job in the registry (FS-136): bound among evs's jobs with a start each taskworker start
// queues, its writes priced at the block size bound to its run, and args that name no stage dropped with nothing
// touched; and the pass's QueueDelete, model.QueueDowngradeGraceDelete, queuing that start in the pass's transaction
// through what this package set, so a pass that queues it for many networks, or every hour, leaves one pending start;
// with nothing set it refuses, so the pass counts the network overdue.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/task"
)

func TestDowngradeGraceDeleteJobIsAnEvsJobWithAStart(t *testing.T) {
	var found *evsJob
	for _, job := range evsJobs {
		if job.name == sidecarrestore.DowngradeGraceDeleteJobName {
			found = job
		}
	}
	connect.AssertEqual(t, found != nil, true)
	connect.AssertEqual(t, found.first != nil, true)
	request := found.first(&sidecar.ServiceHost{})
	connect.AssertEqual(t, request.Name, sidecarrestore.DowngradeGraceDeleteJobName)
	connect.AssertEqual(t, request.OnceKey, sidecarrestore.DowngradeGraceDeleteJobName)
	connect.AssertEqual(t, request.RunAt.IsZero(), false)

	// a run prices its writes at the block size bound to it, the block's config's
	bound := evsservice.DefaultEvsSettings()
	bound.PriceBlockByteCount = 2 * bound.PriceBlockByteCount
	deps := downgradeGraceDeleteDeps(withEvsJobSettings(t.Context(), bound), &sidecar.ServiceHost{})
	connect.AssertEqual(t, deps.Settings.PriceBlockByteCount, bound.PriceBlockByteCount)
	connect.AssertEqual(t, deps.PlanEnd != nil, model.NetworkPlanEndNoticeLinked())
	if deps.PlanEnd != nil {
		connect.AssertEqual(t, deps.PlanEnd.Evs == bound && deps.PlanEnd.Host != nil, true)
	}
	deps = downgradeGraceDeleteDeps(t.Context(), &sidecar.ServiceHost{})
	connect.AssertEqual(t, deps.Settings.PriceBlockByteCount, evsservice.DefaultEvsSettings().PriceBlockByteCount)

	// args that name no stage, cluster or network are dropped: no retry could succeed, and nothing was touched
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fake := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	for _, args := range [][]byte{[]byte("no args"), []byte(`{"stage":"cluster"}`), []byte(`{"stage":"objects"}`), []byte(`{"stage":"shred"}`)} {
		connect.AssertEqual(t, found.run(t.Context(), fake.ServiceHost(), args), nil)
	}
	connect.AssertEqual(t, len(fake.Tasks.AllRequests()), 0)
	connect.AssertEqual(t, len(fake.Blobs.Dump()), 0)
}

func TestDowngradeGraceDeleteQueuedOnceByThePass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for range 3 {
			server.Tx(ctx, func(tx server.PgTx) {
				for range 2 {
					connect.AssertEqual(t, model.QueueDowngradeGraceDelete(ctx, tx, server.NewId(), nil), nil)
				}
			})
		}
		pending := 0
		for _, claimed := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
			if strings.Contains(claimed.RunOnceKey, `"`+sidecarrestore.DowngradeGraceDeleteJobName+`"`) {
				pending += 1
			}
		}
		connect.AssertEqual(t, pending, 1)

		// a process that set nothing queues nothing and says so
		model.SetDowngradeGraceDeleteQueue(nil)
		defer model.SetDowngradeGraceDeleteQueue(queueDowngradeGraceDeleteInTx)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, model.QueueDowngradeGraceDelete(ctx, tx, server.NewId(), nil), model.ErrDowngradeGraceDeleteUnavailable)
		})
	})
}

// Before a plan's end is told, the hourly run counts what the network has with us through this process's evs host, and
// says that it can't while there is none, so that nobody is told a size or a day that wasn't read.
func TestNetworkPlanEndContentNeedsTheEvsHost(t *testing.T) {
	before := evsJobHost.Swap(nil)
	defer evsJobHost.Store(before)
	byteCount, err := model.NetworkPlanEndContentBytes(t.Context(), server.NewId())
	connect.AssertEqual(t, errors.Is(err, model.ErrNetworkPlanEndContentUnavailable) && byteCount == 0, true)
}

// Without the evs host nothing says that a network's storage is home, so no day of what is left of it here counts.
func TestNetworkStorageHomeNeedsTheEvsHost(t *testing.T) {
	before := evsJobHost.Swap(nil)
	defer evsJobHost.Store(before)
	homeTime, home, err := networkStorageHome(t.Context(), server.NewId())
	connect.AssertEqual(t, errors.Is(err, model.ErrNetworkStorageHomeUnavailable) && !home && homeTime.IsZero(), true)
}
