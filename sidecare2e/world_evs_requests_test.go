//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// What each device asks the store, counted as evs answers it: over a real line every request costs a device a round
// trip, which no world of one computer shows, so a case that means to stay quick holds the count and not the time.

import (
	"sync"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
)

// The evs block's service log (evs-7), which it still writes, and the requests of each device in it.
type worldEvsRequests struct {
	log evsservice.EvsServiceLog

	stateLock sync.Mutex
	counts    map[sidecar.Id]int
}

func newWorldEvsRequests() *worldEvsRequests {
	return &worldEvsRequests{log: evsservice.NewLoggerServiceLog(worldEvsRequestLogger{sidecar.NewNoopLogger()}), counts: map[sidecar.Id]int{}}
}

// See evsservice.EvsServiceLog.
func (self *worldEvsRequests) Write(entry *evsservice.EvsServiceLogEntry) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.counts[entry.SidecarId]++
	}()
	self.log.Write(entry)
}

// How many requests of sidecarId evs has answered in the world's life.
func (self *worldEvsRequests) of(sidecarId sidecar.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.counts[sidecarId]
}

// The process's own log, where the block writes its lines without a world's count.
type worldEvsRequestLogger struct{ sidecar.Logger }

func (self worldEvsRequestLogger) Infof(format string, args ...any) {
	glog.Infof(format, args...)
}
