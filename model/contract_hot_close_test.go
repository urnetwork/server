package model

import (
	"regexp"
	"strings"
	"testing"
)

// Every side statement reads its side table where its previous statement read
// the index a close blocks HOT on, and keeps nothing of that access path: no
// side statement scans transfer_contract by an outcome, open, dispute or close
// time condition outside a primary key lookup. Each renders for every option
// it has.
func TestContractHotCloseSideStatementsReadTheSideTables(t *testing.T) {
	type pair struct {
		name     string
		previous string
		side     string
		table    string
	}
	pairs := []pair{
		{"force-close open page", forceCloseOpenContractPageSql, forceCloseOpenContractPageSideSql, "contract_open_set"},
		{"force-close disputed page", forceCloseDisputedContractPageSql, forceCloseDisputedContractPageSideSql, "contract_open_set"},
		{"open contract statistics", openContractStatsSql, openContractStatsSideSql, "contract_open_set"},
		{"payer open bytes", openTransferByteCountSql, openTransferByteCountSideSql, "contract_open_set"},
		{"payer due contracts", payerDueContractsSql, payerDueContractsSideSql, "contract_open_set"},
		{"degradation close count", contractDegradationCloseCountSql, contractDegradationCloseCountSideSql, "contract_close_set"},
		{"provider list transfer bytes", providerStatsTransferBytesSQL, providerStatsTransferBytesSideSql, "contract_close_set"},
		{"overview transfer bytes", providerStatsOverviewTransferBytesSQL, providerStatsOverviewTransferBytesSideSql, "contract_close_set"},
		{"one provider's transfer bytes", providerStatsClientTransferBytesSql, providerStatsClientTransferBytesSideSql, "contract_close_set"},
		{"one provider's served clients", providerStatsClientDetailsSql, providerStatsClientDetailsSideSql, "contract_close_set"},
		{"companion origin exists", companionOriginExistsSql, companionOriginExistsSideSql, "contract_open_set"},
		{"plain companion origin", companionPlainOriginSql, companionPlainOriginSideSql, "contract_open_set"},
		{"chained companion origin", companionChainedOriginSql, companionChainedOriginSideSql, "contract_open_set"},
		{"zero escrow plain origin", zeroEscrowPlainOriginSql, zeroEscrowPlainOriginSideSql, "contract_open_set"},
		{"zero escrow chained origin", zeroEscrowChainedOriginSql, zeroEscrowChainedOriginSideSql, "contract_open_set"},
		{"open transfer escrows", openTransferEscrowsSql, openTransferEscrowsSideSql, "contract_open_set"},
		{"removed client's open contracts", removedClientOpenContractsSql, removedClientOpenContractsSideSql, "contract_open_set"},
		{"probe shard's reported contracts", proberShardReportedContractsSql, proberShardReportedContractsSideSql, "contract_open_set"},
		{"probe shard's unresolved contracts", proberShardHasUnresolvedContractsSql, proberShardHasUnresolvedContractsSideSql, "contract_open_set"},
		{"payer due summary", payerDueContractsSummarySql, payerDueContractsSummarySideSql, "contract_open_set"},
		{"payer due digest", payerDueContractsDigestSql, payerDueContractsDigestSideSql, "contract_open_set"},
		{"startup closure page", unresolvedContractExpirationPageSql, unresolvedContractExpirationPageSideSql, "contract_open_set"},
		{"synchronous closure page", synchronousContractClosurePageSql, synchronousContractClosurePageSideSql, "contract_open_set"},
		{"epoch usage", stEpochProviderUsageSql, stEpochProviderUsageSideSql, "contract_close_set"},
		{"epoch usage, a whole window", stEpochProviderUsageSql, stEpochProviderUsageWholeSideSql, "contract_close_set"},
		{"amended epoch usage", stEpochAmendedUsageSql, stEpochAmendedUsageSideSql, "contract_close_set"},
		{"amended epoch usage, a whole window", stEpochAmendedUsageSql, stEpochAmendedUsageWholeSideSql, "contract_close_set"},
		{"epoch usage bound", stEpochProviderUsageBoundSql, stEpochProviderUsageBoundSideSql, "contract_close_set"},
		{"epoch census", stEpochProviderOriginalUsageSql, stEpochProviderOriginalUsageSideSql, "contract_close_set"},
		{"zero carry evidence", providerZeroCarryEvidenceSql(), providerZeroCarryEvidenceSideSql(), "contract_close_set"},
		{"zero carry confirmation", providerZeroCarryConfirmationSql(), providerZeroCarryConfirmationSideSql(), "contract_close_set"},
	}
	for _, order := range []string{"ASC", "DESC"} {
		pairs = append(pairs, pair{"deadline scan " + order, openContractDeadlinesSql(order), openContractDeadlinesSideSql(order), "contract_open_set"})
	}
	for _, resume := range []bool{false, true} {
		pairs = append(pairs, pair{"provider transfer rollup chunk", providerTransferRollupChunkSql(resume), providerTransferRollupChunkSideSql(resume), "contract_close_set"})
		for _, terminalOnly := range []bool{false, true} {
			pairs = append(pairs, pair{"close byte sum chunk", transferCloseByteChunkSql("audit_transfer_rollup", terminalOnly, resume),
				transferCloseByteChunkSideSql("audit_transfer_rollup", terminalOnly, resume), "contract_close_set"})
		}
	}
	// the previous access paths, without comments and with whitespace
	// collapsed: a scan of transfer_contract by a condition a close changes,
	// with nothing but that condition to find its rows
	previousPaths := []string{
		"FROM transfer_contract WHERE open",
		"FROM transfer_contract WHERE dispute AND outcome IS NULL",
		"FROM transfer_contract WHERE outcome IS",
		"FROM transfer_contract WHERE payer_network_id",
		"FROM transfer_contract WHERE destination_id = ANY(provider.destination_ids) AND close_time",
		"FROM transfer_contract tc ",
		"FROM transfer_contract WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)",
		"FROM transfer_contract LEFT OUTER JOIN contract_close",
		"FROM transfer_contract WHERE dispute",
		"FROM transfer_contract WHERE close_time",
		"FROM transfer_contract WHERE outcome",
		"FROM transfer_contract AS source LEFT JOIN",
		"FROM transfer_contract AS contract WHERE contract.destination_id",
		"FROM transfer_contract AS older WHERE",
	}
	comment := regexp.MustCompile(`--[^\n]*`)
	collapse := func(statement string) string {
		return strings.Join(strings.Fields(comment.ReplaceAllString(statement, "")), " ")
	}
	for _, p := range pairs {
		if p.previous == p.side {
			t.Fatalf("%s: the side statement is the previous one", p.name)
		}
		if !strings.Contains(p.side, p.table) {
			t.Fatalf("%s: the side statement does not read %s", p.name, p.table)
		}
		if strings.Contains(p.previous, "contract_open_set") || strings.Contains(p.previous, "contract_close_set") {
			t.Fatalf("%s: the previous statement reads a side table", p.name)
		}
		previousPath := false
		for _, path := range previousPaths {
			if strings.Contains(collapse(p.side), path) {
				t.Fatalf("%s: the side statement keeps the previous access path %q", p.name, path)
			}
			previousPath = previousPath || strings.Contains(collapse(p.previous), path)
		}
		if !previousPath {
			t.Fatalf("%s: the previous statement reads none of the previous access paths", p.name)
		}
	}
}

// A previous statement that changes without its rewrite refuses to render a
// side statement that would keep the previous access path.
func TestContractHotCloseRewriteRefusesAMissingAccessPath(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a rewrite of an access path the statement lacks rendered")
		}
	}()
	contractHotCloseRewrite("SELECT 1 FROM transfer_contract WHERE open", "WHERE outcome IS NULL", "WHERE true")
}
