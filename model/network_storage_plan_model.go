// Resolve a network's storage plan and hosted quota from its active entitlements.
package model

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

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
//	pro      a Pro network whose log is with us, because it was before networks kept their own or because the person
//	         moved it here, has its hosted store as a compute plan does, and so has one whose Pro ended and one that moved
//	         and never paid (networkLogOnCreditsSql; owner decisions 1329 and 1341). It is not turned hosted by that: a
//	         new Pro network's log is with its own devices
//	kept     a Community or Pro network that fell from a compute plan (its compute_tier row ended) or from a Team (a
//	         Team balance that started and ended) and still holds hosted bytes keeps them hosted, charged and reserved
//	         as a compute plan's are (Q-TIER-36): no grace starts and none it had stands, so DESIGN §20.7's 90-day and
//	         30-day keeps never apply to it, and at suspension Q-TIER-22's path holds. Its devices read local, so the
//	         bar offers the wizard, and its hosted limit is none, the balance bounding it
//
// on credits is hosted, pro or kept: any compute_tier row, a Team balance whose window has started, or a log with us
// that networkLogOnCreditsSql names. The credit pays only for what lies above what the plan includes
// (network_storage_included.go). The hourly sample reads the same rule in SQL (networkStorageOnCreditsSql). A binary
// that does not link the compute ledger keeps the rules before entry 23 (networkPlanStorageLimitByteCount): Pro and
// Team hosted, Community local.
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
	// our servers hold the network's log and the person has not moved it home (network_log_hosted.go)
	logStays bool
	// the network's own devices hold its log since before its plan came with hosted storage, and nothing moved it to
	// our servers yet (networkLogAtHomeSql)
	logAtHome bool
	// the log went home from our servers and has not come back, so a device's store goes on with it and our copy is
	// stopped (networkLogReleasedSql)
	logReleased bool
	// our servers hold the log of a network that had a plan with storage once, or that moved its log here
	// (networkLogOnCreditsSql)
	logOnCredits bool
	// what the network stores with us without credit, the largest count for no end (network_storage_included.go)
	includedByteCount int64
	// neither a plan nor credit pays for what it stores with us, so its files and mail there are read, taken out and
	// deleted alone (networkStorageUnpaidSql)
	unpaid bool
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

// Puts the network on the compute plan of level in state, its period begun at startTime, as a checkout and its renewals
// keep compute_tier. Its Pro is the caller's to add, as each paid period adds it. Nothing in a binary that does not
// link the compute ledger, which has no such plan and keeps Pro hosted. For tests.
func Testing_SetNetworkComputePlan(
	ctx context.Context,
	networkId server.Id,
	level sidecarmodel.ComputeTierLevel,
	state sidecarmodel.ComputeTierState,
	startTime time.Time,
) {
	if !server.SidecarMgC1Linked() {
		return
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (network_id) DO UPDATE
				SET tier = EXCLUDED.tier, period_start = EXCLUDED.period_start, period_end = EXCLUDED.period_end,
					state = EXCLUDED.state, update_time = EXCLUDED.update_time
			`,
			networkId,
			int16(level),
			int16(sidecarmodel.ComputeMarketStripe),
			"sub_test_"+networkId.String(),
			startTime.UTC(),
			startTime.UTC().AddDate(0, 1, 0),
			int16(state),
			server.NowUtc(),
		))
	})
	networkDowngradeGraceSnapshotLocal.forget(networkId)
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
	hosting := &networkStorageHosting{}
	result, err := query.Query(
		ctx,
		fmt.Sprintf(`
			SELECT
				EXISTS (SELECT 1 FROM compute_tier WHERE network_id = $1 AND state = ANY($2::smallint[])),
				EXISTS (SELECT 1 FROM compute_tier WHERE network_id = $1),
				%s,
				%s,
				%s,
				%s,
				%s,
				%s,
				%s
		`, team, networkLogStaysSql(`$1`), networkLogAtHomeSql(), networkLogReleasedSql(`$1`), networkLogOnCreditsSql(`$1`, `$3`), networkStorageIncludedSql(`$1`, `$3`, 0),
			networkStorageUnpaidSql(`$1`, `$3`)),
		networkId,
		networkStorageHostedTierStates,
		server.NowUtc(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(
				&hosting.computePlan,
				&hosting.computePlanEver,
				&hosting.teamEver,
				&hosting.logStays,
				&hosting.logAtHome,
				&hosting.logReleased,
				&hosting.logOnCredits,
				&hosting.includedByteCount,
				&hosting.unpaid,
			))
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

// Whether the plan of the network the column networkId names keeps its log with us, as networkStorageHostedOf says, and
// the log is not away on a device meanwhile (networkKeepsOwnStorageOf), as SQL, now the statement's argument numbered
// nowArg.
func networkPlanHoldsLogSql(networkId string, nowArg int) string {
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
	) AND NOT %s`, networkId, networkStorageHostedTierStatesSql(), nowArg, networkLogReleasedSql(networkId))
	if server.SidecarMg6Linked() {
		hosted += ` OR ` + paid(` AND paid.tier = 'team'`)
	}
	return `(` + hosted + `)`
}

