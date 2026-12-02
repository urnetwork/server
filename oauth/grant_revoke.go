package oauth

// A credential rotation ends the user's grants.
//
// A password reset, a sign-out-all and an account handed to the verifier of
// its address each set the user's credential_change_time, and every token
// created before it is refused. The applications the user approved before it
// end too: in the rotation's transaction the remembered consents go, so each
// application asks again; unredeemed codes go; and every refresh token is
// revoked (model.RevokeUserGrantsInTx, which model runs in the rotation's
// transaction: oauth imports model, so model cannot import oauth). Access
// tokens already issued run out within AccessTokenDuration.
//
// The rotation holds the network's session lifecycle lock exclusively, and an
// approval holds it shared (Authorize), so an approval either commits before
// the rotation and is revoked by it, or waits and is refused. A code exchange
// or a refresh that runs across the rotation can still write a refresh token
// after it; each grant keeps the time it was approved, so that token is
// refused at its first use, as is every code and refresh token of a grant
// approved before the rotation (RedeemAuthorizationCode, RotateRefreshToken).

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Reports whether a credential or grant of the user dated credentialTime is
// still current: the user exists, and no credential rotation came after it.
// The same rule refuses a token created before the rotation
// (session.ValidateByJwtState).
//
// A team member's edge login names its membership, not its user (edge_login.go's
// authorizeEdgeVisitor), so where MG6's network_member is linked an id that is a
// membership's reads its user's rotation, as the member's own credential is
// checked (session's validateMemberByJwtStateQuery). A removed membership names
// no user, and its code is refused.
func credentialCurrentInTx(ctx context.Context, tx server.PgTx, userId server.Id, credentialTime time.Time) bool {
	var credentialChangeTime time.Time
	found := false
	query := `
		SELECT credential_change_time
		FROM network_user
		WHERE user_id = $1
		`
	if server.SidecarMg6Linked() {
		query = `
		SELECT credential_change_time
		FROM network_user
		WHERE user_id = COALESCE((SELECT user_id FROM network_member WHERE member_id = $1), $1)
		`
	}
	result, err := tx.Query(
		ctx,
		query,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			found = true
			server.Raise(result.Scan(&credentialChangeTime))
		}
	})
	return found && !credentialTime.Before(credentialChangeTime)
}
