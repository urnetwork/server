package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The chain leg's list of open intents: unpaid ones only, inside the leg's
// times, newest first and those of one time by their reference; and from an
// earlier run's place the ones behind it first, then the rest from the newest
// down. Runs of two read all six in three runs, also where two share a time.
func TestListOpenSolanaPaymentReferencesGoesOnFromAPlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		clientId := server.NewId()
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, ClientId: &clientId})
		now := server.NowUtc().Truncate(time.Microsecond)
		create := func(reference string, age time.Duration, expiresIn time.Duration, signature *string) {
			connect.AssertEqual(t, CreateSolanaPaymentIntent(reference, 5.0, SolanaPlanMonthly, clientSession), nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE solana_payment_intent
					SET created_at = $2, expires_at = $3, tx_signature = $4
					WHERE payment_reference = $1
				`, reference, now.Add(-age), now.Add(expiresIn), signature))
			})
		}
		create("open-0", 20*time.Minute, time.Hour, nil)
		create("open-1", 21*time.Minute, time.Hour, nil)
		create("open-3", 22*time.Minute, time.Hour, nil)
		create("open-2", 22*time.Minute, time.Hour, nil)
		create("open-4", 22*time.Minute, time.Hour, nil)
		create("open-5", 23*time.Minute, time.Hour, nil)
		signature := "synthetic-signature"
		create("paid", 30*time.Minute, time.Hour, &signature)
		create("too-new", time.Minute, time.Hour, nil)
		create("long-expired", 50*time.Hour, -25*time.Hour, nil)

		list := func(after *OpenSolanaPaymentReference, limit int) (opens []*OpenSolanaPaymentReference, references []string) {
			opens = ListOpenSolanaPaymentReferencesInConn(nil, ctx, now.Add(-10*time.Minute), now.Add(-24*time.Hour), after, limit)
			for _, open := range opens {
				references = append(references, open.PaymentReference)
			}
			return
		}
		all := []string{"open-0", "open-1", "open-2", "open-3", "open-4", "open-5"}
		opens, references := list(nil, 10)
		connect.AssertEqual(t, references, all)
		connect.AssertEqual(t, opens[1].CreateTime.Equal(now.Add(-21*time.Minute)), true)

		_, references = list(opens[2], 10)
		connect.AssertEqual(t, references, []string{"open-3", "open-4", "open-5", "open-0", "open-1", "open-2"})
		// a place whose intent is gone, behind every intent or before them
		_, references = list(&OpenSolanaPaymentReference{PaymentReference: "gone", CreateTime: now.Add(-40 * time.Minute)}, 10)
		connect.AssertEqual(t, references, all)
		_, references = list(&OpenSolanaPaymentReference{PaymentReference: "gone", CreateTime: now}, 10)
		connect.AssertEqual(t, references, all)

		var place *OpenSolanaPaymentReference
		read := []string{}
		for range 3 {
			opens, references := list(place, 2)
			read = append(read, references...)
			place = opens[len(opens)-1]
		}
		connect.AssertEqual(t, read, all)
	})
}
