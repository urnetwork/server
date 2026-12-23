package connect

// A transport that declared provide intent records its address as it
// connects, before its client's provide lands, and the first round that reads
// the client not providing clears it (owner, 2026-12-10). Needs the test
// database.

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestAnnounceWithProvideIntentRecordsTheAddressUntilARoundFindsNoProvide(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{"198.51.100.110": addressTestJapan})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		fixture := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.110")
		// the rounds read after the registration is checked
		fixture.settings.SyncConnectionTimeout = 2 * time.Second
		fixture.announce = NewConnectionAnnounceWithProvideIntent(
			fixture.transportCtx, fixture.transportCancel, fixture.networkId, fixture.clientId, fixture.clientAddress,
			model.CreateNetworkClientHandler(ctx), 0, V0TestConfig(), fixture.settings,
		)
		defer fixture.announce.CloseAndWait()
		connectionId := fixture.awaitRegistered(t, testCtx)

		wantHash, _ := server.ClientIpHash("198.51.100.110")
		row := readAddressConnectionRowForTest(ctx, connectionId)
		if !bytes.Equal(row.addressHash, wantHash[:]) {
			t.Fatal("the connection of a transport that declared provide intent did not record its address")
		}
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId); count != 1 {
			t.Fatal("the connection of a transport that declared provide intent is not located")
		}

		// the client never provided: a round clears what the intent recorded
		awaitAddressAnnounceCondition(t, testCtx, "the round clears the address", func() bool {
			row := readAddressConnectionRowForTest(ctx, connectionId)
			located := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId)
			return row.exists && row.addressHash == nil && located == 0
		})
	})
}
