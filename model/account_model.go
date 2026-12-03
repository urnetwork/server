package model

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"maps"

	// "github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of an operator's network search (`bringyourctl network find`).
type FindNetworkSettings struct {
	// The edit distance within which FindNetworksByName matches a network's
	// name: 3, so an operator finds a network from a near spelling. Zero
	// matches the name, normalized for search, alone.
	NameDistance int
}

// The defaults, a fresh value each call.
func DefaultFindNetworkSettings() *FindNetworkSettings {
	return &FindNetworkSettings{
		NameDistance: 3,
	}
}

type FindNetworkResult struct {
	NetworkId   server.Id
	NetworkName string
	UserAuths   []string
}

func FindNetworksByName(ctx context.Context, networkName string) ([]*FindNetworkResult, error) {
	findNetworkResults := []*FindNetworkResult{}

	searchResults := networkNameSearch().Around(ctx, networkName, DefaultFindNetworkSettings().NameDistance)

	if len(searchResults) == 0 {
		return []*FindNetworkResult{}, nil
	}

	server.Db(ctx, func(conn server.PgConn) {
		args := []any{}
		networkIdPlaceholders := []string{}
		for i, searchResult := range searchResults {
			args = append(args, searchResult.ValueId)
			networkIdPlaceholders = append(networkIdPlaceholders, fmt.Sprintf("$%d", i+1))
		}

		result, err := conn.Query(
			ctx,
			`
				SELECT
					network.network_id,
					network.network_name,
					network_user.user_auth
				FROM network
				INNER JOIN network_user ON network_user.user_id = network.admin_user_id
				WHERE network.network_id IN (`+strings.Join(networkIdPlaceholders, ",")+`)
			`,
			args...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				findNetworkResult := &FindNetworkResult{}
				var adminUserAuth string
				server.Raise(result.Scan(
					&findNetworkResult.NetworkId,
					&findNetworkResult.NetworkName,
					&adminUserAuth,
				))
				findNetworkResult.UserAuths = append(findNetworkResult.UserAuths, adminUserAuth)
				findNetworkResults = append(findNetworkResults, findNetworkResult)
			}
		})
	})

	return findNetworkResults, nil
}

