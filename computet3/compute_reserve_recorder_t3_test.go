//go:build sidecar_pending

package computet3

// computetest's reserve recorder and scripted stored count on the private stack's PostgreSQL (INTEGRATION.md 10.8 item
// 17): the pieces TIER-9 to TIER-11 and TIER-23 to TIER-29 read the ledger's reserves through.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
)

func newComputeT3ReserveRecorder(t3 *computeT3) *computetest.ComputeReserveRecorder {
	t3.t.Helper()
	recorder, err := computetest.NewComputeReserveRecorder(t3.env, t3.ctx)
	if err != nil {
		t3.t.Fatal(err)
	}
	t3.t.Cleanup(func() { controller.SetComputeReserveDrawRecorder(nil) })
	return recorder
}

func computeT3Moves(t3 *computeT3, recorder *computetest.ComputeReserveRecorder, networkId server.Id, kind model.ComputeReserveKind) []*computetest.ComputeReserveMove {
	t3.t.Helper()
	moves, err := recorder.Moves(t3.ctx, networkId, kind)
	if err != nil {
		t3.t.Fatal(err)
	}
	return moves
}

// The hourly charge reads the scripted count, its booking moves the storage reserve once, and a booking whose reserve
// write fails leaves the balance, the reserve and the charge as they were until the next run books it.
func TestComputeReserveRecorderFollowsTheStorageHours(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		recorder := newComputeT3ReserveRecorder(t3)
		dana := newComputeT3Ledger(t3)
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(20), time.Now().Add(-72*time.Hour), nil)
		dana.rebuildFromLedger()
		clock, err := t3.env.Clock()
		if err != nil {
			t.Fatal(err)
		}
		count := computetest.NewFakeStoredCount(clock)
		connect.AssertEqual(t, count.SetStoredBytes(dana.networkId, 100*computeT3Gb), nil)
		charged, err := controller.ComputeStorageCharge(t3.env, t3.ctx, dana.settings, count)
		if err != nil || charged.WrittenCount != 1 {
			t.Fatalf("the hourly charge: %+v, %v", charged, err)
		}
		connect.AssertEqual(t, len(count.Samples(dana.networkId)), 1)

		// the reserve's write fails: nothing of the booking stands
		if err := recorder.Arm(t3.ctx, 1); err != nil {
			t.Fatal(err)
		}
		failed, err := controller.ComputeBook(t3.env, t3.ctx, dana.settings, model.ComputeOpShard(dana.settings, dana.networkId))
		if err == nil && failed.BookedCount != 0 {
			t.Fatalf("a booking whose reserve could not move booked: %+v", failed)
		}
		acted, err := recorder.Acted(t3.ctx)
		if err != nil || acted != 1 {
			t.Fatalf("the fault acted %d times, %v", acted, err)
		}
		connect.AssertEqual(t, dana.account().SettledNanoUsd, computeT3Usd(20))
		connect.AssertEqual(t, len(computeT3Moves(t3, recorder, dana.networkId, model.ComputeReserveKindStorageRetention)), 0)

		// the next run books it whole
		if booked := dana.book(); booked.BookedCount != 1 {
			t.Fatalf("the hour's booking: %+v", booked)
		}
		moves := computeT3Moves(t3, recorder, dana.networkId, model.ComputeReserveKindStorageRetention)
		connect.AssertEqual(t, len(moves), 1)
		connect.AssertEqual(t, moves[0].Before == nil, true)
		connect.AssertEqual(t, moves[0].AmountNanoUsd(), int64(4_931_506_850))
		connect.AssertEqual(t, *moves[0].After.HeldBytes, 100*computeT3Gb)

		// a run in the same hour, its row booked and gone, books nothing more: her account and her reserve stand still
		settled := dana.account().SettledNanoUsd
		if _, err := controller.ComputeStorageCharge(t3.env, t3.ctx, dana.settings, count); err != nil {
			t.Fatal(err)
		}
		if booked := dana.book(); booked.BookedCount != 0 {
			t.Fatalf("the hour booked twice: %+v", booked)
		}
		connect.AssertEqual(t, dana.account().SettledNanoUsd, settled)
		connect.AssertEqual(t, len(computeT3Moves(t3, recorder, dana.networkId, model.ComputeReserveKindStorageRetention)), 1)

		// her bytes go: the sample names her no more, and the reserve returns whole
		connect.AssertEqual(t, count.SetStoredBytes(dana.networkId, 0), nil)
		released, err := controller.ComputeStorageCharge(t3.env, t3.ctx, dana.settings, count)
		if err != nil || released.ReleasedCount != 1 || released.ReturnedNanoUsd != 4_931_506_850 {
			t.Fatalf("the release: %+v, %v", released, err)
		}
		moves = computeT3Moves(t3, recorder, dana.networkId, model.ComputeReserveKindStorageRetention)
		connect.AssertEqual(t, len(moves), 2)
		connect.AssertEqual(t, []int64{moves[1].AmountNanoUsd(), moves[1].ReturnedNanoUsd()}, []int64{-4_931_506_850, 4_931_506_850})
		acted, err = recorder.Acted(t3.ctx)
		if err != nil || acted != 1 {
			t.Fatalf("the fault acted %d times in all, %v", acted, err)
		}
	})
}

