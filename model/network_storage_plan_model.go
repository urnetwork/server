// Resolve a network's storage plan and hosted quota from its active entitlements.
package model

import (
	"context"
	"fmt"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Who stores where under entry 23 (DESIGN-SECOND-PASS.md §48.11's "Who stores where", "What changes for Team",
// "Moving to the new rules" and the retention reserve's "Where it applies" and "A fall from a paid plan"; D-TIER-11,
// D-TIER-33; Q-TIER-31, Q-TIER-32, Q-TIER-36; DESIGN.md §20.4, §20.7 and §20.9 as entry 23's Appendix D item 50 amends
// them; tier-storage-plan-rules). With the compute ledger linked (networkStoragePlanRulesLinked):
//
//	hosted   a compute plan's network (its compute_tier row in any state but ended) and a Team keep the hosted store as
//	         their current store, charged hourly on the compute balance and reserved (network_storage_charge_model.go,
//	         network_storage_reserve_model.go): no plan limit, no Team pool and no overage meter, the balance's own
//	         bound in their place (§9.11's cap and the states, the reserve's unfunded refusal, suspension's read-only).
//	         QuotaLimits answers `storage` none, so their devices read hosted
//	local    Community and Pro keep their storage on local islands under owner decision 816's rules, which until now
//	         bound Community alone: QuotaLimits answers `storage` 0, no hosted quota, so their devices read island or
//	         network and the migration bar offers the wizard for anything hosted. Pro's hosted store goes: a Pro
//	         network's hosted limit is 0 (refused at once, while limits are enforced), Community's stays none, its
//	         hosted bytes never over outside a grace (D-QUOTA-13)
//	kept     a Community or Pro network that fell from a compute plan (its compute_tier row ended) or from a Team (a
//	         Team balance that started and ended) and still holds hosted bytes keeps them hosted, charged and reserved
//	         as a compute plan's are (Q-TIER-36): no grace starts and none it had stands, so DESIGN §20.7's 90-day and
//	         30-day keeps never apply to it, and at suspension Q-TIER-22's path holds. Its devices read local, so the
//	         bar offers the wizard, and its hosted limit is none, the balance bounding it
//
// on credits is hosted or kept: any compute_tier row, or a Team balance whose window has started. The hourly sample
// reads the same rule in SQL (networkStorageOnCreditsSql). A binary that does not link the compute ledger keeps the
// rules before entry 23 (networkPlanStorageLimitByteCount): Pro and Team hosted, Community local.
//
// QD-1933 gives a local Pro network's existing hosted content a lapse's grace to move it through the wizard.
// Its first pass names the grace instead of a fall in the balances (network_downgrade_grace_pass.go).

// One network's facts for where its storage lives, read at the source of truth.
type networkStorageHosting struct {
	// compute_tier holds the network's row in a state but ended: a compute plan keeps the hosted store current
	computePlan bool
	// compute_tier holds the network's row in any state: a compute plan now, or a fall from one
	computePlanEver bool
	// a Team balance's window has started: a Team now, or a fall from one
	teamEver bool
	// network_acl_head holds the network's row: api holds its authorization log
	aclHead bool
	// api holds no log of the network's, and one of its live sidecars enrolled while its store was its own devices'
	// (networkLocalEnrolledSql), so its log is theirs until an upgrade's first migration brings it (D-EVS-80)
	localEnrolled bool
	// a hand-back of the log api holds waits (network_config_handback): the network's own store took it over, or a
	// payment inside a grace found it, and api appends nothing to it. Read of a paid network, it is true too while a
	// fall's grace still stands, its paid window having opened with no write (networkFallGraceSql)
	handedBack bool
}

// The compute tier states in which a network's compute plan keeps the hosted store current: every state but ended.
var networkStorageHostedTierStates = []int16{
	int16(sidecarmodel.ComputeTierStateActive),
	int16(sidecarmodel.ComputeTierStateRetry),
	int16(sidecarmodel.ComputeTierStateEnding),
}

// networkStorageHostedTierStates as an array in a statement whose arguments are its caller's.
func networkStorageHostedTierStatesSql() string {
	return fmt.Sprintf(`ARRAY[%d, %d, %d]::smallint[]`,
		networkStorageHostedTierStates[0], networkStorageHostedTierStates[1], networkStorageHostedTierStates[2])
}

// Whether entry 23's rules hold where the binary links them: always, but for the tests of the rules before entry 23
// that a binary without the compute ledger still keeps (Testing_SetNetworkStoragePlanRules).
var networkStoragePlanRulesOn = true

// Turns entry 23's rules on or off, returning a restore function. For tests of the rules before them, which a binary
// that does not link the compute ledger keeps.
func Testing_SetNetworkStoragePlanRules(on bool) func() {
	prev := networkStoragePlanRulesOn
	networkStoragePlanRulesOn = on
	networkDowngradeGraceSnapshotLocal.clear()
	return func() {
		networkStoragePlanRulesOn = prev
		networkDowngradeGraceSnapshotLocal.clear()
	}
}

// Whether entry 23's rules hold in this binary: it links both network_quota_state and the compute ledger.
func networkStoragePlanRulesLinked() bool {
	return networkStoragePlanRulesOn && networkStorageChargeLinked()
}

// The network's hosting facts through query, nil where entry 23's rules do not hold in this binary.
func loadNetworkStorageHostingWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) *networkStorageHosting {
	if !networkStoragePlanRulesLinked() {
		return nil
	}
	// now, $3, is typed even where MG6 is not linked and nothing else reads it
	team := `$3::timestamp IS NULL`
	if server.SidecarMg6Linked() {
		team = `EXISTS (
			SELECT 1
			FROM transfer_balance
			WHERE network_id = $1 AND pro = true AND tier = 'team' AND start_time <= $3
		)`
	}
	localEnrolled := `false`
	if server.SidecarMg1Linked() {
		localEnrolled = networkLocalEnrolledSql()
	}
	handedBack := `false`
	if server.SidecarMg2Linked() {
		handedBack = networkConfigHandbackWaitsSql + ` OR ` + networkFallGraceSql
	}
	hosting := &networkStorageHosting{}
	result, err := query.Query(
		ctx,
		fmt.Sprintf(`
			SELECT
				EXISTS (SELECT 1 FROM compute_tier WHERE network_id = $1 AND state = ANY($2::smallint[])),
				EXISTS (SELECT 1 FROM compute_tier WHERE network_id = $1),
				%s,
				EXISTS (SELECT 1 FROM network_acl_head WHERE network_id = $1),
				CASE WHEN EXISTS (SELECT 1 FROM network_acl_head WHERE network_id = $1) THEN false ELSE %s END,
				%s
		`, team, localEnrolled, handedBack),
		networkId,
		networkStorageHostedTierStates,
		server.NowUtc(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&hosting.computePlan, &hosting.computePlanEver, &hosting.teamEver, &hosting.aclHead, &hosting.localEnrolled, &hosting.handedBack))
		}
	})
	return hosting
}

