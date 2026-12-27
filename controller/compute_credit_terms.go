package controller

// The credit terms compute's ledger runs by, as sidecar.yml dates them.

import (
	"time"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
)

// Gives this process's compute ledger sidecar.yml's compute_credit_terms (DESIGN-COMPUTE §48.7): api, whose balance
// route shows the date, and taskworker, whose compute_credit_expiry sends the notices and lapses credits by it.
func InstallComputeCreditTerms() {
	sidecarcontroller.InstallComputeCreditTerms(func() *time.Time {
		return server.CurrentSidecarConfig().ComputeCreditTerms()
	})
}
