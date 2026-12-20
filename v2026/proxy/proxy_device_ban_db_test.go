package proxy

// A hosted proxy that sends to SMTP's port 25 warns its network first and
// bans it on a repeat (proxy_device_ban.go, model/network_ban_warning_model.go),
// through the manager the proxy service runs, which builds its devices with the
// production hosted settings. (d) Every packet to port 25 is blocked
// throughout: before the warning, after it, and after the ban. The first
// attempt records a warning for the proxy's network and nothing of the
// packets, and does not ban it: the proxy stays, and the host still serves
// it. A repeat after the warning's fix window bans the network: its hosted
// proxy is removed, so the proxy host refuses new connections to it as to a
// proxy that does not exist. The repeat's time is the test's own, so nothing
// waits a day.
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

func TestProxyHostedSmtpAttemptWarnsFirstAndBlocksThroughout(t *testing.T) {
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

		// every packet to port 25 is blocked, and nothing leaves locally
		requireSmtpBlocked := func(stage string) {
			t.Helper()
			before := hosted.GetPacketStats()
			for _, destination := range []string{"198.51.100.25", "10.0.0.25", "127.0.0.1"} {
				syn := hostedNeverLocalTestSyn(t, hosted, destination, 25)
				if hosted.SendPacket(syn, int32(len(syn))) {
					t.Fatalf("%s: the hosted device took smtp to %s", stage, destination)
				}
			}
			after := hosted.GetPacketStats()
			if after.LocalEgressPacketCount != before.LocalEgressPacketCount || after.BlockEgressPacketCount-before.BlockEgressPacketCount != 3 {
				t.Fatalf("%s: local %d block %d, want the three blocked", stage, after.LocalEgressPacketCount-before.LocalEgressPacketCount, after.BlockEgressPacketCount-before.BlockEgressPacketCount)
			}
		}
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

		requireSmtpBlocked("the first attempt")
		select {
		case recorded := <-finished:
			if !recorded {
				t.Fatal("the attempt was not recorded")
			}
		case <-time.After(60 * time.Second):
			t.Fatal("no attempt was recorded")
		}

		// the first attempt warns and does not ban: the proxy stays served
		if count, _ := readBan(); count != 0 || model.NetworkBanned(ctx, h.pdNetworkId) {
			t.Fatal("the network's first hosted proxy smtp attempt banned it, want a warning only")
		}
		warning := model.GetNetworkSmtpWarning(ctx, h.pdNetworkId, server.NowUtc(), model.DefaultNetworkBanWarningSettings())
		if warning == nil {
			t.Fatal("the first attempt recorded no warning")
		}
		var active bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, h.pdClientId).Scan(&active))
		})
		connect.AssertEqual(t, active, true)
		connect.AssertEqual(t, model.GetProxyDeviceConfig(ctx, h.proxyId) != nil, true)
		connect.AssertEqual(t, h.proxyDeviceManager.ValidCaller(h.proxyId, netip.MustParseAddr("203.0.113.7")), true)

		// still blocked after the warning, and a report in its fix window
		// records nothing more
		requireSmtpBlocked("after the warning")
		h.proxyDeviceManager.bans.report(h.pdClientId)
		connect.AssertEqual(t, model.NetworkBanned(ctx, h.pdNetworkId), false)

		// a repeat after the fix window bans the network
		_, attempt, found := model.RecordNetworkSmtpAttemptOfClient(ctx, h.pdClientId, warning.RepeatBanStartTime, model.DefaultNetworkBanWarningSettings())
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, attempt.Outcome, model.NetworkSmtpAttemptBanned)
		count, reason := readBan()
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, reason, model.NetworkBanReasonHostedProxySmtp)

		// the network's hosted proxy is removed
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, h.pdClientId).Scan(&active))
		})
		connect.AssertEqual(t, active, false)
		connect.AssertEqual(t, model.GetProxyDeviceConfig(ctx, h.proxyId) == nil, true)
		// a proxy host refuses new connections to it, as to a proxy that does
		// not exist, once its cached config lapses
		h.proxyDeviceManager.lockCache.get(h.proxyId, time.Now().Add(2*h.proxyDeviceManager.settings.ProxyLockCacheTtl))
		connect.AssertEqual(t, h.proxyDeviceManager.ValidCaller(h.proxyId, netip.MustParseAddr("203.0.113.7")), false)

		// still blocked after the ban, and repeated attempts record nothing more
		requireSmtpBlocked("after the ban")
		h.proxyDeviceManager.bans.report(h.pdClientId)
		count, _ = readBan()
		connect.AssertEqual(t, count, 1)
	})
}
