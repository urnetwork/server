//go:build sidecar_pending

// Compare the private ledger's direct charges with the same five service
// counter families read by the internal inference dashboard.
package computet3

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// Scrape only the counter families that back the nine inference panels. Each
// sample may have the provider and exactly one model or answer label.
func computeT3OverrunCounters(t testing.TB) map[string]float64 {
	t.Helper()
	gathered, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counters := map[string]float64{}
	for _, family := range gathered {
		suffix, direct := strings.CutPrefix(family.GetName(), "urnetwork_compute_direct_")
		if !direct {
			continue
		}
		dimension := "model"
		switch suffix {
		case "settled_total", "mismatches_total", "overruns_total", "overrun_nano_usd_total":
		case "overrun_answers_total":
			dimension = "answer"
		default:
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if metric.GetCounter() == nil || len(metric.GetLabel()) != 2 || labels["provider"] == "" || labels[dimension] == "" {
				t.Fatalf("unexpected direct counter labels on %s", suffix)
			}
			name := suffix + " " + labels["provider"] + " " + labels[dimension]
			counters[name] = metric.GetCounter().GetValue()
		}
	}
	return counters
}

// The alias settles without a mismatch. A known substitute within the hold
// and two overruns, one with no catalog list, account for the other calls.
// Neither settlement nor answer retries may count twice.
func TestDirectOverrunDashboardCounters(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		before := computeT3OverrunCounters(t)
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: t3.redis, Metrics: sidecarhost.NewMetrics()}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		t3.env = env
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(30))
		for _, call := range []struct {
			served string
			amount int64
			listed []string
		}{
			{served: "glm-5.2-0915", amount: computeT3Usd(1), listed: computeT3DirectListedIds},
			{served: "glm-5.2-pro", amount: computeT3Usd(1), listed: computeT3DirectListedIds},
			{served: "synthetic-private-id", amount: computeT3Usd(4)},
			{served: "glm-5.2-pro", amount: computeT3Usd(4), listed: computeT3DirectListedIds},
		} {
			agentId := server.NewId()
			request := direct.request(computeT3Usd(.05), computeT3Usd(4), []*model.ComputeBudgetLine{
				{SubjectId: agentId, Budget: model.ComputeBudgetAgent, Period: model.ComputeBudgetPeriodDay, CapNanoUsd: computeT3Usd(3)},
			})
			request.AgentId = &agentId
			hold := direct.admitDirect(request)
			for range 2 {
				if _, err := controller.ComputeDirectSettle(t3.env, t3.ctx, direct.settings, &controller.ComputeDirectSettleRequest{
					NetworkId: direct.networkId, OpKey: hold.OpKey, Outcome: computeT3Outcome(call.amount),
					Provider: direct.providerId, CatalogId: direct.catalogId, ServedModelId: call.served,
					DeclaredModelIds: computeT3DirectDeclaredIds, ListedModelIds: call.listed, Budgets: direct.budgets(),
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if direct.allowed() || direct.book().BookedCount != 4 {
			t.Fatal("the second overrun must pause the provider and all four charges must book")
		}
		for i, answer := range []string{"keep", "stop", "resume"} {
			decision := &model.ComputeOverrunDecision{NetworkId: direct.networkId, Provider: direct.providerId, SidecarId: direct.sidecarId, Revision: int64(i + 2), Answer: answer}
			for range 2 {
				if err := controller.ComputeAnswerOverrun(t3.env, t3.ctx, decision); err != nil {
					t.Fatal(err)
				}
			}
		}
		if t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id=$1 AND declared_id IS NOT NULL`, direct.networkId) != 3 ||
			t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id=$1 AND catalog_id='other' AND overrun_nano_usd=$2`, direct.networkId, computeT3Usd(1)) != 1 ||
			t3.queryInt(`SELECT sum(overrun_nano_usd)::bigint FROM compute_charge WHERE network_id=$1`, direct.networkId) != computeT3Usd(2) ||
			t3.queryInt(`SELECT overrun_count FROM compute_overrun_question WHERE network_id=$1 AND provider=2 AND answer='resume' AND revision=5`, direct.networkId) != 2 {
			t.Fatal("ledger charges and decisions did not match the four calls")
		}
		counters := computeT3OverrunCounters(t)
		for key, prior := range before {
			counters[key] -= prior
			if counters[key] == 0 {
				delete(counters, key)
			}
		}
		expected := map[string]float64{
			"settled_total engy engy-glm-5.2":              1,
			"settled_total engy engy-glm-5.2-pro":          2,
			"settled_total engy other":                     1,
			"mismatches_total engy engy-glm-5.2-pro":       2,
			"mismatches_total engy other":                  1,
			"overruns_total engy engy-glm-5.2-pro":         1,
			"overruns_total engy other":                    1,
			"overrun_nano_usd_total engy engy-glm-5.2-pro": 1_000_000_000,
			"overrun_nano_usd_total engy other":            1_000_000_000,
			"overrun_answers_total engy pause":             1,
			"overrun_answers_total engy keep":              1,
			"overrun_answers_total engy stop":              1,
			"overrun_answers_total engy resume":            1,
		}
		if !maps.Equal(counters, expected) {
			t.Fatalf("the %d observed counters disagree with the four booked charges and provider choices", len(counters))
		}
		data, err := json.Marshal(counters)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("inference dashboard samples %s", data)
	})
}
