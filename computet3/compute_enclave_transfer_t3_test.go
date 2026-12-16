//go:build sidecar_pending

package computet3

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Changes the delivery of selected commands while the test store runs their original Lua.
type computeT3TransferRedis struct {
	operator.Redis
	run func(context.Context, *operator.RedisScript, []string, []string) (*operator.RedisReply, error)
}

func (self *computeT3TransferRedis) RunScript(ctx context.Context, script *operator.RedisScript, keys, args []string) (*operator.RedisReply, error) {
	return self.run(ctx, script, keys, args)
}

type computeT3TransferRedisEnv struct {
	operator.Env
	redis operator.Redis
}

func (self *computeT3TransferRedisEnv) Redis() (operator.Redis, error) { return self.redis, nil }

type computeT3TransferClockEnv struct {
	operator.Env
	clock operator.Clock
}

func (self *computeT3TransferClockEnv) Clock() (operator.Clock, error) { return self.clock, nil }

type computeT3TransferClock struct {
	operator.Clock
	now time.Time
}

func (self *computeT3TransferClock) Now() time.Time { return self.now }

type computeT3FirstInterval struct {
	*computeT3Ledger
	requested      controller.ComputeIntervalHoldRequest
	transfer       controller.ComputeFirstIntervalTransferRequest
	sourceStart    time.Time
	sourceKey      server.Id
	destinationKey server.Id
}

func newComputeT3FirstInterval(t3 *computeT3, credit int64) *computeT3FirstInterval {
	t3.t.Helper()
	ledger := newComputeT3Ledger(t3)
	requested := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
	start := requested.At.Truncate(ledger.settings.EnclaveInterval)
	cut := start.Add(ledger.settings.EnclaveInterval)
	requested.At = cut.Add(-time.Millisecond)
	memberId := server.NewId()
	requested.Source.MemberId = &memberId
	ledger.credit(model.ComputeLotKindPurchase, credit, start.Add(-time.Hour), nil)
	ledger.rebuildFromLedger()
	first := ledger.holdEnclaveInterval(&requested)
	if !first.Admitted || first.IntervalRowPending || !first.StartTime.Equal(start) || first.ReserveNanoUsd != 6_000 {
		t3.t.Fatalf("requested interval: %+v", first.ComputeHoldAnswer)
	}
	destinationKey, _, err := controller.ComputeOpKeyForInterval(ledger.settings, requested.Source.EnclaveId, requested.Source.Incarnation, cut)
	if err != nil || destinationKey == first.OpKey {
		t3.t.Fatalf("next slot key: %s, %v", destinationKey, err)
	}
	return &computeT3FirstInterval{
		computeT3Ledger: ledger, requested: requested, sourceStart: start, sourceKey: first.OpKey, destinationKey: destinationKey,
		transfer: controller.ComputeFirstIntervalTransferRequest{Source: requested.Source, RequestedAt: requested.At, RunningFrom: cut},
	}
}

func (self *computeT3FirstInterval) withRedis(run func(context.Context, *operator.RedisScript, []string, []string) (*operator.RedisReply, error)) operator.Env {
	return &computeT3TransferRedisEnv{Env: self.t3.env, redis: &computeT3TransferRedis{Redis: self.t3.redis, run: run}}
}

func (self *computeT3FirstInterval) at(now time.Time) operator.Env {
	self.t3.t.Helper()
	clock, err := self.t3.env.Clock()
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return &computeT3TransferClockEnv{Env: self.t3.env, clock: &computeT3TransferClock{Clock: clock, now: now}}
}

func (self *computeT3FirstInterval) holdField(key server.Id) string {
	t3 := self.t3
	t3.t.Helper()
	value, _, err := t3.redis.HashGet(t3.ctx, model.ComputeProjectionKey(self.networkId), "h:"+computeT3Hex(key))
	if err != nil {
		t3.t.Fatal(err)
	}
	return string(value)
}

