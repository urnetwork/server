package model

// What a network stores with us without credit (owner decision 1341; DESIGN-SECOND-PASS.md §48.11 as it amends it):
//
//	Pro           pro.yml's pro.sidecar.storage, 10 GB, whoever sold it
//	compute plan  Pro's too, since each includes Pro, and while its payment is tried again
//	Team          Pro's for each paid seat, as one pool, while pro.yml's team.seat_quotas names `storage`; a Team made
//	              before seats were sold keeps team.sidecar.storage. Never Pro's beside it
//	none of them  NoPlanByteCount, for the settings of a network whose log is with us, after a plan has ended too
//	              (owner decision 1329)
//
// A network's own `storage` row goes before all of them. A seat that is removed counts until its paid time ends
// (team_seat's end_time), so the amount falls then, and it falls by itself: nothing is deleted.
//
// What lies above the amount is paid from the credit, and that part alone. The hourly sample names a network at the
// bytes above it (NetworkStorageChargeSampleNetworks), so the hour's charge and the retention reserve count nothing
// else, and a network at or under it is charged nothing, has its reserve returned, and is refused nothing, whatever its
// credit or its account's state is.
//
// NoPlanByteCount is no room for files or mail: where neither a plan nor credit pays, evs refuses every new file and
// mail however little is stored (getQuotaStorageWithoutPlan), and takes the network's settings, reads, deletes and
// erasures. The amount then only keeps those settings from being charged, and QuotaLimits.StorageIncluded says 0.
//
// A network above it is refused new mail and files where its credit does not pay (getQuotaStorageUnpaid), read again at
// every reread of the over-limit list, so it ends with room, with credit or with a plan. Reads, exports and deletes go
// on, and nothing is deleted for it (owner decisions 1203 and 1236).

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

type NetworkStorageIncludedSettings struct {
	// What a network stores with us without credit while no plan of it runs. The amounts of the plans are pro.yml's.
	NoPlanByteCount int64
	// What a stored gigabyte costs and for how long its price is set aside: the compute ledger's settings, which the hourly
	// charge and the reserve run with. nil takes the ledger's defaults.
	Ledger *sidecarmodel.ComputeLedgerSettings
}

func (self *NetworkStorageIncludedSettings) ledger() *sidecarmodel.ComputeLedgerSettings {
	if self.Ledger == nil {
		return sidecarmodel.DefaultComputeLedgerSettings()
	}
	return self.Ledger
}

func DefaultNetworkStorageIncludedSettings() *NetworkStorageIncludedSettings {
	return &NetworkStorageIncludedSettings{
		NoPlanByteCount: 256 << 20,
	}
}

var networkStorageIncludedSettings = DefaultNetworkStorageIncludedSettings()

// Has every plan include byteCount, a Team for each seat, and a network without one noPlanByteCount, returning a
// restore function. For tests: with 0 and 0 every byte is paid from the credit, as the charge's own tests count them.
func Testing_SetNetworkStorageIncluded(byteCount int64, noPlanByteCount int64) func() {
	prevSettings := networkStorageIncludedSettings
	networkStorageIncludedSettings = &NetworkStorageIncludedSettings{NoPlanByteCount: noPlanByteCount, Ledger: prevSettings.Ledger}
	team := &Pro().Team
	prevSeatQuotas := team.SeatQuotas
	if !team.SeatQuota(quotaStorageLimitKey) {
		team.SeatQuotas = append(append([]string{}, prevSeatQuotas...), quotaStorageLimitKey)
	}
	restorePro := Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{quotaStorageLimitKey: byteCount})
	restoreTeam := Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{quotaStorageLimitKey: byteCount})
	networkDowngradeGraceSnapshotLocal.clear()
	return func() {
		restoreTeam()
		restorePro()
		Pro().Team.SeatQuotas = prevSeatQuotas
		networkStorageIncludedSettings = prevSettings
		networkDowngradeGraceSnapshotLocal.clear()
	}
}

