package model

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// App Store bindings of subscriptions bought without an appAccountToken. An
// offer code redeemed through the App Store redeem sheet or link, or a
// subscription bought in that sheet, carries no token, so nothing in the
// transaction names a network. The verify endpoint binds such a transaction's
// subscription (its original transaction id) to the reporting network, when
// the network's signed-in app reports it: an offer-code redemption through the
// issued, unredeemed welcome offer code it matches, and any other purchase
// Apple charged, or that is not an offer code
// (controller/apple_offer_code_binding_controller.go). Renewals of the same
// subscription then resolve to the same network through this table.

// AppleBindingSignedInReport is the offer_identifier of a binding made for a
// purchase that is not an offer-code redemption, from the report of the
// network's signed-in app. A welcome-offer binding keeps the identifier of
// the offer it matched.
const AppleBindingSignedInReport = "signed_in_report"

// AppleBindingChargedOfferCode is the offer_identifier of a binding made for
// an offer-code purchase Apple charged outside the welcome offer's rules (a
// code redeemed after the offer expired, one that is not the welcome offer, or
// one for a network never issued it), from the report of the network's
// signed-in app (owner 2026-12-08, "Yes, credit every paid one"). It redeems
// no welcome offer.
const AppleBindingChargedOfferCode = "charged_offer_code"

// GetAppleOfferCodeBindingNetworkId is the network an original transaction id is
// bound to, if any.
func GetAppleOfferCodeBindingNetworkId(ctx context.Context, originalTransactionId string) (networkId server.Id, ok bool) {
	return GetAppleOfferCodeBindingNetworkIdInConn(nil, ctx, originalTransactionId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetAppleOfferCodeBindingNetworkIdInConn(connOwner server.PgConn, ctx context.Context, originalTransactionId string) (networkId server.Id, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		err := conn.QueryRow(
			ctx,
			`
				SELECT network_id
				FROM apple_offer_code_binding
				WHERE original_transaction_id = $1
			`,
			originalTransactionId,
		).Scan(&networkId)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		ok = true
	})
	return
}

func GetAppleOfferCodeBindingNetworkIdInTx(tx server.PgTx, ctx context.Context, originalTransactionId string) (networkId server.Id, ok bool) {
	err := tx.QueryRow(
		ctx,
		`
			SELECT network_id
			FROM apple_offer_code_binding
			WHERE original_transaction_id = $1
		`,
		originalTransactionId,
	).Scan(&networkId)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	server.Raise(err)
	ok = true
	return
}

// BindAppleOfferCodeTransactionInTx records the binding. Returns false when the
// original transaction id is already bound (to any network); the existing
// binding is never changed.
func BindAppleOfferCodeTransactionInTx(
	tx server.PgTx,
	ctx context.Context,
	originalTransactionId string,
	transactionId string,
	networkId server.Id,
	offerIdentifier string,
) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO apple_offer_code_binding (
				original_transaction_id,
				network_id,
				transaction_id,
				offer_identifier,
				bound_at
			)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (original_transaction_id) DO NOTHING
		`,
		originalTransactionId,
		networkId,
		transactionId,
		offerIdentifier,
		server.NowUtc(),
	))
	return tag.RowsAffected() == 1
}

// GetOnboardingOfferForUpdateInTx reads the network's offer and locks the row
// for the rest of the tx, so two reports cannot both redeem it.
func GetOnboardingOfferForUpdateInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (offer *OnboardingOffer) {
	result, err := tx.Query(ctx, onboardingOfferSelect+" FOR UPDATE", networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			offer = scanOnboardingOffer(result)
		}
	})
	return
}
