package connect

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// What the relay carries from a sidecar's client to one destination, for the pair's contracts that
// are bound to a stream (model/relayed_contract_carried.go): their bytes count as far as they came
// this way. The forward sums lengths alone, and hands the sum on twice a second, never on the way of
// a frame. A sum that can't be handed on is lost, which counts nothing.
//
// A network with nothing left pays for no relayed bytes (DESIGN.md 20.6), and such a contract has no
// reservation that could be refused at its creation, since its bytes may all go direct. So while a
// contract of the pair counts and no balance of the network has room, the forward takes a burst and then
// a trickle, and drops the rest. What sets the pair's direct way up can't be told from others here and
// waits behind what the pair has queued: the burst is for that, once in a forward's life, however often
// the balance empties or the pair's contracts change. Whatever isn't known slows nobody.

// A frame's own fields, its path, ids and seal, which no contract counts: a frame of no more, as an
// ack is, counts nothing.
const forwardCarriedFrameByteCount = 128

// Adds what this pair's relay carried. The answer is false where no contract counts it.
type addRelayCarriedFunction = func(ctx context.Context, sourceId server.Id, destinationId server.Id, byteCount ByteCount) (bool, error)

// Whether the pair's network can still pay for relayed bytes.
type relayedBalanceHasRoomFunction = func() (bool, error)

// The bytes that a forward takes over time, a burst at first, which fills again as slowly as the
// trickle runs. Safe for concurrent use.
type forwardTrickle struct {
	byteCountPerSecond float64
	burstByteCount     float64

	stateLock     sync.Mutex
	roomByteCount float64
	readTime      time.Time
}

func newForwardTrickle(settings *ExchangeSettings, now time.Time) *forwardTrickle {
	return &forwardTrickle{
		byteCountPerSecond: float64(settings.ForwardCarriedTrickleByteCount),
		burstByteCount:     float64(settings.ForwardCarriedTrickleBurstByteCount),
		roomByteCount:      float64(settings.ForwardCarriedTrickleBurstByteCount),
		readTime:           now,
	}
}

// Whether a frame may go. One that is larger than what is left goes too, and what comes after it waits
// for it, so that no size is refused for good.
func (self *forwardTrickle) take(frameByteCount int, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if elapsed := now.Sub(self.readTime); 0 < elapsed {
		self.roomByteCount = min(self.burstByteCount, self.roomByteCount+self.byteCountPerSecond*elapsed.Seconds())
		self.readTime = now
	}
	if self.roomByteCount <= 0 {
		return false
	}
	self.roomByteCount -= float64(frameByteCount)
	return true
}

// Whether a balance of the client's network, which pays for the relayed bytes between its own clients,
// has room. On the resident's own context: a forward's reads no Postgres.
func (self *Resident) relayedBalanceHasRoom() (bool, error) {
	if self.sessionNetworkId == nil {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(self.ctx, self.exchange.settings.ForwardCarriedRoomTimeout)
	defer cancel()
	return model.RelayedBalanceHasRoom(ctx, *self.sessionNetworkId)
}

// Notes one accepted frame.
func (self *ResidentForward) noteCarried(frameByteCount int) {
	if self.countsCarried && forwardCarriedFrameByteCount < frameByteCount {
		self.carriedByteCount.Add(int64(frameByteCount - forwardCarriedFrameByteCount))
	}
}

// Hands the forward's sums on until it ends. A pair that no contract counts is asked about less and
// less often, and what it carried is dropped. What was carried since a question long ago may be
// older than the contract that the answer is about, so that is dropped too. While the pair is counted
// it looks now and then whether the network can pay, and keeps the forward to a trickle where it can't.
func (self *ResidentForward) runCarriedCount(sourceId server.Id, add addRelayCarriedFunction, hasRoom relayedBalanceHasRoomFunction) {
	settings := self.exchange.settings
	interval := settings.ForwardCarriedInterval
	wait := interval
	// whether a contract ever counted here, and does by the last answer
	isCounted, isOpen := false, false
	handOn := func(ctx context.Context) {
		byteCount := self.carriedByteCount.Swap(0)
		if byteCount <= 0 {
			return
		}
		if interval < wait {
			byteCount = 0
		}
		open, err := add(ctx, sourceId, self.clientId, ByteCount(byteCount))
		isOpen = open && err == nil
		switch {
		case err != nil:
			if glog.V(1) {
				glog.Infof("[rf]carried %s->%s lost %d: %s\n", sourceId, self.clientId, byteCount, err)
			}
		case open:
			isCounted, wait = true, interval
		case !isCounted:
			wait = min(2*wait, max(interval, settings.ForwardCarriedMaxInterval))
		}
	}
	lookTime := time.Time{}
	// one for the forward's life, so that no new contract brings another burst
	var trickle *forwardTrickle
	look := func() {
		if !isOpen {
			lookTime = time.Time{}
			self.trickle.Store(nil)
			return
		}
		now := time.Now()
		if !lookTime.IsZero() && now.Sub(lookTime) < settings.ForwardCarriedRoomInterval {
			return
		}
		lookTime = now
		room, err := hasRoom()
		isTrickle := err == nil && !room && 0 < settings.ForwardCarriedTrickleByteCount
		if wasTrickle := self.trickle.Load() != nil; isTrickle == wasTrickle {
			return
		}
		if isTrickle {
			if trickle == nil {
				trickle = newForwardTrickle(settings, time.Now())
			}
			self.trickle.Store(trickle)
		} else {
			self.trickle.Store(nil)
		}
		if glog.V(1) {
			glog.Infof("[rf]carried %s->%s trickle %t\n", sourceId, self.clientId, isTrickle)
		}
	}
	timer := self.exchange.timerSweep.NewTimer(wait)
	defer timer.Stop()
	for {
		timer.Reset(wait)
		select {
		case <-self.Done():
			handOn(context.WithoutCancel(self.ctx))
			return
		case <-timer.C:
			handOn(self.ctx)
			look()
		}
	}
}
