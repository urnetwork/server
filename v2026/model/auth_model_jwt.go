package model

import (
	"fmt"

	"github.com/urnetwork/server/v2026/session"
)

type AuthJwt struct {
	AuthType AuthType
	UserAuth string
	UserName string
	// the X handle, without "@", of an X token; "" for the other providers.
	// A new account's network name starts from it (xHandleNetworkName).
	XUsername string
}

func ParseAuthJwt(authJwt string, authJwtType AuthType) (*AuthJwt, error) {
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
