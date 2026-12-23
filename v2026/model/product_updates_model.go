package model

import (
	"context"
	"slices"

	"maps"

	"github.com/urnetwork/server/v2026"
	// "github.com/urnetwork/server/v2026/session"
)

// GetProductUpdateUserEmailsForUser is what the product-updates sync mirrors
// to Brevo for a user: the preference of the network the user administers,
// whether the network's marketing is suppressed (a bounce or complaint on any
// campaign, a re-engagement "switched" answer, an operator's
// suppression), whether its sign-up kept the no-marketing outcome
// (network_onboarding.no_marketing; false for a network that never entered
// the onboarding program or whose country was unknown), and the user's email
// logins. A user without a preference row reads as opted out.
func GetProductUpdateUserEmailsForUser(ctx context.Context, userId server.Id) (productUpdates bool, marketingSuppressed bool, noMarketing bool, userEmails []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				account_preferences.product_updates,
				account_preferences.marketing_suppressed_at IS NOT NULL,
				network_onboarding.no_marketing,
				COALESCE(network_onboarding.country, '')
			FROM network
			INNER JOIN account_preferences ON account_preferences.network_id = network.network_id
			LEFT JOIN network_onboarding ON network_onboarding.network_id = network.network_id
			WHERE
				network.admin_user_id = $1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var keptNoMarketing *bool
				// kept only by a row the release before wrote
				var legacyCountry string
				server.Raise(result.Scan(&productUpdates, &marketingSuppressed, &keptNoMarketing, &legacyCountry))
				if keptNoMarketing != nil {
					noMarketing = *keptNoMarketing
				} else {
					outcomes, _ := MailOutcomesForCountry(legacyCountry)
					noMarketing = Onboarding().MailPolicy().NoMarketing(outcomes)
				}
			}
		})

		uniqueUserEmails := map[string]server.Id{}

		result, err = conn.Query(
			ctx,
			`
			SELECT
				user_auth,
				'' AS auth_type
			FROM network_user_auth_sso
			WHERE
				user_id = $1

			UNION ALL

			SELECT
				user_auth,
				network_user_auth_password.auth_type
			FROM network_user_auth_password
			WHERE
				user_id = $1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userAuth string
				var authType UserAuthType
				server.Raise(result.Scan(
					&userAuth,
					&authType,
				))

				if authType == "" {
					_, authType = NormalUserAuthV1(&userAuth)
				}

				if authType == UserAuthTypeEmail {
					uniqueUserEmails[userAuth] = userId
				}
			}
		})

		userEmails = slices.Collect(maps.Keys(uniqueUserEmails))
	})

	return
}

// GetNetworkAdminUserIdInTx is the user whose logins the product-updates sync
// mirrors for the network: its admin. ok = false when the network does not
// exist.
func GetNetworkAdminUserIdInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (userId server.Id, ok bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT admin_user_id
		FROM network
		WHERE network_id = $1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&userId))
			ok = true
		}
	})
	return
}

// ProductUpdatesNetworkAdmin is a network whose admin's logins the
// product-updates sync takes off the lists (its marketing is suppressed, or
// its sign-up kept the no-marketing outcome), and that admin.
type ProductUpdatesNetworkAdmin struct {
	NetworkId   server.Id
	AdminUserId server.Id
}

// ListMarketingSuppressedNetworkAdmins pages through the existing networks
// whose marketing is suppressed, in network id order after `after` (nil for
// the first page).
func ListMarketingSuppressedNetworkAdmins(ctx context.Context, after *server.Id, limit int) (admins []*ProductUpdatesNetworkAdmin) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				account_preferences.network_id,
				network.admin_user_id
			FROM account_preferences
			INNER JOIN network ON network.network_id = account_preferences.network_id
			WHERE
				account_preferences.marketing_suppressed_at IS NOT NULL AND
				($1::uuid IS NULL OR $1::uuid < account_preferences.network_id)
			ORDER BY account_preferences.network_id
			LIMIT $2
			`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				admin := &ProductUpdatesNetworkAdmin{}
				server.Raise(result.Scan(&admin.NetworkId, &admin.AdminUserId))
				admins = append(admins, admin)
			}
		})
	})
	return
}

