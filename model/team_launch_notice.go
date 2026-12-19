// SPDX-License-Identifier: MPL-2.0

package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A request for this single notice, independent of product updates (QD-2107).
type TeamLaunchNoticeArgs struct {
	Notify bool `json:"notify"`
}

// Only one explicit boolean. In particular a missing or null field cannot
// withdraw consent, and no ordering of duplicate fields can grant it.
func (self *TeamLaunchNoticeArgs) UnmarshalJSON(data []byte) error {
	invalid := errors.New("expected a single boolean notify field")
	decoder := json.NewDecoder(bytes.NewReader(data))
	if first, err := decoder.Token(); err != nil || first != json.Delim('{') {
		return invalid
	}
	if name, err := decoder.Token(); err != nil || name != "notify" {
		return invalid
	}
	value, err := decoder.Token()
	notify, ok := value.(bool)
	if err != nil || !ok {
		return invalid
	}
	if last, err := decoder.Token(); err != nil || last != json.Delim('}') {
		return invalid
	}
	self.Notify = notify
	return nil
}

// A successful withdrawal returns an explicit false. A refusal has no state.
type TeamLaunchNoticeResult struct {
	Notify *bool                       `json:"notify,omitempty"`
	Error  *AccountPreferencesSetError `json:"error,omitempty"`
}

// Only a new request consumes a place in the network's action budget.
type TeamLaunchNoticeSettings struct {
	Limit  int
	Window time.Duration
}

// Match the other daily account changes. Withdrawal is always free.
func DefaultTeamLaunchNoticeSettings() *TeamLaunchNoticeSettings {
	return &TeamLaunchNoticeSettings{Limit: 5, Window: AccountActionDailyWindow}
}

// The account's current sign-in alone may change this request. No address
// lookup, marketing subscription, campaign enrollment or mail dispatch.
func SetTeamLaunchNotice(args *TeamLaunchNoticeArgs, clientSession *session.ClientSession) (*TeamLaunchNoticeResult, error) {
	refused := func(code string, message string) *TeamLaunchNoticeResult {
		return &TeamLaunchNoticeResult{Error: &AccountPreferencesSetError{Code: code, Message: message}}
	}
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	jwt := clientSession.ByJwt
	unauthorized := refused("unauthorized", "Sign in as the account administrator.")
	if jwt.MemberId != nil {
		return unauthorized, nil
	}

	ctx := clientSession.Ctx
	settings := DefaultTeamLaunchNoticeSettings()
	var result *TeamLaunchNoticeResult
	server.Tx(ctx, func(tx server.PgTx) {
		result = unauthorized
		// Serialize changes by network and hold the account and credential
		// rows until commit. Check both the current owner and the token
		// after any wait, including a wait for deletion or key rotation.
		var authType AuthType
		rows, err := tx.Query(ctx, `
			SELECT u.auth_type FROM network n CROSS JOIN network_user u
			WHERE n.network_id = $1 AND u.user_id = $2
			FOR UPDATE OF n FOR SHARE OF u
		`, jwt.NetworkId, jwt.UserId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&authType))
			}
		})
		if authType == "" || !networkAdminInTx(ctx, tx, jwt.UserId, jwt.NetworkId) ||
			session.ValidateByJwtStateInTx(ctx, tx, jwt, false) != nil || jwt.MemberId != nil {
			return
		}
		if authType == AuthTypeGuest {
			result = refused("guest", "Sign in with your account first.")
			return
		}

		if !args.Notify {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE account_preferences SET team_launch_notice_time = NULL
				WHERE network_id = $1 AND team_launch_notice_time IS NOT NULL
			`, jwt.NetworkId))
		} else {
			if Reengagement().Outbound.TeamLaunchNotice != "open" {
				result = refused("off", "Team launch notices are closed.")
				return
			}
			var requested bool
			rows, err := tx.Query(ctx, `
				SELECT 1 FROM account_preferences
				WHERE network_id = $1 AND team_launch_notice_time IS NOT NULL
			`, jwt.NetworkId)
			server.WithPgResult(rows, err, func() { requested = rows.Next() })
			if !requested {
				if err := CheckAndRecordAccountActionRateLimitInTx(ctx, tx, jwt.NetworkId, AccountActionTeamLaunchNotice, settings.Limit, settings.Window); err != nil {
					result = refused("limit", err.Error())
					return
				}
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO account_preferences (network_id, team_launch_notice_time)
					VALUES ($1, $2)
					ON CONFLICT (network_id) DO UPDATE SET team_launch_notice_time = EXCLUDED.team_launch_notice_time
					WHERE account_preferences.team_launch_notice_time IS NULL
				`, jwt.NetworkId, server.NowUtc()))
			}
		}
		result = &TeamLaunchNoticeResult{Notify: &args.Notify}
	}, server.TxReadCommitted)
	return result, nil
}

// At launch or cancellation the hourly account cleanup removes every request
// in bounded batches. A temporary hold keeps requests and accepts withdrawals.
// Deleted accounts lose the entire preference row in network deletion cleanup.
func ClearEndedTeamLaunchNotices(ctx context.Context) (cleared int64) {
	switch Reengagement().Outbound.TeamLaunchNotice {
	case "launched", "cancelled":
	default:
		return
	}
	deadline := time.Now().Add(retentionRunBudget)
	for ctx.Err() == nil {
		var count int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(ctx, `
				UPDATE account_preferences SET team_launch_notice_time = NULL
				WHERE network_id IN (
					SELECT network_id FROM account_preferences
					WHERE team_launch_notice_time IS NOT NULL
					ORDER BY network_id LIMIT $1 FOR UPDATE SKIP LOCKED
				)
			`, retentionBatchSize))
			count = tag.RowsAffected()
		}, server.TxReadCommitted)
		cleared += count
		if count < int64(retentionBatchSize) || !time.Now().Before(deadline) {
			return
		}
	}
	return
}
