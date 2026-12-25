package quotahost

// budgets.yml's quota-spend row (§22.5's §20 row): an edge spends from a live lease for each packet it carries, so Spend
// is an atomic add that allocates nothing. The inline path's reach to Redis and PostgreSQL is quota-spend-inline's.

import (
	"math"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// Spend on a live lease with bytes reserved.
func BenchmarkQuotaLeaseSpend(b *testing.B) {
	entry := &quotaLeaseEntry{wake: make(chan struct{}, 1)}
	entry.available.Store(math.MaxInt64)
	lease := &quotaLeaseHandle{entry: entry}
	b.ReportAllocs()
	spent := int64(0)
	for b.Loop() {
		if !lease.Spend(1400) {
			b.Fatal("a live lease with bytes reserved refused to be spent from")
		}
		spent += 1400
	}
	if entry.spent.Load() != spent {
		b.Fatalf("the lease counts %d bytes of the %d spent", entry.spent.Load(), spent)
	}
}

// Holds the benchmark to the row, which sidecar's own check of the ledger does for its module alone.
func TestQuotaLeaseSpendHoldsItsBudget(t *testing.T) {
	ledger, err := sidecartest.LoadBudgets()
	if err != nil {
		t.Fatal(err)
	}
	budget := ledger.Named(sidecartest.BudgetKindBench, "BenchmarkQuotaLeaseSpend")
	if budget == nil {
		t.Fatal("budgets.yml has no row for Spend")
	}
	result := testing.Benchmark(BenchmarkQuotaLeaseSpend)
	report := sidecartest.CheckBudget(ledger, []*sidecartest.BenchResult{{
		Package: budget.ImportPath(), Name: budget.Name, Iterations: int64(result.N),
		AllocsPerOp: result.AllocsPerOp(), BytesPerOp: result.AllocedBytesPerOp(),
	}}, sidecartest.BudgetGateMerge)
	if !slices.Contains(report.Held, budget.Id) {
		t.Fatalf("%s after %d spends: %q, missing %q", budget.Id, result.N, report.Findings, report.Missing)
	}
}