// ListNoMarketingCountryNetworkAdmins pages through the existing networks
// whose sign-up kept the no-marketing outcome (network_onboarding.no_marketing;
// a row the release before wrote, with no outcome, by its kept country, one of
// `countries`, upper-case alpha-2), in network id order after `after` (nil for
// the first page). One pass reads network_onboarding once, in its key order.
func ListNoMarketingCountryNetworkAdmins(ctx context.Context, countries []string, after *server.Id, limit int) (admins []*ProductUpdatesNetworkAdmin) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_onboarding.network_id,
				network.admin_user_id
			FROM network_onboarding
			INNER JOIN network ON network.network_id = network_onboarding.network_id
			WHERE
				COALESCE(network_onboarding.no_marketing, network_onboarding.country = ANY($1::text[]), false) AND
				($2::uuid IS NULL OR $2::uuid < network_onboarding.network_id)
			ORDER BY network_onboarding.network_id
			LIMIT $3
			`,
			countries,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				admin := &ProductUpdatesNetworkAdmin{}
				server.Raise(result.Scan(&admin.NetworkId, &admin.AdminUserId))
				admins = append(admins, admin)
			}
		})
	})
	return
}

// ----- the initial product-updates sync -----
//
// The initial sync (controller SyncInitialProductUpdates) puts the email
// logins of subscribed users on Brevo's two lists and records each add in a
// marker: network.product_updates_sync for new_networks, and the login row's
// product_updates_sync for network_users. A user is subscribed through a
// network it administers: product updates on, marketing not suppressed, and
// the sign-up's kept outcome not no-marketing (network_onboarding.no_marketing;
// a row the release before wrote by its kept country, not one of the mail
// policy's no-marketing countries). A login left out stays unsynced, so the
// sync adds it if the user subscribes later or the suppression is lifted. The
// sync walks the users in user id order: the markers' indexes lead with the
// marker and the user id.

// ProductUpdatesInitialSyncLogin is one email login the initial sync adds to
// network_users, by its row's key (the table and the auth type, with the user
// id) and the address the row holds.
type ProductUpdatesInitialSyncLogin struct {
	// the row is in network_user_auth_sso, else in network_user_auth_password
	Sso      bool
	AuthType string
	Email    string
}

// ProductUpdatesInitialSyncUser is what the initial sync has left to add for
// one user, read when the sync gets to the user.
type ProductUpdatesInitialSyncUser struct {
	UserId server.Id
	// the subscribed networks the user administers whose new_networks marker
	// is unset: new_networks gets every one of Emails for them
	NetworkIds []server.Id
	// the user's email logins, each address once
	Emails []string
	// the email logins whose network_users marker is unset, while a network
	// the user administers is subscribed
	Logins []*ProductUpdatesInitialSyncLogin
}

// Empty is whether the sync has nothing to add for the user.
func (self *ProductUpdatesInitialSyncUser) Empty() bool {
	return len(self.NetworkIds) == 0 && len(self.Logins) == 0
}

// ListProductUpdatesInitialSyncUserIds lists up to limit users after `after`
// (the zero id for the first), in user id order, with something left for the
// initial sync: a subscribed network with an unset new_networks marker whose
// admin has an email login, or an email login with an unset network_users
// marker of a user with a subscribed network. A user who is not subscribed is
// not listed. Each half walks its marker index from `after` and stops at
// limit, so a page reads about as many rows as lie between it and the last.
func ListProductUpdatesInitialSyncUserIds(ctx context.Context, noMarketingCountries []string, after server.Id, limit int) (userIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT pending.user_id
			FROM (
				(
					SELECT network.admin_user_id AS user_id
					FROM network
					INNER JOIN account_preferences ON account_preferences.network_id = network.network_id
					LEFT JOIN network_onboarding ON network_onboarding.network_id = network.network_id
					WHERE
						network.product_updates_sync = false AND
						$2 < network.admin_user_id AND
						account_preferences.product_updates AND
						account_preferences.marketing_suppressed_at IS NULL AND
						NOT COALESCE(network_onboarding.no_marketing, network_onboarding.country = ANY($1::text[]), false) AND
						(
							EXISTS (
								SELECT 1
								FROM network_user_auth_sso
								WHERE network_user_auth_sso.user_id = network.admin_user_id
							) OR
							EXISTS (
								SELECT 1
								FROM network_user_auth_password
								WHERE
									network_user_auth_password.user_id = network.admin_user_id AND
									network_user_auth_password.auth_type = $4
							)
						)
					ORDER BY network.admin_user_id
					LIMIT $3
				)

				UNION

				(
					SELECT login.user_id
					FROM (
						SELECT network_user_auth_sso.user_id
						FROM network_user_auth_sso
						WHERE
							network_user_auth_sso.product_updates_sync = false AND
							$2 < network_user_auth_sso.user_id

						UNION ALL

						SELECT network_user_auth_password.user_id
						FROM network_user_auth_password
						WHERE
							network_user_auth_password.product_updates_sync = false AND
							$2 < network_user_auth_password.user_id AND
							network_user_auth_password.auth_type = $4
					) login
					WHERE EXISTS (
						SELECT 1
						FROM network
						INNER JOIN account_preferences ON account_preferences.network_id = network.network_id
						LEFT JOIN network_onboarding ON network_onboarding.network_id = network.network_id
						WHERE
							network.admin_user_id = login.user_id AND
							account_preferences.product_updates AND
							account_preferences.marketing_suppressed_at IS NULL AND
							NOT COALESCE(network_onboarding.no_marketing, network_onboarding.country = ANY($1::text[]), false)
					)
					ORDER BY login.user_id
					LIMIT $3
				)
			) pending
			ORDER BY pending.user_id
			LIMIT $3
			`,
			noMarketingCountries,
			after,
			limit,
			string(UserAuthTypeEmail),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userId server.Id
				server.Raise(result.Scan(&userId))
				userIds = append(userIds, userId)
			}
		})
	})
	return
}

