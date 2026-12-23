package model

// The account change trail: every change a signed-in request makes to its
// network's account settings, other than where the payouts go (which has its
// own trail, security_payout_wallet_trail.go), is recorded with who made it,
// in the change's transaction, as an audit_network_event of type
// account_changed. An investigation can then tell which sign-in, device
// client, API key or OAuth identity made a change, after the session or the
// device that made it is gone: the audit feed keeps a network's events for
// AuditNetworkEventExpiration.
//
// A record holds what changed, the id of what it changed (a wallet, an API
// key, a purchase, a location), the setting before and after where it is
// short and public, and the actor as the payout wallet trail records it.
// Never a wallet address, an email address, a key or a link.
//
// Only a request signed in to the network makes a record: a sign-up, a task
// and an operator command change settings too, and are not the account's own
// change. A request that leaves the setting as it was changes nothing and
// makes no record. The change's own statement tells which, under the row's
// lock, so of two copies of one request one makes the record.

import (
	"context"
	"encoding/json"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// What a request changed.
type AccountChange string

const (
	AccountChangeWalletAdded        AccountChange = "wallet_added"
	AccountChangeWalletRemoved      AccountChange = "wallet_removed"
	AccountChangeWalletSeekerHolder AccountChange = "wallet_seeker_holder"

	AccountChangeReferrer AccountChange = "referrer"

	AccountChangeNetworkName             AccountChange = "network_name"
	AccountChangeEmojiTag                AccountChange = "emoji_tag"
	AccountChangeRankingVisibility       AccountChange = "ranking_visibility"
	AccountChangePointsRankingVisibility AccountChange = "points_ranking_visibility"
	AccountChangeLocationBlocked         AccountChange = "location_blocked"
	AccountChangeLocationUnblocked       AccountChange = "location_unblocked"
	AccountChangeProductUpdatesEmail     AccountChange = "product_updates_email"
	AccountChangeEpochEarningsEmail      AccountChange = "epoch_earnings_email"
	AccountChangeApiKeyCreated           AccountChange = "api_key_created"
	AccountChangeApiKeyDeleted           AccountChange = "api_key_deleted"
	AccountChangeApiKeyRevoked           AccountChange = "api_key_revoked"
	AccountChangeApiKeyPolicy            AccountChange = "api_key_policy"
	AccountChangeGammaAutoRenew          AccountChange = "gamma_auto_renew"
	AccountChangeGammaAutoTopup          AccountChange = "gamma_auto_topup"
	AccountChangeGammaTopupItem          AccountChange = "gamma_topup_item"
	AccountChangeGammaMonthlyLimit       AccountChange = "gamma_monthly_limit"
	AccountChangeGammaPurchaseStarted    AccountChange = "gamma_purchase_started"
	AccountChangeBillingPortalOpened     AccountChange = "billing_portal_opened"
	AccountChangeStripePurchaseStarted   AccountChange = "stripe_purchase_started"
	AccountChangeSubscriptionCanceled    AccountChange = "subscription_canceled"
	AccountChangeSubscriptionResumed     AccountChange = "subscription_resumed"
)

// The details of an account_changed audit event.
type AccountChangeTrail struct {
	Change AccountChange `json:"change"`
	// the id of what changed, "" for a setting of the network itself
	SubjectId string `json:"subject_id,omitempty"`
	// the setting before and after, "" when it has no short public form
	Previous string                   `json:"previous,omitempty"`
	New      string                   `json:"new,omitempty"`
	Actor    *PayoutWalletChangeActor `json:"actor"`
}

// Records a change of the network's account, made in the caller's
// transaction, with the actor of the request ctx belongs to. It records
// nothing unless the request is signed in to the network. A failure fails the
// change, as any of its own statements would.
func recordAccountChangeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, trail AccountChangeTrail) {
	requestActor, ok := session.RequestActorFromContext(ctx)
	if !ok || requestActor.Credential == "" || requestActor.NetworkId == nil || *requestActor.NetworkId != networkId {
		return
	}
	trail.Actor = payoutWalletChangeActor(ctx)
	details, err := json.Marshal(trail)
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO audit_network_event (
				event_id,
				event_time,
				network_id,
				event_type,
				event_details
			)
			VALUES ($1, $2, $3, $4, $5)
		`,
		server.NewId(),
		server.NowUtc(),
		networkId,
		AuditEventTypeAccountChanged,
		string(details),
	))
}

// RecordAccountChangeInTx is recordAccountChangeInTx for a change a controller
// makes in its own transaction.
func RecordAccountChangeInTx(tx server.PgTx, ctx context.Context, networkId server.Id, trail AccountChangeTrail) {
	recordAccountChangeInTx(ctx, tx, networkId, trail)
}

// RecordAccountChange records a change made outside the database, a payment
// provider's, in a transaction of its own. The caller records before it
// answers, so an answer is never given for a change without a record.
func RecordAccountChange(ctx context.Context, networkId server.Id, trail AccountChangeTrail) {
	server.Tx(ctx, func(tx server.PgTx) {
		recordAccountChangeInTx(ctx, tx, networkId, trail)
	})
}

// A switch's state in a record.
func accountChangeSwitch(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
