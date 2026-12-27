package model

// What an unsubscribe that Brevo keeps means for the networks of its address
// (controller.BrevoUnsubscribeSync).

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// Since this day every change of a network's product updates records its time
// (account_preferences.product_updates_source_time). A preference without a
// time was last changed before it.
var productUpdatesSourceTimeStart = time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)

// What an unsubscribe means for a network whose product updates are on.
type ProductUpdatesUnsubscribeVerdict string

const (
	// they were on before the unsubscribe and nobody turned them on since
	ProductUpdatesUnsubscribeApplies ProductUpdatesUnsubscribeVerdict = "applies"
	// they were turned on after the unsubscribe
	ProductUpdatesUnsubscribeTurnedOnAgain ProductUpdatesUnsubscribeVerdict = "turned_on_again"
	// the network was made after the unsubscribe
	ProductUpdatesUnsubscribeNewerNetwork ProductUpdatesUnsubscribeVerdict = "newer_network"
	// nothing says whether they were turned on before or after it
	ProductUpdatesUnsubscribeUnclear ProductUpdatesUnsubscribeVerdict = "unclear"
)

// ProductUpdatesOnNetwork is a network with product updates on, as an
// unsubscribe finds it.
type ProductUpdatesOnNetwork struct {
	NetworkId  server.Id
	CreateTime time.Time
	// whether the network has a preference; without one product updates are on
	// by default
	HasPreference bool
	// the preference's source and the time it was made, nil when the
	// preference carries none
	Source     string
	SourceTime *time.Time
}

// Unsubscribe is what an unsubscribe at the time means for the network.
func (self *ProductUpdatesOnNetwork) Unsubscribe(unsubscribeTime time.Time) ProductUpdatesUnsubscribeVerdict {
	switch {
	case unsubscribeTime.Before(self.CreateTime):
		return ProductUpdatesUnsubscribeNewerNetwork
	case !self.HasPreference:
		return ProductUpdatesUnsubscribeApplies
	case self.Source == onboarding.ConsentSourceUnsubscribe:
		// an unsubscribe was recorded and the updates are on: they were turned
		// on since, at a time that was not kept
		return ProductUpdatesUnsubscribeUnclear
	case self.SourceTime != nil:
		if unsubscribeTime.Before(*self.SourceTime) {
			return ProductUpdatesUnsubscribeTurnedOnAgain
		}
		return ProductUpdatesUnsubscribeApplies
	case unsubscribeTime.Before(productUpdatesSourceTimeStart):
		return ProductUpdatesUnsubscribeUnclear
	default:
		return ProductUpdatesUnsubscribeApplies
	}
}

// ListProductUpdatesOnNetworksForEmail is the networks with product updates on
// that the address, in any letter case, signs in to or is on file for, each
// once.
func ListProductUpdatesOnNetworksForEmail(ctx context.Context, email string) (networks []*ProductUpdatesOnNetwork) {
	email = strings.TrimSpace(email)
	if email == "" {
		return
	}
	server.Db(ctx, func(conn server.PgConn) {
		networks = nil
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network.network_id,
					network.create_time,
					account_preferences.network_id IS NOT NULL,
					COALESCE(account_preferences.product_updates_source, ''),
					account_preferences.product_updates_source_time
				FROM (
					SELECT network.network_id
					FROM (
						SELECT user_id FROM network_user_auth_sso WHERE user_auth IN ($1::text, lower($1::text))
						UNION
						SELECT user_id FROM network_user_auth_password WHERE user_auth IN ($1::text, lower($1::text))
					) sign_in
					INNER JOIN network ON network.admin_user_id = sign_in.user_id
					UNION
					SELECT network_id
					FROM network_product_updates_email
					WHERE lower(email) = lower($1::text) AND end_time IS NULL
				) t
				INNER JOIN network ON network.network_id = t.network_id
				LEFT JOIN account_preferences ON account_preferences.network_id = network.network_id
				WHERE COALESCE(account_preferences.product_updates, true)
				ORDER BY network.network_id
			`,
			email,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				network := &ProductUpdatesOnNetwork{}
				server.Raise(result.Scan(
					&network.NetworkId,
					&network.CreateTime,
					&network.HasPreference,
					&network.Source,
					&network.SourceTime,
				))
				networks = append(networks, network)
			}
		})
	})
	return
}
