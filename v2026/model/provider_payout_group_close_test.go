package model

// The payout group read while an epoch's wallet resolutions are written in one
// transaction, as when an epoch closes.

import (
	"context"
	"crypto/md5"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

const (
	payoutCloseTestFirstEpoch    = 21
	payoutCloseTestSettledEpochs = 4
	// clients an epoch resolves: the planner reads a small table another way
	payoutCloseTestEpochClients = 60000
	// clients per read, as many as one read of a full window asks for
	payoutCloseTestReadClients = 64
	payoutCloseTestColdkeys    = 16
)

// One epoch's resolutions of the first count clients, whose ids are in no order:
// client i selects coldkey 1 + i mod 16 in every epoch.
func payoutCloseTestInsertSql(epoch int, count int) string {
	return fmt.Sprintf(`
		INSERT INTO st_payout_wallet_resolution (
			deployment_key, epoch, no_id, client_id, network_id, mode, coldkey,
			consent_hash, consent_generation, head_hash, head_generation
		)
		SELECT '%s', %d, 1, md5('client' || i)::uuid, %s, 'network', %s,
			decode(repeat('01', 32), 'hex'), 1, decode(repeat('01', 32), 'hex'), 1
		FROM generate_series(0, %d) AS i`,
		string(testStDeploymentKey), epoch,
		attributionPlanUuidSql("a2000000", "i"),
		attributionPlanColdkeySql(fmt.Sprintf("1 + i %% %d", payoutCloseTestColdkeys)),
		count-1,
	)
}

func payoutCloseTestClientIds() []server.Id {
	clientIds := make([]server.Id, payoutCloseTestReadClients)
	for i := range clientIds {
		clientIds[i] = server.Id(md5.Sum(fmt.Appendf(nil, "client%d", i)))
	}
	return clientIds
}

func payoutCloseTestExec(ctx context.Context, statements ...string) {
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		for _, statement := range statements {
			server.RaisePgResult(conn.Exec(ctx, statement))
		}
	}, server.OptReadWrite(), server.OptNoRetry())
}

// Settles the test's epochs and returns the newest.
func payoutCloseTestSettle(ctx context.Context, count int) int {
	// only the test vacuums the table
	payoutCloseTestExec(ctx, `ALTER TABLE st_payout_wallet_resolution SET (autovacuum_enabled = false)`)
	newestEpoch := payoutCloseTestFirstEpoch + payoutCloseTestSettledEpochs - 1
	for epoch := payoutCloseTestFirstEpoch; epoch <= newestEpoch; epoch += 1 {
		payoutCloseTestExec(ctx, payoutCloseTestInsertSql(epoch, count))
	}
	payoutCloseTestExec(ctx, `VACUUM (ANALYZE) st_payout_wallet_resolution`)
	return newestEpoch
}

// Runs do while an open transaction has written the epoch's count resolutions.
func payoutCloseTestWhileWritten(ctx context.Context, epoch int, count int, do func()) {
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `BEGIN`))
		server.RaisePgResult(conn.Exec(ctx, payoutCloseTestInsertSql(epoch, count)))
		do()
		server.RaisePgResult(conn.Exec(ctx, `COMMIT`))
	}, server.OptReadWrite(), server.OptNoRetry())
}

// Whether every client's groups name the coldkey its resolutions selected.
func payoutCloseTestGrouped(clientIds []server.Id, clientPayoutGroups map[server.Id]providerPayoutGroup) bool {
	for i, clientId := range clientIds {
		coldkeyKey := fmt.Sprintf("coldkey:%064x", 1+i%payoutCloseTestColdkeys)
		if !slices.Contains(clientPayoutGroups[clientId].keys, coldkeyKey) {
			return false
		}
	}
	return true
}

// The root cause: the read searched for the newest epoch once for each client
// and epoch, and each search passed every resolution of an epoch being
// written, so a read could take longer than a request gives it until that
// epoch committed. The read answers in that time, with the settled epochs'
// coldkeys, while the next epoch's resolutions are written.
func TestProviderPayoutGroupsAreReadWhileAnEpochIsWritten(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		readTimeout := DefaultEgressIndexSettings().PayoutGroupReadTimeout
		clientIds := payoutCloseTestClientIds()
		read := func(timeout time.Duration) (map[server.Id]providerPayoutGroup, error) {
			readCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return readProviderPayoutGroups(readCtx, clientIds)
		}

		newestEpoch := payoutCloseTestSettle(ctx, payoutCloseTestEpochClients)
		// a process that has served requests before the epoch closes
		grouped := false
		for deadline := time.Now().Add(30 * time.Second); !grouped && time.Now().Before(deadline); {
			clientPayoutGroups, err := read(10 * time.Second)
			if err != nil {
				t.Fatalf("read settled epochs: %v", err)
			}
			if grouped = payoutCloseTestGrouped(clientIds, clientPayoutGroups); !grouped {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !grouped {
			t.Fatal("the read of settled epochs does not name their coldkeys")
		}

		payoutCloseTestWhileWritten(ctx, newestEpoch+1, payoutCloseTestEpochClients, func() {
			// a loaded machine may hold one read up: three in a row are the read's own cost
			var err error
			for range 3 {
				var clientPayoutGroups map[server.Id]providerPayoutGroup
				if clientPayoutGroups, err = read(readTimeout); err == nil {
					if !payoutCloseTestGrouped(clientIds, clientPayoutGroups) {
						t.Error("while an epoch is written, the read does not name the settled epochs' coldkeys")
					}
					return
				}
			}
			t.Errorf("while an epoch is written, three reads in a row took more than %v: %v", readTimeout, err)
		})
	})
}
