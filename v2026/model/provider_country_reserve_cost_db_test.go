package model

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// What the country reserve adds to the read of the whole fleet that asks for it
// (provider_country_reserve.go), the census of the website checks. The fleet is
// synthetic, 80,000 connected providers with three scores each, a tenth of them under a
// floor, and 120 rows in the reserve.

// A node of a plan, as EXPLAIN writes it.
type countryReserveTestPlanNode struct {
	NodeType     string                       `json:"Node Type"`
	RelationName string                       `json:"Relation Name"`
	Hit          float64                      `json:"Shared Hit Blocks"`
	Read         float64                      `json:"Shared Read Blocks"`
	PlannedRows  float64                      `json:"Plan Rows"`
	Plans        []countryReserveTestPlanNode `json:"Plans"`
}

type countryReserveTestPlan struct {
	Plan          countryReserveTestPlanNode `json:"Plan"`
	ExecutionTime float64                    `json:"Execution Time"`
}

// The rows the planner expects of each read of the relation.
func (self *countryReserveTestPlanNode) plannedRows(relation string) (plannedRows []float64) {
	if self.RelationName == relation {
		plannedRows = append(plannedRows, self.PlannedRows)
	}
	for i := range self.Plans {
		plannedRows = append(plannedRows, self.Plans[i].plannedRows(relation)...)
	}
	return
}

// Runs the read without merge joins. Between them and hash joins the costs of this fleet
// are so close that the sample of its statistics decides, and they read other pages.
func countryReserveTestExplain(ctx context.Context, t testing.TB, query string, args []any) countryReserveTestPlan {
	t.Helper()
	plans := []countryReserveTestPlan{}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, "SET LOCAL enable_mergejoin = off"))
		var raw []byte
		server.Raise(tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw))
		server.Raise(json.Unmarshal(raw, &plans))
	}, server.OptNoRetry())
	connect.AssertEqual(t, len(plans), 1)
	return plans[0]
}

// The planner expects as many admitted providers of the census as before the reserve, so
// it chooses its joins as before, and by the same joins the census reads no more than a
// fifth more pages. The times are logged, since a shared machine's don't decide a test.
func TestCountryReserveKeepsTheFleetReadsCheap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlCensusDeadlineFleet(t, now)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_country_reserve (client_id, serving, expire_time)
				SELECT client_id, row_number() OVER () % 2 = 0, $1::timestamp + interval '5 hours'
				FROM client_connection_reliability_score
				WHERE lookback_index = 1 AND independent_reliability_weight < 0.5
				ORDER BY client_id LIMIT 120`, now))
			server.RaisePgResult(tx.Exec(ctx, "ANALYZE provider_country_reserve"))
		})

		after := providerUrlProbeFleetSql(1)
		withoutHistory := providerProbeWithoutHistorySql("provider.client_id")
		connect.AssertEqual(t, strings.Count(after, withoutHistory), 1)
		before := strings.Replace(after, withoutHistory, providerIntentProbePrioritySql("provider.client_id"), 1)
		args := []any{now, ProvideModePublic, ProviderUrlProbeRunTarget, now.Add(-ProviderEgressProbeRefreshAge)}

		const runCount = 7
		beforeTimes, afterTimes := []float64{}, []float64{}
		var beforePlan, afterPlan countryReserveTestPlan
		// in turns, so that a slow moment meets both
		for range runCount {
			beforePlan = countryReserveTestExplain(ctx, t, before, args)
			afterPlan = countryReserveTestExplain(ctx, t, after, args)
			beforeTimes = append(beforeTimes, beforePlan.ExecutionTime)
			afterTimes = append(afterTimes, afterPlan.ExecutionTime)
		}
		slices.Sort(beforeTimes)
		slices.Sort(afterTimes)
		beforePages, afterPages := beforePlan.Plan.Hit+beforePlan.Plan.Read, afterPlan.Plan.Hit+afterPlan.Plan.Read
		t.Logf(
			"census: before %.1f ms (%.1f to %.1f), %.0f pages; after %.1f ms (%.1f to %.1f), %.0f pages; times %.2f",
			beforeTimes[runCount/2], beforeTimes[0], beforeTimes[runCount-1], beforePages,
			afterTimes[runCount/2], afterTimes[0], afterTimes[runCount-1], afterPages,
			afterTimes[runCount/2]/beforeTimes[runCount/2],
		)
		const fleet = "network_client_location_reliability"
		if beforeRows, afterRows := beforePlan.Plan.plannedRows(fleet), afterPlan.Plan.plannedRows(fleet); len(afterRows) != 1 || !slices.Equal(beforeRows, afterRows) {
			t.Errorf("census expects %v providers with the reserve and %v without it", afterRows, beforeRows)
		}
		if 1.2*beforePages+100 < afterPages {
			t.Errorf("census reads %.0f pages with the reserve and %.0f without it", afterPages, beforePages)
		}
	})
}
