package model

// Network ban warnings (owner 2026-12-20: "Warn first, ban on repeat";
// network_ban_warning_schema.go). A hosted proxy's packets to SMTP's port 25
// are always blocked (connect NeverLocalSmtpAttempt), and its host reports
// each attempt (proxy/proxy_device_ban.go). The proxy's network then:
//   - on its first attempt, is warned and not banned: the warning is recorded,
//     and its email owed to the admin's sign-in email addresses, in one
//     transaction, and the proxies list reports it (GET /network/proxies
//     smtp_warning), where the apps and ur.io show it;
//   - on an attempt within the warning's fix window
//     (NetworkBanWarningSettings.FixWindow), is left as it is: the same
//     incident, such as one burst across many proxies and hosts, or a tool the
//     admin has not yet had the time to find and stop;
//   - on an attempt after the fix window and before the warning ends
//     (NetworkBanWarningSettings.WarningWindow after it), is banned as before
//     (network_ban_model.go);
//   - on an attempt at or after the warning's end, is warned again, and the
//     windows start over from the new warning.
//
// The record is the network, the reason and the time of its last warning, and
// nothing of what caused it: no destination, address or traffic is stored or
// logged. Every api and proxy process reads the same row, so the windows hold
// across restarts and processes, and the row's lock orders attempts that
// arrive at once: one warns, the others fall in its fix window.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The account message template of the warning. The controller's template of
// the same name renders it.
const NetworkSmtpWarningTemplateName = "hosted_proxy_smtp_warning"

// The windows of a warning.
type NetworkBanWarningSettings struct {
	// An attempt this long after the warning, or later, is a repeat that bans
	// the network; an earlier one is the incident the warning is about, and
	// changes nothing. A day, so the admin can read the warning and stop what
	// sent it. Nonpositive bans on any attempt after the warning.
	FixWindow time.Duration
	// A warning lasts this long: an attempt at or after its end warns again
	// instead of banning (owner 2026-12-20: a repeat within 30 days bans).
	WarningWindow time.Duration
}

func DefaultNetworkBanWarningSettings() *NetworkBanWarningSettings {
	return &NetworkBanWarningSettings{
		FixWindow:     24 * time.Hour,
		WarningWindow: 30 * 24 * time.Hour,
	}
}

// A network's warning, as the proxies list and the email say it.
type NetworkSmtpWarning struct {
	// when the attempt the warning is about was recorded
	WarnTime time.Time `json:"warn_time"`
	// from this time an attempt bans the network
	RepeatBanStartTime time.Time `json:"repeat_ban_start_time"`
	// at this time the warning ends: an attempt from then warns again
	RepeatBanEndTime time.Time `json:"repeat_ban_end_time"`
}

func newNetworkSmtpWarning(warnTime time.Time, settings *NetworkBanWarningSettings) *NetworkSmtpWarning {
	warnTime = warnTime.UTC()
	return &NetworkSmtpWarning{
		WarnTime:           warnTime,
		RepeatBanStartTime: warnTime.Add(max(0, settings.FixWindow)),
		RepeatBanEndTime:   warnTime.Add(settings.WarningWindow),
	}
}

// What an SMTP attempt did to its network.
type NetworkSmtpAttemptOutcome string

const (
	// the first attempt, or the first after the last warning ended: a warning
	// recorded and its email owed
	NetworkSmtpAttemptWarned NetworkSmtpAttemptOutcome = "warned"
	// within the warning's fix window: nothing recorded
	NetworkSmtpAttemptFixWindow NetworkSmtpAttemptOutcome = "fix_window"
	// a repeat after the fix window, or an attempt of a banned network: the
	// network is banned
	NetworkSmtpAttemptBanned NetworkSmtpAttemptOutcome = "banned"
)

// One recorded attempt.
type NetworkSmtpAttempt struct {
	Outcome NetworkSmtpAttemptOutcome
	// the warning the outcome follows; nil for a network banned with no
	// warning (a ban from before warnings)
	Warning *NetworkSmtpWarning
	// this attempt recorded the ban
	Banned bool
}

// The warnings this process recorded, by reason: the only label. No id,
// address or traffic is a label.
var networkBanWarningsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_network_ban_warnings_total",
	Help: "Network ban warnings this process recorded, each warning once, by reason (model/network_ban_warning_model.go)",
}, []string{"reason"})

func init() {
	prometheus.MustRegister(networkBanWarningsCounter)
}

// Records a hosted proxy SMTP attempt of the network at now: warns the network
// on a first attempt, bans it on a repeat after the fix window, and warns it
// again once the warning ended. A ban removes the network's hosted proxies, as
// BanNetwork does, on every attempt of a banned network.
func RecordNetworkSmtpAttempt(
	ctx context.Context,
	networkId server.Id,
	now time.Time,
	settings *NetworkBanWarningSettings,
) (attempt *NetworkSmtpAttempt) {
	server.Tx(ctx, func(tx server.PgTx) {
		attempt = recordNetworkSmtpAttemptInTx(ctx, tx, networkId, now, settings)
	}, server.TxReadCommitted)
	switch attempt.Outcome {
	case NetworkSmtpAttemptWarned:
		networkBanWarningsCounter.WithLabelValues(NetworkBanReasonHostedProxySmtp).Inc()
	case NetworkSmtpAttemptBanned:
		if attempt.Banned {
			networkBansCounter.WithLabelValues(NetworkBanReasonHostedProxySmtp).Inc()
		}
		removeBannedNetworkHostedProxies(ctx, networkId)
	}
	return
}

