package model

import (
	"fmt"

	"github.com/urnetwork/server/session"
)

type AuthJwt struct {
	AuthType AuthType
	UserAuth string
	UserName string
	// the X handle, without "@", of an X token; "" for the other providers.
	// A new account's network name starts from it (xHandleNetworkName).
	XUsername string
	// the provider's stable id of the account, which a sign-in row keeps as
	// its provider_sub (handleLoginParsedAuthJwtWithStore): the `sub` of a
	// Google or Apple token, an X account's id. Only a verified token has one
	// (ParseAuthJwt), so a stored token re-read unverified never binds a row.
	// "" for Microsoft, whose `sub` differs for each app registration.
	Subject string
	// what the token is known by where it is used once (sign_in_token_use.go).
	// Only a verified token has it (ParseAuthJwt).
	SignInToken *session.SignInToken
}

// ParseAuthJwt verifies a provider's identity token and reads whose it is.
func ParseAuthJwt(authJwt string, authJwtType AuthType) (*AuthJwt, error) {
	parsed, err := parseAuthJwtIdentity(authJwt, authJwtType)
	if err != nil {
		return nil, err
	}
	parsed.SignInToken, err = session.ReadSignInToken(authJwt)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func parseAuthJwtIdentity(authJwt string, authJwtType AuthType) (*AuthJwt, error) {
	switch authJwtType {
	case AuthTypeApple:
		appleJwt, err := session.ParseAppleJwt(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeApple,
			UserAuth: appleJwt.UserAuth,
			UserName: appleJwt.UserName,
			Subject:  ssoProviderSub(appleJwt.Subject),
		}, nil
	case AuthTypeGoogle:
		googleJwt, err := session.ParseGoogleJwt(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeGoogle,
			UserAuth: googleJwt.UserAuth,
			UserName: googleJwt.UserName,
			Subject:  ssoProviderSub(googleJwt.Subject),
		}, nil
	case AuthTypeMicrosoft:
		microsoftJwt, err := session.ParseMicrosoftJwt(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeMicrosoft,
			UserAuth: microsoftJwt.UserAuth,
			UserName: microsoftJwt.UserName,
		}, nil
	case AuthTypeX:
		xJwt, err := session.ParseXJwt(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType:  AuthTypeX,
			UserAuth:  xJwt.UserAuth,
			UserName:  xJwt.UserName,
			XUsername: xJwt.Username,
			Subject:   ssoProviderSub(xJwt.UserId),
		}, nil
	}
	return nil, fmt.Errorf("Unknown auth type: %s", authJwtType)
}

func ParseAuthJwtUnverified(authJwt string, authJwtType AuthType) (*AuthJwt, error) {
	switch authJwtType {
	case AuthTypeApple:
		appleJwt, err := session.ParseAppleJwtUnverified(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeApple,
			UserAuth: appleJwt.UserAuth,
			UserName: appleJwt.UserName,
		}, nil
	case AuthTypeGoogle:
		googleJwt, err := session.ParseGoogleJwtUnverified(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeGoogle,
			UserAuth: googleJwt.UserAuth,
			UserName: googleJwt.UserName,
		}, nil
	case AuthTypeMicrosoft:
		microsoftJwt, err := session.ParseMicrosoftJwtUnverified(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType: AuthTypeMicrosoft,
			UserAuth: microsoftJwt.UserAuth,
			UserName: microsoftJwt.UserName,
		}, nil
	case AuthTypeX:
		xJwt, err := session.ParseXJwtUnverified(authJwt)
		if err != nil {
			return nil, err
		}
		return &AuthJwt{
			AuthType:  AuthTypeX,
			UserAuth:  xJwt.UserAuth,
			UserName:  xJwt.UserName,
			XUsername: xJwt.Username,
		}, nil
	}
	return nil, fmt.Errorf("Unknown auth type: %s", authJwtType)
}
