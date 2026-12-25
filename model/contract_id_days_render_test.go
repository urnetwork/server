package model

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The rendering contractDays.render replaced, kept to compare with: a
// replacer of the four placeholders, built on every call.
func contractDaysRenderWithReplacer(days contractDays, sql string) string {
	return strings.NewReplacer(
		contractDaysLowerSql, contractIdLiteralSql(days.lower),
		contractDaysUpperSql, contractIdLiteralSql(days.upper),
		contractDaysLowerArraySql, contractIdArraySql(days.lower),
		contractDaysUpperArraySql, contractIdArraySql(days.upper),
	).Replace(sql)
}

// Every named statement that takes contract days, as the package builds it.
func contractDaysRenderTestStatements() map[string]string {
	return map[string]string{
		"admitContractCloseReportLegacySql":        admitContractCloseReportLegacySql,
		"admitContractCloseReportLockSql":          admitContractCloseReportLockSql,
		"applyLockedContractCloseReportSql":        applyLockedContractCloseReportSql,
		"claimContractOutcomeSql":                  claimContractOutcomeSql,
		"claimRetiredContractOutcomeSql":           claimRetiredContractOutcomeSql,
		"companionContractUnexpiredAtSql":          companionContractUnexpiredAtSql,
		"companionContractUnexpiredSql":            companionContractUnexpiredSql,
		"companionOriginExistsSql":                 companionOriginExistsSql,
		"contractCloseReportOrderPriorSql":         contractCloseReportOrderPriorSql,
		"contractCloseReportPendingSql":            contractCloseReportPendingSql,
		"contractExtenderInsertCompletionClockSql": contractExtenderInsertCompletionClockSql,
		"contractExtenderGivenInsertSql":           contractExtenderGivenInsertSql,
		"contractExtenderInsertSql":                contractExtenderInsertSql,
		"contractExpirationTimeSql":                contractExpirationTimeSql,
		"contractExpiryClosesSql":                  contractExpiryClosesSql,
		"contractExpiryHeaderLockSql":              contractExpiryHeaderLockSql,
		"contractExpiryHeaderSql":                  contractExpiryHeaderSql,
		"contractExpiryRetainProofSql":             contractExpiryRetainProofSql,
		"contractParticipantExtenderSql":           contractParticipantExtenderSql,
		"contractParticipantOwnerSql":              contractParticipantOwnerSql,
		"contractParticipantStreamSql":             contractParticipantStreamSql,
		"contractSettlementClosesSql":              contractSettlementClosesSql,
		"contractSettlementRowsLockSql":            contractSettlementRowsLockSql,
		"forceCloseDeadlineOwnerSql":               forceCloseDeadlineOwnerSql,
		"forceCloseRowDeadlineOwnerSql":            forceCloseRowDeadlineOwnerSql,
		"legacyCompanionChainedOriginSql":          legacyCompanionChainedOriginSql,
		"legacyCompanionOriginExistsSql":           legacyCompanionOriginExistsSql,
		"legacyCompanionPlainOriginSql":            legacyCompanionPlainOriginSql,
		"legacyZeroEscrowChainedOriginSql":         legacyZeroEscrowChainedOriginSql,
		"legacyZeroEscrowPlainOriginSql":           legacyZeroEscrowPlainOriginSql,
		"lockContractForCloseReportOrderSql":       lockContractForCloseReportOrderSql,
		"redisAdmissionPublishedSql":               redisAdmissionPublishedSql,
		"redisReservationRecoveryStateSql":         redisReservationRecoveryStateSql,
		"removedClientOpenContractsSql":            removedClientOpenContractsSql,
		"settleContractCompletionLockSql":          settleContractCompletionLockSql,
		"settleContractHasEscrowSql":               settleContractHasEscrowSql,
		"settleContractOutcomeLockSql":             settleContractOutcomeLockSql,
		"settleEscrowBalanceIdsSql":                settleEscrowBalanceIdsSql,
		"settleEscrowContractLockSql":              settleEscrowContractLockSql,
		"settleEscrowLegacyBalanceLockSql":         settleEscrowLegacyBalanceLockSql,
		"settleEscrowModeSql":                      settleEscrowModeSql,
		"settlementEscrowReadSql":                  settlementEscrowReadSql,
		"settlementEscrowDrawOrderReadSql":         settlementEscrowDrawOrderReadSql,
		"relayedContractSql":                       relayedContractSql,
		"relayedContractBoundSql":                  relayedContractBoundSql,
		"relayedContractReportsSql":                relayedContractReportsSql,
		"relayedContractPublishedSql":              relayedContractPublishedSql,
		"settlementMetadataContractLockSql":        settlementMetadataContractLockSql,
		"settlementReservationRowsSQL":             settlementReservationRowsSQL,
		"strandedGrantPayersSql":                   strandedGrantPayersSql,
		"transferDebitSettleEscrowsSql":            transferDebitSettleEscrowsSql,
		"zeroEscrowChainedOriginSql":               zeroEscrowChainedOriginSql,
		"zeroEscrowPlainOriginSql":                 zeroEscrowPlainOriginSql,
		"unexpiredContractIdBoundSql":              `SELECT 1 FROM transfer_contract WHERE ` + unexpiredContractIdBoundSql("contract_id"),
		"contractIdDaysBoundSql":                   `SELECT 1 FROM transfer_contract WHERE ` + contractIdDaysBoundSql("transfer_contract.contract_id"),
	}
}

