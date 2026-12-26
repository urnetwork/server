// The process's goroutines for packet allowance refreshes
// (residentContractManager.HasActiveContract). A process refreshes hundreds of
// allowances a second, each a short lease read. On a goroutine of its own each
// read grew a new stack to the depth of a Redis call and threw it away: 0.38%
// of a connect process's CPU on 2026-12-21 (CPUOPT21.md, round 3, item 9). A
// goroutine that waits for the next refresh keeps its stack.
package connect

import (
	"context"
	"sync"

	"github.com/urnetwork/server/v2026"
)

// Runs refreshes on goroutines it reuses, one for each refresh in flight. Safe
// for concurrent use. A nil one, as in an exchange or a manager a test builds
// by hand, runs each refresh on a goroutine of its own.
type residentContractRefreshers struct {
	ctx context.Context
	// the most goroutines that wait for a next refresh; the rest end
	maxIdleCount int
	// hands a refresh to a waiting goroutine. Unbuffered: a refresh that no
	// goroutine waits for starts one, so no refresh waits for another.
	refreshes chan func()

	// guards the fields below
	stateLock     sync.Mutex
	workersClosed bool
	idleCount     int
	workers       sync.WaitGroup
}

// The waiting goroutines end with ctx. A non-positive maxIdleCount keeps none.
func newResidentContractRefreshers(ctx context.Context, maxIdleCount int) *residentContractRefreshers {
	return &residentContractRefreshers{
		ctx:          ctx,
		maxIdleCount: maxIdleCount,
		refreshes:    make(chan func()),
	}
}

// Starts refresh without waiting, and always runs it, also while the exchange
// closes: its manager counted it and joins it. A refresh that raises ends
// alone; its goroutine serves the next one.
func (self *residentContractRefreshers) start(refresh func()) {
	if self == nil {
		go server.HandleError(refresh)
		return
	}
	select {
	case self.refreshes <- refresh:
		return
	default:
	}
	if !self.beginWorker() {
		go server.HandleError(refresh)
		return
	}
	go func() {
		defer self.endWorker()
		self.run(refresh)
	}()
}

// Runs refresh, then each one handed over, until there are enough waiting
// goroutines without this one or ctx ends.
func (self *residentContractRefreshers) run(refresh func()) {
	for refresh != nil {
		server.HandleError(refresh)
		refresh = self.next()
	}
}

// Waits for the next refresh. Nil when this goroutine is to end.
func (self *residentContractRefreshers) next() func() {
	if !self.beginIdle() {
		return nil
	}
	defer self.endIdle()
	select {
	case <-self.ctx.Done():
		return nil
	case refresh := <-self.refreshes:
		return refresh
	}
}

// Takes one of the maxIdleCount places to wait in.
func (self *residentContractRefreshers) beginIdle() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.maxIdleCount <= self.idleCount {
		return false
	}
	self.idleCount += 1
	return true
}

func (self *residentContractRefreshers) endIdle() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.idleCount -= 1
}

// Admits one goroutine for Exchange.WaitForIdle unless the exchange closed.
func (self *residentContractRefreshers) beginWorker() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.workersClosed {
		return false
	}
	self.workers.Add(1)
	return true
}

func (self *residentContractRefreshers) endWorker() {
	self.workers.Done()
}

// Closes goroutine admission, so Exchange.WaitForIdle's join is final.
func (self *residentContractRefreshers) closeWorkers() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.workersClosed = true
}
