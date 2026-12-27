package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// Taskworker's hourly downgrade grace pass (storage-grace-pass; DESIGN.md §19.4's downgrade grace, §20.7, §20.14,
// D-OPS-23; owner decision 816's answers 7, 13 and 18; D-QUOTA-18 as QD-1680 adopted it). Over the networks that keep
// a hosted log, a network_acl_head row, moved home, and those already in a grace, each in its own transaction:
//
//   - Only a network whose hosted log the person moved home, while the move is on, takes any of what follows, since a
//     grace ends in deletion (owner decision 1188; network_log_hosted.go), and only once every repo of it left for the
//     network's own store, which evs lets go no sooner than that store has proven that it holds it whole (owner decision
//     1585; network_storage_home.go). Every other network's grace is cleared. Below, a grace's days count from the latest
//     of the fall, the move and that proof
//
//   - A network that fell from nothing gets a plan change window at the first pass (QD-1933): Pro, whose storage is its
//     own devices', and one that never had a plan. Renewing Pro keeps that start, independent of the end which can move
//     for a late warning. A plan that keeps its store with us clears it.
//
//   - For a market fall, re-reads the tier and fall (NetworkDowngradeTime). A network that is no longer on
//     Community, or that left no tier, has its grace cleared, both columns NULL and its warning rows gone. A payment
//     clears the same in its own transaction (endPaidNetworkDowngradeGraceInTx). The pass also clears graces when
//     a balance's window opens without a write
//   - starts the grace of a Community network that keeps a hosted store, its end written once: NetworkDowngradeTime
//     plus LapseGrace, the lapse's, the kind unknown (StartNetworkDowngradeGraceInTx), only while its head row stands,
//     read again in the step's transaction. QD-1549's detector starts the same grace within a minute of the fall
//     (StartFallenNetworkDowngradeGraces, inside the 60 s spent pass), and this pass starts any it missed
//   - reads the kind from the market (deps.ReadEndReason, outside any transaction) until KindReadMax past the fall,
//     sets it once, chosen only for a reason in ChosenEndReasons, and moves a chosen downgrade's end to the fall plus
//     ChosenGrace in that same transaction; with no reason by then the kind is set a lapse
//   - once the kind is set, sends the warning leads from the longest down, one a run once due, to
//     securityNoticeBillingRecipientsInTx through the outbox, keyed storage_grace:<network>:<NDT ms>:<lead>:<address>,
//     the shortest lead sent and its time kept on the grace (grace_warned_lead_days, grace_warned_time), so a rerun
//     and the outbox's 7-day retention send none again; the first lead sent more than
//     WarningLateAfter past its due time moves the end to its send time plus its lead, in the same transaction, once
//   - at the end, once every lead was sent and the last of them had its lead's time, and the mode is on, queues
//     storage-grace-delete's job (deps.QueueDelete)
//
// observe mode logs each send and deletion it would make and still writes the kind and end, which the read-only list
// needs; warn sends and deletes nothing; on does both (server.SidecarDowngradeGraceMode).
//
// A network whose plan keeps its store with us now, a compute plan's or a Team's, takes no grace, and the pass clears one
// it has. The plan it once had doesn't matter (owner decision 1585): what a fall from either leaves here stays, charged
// and reserved (DESIGN-SECOND-PASS.md §48.11, Q-TIER-36), while it is here and not home, and only the plan's end deletes
// it (network_plan_end_delete.go); once it is home, what the move left goes like every other network's. All of it is read
// again in the transaction that would start a grace, and before the deletion.

// Errors.
var (
	// A deletion the pass would queue, while nothing can queue it.
	ErrDowngradeGraceDeleteUnavailable = errors.New("downgrade grace: no deletion job to queue")
)

// The account message template of a grace's warning, which controller.StorageGraceWarningTemplate renders.
const StorageGraceWarningTemplateName = "storage_grace_warning"

// D-QUOTA-18's end reasons as the model sees them: controller.MarketEndReason's values.
const (
	DowngradeGraceEndReasonCustomerCancel        = "customer_cancel"
	DowngradeGraceEndReasonPaymentFailed         = "payment_failed"
	DowngradeGraceEndReasonBillingRetryExhausted = "billing_retry_exhausted"
	DowngradeGraceEndReasonUnknown               = "unknown"
)

// The pass's tunables. Every limit is a field (QD-702).
type DowngradeGraceSettings struct {
	// How long past the fall the market is asked for the reason: a day. With none by then the kind is a lapse
	// (question storage-plan-grace-detection).
	KindReadMax time.Duration
	// The end reasons that make a fall a chosen downgrade, every other a lapse (D-QUOTA-18, QD-1680:
	// {customer_cancel}).
	ChosenEndReasons []string
	// The end reasons that say a payment failed, which a lapse's grace keeps for the apps to name (§20.7's
	// grace_reason): a card the market gave up on, never a dispute, a declined price or a reason not known.
	PaymentFailedEndReasons []string
	// The warnings' leads in days before the end, a lapse's and a chosen downgrade's (§20.7).
	LapseLeadDays  []int
	ChosenLeadDays []int
	// How long past its due time a first warning counts as late, so the end moves to give it its whole lead. Past one
	// pass interval, so an hourly run is never late.
	WarningLateAfter time.Duration
	// The most networks one run takes; a run that stops short names where the next starts.
	PageSize int
	// QD-1549's detector (StartFallenNetworkDowngradeGraces), run inside the 60 s spent pass: how far before now a pro
	// balance's end may lie for the detector to start its network's grace, and the most networks one detector run
	// takes. Past the window, or past a full page, the hourly pass starts the grace at its next run.
	DetectWindow   time.Duration
	DetectPageSize int
}

