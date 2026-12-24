//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// TestE2eUserPay2MockCampaign covers an operator-issued private campaign, a team member's refusal, two codes that race
// for the network's one credit in 30 days, the winner's retry from both devices, inference spend, and lapse.
func TestE2eUserPay2MockCampaign(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newCaseClose(t, "PAY-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "pay2-campaign-buyer"
		teamSettings.OwnerDeviceCount, teamSettings.ReposFirst = 2, true
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		buyer, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("create campaign team: %v", err)
		}
		note := closing.tierNote(ctx, t, buyer.WorldNetwork)
		device := buyer.Owner.Devices()[0]
		invited := addUserPay6Member(ctx, t, buyer, "pay2-campaign-member", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		memberDevice := invited.Devices()[0]
		if memberDevice.MemberId == device.MemberId || memberDevice.Sidecar().Identity().NetworkId != sidecar.Id(buyer.NetworkId) {
			t.Fatal("the invited device should belong to a different member of the buyer's team")
		}
		world.awaitApiProjection(ctx, memberDevice)
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })

		other := world.addNetwork(ctx, "pay2-campaign-observer", 1, nil)
		owner := world.client(device)
		second := world.client(buyer.Owner.Devices()[1])
		member := world.client(memberDevice)
		otherOwner := world.client(other.Owner())
		const amount = 3 * computeLedgerCredit
		const spend = computeLedgerCredit
		const remaining = amount - spend
		now := world.clock.Now()
		// The campaign code remains redeemable through today's UTC date.
		issue := func() *computeledger.ComputePromoCreated {
			t.Helper()
			code, err := computeledger.ComputeCreatePromo(world.env, ctx, world.settings, computeledger.ComputeRegisteredLedgerSecrets(), &computeledger.ComputePromoCreate{
				Campaign: "pay2-private-campaign", AmountNanoUsd: amount, RedeemMaxCount: 1,
				LastDay: now.UTC(), ForNetwork: true, CreatedBy: "test-operator", Reason: "private campaign credit",
			})
			if err != nil || code == nil {
				t.Fatalf("issue private campaign code: %v", err)
			}
			return code
		}
		codes := [2]string{issue().Code, issue().Code}
		checkMemberRefusal := func(attempt string) {
			t.Helper()
			refused, err := member.Redeem(ctx, codes[0])
			if refused != nil {
				t.Fatalf("the invited member received a lot %s the Owner's redemption", attempt)
			}
			requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalMayNotBuy)
		}
		checkMemberRefusal("before")
		world.checkPromoCredit(ctx, owner, nil, 0)

		// Each of Dana's devices redeems a code of its own, and both wait on her network's ledger fence.
		devices := [2]*sidecar.ComputeClient{owner, second}
		var raced [2]computePromoResult
		var group sync.WaitGroup
		raceCtx, endRace := world.StepContext(ctx, 15*time.Second)
		defer endRace()
		raceErr := waitForUserPayCreditRace(raceCtx, world.env, buyer.NetworkId, func() {
			group.Go(func() { raced = redeemComputePromoTogether(raceCtx, codes, devices) })
		})
		if raceErr != nil {
			endRace()
		}
		group.Wait()
		if raceErr != nil {
			t.Fatalf("hold two redemptions at the ledger's fence: %v", raceErr)
		}
		winner := slices.IndexFunc(raced[:], func(result computePromoResult) bool { return result.err == nil })
		if winner < 0 {
			t.Fatalf("neither of two codes credited the network: %v and %v", raced[0].err, raced[1].err)
		}
		requireComputeRefusal(t, raced[1-winner].err, http.StatusConflict, sidecar.ComputeRefusalRedeemedRecently)
		if raced[1-winner].redemption != nil {
			t.Fatal("the refused code returned a lot")
		}
		world.checkPromoCredit(ctx, owner, raced[winner].redemption, amount)
		code, unused := codes[winner], codes[1-winner]

		both := redeemComputePromoTogether(ctx, [2]string{code, code}, devices)
		for i, result := range both {
			if result.err != nil || result.redemption == nil {
				t.Fatalf("enrolled device %d redeem: %+v, %v", i, result.redemption, result.err)
			}
		}
		redemption := raced[winner].redemption
		expiry := now.Add(30 * 24 * time.Hour)
		if both[0].redemption.LotId != redemption.LotId || both[1].redemption.LotId != redemption.LotId || !redemption.ExpireTime.Equal(expiry) {
			t.Fatalf("the winner's retries need its lot and a 30-day expiry: %+v, then %+v and %+v", redemption, both[0].redemption, both[1].redemption)
		}
		checkMemberRefusal("after")
		world.checkPromoCredit(ctx, owner, redemption, amount)
		world.checkPromoCredit(ctx, second, both[1].redemption, amount)
		refused, err := second.Redeem(ctx, unused)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalRedeemedRecently)
		if refused != nil {
			t.Fatal("a second code returned a lot inside the network redemption interval")
		}
		world.checkPromoCredit(ctx, owner, redemption, amount)
		world.checkPromoCredit(ctx, otherOwner, nil, 0)

		world.settleInference(ctx, device, spend)
		world.book(ctx, sidecar.Id(buyer.NetworkId), 1)
		afterSpend, err := owner.Balance(ctx)
		if err != nil || afterSpend == nil || afterSpend.PromoNanoUsd != remaining || afterSpend.BalanceNanoUsd != remaining ||
			afterSpend.AvailableNanoUsd != remaining || afterSpend.HeldNanoUsd != 0 || afterSpend.Version <= 1 {
			t.Fatalf("synthetic inference should draw one credit from the promo lot: %+v, %v", afterSpend, err)
		}

		world.clock.AdvanceTo(expiry.Add(-time.Millisecond))
		before, err := computeledger.ComputeLapsePromos(world.env, ctx, world.settings)
		if err != nil || before == nil || before.LotCount != 0 {
			t.Fatalf("no campaign credit should lapse before expiry: %+v, %v", before, err)
		}
		refused, err = otherOwner.Redeem(ctx, unused)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalCodeEnded)
		if refused != nil {
			t.Fatal("expired unused code returned a lot")
		}
		world.checkPromoCredit(ctx, otherOwner, nil, 0)

		world.clock.AdvanceTo(expiry)
		lapsed, err := computeledger.ComputeLapsePromos(world.env, ctx, world.settings)
		if err != nil || lapsed == nil || lapsed.LotCount != 1 || lapsed.NetworkCount != 1 || lapsed.LapsedNanoUsd != remaining {
			t.Fatalf("only the unspent campaign credit should lapse: %+v, %v", lapsed, err)
		}
		repeated, err := computeledger.ComputeLapsePromos(world.env, ctx, world.settings)
		if err != nil || repeated == nil || repeated.LotCount != 0 || repeated.LapsedNanoUsd != 0 {
			t.Fatalf("the same lapse sweep must not debit the lot again: %+v, %v", repeated, err)
		}
		final, err := second.Balance(ctx)
		if err != nil || final == nil || final.PromoNanoUsd != 0 || final.BalanceNanoUsd != 0 || final.AvailableNanoUsd != 0 ||
			final.HeldNanoUsd != 0 || final.Version <= afterSpend.Version {
			t.Fatalf("wallet after lapse: %+v, %v", final, err)
		}
		statement, err := owner.Statement(ctx, expiry.UTC().Format("2006-01"))
		if err != nil || statement == nil || len(statement.Lots) != 1 {
			t.Fatalf("statement must show the one lapsed campaign lot: %+v, %v", statement, err)
		}
		lot := statement.Lots[0]
		if lot.LotId != redemption.LotId || lot.Market != sidecar.ComputeMarketPromotion ||
			lot.AmountNanoUsd != amount || lot.RemainingNanoUsd != 0 || lot.LapsedNanoUsd == nil ||
			*lot.LapsedNanoUsd != remaining || lot.ExpireTime == nil || !lot.ExpireTime.Equal(expiry) {
			t.Fatalf("statement campaign lot after inference and lapse: %+v", lot)
		}
		// a code is worth money until its last day, so beside the request that spends it the services keep its keyed hash alone
		capture := closing.currentCapture()
		for _, code := range codes {
			capture.AddSecret("promo_code", []byte(code))
			capture.AddSecret("promo_code", []byte(strings.ToLower(code)))
		}
		if err := capture.ExpectCredential("promo_code", sidecartest.PrivacyClassHandler, "api request body"); err != nil {
			t.Fatal(err)
		}
		checkUserPayPrivacy(t, world.World, nil)
		t.Log("the invited team member's redemption was refused before and after the Owner redeemed the same code")
		t.Log("one private campaign credit survived concurrent redemption, funded inference, and lapsed only its unspent remainder")
		closing.expectWallets(ctx, t, &payWallet{
			network: buyer.WorldNetwork, credited: amount, givenBack: remaining, files: []*caseRepoFile{note},
			kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spend},
			statements: []string{"repo_create(directory)", "sidecar_admit", "repo_create", "repo_grant", "member_admit", "sidecar_admit"},
		}, &payWallet{
			network: other, unwritten: "the other network's person tries a code that has ended, which no log records",
			// the vault its first device made
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, nil, false)
}
