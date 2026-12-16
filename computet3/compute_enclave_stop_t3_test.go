//go:build sidecar_pending && sidecar_testhooks

package computet3

import (
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// Moves an unconfirmed reservation beyond the next production sweep's cutoff without waiting on wall time.
func (self *computeT3Ledger) ageEnclaveReservation(key server.Id) {
	self.t3.t.Helper()
	script := &operator.RedisScript{
		Name: "compute-t3-age-enclave-reservation",
		Source: model.ComputeHoldPrelude() + `
local score = cmp_now() - cmp_int(ARGV[2], 'the unconfirmed age') - 1
if redis.call('ZADD', KEYS[1], 'XX', 'CH', cmp_str(score), ARGV[1]) ~= 1 then
	return error('compute t3: no unconfirmed interval to age')
end
return {'aged'}
`,
	}
	_, err := self.t3.redis.RunScript(self.t3.ctx, script, []string{model.ComputeProjectionKey(self.networkId) + ":u"},
		[]string{computeT3Hex(key), strconv.FormatInt(self.settings.UnconfirmedHoldMaxAge.Milliseconds(), 10)})
	if err != nil {
		self.t3.t.Fatal(err)
	}
}

func TestComputeEnclaveRequestedConfirmRechecksRestoredFunding(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		reserve := int64(6_000)
		ledger.credit(model.ComputeLotKindPurchase, reserve, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		key, _, err := controller.ComputeOpKeyForInterval(ledger.settings, request.Source.EnclaveId, request.Source.Incarnation, request.At)
		if err != nil {
			t3.t.Fatal(err)
		}
		competing := request
		competing.Source.EnclaveId = server.NewId()
		interleaved := false
		sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, barrierKey string) {
			if name != "compute_ledger.confirm.before" || barrierKey != key.String() || interleaved {
				return
			}
			interleaved = true
			ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateOpen, reserve)
			ledger.checkEnclaveProjection(reserve, reserve, 0)
			ledger.ageEnclaveReservation(key)
			if hold := ledger.holdEnclaveInterval(&competing); !hold.Admitted || hold.IntervalRowPending || hold.ReserveNanoUsd != reserve {
				t3.t.Fatalf("competing reservation: %+v", hold.ComputeHoldAnswer)
			}
			if replay := ledger.holdEnclaveInterval(&request); replay.Admitted || replay.Finished || replay.BalanceLimited ||
				replay.Refusal == nil || replay.Refusal.Reason != controller.ComputeRefusalHeld {
				t3.t.Fatalf("replayed request without funding: %+v", replay.ComputeHoldAnswer)
			}
			ledger.checkEnclaveProjection(reserve, 2*reserve, 0)
		}})
		defer sidecar.SetTestHooks(nil)

		first := ledger.holdEnclaveInterval(&request)
		if !interleaved || first.Admitted || first.Finished || first.BalanceLimited ||
			first.Refusal == nil || first.Refusal.Reason != controller.ComputeRefusalHeld {
			t3.t.Fatalf("initial confirmation without funding (interleaved %v): %+v", interleaved, first.ComputeHoldAnswer)
		}
		ledger.checkEnclaveProjection(reserve, 2*reserve, 0)
		if unconfirmed := ledger.unconfirmed(); len(unconfirmed) != 0 {
			t3.t.Fatalf("restored reservations still unconfirmed: %v", unconfirmed)
		}
		if state, err := controller.ComputeReleaseInterval(t3.env, t3.ctx, ledger.settings, competing.Source, competing.At); err != nil || state != controller.ComputeReleaseReleased {
			t3.t.Fatalf("release competing interval: %v, %v", state, err)
		}
		if retry := ledger.holdEnclaveInterval(&request); !retry.Admitted || retry.IntervalRowPending || retry.OpKey != key || retry.ReserveNanoUsd != reserve {
			t3.t.Fatalf("funded retry: %+v", retry.ComputeHoldAnswer)
		}
		ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateOpen, reserve)
		ledger.checkEnclaveProjection(reserve, reserve, 0)
		if count := t3.queryInt(`SELECT count(*) FROM compute_op WHERE network_id = $1`, ledger.networkId); count != 2 {
			t3.t.Fatalf("operation rows after retry: got %d, want 2", count)
		}
	})
}

func TestComputeEnclaveRunningReplayRestoresExactFloorReserve(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
		settled, floor := int64(2_901), int64(1_000)
		reserve := settled + floor
		ledger.credit(model.ComputeLotKindPurchase, settled, request.At.Add(-time.Hour), nil)
		t3.mustExec(`UPDATE compute_account SET negative_floor_nano_usd = $2 WHERE network_id = $1`, ledger.networkId, floor)
		ledger.rebuildFromLedger()
		key, _, err := controller.ComputeOpKeyForInterval(ledger.settings, request.Source.EnclaveId, request.Source.Incarnation, request.At)
		if err != nil {
			t3.t.Fatal(err)
		}

		stop := computeT3StopAt("compute_ledger.confirm.before")
		computeT3RunStopped(func() {
			answer, err := controller.ComputeHoldInterval(t3.env, t3.ctx, ledger.settings, &request)
			t3.t.Errorf("running hold returned before the confirmation barrier: %+v, %v", answer, err)
		})
		if !stop() {
			t3.t.Fatal("running interval missed the confirmation barrier")
		}
		ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateOpen, reserve)
		ledger.checkEnclaveProjection(settled, reserve, 0)
		ledger.ageEnclaveReservation(key)

		// Project the newly credited account. The drop also sweeps the aged reservation.
		ledger.credit(model.ComputeLotKindPurchase, 8_000, request.At, nil)
		account := ledger.account()
		drop, err := model.ComputeProjectionDrop(t3.env, t3.ctx, ledger.settings, &model.ComputeDropRequest{
			NetworkId: ledger.networkId,
			Account: &model.ComputeProjectionAccount{
				Version: account.Version, State: account.State, SettledNanoUsd: account.SettledNanoUsd, FloorNanoUsd: floor,
			},
		})
		if err != nil || drop == nil || !drop.Applied || drop.DroppedCount != 0 {
			t3.t.Fatalf("project credited account: %+v, %v", drop, err)
		}
		ledger.checkEnclaveProjection(account.SettledNanoUsd, 0, 0)
		retry := ledger.holdEnclaveInterval(&request)
		if !retry.Admitted || retry.IntervalRowPending || !retry.BalanceLimited || retry.OpKey != key ||
			retry.ReserveNanoUsd != reserve || retry.AffordableSeconds != 390 {
			t3.t.Fatalf("replayed partial interval: %+v, ledger %+v", retry, retry.ComputeHoldAnswer)
		}
		ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateOpen, reserve)
		ledger.checkEnclaveProjection(account.SettledNanoUsd, reserve, 0)
		if unconfirmed := ledger.unconfirmed(); len(unconfirmed) != 0 {
			t3.t.Fatalf("restored partial reservation still unconfirmed: %v", unconfirmed)
		}
	})
}
