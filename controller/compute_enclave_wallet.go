// The API applies a top-up immediately and taskworker runs the suspension
// sweep. Both processes install the same ledger and lifecycle contracts.
package controller

import (
	"sync"

	"github.com/urnetwork/sidecar/computeservice"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
)

var installComputeEnclaveWalletOnce sync.Once

// Install the production listener only where both the account and
// incarnation stores are linked. The worker holds no provider credentials.
func InstallComputeEnclaveWallet() {
	if !server.SidecarMgC1Linked() || !server.SidecarMgC3Linked() {
		return
	}
	installComputeEnclaveWalletOnce.Do(func() {
		wallet := computeservice.NewEnclaveWallet(nil)
		sidecarcontroller.RegisterComputeEnclaveRates(wallet)
		sidecarcontroller.RegisterComputeSuspendListener(wallet)
	})
}
