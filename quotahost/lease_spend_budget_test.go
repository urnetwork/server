package quotahost

// Holds BenchmarkQuotaLeaseSpend (lease_bench_test.go) to budgets.yml's quota-spend row.

import (
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// Sidecar's own check of the ledger runs the benchmarks of its module alone, and this one is server's.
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
	if result.N == 0 {
		// a benchmark that fails answers an empty result, which allocates nothing
		t.Fatal("the benchmark stopped before it measured a spend")
	}
	report := sidecartest.CheckBudget(ledger, []*sidecartest.BenchResult{{
		Package: budget.ImportPath(), Name: budget.Name, Iterations: int64(result.N),
		AllocsPerOp: result.AllocsPerOp(), BytesPerOp: result.AllocedBytesPerOp(),
	}}, sidecartest.BudgetGateMerge)
	if !slices.Contains(report.Held, budget.Id) {
		t.Fatalf("%s after %d spends: %q, missing %q", budget.Id, result.N, report.Findings, report.Missing)
	}
}
