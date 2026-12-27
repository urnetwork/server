package model

// The day a network's plan ended, whether the person chose it, and since when nothing pays for what the network stores
// with us (owner decision 1504; DESIGN-COMPUTE.md §48.11's "After a plan's end"): what the deletion 90 days after a
// plan's end, 30 after one the person chose, is counted from. Nothing here deletes, warns or refuses anything: the day,
// its mails and the deletion are network_plan_end_notice.go's and network_plan_end_delete.go's.
//
//	plan_end_time  when the last plan that brought storage ended: Pro, a Team or a compute plan. NULL while a compute
//	               plan still runs and is set to end
//	chosen         whether the person ended it: the market's reason, read within DowngradeGraceSettings.KindReadMax,
//	               is one of ChosenEndReasons. The same for a compute plan as for Pro and a Team, since a plan set to
//	               end was not always set so by the person (we close one in Play, and a store stops one whose new price
//	               nobody accepted). NULL until known; what stays unknown is not chosen
//	unpaid_time    since when neither a plan nor credit pays, as a run first found it, so a plan that ended before the
//	               first run counts from that run. NULL while credit pays
//
// RunNetworkPlanEndPass writes it, in taskworker's hourly grace pass. A plan that runs again ends the row, and so does a
// network that stores nothing with us, but for one whose files the plan's end deleted; credit clears unpaid_time alone,
// since it can run out long after the plan's own rows are gone (subscription_balance_retention.go). A payment writes
// nothing here itself, so whatever acts on the row reads the plan and the credit again first.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Refused: this binary doesn't link the table or what it is read from.
var ErrNetworkPlanEndUnavailable = errors.New("network plan end: this binary does not link network_plan_end, network_quota_state and the compute ledger")

type NetworkPlanEndSettings struct {
	// How long after a compute plan's end the Pro that came with it may still run: the plan's row waits so long for it.
	PlanTailMax time.Duration
	// The most markets one run asks for a reason.
	ReasonMaxCount int
	// How long one market may take to answer, and all of one run's together, so that one that hangs keeps neither the
	// others nor the hourly pass (10 minutes) from their end.
	ReasonTimeout time.Duration
	ReasonMaxTime time.Duration
}

func DefaultNetworkPlanEndSettings() *NetworkPlanEndSettings {
	return &NetworkPlanEndSettings{
		// Pro's days of grace, and a day for a run that comes late
		PlanTailMax:    ProGrantGrace + 24*time.Hour,
		ReasonMaxCount: 200,
		ReasonTimeout:  10 * time.Second,
		ReasonMaxTime:  2 * time.Minute,
	}
}

// One run's counts.
type NetworkPlanEndPassResult struct {
	RemovedCount int64
	EndedCount   int64
	UnpaidCount  int64
	ReasonCount  int
}

// Whether this binary links the table and what it is read from.
func NetworkPlanEndLinked() bool {
	return server.SidecarPlanEndLinked() && networkStorageChargeLinked()
}

// Whether credit pays for what the network of the row fallen stores with us, as SQL: its compute account is active or
// low, with a balance.
var networkPlanEndCreditSql = fmt.Sprintf(`EXISTS (
	SELECT 1
	FROM compute_account account
	WHERE account.network_id = fallen.network_id AND account.state IN (%d, %d) AND 0 < account.settled_nano_usd
)`, sidecarmodel.ComputeAccountStateActive, sidecarmodel.ComputeAccountStateLow)

