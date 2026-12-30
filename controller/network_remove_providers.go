package controller

// Account deletion stops every store renewal the server can stop before it
// removes the network, and refuses deletion for a renewal it cannot stop.
// Stripe and Google Play subscriptions are cancelled through their APIs. An
// App Store subscription can only be cancelled by the customer, so deletion
// waits until the App Store reports that it will not renew. Pay with Gamma is
// our own biller: the removal itself turns its automatic renewal, top-up and
// seat upgrade off and voids the account's open intents, and waits for a
// gamma charge already in flight to be credited (model
// RemoveNetworkWithStoreSnapshot).
//
// Before any of that, a caller that is the last Owner of a team is refused
// (§7.5's last Owner, owner decision 329), with what to do first and which
// team, so the refusal cancels nothing. The removal checks again under its
// lock (model/account_last_owner_model.go). Only an Owner who leaves the team,
// or loses the role, between the two checks reaches the second after the
// store steps ran: holding the lock across the stores' HTTP calls is not done,
// so that refusal comes after the cancellations, which a deletion the caller
// asked for would have made anyway.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const networkRemoveStripeFailedMessage = "Failed to unsubscribe Stripe"
const networkRemovePlayFailedMessage = "Could not cancel your Google Play subscription. Please try again."
const networkRemoveAppleRenewingMessage = "Your subscription is billed through the App Store and cannot be cancelled by URnetwork. Cancel it in your App Store subscriptions (Settings > your name > Subscriptions), then delete your account."
const networkRemoveStoreRenewalChangedMessage = "Your subscription changed while your account was being deleted. Please try again."
const networkRemoveGammaChargeInFlightMessage = "A Gamma payment for your account is still being processed, so your account was not deleted. Please try again in a few minutes."
const networkRemoveLastTeamOwnerMessage = "You are the last Owner of a team. Make another member Owner, or delete the team, then delete your account."
const networkRemoveLastIdpOwnerMessage = "You are the only Owner of the team \"%s\" who has signed in through the IdP it requires. Have another Owner sign in through it, stop requiring it, or delete the team, then delete your account."
const networkRemoveComputeFailedMessage = "Could not close your compute balance. Please try again."

// The code of the last Owner's refusal, beside its message and its team. The
// one Owner who has signed in through the IdP a team requires has a code of
// their own: an app adds to last_team_owner that another member must become an
// Owner, which alone does not help them, and shows any other code's message
// alone, so that message names the team.
const networkRemoveLastTeamOwnerCode = "last_team_owner"
const networkRemoveLastIdpOwnerCode = "last_team_idp_owner"

// networkRemoveSteps are the checks, store steps and storage step of an
// account deletion. NetworkRemove runs them in this order: the last Owner
// check, the store snapshot, the App Store check, compute's store read and its
// App Store check, the session store check, Stripe cancellation, Google Play
// cancellation (Pro's, then compute's), the compute balance's closure, then
// the network removal, which queues the Brevo contact removals and the cleanup
// of the network's data in its own transaction. The cancellations call
// renewalEnded for each renewal the store confirms ended.
type networkRemoveSteps struct {
	// the team the caller is the last Owner of, nil for none; it changes
	// nothing, so its refusal leaves every store subscription as it was
	lastOwnerTeam func(clientSession *session.ClientSession) *model.LastOwnerTeam
	// reads the App Store and Google Play renewals once, for every step below
	storeSnapshot func(clientSession *session.ClientSession) *model.RemoveNetworkStoreSnapshot
	// reports whether any of the App Store subscriptions may still renew; an
	// error counts as renewing
	appleRenewing func(clientSession *session.ClientSession, originalTransactionIds []string) (bool, error)
	// rechecks the sign-in after provider reads and before each
	// cancellation or balance closure, only for signed-in requests
	storeRefusal func(context.Context) *model.RemoveNetworkResult
	// refuses the deletion, for a retry, while the session store the removal
	// writes to does not answer
	checkSessionStore func(clientSession *session.ClientSession) error
	// cancels and closes the network's Stripe subscriptions
	unsubscribeStripe func(clientSession *session.ClientSession, renewalEnded func()) error
	// cancels the renewal of the Google Play subscriptions
	cancelPlay func(clientSession *session.ClientSession, purchaseTokens []string, renewalEnded func()) error
	// reads the network's compute store subscriptions once, for compute's App
	// Store check, its Google Play cancellation and its closure
	// (compute_store_close.go); nil, as a test's steps leave it, reads none
	computeStores func(clientSession *session.ClientSession) (*sidecarcontroller.ComputeStoreSubscriptions, error)
	// reports whether any compute subscription the App Store holds for those
	// transactions' customers may still renew; an error, or no such step,
	// counts as renewing
	computeAppleRenewing func(clientSession *session.ClientSession, transactionIds []string) (bool, error)
	// closes the network's compute balance (DESIGN-COMPUTE §9.12; BAL-M12-14): its unspent Stripe credit refunded
	// within 90 days of purchase, the rest forfeited with notice to its billing contacts, its compute plan cancelled
	// (compute_stripe_refund.go), refused where its network names a store subscription computeStores did not read; nil,
	// as a test's steps leave it, closes nothing. renewalEnded is called once where this call closed a balance, whose
	// plan ends with it
	closeCompute func(clientSession *session.ClientSession, computeStores *sidecarcontroller.ComputeStoreSubscriptions, renewalEnded func()) error
	// removes the network unless an App Store or Google Play renewal outside
	// the snapshot is active, or the caller is the last Owner of a team, and
	// in the same transaction queues the removal of its addresses from Brevo
	// and the cleanup of its data (RemoveNetworkAndContacts); the removal
	// names the removed user auths
	removeNetwork func(clientSession *session.ClientSession, storeSnapshot *model.RemoveNetworkStoreSnapshot) *model.RemoveNetworkResult
}

