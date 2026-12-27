package model

// What GET /sidecar/limits says of a network's files after its plan's end (QuotaLimits.PlanEnd; owner decision 1504).

import (
	"context"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// How long past its day a deletion may take to begin before the day counts as no longer fixed.
const networkPlanEndDayLate = planEndDayLength

// The limits with what becomes of the network's files, read fresh, so a payment, a move and the deletion show at the next
// request. A network with a plan or credit, whose storage is home, or that has nothing with us but its settings, keeps none.
// One whose log is home before its files are proven there is told that they are still here, with no day. A read that fails
// leaves it out.
func NetworkPlanEndLimits(ctx context.Context, networkId server.Id, limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	if limits == nil || !networkPlanEndNoticesOn() {
		return limits
	}
	now := server.NowUtc()
	settings := DefaultNetworkPlanEndNoticeSettings()
	var plan, unproven *networkPlanEnd
	if failure := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			plan = loadNetworkPlanEndIn(ctx, conn, networkId, now, settings, false)
			if plan == nil {
				unproven = loadNetworkPlanEndUnproven(ctx, conn, networkId, now, settings)
			}
		})
	}); failure != nil {
		glog.Warningf("[quota]%s: what became of its files did not read: %v\n", networkId, failure)
		return limits
	}
	planEnd := plan.quotaPlanEnd(now, server.CurrentSidecarConfig().DowngradeGraceMode())
	if plan == nil {
		planEnd = unproven.quotaPlanEndUnproven()
	}
	if planEnd == nil {
		return limits
	}
	ended := *limits
	ended.PlanEnd = planEnd
	return &ended
}

// The network as its devices are told of it. A legal hold is never named: it doesn't change what this says.
func (self *networkPlanEnd) quotaPlanEnd(now time.Time, mode server.SidecarDowngradeGraceMode) *sidecar.QuotaPlanEnd {
	if self == nil || !self.fixed {
		return nil
	}
	planEnd := &sidecar.QuotaPlanEnd{EndTime: self.EndTime, Chosen: self.Chosen, ByteCount: self.contentByteCount()}
	if self.StartTime != nil {
		planEnd.State = sidecar.QuotaPlanEndStateDeleted
		if self.DeletedTime != nil {
			planEnd.ByteCount = 0
		}
		return planEnd
	}
	if planEnd.ByteCount == 0 {
		return nil
	}
	switch {
	case self.moving:
		planEnd.State = sidecar.QuotaPlanEndStateMoving
	case self.HeldReason != "", self.paying, !mode.Sends(),
		!mode.Deletes() && !now.Before(self.DeleteTime),
		!now.Before(self.DeleteTime.Add(networkPlanEndDayLate)):
		planEnd.State = sidecar.QuotaPlanEndStateHeld
	default:
		planEnd.State = sidecar.QuotaPlanEndStateKept
		deleteTime := self.DeleteTime
		planEnd.DeleteTime = &deleteTime
	}
	return planEnd
}

// The network as its devices are told of it while its log is home and its own store has not proven that it holds everything:
// moving while a device still says so, else held, and in neither is anything deleted.
func (self *networkPlanEnd) quotaPlanEndUnproven() *sidecar.QuotaPlanEnd {
	if self == nil || self.StartTime != nil || self.storedByteCount <= 0 {
		return nil
	}
	planEnd := &sidecar.QuotaPlanEnd{
		State:     sidecar.QuotaPlanEndStateHeld,
		EndTime:   self.EndTime,
		Chosen:    self.Chosen || self.reasonChosen != nil && *self.reasonChosen,
		ByteCount: self.storedByteCount,
	}
	if self.moving {
		planEnd.State = sidecar.QuotaPlanEndStateMoving
	}
	return planEnd
}
