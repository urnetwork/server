package model

// Where the sidecar's rows of a deleted account go (network_deletion_cleanup.go; sidecar DESIGN.md §2.8, whose rows
// publish each table's ttl). The deletion's own transaction deletes most of them (RemoveNetworkWithRemovals), a client's
// go with the client, and the rest end by retentions of their own. A line counts while the binary links the migration
// group that makes its table, so a binary without the group names no table it does not have.
//
// The rows §2.8 sends with their network that no older step deleted go in the deletion's own transaction where each
// group is linked (QD-1621):
//
//	custom hosts    each domain's through DnsRemoveDomainCustomHostsInTx before the domain's row, so the custom-host
//	                map's version moves and tlsedge drops their routes (dns-1: "withdrawn at once when their network
//	                is deleted"), from removeNetworkTeamInTx (removeDeletedNetworkDomainRowsInTx)
//	ACME accounts   each with its domain (cert-1), there and at a domain's removal and daily drop
//	                (removeNetworkDomainTlsAccountInTx), and any left of the network after its mail's rows
//	                (removeDeletedNetworkSidecarRowsInTx)
//	compute rows    the terms, auto-renew rows, an operator's hold and the direct-call mismatches
//	                (compute-1, compute-2, compute-3, compute-6), through sidecar/model's ComputeDeleteNetworkInTx after
//	                the account's closure, the removal's step before this transaction; an account not closed fails the
//	                deletion for a retry
//	MCP enclave     the row that names the network's one MCP enclave (compute-4). The enclave itself goes by
//	                compute_enclave, which the compute block's upkeep reads, never by this row
//
// A live hold copies each first: its tables are deletedNetworkSidecarHoldTables, which the deletion's copy at its start
// takes with main's (copyHeldNetworkRowsBeforeRemovalInTx). The closed compute account, its lifetime totals and its
// pruned sums stay until compute_rollup_day removes the last day and no operation awaits settlement or booking.
// A held network keeps even its day rows (QD-1700).