var defaultNetworkRemoveSteps = networkRemoveSteps{
	storeSnapshot: func(clientSession *session.ClientSession) *model.RemoveNetworkStoreSnapshot {
		return model.GetRemoveNetworkStoreSnapshot(clientSession.Ctx, clientSession.ByJwt.NetworkId)
	},
	appleRenewing: networkRemoveAppleRenewing,
	checkSessionStore: func(clientSession *session.ClientSession) error {
		return session.CheckNetworkRecordStore(clientSession.Ctx, clientSession.ByJwt.NetworkId)
	},
	unsubscribeStripe:    UnsubscribeStripe,
	cancelPlay:           networkRemoveCancelPlay,
	computeStores:        networkRemoveComputeStores,
	computeAppleRenewing: networkRemoveComputeAppleRenewing,
	closeCompute:         networkRemoveCloseCompute,
}

// Bind the store steps to the preflight's target. A person with no network
// of their own skips every provider, including the Team's compute balance.
func removePreparedAccount(clientSession *session.ClientSession, removal *model.AccountRemoval, steps networkRemoveSteps) (*NetworkRemoveResult, error) {
	if removal == nil {
		return nil, fmt.Errorf("403 Could not remove network")
	}
	steps.storeRefusal = removal.StoreRefusal
	steps.lastOwnerTeam = func(*session.ClientSession) *model.LastOwnerTeam {
		return removal.LastOwnerTeam(clientSession.Ctx)
	}
	steps.removeNetwork = func(scoped *session.ClientSession, snapshot *model.RemoveNetworkStoreSnapshot) *model.RemoveNetworkResult {
		return removal.Remove(scoped.Ctx, snapshot, scheduleAccountRemovals(scoped))
	}
	if scoped := removal.StoreSession(clientSession); scoped != nil {
		return networkRemoveWithSteps(scoped, &steps)
	}
	if last := steps.lastOwnerTeam(clientSession); last != nil {
		return networkRemoveLastTeamOwnerError(last), nil
	}
	return networkRemovalAnswer(clientSession, steps.removeNetwork(clientSession, nil))
}

// RemoveNetworkAndContacts removes the network and its users
// (model.RemoveNetworkWithRemovals) and, in the removal's own transaction,
// before the sign-in addresses are deleted, queues RemoveProductUpdates for
// each of them, which deletes its Brevo contact, and the cleanup of
// everything else the network leaves (RemoveDeletedNetworkData, owner
// 2026-11-16). The operator's `bringyourctl network remove` uses this path.
// It shares its scheduler with the sign-in paths. Until the 2026-11-13 review the
// operator path dropped the addresses and queued nothing, so the contact
// stayed in Brevo, and the account deletion queued the removals in a second
// transaction after the commit, which a crash in between could lose. Until
// the 2026-11-16 cleanup both left the network's clients, devices and other
// rows behind.
func RemoveNetworkAndContacts(
	clientSession *session.ClientSession,
	networkId server.Id,
	adminUserId *server.Id,
	storeSnapshot *model.RemoveNetworkStoreSnapshot,
) *model.RemoveNetworkResult {
	return model.RemoveNetworkWithRemovals(
		clientSession.Ctx,
		networkId,
		adminUserId,
		storeSnapshot,
		scheduleAccountRemovals(clientSession),
	)
}

