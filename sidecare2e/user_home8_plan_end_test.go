//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The time after a plan's end in HOME-8's cases (user_plan_end_test.go): where each network stands, what its devices show,
// and what the deletion takes and leaves.

package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server/model"
)

func (self *userHome8Journey) standing(ctx context.Context, network *userHome8Network) *model.NetworkPlanEndStanding {
	self.t.Helper()
	return userPlanEndStanding(ctx, self.t, self.clock.Now(), network.NetworkId)
}

// Our copy of the network's files stays until the day that follows from unpaid, and nothing holds the deletion back. Its
// notices follow that day, which never moves while nothing pays.
func (self *userHome8Journey) requirePlanEnd(ctx context.Context, network *userHome8Network, chosen bool, unpaid time.Time) {
	self.t.Helper()
	want := newUserPlanEnd(chosen, unpaid)
	if standing := self.standing(ctx, network); !want.stands(standing, network.fell) || standing.ContentByteCount <= int64(len(network.text)) {
		self.t.Fatalf("%s stands as %+v, whose plan ended %s; want its files kept from %s until %s, ended by its owner %t",
			network.Name, standing, network.fell, unpaid, want.day, chosen)
	}
	if network.planEnd == nil {
		network.planEnd = want
	} else if !network.planEnd.same(want) {
		self.t.Fatalf("%s's day moved from %+v to %+v", network.Name, network.planEnd, want)
	}
}

// The worker found that nothing pays, and nobody has said why the plan ended: no day is fixed, and the owner is told none.
func (self *userHome8Journey) requirePlanEndUnexplained(ctx context.Context, network *userHome8Network) {
	self.t.Helper()
	if standing := self.standing(ctx, network); standing == nil || standing.Standing != model.NetworkPlanEndStandingNew || network.planEnd != nil {
		self.t.Fatalf("%s, whose plan ended for a reason nobody gave, stands as %+v", network.Name, standing)
	}
}

// The day of each network has come, and everyone was told: the worker's next deletion takes its files.
func (self *userHome8Journey) requirePlanEndDue(ctx context.Context, networks ...*userHome8Network) {
	self.t.Helper()
	for _, network := range networks {
		if standing := self.standing(ctx, network); standing == nil || standing.Standing != model.NetworkPlanEndStandingDue || !standing.DeleteTime.Equal(network.planEnd.day) {
			self.t.Fatalf("on its day, %s, %s stands as %+v", network.planEnd.day, network.Name, standing)
		}
	}
}

// No day counts for the networks: a plan or credit pays, or their storage is home.
func (self *userHome8Journey) requireNoPlanEnd(ctx context.Context, networks ...*userHome8Network) {
	self.t.Helper()
	for _, network := range networks {
		if standing := self.standing(ctx, network); standing != nil {
			self.t.Fatalf("days count for %s: %+v", network.Name, standing)
		}
		network.planEnd = nil
	}
}

// Whether status, what the owner's app shows of the storage, tells the time after the plan's end as it stands.
func (self *userHome8Network) appShowsPlanEnd(status *sdk.SidecarStorageStatus) bool {
	planEnd, fell := self.planEnd, userHome8Millis(self.fell)
	switch {
	case planEnd == nil:
		return status.PlanEndId == "" && status.PlanEndDeletesAtMillis == 0
	case status.PlanEndChosen != planEnd.chosen || 1 < max(status.PlanEndedAtMillis-fell, fell-status.PlanEndedAtMillis):
		return false
	case planEnd.deleted:
		return status.PlanEndId == sdk.SidecarStoragePlanEndDeleted && status.PlanEndDeletesAtMillis == 0 && status.PlanEndByteCount == 0
	}
	return status.PlanEndId == sdk.SidecarStoragePlanEndKept && status.PlanEndDeletesAtMillis == userHome8Millis(planEnd.day) && int64(len(self.text)) < status.PlanEndByteCount
}

// What an app shows of the time after a plan's end, for the case's screens.
func userHome8PlanEndWords(status *sdk.SidecarStorageStatus) string {
	who := "the plan ran out"
	if status.PlanEndChosen {
		who = "ended by the owner"
	}
	return fmt.Sprintf("%s, %s until %s", who, status.PlanEndId, time.UnixMilli(status.PlanEndDeletesAtMillis).UTC().Format("January 2, 2006"))
}