// Has what is refused and shown of a network's storage priced by ledger, returning a restore function. For tests whose
// ledger's settings aren't the defaults, so that the refusal and the reserve count alike.
func Testing_SetNetworkStorageLedger(ledger *sidecarmodel.ComputeLedgerSettings) func() {
	prevSettings := networkStorageIncludedSettings
	networkStorageIncludedSettings = &NetworkStorageIncludedSettings{NoPlanByteCount: prevSettings.NoPlanByteCount, Ledger: ledger}
	return func() {
		networkStorageIncludedSettings = prevSettings
	}
}

// ----- the amount -----

// network_log_arrival's state of a log that api took over from the network's own device.
const networkLogArrivedState = 3

// A limit in bytes as SQL compares it: none is the largest count.
func storageByteCountSql(byteCount int64) string {
	if byteCount == proSidecarLimitNone {
		byteCount = math.MaxInt64
	}
	return strconv.FormatInt(max(0, byteCount), 10) + `::bigint`
}

// Whether a plan with storage runs for the network that the SQL expression networkId names at now, a statement's
// argument, as SQL: Pro, a Team, or a compute plan in any state but ended.
func networkStoragePaidSql(networkId string, now string) string {
	return `(EXISTS (
		SELECT 1
		FROM transfer_balance paid
		WHERE paid.network_id = ` + networkId + ` AND paid.pro = true AND paid.start_time <= ` + now + ` AND ` + now + ` < paid.end_time
	) OR ` + networkStorageComputePlanSql(networkId) + `)`
}

