//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The worker's two deletions of a hosted store, for the TIER storage cases, at the ledger's own time: a deleted
// repo's shred 7 days on, which the daily walk of evs's repos queues, and a suspended network's store 30 days on. They
// run as taskworker runs them, each job queueing the next, over the running evs's objects and the ledger's rows.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarrestore"
)

// The worker's queue with evs's reconciler and shred, and the suspended store's deletion, registered.
type userTierStorageJobs struct {
	t         testing.TB
	world     *userTierStorageWorld
	worker    *evsConcurrencyWorker
	host      sidecar.ServiceHost
	tasks     *sidecartest.FakeTasks
	closeGate func()
	// The jobs' own errors, which the queue would only retry.
	runErrors []error
}

// Starts the queue at the ledger's now with the reconciler's daily chain and the deletion's hourly one queued, as a
// taskworker's start queues them.
func newUserTierStorageJobs(ctx context.Context, t testing.TB, world *userTierStorageWorld) *userTierStorageJobs {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world.World)
	if err != nil {
		t.Fatal(err)
	}
	gate, closeGate, err := world.T3().AddGate("tier-storage-jobs")
	if err != nil {
		t.Fatal(err)
	}
	self := &userTierStorageJobs{t: t, world: world, worker: worker, host: *worker.host, closeGate: closeGate,
		tasks: sidecartest.NewFakeTasks(world.clock, sidecartest.NewFaultQueue(), nil)}
	self.host.Clock, self.host.Tasks = world.clock, self.tasks
	deletions := evsservice.NewAclEvsAuthState(gate, nil)
	reconcile := &sidecar.TaskRequest{Name: evsservice.EvsReconcileTaskName, OnceKey: evsservice.EvsReconcileTaskName, RunAt: world.clock.Now()}
	self.register(reconcile.Name, func(ctx context.Context, args []byte) error {
		next := *reconcile
		next.RunAt = world.clock.Now().Add(24 * time.Hour)
		if err := self.tasks.Schedule(ctx, &next); err != nil {
			return err
		}
		_, err := evsservice.RunReconcile(ctx, &self.host, &evsservice.EvsReconcileDeps{Deletions: deletions})
		return err
	})
	shred := &evsservice.EvsShredDeps{
		Deletions: deletions,
		ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
			return gkmservice.ShredGroup(ctx, &self.host, cluster, repoId, final, nil)
		},
	}
	self.register(evsservice.EvsShredTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunShred(ctx, &self.host, shred, args)
		return err
	})
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	deletion := &sidecarrestore.DowngradeGraceDeleteDeps{
		Storage: &sidecarrestore.StorageSuspensionDeps{Host: &self.host, Ledger: world.settings, Evs: evsservice.DefaultEvsSettings()},
		Blobs:   self.host.Blobs, Tasks: self.tasks, Budget: self.host.Budget, Clock: world.clock,
		Sequencer: model.NewConfigLogSequencer(first, nil, nil), Paused: func() bool { return false },
	}
	start := sidecarrestore.DowngradeGraceDeleteStartRequest(world.clock.Now())
	self.register(start.Name, func(ctx context.Context, args []byte) error {
		return sidecarrestore.RunDowngradeGraceDeleteJob(ctx, deletion, args)
	})
	for _, first := range []*sidecar.TaskRequest{reconcile, start} {
		if err := self.tasks.Schedule(ctx, first); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// Keeps each run's error for the case to read.
func (self *userTierStorageJobs) register(name string, run sidecar.TaskFunction) {
	self.tasks.Register(name, func(ctx context.Context, args []byte) error {
		err := run(ctx, args)
		if err != nil {
			self.runErrors = append(self.runErrors, err)
		}
		return err
	})
}

// Ends the gate and the jobs' worker.
func (self *userTierStorageJobs) close() {
	self.closeGate()
	self.worker.close()
}

// Runs every job due at the ledger's now.
func (self *userTierStorageJobs) run(ctx context.Context) {
	self.t.Helper()
	if _, err := self.tasks.RunDue(ctx); err != nil {
		self.t.Fatal(err)
	}
	if err := errors.Join(self.runErrors...); err != nil {
		self.t.Fatalf("a deletion job failed: %v", err)
	}
}

// Lets the ledger's clock reach until, running each job at the time it is due: a shred's passes are seconds and
// minutes apart, well inside the hour between two charges.
func (self *userTierStorageJobs) runUntil(ctx context.Context, until time.Time) {
	self.t.Helper()
	for {
		self.run(ctx)
		now := self.world.clock.Now()
		if !now.Before(until) {
			return
		}
		next := until
		for _, request := range self.tasks.Pending() {
			if now.Before(request.RunAt) && request.RunAt.Before(next) {
				next = request.RunAt
			}
		}
		self.world.clock.AdvanceTo(next)
	}
}

// The repo's object as its cluster holds it.
func (self *userTierStorageJobs) repo(ctx context.Context, networkId server.Id, repoId sidecar.Id) *protocol.EvsRepoObject {
	self.t.Helper()
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	read, err := sidecarrestore.ReadPlacedRepo(ctx, self.host.Blobs, first, networkId, repoId)
	if err != nil || read.Object == nil {
		self.t.Fatalf("read the repo's object: %+v, %v", read, err)
	}
	return read.Object
}

// Deletes the owner's repo as they do with ur, and returns when it was deleted. evs holds no queue, so the reconciler's
// next walk finds the repo and queues its shred.
func (self *userTierStorageJobs) deleteRepo(ctx context.Context, owner *userTierStorageOwner, repoId sidecar.Id) time.Time {
	self.t.Helper()
	client, err := owner.laptop.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	if err := client.Repo(repoId).Delete(ctx, false); err != nil {
		self.t.Fatalf("delete the repo: %v", err)
	}
	object := self.repo(ctx, owner.network.NetworkId, repoId)
	if object.GetState() != protocol.EvsRepoState_EVS_REPO_DELETED {
		self.t.Fatalf("the deleted repo reads %s", object.GetState())
	}
	return time.UnixMilli(object.GetStateMs()).UTC()
}

// Puts the network on tier for the plan's running period.
func (self *userTierStorageWorld) setPlan(ctx context.Context, networkId server.Id, tier computemodel.ComputeTierLevel) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		plan, err := computemodel.ComputeTierGetInTx(self.env, ctx, tx, sidecar.Id(networkId), true)
		if err != nil {
			return err
		}
		if plan == nil {
			return errors.New("the network has no compute plan")
		}
		plan.Tier = tier
		return computemodel.ComputeTierPutInTx(self.env, ctx, tx, plan, self.clock.Now())
	}); err != nil {
		self.t.Fatalf("move the network to the plan: %v", err)
	}
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
}

