package providertunnel

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// Dials the app's speed test through the tunnel: a tcp address in the
// benchmarking range, which the provider's NAT answers itself (package
// speedtest). It is the tunnel's only plain dial. Every other address is
// refused, so nothing reaches the internet around the https allowlist
// (HttpClientForHosts).
//
// A tunnel whose path to the provider is not up within ctx, or is gone,
// returns an error that wraps speedtest.ErrPathGone: such a dial says nothing
// about the provider's speed test.
func (self *Tunnel) DialSpeedTest(ctx context.Context, address string) (net.Conn, error) {
	return dialSpeedTest(
		ctx,
		address,
		func(ctx context.Context) error {
			return waitProviderRoute(ctx, self.lost, self.multiClient.Monitor())
		},
		self.lost,
		self.tun.DialContext,
	)
}

func dialSpeedTest(
	ctx context.Context,
	address string,
	waitRoute func(ctx context.Context) error,
	lost context.Context,
	dial func(ctx context.Context, network string, address string) (net.Conn, error),
) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || !speedtest.InRange(addrPort.Addr()) {
		return nil, fmt.Errorf("providertunnel: %q is not a speed test address", address)
	}
	if err := waitRoute(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", speedtest.ErrPathGone, err)
	}
	conn, err := dial(ctx, "tcp", addrPort.String())
	if err != nil && lost.Err() != nil {
		return nil, fmt.Errorf("%w: %w", speedtest.ErrPathGone, context.Cause(lost))
	}
	return conn, err
}
