package controller

import (
	// "time"
	"fmt"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/session"
)

// A coded network create refusal for a client that asked for `result_errors`.
// It keeps the refusal's HTTP status, because the signup liveness monitor counts
// every 2xx network create as a created network, and the router answers it
// with the result as the JSON body, where the client reads `error.code`.
type networkCreateCodedRefusal struct {
	result *model.NetworkCreateResult
}

// The refusal's "<status> <message>" transport text.
func (self *networkCreateCodedRefusal) Error() string {
	return self.result.Error.Error()
}

// The body the router writes with the refusal's status.
func (self *networkCreateCodedRefusal) HttpErrorResultBody() any {
	return self.result
}

func NetworkCreate(
	networkCreate model.NetworkCreateArgs,
	clientSession *session.ClientSession,
) (*model.NetworkCreateResult, error) {
	// a paid agent sign-up buys in the same flow (agent_signup.go): its
	// payment is verified in the model's admission, and settles below only
	// once the network committed
	agentPaid, err := prepareAgentPaidSignup(&networkCreate, clientSession)
	if err != nil {
		return nil, err
	}
	result, err := model.NetworkCreate(networkCreate, clientSession)
	if err != nil {
		return nil, err
	}
	if result.Error != nil {
		if result.Error.Code != "" && networkCreate.ResultErrors {
			// a coded refusal, for a client that reads the code: still the
			// refusal's status, with the result as the body
			return nil, &networkCreateCodedRefusal{result: result}
		}
		// Preserve the model's explicit client-refusal classification. Turning
		// every result message into a plain error reported ordinary form and
		// duplicate-account refusals as unhandled HTTP 500 failures.
		return nil, result.Error
	}
	if err := settleAgentPaidSignup(agentPaid, result, clientSession); err != nil {
		return nil, err
	}

	// The network is committed. Each step below runs on its own context, which
	// the request's end does not cancel, bounded as the onboarding's steps are
	// (runPostPrimaryOnboarding), and a step that fails is logged: the sign-up
	// is still answered with the network. Failing it here would give its
	// idempotency key back, and a retry would make a second network, or be
	// refused as one that exists. The model's own steps after the commit run
	// the same way (model networkCreateCommitted).
	networkId := result.Network.NetworkId
	postCommit := func(step string, do func(postSession *session.ClientSession)) (failed bool) {
		runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
			server.HandleError(func() {
				do(postSession)
			}, func(err error) {
				failed = true
				glog.Errorf("[network]create %s: %s failed after the network committed: %s\n", networkId, step, err)
			})
		})
		return
	}

	// what the sign-up reported, before the enrollment that places E1 from it
	recordNetworkCreateMailContextPostPrimary(result, &networkCreate, clientSession)
	// where the sign-up came from (network_acquisition.go)
	recordNetworkCreateAcquisitionPostPrimary(result, &networkCreate, clientSession)
	enrollNetworkCreateOnboardingPostPrimary(result, clientSession)

	// Every new network gets the day's free data (pro.yml free.data), and a
	// balance code redeemed at sign-up does not change that: the code adds its
	// own data-only balance beside it. The owner, 2026-11-11: "sign up codes
	// should still get daily free data. all accounts should get the daily free
	// data." The daily run (RefreshFreeTransferBalances) grants it again.
	postCommit("the day's free data", func(postSession *session.ClientSession) {
		AddRefreshTransferBalance(postSession.Ctx, networkId)
	})

	if networkCreate.ReferralCode != nil {
		postCommit("the referral", func(postSession *session.ClientSession) {
			model.CreateNetworkReferral(
				postSession.Ctx,
				networkId,
				*networkCreate.ReferralCode,
			)
		})

		// note: should we check if the network subscribes before applying points?
		// if networkReferral != nil {
		// 	model.ApplyNetworkPoints(
		// 		session.Ctx,
		// 		*networkReferral.ReferralNetworkId,
		// 		"referral",
		// 	)
		// }

	}

	// A Pro gift code redeemed at sign-up (`balance_code`): its Pro is
	// refreshed, and the new network becomes its giver's referral unless the
	// sign-up's own referral code linked one above (mmm/GIFTOFPRIVACY.md §6).
	// The refresh above granted its first cycle's data: a gift year is a
	// supporter renewal.
	postCommit("the gift's redemption", func(postSession *session.ClientSession) {
		model.FinishGiftRedemption(postSession.Ctx, result.GiftRedemption)
	})

	verifyUseNumeric := false

	if networkCreate.VerifyUseNumeric {
		verifyUseNumeric = true
	}

	// the sign-up form's product-updates line (default on). Persisted for the
	// network now, whichever branch below runs, so a verification-pending
	// sign-up keeps its choice until AuthVerify completes it.
	productUpdates := ProductUpdatesFromCreateArgs(&networkCreate)
	postCommit("the product updates choice", func(postSession *session.ClientSession) {
		model.AccountPreferencesSetForNetwork(postSession.Ctx, networkId, productUpdates)
		// the consent evidence: whether this sign-up's form showed the switch
		// (the request carried the field) or an older client never did
		source := onboarding.ConsentSourceSignupDefault
		if networkCreate.ProductUpdates != nil {
			source = onboarding.ConsentSourceSignupSwitch
		}
		model.SetNetworkProductUpdatesSource(postSession.Ctx, networkId, source, server.NowUtc())
		WriteServerEvent(postSession, networkId, model.EventSignupOptoutChanged, map[string]any{
			"product_updates": productUpdates,
		}, "")
	})

	// if verification required, send it
	if result.VerificationRequired != nil {
		// why no code was sent goes back to the client; it used to be dropped
		failed := postCommit("the verification code", func(postSession *session.ClientSession) {
			result.VerificationRequired.SendError = sendVerification(
				result.VerificationRequired.UserAuth,
				verifyUseNumeric,
				// the sign-up set the password
				result.VerificationRequired.PasswordUserId,
				postSession,
				authVerifySendResult,
			)
		})
		if failed {
			// answered as a code that was not sent, which the client asks for
			// again
			result.VerificationRequired.SendError = &AuthVerifySendError{
				Code:    model.AuthVerifySendErrorCodeSendFailed,
				Message: verifySendFailedMessage,
			}
		}
	} else {

		if result.UserAuth != nil && !result.SuppressAccountMessages {
			postCommit("the welcome message", func(postSession *session.ClientSession) {
				awsMessageSender := GetAWSMessageSender()
				awsMessageSender.SendAccountMessageTemplate(
					*result.UserAuth,
					&NetworkWelcomeTemplate{},
				)
			})
		}

		// the product-updates sync mirrors the account's email logins to the
		// lists (SyncProductUpdatesForUser). A new account without one, a
		// wallet or seed-phrase sign-up, has nothing to mirror: its preference
		// is written above, and a product-updates address it confirms later
		// queues its own sync. A sign-up whose token's mint failed has no
		// session to sync with.
		if networkCreateHasEmailLogin(result) && result.Network.ByJwt != nil {
			postCommit("the product updates sync", func(postSession *session.ClientSession) {
				byJwt, err := session.ParseByJwt(postSession.Ctx, *(result.Network.ByJwt))
				if err == nil {
					AccountPreferencesSet(
						&model.AccountPreferencesSetArgs{
							ProductUpdates: productUpdates,
						},
						postSession.WithByJwt(byJwt),
					)
				}
			})
		}

	}

	return result, nil
}

