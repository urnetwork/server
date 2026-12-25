package model

// Network bans (network_ban_model.go): one record per network, holding the
// network, the reason and the time and nothing else; a ban removes the
// network's hosted proxies and refuses every credential the network asks for
// after it, and touches no other network. An operator's unban lifts it by its
// reason, and touches no other network either.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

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

// The network_unbanned audit events of the network, oldest first: each
// event's id and details.
func networkUnbanTestAuditEvents(t testing.TB, ctx context.Context, networkId server.Id) (eventIds []server.Id, details []map[string]any) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT event_id, event_details
				FROM audit_network_event
				WHERE network_id = $1 AND event_type = $2
				ORDER BY event_time, event_id
			`,
			networkId,
			AuditEventTypeNetworkUnbanned,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var eventId server.Id
				var text string
				server.Raise(result.Scan(&eventId, &text))
				detail := map[string]any{}
				server.Raise(json.Unmarshal([]byte(text), &detail))
				eventIds = append(eventIds, eventId)
				details = append(details, detail)
			}
		})
	})
	return
}

func networkUnbanTestUnban(ctx context.Context, networkId server.Id, reason string, source NetworkUnbanSource) (unbanned *NetworkUnbanned) {
	server.Tx(ctx, func(tx server.PgTx) {
		unbanned = UnbanNetworkInTx(ctx, tx, networkId, reason, source)
	})
	return
}

func networkUnbanTestSignIn(ctx context.Context, network *proxyTrimTestNetwork, name string) error {
	_, err := session.MintNetworkSession(ctx, session.NewByJwt(network.networkId, network.session.ByJwt.UserId, name, false, false), "password")
	return err
}

func networkUnbanTestRequireBanned(t testing.TB, ctx context.Context, network *proxyTrimTestNetwork, name string) {
	t.Helper()
	connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), true)
	err := networkUnbanTestSignIn(ctx, network, name)
	var refusal *session.SessionError
	if !errors.As(err, &refusal) || refusal.Code != "network_banned" {
		t.Fatalf("a banned network's sign-in = %v; want the network_banned refusal", err)
	}
}

// An operator lifts a ban by its reason (UnbanNetworkInTx): a reason that is
// not the ban's removes and records nothing, and the network stays banned;
// the ban's reason removes exactly that network's row and records one
// network_unbanned audit event with the ban and what lifted it, in the same
// transaction; the network then signs in and creates a client and a hosted
// proxy again. Another network's ban is untouched, and a second unban finds
// nothing to remove.
func TestUnbanNetworkLiftsOnlyTheMatchingBan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "unban", 0, 0)
		other := newProxyTrimTestNetwork(t, ctx, "unbanother", 0, 0)
		connect.AssertEqual(t, BanNetwork(ctx, network.networkId, NetworkBanReasonHostedProxySmtp), true)
		connect.AssertEqual(t, BanNetwork(ctx, other.networkId, NetworkBanReasonHostedProxySmtp), true)
		networkUnbanTestRequireBanned(t, ctx, network, "unban")
		networkUnbanTestRequireBanned(t, ctx, other, "unbanother")

		var ban *NetworkBan
		server.Tx(ctx, func(tx server.PgTx) {
			ban = GetNetworkBanInTx(ctx, tx, network.networkId, false)
		})
		connect.AssertEqual(t, ban != nil, true)
		connect.AssertEqual(t, ban.NetworkId, network.networkId)
		connect.AssertEqual(t, ban.Reason, NetworkBanReasonHostedProxySmtp)

		source := NetworkUnbanSource{Command: "test unban", Digest: "0123456789abcdef"}

		// a reason that is not the ban's removes and records nothing
		connect.AssertEqual(t, networkUnbanTestUnban(ctx, network.networkId, "another_reason", source) == nil, true)
		count, reason := networkBanTestCount(t, ctx, network.networkId)
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, reason, NetworkBanReasonHostedProxySmtp)
		eventIds, _ := networkUnbanTestAuditEvents(t, ctx, network.networkId)
		connect.AssertEqual(t, len(eventIds), 0)
		networkUnbanTestRequireBanned(t, ctx, network, "unban")

		// the ban's reason lifts it
		unbanned := networkUnbanTestUnban(ctx, network.networkId, NetworkBanReasonHostedProxySmtp, source)
		connect.AssertEqual(t, unbanned != nil, true)
		connect.AssertEqual(t, unbanned.Ban.NetworkId, network.networkId)
		connect.AssertEqual(t, unbanned.Ban.Reason, NetworkBanReasonHostedProxySmtp)
		connect.AssertEqual(t, unbanned.Ban.BanTime.Equal(ban.BanTime), true)
		count, _ = networkBanTestCount(t, ctx, network.networkId)
		connect.AssertEqual(t, count, 0)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), false)

		// one audit event records the ban removed and what removed it
		eventIds, details := networkUnbanTestAuditEvents(t, ctx, network.networkId)
		connect.AssertEqual(t, len(eventIds), 1)
		connect.AssertEqual(t, eventIds[0], unbanned.AuditEventId)
		connect.AssertEqual(t, details[0]["reason"], NetworkBanReasonHostedProxySmtp)
		connect.AssertEqual(t, details[0]["command"], "test unban")
		connect.AssertEqual(t, details[0]["digest"], "0123456789abcdef")
		auditBanTime, err := time.Parse(time.RFC3339Nano, details[0]["ban_time"].(string))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, auditBanTime.Equal(ban.BanTime), true)

		// the network_banned check passes: it signs in and mints again
		connect.AssertEqual(t, networkUnbanTestSignIn(ctx, network, "unban"), nil)
		client := proxyTrimTestCreateClient(t, network.session, false)
		proxy := proxyTrimTestCreateClient(t, network.session, true)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, []server.Id{client, proxy})), 2)

		// another network's ban is untouched
		count, reason = networkBanTestCount(t, ctx, other.networkId)
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, reason, NetworkBanReasonHostedProxySmtp)
		networkUnbanTestRequireBanned(t, ctx, other, "unbanother")
		eventIds, _ = networkUnbanTestAuditEvents(t, ctx, other.networkId)
		connect.AssertEqual(t, len(eventIds), 0)

		// a second unban finds nothing to remove, and records nothing
		connect.AssertEqual(t, networkUnbanTestUnban(ctx, network.networkId, NetworkBanReasonHostedProxySmtp, source) == nil, true)
		eventIds, _ = networkUnbanTestAuditEvents(t, ctx, network.networkId)
		connect.AssertEqual(t, len(eventIds), 1)
	})
}
