package model

// Network bans (network_ban_model.go): one record per network, holding the
// network, the reason and the time and nothing else; a ban removes the
// network's hosted proxies and refuses every credential the network asks for
// after it, and touches no other network.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func networkBanTestCount(t testing.TB, ctx context.Context, networkId server.Id) (count int, reason string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*), coalesce(max(reason), '') FROM network_ban WHERE network_id = $1`,
			networkId,
		).Scan(&count, &reason))
	})
	return
}

// The first ban records the network once and removes its hosted proxies, and
// only them: its other client and another network's proxies stay. Repeated
// bans, of the network or through one of its clients, record nothing more.
func TestBanNetworkRecordsOnceAndRemovesHostedProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "banproxies", 3, 1)
		other := newProxyTrimTestNetwork(t, ctx, "banother", 2, 0)

		proxyIds := bannedNetworkProxyIds(ctx, network.proxies)
		otherProxyIds := bannedNetworkProxyIds(ctx, other.proxies)
		connect.AssertEqual(t, len(proxyIds), 3)
		connect.AssertEqual(t, len(otherProxyIds), 2)

		bans := func() float64 {
			return testutil.ToFloat64(networkBansCounter.WithLabelValues(NetworkBanReasonHostedProxySmtp))
		}
		bansBefore := bans()

		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), false)
		connect.AssertEqual(t, BanNetwork(ctx, network.networkId, NetworkBanReasonHostedProxySmtp), true)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), true)
		connect.AssertEqual(t, bans(), bansBefore+1)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 0)
		// their configs are gone, so a proxy host refuses them as unknown
		for _, proxyId := range proxyIds {
			connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) == nil, true)
		}
		for _, proxyId := range otherProxyIds {
			connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) != nil, true)
		}
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.others)), 1)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, other.proxies)), 2)
		connect.AssertEqual(t, NetworkBanned(ctx, other.networkId), false)

		for range 3 {
			connect.AssertEqual(t, BanNetwork(ctx, network.networkId, NetworkBanReasonHostedProxySmtp), false)
		}
		networkId, banned, found := BanNetworkOfClient(ctx, network.proxies[0], NetworkBanReasonHostedProxySmtp)
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, banned, false)
		connect.AssertEqual(t, networkId, network.networkId)
		_, banned, found = BanNetworkOfClient(ctx, server.NewId(), NetworkBanReasonHostedProxySmtp)
		connect.AssertEqual(t, found, false)
		connect.AssertEqual(t, banned, false)

		count, reason := networkBanTestCount(t, ctx, network.networkId)
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, reason, NetworkBanReasonHostedProxySmtp)
		// the repeats counted nothing
		connect.AssertEqual(t, bans(), bansBefore+1)
		count, _ = networkBanTestCount(t, ctx, other.networkId)
		connect.AssertEqual(t, count, 0)
	})
}

// A ban through a client: the network that holds the client is banned, and its
// hosted proxies removed.
func TestBanNetworkOfClientBansTheClientsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "banbyclient", 2, 0)

		networkId, banned, found := BanNetworkOfClient(ctx, network.proxies[1], NetworkBanReasonHostedProxySmtp)
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, banned, true)
		connect.AssertEqual(t, networkId, network.networkId)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), true)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 0)
	})
}

// A banned network mints no credential: it creates no hosted proxy and no
// client, and the refusal is the network_banned session refusal (403), not a
// failure. A network that is not banned mints as before.
func TestBannedNetworkMintsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "banmint", 0, 0)
		other := newProxyTrimTestNetwork(t, ctx, "banmintother", 0, 0)
		connect.AssertEqual(t, BanNetwork(ctx, network.networkId, NetworkBanReasonHostedProxySmtp), true)

		proxyArgs := func() *AuthNetworkClientArgs {
			return &AuthNetworkClientArgs{
				Description: "proxy",
				DeviceSpec:  "proxy",
				ProxyConfig: &ProxyConfig{
					InitialDeviceState: &ExtendedProxyDeviceState{
						ProxyDeviceState: ProxyDeviceState{
							Location: &sdk.ConnectLocation{
								ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
							},
						},
					},
				},
			}
		}
		for _, args := range []*AuthNetworkClientArgs{
			proxyArgs(),
			{Description: "client", DeviceSpec: "client"},
		} {
			result, err := AuthNetworkClient(args, network.session)
			var refusal *session.SessionError
			if !errors.As(err, &refusal) || refusal.Code != "network_banned" || refusal.Status != 403 {
				t.Fatalf("a banned network's mint = %+v, %v; want the network_banned refusal", result, err)
			}
		}

		// nor a sign-in
		_, err := session.MintNetworkSession(ctx, session.NewByJwt(network.networkId, network.session.ByJwt.UserId, "banmint", false, false), "password")
		var refusal *session.SessionError
		if !errors.As(err, &refusal) || refusal.Code != "network_banned" {
			t.Fatalf("a banned network's sign-in = %v; want the network_banned refusal", err)
		}

		result, err := AuthNetworkClient(proxyArgs(), other.session)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result != nil && result.Error == nil && result.ClientId != nil, true)
		_, err = session.MintNetworkSession(ctx, session.NewByJwt(other.networkId, other.session.ByJwt.UserId, "banmintother", false, false), "password")
		connect.AssertEqual(t, err, nil)
	})
}

// The record holds the network, the reason and the time, and nothing else:
// no column could hold a destination, an address or traffic.
func TestNetworkBanRecordHoldsOnlyTheNetworkTheReasonAndTheTime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		columns := []string{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT column_name
					FROM information_schema.columns
					WHERE table_schema = 'public' AND table_name = 'network_ban'
					ORDER BY ordinal_position
				`,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					server.Raise(result.Scan(&column))
					columns = append(columns, column)
				}
			})
		})
		if !slices.Equal(columns, []string{"network_id", "reason", "ban_time"}) {
			t.Fatalf("network_ban columns = %v, want network_id, reason and ban_time only", columns)
		}
	})
}