// The operator and signed-in paths schedule the same cleanup.
func scheduleAccountRemovals(clientSession *session.ClientSession) model.ScheduleNetworkRemovalsInTx {
	return func(tx server.PgTx, deletedNetwork *model.DeletedNetwork, userAuths map[string]bool) {
		scheduleNetworkRemovalsInTx(clientSession, tx, deletedNetwork, userAuths)
	}
}

// What RemoveNetworkAndContacts queues in the removal's transaction. A
// user-only removal has no network marketing preferences to delete.
func scheduleNetworkRemovalsInTx(
	clientSession *session.ClientSession,
	tx server.PgTx,
	deletedNetwork *model.DeletedNetwork,
	userAuths map[string]bool,
) {
	for userAuth, _ := range userAuths {
		ScheduleRemoveProductUpdates(clientSession, userAuth, tx)
	}
	if !deletedNetwork.UserOnly {
		// the product-updates addresses of a network with no email login,
		// with their consent records: deleted with the network, and their
		// Brevo contacts with them
		for _, email := range model.DeleteProductUpdatesEmailsInTx(tx, clientSession.Ctx, deletedNetwork.NetworkId) {
			if !userAuths[email] {
				ScheduleRemoveProductUpdates(clientSession, email, tx)
			}
		}
	}
	now := server.NowUtc()
	scheduleDeletedNetworkStorageInTx(clientSession.Ctx, tx, deletedNetwork, now)
	ScheduleRemoveDeletedNetworkDataInTx(clientSession.Ctx, tx, deletedNetwork, now)
}

// A check that refused a checked removal, raised in the removal's transaction
// so that it rolls back, and recovered as the refusal.
type networkRemoveCheckAbort struct {
	cause error
}

// RemoveNetworkAndContacts with a check in the removal's own transaction: it
// runs once the network is locked and the removal's refusals passed, before
// anything is queued or deleted, and an error from it rolls the removal back
// and is returned as checkErr, with no removal (bringyourctl network remove
// --expect: the network is still the one its dry run printed).
func RemoveNetworkAndContactsChecked(
	clientSession *session.ClientSession,
	networkId server.Id,
	adminUserId *server.Id,
	storeSnapshot *model.RemoveNetworkStoreSnapshot,
	check func(tx server.PgTx) error,
) (removal *model.RemoveNetworkResult, checkErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if abort, ok := recovered.(networkRemoveCheckAbort); ok {
				removal, checkErr = nil, abort.cause
			} else {
				panic(recovered)
			}
		}
	}()
	removal = model.RemoveNetworkWithRemovals(
		clientSession.Ctx,
		networkId,
		adminUserId,
		storeSnapshot,
		func(tx server.PgTx, deletedNetwork *model.DeletedNetwork, userAuths map[string]bool) {
			if err := check(tx); err != nil {
				panic(networkRemoveCheckAbort{cause: err})
			}
			scheduleNetworkRemovalsInTx(clientSession, tx, deletedNetwork, userAuths)
		},
	)
	return
}

func networkRemoveError(message string) *NetworkRemoveResult {
	return &NetworkRemoveResult{
		Error: &NetworkRemoveResultError{
			Message: message,
		},
	}
}

// The refusal of a deletion that would leave a team with no Owner, or with none
// known to be able to sign in: what to do first, its code, and the team, when
// the refusal names one.
func networkRemoveLastTeamOwnerError(team *model.LastOwnerTeam) *NetworkRemoveResult {
	result := networkRemoveError(networkRemoveLastTeamOwnerMessage)
	result.Error.Code = networkRemoveLastTeamOwnerCode
	if team != nil {
		if team.ThroughIdp {
			result.Error.Message = fmt.Sprintf(networkRemoveLastIdpOwnerMessage, team.NetworkName)
			result.Error.Code = networkRemoveLastIdpOwnerCode
		}
		teamNetworkId := team.NetworkId
		result.Error.TeamNetworkId = &teamNetworkId
		result.Error.TeamNetworkName = team.NetworkName
	}
	return result
}