// Lets the worker's jobs run at their own times until each network's files are shredded. What a network needs to go on
// stays: its log, the repo with its configuration, and what our servers count of both. evs answers a read with the
// deletion, and each laptop shows it.
func (self *userHome8Journey) requireDeleted(ctx context.Context, networks ...*userHome8Network) {
	t := self.t
	t.Helper()
	stored, versions := map[*userHome8Network]int64{}, map[*userHome8Network]uint64{}
	for _, network := range networks {
		state, err := model.GetNetworkQuotaState(ctx, network.NetworkId)
		tip, tipErr := model.ConfigTip(ctx, network.NetworkId)
		if err != nil || tipErr != nil || state == nil || tip == nil || network.planEnd == nil {
			t.Fatalf("before its deletion %s stores %+v with its log at %v: %v, %v", network.Name, state, tip, err, tipErr)
		}
		stored[network], versions[network] = state.StoredByteCount, tip.GetVersion()
	}
	left := func() []string {
		names := []string{}
		for _, network := range networks {
			standing := self.standing(ctx, network)
			if state := self.jobs.repo(ctx, network).GetState(); standing == nil || standing.Standing != model.NetworkPlanEndStandingDeleted || state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
				names = append(names, fmt.Sprintf("%s (repo %s, %+v)", network.Name, state, standing))
			}
		}
		return names
	}
	started := self.clock.Now()
	for names := left(); 0 < len(names); names = left() {
		if 7*24*time.Hour < self.clock.Now().Sub(started) {
			t.Fatalf("a week after their day the worker had not deleted %v", names)
		}
		self.clock.advanceTo(self.jobs.nextRun())
		self.jobs.run(ctx)
	}
	// a shred waits out the time evs keeps a repo's state, here on the worker's clock alone, which evs does not share
	select {
	case <-ctx.Done():
	case <-time.After(evsservice.DefaultEvsSettings().RepoCacheTtl):
	}
	for _, network := range networks {
		network.planEnd.deleted = true
		if standing := self.standing(ctx, network); standing.StartTime == nil || standing.DeletedTime == nil || standing.StartTime.Before(network.planEnd.day) {
			t.Fatalf("%s's deletion, due %s, reads %+v", network.Name, network.planEnd.day, standing)
		}
		self.requireSettingsStay(ctx, network, versions[network])
		if state, err := model.GetNetworkQuotaState(ctx, network.NetworkId); err != nil || state == nil || state.StoredByteCount <= 0 || stored[network] <= state.StoredByteCount {
			t.Fatalf("after its deletion %s counts %+v, %d bytes before: %v", network.Name, state, stored[network], err)
		}
		if _, err := network.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userHome8FilePath, Fresh: true}, &strings.Builder{}); !sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_SHREDDING) {
			t.Fatalf("%s's laptop is not told that its files are deleted: %v", network.Name, err)
		}
		self.requireShown(ctx, network)
	}
}

// The network's log stands, no shorter than version, and its laptop follows it, and so does the repo with its
// configuration.
func (self *userHome8Journey) requireSettingsStay(ctx context.Context, network *userHome8Network, version uint64) {
	t := self.t
	t.Helper()
	head, err := model.GetNetworkAclHead(ctx, network.NetworkId)
	tip, tipErr := model.ConfigTip(ctx, network.NetworkId)
	if err != nil || tipErr != nil || head == nil || tip == nil || tip.GetVersion() < version {
		t.Fatalf("%s's log stood at %d, and now its head is %+v and its tip %v: %v, %v", network.Name, version, head, tip, err, tipErr)
	}
	if err := network.Owner().Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("%s's laptop does not follow the log that stayed: %v", network.Name, err)
	}
	configId, err := gkmConcurrencyConfigRepoId(network.Owner())
	if err != nil {
		t.Fatal(err)
	}
	if state := self.jobs.placed(ctx, network, configId).GetState(); state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
		t.Fatalf("the repo with %s's configuration is %s", network.Name, state)
	}
}

// Nothing brings the files back, however long the networks' devices ran on since, and what stayed is still there.
func (self *userHome8Journey) requireStaysDeleted(ctx context.Context, networks ...*userHome8Network) {
	self.t.Helper()
	for _, network := range networks {
		standing := self.standing(ctx, network)
		if state := self.jobs.repo(ctx, network).GetState(); standing == nil || standing.Standing != model.NetworkPlanEndStandingDeleted ||
			!standing.UnpaidTime.Equal(network.planEnd.unpaid) || state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
			self.t.Fatalf("since its deletion %s stands as %+v, its repo %s", network.Name, standing, state)
		}
		self.requireSettingsStay(ctx, network, 1)
	}
}