func DefaultDowngradeGraceSettings() *DowngradeGraceSettings {
	return &DowngradeGraceSettings{
		KindReadMax:             24 * time.Hour,
		ChosenEndReasons:        []string{DowngradeGraceEndReasonCustomerCancel},
		PaymentFailedEndReasons: []string{DowngradeGraceEndReasonPaymentFailed, DowngradeGraceEndReasonBillingRetryExhausted},
		LapseLeadDays:           []int{30, 7, 1},
		ChosenLeadDays:          []int{7, 1},
		WarningLateAfter:        6 * time.Hour,
		PageSize:                500,
		DetectWindow:            2 * time.Hour,
		DetectPageSize:          500,
	}
}

// What the pass needs from outside model, so model imports no controller.
type DowngradeGraceDeps struct {
	// The market's reason the network's paid tier ended (controller.ReadNetworkFallEndReason): one of
	// controller.MarketEndReason's values, unknown or an error while the market has not said.
	ReadEndReason func(ctx context.Context, networkId server.Id) (string, error)
	// The mode, read at each network (server.CurrentSidecarConfig().DowngradeGraceMode()).
	Mode func() server.SidecarDowngradeGraceMode
	// Queues storage-grace-delete's job for the network's hosted copies in tx. nil, or an error, queues nothing and
	// the network stays overdue.
	QueueDelete func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error
}

// One run's counts.
type DowngradeGracePassResult struct {
	LookedCount  int
	StartedCount int
	KindCount    int
	WarnedCount  int
	MovedCount   int
	QueuedCount  int
	ClearedCount int
	// where the next run starts when this one stopped short; nil at the end
	LastNetworkId *server.Id
	// networks whose step failed, which the next run takes again
	FailedCount int
}

// The warning's fields, as the template renders them: the kind, the lead, the hosted count and the deletion day,
// never a repo name.
type StorageGraceWarning struct {
	Kind     string `json:"kind"`
	LeadDays int    `json:"lead_days"`
	// the days left at the warning's send, set only on one that goes out late with the end unmoved, whose lead no
	// longer says when the copies go; 0 otherwise
	DaysLeft        int   `json:"days_left,omitempty"`
	HostedByteCount int64 `json:"hosted_byte_count"`
	// when the copies go at the earliest: the grace's end, or for a late warning the end of the shortest lead from
	// its send where that is later, since the deletion waits for it
	DeletionTime time.Time `json:"deletion_time"`
	// the tier the network fell from: pro or team
	FromTier string `json:"from_tier,omitempty"`
	// the market said that the payment failed, which the mail to the billing contacts may name; false for every other
	// reason and for none (NetworkDowngradeGraceReasonPaymentFailed)
	PaymentFailed bool `json:"payment_failed,omitempty"`
}

// The outbox key of one warning to one address.
func StorageGraceWarningKey(networkId server.Id, downgradeTime time.Time, leadDays int, address string) string {
	return fmt.Sprintf("storage_grace:%s:%d:%d:%s", networkId, downgradeTime.UnixMilli(), leadDays, address)
}

var (
	downgradeGraceNetworksGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "urnetwork",
			Name:      "downgrade_grace_networks",
			Help:      "Networks the last downgrade grace pass found in a grace, by state",
		},
		[]string{"state"},
	)
	downgradeGraceWarningsCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "urnetwork",
			Name:      "downgrade_grace_warnings_total",
			Help:      "Downgrade grace warnings, by kind, lead in days and result",
		},
		[]string{"kind", "lead", "result"},
	)
	downgradeGraceOverdueGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "urnetwork",
			Name:      "downgrade_grace_overdue",
			Help:      "Networks past their grace's end the last pass did not queue for deletion, by reason",
		},
		[]string{"reason"},
	)
)

func init() {
	prometheus.MustRegister(downgradeGraceNetworksGauge, downgradeGraceWarningsCounter, downgradeGraceOverdueGauge)
}

// The states and reasons the gauges name.
const (
	downgradeGraceStateUnknown = "unknown"
	downgradeGraceStateLapse   = "lapse"
	downgradeGraceStateChosen  = "chosen"
	downgradeGraceStateQueued  = "queued"
	// moved home, with a repo here that the network's own store has not proven yet: no grace
	downgradeGraceStateUnproven = "unproven"
	// moved home, and what proves it did not read: nothing is done until it does
	downgradeGraceStateUnread = "unread"

	downgradeGraceOverdueWarnings = "warnings"
	downgradeGraceOverdueMode     = "mode"
	downgradeGraceOverdueQueue    = "queue"
	downgradeGraceOverdueFailed   = "failed"

	downgradeGraceWarningSent        = "sent"
	downgradeGraceWarningObserved    = "observed"
	downgradeGraceWarningNoRecipient = "no_recipient"
)