// networkCreateHasEmailLogin reports whether a signed-in sign-up's account has
// an email login, the only login the product-updates sync mirrors
// (model.GetProductUpdateUserEmailsForUser). A new account has one login: its
// sign-up's.
func networkCreateHasEmailLogin(result *model.NetworkCreateResult) bool {
	if result.UserAuth == nil {
		return false
	}
	_, userAuthType := model.NormalUserAuthV1(result.UserAuth)
	return userAuthType == model.UserAuthTypeEmail
}

// recordNetworkCreateMailContextPostPrimary keeps what a committed sign-up
// reported for its network (controller/mail_context.go): the zone and
// languages the app or the web app sent, a browser's Accept-Language, and the
// app build. A sign-up still waiting for its verification has its network
// too, and keeps them.
func recordNetworkCreateMailContextPostPrimary(
	result *model.NetworkCreateResult,
	networkCreate *model.NetworkCreateArgs,
	clientSession *session.ClientSession,
) {
	if result == nil || result.Network == nil || result.Network.NetworkId == (server.Id{}) {
		return
	}
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		RecordNetworkMailContext(postSession, result.Network.NetworkId, networkCreate.TimeZone, networkCreate.Locales, "", "")
	})
}

func enrollNetworkCreateOnboardingPostPrimary(
	result *model.NetworkCreateResult,
	clientSession *session.ClientSession,
) {
	if result == nil || result.Network == nil || result.VerificationRequired != nil {
		return
	}
	// Account creation is already committed. Enroll before optional balance,
	// referral, preference, event, or welcome-message work so a failure in one
	// of those projections cannot silently skip the campaign row.
	userAuth := ""
	if result.UserAuth != nil {
		userAuth = *result.UserAuth
	}
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		EnrollNetworkOnboarding(postSession, result.Network.NetworkId, userAuth, false)
	})
}

