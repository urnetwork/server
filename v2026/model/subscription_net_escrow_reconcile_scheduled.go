// The schedule of the net escrow reconciliation. One round checks every current
// balance (ReconcileCachedNetEscrow). A round may take more than one run: a run
// that has used its time ends between two pages with its position, and the next
// run goes on after it. So a round completes however many balances are current
// and however slowly their pages are read, and no run is cut off at its limit
// and starts again from the first balance.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

type NetEscrowReconcileSettings struct {
	// The least time from the start of one scheduled run to the start of the
	// next (owner, 2026-12-04: at most every 15 minutes). Each run checks every
	// current balance in Redis, so a short run does not start the next one
	// sooner. A run that takes longer is followed at once.
	RunStartInterval time.Duration
	// The longest one run may take. Well under RunStartInterval, so a run that
	// is cut off is over before the next one is due, and its failure shows.
	RunMaxTime time.Duration
	// How long a run starts new pages. Under RunMaxTime by at least one page's
	// statement timeout, so that a run ends with its position. A run always
	// checks at least one page.
	RunPageTime time.Duration
	// The number of balances in one page.
	PageBalanceCount int
}

func DefaultNetEscrowReconcileSettings() *NetEscrowReconcileSettings {
	return &NetEscrowReconcileSettings{
		RunStartInterval: 15 * time.Minute,
		RunMaxTime:       10 * time.Minute,
		RunPageTime:      7 * time.Minute,
		PageBalanceCount: netEscrowReconcilePageBalanceCount,
	}
}

// ReconcileCachedNetEscrowAfter is one scheduled run of
// ReconcileCachedNetEscrow. It checks the current balances whose ids follow
// after, from the first when it is nil. nextAfter is the position for the next
// run when RunPageTime ended this one, and nil when the round is complete.
func ReconcileCachedNetEscrowAfter(
	ctx context.Context,
	after *server.Id,
	settings *NetEscrowReconcileSettings,
) (driftByNetworkId map[server.Id]ByteCount, balanceCount int, nextAfter *server.Id) {
	run := &netEscrowReconcileRun{
		pageBalanceCount: settings.PageBalanceCount,
		pageEndTime:      time.Now().Add(settings.RunPageTime),
	}
	if after != nil {
		run.after = *after
	}
	driftByNetworkId, balanceCount = reconcileNetEscrow(ctx, server.NowUtc(), true, true, false, run)
	return driftByNetworkId, balanceCount, run.nextAfter
}

// The part of the current balances that one call of reconcileNetEscrow checks.
type netEscrowReconcileRun struct {
	after            server.Id
	pageBalanceCount int
	// When the run starts no more pages after its first; zero for no end.
	pageEndTime time.Time
	// Set when the run ended before the last current balance.
	nextAfter *server.Id
}

func newNetEscrowReconcileRound() *netEscrowReconcileRun {
	return &netEscrowReconcileRun{pageBalanceCount: netEscrowReconcilePageBalanceCount}
}

// Whether the run ends before another page, with its position at cursor.
func (self *netEscrowReconcileRun) endAt(cursor server.Id) bool {
	if self.pageEndTime.IsZero() || time.Now().Before(self.pageEndTime) {
		return false
	}
	self.nextAfter = &cursor
	return true
}
