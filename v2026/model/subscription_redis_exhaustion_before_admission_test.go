// The proof the api makes before a control request's client state query, for
// a route refused for its payer's balance (ProveContractRefusalBeforeAdmission),
// refuses exactly what escrow admission refuses as a proven exhaustion without
// a recovery page, with the same error, and leaves every other request to the
// creation path.
package model

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// A payer's page has run within its hold from the first proven refusal that
// took it until a hold later, and never for a payer that is not listed.
func TestRedisExhaustedPayerPageRanWithinItsHold(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	payers := newRedisExhaustedPayers(5*time.Second, 16)
	payerId := server.NewId()
	if payers.pageRan(payerId, start) {
		t.Fatal("an unlisted payer's page ran")
	}
	payers.note(payerId, start)
	if payers.pageRan(payerId, start) {
		t.Fatal("a listed payer's page ran before any proven refusal took it")
	}
	if !payers.takeRecoveryPage(payerId, start.Add(time.Second)) {
		t.Fatal("the first proven refusal did not take the page")
	}
	if !payers.pageRan(payerId, start.Add(time.Second)) || !payers.pageRan(payerId, start.Add(6*time.Second-time.Millisecond)) {
		t.Fatal("the page did not count as run for its hold")
	}
	if payers.pageRan(payerId, start.Add(6*time.Second)) {
		t.Fatal("the page counted as run past its hold")
	}
	// reading takes nothing: the next proven refusal still finds the page run
	if payers.takeRecoveryPage(payerId, start.Add(2*time.Second)) {
		t.Fatal("a proven refusal within the hold took the page again")
	}
}

// A payer that is not listed, and a listed one whose page has not run in its
// hold, are left to the creation path before anything is read: no grant,
// valve, drain or cap read. Database free, so a read would fail here.
func TestProveContractRefusalBeforeAdmissionReadsNothingUntilAPageRan(t *testing.T) {
	withRedisExhaustedPayersForTest(t)
	payerId, clientId := server.NewId(), server.NewId()
	if err := ProveContractRefusalBeforeAdmission(t.Context(), payerId, clientId, 512); err != nil {
		t.Fatal("an unlisted payer was refused", err)
	}
	exhaustedRedisPayers.note(payerId, time.Now())
	if err := ProveContractRefusalBeforeAdmission(t.Context(), payerId, clientId, 512); err != nil {
		t.Fatal("a payer whose page has not run was refused", err)
	}
	if err := ProveContractRefusalBeforeAdmission(t.Context(), payerId, clientId, 0); err != nil {
		t.Fatal("an empty request was refused", err)
	}
}

// Every grant held: the census refuses and lists the payer, and before any
// proven refusal has run its page the early proof leaves the request to the
// creation path. The next request's proven refusal runs the page; after it
// the early proof refuses with that refusal's error, counts the proof and the
// skipped page, and reserves nothing. A grant with room, and an open
// degradation valve, each leave the request to the creation path again.
func TestProveContractRefusalBeforeAdmissionMatchesTheProvenRefusal(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		withRedisExhaustedPayersForTest(t)
		clients := newEscrowSelectionTestClients(t, ctx)
		ids := redisSelectionTestGrants(t, ctx, clients, 6, 1000, false)
		for index, id := range ids {
			reserved := ByteCount(1000)
			if index == 2 || index == 4 {
				reserved = 900
			}
			redisGrantProbeToken(t, ctx, id, 1000, reserved)
		}

		escrow, _, _, _, censusErr := redisExhaustionCreate(t, ctx, clients, 512)
		if escrow != nil || !errors.Is(censusErr, ErrContractBalanceExhausted) {
			t.Fatal("the census did not refuse the exhausted payer", escrow, censusErr)
		}
		if err := ProveContractRefusalBeforeAdmission(ctx, clients.payerNetworkId, clients.payerId, 512); err != nil {
			t.Fatal("refused before a proven refusal ran the payer's page", err)
		}
		escrow, _, _, _, provenErr := redisExhaustionCreate(t, ctx, clients, 512)
		if escrow != nil || !errors.Is(provenErr, ErrContractBalanceExhausted) {
			t.Fatal("the proof did not refuse the exhausted payer", escrow, provenErr)
		}

		before := redisExhaustionCounts()
		skippedBefore := testutil.ToFloat64(redisContractReservationResults.WithLabelValues("recovery", "skipped"))
		held := redisExhaustionHeld(ctx, ids)
		err := ProveContractRefusalBeforeAdmission(ctx, clients.payerNetworkId, clients.payerId, 512)
		if !errors.Is(err, ErrContractBalanceExhausted) || err.Error() != provenErr.Error() {
			t.Fatal("the early proof's refusal differs from admission's", err, provenErr)
		}
		counts := redisExhaustionCountsSince(before)
		skipped := testutil.ToFloat64(redisContractReservationResults.WithLabelValues("recovery", "skipped")) - skippedBefore
		if counts["exhaustion-proof proven"] != 1 || skipped != 1 {
			t.Fatal("the early proof was not counted as a proven refusal without a page", counts, skipped)
		}
		for _, name := range []string{"reserve-pending accepted", "release-pending accepted", "compensation completed"} {
			if counts[name] != 0 {
				t.Fatal("the early proof still did", name, counts)
			}
		}
		if after := redisExhaustionHeld(ctx, ids); !slices.Equal(held, after) {
			t.Fatal("the early proof moved escrow", held, after)
		}

		restoreValve := Testing_SetZeroContractCost(ctx, true)
		if err := ProveContractRefusalBeforeAdmission(ctx, clients.payerNetworkId, clients.payerId, 512); err != nil {
			t.Fatal("refused while the degradation valve was open", err)
		}
		restoreValve()

		redisSelectionTestGrants(t, ctx, clients, 1, 1000, false)
		if err := ProveContractRefusalBeforeAdmission(ctx, clients.payerNetworkId, clients.payerId, 512); err != nil {
			t.Fatal("refused a payer with a grant that has room", err)
		}
		escrow, _, _, _, err = redisExhaustionCreate(t, ctx, clients, 512)
		if err != nil || escrow == nil {
			t.Fatal("the creation path did not fund the payer the early proof left to it", escrow, err)
		}
	})
}
