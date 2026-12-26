package work

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A sync turn reports the epoch steps (controller/st_publish_step_metrics.go)
// once it has read the chain's epoch clock, so a turn that runs is a turn that
// reports, and the report's sample stops aging only while turns run: here
// epoch 7 with no st_publish row, and its deposit due.
func TestStSyncChainReportsTheEpochSteps(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		cfg := ledgerV2WorkConfig()
		controller.SetStConfig(cfg)
		controller.SetStClient(&ledgerV2WorkV1Chain{})
		controller.SetStLedgerV2Client(&ledgerV2WorkChain{})
		defer func() {
			controller.SetStConfig(nil)
			controller.SetStClient(nil)
			controller.SetStLedgerV2Client(nil)
		}()
		// the mirror holds the epochs before, so the turn backfills nothing
		for epoch := uint64(4); epoch <= 6; epoch++ {
			model.UpsertStEpoch(ctx, cfg.DeploymentKey(), &model.StEpoch{Epoch: epoch, StartBlock: epoch * 50_400, Status: model.StEpochStatusOpen})
		}
		controller.Testing_ResetStPublishStepReports()
		before := float64(server.NowUtc().Unix())
		if _, err := StSyncChain(&StSyncChainArgs{DeploymentKey: string(cfg.DeploymentKey())}, owner); err != nil {
			t.Fatal(err)
		}
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		reported := map[string]bool{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				labels := ""
				for _, label := range metric.GetLabel() {
					labels += label.GetName() + "=" + label.GetValue() + ","
				}
				switch name := family.GetName(); name {
				case "urnetwork_st_publish_step_sample_timestamp_seconds":
					if metric.GetGauge().GetValue() < before {
						t.Errorf("the turn's report sampled at %v, before the turn at %v", metric.GetGauge().GetValue(), before)
					}
					reported[name] = true
				case "urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds", "urnetwork_st_publish_step_outstanding_since_timestamp_seconds":
					reported[name+"{"+labels+"}"] = true
				}
			}
		}
		for _, want := range []string{
			"urnetwork_st_publish_step_sample_timestamp_seconds",
			"urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds{epoch=7,}",
			"urnetwork_st_publish_step_outstanding_since_timestamp_seconds{epoch=7,step=deposit,}",
		} {
			if !reported[want] {
				t.Errorf("the turn did not report %s: %v", want, reported)
			}
		}
	})
}