// GetProductUpdatesInitialSyncUser reads what the initial sync has left to
// add for the user, as of now. An sso login is an email login when its
// address parses as one; a password login when its auth type is email.
func GetProductUpdatesInitialSyncUser(ctx context.Context, userId server.Id, noMarketingCountries []string) *ProductUpdatesInitialSyncUser {
	user := &ProductUpdatesInitialSyncUser{
		UserId: userId,
	}
	server.Db(ctx, func(conn server.PgConn) {
		subscribed := false
		pendingNetworkIds := []server.Id{}
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network.network_id,
				network.product_updates_sync,
				COALESCE(
					account_preferences.product_updates AND
						account_preferences.marketing_suppressed_at IS NULL,
					false
				) AND
					NOT COALESCE(network_onboarding.no_marketing, network_onboarding.country = ANY($2::text[]), false)
			FROM network
			LEFT JOIN account_preferences ON account_preferences.network_id = network.network_id
			LEFT JOIN network_onboarding ON network_onboarding.network_id = network.network_id
			WHERE network.admin_user_id = $1
			ORDER BY network.network_id
			`,
			userId,
			noMarketingCountries,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var synced bool
				var networkSubscribed bool
				server.Raise(result.Scan(&networkId, &synced, &networkSubscribed))
				if networkSubscribed {
					subscribed = true
					if !synced {
						pendingNetworkIds = append(pendingNetworkIds, networkId)
					}
				}
			}
		})
		if !subscribed {
			return
		}

		pendingLogins := []*ProductUpdatesInitialSyncLogin{}
		result, err = conn.Query(
			ctx,
			`
			SELECT
				true,
				auth_type,
				user_auth,
				product_updates_sync
			FROM network_user_auth_sso
			WHERE user_id = $1

			UNION ALL

			SELECT
				false,
				auth_type,
				user_auth,
				product_updates_sync
			FROM network_user_auth_password
			WHERE user_id = $1

			ORDER BY 1 DESC, 2
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				login := &ProductUpdatesInitialSyncLogin{}
				var synced bool
				server.Raise(result.Scan(&login.Sso, &login.AuthType, &login.Email, &synced))
				email := false
				if login.Sso {
					_, authType := NormalUserAuthV1(&login.Email)
					email = authType == UserAuthTypeEmail
				} else {
					email = UserAuthType(login.AuthType) == UserAuthTypeEmail
				}
				if !email {
					continue
				}
				if !slices.Contains(user.Emails, login.Email) {
					user.Emails = append(user.Emails, login.Email)
				}
				if !synced {
					pendingLogins = append(pendingLogins, login)
				}
			}
		})
		if 0 < len(user.Emails) {
			user.NetworkIds = pendingNetworkIds
		}
		user.Logins = pendingLogins
	})
	return user
}

// SetProductUpdatesInitialSyncMarkersInTx records what Brevo accepted for the
// user: the new_networks marker of each of networkIds, and the network_users
// marker of each login whose row still holds the address that was added. It
// returns whether a network the user administers is still subscribed, read in
// the same transaction: a user who opted out (or was suppressed) after the
// sync read it is on the lists until the per-user sync takes it off, which the
// caller queues.
func SetProductUpdatesInitialSyncMarkersInTx(
	tx server.PgTx,
	ctx context.Context,
	userId server.Id,
	networkIds []server.Id,
	logins []*ProductUpdatesInitialSyncLogin,
	noMarketingCountries []string,
) (subscribed bool) {
	for _, networkId := range networkIds {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network
			SET product_updates_sync = true
			WHERE network_id = $1 AND admin_user_id = $2
			`,
			networkId,
			userId,
		))
	}
	for _, login := range logins {
		if login.Sso {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE network_user_auth_sso
				SET product_updates_sync = true
				WHERE user_id = $1 AND auth_type = $2 AND user_auth = $3
				`,
				userId,
				login.AuthType,
				login.Email,
			))
		} else {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE network_user_auth_password
				SET product_updates_sync = true
				WHERE user_id = $1 AND auth_type = $2 AND user_auth = $3
				`,
				userId,
				login.AuthType,
				login.Email,
			))
		}
	}
	server.Raise(tx.QueryRow(
		ctx,
		`
		SELECT EXISTS (
			SELECT 1
			FROM network
			INNER JOIN account_preferences ON account_preferences.network_id = network.network_id
			LEFT JOIN network_onboarding ON network_onboarding.network_id = network.network_id
			WHERE
				network.admin_user_id = $1 AND
				account_preferences.product_updates AND
				account_preferences.marketing_suppressed_at IS NULL AND
				NOT COALESCE(network_onboarding.no_marketing, network_onboarding.country = ANY($2::text[]), false)
		)
		`,
		userId,
		noMarketingCountries,
	).Scan(&subscribed))
	return
}