// Days at the borders: a day's first and last millisecond, the windows that
// cross midnight, the first day an id can name, and the last day, whose upper
// bound is the largest id.
func contractDaysRenderTestDays() []contractDays {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return []contractDays{
		contractDaysOfIds(server.ContractIdFloor(day)),
		contractDaysOfIds(contractIdMintedAtWithLowBitsSet(day.Add(24*time.Hour - time.Millisecond))),
		contractDaysOfIds(server.ContractIdFloor(day), server.ContractIdFloor(day.AddDate(0, 0, 3))),
		unexpiredContractDaysAt(day.Add(30 * time.Minute)),
		unexpiredContractDaysAt(day.Add(12 * time.Hour)),
		unexpiredContractDaysAt(day.Add(23*time.Hour + 45*time.Minute)),
		contractDaysOfIds(server.Id{}),
		contractDaysOfIds(contractIdMax),
		{lower: server.Id{}, upper: contractIdMax},
	}
}

// The placeholders keep their text, share the prefix the renderer looks for,
// and none is the prefix of another, so at most one starts at any byte.
func TestContractDaysPlaceholdersShareOnePrefix(t *testing.T) {
	placeholders := map[string]string{
		`/*contract days: lower*/`:       contractDaysLowerSql,
		`/*contract days: upper*/`:       contractDaysUpperSql,
		`/*contract days: lower array*/`: contractDaysLowerArraySql,
		`/*contract days: upper array*/`: contractDaysUpperArraySql,
	}
	for want, placeholder := range placeholders {
		if placeholder != want {
			t.Fatalf("placeholder %q changed its text to %q", want, placeholder)
		}
		if !strings.HasPrefix(placeholder, contractDaysPrefixSql) {
			t.Fatalf("placeholder %q does not start with %q", placeholder, contractDaysPrefixSql)
		}
		for _, other := range placeholders {
			if other != placeholder && strings.HasPrefix(other, placeholder) {
				t.Fatalf("placeholder %q starts %q", placeholder, other)
			}
		}
	}
}

// Every named statement renders to the replacer's text, byte for byte, at
// every border day.
func TestContractDaysRenderOfEveryStatementIsTheReplacersText(t *testing.T) {
	for name, sql := range contractDaysRenderTestStatements() {
		if !strings.Contains(sql, contractDaysPrefixSql) {
			t.Errorf("%s takes no contract days", name)
			continue
		}
		for _, days := range contractDaysRenderTestDays() {
			got := days.render(sql)
			want := contractDaysRenderWithReplacer(days, sql)
			if got != want {
				t.Fatalf("%s rendered for %s..%s:\n%s\nreplacer:\n%s", name, days.lower, days.upper, got, want)
			}
			if strings.Contains(got, contractDaysPrefixSql) {
				t.Fatalf("%s kept a placeholder: %s", name, got)
			}
		}
	}
}

