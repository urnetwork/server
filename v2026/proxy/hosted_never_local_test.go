package proxy

// A hosted proxy device never routes locally. Its multi client has no local
// route (sdk HostedIncompatible sets connect's NeverRouteLocally), so an allow
// the device rpc stores keeps a destination the safety rules drop blocked, and
// SMTP's port 25 is blocked too; and its local route dials nothing, so no
// socket of a device's own traffic opens from the proxy host. Through the
// production hosted settings (newProxyDeviceLocalSettings) and a real
// DeviceLocal whose platform is unreachable, so nothing egresses to a provider.

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A TCP SYN from the device's tun address to the destination, with both
// checksums computed. The device's tunnel nat drops a source it does not hold
// (connect tunnel_nat.go), so the SYN leaves from the address the device maps
// for its platform tun (sdk DeviceLocal.TunnelLocalAddress). The
// documentation addresses are public to the security policy and are never
// sent to.
func hostedNeverLocalTestSyn(t testing.TB, deviceLocal *sdk.DeviceLocal, destination string, destinationPort uint16) []byte {
	t.Helper()
	source := netip.MustParseAddr(deviceLocal.TunnelLocalAddress())
	destinationAddr := netip.MustParseAddr(destination)
	const headerSize = 20
	const tcpSize = 20
	packet := make([]byte, headerSize+tcpSize)
	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	binary.BigEndian.PutUint16(packet[4:6], 0x1234)
	packet[8] = 64
	packet[9] = 6 // tcp
	s4, d4 := source.As4(), destinationAddr.As4()
	copy(packet[12:16], s4[:])
	copy(packet[16:20], d4[:])
	binary.BigEndian.PutUint16(packet[10:12], natTestChecksum(packet[0:headerSize]))
	tcp := packet[headerSize:]
	binary.BigEndian.PutUint16(tcp[0:2], 43122)
	binary.BigEndian.PutUint16(tcp[2:4], destinationPort)
	binary.BigEndian.PutUint32(tcp[4:8], 0x1000)
	tcp[12] = 5 << 4
	tcp[13] = 0x02 // syn
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(packet))
	return packet
}

func TestProxyDeviceLocalRouteDialsNothing(t *testing.T) {
	proxyDeviceSettings := DefaultProxyDeviceSettings()
	proxyDeviceSettings.DisableWindowIdentityPersistence = true
	for _, freePlan := range []bool{false, true} {
		deviceLocalSettings := newProxyDeviceLocalSettings(context.Background(), &model.ProxyDeviceConfig{}, proxyDeviceSettings, freePlan)
		if !deviceLocalSettings.HostedIncompatible {
			t.Fatal("the proxy device settings are not hosted")
		}
		localDialContextSettings := deviceLocalSettings.LocalDialContextSettings
		if localDialContextSettings == nil || localDialContextSettings.DialContext == nil {
			t.Fatal("a hosted device's local route dials from the proxy host")
		}
		for _, network := range []string{"tcp", "tcp4", "udp", "udp4"} {
			conn, err := localDialContextSettings.DialContext(context.Background(), network, "203.0.113.22:22")
			if err == nil {
				conn.Close()
				t.Fatalf("a hosted device's local route dialed %s", network)
			}
		}
	}
}

func TestProxyDeviceKeepsAllowedSafetyDropBlocked(t *testing.T) {
	deviceLocal, closeDevice := newProxyDeviceTransportTestDevice(t)
	defer closeDevice()
	// as NewProxyDevice builds it
	deviceLocal.SetUpgradeMuxSettings(nil)
	deviceLocal.SetConnectLocation(&sdk.ConnectLocation{
		ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
	})

	// the allows a device rpc may store on a hosted device: one destination,
	// and every destination
	allowHosts := sdk.NewStringList()
	allowHosts.Add("203.0.113.22")
	allowAllHosts := sdk.NewStringList()
	allowAllHosts.Add("0.0.0.0/0")
	allowAllHosts.Add("::/0")
	overrides := sdk.NewBlockActionOverrideList()
	overrides.Add(&sdk.BlockActionOverride{
		OverrideId:    sdk.NewId(),
		Hosts:         allowHosts,
		BlockOverride: &sdk.BlockOverride{Block: false},
	})
	overrides.Add(&sdk.BlockActionOverride{
		OverrideId:    sdk.NewId(),
		Hosts:         allowAllHosts,
		BlockOverride: &sdk.BlockOverride{Block: false},
	})
	deviceLocal.SetBlockActionOverrides(overrides)
	if deviceLocal.GetBlockActionOverrides().Len() != 2 {
		t.Fatal("the hosted device did not store the allows")
	}

	// tcp/22, a privileged port the safety rules drop, and smtp's port 25
	for i, syn := range [][]byte{
		hostedNeverLocalTestSyn(t, deviceLocal, "203.0.113.22", 22),
		hostedNeverLocalTestSyn(t, deviceLocal, "198.51.100.25", 25),
		hostedNeverLocalTestSyn(t, deviceLocal, "10.0.0.25", 25),
	} {
		if deviceLocal.SendPacket(syn, int32(len(syn))) {
			t.Fatalf("packet %d: the hosted device took it", i)
		}
		packetStats := deviceLocal.GetPacketStats()
		if packetStats.BlockEgressPacketCount != int64(i+1) || packetStats.LocalEgressPacketCount != 0 {
			t.Fatalf("packet %d: block %d local %d, want blocked and nothing local", i, packetStats.BlockEgressPacketCount, packetStats.LocalEgressPacketCount)
		}
	}
	connect.AssertEqual(t, int64(0), deviceLocal.GetPacketStats().RemoteEgressPacketCount)
}
