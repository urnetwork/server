package model

// POST /auth/network-check (NetworkCheck) and network create refuse a name
// that could pass for another network's or for URnetwork's own. The
// near-duplicate rule compared raw edits only: a name drawn like another
// network's name but two or more edits from it (vv for w, rn for m, digits for
// letters) passed, and so did names that read as URnetwork's own or its
// support, which no rule reserved. The check answered them available and
// network create took them. Each test uses an in-memory network name search
// that never loads or polls (Testing_InMemoryNetworkNameSearch).

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Names drawn like another network's name, each two or more edits from it, and
// names that read as URnetwork's own or its support with no network holding
// them: the network check answers each not available, and network create
// refuses each with its refusal of a name that is not available.
func TestNetworkCheckAndCreateRefuseLookalikesAndReservedNames(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		// indexed the way network create indexes them
		for _, takenNetworkName := range []string{
			"harbor-lantern",
			"willow-crown",
			"silent-meadow",
			"copper-kettle",
		} {
			takenNetworkId := server.NewId()
			Testing_CreateNetwork(ctx, takenNetworkId, takenNetworkName, server.NewId())
			networkNameSearch.Add(ctx, takenNetworkName, takenNetworkId, 0)
		}

		networkNames := []string{
			// rn for m: two edits from harbor-lantern
			"harbor-lantem",
			// vv for w, twice: four edits from willow-crown
			"vvillow-crovvn",
			// digits for letters: two edits from silent-meadow
			"s1lent-m3adow",
			// digits for letters and one more edit: three edits from
			// copper-kettle
			"c0pper-ketl1e",
			// URnetwork's own names and its support
			"urnetvvork",
			"umetwork",
			"urnetwork-support",
			"official-support",
			"bringyour-help",
			"ur-team",
		}
		// every check first: a create that takes a name counts against
		// network create's limit for the address
		for _, networkName := range networkNames {
			if networkCheckAvailable(t, ctx, networkName) {
				t.Errorf("the network check answers %q available", networkName)
			}
		}
		for i, networkName := range networkNames {
			refused, message := networkCreateRefusal(t, ctx, networkName, fmt.Sprintf("lookalike-%d@example.com", i))
			if !refused || message != networkNameNotAvailableMessage {
				t.Errorf("network create for %q answered refused %t %q, want the refusal %q", networkName, refused, message, networkNameNotAvailableMessage)
			}
		}
	})
}

// Names that only share letters with another network's, or with URnetwork's,
// stay available, and network create takes them. Five creates, as many as
// network create allows from one address.
func TestNetworkCheckAndCreateKeepNamesThatOnlyShareLetters(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		takenNetworkName := "harbor-lantern"
		takenNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, takenNetworkId, takenNetworkName, server.NewId())
		networkNameSearch.Add(ctx, takenNetworkName, takenNetworkId, 0)

		for i, networkName := range []string{
			"harbor-beacon",
			"your-network",
			"bring-your-own-vpn",
			"my-urnetwork-node",
			"team-rocket",
		} {
			if !networkCheckAvailable(t, ctx, networkName) {
				t.Errorf("the network check answers %q not available", networkName)
			}
			if refused, message := networkCreateRefusal(t, ctx, networkName, fmt.Sprintf("distinct-%d@example.com", i)); refused {
				t.Errorf("network create refused %q: %q", networkName, message)
			}
		}
	})
}
