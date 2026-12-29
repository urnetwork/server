package providertunnel

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// A tun whose packets go to a provider's own NAT, as a tunnel's do.
func newTestNatTun(t *testing.T, enableSpeed bool) *connect.Tun {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings := connect.DefaultLocalUserNatSettings()
	settings.Log = connect.NewNoopLogger()
	settings.TcpBufferSettings.EnableSyntheticSpeed = enableSpeed
	settings.TcpBufferSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			t.Errorf("the provider dialed %s", address)
			return nil, errors.New("no internet in this test")
		},
	}
	nat := connect.NewLocalUserNat(ctx, "speed test dial", settings)
	t.Cleanup(nat.Close)
	tun, err := createTun(ctx, inTunnelOnlyDnsResolverSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	t.Cleanup(nat.AddReceivePacketCallback(func(source connect.TransferPath, provideMode protocol.ProvideMode, ipPath *connect.IpPath, packet []byte) {
		_, _ = tun.Write(packet)
	}))
	source := connect.SourceId(connect.NewId())
	go func() {
		for {
			packet, err := tun.Read()
			if err != nil {
				return
			}
			if !nat.SendPacket(source, protocol.ProvideMode_Public, packet, time.Second) {
				connect.MessagePoolReturn(packet)
			}
		}
	}()
	return tun
}

func routeUp(context.Context) error {
	return nil
}

// The speed test measured through a tun against the server every provider
// runs: a provider that has it answers and downloads, and one that has it
// switched off refuses the connection.
func TestDialSpeedTestReachesTheProvidersServer(t *testing.T) {
	for _, c := range []struct {
		enabled bool
		want    speedtest.Outcome
	}{
		{enabled: true, want: speedtest.OutcomeServed},
		{enabled: false, want: speedtest.OutcomeRefused},
	} {
		tun := newTestNatTun(t, c.enabled)
		dial := func(ctx context.Context, address string) (net.Conn, error) {
			return dialSpeedTest(ctx, address, routeUp, context.Background(), tun.DialContext)
		}
		settings := speedtest.DefaultSettings()
		answer := speedtest.Ask(context.Background(), dial, speedtest.Address(3), settings)
		if answer.Outcome != c.want {
			t.Fatalf("enabled=%t: outcome %s (%v), want %s", c.enabled, answer.Outcome, answer.Err, c.want)
		}
		if !c.enabled {
			continue
		}
		sample, err := speedtest.Download(context.Background(), dial, speedtest.Address(3), settings)
		if err != nil || sample.ByteCount != settings.ByteCount || sample.BytesPerSecond <= 0 {
			t.Fatalf("sample %+v, %v", sample, err)
		}
	}
}

// The dial reaches the speed test and nothing else, and a tunnel without a
// path to its provider says so instead of blaming the provider.
func TestDialSpeedTestRefusesOtherAddressesAndNamesAMissingPath(t *testing.T) {
	noDial := func(ctx context.Context, network string, address string) (net.Conn, error) {
		t.Errorf("dialed %s", address)
		return nil, errors.New("dialed")
	}
	for _, address := range []string{"1.1.1.1:443", "198.17.0.1:8080", "example.com:443", "[2001:2::1]:8080", "198.18.1.1"} {
		if _, err := dialSpeedTest(context.Background(), address, routeUp, context.Background(), noDial); err == nil {
			t.Errorf("%s was dialed", address)
		}
	}

	settings := speedtest.DefaultSettings()
	settings.ConnectTimeout, settings.RetryConnectTimeout = 20*time.Millisecond, 0
	noRoute := func(ctx context.Context, address string) (net.Conn, error) {
		return dialSpeedTest(ctx, address, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}, context.Background(), noDial)
	}
	if answer := speedtest.Ask(context.Background(), noRoute, speedtest.Address(0), settings); answer.Outcome != speedtest.OutcomeNotTested {
		t.Errorf("no route: outcome %s", answer.Outcome)
	}

	// the path goes away while the connection is out
	lost, lose := context.WithCancelCause(context.Background())
	lostWhileDialing := func(ctx context.Context, address string) (net.Conn, error) {
		return dialSpeedTest(ctx, address, routeUp, lost, func(ctx context.Context, network string, address string) (net.Conn, error) {
			lose(ErrTunnelLost)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}
	if answer := speedtest.Ask(context.Background(), lostWhileDialing, speedtest.Address(0), settings); answer.Outcome != speedtest.OutcomeNotTested || !errors.Is(answer.Err, ErrTunnelLost) {
		t.Errorf("path lost: outcome %s (%v)", answer.Outcome, answer.Err)
	}
}
