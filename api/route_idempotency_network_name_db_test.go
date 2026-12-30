//go:build sidecar_pending

package api

// The network's name: an act whose answer was lost is sent again under its key
// (routeidempotency networkNamePolicy). The repeat used to run, find the claim
// ended by the first and say "settled", so the person read a failure of what was
// done.

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestNetworkNameClaimCancelResentWithKeyAnswersTheCancel(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		const path = "/network/name/claim-cancel"
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		fixture := newRouteAccessDbFixture(t, ctx)
		model.Testing_CreateNetwork(ctx, server.NewId(), "ravenwood", server.NewId())

		claimant := session.Testing_CreateClientSession(ctx, session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false))
		claim := func(xUserId string) server.Id {
			t.Helper()
			now := server.NowUtc()
			proof := &model.NetworkNameXProof{
				NetworkId: fixture.networkId, UserId: fixture.userId, XUserId: xUserId, XHandle: "ravenwood",
				XAccountTime: now.Add(-1000 * 24 * time.Hour), ProofTime: now,
			}
			offer := model.OfferNetworkNameClaim(ctx, proof, now)
			made, _, err := model.ClaimNetworkName(claimant, proof, offer, now)
			if err != nil {
				t.Fatalf("claim the held name, offered as %q for %q: %v", offer.Outcome, offer.Reason, err)
			}
			return made.ClaimId
		}
		answered := func(key string, body map[string]any) *controller.NetworkNameDoneResult {
			t.Helper()
			w := fixture.serveKeyed(ctx, path, fixture.root(), key, body)
			return decodeIdempotencyTestAnswer[controller.NetworkNameDoneResult](t, path, w)
		}

		body := map[string]any{"claim_id": claim("1200000000000000001").String()}
		key := server.NewId().String()
		lost := fixture.serveKeyed(ctx, path, fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, path, fixture.root(), key, body)
		requireResendAnsweredFirst(t, path, lost, resent)
		if first := decodeIdempotencyTestAnswer[controller.NetworkNameDoneResult](t, path, lost); first.Error != nil {
			t.Fatalf("the claim was not taken back: %s", lost.Body.String())
		}

		// the key names that request alone
		other := map[string]any{"claim_id": server.NewId().String()}
		if w := fixture.serveKeyed(ctx, path, fixture.root(), key, other); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("the key with another claim was answered %d: %s", w.Code, w.Body.String())
		}
		// a new act on the ended claim, and one without a key, are refused as before
		for _, next := range []string{server.NewId().String(), ""} {
			if second := answered(next, body); second.Error == nil || second.Error.Code != model.NetworkNameErrorSettled {
				t.Fatalf("a second cancel under the key %q was answered %+v, not settled", next, second)
			}
		}
	})
}
