package model

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// TestEveryRetentionSweepHonorsHolds's table (ABUSE-M5-16; §21.9, R-ABUSE-5): every retention sweep and partition
// drop the server runs, each with §2.8's row it deletes from and how it honors §21.9's holds, why the row is outside
// a hold's reach, or which task owes its hold clause. A new sweep, a new retention label or a new partition family
// with no line fails the test, so no sweep of a listed row lands unread by a hold.

// How a sweep stands with holds.
type retentionSweepHoldHow string

const (
	// it reads holds before it deletes: HeldNetworkIds, the live part 0s in its SQL, AbuseHoldCopyPending, or
	// sidecar.HoldSet on evs's and gkm's side
	retentionSweepHonors retentionSweepHoldHow = "honors"
	// the row is outside a hold's reach, and detail says why
	retentionSweepOutside retentionSweepHoldHow = "outside"
	// the row is in reach and the sweep does not read holds yet: detail names the task that owes the clause
	retentionSweepGap retentionSweepHoldHow = "gap"
)

// One line of the table.
type retentionSweepHoldLine struct {
	// a retention label (retentionTables), a partition family's name, or an engine's pass
	sweep string
	// §2.8's row it deletes from, "" for a table no row lists
	row    string
	how    retentionSweepHoldHow
	detail string
}