import (
	"context"
	"slices"
	"strings"

	operator "github.com/urnetwork/operator-core"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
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
	// §2.8 deletes these rows with the network once the closure can cancel their subscriptions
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
	{table: "sidecar_let_in", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "sidecar_enclave_let_in", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "sidecar_presence_key", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	{table: "network_sidecar_limit", linked: server.SidecarMg1Linked, end: deletedNetworkSidecarGone},
	// A support pause cascades with its network, after a live hold has copied it.
	{table: "feedback_pause", linked: server.SidecarFeedbackTriageLinked, end: deletedNetworkSidecarGone},
	{table: "network_acl_head", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_config_handback", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_log_hosted", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_log_arrival", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_storage_move", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_quota_state", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_billed_region", linked: server.SidecarMg2Linked, end: deletedNetworkSidecarGone},
	{table: "network_plan_end", linked: server.SidecarPlanEndLinked, end: deletedNetworkSidecarGone},
	{table: "network_plan_end_deletion", linked: server.SidecarPlanEndNoticeLinked, end: deletedNetworkSidecarGone},
	{table: "network_plan_end_notice", linked: server.SidecarPlanEndNoticeLinked, end: deletedNetworkSidecarGone},
	{table: "network_checkout_unpaid", linked: server.SidecarPlanEndNoticeLinked, end: deletedNetworkSidecarGone},
	{table: "network_name_binding", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarGone},
	{table: "network_acl_share", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_bridge_share", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	// what each network signed of a share, and the devices it named, cascade with the share's row
	{table: "network_bridge_share_statement", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_bridge_share_device", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_team", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_member", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_invite", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_invite_join", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_idp", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_idp_key", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_idp_identity", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_domain", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_oauth_client", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_scim_change", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_directory_group", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_directory_group_member", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "network_audit_webhook", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "team_subscription", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "team_seat", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "team_seat_grant", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "team_seat_change", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarGone},
	{table: "mail_network", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarGone},
	{table: "mail_network_off", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarGone},
	{table: "mail_direct_mx", linked: server.SidecarMg7Linked, end: deletedNetworkSidecarGone},
	{table: "mail_dns_check", linked: server.SidecarMailDnsLinked, end: deletedNetworkSidecarGone},
	// a check's history cascades with it, after a live hold has copied it
	{table: "mail_dns_observation", linked: server.SidecarMailObservationLinked, end: deletedNetworkSidecarGone},
	{table: "smtp_dmarc_source", linked: server.SidecarMailDnsLinked, end: deletedNetworkSidecarGone},
	{table: "network_dns_zone", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	{table: "network_dns_record", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	{table: "network_dns_burned_label", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	// QD-1621 (the file header): "withdrawn at once when their network is deleted" (dns-1), "the account row with its
	// domain" (cert-1), and "deleted with the network" or "while set" (compute-1, compute-2, compute-3, compute-6)
	{table: "network_dns_custom_host", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	{table: "network_tls_account", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarGone},
	{table: "compute_terms", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_auto_renew", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_other_plan", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_abuse_hold", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_credit_closed", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_overrun_question", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_direct_mismatch", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarGone},
	{table: "compute_mcp_enclave", linked: server.SidecarMgC3Linked, end: deletedNetworkSidecarGone},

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
	// 13 months after it ends, and the mail's for good (api-2; network_names_model.go)
	{table: "network_name_history", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarRetained},
	{table: "network_name_mail", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarRetained},
	// a week past the hold that the deletion itself puts on the name, 24 hours or 90 days (api-2, Q-NAME-30): the row
	// keeps the name from everybody, and names the network that let it go
	{table: "network_name_reclaim", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarRetained},
	// 13 months after the case closes, or the claim ends (api-14)
	{table: "network_name_claim", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarRetained},
	{table: "network_name_case", linked: server.NetworkNamesLinked, end: deletedNetworkSidecarRetained},
	// 7 days (dns-1)
	{table: "dns_zone_journal", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 24 hours, and 13 months (tls-3)
	{table: "tls_connection_record", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	{table: "tls_connection_day", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// until lifted or its until time (tls-4)
	{table: "network_tls_suspension", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 90 days after the last sign-in (tls-5)
	{table: "network_tls_sign_in", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
	// 30 days past the grant's expiry or revocation (tls-5)
	{table: "network_tls_charge_grant", linked: server.SidecarMg5Linked, end: deletedNetworkSidecarRetained},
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
	// The closed account refuses late credits and books late settlements. Its totals reconcile until the last day
	// and last unbooked operation are gone, then the rollup removes all three in its prune transaction (QD-1700).
	{table: "compute_account", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_charge_total", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_charge_pruned", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_dispute", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_budget_raise", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	{table: "compute_search_flag", linked: server.SidecarMgC2Linked, end: deletedNetworkSidecarRetained},
	// the enclave's life and 90 days (compute-4): the compute block's upkeep (computeservice's enclave_upkeep.go) removes
	// each enclave of a network whose compute account is closed, its room with it, within minutes of the deletion, and
	// deletes an enclave's rows and events 90 days after its removal
	{table: "compute_enclave", linked: server.SidecarMgC3Linked, end: deletedNetworkSidecarRetained},
	// a reserve 400 days (compute-4 as entry 23 of DESIGN-SECOND-PASS.md amends it, §48.17): an enclave's months and a
	// network's storage retention, each with what it drew and returned; the closure returns what an open one has yet to
	// pay for to the balance it refunds from (§9.12), and the reserve's prune at 400 days is its tracks' to build
	// (tier-storage-retention-reserve, tier-month-reserve-shapes)
	{table: "compute_reserve", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarRetained},
	// the cleanup's first step, with their events, files and logs (support-1, network_deletion_cleanup_support.go)
	{table: "feedback_entry", linked: server.SidecarFeedbackTriageLinked, end: deletedNetworkSidecarGone},

	// 13 months, and 7 years (api-13, compute-2)
	{table: "stripe_meter_report", linked: server.SidecarMg6Linked, end: deletedNetworkSidecarFinancial},
	{table: "compute_lot", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarFinancial},
	{table: "compute_promo_redemption", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarFinancial},

	// "while set" (compute-6 as entry 23 of DESIGN-SECOND-PASS.md amends it, §48.17): a network's compute tier and its
	// pay as you go go with it once the closure (§9.12) cancels the tier's Stripe or store subscription and pay as you
	// go's metered one, which their tracks build (tier-plans-pro-grant, tier-paygo-team); until then a deleted
	// network's rows stay, so a subscription still live keeps the reference that cancels it, and they are owed
	{table: "compute_tier", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_paygo", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_paygo_setup", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
	{table: "compute_paygo_usage", linked: server.SidecarMgC1Linked, end: deletedNetworkSidecarOwed},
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

// The tables whose rows of a deleted network QD-1621's steps delete, as a live hold copies them first
// (copyHeldNetworkRowsBeforeRemovalInTx takes them with main's at the deletion's start; DESIGN §21.9: a held network's
// deletion copies the in-scope rows it deletes, server rows covered at the network whatever the hold's scope). Every
// column of each but compute_auto_renew's store_ref and compute_other_plan's market_ref
// (sidecarmodel.ComputeDeleteNetworkTables): none holds a credential, and an ACME account's key is never the server's (cert-1).
func deletedNetworkSidecarHoldTables() []*holdDeletionTable {
	customHostColumns := []string{
		"host", "root", "network_id", "owner", "state", "caa_mode", "effective_caa_chain_ok", "map_version",
		"ready_time", "create_time",
	}
	if server.SidecarMailPolicyLinked() {
		// the mail servers that a policy host's published policy named, and when the policy was withdrawn (QD-2239)
		customHostColumns = append(customHostColumns, "mail_policy_mx", "mail_policy_departure")
	}
	tables := []*holdDeletionTable{
		{
			table:     "mail_dns_check",
			keyColumn: "network_id",
			columns: []string{
				"network_id", "domain", "owner", "rrtype", "kind", "state", "reason", "want", "have",
				"first_fail_time", "last_check_time", "last_pass_time", "fail_count", "fixed_time", "fixed_by",
				"grace_until", "cache_seconds", "depart_time", "repair_kind", "repair_pass",
			},
			linked: server.SidecarMailDnsLinked,
		},
		{
			table:     "mail_dns_observation",
			keyColumn: "network_id",
			columns:   []string{"network_id", "domain", "owner", "rrtype", "checked_at", "result"},
			linked:    server.SidecarMailObservationLinked,
		},
		{
			table:     "smtp_dmarc_source",
			keyColumn: "network_id",
			columns: []string{
				"network_id", "domain", "day", "reporter", "source_prefix",
				"dmarc_pass", "dkim_pass", "spf_pass", "override_reason", "message_count",
			},
			linked: server.SidecarMailDnsLinked,
		},
		{
			table:     "feedback_pause",
			keyColumn: "network_id",
			columns:   []string{"network_id", "agent", "author", "create_time"},
			linked:    server.SidecarFeedbackTriageLinked,
		},
		{
			table:     "network_dns_custom_host",
			keyColumn: "network_id",
			columns:   customHostColumns,
			linked:    server.SidecarMg5Linked,
		},
		{
			table:     "network_tls_account",
			keyColumn: "network_id",
			columns: []string{
				"network_id", "domain", "ca", "account_uri", "key_seq", "key_thumbprint", "key_repo_id",
				"next_key_thumbprint", "next_key_repo_id", "lock_seq", "lock_sidecar_id", "lock_cert_id", "lock_purpose",
				"lock_until", "hold_new_until", "hold_all_until", "orderer_seen", "create_time",
			},
			linked: server.SidecarMg5Linked,
		},
	}
	for _, table := range sidecarmodel.ComputeDeleteNetworkTables() {
		tables = append(tables, &holdDeletionTable{
			table:     table.Table,
			keyColumn: "network_id",
			columns:   slices.Clone(table.HoldColumns),
			linked:    server.SidecarMgC1Linked,
		})
	}
	tables = append(tables, &holdDeletionTable{
		table:     "compute_mcp_enclave",
		keyColumn: "network_id",
		columns: []string{
			"network_id", "enclave_id", "incarnation", "sidecar_id", "agent_only", "idle_stopped", "successor_enclave_id",
			"successor_sidecar_id", "birth_key", "last_session_time", "create_time", "predecessor_enclave_id", "predecessor_incarnation",
		},
		linked: server.SidecarMgC3Linked,
	})
	return tables
}

// A deleted network's domains' rows that go with them, in its deletion's transaction before the domain rows
// (removeNetworkTeamInTx; QD-1621): each domain's custom hosts through DnsRemoveDomainCustomHostsInTx, so the
// custom-host map's version moves and tlsedge drops their routes at the next version (§2.8 dns-1; §12.5), the
// domain's custom certificate rows moving with them (DESIGN-DETAILS 17.2.12), then the domain's ACME account row
// (cert-1); last, any custom host of the network that no domain row stands for, so none outlives it.
//
// The order a domain's removal and §12.6's write path take: the domain rows locked first, as a domain's removal takes
// its row first; then the network's label lock and its zones', before the dns_root row the map's raise takes, as every
// zone write takes them. The zone withdrawal after (DnsWithdrawNetworkInTx) takes those locks again without a wait. A
// no-op while the binary does not link what custom hosts read.
func removeDeletedNetworkDomainRowsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	if !dnsCustomHostLinked() {
		return
	}
	domains := []string{}
	result, err := tx.Query(
		ctx,
		`SELECT domain FROM network_domain WHERE network_id = $1 ORDER BY domain FOR UPDATE`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var domain string
			server.Raise(result.Scan(&domain))
			domains = append(domains, domain)
		}
	})
	lockDnsLabelInTx(ctx, tx, networkId)
	roots := getNetworkDnsRootsInTx(ctx, tx, networkId)
	slices.Sort(roots)
	for _, root := range roots {
		lockDnsZoneInTx(ctx, tx, root, networkId)
	}
	for _, domain := range domains {
		DnsRemoveDomainCustomHostsInTx(ctx, tx, networkId, domain)
		removeNetworkDomainTlsAccountInTx(ctx, tx, networkId, domain)
	}
	hosts := []string{}
	for _, row := range getDnsCustomHostRowsInTx(ctx, tx, `network_id = $1`, networkId) {
		hosts = append(hosts, row.Host)
	}
	for _, host := range hosts {
		DnsRemoveCustomHostInTx(ctx, tx, networkId, host)
	}
}

// Deletes the network's ACME account row for domain in the caller's transaction (cert-1: "the account row with its
// domain"; QD-1621), and answers whether one went: a domain's removal and its daily drop (network_domain_model.go)
// and the network's deletion call it after the domain's custom hosts went (DnsRemoveDomainCustomHostsInTx), whose
// move of the domain's certificate rows frees a lock that names one of them. The account key was never a row of the
// server's: it stays in its secret repo (DESIGN-DETAILS 17.2.3). A no-op while the binary does not link MG5.
func removeNetworkDomainTlsAccountInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string) bool {
	if !server.SidecarMg5Linked() {
		return false
	}
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM network_tls_account WHERE network_id = $1 AND domain = $2`,
		networkId,
		domain,
	))
	return tag.RowsAffected() != 0
}

// The rows §2.8 sends with a deleted network that no other step of its deletion deletes (QD-1621), in its
// transaction, after its team's and mail's rows and before its zones' withdrawal:
//
//   - every ACME account row of the network left (cert-1), each domain's having gone with its domain
//     (removeDeletedNetworkDomainRowsInTx): one a domain's removal left before QD-1621, or one of a binary that does
//     not link what custom hosts read
//   - its compute rows (compute-1, compute-2, compute-3, compute-6) through sidecar/model's ComputeDeleteNetworkInTx,
//     in this transaction, after the removal's closure step closed its account (controller's ComputeCloseNetwork).
//     An account not closed raises sidecarmodel.ErrComputeNetworkOpen, which fails the deletion with nothing deleted:
//     the account deletion's retry closes it first, and `bringyourctl network remove`, which runs no closure, is
//     refused for a network with an open account, as for an active store renewal
//   - the row of its MCP enclave (compute-4), whose enclave the compute block's upkeep removes with the others
//
// A live hold's copy of them was written at the deletion's start (deletedNetworkSidecarHoldTables).
func removeDeletedNetworkSidecarRowsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	if server.SidecarMailDnsLinked() {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_dns_check WHERE network_id = $1`, networkId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM smtp_dmarc_source WHERE network_id = $1`, networkId))
	}
	if server.SidecarMg5Linked() {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_tls_account WHERE network_id = $1`, networkId))
	}
	if server.SidecarMgC1Linked() {
		_, err := sidecarmodel.ComputeDeleteNetworkInTx(operator.GlobalEnv(), ctx, core.DbTxOf(tx), networkId)
		server.Raise(err)
	}
	if server.SidecarMgC3Linked() {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_mcp_enclave WHERE network_id = $1`, networkId))
	}
}
