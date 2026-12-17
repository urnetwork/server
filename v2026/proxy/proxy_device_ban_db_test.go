package proxy

// A hosted proxy that sends to SMTP's port 25 bans its network
// (proxy_device_ban.go), through the manager the proxy service runs, which
// builds its devices with the production hosted settings: every packet to port
// 25 is blocked; the ban is recorded once, for the proxy's network, with its
// reason and nothing of the packets; the network's hosted proxy is removed, so
// the proxy host refuses new connections to it as to a proxy that does not
// exist; and repeated attempts record nothing more.
//
// Requires the standard local test environment (WARP_ENV=local + local
// postgres/redis/vault). The control plane only: nothing egresses. Skipped
// under -short.

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestProxyHostedSmtpAttemptBansTheNetwork(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		opts := defaultProxyTestOptions()
		opts.controlPlaneOnly = true
		h := setupProxyTestWithOptions(t, opts)
		defer h.close(t)

		// the worker reports each client it finished, before any packet
		finished := make(chan bool, 16)
		h.proxyDeviceManager.bans.afterRecordForTest = func(clientId server.Id, recorded bool) {
			if clientId == h.pdClientId {
				finished <- recorded
			}
		}

		pd, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		connect.AssertEqual(t, err, nil)
		hosted := pd.deviceLocal
		hosted.SetConnectLocation(&sdk.ConnectLocation{
			ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
		})
		connect.AssertEqual(t, model.NetworkBanned(ctx, h.pdNetworkId), false)
		connect.AssertEqual(t, h.proxyDeviceManager.ValidCaller(h.proxyId, netip.MustParseAddr("203.0.113.7")), true)

		before := hosted.GetPacketStats()
		for _, destination := range []string{"198.51.100.25", "10.0.0.25", "127.0.0.1"} {
			syn := hostedNeverLocalTestSyn(t, hosted, destination, 25)
			if hosted.SendPacket(syn, int32(len(syn))) {
				t.Fatalf("the hosted device took smtp to %s", destination)
			}
		}
		after := hosted.GetPacketStats()
		if after.LocalEgressPacketCount != before.LocalEgressPacketCount || after.BlockEgressPacketCount-before.BlockEgressPacketCount != 3 {
			t.Fatalf("local %d block %d, want the three blocked", after.LocalEgressPacketCount-before.LocalEgressPacketCount, after.BlockEgressPacketCount-before.BlockEgressPacketCount)
		}
		select {
		case recorded := <-finished:
			if !recorded {
				t.Fatal("the ban was not recorded")
			}
		case <-time.After(60 * time.Second):
			t.Fatal("no ban was recorded")
		}

		// the ban, once, for the proxy's network, with its reason
		readBan := func() (count int, reason string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*), coalesce(max(reason), '') FROM network_ban WHERE network_id = $1`,
					h.pdNetworkId,
				).Scan(&count, &reason))
			})
			return
		}
		count, reason := readBan()
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, reason, model.NetworkBanReasonHostedProxySmtp)

		// the network's hosted proxy is removed
		var active bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, h.pdClientId).Scan(&active))
		})
		connect.AssertEqual(t, active, false)
		connect.AssertEqual(t, model.GetProxyDeviceConfig(ctx, h.proxyId) == nil, true)
		// a proxy host refuses new connections to it, as to a proxy that does
		// not exist, once its cached config lapses
		h.proxyDeviceManager.lockCache.get(h.proxyId, time.Now().Add(2*h.proxyDeviceManager.settings.ProxyLockCacheTtl))
		connect.AssertEqual(t, h.proxyDeviceManager.ValidCaller(h.proxyId, netip.MustParseAddr("203.0.113.7")), false)

		// repeated attempts record nothing more
		for range 3 {
			syn := hostedNeverLocalTestSyn(t, hosted, "198.51.100.25", 25)
			if hosted.SendPacket(syn, int32(len(syn))) {
				t.Fatal("the hosted device took smtp")
			}
		}
		h.proxyDeviceManager.bans.report(h.pdClientId)
		count, _ = readBan()
		connect.AssertEqual(t, count, 1)
	})
}