// loadNetworkStorageHostingWithQuery on a new connection.
func loadNetworkStorageHosting(ctx context.Context, networkId server.Id) (hosting *networkStorageHosting) {
	if !networkStoragePlanRulesLinked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		hosting = loadNetworkStorageHostingWithQuery(ctx, conn, networkId)
	})
	return
}

// Whether a network of tier with hosting keeps the hosted store as its current store: a compute plan's or a Team's
// (§48.11); with nil hosting, the rules before entry 23, Pro's and Team's.
func networkStorageHostedOf(tier NetworkTier, hosting *networkStorageHosting) bool {
	if hosting == nil {
		return tier != NetworkTierFree
	}
	return tier == NetworkTierTeam || hosting.computePlan
}

// networkStorageHostedOf in SQL, of the network the column networkId names, now the statement's argument numbered nowArg.
func networkStorageHostedSql(networkId string, nowArg int) string {
	paid := func(tier string) string {
		return fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM transfer_balance paid
			WHERE paid.network_id = %s AND paid.pro = true%s AND paid.start_time <= $%d AND $%d < paid.end_time
		)`, networkId, tier, nowArg, nowArg)
	}
	if !networkStoragePlanRulesLinked() {
		return paid(``)
	}
	hosted := fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM compute_tier plan
		WHERE plan.network_id = %s AND plan.state = ANY(%s) AND $%d::timestamp IS NOT NULL
	)`, networkId, networkStorageHostedTierStatesSql(), nowArg)
	if server.SidecarMg6Linked() {
		hosted += ` OR ` + paid(` AND paid.tier = 'team'`)
	}
	return `(` + hosted + `)`
}

