package taskworker

// The evs job that takes a deleted network's hosted store (sidecarrestore/network_hosted_delete.go), which the
// network's deletion queues (controller's scheduleNetworkHostedDeleteInTx). The evs block alone writes the clusters.

import (
	"context"
	"errors"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
)

func init() {
	evsJobs = append(evsJobs, &evsJob{name: model.NetworkHostedDeleteJobName, run: runNetworkHostedDelete})
}

// One run of the job on host, its P0 writes priced at the block size of the engine settings bound to the run. Args that
// name nothing to delete are dropped, said once: a retry could never succeed, and the run touched nothing.
func runNetworkHostedDelete(ctx context.Context, host *sidecar.ServiceHost, args []byte) error {
	settings := sidecarrestore.DefaultNetworkHostedDeleteSettings()
	settings.PriceBlockByteCount = evsJobSettings(ctx).PriceBlockByteCount
	err := sidecarrestore.RunNetworkHostedDeleteJob(ctx, &sidecarrestore.NetworkHostedDeleteDeps{
		Blobs:  host.Blobs,
		Tasks:  host.Tasks,
		Budget: host.Budget,
		Clock:  host.ClockOrReal(),
		Paused: func() bool {
			config := server.CurrentSidecarConfig()
			return config.Reseed() || config.RestoreHold()
		},
		Settings: settings,
	}, args)
	if errors.Is(err, model.ErrNetworkHostedDeleteArgs) {
		glog.Errorf("[network][delete]%s with args that name nothing to delete, dropped: %v\n", model.NetworkHostedDeleteJobName, err)
		return nil
	}
	return err
}