// Whether a network of tier with hosting has its hosted bytes above what its plan includes charged on the compute balance
// and reserved: hosted, kept after a fall from a compute plan or a Team (Q-TIER-36), or with a log here that Pro or the
// person's move brought under the same rule. Never with nil hosting.
func networkStorageOnCreditsOf(tier NetworkTier, hosting *networkStorageHosting) bool {
	if hosting == nil {
		return false
	}
	return networkStorageHostedOf(tier, hosting) || hosting.computePlanEver || hosting.teamEver || hosting.logOnCredits
}

// Where one network's storage lives (see the file header).
type NetworkStoragePlan struct {
	Tier NetworkTier
	// The hosted store is the network's current store: a compute plan's or a Team's.
	Hosted bool
	// Its hosted bytes above what its plan includes are charged on the compute balance and reserved
	// (networkStorageOnCreditsOf).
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

// Whether a network of tier with hosting keeps its own storage: its current store and its log are on its own devices,
// where owner decision 816's rules hold (DESIGN.md §11.13.1). It is the server's one answer to that question, asked by
// the log's routes (NetworkLogLocal), the gates (AclGateCommunityTier), the compute caller (ReadComputeNetworkBilling)
// and its notices, the broker, a reap, the DNS zones and published names, the TLS listen facts, holds and productions,
// and none of them compares a tier: Pro keeps its own storage as Community does, and a compute plan's network, whose
// tier reads pro too, does not. What takes a log asks by the plan alone (networkPlanLeavesLogAtHomeOf).
//
// Who holds the log decides before the plan does. A network whose log our servers hold already does not keep its own,
// whatever its plan, until the person moved it home (owner decision 1188; network_log_hosted.go). One whose own devices
// hold its log goes on keeping its own after it buys a compute plan, until its log is adopted here: a purchase moves
// nothing, and every answer that asked for a log our servers do not have would be a refusal. So does one whose log went
// home and that pays again, until the log comes back (logReleased): our copy ends where it left, and a network whose one
// device is lost meanwhile is restored from an export, which a hosted network is not. A Team is no such network: its
// roles and seats are judged here, by a log our servers hold, and no Team is sold to a network that holds its own
// (NetworkPlanSaleCheck).
//
// Nothing is deleted and nothing charged by this answer: a grace, the days after a plan and what they end in go by the
// plan (networkStoragePlanHostsOf, networkStorageUnpaidSql), and the hourly sample by networkStorageOnCreditsOf.
func networkKeepsOwnStorageOf(tier NetworkTier, hosting *networkStorageHosting, storageRow *int64) bool {
	if hosting != nil && hosting.logStays {
		return false
	}
	return networkPlanKeepsOwnStorageOf(tier, hosting, storageRow) ||
		hosting != nil && (hosting.logAtHome || hosting.logReleased) && tier != NetworkTierTeam
}

// Whether the plan alone leaves the network's log with its own devices: false once the plan brings it here, though it is
// still away, and while our servers hold it. What takes the log asks this: a first adoption and a hand-back.
func networkPlanLeavesLogAtHomeOf(tier NetworkTier, hosting *networkStorageHosting, storageRow *int64) bool {
	return networkPlanKeepsOwnStorageOf(tier, hosting, storageRow) && (hosting == nil || !hosting.logStays)
}

// networkKeepsOwnStorageOf by the plan alone: what holds for a new network, and what a moved one comes to. Only what
// decides about the move itself asks this.
//
// storageRow is the network's own `storage` row, nil without one. On Pro it stands in the QuotaLimits its devices read
// where their store is by (sidecar.QuotaLimitsKeepOwnStorage), so it decides here too: any quota but 0 keeps the
// hosted store.
func networkPlanKeepsOwnStorageOf(tier NetworkTier, hosting *networkStorageHosting, storageRow *int64) bool {
	if tier == NetworkTierPro && hosting != nil && storageRow != nil {
		return *storageRow == 0
	}
	return !networkStorageHostedOf(tier, hosting)
}

// The network's own row for `storage`, nil without one, from this process's snapshot of the rows.
func networkStorageRowOf(ctx context.Context, tx server.PgTx, networkId server.Id) *int64 {
	if limit, ok := networkSidecarLimitSnapshotLocal.keyValues(ctx, tx, networkId)[quotaStorageLimitKey]; ok {
		return &limit
	}
	return nil
}

// Whether the network keeps its own storage (networkKeepsOwnStorageOf), its tier and hosting from the caches first:
// what a gate host reads beside api's own answer.
func NetworkKeepsOwnStorage(ctx context.Context, networkId server.Id) bool {
	return networkKeepsOwnStorageOf(
		NetworkTierOf(ctx, networkId),
		networkStorageHostingOf(ctx, networkId),
		networkStorageRowOf(ctx, nil, networkId),
	)
}

// Whether the network's plan has storage with our servers while its own devices still hold what it has, its tier and
// hosting from the caches first: GET /sidecar/limits says it, and its person is offered the move (DESIGN-UI.md ST13).
// Community and Pro without a compute plan keep their storage on their devices, though a Team's move can begin there.
func NetworkStorageOffered(ctx context.Context, networkId server.Id) bool {
	tier, hosting := NetworkTierOf(ctx, networkId), networkStorageHostingOf(ctx, networkId)
	storageRow := networkStorageRowOf(ctx, nil, networkId)
	return networkKeepsOwnStorageOf(tier, hosting, storageRow) && !networkPlanKeepsOwnStorageOf(tier, hosting, storageRow)
}

// NetworkKeepsOwnStorage from the source of truth, refreshing the tier's caches (NetworkTierOfFresh): what decides
// whether api takes an append to the network's log.
func NetworkKeepsOwnStorageFresh(ctx context.Context, networkId server.Id) bool {
	return networkKeepsOwnStorageOf(
		NetworkTierOfFresh(ctx, networkId),
		loadNetworkStorageHosting(ctx, networkId),
		networkStorageRowOf(ctx, nil, networkId),
	)
}

// Whether the plan alone leaves the network's log with its own devices, from the source of truth: api adopts no such
// log. A compute plan's or a Team's is adopted while the network still keeps its own storage (networkKeepsOwnStorageOf).
func NetworkPlanLeavesLogAtHomeFresh(ctx context.Context, networkId server.Id) bool {
	return networkPlanLeavesLogAtHomeOf(
		NetworkTierOfFresh(ctx, networkId),
		loadNetworkStorageHosting(ctx, networkId),
		networkStorageRowOf(ctx, nil, networkId),
	)
}

// What networkKeepsOwnStorageOf decides by, read in one statement, so on one snapshot (networkOwnStorageFactsSql).
type networkOwnStorageFacts struct {
	// a Pro balance's window, and a Team's, cover the time read
	pro  bool
	team bool
	// compute_tier holds the network's row in one of networkStorageHostedTierStates
	computePlan bool
	// the network's own `storage` row, nil without one
	storageRow *int64
	// our servers hold the network's log and the person has not moved it home
	logStays bool
	// the network's own devices hold its log (networkStorageHosting.logAtHome)
	logAtHome bool
	// the log went home from our servers and has not come back (networkStorageHosting.logReleased)
	logReleased bool
}

// The facts as the columns scanArgs takes, for a statement whose $1 is the network and $2 the time, a timestamp
// without zone in UTC: for a read that must see them beside other rows of the network on one snapshot
// (dnsZoneVerificationWithQuery). A table this binary does not link answers what a network without a row in it does.
func networkOwnStorageFactsSql() string {
	inWindow := `EXISTS (
		SELECT 1
		FROM transfer_balance
		WHERE network_id = $1 AND pro = true AND start_time <= $2 AND $2 < end_time%s
	)`
	team, computePlan, storageRow, logStays, logAtHome, logReleased := `false`, `false`, `NULL::bigint`, `false`, `false`, `false`
	if server.SidecarMg6Linked() {
		team = fmt.Sprintf(inWindow, ` AND tier = 'team'`)
	}
	if networkStoragePlanRulesLinked() {
		states := []string{}
		for _, state := range networkStorageHostedTierStates {
			states = append(states, strconv.Itoa(int(state)))
		}
		computePlan = `EXISTS (SELECT 1 FROM compute_tier WHERE network_id = $1 AND state IN (` + strings.Join(states, `, `) + `))`
		logStays = networkLogStaysSql(`$1`)
		logAtHome = networkLogAtHomeSql()
		logReleased = networkLogReleasedSql(`$1`)
	}
	if server.SidecarMg1Linked() {
		storageRow = `(SELECT limit_value FROM network_sidecar_limit WHERE network_id = $1 AND limit_key = '` + quotaStorageLimitKey + `')`
	}
	return strings.Join([]string{fmt.Sprintf(inWindow, ``), team, computePlan, storageRow, logStays, logAtHome, logReleased}, `, `)
}

func (self *networkOwnStorageFacts) scanArgs() []any {
	return []any{&self.pro, &self.team, &self.computePlan, &self.storageRow, &self.logStays, &self.logAtHome, &self.logReleased}
}

// networkKeepsOwnStorageOf by the facts.
func (self *networkOwnStorageFacts) keepsOwnStorage() bool {
	return networkKeepsOwnStorageOf(self.plan())
}

// What networkKeepsOwnStorageOf takes, by the facts.
func (self *networkOwnStorageFacts) plan() (NetworkTier, *networkStorageHosting, *int64) {
	tier := NetworkTierFree
	switch {
	case self.team:
		tier = NetworkTierTeam
	case self.pro:
		tier = NetworkTierPro
	}
	var hosting *networkStorageHosting
	if networkStoragePlanRulesLinked() {
		hosting = &networkStorageHosting{
			computePlan: self.computePlan, logStays: self.logStays, logAtHome: self.logAtHome, logReleased: self.logReleased,
		}
	}
	storageRow := self.storageRow
	if storageRow != nil && !usableNetworkSidecarLimitRow(quotaStorageLimitKey, *storageRow) {
		// a row this build refuses is ignored wherever limits are read
		storageRow = nil
	}
	return tier, hosting, storageRow
}

// NetworkKeepsOwnStorage from the source of truth, touching no cache and opening no connection: through query, the
// caller's transaction or connection, beside what else it reads of the network there.
func networkKeepsOwnStorageWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) bool {
	return readNetworkOwnStorageFacts(ctx, query, networkId).keepsOwnStorage()
}

