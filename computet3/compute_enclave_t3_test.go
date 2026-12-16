//go:build sidecar_pending

package computet3

// The BAL-M14-01 ledger on the private PostgreSQL and Redis through the normal controller entry points.

import (
	"context"
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Uses a completed grid slot with a synthetic incarnation and pinned price.
func (self *computeT3Ledger) enclaveRequest(mode model.ComputeIntervalHoldMode) controller.ComputeIntervalHoldRequest {
	start := self.redisNow().Truncate(self.settings.EnclaveInterval).Add(-2 * self.settings.EnclaveInterval)
	version, priceRead := int64(3), int64(7)
	return controller.ComputeIntervalHoldRequest{
		Source: controller.ComputeEnclaveChargeSource{
			NetworkId: self.networkId, EnclaveId: server.NewId(), Incarnation: 1, SidecarId: self.sidecarId,
			CatalogId: "enclave-cpu-example", CatalogVersion: &version, PriceRead: &priceRead, Provider: 6,
		},
		At: start.Add(67 * time.Second), PricePerHourNanoUsd: 36_000, Mode: mode, Budgets: self.budgets(),
	}
}

func (self *computeT3Ledger) holdEnclaveInterval(request *controller.ComputeIntervalHoldRequest) *controller.ComputeIntervalHoldAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeHoldInterval(self.t3.env, self.t3.ctx, self.settings, request)
	if err != nil || answer == nil || answer.ComputeHoldAnswer == nil {
		self.t3.t.Fatalf("interval hold: %+v, %v", answer, err)
	}
	return answer
}

func (self *computeT3Ledger) checkEnclaveIntervalRow(request *controller.ComputeIntervalHoldRequest, key server.Id, state model.ComputeOpState, reserve int64) *model.ComputeOp {
	self.t3.t.Helper()
	row := self.op(key)
	source := request.Source
	if row == nil || row.State != state || row.Kind != model.ComputeChargeKindEnclaveRun ||
		row.SubjectRef != source.EnclaveId || row.EnclaveId == nil || *row.EnclaveId != source.EnclaveId ||
		row.SidecarId != source.SidecarId || row.Provider != source.Provider ||
		row.CatalogId == nil || *row.CatalogId != source.CatalogId ||
		row.CatalogVersion == nil || *row.CatalogVersion != *source.CatalogVersion ||
		row.PriceRead == nil || *row.PriceRead != *source.PriceRead ||
		!row.StartTime.Equal(request.At.UTC().Truncate(self.settings.EnclaveInterval)) ||
		row.HoldNanoUsd != reserve || row.ReserveNanoUsd != reserve {
		self.t3.t.Fatalf("interval %s row with state %v and reservation %d: %+v", key, state, reserve, row)
	}
	return row
}

func (self *computeT3Ledger) checkEnclaveProjection(settled, holds, unsettled int64) {
	self.t3.t.Helper()
	projection := self.read()
	if !projection.Present || projection.Marked || projection.SettledNanoUsd != settled ||
		projection.HoldsNanoUsd != holds || projection.UnsettledNanoUsd != unsettled {
		self.t3.t.Fatalf("projection: %+v, want settled %d, holds %d, unsettled %d", projection, settled, holds, unsettled)
	}
}

