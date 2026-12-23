package controller

// st_ledger_v2_payout_hold_deleted_db_test.go — a payout hold on a network
// whose account is deleted before its held epochs are built (owner decision
// 56, 2026-12-12, "Holds match extender ids"). The deletion stubs the
// account's extenders at once, so their records name no network; the hold
// matches the census rows by the extender ids recorded for it, by the
// settlement turn or by the deletion itself.

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/urfoundation/sn/v2026/ledger"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The extender network's hold is placed after epoch 2's census is captured;
// with recordByTurn the settlement turn records the network's extenders, and
// without it only the account deletion does, in the transaction that stubs
// them. Then the account is deleted, and only then is the root over epochs 1
// and 2 built. The extender's census row and its provider row in epoch 2 pay
// pay_to, which takes the extender's whole share of the epoch, its row's and
// its pool share; the extender's own coldkey is paid nothing for epoch 2 and
// keeps epoch 1, outside the hold. The amounts are exactly those of a hold on
// a live account (TestStLedgerV2BuilderHoldsAHeldNetworksExtenderCensusRows).
func testStLedgerV2BuilderHoldsADeletedAccountsExtenders(t *testing.T, recordByTurn bool) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := payoutHoldExtenderFixture(t)
		own, ext, receiver := server.NewId(), server.NewId(), server.NewId()
		ownNetwork, extNetwork, origin := server.NewId(), server.NewId(), server.NewId()
		f.consents.providerChain(t, own, ownNetwork, [2]uint64{11, 1})
		f.consents.providerChain(t, ext, extNetwork, [2]uint64{16, 1})
		f.consents.flush(t)
		ownKey, extKey, payTo := f.consents.public(t, 11), f.consents.public(t, 16), f.consents.public(t, 34)
		payoutHoldExtender(f, ext, extNetwork, "198.51.100.9", ledgerV2BuildTime(150))
		payoutHoldExtender(f, receiver, origin, "203.0.113.7", ledgerV2BuildTime(150))
		other := server.NewId()
		for _, authority := range []*StPayoutEpochAuthority{ledgerV2BuildAuthority(1), ledgerV2BuildAuthority(2)} {
			f.pooledContract(authority.StartTime.Add(time.Minute), origin, &origin, ledgerV2BuildUsage{receiver, origin, 500}, ledgerV2BuildUsage{ext, extNetwork, 500})
			f.pooledContract(authority.StartTime.Add(2*time.Minute), other, &other, ledgerV2BuildUsage{own, ownNetwork, 1000})
		}
		if outcome := stLedgerV2CaptureExtenderCensus(f.ctx, f.cfg, f.chain, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("census capture %+v", outcome)
		}

		// the hold is placed
		payoutHoldStYml(t, f.cfg, payoutHoldBlock(t, extNetwork, "[2]", payTo, "test hold"))
		if recordByTurn {
			if err := stLedgerV2KeepPayoutHoldExtenders(f.ctx, f.cfg, server.NowUtc()); err != nil {
				t.Fatal(err)
			}
		}

		// the account is deleted: its extender is revoked and stubbed at once
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.ExtenderRevocationSigner = func(*model.NetworkExtender, time.Time) ([]byte, error) {
			return []byte("revocation"), nil
		}
		cleanup := model.RemoveDeletedNetworkData(f.ctx, &model.DeletedNetwork{NetworkId: extNetwork}, server.NowUtc(), settings)
		if cleanup.RowCounts[model.DeletedNetworkCleanupRetiredExtenders] != 1 {
			t.Fatalf("the deletion retired %v extenders, want 1", cleanup.RowCounts)
		}
		server.Db(f.ctx, func(conn server.PgConn) {
			var named int
			server.Raise(conn.QueryRow(f.ctx, `SELECT count(*) FROM network_extender WHERE network_id = $1`, extNetwork).Scan(&named))
			if named != 0 {
				t.Fatalf("%d extender records still name the deleted network", named)
			}
		})

		// then the held epochs are built
		counted := payoutHoldCounted(t, 2, "census")
		input := &StLedgerV2BuildInput{NoId: 1, Epoch: 2, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 1_500, nil), ledgerV2Covered(2, 2_000, nil)}}
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		root := f.publish(input, build, 0)
		if got, want := f.rows(build.Epochs[1]), ledgerV2SortedRows(ledgerV2Row(own, ownKey, 1000, false), ledgerV2Row(ext, payTo, 500, false)); !reflect.DeepEqual(got, want) {
			t.Fatalf("epoch 2 rows %+v\nwant %+v", got, want)
		}
		// pay_to takes the extender's row and its pool share; its coldkey
		// keeps epoch 1 and has nothing for epoch 2
		want := map[string]uint64{fmt.Sprintf("1 %x", ownKey[:4]): 1000, fmt.Sprintf("1 %x", extKey[:4]): 500, fmt.Sprintf("2 %x", ownKey[:4]): 1000, fmt.Sprintf("2 %x", payTo[:4]): 1000}
		if got := ledgerV2Amounts(build.Amounts); !reflect.DeepEqual(got, want) {
			t.Fatalf("amounts %v, want %v", got, want)
		}
		header, err := ledger.DecodeHeader(build.Header)
		if err != nil {
			t.Fatal(err)
		}
		component := header.Epochs[1].Extenders
		if component == nil || len(component.Census) != 1 {
			t.Fatalf("epoch 2 extenders %+v", component)
		}
		published, err := GetStLedgerV2Object(f.ctx, component.Census[0].String())
		if err != nil {
			t.Fatal(err)
		}
		census, err := ledger.DecodeCensusChunks([][]byte{published})
		if err != nil {
			t.Fatal(err)
		}
		held := 0
		for _, row := range census {
			if server.Id(row.ClientID) != ext {
				continue
			}
			if row.Coldkey != payTo {
				t.Fatalf("the deleted account's census row %+v pays %x, not the hold's pay_to", row, row.Coldkey)
			}
			held++
		}
		if held == 0 {
			t.Fatal("the epoch's census has no row of the deleted account's extender")
		}
		if got := payoutHoldCounted(t, 2, "census") - counted; got != float64(held) {
			t.Fatalf("the build counted %v held census rows, want %d", got, held)
		}
		if result := f.auditFrom(input, root, ledgerV2Heads{1: {}, 2: {}}, 2); result.Check != ledger.CheckNone || result.Action() != ledger.ActionApprove {
			t.Fatalf("audit from epoch 2: %s: %v", result.Check, result.Err)
		}
	})
}

// The settlement turn recorded the held network's extenders before the
// account was deleted.
func TestStLedgerV2BuilderHoldsADeletedAccountsExtenderCensusRows(t *testing.T) {
	testStLedgerV2BuilderHoldsADeletedAccountsExtenders(t, true)
}

// No settlement turn ran between the hold's placement and the deletion: the
// deletion records the held network's extenders before it stubs them.
func TestStLedgerV2BuilderHoldsTheExtendersADeletionRecordsForAHold(t *testing.T) {
	testStLedgerV2BuilderHoldsADeletedAccountsExtenders(t, false)
}
