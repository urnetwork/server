// Retention of the account tables whose rows end: issued password reset
// codes, the device-add rate limit's history and released network names'
// cool-downs. Each is deleted well past the last reader that counts it. A
// reset code's address is cleared as soon as the code ends. Functions are safe
// concurrently.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A reset code is valid 4 hours after it was issued (AuthPasswordSet,
// UserAuthCodeSettings.ResetCodeTimeout), and issuing a new one marks the
// user's earlier codes used, so a week past issue no reader can match it.
// Sending a live code again (auth_code_resend.go) keeps its issue time.
const UserAuthResetRetention = 7 * 24 * time.Hour

// Device adds are counted over NetworkAddLimitTimeout (30 minutes).
const DeviceAddHistoryRetention = 7 * 24 * time.Hour

// A released name is refused only until its cool_down_until; after it the row
// answers nothing. Kept a week past it.
const NetworkNameReclaimRetention = 7 * 24 * time.Hour

var userAuthResetRetention = newTimeOrderedRetention(
	RetentionTableUserAuthReset,
	"user_auth_reset_id",
	"reset_time",
)

// device_add_history is keyed by (network_id, add_time, device_add_id) and holds
// a row per device add; its rows are read whole.
var deviceAddHistoryRetention = newScannedRetention(RetentionTableDeviceAddHistory, "add_time")

// network_name_reclaim is keyed by the released name, one row per name.
var networkNameReclaimRetention = newScannedRetention(RetentionTableNetworkNameReclaim, "cool_down_until")

// Removes the reset codes issued before minTime.
func RemoveExpiredUserAuthResets(ctx context.Context, minTime time.Time) (removedCount int64) {
	removedCount, _ = userAuthResetRetention.RemoveBefore(ctx, minTime, retentionBatchSize, time.Now().Add(retentionRunBudget))
	return
}

// Clears the address of the reset codes sent before now less their timeout
// (UserAuthCodeSettings.ResetCodeTimeout): a code that has ended is never sent
// again, so its row keeps the keyed hash of its address no longer than the
// code lives (owner 2026-12-10: keep nothing longer than needed). A code that
// is used or replaced loses it then (auth_code_resend.go). The codes that keep
// one are read through their partial index, oldest first, a batch to a
// transaction, until a batch comes back short or the run's budget ends.
func ClearEndedResetCodeAddresses(ctx context.Context, now time.Time) (clearedCount int64) {
	cutoff := now.Add(-DefaultUserAuthCodeSettings().ResetCodeTimeout)
	deadline := time.Now().Add(retentionRunBudget)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE user_auth_reset
					SET user_auth_hash = NULL
					WHERE user_auth_reset_id IN (
						SELECT user_auth_reset_id
						FROM user_auth_reset
						WHERE user_auth_hash IS NOT NULL AND reset_time < $1
						ORDER BY reset_time
						LIMIT $2
						FOR UPDATE SKIP LOCKED
					)
				`,
				cutoff.UTC(),
				retentionBatchSize,
			))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		clearedCount += batchCount
		if batchCount < int64(retentionBatchSize) || !time.Now().Before(deadline) {
			return
		}
	}
}

// Removes the device adds made before minTime.
func RemoveExpiredDeviceAddHistory(ctx context.Context, minTime time.Time) (removedCount int64) {
	removedCount, _ = deviceAddHistoryRetention.RemoveBefore(ctx, minTime, retentionBatchSize, time.Now().Add(retentionRunBudget))
	return
}

// Removes the released names whose cool-down ended before minTime.
func RemoveExpiredNetworkNameReclaims(ctx context.Context, minTime time.Time) (removedCount int64) {
	removedCount, _ = networkNameReclaimRetention.RemoveBefore(ctx, minTime, retentionBatchSize, time.Now().Add(retentionRunBudget))
	return
}
