package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// What the country reserve adds to the reads of the whole fleet that carry the
// reliability rule (provider_country_reserve.go): the lanes of the due list and the
// census of the website checks. The fleet is synthetic, 80,000 connected providers with
// three scores each, a tenth of them under a floor, and 120 rows in the reserve.

// Keeps the statements of one read, with their arguments.
type countryReserveTestTracer struct {
	statements []pgx.TraceQueryStartData
}

func (self *countryReserveTestTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	self.statements = append(self.statements, data)
	return ctx
}

func (self *countryReserveTestTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// A node of a plan, as EXPLAIN writes it.
type countryReserveTestPlanNode struct {
	NodeType     string                       `json:"Node Type"`
	SubplanName  string                       `json:"Subplan Name"`
	RelationName string                       `json:"Relation Name"`
	Hit          float64                      `json:"Shared Hit Blocks"`
	Read         float64                      `json:"Shared Read Blocks"`
	Rows         float64                      `json:"Actual Rows"`
	PlannedRows  float64                      `json:"Plan Rows"`
	Plans        []countryReserveTestPlanNode `json:"Plans"`
}

type countryReserveTestPlan struct {
	Plan          countryReserveTestPlanNode `json:"Plan"`
	ExecutionTime float64                    `json:"Execution Time"`
}

// The reads of the relation: how many are in a subplan, run per row or hashed, and how
// many the planner joins.
func (self *countryReserveTestPlanNode) reads(relation string, inSubplan bool) (subplans int, joins int) {
	inSubplan = inSubplan || strings.HasPrefix(self.SubplanName, "SubPlan")
	if self.RelationName == relation {
		if inSubplan {
			subplans += 1
		} else {
			joins += 1
		}
	}
	for i := range self.Plans {
		childSubplans, childJoins := self.Plans[i].reads(relation, inSubplan)
		subplans += childSubplans
		joins += childJoins
	}
	return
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

func countryReserveTestExplain(ctx context.Context, t testing.TB, query string, args []any) countryReserveTestPlan {
	t.Helper()
	plans := []countryReserveTestPlan{}
	server.Db(ctx, func(conn server.PgConn) {
		var raw []byte
		server.Raise(conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw))
		server.Raise(json.Unmarshal(raw, &plans))
	}, server.OptNoRetry())
	connect.AssertEqual(t, len(plans), 1)
	return plans[0]
}

// Every read costs what it did before the reserve: the same reliability rule joined, not
// checked per provider, and no more than a fifth more pages. The census checks the rule
// per provider, and the planner expects as many admitted providers of it as before, so it
// joins them as before. The times are logged, since a shared machine's don't decide a
// test.
func TestCountryReserveKeepsTheFleetReadsCheap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlCensusDeadlineFleet(t, now)
		server.Tx(ctx, func(tx server.PgTx) {
			// a location for two of three, health for two of three, old for half of
			// them, so that every lane has work
			server.RaisePgResult(tx.Exec(ctx, `WITH numbered AS (
				SELECT client_id, country_location_id, row_number() OVER (ORDER BY client_id) AS n FROM network_client_location_reliability
			) INSERT INTO provider_egress_location (client_id, location_id, country_code, observed_at, update_time)
				SELECT client_id, country_location_id, 'zz', $1::timestamp - (n % 48) * interval '1 hour', $1::timestamp - (n % 48) * interval '1 hour'
				FROM numbered WHERE n % 3 <> 0`, now))
			server.RaisePgResult(tx.Exec(ctx, `WITH numbered AS (
				SELECT client_id, row_number() OVER (ORDER BY client_id) AS n FROM network_client
			) DELETE FROM provider_egress_health USING numbered
				WHERE numbered.client_id = provider_egress_health.client_id AND n % 3 = 1`))
			server.RaisePgResult(tx.Exec(ctx, `WITH numbered AS (
				SELECT client_id, row_number() OVER (ORDER BY client_id) AS n FROM network_client
			) UPDATE provider_egress_health SET measured_at = $1::timestamp - interval '30 hours' FROM numbered
				WHERE numbered.client_id = provider_egress_health.client_id AND n % 2 = 0`, now))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_country_reserve (client_id, serving, expire_time)
				SELECT client_id, row_number() OVER () % 2 = 0, $1::timestamp + interval '5 hours'
				FROM client_connection_reliability_score
				WHERE lookback_index = 1 AND independent_reliability_weight < 0.5
				ORDER BY client_id LIMIT 120`, now))
			for _, table := range []string{"provider_egress_location", "provider_egress_health", "provider_country_reserve"} {
				server.RaisePgResult(tx.Exec(ctx, "ANALYZE "+table))
			}
		})

		// the lanes of the due list, as it sends them
		tracer := &countryReserveTestTracer{}
		scope, err := server.NewTestPgQueryScope(ctx, tracer)
		server.Raise(err)
		func() {
			defer func() { server.Raise(scope.Close()) }()
			GetProviderEgressLocationDueShardedWithDiagnostics(ctx, now.Add(-24*time.Hour), now.Add(-time.Hour), 100000, 0, 1)
		}()
		type read struct {
			name   string
			after  string
			before string
			args   []any
			// the rule is one the planner can join
			joined bool
			// the planner's estimate of the fleet's rows stays
			estimated bool
		}
		reads := []read{}
		except := " AND NOT " + providerCountryReserveSql("provider_reliability.client_id", false)
		for _, statement := range tracer.statements {
			if strings.Contains(statement.SQL, except) {
				reads = append(reads, read{
					name:   fmt.Sprintf("due list lane %d", len(reads)+1),
					after:  statement.SQL,
					before: strings.Replace(statement.SQL, except, "", 1),
					args:   statement.Args,
					joined: true,
				})
			}
		}
		if len(reads) != 4 {
			t.Fatalf("the due list sent %d statements with the reliability rule, want 4", len(reads))
		}
		census := providerUrlProbeFleetSql(1)
		withoutHistory := providerProbeWithoutHistorySql("provider.client_id")
		connect.AssertEqual(t, strings.Count(census, withoutHistory), 1)
		reads = append(reads, read{
			name:      "census",
			after:     census,
			before:    strings.Replace(census, withoutHistory, providerIntentProbePrioritySql("provider.client_id"), 1),
			args:      []any{now, ProvideModePublic, ProviderUrlProbeRunTarget, now.Add(-ProviderEgressProbeRefreshAge)},
			estimated: true,
		})

		for _, read := range reads {
			const runCount = 7
			beforeTimes, afterTimes := []float64{}, []float64{}
			var before, after countryReserveTestPlan
			// in turns, so that a slow moment meets both
			for range runCount {
				before = countryReserveTestExplain(ctx, t, read.before, read.args)
				after = countryReserveTestExplain(ctx, t, read.after, read.args)
				beforeTimes = append(beforeTimes, before.ExecutionTime)
				afterTimes = append(afterTimes, after.ExecutionTime)
			}
			slices.Sort(beforeTimes)
			slices.Sort(afterTimes)
			beforePages, afterPages := before.Plan.Hit+before.Plan.Read, after.Plan.Hit+after.Plan.Read
			subplans, joins := after.Plan.reads("client_connection_reliability_score", false)
			t.Logf(
				"%s: before %.1f ms (%.1f to %.1f), %.0f pages, %.0f rows; after %.1f ms (%.1f to %.1f), %.0f pages, %.0f rows; times %.2f; score reads joined %d, in subplans %d",
				read.name,
				beforeTimes[runCount/2], beforeTimes[0], beforeTimes[runCount-1], beforePages, before.Plan.Rows,
				afterTimes[runCount/2], afterTimes[0], afterTimes[runCount-1], afterPages, after.Plan.Rows,
				afterTimes[runCount/2]/beforeTimes[runCount/2], joins, subplans,
			)
			if read.joined && (subplans != 0 || joins == 0) {
				t.Errorf("%s reads the scores in %d subplans and %d joins, want joins alone", read.name, subplans, joins)
			}
			if read.estimated {
				const fleet = "network_client_location_reliability"
				if beforeRows, afterRows := before.Plan.plannedRows(fleet), after.Plan.plannedRows(fleet); len(afterRows) != 1 || !slices.Equal(beforeRows, afterRows) {
					t.Errorf("%s expects %v providers with the reserve and %v without it", read.name, afterRows, beforeRows)
				}
			}
			if 1.2*beforePages+100 < afterPages {
				t.Errorf("%s reads %.0f pages with the reserve and %.0f without it", read.name, afterPages, beforePages)
			}
		}
	})
}
