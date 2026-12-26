package controller

import (
	"sync"

	"github.com/urnetwork/sidecar/computeservice"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
)

var installComputeAbuseHoldRoomsOnce sync.Once

// Lets compute_suspend answer what became of the network's computers (DESIGN-COMPUTE §17.2, §11.11), in the process that
// serves the staff route and only where both the hold's and the enclaves' tables are linked. The compute block stops
// them; this process holds no provider credentials and only watches that it began.
func InstallComputeAbuseHoldRooms() {
	if !server.SidecarMgC1Linked() || !server.SidecarMgC3Linked() {
		return
	}
	installComputeAbuseHoldRoomsOnce.Do(func() {
		sidecarcontroller.RegisterComputeAbuseHoldListener(computeservice.NewEnclaveHoldWait(nil))
	})
}
