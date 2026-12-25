package model

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type AccountPreferencesSetArgs struct {
	ProductUpdates bool `json:"product_updates"`
	// the address product updates go to, for a network with no email login
	// (sdk NewProductUpdatesSetArgs): it comes with the tick turned on and its
	// consent, and is mailed only once confirmed. "" leaves the address on
	// file alone.
	ProductUpdatesEmail string `json:"product_updates_email,omitempty"`
	// what the person agreed to, recorded with the address
	Consent *ProductUpdatesConsent `json:"consent,omitempty"`
}

// ProductUpdatesConsent is the consent an app records with an address (sdk
// ProductUpdatesConsent); the server adds the time and the country of the
// request's address.
type ProductUpdatesConsent struct {
	// the exact words shown (sdk ProductUpdatesConsentTextVersion)
	TextVersion string `json:"text_version"`
	Platform    string `json:"platform"`
	AppVersion  string `json:"app_version"`
	Locale      string `json:"locale"`
	// settings or prompt
	Surface string `json:"surface"`
}

type AccountPreferencesSetResult struct {
	// the preferences after the change (the settings screen's change only)
	Preferences *AccountPreferencesGetResult `json:"preferences,omitempty"`
	// a refused address or consent, with the preferences as they are
	Error *AccountPreferencesSetError `json:"error,omitempty"`
}

type AccountPreferencesSetError struct {
	// empty, invalid, consent_required, rate_limited, email_login
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func AccountPreferencesSet(
	preferencesSet *AccountPreferencesSetArgs,
	session *session.ClientSession,
) (*AccountPreferencesSetResult, error) {
	server.Tx(session.Ctx, func(tx server.PgTx) {
		AccountPreferencesSetInTx(tx, session.Ctx, session.ByJwt.NetworkId, preferencesSet.ProductUpdates)
	})

	result := &AccountPreferencesSetResult{}
	return result, nil
}

// AccountPreferencesSetInTx is AccountPreferencesSet in the caller's
// transaction.
func AccountPreferencesSetInTx(tx server.PgTx, ctx context.Context, networkId server.Id, productUpdates bool) {
	// a network with no preferences row reads as off
	wasOn := false
	result, err := tx.Query(
		ctx,
		`SELECT product_updates FROM account_preferences WHERE network_id = $1 FOR UPDATE`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&wasOn))
		}
	})
	if wasOn != productUpdates {
		recordAccountChangeInTx(ctx, tx, networkId, AccountChangeTrail{
			Change:   AccountChangeProductUpdatesEmail,
			Previous: accountChangeSwitch(wasOn),
			New:      accountChangeSwitch(productUpdates),
		})
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates)
			VALUES ($1, $2)
			ON CONFLICT (network_id) DO UPDATE SET product_updates = $2
		`,
		networkId,
		productUpdates,
	))
}

// AddAccountPreferencesInTx writes the product-updates preference of a network
// that has none, and leaves any other as it is.
func AddAccountPreferencesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, productUpdates bool) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates)
			VALUES ($1, $2)
			ON CONFLICT (network_id) DO NOTHING
		`,
		networkId,
		productUpdates,
	))
}

// AccountPreferencesSetForNetwork writes the product-updates preference for a
// network with no session (a sign-up that still awaits verification has no jwt
// yet). The Brevo sync is scheduled by the controller once the network can act.
func AccountPreferencesSetForNetwork(ctx context.Context, networkId server.Id, productUpdates bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO account_preferences (network_id, product_updates)
				VALUES ($1, $2)
				ON CONFLICT (network_id) DO UPDATE SET product_updates = $2
			`,
			networkId,
			productUpdates,
		))
	})
}

// AccountProductUpdatesUnsubscribeForEmail turns product updates off for
// every network the address signs in to, recording the unsubscribe as the
// preference's source (the campaigns' consent evidence). Returns the networks.
func AccountProductUpdatesUnsubscribeForEmail(ctx context.Context, userEmail string, now time.Time) (networkIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		networkIds = AccountProductUpdatesUnsubscribeForEmailInTx(tx, ctx, userEmail, now)
	})
	return
}

// AccountProductUpdatesUnsubscribeForEmailInTx is
// AccountProductUpdatesUnsubscribeForEmail in the caller's transaction. An
// address can sign in to one network in several ways (a password and a
// provider, or two providers); the network counts once. Sign-ins are kept in
// lower case (NormalUserAuth), and a report may spell the address otherwise.
func AccountProductUpdatesUnsubscribeForEmailInTx(tx server.PgTx, ctx context.Context, userEmail string, now time.Time) (networkIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
			SELECT
				network.network_id,
				false,
				'unsubscribe',
				$2::timestamp
			FROM (
				SELECT user_id FROM network_user_auth_sso WHERE user_auth IN ($1::text, lower($1::text))
				UNION
				SELECT user_id FROM network_user_auth_password WHERE user_auth IN ($1::text, lower($1::text))
			) t
			INNER JOIN network ON network.admin_user_id = t.user_id
			ON CONFLICT (network_id) DO UPDATE
			SET
				product_updates = false,
				product_updates_source = 'unsubscribe',
				product_updates_source_time = $2::timestamp
			RETURNING network_id
		`,
		strings.TrimSpace(userEmail),
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			server.Raise(result.Scan(&networkId))
			networkIds = append(networkIds, networkId)
		}
	})
	return
}

// UnsubscribeNetworkProductUpdatesInTx turns the network's product updates off
// with an unsubscribe as the source.
func UnsubscribeNetworkProductUpdatesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
			VALUES ($1, false, 'unsubscribe', $2)
			ON CONFLICT (network_id) DO UPDATE
			SET
				product_updates = false,
				product_updates_source = 'unsubscribe',
				product_updates_source_time = $2
		`,
		networkId,
		now,
	))
}

type AccountPreferencesGetResult struct {
	ProductUpdates bool `json:"product_updates"`
	// where product updates go (the settings screen's read)
	ProductUpdatesEmail *ProductUpdatesEmailState `json:"product_updates_email,omitempty"`
}

// ProductUpdatesEmailState is where a network's product updates go: its email
// login, or else the live address on file for them, mailed once confirmed.
type ProductUpdatesEmailState struct {
	EmailLogin bool   `json:"email_login"`
	Email      string `json:"email,omitempty"`
	Confirmed  bool   `json:"confirmed"`
	// RFC 3339; the last confirmation email of an address still waiting
	ConfirmSentAt string `json:"confirm_sent_at,omitempty"`
}

func AccountPreferencesGet(session *session.ClientSession) *AccountPreferencesGetResult {
	var preferences *AccountPreferencesGetResult
	server.Db(session.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			session.Ctx,
			`
			SELECT
					product_updates
			FROM account_preferences
			WHERE
					network_id = $1
		`,
			session.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				preferences = &AccountPreferencesGetResult{}
				server.Raise(result.Scan(
					&preferences.ProductUpdates,
				))
			}
		})
	})
	return preferences
}
