// What the residents of a process do when the registry lost their records.
//
// Another resident finds a client by its resident's record in Redis. A
// resident looks at its own record every ExchangeResidentTtl/4, renews it, and
// ends when it is gone, so its client connects again and a new record is
// written (runResidentRegistrationRefresh). Each looks at a time of its own.
// After Redis lost its data the first ones are made again at once, and with
// them their forwards to their clients' peers, while a peer's resident that
// looked just before the loss serves on for up to 75 s without a record. For
// that long nothing the first client sends reaches the peer: the new forward
// asks for a resident nobody can name. The peer's streams with that client end
// at 45 s of silence, with both connected all along (WEB-4).
//
// So a sign that the registry lost data has a few residents' records looked
// at. When one is gone, every resident of the process looks at its own within
// a short time, spread so that their clients do not all come back at once.
// There are two signs. A resident finds its own record gone. And a message is
// refused because its pair has no contract evidence, which is lost with the
// records: every pair meets that at its first message after a loss, also when
// all residents wrote their records just before it and none looks for long.
// Both are common without any loss, and a client can bring on either as often
// as it likes: it sends to a peer it has no contract with, or its record is
// taken away with its ACL group's change. So the whole process follows them at
// most once every ResidentRecheckSampleInterval, off the packet's worker.
//
// What that costs is bounded, whoever causes it. A sign is one read of the
// resident's own record and ResidentRecheckSampleCount of others. Looks are one
// read for each resident, at most one round in ResidentRecheckSpread, and no
// more than ResidentRecheckMaxReadCount of them wait for Redis at once: when it
// is slow they come later, and a resident whose own refresh falls due first
// goes on with that instead.
//
// A look only reads whether there is a record. It neither writes nor renews
// one, so a record taken away on purpose stays away: its resident ends, and its
// client's next connection is admitted as any other. One another host now holds
// is left to it, and to this resident's own refresh. A record gone alone, as a
// removed client's is, moves nobody else. A read that fails says nothing about
// a record: while Redis is away nobody is moved here either.

package connect

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The exchange's last recheck. The zero value is ready for use.
type residentRecheck struct {
	stateLock sync.Mutex
	// closed and replaced when a recheck starts; nil until the first waiter
	started chan struct{}
	// each resident looks within this long of the start
	spread time.Duration
	// no other recheck starts before
	end time.Time
	// a sample for a refused message is being read, and the time before which
	// no other is
	sampling   bool
	sampleTime time.Time
	// one element for each look that waits for the registry; nil until the first
	reads chan struct{}
}

// Closed when the next recheck starts.
func (self *residentRecheck) next() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.started == nil {
		self.started = make(chan struct{})
	}
	return self.started
}

// How long one resident waits before it looks, once a recheck started.
func (self *residentRecheck) delay() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.spread <= 0 {
		return 0
	}
	return rand.N(self.spread)
}

// The slots of the looks that may wait for the registry at once.
func (self *residentRecheck) readSlots(maxReadCount int) chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.reads == nil {
		self.reads = make(chan struct{}, max(1, maxReadCount))
	}
	return self.reads
}

// Starts a recheck, spread over spread, unless one runs. The next may start
// margin after the last resident looked.
func (self *residentRecheck) start(now time.Time, spread time.Duration, margin time.Duration) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if now.Before(self.end) {
		return false
	}
	self.spread = spread
	self.end = now.Add(spread + margin)
	if self.started != nil {
		close(self.started)
		self.started = nil
	}
	return true
}

// Whether a sign has a sample read now. The caller that gets true calls
// endSample.
func (self *residentRecheck) beginSample(now time.Time, interval time.Duration) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.sampling || now.Before(self.sampleTime) || now.Before(self.end) {
		return false
	}
	self.sampling = true
	self.sampleTime = now.Add(interval)
	return true
}

func (self *residentRecheck) endSample() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sampling = false
}

func (self *Exchange) residentRecordAbsent(ctx context.Context, clientId server.Id) bool {
	if self.residentRecordAbsentForTest != nil {
		return self.residentRecordAbsentForTest(clientId)
	}
	return server.HandleErrorWithReturn(func() bool {
		return model.ResidentRecordAbsent(ctx, clientId)
	})
}

// The first sign: called as resident ends because its refresh did not find its
// record. Ends it before the others' records are read, so its client does not
// wait for them.
func (self *Exchange) recheckAfterResidentRefresh(resident *Resident) {
	if self.settings.ResidentRecheckSpread <= 0 || resident.ctx.Err() != nil || !self.residentRecheck.beginSample(time.Now(), self.settings.ResidentRecheckSampleInterval) {
		return
	}
	defer self.residentRecheck.endSample()
	// not when it was replaced, nor when the refresh could not read
	if self.residentRecordAbsent(resident.ctx, resident.clientId) {
		resident.Cancel()
		self.recheckResidentRegistrations()
	}
}

// The second sign: called for a message refused for want of contract evidence.
// Never waits.
func (self *Exchange) recheckAfterRefusedForward() {
	if self.settings.ResidentRecheckSpread <= 0 || !self.residentRecheck.beginSample(time.Now(), self.settings.ResidentRecheckSampleInterval) {
		return
	}
	// the exchange's worker, which reads on when the refused client is gone
	started := self.startConnectionWorker(func() {
		defer self.residentRecheck.endSample()
		self.recheckResidentRegistrations()
	})
	if !started {
		self.residentRecheck.endSample()
	}
}

// Has every resident of the process look at its own record when one of a few
// is gone.
func (self *Exchange) recheckResidentRegistrations() {
	// a map's order is random, which makes these a sample
	sample := []*Resident{}
	residentCount := 0
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		residentCount = len(self.residents)
		for _, resident := range self.residents {
			if self.settings.ResidentRecheckSampleCount <= len(sample) {
				break
			}
			if resident.ctx.Err() == nil {
				sample = append(sample, resident)
			}
		}
	}()
	for _, resident := range sample {
		// a resident that ended while its record was read took the record with
		// it, which is no loss
		if !self.residentRecordAbsent(self.ctx, resident.clientId) || resident.ctx.Err() != nil {
			continue
		}
		spread := min(self.settings.ResidentRecheckSpread, time.Duration(residentCount)*self.settings.ResidentRecheckInterval)
		// a look comes up to one sweep tick late, and ends its resident then
		if self.residentRecheck.start(time.Now(), spread, 2*self.timerSweep.Tick()) {
			glog.Infof("[r]the registry lost resident records; %d residents look at theirs within %s\n", residentCount, spread)
		}
		return
	}
}

// One resident's look, once a recheck started and its delay passed: whether its
// record is gone. due is true instead when its own refresh fell due, which the
// caller then makes, before the registry had room for the look.
func (self *Exchange) lookAtResidentRecord(resident *Resident, refreshDue <-chan struct{}) (gone bool, due bool) {
	slots := self.residentRecheck.readSlots(self.settings.ResidentRecheckMaxReadCount)
	select {
	case slots <- struct{}{}:
	case <-refreshDue:
		return false, true
	case <-resident.Done():
		return false, false
	}
	defer func() { <-slots }()
	return self.residentRecordAbsent(resident.ctx, resident.clientId), false
}
