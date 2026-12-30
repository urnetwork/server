package model

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The tables the retention tasks delete from, as their counter labels. Labels
// come from this list only, never from data.
const (
	RetentionTableNetworkUserActionAttempt = "network_user_action_attempt"
	RetentionTableNetworkCreateAttempt     = "network_create_attempt"
	RetentionTableUserAuthReset            = "user_auth_reset"
	RetentionTableDeviceAddHistory         = "device_add_history"
	RetentionTableNetworkNameReclaim       = "network_name_reclaim"
	RetentionTableProviderBlackholeCheck   = "provider_blackhole_check"
	RetentionTableProviderBandwidthQuota   = "provider_bandwidth_quota"
	// the gated extender tier's release ledger
	RetentionTableNetworkExtenderReleaseRequest = "network_extender_release_request"
	RetentionTableNetworkExtenderRelease        = "network_extender_release"
	RetentionTableNetworkExtenderBlockReport    = "network_extender_block_report"
	// and its per-country counts, which name no client
	RetentionTableNetworkExtenderReleaseCountry = "network_extender_release_country"
	RetentionTableNetworkExtenderBlockCountry   = "network_extender_block_country"
	// the extender directory's history (network_extender_history_retention.go)
	RetentionTableNetworkExtenderActivation = "network_extender_activation"
	RetentionTableNetworkExtenderAddress    = "network_extender_address"
	RetentionTableNetworkExtenderPublish    = "network_extender_publish"
	// gone clients' signed key history
	RetentionTableStClientKeyHistory = "st_client_key_history"
	RetentionTableStClientKeyHead    = "st_client_key_head"
	RetentionTableStClientKeyGone    = "st_client_key_gone"
	// §7's sidecar tables (MG1): the admin event log past its 400 days, and
	// auth keys and API keys past their expiry
	RetentionTableNetworkAdminEvent = "network_admin_event"
	RetentionTableNetworkAuthKey    = "network_auth_key"
	RetentionTableAccountApiKey     = "account_api_key"
	// §8's sidecar table (MG2): acks past their 7 days
	RetentionTableNetworkAclAck      = "network_acl_ack"
	RetentionTableNetworkStorageMove = "network_storage_move"
	// §8's sidecar table (MG6): invites whose 7-day window closed
	RetentionTableNetworkAclShare = "network_acl_share"
	// §13's sidecar table (MG5): tls-3's daily counts past their 13 months
	RetentionTableTlsConnectionDay = "tls_connection_day"
	// §13's sidecar table (MG5): tls-5's remembered sign-ins 90 days past their
	// last (tls_sign_in_model.go)
	RetentionTableTlsSignIn = "network_tls_sign_in"
	// §13's sidecar table (MG5): tls-5's charge grants 30 days past their expiry
	// or revocation (tls_charge_grant_model.go)
	RetentionTableTlsChargeGrant = "network_tls_charge_grant"
	// §15's sidecar table (MG7): host keys 30 days after their retirement
	RetentionTableMailHostKey = "mail_host_key"
	// §14's sidecar tables (MG5, MG9): reports, aggregate counts and halts past
	// their 13 months, and DKIM keys 30 days after their selector left DNS
	// (smtp_retention_model.go)
	RetentionTableSmtpComplaint      = "smtp_complaint"
	RetentionTableSmtpDmarcDaily     = "smtp_dmarc_daily"
	RetentionTableSmtpDmarcSource    = "smtp_dmarc_source"
	RetentionTableMailDnsCheck       = "mail_dns_check"
	RetentionTableMailDnsObservation = "mail_dns_observation"
	RetentionTableSmtpHalt           = "smtp_halt"
	RetentionTableSmtpDkimKey        = "smtp_dkim_key"
	// §21's tables (MG5): cases with their actions and appeals 13 months after
	// the case closes, legal requests 3 years after they close and the access
	// log 3 years after each read (§21.10)
	RetentionTableAbuseCase      = "abuse_case"
	RetentionTableAbuseAction    = "abuse_action"
	RetentionTableAbuseAppeal    = "abuse_appeal"
	RetentionTableLegalRequest   = "legal_request"
	RetentionTableAbuseAccessLog = "abuse_access_log"
	// the session state retention (session_state_retention.go)
	RetentionTableProviderWorkSessionHead = "provider_work_session_head"
	RetentionTableAuditDeviceState        = "audit_device_state"
	// the location fold, by its retention and with its client
	// (network_client_location_reliability_retention.go)
	RetentionTableNetworkClientLocationReliability = "network_client_location_reliability"
	// the lingering origins' side table, past its prune time
	// (contract_origin_linger.go)
	RetentionTableContractOriginLinger = "contract_origin_linger"
	// the feedback log uploads' metadata (feedback_log_upload_model.go)
	RetentionTableFeedbackLogUpload = "feedback_log_upload"
	// the durable idempotency records past their expiry
	// (http_idempotency_record_retention.go)
	RetentionTableHttpIdempotencyRecord = "http_idempotency_record"
	// the replaced OpenVPN profiles and WireGuard peers past their expire_time
	// (network_client_proxy_openvpn_model.go,
	// network_client_proxy_wg_peer_model.go)
	RetentionTableProxyClientOpenVpnProfile = "proxy_client_openvpn_profile"
	RetentionTableProxyClientWgPeer         = "proxy_client_wg_peer"
	// the Services form's requests past their 12 months
	// (services_retention_model.go)
	RetentionTableServicesLead    = "services_lead"
	RetentionTableServicesInquiry = "services_inquiry"
	// the daily counts of the commands `ur bash` didn't have, past their 400
	// days (missing_command_model.go)
	RetentionTableMissingCommandTally = "missing_command_tally"
)

