//go:build sidecar_pending

package model

// A label's draw beside its network's deletion (§12.5; I-14, D-DNS-10): the two take the network's label lock, so
// whichever commits first, the deletion leaves no live name, zone or record behind it, also in a root the network held
// no label in. Barriers are observed lock waits; no sleeps.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Requires that root holds no live name, no zone row and no record of the network.
func testDnsRequireNothingLive(t testing.TB, ctx context.Context, root string, networkId server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		liveCount := 0
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM dns_label WHERE root = $1 AND network_id = $2 AND state = $3`,
			root,
			networkId,
			DnsLabelStateLive,
		).Scan(&liveCount))
		if liveCount != 0 {
			t.Errorf("a deleted network keeps %d live names", liveCount)
		}
		if state := getDnsZoneStateInTx(ctx, conn, root, networkId); state != nil {
			t.Errorf("a deleted network keeps a zone: %+v", state)
		}
		if rows := getDnsZoneRowsInTx(ctx, conn, root, networkId); len(rows) != 0 {
			t.Errorf("a deleted network keeps %d records", len(rows))
		}
	})
	if rows := testDnsSnapshotRows(t, ctx, root); len(rows) != 0 {
		t.Errorf("the root serves a deleted network's %+v", rows)
	}
}

// A first need draws the network's label, and its deletion begins before the draw commits: the deletion waits for the
// draw, then withdraws the label and its zone with the rest.
func TestDnsLabelDrawnDuringItsNetworksDeletionIsWithdrawn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, userId := testDnsLabelNetwork(t, ctx)

		pids := make(chan int32, 1)
		release := make(chan struct{})
		label := ""
		drawn := runPaymentModelTest(func() (returnErr error) {
			server.Tx(ctx, func(tx server.PgTx) {
				label, returnErr = EnsureNetworkLabelInTx(ctx, tx, networkId, root)
				pids <- lastOwnerTestBackendPid(ctx, tx)
				<-release
			}, server.TxReadCommitted, server.OptNoRetry())
			return
		})
		var drawPid int32
		select {
		case drawPid = <-pids:
		case err := <-drawn:
			t.Fatalf("the draw ended early: %v", err)
		}
		removed := runPaymentModelTest(func() error {
			if success, _ := RemoveNetwork(ctx, networkId, &userId); !success {
				return errors.New("the network was not removed")
			}
			return nil
		})
		_, waitErr := waitForLastOwnerLockWaiter(ctx, drawPid)
		close(release)
		if err := awaitPaymentModelTest(drawn); err != nil {
			t.Fatal(err)
		}
		if err := awaitPaymentModelTest(removed); err != nil {
			t.Fatal(err)
		}
		if waitErr != nil {
			t.Errorf("the deletion did not wait for the label being drawn: %v", waitErr)
		}
		if label == "" {
			t.Fatal("no label was drawn")
		}
		testDnsRequireNothingLive(t, ctx, root, networkId)
		server.Db(ctx, func(conn server.PgConn) {
			if !DnsNameHeldInTx(ctx, conn, label) {
				t.Error("the deletion freed the label")
			}
		})
	})
}

// A request already past its credential's check when its network's deletion committed draws no label in a root the
// network held none in: its first need, an order's names, its zone, its edge rows and a lost name's reclaim are each
// refused, and nothing is written.
func TestDnsLabelOfADeletedNetworkIsNeverDrawn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, userId := testDnsLabelNetwork(t, ctx)
		incidentId := server.NewId()
		label := "lost00007"
		name := testDnsCtName(root, label)
		key, leaf := testDnsReclaimLeaf(t, name)
		if _, err := ReplayDnsCtNames(ctx, root, incidentId, []*DnsCtName{{Name: name, LeafSha256: sidecar.DnsReclaimLeafSha256(leaf)}}, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		if success, _ := RemoveNetwork(ctx, networkId, &userId); !success {
			t.Fatal("the network was not removed")
		}
		serial := testDnsSerialNow(t, ctx, root)

		for _, draw := range []struct {
			name string
			draw func() error
		}{
			{name: "its first need", draw: func() error {
				_, err := EnsureNetworkLabel(ctx, networkId, root)
				return err
			}},
			{name: "an order's names", draw: func() error {
				_, _, err := GetNetworkTlsCertNames(ctx, networkId, root, true)
				return err
			}},
			{name: "its zone", draw: func() error {
				_, err := EnsureNetworkZone(ctx, networkId, root)
				return err
			}},
			{name: "its edge rows", draw: func() error {
				_, err := DnsSyncEdgeRecords(ctx, networkId, root, true, true)
				return err
			}},
		} {
			if err := draw.draw(); !errors.Is(err, ErrDnsZoneUnlabeled) {
				t.Errorf("%s: %v", draw.name, err)
			}
		}
		reclaim := &DnsLabelReclaim{Root: root, NetworkId: networkId, Request: testDnsReclaimRequest(t, key, leaf, name, networkId, incidentId), ActorKind: AdminEventActorSystem}
		answer, err := ReclaimDnsLabel(ctx, reclaim)
		if err == nil {
			t.Errorf("a deleted network reclaimed %+v", answer)
		} else if apiError := testDnsApiError(t, err); apiError.Status != http.StatusForbidden || apiError.Code != sidecar.DnsApiCodeRefused {
			t.Errorf("the reclaim: %+v", apiError)
		}

		requireDnsSerial(t, ctx, root, serial)
		testDnsRequireNothingLive(t, ctx, root, networkId)
		if _, _, err := ResolveNetworkLabel(ctx, root, label, true); !errors.Is(err, sidecar.ErrNetworkLabelUnknown) {
			t.Errorf("the lost name resolves: %v", err)
		}
	})
}