// Checks the charge and both rollups against the account and lot committed by booking.
func (self *computeT3Ledger) checkEnclaveBooking(want *model.ComputeCharge, lotId server.Id, remaining, version int64) {
	t3 := self.t3
	t3.t.Helper()
	var charge *model.ComputeCharge
	err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
		var err error
		charge, err = model.ComputeChargeGetInTx(t3.env, t3.ctx, tx, &self.networkId, want.ChargeId, want.StartTime)
		return err
	})
	if err != nil || charge == nil || charge.Kind != want.Kind || charge.SubjectRef != want.SubjectRef ||
		charge.EnclaveId == nil || *charge.EnclaveId != *want.EnclaveId || charge.SidecarId != want.SidecarId ||
		charge.CatalogId == nil || *charge.CatalogId != *want.CatalogId || charge.Provider != want.Provider ||
		!charge.StartTime.Equal(want.StartTime) || !charge.EndTime.Equal(want.EndTime) || charge.Units != want.Units ||
		charge.AmountNanoUsd != want.AmountNanoUsd || charge.CostNanoUsd != want.CostNanoUsd {
		t3.t.Fatalf("booked charge: %+v, %v, want %+v", charge, err, want)
	}
	if count := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, self.networkId); count != 1 {
		t3.t.Fatalf("booked charges: got %d, want 1", count)
	}
	if count := t3.queryInt(`SELECT count(*) FROM compute_charge_lot WHERE charge_id = $1`, want.ChargeId); count != 1 {
		t3.t.Fatalf("charge lot draws: got %d, want 1", count)
	}
	if drawn := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2`, want.ChargeId, lotId); drawn != want.AmountNanoUsd {
		t3.t.Fatalf("draw: got %d, want %d", drawn, want.AmountNanoUsd)
	}
	if lotRemaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1`, lotId); lotRemaining != remaining {
		t3.t.Fatalf("lot remaining: got %d, want %d", lotRemaining, remaining)
	}
	if count := t3.queryInt(`
		SELECT count(*) FROM compute_charge_day
		WHERE network_id = $1 AND kind = $2 AND day = ($3::timestamptz AT TIME ZONE 'UTC')::date
			AND count = 1 AND amount_nano_usd = $4 AND seconds = $5 AND egress_bytes = $6
	`, self.networkId, int16(want.Kind), want.StartTime, want.AmountNanoUsd, want.Units.Seconds, want.Units.EgressBytes); count != 1 {
		t3.t.Fatal("the UTC day rollup did not record one charge and its units")
	}
	if count := t3.queryInt(`
		SELECT count(*) FROM compute_charge_total
		WHERE network_id = $1 AND kind = $2 AND count = 1 AND amount_nano_usd = $3 AND seconds = $4 AND egress_bytes = $5
	`, self.networkId, int16(want.Kind), want.AmountNanoUsd, want.Units.Seconds, want.Units.EgressBytes); count != 1 {
		t3.t.Fatal("the lifetime rollup did not record one charge and its units")
	}
	if row := self.op(want.ChargeId); row != nil {
		t3.t.Fatalf("booked operation stands: %+v", row)
	}
	if account := self.account(); account.SettledNanoUsd != remaining || account.Version != version {
		t3.t.Fatalf("booked account: %+v, want settled %d and version %d", account, remaining, version)
	}
	self.checkEnclaveProjection(remaining, 0, 0)
	if projection := self.read(); projection.Version != strconv.FormatInt(version, 10) {
		t3.t.Fatalf("booked projection version: got %q, want %d", projection.Version, version)
	}
}

