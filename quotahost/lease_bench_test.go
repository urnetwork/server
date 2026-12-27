// §22.5's hot-path gate on §20's Spend: BenchmarkQuotaLeaseSpend, budgets.yml's quota-spend row, 0 allocations. Its
// inline half, no PostgreSQL and no Redis call, is TestLeaseSpendHoldsToItsInlinePathRow (lease_test.go).

package quotahost

import (
	"math"
	"testing"
)

// One write's debit against a live lease with bytes reserved, far above the mark at which it wakes its renewal.
func BenchmarkQuotaLeaseSpend(b *testing.B) {
	entry := &quotaLeaseEntry{}
	entry.available.Store(math.MaxInt64)
	handle := &quotaLeaseHandle{entry: entry}
	b.ReportAllocs()
	for b.Loop() {
		if !handle.Spend(1) {
			b.Fatal("a spend within the lease refused")
		}
	}
}