// Lets Redis stage the move and drops its reply so the production SQL transaction rolls back.
func (self *computeT3FirstInterval) loseSwapReply(queueRebuild bool) {
	t3 := self.t3
	t3.t.Helper()
	lost := errors.New("fixture lost the interval swap reply")
	env := self.withRedis(func(ctx context.Context, script *operator.RedisScript, keys, args []string) (*operator.RedisReply, error) {
		reply, err := t3.redis.RunScript(ctx, script, keys, args)
		if err != nil || script.Name != "compute-interval-transfer-swap" {
			return reply, err
		}
		if queueRebuild {
			if err := model.ComputeProjectionMarkRebuild(t3.env, ctx, self.networkId); err != nil {
				return nil, err
			}
		}
		return nil, lost
	})
	answer, err := controller.ComputeTransferFirstInterval(env, t3.ctx, self.settings, &self.transfer)
	if answer != nil || !errors.Is(err, lost) {
		t3.t.Fatalf("lost swap reply: %+v, %v", answer, err)
	}
	if source := self.op(self.sourceKey); source == nil || source.State != model.ComputeOpStateOpen || self.op(self.destinationKey) != nil {
		t3.t.Fatalf("swapped transaction did not roll back: source %+v", source)
	}
	projection := self.read()
	move := projection.IntervalTransfer
	if !projection.Marked || move == nil || move.SourceKey != self.sourceKey || move.DestinationKey != self.destinationKey ||
		move.HoldNanoUsd != 6_000 || self.holdField(self.sourceKey) != "" || self.holdField(self.destinationKey) == "" {
		t3.t.Fatalf("unacknowledged swap: %+v, move %+v", projection, move)
	}
}

func TestComputeFirstIntervalTransferPreservesExactFundingAtGridCut(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3FirstInterval(t3, 6_000)
		sameSlot := fixture.transfer
		sameSlot.RunningFrom = sameSlot.RunningFrom.Add(-time.Microsecond)
		answer, err := controller.ComputeTransferFirstInterval(t3.env, t3.ctx, fixture.settings, &sameSlot)
		if err != nil || answer == nil || answer.State != model.ComputeFirstIntervalTransferred ||
			answer.OpKey != fixture.sourceKey || !answer.StartTime.Equal(fixture.sourceStart) || answer.HoldNanoUsd != 6_000 {
			t3.t.Fatalf("same-slot transfer: %+v, %v", answer, err)
		}
		fixture.checkEnclaveIntervalRow(&fixture.requested, fixture.sourceKey, model.ComputeOpStateOpen, 6_000)
		if row := fixture.op(fixture.destinationKey); row != nil {
			t3.t.Fatalf("same-slot transfer created the next slot: %+v", row)
		}

		fixture.checkEnclaveProjection(6_000, 6_000, 0)
		observedSwap := false
		env := fixture.withRedis(func(ctx context.Context, script *operator.RedisScript, keys, args []string) (*operator.RedisReply, error) {
			reply, err := t3.redis.RunScript(ctx, script, keys, args)
			if err == nil && script.Name == "compute-interval-transfer-swap" {
				observedSwap = true
				if projection := fixture.read(); !projection.Marked || projection.HoldsNanoUsd != 6_000 || projection.AvailableNanoUsd() != 0 {
					t3.t.Fatalf("staged swap changed credit: %+v", projection)
				}
			}
			return reply, err
		})
		answer, err = controller.ComputeTransferFirstInterval(env, t3.ctx, fixture.settings, &fixture.transfer)
		if err != nil || !observedSwap || answer == nil || answer.State != model.ComputeFirstIntervalTransferred ||
			answer.OpKey != fixture.destinationKey || !answer.StartTime.Equal(fixture.transfer.RunningFrom) || answer.HoldNanoUsd != 6_000 {
			t3.t.Fatalf("transfer at the cut: %+v, %v, observed swap %v", answer, err, observedSwap)
		}
		if source := fixture.op(fixture.sourceKey); source == nil || source.State != model.ComputeOpStateVoid || source.Outcome != nil {
			t3.t.Fatalf("requested slot after transfer: %+v", source)
		}
		destination := fixture.requested
		destination.At = fixture.transfer.RunningFrom
		row := fixture.checkEnclaveIntervalRow(&destination, fixture.destinationKey, model.ComputeOpStateOpen, 6_000)
		if row.MemberId == nil || *row.MemberId != *fixture.requested.Source.MemberId || row.Outcome != nil {
			t3.t.Fatalf("transferred funding attribution: %+v", row)
		}
		if fixture.holdField(fixture.sourceKey) != "" || !strings.HasPrefix(fixture.holdField(fixture.destinationKey), "c|") {
			t3.t.Fatal("the destination does not have the one confirmed reservation")
		}
		fixture.checkEnclaveProjection(6_000, 6_000, 0)
		if call := fixture.holdCall(fixture.teeRequest(1)); call.Admitted || call.Refusal == nil || call.Refusal.Reason != controller.ComputeRefusalHeld {
			t3.t.Fatalf("ordinary admission took reserved credit: %+v", call)
		}
	})
}