var retentionTables = []string{
	RetentionTableNetworkUserActionAttempt,
	RetentionTableNetworkCreateAttempt,
	RetentionTableUserAuthReset,
	RetentionTableDeviceAddHistory,
	RetentionTableNetworkNameReclaim,
	RetentionTableProviderBlackholeCheck,
	RetentionTableProviderBandwidthQuota,
	RetentionTableNetworkExtenderReleaseRequest,
	RetentionTableNetworkExtenderRelease,
	RetentionTableNetworkExtenderBlockReport,
	RetentionTableNetworkExtenderReleaseCountry,
	RetentionTableNetworkExtenderBlockCountry,
	RetentionTableNetworkExtenderActivation,
	RetentionTableNetworkExtenderAddress,
	RetentionTableNetworkExtenderPublish,
	RetentionTableStClientKeyHistory,
	RetentionTableStClientKeyHead,
	RetentionTableStClientKeyGone,
	RetentionTableNetworkAdminEvent,
	RetentionTableNetworkAuthKey,
	RetentionTableAccountApiKey,
	RetentionTableNetworkAclAck,
	RetentionTableNetworkStorageMove,
	RetentionTableNetworkAclShare,
	RetentionTableTlsConnectionDay,
	RetentionTableTlsSignIn,
	RetentionTableTlsChargeGrant,
	RetentionTableMailHostKey,
	RetentionTableSmtpComplaint,
	RetentionTableSmtpDmarcDaily,
	RetentionTableSmtpDmarcSource,
	RetentionTableMailDnsCheck,
	RetentionTableMailDnsObservation,
	RetentionTableSmtpHalt,
	RetentionTableSmtpDkimKey,
	RetentionTableAbuseCase,
	RetentionTableAbuseAction,
	RetentionTableAbuseAppeal,
	RetentionTableLegalRequest,
	RetentionTableAbuseAccessLog,
	RetentionTableProviderWorkSessionHead,
	RetentionTableAuditDeviceState,
	RetentionTableNetworkClientLocationReliability,
	RetentionTableContractOriginLinger,
	RetentionTableFeedbackLogUpload,
	RetentionTableHttpIdempotencyRecord,
	RetentionTableProxyClientOpenVpnProfile,
	RetentionTableProxyClientWgPeer,
	RetentionTableServicesLead,
	RetentionTableServicesInquiry,
	RetentionTableMissingCommandTally,
}

// Rows the expiry and retention tasks deleted, by table: their rate signal,
// in place of per-row logs.
var retentionDeletedRowsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_retention_deleted_rows_total",
	Help: "Rows the expiry and retention tasks deleted, by table",
}, []string{"table"})

// The rows due for deletion that a table's retention counted at its last
// probe in this process, at most its probe's bound, and when it counted them.
// With urnetwork_retention_deleted_rows_total they are the retention stall
// alert (warp grafana/alerting/retention-stall.yml): no rows deleted for 6
// hours while the newest count says rows are due. Each process keeps the
// count of its own last probe, so a reader takes the count of the newest
// probe. A table's series exist only once its retention has probed in the
// process.
var retentionDueRowsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_retention_due_rows",
	Help: "Rows due for deletion that the table's retention counted at its last probe in this process, at most its probe's bound",
}, []string{"table"})

var retentionDueRowsTimestampGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_retention_due_rows_timestamp_seconds",
	Help: "When the table's retention last counted its due rows in this process",
}, []string{"table"})

func init() {
	for _, table := range retentionTables {
		retentionDeletedRowsCounter.WithLabelValues(table)
	}
	prometheus.MustRegister(retentionDeletedRowsCounter, retentionDueRowsGauge, retentionDueRowsTimestampGauge)
}

// Counts rows a retention delete removed from one of retentionTables.
func countRetentionDeletedRows(table string, count int64) {
	if 0 < count {
		retentionDeletedRowsCounter.WithLabelValues(table).Add(float64(count))
	}
}

// Publishes the rows of one of retentionTables that its retention found due
// at countTime.
func recordRetentionDueRows(table string, count int64, countTime time.Time) {
	retentionDueRowsGauge.WithLabelValues(table).Set(float64(count))
	retentionDueRowsTimestampGauge.WithLabelValues(table).Set(float64(countTime.UnixMilli()) / 1000)
}
