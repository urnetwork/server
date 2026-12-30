//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4: an account's hosted data once it is deleted, by the jobs the deletion queued, each run at the time it asked
// for.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
)

const (
	life4GonePath     = "diary/march.txt"
	life4GoneText     = "Sam wrote the harbor diary for nobody but himself."
	life4NeighborText = "Ana's garden list stays where she keeps it."
	// past a shred's passes, 10 min 20 s, and the job's looks 15 min apart (DESIGN 11.12)
	life4GoneWindow = 90 * time.Minute
	// past the last hourly evacuation that can find a push batch written before the deletion: each leaves within 26 h
	// (DESIGN 11.13)
	life4BatchWindow = 26*time.Hour + time.Minute
)

// LIFE-4's "Hosted data is gone on its clock". Sam deletes his account over the route his app uses, and the jobs that
// very deletion queued run at the times they asked for, as taskworker runs them: his files are shredded, then the log,
// the keys and his devices' group objects go. Within the hour the servers' stores hold nothing that names him but
// tombstones and the push batches his records share with others', whose text is under a key that is gone, and the
// batches go within their 26 hours. Ana, on the same clusters, reads her files as before.
func TestE2eUserLife4HostedDataGone(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-4", userVariantHosted)
	requireLoopbackOnly(t, "the account deletion fixture")
	closing := newLife4Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: "+userLife4CloseStripeToken+"\n"))()
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		// evs takes one of his first writes and its answer is lost, so his device sends it again
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%2)))
		sam := newLife4HostedAccount(ctx, t, world, "life-gone-sam", life4GoneText)
		disturbed()
		ana := newLife4HostedAccount(ctx, t, world, "life-gone-ana", life4NeighborText)
		stores := newLife4Stores(ctx, t, world)
		defer stores.close()
		// the check that finds nothing at the end finds what is there now
		if len(stores.holdings(ctx, t, sam)) == 0 {
			t.Fatal("the stores show nothing of Sam's account while it is open")
		}
		anaHeld := stores.holdings(ctx, t, ana)
		if len(stores.queued(ctx, t)) != 0 {
			t.Fatal("a deletion of a hosted store is queued before anybody deleted an account")
		}

		if err := sam.device.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		sam.network.Retire(sam.device)
		deleteUserLife4ThroughHttp(ctx, t, world.T3().Api(), sam.person)
		requests := stores.queued(ctx, t)
		if len(requests) != 2 {
			t.Fatalf("the deletion queued %d jobs for the hosted store, want one for its repos and log and one for its device", len(requests))
		}
		stores.run(ctx, t, requests, life4GoneWindow)

		if state := stores.repoState(ctx, t, sam); state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
			t.Errorf("Sam's repo is %s an hour after he deleted his account", state)
		}
		held := stores.holdings(ctx, t, sam)
		if others := slices.DeleteFunc(slices.Clone(held), life4IsPushBatch); len(others) != 0 {
			t.Errorf("an hour after Sam deleted his account the stores still hold:\n%s", strings.Join(others, "\n"))
		}
		if len(held) == 0 {
			t.Error("no push batch of Sam's stands an hour after he wrote, so nothing shows when they go")
		}
		if held := stores.holdings(ctx, t, ana); !slices.Equal(held, anaHeld) {
			t.Errorf("Sam's deletion changed what the stores hold of Ana's from\n%s\nto\n%s", strings.Join(anaHeld, "\n"), strings.Join(held, "\n"))
		}
		readUserLife4File(ctx, t, ana.repo, life4GonePath, life4NeighborText)

		// the rest of the day, over which taskworker takes the batches in
		stores.run(ctx, t, []*sidecar.TaskRequest{evsservice.EvsEvacuateStartTaskRequest(stores.clock.Now())}, life4BatchWindow)
		if held := stores.holdings(ctx, t, sam); len(held) != 0 {
			t.Errorf("a day after Sam deleted his account the stores still hold:\n%s", strings.Join(held, "\n"))
		}
		readUserLife4File(ctx, t, ana.repo, life4GonePath, life4NeighborText)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A person's own hosted account, with one device and one file.
type life4HostedAccount struct {
	person  *WorldPerson
	network *sidecart3.T3Network
	device  *sidecart3.T3Device
	repo    *sidecar.EvsRepo
}