func networkStorageComputePlanSql(networkId string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM compute_tier plan
		WHERE plan.network_id = %s AND plan.state IN (%d, %d, %d)
	)`, networkId, networkStorageHostedTierStates[0], networkStorageHostedTierStates[1], networkStorageHostedTierStates[2])
}

// The bytes that the network that the SQL expression networkId names stores with us without credit at now, a
// statement's argument, as the SQL of a bigint: the file header's amount, the largest bigint for no end. With seatCount
// above 0 it is judged as a Team of so many paid seats. 0 where entry 23's plan rules are off, whose tests charge every
// byte. Only in a binary that links the storage charge (networkStorageChargeLinked).
func networkStorageIncludedSql(networkId string, now string, seatCount int64) string {
	if !networkStoragePlanRulesOn {
		return `0::bigint`
	}
	prices := Pro()
	pro := storageByteCountSql(prices.Pro.Sidecar.Limit(quotaStorageLimitKey))

	team, seats := `false`, strconv.FormatInt(seatCount, 10)
	if 0 < seatCount {
		team = `true`
	} else if server.SidecarMg6Linked() {
		team = `EXISTS (
			SELECT 1
			FROM transfer_balance team
			WHERE team.network_id = ` + networkId + ` AND team.pro = true AND team.tier = 'team' AND team.start_time <= ` + now + ` AND ` + now + ` < team.end_time
		)`
		seats = paidTeamSeatCountSql(networkId, now)
	}
	teamPool := storageByteCountSql(prices.Team.Sidecar.Limit(quotaStorageLimitKey))
	if prices.Team.SeatQuota(quotaStorageLimitKey) {
		teamPool = fmt.Sprintf(`(
			SELECT CASE
				WHEN pool.seat_count = %d THEN %s
				ELSE LEAST(pool.seat_count::numeric * %s, %d)::bigint
			END
			FROM (SELECT (%s)::bigint AS seat_count) pool
		)`, TeamSeatsFixed, teamPool, pro, int64(math.MaxInt64), seats)
	}

	own := `NULL::bigint`
	if server.SidecarMg1Linked() {
		// a row this build refuses is ignored wherever limits are read
		own = fmt.Sprintf(`(
			SELECT CASE WHEN own.limit_value = %d THEN %d ELSE own.limit_value END
			FROM network_sidecar_limit own
			WHERE own.network_id = %s AND own.limit_key = '%s' AND %d <= own.limit_value
		)`, proSidecarLimitNone, int64(math.MaxInt64), networkId, quotaStorageLimitKey, proSidecarLimitNone)
	}
	return `COALESCE(` + own + `, CASE
		WHEN ` + team + ` THEN ` + teamPool + `
		WHEN ` + networkStoragePaidSql(networkId, now) + ` THEN ` + pro + `
		ELSE ` + storageByteCountSql(networkStorageIncludedSettings.NoPlanByteCount) + `
	END)`
}

// Whether our servers hold the log of the network that the SQL expression networkId names, and it had a plan with
// storage once, or its log came here from its own devices: its storage above the amount is on credits, as a compute
// plan's is. A network whose log our servers held before networks kept their own, and that never paid, stays as it was
// (owner decision 1188).
func networkLogOnCreditsSql(networkId string, now string) string {
	return `(` + networkLogStaysSql(networkId) + ` AND (EXISTS (
		SELECT 1
		FROM transfer_balance paid
		WHERE paid.network_id = ` + networkId + ` AND paid.pro = true AND paid.start_time <= ` + now + `
	) OR EXISTS (
		SELECT 1
		FROM network_log_arrival arrival
		WHERE arrival.network_id = ` + networkId + ` AND arrival.state = ` + strconv.Itoa(networkLogArrivedState) + `
	)))`
}

// Whether nothing pays for what the network that the SQL expression networkId names stores with us at now, a
// statement's argument, as SQL: no plan with storage runs, no `storage` row of its own sets an amount, and its compute
// account is missing, suspended or without a balance. False where entry 23's plan rules are off.
func networkStorageUnpaidSql(networkId string, now string) string {
	if !networkStoragePlanRulesOn {
		return `false`
	}
	own := ``
	if server.SidecarMg1Linked() {
		own = ` AND NOT EXISTS (
			SELECT 1
			FROM network_sidecar_limit own
			WHERE own.network_id = ` + networkId + ` AND own.limit_key = '` + quotaStorageLimitKey + `'
		)`
	}
	return fmt.Sprintf(`(NOT %s%s AND NOT EXISTS (
		SELECT 1
		FROM compute_account credit
		WHERE credit.network_id = %s AND credit.state IN (%d, %d) AND 0 < credit.settled_nano_usd
	))`, networkStoragePaidSql(networkId, now), own, networkId, sidecarmodel.ComputeAccountStateActive, sidecarmodel.ComputeAccountStateLow)
}

// Every network whose storage with us is on credits and holds more than the amount, as a statement that answers
// network_id, stored_byte_count and included_byte_count, now its argument nowArg and cursor what continues its
// condition on network_quota_state AS state. A network under the smallest amount any plan includes is passed over
// before anything else of it is read, but for one with a row of its own, which may set less.
func networkStorageAboveIncludedSql(nowArg int, cursor string) string {
	now := fmt.Sprintf(`$%d`, nowArg)
	above := `state.stored_byte_count > 0`
	if networkStoragePlanRulesOn {
		smallest := int64(math.MaxInt64)
		for _, byteCount := range []int64{
			networkStorageIncludedSettings.NoPlanByteCount,
			Pro().Pro.Sidecar.Limit(quotaStorageLimitKey),
			Pro().Team.Sidecar.Limit(quotaStorageLimitKey),
		} {
			if byteCount != proSidecarLimitNone {
				smallest = min(smallest, max(0, byteCount))
			}
		}
		above = `state.stored_byte_count > ` + strconv.FormatInt(smallest, 10)
		if server.SidecarMg1Linked() {
			above = `(` + above + ` OR state.stored_byte_count > 0 AND state.network_id IN (
				SELECT network_id FROM network_sidecar_limit WHERE limit_key = '` + quotaStorageLimitKey + `'
			))`
		}
	}
	return `
		SELECT network_id, stored_byte_count, included_byte_count
		FROM (
			SELECT state.network_id, state.stored_byte_count, ` + networkStorageIncludedSql(`state.network_id`, now, 0) + ` AS included_byte_count
			FROM network_quota_state state
			WHERE ` + above + ` AND ` + networkStorageOnCreditsSql(nowArg) + cursor + `
		) held
		WHERE included_byte_count < stored_byte_count
	`
}

// The amount as QuotaLimits.StorageIncluded says it, for a network whose storage is with us: limitByteCount, what its
// store is held to, where no credit pays for more. 0 where nothing pays, since no file is taken then; -1 is no end.
func networkStorageIncludedLimit(tier NetworkTier, hosting *networkStorageHosting, limitByteCount int64) int64 {
	if !networkStorageOnCreditsOf(tier, hosting) {
		return limitByteCount
	}
	if hosting.unpaid {
		return 0
	}
	if hosting.includedByteCount == math.MaxInt64 {
		return proSidecarLimitNone
	}
	return hosting.includedByteCount
}

// ----- the credit -----

// What a network's plan and credit hold of its storage with us.
type NetworkStorageCredit struct {
	// a plan with storage runs now: Pro, a compute plan or a Team
	Paid bool
	// what is stored with us, and what the plan includes of it; -1 is no end
	StoredByteCount   int64
	IncludedByteCount int64
	// what the credit lacks for what is stored and what is to be added
	MissingNanoUsd int64
	// how many more bytes than are stored now the plan and the credit hold; the largest count for no end
	RoomByteCount int64
}

// The network's storage with us with addByteCount more, and what its plan and its credit hold of it, all of one time.
// With seatCount above 0 the plan is a Team of so many paid seats, for a purchase that is still to come; Paid says what
// runs now all the same. A suspended account's credit holds nothing until a payment lifts the suspension, as the
// over-limit list has it (getQuotaStorageUnpaid).
func ReadNetworkStorageCredit(ctx context.Context, networkId server.Id, addByteCount int64, seatCount int64) (credit *NetworkStorageCredit, returnErr error) {
	if !networkStorageChargeLinked() {
		return nil, ErrNetworkStorageChargeUnavailable
	}
	if addByteCount < 0 || seatCount < 0 {
		return nil, fmt.Errorf("network storage credit: %d more bytes for %d seats", addByteCount, seatCount)
	}
	ledger := networkStorageIncludedSettings.ledger()
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			credit = &NetworkStorageCredit{}
			server.Raise(tx.QueryRow(
				ctx,
				`
					SELECT
						`+networkStoragePaidSql(`$1`, `$2`)+`,
						COALESCE((SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1), 0),
						`+networkStorageIncludedSql(`$1`, `$2`, seatCount)+`
				`,
				networkId,
				server.NowUtc(),
			).Scan(&credit.Paid, &credit.StoredByteCount, &credit.IncludedByteCount))
			held, suspended := networkStorageCreditNanoUsdInTx(ctx, tx, networkId, ledger)
			if suspended {
				held = min(held, 0)
			}
			credit.fill(ledger, addByteCount, held)
		}, server.TxRepeatableRead)
	}); r != nil {
		return nil, errors.New("network storage credit: the plan and the credit were not read")
	}
	return credit, nil
}

// The storage with us that a network's plan includes, which is used before the balance (owner decision 1426).
type NetworkStorageBundle struct {
	// a Team's is the pool of all its seats
	IncludedByteCount int64
	// what is stored with us of the storage the hourly charge counts: the charge is for these bytes above the included
	// ones, and for nothing else
	HeldByteCount int64
	// what the included bytes cost a month where credit pays for them
	MonthNanoUsd int64
}

// The storage with us that the network's plan includes, by the rules of the hourly sample
// (NetworkStorageChargeSampleNetworks); nil where there is none to use: no plan runs, it includes none or has no end, or
// the network keeps its own storage and may not move it here now. One statement by the network's id.
func ReadNetworkStorageBundle(ctx context.Context, networkId server.Id) (bundle *NetworkStorageBundle, returnErr error) {
	if !networkStorageChargeLinked() {
		return nil, nil
	}
	if r := server.HandleError(func() {
		var paid bool
		read := &NetworkStorageBundle{}
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT
						`+networkStoragePaidSql(`state.network_id`, `$2`)+`,
						`+networkStorageIncludedSql(`state.network_id`, `$2`, 0)+`,
						CASE WHEN `+networkStorageOnCreditsSql(2)+` THEN state.stored_byte_count ELSE 0 END
					FROM (
						SELECT
							$1::uuid AS network_id,
							COALESCE((SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1), 0) AS stored_byte_count
					) state
				`,
				networkId,
				server.NowUtc(),
			).Scan(&paid, &read.IncludedByteCount, &read.HeldByteCount))
		})
		if !paid || read.IncludedByteCount <= 0 || read.IncludedByteCount == math.MaxInt64 {
			return
		}
		if read.HeldByteCount <= 0 && !NetworkLogMoveOpen() && NetworkKeepsOwnStorage(ctx, networkId) {
			return
		}
		read.HeldByteCount = max(0, read.HeldByteCount)
		ledger := networkStorageIncludedSettings.ledger()
		read.MonthNanoUsd = ledger.StorageNanoUsd(read.IncludedByteCount, ledger.StorageMonthTime)
		bundle = read
	}); r != nil {
		return nil, errors.New("network storage bundle: the plan and what is stored were not read")
	}
	return bundle, nil
}

