package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/model"
)

// Gives the test a product spec of its own in place of the environment's
// pro.yml, and puts the environment's back when the test ends. The suite's
// environment has none, or an inert one (model.TestProAbsent), so it grants
// and sells nothing; TestX402BlankConfigNoops has what the purchase paths do
// then.
//
// The values are synthetic, not the deployed pro.yml's: the prices are the
// ones the tests of this package assert, one price tier, two packs sold on
// every rail, and nothing enforced. A test that needs another tier, pack or
// amount sets it on top (priceTierTestTiers, dataPackTestInstall,
// setProCycleTestData).
//
// model.Pro() is one value for the process, so a parallel test must not use
// this. Go starts the parallel tests only once every other test has ended, and
// so has put the environment's spec back.
func installSyntheticPro(t testing.TB) {
	config := model.Pro()
	previous := *config
	t.Cleanup(func() { *config = previous })
	*config = model.ProConfig{
		Free: model.ProTier{ConcurrentClients: 3, Data: 20 * model.Gib, DataPeriod: 24 * time.Hour},
		Pro: model.ProTier{
			ConcurrentClients: 50,
			Data:              2 * model.Tib,
			DataPeriod:        30 * 24 * time.Hour,
			PriceMonthlyUsd:   5,
			PriceYearlyUsd:    40,
		},
		ReferralBonus:    4 * model.Gib,
		ReferredBonus:    1 * model.Gib,
		ReferralPeriod:   24 * time.Hour,
		MaxReferrals:     20,
		ReferralTerms:    model.DefaultReferralTermsSettings(),
		DataCodeDuration: 365 * 24 * time.Hour,
		DataCodeSkus: []model.ProDataCodeSku{
			{Sku: StripeItemData1Tib, Data: 1 * model.Tib, PriceUsd: 3, Rails: model.DataRails},
			{Sku: StripeItemData10Tib, Data: 10 * model.Tib, PriceUsd: 20, Rails: model.DataRails},
		},
	}
}
