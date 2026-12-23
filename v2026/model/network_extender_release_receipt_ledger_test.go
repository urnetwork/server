package model

// The ledger with receipts on the real tables and Redis (owner, 2026-12-12):
// concurrent replicas hold the epoch's count and the country cap, no row of
// the database names a device, and the epoch's key is drawn once, shared, and
// deleted after its time. Needs the test database and Redis
// (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Releases with receipts as the route does, on a replica of its own.
type testReceiptReleaseRoute struct {
	*testReleaseRoute
	sealer *connect.ExtenderReleaseReceiptSealer
}

func newTestReceiptReleaseRoute(t testing.TB, ctx context.Context, clock *testReleaseClock, configure func(*connect.ExtenderReleaseSettings)) *testReceiptReleaseRoute {
	t.Helper()
	sealer, err := connect.NewExtenderReleaseReceiptSealer(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return &testReceiptReleaseRoute{
		testReleaseRoute: newTestReleaseRoute(ctx, clock, configure),
		sealer:           sealer,
	}
}

func (self *testReceiptReleaseRoute) releaseWithReceipts(request *connect.ExtenderReleaseRequest) (*connect.ExtenderReleaseResult, error) {
	keyHexes, extenderIds := self.fleet()
	policy := connect.NewExtenderReleaseReceiptPolicy(
		self.secret,
		self.sealer,
		NewNetworkExtenderReleaseReceiptLedger(self.ctx, extenderIds, self.settings),
		NewNetworkExtenderBlockedSource(self.ctx, extenderIds, nil),
		self.settings,
	)
	return policy.ReleaseWithReceipts(request, keyHexes)
}

func testTableRowCount(t testing.TB, ctx context.Context, table string) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count))
	})
	return
}

// Replicas that each read the budget before any wrote it would together deal
// one device past its count. Six replicas ask at once for one identity, each
// eligible for a different record, and with receipts the device is still dealt
// exactly its count; then concurrent identities in one country never put a
// record past its cap.
func TestExtenderReleaseReceiptLedgerReplicasHoldTheCountAndTheCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clock := newTestReleaseClock()
		route := newTestReceiptReleaseRoute(t, ctx, clock, func(settings *connect.ExtenderReleaseSettings) {
			settings.MaxClientsPerExtenderPerCountry = 2
		})
		for i := range 6 {
			testGatedReleaseExtender(t, ctx, i, "", 4)
		}
		keyHexes, _ := route.fleet()
		if connect.ExtenderPartitionCount(len(keyHexes)) != 1 {
			t.Fatalf("fleet of %d in %d partitions, want one", len(keyHexes), connect.ExtenderPartitionCount(len(keyHexes)))
		}

		identity := []byte("synthetic-receipt-concurrent-identity")
		var wait sync.WaitGroup
		results := make(chan *connect.ExtenderReleaseResult, len(keyHexes))
		for i := range keyHexes {
			wait.Add(1)
			go func() {
				defer wait.Done()
				only := keyHexes[i]
				result, err := route.releaseWithReceipts(&connect.ExtenderReleaseRequest{
					Identity:           identity,
					IdentityCreateTime: clock.Now().Add(-60 * 24 * time.Hour),
					Vantage:            fmt.Sprintf("synthetic-vantage-%d", i),
					CountryCode:        "aa",
					Eligible:           func(keyHex string) bool { return keyHex == only },
				})
				if err != nil {
					t.Error(err)
					return
				}
				results <- result
			}()
		}
		wait.Wait()
		close(results)
		disclosed := map[string]bool{}
		for result := range results {
			for _, keyHex := range result.KeyHexes {
				disclosed[keyHex] = true
			}
		}
		if len(disclosed) != 3 {
			t.Fatalf("concurrent replicas dealt the device %d records, want its count of 3", len(disclosed))
		}

		results = make(chan *connect.ExtenderReleaseResult, 8)
		for i := range 8 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				result, err := route.releaseWithReceipts(&connect.ExtenderReleaseRequest{
					Identity:           []byte(fmt.Sprintf("synthetic-receipt-country-identity-%d", i)),
					IdentityCreateTime: clock.Now().Add(-60 * 24 * time.Hour),
					Vantage:            fmt.Sprintf("synthetic-vantage-country-%d", i),
					CountryCode:        "bb",
				})
				if err != nil {
					t.Error(err)
					return
				}
				results <- result
			}()
		}
		wait.Wait()
		close(results)
		byKey := map[string]int{}
		for result := range results {
			for _, keyHex := range result.KeyHexes {
				byKey[keyHex] += 1
			}
		}
		for keyHex, count := range byKey {
			if 2 < count {
				t.Fatalf("record %s released to %d identities in the country, past the cap of 2", keyHex, count)
			}
		}
		// the country's counts, which name no device, hold the same
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT COUNT(*) FROM network_extender_release_country WHERE country_code = 'bb' GROUP BY extender_id`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var count int
					server.Raise(result.Scan(&count))
					if 2 < count {
						t.Fatalf("the ledger counts %d identities for a record in the country, past the cap of 2", count)
					}
				}
			})
		})
		connect.AssertEqual(t, testTableRowCount(t, ctx, "network_extender_release"), 0)
		connect.AssertEqual(t, testTableRowCount(t, ctx, "network_extender_release_request"), 0)
	})
}

// A device's receipts deal it its records again and spend nothing, the
// receipts it keeps back cost it only those records, and a lost epoch key,
// which starts the device's counts again, is mended by the receipts it sends.
func TestExtenderReleaseReceiptLedgerRestoresTheCountFromReceipts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clock := newTestReleaseClock()
		route := newTestReceiptReleaseRoute(t, ctx, clock, nil)
		for i := range 6 {
			testGatedReleaseExtender(t, ctx, i, "", 4)
		}
		request := &connect.ExtenderReleaseRequest{
			Identity:           []byte("synthetic-receipt-restore"),
			IdentityCreateTime: clock.Now().Add(-60 * 24 * time.Hour),
			Vantage:            "synthetic-vantage",
			CountryCode:        "aa",
		}
		release := func() *connect.ExtenderReleaseResult {
			t.Helper()
			result, err := route.releaseWithReceipts(request)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		first := release()
		if len(first.KeyHexes) != 3 || len(first.Receipts) != 3 {
			t.Fatalf("first = %+v, want three records and their receipts", first)
		}
		request.Receipts = first.Receipts
		again := release()
		if !slices.Equal(slices.Sorted(slices.Values(again.KeyHexes)), slices.Sorted(slices.Values(first.KeyHexes))) {
			t.Fatalf("with its receipts = %v, want %v", again.KeyHexes, first.KeyHexes)
		}
		request.Receipts = nil
		if spent := release(); spent.Outcome != connect.ExtenderReleaseOutcomeEpochSpent {
			t.Fatalf("without receipts = %+v, want the spent epoch", spent)
		}

		// the epoch's key is lost: the counts start again, and the receipts
		// mend them
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM extender_release_epoch_key`))
		})
		Testing_ForgetExtenderReleaseEpochKeys()
		request.Receipts = again.Receipts
		if restored := release(); !slices.Equal(slices.Sorted(slices.Values(restored.KeyHexes)), slices.Sorted(slices.Values(first.KeyHexes))) {
			t.Fatalf("after a lost key with receipts = %v, want %v", restored.KeyHexes, first.KeyHexes)
		}
		request.Receipts = nil
		if spent := release(); spent.Outcome != connect.ExtenderReleaseOutcomeEpochSpent {
			t.Fatalf("after the receipts mended the count = %+v, want the spent epoch", spent)
		}
		connect.AssertEqual(t, testTableRowCount(t, ctx, "network_extender_release"), 0)
	})
}

