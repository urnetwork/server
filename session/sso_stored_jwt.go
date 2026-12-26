package session

// What the server stores of a provider's identity token (network_user.auth_jwt
// and network_user_auth_sso.auth_jwt): the provider's id of the account and its
// email, in a JWT that is not signed. The provider itself is the row's
// auth_type. The token as presented also holds the person's name, the address of
// their picture and, until it expires, a sign-in; none of it is read again, so
// none of it is stored.
//
// It stays a JWT because the readers of the column, released ones among them,
// read it with the Parse<Provider>JwtUnverified functions. It never signs in:
// each Parse<Provider>Jwt takes one signing method, and "none" is not it.

import (
	"errors"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// StoredSsoJwt is what the server stores of an identity token that was verified
// when it was presented. Given what it returned before, it returns the same.
func StoredSsoJwt(jwtStr string) (string, error) {
	claims := gojwt.MapClaims{}
	// the parser's own errors can quote the token
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, claims); err != nil {
		return "", errors.New("Malformed jwt.")
	}
	email, ok := claims["email"].(string)
	if !ok {
		return "", errors.New("Malformed jwt.")
	}
	return NewStoredSsoJwt(ssoSubject(claims), email)
}

// NewStoredSsoJwt is the stored form of an account's subject at its provider
// ("" for none) and its email.
func NewStoredSsoJwt(subject string, email string) (string, error) {
	claims := gojwt.MapClaims{
		"email": email,
	}
	if subject != "" {
		claims["sub"] = subject
	}
	return gojwt.NewWithClaims(gojwt.SigningMethodNone, claims).SignedString(gojwt.UnsafeAllowNoneSignatureType)
}
