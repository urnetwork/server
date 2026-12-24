// A replacement resident reconciles the first complete authorized hop snapshot.
package connect

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/timersweep"
	"github.com/urnetwork/server/v2026/model"
)

// How often a resident republishes its streams' grants.
const streamAuthorizationRepublishInterval = 30 * time.Second

var streamAuthorizationReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_stream_authorization_reads_total",
	Help: "Reads of a stream's permission by residents, by what each found: " +
		"live, the stream is allowed; withdrawn, its permission was taken away for good; not_bound, a participant is not authorized now; " +
		"missing, nothing is stored for the stream; error, the read failed",
}, []string{"outcome"})

// One counter per outcome, resolved once, so a read only adds one.
var streamAuthorizationReadCounters = [...]prometheus.Counter{
	model.StreamAuthorizationOutcomeError:     streamAuthorizationReads.WithLabelValues("error"),
	model.StreamAuthorizationOutcomeMissing:   streamAuthorizationReads.WithLabelValues("missing"),
	model.StreamAuthorizationOutcomeNotBound:  streamAuthorizationReads.WithLabelValues("not_bound"),
	model.StreamAuthorizationOutcomeWithdrawn: streamAuthorizationReads.WithLabelValues("withdrawn"),
	model.StreamAuthorizationOutcomeLive:      streamAuthorizationReads.WithLabelValues("live"),
}

var streamAuthorizationsRemembered = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_connect_stream_authorization_remembered_total",
	Help: "Reads of a stream's permission that residents did not make, because an earlier read had found it withdrawn, or found nothing stored for it within the re-read timeout",
})

func init() {
	prometheus.MustRegister(streamAuthorizationReads, streamAuthorizationsRemembered)
}

