//go:build sidecar_pending

// The parties outside the ledger that watch it (INTEGRATION.md 10.8, item 15): a collector that scrapes the five
// direct counter families, and the monitor, which reads the same charges in read-only transactions and posts to Slack.
// OVR-7 and OVR-8 stand on the same pieces in a world, where the monitor has a role of its own.
package computet3

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/monitort3"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

// Waits until fault has acted on count queries: the monitor has looked that often.
func awaitComputeT3Quiet(t testing.TB, ctx context.Context, fault *monitort3.T3MonitorFault, count int) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for fault.ActedCount() < count {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the monitor looked %d times of %d: %v", fault.ActedCount(), count, ctx.Err())
		}
	}
}

// Waits until count messages hold every one of parts.
func awaitComputeT3Messages(t testing.TB, ctx context.Context, slack *sidecartest.FakeSlack, count int, parts ...string) {
	t.Helper()
	if err := slack.Party().Await(ctx, func() bool { return count <= len(slack.Matching(parts...)) }); err != nil {
		t.Fatalf("%d messages hold %q, want %d: %v", len(slack.Matching(parts...)), parts, count, err)
	}
}

// One overrun a real settlement books is one counter each and one WARN, neither naming the network. The monitor says
// nothing of it while the ledger's migration has not run, and a database it cannot reach, or one that answers an
// aggregate no ledger holds, is a visibility alert that ends when the database answers as it should.
func TestOutsidePartiesWatchDirectOverruns(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ctx, cancel := context.WithTimeout(t3.ctx, 2*time.Minute)
		defer cancel()
		before, err := sidecart3.ScrapeT3Metrics()
		if err != nil {
			t.Fatal(err)
		}
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: t3.redis, Metrics: sidecarhost.NewMetrics()}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		t3.env = env
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(30))
		agentId := server.NewId()
		request := direct.request(computeT3Usd(.05), computeT3Usd(4), []*model.ComputeBudgetLine{
			{SubjectId: agentId, Budget: model.ComputeBudgetAgent, Period: model.ComputeBudgetPeriodDay, CapNanoUsd: computeT3Usd(3)},
		})
		request.AgentId = &agentId
		hold := direct.admitDirect(request)
		if _, err := controller.ComputeDirectSettle(t3.env, ctx, direct.settings, &controller.ComputeDirectSettleRequest{
			NetworkId: direct.networkId, OpKey: hold.OpKey, Outcome: computeT3Outcome(computeT3Usd(4)),
			Provider: direct.providerId, CatalogId: direct.catalogId, ServedModelId: "synthetic-private-id",
			DeclaredModelIds: computeT3DirectDeclaredIds, Budgets: direct.budgets(),
		}); err != nil {
			t.Fatal(err)
		}
		// a settlement reaches compute_charge, which the monitor reads, when it books
		if booked := direct.book(); booked.BookedCount != 1 {
			t.Fatalf("booked %d charges, want the settlement's one", booked.BookedCount)
		}

		after, err := sidecart3.ScrapeT3Metrics()
		if err != nil {
			t.Fatal(err)
		}
		const prefix = "urnetwork_compute_direct_"
		want := map[string]float64{
			prefix + `settled_total{model="other",provider="engy"}`:          1,
			prefix + `mismatches_total{model="other",provider="engy"}`:       1,
			prefix + `overruns_total{model="other",provider="engy"}`:         1,
			prefix + `overrun_nano_usd_total{model="other",provider="engy"}`: 1_000_000_000,
		}
		if rises := after.Rise(before, prefix); !reflect.DeepEqual(rises, want) {
			t.Fatalf("the scrape rose by %v, want %v", rises, want)
		}
		labels := map[string][]string{}
		for _, family := range []string{"settled_total", "mismatches_total", "overruns_total", "overrun_nano_usd_total"} {
			labels[prefix+family] = []string{"provider", "model"}
		}
		labels[prefix+"overrun_answers_total"] = []string{"provider", "answer"}
		secrets := append(sidecartest.IdentityForms(sidecar.Id(direct.networkId), sidecar.Id(direct.memberId), sidecar.Id(direct.sidecarId), sidecar.Id(agentId), sidecar.Id(hold.OpKey)), "synthetic-private-id")
		if err := errors.Join(after.CheckLabels(prefix, labels), after.CheckNone(secrets...)); err != nil {
			t.Fatal(err)
		}

		slack, err := sidecartest.NewFakeSlack(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer slack.Close()
		source, err := monitort3.NewT3MonitorSource(ctx, &monitort3.T3MonitorSourceSettings{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := source.PostgreSQL(ctx, "DELETE FROM compute_charge"); err == nil {
			t.Fatal("the monitor wrote")
		}
		signalSettings := monitor.DefaultInferenceOverrunsSettings()
		signalSettings.Cadence = 50 * time.Millisecond
		slackSettings := monitor.DefaultSlackAlertNotifierSettings()
		slackSettings.WebhookUrl = slack.WebhookUrl()
		slackSettings.Environment = "synthetic"
		slackSettings.StartDigestHold = 100 * time.Millisecond
		slackSettings.StartWindow = 100 * time.Millisecond
		slackSettings.PostInterval = 10 * time.Millisecond
		slackSettings.SummaryInterval = 50 * time.Millisecond
		// the migrations' version as the schema query reads it before any of the ledger's ran
		unmigrated := source.AddFault(monitort3.T3MonitorFaultArgs{Part: "inference-overruns-schema */", Change: func(rows []monitor.Row) []monitor.Row {
			return []monitor.Row{{"0", "f"}}
		}})
		loop := monitort3.StartT3Monitor(ctx, &monitort3.T3MonitorArgs{
			Source: source, Signals: []monitor.Signal{monitor.NewInferenceOverrunsSignalWithSettings(signalSettings)}, Slack: slackSettings,
		})
		closeLoop := sync.OnceFunc(func() {
			if err := loop.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		defer closeLoop()
		awaitComputeT3Quiet(t, ctx, unmigrated, 4)
		if messages := slack.Messages(); len(messages) != 0 {
			t.Fatalf("before the ledger's migration the monitor said %q", messages[0].Text)
		}
		unmigrated.Clear()
		if _, err := slack.AwaitMessage(ctx, "WARN", "inference-overrun", "inference/engy"); err != nil {
			t.Fatal(err)
		}
		const chargesPart = "monitor-signal-2.33-inference-overruns */"
		for _, args := range []monitort3.T3MonitorFaultArgs{
			{Part: chargesPart, Err: errors.New("synthetic outage")},
			// a provider's total below its one model's
			{Part: chargesPart, Change: func(rows []monitor.Row) []monitor.Row {
				return []monitor.Row{{"2", "engy-glm-5.2", "3", "60000000000", "3", "0"}, {"2", "", "2", "60000000000", "2", "1"}}
			}},
		} {
			raised := []string{"WARN", "cannot-observe", "pg/inference-overruns"}
			cleared := []string{"[CLEARED]", "pg/inference-overruns"}
			raisedCount, clearedCount := len(slack.Matching(raised...)), len(slack.Matching(cleared...))
			fault := source.AddFault(args)
			awaitComputeT3Messages(t, ctx, slack, raisedCount+1, raised...)
			if fault.ActedCount() == 0 {
				t.Fatal("the monitor lost its sight of a database that answered")
			}
			fault.Clear()
			awaitComputeT3Messages(t, ctx, slack, clearedCount+1, cleared...)
		}
		closeLoop()
		if surges := slack.Matching("inference-overrun-surge"); len(surges) != 0 {
			t.Fatalf("an aggregate no ledger holds raised %q", surges[0].Text)
		}
		if err := slack.CheckNone(secrets...); err != nil {
			t.Fatal(err)
		}
		if err := slack.Party().Check(); err != nil {
			t.Fatal(err)
		}
		for _, message := range slack.Messages() {
			t.Logf("slack: %s", strings.ReplaceAll(message.Text, "\n", " | "))
		}
	})
}

// Two hours of a broker's direct calls as the inference dashboard shows them: an honest call long ago; within the hour
// an alias, a substitute inside its hold and an overrun of a model outside the catalog; then a restart, another overrun
// and the owner's three answers. Each panel's own expression, evaluated by the pinned promtool over what the two
// processes were scraped of, shows what the charge rows hold, and neither panels nor series name anybody.
func TestOutsidePartiesShowDirectOverrunsOnTheDashboard(t *testing.T) {
	if monitort3.DefaultT3DashboardSettings().Promtool == "" {
		t.Skip("not run: " + monitort3.T3PromtoolVariable + " names no pinned promtool, which alone evaluates the panels")
	}
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		scrape := func() *sidecartest.MetricsScrape {
			t.Helper()
			scrape, err := sidecart3.ScrapeT3Metrics()
			if err != nil {
				t.Fatal(err)
			}
			return scrape
		}
		started := scrape()
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: t3.redis, Metrics: sidecarhost.NewMetrics()}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		t3.env = env
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(30))
		opKeys := []sidecar.Id{}
		settle := func(served string, amount int64) {
			t.Helper()
			agentId := server.NewId()
			request := direct.request(computeT3Usd(.05), computeT3Usd(4), []*model.ComputeBudgetLine{
				{SubjectId: agentId, Budget: model.ComputeBudgetAgent, Period: model.ComputeBudgetPeriodDay, CapNanoUsd: computeT3Usd(3)},
			})
			request.AgentId = &agentId
			hold := direct.admitDirect(request)
			opKeys = append(opKeys, sidecar.Id(hold.OpKey), sidecar.Id(agentId))
			direct.settleDirect(hold.OpKey, computeT3DirectReceipt{servedModelId: served, chargeNanoUsd: amount})
		}

		settle("glm-5.2", computeT3Usd(1))
		long := scrape().Since(started)
		settle("glm-5.2-0915", computeT3Usd(1))
		settle("glm-5.2-pro", computeT3Usd(1))
		settle("synthetic-private-id", computeT3Usd(4))
		restarted := scrape()
		settle("glm-5.2-pro", computeT3Usd(4))
		for i, answer := range []string{"keep", "stop", "resume"} {
			decision := &model.ComputeOverrunDecision{NetworkId: direct.networkId, Provider: direct.providerId, SidecarId: direct.sidecarId, Revision: int64(i + 2), Answer: answer}
			if err := controller.ComputeAnswerOverrun(t3.env, t3.ctx, decision); err != nil {
				t.Fatal(err)
			}
		}
		if booked := direct.book(); booked.BookedCount != 5 {
			t.Fatalf("booked %d charges of 5", booked.BookedCount)
		}

		// the old process is last scraped a minute before the new one's first and two before the panels are read, inside
		// the 5 minutes a query looks back
		history := sidecartest.NewMetricsHistory()
		start, interval := sidecartest.DefaultClockStart(), time.Minute
		at := 2 * time.Hour
		first, second := restarted.Since(started), scrape().Since(restarted)
		for offset := time.Duration(0); offset <= at; offset += interval {
			switch {
			case offset < 80*time.Minute:
				history.Add(start.Add(offset), "broker-1", long)
			case offset < at-interval:
				history.Add(start.Add(offset), "broker-1", first)
			default:
				history.Add(start.Add(offset), "broker-2", second)
			}
		}
		series := history.PromtoolSeries("urnetwork_compute_direct_", map[string]string{"env": "synthetic", "service": "compute"}, start, interval, int(at/interval)+1)

		overruns := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id=$1 AND overrun_nano_usd > 0`, direct.networkId)
		past := float64(t3.queryInt(`SELECT sum(overrun_nano_usd)::bigint FROM compute_charge WHERE network_id=$1`, direct.networkId)) / 1e9
		if overruns != 2 || past != 2 {
			t.Fatalf("the rows hold %d overruns of $%v", overruns, past)
		}
		sample := func(labels string, value float64) *sidecartest.PromtoolSample {
			return &sidecartest.PromtoolSample{Labels: labels, Value: value}
		}
		const engy, other, pro = `{provider="engy"}`, `{model="other",provider="engy"}`, `{model="engy-glm-5.2-pro",provider="engy"}`
		// the one call on a series older than the hour is its increase, which Prometheus stretches from the 57 minutes
		// sampled to the hour's start and half a sample past the last; the others count whole
		settled := 3 + 58.5/57
		want := map[int][]*sidecartest.PromtoolSample{
			1: {sample("{}", float64(overruns))},
			2: {sample("{}", past)},
			3: {sample("{}", float64(overruns)/settled)},
			4: {sample(engy, float64(overruns))},
			5: {sample(engy, past)},
			6: {sample(other, 1), sample(pro, 1)},
			7: {sample(other, 1), sample(pro, 1)},
			8: {sample(engy, 3)},
			9: {
				sample(`{answer="keep",provider="engy"}`, 1), sample(`{answer="pause",provider="engy"}`, 1),
				sample(`{answer="resume",provider="engy"}`, 1), sample(`{answer="stop",provider="engy"}`, 1),
			},
		}
		dashboard, err := monitort3.NewT3Dashboard("inference.json", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := dashboard.Check(t3.ctx, series, interval, at, want); err != nil {
			t.Fatal(err)
		}
		want[1][0].Value += 1
		if err := dashboard.Check(t3.ctx, series, interval, at, want); !errors.Is(err, monitort3.ErrT3DashboardShows) {
			t.Fatalf("a panel that shows less than the rows hold passed: %v", err)
		}

		forms := append(sidecartest.IdentityForms(append(opKeys, sidecar.Id(direct.networkId), sidecar.Id(direct.memberId), sidecar.Id(direct.sidecarId))...), "synthetic-private-id")
		if err := errors.Join(first.CheckNone(forms...), second.CheckNone(forms...)); err != nil {
			t.Fatal(err)
		}
	})
}