func FindNetworksByUserAuth(ctx context.Context, userAuth string) ([]*FindNetworkResult, error) {
	findNetworkResults := []*FindNetworkResult{}

	normalUserAuth, _ := NormalUserAuthV1(&userAuth)

	if normalUserAuth == nil {
		return nil, fmt.Errorf("Bad user auth: %s", userAuth)
	}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network.network_id,
					network.network_name
				FROM network_user
				INNER JOIN network ON network.admin_user_id = network_user.user_id
				WHERE network_user.user_auth = $1
			`,
			*normalUserAuth,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				findNetworkResult := &FindNetworkResult{}
				server.Raise(result.Scan(
					&findNetworkResult.NetworkId,
					&findNetworkResult.NetworkName,
				))
				findNetworkResult.UserAuths = append(findNetworkResult.UserAuths, *normalUserAuth)
				findNetworkResults = append(findNetworkResults, findNetworkResult)
			}
		})
	})

	return findNetworkResults, nil
}

// How RemoveNetworkWithStoreSnapshot ended.
type RemoveNetworkOutcome string

const (
	// the network and its users are removed
	RemoveNetworkRemoved RemoveNetworkOutcome = "removed"
	// no such network, or adminUserId is not its admin
	RemoveNetworkNotFound RemoveNetworkOutcome = "not_found"
	// a Stripe renewal is active; it must be cancelled first
	RemoveNetworkStripeRenewalActive RemoveNetworkOutcome = "stripe_renewal_active"
	// an App Store or Google Play renewal that the store snapshot does not
	// name is active: one credited after the deletion's store steps ran, or,
	// with no snapshot, any active one. The store steps must run again.
	RemoveNetworkStoreRenewalUnchecked RemoveNetworkOutcome = "store_renewal_unchecked"
	// the user is the only live Owner of a team (§7.5's last Owner, owner
	// decision 329): another member must be made Owner, or the team deleted,
	// first. Nothing is deleted (account_last_owner_model.go)
	RemoveNetworkLastTeamOwner RemoveNetworkOutcome = "last_team_owner"
	// a gamma charge of the network is in a spend batch that can still land,
	// or was spent and is not yet credited: the deletion waits until it is
	// credited, minutes at most, and the customer retries
	RemoveNetworkGammaChargeInFlight RemoveNetworkOutcome = "gamma_charge_in_flight"
)

// What RemoveNetworkWithStoreSnapshot did.
type RemoveNetworkResult struct {
	Outcome RemoveNetworkOutcome
	// the removed users' sign-ins, for their product-update removals; set with
	// RemoveNetworkRemoved
	UserAuths map[string]bool
	// the team the deletion would leave with no live Owner; set with
	// RemoveNetworkLastTeamOwner
	LastOwnerTeam *LastOwnerTeam
}

// Names the App Store and Google Play renewals an account deletion checked with
// the stores before it removes the network: the App Store transactions it
// looked up and the Google Play purchases it cancelled.
// RemoveNetworkWithStoreSnapshot refuses any other active renewal from those
// stores that it finds under the deletion lock.
type RemoveNetworkStoreSnapshot struct {
	AppleTransactionIds []string
	PlayPurchaseTokens  []string
}

// Reports whether the deletion's store steps checked renewal. A nil
// snapshot (a caller that ran no store steps) covers nothing, and a renewal
// without a store identity is never covered: the store steps refuse it too.
func (self *RemoveNetworkStoreSnapshot) Covers(renewal *ActiveSubscriptionRenewal) bool {
	if self == nil {
		return false
	}
	switch renewal.Market {
	case SubscriptionMarketApple:
		return renewal.TransactionId != "" && slices.Contains(self.AppleTransactionIds, renewal.TransactionId)
	case SubscriptionMarketGoogle:
		return renewal.PurchaseToken != "" && slices.Contains(self.PlayPurchaseTokens, renewal.PurchaseToken)
	default:
		return false
	}
}

// Reads the App Store and Google Play renewals that may still bill the
// network, for an account deletion to check with the stores and then hand to
// RemoveNetworkWithStoreSnapshot.
func GetRemoveNetworkStoreSnapshot(ctx context.Context, networkId server.Id) *RemoveNetworkStoreSnapshot {
	storeSnapshot := &RemoveNetworkStoreSnapshot{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, renewal := range removeNetworkStoreRenewals(ctx, conn, networkId) {
			switch renewal.Market {
			case SubscriptionMarketApple:
				storeSnapshot.AppleTransactionIds = append(storeSnapshot.AppleTransactionIds, renewal.TransactionId)
			case SubscriptionMarketGoogle:
				storeSnapshot.PlayPurchaseTokens = append(storeSnapshot.PlayPurchaseTokens, renewal.PurchaseToken)
			}
		}
	})
	return storeSnapshot
}

// Reads every App Store and Google Play supporter renewal whose window has not
// ended, including one queued to start later (as the Stripe check reads Stripe
// renewals). The snapshot and the check under the deletion lock read the same
// rows, so only a renewal credited in between tells them apart.
func removeNetworkStoreRenewals(
	ctx context.Context,
	query server.PgCanQuery,
	networkId server.Id,
) []*ActiveSubscriptionRenewal {
	renewals := []*ActiveSubscriptionRenewal{}
	result, err := query.Query(
		ctx,
		`
			SELECT
				market,
				COALESCE(transaction_id, ''),
				COALESCE(purchase_token, '')
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type = $2
				AND market IN ($3, $4)
				AND now() < end_time
			ORDER BY market, end_time DESC, start_time DESC
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		SubscriptionMarketGoogle,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			renewal := &ActiveSubscriptionRenewal{}
			server.Raise(result.Scan(
				&renewal.Market,
				&renewal.TransactionId,
				&renewal.PurchaseToken,
			))
			renewals = append(renewals, renewal)
		}
	})
	return renewals
}

// RemoveNetworkWithStoreSnapshot with no store snapshot: it refuses while any
// Stripe, App Store or Google Play renewal is active, while its user is the
// last Owner of a team, or while a gamma charge is in flight.
func RemoveNetwork(
	ctx context.Context,
	networkId server.Id,
	adminUserId *server.Id,
) (success bool, userAuths map[string]bool) {
	removal := RemoveNetworkWithStoreSnapshot(ctx, networkId, adminUserId, nil)
	return removal.Outcome == RemoveNetworkRemoved, removal.UserAuths
}

