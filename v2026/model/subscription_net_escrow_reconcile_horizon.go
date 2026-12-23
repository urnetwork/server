// The scheduled reconciliation's horizon: how it stops testing every ended
// balance for an open contract on every pass (CPUOPT10 data 9). The test of
// the 14 million or so non-current balances was about one PostgreSQL backend
// while it ran, and it found nothing in the balances that had ended long ago.
//
// A full pass tests every non-current balance, as every pass did before. A
// balance that ended before the full pass started, less EndedMargin, and had
// no open contract when the pass read it, never gets one:
//   - A contract takes escrow only from a balance that is active and current
//     when the contract is admitted (escrowTransferBalanceSql,
//     redisGrantSelectedCurrent), and an admission's transaction ends well
//     within the margin, so none is still in flight once the margin passed.
//   - An end time only moves to the time of the change, when a refund or a
//     clawback ends a balance now, or later, when a restore puts the end back
//     or a queued year moves to start now. So a balance that ends again after
//     the full pass ends after the pass started.
//   - A contract's outcome is never cleared, and an escrow row is never made
//     unsettled again, so an open contract can only close.
//
// So the full pass sets the horizon: its start less the margin, or the end of
// the oldest balance in which it found an open contract, whichever is older.
// Until the next full pass, a pass tests only the balances that end at or
// after the horizon. Every other non-current balance is still read and paged
// as before, and counts as having no open contract, which is what its test
// would find. A full pass runs again once FullPassInterval has passed, which
// keeps today's guarantee, a test of every balance, at least daily, even if one
// of these rules were ever broken.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

type NetEscrowReconcileSettings struct {
	// The longest a scheduled reconciliation goes without a full pass, which
	// tests every non-current balance for an open contract. Non-positive makes
	// every pass full.
	FullPassInterval time.Duration
	// How long before a full pass started a balance must have ended for the
	// pass to settle that it has no open contract. Longer than any contract
	// admission transaction, which checks that its balances are current and
	// then inserts their escrow, and than the hosts' clock skew; a day, far
	// beyond both, so it needs no measurement.
	EndedMargin time.Duration
	// The least time from the start of one scheduled run to the start of the
	// next (owner, 2026-12-04: at most every 15 minutes). Before the horizon a
	// run took about 10 minutes and the next started 5 minutes after it ended;
	// a shorter run would otherwise start the next sooner, and each run also
	// checks every current balance in Redis. A run that takes longer is
	// followed at once.
	RunStartInterval time.Duration
}

func DefaultNetEscrowReconcileSettings() *NetEscrowReconcileSettings {
	return &NetEscrowReconcileSettings{
		FullPassInterval: 24 * time.Hour,
		EndedMargin:      24 * time.Hour,
		RunStartInterval: 15 * time.Minute,
	}
}

// What a full pass leaves for the scheduled passes after it.
type NetEscrowReconcileHorizon struct {
	// When the last full pass started, by its process's clock.
	FullPassStartTime time.Time `json:"full_pass_start_time"`
	// A balance that ended before this had no open contract, and cannot get
	// one, so a pass before the next full pass does not test it.
	EndedBeforeTime time.Time `json:"ended_before_time"`
}

// ReconcileCachedNetEscrowWithHorizon is ReconcileCachedNetEscrow for the
// scheduled task: a full pass when the horizon is nil or FullPassInterval has
// passed since its full pass, which returns a new horizon, and otherwise a pass
// that tests only the balances that end at or after the horizon, which returns
// the same horizon. full says which it was.
func ReconcileCachedNetEscrowWithHorizon(
	ctx context.Context,
	horizon *NetEscrowReconcileHorizon,
	settings *NetEscrowReconcileSettings,
) (driftByNetworkId map[server.Id]ByteCount, balanceCount int, nextHorizon *NetEscrowReconcileHorizon, full bool) {
	now := server.NowUtc()
	full = netEscrowReconcileFullPassDue(horizon, now, settings)
	var checkEndedFrom *time.Time
	if !full {
		checkEndedFrom = &horizon.EndedBeforeTime
	}
	driftByNetworkId, balanceCount, oldestOpenEndTime := reconcileNetEscrow(ctx, now, true, true, checkEndedFrom)
	if full {
		nextHorizon = nextNetEscrowReconcileHorizon(now, oldestOpenEndTime, settings)
	} else {
		nextHorizon = horizon
	}
	return
}

// Whether a pass at now must test every non-current balance: there is no
// horizon, its full pass is FullPassInterval or more ago, or it is in this
// process's future (a clock that moved back).
func netEscrowReconcileFullPassDue(horizon *NetEscrowReconcileHorizon, now time.Time, settings *NetEscrowReconcileSettings) bool {
	if horizon == nil || settings.FullPassInterval <= 0 || settings.EndedMargin < 0 {
		return true
	}
	if now.Before(horizon.FullPassStartTime) || !now.Before(horizon.FullPassStartTime.Add(settings.FullPassInterval)) {
		return true
	}
	// a horizon after its own full pass's margin is not one a full pass set
	return horizon.FullPassStartTime.Add(-settings.EndedMargin).Before(horizon.EndedBeforeTime)
}

// The horizon of a full pass that started at startTime and found an open
// contract in a balance that ended at oldestOpenEndTime at the earliest (nil
// when it found none).
func nextNetEscrowReconcileHorizon(startTime time.Time, oldestOpenEndTime *time.Time, settings *NetEscrowReconcileSettings) *NetEscrowReconcileHorizon {
	endedBeforeTime := startTime.Add(-settings.EndedMargin)
	if oldestOpenEndTime != nil && oldestOpenEndTime.Before(endedBeforeTime) {
		endedBeforeTime = *oldestOpenEndTime
	}
	return &NetEscrowReconcileHorizon{
		FullPassStartTime: startTime,
		EndedBeforeTime:   endedBeforeTime,
	}
}