func TestComputeFirstIntervalTransferRejectsDelayedRestoreAfterCancellation(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3FirstInterval(t3, 6_000)
		fixture.loseSwapReply(false)

		delayed := errors.New("fixture delayed the interval restore")
		var sendRestore func() error
		env := fixture.withRedis(func(ctx context.Context, script *operator.RedisScript, keys, args []string) (*operator.RedisReply, error) {
			if script.Name != "compute-interval-transfer-repair" {
				return t3.redis.RunScript(ctx, script, keys, args)
			}
			keys, args = slices.Clone(keys), slices.Clone(args)
			sendRestore = func() error {
				_, err := t3.redis.RunScript(t3.ctx, script, keys, args)
				return err
			}
			return nil, delayed
		})
		if _, err := controller.ComputeRebuild(env, t3.ctx, fixture.settings, fixture.networkId, fixture.budgets()); !errors.Is(err, delayed) || sendRestore == nil {
			t3.t.Fatalf("capture targeted restore: %v", err)
		}
		state, err := controller.ComputeReleaseInterval(t3.env, t3.ctx, fixture.settings, fixture.requested.Source, fixture.requested.At)
		if err != nil || state != controller.ComputeReleaseReleased {
			t3.t.Fatalf("cancel requested slot: %v, %v", state, err)
		}
		if row := fixture.op(fixture.sourceKey); row == nil || row.State != model.ComputeOpStateVoid {
			t3.t.Fatalf("cancellation did not commit: %+v", row)
		}
		cleanupEnv := fixture.at(fixture.sourceStart.Add(fixture.settings.ChargeRetention + time.Millisecond))
		if _, err := controller.ComputeRecover(cleanupEnv, t3.ctx, fixture.settings); err != nil {
			t3.t.Fatalf("recover cancellation: %v", err)
		}
		if row := fixture.op(fixture.sourceKey); row != nil {
			t3.t.Fatalf("terminal recovery did not retire the expired void: %+v", row)
		}
		if err := sendRestore(); err != nil {
			t3.t.Fatalf("deliver the delayed Redis command: %v", err)
		}
		if fixture.holdField(fixture.sourceKey) != "" || fixture.holdField(fixture.destinationKey) != "" || fixture.op(fixture.destinationKey) != nil {
			t3.t.Fatal("a delayed restore recreated the canceled reservation")
		}
		fixture.checkEnclaveProjection(6_000, 0, 0)
		fixture.admit(6_000)
	})
}