// How a suspended store ended.
type userTierStorageEnd struct {
	// The last suspension and the deletion it led to, on the ledger's clock.
	suspendedAt time.Time
	deletedAt   time.Time
	// The days each warning mail of that suspension gave.
	warnedDays []int
}

// Passes the hours from a suspension until the store is deleted, running the worker's deletions as they come due and
// checking every hour: the charge is the counted bytes' price and all of it comes from the reserve, the balance never
// falls below zero, and balance and reserve together lose exactly the charge. The bytes of the repo deleted at
// repoDeletedAt must stay counted until its 7 days end and leave the count then. evs may add records of its own to the
// count, less than a file in all.
//
// The shred can return part of the reserve to the balance, which lifts the suspension for as long as that lasts
// (§9.9: a balance above zero). The 30 days then start again at the next suspension, still paid ahead. Once that
// suspension's first warning is out the worker misses missedHourCount hours, which nobody is charged for.
func (self *userTierStorageWorld) runDown(ctx context.Context, owner *userTierStorageOwner, jobs *userTierStorageJobs, mailbox *pay3BillingMailbox,
	reserveNanoUsd int64, repoDeletedAt time.Time, missedHourCount int,
) *userTierStorageEnd {
	self.t.Helper()
	networkId := owner.network.NetworkId
	mailSession := session.Testing_CreateClientSession(ctx, nil)
	defer mailSession.Cancel()
	end := &userTierStorageEnd{suspendedAt: self.clock.Now()}
	total, held := reserveNanoUsd, self.stored(ctx, networkId)
	most := held + int64(self.storage.FileByteCount)
	drawn := self.reserve(ctx, networkId).DrawnNanoUsd
	shredded, shreds, suspended, missed := false, 0, true, 0
	// Twice the design's 30 days and the repo's 7: a store still there then is never deleted.
	for hour := range 24 * 74 {
		jobs.runUntil(ctx, self.clock.Now().Truncate(time.Hour).Add(time.Hour))
		if count := jobs.tasks.RunCount(evsservice.EvsShredTaskName); count != shreds {
			shreds = count
			counted, now := self.count(ctx, networkId), self.clock.Now()
			self.t.Logf("shred %d, %s after the repo's deletion: the store counts %d bytes, %d before", count, now.Sub(repoDeletedAt), counted, held)
			if most < counted {
				self.t.Fatalf("a shred left the store counting %d bytes, of at most %d", counted, most)
			}
			if counted < held {
				if now.Before(repoDeletedAt.Add(7 * 24 * time.Hour)) {
					self.t.Fatalf("the deleted repo's bytes left the store after %s", now.Sub(repoDeletedAt))
				}
				shredded, most = true, counted+int64(self.storage.FileByteCount)
			}
			held = counted
		}
		if deletedAt := self.storageDeletedAt(ctx, networkId); deletedAt != nil {
			end.deletedAt = *deletedAt
			if !shredded || end.deletedAt.Sub(end.suspendedAt) < 30*24*time.Hour {
				self.t.Fatalf("the store was deleted %s after its suspension", end.deletedAt.Sub(end.suspendedAt))
			}
			return end
		}
		if missed < missedHourCount && shredded && slices.Contains(end.warnedDays, 14) {
			missed += 1
			continue
		}
		if total == 0 {
			// evs's own records made the hours dearer, and the reserve ended with the hour before the last: nothing is
			// left to charge, and the store goes at the next look.
			self.passSpentHour(ctx, networkId, end.suspendedAt, drawn)
			continue
		}
		before := self.stored(ctx, networkId)
		self.bookHour(ctx, networkId)
		reserve, after := self.reserve(ctx, networkId), self.stored(ctx, networkId)
		if reserve == nil || reserve.HeldBytes == nil || *reserve.HeldBytes != before && *reserve.HeldBytes != after ||
			*reserve.HeldBytes < held || most < *reserve.HeldBytes {
			self.t.Fatalf("hour %d after the suspension: the reserve %+v is not for the %d to %d bytes counted, of %d at the hour before", hour+1, reserve, before, after, held)
		}
		held = *reserve.HeldBytes
		charge := self.hourPrice(held)
		if suspended && total < charge {
			// The hour that ended the balance took its shortfall from the reserve, so the last hour takes what is left.
			self.t.Logf("hour %d, %s after the suspension: charged the %d nano-USD left of %d", hour+1, self.clock.Now().Sub(end.suspendedAt), total, charge)
			if self.clock.Now().Before(end.suspendedAt.Add(30*24*time.Hour - time.Hour)) {
				self.t.Fatalf("the reserve ran out %s before the store may be deleted", end.suspendedAt.Add(30*24*time.Hour).Sub(self.clock.Now()))
			}
			charge = total
		}
		total -= charge
		drawn += charge
		balance, err := computeledger.ComputeBalanceOf(self.env, ctx, self.settings, operator.Id(networkId))
		if err != nil {
			self.t.Fatal(err)
		}
		if balance.BalanceNanoUsd < 0 || balance.BalanceNanoUsd+reserve.AmountNanoUsd != total || reserve.DrawnNanoUsd != drawn {
			self.t.Fatalf("hour %d after the suspension, %s after the repo's deletion: the balance is %d nano-USD and the reserve %+v for %d bytes; want %d in all with %d drawn for %d bytes",
				hour+1, self.clock.Now().Sub(repoDeletedAt), balance.BalanceNanoUsd, reserve, self.stored(ctx, networkId), total, drawn, held)
		}
		runPay3NativeWalletJob(ctx, self.t, work.ComputeJobSuspend)
		state, err := computeledger.ComputeAccountStateOf(self.env, ctx, operator.Id(networkId))
		if err != nil {
			self.t.Fatal(err)
		}
		if now := state == computemodel.ComputeAccountStateSuspended; now != suspended {
			suspended = now
			self.t.Logf("hour %d: the account is %v with %d nano-USD and %d set aside of %d", hour+1, state, balance.BalanceNanoUsd,
				reserve.AmountNanoUsd, *reserve.TargetNanoUsd)
			if suspended {
				end.suspendedAt, end.warnedDays = self.clock.Now(), nil
			}
		}
		// The warnings go out by mail, each once, naming the days it gives.
		sent := len(mailbox.messages)
		if _, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mailSession); err != nil {
			self.t.Fatalf("deliver the account mail: %v", err)
		}
		for _, message := range mailbox.messages[sent:] {
			if message.kind != computeledger.ComputeNoticeStorageDelete {
				continue
			}
			days := int((end.suspendedAt.Add(30*24*time.Hour).Sub(self.clock.Now()) + 24*time.Hour - 1) / (24 * time.Hour))
			lead := fmt.Sprintf("deleted in %d days", days)
			if days == 1 {
				lead = "deleted tomorrow"
			}
			if !strings.Contains(message.body, "read-only") || !strings.Contains(message.body, "migration wizard") || !strings.Contains(message.body, lead) {
				self.t.Fatalf("the warning %d days ahead reads %q", days, message.body)
			}
			end.warnedDays = append(end.warnedDays, days)
		}
	}
	self.t.Fatalf("the suspended store was never deleted: %d nano-USD left of its reserve", self.reserve(ctx, networkId).AmountNanoUsd)
	return nil
}