// Signs a person up on a compute plan with one device, and has it write one file of text.
func newLife4HostedAccount(ctx context.Context, t testing.TB, world *World, name string, text string) *life4HostedAccount {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	// since entry 23 a hosted store takes a compute plan
	if err := sidecart3.GrantComputePlan(ctx, person.PersonalNetworkId, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	devices, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := network.Bootstrap(ctx, devices[0]); err != nil {
		t.Fatal(err)
	}
	repo, err := network.CreateRepo(ctx, devices[0], protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	writeUserLife4File(ctx, t, repo, life4GonePath, text, false)
	readUserLife4File(ctx, t, repo, life4GonePath, text)
	lifePlant(world, name+"'s device", "private file", text)
	return &life4HostedAccount{person: person, network: network, device: devices[0], repo: repo}
}

// The hosted stores as taskworker's evs block sees them, with the jobs that end a deleted account's part of them on a
// clock of their own.
type life4Stores struct {
	world     *World
	worker    *evsConcurrencyWorker
	host      sidecar.ServiceHost
	clock     *sidecartest.FakeClock
	tasks     *sidecartest.FakeTasks
	guard     *sidecartest.SchemaGuard
	runErrors []error
	// ends the write budget the evacuation's moves wait for
	stopBudget func()
}

// The stores of the world's hosted services, and taskworker's jobs over them on a clock of the case's own.
func newLife4Stores(ctx context.Context, t testing.TB, world *World) *life4Stores {
	t.Helper()
	guard, err := sidecartest.LoadSchemaGuard()
	if err != nil {
		t.Fatal(err)
	}
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(server.NowUtc())
	self := &life4Stores{world: world, worker: worker, host: *worker.host, clock: clock, guard: guard,
		tasks: sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)}
	budget, stopBudget := userStoreRetentionBudget(ctx, t, worker)
	self.stopBudget = stopBudget
	self.host.Clock, self.host.Tasks, self.host.Budget = clock, self.tasks, budget
	self.register(evsservice.EvsShredTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunShred(ctx, &self.host, &evsservice.EvsShredDeps{
			ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
				return gkmservice.ShredGroup(ctx, &self.host, cluster, repoId, final, nil)
			},
		}, args)
		return err
	})
	self.register(model.DeletedNetworkStorageJobName, func(ctx context.Context, args []byte) error {
		first, err := self.host.Blobs.FirstCluster()
		if err != nil {
			return err
		}
		return sidecarrestore.RunDeletedNetworkStorageJob(ctx, &sidecarrestore.DeletedNetworkStorageDeps{
			Blobs: self.host.Blobs, Tasks: self.tasks, Budget: self.host.Budget, Clock: clock,
			Sequencer: model.NewConfigLogSequencer(first, nil, nil),
		}, args)
	})
	self.register(evsservice.EvsEvacuateTaskName, func(ctx context.Context, args []byte) error {
		result, err := evsservice.RunEvacuation(ctx, &self.host, nil, args)
		if err != nil {
			return err
		}
		return self.worker.fenceNow(ctx, result)
	})
	return self
}

// Whether a line of holdings names a push batch, an object of many repos' records that nobody rewrites.
func life4IsPushBatch(held string) bool {
	return strings.Contains(held, ", a batch holding a record of repo ")
}

// Keeps each run's error for the case to read.
func (self *life4Stores) register(name string, run sidecar.TaskFunction) {
	self.tasks.Register(name, func(ctx context.Context, args []byte) error {
		err := run(ctx, args)
		if err != nil {
			self.runErrors = append(self.runErrors, err)
		}
		return err
	})
}

// Ends the budget and the jobs' worker.
func (self *life4Stores) close() {
	self.stopBudget()
	self.worker.close()
}

// The hosted store's jobs in the servers' own queue, as the deletion's transaction left them there.
func (self *life4Stores) queued(ctx context.Context, t testing.TB) []*sidecar.TaskRequest {
	t.Helper()
	requests := []*sidecar.TaskRequest{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT args_json::text, run_at FROM pending_task WHERE function_name = $1`,
			sidecarhost.NewTasks(nil).Target().TargetFunctionName())
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var raw string
				var runAt time.Time
				server.Raise(rows.Scan(&raw, &runAt))
				queued := &sidecarhost.SidecarTaskArgs{}
				server.Raise(json.Unmarshal([]byte(raw), queued))
				if queued.Name != model.DeletedNetworkStorageJobName {
					continue
				}
				args, err := model.ParseDeletedNetworkStorageArgs(queued.Args)
				server.Raise(err)
				requests = append(requests, args.Request(runAt, 0))
			}
		})
	})
	return requests
}

// Runs the requests and whatever they queue in turn, each when it is due, for window.
func (self *life4Stores) run(ctx context.Context, t testing.TB, requests []*sidecar.TaskRequest, window time.Duration) {
	t.Helper()
	for _, request := range requests {
		if err := self.tasks.Schedule(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	end := self.clock.Now().Add(window)
	for {
		if _, err := self.tasks.RunDue(ctx); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(self.runErrors...); err != nil {
			t.Fatalf("a job of the deletion failed: %v", err)
		}
		next := end
		for _, request := range self.tasks.Pending() {
			if request.RunAt.Before(next) {
				next = request.RunAt
			}
		}
		if next.Equal(end) {
			self.clock.AdvanceTo(end)
			return
		}
		self.clock.AdvanceTo(next)
	}
}

// The state of an account's repo as the cluster's blobs have it.
func (self *life4Stores) repoState(ctx context.Context, t testing.TB, account *life4HostedAccount) protocol.EvsRepoState {
	t.Helper()
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	read, err := sidecarrestore.ReadPlacedRepo(ctx, self.host.Blobs, first, account.person.PersonalNetworkId, account.repo.RepoId())
	if err != nil || read.Object == nil {
		t.Fatalf("read the repo's object: %+v, %v", read, err)
	}
	return read.Object.GetState()
}

// What the clusters and Redis hold of the account's log, repos and keys, tombstones apart, one line each in order
// (CC3).
func (self *life4Stores) holdings(ctx context.Context, t testing.TB, account *life4HostedAccount) []string {
	t.Helper()
	redisKeys, err := sidecart3.RedisKeyNames(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := self.guard.CheckCommunityStores(ctx, &sidecartest.SchemaGuardStores{Blobs: self.host.Blobs, RedisKeys: redisKeys},
		[]*sidecartest.SchemaGuardCommunityNetwork{{
			NetworkId:  sidecar.Id(account.person.PersonalNetworkId),
			RepoIds:    []sidecar.Id{account.repo.RepoId()},
			SidecarIds: []sidecar.Id{account.device.Sidecar().Identity().SidecarId},
			MemberIds:  []sidecar.Id{sidecar.Id(account.person.UserId)},
		}})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}
