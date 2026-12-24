// The addresses the extender probes dial: those an extender may be activated
// from. A stored address that is none of them is judged as one that doesn't
// answer, without a dial.
package work

import (
	"errors"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// Whether a probe may dial an address. A variable for the reason
// probeExtenderAddress is one: tests keep extenders on loopback and
// documentation addresses.
var extenderProbeAddressAllowed = controller.IsOutsideAddress

// The failure of a probe whose address no probe dials. It goes into the
// diagnostic line (extender_probe_diagnostics.go), so it holds no address.
var errExtenderProbeAddress = errors.New("the address is none an extender is probed at")

// errExtenderProbeAddress for a target no probe dials, nil for any other.
func checkExtenderProbeAddress(target *model.NetworkExtenderProbeTarget) error {
	if !extenderProbeAddressAllowed(target.Ip) {
		return errExtenderProbeAddress
	}
	return nil
}
