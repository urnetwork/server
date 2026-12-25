package session

import (
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
)

// A limited sign-in (AUTH.md §4) does the everyday things of an account and is
// refused the acts that ask for a recent sign-in: setting up a device, making a
// key or another credential, changing how the person signs in, deleting the
// account or a team, and moving money or changing where it is paid
// (api/route_limited.go). It is a network credential, or the client credential
// of a client made from one, that
//
//   - carries the limited claim (ByJwt.Limited), which POST
//     /auth/network-refresh sets when asked, or
//   - was first made before sidecar.yml's full_sign_ins_since. A renewal, a
//     sign-in code and a client keep that first time (ByJwt.CreateTime).
//
// Nothing turns a limited credential into a full one. Only a sign-in makes a
// full one: a password, a code sent to the person's address, an SSO, a wallet or
// a seed phrase.
//
// A sidecar's own credential (strict_exp), an API key, a one-command admin token
// and an OAuth client's token are no sign-ins, so none of them is ever limited.

// The code of a refusal that a new sign-in lifts. The apps read it, never the
// message.
const SignInAgainCode = "sign_in_again"

// The refusal of an act that asks for a recent sign-in: 403 with
// {"error": ..., "code": "sign_in_again"}. Never 401, which the apps take for a
// revoked sign-in.
func SignInAgainRequired() error {
	return sessionError(SignInAgainCode)
}

// Whether the credential is a limited sign-in.
func (self *ByJwt) LimitedSignIn() bool {
	if self.StrictExp {
		return false
	}
	if self.Limited {
		return true
	}
	since, ok := server.CurrentSidecarConfig().FullSignInsSince(server.NowUtc())
	return ok && self.CreateTime.Before(since)
}

// Whether the caller's credential is a limited sign-in: never an API key's, an
// admin token's or an OAuth client's.
func (self *ClientSession) LimitedSignIn() bool {
	return self.ByJwt != nil && !self.ApiKeyAuthenticated && !self.UnsignedIdentity && self.ByJwt.LimitedSignIn()
}

// Whether the token's claims, read without verifying it, make it a limited
// sign-in. A token that says so is verified before anything is refused on its
// word, and one that does not cannot be one, since a changed claim breaks its
// signature. The keyring's verified claims of the token answer without a decode.
func ByJwtLimitedSignInUnverified(jwtStr string) bool {
	if byJwt := defaultByJwtKeyring.verifiedClaims(jwtStr); byJwt != nil {
		return byJwt.LimitedSignIn()
	}
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return false
	}
	return byJwt.LimitedSignIn()
}
