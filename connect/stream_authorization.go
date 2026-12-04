// A replacement resident reconciles the first complete authorized hop snapshot.
package connect

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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

func init() {
	prometheus.MustRegister(streamAuthorizationReads)
}

// Authorization failures defer the initial reset so surviving streams are not
// retired by a partial read. Later failures remain bounded by receiver leases.
//
// The grants are republished every 30 s on the exchange's timer sweep, each at
// most one sweep tick late, against a grant lease of
// session.AuthorizationLeaseDuration (LBALTOPT2.md §8.1).
func (self *Resident) runStreamAuthorizations(snapshots <-chan []model.StreamHop) {
	ticker := self.timerSweep().NewTicker(streamAuthorizationRepublishInterval)
	defer ticker.Stop()
	hops := map[server.Id]model.StreamHop{}
	sent := map[server.Id]model.StreamAuthorization{}
	haveSnapshot := false
	initialized := false
	publish := func() {
		if !haveSnapshot {
			return
		}
		initialStreams := []*protocol.StreamOpen{}
		initialGrants := map[server.Id]model.StreamAuthorization{}
		for id, hop := range hops {
			if self.ctx.Err() != nil {
				return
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
			hops = next
			publish()
		case <-ticker.C:
			publish()
		}
	}
}
