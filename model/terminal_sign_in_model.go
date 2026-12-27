package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// What POST /auth/terminal-sign-in (controller/terminal_sign_in_controller.go)
// reads and writes.

// The scopes of the admin token that opens a terminal's sign-in
// (oauth/urcli_sign_in.go). `ur` asks for the first; the second is what the same
// consent becomes where the person who gave it was signed in by their team's
// IdP, so that the sign-in it opens is one of that team alone too. No API key and
// no OAuth client can have either: their scopes are lists of their own.
const (
	AdminTokenScopeSignIn     = "sign_in"
	AdminTokenScopeSignInTeam = "sign_in_team"
)

// The kind a terminal's sign-in is listed with among the person's sessions.
const TerminalSignInSessionKind = "terminal"

// Mints userId a sign-in to networkId that a terminal of theirs has until end
// (session/terminal_sign_in.go), nil where they have none there. viaIdp says that
// the consent came from a sign-in of the team's own IdP; a team that takes its
// IdP alone refuses every other with ErrNetworkSsoRequired. signInTime is when
// they signed in to allow it: a password reset or a sign-out everywhere since
// then refuses it with session.ErrByJwtInactive.
func MintTerminalSignIn(ctx context.Context, userId server.Id, networkId server.Id, viaIdp bool, signInTime time.Time, end time.Time) (string, *NetworkSignIn, error) {
	return mintNetworkSignIn(ctx, userId, networkId, TerminalSignInSessionKind, viaIdp, false, &terminalSignInTimes{signIn: signInTime, end: end})
}

// Spends the admin token's one use on a terminal's sign-in. False where it was
// spent before: the sign-in that it opened is stored nowhere and never answered
// again.
func SpendTerminalSignIn(ctx context.Context, use *session.AdminCommandUse, now time.Time) (first bool, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		_, first, returnErr = ClaimAdminTokenUseInTx(ctx, tx, use, now)
		if returnErr == nil && first {
			server.Raise(StoreAdminTokenUseResultInTx(ctx, tx, use.Jti, nil))
		}
	})
	return
}
