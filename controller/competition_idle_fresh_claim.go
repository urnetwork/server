package controller

import "context"

type competitionIdleFreshClaimKey struct{}

// This one Claim invocation shares the last pre-write edge with its idle owner.
// Keep it in the claim context, not the settings retained by a durable job.
type competitionIdleFreshClaim struct {
	idle            *competitionIdleHostHeartbeat
	acknowledgement uint64
	held            bool
	closed          bool
}

// The final writer may only park the idle owner between joined exchanges and
// cannot wait for a native check while holding job/slot locks. Known retries of
// the same Claim retain the exclusion until the original Store call joins.
func (self *competitionIdleFreshClaim) beginWrite(ctx context.Context) bool {
	if self == nil {
		return true
	}
	idle := self.idle
	idle.stateLock.Lock()
	defer idle.stateLock.Unlock()
	if self.closed || idle.acknowledgement != self.acknowledgement || idle.ctx.Err() != nil || ctx.Err() != nil {
		return false
	}
	if self.held {
		return true
	}
	if idle.refreshInFlight || idle.freshWriteDone != nil {
		return false
	}
	idle.freshWriteDone = make(chan struct{})
	self.held = true
	return true
}

// A committed claim transfers to the job; an uncertain result shuts down.
// Only a known no-claim return reopens idle refresh, preserving any queued tick.
func (self *competitionIdleFreshClaim) finish(resume bool) {
	idle := self.idle
	idle.stateLock.Lock()
	defer idle.stateLock.Unlock()
	self.closed = true
	if !self.held {
		return
	}
	if !resume {
		idle.cancel()
	}
	close(idle.freshWriteDone)
	idle.freshWriteDone = nil
	self.held = false
}
