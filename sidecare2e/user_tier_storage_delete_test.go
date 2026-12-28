//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The worker's two deletions of a hosted store, for the TIER storage cases, at the ledger's own time: a deleted
// repo's shred 7 days on, which the daily walk of evs's repos queues, and the files of a network that neither a plan nor
// credit pays for, 90 days on (user_plan_end_test.go). They run as taskworker runs them, each job queueing the next, over
// the running evs's objects and the ledger's rows.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
)

// The worker's queue with evs's reconciler and shred, and the deletion after a plan's end, registered.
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
	sequencer := model.NewConfigLogSequencer(first, nil, nil)
	serveUserStorageReads(t, &self.host, sequencer)
	deletion := &sidecarrestore.DowngradeGraceDeleteDeps{
		PlanEnd: &sidecarrestore.PlanEndDeleteDeps{Host: &self.host, Evs: evsservice.DefaultEvsSettings()},
		Mode:    func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceOn },
		Blobs:   self.host.Blobs, Tasks: self.tasks, Budget: self.host.Budget, Clock: world.clock,
		Sequencer: sequencer, Paused: func() bool { return false },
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

// The days after a plan in a storage case, by the ledger's clock: the worker's hourly look, what the owner is told and what
// the network's devices read.
type userTierPlanEnd struct {
	world   *userTierStorageWorld
	owner   *userTierStorageOwner
	mailbox *pay3BillingMailbox
	// a Team's name, who of it is told, sorted, and every device that shows the day; left out for a person's own network
	team       string
	recipients []string
	devices    []*sidecart3.T3Device
	// the files of its repos that read whole until the day
	files map[sidecar.Id][]string
	// when the plan ended, zero while it runs, and the most the store counted then
	fell time.Time
	most int64
	// the time that counts, nil while the plan or credit pays, and the days that each of its notices gave
	planEnd  *userPlanEnd
	toldDays []int
	// how many such times the worker started: credit that comes back ends one
	rounds int
}

// Follows owner's network, whose plan still runs, with its app able to bring the storage home, as the notices offer it.
func newUserTierPlanEnd(world *userTierStorageWorld, owner *userTierStorageOwner, mailbox *pay3BillingMailbox) *userTierPlanEnd {
	graces := model.DefaultNetworkDowngradeGraceSettings()
	graces.SnapshotTtl = 0
	world.t.Cleanup(model.Testing_SetNetworkDowngradeGraceSettings(graces))
	world.t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
	return &userTierPlanEnd{world: world, owner: owner, mailbox: mailbox, devices: []*sidecart3.T3Device{owner.laptop}}
}