// One run at now: the rows brought to what the plans and the balances say, then the markets asked for the reasons that
// are still missing. Each statement stands by itself, and the next run does what a stopped one left.
func RunNetworkPlanEndPass(
	ctx context.Context,
	now time.Time,
	settings *NetworkPlanEndSettings,
	graceSettings *DowngradeGraceSettings,
	readEndReason func(ctx context.Context, networkId server.Id) (string, error),
) (result NetworkPlanEndPassResult, returnErr error) {
	if !NetworkPlanEndLinked() {
		return result, ErrNetworkPlanEndUnavailable
	}
	if settings == nil {
		settings = DefaultNetworkPlanEndSettings()
	}
	if graceSettings == nil {
		graceSettings = DefaultDowngradeGraceSettings()
	}
	now = now.UTC()
	ending, ended := int16(sidecarmodel.ComputeTierStateEnding), int16(sidecarmodel.ComputeTierStateEnded)
	// what the deletion left may be nothing at all, and its row still says what became of the files
	deleted := `false`
	if server.SidecarPlanEndNoticeLinked() {
		deleted = `EXISTS (
			SELECT 1
			FROM network_plan_end_deletion deletion
			WHERE deletion.network_id = fallen.network_id AND deletion.unpaid_time = fallen.unpaid_time AND deletion.start_time IS NOT NULL
		)`
	}

	server.Tx(ctx, func(tx server.PgTx) {
		// a plan runs, and it is neither a compute plan set to end nor what is left of one that did
		tag := server.RaisePgResult(tx.Exec(ctx, `
			DELETE FROM network_plan_end fallen
			WHERE (NOT EXISTS (
				SELECT 1 FROM network_quota_state state WHERE state.network_id = fallen.network_id AND 0 < state.stored_byte_count
			) AND NOT `+deleted+`) OR (`+networkStoragePaidSql(`fallen.network_id`, `$1`)+` AND NOT EXISTS (
				SELECT 1
				FROM compute_tier tier
				WHERE tier.network_id = fallen.network_id AND
					(tier.state = $2 OR (fallen.plan_end_time IS NULL AND tier.state = $3 AND $4::timestamp < tier.update_time AT TIME ZONE 'UTC'))
			))
		`, now, ending, ended, now.Add(-settings.PlanTailMax)))
		result.RemovedCount = tag.RowsAffected()
	})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_plan_end (network_id)
			SELECT tier.network_id
			FROM compute_tier tier
			INNER JOIN network_quota_state state ON state.network_id = tier.network_id AND 0 < state.stored_byte_count
			WHERE tier.state = $1
			ON CONFLICT (network_id) DO UPDATE SET plan_end_time = NULL, chosen = NULL, unpaid_time = NULL
			WHERE network_plan_end.plan_end_time IS NOT NULL
		`, ending))
	})
	server.Tx(ctx, func(tx server.PgTx) {
		// the market is asked below whether the person ended it
		tag := server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_plan_end (network_id, plan_end_time)
			SELECT ends.network_id, GREATEST(ends.balance_time, ends.tier_time)
			FROM (
				SELECT
					state.network_id,
					(
						SELECT MAX(paid.end_time)
						FROM transfer_balance paid
						WHERE paid.network_id = state.network_id AND paid.pro = true AND paid.end_time <= $1
					) AS balance_time,
					(
						SELECT tier.update_time AT TIME ZONE 'UTC'
						FROM compute_tier tier
						WHERE tier.network_id = state.network_id AND tier.state = $2
					) AS tier_time
				FROM network_quota_state state
				WHERE 0 < state.stored_byte_count AND NOT `+networkStoragePaidSql(`state.network_id`, `$1`)+`
			) ends
			WHERE COALESCE(ends.balance_time, ends.tier_time) IS NOT NULL
			ON CONFLICT (network_id) DO UPDATE SET
				plan_end_time = EXCLUDED.plan_end_time,
				chosen = NULL,
				unpaid_time = NULL
			WHERE network_plan_end.plan_end_time IS NULL OR network_plan_end.plan_end_time < EXCLUDED.plan_end_time
		`, now, ended))
		result.EndedCount = tag.RowsAffected()
	})
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_plan_end fallen
			SET unpaid_time = CASE WHEN `+networkPlanEndCreditSql+` THEN NULL ELSE GREATEST(fallen.plan_end_time, $1::timestamp) END
			WHERE fallen.plan_end_time IS NOT NULL AND (fallen.unpaid_time IS NOT NULL) = `+networkPlanEndCreditSql+`
		`, now))
		result.UnpaidCount = tag.RowsAffected()
	})
	result.ReasonCount = readNetworkPlanEndReasons(ctx, now, settings, graceSettings, readEndReason)
	return result, nil
}

// Asks the markets for the reasons still missing, outside any transaction, the longest waiting first. Answers how many
// were set.
func readNetworkPlanEndReasons(
	ctx context.Context,
	now time.Time,
	settings *NetworkPlanEndSettings,
	graceSettings *DowngradeGraceSettings,
	readEndReason func(ctx context.Context, networkId server.Id) (string, error),
) (setCount int) {
	type planEnd struct {
		networkId server.Id
		endTime   time.Time
	}
	ends := []planEnd{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT network_id, plan_end_time
			FROM network_plan_end
			WHERE plan_end_time IS NOT NULL AND chosen IS NULL
			ORDER BY plan_end_time, network_id
			LIMIT $1
		`, max(settings.ReasonMaxCount, 1))
		server.WithPgResult(result, err, func() {
			for result.Next() {
				end := planEnd{}
				server.Raise(result.Scan(&end.networkId, &end.endTime))
				ends = append(ends, end)
			}
		})
	})
	// a market that is left out is asked by the next run
	reasonsCtx, cancel := context.WithTimeout(ctx, settings.ReasonMaxTime)
	defer cancel()
	for _, end := range ends {
		chosen, known := false, !now.Before(end.endTime.Add(graceSettings.KindReadMax))
		if !known && readEndReason != nil && reasonsCtx.Err() == nil {
			reason, err := readPlanEndReason(reasonsCtx, end.networkId, settings, readEndReason)
			if err != nil {
				glog.Infof("[quota][plan end]%s reason not read yet: %s\n", end.networkId, err)
			} else if kind, ok := DowngradeGraceKindOfEndReason(graceSettings, reason); ok {
				chosen, known = kind == NetworkDowngradeGraceKindChosen, true
			}
		}
		if !known {
			continue
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_plan_end SET chosen = $3
				WHERE network_id = $1 AND plan_end_time = $2 AND chosen IS NULL
			`, end.networkId, end.endTime, chosen))
		})
		setCount += 1
	}
	return
}

// One market's answer, within ReasonTimeout.
func readPlanEndReason(
	ctx context.Context,
	networkId server.Id,
	settings *NetworkPlanEndSettings,
	readEndReason func(ctx context.Context, networkId server.Id) (string, error),
) (string, error) {
	reasonCtx, cancel := context.WithTimeout(ctx, settings.ReasonTimeout)
	defer cancel()
	return readEndReason(reasonCtx, networkId)
}

// Removes the network's rows in its deletion transaction.
func removeNetworkPlanEndInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_plan_end WHERE network_id = $1`, networkId))
	if server.SidecarPlanEndNoticeLinked() {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_plan_end_notice WHERE network_id = $1`, networkId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_plan_end_deletion WHERE network_id = $1`, networkId))
	}
}

// A compute plan that ended: where it was bought, its handle there, and when it ended.
type NetworkEndedComputePlan struct {
	Market    sidecarmodel.ComputeMarket
	MarketRef string
	EndTime   time.Time
}

// The network's compute plan that ended, nil for one that runs, for a network that had none, and in a binary that links
// none.
func GetNetworkEndedComputePlan(ctx context.Context, networkId server.Id) (plan *NetworkEndedComputePlan) {
	if !server.SidecarMgC1Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT market, market_ref, update_time
			FROM compute_tier
			WHERE network_id = $1 AND state = $2
		`, networkId, int16(sidecarmodel.ComputeTierStateEnded))
		server.WithPgResult(result, err, func() {
			if result.Next() {
				plan = &NetworkEndedComputePlan{}
				var market int16
				server.Raise(result.Scan(&market, &plan.MarketRef, &plan.EndTime))
				plan.Market, plan.EndTime = sidecarmodel.ComputeMarket(market), plan.EndTime.UTC()
			}
		})
	})
	return
}
