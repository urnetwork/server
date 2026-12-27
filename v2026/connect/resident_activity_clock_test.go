package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/timersweep"
)

// An exchange made as production makes it, without the parts that need Redis.
func newActivityClockTestExchange(ctx context.Context) *Exchange {
	settings := DefaultExchangeSettings()
	settings.KeyEventDelivery.Enabled = false
	settings.EnableMove = false
	settings.EnableLocalTransport = false
	settings.EnableLocalForward = false
	return NewExchange(ctx, "synthetic", "connect", "synthetic", nil, nil, settings)
}

// Every message marks its resident and its forward active, but within one tick
// of the sweep only the first one changes the stored time.
func TestMessagesWithinASweepTickMarkActivityOnce(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := newActivityClockTestExchange(ctx)
		defer exchange.Close()
		resident := newResidentCallbackLifecycleFixture(t, ctx, exchange.settings)
		defer func() {
			if err := resident.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		resident.exchange = exchange
		forward := NewResidentForward(ctx, exchange, server.NewId())
		defer forward.Cancel()

		// halfway between two ticks: the sweep started with the exchange
		time.Sleep(10*timersweep.DefaultTick + timersweep.DefaultTick/2)
		for _, owner := range []struct {
			name              string
			updateActivity    func() bool
			lastActivityNanos *activityTime
		}{
			{name: "resident", updateActivity: resident.UpdateActivity, lastActivityNanos: &resident.lastActivityNanos},
			{name: "forward", updateActivity: forward.UpdateActivity, lastActivityNanos: &forward.lastActivityNanos},
		} {
			start := time.Now()
			writeCount := 0
			previousNanos := owner.lastActivityNanos.Load()
			for range 1000 {
				if !owner.updateActivity() {
					t.Fatalf("a live %s refused activity", owner.name)
				}
				if nanos := owner.lastActivityNanos.Load(); nanos != previousNanos {
					writeCount += 1
					previousNanos = nanos
				}
				time.Sleep(10 * time.Microsecond)
			}
			if writeCount != 1 {
				t.Errorf("1000 messages within a tick changed the %s's activity time %d times, want once", owner.name, writeCount)
			}
			if behind := start.Sub(time.Unix(0, previousNanos)); behind < 0 || timersweep.DefaultTick < behind {
				t.Errorf("the %s's activity time is %s behind its first message, want at most a tick", owner.name, behind)
			}
		}
	})
}

// A mark that would store the time already there leaves the cache line alone.
func TestActivityClockMarkWritesOnlyANewTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clock := newActivityClock(ctx, timersweep.New(timersweep.DefaultTick))
		const tickCount = 5
		time.Sleep(timersweep.DefaultTick)
		synctest.Wait()
		var lastActivityNanos activityTime
		writeCount := 0
		for range tickCount {
			for range 1000 {
				if clock.mark(&lastActivityNanos) {
					writeCount += 1
				}
			}
			time.Sleep(timersweep.DefaultTick)
			synctest.Wait()
		}
		if writeCount != tickCount {
			t.Fatalf("%d writes over %d ticks of 1000 marks each, want one a tick", writeCount, tickCount)
		}
	})
}

// Wherever between two ticks the last message falls, its resident and its
// forward keep their full idle allowance from that message and end at most two
// ticks after it.
func TestActivityClockKeepsTheFullIdleAllowance(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	tick := timersweep.DefaultTick
	for _, offset := range []time.Duration{0, time.Nanosecond, 37 * time.Millisecond, tick / 2, tick - time.Nanosecond} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			exchange := newActivityClockTestExchange(ctx)
			defer exchange.Close()
			resident := newResidentCallbackLifecycleFixture(t, ctx, exchange.settings)
			defer func() {
				if err := resident.CloseAndWait(context.Background()); err != nil {
					t.Error(err)
				}
			}()
			resident.exchange = exchange
			resident.UpdateActivity()
			forward := NewResidentForward(ctx, exchange, server.NewId())
			defer forward.Cancel()
			residentClosed := watchClose(resident.Done())
			forwardClosed := watchClose(forward.Done())
			go resident.runIdleWatcher()
			go forward.runIdleWatcher(server.NewId())

			time.Sleep(20*tick + offset)
			synctest.Wait()
			lastMessageTime := time.Now()
			if !resident.UpdateActivity() || !forward.UpdateActivity() {
				t.Fatal("a live owner refused activity")
			}
			time.Sleep(max(exchange.settings.ExchangeResidentTtl, exchange.settings.ForwardIdleTimeout) + 10*tick)
			synctest.Wait()
			for _, owner := range []struct {
				name      string
				allowance time.Duration
				closed    *closeTime
			}{
				{name: "resident", allowance: exchange.settings.ExchangeResidentTtl, closed: residentClosed},
				{name: "forward", allowance: exchange.settings.ForwardIdleTimeout, closed: forwardClosed},
			} {
				closedTime := owner.closed.time()
				if closedTime.IsZero() {
					t.Errorf("offset %s: the %s outlived its idle allowance by ten ticks", offset, owner.name)
					continue
				}
				if late := closedTime.Sub(lastMessageTime) - owner.allowance; late < 0 || 2*tick < late {
					t.Errorf("offset %s: the %s ended %s after its idle allowance, want between 0 and %s", offset, owner.name, late, 2*tick)
				}
			}
		})
	}
}