// Ends all that pays for the network's storage beside its credit: its compute plan, whose payment failed, and the Pro that
// came with it.
func (self *userTierPlanEnd) endPlans(ctx context.Context) {
	world, networkId, t := self.world, self.owner.network.NetworkId, self.world.t
	t.Helper()
	answerUserPlanEndStripe(t)
	self.fell, self.most = world.clock.Now().UTC(), world.stored(ctx, networkId)+int64(world.storage.FileByteCount)
	world.endPlan(ctx, networkId)
	if err := worldAgeProRows(ctx, networkId, userProEnd(ctx, networkId).Sub(server.NowUtc().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted || !plan.OnCredits {
		t.Fatalf("once its plans ended the network's storage plan is %+v", plan)
	}
}

// Ends the network's Team, which had one balance, as one that ran out an hour ago.
func (self *userTierPlanEnd) endTeam(ctx context.Context) {
	world, networkId, t := self.world, self.owner.network.NetworkId, self.world.t
	t.Helper()
	self.fell, self.most = server.NowUtc().Add(-time.Hour).Truncate(time.Second), world.stored(ctx, networkId)+int64(world.storage.FileByteCount)
	if err := worldEndQuotaProBalance(ctx, networkId, self.fell); err != nil {
		t.Fatal(err)
	}
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
	model.UpdateProNetwork(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted || !plan.OnCredits {
		t.Fatalf("once its Team ended the network's storage plan is %+v", plan)
	}
}

// The worker's hourly look at now, and the account's mail after it. While the plan or credit pays no day counts and nobody
// is told anything, a suspension's own warnings among it. The first look that finds neither starts the whole 90 days, and
// each notice goes out once, on its day.
func (self *userTierPlanEnd) pass(ctx context.Context) {
	world, networkId, t := self.world, self.owner.network.NetworkId, self.world.t
	t.Helper()
	now := world.clock.Now().UTC().Truncate(time.Millisecond)
	passUserPlanEnds(ctx, t, now)
	state, err := computeledger.ComputeAccountStateOf(world.env, ctx, operator.Id(networkId))
	if err != nil {
		t.Fatal(err)
	}
	standing := userPlanEndStanding(ctx, t, now, networkId)
	if self.fell.IsZero() || state == computemodel.ComputeAccountStateActive || state == computemodel.ComputeAccountStateLow {
		if standing != nil {
			t.Fatalf("at %s days count for a network that is paid for, its account %v: %+v", now, state, standing)
		}
		self.planEnd, self.toldDays = nil, nil
	} else {
		if self.planEnd == nil {
			self.planEnd = newUserPlanEnd(false, now)
			self.rounds += 1
		}
		if !self.planEnd.stands(standing, self.fell) || self.most < standing.ContentByteCount {
			t.Fatalf("at %s the network, whose plan ended %s, stands as %+v, want %+v of at most %d bytes", now, self.fell, standing, self.planEnd, self.most)
		}
	}

	mails := self.deliver(ctx)
	due := []*userPlanEndNotice{}
	if self.planEnd != nil {
		for index, lead := range self.planEnd.leads() {
			if !slices.Contains(self.toldDays, lead) && !now.Before(self.planEnd.due(index)) {
				due = append(due, self.planEnd.notice(networkId, self.team, self.fell, index))
				self.toldDays = append(self.toldDays, lead)
			}
		}
	}
	each := max(1, len(self.recipients))
	if len(mails) != len(due)*each {
		t.Fatalf("at %s %d mails went out, want %d notices to %d people: %+v", now, len(mails), len(due), each, mails)
	}
	for index, want := range due {
		recipients := []string{}
		for _, mail := range mails[index*each : (index+1)*each] {
			want.check(t, mail, standing.ContentByteCount)
			recipients = append(recipients, mail.recipient)
		}
		slices.Sort(recipients)
		if 0 < len(self.recipients) && !slices.Equal(recipients, self.recipients) {
			t.Fatalf("the notice %d days ahead went to %v, want %v", want.leadDays, recipients, self.recipients)
		}
		for _, device := range self.devices {
			self.planEnd.requireLimits(ctx, t, world.World, device, self.fell)
		}
	}
}

// Delivers the account's mail and answers the notices after a plan's end among it. A suspension warns of no deletion.
func (self *userTierPlanEnd) deliver(ctx context.Context) (mails []*userPlanEndMail) {
	t := self.world.t
	t.Helper()
	sent := len(self.mailbox.messages)
	deliverUserAccountMail(ctx, t)
	for _, message := range self.mailbox.messages[sent:] {
		if message.kind == computeledger.ComputeNoticeStorageDelete {
			t.Fatalf("at %s the suspension itself warned of a deletion: %q", self.world.clock.Now(), message.body)
		}
		if message.planEnd != nil {
			mails = append(mails, message.planEnd)
		}
	}
	return
}

// Passes the days that are left of the 90 and lets the worker's deletion run at its own times. Nothing goes before the day,
// though the suspension is long past the 30 days its reserve paid, and none of these hours is charged. Answers when the
// files were gone.
func (self *userTierPlanEnd) runOut(ctx context.Context, jobs *userTierStorageJobs) time.Time {
	world, networkId, t := self.world, self.owner.network.NetworkId, self.world.t
	t.Helper()
	const around = 30 * time.Minute
	for end := false; !end; {
		now := world.clock.Now()
		next := self.planEnd.nextNotice(now)
		looks := []time.Time{next.Add(-around), next.Add(around)}
		if end = next.IsZero(); end {
			looks = []time.Time{self.planEnd.day.Add(-around)}
		}
		for _, at := range looks {
			if world.clock.Now().Before(at) {
				world.clock.AdvanceTo(at)
			}
			jobs.run(ctx)
			world.carriedHour(ctx, networkId)
			self.pass(ctx)
		}
	}
	for repoId, paths := range self.files {
		if state := jobs.repo(ctx, networkId, repoId).GetState(); state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
			t.Fatalf("before the day, %s, a repo of the network is %s", self.planEnd.day, state)
		}
		self.owner.tierReadAll(ctx, repoId, paths...)
	}
	for {
		standing := userPlanEndStanding(ctx, t, world.clock.Now(), networkId)
		if standing == nil || self.planEnd.day.Add(7*24*time.Hour).Before(world.clock.Now()) {
			t.Fatalf("a network whose files were to go on %s stands at %s as %+v", self.planEnd.day, world.clock.Now(), standing)
		}
		if standing.Standing != model.NetworkPlanEndStandingDeleted {
			jobs.runUntil(ctx, world.clock.Now().Truncate(time.Hour).Add(time.Hour))
			continue
		}
		if standing.StartTime == nil || standing.DeletedTime == nil || standing.StartTime.Before(self.planEnd.day) {
			t.Fatalf("the files, due %s, were deleted by %+v", self.planEnd.day, standing)
		}
		self.planEnd.deleted = true
		for _, device := range self.devices {
			self.planEnd.requireLimits(ctx, t, world.World, device, self.fell)
		}
		if deletedAt := world.storageDeletedAt(ctx, networkId); deletedAt != nil {
			t.Fatalf("the ledger says that the suspension deleted the store at %s", deletedAt)
		}
		// whoever was told is told no more
		passUserPlanEnds(ctx, t, world.clock.Now().UTC().Truncate(time.Millisecond))
		if mails := self.deliver(ctx); len(mails) != 0 {
			t.Fatalf("%d notices went out once the files were gone: %+v", len(mails), mails[0])
		}
		return *standing.DeletedTime
	}
}

// How the 30 days that a suspended store's reserve pays went.
type userTierStorageEnd struct {
	// the last suspension, on the ledger's clock, and what the reserve had left once its 30 days were over
	suspendedAt time.Time
	leftNanoUsd int64
}

// Passes the hours from a suspension until its reserve pays no more, running the worker's deletions as they come due and
// checking every hour: the charge is the counted bytes' price and all of it comes from the reserve, the balance never
// falls below zero, and balance and reserve together lose exactly the charge. The bytes of the repo deleted at
// repoDeletedAt must stay counted until its 7 days end and leave the count then. evs may add records of its own to the
// count, less than a file in all. The worker looks at the plan each hour too (planEnd), and the suspension itself deletes
// nothing and warns of nothing.
//
// The shred can return part of the reserve to the balance, which lifts the suspension for as long as that lasts
// (§9.9: a balance above zero). The 30 days then start again at the next suspension, still paid ahead. Halfway through
// those the worker misses missedHourCount hours, which nobody is charged for. The first hour that ends after them is
// carried: it costs nothing.
func (self *userTierStorageWorld) runDown(ctx context.Context, owner *userTierStorageOwner, jobs *userTierStorageJobs, planEnd *userTierPlanEnd,
	reserveNanoUsd int64, repoDeletedAt time.Time, missedHourCount int,
) *userTierStorageEnd {
	self.t.Helper()
	networkId := owner.network.NetworkId
	end := &userTierStorageEnd{suspendedAt: self.clock.Now()}
	total, held := reserveNanoUsd, self.stored(ctx, networkId)
	most := held + int64(self.storage.FileByteCount)
	drawn := self.reserve(ctx, networkId).DrawnNanoUsd
	shredded, shreds, suspended, missed := false, 0, true, 0
	paidUntil := func() time.Time {
		return end.suspendedAt.Add(self.settings.StorageSuspendDeleteAfter)
	}
	// Twice the design's 30 days and the repo's 7: a reserve that still pays then never ends.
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
			self.t.Fatalf("the suspension deleted the store at %s, %s after it", deletedAt, deletedAt.Sub(end.suspendedAt))
		}
		if suspended && paidUntil().Before(self.clock.Now()) {
			if !shredded || missed != missedHourCount {
				self.t.Fatalf("the reserve's 30 days ended with the deleted repo gone %t and %d of %d hours missed", shredded, missed, missedHourCount)
			}
			self.carriedHour(ctx, networkId)
			end.leftNanoUsd = total
			planEnd.pass(ctx)
			return end
		}
		if missed < missedHourCount && shredded && suspended && end.suspendedAt.Add(self.settings.StorageSuspendDeleteAfter/2).Before(self.clock.Now()) {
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
			if self.clock.Now().Before(paidUntil().Add(-time.Hour)) {
				self.t.Fatalf("the reserve ran out %s before its 30 days", paidUntil().Sub(self.clock.Now()))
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
				end.suspendedAt = self.clock.Now()
			}
		}
		planEnd.pass(ctx)
	}
	self.t.Fatalf("the suspended store's reserve never ended: %d nano-USD left of it", self.reserve(ctx, networkId).AmountNanoUsd)
	return nil
}