// One run of the pass at now, from after in network order. Gauges count the networks this run looked at. A network
// whose step fails is counted and left to the next run, so it never keeps the networks after it from their warnings;
// a run whose ctx ended, or whose every step failed, as with no database, answers the error for the task's own retry. A
// run that starts past the first page answers no failed step's error: its retry would start at the same after, and a
// network that always fails, alone on the last page, would keep the pass from the first pages for ever.
func RunDowngradeGracePass(
	ctx context.Context,
	now time.Time,
	after *server.Id,
	settings *DowngradeGraceSettings,
	deps *DowngradeGraceDeps,
) (result DowngradeGracePassResult, returnErr error) {
	if !server.SidecarMg2Linked() {
		return result, ErrNetworkQuotaStateUnavailable
	}
	if settings == nil {
		settings = DefaultDowngradeGraceSettings()
	}
	if deps == nil {
		deps = &DowngradeGraceDeps{}
	}
	now = now.UTC()
	pageSize := max(settings.PageSize, 1)
	networkIds := downgradeGraceCandidates(ctx, now, after, pageSize)
	states := map[string]int{}
	overdue := map[string]int{}
	for _, networkId := range networkIds {
		result.LookedCount += 1
		var step downgradeGraceStepResult
		if r := server.HandleError(func() {
			step = runDowngradeGraceStep(ctx, now, networkId, settings, deps)
		}); r != nil {
			result.FailedCount += 1
			step = downgradeGraceStepResult{overdue: downgradeGraceOverdueFailed}
			glog.Errorf("[quota][grace]%s not taken this run: %v\n", networkId, r)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			returnErr = fmt.Errorf("downgrade grace: %s: %v", networkId, r)
		}
		result.StartedCount += step.started
		result.KindCount += step.kind
		result.WarnedCount += step.warned
		result.MovedCount += step.moved
		result.QueuedCount += step.queued
		result.ClearedCount += step.cleared
		if step.state != "" {
			states[step.state] += 1
		}
		if step.overdue != "" {
			overdue[step.overdue] += 1
		}
	}
	for _, state := range []string{downgradeGraceStateUnknown, downgradeGraceStateLapse, downgradeGraceStateChosen, NetworkDowngradeGraceKindChange, downgradeGraceStateQueued, downgradeGraceStateUnproven, downgradeGraceStateUnread} {
		downgradeGraceNetworksGauge.WithLabelValues(state).Set(float64(states[state]))
	}
	for _, reason := range []string{downgradeGraceOverdueWarnings, downgradeGraceOverdueMode, downgradeGraceOverdueQueue, downgradeGraceOverdueFailed} {
		downgradeGraceOverdueGauge.WithLabelValues(reason).Set(float64(overdue[reason]))
	}
	if after != nil || result.FailedCount < result.LookedCount {
		returnErr = nil
	}
	if pageSize <= len(networkIds) {
		last := networkIds[len(networkIds)-1]
		result.LastNetworkId = &last
	}
	return result, returnErr
}

// The networks the pass looks at, from after: those that keep a hosted log, a network_acl_head row, moved home, whose plan
// at now doesn't keep the store with us, whatever plan they had. Include those already in a grace even when the head is
// gone (§19.4: the pass "takes each network that keeps a hosted log"). Each side walks its own rows in network order from
// after, so a network that never had a hosted log costs the pass nothing.
func downgradeGraceCandidates(ctx context.Context, now time.Time, after *server.Id, pageSize int) (networkIds []server.Id) {
	// a network whose log is not moved home starts no grace, and is looked at only to clear one
	moved := networkLogMovedSql(`head.network_id`)
	// before entry 23's rules, Pro and Team keep theirs with us
	takes := `EXISTS (
								SELECT 1
								FROM transfer_balance ended
								WHERE
									ended.network_id = head.network_id AND
									ended.pro = true AND
									ended.end_time <= $1
							) AND
							NOT EXISTS (
								SELECT 1
								FROM transfer_balance current
								WHERE
									current.network_id = head.network_id AND
									current.pro = true AND
									current.start_time <= $1 AND
									$1 < current.end_time
							)`
	if networkStoragePlanRulesLinked() {
		takes = `NOT ` + networkStoragePlanHostsSql(`head.network_id`, `$1::timestamp`)
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id FROM (
					(
						SELECT head.network_id
						FROM network_acl_head head
						WHERE
							($2::uuid IS NULL OR $2 < head.network_id) AND
							`+moved+` AND
							`+takes+`
						ORDER BY head.network_id
						LIMIT $3
					)
					UNION
					(
						SELECT network_id
						FROM network_quota_state
						WHERE
							grace_end_time IS NOT NULL AND
							($2::uuid IS NULL OR $2 < network_id)
						ORDER BY network_id
						LIMIT $3
					)
				) candidate
				ORDER BY network_id
				LIMIT $3
			`,
			now,
			after,
			pageSize,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// One network's counts and its state for the gauges.
type downgradeGraceStepResult struct {
	started int
	kind    int
	warned  int
	moved   int
	queued  int
	cleared int
	state   string
	overdue string
}

// The row's grace columns and hosted count, read in tx and locked.
type downgradeGraceRow struct {
	exists          bool
	storedByteCount int64
	kind            string
	reason          string
	endTime         *time.Time
	changeTime      *time.Time
	// the shortest lead sent so far and when, nil before the first
	warnedLeadDays *int
	warnedTime     *time.Time
}

func loadDowngradeGraceRowInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (row downgradeGraceRow) {
	result, err := tx.Query(
		ctx,
		`
			SELECT stored_byte_count, grace_kind, grace_end_time, grace_warned_lead_days, grace_warned_time, grace_change_time, grace_reason
			FROM network_quota_state
			WHERE network_id = $1
			FOR UPDATE
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var kind, reason *string
			server.Raise(result.Scan(&row.storedByteCount, &kind, &row.endTime, &row.warnedLeadDays, &row.warnedTime, &row.changeTime, &reason))
			row.exists = true
			if reason != nil {
				row.reason = *reason
			}
			if kind != nil {
				row.kind = *kind
			}
			if row.endTime != nil {
				endTime := row.endTime.UTC()
				row.endTime = &endTime
			}
			if row.warnedTime != nil {
				warnedTime := row.warnedTime.UTC()
				row.warnedTime = &warnedTime
			}
		}
	})
	return
}