// Works out what the credit lacks and the room, from what is stored and included, held the nano-USD that can be set
// aside for the storage.
func (self *NetworkStorageCredit) fill(ledger *sidecarmodel.ComputeLedgerSettings, addByteCount int64, heldNanoUsd int64) {
	if self.IncludedByteCount == math.MaxInt64 {
		self.IncludedByteCount = proSidecarLimitNone
		self.RoomByteCount = math.MaxInt64
		return
	}
	// a sum past the largest count is above every amount
	total := self.StoredByteCount + min(addByteCount, math.MaxInt64-self.StoredByteCount)
	if self.IncludedByteCount < total {
		self.MissingNanoUsd = max(0, ledger.StorageRetentionTargetNanoUsd(total-self.IncludedByteCount)-heldNanoUsd)
	}
	paid := storageByteCountOfNanoUsd(ledger, heldNanoUsd)
	holds := self.IncludedByteCount + min(paid, math.MaxInt64-self.IncludedByteCount)
	self.RoomByteCount = max(0, holds-self.StoredByteCount)
}

// The most bytes whose retention reserve nanoUsd funds, StorageRetentionTargetNanoUsd the other way round; the largest
// count where storage has no price.
func storageByteCountOfNanoUsd(ledger *sidecarmodel.ComputeLedgerSettings, nanoUsd int64) int64 {
	if ledger.StorageRetentionTargetNanoUsd(math.MaxInt64) <= 0 {
		return math.MaxInt64
	}
	if nanoUsd <= 0 {
		return 0
	}
	numerator := new(big.Int).Mul(big.NewInt(nanoUsd), big.NewInt(ledger.StorageGbByteCount))
	numerator.Mul(numerator, big.NewInt(int64(ledger.StorageMonthTime)))
	denominator := new(big.Int).Mul(big.NewInt(ledger.StorageGbMonthNanoUsd), big.NewInt(int64(ledger.StorageRetentionTime)))
	byteCount := numerator.Quo(numerator, denominator)
	if !byteCount.IsInt64() {
		return math.MaxInt64
	}
	return byteCount.Int64()
}

