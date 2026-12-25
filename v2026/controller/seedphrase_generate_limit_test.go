package controller

import (
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A generation is held between its existence check and its create
// (generateSeedphraseAfterCheck) while another generation runs to its end and
// the phrase it made is removed, with one generation left of the day's five.
// Root cause: the controller checked the day's limit, the model made the
// phrase, and the controller recorded the attempt after, three steps, so the
// held generation had found room before the other spent it, and made a sixth
// phrase in the day (idempotency decisions, item 50). Observable: the held
// generation is refused by the limit and makes no phrase, and the day holds
// its five generations.
func TestGenerateSeedphraseHeldAcrossAnotherGenerationKeepsTheDayLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId, userId := server.NewId(), server.NewId()
		// the account signs in with its email, so its phrase can be removed
		model.Testing_CreateNetwork(ctx, networkId, "seedphraselimit", userId)
		for range model.AccountActionGenerateSeedphraseDailyLimit - 1 {
			model.RecordAccountActionAttempt(ctx, userId, model.AccountActionGenerateSeedphrase)
		}
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "seedphraselimit", false, false))
		defer clientSession.Cancel()

		// the first generation to reach the hook is held there while the other
		// runs; the other passes the hook
		holding := true
		generateSeedphraseAfterCheck = func() {
			if !holding {
				return
			}
			holding = false
			other, err := GenerateSeedphrase(GenerateSeedphraseArgs{}, clientSession)
			if err != nil || other == nil || other.Error != nil || other.Seedphrase == "" {
				tb.Fatalf("the other generation did not make a phrase: %+v %v", other, err)
			}
			if err := model.RemoveAuth(ctx, userId, "seedphrase"); err != nil {
				tb.Fatalf("the other generation's phrase was not removed: %v", err)
			}
		}
		defer func() { generateSeedphraseAfterCheck = nil }()

		held, err := GenerateSeedphrase(GenerateSeedphraseArgs{}, clientSession)
		if err != nil {
			tb.Fatal(err)
		}
		hasSeedphrase, err := model.HasSeedphraseAuth(ctx, userId)
		if err != nil {
			tb.Fatal(err)
		}
		attempts := model.CountAccountActionAttempts(ctx, userId, model.AccountActionGenerateSeedphrase, server.NowUtc().Add(-model.AccountActionDailyWindow), 10)
		refused := held.Error != nil && strings.Contains(held.Error.Message, "maximum number of attempts for generating a seedphrase")
		if !refused || held.Seedphrase != "" || hasSeedphrase || attempts != model.AccountActionGenerateSeedphraseDailyLimit {
			tb.Fatalf(
				"the held generation was answered %+v, the account has a phrase %t, and the day has %d generations, want the limit's refusal, no phrase and %d",
				held,
				hasSeedphrase,
				attempts,
				model.AccountActionGenerateSeedphraseDailyLimit,
			)
		}
	})
}
