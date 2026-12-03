package model

// Where the sidecar's rows of a deleted account go (network_deletion_cleanup.go; sidecar DESIGN.md §2.8, whose rows
// publish each table's ttl). The deletion's own transaction deletes most of them (RemoveNetworkWithRemovals), a client's
// go with the client, and the rest end by retentions of their own. A line counts while the binary links the migration
// group that makes its table, so a binary without the group names no table it does not have.

import (
	"github.com/urnetwork/server"
)

// How one of the sidecar's tables stands when an account is deleted.
type deletedNetworkSidecarEnd int

const (
	// the rows go with the account: in the deletion's own transaction, or with their client
	deletedNetworkSidecarGone deletedNetworkSidecarEnd = iota
	// the rows stay until a retention of their own
	deletedNetworkSidecarRetained
	// the rows are financial records
	deletedNetworkSidecarFinancial
	// §2.8 deletes the rows with their network, and nothing deletes them yet
	deletedNetworkSidecarOwed
)

// The kind of rows a deleted account keeps that §2.8 says go with it: a task owes their delete.
const deletedNetworkKeepOwed = "owed: §2.8 deletes it with its network"

type deletedNetworkSidecarTable struct {
	table string
	// whether the binary links the table's migration group
	linked func() bool
	end    deletedNetworkSidecarEnd
}

var deletedNetworkSidecarTables = []*deletedNetworkSidecarTable{
	// api-4: with their client. The owner row is the cleanup's own delete (deletedClientTableNames); a lease goes and a
	// push token is tombstoned in the deactivation's removal effects, the tombstone's row a day after it (api-6)
	{table: "network_client_owner", linked: server.SidecarMg0Linked, end: deletedNetworkSidecarGone},
	{table: "network_client_lease", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "sidecar_push_token", linked: server.SidecarMg8Linked, end: deletedNetworkSidecarGone},

	// the deletion's own transaction: §5.15's identities, §20.5's overrides, §8.17's head, §20.7's quota state, the
	// shares, §7.5's Team rows, §20.9's subscriptions, §15.15's mail rows and §12.5's records
	{table: "sidecar_identity", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "sidecar_identity_binding", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "network_sidecar_limit", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "network_acl_head", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_quota_state", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_acl_share", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_bridge_share", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_team", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_member", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_invite", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_idp", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_idp_identity", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_domain", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_oauth_client", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_scim_change", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_audit_webhook", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "team_subscription", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "mail_network", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarGone},
	{table: "mail_direct_mx", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarGone},
	{table: "network_dns_zone", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	{table: "network_dns_record", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},

	// 400 days (api-8)
	{table: "network_admin_event", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarRetained},
	// at most 90 days; a deleted network's key enrolls nothing (api-11)
	{table: "network_auth_key", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarRetained},
	// 7 days (api-15)
	{table: "network_acl_ack", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarRetained},
	// 13 months (api-13)
	{table: "network_service_usage", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarRetained},
	// tombstoned by the deletion, never freed (api-2, I-14)
	{table: "dns_label", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarRetained},
	// 7 days (dns-1)
	{table: "dns_zone_journal", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 24 hours, and 13 months (tls-3)
	{table: "tls_connection_record", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "tls_connection_day", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// until lifted or its until time (tls-4)
	{table: "network_tls_suspension", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 90 days after the last sign-in (tls-5)
	{table: "network_tls_sign_in", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 30 days past the certificate's end, a challenge's hour, and 16 days (cert-1)
	{table: "network_tls_cert", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "network_tls_custom_challenge", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "network_tls_custom_spend", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 13 months (smtp-5)
	{table: "smtp_complaint", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "smtp_dmarc_daily", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// a day past the decision (api-10)
	{table: "approval_use", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 13 months after the case's last close, 3 years, a hold's own deadline, and a standing while current (api-14)
	{table: "abuse_case", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "abuse_action", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "abuse_appeal", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "legal_request", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "abuse_legal_hold", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "network_abuse_state", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 30 days after the retirement the deletion starts, and 24 hours (mx-3, mx-2)
	{table: "mail_host_key", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarRetained},
	{table: "mail_connection_record", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarRetained},
	// 30 days, 13 months, and 30 days after its selector leaves DNS (smtp-3, smtp-4, smtp-6)
	{table: "smtp_send", linked: server.SidecarMg9Linked, end: deletedNetworkSidecarRetained},
	{table: "smtp_halt", linked: server.SidecarMg9Linked, end: deletedNetworkSidecarRetained},
	{table: "smtp_dkim_key", linked: server.SidecarMg9Linked, end: deletedNetworkSidecarRetained},
	// at most 24 hours, 90 days, 400 days, its own expiry, and 72 hours (compute-1, compute-6, compute-8, compute-10)
	{table: "compute_op", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_charge", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_charge_day", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_dispute", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_budget_raise", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_search_flag", linked: server.SidecarMgC2Linked, end: deletedNetworkSidecarRetained},

	// 13 months, and 7 years (api-13, compute-2)
	{table: "stripe_meter_report", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarFinancial},
	{table: "compute_lot", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarFinancial},
	{table: "compute_promo_redemption", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarFinancial},

	// "withdrawn at once when their network is deleted" (dns-1), "with its domain" (cert-1), and "deleted with the
	// network" (compute-1 to compute-3, compute-6)
	{table: "network_dns_custom_host", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarOwed},
	{table: "network_tls_account", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_account", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_charge_total", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_charge_pruned", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_direct_mismatch", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_terms", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_auto_renew", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_abuse_hold", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
}

// The sidecar's tables of the groups the binary links that end as end.
func deletedNetworkSidecarTableNames(end deletedNetworkSidecarEnd) []string {
	tables := []string{}
	for _, table := range deletedNetworkSidecarTables {
		if table.end == end && table.linked() {
			tables = append(tables, table.table)
		}
	}
	return tables
}

// Every table a deleted account keeps rows in, with why: main's, and the sidecar's of the groups the binary links.
func deletedNetworkKeptTableReasons() map[string]string {
	reasons := map[string]string{}
	for table, reason := range deletedNetworkKeptTables {
		reasons[table] = reason
	}
	for end, reason := range map[deletedNetworkSidecarEnd]string{
		deletedNetworkSidecarRetained:  deletedNetworkKeepRetention,
		deletedNetworkSidecarFinancial: deletedNetworkKeepFinancial,
		deletedNetworkSidecarOwed:      deletedNetworkKeepOwed,
	} {
		for _, table := range deletedNetworkSidecarTableNames(end) {
			reasons[table] = reason
		}
	}
	return reasons
}

// The tables whose few rows of a client go with it in its transaction: main's, and the client's owner row (§7.7).
func deletedClientTableNames() []string {
	tables := append([]string{}, deletedClientTables...)
	if server.SidecarMg0Linked() {
		tables = append(tables, "network_client_owner")
	}
	return tables
}

// The tables of the cleanup's own rows that §2.8 lists (api-11), which a live preservation hold of the network keeps:
// its API keys, and its auth codes with their roles. Its clients (api-4), their connections and locations (connect-3)
// and its devices wait with them.
var deletedNetworkHeldTables = map[string]bool{
	"account_api_key": true,
	"auth_code":       true,
	"auth_code_role":  true,
}
