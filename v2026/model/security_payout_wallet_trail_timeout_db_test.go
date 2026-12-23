package model

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The session store read is bounded: a store that does not answer within
// payoutWalletTrailSessionKindTimeout leaves the kind "unavailable", and the
// change and its record go through. The bound is cut to zero here, so the
// read is out of time when it starts and nothing waits.
func TestPayoutWalletChangeTrailBoundsTheSessionStoreRead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		previous := payoutWalletTrailSessionKindTimeout
		payoutWalletTrailSessionKindTimeout = 0
		defer func() {
			payoutWalletTrailSessionKindTimeout = previous
		}()
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		byJwt := network.signIn(t, ctx, "password")
		request := payoutWalletTrailTestRequest(t, byJwt, false)
		address := network.consent(t, request.Ctx, 244, 51)
		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 1 || len(records[0].Changes) != 1 || records[0].Changes[0].NewWallet != testMasked(address) {
			t.Fatalf("with a session store out of time: %d trail records", len(records))
		}
		if actor := records[0].Actor; actor == nil || actor.Credential != "sign_in" || actor.SessionKind != "unavailable" || actor.SessionId == nil || *actor.SessionId != *byJwt.SessionId {
			t.Fatalf("with a session store out of time: actor %+v", actor)
		}
	})
}