var retentionSweepHoldLines = []retentionSweepHoldLine{
	// api-14, this task's pass
	{sweep: RetentionTableAbuseCase, row: "api-14", how: retentionSweepHonors, detail: "RemoveExpiredAbuseRows skips a case of a network HeldNetworkIds names"},
	{sweep: RetentionTableAbuseAction, row: "api-14", how: retentionSweepHonors, detail: "goes only with its case, which a hold keeps"},
	{sweep: RetentionTableAbuseAppeal, row: "api-14", how: retentionSweepHonors, detail: "goes only with its case, which a hold keeps"},
	{sweep: RetentionTableLegalRequest, row: "api-14", how: retentionSweepHonors, detail: "RemoveExpiredAbuseRows skips a request naming a held network"},
	{sweep: RetentionTableAbuseAccessLog, row: "api-14", how: retentionSweepHonors, detail: "RemoveExpiredAbuseRows skips a row naming a held network's case"},
	{sweep: "abuse_legal_hold", row: "api-14", how: retentionSweepHonors, detail: "a hold goes at its own deadline (AbuseHoldPass), its copied rows with it or to a later hold"},

	// the edges' rows
	{sweep: RetentionTableMailDnsCheck, row: "dns-1", how: retentionSweepHonors, detail: "removeDepartedMailDomains skips networks with a live part 0 and rechecks under the domain lock"},
	{sweep: RetentionTableMailDnsObservation, row: "dns-1", how: retentionSweepHonors, detail: "removeOldObservations and removeDepartedObservations skip networks with a live part 0"},
	{sweep: RetentionTableTlsConnectionDay, row: "tls-3", how: retentionSweepHonors, detail: "removeExpiredTlsConnectionDaysSql skips a network with a live part 0"},
	{sweep: "tls_connection_record", row: "tls-3", how: retentionSweepHonors, detail: "its hourly drop waits on AbuseHoldCopyPending until each hold has copied"},
	{sweep: RetentionTableTlsSignIn, row: "tls-5", how: retentionSweepHonors, detail: "removeExpiredTlsSignInsSql skips a network with a live part 0"},
	{sweep: RetentionTableTlsChargeGrant, row: "tls-5", how: retentionSweepHonors, detail: "removeExpiredTlsChargeGrantsSql skips a grant whose visitor's or endpoint's network has a live part 0"},
	{sweep: "mail_connection_record", row: "mx-2", how: retentionSweepHonors, detail: "its hourly drop keeps a held hour while the hold lives, no copy being registered until ABUSE-M7-01"},
	{sweep: "smtp_send", row: "smtp-3", how: retentionSweepHonors, detail: "its daily drop waits on AbuseHoldCopyPending until each hold has copied (ABUSE-M9-01's registration)"},
	{sweep: RetentionTableMailHostKey, row: "mx-3", how: retentionSweepHonors, detail: "removeRetiredMailHostKeysSql skips a network with a live part 0"},
	{sweep: RetentionTableSmtpComplaint, row: "smtp-5", how: retentionSweepHonors, detail: "removeExpiredSmtpComplaintsSql and the sealed copies' clearing skip a network with a live part 0"},
	{sweep: RetentionTableSmtpDmarcDaily, row: "smtp-5", how: retentionSweepHonors, detail: "removeExpiredSmtpDmarcDaysSql skips a network with a live part 0"},
	{sweep: RetentionTableSmtpDmarcSource, row: "smtp-5", how: retentionSweepHonors, detail: "removeExpiredDmarcSourcesSql skips a network with a live part 0"},
	{sweep: RetentionTableSmtpHalt, row: "smtp-4", how: retentionSweepHonors, detail: "removeExpiredSmtpHaltsSql skips a network with a live part 0"},
	{sweep: RetentionTableSmtpDkimKey, row: "smtp-6", how: retentionSweepHonors, detail: "removeExpiredSmtpDkimKeysSql skips a network with a live part 0"},

	{sweep: "deleted network cleanup", row: "api-4", how: retentionSweepHonors, detail: "RemoveDeletedNetworkData and RemoveDeletedNetworksRows leave a network HeldNetworkIds names its clients, with what is keyed by them, its devices, API keys and auth codes"},

	{sweep: "contract", row: "connect-1", how: retentionSweepHonors, detail: "the horizon and due-contract reapers and weekly drops wait for the placement copies of both clients' contract rows"},
	{sweep: "close_evidence", row: "connect-1", how: retentionSweepHonors, detail: "the evidence reaper and its weekly drops wait for unfinished placement copies"},

	// §7's and §8's sidecar rows, whose sweeps predate holds
	{sweep: RetentionTableNetworkAdminEvent, row: "api-8", how: retentionSweepGap, detail: "TEAM-M1-09's sweep deletes past 400 days whatever holds stand; its SQL owes a HeldNetworkIds clause"},
	{sweep: RetentionTableNetworkAuthKey, row: "api-11", how: retentionSweepGap, detail: "the expired-key sweep owes a HeldNetworkIds clause (TEAM)"},
	{sweep: RetentionTableAccountApiKey, row: "api-11", how: retentionSweepGap, detail: "the expired-key sweep owes a HeldNetworkIds clause (TEAM)"},
	{sweep: RetentionTableNetworkAclAck, row: "api-15", how: retentionSweepGap, detail: "the 7-day ack sweep owes a HeldNetworkIds clause (ACL)"},
	{sweep: RetentionTableNetworkAclShare, row: "api-9", how: retentionSweepGap, detail: "the invite-window sweep owes a HeldNetworkIds clause (ACL)"},
	{sweep: RetentionTableNetworkNameReclaim, row: "api-2", how: retentionSweepGap, detail: "the name tombstone sweep owes a HeldNetworkIds clause (TEAM)"},

	// evs and gkm, on their own side
	{sweep: "evs GC, purge, drops and shred phase 5", row: "evs-*", how: retentionSweepHonors, detail: "sidecar.HoldSet before every delete (EVSB-M2-11, EVS1-M2-19, EVS2's drop jobs)"},
	{sweep: "gkm reconciler", row: "gkm-*", how: retentionSweepHonors, detail: "sidecar.HoldSet (KEYS-M2-16)"},
	{sweep: "evs request log", row: "evs-7", how: retentionSweepOutside, detail: "a hold does not reach evs-7's logs, which go at 7 d (QD-133)"},
	{sweep: "ops request logs", row: "ops-1", how: retentionSweepOutside, detail: "a hold does not reach ops-1's logs, which go at 7 d (QD-133)"},
	{sweep: "finished_task", row: "api-14", how: retentionSweepOutside, detail: "a hold pass's task rows go 24 h after the pass runs, 7 d while its post retries (api-14, owner decision 206)"},

	// tables no §2.8 row lists: holds reach §2.8's rows
	{sweep: RetentionTableNetworkStorageMove, how: retentionSweepOutside, detail: "no §2.8 row: a finished move's last progress, counts alone"},
	{sweep: RetentionTableNetworkUserActionAttempt, how: retentionSweepOutside, detail: "no §2.8 row: a legacy rate limit's attempts"},
	{sweep: RetentionTableNetworkCreateAttempt, how: retentionSweepOutside, detail: "no §2.8 row: a legacy rate limit's attempts"},
	{sweep: RetentionTableUserAuthReset, how: retentionSweepOutside, detail: "no §2.8 row: a legacy password reset's codes"},
	{sweep: RetentionTableDeviceAddHistory, how: retentionSweepOutside, detail: "no §2.8 row: a legacy rate limit's history"},
	{sweep: RetentionTableProviderBlackholeCheck, how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: RetentionTableProviderBandwidthQuota, how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: RetentionTableNetworkExtenderReleaseRequest, how: retentionSweepOutside, detail: "no §2.8 row: the extender tier's ledger"},
	{sweep: RetentionTableNetworkExtenderRelease, how: retentionSweepOutside, detail: "no §2.8 row: the extender tier's ledger"},
	{sweep: RetentionTableNetworkExtenderBlockReport, how: retentionSweepOutside, detail: "no §2.8 row: the extender tier's ledger"},

	// QD-2097. Existing stores without a listed §2.8 row. Preserve the
	// independent census cutoff and the six in-scope gaps above.
	{sweep: RetentionTableNetworkExtenderReleaseCountry, how: retentionSweepOutside, detail: "The extender ledger's per-country release counts name no client."},
	{sweep: RetentionTableNetworkExtenderBlockCountry, how: retentionSweepOutside, detail: "The extender ledger's per-country block counts name no client."},
	{sweep: RetentionTableNetworkExtenderActivation, how: retentionSweepOutside, detail: "The extender directory ages activation history after its retention window and any pending capture-the-flag census."},
	{sweep: RetentionTableNetworkExtenderAddress, how: retentionSweepOutside, detail: "The extender directory ages out inactive address history."},
	{sweep: RetentionTableNetworkExtenderPublish, how: retentionSweepOutside, detail: "The extender directory ages out its publication and revocation queue records."},
	{sweep: RetentionTableFeedbackLogUpload, how: retentionSweepOutside, detail: "The legacy log upload metadata expires with the uploaded file after seven days. Support entries have their own store."},
	{sweep: RetentionTableHttpIdempotencyRecord, how: retentionSweepOutside, detail: "The HTTP replay store drops expired claims and answers after their retry window."},
	{sweep: RetentionTableProxyClientOpenVpnProfile, how: retentionSweepOutside, detail: "The hosted proxy removes replaced OpenVPN profiles past expiry. The client's hosted mark lives in proxy_device_config."},
	{sweep: RetentionTableProxyClientWgPeer, how: retentionSweepOutside, detail: "The hosted proxy removes replaced WireGuard peers past expiry. The client's hosted mark lives in proxy_device_config."},

	// owner decision 1140: the Services form's requests, 12 months
	{sweep: RetentionTableServicesLead, how: retentionSweepOutside, detail: "no §2.8 row: a public form's requests, which name no network, so no hold names them"},
	{sweep: RetentionTableServicesInquiry, how: retentionSweepOutside, detail: "no §2.8 row: a public form's requests, which name no network, so no hold names them"},

	{sweep: RetentionTableMissingCommandTally, row: "api-19", how: retentionSweepOutside, detail: "owner decision CO-235 keeps command names and counts alone, which name no network, so no hold names them"},

	{sweep: RetentionTableStClientKeyHistory, how: retentionSweepOutside, detail: "no §2.8 row: gone clients' signed key history"},
	{sweep: RetentionTableStClientKeyHead, how: retentionSweepOutside, detail: "no §2.8 row: gone clients' signed key history"},
	{sweep: RetentionTableStClientKeyGone, how: retentionSweepOutside, detail: "no §2.8 row: gone clients' signed key history"},
	{sweep: "provider_work_session_event", how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: "st_provider_usage_archive", how: retentionSweepOutside, detail: "no §2.8 row: provider usage"},
	{sweep: "client_reliability", how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: "provider_egress_health_history", how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: "provider_egress_country_trial_tally", how: retentionSweepOutside, detail: "no §2.8 row: provider measurement, a week of a provider's test loads of trial sites by day, no person's traffic"},
	{sweep: "network_ping", how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: RetentionTableProviderWorkSessionHead, how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: RetentionTableNetworkClientLocationReliability, how: retentionSweepOutside, detail: "no §2.8 row: provider measurement"},
	{sweep: RetentionTableAuditDeviceState, how: retentionSweepOutside, detail: "no §2.8 row: the public device counts' online state"},
	{sweep: "audit_device_event", how: retentionSweepOutside, detail: "no §2.8 row: the public device counts' events"},
	{sweep: RetentionTableContractOriginLinger, how: retentionSweepOutside, detail: "no §2.8 row: an access path to a contract closed before its deadline, gone at that deadline; the contract's own row is connect-1's, above"},
	{sweep: "transfer_debit_journal", how: retentionSweepOutside, detail: "no §2.8 row: a contract's debits until the settlement worker applies and deletes them, seconds later; only an empty day drops"},
}

