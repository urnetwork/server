package model

import (
	"testing"

	"github.com/urnetwork/connect"
)

// TestProAbsent pins the contract for an environment with NO pro.yml.
//
// pro.yml is the product spec. Every limit, price, grant and duration comes from it and
// nowhere else. A missing one used to PANIC the process (RequireSimpleResource) -- so a
// partial deploy, or an env that had not been updated yet, would take the server down.
//
// It must not panic. But "not panicking" is the easy half: the hard half is that the ZERO
// values it falls back to are each dangerous in a DIFFERENT direction, which is why every
// one of them is asserted here:
//
//	concurrent limit 0  -> `0 <= connectedCount` is true for every count, so EVERY
//	                       client would be refused. The whole network locked out.
//	features all false  -> SOCKS and WireGuard refused for everyone, Pro included.
//	max_referrals 0     -> `count >= 0` is always true, so NO referral could ever be
//	                       created and none would ever pay a bonus.
//	data amounts 0      -> a "grant" of zero bytes, written as a real balance row.
//	duration 0          -> a purchased data code expires the instant it is created.
//	price 0             -> the plan is quoted at $0.00 and given away.
//	sidecar limit 0     -> "not included", so every creation would be refused.
//	overage price 0     -> Team overage billed at $0.00 rather than withheld.
//	closure pacing 0    -> erasure stops at the storage limit.
//
// So an absent pro.yml is INERT, not zeroed: nothing is enforced, nothing is granted,
// everything is allowed, and nothing is for sale.
//
// Every guard keys off the VALUE, never off a "was pro.yml loaded" flag. A flag has to be
// remembered, and a ProConfig literal that forgot to set it would be silently inert --
// which is exactly what happened when this was first written with an Enabled field, and
// what TestFeatureAllowed/TestConcurrentClientsExceeded caught. Keying off the value also
// covers a pro.yml that IS present but mis-specified (`data: 0`, `duration: 0`).
//
// This test runs in BOTH harnesses -- normally (pro.yml present) it asserts the configured
// contract, and under a WARP_CONFIG_HOME stripped of pro.yml it asserts the inert one --
// so the two cannot drift apart.
func TestProAbsent(t *testing.T) {
	c := Pro()

	if 0 < c.MaxConcurrentClients(true) {
		t.Log("pro.yml IS present; asserting the configured contract")
		connect.AssertEqual(t, true, 0 < c.DataAmount(false))
		connect.AssertEqual(t, true, 0 < c.DataAmount(true))
		connect.AssertEqual(t, true, 0 < c.DataCodeDuration)
		connect.AssertEqual(t, true, 0 < c.ReferralGrantPeriod())
		connect.AssertEqual(t, true, 0 < c.PriceMonthlyUsd())
		connect.AssertEqual(t, true, 0 < c.MaxReferrals)
		connect.AssertEqual(t, true, 1.0 <= c.SeekerDataMultiplier())

		// the sidecar limits ship dark, with every tier's block read and its storage in GiB: none
		// hosted on Community, whose stores are local (§20.4; D-QUOTA-13; owner decision 816)
		connect.AssertEqual(t, false, c.EnforceSidecarLimits)
		connect.AssertEqual(t, true, 0 < c.EvsUnpaidReadRate)
		for _, tier := range []NetworkTier{NetworkTierFree, NetworkTierPro, NetworkTierTeam} {
			limits := &c.TierFor(tier).Sidecar
			connect.AssertEqual(t, int64(0), limits.Limit("storage")%Gib)
			connect.AssertEqual(t, tier != NetworkTierFree, 0 < limits.Limit("storage"))
			connect.AssertEqual(t, true, 0 < limits.Limit("sidecar_clients"))
			connect.AssertEqual(t, true, 0 < limits.Limit("config_admissions"))
			connect.AssertEqual(t, true, 0 < limits.Limit("top_level_client_limit"))
			connect.AssertEqual(t, true, 0 < limits.Limit("directory_requests_pending"))
		}
		connect.AssertEqual(t, true, 0 < c.Team.PriceBaseUsd)
		connect.AssertEqual(t, true, 0 < c.Team.PriceBaseYearUsd)
		connect.AssertEqual(t, true, 0 < c.Team.PriceSeatUsd)
		connect.AssertEqual(t, true, 0 < c.Team.PriceSeatYearUsd)
		connect.AssertEqual(t, true, 0 < len(c.Team.SeatQuotas))
		connect.AssertEqual(t, true, 0 < c.Team.IncludedSeats)
		_, transferPriced := c.Team.OverageTransferTibUsd()
		connect.AssertEqual(t, true, transferPriced)
		// owner decision 122: unset until priced, which withholds it
		_, storagePriced := c.Team.OverageStorageGibMonthUsd()
		connect.AssertEqual(t, false, storagePriced)
		return
	}

	// --- the contract when pro.yml is NOT on the config path ---
	t.Log("pro.yml is NOT present; asserting the inert contract")

	// 1. concurrent limits report DISABLED -- nothing is ever refused, at any count.
	//    A zero limit would otherwise mean `0 <= n` for all n: everyone locked out.
	for _, pro := range []bool{false, true} {
		for _, connectedCount := range []int{0, 1, 2, 3, 100, 1_000_000} {
			connect.AssertEqual(t, false, c.ConcurrentClientsExceeded(pro, connectedCount))
		}
	}

	// 2. every feature is ALLOWED, on both tiers. Zeroed features would otherwise read as
	//    "false = not in your plan" and cut off SOCKS/WireGuard for everybody.
	for _, pro := range []bool{false, true} {
		for _, feature := range []string{
			FeatureHttpProxy,
			FeatureHttpsProxy,
			FeatureSocksProxy,
			FeatureWireguardProxy,
			"a-feature-that-does-not-exist",
		} {
			connect.AssertEqual(t, true, c.FeatureAllowed(pro, feature))
		}
	}

	// 3. referrals are UNCAPPED, not capped at zero.
	for _, referralCount := range []int{0, 1, 9, 10, 11, 1000} {
		connect.AssertEqual(t, false, c.ReferralsCapped(referralCount))
		connect.AssertEqual(t, 0, ReferralBonusCount(referralCount))
	}

	// 4. the amounts are zero -- which is why the grant tasks check the AMOUNT and noop,
	//    rather than granting what they read here.
	connect.AssertEqual(t, ByteCount(0), c.DataAmount(false))
	connect.AssertEqual(t, ByteCount(0), c.DataAmount(true))
	connect.AssertEqual(t, ByteCount(0), c.ReferralBonus)
	// an admitted validator's mint grants nothing either
	connect.AssertEqual(t, false, c.ValidatorDataGrant.Enabled())

	// the seeker data multiplier defaults to 1 (no boost), NEVER 0 -- a zero would scale
	// every seeker holder's free/referral grant down to nothing.
	connect.AssertEqual(t, 1.0, c.SeekerDataMultiplier())

	// 5. no price and no duration -- which is why every purchase path refuses. A zero
	//    duration would sell a code that expires on arrival; a zero price would let the
	//    webhook's `amount >= price - tolerance` check pass for ANY payment, including
	//    none.
	connect.AssertEqual(t, float64(0), c.PriceMonthlyUsd())
	connect.AssertEqual(t, float64(0), c.PriceYearlyUsd())
	connect.AssertEqual(t, true, c.DataCodeDuration <= 0)
	connect.AssertEqual(t, 0, len(c.DataCodeSkus))

	// 6. the referral grant period is NEVER zero, even here. The referral task reschedules
	//    itself at now+period, so a zero period is not "no delay" -- it is a HOT LOOP:
	//    fire, schedule for now, fire again, forever. A missing config file must not spin
	//    the task worker.
	connect.AssertEqual(t, true, 0 < c.ReferralGrantPeriod())

	// 7. no sidecar limit is enforced, so a limit reading zero refuses nothing. Every tier
	//    answers, and the closure floor and pacing keep reading what erasure needs.
	connect.AssertEqual(t, false, c.EnforceSidecarLimits)
	connect.AssertEqual(t, ByteCount(0), c.EvsUnpaidReadRate)
	for _, tier := range []NetworkTier{NetworkTierFree, NetworkTierPro, NetworkTierTeam, "an-unknown-tier"} {
		limits := &c.TierFor(tier).Sidecar
		for i := range proSidecarLimitRows {
			limitKey := proSidecarLimitRows[i].key
			connect.AssertEqual(t, proSidecarUnusableReading(limitKey), limits.Limit(limitKey))
		}
		connect.AssertEqual(t, len(proSidecarLimitRows), len(limits.Limits()))
	}
	connect.AssertEqual(t, int64(0), c.SidecarAbuse.Limit("directory_requests_pending"))

	// 8. Team sells nothing, and each overage is withheld rather than free.
	connect.AssertEqual(t, 0.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, 0.0, c.Team.PriceBaseYearUsd)
	connect.AssertEqual(t, 0.0, c.Team.PriceSeatUsd)
	connect.AssertEqual(t, 0.0, c.Team.PriceSeatYearUsd)
	connect.AssertEqual(t, 0, len(c.Team.SeatQuotas))
	_, transferPriced := c.Team.OverageTransferTibUsd()
	connect.AssertEqual(t, false, transferPriced)
	_, storagePriced := c.Team.OverageStorageGibMonthUsd()
	connect.AssertEqual(t, false, storagePriced)
}

// skipWithoutProYml skips a test that asserts the CONFIGURED product spec (caps,
// amounts, prices from pro.yml) when this environment has no pro.yml -- the stripped
// harness described in TestProAbsent, which owns the absent contract. Without this,
// running the suite in that harness reads as a wall of defects when the runtime is
// doing exactly what it should: noop grants, refused purchases, uncapped referrals.
func skipWithoutProYml(t testing.TB) {
	if Pro().MaxConcurrentClients(true) == 0 {
		t.Skip("pro.yml is not present in this environment; see TestProAbsent")
	}
}