func TestComputeEnclaveIntervalCacheLossBooksOnce(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		start := request.At.UTC().Truncate(ledger.settings.EnclaveInterval)
		end := start.Add(ledger.settings.EnclaveInterval)
		credit, reserve := int64(20_000), int64(6_000)
		lotId := ledger.credit(model.ComputeLotKindPurchase, credit, start.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		version := ledger.account().Version

		first := ledger.holdEnclaveInterval(&request)
		if !first.Admitted || first.IntervalRowPending || first.BalanceLimited || first.ReserveNanoUsd != reserve ||
			first.AffordableSeconds != 600 || !first.StartTime.Equal(start) {
			t3.t.Fatalf("requested hold: %+v, ledger %+v", first, first.ComputeHoldAnswer)
		}
		key := first.OpKey
		if row := ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateOpen, reserve); row.Outcome != nil {
			t3.t.Fatalf("open operation has an outcome: %+v", row.Outcome)
		}
		ledger.checkEnclaveProjection(credit, reserve, 0)
		if unconfirmed := ledger.unconfirmed(); len(unconfirmed) != 0 {
			t3.t.Fatalf("requested reservation remains unconfirmed: %v", unconfirmed)
		}

		ledger.dropCache()
		if projection := ledger.read(); projection.Present {
			t3.t.Fatalf("projection survived cache loss: %+v", projection)
		}
		replay := request
		replay.At = start.Add(5 * time.Minute).In(time.FixedZone("fixture", -7*3600))
		replay.Mode = model.ComputeIntervalHoldRunning
		if again := ledger.holdEnclaveInterval(&replay); !again.Admitted || again.IntervalRowPending ||
			again.OpKey != key || again.ReserveNanoUsd != reserve || !again.StartTime.Equal(start) {
			t3.t.Fatalf("replayed hold: %+v, ledger %+v", again, again.ComputeHoldAnswer)
		}
		ledger.checkEnclaveProjection(credit, reserve, 0)
		if count := t3.queryInt(`SELECT count(*) FROM compute_op WHERE network_id = $1`, ledger.networkId); count != 1 {
			t3.t.Fatalf("replayed operation rows: got %d, want 1", count)
		}

		seconds, amount, cost := int64(515), int64(5_150), int64(3_090)
		settlement := &controller.ComputeIntervalSettleRequest{
			Source: replay.Source, At: replay.At, RunningFrom: request.At.Add(17*time.Second + 250*time.Millisecond),
			RunningUntil: end.Add(time.Minute),
			PinnedRates: func(_ context.Context, row *model.ComputeOp) (int64, int64, error) {
				if row.PriceRead == nil || *row.PriceRead != *request.Source.PriceRead {
					t3.t.Fatalf("settlement price read: %+v", row)
				}
				return request.PricePerHourNanoUsd, 21_600, nil
			},
		}
		answer, err := controller.ComputeSettleInterval(t3.env, t3.ctx, ledger.settings, settlement)
		if err != nil || answer == nil || answer.State != controller.ComputeSettleSettled || !answer.Projected {
			t3.t.Fatalf("settlement: %+v, %v", answer, err)
		}
		row := ledger.checkEnclaveIntervalRow(&request, key, model.ComputeOpStateSettled, reserve)
		if outcome := row.Outcome; outcome == nil || outcome.Units.Seconds != seconds || !outcome.EndTime.Equal(end) ||
			outcome.AmountNanoUsd != amount || outcome.CostNanoUsd != cost {
			t3.t.Fatalf("settled row outcome: %+v", outcome)
		}
		ledger.checkEnclaveProjection(credit, 0, amount)
		if count := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, ledger.networkId); count != 0 {
			t3.t.Fatalf("charges before booking: got %d, want 0", count)
		}
		if account := ledger.account(); account.SettledNanoUsd != credit || account.Version != version {
			t3.t.Fatalf("account changed before booking: %+v", account)
		}

		// Rebuild the unbooked charge from the SQL outcome, then deliver a different time range for the same slot.
		ledger.rebuildFromLedger()
		settlement.RunningFrom = start.Add(9 * time.Minute)
		settlement.PinnedRates = nil
		duplicate, err := controller.ComputeSettleInterval(t3.env, t3.ctx, ledger.settings, settlement)
		if err != nil || duplicate == nil || duplicate.State != controller.ComputeSettleRepeat || duplicate.Outcome == nil ||
			duplicate.Outcome.AmountNanoUsd != amount || duplicate.Outcome.Units.Seconds != seconds {
			t3.t.Fatalf("repeated settlement: %+v, %v", duplicate, err)
		}
		ledger.checkEnclaveProjection(credit, 0, amount)
		if result := ledger.book(); result.AppliedCount != 1 || result.BookedCount != 1 || result.NetworkCount != 1 {
			t3.t.Fatalf("first booking: %+v", result)
		}
		ledger.checkEnclaveProjection(credit-amount, 0, 0)
		if row := ledger.op(key); row != nil {
			t3.t.Fatalf("operation remains after booking and drop: %+v", row)
		}

		// The booked charge must answer the replay after both the SQL operation and the Redis memo are gone.
		ledger.rebuildFromLedger()
		if again := ledger.holdEnclaveInterval(&replay); again.Admitted || !again.Finished || again.OpKey != key || again.BalanceLimited {
			t3.t.Fatalf("booked slot reopened: %+v, ledger %+v", again, again.ComputeHoldAnswer)
		}
		late, err := controller.ComputeSettleInterval(t3.env, t3.ctx, ledger.settings, settlement)
		if err != nil || late == nil || late.State != controller.ComputeSettleGone {
			t3.t.Fatalf("settlement after booking: %+v, %v", late, err)
		}
		if result := ledger.book(); result.AppliedCount != 0 || result.BookedCount != 0 || result.RedroppedCount != 0 {
			t3.t.Fatalf("booking after replay: %+v", result)
		}
		ledger.checkEnclaveBooking(&model.ComputeCharge{
			ChargeId: key, Kind: model.ComputeChargeKindEnclaveRun, SubjectRef: replay.Source.EnclaveId,
			EnclaveId: &replay.Source.EnclaveId, SidecarId: replay.Source.SidecarId, CatalogId: &replay.Source.CatalogId,
			Provider: replay.Source.Provider, StartTime: start, EndTime: end, Units: model.ComputeUnits{Seconds: seconds},
			AmountNanoUsd: amount, CostNanoUsd: cost,
		}, lotId, credit-amount, version+1)
	})
}