// The sweeps the table has no line for, and the lines that say nothing.
func retentionSweepHoldViolations(sweeps []string, lines []retentionSweepHoldLine) []string {
	violations := []string{}
	lineSweeps := map[string]bool{}
	for _, line := range lines {
		lineSweeps[line.sweep] = true
		if strings.TrimSpace(line.detail) == "" {
			violations = append(violations, fmt.Sprintf("%s's line says nothing", line.sweep))
		}
		switch line.how {
		case retentionSweepHonors, retentionSweepOutside, retentionSweepGap:
		default:
			violations = append(violations, fmt.Sprintf("%s's line has no standing", line.sweep))
		}
	}
	for _, sweep := range sweeps {
		if !lineSweeps[sweep] {
			violations = append(violations, fmt.Sprintf("%s has no line", sweep))
		}
	}
	slices.Sort(violations)
	return violations
}

// Every sweep this binary runs: each retention label, and each registered partition family.
func retentionSweepsOfThisBinary() []string {
	sweeps := slices.Clone(retentionTables)
	for _, family := range server.PartitionFamilies() {
		sweeps = append(sweeps, family.Name)
	}
	return sweeps
}

// Every sweep of the server has a line saying how it honors holds, why its row is outside their reach, or who owes
// its clause; a fixture sweep with no line fails; and the sweeps that say they read holds in their SQL do.
func TestEveryRetentionSweepHonorsHolds(t *testing.T) {
	if violations := retentionSweepHoldViolations(retentionSweepsOfThisBinary(), retentionSweepHoldLines); 0 < len(violations) {
		t.Fatalf("sweeps the hold table does not answer for:\n%s", strings.Join(violations, "\n"))
	}
	fixture := append(retentionSweepsOfThisBinary(), "fixture_sweep_of_a_listed_row")
	if violations := retentionSweepHoldViolations(fixture, retentionSweepHoldLines); !slices.Equal(violations, []string{"fixture_sweep_of_a_listed_row has no line"}) {
		t.Fatalf("the fixture sweep: %v", violations)
	}
	silent := append(slices.Clone(retentionSweepHoldLines), retentionSweepHoldLine{sweep: "quiet", how: retentionSweepHonors})
	if violations := retentionSweepHoldViolations(nil, silent); !slices.Equal(violations, []string{"quiet's line says nothing"}) {
		t.Fatalf("a line with no detail: %v", violations)
	}

	// what the honoring SQL sweeps say they read
	// The mail DNS queries use smtpRetentionNotHeld inline. TestMailDnsDepartureOwnership
	// and TestMailDnsObservationRetention exercise them on the linked schema.
	for name, sql := range map[string]string{
		RetentionTableTlsConnectionDay: removeExpiredTlsConnectionDaysSql,
		RetentionTableTlsSignIn:        removeExpiredTlsSignInsSql,
		RetentionTableTlsChargeGrant:   removeExpiredTlsChargeGrantsSql,
		RetentionTableMailHostKey:      removeRetiredMailHostKeysSql,
		RetentionTableSmtpComplaint:    removeExpiredSmtpComplaintsSql,
		RetentionTableSmtpDmarcDaily:   removeExpiredSmtpDmarcDaysSql,
		RetentionTableSmtpDmarcSource:  removeExpiredDmarcSourcesSql,
		RetentionTableSmtpHalt:         removeExpiredSmtpHaltsSql,
		RetentionTableSmtpDkimKey:      removeExpiredSmtpDkimKeysSql,
		"smtp_complaint sealed copies": clearExpiredSmtpSealedReportsSql,
		RetentionTableAbuseCase:        removeExpiredAbuseCasesSql,
		RetentionTableLegalRequest:     removeExpiredLegalRequestsSql,
		RetentionTableAbuseAccessLog:   removeExpiredAbuseAccessLogSql,
	} {
		if !strings.Contains(sql, "abuse_legal_hold") && !strings.Contains(sql, "$2") {
			t.Errorf("%s's sql reads no hold", name)
		}
	}
	for _, table := range []string{"tls_connection_record", "smtp_send"} {
		if !HoldCopyRegistered(table) {
			t.Errorf("%s honors holds by its copy, which is not registered", table)
		}
	}
	// the outside lines name their reason in the design, or say no row lists the table
	for _, line := range retentionSweepHoldLines {
		if line.how == retentionSweepOutside && line.row != "" && !strings.Contains(line.detail, "QD-") && !strings.Contains(line.detail, "owner decision") {
			t.Errorf("%s is outside holds with no decision named", line.sweep)
		}
	}
}
