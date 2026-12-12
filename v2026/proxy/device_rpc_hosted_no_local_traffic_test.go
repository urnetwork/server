package proxy

// A hosted proxy device never sends its own traffic from the proxy host,
// whatever overrides the device rpc stores on it. Over the full device rpc path
// (a DeviceRemote, as the browser would, through the /device-rpc handler to the
// hosted DeviceLocal the manager built with the production settings,
// newProxyDeviceLocalSettings) and with the production client security policy:
// the rpc stores an allow for every destination and an allow with a local route
// for each tested one, and the device then blocks SMTP to every destination
// class and a port the safety rules drop, with nothing sent to its local route.
//
// Requires the standard local test environment (WARP_ENV=local + local
// postgres/redis/vault). The control plane only: nothing egresses, so no
// outbound internet is needed. Skipped under -short.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
)

func TestProxyDeviceRpcHostedDeviceHasNoLocalTraffic(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		opts := defaultProxyTestOptions()
		opts.enableDeviceRpc = true
		// every packet here is decided before a provider could carry it
		opts.controlPlaneOnly = true
		h := setupProxyTestWithOptions(t, opts)
		defer h.close(t)

		pd, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		connect.AssertEqual(t, err, nil)
		hosted := pd.deviceLocal
		// the device's multi client, whatever location the proxy was created with
		hosted.SetConnectLocation(&sdk.ConnectLocation{
			ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
		})

		instanceId := sdk.RequireIdFromBytes(h.pdInstanceId.Bytes())
		remote, err := sdk.NewPlatformDeviceRemote(
			h.networkSpace,
			h.pdByClientJwt,
			h.deviceRpcUrl,
			h.signedProxyId,
			instanceId,
		)
		connect.AssertEqual(t, err, nil)
		defer remote.Close()
		waitFor(t, 60*time.Second, "remote connected", remote.GetRemoteConnected)

		destinations := []string{
			// public
			"198.51.100.25",
			"203.0.113.22",
			// loopback, private, link-local and the metadata address, shared
			// address space
			"127.0.0.1",
			"10.0.0.25",
			"172.16.0.25",
			"192.168.1.25",
			"169.254.169.254",
			"100.64.0.25",
		}
		overrides := sdk.NewBlockActionOverrideList()
		allowAllHosts := sdk.NewStringList()
		allowAllHosts.Add("0.0.0.0/0")
		allowAllHosts.Add("::/0")
		overrides.Add(&sdk.BlockActionOverride{
			OverrideId:    sdk.NewId(),
			Hosts:         allowAllHosts,
			BlockOverride: &sdk.BlockOverride{Block: false},
		})
		for _, destination := range destinations {
			hosts := sdk.NewStringList()
			hosts.Add(destination)
			overrides.Add(&sdk.BlockActionOverride{
				OverrideId:    sdk.NewId(),
				Hosts:         hosts,
				BlockOverride: &sdk.BlockOverride{Block: false},
				RouteOverride: &sdk.RouteOverride{Local: true},
			})
		}
		remote.SetBlockActionOverrides(overrides)
		waitFor(t, 30*time.Second, "overrides synced to the hosted device", func() bool {
			return hosted.GetBlockActionOverrides().Len() == overrides.Len()
		})

		before := hosted.GetPacketStats()
		sendCount := int64(0)
		for _, destination := range destinations {
			// smtp to every destination class
			syn := hostedNeverLocalTestSyn(t, hosted, destination, 25)
			if hosted.SendPacket(syn, int32(len(syn))) {
				t.Fatalf("the hosted device took smtp to %s", destination)
			}
			sendCount += 1
		}
		// a privileged port the safety rules drop, to a public destination
		syn := hostedNeverLocalTestSyn(t, hosted, "203.0.113.22", 22)
		if hosted.SendPacket(syn, int32(len(syn))) {
			t.Fatal("the hosted device took the dropped destination")
		}
		sendCount += 1

		after := hosted.GetPacketStats()
		if after.LocalEgressPacketCount != before.LocalEgressPacketCount {
			t.Fatalf("the hosted device sent %d packets to its local route", after.LocalEgressPacketCount-before.LocalEgressPacketCount)
		}
		if after.BlockEgressPacketCount-before.BlockEgressPacketCount != sendCount {
			t.Fatalf("blocked %d of %d packets", after.BlockEgressPacketCount-before.BlockEgressPacketCount, sendCount)
		}
	})
}