func TestComputeFirstIntervalTransferQueuedRebuildPreservesPendingHold(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3FirstInterval(t3, 9_000)
		pending := fixture.requested
		pending.Mode = model.ComputeIntervalHoldRunning
		pending.Source.EnclaveId = server.NewId()
		pending.PricePerHourNanoUsd = 12_000
		pending.At = fixture.transfer.RunningFrom
		refusing := &computeT3RefusingDbEnv{Env: t3.env}
		answer, err := controller.ComputeHoldInterval(refusing, t3.ctx, fixture.settings, &pending)
		if err != nil || answer == nil || !answer.Admitted || !answer.IntervalRowPending || answer.ReserveNanoUsd != 2_000 || fixture.op(answer.OpKey) != nil {
			t3.t.Fatalf("running reservation after row outage: %+v, %v", answer, err)
		}
		pendingField := fixture.holdField(answer.OpKey)
		if !strings.HasPrefix(pendingField, "p|") {
			t3.t.Fatalf("pending reservation: %q", pendingField)
		}
		fixture.loseSwapReply(true)

		successfulPublications := 0
		env := fixture.withRedis(func(ctx context.Context, script *operator.RedisScript, keys, args []string) (*operator.RedisReply, error) {
			reply, err := t3.redis.RunScript(ctx, script, keys, args)
			if err != nil || script.Name != "compute-projection-rebuild" || reply == nil ||
				reply.Kind != operator.RedisReplyArray || len(reply.Replies) != 1 {
				return reply, err
			}
			if result := reply.Replies[0]; result != nil && result.Kind == operator.RedisReplyBulk && string(result.Bulk) == "rebuilt" {
				successfulPublications++
			}
			return reply, err
		})
		if _, err := controller.ComputeRebuild(env, t3.ctx, fixture.settings, fixture.networkId, fixture.budgets()); err != nil {
			t3.t.Fatalf("repair the transfer: %v", err)
		}
		if projection := fixture.read(); successfulPublications != 0 || !projection.Marked || projection.IntervalTransfer != nil ||
			projection.HoldsNanoUsd != 8_000 || projection.AvailableNanoUsd() != 1_000 {
			t3.t.Fatalf("after targeted repair: %+v, successful publications %d", projection, successfulPublications)
		}
		if fixture.holdField(fixture.sourceKey) == "" || fixture.holdField(fixture.destinationKey) != "" || fixture.holdField(answer.OpKey) != pendingField {
			t3.t.Fatal("transfer rollback changed the unrelated pending hold")
		}
		ordinary := fixture.teeRequest(1_001)
		ordinary.Budgets = fixture.budgets()
		call, err := controller.ComputeHold(env, t3.ctx, fixture.settings, ordinary)
		if err != nil || call == nil || call.Admitted || call.Refusal == nil || call.Refusal.Reason != controller.ComputeRefusalHeld || successfulPublications != 1 {
			t3.t.Fatalf("ordinary admission after the queued rebuild: %+v, %v, successful publications %d", call, err, successfulPublications)
		}
		fixture.checkEnclaveProjection(9_000, 8_000, 0)
		if fixture.holdField(answer.OpKey) != pendingField || fixture.op(answer.OpKey) != nil {
			t3.t.Fatal("the queued rebuild did not preserve the Redis-only reservation")
		}
		transfer, err := controller.ComputeTransferFirstInterval(t3.env, t3.ctx, fixture.settings, &fixture.transfer)
		if err != nil || transfer == nil || transfer.State != model.ComputeFirstIntervalTransferred || transfer.OpKey != fixture.destinationKey || transfer.HoldNanoUsd != 6_000 {
			t3.t.Fatalf("transfer retry after rebuild: %+v, %v", transfer, err)
		}
		if fixture.holdField(answer.OpKey) != pendingField {
			t3.t.Fatal("transfer retry changed the unrelated hold")
		}
		fixture.checkEnclaveProjection(9_000, 8_000, 0)
		fixture.admit(1_000)
	})
}

func TestComputeFirstIntervalTransferAcceptsExactRetentionCut(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3FirstInterval(t3, 6_000)
		cutoffEnv := fixture.at(fixture.sourceStart.Add(fixture.settings.ChargeRetention))
		answer, err := controller.ComputeTransferFirstInterval(cutoffEnv, t3.ctx, fixture.settings, &fixture.transfer)
		if err != nil || answer == nil || answer.State != model.ComputeFirstIntervalTransferred ||
			answer.OpKey != fixture.destinationKey || !answer.StartTime.Equal(fixture.transfer.RunningFrom) || answer.HoldNanoUsd != 6_000 {
			t3.t.Fatalf("valid transfer at retention equality: %+v, %v", answer, err)
		}
		if row := fixture.op(fixture.sourceKey); row == nil || row.State != model.ComputeOpStateVoid {
			t3.t.Fatalf("requested slot after transfer at retention equality: %+v", row)
		}
		destination := fixture.requested
		destination.At = fixture.transfer.RunningFrom
		fixture.checkEnclaveIntervalRow(&destination, fixture.destinationKey, model.ComputeOpStateOpen, 6_000)
		fixture.checkEnclaveProjection(6_000, 6_000, 0)
	})
}

