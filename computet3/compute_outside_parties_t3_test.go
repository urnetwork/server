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

// One overrun a real settlement books is one counter each and one WARN, neither naming the network; a database the
// monitor cannot reach is a visibility alert that ends when it can again.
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
		secrets := []string{direct.networkId.String(), direct.sidecarId.String(), agentId.String(), "synthetic-private-id"}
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
		loop := monitort3.StartT3Monitor(ctx, &monitort3.T3MonitorArgs{
			Source: source, Signals: []monitor.Signal{monitor.NewInferenceOverrunsSignalWithSettings(signalSettings)}, Slack: slackSettings,
		})
		closeLoop := sync.OnceFunc(func() {
			if err := loop.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		defer closeLoop()
		if _, err := slack.AwaitMessage(ctx, "WARN", "inference-overrun", "inference/engy"); err != nil {
			t.Fatal(err)
		}
		source.SetOutage(errors.New("synthetic outage"))
		if _, err := slack.AwaitMessage(ctx, "WARN", "cannot-observe", "pg/inference-overruns"); err != nil {
			t.Fatal(err)
		}
		source.SetOutage(nil)
		if _, err := slack.AwaitMessage(ctx, "[CLEARED]", "pg/inference-overruns"); err != nil {
			t.Fatal(err)
		}
		closeLoop()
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
