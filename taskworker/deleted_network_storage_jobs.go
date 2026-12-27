package taskworker

// network.deleted_storage in taskworker: the deletion of a deleted account's hosted storage
// (sidecarrestore/deleted_network_storage.go), which the account's deletion queues in its own transaction
// (controller.scheduleDeletedNetworkStorageInTx) and the operator queues for accounts deleted before the job existed
// (sidecarctl network deleted-storage). It runs on the process's evs host, as evs's own jobs do, its writes P0 on the
// host's write budget; a process with no host retries it on server/task's backoff, so a deletion stays owed until a
// taskworker that holds the clusters runs it.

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
	evsJobs = append(evsJobs, &evsJob{name: model.DeletedNetworkStorageJobName, run: runDeletedNetworkStorage})
}

// One run's deps on host, as the process's config reads, its P0 writes priced at the block size of the engine
// settings bound to the run.
func deletedNetworkStorageDeps(ctx context.Context, host *sidecar.ServiceHost) *sidecarrestore.DeletedNetworkStorageDeps {
	settings := sidecarrestore.DefaultDeletedNetworkStorageJobSettings()
	settings.PriceBlockByteCount = evsJobSettings(ctx).PriceBlockByteCount
	return &sidecarrestore.DeletedNetworkStorageDeps{
		Blobs:    host.Blobs,
		Tasks:    host.Tasks,
		Budget:   host.Budget,
		Clock:    host.ClockOrReal(),
		Settings: settings,
		Paused: func() bool {
			config := server.CurrentSidecarConfig()
			return config.Reseed() || config.RestoreHold()
		},
	}
}

// One run of the job on host. Args that name no stage or network are dropped, said once: a retry could never succeed,
// and the run touched nothing.
func runDeletedNetworkStorage(ctx context.Context, host *sidecar.ServiceHost, args []byte) error {
	err := sidecarrestore.RunDeletedNetworkStorageJob(ctx, deletedNetworkStorageDeps(ctx, host), args)
	if errors.Is(err, sidecarrestore.ErrDeletedNetworkStorageArgs) {
		glog.Errorf("[dnc][storage]%s with args that name no stage, dropped: %v\n", model.DeletedNetworkStorageJobName, err)
		return nil
	}
	return err
}