// What can be set aside for the network's storage, read in tx: its balance and what its storage reserve holds already.
// 0 without an account. And whether the account is suspended.
func networkStorageCreditNanoUsdInTx(ctx context.Context, tx server.PgTx, networkId server.Id, ledger *sidecarmodel.ComputeLedgerSettings) (nanoUsd int64, suspended bool) {
	balance, err := sidecarmodel.ComputeAccountBalanceInTx(operator.GlobalEnv(), ctx, core.DbTxOf(tx), ledger, operator.Id(networkId))
	server.Raise(err)
	if balance.Account == nil {
		return 0, false
	}
	reserved, err := sidecarmodel.ComputeReservedInTx(ctx, core.DbTxOf(tx), operator.Id(networkId))
	server.Raise(err)
	return balance.BalanceNanoUsd + reserved.StorageNanoUsd, balance.Account.State == sidecarmodel.ComputeAccountStateSuspended
}

// ----- the refusals -----

// A network that stores more with us than its plan includes, and its credit as one statement reads it.
type networkStorageAbove struct {
	networkId         server.Id
	storedByteCount   int64
	includedByteCount int64
	// nil without an account
	accountState   *int16
	settledNanoUsd int64
	// the storage reserve: what it holds, and its target at the hour's recompute; nil without one
	reservedNanoUsd int64
	targetNanoUsd   *int64
}

