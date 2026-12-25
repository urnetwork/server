// A URL pass claims a few providers at once
// (taskworker/work/provider_url_probe_claim_group.go). A claimed group keeps
// what a claim of one provider had: no other process gets a provider of it, and
// a process that stops gives each of them back at its own expiry.
package model

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Two processes that own one shard, as while a deploy replaces a taskworker,
// claim their groups at the same time. The first is held inside its claim's
// transaction, its rows locked and not yet committed; the second must return
// without waiting for it and without any of its providers.
func TestUrlProbeGroupClaimsOfTwoProcessesShareNoProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		const groupSlots, shardIndex, shardCount = 4, 0, 8
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlProbeFleet(t, now, 512)

		firstClaimed := make(chan struct{})
		releaseFirst := make(chan struct{})
		var claimCount atomic.Int32
		Testing_ProviderUrlProbeClaimSession = func(context.Context, server.PgCanQuery, string) {
			if claimCount.Add(1) == 1 {
				close(firstClaimed)
				<-releaseFirst
			}
		}
		defer func() {
			Testing_ProviderUrlProbeClaimSession = nil
		}()

		first := make(chan []ProviderUrlProbeDue, 1)
		go server.HandleError(func() {
			defer close(first)
			first <- ClaimProviderUrlProbeDue(ctx, now, groupSlots, shardIndex, shardCount)
		})
		select {
		case <-firstClaimed:
		case <-first:
			t.Fatal("the first process's claim ended before its statement ran")
		}
		// a claim that waited for the first one's rows would hang here
		during := ClaimProviderUrlProbeDue(ctx, now, groupSlots, shardIndex, shardCount)
		close(releaseFirst)
		firstDue := <-first
		if len(firstDue) != groupSlots {
			t.Fatalf("the first process claimed %d providers, want its group of %d", len(firstDue), groupSlots)
		}

		// the rest of the shard, claimed in groups by both
		claimed := map[server.Id]int{}
		for _, provider := range append(firstDue, during...) {
			claimed[provider.ClientId]++
		}
		for {
			due := ClaimProviderUrlProbeDue(ctx, now, groupSlots, shardIndex, shardCount)
			if len(due) == 0 {
				break
			}
			for _, provider := range due {
				claimed[provider.ClientId]++
			}
		}
		for clientId, count := range claimed {
			if count != 1 {
				t.Fatalf("provider %s was claimed %d times, want once", clientId, count)
			}
		}
		var shardProviders int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM provider_egress_probe_cycle WHERE slot_id % $1 = $2`,
				shardCount, shardIndex).Scan(&shardProviders))
		})
		if len(claimed) != shardProviders {
			t.Fatalf("the group claims reached %d of the shard's %d providers", len(claimed), shardProviders)
		}
	})
}

// A process stops after its claim, before any completion. Every provider of a
// claimed group is claimable again at the same time as a provider claimed
// alone: one attempt backoff after the claim, and not before.
func TestUrlProbeStoppedProcessReturnsItsGroupAtTheClaimExpiry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		const shardIndex, shardCount = 0, 8
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlProbeFleet(t, now, 512)

		claimOrdinals := map[server.Id]int64{}
		for _, limit := range []int{1, 4} {
			due := ClaimProviderUrlProbeDue(ctx, now, limit, shardIndex, shardCount)
			if len(due) != limit {
				t.Fatalf("a claim for %d providers returned %d", limit, len(due))
			}
			for _, provider := range due {
				claimOrdinals[provider.ClientId] = provider.ClaimOrdinal
			}
		}
		// the shard's other providers stay out of the way
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_egress_probe_cycle SET next_attempt_at = $1 WHERE next_attempt_at <= $2`,
				now.Add(24*time.Hour), now))
		})

		expiry := now.Add(ProviderEgressProbeAttemptBackoff)
		if early := ClaimProviderUrlProbeDue(ctx, expiry.Add(-time.Microsecond), 64, shardIndex, shardCount); len(early) != 0 {
			t.Fatalf("%d claims of a stopped process returned before their expiry", len(early))
		}
		returned := ClaimProviderUrlProbeDue(ctx, expiry, 64, shardIndex, shardCount)
		if len(returned) != len(claimOrdinals) {
			t.Fatalf("%d claims returned at their expiry, want all %d", len(returned), len(claimOrdinals))
		}
		for _, provider := range returned {
			if ordinal, ok := claimOrdinals[provider.ClientId]; !ok || provider.ClaimOrdinal <= ordinal {
				t.Fatalf("provider %s returned with ordinal %d after %d (claimed before: %t)", provider.ClientId, provider.ClaimOrdinal, ordinal, ok)
			}
		}
	})
}