// Authorization failures defer the initial reset so surviving streams are not
// retired by a partial read. Later failures remain bounded by receiver leases.
//
// The grants are republished every 30 s on the exchange's timer sweep, each at
// most one sweep tick late, against a grant lease of
// session.AuthorizationLeaseDuration (LBALTOPT2.md §8.1). Their timer is armed
// only while the list has streams, which few residents' lists ever do. It
// keeps the 30 s steps from the resident's start whenever a stream is listed,
// so the residents of a process stay spread over the interval.
//
// A stream found withdrawn is not read again until it leaves the list, since
// that answer is final (model.StreamAuthorizationOutcomeWithdrawn).
//
// A stream found with nothing stored (model.StreamAuthorizationOutcomeMissing)
// has lapsed (model.RemoveLapsedStreamHop): its hop is removed from the
// client's hop set, which takes it off the list, and until then it is read
// again only once StreamAuthorizationMissingRereadTimeout has passed since its
// last read. Its answer is final but for a Redis that lost a live stream's
// records; that stream waits up to the timeout to be allowed again here, or
// less when its next publication lists its hop again.
//
// Every other answer can change, so every other stream is read every 30 s, one
// whose read failed included. Until the first list is complete nothing is
// remembered: that list is read again in full.
func (self *Resident) runStreamAuthorizations(snapshots <-chan []model.StreamHop) {
	startTime := time.Now()
	// both nil until the list first has a stream
	var republishTimer *timersweep.Timer
	var republish <-chan struct{}
	defer func() {
		if republishTimer != nil {
			republishTimer.Stop()
		}
	}()
	armRepublish := func() {
		timeout := streamAuthorizationRepublishInterval - time.Since(startTime)%streamAuthorizationRepublishInterval
		if republishTimer == nil {
			republishTimer = self.timerSweep().NewTimer(timeout)
			republish = republishTimer.C
		} else {
			republishTimer.Reset(timeout)
		}
	}
	missingRereadTimeout := self.streamAuthorizationMissingRereadTimeout()
	removeLapsedStreamHop := self.removeLapsedStreamHopForTest
	if removeLapsedStreamHop == nil {
		removeLapsedStreamHop = func(hop model.StreamHop) {
			ctx, cancel := context.WithTimeout(self.ctx, 2*time.Second)
			defer cancel()
			server.HandleError(func() {
				model.RemoveLapsedStreamHop(ctx, self.clientId, hop)
			})
		}
	}
	hops := map[server.Id]model.StreamHop{}
	sent := map[server.Id]model.StreamAuthorization{}
	// the listed streams found withdrawn
	withdrawn := map[server.Id]bool{}
	// the listed streams found with nothing stored, by the time of that read
	missingReadTimes := map[server.Id]time.Time{}
	haveSnapshot := false
	initialized := false
	publish := func() {
		if !haveSnapshot {
			return
		}
		initialStreams := []*protocol.StreamOpen{}
		initialGrants := map[server.Id]model.StreamAuthorization{}
		if !initialized {
			clear(withdrawn)
			clear(missingReadTimes)
		}
		remembered := 0
		for id, hop := range hops {
			if self.ctx.Err() != nil {
				return
			}
			if withdrawn[id] {
				remembered += 1
				continue
			}
			if readTime, ok := missingReadTimes[id]; ok {
				if time.Since(readTime) < missingRereadTimeout {
					remembered += 1
					continue
				}
				delete(missingReadTimes, id)
			}
			ctx, cancel := context.WithTimeout(self.ctx, 2*time.Second)
			readTime := time.Now()
			grant, err := model.AuthorizeStream(ctx, id, server.NowUtc())
			cancel()
			streamAuthorizationReadCounters[grant.Outcome].Inc()
			if err != nil {
				if !initialized {
					return
				}
				continue
			} // receiver timers enforce dependency failure
			if !grant.Allowed {
				if old, ok := sent[id]; ok {
					self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamAuthorization{StreamId: id.Bytes(), AuthorizationGeneration: old.Generation.Bytes(), Retired: true}))
					delete(sent, id)
				}
				switch grant.Outcome {
				case model.StreamAuthorizationOutcomeWithdrawn:
					withdrawn[id] = true
				case model.StreamAuthorizationOutcomeMissing:
					missingReadTimes[id] = readTime
					removeLapsedStreamHop(hop)
				}
				continue
			}
			open := streamHopToProtocol(hop)
			open.PathHasIntermediaries = &grant.HasIntermediaries
			if !grant.Legacy {
				open.AuthorizationGeneration = grant.Generation.Bytes()
				open.AuthorizationLeaseMillis = grant.LeaseMillis
				open.AuthorizationDeadlineUnixMillis = grant.DeadlineUnixMillis
			}
			if initialized {
				self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(open))
				sent[id] = grant
			} else {
				initialStreams = append(initialStreams, open)
				initialGrants[id] = grant
			}
		}
		if !initialized {
			self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamReset{Streams: initialStreams}))
			sent = initialGrants
			initialized = true
		}
		streamAuthorizationsRemembered.Add(float64(remembered))
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case snapshot, ok := <-snapshots:
			if !ok {
				return
			}
			haveSnapshot = true
			next := map[server.Id]model.StreamHop{}
			for _, hop := range snapshot {
				next[hop.StreamId()] = hop
			}
			for id, old := range sent {
				if _, ok := next[id]; !ok {
					self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamClose{StreamId: id.Bytes(), AuthorizationGeneration: old.Generation.Bytes()}))
					delete(sent, id)
				}
			}
			for id := range withdrawn {
				if _, ok := next[id]; !ok {
					delete(withdrawn, id)
				}
			}
			for id := range missingReadTimes {
				if _, ok := next[id]; !ok {
					delete(missingReadTimes, id)
				}
			}
			hadHops := 0 < len(hops)
			hops = next
			if len(hops) == 0 {
				// nothing to republish. The empty first list still sends its
				// reset below.
				if hadHops {
					republishTimer.Stop()
				}
			} else if !hadHops {
				armRepublish()
			}
			publish()
		case <-republish:
			// armed before the pass, so one that outlasts the interval is
			// followed by the next at once
			armRepublish()
			publish()
		}
	}
}

// The settings' StreamAuthorizationMissingRereadTimeout, or its default for a
// resident whose exchange has no settings.
func (self *Resident) streamAuthorizationMissingRereadTimeout() time.Duration {
	if self.exchange != nil && self.exchange.settings != nil {
		return self.exchange.settings.StreamAuthorizationMissingRereadTimeout
	}
	return DefaultExchangeSettings().StreamAuthorizationMissingRereadTimeout
}
