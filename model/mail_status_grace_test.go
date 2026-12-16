//go:build sidecar_pending

package model

// GET /mail/status's storage_full in a downgrade's grace (STORAGE-814 T59; D-MAIL-20, D-MAIL-21; FS-136's mail
// clauses): a chosen downgrade's hosted mail repos take no deposit, so storage_full reads true and a receiver that still
// serves them answers RCPT 452 4.2.2; a lapse's take mail until the hosted count reaches the storage limit the network
// had while paying, storage_full reading true from there; outside a grace it reads the storage limit alone. Under -tags
// sidecar_pending through .stack/server-test.sh, since network_quota_state is MG2's and mail's rows MG7's.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestMailStatusStorageFullInADowngradeGrace(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		defer Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{"storage": 2000})()
		now := server.NowUtc()
		end := now.Add(80 * testGraceDay).Truncate(time.Microsecond)
		storageFull := func(networkId server.Id) bool {
			t.Helper()
			status, err := GetMailStatus(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, mailGraceRefusesDeposits(ctx, networkId), status.StorageFull)
			return status.StorageFull
		}

		// outside a grace, a Community network's hosted storage is never full
		outside := testingSidecarLimitNetwork(t, ctx)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, outside, 5000), nil)
		connect.AssertEqual(t, storageFull(outside), false)

		// a chosen downgrade's grace takes no mail at all
		chosen := testingSidecarLimitNetwork(t, ctx)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, chosen, 1), nil)
		testingStartGrace(t, ctx, chosen, NetworkDowngradeGraceKindChosen, end)
		connect.AssertEqual(t, storageFull(chosen), true)

		// a lapse's takes mail under the paid limit it fell from, and none at it
		lapsed := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, lapsed, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, lapsed), NetworkTierFree)
		testingStartGrace(t, ctx, lapsed, NetworkDowngradeGraceKindLapse, end)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, lapsed, 1999), nil)
		connect.AssertEqual(t, storageFull(lapsed), false)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, lapsed, 2000), nil)
		connect.AssertEqual(t, storageFull(lapsed), true)

		// paying lifts it
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, ClearNetworkDowngradeGraceInTx(ctx, tx, chosen), true)
		})
		connect.AssertEqual(t, storageFull(chosen), false)
	})
}