// networkRemoveWithSteps runs an authorized deletion. Each store step is a
// fail-closed prerequisite: any failure returns before the network is
// removed, so the customer can retry and nothing keeps billing a deleted
// account.
func networkRemoveWithSteps(
	clientSession *session.ClientSession,
	steps *networkRemoveSteps,
) (*NetworkRemoveResult, error) {
	// first of all, so the last Owner's refusal cancels nothing (the file
	// header)
	if lastOwnerTeam := steps.lastOwnerTeam(clientSession); lastOwnerTeam != nil {
		return networkRemoveLastTeamOwnerError(lastOwnerTeam), nil
	}

	// One read of the App Store and Google Play renewals feeds the store steps
	// and the removal. A renewal credited after this read reaches neither
	// store step, so the removal refuses it under its lock and the customer
	// retries.
	storeSnapshot := steps.storeSnapshot(clientSession)

	// checked first: it changes nothing, so a refusal leaves every store
	// subscription as it was
	appleRenewing, err := steps.appleRenewing(clientSession, storeSnapshot.AppleTransactionIds)
	if err != nil {
		glog.Errorf("[network]remove could not check the App Store subscription: %v\n", err)
		appleRenewing = true
	}
	if appleRenewing {
		return networkRemoveError(networkRemoveAppleRenewingMessage), nil
	}

	// compute's store subscriptions, read once and checked beside Pro's before
	// anything is cancelled (compute_store_close.go); the closure refuses one
	// credited or reported after this read, and the customer retries
	computeStores := &sidecarcontroller.ComputeStoreSubscriptions{}
	if steps.computeStores != nil {
		computeStores, err = steps.computeStores(clientSession)
		if err != nil {
			glog.Errorf("[network]remove could not read the compute store subscriptions: %v\n", err)
			return networkRemoveError(networkRemoveComputeFailedMessage), nil
		}
		computeAppleRenewing := computeStores.Truncated
		if !computeAppleRenewing && 0 < len(computeStores.AppStoreTransactionIds) {
			if steps.computeAppleRenewing == nil {
				computeAppleRenewing = true
			} else if computeAppleRenewing, err = steps.computeAppleRenewing(clientSession, computeStores.AppStoreTransactionIds); err != nil {
				glog.Errorf("[network]remove could not check the compute App Store subscriptions: %v\n", err)
				computeAppleRenewing = true
			}
		}
		if computeAppleRenewing {
			return networkRemoveError(networkRemoveComputeAppleRenewingMessage), nil
		}
	}

	recheck := func() *model.RemoveNetworkResult {
		if steps.storeRefusal != nil {
			return steps.storeRefusal(clientSession.Ctx)
		}
		return nil
	}
	// The cancellations below are not undone when the removal rolls back. The
	// removal needs the database, which the reads above asked, and the session
	// store, asked here, so an outage of either refuses the deletion first.
	if err := steps.checkSessionStore(clientSession); err != nil {
		return nil, err
	}

	// returned or raised, an end that keeps the account after a renewal ended
	// leaves a trace
	renewalsEnded := 0
	renewalEnded := func() { renewalsEnded += 1 }
	accountGone := false
	defer func() {
		if 0 < renewalsEnded && !accountGone {
			observeNetworkRemoveStoppedAfterRenewalEnd(clientSession.ByJwt.NetworkId, renewalsEnded)
		}
	}()

	if refusal := recheck(); refusal != nil {
		return networkRemovalAnswer(clientSession, refusal)
	}
	if err := steps.unsubscribeStripe(clientSession, renewalEnded); err != nil {
		glog.Errorf("Failed to unsubscribe Stripe: %v", err)
		return networkRemoveError(networkRemoveStripeFailedMessage), nil
	}

	if len(storeSnapshot.PlayPurchaseTokens) != 0 {
		if refusal := recheck(); refusal != nil {
			return networkRemovalAnswer(clientSession, refusal)
		}
	}
	if err := steps.cancelPlay(clientSession, storeSnapshot.PlayPurchaseTokens, renewalEnded); err != nil {
		glog.Errorf("[network]remove failed to cancel Google Play: %v\n", err)
		return networkRemoveError(networkRemovePlayFailedMessage), nil
	}
	if 0 < len(computeStores.GooglePlayPurchaseTokens) {
		if refusal := recheck(); refusal != nil {
			return networkRemovalAnswer(clientSession, refusal)
		}
		if err := steps.cancelPlay(clientSession, computeStores.GooglePlayPurchaseTokens, renewalEnded); err != nil {
			glog.Errorf("[network]remove failed to cancel the compute Google Play subscription: %v\n", err)
			return networkRemoveError(networkRemovePlayFailedMessage), nil
		}
	}

	// the compute balance closed while its billing contacts still read, as the store steps run: a refusal of the
	// removal after it leaves the account closed, which a deletion the caller asked for would have made anyway
	if steps.closeCompute != nil {
		if refusal := recheck(); refusal != nil {
			return networkRemovalAnswer(clientSession, refusal)
		}
		err := steps.closeCompute(clientSession, computeStores, renewalEnded)
		if errors.Is(err, sidecarcontroller.ErrComputeCloseStoresChanged) {
			// a retry reads and checks the new store subscription
			glog.Infof("[network]remove %s refused: a compute store subscription was credited during the deletion\n", clientSession.ByJwt.NetworkId)
			return networkRemoveError(networkRemoveStoreRenewalChangedMessage), nil
		}
		if err != nil {
			glog.Errorf("[network]remove could not close the compute balance: %v\n", err)
			return networkRemoveError(networkRemoveComputeFailedMessage), nil
		}
	}

	removal := steps.removeNetwork(clientSession, storeSnapshot)
	// not found: a deletion beside this one removed it
	accountGone = removal.Outcome == model.RemoveNetworkRemoved || removal.Outcome == model.RemoveNetworkNotFound
	return networkRemovalAnswer(clientSession, removal)
}

