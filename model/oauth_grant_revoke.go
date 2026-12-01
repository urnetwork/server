package model

// The rotation's half of oauth's grants (oauth/grant_revoke.go): a credential
// rotation ends the user's grants in its own transaction. It lives here, beside
// the rotations that call it (AuthPasswordSet, the sign-out-all, the verifier's
// claim), since oauth imports model and model cannot import oauth.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Ends every grant of the user, in the caller's transaction, which holds the
// session lifecycle lock of the user's network exclusively. Returns how many
// approved applications it disconnected.
func RevokeUserGrantsInTx(ctx context.Context, tx server.PgTx, userId server.Id, revokeTime time.Time) (revokedGrantCount int64) {
	consentTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM oauth_consent
		WHERE user_id = $1
		`,
		userId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM oauth_authorization_code
		WHERE user_id = $1 AND redeem_time IS NULL
		`,
		userId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE oauth_refresh_token
		SET revoke_time = $2
		WHERE user_id = $1 AND revoke_time IS NULL
		`,
		userId,
		revokeTime,
	))
	return consentTag.RowsAffected()
}
