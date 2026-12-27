//go:build sidecar_pending

package model

// Where a person's private tools run (assistant_addresses_model.go): their
// own computers and cloud computers that hold their lease now and the network's
// enclave, never a colleague's computer or another network's.

import (
	"slices"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestAssistantAddressesAreThePersonsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const root = "assistants.example"
		defer Testing_SetDnsUserRoot(root)()
		networkId, personId, colleagueId := server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "assistants", personId)

		addresses := func(userId server.Id) *AssistantAddresses {
			t.Helper()
			answered, err := GetAssistantAddresses(ctx, networkId, userId)
			if err != nil {
				t.Fatal(err)
			}
			return answered
		}
		if none := addresses(personId); len(none.Computers) != 0 || none.Enclave != "" {
			t.Fatalf("a network with no name serves at %+v", none)
		}
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}

		// a device of userId's in the network, and the host it serves at; tagged
		// is a cloud computer, which they sponsor
		device := func(userId server.Id, tagged bool) (host string) {
			sidecarId := server.NewId()
			clientId := testSidecarHintBind(t, ctx, networkId, networkId, sidecarId, testSidecarKey(t), 1)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_client_owner WHERE client_id = $1`, clientId))
				server.RaisePgResult(tx.Exec(ctx,
					`INSERT INTO network_client_owner (client_id, owner_user_id, sponsor_user_id, tagged)
					VALUES ($1, CASE WHEN $3 THEN NULL ELSE $2::uuid END, CASE WHEN $3 THEN $2::uuid END, $3)`, clientId, userId, tagged))
			})
			return sidecar.AssistantHost(sidecar.Id(networkId), sidecar.Id(sidecarId), "")
		}
		own, second := device(personId, false), device(personId, false)
		// one that is off, which holds no lease
		device(personId, false)
		colleagues, colleaguesCloud, cloud := device(colleagueId, false), device(colleagueId, true), device(personId, true)

		store := NewSocketStore(nil, nil)
		serve := func(names ...string) {
			registrations := []*sidecar.SocketRegistration{}
			for _, name := range names {
				registrations = append(registrations, testSocketStoreEdgeRegistration("tls/443/"+name))
			}
			testSocketStoreApplyWhole(t, ctx, store, connect.Id(networkId), testSocketStoreId(), 1, registrations...)
		}
		serve(own, second+".crew", colleagues, colleaguesCloud, cloud, "assistant-notahost", "www")

		at := func(host string) string { return "https://" + host + "." + label + "." + root + "/mcp" }
		person := addresses(personId)
		if len(person.Computers) != 3 || person.Enclave != "" {
			t.Fatalf("the person's computers are at %+v", person)
		}
		for _, want := range []string{at(own), at(second + ".crew"), at(cloud)} {
			if !slices.Contains(person.Computers, want) {
				t.Errorf("%s isn't among %q", want, person.Computers)
			}
		}
		if colleague := addresses(colleagueId); len(colleague.Computers) != 2 || !slices.Contains(colleague.Computers, at(colleagues)) ||
			!slices.Contains(colleague.Computers, at(colleaguesCloud)) {
			t.Errorf("the colleague's computers are at %q", colleague.Computers)
		}

		serve("mcp")
		if person := addresses(personId); person.Enclave != "https://mcp."+label+"."+root+"/mcp" {
			t.Errorf("the enclave is at %q", person.Enclave)
		}
		if stranger, err := GetAssistantAddresses(ctx, server.NewId(), personId); err != nil || len(stranger.Computers) != 0 || stranger.Enclave != "" {
			t.Errorf("another network answers %+v, %v", stranger, err)
		}
	})
}