// Translate the final locked decision, including a concurrent change.
func networkRemovalAnswer(clientSession *session.ClientSession, removal *model.RemoveNetworkResult) (*NetworkRemoveResult, error) {
	switch removal.Outcome {
	case model.RemoveNetworkRemoved:
		return &NetworkRemoveResult{DeletedNetworkId: removal.DeletedNetworkId}, nil
	case model.RemoveNetworkLastTeamOwner:
		// another Owner left the team, or lost the role, after the first check;
		// the store steps ran (the file header)
		glog.Infof("[network]remove %s refused: the last Owner of a team, found under the deletion lock\n", clientSession.ByJwt.NetworkId)
		return networkRemoveLastTeamOwnerError(removal.LastOwnerTeam), nil
	case model.RemoveNetworkStoreRenewalUnchecked:
		// a retry runs the App Store check and the Play cancellation on the
		// new renewal
		glog.Infof("[network]remove %s refused: a store renewal was credited during the deletion\n", clientSession.ByJwt.NetworkId)
		return networkRemoveError(networkRemoveStoreRenewalChangedMessage), nil
	case model.RemoveNetworkGammaChargeInFlight:
		// the biller credits the charge within minutes; a retry then deletes
		// the account and ends its automatic gamma charges
		glog.Infof("[network]remove %s refused: a gamma charge is in flight\n", clientSession.ByJwt.NetworkId)
		return networkRemoveError(networkRemoveGammaChargeInFlightMessage), nil
	case model.RemoveNetworkNotFound:
		// the caller is not the network's admin, or the network is gone
		return nil, fmt.Errorf("403 Could not remove network")
	case model.RemoveNetworkStripeRenewalActive:
		return nil, fmt.Errorf("409 Could not remove network")
	}

	return nil, fmt.Errorf("Could not remove network")
}

// The App Store step: asks the App Store about each subscription.
func networkRemoveAppleRenewing(clientSession *session.ClientSession, originalTransactionIds []string) (bool, error) {
	return appleSubscriptionsRenewing(
		clientSession.Ctx,
		originalTransactionIds,
		subscriptionStoreLookups.apple,
	)
}

// appleSubscriptionsRenewing reports whether any of the App Store
// subscriptions behind the active renewals may still bill. Only an App Store
// answer of "will not renew" clears a subscription; a missing transaction id
// or a failed lookup counts as renewing.
func appleSubscriptionsRenewing(
	ctx context.Context,
	originalTransactionIds []string,
	lookup func(ctx context.Context, originalTransactionId string) (*subscriptionStoreState, error),
) (bool, error) {
	seen := map[string]bool{}
	for _, originalTransactionId := range originalTransactionIds {
		if seen[originalTransactionId] {
			continue
		}
		seen[originalTransactionId] = true
		if originalTransactionId == "" {
			return true, errors.New("active App Store renewal has no original transaction id")
		}
		if lookup == nil {
			return true, errors.New("no App Store lookup")
		}
		lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
		state, err := lookup(lookupCtx, originalTransactionId)
		cancel()
		if err != nil {
			return true, fmt.Errorf("App Store subscription status: %w", err)
		}
		if state == nil || state.AutoRenew == nil || *state.AutoRenew {
			return true, nil
		}
	}
	return false, nil
}

