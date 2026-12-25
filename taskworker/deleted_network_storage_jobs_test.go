package taskworker

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
)

// network.deleted_storage is bound among evs's jobs with no start of its own, since a deletion queues it; its writes
// are priced at the block size bound to its run; and args that name no stage are dropped with nothing touched, since no
// retry could succeed.
func TestDeletedNetworkStorageJobIsAnEvsJobADeletionQueues(t *testing.T) {
	var found *evsJob
	for _, job := range evsJobs {
		if job.name == model.DeletedNetworkStorageJobName {
			found = job
		}
	}
	connect.AssertEqual(t, found != nil && found.first == nil, true)

	bound := evsservice.DefaultEvsSettings()
	bound.PriceBlockByteCount = 2 * bound.PriceBlockByteCount
	deps := deletedNetworkStorageDeps(withEvsJobSettings(t.Context(), bound), &sidecar.ServiceHost{})
	connect.AssertEqual(t, deps.Settings.PriceBlockByteCount, bound.PriceBlockByteCount)
	connect.AssertEqual(t, deps.Paused != nil, true)

	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fake := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	for _, args := range [][]byte{[]byte("no args"), []byte(`{"stage":"repos"}`), []byte(`{"stage":"all","start_ms":1}`)} {
		connect.AssertEqual(t, found.run(t.Context(), fake.ServiceHost(), args), nil)
	}
	connect.AssertEqual(t, len(fake.Tasks.AllRequests()), 0)
	connect.AssertEqual(t, len(fake.Blobs.Dump()), 0)
}