type UpdateNetworkNameArgs struct {
	NetworkName string `json:"network_name"`
}

type UpdateNetworkNameError struct {
	Message string `json:"message"`
}

type UpdateNetworkNameResult struct {
	Error *UpdateNetworkNameError `json:"error,omitempty"`
}

// Renames the network: the rename of older apps (the sdk's
// NetworkUserViewController.UpdateNetworkUser). It is a change under the rules
// of /account/change-name, through the same rename (model.NetworkUpdate): a
// verified identity bound, the name free and out of its reclaim cooldown, no
// other network's name within one edit of it, one of the day's change attempts
// spent, and the old name held in its cooldown. The answer keeps this route's
// shape, the refusal's message only.
func UpdateNetworkName(
	args *UpdateNetworkNameArgs,
	clientSession *session.ClientSession,
) (*UpdateNetworkNameResult, error) {
	result, err := model.NetworkUpdate(
		model.NetworkUpdateArgs{
			NetworkName: args.NetworkName,
		},
		clientSession,
	)
	if err != nil {
		return nil, err
	}
	if result.Error != nil {
		return &UpdateNetworkNameResult{
			Error: &UpdateNetworkNameError{
				Message: result.Error.Message,
			},
		}, nil
	}
	return &UpdateNetworkNameResult{}, nil
}

type NetworkRemoveResultError struct {
	Message string `json:"message"`
	// what the refusal asks of the caller, for a client to act on; omitted by
	// the refusals that carry only their message, which answer as they did
	Code string `json:"code,omitempty"`
	// with last_team_owner and last_team_idp_owner, the team the caller is the
	// last Owner of, or the last who can sign in through its IdP
	TeamNetworkId   *server.Id `json:"team_network_id,omitempty"`
	TeamNetworkName string     `json:"team_network_name,omitempty"`
}

type NetworkRemoveResult struct {
	Error            *NetworkRemoveResultError `json:"error,omitempty"`
	DeletedNetworkId *server.Id                `json:"deleted_network_id,omitempty"`
}

// POST /auth/network-delete always removes the caller's own account. A
// Team sign-in alone can never select that Team for deletion (QD-2014).
func NetworkRemove(clientSession *session.ClientSession) (*NetworkRemoveResult, error) {
	return removePreparedAccount(clientSession, model.PrepareAccountRemoval(clientSession), defaultNetworkRemoveSteps)
}

// POST /network/team-delete requires the Owner's explicit Team confirmation.
func DeleteNetworkTeam(args *model.DeleteNetworkTeamArgs, clientSession *session.ClientSession) (*NetworkRemoveResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("503 Teams are not available.")
	}
	result, err := removePreparedAccount(clientSession, model.PrepareTeamRemoval(clientSession, args), defaultNetworkRemoveSteps)
	if result != nil && result.Error != nil {
		// A Team store refusal must never direct an Owner to delete their
		// own account, which is a separate action on a separate route.
		switch result.Error.Message {
		case networkRemoveAppleRenewingMessage:
			result.Error.Message = "Cancel the Team's subscription in the App Store, then delete the Team."
		case networkRemoveComputeAppleRenewingMessage:
			result.Error.Message = "Cancel the Team's compute credit subscription in the App Store, then delete the Team."
		case networkRemovePlayFailedMessage:
			result.Error.Message = "Could not cancel the Team's Google Play subscription. Please try again."
		case networkRemoveComputeFailedMessage:
			result.Error.Message = "Could not close the Team's compute balance. Please try again."
		case networkRemoveGammaChargeInFlightMessage:
			result.Error.Message = "A Gamma payment for the Team is still being processed. Please try again in a few minutes."
		case networkRemoveStoreRenewalChangedMessage:
			result.Error.Message = "The Team's subscription changed. Please try again."
		}
	}
	return result, err
}

type GetNetworkReliabilityResult struct {
	ReliabilityWindow *model.ReliabilityWindow    `json:"reliability_window,omitempty"`
	Error             *GetNetworkReliabilityError `json:"error,omitempty"`
}

type GetNetworkReliabilityError struct {
	Message string `json:"message"`
}

func GetNetworkReliability(
	clientSession *session.ClientSession,
) (*GetNetworkReliabilityResult, error) {

	window, err := model.GetNetworkReliabilityWindow(clientSession)
	if err != nil {
		return nil, err
	}

	return &GetNetworkReliabilityResult{
		ReliabilityWindow: window,
	}, nil
}
