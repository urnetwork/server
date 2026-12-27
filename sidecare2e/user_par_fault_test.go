//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/server/sidecart3"
)

// Passes one checkpoint of the case. On the checkpoint the seed picks under chaos, fault meets what the case asks of the
// network's services while during runs, and has met it by during's end.
func (self *parStockRun) disturb(t testing.TB, stack *parStack, fault sidecart3.T3ApiFault, during func()) {
	t.Helper()
	if self == nil {
		during()
		return
	}
	index := self.reached
	self.reached++
	if !self.chaos || uint64(index) != self.seed%uint64(self.checkpoints) {
		during()
		return
	}
	over := (&userVariantRun{Case: self.caseName, Chaos: true}).Disturb(t, stack.world, 0, 1, fault)
	during()
	over()
	self.cuts++
}