// Ends the network's grace and forgets its warnings, in tx.
func clearDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_warned_lead_days = NULL, grace_warned_time = NULL
			WHERE network_id = $1 AND grace_warned_lead_days IS NOT NULL
		`,
		networkId,
	))
	return ClearNetworkDowngradeGraceInTx(ctx, tx, networkId)
}

// Ends the network's grace in the transaction that records its payment (owner decision of 2026-12-08), so the gates
// cover a network that pays again from that commit rather than from the pass's next run, up to an hour later:
// GetNetworkAclHeads leaves a network out while its grace_end_time is set. Each writer of a balance that makes a
// network pro or team calls it in its own transaction after its write: AddTransferBalanceInTx's Pro balances,
// AddProTransferBalanceInTx, AddGrantTransferBalanceInTx's Pro grant, AddTeamGrantInTx, a gift's year, the Pro cycle
// grant, a refund reversed or a dispute won restoring its window, a queued gift year re-based to now, and a redeemed Pro
// balance moved to the network. For a balance whose window starts later, the pass clears the grace once it opens.
//
// Both the grace pass and detector lock this quota row after reading the tier in a repeatable-read transaction. A
// payment writes that row even before the network's first grace, forcing a concurrent grace writer with an older
// snapshot to retry. If the writer commits first, the payment reads and clears the new grace, retrying if it has an
// older repeatable-read snapshot. After payment, the deletion's due check stops new repo moves, while any shreds
// already started continue under their repo records (§20.7's renew row).
func endPaidNetworkDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
}

// Answers whether the transaction reads the network as paid, and whether it ended a grace. A payment inside a
// grace records the hosted log's pin, as does Pro's after its end. Pro renewals alone keep a plan change window.
func clearPaidNetworkDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (paid, ended bool) {
	if !server.SidecarMg2Linked() {
		return false, false
	}
	_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
	if tierEntitlement.tier == NetworkTierFree {
		return false, false
	}
	hosting := loadNetworkStorageHostingWithQuery(ctx, tx, networkId)
	hosted := networkStorageHostedOf(tierEntitlement.tier, hosting)
	var inGrace bool
	var graceEnd *time.Time
	var kind *string
	server.Raise(tx.QueryRow(
		ctx,
		`
			INSERT INTO network_quota_state (network_id)
			VALUES ($1)
			ON CONFLICT (network_id) DO UPDATE
			SET grace_end_time = network_quota_state.grace_end_time
			RETURNING grace_end_time IS NOT NULL OR grace_kind IS NOT NULL OR grace_warned_lead_days IS NOT NULL, grace_end_time, grace_kind
		`,
		networkId,
	).Scan(&inGrace, &graceEnd, &kind))
	// Renewing Pro keeps the same migration window. Only taking hosted storage or finishing the move ends it.
	if kind != nil && *kind == NetworkDowngradeGraceKindChange && !networkStoragePlanHostsOf(tierEntitlement.tier, hosting) {
		return true, false
	}
	// The log went on at the network's own store once the person moved it home. A plan that hosts the store, a compute
	// plan's or a Team's under entry 23, waits for it to come back. Pro, whose store stays local (§48.11), keeps it
	// there, also when it pays after the end with api's copy not yet deleted, so api never takes that stale copy up again.
	// A Pro plan change's window is no other case: it too starts only once the log is home. A log nobody moved stays
	// api's, whatever the network pays, and waits for nothing: a stop recorded here would refuse every device's entries
	// until an Owner's came to hand back a log nobody took.
	if graceEnd != nil && networkLogMovedTimeInTx(ctx, tx, networkId) != nil && configLogHandbackEnabled() &&
		(!hosted || server.NowUtc().Before(*graceEnd)) {
		recordConfigLogHandbackInTx(ctx, tx, networkId)
	}
	ended = inGrace && clearDowngradeGraceInTx(ctx, tx, networkId)
	if ended {
		server.AddTxPostCommit(tx, "downgrade-grace:"+networkId.String(), func() any {
			networkDowngradeGraceSnapshotLocal.forget(networkId)
			glog.Infof("[quota][grace]%s left its grace: paid again\n", networkId)
			return nil
		})
	}
	return true, ended
}

// Records the shortest lead sent and its time, in tx.
func setDowngradeGraceWarnedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, leadDays int, sendTime time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_warned_lead_days = $2, grace_warned_time = $3
			WHERE network_id = $1
		`,
		networkId,
		leadDays,
		sendTime.UTC(),
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// The kind a market reason reads as: chosen only for a reason in ChosenEndReasons; ok false while the market has not
// said.
func DowngradeGraceKindOfEndReason(settings *DowngradeGraceSettings, reason string) (kind string, ok bool) {
	if reason == "" || reason == DowngradeGraceEndReasonUnknown {
		return "", false
	}
	if slices.Contains(settings.ChosenEndReasons, reason) {
		return NetworkDowngradeGraceKindChosen, true
	}
	return NetworkDowngradeGraceKindLapse, true
}

