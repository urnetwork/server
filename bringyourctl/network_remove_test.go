package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
)

// `bringyourctl network remove` drops a network's sign-in addresses with it.
// Before the 2026-11-13 review it queued no RemoveProductUpdates for them, as
// the account deletion does, so the Brevo contact stayed after a support
// deletion. It queues one per address now, in the removal's transaction; a
// refused removal queues none.
func TestNetworkRemoveQueuesTheBrevoContactRemoval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		functionName := task.NewTaskTargetWithPost(controller.RemoveProductUpdates, controller.RemoveProductUpdatesPost).TargetFunctionName()
		queued := func(userAuth string) (n int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*) FROM pending_task WHERE function_name = $1 AND args_json::jsonb->>'user_auth' = $2`,
					functionName,
					userAuth,
				).Scan(&n))
			})
			return
		}

		networkId := server.NewId()
		userId := server.NewId()
		userAuth := model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("synthetic-remove-%s", networkId), userId)
		if n := queued(userAuth); n != 0 {
			t.Fatalf("%d removal(s) queued before the command", n)
		}
		var stdout bytes.Buffer
		if code := runNetworkRemove(ctx, &stdout, networkId, userId); code != 0 {
			t.Fatalf("network remove exited %d: %s", code, stdout.String())
		}
		if model.NetworkExists(ctx, networkId) {
			t.Fatal("the network was not removed")
		}
		if n := queued(userAuth); n != 1 {
			t.Fatalf("%d Brevo contact removal(s) queued for the removed address, want 1", n)
		}
		if out := stdout.String(); !strings.Contains(out, "1 sign-in address(es) queued for removal from Brevo") || strings.Contains(out, userAuth) {
			t.Fatalf("output = %q, want the count and never the address", out)
		}

		// an active Stripe renewal refuses the removal: nothing is queued
		refusedNetworkId := server.NewId()
		refusedUserId := server.NewId()
		refusedUserAuth := model.Testing_CreateNetwork(ctx, refusedNetworkId, fmt.Sprintf("synthetic-refused-%s", refusedNetworkId), refusedUserId)
		now := server.NowUtc()
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          refusedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-time.Hour),
			EndTime:            now.Add(24 * time.Hour),
			SubscriptionMarket: model.SubscriptionMarketStripe,
			TransactionId:      "in_synthetic_refused_remove",
		}); err != nil {
			t.Fatalf("add renewal: %v", err)
		}
		stdout.Reset()
		if code := runNetworkRemove(ctx, &stdout, refusedNetworkId, refusedUserId); code != 1 {
			t.Fatalf("a refused removal exited %d: %s", code, stdout.String())
		}
		if !model.NetworkExists(ctx, refusedNetworkId) {
			t.Fatal("a refused removal removed the network")
		}
		if n := queued(refusedUserAuth); n != 0 {
			t.Fatalf("a refused removal queued %d Brevo contact removal(s)", n)
		}
	})
}

// What `bringyourctl network remove` prints for each removal: a removal's
// queued Brevo contact removals counted, the last Owner's refusal naming the
// team and what to do first (§7.5's last Owner, owner decision 329).

// Pure: a removal, and each refusal with its outcome.
func TestNetworkRemoveTextAnswersEachOutcome(t *testing.T) {
	networkId := server.NewId()
	for _, c := range []struct {
		outcome model.RemoveNetworkOutcome
		text    string
		removed bool
	}{
		{outcome: model.RemoveNetworkRemoved, text: "network " + networkId.String() + " removed; 0 sign-in address(es) queued for removal from Brevo\n", removed: true},
		{outcome: model.RemoveNetworkNotFound, text: "network " + networkId.String() + " was not removed: not_found\n"},
		{outcome: model.RemoveNetworkStripeRenewalActive, text: "network " + networkId.String() + " was not removed: stripe_renewal_active\n"},
		{outcome: model.RemoveNetworkStoreRenewalUnchecked, text: "network " + networkId.String() + " was not removed: store_renewal_unchecked\n"},
		{outcome: model.RemoveNetworkGammaChargeInFlight, text: "network " + networkId.String() + " was not removed: gamma_charge_in_flight\n"},
		// a last Owner's refusal without its team still refuses
		{outcome: model.RemoveNetworkLastTeamOwner, text: "network " + networkId.String() + " was not removed: last_team_owner\n"},
	} {
		text, removed := networkRemoveText(networkId, &model.RemoveNetworkResult{Outcome: c.outcome})
		if text != c.text || removed != c.removed {
			t.Errorf("%s: printed %q removed %v, want %q %v", c.outcome, text, removed, c.text, c.removed)
		}
	}
}

// Pure: the last Owner's refusal names the team, by id and name, and says to
// make another member Owner or delete the team first.
func TestNetworkRemoveTextNamesTheLastOwnersTeam(t *testing.T) {
	networkId := server.NewId()
	teamNetworkId := server.NewId()
	text, removed := networkRemoveText(networkId, &model.RemoveNetworkResult{
		Outcome: model.RemoveNetworkLastTeamOwner,
		LastOwnerTeam: &model.LastOwnerTeam{
			NetworkId:   teamNetworkId,
			NetworkName: "synthetic-team",
		},
	})
	if removed {
		t.Fatal("the last Owner's refusal reads as removed")
	}
	for _, part := range []string{
		"network " + networkId.String() + " was not removed: last_team_owner",
		"the user is the last Owner of team " + teamNetworkId.String() + " (synthetic-team)",
		"make another member Owner, or delete the team, first",
	} {
		if !strings.Contains(text, part) {
			t.Fatalf("printed %q, missing %q", text, part)
		}
	}
	text, removed = networkRemoveText(networkId, &model.RemoveNetworkResult{
		Outcome:       model.RemoveNetworkLastTeamOwner,
		LastOwnerTeam: &model.LastOwnerTeam{NetworkId: teamNetworkId, NetworkName: "synthetic-team", ThroughIdp: true},
	})
	if want := "only Owner of team " + teamNetworkId.String() + " (synthetic-team) who has signed in through the IdP it requires"; removed || !strings.Contains(text, want) {
		t.Fatalf("printed %q removed %t, want %q", text, removed, want)
	}
}
