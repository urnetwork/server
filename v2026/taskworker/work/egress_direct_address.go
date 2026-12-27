// The addresses the taskworker checks a site at itself, with no provider in the
// path: public ones a probe target may have, and none of our own hosts'.
package work

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// Whether an address is outside the operator's own hosts and networks. A
// variable so a test names the operator's addresses.
var egressDirectOutsideAddress = controller.IsOutsideAddress

func egressDirectAddressAllowed(addr netip.Addr) bool {
	return egresshealth.PublicAddress(addr) && egressDirectOutsideAddress(addr)
}

// A dialer whose every connection, whatever the name resolved to, is to an
// allowed address.
func newEgressDirectDialer(timeout time.Duration) *net.Dialer {
	dialer := server.NewDialer(timeout)
	dialer.ControlContext = func(ctx context.Context, network string, address string, c syscall.RawConn) error {
		addrPort, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if !egressDirectAddressAllowed(addrPort.Addr()) {
			return fmt.Errorf("a site is not checked at %s", addrPort.Addr())
		}
		return nil
	}
	return dialer
}