// The epoch's key is drawn once and shared, read again after the refresh, and
// deleted once its epoch and its grace have passed.
func TestExtenderReleaseEpochKeyIsSharedAndDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		timeout := connect.ExtenderReleaseEpochTimeout
		epoch := connect.ExtenderEpoch(server.NowUtc(), timeout)
		Testing_ForgetExtenderReleaseEpochKeys()
		key := ExtenderReleaseEpochKey(ctx, epoch, timeout)
		if len(key) != 32 {
			t.Fatalf("a key of %d bytes", len(key))
		}
		Testing_ForgetExtenderReleaseEpochKeys()
		if again := ExtenderReleaseEpochKey(ctx, epoch, timeout); !bytes.Equal(again, key) {
			t.Fatal("a second process drew another key for the epoch")
		}
		if ExtenderReleaseEpochKeyIfAny(ctx, epoch+5) != nil {
			t.Fatal("a later epoch's key was drawn by a read")
		}
		epochEnd := time.UnixMilli(int64(epoch+1) * timeout.Milliseconds())
		if removed := RemoveExpiredExtenderReleaseEpochKeys(ctx, epochEnd.Add(ExtenderReleaseEpochKeyGrace-time.Minute)); removed != 0 {
			t.Fatalf("%d keys removed within their grace", removed)
		}
		if removed := RemoveExpiredExtenderReleaseEpochKeys(ctx, epochEnd.Add(ExtenderReleaseEpochKeyGrace+time.Minute)); removed != 1 {
			t.Fatalf("%d keys removed past their grace, want 1", removed)
		}
		Testing_ForgetExtenderReleaseEpochKeys()
		if drawn := ExtenderReleaseEpochKey(ctx, epoch, timeout); bytes.Equal(drawn, key) {
			t.Fatal("a deleted key came back")
		}
	})
}
