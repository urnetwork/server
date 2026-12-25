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
// That sign is common without any loss, so it is followed at most once every
// ResidentRecheckSampleInterval by the whole process, and off the packet's
// worker.
//
// A record gone alone, as a removed client's is, costs those few reads and
// moves nobody. A read that fails says nothing about a record: while Redis is
// away nobody is moved here either.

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

func (self *residentRecheck) running(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return now.Before(self.end)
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

// Whether a refused message has a sample read now. The caller that gets true
// calls endSample.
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
// record.
func (self *Exchange) recheckAfterResidentRefresh(resident *Resident) {
	if self.settings.ResidentRecheckSpread <= 0 || resident.ctx.Err() != nil || self.residentRecheck.running(time.Now()) {
		return
	}
	// not when it was replaced, nor when the refresh could not read
	if self.residentRecordAbsent(resident.ctx, resident.clientId) {
		self.recheckResidentRegistrations(resident.ctx, resident.clientId)
	}
}

// The second sign: called for a message refused for want of contract evidence.
// Never waits.
func (self *Exchange) recheckAfterRefusedForward(resident *Resident) {
	if self.settings.ResidentRecheckSpread <= 0 || !self.residentRecheck.beginSample(time.Now(), self.settings.ResidentRecheckSampleInterval) {
		return
	}
	go server.HandleError(func() {
		defer self.residentRecheck.endSample()
		self.recheckResidentRegistrations(resident.ctx, server.Id{})
	})
}

// Has every resident of the process look at its own record when one of a few,
// exceptClientId's aside, is gone.
func (self *Exchange) recheckResidentRegistrations(ctx context.Context, exceptClientId server.Id) {
	// a map's order is random, which makes these a sample
	sample := []server.Id{}
	residentCount := 0
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		residentCount = len(self.residents)
		for clientId := range self.residents {
			if self.settings.ResidentRecheckSampleCount <= len(sample) {
				break
			}
			if clientId != exceptClientId {
				sample = append(sample, clientId)
			}
		}
	}()
	for _, clientId := range sample {
		if !self.residentRecordAbsent(ctx, clientId) {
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
