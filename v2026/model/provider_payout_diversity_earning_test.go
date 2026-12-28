// The payout diversity rule groups exits by the coldkey they earn to, as the
// settled epochs resolved it (st_payout_wallet_resolution), in one key space
// with the networks' claim wallets.
package model

import (
	"bytes"
	"testing"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The root cause: the rule grouped exits by network, claim wallet and payout
// address, while SN25 pays the coldkey each provider's consent chain resolves
// to. Twenty networks whose consents pay one coldkey, none with a payout
// address or claim wallet, are one party, and so is the network whose claim
// wallet that coldkey is: the answer holds one of their exits, beside the two
// exits of other coldkeys and the exit that coldkey paid only in an epoch
// older than the four the rule reads.
func TestFindProviders2AnswersOneExitPerEarningColdkey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		var coldkey [32]byte
		copy(coldkey[:], bytes.Repeat([]byte{0x5b}, 32))
		resolution := func(score *ClientScore, coldkey [32]byte) *StPayoutWalletResolution {
			return &StPayoutWalletResolution{
				ClientId:          score.ClientId,
				NetworkId:         score.NetworkId,
				Mode:              protocol.EarningWalletModeNetwork,
				Coldkey:           coldkey,
				ConsentHash:       [32]byte{1},
				ConsentGeneration: 1,
				HeadHash:          [32]byte{1},
				HeadGeneration:    1,
			}
		}

		scores := []*ClientScore{}
		partyClientIds := map[server.Id]bool{}
		newestResolutions := []*StPayoutWalletResolution{}
		for range 20 {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			partyClientIds[score.ClientId] = true
			scores = append(scores, score)
			newestResolutions = append(newestResolutions, resolution(score, coldkey))
		}
		claimNetworkId := server.NewId()
		payoutDiversityTestColdkey(ctx, claimNetworkId, 0x5b)
		claimScore := payoutDiversityTestProvider(ctx, claimNetworkId)
		partyClientIds[claimScore.ClientId] = true
		scores = append(scores, claimScore)
		otherClientIds := map[server.Id]bool{}
		for _, marker := range []byte{0x01, 0x02} {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			otherClientIds[score.ClientId] = true
			scores = append(scores, score)
			newestResolutions = append(newestResolutions, resolution(score, testStCkey(marker)))
		}
		staleScore := payoutDiversityTestProvider(ctx, server.NewId())
		otherClientIds[staleScore.ClientId] = true
		scores = append(scores, staleScore)
		// the newest epoch is 9, so the rule reads 6 to 9
		if err := AddStPayoutWalletResolutions(ctx, testStDeploymentKey, 9, 1, newestResolutions); err != nil {
			t.Fatal(err)
		}
		if err := AddStPayoutWalletResolutions(ctx, testStDeploymentKey, 5, 1, []*StPayoutWalletResolution{resolution(staleScore, coldkey)}); err != nil {
			t.Fatal(err)
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)
		payoutNewestEpochsTestLook(t)

		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-earning-test", false, false))
		result, err := FindProviders2(&FindProviders2Args{
			Specs: []*ProviderSpec{{LocationId: &locationId}},
		}, clientSession)
		if err != nil || result == nil {
			t.Fatalf("find providers: %v", err)
		}
		assertEgressTestNoRepeats(t, result.Providers)
		partyCount, otherCount := 0, 0
		for _, provider := range result.Providers {
			if partyClientIds[provider.ClientId] {
				partyCount += 1
			}
			if otherClientIds[provider.ClientId] {
				otherCount += 1
			}
		}
		if partyCount != 1 || otherCount != 3 {
			t.Errorf("the answer holds %d exits of the coldkey's party and %d others, want 1 and 3", partyCount, otherCount)
		}
	})
}
