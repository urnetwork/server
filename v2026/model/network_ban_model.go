package model

// Network bans (server network_ban_schema.go; owner 2026-12-08: "Auto-ban on
// any attempt"). A ban is the network, the reason and the time, and nothing of
// what caused it: no destination, address or traffic is stored or logged.
//
// A banned network mints no credential: session.RegisterAndSignInTx refuses
// every mint of the network, so it signs in to nothing and creates no client
// or hosted proxy, and a proxy host builds no device for it. Its hosted
// proxies are removed as trim-proxies removes them (network_client_proxy_trim.go):
// the revocation records refuse each one at once, and the removed notice
// reaches connect and every proxy host, which close what they hold. Their
// configs go too (RemoveProxyDeviceConfig), so a proxy host refuses every new
// connection to them, as it refuses a proxy that does not exist.
//
// One ban per network: the record is written once, and a ban of a banned
// network changes nothing but removes any hosted proxy the network still
// holds. Bans are recorded by the proxy hosts (proxy/proxy_device_ban.go) when
// a hosted device of the network sends to SMTP's port 25 again after the
// network was warned (owner 2026-12-20: "Warn first, ban on repeat";
// network_ban_warning_model.go).
//
// An operator lifts a ban (owner 2026-12-19: "Add an unban command first";
// bringyourctl network unban): UnbanNetworkInTx removes the row when its
// reason is the one the operator names, and records what lifted it in
// audit_network_event, in one transaction.

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The reason of a ban for a hosted proxy that sent to SMTP's port 25.
const NetworkBanReasonHostedProxySmtp = "hosted_proxy_smtp"

// The audit_network_event type of a lifted ban, recorded on the network
// (UnbanNetworkInTx).
const AuditEventTypeNetworkUnbanned AuditEventType = "network_unbanned"

// A network's ban record: the network, the reason and the time.
type NetworkBan struct {
	NetworkId server.Id
	Reason    string
	BanTime   time.Time
}

// What lifted a ban, recorded in its audit event.
type NetworkUnbanSource struct {
	// the command that lifted it, e.g. "bringyourctl network unban"
	Command string
	// the digest of the plan the operator named, if any
	Digest string
}

// A lifted ban: the row removed and the audit event that records it.
type NetworkUnbanned struct {
	Ban          *NetworkBan
	AuditEventId server.Id
}

// The audit_network_event details of a lifted ban: the ban removed and what
// removed it. Nothing else of the network.
type networkUnbannedAudit struct {
	Reason  string    `json:"reason"`
	BanTime time.Time `json:"ban_time"`
	Command string    `json:"command"`
	Digest  string    `json:"digest,omitempty"`
}

// The bans this process recorded, by reason: the only label. No id, address
// or traffic is a label.
var networkBansCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_network_bans_total",
	Help: "Network bans this process recorded, each network once, by reason (model/network_ban_model.go)",
}, []string{"reason"})

func init() {
	prometheus.MustRegister(networkBansCounter)
}

// Records the network's ban once, then removes the network's active hosted
// proxies. Returns whether this call recorded the ban.
func BanNetwork(ctx context.Context, networkId server.Id, reason string) (banned bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_ban (network_id, reason, ban_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (network_id) DO NOTHING
			`,
			networkId,
			reason,
			server.NowUtc(),
		))
		banned = tag.RowsAffected() == 1
	})
	if banned {
		networkBansCounter.WithLabelValues(reason).Inc()
	}
	removeBannedNetworkHostedProxies(ctx, networkId)
	return
}

// BanNetwork for the network that holds the client. found is false, and
// nothing is banned, when no network holds the client.
func BanNetworkOfClient(ctx context.Context, clientId server.Id, reason string) (networkId server.Id, banned bool, found bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_id FROM network_client WHERE client_id = $1`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				found = true
			}
		})
	})
	if !found {
		return
	}
	banned = BanNetwork(ctx, networkId, reason)
	return
}

