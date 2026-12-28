package connect

import (
	"context"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// What the relay carries from a sidecar's client to one destination, for the pair's contracts that
// are bound to a stream (model/relayed_contract_carried.go): their bytes count as far as they came
// this way. The forward sums lengths alone, and hands the sum on every few seconds, never on the way
// of a frame. A sum that can't be handed on is lost, which counts nothing.

// A frame's own fields, its path, ids and seal, which no contract counts: a frame of no more, as an
// ack is, counts nothing.
const forwardCarriedFrameByteCount = 128

// Adds what this pair's relay carried. The answer is false where no contract counts it.
type addRelayCarriedFunction = func(ctx context.Context, sourceId server.Id, destinationId server.Id, byteCount ByteCount) (bool, error)

// Notes one accepted frame.
func (self *ResidentForward) noteCarried(frameByteCount int) {
	if self.countsCarried && forwardCarriedFrameByteCount < frameByteCount {
		self.carriedByteCount.Add(int64(frameByteCount - forwardCarriedFrameByteCount))
	}
}

// Hands the forward's sums on until it ends. A pair that no contract counts is asked about less and
// less often, and what it carried is dropped. What was carried since a question long ago may be
// older than the contract that the answer is about, so that is dropped too.
func (self *ResidentForward) runCarriedCount(sourceId server.Id, add addRelayCarriedFunction) {
	interval := self.exchange.settings.ForwardCarriedInterval
	wait := interval
	isCounted := false
	handOn := func(ctx context.Context) {
		byteCount := self.carriedByteCount.Swap(0)
		if byteCount <= 0 {
			return
		}
		if interval < wait {
			byteCount = 0
		}
		open, err := add(ctx, sourceId, self.clientId, ByteCount(byteCount))
		switch {
		case err != nil:
			if glog.V(1) {
				glog.Infof("[rf]carried %s->%s lost %d: %s\n", sourceId, self.clientId, byteCount, err)
			}
		case open:
			isCounted, wait = true, interval
		case !isCounted:
			wait = min(2*wait, max(interval, self.exchange.settings.ForwardCarriedMaxInterval))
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
		}
	}
}
