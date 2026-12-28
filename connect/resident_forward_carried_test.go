package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A sidecar client's resident with one forward, whose sums go to the test in the model's place.
type forwardCarriedFixture struct {
	resident *Resident
	forward  *ResidentForward
	// whether a contract of the pair counts
	open bool
	sums []ByteCount
}

func runForwardCarriedFixture(t *testing.T, countsCarried bool, run func(t *testing.T, fixture *forwardCarriedFixture)) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := newActivityClockTestExchange(ctx)
		defer exchange.Close()
		exchange.settings.ForwardEnforceActiveContracts = false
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
