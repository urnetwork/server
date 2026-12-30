//go:build sidecar_pending

package controller

// The routes about names that need no sign-in (sidecar DESIGN-NAMES.md, sections 3 and 4): whom a call counts for, and the
// public list of the addresses that came to another network.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Any number of strangers shut the form for each other alone. A network that is signed in, and whoever has their case's key,
// count for themselves, and a device's token counts as a stranger.
func TestNetworkNameFormCountsASideAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		limit := &networkNameFormLimit{target: "synthetic", limit: 1, lookback: time.Hour}
		stranger := func(i int) *session.ClientSession {
			clientSession := session.Testing_CreateClientSession(ctx, nil)
			// a /56 of its own: all addresses of one count as one stranger (server.ClientIpHashForAddr)
			clientSession.ClientAddress = fmt.Sprintf("[2001:db8:0:%x00::1]:4000", i)
			return clientSession
		}
		for i := 1; i <= 100; i += 1 {
			if err := limit.take(stranger(i), ""); err != nil {
				t.Fatalf("stranger %d: %v", i, err)
			}
		}
		if err := limit.take(stranger(101), ""); err == nil {
			t.Fatal("the shared count has no end")
		}
		networkId, clientId, caseId := server.NewId(), server.NewId(), server.NewId()
		signedIn := stranger(102)
		signedIn.ByJwt = &session.ByJwt{NetworkId: networkId, UserId: server.NewId()}
		device := stranger(103)
		device.ByJwt = &session.ByJwt{NetworkId: networkId, UserId: signedIn.ByJwt.UserId, ClientId: &clientId}
		if caller := networkNameFormCaller(device, "", ""); caller != "" {
			t.Errorf("a device's token counts as %q", caller)
		}
		if caller := networkNameFormCaller(stranger(104), caseId.String(), "wrong"); caller != "" {
			t.Errorf("a wrong key counts as %q", caller)
		}
		for what, caller := range map[string]string{
			"a network":      networkNameFormCaller(signedIn, "", ""),
			"the mail's key": networkNameFormCaller(stranger(105), caseId.String(), model.NetworkNameCaseKey(caseId)),
		} {
			if err := limit.take(stranger(106), caller); caller == "" || err != nil {
				t.Errorf("%s (%q) is shut out by strangers: %v", what, caller, err)
			}
			if err := limit.take(stranger(107), caller); err == nil {
				t.Errorf("%s has no limit of its own", what)
			}
		}
	})
}

// However often the public list is asked for, the tables are read once in five minutes.
func TestNetworkNameMovedListIsReadOnceInAWhile(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		move := func(name string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx, `INSERT INTO network_name_history (history_id, network_name, to_network_id, cause, create_time) VALUES ($1, $2, $3, $4, $5)`,
					server.NewId(), name, server.NewId(), model.NetworkNameCauseAddress, now,
				))
			})
		}
		list := &networkNameMovedList{}
		move("ravenwood")
		if read := list.read(ctx, now); len(read) != 1 {
			t.Fatalf("the list has %d addresses", len(read))
		}
		move("raven-hill")
		if read := list.read(ctx, now.Add(NetworkNameMovedAddressesAge-time.Second)); len(read) != 1 {
			t.Fatalf("the tables were read again, %d addresses", len(read))
		}
		if read := list.read(ctx, now.Add(NetworkNameMovedAddressesAge)); len(read) != 2 || read[0].Name != "raven-hill" {
			t.Fatalf("after five minutes the list has %d addresses", len(read))
		}
	})
}