func TestComputeEnclaveRequestedCancellationSurvivesCacheLoss(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		credit, reserve := int64(20_000), int64(6_000)
		lotId := ledger.credit(model.ComputeLotKindPurchase, credit, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		version := ledger.account().Version
		first := ledger.holdEnclaveInterval(&request)
		if !first.Admitted || first.IntervalRowPending || first.ReserveNanoUsd != reserve {
			t3.t.Fatalf("requested hold before cancellation: %+v, ledger %+v", first, first.ComputeHoldAnswer)
		}
		ledger.checkEnclaveProjection(credit, reserve, 0)

		state, err := controller.ComputeReleaseInterval(t3.env, t3.ctx, ledger.settings, request.Source, request.At)
		if err != nil || state != controller.ComputeReleaseReleased {
			t3.t.Fatalf("cancel requested interval: %v, %v", state, err)
		}
		ledger.checkEnclaveProjection(credit, 0, 0)
		ledger.rebuildFromLedger()
		for _, mode := range []model.ComputeIntervalHoldMode{model.ComputeIntervalHoldRunning, model.ComputeIntervalHoldRequested} {
			request.Mode = mode
			if late := ledger.holdEnclaveInterval(&request); late.Admitted || !late.Finished || late.OpKey != first.OpKey || late.BalanceLimited {
				t3.t.Fatalf("canceled %s interval reopened: %+v, ledger %+v", mode, late, late.ComputeHoldAnswer)
			}
			ledger.checkEnclaveProjection(credit, 0, 0)
		}
		if row := ledger.checkEnclaveIntervalRow(&request, first.OpKey, model.ComputeOpStateVoid, reserve); row.Outcome != nil {
			t3.t.Fatalf("canceled interval has an outcome: %+v", row.Outcome)
		}
		if result := ledger.book(); result.AppliedCount != 0 || result.BookedCount != 0 {
			t3.t.Fatalf("booking after cancellation: %+v", result)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, ledger.networkId); count != 0 {
			t3.t.Fatalf("charges after cancellation: got %d, want 0", count)
		}
		if remaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1`, lotId); remaining != credit {
			t3.t.Fatalf("canceled interval drew from its lot: got %d, want %d", remaining, credit)
		}
		if account := ledger.account(); account.SettledNanoUsd != credit || account.Version != version {
			t3.t.Fatalf("canceled interval changed the account: %+v", account)
		}
	})
}

func TestComputeEnclaveEgressHourBooksOnce(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		interval := ledger.settings.EnclaveHostEgressInterval
		start := ledger.redisNow().Truncate(interval).Add(-2 * interval)
		end := start.Add(interval)
		credit, amount, cost := int64(20_000), int64(6_000), int64(3_000)
		lotId := ledger.credit(model.ComputeLotKindPurchase, credit, start.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		version := ledger.account().Version
		gib := int64(1024 * 1024 * 1024)
		bytes := 3 * gib / 2
		source := ledger.enclaveRequest(model.ComputeIntervalHoldRequested).Source
		request := &controller.ComputeEgressHourRequest{
			Source: source, At: start.Add(time.Minute), Mode: sidecar.EnclaveEgressDirect, ProviderBilled: true,
			EgressByteCount: bytes, PricePerGibNanoUsd: 4_000, CostPerGibNanoUsd: 2_000,
		}
		key, _, err := controller.ComputeOpKeyForEgressHour(ledger.settings, source.EnclaveId, source.Incarnation, start)
		if err != nil {
			t3.t.Fatal(err)
		}
		write := func(written bool) {
			t3.t.Helper()
			answer, err := controller.ComputeWriteEgressHour(t3.env, t3.ctx, ledger.settings, request)
			if err != nil || answer == nil || answer.Written != written || !answer.StartTime.Equal(start) ||
				answer.Outcome == nil || answer.Outcome.Units.EgressBytes != bytes ||
				answer.Outcome.AmountNanoUsd != amount || answer.Outcome.CostNanoUsd != cost {
				t3.t.Fatalf("egress hour with written=%v: %+v, %v", written, answer, err)
			}
		}
		write(true)
		if row := ledger.op(key); row == nil || row.State != model.ComputeOpStateSettled ||
			row.Kind != model.ComputeChargeKindEnclaveHostEgress || row.Outcome == nil || row.Outcome.Units.EgressBytes != bytes {
			t3.t.Fatalf("egress operation: %+v", row)
		}
		request.At = end.Add(-time.Minute)
		request.EgressByteCount = 2 * gib
		write(false)
		ledger.checkEnclaveProjection(credit, 0, amount)
		if result := ledger.book(); result.AppliedCount != 1 || result.BookedCount != 1 {
			t3.t.Fatalf("egress booking: %+v", result)
		}
		ledger.checkEnclaveProjection(credit-amount, 0, 0)
		if row := ledger.op(key); row != nil {
			t3.t.Fatalf("egress operation remains after booking and drop: %+v", row)
		}
		ledger.rebuildFromLedger()
		write(false)
		if result := ledger.book(); result.AppliedCount != 0 || result.BookedCount != 0 {
			t3.t.Fatalf("egress booking after replay: %+v", result)
		}
		ledger.checkEnclaveBooking(&model.ComputeCharge{
			ChargeId: key, Kind: model.ComputeChargeKindEnclaveHostEgress, SubjectRef: source.EnclaveId,
			EnclaveId: &source.EnclaveId, SidecarId: source.SidecarId, CatalogId: &source.CatalogId, Provider: source.Provider,
			StartTime: start, EndTime: end, Units: model.ComputeUnits{EgressBytes: bytes}, AmountNanoUsd: amount, CostNanoUsd: cost,
		}, lotId, credit-amount, version+1)
	})
}
