// The enclave meter's pass, bound once a process: every minute it holds, bills and writes when a balance runs out
// (DESIGN-COMPUTE §9.7, §14.5). It reads only Postgres and the leases on Redis, and holds no provider's credentials, so
// it ends no room: the compute block does, from the time written here.
package taskworker

import (
	"context"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/sidecarhost"
)

// Installs the pass where this binary links the enclaves' tables and the ledger's, until ctx ends. One whose meter does
// not build leaves the job failing and waiting, as a job without its logic does.
func installComputeEnclaveMeterRun(ctx context.Context, lifetime *sync.WaitGroup, linked func(string) bool) {
	for _, group := range []string{work.ComputeJobGroupLedger, work.ComputeJobGroupProviders, work.ComputeJobGroupEnclaves} {
		if !linked(group) {
			return
		}
	}
	run, err := computeservice.NewEnclaveMeterRun(&computeservice.EnclaveMeterRunArgs{
		Env: operator.GlobalEnv(), Redis: sidecarhost.NewRedis(nil),
	})
	if err != nil {
		glog.Errorf("[computejobs]the enclave meter did not build: %v\n", err)
		return
	}
	remove := work.InstallComputeEnclaveMeter(run)
	lifetime.Go(func() {
		<-ctx.Done()
		remove()
	})
}
