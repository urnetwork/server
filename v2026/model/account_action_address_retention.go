package model

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The budgets keyed by a hash of the caller's address (the extender
// activation's address budgets, the card purchase starts' address budgets) keep
// their attempts only as long as the window they are counted in (owner,
// 2026-12-10: a rate limit keeps an address hash no longer than its window
// needs). The other actions' attempts are kept AccountActionAttemptRetention.
// A budget of these actions may not be counted over a longer window than the
// one here (the controller tests pin the settings to them), and an action added
// here needs the partial index network_user_action_attempt_address_time
// (server/account_action_address_retention_schema.go) to cover it, as a test
// checks.
const (
	// the extender activation's address budgets (controller/extender_controller.go
	// RateLimitWindow)
	AccountActionExtenderActivateAddressWindow = time.Hour
	// the card purchase starts' address budgets
	// (controller/subscription_stripe_purchase_limit.go TrialWindow and
	// AddressWindow)
	AccountActionStripeAddressWindow = 24 * time.Hour
)

// The address-keyed actions of one window, and the delete of their attempts
// past it.
type accountActionAddressRetention struct {
	window  time.Duration
	actions []string
	sql     string
}

var accountActionAddressRetentions = []*accountActionAddressRetention{
	newAccountActionAddressRetention(
		AccountActionExtenderActivateAddressWindow,
		AccountActionExtenderActivateAddressV4,
		AccountActionExtenderActivateAddressV6,
		AccountActionExtenderActivateProvenAddressV4,
		AccountActionExtenderActivateProvenAddressV6,
	),
	newAccountActionAddressRetention(
		AccountActionStripeAddressWindow,
		AccountActionStripeTrialStartAddress,
		AccountActionStripePurchaseStartAddress,
	),
}

func newAccountActionAddressRetention(window time.Duration, actions ...string) *accountActionAddressRetention {
	quoted := make([]string, 0, len(actions))
	for _, action := range actions {
		quoted = append(quoted, "'"+action+"'")
	}
	return &accountActionAddressRetention{
		window:  window,
		actions: actions,
		// the actions are code constants written as literals, so the planner
		// proves the partial index network_user_action_attempt_address_time
		// holds every row the delete reads, and reads that index alone
		sql: fmt.Sprintf(
			`
			DELETE FROM network_user_action_attempt
			WHERE network_user_action_attempt_id IN (
				SELECT network_user_action_attempt_id
				FROM network_user_action_attempt
				WHERE action IN (%s) AND create_time < $1
				ORDER BY create_time
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			)
			`,
			strings.Join(quoted, ", "),
		),
	}
}

// The window an address-keyed action is counted in and kept for; false for an
// action that is not keyed by an address.
func AccountActionAddressWindow(action string) (time.Duration, bool) {
	for _, retention := range accountActionAddressRetentions {
		for _, addressAction := range retention.actions {
			if addressAction == action {
				return retention.window, true
			}
		}
	}
	return 0, false
}

// Removes the attempts of the budgets keyed by a hash of the caller's address
// that are past their window at now, oldest first, in bounded batches for at
// most retentionRunBudget; the next run continues a backlog. The hourly
// account expiry (taskworker RemoveExpiredAuthCodes) runs it, so an attempt
// of a one-hour budget is kept at most two hours and one of a day's budget at
// most 25 hours; both were 49.
func RemoveExpiredAddressActionAttempts(ctx context.Context, now time.Time) (removedCount int64) {
	deadline := time.Now().Add(retentionRunBudget)
	for _, retention := range accountActionAddressRetentions {
		minTime := now.Add(-retention.window).UTC()
		count, _ := removeRetentionBatches(ctx, RetentionTableNetworkUserActionAttempt, retentionBatchSize, deadline, func(tx server.PgTx) int64 {
			tag := server.RaisePgResult(tx.Exec(ctx, retention.sql, minTime, retentionBatchSize))
			return tag.RowsAffected()
		})
		removedCount += count
	}
	return
}
