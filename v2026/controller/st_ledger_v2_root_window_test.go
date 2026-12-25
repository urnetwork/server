package controller

// st_ledger_v2_root_window_test.go — the v2 epoch step under the owner's wider
// root commit window (2026-12-14: 14,400 blocks, two days, scheduled on the
// coordinator under the same policy hash from a later epoch). The driver reads
// each epoch's window from the chain, so it closes and commits after the old
// 1,200 blocks have passed, and concludes a miss only when the wider window
// has closed.

import (
	"reflect"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestStLedgerV2DriverCommitsInsideAWidenedWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		f.chain.window = 14_400
		a, b := ledgerV2Coldkey(1), ledgerV2Coldkey(2)
		f.chain.emission[5], f.chain.emission[6], f.chain.emission[7] = 1000, 2000, 4000
		f.builder.earners[5], f.builder.earners[6], f.builder.earners[7] = [][32]byte{a}, [][32]byte{b}, [][32]byte{a}
		f.chain.head = f.chain.end(5) + 10
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 5, 0, 0), model.StPublishStatusConfirmed, false, "")
		f.takeLog()
		f.chain.approvals = 1

		// 1,201 blocks after epoch 6's end, past what the window was: closed
		// and committed
		f.chain.head = f.chain.end(6) + 1_201
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 6, 0, 0), model.StPublishStatusConfirmed, false, "")
		if p := f.chain.pending; p == nil || p.Epoch != 6 {
			t.Fatalf("epoch 6's root is not pending: %+v", p)
		}
		if len(*f.alerts) != 0 {
			t.Fatalf("alerts %v", *f.alerts)
		}

		// past the wider window, a close is missed at its last block
		f.chain.head = f.chain.end(7) + f.chain.window + 1
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 7, 0, 0), model.StPublishStatusMissed, false, "close window closed at block")
		if got := f.publishes(7); !reflect.DeepEqual(got, []string{"v2commit missed"}) {
			t.Fatalf("epoch 7 publishes %v", got)
		}
	})
}
