package model

// SSO sign-ins keyed by the provider's subject.
//
// A provider can give an email to another account (an organization deletes a
// user and creates another with the same address), so an identity token's
// verified email alone does not prove it is the account that signed in
// before. Each network_user_auth_sso row keeps the provider's stable id of the
// account, its subject (AuthJwt.Subject), as provider_sub
// (handleLoginParsedAuthJwtWithStore):
//   - a row added from a verified token keeps the token's subject;
//   - a row from before subjects were kept, or from a stored token re-read
//     unverified, has none, and records the subject of its next sign-in;
//   - a sign-in whose email has the provider's row with another subject is
//     refused, and logged;
//   - a sign-in whose email has no row of the provider signs in to the
//     account whose row keeps its subject, so an account whose email changed
//     at the provider still signs in to its account.
//
// Microsoft tokens carry no subject here: Microsoft's `sub` differs for each
// app registration, so a token from another of our clients would not match.

import (
	"context"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The width of network_user_auth_sso.provider_sub.
const ssoProviderSubMaxLength = 256

// ssoProviderSub is the subject a row keeps. A longer one, which no provider
// issues, binds nothing.
func ssoProviderSub(subject string) string {
	if ssoProviderSubMaxLength < len(subject) {
		return ""
	}
	return subject
}

// ssoSubjectRefusedMessage answers a sign-in whose subject is not the one the
// account's sign-in with that provider and email keeps. The provider says the
// email now belongs to another of its accounts; retrying does not help.
const ssoSubjectRefusedMessage = "This sign in does not match the account that uses this email. Contact support@ur.io for help."

func ssoSubjectRefusedLoginResult() *AuthLoginResult {
	return &AuthLoginResult{
		Error: &AuthLoginResultError{
			Message: ssoSubjectRefusedMessage,
		},
	}
}

// logSsoSubjectRefused logs a refused sign-in by its provider and the account
// it was refused for, never the email or the subjects.
func logSsoSubjectRefused(authType AuthType, userId server.Id, reason string) {
	glog.Infof("[auth]sso subject refused (type=%q user=%s): %s\n", authType, userId, reason)
}

// ssoSubjectUserId is the only account among the provider's rows that keep a
// subject. Several accounts with the subject (one person who signed up twice
// with two emails) is no match, and the sign-in goes on by its email as before.
func ssoSubjectUserId(ssoAuths []NetworkUserSsoAuth) *server.Id {
	var only *server.Id
	for _, ssoAuth := range ssoAuths {
		if ssoAuth.UserId == nil {
			continue
		}
		if only == nil {
			userId := *ssoAuth.UserId
			only = &userId
		} else if *only != *ssoAuth.UserId {
			return nil
		}
	}
	return only
}

// getSsoAuthsByProviderSub is the provider's rows that keep the subject.
func getSsoAuthsByProviderSub(
	ctx context.Context,
	authType SsoAuthType,
	providerSub string,
) ([]NetworkUserSsoAuth, error) {
	var ssoAuths []NetworkUserSsoAuth
	server.Db(ctx, func(conn server.PgConn) {
		ssoAuths = nil
		result, err := conn.Query(
			ctx,
			`
				SELECT
					user_id,
					auth_type,
					user_auth,
					provider_sub
				FROM network_user_auth_sso
				WHERE auth_type = $1 AND provider_sub = $2
			`,
			authType,
			providerSub,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				ssoAuth := NetworkUserSsoAuth{}
				server.Raise(result.Scan(
					&ssoAuth.UserId,
					&ssoAuth.AuthType,
					&ssoAuth.UserAuth,
					&ssoAuth.ProviderSub,
				))
				ssoAuths = append(ssoAuths, ssoAuth)
			}
		})
	})
	return ssoAuths, nil
}

// recordSsoProviderSub keeps the subject on the account's row for the provider
// and email when the row has none, and answers the row's subject after: the
// one recorded, or the one a concurrent sign-in recorded first. nil when the
// row is gone.
func recordSsoProviderSub(
	ctx context.Context,
	userId server.Id,
	authType SsoAuthType,
	userAuth string,
	providerSub string,
) (stored *string) {
	server.Tx(ctx, func(tx server.PgTx) {
		stored = nil
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_user_auth_sso
				SET provider_sub = $4
				WHERE
					user_id = $1 AND
					auth_type = $2 AND
					user_auth = $3 AND
					provider_sub IS NULL
			`,
			userId,
			authType,
			userAuth,
			providerSub,
		))
		result, err := tx.Query(
			ctx,
			`
				SELECT provider_sub
				FROM network_user_auth_sso
				WHERE
					user_id = $1 AND
					auth_type = $2 AND
					user_auth = $3
			`,
			userId,
			authType,
			userAuth,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&stored))
			}
		})
	})
	return
}