// Removes the network and its users. storeSnapshot names the App Store and
// Google Play renewals the caller already checked with the stores; any other
// active renewal from those stores refuses the removal. Pass nil when no store
// steps ran. A user that is the last live Owner of a team refuses it before
// anything is deleted, and the refusal names the team
// (account_last_owner_model.go). A gamma charge in flight refuses it too;
// otherwise the removal ends the network's automatic gamma charges
// (endGammaAutomaticChargesInTx).
func RemoveNetworkWithStoreSnapshot(
	ctx context.Context,
	networkId server.Id,
	adminUserId *server.Id,
	storeSnapshot *RemoveNetworkStoreSnapshot,
) *RemoveNetworkResult {
	return RemoveNetworkWithRemovals(ctx, networkId, adminUserId, storeSnapshot, nil)
}

// Queues, in a deletion's own transaction, what must follow the deletion: the
// cleanup of what the network leaves (DeletedNetwork, RemoveDeletedNetworkData)
// and, for an account, the removal of its sign-in addresses (password and SSO
// logins) from Brevo. It must use tx and acquire no other database connection.
type ScheduleNetworkRemovalsInTx func(tx server.PgTx, deletedNetwork *DeletedNetwork, userAuths map[string]bool)

// RemoveNetworkWithRemovals is RemoveNetworkWithStoreSnapshot that hands the
// removed network, its users and their sign-in user auths (password and SSO
// logins) to scheduleRemovalsInTx inside the removal's own transaction, before
// they are deleted. What it queues there with tx, the cleanup of the network's
// data and the removal of each address from Brevo
// (controller.RemoveNetworkAndContacts), commits with the removal or not at
// all: a refused or failed removal queues nothing, and a removed network
// cannot leave its data or addresses behind unqueued. A nil
// scheduleRemovalsInTx queues nothing.
func RemoveNetworkWithRemovals(
	ctx context.Context,
	networkId server.Id,
	adminUserId *server.Id,
	storeSnapshot *RemoveNetworkStoreSnapshot,
	scheduleRemovalsInTx ScheduleNetworkRemovalsInTx,
) (removal *RemoveNetworkResult) {
	var posts []server.PostFunction
	retirementId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(session.LockSessionLifecycle(ctx, tx, networkId, true))
		// Tx may rerun the callback after a transient database failure. Never let
		// a value produced by an aborted attempt escape a later refusal.
		removal = &RemoveNetworkResult{}
		posts = nil

		// Serialize deletion against every renewal credit. The matching credit
		// path takes FOR KEY SHARE before it consumes a provider idempotency
		// ledger or payment intent. ReadCommitted below is required: if this
		// waits behind a credit, the active-renewal query must see that credit's
		// commit rather than retain a pre-wait RepeatableRead snapshot.
		networkAdminUserId, networkFound := lockPaymentNetworkForRemoveInTx(tx, ctx, networkId)
		if !networkFound || (adminUserId != nil && *adminUserId != networkAdminUserId) {
			removal.Outcome = RemoveNetworkNotFound
			return
		}
		userIds := map[server.Id]bool{networkAdminUserId: true}

		// §7.5's last Owner, before the refusals the store steps answer and
		// before anything is deleted. The users' memberships and their teams'
		// live Owners stay locked to the commit, so no member removal, deletion
		// or role change moves an Owner under the check, and ReadCommitted lets a
		// check that waited read what the winner committed.
		if lastOwnerTeam := lockLastOwnerTeamInTx(ctx, tx, slices.Collect(maps.Keys(userIds)), networkId); lastOwnerTeam != nil {
			removal.Outcome = RemoveNetworkLastTeamOwner
			removal.LastOwnerTeam = lastOwnerTeam
			return
		}

		// Controller deletion cancels and closes Stripe renewals first. Keep
		// this invariant in the model too, so direct CLI/model callers fail
		// closed and a Stripe credit that won the row-lock race forces a retry.
		activeStripeRenewal := false
		result, err := tx.Query(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM subscription_renewal
					WHERE network_id = $1
						AND market = $2
						AND now() < end_time
				)
			`,
			networkId,
			SubscriptionMarketStripe,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&activeStripeRenewal))
			}
		})
		if activeStripeRenewal {
			removal.Outcome = RemoveNetworkStripeRenewalActive
			return
		}

		// The App Store and Google Play steps run before this lock, against the
		// snapshot. A renewal credited since then committed before the lock was
		// granted and is visible here; deleting now would leave it billing a
		// deleted account. The retry runs the store steps on it.
		for _, renewal := range removeNetworkStoreRenewals(ctx, tx, networkId) {
			if !storeSnapshot.Covers(renewal) {
				removal.Outcome = RemoveNetworkStoreRenewalUnchecked
				return
			}
		}

		// Pay with Gamma renews, tops up and upgrades through our own biller,
		// not a store. A gamma charge that can still land, or landed and is
		// not yet credited, is credited to this network first: deleting now
		// would leave the customer's spent gamma with nothing to credit, and
		// gamma cannot be refunded. The retry deletes once it is credited.
		if gammaChargeInFlightInTx(tx, ctx, networkId) {
			removal.Outcome = RemoveNetworkGammaChargeInFlight
			return
		}

		userAuths := map[string]bool{}

		server.CreateTempTableInTx(ctx, tx, "temp_user_id(user_id uuid)", slices.Collect(maps.Keys(userIds))...)

		result, err = tx.Query(
			ctx,
			`
			SELECT
				user_auth
			FROM network_user_auth_password
			INNER JOIN temp_user_id ON temp_user_id.user_id = network_user_auth_password.user_id

			UNION ALL

			SELECT
				user_auth
			FROM network_user_auth_sso
			INNER JOIN temp_user_id ON temp_user_id.user_id = network_user_auth_sso.user_id
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userAuth string
				server.Raise(result.Scan(&userAuth))
				userAuths[userAuth] = true
			}
		})

		// a held network's deletion reads as done, its in-scope rows copied
		// into each live hold first, with no refusal, hint or admin event
		// (§21.9, plan-ABUSE-hold-deletions #1)
		copyHeldNetworkRowsBeforeRemovalInTx(ctx, tx, networkId, slices.Collect(maps.Keys(userIds)), server.NowUtc())

		// queued while the addresses still exist, in the removal's transaction
		if scheduleRemovalsInTx != nil {
			deletedNetwork := &DeletedNetwork{
				NetworkId: networkId,
				UserIds:   slices.SortedFunc(maps.Keys(userIds), func(a server.Id, b server.Id) int { return a.Cmp(b) }),
			}
			scheduleRemovalsInTx(tx, deletedNetwork, userAuths)
		}

		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for userId, _ := range userIds {
				batch.Queue(
					`
						DELETE FROM network_user
						WHERE user_id = $1
					`,
					userId,
				)

				// (cascade) delete network_user_auth_wallet
				batch.Queue(
					`
						DELETE FROM network_user_auth_wallet
						WHERE user_id = $1
					`,
					userId,
				)

				// (cascade) delete network_user_auth_password
				batch.Queue(
					`
						DELETE FROM network_user_auth_password
						WHERE user_id = $1
					`,
					userId,
				)

				// (cascade) delete network_user_auth_sso
				batch.Queue(
					`
						DELETE FROM network_user_auth_sso
						WHERE user_id = $1
					`,
					userId,
				)

				// (cascade) delete network_user_auth_seedphrase
				batch.Queue(
					`
						DELETE FROM network_user_auth_seedphrase
						WHERE user_id = $1
					`,
					userId,
				)
			}
		})

		// the biller's automatic gamma charges end with the account, as the
		// store steps cancel a store subscription; the on-chain deposit is the
		// customer's and is not touched
		endGammaAutomaticChargesInTx(tx, ctx, networkId, server.NowUtc())

		server.Raise(session.JournalSessionRetirementInTx(ctx, tx, networkId, retirementId, "delete", server.NowUtc()))
		// every revocation record of the network refuses it before the
		// deletion commits
		server.Raise(session.RetireNetworkRecords(ctx, networkId))
		// what the network's apps reported for its campaign emails (zone,
		// languages, app builds) goes with it
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_mail_context
				WHERE network_id = $1
			`,
			networkId,
		))
		// the record that the account is deleted, with the deletion, so a
		// store purchase of the account can move to its owner's new account
		// (deleted_network_model.go)
		RecordNetworkDeletionInTx(tx, ctx, networkId, NetworkDeletionSourceAccount, server.NowUtc())

		// the deleted network's name is held for no one, as a rename's is
		// (§7.12): without the tombstone anyone could take it at once
		var networkName string
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT network_name FROM network WHERE network_id = $1`,
			networkId,
		).Scan(&networkName))
		releaseNetworkNameInTx(ctx, tx, networkName, server.NowUtc().Add(DefaultNetworkRenameSettings().ReclaimCooldown))
		// §5.15's identities are never reaped, so they go only here, with
		// their network
		if server.SidecarMg1Linked() {
			removeSidecarIdentitiesInTx(ctx, tx, networkId)
			// §20.5's overrides live until lifted or their network goes
			removeNetworkSidecarLimitsInTx(ctx, tx, networkId)
		}
		// §8.17's head goes with its network; its clients' acks age out in 7 days
		if server.SidecarMg2Linked() {
			removeNetworkAclHeadInTx(ctx, tx, networkId)
			// §20.7's quota state lives until its network is deleted; its
			// daily usage keeps its own 13 months (§2.8 api-13)
			removeNetworkQuotaStateInTx(ctx, tx, networkId)
		}
		// §17.16's shares go with either of their networks
		if server.SidecarMg6Linked() {
			removeNetworkBridgeSharesInTx(ctx, tx, networkId)
			// §8.11's invites the network filed go with it; one it was
			// invited by holds no id of it until a claim binds a share
			removeNetworkAclSharesInTx(ctx, tx, networkId)
			// §7.5's Team rows go with a team network, and the removed users'
			// memberships in other teams and IdP identities with them (§2.8
			// api-1, api-3)
			removeNetworkTeamInTx(ctx, tx, networkId)
			for userId := range userIds {
				removeNetworkMembershipsOfUserInTx(ctx, tx, userId)
			}
			// §20.9's subscription rows live until their network is deleted
			// (§2.8 api-13)
			removeNetworkTeamSubscriptionsInTx(ctx, tx, networkId)
		}
		// §15.15's mail rows: mail_network and direct MX go, host keys retire
		// and age out in 30 days
		if server.SidecarMg7Linked() {
			removeMailNetworkInTx(ctx, tx, networkId)
		}
		// the rest §2.8 sends with the network (QD-1621): its ACME accounts and,
		// after the closure step closed its compute account, its compute rows;
		// an account not closed fails the deletion for a retry
		removeDeletedNetworkSidecarRowsInTx(ctx, tx, networkId)
		// §12.5's withdrawal, last since it takes the dns root's lock: every
		// record of the network's zones goes in this commit, and its label and
		// alias are tombstoned, never freed (I-14, D-DNS-10). A restoring root
		// refuses, and the deletion fails for a retry.
		if server.SidecarMg2Linked() || server.SidecarMg5Linked() {
			server.Raise(DnsWithdrawNetworkInTx(ctx, tx, networkId))
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network
				WHERE network_id = $1
			`,
			networkId,
		))

		// the network leaves this process's in-memory name index only once the
		// removal has committed
		posts = append(posts, networkNameSearch().RemoveInTxPost(ctx, networkId, tx))

		removal.Outcome = RemoveNetworkRemoved
		removal.UserAuths = userAuths
	}, server.TxReadCommitted)

	if removal.Outcome == RemoveNetworkRemoved {
		server.RunPosts(ctx, posts...)
		// the networks stats series (ComputeStats) replays created/deleted
		// events; creation is recorded in network_model.go, and without this
		// the active-network count only ever grew
		auditNetworkEvent := NewAuditNetworkEvent(AuditEventTypeNetworkDeleted)
		auditNetworkEvent.NetworkId = networkId
		AddAuditEvent(ctx, auditNetworkEvent)
	}
	return
}

// lockPaymentNetworkForRemoveInTx serializes owner deletion against paid
// entitlement and data writers and returns the administrator under that lock.
func lockPaymentNetworkForRemoveInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
) (networkAdminUserId server.Id, found bool) {
	result, err := tx.Query(
		ctx,
		`
			/* payment-network-delete-lock */
			SELECT admin_user_id
			FROM network
			WHERE network_id = $1
			FOR UPDATE
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkAdminUserId))
			found = true
		}
	})
	return
}
