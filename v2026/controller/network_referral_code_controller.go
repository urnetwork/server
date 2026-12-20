package controller

import (
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type NetworkReferralResult struct {
	ReferralCode   *string `json:"referral_code"`
	TotalReferrals int     `json:"total_referrals"`
	// The referral program terms from pro.yml (the single source of truth for
	// these numbers), so every app and the site show the same cap and bonus
	// instead of hardcoding their own. All zero when pro.yml is absent (no cap,
	// no grant); clients treat zero as "unknown" and keep their display defaults.
	MaxReferrals          int   `json:"max_referrals"`
	BonusPerReferralBytes int64 `json:"bonus_per_referral_bytes"`
	ReferredBonusBytes    int64 `json:"referred_bonus_bytes"`
	BonusPeriodSeconds    int64 `json:"bonus_period_seconds"`
	// HasReferralNetwork distinguishes the incoming referee benefit from the
	// outgoing-referrer count. A linked referee earns ReferredBonusBytes even
	// when TotalReferrals is zero.
	HasReferralNetwork bool `json:"has_referral_network"`
}

func GetNetworkReferralCode(
	session *session.ClientSession,
) (*NetworkReferralResult, error) {

	// a network without a code, which some older networks are, is given one
	// now; only a network that is gone has none
	res := model.GetOrCreateNetworkReferralCode(session.Ctx, session.ByJwt.NetworkId)
	if res == nil {
		return nil, fmt.Errorf("404 Missing referral code.")
	}

	networkReferralsResult := model.GetReferralsByReferralNetworkId(session.Ctx, session.ByJwt.NetworkId)

	pro := model.Pro()

	return &NetworkReferralResult{
		ReferralCode:          &res.ReferralCode,
		TotalReferrals:        len(networkReferralsResult),
		MaxReferrals:          pro.MaxReferrals,
		BonusPerReferralBytes: pro.ReferralBonus,
		ReferredBonusBytes:    pro.ReferredBonus,
		BonusPeriodSeconds:    int64(pro.ReferralPeriod / time.Second),
		HasReferralNetwork:    model.GetReferralNetworkByChildNetworkId(session.Ctx, session.ByJwt.NetworkId) != nil,
	}, nil

}

type ValidateNetworkReferralCodeResult struct {
	IsValid  bool                       `json:"is_valid"`
	IsCapped bool                       `json:"is_capped"`
	Error    *ValidateReferralCodeError `json:"error,omitempty"`
}

type ValidateReferralCodeError struct {
	Message string `json:"message"`
}

type ValidateReferralCodeArgs struct {
	ReferralCode string `json:"referral_code"`
}

/**
 * When users manually enter a referral code, we want to show users whether it is valid or not.
 */
func ValidateReferralCode(
	validateReferralCode *ValidateReferralCodeArgs,
	session *session.ClientSession,
) (*ValidateNetworkReferralCodeResult, error) {

	referralCode := validateReferralCode.ReferralCode

	// This runs before an account exists (the sign-up screens check the bonus
	// code while the form is still open), so there is no session to bill; the
	// caller's address carries the budget instead.
	if err := model.CheckReferralCodeValidateRateLimit(session); err != nil {
		return nil, err
	}

	validationResult := model.ValidateReferralCode(session.Ctx, referralCode)

	return &ValidateNetworkReferralCodeResult{
		IsValid:  validationResult.Valid,
		IsCapped: validationResult.IsCapped,
	}, nil

}