// The network's refusal, nil while its credit pays for the part above the amount, and whether only its whole balance
// tells (networkStorageCreditNanoUsdInTx).
//
// The settled balance counts everything that is set aside, so a network whose settled balance is under the target can
// not fund it, however lately it stored what it holds. One whose last recompute was funded, and whose settled balance
// covers what came since, is left to the next hour's.
func (self *networkStorageAbove) refusal(ledger *sidecarmodel.ComputeLedgerSettings) (refusal *sidecar.QuotaRefusal, unsure bool) {
	if self.accountState != nil && *self.accountState == int16(sidecarmodel.ComputeAccountStateSuspended) {
		return networkStorageSuspendedRefusal(self.storedByteCount), false
	}
	target := ledger.StorageRetentionTargetNanoUsd(self.storedByteCount - self.includedByteCount)
	if target <= self.reservedNanoUsd {
		return nil, false
	}
	refusal = networkStorageReserveRefusal(target, self.reservedNanoUsd)
	if self.settledNanoUsd < target {
		return refusal, false
	}
	if self.targetNanoUsd != nil && self.reservedNanoUsd < *self.targetNanoUsd {
		// a payment since may cover it, or the rest of the balance is set aside for something else
		return refusal, true
	}
	return nil, false
}

// The networks that store more with us than their plan includes without the credit to pay for it, each with its
// refusal, paged by network as GetQuotaOverLimit pages its own read; nil where this binary does not link the tables, so
// a binary without the compute ledger refuses nothing for it. enforce_sidecar_limits does not bear on it: what the
// credit does not pay for is no plan limit that ships dark.
func getQuotaStorageUnpaid(ctx context.Context) map[server.Id]*sidecar.QuotaRefusal {
	if !networkStorageChargeLinked() {
		return nil
	}
	settings := networkQuotaStateSettings
	ledger := networkStorageIncludedSettings.ledger()
	refusals := map[server.Id]*sidecar.QuotaRefusal{}
	var after *server.Id
	for {
		page := []*networkStorageAbove{}
		server.Db(ctx, func(conn server.PgConn) {
			args := []any{settings.OverLimitPageSize, server.NowUtc()}
			cursor := ``
			if after != nil {
				args = append(args, *after)
				cursor = ` AND state.network_id > $3`
			}
			result, err := conn.Query(
				ctx,
				`
					SELECT
						above.network_id,
						above.stored_byte_count,
						above.included_byte_count,
						account.state,
						COALESCE(account.settled_nano_usd, 0),
						COALESCE(reserve.amount_nano_usd, 0),
						reserve.target_nano_usd
					FROM (`+networkStorageAboveIncludedSql(2, cursor)+`) above
					LEFT JOIN compute_account account ON account.network_id = above.network_id
					LEFT JOIN compute_reserve reserve ON
						reserve.network_id = above.network_id AND
						reserve.kind = `+strconv.Itoa(int(sidecarmodel.ComputeReserveKindStorageRetention))+` AND
						reserve.end_time IS NULL
					ORDER BY above.network_id
					LIMIT $1
				`,
				args...,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					row := &networkStorageAbove{}
					server.Raise(result.Scan(
						&row.networkId,
						&row.storedByteCount,
						&row.includedByteCount,
						&row.accountState,
						&row.settledNanoUsd,
						&row.reservedNanoUsd,
						&row.targetNanoUsd,
					))
					page = append(page, row)
				}
			})
		})
		for _, row := range page {
			refusal, unsure := row.refusal(ledger)
			if unsure {
				server.Tx(ctx, func(tx server.PgTx) {
					if held, _ := networkStorageCreditNanoUsdInTx(ctx, tx, row.networkId, ledger); refusal.Limit <= held {
						refusal = nil
					}
				}, server.TxRepeatableRead)
			}
			if refusal != nil {
				refusals[row.networkId] = refusal
			}
		}
		if len(page) < settings.OverLimitPageSize {
			return refusals
		}
		if settings.OverLimitMaxNetworkCount <= len(refusals) {
			quotaOverLimitTruncatedCounter.Inc()
			return refusals
		}
		last := page[len(page)-1].networkId
		after = &last
	}
}