// A tick that comes late leaves the marks before it further behind than a tick.
// The idle check counts that too, so the owner still keeps its full allowance.
func TestActivityClockCountsALateTickInTheIdleAllowance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		tick := sweep.sweep.Tick()
		// ticked by hand
		clock := &activityClock{interval: tick}
		exchange := &Exchange{
			settings:      DefaultExchangeSettings(),
			timerSweep:    sweep.sweep,
			activityClock: clock,
		}
		clock.tick()
		forward := NewResidentForward(context.Background(), exchange, server.NewId())
		defer forward.Cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			forward.runIdleWatcher(server.NewId())
		}()

		const stall = 1700 * time.Millisecond
		time.Sleep(stall - time.Millisecond)
		if !forward.UpdateActivity() {
			t.Fatal("a live forward refused activity")
		}
		lastMessageTime := time.Now()
		time.Sleep(time.Millisecond)
		clock.tick()

		time.Sleep(time.Until(lastMessageTime.Add(exchange.settings.ForwardIdleTimeout)) - time.Nanosecond)
		synctest.Wait()
		if forward.IsDone() {
			t.Fatal("a late tick took part of the forward's idle allowance")
		}
		time.Sleep(stall + tick)
		synctest.Wait()
		if !forward.IsDone() {
			t.Fatal("the forward outlived its idle allowance by more than the late tick and a sweep tick")
		}
		<-done
	})
}

// Activity and the idle watcher can both run before the clock goroutine
// resumes. Only marks that read the stalled tick need its extra time.
func TestActivityClockWatcherResumesBeforeLateTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		tick := sweep.sweep.Tick()
		clock := &activityClock{interval: tick}
		exchange := &Exchange{
			settings:      DefaultExchangeSettings(),
			timerSweep:    sweep.sweep,
			activityClock: clock,
		}
		allowance := exchange.settings.ForwardIdleTimeout
		clock.tick()
		forward := NewResidentForward(context.Background(), exchange, server.NewId())
		defer forward.Cancel()
		time.Sleep(allowance + time.Second)
		if !forward.UpdateActivity() || forward.CancelIfIdle() {
			t.Fatal("a fresh message lost its forward before the clock resumed")
		}
		clock.tick()
		next := NewResidentForward(context.Background(), exchange, server.NewId())
		defer next.Cancel()
		next.UpdateActivity()
		time.Sleep(tick)
		clock.tick()
		time.Sleep(allowance - tick - time.Nanosecond)
		if forward.CancelIfIdle() || next.CancelIfIdle() {
			t.Fatal("a forward lost part of its idle allowance")
		}
		time.Sleep(tick + time.Nanosecond)
		if !forward.CancelIfIdle() || !next.CancelIfIdle() {
			t.Fatal("a stalled tick extended a forward beyond its own idle allowance")
		}
	})
}

// Before the first tick, after the exchange ends and in an exchange without a
// clock, a mark is the wall clock's own time.
func TestActivityMarksReadTheWallClockWhileNoClockRuns(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		exchange := newActivityClockTestExchange(context.Background())
		defer exchange.Close()
		requireWallClock := func(what string, exchange *Exchange) {
			t.Helper()
			forward := NewResidentForward(context.Background(), exchange, server.NewId())
			defer forward.Cancel()
			for range 5 {
				time.Sleep(7 * time.Millisecond)
				forward.UpdateActivity()
				if behind := time.Since(time.Unix(0, forward.lastActivityNanos.Load())); behind != 0 {
					t.Errorf("%s: a mark is %s behind its activity", what, behind)
				}
			}
		}
		requireWallClock("before the first tick", exchange)
		requireWallClock("without a clock", &Exchange{settings: exchange.settings})

		time.Sleep(10 * timersweep.DefaultTick)
		synctest.Wait()
		if exchange.activityClock.current.Load() == nil {
			t.Fatal("the exchange's clock did not run")
		}
		exchange.Close()
		if !exchange.WaitForIdle(context.Background()) {
			t.Fatal("the exchange did not end")
		}
		requireWallClock("after the exchange ended", exchange)
		if count := exchange.timerSweep.ArmedCount(); count != 0 {
			t.Fatalf("%d timers armed after the exchange ended", count)
		}
	})
}
