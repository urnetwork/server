package session

import (
	gojwt "github.com/golang-jwt/jwt/v5"
)

// A sign-in that a team's IdP gave (ByJwt.TeamSso, §7.6) is the person's in that
// team alone: an IdP answers for its own team's people there, never for the
// accounts they have. So it is no sign-in for what belongs to the person beside
// the team: their ways to sign in, their address and recovery words, their other
// networks, joining or making another team, and deleting the account
// (api/route_team_sign_in.go). For those the person signs in to their own
// account.

// The code of a refusal that the person's own sign-in lifts. The apps read it,
// never the message.
const OwnSignInCode = "own_sign_in"

// The refusal of an act that asks for the person's own sign-in: 403 with
// {"error": ..., "code": "own_sign_in"}. Never 401, which the apps take for a
// revoked sign-in.
func OwnSignInRequired() error {
	return sessionError(OwnSignInCode)
}

// The token's claims, read without verifying it; nil for no token. A caller
// refuses nothing on their word alone: it verifies a token that says so, and one
// that does not cannot be one, since a changed claim breaks its signature.
func byJwtClaimsUnverified(jwtStr string) *ByJwt {
	if byJwt := defaultByJwtKeyring.verifiedClaims(jwtStr); byJwt != nil {
		return byJwt
	}
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return nil
	}
	return byJwt
}

// Whether the token's claims, read without verifying it, make it a sign-in of a
// team's IdP or a credential made from one.
func ByJwtTeamSsoUnverified(jwtStr string) bool {
	byJwt := byJwtClaimsUnverified(jwtStr)
	return byJwt != nil && byJwt.TeamSso
}