// networkKeepsOwnStorageWithQuery by the plan alone (networkPlanKeepsOwnStorageOf).
func networkPlanKeepsOwnStorageWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) bool {
	return networkPlanKeepsOwnStorageOf(readNetworkOwnStorageFacts(ctx, query, networkId).plan())
}

// NetworkPlanLeavesLogAtHomeFresh through query, the caller's transaction or connection.
func networkPlanLeavesLogAtHomeWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) bool {
	return networkPlanLeavesLogAtHomeOf(readNetworkOwnStorageFacts(ctx, query, networkId).plan())
}

// The network's facts now, through query.
func readNetworkOwnStorageFacts(ctx context.Context, query server.PgCanQuery, networkId server.Id) *networkOwnStorageFacts {
	facts := &networkOwnStorageFacts{}
	result, err := query.Query(ctx, `SELECT `+networkOwnStorageFactsSql(), networkId, server.NowUtc())
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(facts.scanArgs()...))
		}
	})
	return facts
}

// networkKeepsOwnStorageWithQuery through tx, or on a new connection where tx is nil.
func ReadNetworkKeepsOwnStorage(ctx context.Context, networkId server.Id, tx server.PgTx) (own bool) {
	if tx != nil {
		return networkKeepsOwnStorageWithQuery(ctx, tx, networkId)
	}
	server.Db(ctx, func(conn server.PgConn) {
		own = networkKeepsOwnStorageWithQuery(ctx, conn, networkId)
	})
	return
}

// The `storage` limit QuotaLimits answers a network of tier with hosting that has no row for the key (§48.11): none
// where the hosted store is current, the balance bounding it, and 0, no hosted quota, on Community and Pro, whose
// stores are local; ok false with nil hosting, the tier's own limit standing. NetworkQuotaLimits asks it for no network
// whose log our servers still hold: that one's is the limit its hosted store is held to.
func networkQuotaLimitsStorage(tier NetworkTier, hosting *networkStorageHosting) (limit int64, ok bool) {
	if hosting == nil {
		return 0, false
	}
	if networkStorageHostedOf(tier, hosting) {
		return proSidecarLimitNone, true
	}
	return 0, true
}