// The networks whose storage with us nothing pays for, each with its refusal, however little they store: what is taken
// after a plan's end is the network's settings, never a file or a mail (the owner's rule that a network that pays nothing
// has no files with us). Only networks that a plan's end or a move of their log names are looked at, two small tables, so
// evs can ask every few seconds: network_plan_end's row comes with the hourly pass, within an hour of the plan's end,
// and stands only for a network that stores something. A plan or credit ends the refusal at the next read, whatever the
// pass has written. A network whose log our servers held before networks kept their own, and that never paid, is not
// among them (owner decision 1188).
func getQuotaStorageWithoutPlan(ctx context.Context) map[server.Id]*sidecar.QuotaRefusal {
	if !networkStoragePlanRulesLinked() {
		return nil
	}
	ended := ``
	if server.SidecarPlanEndLinked() {
		ended = ` UNION SELECT network_id FROM network_plan_end`
	}
	settings := networkQuotaStateSettings
	refusals := map[server.Id]*sidecar.QuotaRefusal{}
	var after *server.Id
	for {
		pageCount := 0
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT state.network_id, state.stored_byte_count
					FROM (
						SELECT fallen.network_id, COALESCE(stored.stored_byte_count, 0) AS stored_byte_count
						FROM (
							SELECT network_id FROM network_log_arrival WHERE state = `+strconv.Itoa(networkLogArrivedState)+ended+`
						) fallen
						LEFT JOIN network_quota_state stored ON stored.network_id = fallen.network_id
						WHERE $3::uuid IS NULL OR $3::uuid < fallen.network_id
					) state
					WHERE `+networkStorageOnCreditsSql(2)+` AND `+networkStorageUnpaidSql(`state.network_id`, `$2`)+`
					ORDER BY state.network_id
					LIMIT $1
				`,
				settings.OverLimitPageSize,
				server.NowUtc(),
				after,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					var storedByteCount int64
					server.Raise(result.Scan(&networkId, &storedByteCount))
					refusals[networkId] = networkStorageSuspendedRefusal(storedByteCount)
					after = &networkId
					pageCount += 1
				}
			})
		})
		if pageCount < settings.OverLimitPageSize {
			return refusals
		}
		if settings.OverLimitMaxNetworkCount <= len(refusals) {
			quotaOverLimitTruncatedCounter.Inc()
			return refusals
		}
	}
}