// The worker's hour that ends now charges the suspended store nothing and takes nothing from its reserve.
func (self *userTierStorageWorld) carriedHour(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	amount, count, _ := self.charged(ctx, networkId)
	before := self.reserve(ctx, networkId)
	runPay3NativeWalletJob(ctx, self.t, work.ComputeJobStorage)
	self.book(ctx, sidecar.Id(networkId), 0)
	afterAmount, afterCount, _ := self.charged(ctx, networkId)
	if after := self.reserve(ctx, networkId); afterAmount != amount || afterCount != count || before == nil || after == nil ||
		after.AmountNanoUsd != before.AmountNanoUsd || after.DrawnNanoUsd != before.DrawnNanoUsd {
		self.t.Fatalf("the hour to %s, past what the reserve pays, cost %d nano-USD and left the reserve %+v of %+v", self.clock.Now(), afterAmount-amount, after, before)
	}
}

// The network's stored bytes as the hourly sample reads them.
func (self *userTierStorageWorld) stored(ctx context.Context, networkId server.Id) int64 {
	self.t.Helper()
	return self.sum(ctx, `SELECT coalesce(sum(stored_byte_count), 0)::bigint FROM network_quota_state WHERE network_id = $1`, networkId)
}

// When the ledger says that the suspension deleted the store, nil for never.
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