func runDowngradeGraceStep(
	ctx context.Context,
	now time.Time,
	networkId server.Id,
	settings *DowngradeGraceSettings,
	deps *DowngradeGraceDeps,
) (step downgradeGraceStepResult) {
	graceSettings := GetNetworkDowngradeGraceSettings()
	mode := server.SidecarDowngradeGraceObserve
	if deps.Mode != nil {
		mode = deps.Mode()
	}

	// the tier and the fall from the source of truth
	_, tierEntitlement := loadNetworkTierInConn(nil, ctx, networkId)
	downgradeTime, fromTier, fell := NetworkDowngradeTime(ctx, networkId)
	// a plan that keeps its store with us takes no grace: one it has is cleared, read again in the transaction
	if networkStoragePlanHostsOf(tierEntitlement.tier, loadNetworkStorageHosting(ctx, networkId)) {
		server.Tx(ctx, func(tx server.PgTx) {
			step = downgradeGraceStepResult{}
			if !networkStoragePlanHostsInTx(ctx, tx, networkId) {
				return
			}
			paid, ended := clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
			if ended || (!paid && clearDowngradeGraceInTx(ctx, tx, networkId)) {
				step.cleared = 1
				glog.Infof("[quota][grace]%s left its grace: its plan keeps its store here\n", networkId)
			}
		})
		return
	}
	// a network whose hosted log is not moved home takes no grace: one it has is cleared, read again in the transaction
	var movedTime *time.Time
	server.Tx(ctx, func(tx server.PgTx) {
		step = downgradeGraceStepResult{}
		movedTime = networkLogMovedTimeInTx(ctx, tx, networkId)
		if movedTime != nil {
			return
		}
		_, ended := clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
		if ended || clearDowngradeGraceInTx(ctx, tx, networkId) {
			step.cleared = 1
			glog.Infof("[quota][grace]%s left its grace: its hosted log is not moved home\n", networkId)
		}
	})
	if movedTime == nil {
		return
	}
	// no fall to count from: Pro, or a network that never had a plan
	change := networkStoragePlanRulesLinked() && (tierEntitlement.tier == NetworkTierPro || tierEntitlement.tier == NetworkTierFree && !fell)
	if !change && (tierEntitlement.tier != NetworkTierFree || !fell) {
		server.Tx(ctx, func(tx server.PgTx) {
			step = downgradeGraceStepResult{}
			paid, ended := clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
			if ended || (!paid && !fell && clearDowngradeGraceInTx(ctx, tx, networkId)) {
				step.cleared = 1
				glog.Infof("[quota][grace]%s left its grace: tier %s\n", networkId, tierEntitlement.tier)
			}
		})
		return
	}

	// the market's reason, asked outside any transaction, while the kind may still be read
	var readReason string
	readReasonOk := false
	graceTime := laterTime(downgradeTime, *movedTime)
	var peek downgradeGraceRow
	peekHostedLog := false
	server.Tx(ctx, func(tx server.PgTx) {
		peek = loadDowngradeGraceRowInTx(ctx, tx, networkId)
		peekHostedLog = networkKeepsHostedLogInTx(ctx, tx, networkId)
	})

	// whether the network's own store holds everything, asked outside any transaction wherever the answer decides
	// something now: a grace's start and kind, a warning and the end
	askHome := peek.decides(change, now, settings)
	if askHome && (peek.endTime != nil || peekHostedLog) {
		homeTime, home, err := readNetworkStorageHome(ctx, networkId)
		if err != nil {
			glog.Infof("[quota][grace]%s: whether its storage is home did not read, so nothing is done: %s\n", networkId, err)
			step.state = downgradeGraceStateUnread
			return
		}
		if !home {
			server.Tx(ctx, func(tx server.PgTx) {
				step = downgradeGraceStepResult{state: downgradeGraceStateUnproven}
				if clearDowngradeGraceInTx(ctx, tx, networkId) {
					step.cleared = 1
					glog.Infof("[quota][grace]%s left its grace: a repo of it is still here, unproven\n", networkId)
				}
			})
			return
		}
		graceTime = laterTime(graceTime, homeTime)
	}
	kindDeadline := graceTime.Add(settings.KindReadMax)
	// a Pro change period's kind goes with its row below, so a fall that follows one is asked for as any other
	unread := peek.kind == "" || peek.kind == NetworkDowngradeGraceKindChange
	if !change && unread && now.Before(kindDeadline) && deps.ReadEndReason != nil && (peek.endTime != nil || peekHostedLog) {
		reason, err := deps.ReadEndReason(ctx, networkId)
		if err != nil {
			glog.Infof("[quota][grace]%s end reason not read yet: %s\n", networkId, err)
		} else {
			readReason, readReasonOk = reason, true
		}
	}

	server.Tx(ctx, func(tx server.PgTx) {
		step = downgradeGraceStepResult{}
		// read again in the step's transaction: the tier and the row
		if !change {
			if paid, cleared := clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId); paid {
				if cleared {
					step.cleared = 1
				}
				return
			}
		}
		if moved := networkLogMovedTimeInTx(ctx, tx, networkId); moved == nil || !moved.Equal(*movedTime) {
			// changed since the read above: the next pass takes it
			return
		}
		row := loadDowngradeGraceRowInTx(ctx, tx, networkId)
		if !askHome && row.decides(change, now, settings) {
			// changed since the read above, which did not ask: the next pass does
			return
		}
		if change {
			_, tier := loadNetworkTierWithConn(ctx, tx, networkId)
			if tier.tier != tierEntitlement.tier || networkStoragePlanHostsInTx(ctx, tx, networkId) {
				return
			}
			if row.endTime != nil && row.kind != NetworkDowngradeGraceKindChange {
				// Pro whose window opened with no write: the fall's grace ends as a payment ends one, its log kept with
				// the network's own store, before any window of the plan change starts
				if _, cleared := clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId); cleared {
					step.cleared = 1
				}
				row = loadDowngradeGraceRowInTx(ctx, tx, networkId)
			}
			if !networkKeepsHostedLogInTx(ctx, tx, networkId) {
				if row.kind == NetworkDowngradeGraceKindChange && clearDowngradeGraceInTx(ctx, tx, networkId) {
					step.cleared = 1
				}
				return
			}
			if row.kind != NetworkDowngradeGraceKindChange {
				// This is the first pass once its storage is home, never a market cancellation. The new start
				// owns both the warnings and deletion, even when the first warning moves the end.
				end := now.Add(graceSettings.LapseGrace)
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_quota_state (network_id, grace_kind, grace_end_time, grace_change_time)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT (network_id) DO UPDATE
					SET grace_kind = EXCLUDED.grace_kind, grace_end_time = EXCLUDED.grace_end_time,
					    grace_change_time = EXCLUDED.grace_change_time,
					    grace_warned_lead_days = NULL, grace_warned_time = NULL, grace_reason = NULL
				`, networkId, NetworkDowngradeGraceKindChange, end, now))
				networkDowngradeGraceSnapshotLocal.forget(networkId)
				step.started, step.kind = 1, 1
				row = loadDowngradeGraceRowInTx(ctx, tx, networkId)
			}
			if row.changeTime == nil || row.endTime == nil {
				return
			}
			downgradeTime, fromTier = row.changeTime.UTC(), networkDowngradeGraceChangeTier(tier.tier)
		} else if row.kind == NetworkDowngradeGraceKindChange {
			// A subsequent fall to Community gets its own full window and warnings.
			clearDowngradeGraceInTx(ctx, tx, networkId)
			row = loadDowngradeGraceRowInTx(ctx, tx, networkId)
		}
		if row.endTime == nil {
			if !networkKeepsHostedLogInTx(ctx, tx, networkId) {
				// keeps no hosted log, no network_acl_head row: nothing to hold or delete
				return
			}
			if networkStoragePlanHostsInTx(ctx, tx, networkId) {
				// a plan keeps its store here since the read above: no grace starts
				return
			}
			endTime, started := startDowngradeGraceInTx(ctx, tx, networkId, graceTime)
			if started {
				step.started = 1
			}
			row.endTime = &endTime
		}
		endTime := *row.endTime

		// the kind, set once
		if row.kind == "" {
			kind, known := "", false
			if readReasonOk {
				kind, known = DowngradeGraceKindOfEndReason(settings, readReason)
			}
			if !known && !now.Before(kindDeadline) {
				kind, known = NetworkDowngradeGraceKindLapse, true
			}
			if known {
				set, err := SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, kind)
				server.Raise(err)
				if set {
					step.kind = 1
					row.kind = kind
					if readReasonOk && kind == NetworkDowngradeGraceKindLapse {
						// the failed payment ST14 names, written with the kind it was read for
						row.reason = DowngradeGraceReasonOfEndReason(settings, readReason)
						SetNetworkDowngradeGraceReasonInTx(ctx, tx, networkId, row.reason)
					}
					if kind == NetworkDowngradeGraceKindChosen {
						chosenEnd := graceTime.Add(graceSettings.ChosenGrace)
						if chosenEnd.Before(endTime) && MoveNetworkDowngradeGraceEndInTx(ctx, tx, networkId, endTime, chosenEnd) {
							step.moved += 1
							endTime = chosenEnd
						}
					}
				}
			}
		}
		if row.kind == "" {
			step.state = downgradeGraceStateUnknown
			return
		}
		step.state = row.kind

		// the warnings
		leads := slices.Clone(settings.LapseLeadDays)
		if row.kind == NetworkDowngradeGraceKindChosen {
			leads = slices.Clone(settings.ChosenLeadDays)
		}
		slices.Sort(leads)
		slices.Reverse(leads)
		// sent from the longest lead down: a lead is sent when it is at least the shortest sent
		sentLead := func(lead int) bool {
			return row.warnedLeadDays != nil && *row.warnedLeadDays <= lead
		}
		// the longest due lead not sent, one a run
		dueLead := -1
		for _, lead := range leads {
			if sentLead(lead) {
				continue
			}
			if !now.Before(endTime.Add(-time.Duration(lead) * 24 * time.Hour)) {
				dueLead = lead
			}
			break
		}
		if 0 <= dueLead {
			first := row.warnedLeadDays == nil
			leadDuration := time.Duration(dueLead) * 24 * time.Hour
			dueTime := endTime.Add(-leadDuration)
			late := first && settings.WarningLateAfter < now.Sub(dueTime)
			deletionTime := endTime
			if late {
				deletionTime = now.Add(leadDuration)
			}
			leadLabel := strconv.Itoa(dueLead)
			if !mode.Sends() {
				glog.Infof("[quota][grace]%s observe: would warn %d days ahead of %s\n", networkId, dueLead, deletionTime.Format(time.RFC3339))
				downgradeGraceWarningsCounter.WithLabelValues(row.kind, leadLabel, downgradeGraceWarningObserved).Inc()
			} else {
				recipients := securityNoticeBillingRecipientsInTx(ctx, tx, networkId)
				if len(recipients) == 0 {
					glog.Infof("[quota][grace]%s has no address to warn %d days ahead\n", networkId, dueLead)
					downgradeGraceWarningsCounter.WithLabelValues(row.kind, leadLabel, downgradeGraceWarningNoRecipient).Inc()
				} else {
					if late && MoveNetworkDowngradeGraceEndInTx(ctx, tx, networkId, endTime, deletionTime) {
						step.moved += 1
						glog.Infof("[quota][grace]%s first warning late: end moved to %s\n", networkId, deletionTime.Format(time.RFC3339))
						endTime = deletionTime
					}
					daysLeft, deletedTime := storageGraceWarningTimes(now, endTime, dueLead, leads[len(leads)-1], settings.WarningLateAfter)
					warning := &StorageGraceWarning{
						Kind:            row.kind,
						LeadDays:        dueLead,
						DaysLeft:        daysLeft,
						HostedByteCount: row.storedByteCount,
						DeletionTime:    deletedTime,
						FromTier:        string(fromTier),
						PaymentFailed:   row.reason == NetworkDowngradeGraceReasonPaymentFailed,
					}
					warningJson, err := json.Marshal(warning)
					server.Raise(err)
					argsList := []*AccountMessageArgs{}
					for _, address := range recipients {
						argsList = append(argsList, &AccountMessageArgs{
							Key:          StorageGraceWarningKey(networkId, downgradeTime, dueLead, address),
							NetworkId:    &networkId,
							UserAuth:     address,
							TemplateName: StorageGraceWarningTemplateName,
							TemplateJson: string(warningJson),
						})
					}
					AddAccountMessagesInTx(ctx, tx, argsList)
					setDowngradeGraceWarnedInTx(ctx, tx, networkId, dueLead, now)
					row.warnedLeadDays, row.warnedTime = &dueLead, &now
					step.warned = 1
					downgradeGraceWarningsCounter.WithLabelValues(row.kind, leadLabel, downgradeGraceWarningSent).Inc()
				}
			}
		}

		// the end
		if now.Before(endTime) {
			return
		}
		// every lead sent, and the shortest had its lead's time
		allSent := len(leads) == 0
		if 0 < len(leads) {
			shortest := leads[len(leads)-1]
			allSent = sentLead(shortest) && row.warnedTime != nil && !now.Before(row.warnedTime.Add(time.Duration(shortest)*24*time.Hour))
		}
		switch {
		case !mode.Deletes():
			glog.Infof("[quota][grace]%s %s: would queue its deletion\n", networkId, mode)
			step.overdue = downgradeGraceOverdueMode
		case !allSent:
			step.overdue = downgradeGraceOverdueWarnings
		case deps.QueueDelete == nil:
			step.overdue = downgradeGraceOverdueQueue
		default:
			grace := &NetworkDowngradeGrace{
				NetworkId:       networkId,
				Kind:            row.kind,
				EndTime:         endTime,
				DowngradeTime:   downgradeTime,
				FromTier:        fromTier,
				StoredByteCount: row.storedByteCount,
			}
			if err := deps.QueueDelete(ctx, tx, networkId, grace); err != nil {
				glog.Errorf("[quota][grace]%s deletion not queued: %s\n", networkId, err)
				step.overdue = downgradeGraceOverdueQueue
				return
			}
			step.queued = 1
			step.state = downgradeGraceStateQueued
		}
	})
	return
}

// What a warning sent at now with leadDays, for a grace ending at endTime, says of the deletion. On time, or once the
// end moved for a late first warning, its lead and the end. Later than lateAfter past its due time, the end stands
// where it was, so the lead is no longer the time left: the days left, rounded up, and the earliest the deletion can
// run, which waits shortestLeadDays from the last warning.
func storageGraceWarningTimes(now time.Time, endTime time.Time, leadDays int, shortestLeadDays int, lateAfter time.Duration) (daysLeft int, deletionTime time.Time) {
	day := 24 * time.Hour
	if now.Sub(endTime.Add(-time.Duration(leadDays)*day)) <= lateAfter {
		return 0, endTime
	}
	deletionTime = endTime
	if earliest := now.Add(time.Duration(max(shortestLeadDays, 1)) * day); deletionTime.Before(earliest) {
		deletionTime = earliest
	}
	return int((deletionTime.Sub(now) + day - 1) / day), deletionTime
}

// Whether the network keeps a hosted log, a network_acl_head row, read in tx: what a grace holds and its end deletes
// (§19.4), so a grace starts only while one stands. A grace already started stays its own record: a restore that
// brings the head row back after the grace's row keeps the grace (D-OPS-23's site loss), and the deletion reads the
// head again itself.
func networkKeepsHostedLogInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (hostedLog bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network_acl_head WHERE network_id = $1)`,
		networkId,
	).Scan(&hostedLog))
	return
}

