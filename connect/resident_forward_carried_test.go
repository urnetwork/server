package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A sidecar client's resident with one forward, whose sums go to the test in the model's place.
type forwardCarriedFixture struct {
	resident *Resident
	forward  *ResidentForward
	// whether a contract of the pair counts
	open bool
	sums []ByteCount
	// what the network's balances answer: used up, or nothing
	noRoom    bool
	unread    bool
	lookCount int
	// what reached the destination's side
	sentByteCount int
}

func runForwardCarriedFixture(t *testing.T, countsCarried bool, run func(t *testing.T, fixture *forwardCarriedFixture)) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := newActivityClockTestExchange(ctx)
		defer exchange.Close()
		exchange.settings.ForwardEnforceActiveContracts = false
		// 16 seconds of the trickle
		exchange.settings.ForwardCarriedTrickleBurstByteCount = 256 * 1024
		resident := newResidentCallbackLifecycleFixture(t, ctx, exchange.settings)
		resident.exchange = exchange
		forward := NewResidentForward(ctx, exchange, server.NewId())
		forward.countsCarried = countsCarried
		resident.forwards[forward.clientId] = forward
		fixture := &forwardCarriedFixture{resident: resident, forward: forward}
		done := make(chan struct{})
		go func() {
			defer close(done)
			forward.runCarriedCount(resident.clientId, func(ctx context.Context, sourceId server.Id, destinationId server.Id, byteCount ByteCount) (bool, error) {
				if sourceId != resident.clientId || destinationId != forward.clientId {
					t.Errorf("a sum of %s->%s", sourceId, destinationId)
				}
				fixture.sums = append(fixture.sums, byteCount)
				return fixture.open, ctx.Err()
			}, func() (bool, error) {
				fixture.lookCount += 1
				if fixture.unread {
					return false, model.ErrRelayedBalanceUnread
				}
				return !fixture.noRoom, nil
			})
		}()
		// the destination takes every frame
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for {
				message, result := forward.send.receiveWait(forward.Done())
				if result != messageQueueReceived {
					return
				}
				fixture.sentByteCount += len(message)
				forward.releasePayload(message)
			}
		}()
		defer func() {
			forward.Cancel()
			<-done
			<-sent
			forward.Close()
			if err := resident.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		run(t, fixture)
	})
}

// The production path takes a frame of byteCount bytes from the source.
func (self *forwardCarriedFixture) take(byteCount int) {
	self.resident.processClientForward(clientconnect.TransferPath{
		SourceId: clientconnect.Id(self.resident.clientId), DestinationId: clientconnect.Id(self.forward.clientId),
	}, clientconnect.MessagePoolGet(byteCount))
	synctest.Wait()
}

// The frames that the relay took are summed without their own fields, an ack counts nothing, and
// each sum is handed on once, the last one when the forward ends.
func TestForwardHandsOnWhatItCarried(t *testing.T) {
	runForwardCarriedFixture(t, true, func(t *testing.T, fixture *forwardCarriedFixture) {
		fixture.open = true
		interval := fixture.forward.exchange.settings.ForwardCarriedInterval
		fixture.take(1000 + forwardCarriedFrameByteCount)
		fixture.take(forwardCarriedFrameByteCount)
		fixture.take(500 + forwardCarriedFrameByteCount)
		time.Sleep(4 * interval)
		synctest.Wait()
		if !slices.Equal(fixture.sums, []ByteCount{1500}) {
			t.Errorf("handed on %v", fixture.sums)
		}
		fixture.take(700 + forwardCarriedFrameByteCount)
		fixture.forward.Cancel()
		synctest.Wait()
		if !slices.Equal(fixture.sums, []ByteCount{1500, 700}) {
			t.Errorf("handed on %v by the forward's end", fixture.sums)
		}
	})
}

// A pair that no contract counts is asked about ever more rarely. Once one counts, what may have been
// carried before it isn't handed on, and what comes after is.
func TestForwardAsksRarelyForAPairThatNobodyCounts(t *testing.T) {
	runForwardCarriedFixture(t, true, func(t *testing.T, fixture *forwardCarriedFixture) {
		settings := fixture.forward.exchange.settings
		for range 300 {
			fixture.take(1000 + forwardCarriedFrameByteCount)
			time.Sleep(time.Second)
			synctest.Wait()
		}
		asked := len(fixture.sums)
		if asked < 10 || 16 < asked {
			t.Errorf("asked %d times in 5 minutes of traffic", asked)
		}
		fixture.open = true
		fixture.take(1000 + forwardCarriedFrameByteCount)
		time.Sleep(settings.ForwardCarriedMaxInterval + settings.ForwardCarriedInterval)
		synctest.Wait()
		if sums := fixture.sums[asked:]; !slices.Equal(sums, []ByteCount{0}) {
			t.Errorf("handed on %v that may be older than the contract", sums)
		}
		fixture.take(1000 + forwardCarriedFrameByteCount)
		time.Sleep(2 * settings.ForwardCarriedInterval)
		synctest.Wait()
		if sums := fixture.sums[asked:]; !slices.Equal(sums, []ByteCount{0, 1000}) {
			t.Errorf("handed on %v once a contract counts", sums)
		}
	})
}