// The network's stored bytes as the hourly sample reads them.
func (self *userTierStorageWorld) stored(ctx context.Context, networkId server.Id) int64 {
	self.t.Helper()
	return self.sum(ctx, `SELECT coalesce(sum(stored_byte_count), 0)::bigint FROM network_quota_state WHERE network_id = $1`, networkId)
}

// When the suspended store was deleted, nil while it stands.
func (self *userTierStorageWorld) storageDeletedAt(ctx context.Context, networkId server.Id) *time.Time {
	self.t.Helper()
	millis := self.sum(ctx, `SELECT coalesce((extract(epoch FROM max(storage_deleted_time)) * 1000)::bigint, 0) FROM compute_account WHERE network_id = $1`, networkId)
	if millis == 0 {
		return nil
	}
	at := time.UnixMilli(millis).UTC()
	return &at
}

// Charges and books the hour the ledger's clock has just reached.
func (self *userTierStorageWorld) bookHour(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	runPay3NativeWalletJob(ctx, self.t, work.ComputeJobStorage)
	self.book(ctx, sidecar.Id(networkId), 1)
}

// An hour of a suspended store with nothing left to pay it: nobody is charged, the balance and the reserve stay at zero,
// and no such hour lies past the 30 days.
func (self *userTierStorageWorld) passSpentHour(ctx context.Context, networkId server.Id, suspendedAt time.Time, drawnNanoUsd int64) {
	self.t.Helper()
	since := self.clock.Now().Sub(suspendedAt)
	if 30*24*time.Hour < since {
		self.t.Fatalf("the store still stands %s after its suspension, with nothing left to pay it", since)
	}
	runPay3NativeWalletJob(ctx, self.t, work.ComputeJobStorage)
	self.book(ctx, sidecar.Id(networkId), 0)
	balance, err := computeledger.ComputeBalanceOf(self.env, ctx, self.settings, operator.Id(networkId))
	if err != nil {
		self.t.Fatal(err)
	}
	reserve := self.reserve(ctx, networkId)
	if balance.BalanceNanoUsd != 0 || reserve == nil || reserve.AmountNanoUsd != 0 || reserve.DrawnNanoUsd != drawnNanoUsd {
		self.t.Fatalf("%s after the suspension, with nothing left, the balance is %d nano-USD and the reserve %+v; want none of either and %d drawn",
			since, balance.BalanceNanoUsd, reserve, drawnNanoUsd)
	}
	self.t.Logf("%s after the suspension: nothing is left to charge", since)
}