// The later of a and b.
func laterTime(a time.Time, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

// Whether a step at now does something of the row that only a network whose storage is home may have done to it: a grace
// started, for one with a fall or with none (change), its kind set, a warning sent, or its end reached.
func (self downgradeGraceRow) decides(change bool, now time.Time, settings *DowngradeGraceSettings) bool {
	if self.endTime == nil || self.kind == "" || change != (self.kind == NetworkDowngradeGraceKindChange) || !now.Before(*self.endTime) {
		return true
	}
	leads := settings.LapseLeadDays
	if self.kind == NetworkDowngradeGraceKindChosen {
		leads = settings.ChosenLeadDays
	}
	return slices.ContainsFunc(leads, func(lead int) bool {
		return (self.warnedLeadDays == nil || lead < *self.warnedLeadDays) && !now.Before(self.endTime.Add(-time.Duration(lead)*24*time.Hour))
	})
}

// Starts the network's grace in tx with a lapse's end, graceTime plus LapseGrace, and the kind unknown. graceTime is the
// latest of NetworkDowngradeTime, when the person moved the hosted log home and when the last repo left:
// written only while the end is NULL, so a rerun, or whichever of the pass and the detector comes second, keeps the
// first end. Answers the end and whether this call wrote it.
func startDowngradeGraceInTx(ctx context.Context, tx server.PgTx, networkId server.Id, graceTime time.Time) (endTime time.Time, started bool) {
	endTime = graceTime.Add(GetNetworkDowngradeGraceSettings().LapseGrace)
	started = StartNetworkDowngradeGraceInTx(ctx, tx, networkId, endTime)
	if started {
		glog.Infof("[quota][grace]%s grace started, ends %s\n", networkId, endTime.Format(time.RFC3339))
	}
	return
}

// One detector run's counts.
type DowngradeGraceDetectResult struct {
	LookedCount  int
	StartedCount int
}

// QD-1549's detector (question storage-plan-grace-detection, the owner's answer of 2026-12-01; §20.7's downgrade row,
// where the over-limit list names a fallen network in its grace "within NetworkTierOf's cache"). Run inside the 60 s
// spent pass, it starts the grace of each network whose pro balance ended within DetectWindow before now, that holds
// none in window, keeps a hosted log that is moved home with everything else and has no grace yet, as the hourly pass
// starts one: the end the latest of NetworkDowngradeTime, that move and its proof plus LapseGrace, the kind unknown and
// read as a lapse until the hourly
// pass reads the market within KindReadMax. It writes nothing else, so it sends no warning and queues no deletion,
// whatever the mode; observe too writes the start, which the read-only list needs. It reads the balances through their
// end_time index, never the tier cache, and each network's fall, tier, row and head row again in its own transaction. A
// fall older than DetectWindow, or past a full page, the hourly pass starts at its next run.
func StartFallenNetworkDowngradeGraces(
	ctx context.Context,
	now time.Time,
	settings *DowngradeGraceSettings,
) (result DowngradeGraceDetectResult, returnErr error) {
	if !server.SidecarMg2Linked() {
		return result, ErrNetworkQuotaStateUnavailable
	}
	if settings == nil {
		settings = DefaultDowngradeGraceSettings()
	}
	now = now.UTC()
	networkIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT ended.network_id
				FROM transfer_balance ended
				INNER JOIN network_acl_head head ON head.network_id = ended.network_id
				LEFT JOIN network_quota_state state ON state.network_id = ended.network_id
				WHERE
					ended.pro = true AND
					$2 < ended.end_time AND
					ended.end_time <= $1 AND
					state.grace_end_time IS NULL AND
					`+networkLogMovedSql(`ended.network_id`)+` AND
					NOT EXISTS (
						SELECT 1
						FROM transfer_balance current
						WHERE
							current.network_id = ended.network_id AND
							current.pro = true AND
							current.start_time <= $1 AND
							$1 < current.end_time
					)
				ORDER BY ended.network_id
				LIMIT $3
			`,
			now,
			now.Add(-settings.DetectWindow),
			max(settings.DetectPageSize, 1),
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var networkId server.Id
				server.Raise(rows.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	for _, networkId := range networkIds {
		result.LookedCount += 1
		if startFallenNetworkDowngradeGrace(ctx, networkId) {
			result.StartedCount += 1
		}
	}
	return
}

// The detector's start of one network's grace, its fall, tier, row and head row read again at the source of truth:
// nothing for a network that left no tier, pays again, keeps no hosted log, has not moved everything home, or has a grace.
// Answers whether it started one.
func startFallenNetworkDowngradeGrace(ctx context.Context, networkId server.Id) (started bool) {
	downgradeTime, _, fell := NetworkDowngradeTime(ctx, networkId)
	if !fell {
		return false
	}
	homeTime, home, err := readNetworkStorageHome(ctx, networkId)
	if err != nil || !home {
		// the hourly pass says which of the two
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		started = false
		if _, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId); tierEntitlement.tier != NetworkTierFree {
			return
		}
		movedTime := networkLogMovedTimeInTx(ctx, tx, networkId)
		row := loadDowngradeGraceRowInTx(ctx, tx, networkId)
		if movedTime == nil || row.endTime != nil || !networkKeepsHostedLogInTx(ctx, tx, networkId) {
			return
		}
		if networkStoragePlanHostsInTx(ctx, tx, networkId) {
			return
		}
		_, started = startDowngradeGraceInTx(ctx, tx, networkId, laterTime(laterTime(downgradeTime, *movedTime), homeTime))
	})
	return
}
