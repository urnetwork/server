package localclient

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The sdk reads the devices list a page or one device at a time (GET
// /network/clients with `limit`, `cursor` or `client_id`), and the local
// authority refused every query but a key history's. Through it a devices
// list read is answered as over HTTP: a page, one device, or with no query
// the whole list; any other query is still refused.
func TestAuthorityNetworkClientsReadsAPageOrOneDevice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		owner, _ := authorityTestOwner(t, ctx)
		clientIds := map[server.Id]bool{owner.clientId: true}
		for i := range 2 {
			clientId := server.NewId()
			model.Testing_CreateDevice(ctx, owner.networkId, server.NewId(), clientId, fmt.Sprintf("device %d", i), "test")
			clientIds[clientId] = true
		}

		get := func(query string) *model.NetworkClientsResult {
			t.Helper()
			raw, err := owner.Get(ctx, owner.apiUrl+"/network/clients"+query, owner.token())
			if err != nil {
				t.Fatalf("GET /network/clients%s: %v", query, err)
			}
			var result model.NetworkClientsResult
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			return &result
		}

		// the whole list
		connect.AssertEqual(t, len(get("").Clients), 3)

		// a page, then the next one
		readClientIds := map[server.Id]bool{}
		page := get("?limit=2")
		connect.AssertEqual(t, len(page.Clients), 2)
		if page.NextCursor == nil {
			t.Fatal("a page before the last has no next cursor")
		}
		for _, client := range page.Clients {
			readClientIds[client.ClientId] = true
		}
		page = get("?limit=2&cursor=" + *page.NextCursor)
		connect.AssertEqual(t, len(page.Clients), 1)
		connect.AssertEqual(t, page.NextCursor, (*string)(nil))
		readClientIds[page.Clients[0].ClientId] = true
		connect.AssertEqual(t, readClientIds, clientIds)

		// one device
		one := get("?client_id=" + owner.clientId.String())
		connect.AssertEqual(t, len(one.Clients), 1)
		connect.AssertEqual(t, one.Clients[0].ClientId, owner.clientId)

		for _, query := range []string{"?other=1", "?limit=2&limit=3", "?registration=v2"} {
			if _, err := owner.Get(ctx, owner.apiUrl+"/network/clients"+query, owner.token()); err == nil {
				t.Fatalf("GET /network/clients%s was answered", query)
			}
		}
	})
}