// Lets one more hour pass, charged and booked.
func (self *userTierStorageWorld) passHour(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	self.clock.AdvanceTo(self.clock.Now().Truncate(time.Hour).Add(time.Hour))
	self.bookHour(ctx, networkId)
}

// What the app draws over a suspended store: the choices it offers and the days left.
type userTierStorageWarning struct {
	DaysLeft      int64 `json:"days_left"`
	MoveToIslands bool  `json:"move_to_islands"`
}

// The storage warning in the app's balance, nil without one.
func (self *userTierStorageWorld) appStorageWarning(app *sdk.Sidecar) *userTierStorageWarning {
	self.t.Helper()
	raw, err := app.Compute().Balance()
	answer := &struct {
		Warning *userTierStorageWarning `json:"storage_warning"`
	}{}
	if err != nil || json.Unmarshal([]byte(raw), answer) != nil {
		self.t.Fatalf("read the balance in the app: %v, %s", err, raw)
	}
	return answer.Warning
}

// The store takes no new byte and still gives every old one. evs reads the over-limit list as it starts.
func (self *userTierStorageOwner) checkReadOnly(ctx context.Context, repoId sidecar.Id, path string) {
	self.t.Helper()
	if err := self.world.Restart(WorldBlockEvs); err != nil {
		self.t.Fatal(err)
	}
	client, err := self.laptop.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	const text = "one more file\n"
	written, err := client.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: "late.txt", Content: strings.NewReader(text), Size: int64(len(text))})
	refusal, ok := sidecar.EvsErrorOf(err)
	if written != nil || !ok || refusal.Status != http.StatusPaymentRequired || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT {
		self.t.Fatalf("the read-only store answered a new file with %+v, %v", written, err)
	}
	var body bytes.Buffer
	if file, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body); err != nil || file == nil || body.Len() != self.world.storage.FileByteCount {
		self.t.Fatalf("the read-only store gave %d bytes of %s: %v", body.Len(), path, err)
	}
}
