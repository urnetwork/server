package model

// POST /auth/network-check answers for the name network create would store,
// under network create's own availability rules, so it answers not available
// exactly when network create refuses the same text. The check validated the
// request's text but searched the network name search for the text itself:
// network create validates it to the name it stores (trimmed, lowercase,
// spaces as dashes), so a taken name, or a name within one edit of one, sent
// with capitals or spaces showed as available, and network create then refused
// it. The check also applied only the near-duplicate rule, so a name held by a
// network this process's search had not loaded yet, or a name in its reclaim
// cooldown, showed as available too. Each test uses an in-memory network name
// search that never loads or polls (Testing_InMemoryNetworkNameSearch).

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/session"
)

// Whether /auth/network-check answers the request's text as available.
func networkCheckAvailable(t testing.TB, ctx context.Context, networkName string) bool {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	defer clientSession.Cancel()
	checked, err := NetworkCheck(
		&NetworkCheckArgs{NetworkName: networkName},
		clientSession,
	)
	if err != nil || checked == nil {
		t.Fatalf("the network check for %q answered %+v, %v", networkName, checked, err)
	}
	return checked.Available
}

// What network create answers for the request's text, as an email sign-up:
// whether it refused, and the refusal. A create it does not refuse takes the
// name.
func networkCreateRefusal(t testing.TB, ctx context.Context, networkName string, userAuth string) (refused bool, message string) {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	defer clientSession.Cancel()
	password := "synthetic-password-1"
	created, err := NetworkCreate(
		NetworkCreateArgs{
			UserName:    "network-check",
			UserAuth:    &userAuth,
			Password:    &password,
			NetworkName: networkName,
			Terms:       true,
		},
		clientSession,
	)
	if err != nil || created == nil {
		t.Fatalf("network create for %q answered %+v, %v", networkName, created, err)
	}
	if created.Error != nil {
		return true, created.Error.Message
	}
	if created.Network == nil {
		t.Fatalf("network create for %q answered %+v, want a network or a refusal", networkName, created)
	}
	return false, ""
}

// A taken name, a name within one edit of it, and a free name, each sent with
// capitals, with surrounding spaces, and with spaces between its words: the
// network check answers not available exactly when network create refuses the
// same text. Network create refuses the taken and the near texts with its
// refusal of a name that is not available, and creates the free ones. Each
// case asks the check before network create, which takes a free name. Every
// text is more than one edit from the taken name as sent, so a check of the
// text itself finds no near name.
func TestNetworkCheckAnswersAsNetworkCreateForTheRequestText(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		// indexed the way network create indexes it
		takenNetworkName := "check-taken-name"
		takenNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, takenNetworkId, takenNetworkName, server.NewId())
		networkNameSearch.Add(ctx, takenNetworkName, takenNetworkId, 0)

		for i, c := range []struct {
			name        string
			networkName string
			// whether network create refuses the text
			refused bool
		}{
			{
				name:        "capitals of the taken name",
				networkName: "Check-Taken-Name",
				refused:     true,
			},
			{
				name:        "surrounding spaces of the taken name",
				networkName: "  check-taken-name  ",
				refused:     true,
			},
			{
				name:        "inner spaces of the taken name",
				networkName: "check taken name",
				refused:     true,
			},
			// check-taken-nome is one substitution from the taken name
			{
				name:        "capitals of a near name",
				networkName: "Check-Taken-Nome",
				refused:     true,
			},
			{
				name:        "surrounding spaces of a near name",
				networkName: "  check-taken-nome  ",
				refused:     true,
			},
			{
				name:        "inner spaces of a near name",
				networkName: "check taken nome",
				refused:     true,
			},
			{
				name:        "capitals of a free name",
				networkName: "Check-Free-Alpha",
				refused:     false,
			},
			{
				name:        "surrounding spaces of a free name",
				networkName: "  check-free-bravo  ",
				refused:     false,
			},
			{
				name:        "inner spaces of a free name",
				networkName: "check free charlie",
				refused:     false,
			},
		} {
			available := networkCheckAvailable(t, ctx, c.networkName)
			refused, message := networkCreateRefusal(t, ctx, c.networkName, fmt.Sprintf("network-check-%d@example.com", i))
			if refused != c.refused || (refused && message != networkNameNotAvailableMessage) {
				t.Errorf("%s: network create for %q refused %t (%q), want refused %t", c.name, c.networkName, refused, message, c.refused)
				continue
			}
			switch {
			case available && refused:
				t.Errorf("%s: the network check for %q answered available, but network create refused it (%q)", c.name, c.networkName, message)
			case !available && !refused:
				t.Errorf("%s: the network check for %q answered not available, but network create took it", c.name, c.networkName)
			}
		}
	})
}

// Network create's availability rules besides the near-duplicate rule: a name
// a network holds that this process's search has not loaded yet (another
// process created the network, and this process loads it from the search's
// update log on its next poll), and a name in its reclaim cooldown, which a
// rename released. The network check answers each as not available, as
// network create refuses it, for the name and for its text with capitals and
// spaces.
func TestNetworkCheckAppliesNetworkCreatesExactNameAndReclaimCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		// held in the database only, not in this process's search
		Testing_CreateNetwork(ctx, server.NewId(), "check-held-elsewhere", server.NewId())
		holdNetworkNameInReclaimCooldown(ctx, "check-in-cooldown")

		for i, c := range []struct {
			name        string
			networkName string
		}{
			{
				name:        "a name held elsewhere",
				networkName: "check-held-elsewhere",
			},
			{
				name:        "a name held elsewhere, with capitals and spaces",
				networkName: " Check Held Elsewhere ",
			},
			{
				name:        "a name in its reclaim cooldown",
				networkName: "check-in-cooldown",
			},
			{
				name:        "a name in its reclaim cooldown, with capitals and spaces",
				networkName: " Check In Cooldown ",
			},
		} {
			available := networkCheckAvailable(t, ctx, c.networkName)
			refused, message := networkCreateRefusal(t, ctx, c.networkName, fmt.Sprintf("network-check-held-%d@example.com", i))
			if !refused || message != networkNameNotAvailableMessage {
				t.Errorf("%s: network create for %q refused %t (%q), want its refusal of a name that is not available", c.name, c.networkName, refused, message)
				continue
			}
			if available {
				t.Errorf("%s: the network check for %q answered available, but network create refused it (%q)", c.name, c.networkName, message)
			}
		}
	})
}