// The Google Play step: cancels each subscription's renewal at Google Play.
func networkRemoveCancelPlay(clientSession *session.ClientSession, purchaseTokens []string, renewalEnded func()) error {
	return playCancelDeletionSubscriptions(clientSession.Ctx, purchaseTokens, renewalEnded)
}

// playSubscriptionRenews reports whether Google Play will bill the purchase
// again: a live state with an auto-renewing line item that is switched on.
// Prepaid plans never renew (and Play does not cancel them).
func playSubscriptionRenews(sub *PlaySubscription) bool {
	if sub == nil {
		return false
	}
	switch sub.SubscriptionState {
	case "SUBSCRIPTION_STATE_ACTIVE",
		"SUBSCRIPTION_STATE_IN_GRACE_PERIOD",
		"SUBSCRIPTION_STATE_ON_HOLD",
		"SUBSCRIPTION_STATE_PAUSED",
		"SUBSCRIPTION_STATE_PENDING":
	default:
		// canceled, expired, pending purchase canceled, unspecified
		return false
	}
	for _, item := range sub.LineItems {
		if item != nil && item.AutoRenewingPlan != nil && item.AutoRenewingPlan.AutoRenewEnabled {
			return true
		}
	}
	return false
}

type playCancelSubscriptionRequest struct {
	CancellationContext *playCancellationContext `json:"cancellationContext"`
}

type playCancellationContext struct {
	CancellationType string `json:"cancellationType"`
}

// The account is being deleted, so the cancellation must not be restorable
// by the (soon nonexistent) customer.
const playCancellationTypeDeveloperStopPayments = "DEVELOPER_REQUESTED_STOP_PAYMENTS"

// Only the next renewal stops, and the customer can restore the subscription in
// Google Play (crypto_other_plan.go).
const playCancellationTypeUserStopRenewals = "USER_REQUESTED_STOP_RENEWALS"

// playCancelDeletionSubscriptions stops the renewal of every Google Play
// subscription that still renews. This is cancel, not revoke: the paid period
// is neither refunded nor cut short, matching the Stripe deletion, which
// cancels without a refund. renewalEnded is called after each cancel.
//
// https://developers.google.com/android-publisher/api-ref/rest/v3/purchases.subscriptionsv2/get
// https://developers.google.com/android-publisher/api-ref/rest/v3/purchases.subscriptionsv2/cancel
func playCancelDeletionSubscriptions(ctx context.Context, purchaseTokens []string, renewalEnded func()) error {
	seen := map[string]bool{}
	for _, purchaseToken := range purchaseTokens {
		if seen[purchaseToken] {
			continue
		}
		seen[purchaseToken] = true
		if purchaseToken == "" {
			return errors.New("active Google Play renewal has no purchase token")
		}

		sub, err := playGetSubscription(ctx, playPackageNameFunc(), purchaseToken)
		if err != nil {
			var statusErr *server.HttpStatusError
			if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusGone {
				// the purchase no longer exists in Play; nothing renews
				continue
			}
			return fmt.Errorf("get Google Play subscription: %w", err)
		}
		if !playSubscriptionRenews(sub) {
			continue
		}

		if err := playCancelSubscription(ctx, purchaseToken, playCancellationTypeDeveloperStopPayments); err != nil {
			return err
		}
		renewalEnded()
	}
	return nil
}

// playCancelSubscription stops the renewal of a Google Play subscription. What is
// paid for stays until it expires.
func playCancelSubscription(ctx context.Context, purchaseToken string, cancellationType string) error {
	_, err := playApiPost(
		ctx,
		playSubscriptionUrl(playPackageNameFunc(), purchaseToken)+":cancel",
		&playCancelSubscriptionRequest{
			CancellationContext: &playCancellationContext{
				CancellationType: cancellationType,
			},
		},
		playApiRawBody,
	)
	if err != nil {
		return fmt.Errorf("cancel Google Play subscription: %w", err)
	}
	return nil
}