// Nothing is summed for a source that isn't a sidecar's client.
func TestForwardOfAnotherClientSumsNothing(t *testing.T) {
	runForwardCarriedFixture(t, false, func(t *testing.T, fixture *forwardCarriedFixture) {
		fixture.open = true
		fixture.take(5000)
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(fixture.sums) != 0 {
			t.Errorf("handed on %v", fixture.sums)
		}
	})
}

// Offers byteCount a second in frames of 2 KiB for d, and answers how much of it went on.
func (self *forwardCarriedFixture) stream(byteCount int, d time.Duration) (offered int, sent int) {
	const frameByteCount = 2 * 1024
	before := self.sentByteCount
	for end := time.Now().Add(d); time.Now().Before(end); {
		self.take(frameByteCount)
		offered += frameByteCount
		time.Sleep(time.Second * frameByteCount / time.Duration(byteCount))
	}
	synctest.Wait()
	return offered, self.sentByteCount - before
}

// Streams until the forward is kept to a trickle, or no more.
func (self *forwardCarriedFixture) streamUntil(t *testing.T, isTrickle bool, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); (self.forward.trickle.Load() != nil) != isTrickle; {
		if !time.Now().Before(end) {
			t.Fatalf("no trickle %t in %s", isTrickle, d)
		}
		self.stream(256*1024, 50*time.Millisecond)
	}
}

// A network with nothing left gets one burst and then a trickle over the relay, also when the pair's
// contract ends and another begins, and everything again once it has room.
func TestForwardKeepsAnEmptyBalanceToATrickle(t *testing.T) {
	runForwardCarriedFixture(t, true, func(t *testing.T, fixture *forwardCarriedFixture) {
		settings := fixture.forward.exchange.settings
		burst, trickle := int(settings.ForwardCarriedTrickleBurstByteCount), int(settings.ForwardCarriedTrickleByteCount)
		fixture.open = true
		if offered, sent := fixture.stream(256*1024, time.Minute); sent != offered {
			t.Errorf("%d of %d bytes went on with room", sent, offered)
		}
		fixture.noRoom = true
		fixture.streamUntil(t, true, settings.ForwardCarriedRoomInterval+time.Second)
		if offered, sent := fixture.stream(256*1024, time.Minute); burst+62*trickle < sent || sent < burst+57*trickle {
			t.Errorf("%d of %d bytes went on with nothing left", sent, offered)
		}
		// the contract ends, and a new one of the pair is looked at at once
		fixture.open = false
		fixture.streamUntil(t, false, time.Second)
		fixture.open = true
		fixture.streamUntil(t, true, time.Second)
		if offered, sent := fixture.stream(256*1024, time.Minute); 64*trickle < sent || sent < 57*trickle {
			t.Errorf("%d of %d bytes went on with a new contract and nothing left", sent, offered)
		}
		fixture.noRoom = false
		fixture.streamUntil(t, false, settings.ForwardCarriedRoomInterval+time.Second)
		if offered, sent := fixture.stream(256*1024, time.Minute); sent != offered {
			t.Errorf("%d of %d bytes went on with room again", sent, offered)
		}
		if fixture.lookCount < 8 || 14 < fixture.lookCount {
			t.Errorf("looked %d times in some 5 minutes", fixture.lookCount)
		}
	})
}

// Balances that can't be read slow nobody, also where they were empty before.
func TestForwardOfAnUnreadBalanceTakesAll(t *testing.T) {
	runForwardCarriedFixture(t, true, func(t *testing.T, fixture *forwardCarriedFixture) {
		settings := fixture.forward.exchange.settings
		fixture.open, fixture.unread = true, true
		if offered, sent := fixture.stream(256*1024, time.Minute); sent != offered {
			t.Errorf("%d of %d bytes went on", sent, offered)
		}
		fixture.unread, fixture.noRoom = false, true
		fixture.stream(256*1024, settings.ForwardCarriedRoomInterval+time.Second)
		if fixture.forward.trickle.Load() == nil {
			t.Fatal("an empty balance isn't kept to a trickle")
		}
		fixture.unread = true
		fixture.stream(256*1024, settings.ForwardCarriedRoomInterval+time.Second)
		if offered, sent := fixture.stream(256*1024, time.Minute); sent != offered {
			t.Errorf("%d of %d bytes went on once the balance wasn't read", sent, offered)
		}
	})
}

// With an empty balance too, a pair whose bytes go direct loses nothing here: what sets the direct way
// up and keeps it fits. Nor does a pair that no contract counts, whose bytes others pay for.
func TestForwardOfADirectPairWithAnEmptyBalanceDropsNothing(t *testing.T) {
	runForwardCarriedFixture(t, true, func(t *testing.T, fixture *forwardCarriedFixture) {
		fixture.open, fixture.noRoom = true, true
		if offered, sent := fixture.stream(8*1024, 2*time.Minute); sent != offered {
			t.Errorf("%d of %d bytes went on beside a direct way", sent, offered)
		}
		if fixture.lookCount == 0 || fixture.forward.trickle.Load() == nil {
			t.Error("the empty balance wasn't seen")
		}
		fixture.open = false
		fixture.stream(256*1024, time.Second)
		looks := fixture.lookCount
		if offered, sent := fixture.stream(256*1024, time.Minute); sent != offered || fixture.lookCount != looks {
			t.Errorf("%d of %d bytes went on for a pair that no contract counts, looked %d times", sent, offered, fixture.lookCount-looks)
		}
	})
}
