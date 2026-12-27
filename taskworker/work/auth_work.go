package work

import (
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"

	// "github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
)

type RemoveExpiredAuthCodesArgs struct {
}

type RemoveExpiredAuthCodesResult struct {
}

// Each account expiry below is bounded by its own run budget (about 30 s while
// a backlog drains), so the run stays well inside this.
const removeExpiredAuthCodesMaxTime = 10 * time.Minute

func ScheduleRemoveExpiredAuthCodes(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredAuthCodes,
		&RemoveExpiredAuthCodesArgs{},
		clientSession,
		task.RunOnce("remove_expired_auth_codes"),
		task.RunAt(server.NowUtc().Add(1*time.Hour)),
		task.MaxTime(removeExpiredAuthCodesMaxTime),
	)
}

// The hourly account expiry: auth codes and verify codes, then the rate limit
// histories and the codes and cool-downs that end, each past the longest
// reader of its rows, and the address a reset code keeps once the code ends.
// Deleted rows are counted by table (urnetwork_retention_deleted_rows_total),
// not logged per row.
func RemoveExpiredAuthCodes(
	removeExpiredAuthCodes *RemoveExpiredAuthCodesArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredAuthCodesResult, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()
	minTime := now.Add(-24 * time.Hour)
	authCodeCount := model.RemoveExpiredAuthCodes(ctx, minTime)
	glog.Infof("[authw]removed %d auth codes.\n", authCodeCount)
	model.RemoveExpiredVerifyCodes(ctx, minTime)
	model.ClearEndedTeamLaunchNotices(ctx)

	attemptCount := model.RemoveExpiredAccountActionAttempts(ctx, now.Add(-model.AccountActionAttemptRetention))
	// the budgets keyed by an address hash keep their attempts only for
	// their window (owner, 2026-12-10)
	attemptCount += model.RemoveExpiredAddressActionAttempts(ctx, now)
	createAttemptCount := model.RemoveExpiredNetworkCreateAttempts(ctx, now.Add(-model.NetworkCreateAttemptRetention))
	resetCount := model.RemoveExpiredUserAuthResets(ctx, now.Add(-model.UserAuthResetRetention))
	// a reset code keeps the address it was sent to only while it lives
	resetAddressCount := model.ClearEndedResetCodeAddresses(ctx, now)
	deviceAddCount := model.RemoveExpiredDeviceAddHistory(ctx, now.Add(-model.DeviceAddHistoryRetention))
	nameReclaimCount := model.RemoveExpiredNetworkNameReclaims(ctx, now.Add(-model.NetworkNameReclaimRetention))
	// §7.8's credentials end at their expiry (§2.8 api-11); each is a no-op in a
	// binary that does not link its group
	authKeyCount := model.RemoveExpiredNetworkAuthKeys(ctx, now)
	// §7.6's past sign-in keys, a day after the next one took over
	idpKeyCount := model.RemoveExpiredNetworkIdpKeys(ctx, now)
	apiKeyCount := model.RemoveExpiredApiKeys(ctx, now)
	// admin tokens' uses, an hour past their tokens' exp (§2.8 api-11)
	adminTokenUseCount := model.RemoveOldAdminTokenUses(ctx, now.Add(-model.DefaultAdminTokenUseSettings().Retention))
	// server-gated approvals' uses, a day past their decisions' not_after (§2.8 api-10)
	approvalUseCount := removeExpiredApprovalUses(ctx, now)
	if 0 < attemptCount+createAttemptCount+resetCount+resetAddressCount+deviceAddCount+nameReclaimCount+authKeyCount+idpKeyCount+apiKeyCount+adminTokenUseCount+approvalUseCount {
		glog.Infof(
			"[authw]removed %d account action attempts, %d network create attempts, %d reset codes, %d reset code addresses, %d device adds, %d name cool-downs, %d auth keys, %d IdP keys, %d api keys, %d admin token uses, %d approval uses\n",
			attemptCount,
			createAttemptCount,
			resetCount,
			resetAddressCount,
			deviceAddCount,
			nameReclaimCount,
			authKeyCount,
			idpKeyCount,
			apiKeyCount,
			adminTokenUseCount,
			approvalUseCount,
		)
	}
	return &RemoveExpiredAuthCodesResult{}, nil
}

func RemoveExpiredAuthCodesPost(
	removeExpiredAuthCodes *RemoveExpiredAuthCodesArgs,
	removeExpiredAuthCodesResult *RemoveExpiredAuthCodesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveExpiredAuthCodes(clientSession, tx)
	return nil
}
