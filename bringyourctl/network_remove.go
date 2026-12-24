// bringyourctl network remove removes a network and its users for support,
// as the account deletion does but without its store steps: no store snapshot
// is passed, so any active Stripe, App Store or Google Play renewal refuses
// the removal (cancel it at the store, or let it end, first). A user that is
// the last Owner of a team is refused as the route refuses it (§7.5's last
// Owner), and the refusal names the team. The removal queues the Brevo
// contact removal of every sign-in address in its own transaction
// (controller.RemoveNetworkAndContacts); until the 2026-11-13 review this
// command dropped the addresses and queued nothing, so the contacts stayed in
// Brevo.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func networkRemove(opts docopt.Opts) {
	networkIdStr, _ := opts.String("--network_id")
	userIdStr, _ := opts.String("--user_id")

	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	userId, err := server.ParseId(userIdStr)
	if err != nil {
		panic(err)
	}
	if code := runNetworkRemove(context.Background(), os.Stdout, networkId, userId); code != 0 {
		os.Exit(code)
	}
}

// Removes the network and returns the exit code. Prints the outcome
// (networkRemoveText).
func runNetworkRemove(ctx context.Context, stdout io.Writer, networkId server.Id, userId server.Id) int {
	// an in-process owner of no user and no address, as the queued removal
	// tasks need one
	clientSession := session.NewLocalClientSession(ctx, "", nil)
	defer clientSession.Cancel()
	text, removed := networkRemoveText(networkId, controller.RemoveNetworkAndContacts(clientSession, networkId, &userId, nil))
	fmt.Fprint(stdout, text)
	if !removed {
		return 1
	}
	return 0
}

// What `network remove` prints for the removal, and whether it removed the
// network. A removal says how many sign-in addresses it queued for removal
// from Brevo, never the addresses; the last Owner's refusal names the team and
// what to do first.
func networkRemoveText(networkId server.Id, removal *model.RemoveNetworkResult) (string, bool) {
	switch removal.Outcome {
	case model.RemoveNetworkRemoved:
		return fmt.Sprintf("network %s removed; %d sign-in address(es) queued for removal from Brevo\n", networkId, len(removal.UserAuths)), true
	case model.RemoveNetworkLastTeamOwner:
		if team := removal.LastOwnerTeam; team != nil {
			format := "network %s was not removed: %s: the user is the last Owner of team %s (%s); make another member Owner, or delete the team, first\n"
			if team.ThroughIdp {
				format = "network %s was not removed: %s: the user is the only Owner of team %s (%s) who has signed in through the IdP it requires; have another Owner sign in through it, stop requiring it, or delete the team, first\n"
			}
			return fmt.Sprintf(
				format,
				networkId,
				removal.Outcome,
				team.NetworkId,
				team.NetworkName,
			), false
		}
	}
	return fmt.Sprintf("network %s was not removed: %s\n", networkId, removal.Outcome), false
}
