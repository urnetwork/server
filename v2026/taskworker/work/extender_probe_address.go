// The addresses the extender probes dial: those an extender may be activated
// from. A stored address that is none of them is judged as one that doesn't
// answer, without a dial. While this host's own addresses can't be read, no
// address is judged, which counts against no one.
package work

import (
	"errors"
	"net/netip"

	"github.com/urnetwork/server/v2026/controller"
)

// Whether a probe may dial an address, or an error while that can't be told. A
// variable for the reason probeExtenderAddress is one: tests keep extenders on
// loopback and documentation addresses.
var extenderProbeAddressAllowed = controller.CheckOutsideAddress

// The failure of an uptime probe whose address no probe dials. It goes into the
// diagnostic line (extender_probe_diagnostics.go), so it holds no address.
var errExtenderProbeAddress = errors.New("the address is none an extender is probed at")

// Whether a measurement probe dials an address now. An address left out keeps
// the row of its last probe, which counts for nothing once it is stale.
func extenderMeasurementProbeAddressAllowed(addr netip.Addr) bool {
	allowed, err := extenderProbeAddressAllowed(addr)
	return err == nil && allowed
}
