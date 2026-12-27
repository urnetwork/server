package session

import (
	"errors"
	"fmt"
	"time"
)

// A terminal's sign-in (ByJwt.Terminal): what a person lets `ur` have on the
// consent page, once they compared the code of their terminal, for the few acts
// that the server takes from the person's own sign-in alone (POST
// /auth/terminal-sign-in). They sign in on that page in any way they have
// (Google, Apple, Microsoft, X, a wallet, an address), so `ur` never sees how.
//
//	may      what the person may, in the network they were signed in to, and in
//	         another network of theirs by POST /auth/network-switch, which hands
//	         the end on
//	ends     at its exp, some minutes after the consent, with no grace: neither
//	         reject_expired nor AcceptUntil nor the clock leeway extends it. `ur`
//	         ends its session earlier, with the command
//	since    its create_time is that of the sign-in that allowed it, so what
//	         changed the person's credentials since then refuses it
//	refused  every route but the ones that `ur`'s own commands ask for
//	         (api/route_terminal_sign_in.go), so whatever would outlive that end
//	         as a sign-in, or approve another one: its renewal, a sign-in code, a
//	         client, a way to sign in and the consent page's approvals
//
// A client credential is never made from one, so none carries the claim.

// The code of a refusal of what a terminal's sign-in can't do. The apps and `ur`
// read it, never the message.
const TerminalSignInCode = "terminal_sign_in"

// The refusal of what a terminal's sign-in can't do: 403 with
// {"error": ..., "code": "terminal_sign_in"}.
func TerminalSignInRefused() error {
	return sessionError(TerminalSignInCode)
}

// Makes credential, minted now and not signed, a terminal's sign-in that ends at
// end. An end that is past, or later than the credential's own, is refused.
func (self *ByJwt) EndTerminalSignIn(end time.Time) error {
	if self.ClientId != nil || self.StrictExp || self.LagGuest || self.ExpiresAt == nil {
		return errors.New("not a person's own sign-in")
	}
	// a token's times are whole seconds: rounded down, never past end
	end = end.UTC().Truncate(time.Second)
	if !self.IssuedAt.Time.Before(end) || self.ExpiresAt.Time.Before(end) {
		return fmt.Errorf("a terminal's sign-in can't end at %s", end.Format(time.RFC3339))
	}
	self.Terminal = true
	self.ExpiresAt.Time = end
	return nil
}

// The end that a terminal's sign-in hands on to one made from it, nil for any
// other credential.
func (self *ByJwt) TerminalEnd() *time.Time {
	if !self.Terminal || self.ExpiresAt == nil {
		return nil
	}
	end := self.ExpiresAt.Time
	return &end
}

// A terminal's sign-in ends at its exp (the file header).
func validateTerminalSignIn(byJwt *ByJwt, now time.Time) error {
	if byJwt.ExpiresAt == nil || byJwt.ClientId != nil {
		return rejectByJwtClaims(AuthRejectionMissingClaims, "a terminal's sign-in requires exp and names no client")
	}
	if !now.Before(byJwt.ExpiresAt.Time) {
		return rejectByJwt(AuthRejectionExpired, "a terminal's sign-in ended")
	}
	return nil
}

// Whether the token's claims, read without verifying it, make it a terminal's
// sign-in (ByJwtTeamSsoUnverified).
func ByJwtTerminalUnverified(jwtStr string) bool {
	byJwt := byJwtClaimsUnverified(jwtStr)
	return byJwt != nil && byJwt.Terminal
}
