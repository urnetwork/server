// compute_enclave_meter in taskworker (DESIGN-COMPUTE §9.6, §14.5): every 10 minutes, the running time of every
// enclave the compute hosts committed, booked at the price each was approved at. The run needs the enclaves' rows and
// the ledger alone, no provider's key and no configuration of an enclave, so it is installed wherever this binary links
// their groups and goes on settling the rooms of a broker that no longer takes new ones.
package taskworker

import (
	"context"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"
)

// Installs the meter until the answer runs, where linked says this binary links the enclaves' rows and the ledger they
// charge. Elsewhere it installs none, and a run queued by another binary fails and waits.
func installComputeEnclaveMeter(ledger *model.ComputeLedgerSettings, linked func(string) bool) func() {
	for _, group := range []string{work.ComputeJobGroupLedger, work.ComputeJobGroupProviders, work.ComputeJobGroupEnclaves} {
		if !linked(group) {
			return func() {}
		}
	}
	return work.InstallComputeEnclaveMeter(func(ctx context.Context) error {
		return computeservice.RunComputeEnclaveMeter(ctx, operator.GlobalEnv(), ledger)
	})
}
