package model

import (
	"testing"
	"time"
)

// Gives the test a product spec of its own in place of the environment's
// pro.yml, and puts the environment's back when the test ends. The suite's
// environment has none, or an inert one (TestProAbsent), so it grants, caps
// and sells nothing.
//
// The values are synthetic, and only those this package's tests need: a test
// that needs another sets it on top. The data amounts, the referral bonuses and
// the referral cap differ from those TestProConfig expects of the deployed
// pro.yml, so a deployed value fixed in the code fails; the periods are the
// same.
//
// Pro() is one value for the process, so a parallel test must not use this. Go
// starts the parallel tests only once every other test has ended, and so has
// put the environment's spec back.
func installSyntheticPro(t testing.TB) {
	config := Pro()
	previous := *config
	t.Cleanup(func() { *config = previous })
	*config = ProConfig{
		Free:           ProTier{Data: 20 * Gib, DataPeriod: 24 * time.Hour},
		Pro:            ProTier{Data: 2 * Tib, DataPeriod: 30 * 24 * time.Hour},
		ReferralBonus:  4 * Gib,
		ReferredBonus:  1 * Gib,
		ReferralPeriod: 24 * time.Hour,
		MaxReferrals:   7,
		ReferralTerms:  DefaultReferralTermsSettings(),
	}
}