// Whether the network is banned.
func NetworkBanned(ctx context.Context, networkId server.Id) (banned bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_ban WHERE network_id = $1)`,
			networkId,
		).Scan(&banned))
	})
	return
}

// The network's ban, read in the caller's transaction; nil when it has none.
// With lock, the row is locked (FOR UPDATE) until the transaction ends, so no
// other unban removes it in between.
func GetNetworkBanInTx(ctx context.Context, tx server.PgTx, networkId server.Id, lock bool) (ban *NetworkBan) {
	query := `SELECT network_id, reason, ban_time FROM network_ban WHERE network_id = $1`
	if lock {
		query += ` FOR UPDATE`
	}
	result, err := tx.Query(ctx, query, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			ban = &NetworkBan{}
			server.Raise(result.Scan(&ban.NetworkId, &ban.Reason, &ban.BanTime))
		}
	})
	return
}

// Lifts the network's ban when its reason is reason, in the caller's
// transaction: removes the ban's row and records an audit_network_event
// network_unbanned with the ban and the source. Returns what it removed; nil
// when the network has no ban or its ban has another reason, in which case
// nothing is removed or recorded.
//
// The network then mints credentials again: session.RegisterAndSignInTx reads
// network_ban in each mint's own transaction, and nothing caches it. Nothing
// else comes back: the hosted proxies the ban removed stay removed, and so
// does the network's warning (network_ban_warning_model.go): a hosted proxy of
// the network that sends to SMTP's port 25 again bans it again while that
// warning lasts, and warns it again after.
func UnbanNetworkInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	reason string,
	source NetworkUnbanSource,
) *NetworkUnbanned {
	var ban *NetworkBan
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM network_ban
			WHERE network_id = $1 AND reason = $2
			RETURNING network_id, reason, ban_time
		`,
		networkId,
		reason,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			ban = &NetworkBan{}
			server.Raise(result.Scan(&ban.NetworkId, &ban.Reason, &ban.BanTime))
		}
	})
	if ban == nil {
		return nil
	}

	details, err := json.Marshal(&networkUnbannedAudit{
		Reason:  ban.Reason,
		BanTime: ban.BanTime,
		Command: source.Command,
		Digest:  source.Digest,
	})
	server.Raise(err)
	eventId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO audit_network_event (
				event_id,
				event_time,
				network_id,
				event_type,
				event_details
			)
			VALUES ($1, $2, $3, $4, $5)
		`,
		eventId,
		server.NowUtc(),
		networkId,
		AuditEventTypeNetworkUnbanned,
		string(details),
	))
	return &NetworkUnbanned{
		Ban:          ban,
		AuditEventId: eventId,
	}
}

// Deactivates the network's active hosted proxies in the trim's batches,
// through the deactivation /network/remove-clients uses, then removes each
// one's config.
func removeBannedNetworkHostedProxies(ctx context.Context, networkId server.Id) {
	clientIds := []server.Id{}
	for _, proxy := range listNetworkActiveHostedProxies(ctx, networkId) {
		clientIds = append(clientIds, proxy.ClientId)
	}
	slices.SortFunc(clientIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	for i := 0; i < len(clientIds); i += networkProxyTrimRemoveBatchSize {
		batch := clientIds[i:min(i+networkProxyTrimRemoveBatchSize, len(clientIds))]
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := deactivateActiveNetworkClientsInTx(withSessionFreePath(ctx, session.SessionFreePathTrimProxies), tx, batch, networkId)
			server.Raise(err)
		}, server.TxReadCommitted, server.TxLockTimeout(removeNetworkClientsBatchLockTimeout))
		for _, proxyId := range bannedNetworkProxyIds(ctx, batch) {
			RemoveProxyDeviceConfig(ctx, proxyId)
		}
	}
}

// The proxies of the clients.
func bannedNetworkProxyIds(ctx context.Context, clientIds []server.Id) (proxyIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT proxy_id FROM proxy_client WHERE client_id = ANY($1) ORDER BY proxy_id`,
			clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				server.Raise(result.Scan(&proxyId))
				proxyIds = append(proxyIds, proxyId)
			}
		})
	})
	return
}
