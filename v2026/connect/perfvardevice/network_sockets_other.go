//go:build !linux || !(amd64 || arm64)

package perfvardevice

import (
	"fmt"
	"os"

	"github.com/urnetwork/sdk/v2026"
)

// The system's rule is only for Linux (network_sockets_linux.go). Here the program
// refuses a configuration that chooses a carrier over datagrams, since it has no
// datagram path to the test's process and the carrier would open a socket of the
// system. One gap stays: in automatic mode the device tries those carriers too
// when H1 does not come up.
func refuseNetworkSockets(transportMode string) error {
	switch transportMode {
	case sdk.TransportModeH3, sdk.TransportModeDns, sdk.TransportModeDnsPump:
		return fmt.Errorf("the device's process has no datagram path for the carrier %s", transportMode)
	case "", sdk.TransportModeAuto:
		fmt.Fprintln(os.Stderr, "the device's process: on this system nothing refuses it a socket of the network")
	}
	return nil
}
