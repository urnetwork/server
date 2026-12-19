// The operator stop remains observable even in an environment that has no gamma wallets.
// This worker reads public configuration and counts only. It cannot sign or submit any transaction.
package taskworker

import (
	"context"
	"errors"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

// Start a once-keyed hourly check only on a worker whose binary links the primary singleton.
func installComputeChainStopWatchRun(deps *work.ComputeJobDeps, linked func(string) bool) {
	if linked(work.ComputeJobGroupProviders) {
		deps.ChainStopWatchRun = runComputeChainStopWatch
	}
}

// Read the wallet list on every pass so newly introduced or rotated wallets enter the next check.
func readComputeWatchConfig(settings *computeservice.GammaTreasurySettings) (*computeservice.GammaTreasuryConfig, error) {
	file, err := server.Config.SimpleResource(computeservice.GammaTreasuryConfigFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return &computeservice.GammaTreasuryConfig{}, nil
		}
		return nil, err
	}
	data, err := file.BytesE()
	if err != nil {
		return nil, err
	}
	return computeservice.ParseGammaTreasuryConfig(data, settings)
}

// A broken configuration pages independently from the operator stop itself.
func runComputeChainStopWatch(ctx context.Context) error {
	env := operator.GlobalEnv()
	metrics, err := env.Metrics()
	if err != nil {
		return err
	}
	alarms := metrics.Counter("urnetwork_compute_alarms_total", "compute faults that alarm, by kind", "kind")
	page := func(kind string) { alarms.Add(1, kind) }
	db, err := env.Db()
	if err != nil {
		page(computeservice.ComputeAlarmChainUnreadable)
		return err
	}
	settings := computeservice.DefaultGammaTreasurySettings()
	config, err := readComputeWatchConfig(settings)
	if err != nil {
		page(computeservice.ComputeAlarmChainUnreadable)
		return err
	}
	read := func(ctx context.Context, wallets [][32]byte) (int64, []uint32, error) {
		return controller.ComputeChainWalletCounts(ctx, config.WatchEndpoints(), wallets)
	}
	job, err := computeservice.NewComputeChainWatch(db, config, read, settings.ChainWatchAttempts, page)
	if err != nil {
		page(computeservice.ComputeAlarmChainUnreadable)
		return err
	}
	return job.Run(ctx)
}