// A run whose sample fails or comes out of order releases no reserve, though the sample no longer names a network: only a
// sample read whole does. The next one, read whole, returns that network's reserve alone.
func TestComputeStoredCountFaultsReleaseNoReserve(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		recorder := newComputeT3ReserveRecorder(t3)
		clock, err := t3.env.Clock()
		if err != nil {
			t.Fatal(err)
		}
		count := computetest.NewFakeStoredCount(clock)
		hour := computeT3StorageHours(1)[0]
		ledgers := []*computeT3Ledger{newComputeT3Ledger(t3), newComputeT3Ledger(t3), newComputeT3Ledger(t3)}
		for _, ledger := range ledgers {
			ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(20), time.Now().Add(-72*time.Hour), nil)
			ledger.rebuildFromLedger()
			ledger.storageHour(hour, 100*computeT3Gb)
			connect.AssertEqual(t, len(computeT3Moves(t3, recorder, ledger.networkId, model.ComputeReserveKindStorageRetention)), 1)
		}
		// the first network's bytes went
		gone, kept, settings := ledgers[0], ledgers[1:], ledgers[0].settings
		for _, ledger := range kept {
			connect.AssertEqual(t, count.SetStoredBytes(ledger.networkId, 100*computeT3Gb), nil)
		}
		for _, fault := range []computetest.FakeStoredCountFault{computetest.FakeStoredCountFaultDown, computetest.FakeStoredCountFaultReordered} {
			if err := count.Arm(fault, 1); err != nil {
				t.Fatal(err)
			}
			result, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, count)
			if err == nil || result.ReleasedCount != 0 {
				t.Fatalf("a run whose count was %s: %+v, %v", fault, result, err)
			}
			connect.AssertEqual(t, count.Acted(fault), 1)
			for _, ledger := range ledgers {
				connect.AssertEqual(t, len(computeT3Moves(t3, recorder, ledger.networkId, model.ComputeReserveKindStorageRetention)), 1)
			}
		}

		result, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, count)
		if err != nil || result.SampledCount != 2 || result.ReleasedCount != 1 {
			t.Fatalf("the sample read whole: %+v, %v", result, err)
		}
		moves := computeT3Moves(t3, recorder, gone.networkId, model.ComputeReserveKindStorageRetention)
		connect.AssertEqual(t, len(moves), 2)
		connect.AssertEqual(t, moves[1].ReturnedNanoUsd(), moves[0].AmountNanoUsd())
		for _, ledger := range kept {
			connect.AssertEqual(t, len(computeT3Moves(t3, recorder, ledger.networkId, model.ComputeReserveKindStorageRetention)), 1)
		}
	})
}

// An enclave's month is made once, drawn by its interval's charge and returned once, and Close stops the recording.
func TestComputeReserveRecorderFollowsAnEnclavesMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		recorder := newComputeT3ReserveRecorder(t3)
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		month := int64(36_000 * 720)
		ledger.credit(model.ComputeLotKindPurchase, 60_000_000, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()

		made := ledger.enclaveMonth(&request)
		ledger.enclaveMonth(&request)
		hold := ledger.holdEnclaveInterval(&request)
		ledger.settleEnclaveInterval(&request, 515)
		for range 2 {
			if _, err := controller.ComputeEnclaveReserveEnd(t3.env, t3.ctx, ledger.settings, ledger.networkId, request.Source.EnclaveId); err != nil {
				t.Fatal(err)
			}
		}
		moves := computeT3Moves(t3, recorder, ledger.networkId, model.ComputeReserveKindEnclaveMonth)
		// made, drawn, then in the end's one transaction its renewal called off and its rest returned
		connect.AssertEqual(t, len(moves), 4)
		connect.AssertEqual(t, moves[0].AmountNanoUsd(), month)
		connect.AssertEqual(t, moves[1].DrawnNanoUsd(), int64(5_150))
		connect.AssertEqual(t, moves[2].Before.Renew && !moves[2].After.Renew && moves[2].ReturnedNanoUsd() == 0, true)
		connect.AssertEqual(t, moves[3].ReturnedNanoUsd(), month-5_150)
		connect.AssertEqual(t, moves[3].Ended() && !moves[2].Ended(), true)
		connect.AssertEqual(t, moves[2].TransactionId == moves[3].TransactionId && moves[1].TransactionId != moves[2].TransactionId, true)
		draws := recorder.Draws(ledger.networkId)
		connect.AssertEqual(t, len(draws), 1)
		connect.AssertEqual(t, *draws[0], computetest.ComputeReserveDraw{ReserveId: made.Reserve.ReserveId, NetworkId: ledger.networkId,
			EnclaveId: request.Source.EnclaveId, ChargeId: hold.OpKey, Kind: model.ComputeChargeKindEnclaveRun, AmountNanoUsd: 5_150})

		if err := recorder.Close(t3.ctx); err != nil {
			t.Fatal(err)
		}
		again := request
		again.Source.EnclaveId = server.NewId()
		ledger.enclaveMonth(&again)
		connect.AssertEqual(t, len(computeT3Moves(t3, recorder, ledger.networkId, model.ComputeReserveKindEnclaveMonth)), 4)
	})
}
