package model

// Under strict post-quantum identity every draw of an answer takes listed
// providers only (findProviders2PostQuantumIdentityDraws), so the payout
// diversity rule draws from them and the answer is full when enough are
// listed.

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Fifty exits of fifty parties, half of them listed with a post-quantum
// identity key. A strict request is answered twenty, its full count, all
// listed: its draws take listed exits only. Drawing from every exit and
// filtering the answer after, as before, leaves about ten.
func TestFindProviders2StrictPostQuantumIdentityAnswersAFullAnswer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		listedClientIds := map[server.Id]bool{}
		scores := []*ClientScore{}
		for i := range 50 {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			scores = append(scores, score)
			if i%2 == 0 {
				listedClientIds[score.ClientId] = true
			}
		}
		server.Redis(ctx, func(r server.RedisClient) {
			for clientId := range listedClientIds {
				server.Raise(r.Set(ctx, clientPostQuantumKeyRedisKey(clientId), []byte{2, 3}, time.Minute).Err())
			}
		})
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		args := &FindProviders2Args{
			Specs:                      []*ProviderSpec{{LocationId: &locationId}},
			RequirePostQuantumIdentity: true,
		}
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "post-quantum-draw-test", false, false))
		result, err := FindProviders2(args, clientSession)
		if err != nil || result == nil {
			t.Fatalf("find providers: %v", err)
		}
		if !result.PostQuantumIdentityStrict {
			t.Fatal("the answer is not strict")
		}
		assertEgressTestNoRepeats(t, result.Providers)
		for _, provider := range result.Providers {
			if !listedClientIds[provider.ClientId] {
				t.Errorf("an unlisted provider was answered")
			}
		}
		if len(result.Providers) != 20 {
			t.Errorf("the strict answer holds %d providers, want its full count of 20 of the 25 listed", len(result.Providers))
		}
	})
}
