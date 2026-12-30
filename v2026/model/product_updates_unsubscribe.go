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
	// nothing says whether they were turned on before or after it; the
	// unsubscribe counts
	ProductUpdatesUnsubscribeUnclear ProductUpdatesUnsubscribeVerdict = "unclear"
)

// TurnsOff is whether the unsubscribe turns the network's product updates off:
// it applies, or nothing shows that they were turned on after it.
func (self ProductUpdatesUnsubscribeVerdict) TurnsOff() bool {
	switch self {
	case ProductUpdatesUnsubscribeApplies, ProductUpdatesUnsubscribeUnclear:
		return true
	default:
		return false
	}
}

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
		// on since, at a time that was not kept. That is after this
		// unsubscribe unless it is newer than the recorded one.
		if self.SourceTime != nil && !self.SourceTime.Before(unsubscribeTime) {
			return ProductUpdatesUnsubscribeTurnedOnAgain
		}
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

// UnsubscribeProductUpdatesOnNetworkInTx turns the network's product updates
// off as of the unsubscribe, ends its address on file, and records what was
// changed (EventProductUpdatesUnsubscribeApplied). It changes and records
// nothing, and returns false, when the preference changed since the network was
// read, so it never takes back a later choice.
func UnsubscribeProductUpdatesOnNetworkInTx(tx server.PgTx, ctx context.Context, network *ProductUpdatesOnNetwork, unsubscribeTime time.Time) (changed bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
			VALUES ($1, false, $2, $3)
			ON CONFLICT (network_id) DO UPDATE
			SET
				product_updates = false,
				product_updates_source = $2,
				product_updates_source_time = $3
			WHERE
				$4::boolean AND
				account_preferences.product_updates AND
				account_preferences.product_updates_source = $5::varchar AND
				account_preferences.product_updates_source_time IS NOT DISTINCT FROM $6::timestamp
		`,
		network.NetworkId,
		onboarding.ConsentSourceUnsubscribe,
		unsubscribeTime,
		network.HasPreference,
		network.Source,
		network.SourceTime,
	))
	if tag.RowsAffected() == 0 {
		return false
	}
	ended := EndLiveProductUpdatesEmailInTx(tx, ctx, network.NetworkId, ProductUpdatesEmailEndUnsubscribe, unsubscribeTime)

	props := map[string]any{
		"unsubscribe_time": productUpdatesRecordTime(unsubscribeTime),
		"had_preference":   network.HasPreference,
	}
	if network.Source != "" {
		props["source"] = network.Source
	}
	if network.SourceTime != nil {
		props["source_time"] = productUpdatesRecordTime(*network.SourceTime)
	}
	if ended != nil {
		props["consent_id"] = ended.ConsentId.String()
	}
	props, err := ValidateServerEvent(EventProductUpdatesUnsubscribeApplied, props)
	server.Raise(err)
	server.Raise(AddOnboardingEventInTx(tx, ctx, &OnboardingEvent{
		NetworkId: network.NetworkId,
		Name:      EventProductUpdatesUnsubscribeApplied,
		Props:     props,
	}))
	return true
}

// A time in the record, to the microsecond the database keeps.
func productUpdatesRecordTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000Z")
}