// Generated text with placeholders, broken placeholders, placeholders that
// touch or overlap, and other bytes renders to the replacer's text.
func TestContractDaysRenderIsTheReplacersText(t *testing.T) {
	// a fixed seed, so a failure reproduces
	random := rand.New(rand.NewPCG(1204, 15))
	pieces := []string{
		contractDaysLowerSql,
		contractDaysUpperSql,
		contractDaysLowerArraySql,
		contractDaysUpperArraySql,
		contractDaysPrefixSql,
		contractDaysPrefixSql + "lower",
		contractDaysPrefixSql + "lower array",
		contractDaysPrefixSql + "upper arr",
		contractDaysPrefixSql + "other*/",
		"/*contract days:lower*/",
		"/*contract days: Lower*/",
		"contract days: lower*/",
		"*contract days: upper*/",
		"/*", "*/", "/", "*", " ", "\n", "$1", "'", "ARRAY[", "]",
		"contract_id >= ALL (", ") AND ",
		"é", "\x00", "\xff",
	}
	days := contractDaysRenderTestDays()
	for range 20000 {
		var sql strings.Builder
		for range random.IntN(16) {
			if random.IntN(4) == 0 {
				// a few random bytes between the pieces
				for range 1 + random.IntN(4) {
					sql.WriteByte(byte(random.IntN(256)))
				}
				continue
			}
			sql.WriteString(pieces[random.IntN(len(pieces))])
		}
		d := days[random.IntN(len(days))]
		if random.IntN(2) == 0 {
			var lower, upper server.Id
			for i := range lower {
				lower[i] = byte(random.IntN(256))
				upper[i] = byte(random.IntN(256))
			}
			d = contractDays{lower: lower, upper: upper}
		}
		got := d.render(sql.String())
		want := contractDaysRenderWithReplacer(d, sql.String())
		if got != want {
			t.Fatalf("rendered %q:\n%q\nreplacer:\n%q", sql.String(), got, want)
		}
	}
}

// Placeholders that touch: the replacer goes on after a replaced placeholder,
// so the closing `*/` of one never starts the next, and a broken one keeps its
// bytes while a whole one inside it is replaced.
func TestContractDaysRenderOfTouchingPlaceholders(t *testing.T) {
	days := contractDaysRenderTestDays()[0]
	lower := contractIdLiteralSql(days.lower)
	upperArray := contractIdArraySql(days.upper)
	cases := map[string]string{
		contractDaysLowerSql + contractDaysUpperArraySql:                lower + upperArray,
		`/*contract days: lower*/*contract days: upper*/`:               lower + `*contract days: upper*/`,
		contractDaysPrefixSql + contractDaysLowerSql:                    contractDaysPrefixSql + lower,
		`/*contract days: lower array` + contractDaysUpperArraySql:      `/*contract days: lower array` + upperArray,
		`no placeholder at all`:                                         `no placeholder at all`,
		``:                                                              ``,
		`/*contract days: upper array*/ AND /*contract days: lower*/ ;`: upperArray + ` AND ` + lower + ` ;`,
	}
	for sql, want := range cases {
		if got := days.render(sql); got != want {
			t.Fatalf("rendered %q as %q, want %q", sql, got, want)
		}
		if got := contractDaysRenderWithReplacer(days, sql); got != want {
			t.Fatalf("the replacer rendered %q as %q, want %q", sql, got, want)
		}
	}
}

// The saving: a statement renders with a few allocations, its text and the
// two ids' literals, where the replacer took several times as many. Building
// a replacer again on every call fails this.
func TestContractDaysRenderAllocatesAFractionOfTheReplacer(t *testing.T) {
	days := contractDaysRenderTestDays()[3]
	sql := companionOriginExistsSql
	var sink string
	renderAllocs := testing.AllocsPerRun(200, func() {
		sink = days.render(sql)
	})
	replacerAllocs := testing.AllocsPerRun(200, func() {
		sink = contractDaysRenderWithReplacer(days, sql)
	})
	_ = sink
	if 8 < renderAllocs || replacerAllocs < 3*renderAllocs {
		t.Fatalf("a render allocates %.1f times, the replacer %.1f", renderAllocs, replacerAllocs)
	}
}

// The same statement and days, rendered by each.
func BenchmarkContractDaysRender(b *testing.B) {
	days := contractDaysRenderTestDays()[3]
	sql := companionOriginExistsSql
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = days.render(sql)
	}
	_ = sink
}

func BenchmarkContractDaysRenderWithReplacer(b *testing.B) {
	days := contractDaysRenderTestDays()[3]
	sql := companionOriginExistsSql
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = contractDaysRenderWithReplacer(days, sql)
	}
	_ = sink
}

// One contract's statement, the most common call (renderContractIdDays).
func BenchmarkRenderContractIdDays(b *testing.B) {
	contractId := server.ContractIdFloor(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC))
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = renderContractIdDays(claimContractOutcomeSql, contractId)
	}
	_ = sink
}

func BenchmarkRenderContractIdDaysWithReplacer(b *testing.B) {
	contractId := server.ContractIdFloor(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC))
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = contractDaysRenderWithReplacer(contractDaysOfIds(contractId), claimContractOutcomeSql)
	}
	_ = sink
}
