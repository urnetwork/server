// A replacement resident reconciles the first complete authorized hop snapshot.
package connect

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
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
	Help: "Reads of a stream's permission that residents did not make, because an earlier read had found it withdrawn",
})

func init() {
	prometheus.MustRegister(streamAuthorizationReads, streamAuthorizationsRemembered)
}

// Authorization failures defer the initial reset so surviving streams are not
// retired by a partial read. Later failures remain bounded by receiver leases.
//
// The grants are republished every 30 s on the exchange's timer sweep, each at
// most one sweep tick late, against a grant lease of
// session.AuthorizationLeaseDuration (LBALTOPT2.md §8.1).
//
// A stream found withdrawn is not read again until it leaves the list, since
// that answer is final (model.StreamAuthorizationOutcomeWithdrawn). Every other
// answer can change, so every other stream is read every 30 s, one whose read
// failed included. Until the first list is complete nothing is remembered: that
// list is read again in full.
func (self *Resident) runStreamAuthorizations(snapshots <-chan []model.StreamHop) {
	ticker := self.timerSweep().NewTicker(streamAuthorizationRepublishInterval)
	defer ticker.Stop()
	hops := map[server.Id]model.StreamHop{}
	sent := map[server.Id]model.StreamAuthorization{}
	// the listed streams found withdrawn
	withdrawn := map[server.Id]bool{}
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
			ctx, cancel := context.WithTimeout(self.ctx, 2*time.Second)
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
				if grant.Outcome == model.StreamAuthorizationOutcomeWithdrawn {
					withdrawn[id] = true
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
			hops = next
			publish()
		case <-ticker.C:
			publish()
		}
	}
}
