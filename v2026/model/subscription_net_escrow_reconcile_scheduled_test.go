package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A run whose time is over hands its position on, and the next one goes on
// after it: every run gets one page further even when each page uses up a whole
// run, the round repairs every current balance once, and the round after it
// starts from the first again.
func TestNetEscrowRoundGoesOnAcrossRuns(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		fixtures := []netEscrowOrderingTestFixture{}
		reserved := map[server.Id]ByteCount{}
		for _, byteCount := range []ByteCount{11, 12, 13} {
			f := newNetEscrowOrderingTestFixture(t, ctx)
			createNetEscrowOrderingTestContract(ctx, f, byteCount)
			fixtures = append(fixtures, f)
			reserved[f.balanceId] = byteCount
		}
		slices.SortFunc(fixtures, func(a, b netEscrowOrderingTestFixture) int {
			return a.balanceId.Cmp(b.balanceId)
		})
		settings := DefaultNetEscrowReconcileSettings()
		settings.PageBalanceCount = 1
		settings.RunPageTime = 0

		for round := range 2 {
			for _, f := range fixtures {
				Testing_DeleteNetEscrow(ctx, f.balanceId)
			}
			var after *server.Id
			for i, f := range fixtures {
				drift, count, nextAfter := ReconcileCachedNetEscrowAfter(ctx, after, settings)
				if count != 1 || len(drift) != 1 || drift[f.sourceNetworkId] != -reserved[f.balanceId] {
					t.Fatalf("round %d run %d checked %d balances with drift %v, want the next one repaired", round, i, count, drift)
				}
				if nextAfter == nil || *nextAfter != f.balanceId {
					t.Fatalf("round %d run %d hands on %v, want the balance it checked", round, i, nextAfter)
				}
				after = nextAfter
			}
			// nothing is left after the last full page
			if drift, count, nextAfter := ReconcileCachedNetEscrowAfter(ctx, after, settings); count != 0 || len(drift) != 0 || nextAfter != nil {
				t.Fatalf("round %d didn't end: %d balances, drift %v, position %v", round, count, drift, nextAfter)
			}
			for _, f := range fixtures {
				if byteCount := Testing_NetEscrowByteCount(ctx, f.balanceId); byteCount != reserved[f.balanceId] {
					t.Fatalf("round %d left %d reserved, want %d", round, byteCount, reserved[f.balanceId])
				}
			}
		}

		// a run with time left checks the whole round, page by page
		settings.RunPageTime = time.Minute
		for _, f := range fixtures {
			Testing_DeleteNetEscrow(ctx, f.balanceId)
		}
		drift, count, nextAfter := ReconcileCachedNetEscrowAfter(ctx, nil, settings)
		if count != len(fixtures) || len(drift) != len(fixtures) || nextAfter != nil {
			t.Fatalf("a run with time left checked %d balances with drift %v and hands on %v", count, drift, nextAfter)
		}
	})
}

// A run that starts a page as its time ends still ends with its position
// before the task's limit cuts it off.
func TestNetEscrowRunLeavesRoomForItsLastPage(t *testing.T) {
	settings := DefaultNetEscrowReconcileSettings()
	if settings.RunMaxTime < settings.RunPageTime+netEscrowReservationPageStatementTimeout {
		t.Fatalf("a run starts pages for %s of its %s, a page may take %s",
			settings.RunPageTime, settings.RunMaxTime, netEscrowReservationPageStatementTimeout)
	}
}