func TestComputeFirstIntervalTransferRejectsConflictingBookingAtRetentionCut(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3FirstInterval(t3, 8_000)
		fixture.loseSwapReply(false)

		// A different synthetic account claims the same global slot key after the first SQL transaction rolls back.
		other := newComputeT3Ledger(t3)
		start := fixture.transfer.RunningFrom
		lotId := other.credit(model.ComputeLotKindPurchase, 20_000, start.Add(-time.Hour), nil)
		other.rebuildFromLedger()
		version := other.account().Version
		conflicting := fixture.requested
		conflicting.Mode = model.ComputeIntervalHoldRunning
		conflicting.At = start
		conflicting.Source.NetworkId, conflicting.Source.SidecarId = other.networkId, other.sidecarId
		hold := other.holdEnclaveInterval(&conflicting)
		if !hold.Admitted || hold.IntervalRowPending || hold.OpKey != fixture.destinationKey {
			t3.t.Fatalf("conflicting operation: %+v", hold.ComputeHoldAnswer)
		}
		end := start.Add(time.Minute)
		settlement, err := controller.ComputeSettleInterval(t3.env, t3.ctx, other.settings, &controller.ComputeIntervalSettleRequest{
			Source: conflicting.Source, At: start, RunningFrom: start, RunningUntil: end,
			PinnedRates: func(context.Context, *model.ComputeOp) (int64, int64, error) { return 36_000, 0, nil },
		})
		if err != nil || settlement == nil || settlement.State != controller.ComputeSettleSettled || !settlement.Projected {
			t3.t.Fatalf("settle the conflicting claim: %+v, %v", settlement, err)
		}
		if result := other.book(); result.BookedCount != 1 || result.AppliedCount != 1 {
			t3.t.Fatalf("booking of the conflicting claim: %+v", result)
		}
		source := conflicting.Source
		other.checkEnclaveBooking(&model.ComputeCharge{
			ChargeId: hold.OpKey, Kind: model.ComputeChargeKindEnclaveRun, SubjectRef: source.EnclaveId,
			EnclaveId: &source.EnclaveId, SidecarId: source.SidecarId, CatalogId: &source.CatalogId, Provider: source.Provider,
			StartTime: start, EndTime: end, Units: model.ComputeUnits{Seconds: 60}, AmountNanoUsd: 600,
		}, lotId, 19_400, version+1)

		cutoffEnv := fixture.at(fixture.sourceStart.Add(fixture.settings.ChargeRetention))
		if rebuilt, err := controller.ComputeRebuild(cutoffEnv, t3.ctx, fixture.settings, fixture.networkId, fixture.budgets()); rebuilt ||
			(err != nil && !errors.Is(err, model.ErrComputeOpArgs) && !errors.Is(err, model.ErrComputeRebuildHeld)) {
			t3.t.Fatalf("recovery at retention equality: rebuilt %v, %v", rebuilt, err)
		}
		transfer, err := controller.ComputeTransferFirstInterval(cutoffEnv, t3.ctx, fixture.settings, &fixture.transfer)
		if err == nil && (transfer == nil || transfer.State != model.ComputeFirstIntervalHeld) ||
			err != nil && !errors.Is(err, model.ErrComputeOpArgs) && !errors.Is(err, model.ErrComputeRebuildHeld) {
			t3.t.Fatalf("retry at a conflicting booked destination: %+v, %v", transfer, err)
		}
		projection := fixture.read()
		if !projection.Marked || projection.IntervalTransfer == nil || projection.HoldsNanoUsd != 6_000 ||
			projection.UnsettledNanoUsd != 0 || fixture.op(fixture.destinationKey) != nil || fixture.holdField(fixture.destinationKey) == "" {
			t3.t.Fatalf("conflict retired the transfer owner: %+v", projection)
		}
		fixture.checkEnclaveIntervalRow(&fixture.requested, fixture.sourceKey, model.ComputeOpStateOpen, 6_000)
		if call := fixture.holdCall(fixture.teeRequest(1)); call.Admitted || call.Refusal == nil || call.Refusal.Reason != controller.ComputeRefusalHeld {
			t3.t.Fatalf("ordinary admission opened under a conflicting marker: %+v", call)
		}
	})
}