// Whether a network of tier with hosting has its hosted bytes charged on the compute balance and reserved: hosted, or
// kept after a fall from a compute plan or a Team (Q-TIER-36). Never with nil hosting.
func networkStorageOnCreditsOf(tier NetworkTier, hosting *networkStorageHosting) bool {
	if hosting == nil {
		return false
	}
	return networkStorageHostedOf(tier, hosting) || hosting.computePlanEver || hosting.teamEver
}

// Where one network's storage lives (see the file header).
type NetworkStoragePlan struct {
	Tier NetworkTier
	// The hosted store is the network's current store: a compute plan's or a Team's.
	Hosted bool
	// Its hosted bytes are charged on the compute balance and reserved: Hosted, or kept after a fall from a compute
	// plan or a Team.
	OnCredits bool
	// Whether entry 23's rules hold in this binary; false keeps the rules before it, Pro and Team hosted.
	PlanRules bool
}

// Drops the network's hosting facts from this process's snapshot, as its ttl running out would, for tests of a plan that
// begins or ends with no writer.
func Testing_ExpireNetworkStorageHosting(networkId server.Id) {
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// The network's storage plan, read at the source of truth: its tier and its hosting facts in one repeatable-read
// transaction.
func GetNetworkStoragePlan(ctx context.Context, networkId server.Id) (plan *NetworkStoragePlan) {
	server.Tx(ctx, func(tx server.PgTx) {
		_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
		hosting := loadNetworkStorageHostingWithQuery(ctx, tx, networkId)
		plan = &NetworkStoragePlan{
			Tier:      tierEntitlement.tier,
			Hosted:    networkStorageHostedOf(tierEntitlement.tier, hosting),
			OnCredits: networkStorageOnCreditsOf(tierEntitlement.tier, hosting),
			PlanRules: hosting != nil,
		}
	}, server.TxRepeatableRead)
	return
}

// Whether the network's hosted bytes are charged on credits, read in tx at the source of truth.
func networkStorageOnCreditsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if !networkStoragePlanRulesLinked() {
		return false
	}
	_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
	return networkStorageOnCreditsOf(tierEntitlement.tier, loadNetworkStorageHostingWithQuery(ctx, tx, networkId))
}

// Whether the network keeps the hosted store as its current store, read in tx at the source of truth.
func networkStorageHostedInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
	return networkStorageHostedOf(tierEntitlement.tier, loadNetworkStorageHostingWithQuery(ctx, tx, networkId))
}

// The `storage` limit QuotaLimits answers a network of tier with hosting that has no row for the key (§48.11): none
// where the hosted store is current, the balance bounding it, and 0, no hosted quota, on Community and Pro, whose
// stores are local; ok false with nil hosting, the tier's own limit standing.
func networkQuotaLimitsStorage(tier NetworkTier, hosting *networkStorageHosting) (limit int64, ok bool) {
	if hosting == nil {
		return 0, false
	}
	if networkStorageHostedOf(tier, hosting) {
		return proSidecarLimitNone, true
	}
	return 0, true
}