// RecordNetworkSmtpAttempt for the network that holds the client. found is
// false, and nothing is recorded, when no network holds the client.
func RecordNetworkSmtpAttemptOfClient(
	ctx context.Context,
	clientId server.Id,
	now time.Time,
	settings *NetworkBanWarningSettings,
) (networkId server.Id, attempt *NetworkSmtpAttempt, found bool) {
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
	attempt = RecordNetworkSmtpAttempt(ctx, networkId, now, settings)
	return
}

func recordNetworkSmtpAttemptInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	now time.Time,
	settings *NetworkBanWarningSettings,
) *NetworkSmtpAttempt {
	reason := NetworkBanReasonHostedProxySmtp

	// a banned network stays banned
	var banned bool
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network_ban WHERE network_id = $1)`,
		networkId,
	).Scan(&banned))
	if banned {
		return &NetworkSmtpAttempt{
			Outcome: NetworkSmtpAttemptBanned,
			Warning: getNetworkSmtpWarningInTx(ctx, tx, networkId, settings),
		}
	}

	// a first attempt, or the first after the last warning ended, records a
	// warning. A live warning's row is locked all the same, so attempts at
	// once take their turns
	var warnTime time.Time
	warned := false
	result, err := tx.Query(
		ctx,
		`
			INSERT INTO network_ban_warning (network_id, reason, warn_time)
			VALUES ($1, $2, $3)
			ON CONFLICT (network_id, reason) DO UPDATE
			SET warn_time = EXCLUDED.warn_time
			WHERE network_ban_warning.warn_time <= $4
			RETURNING warn_time
		`,
		networkId,
		reason,
		now,
		now.Add(-settings.WarningWindow),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&warnTime))
			warned = true
		}
	})
	if warned {
		warning := newNetworkSmtpWarning(warnTime, settings)
		oweNetworkSmtpWarningInTx(ctx, tx, networkId, warning)
		return &NetworkSmtpAttempt{
			Outcome: NetworkSmtpAttemptWarned,
			Warning: warning,
		}
	}

	warning := getNetworkSmtpWarningInTx(ctx, tx, networkId, settings)
	if warning == nil {
		// the conflict's row is held until the transaction ends
		panic(fmt.Errorf("network ban warning row missing after its conflict"))
	}
	if now.Before(warning.RepeatBanStartTime) {
		return &NetworkSmtpAttempt{
			Outcome: NetworkSmtpAttemptFixWindow,
			Warning: warning,
		}
	}

	// a repeat: the ban, as BanNetwork records it
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_ban (network_id, reason, ban_time)
			VALUES ($1, $2, $3)
			ON CONFLICT (network_id) DO NOTHING
		`,
		networkId,
		reason,
		now,
	))
	return &NetworkSmtpAttempt{
		Outcome: NetworkSmtpAttemptBanned,
		Warning: warning,
		Banned:  tag.RowsAffected() == 1,
	}
}

// The network's last warning, live or ended, read in the caller's
// transaction; nil when it has none.
func getNetworkSmtpWarningInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	settings *NetworkBanWarningSettings,
) (warning *NetworkSmtpWarning) {
	result, err := tx.Query(
		ctx,
		`SELECT warn_time FROM network_ban_warning WHERE network_id = $1 AND reason = $2`,
		networkId,
		NetworkBanReasonHostedProxySmtp,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var warnTime time.Time
			server.Raise(result.Scan(&warnTime))
			warning = newNetworkSmtpWarning(warnTime, settings)
		}
	})
	return
}

// The network's live warning at now, as the proxies list reports it; nil when
// it has none or its warning ended.
func GetNetworkSmtpWarning(
	ctx context.Context,
	networkId server.Id,
	now time.Time,
	settings *NetworkBanWarningSettings,
) (warning *NetworkSmtpWarning) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT warn_time FROM network_ban_warning WHERE network_id = $1 AND reason = $2`,
			networkId,
			NetworkBanReasonHostedProxySmtp,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var warnTime time.Time
				server.Raise(result.Scan(&warnTime))
				warning = newNetworkSmtpWarning(warnTime, settings)
			}
		})
	})
	if warning != nil && !now.Before(warning.RepeatBanEndTime) {
		warning = nil
	}
	return
}

// Owes the warning's email, in the transaction that records the warning, to
// each of the admin's sign-in email addresses (securityNoticeRecipientsInTx),
// once per warning. An admin with none (an account that signs in only with a
// phone, a wallet or a seedphrase) gets no email, and no SMS: the proxies list
// still reports the warning.
func oweNetworkSmtpWarningInTx(ctx context.Context, tx server.PgTx, networkId server.Id, warning *NetworkSmtpWarning) {
	recipients := securityNoticeRecipientsInTx(ctx, tx, networkId)
	if len(recipients) == 0 {
		return
	}
	templateJson, err := json.Marshal(warning)
	server.Raise(err)
	for _, recipient := range recipients {
		AddAccountMessageInTx(ctx, tx, &AccountMessageArgs{
			Key:          fmt.Sprintf("%s:%s:%s", networkId, warning.WarnTime.Format(time.RFC3339Nano), recipient),
			NetworkId:    &networkId,
			UserAuth:     recipient,
			TemplateName: NetworkSmtpWarningTemplateName,
			TemplateJson: string(templateJson),
		})
	}
}
