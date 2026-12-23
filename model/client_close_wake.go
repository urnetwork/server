// The wake of a client's close requests (CLIENTCLOSE.md section 3). A sender
// adds the requests to the client's set (client_close_model.go), then reads the
// client's resident registration, and then publishes the client id on the
// sharded channel of the one exchange process the registration names. Each
// exchange process subscribes its own channel (connect/client_close.go) and
// kicks that client's listener, which takes the set.
//
// The order is what makes a wake enough. A resident registers its record, then
// its listener, and then takes the set once. So where the sender reads no
// record, or the record of a process the client has just left, the requests are
// already in the set when the new resident takes it.
//
// A wake is advisory. One lost with its socket is made up by the take every
// listener of the process makes when its subscription starts. Any other lost
// wake leaves the requests to the client's next one, or to their expiry, as a
// lost keyspace event does.
//
// The first of two builds. Every exchange process also still reads the keyspace
// event of every client's set, so a process of this build and one from before it
// work together in any order of rolls and rollbacks: a sender from before the
// wakes reaches every listener by the event, and a listener from before them
// does not hear the wake and has the event too. A request then kicks its
// listener twice, and is taken once. The second build stops reading the events,
// and may only roll once every connect, proxy and api process, and any other
// process that closes contracts or removes clients, runs this one.
package model

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// One wake for each client asked to close, by what came of it. no_resident is a
// client with no resident record, or one whose record could not be read.
var clientCloseWakeCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_close_wakes_total",
	Help: "Wakes for clients asked to close, by what came of each: sent, send_failed or no_resident",
}, []string{"event"})

var (
	clientCloseWakeSentCounter       = clientCloseWakeCounter.WithLabelValues("sent")
	clientCloseWakeSendFailedCounter = clientCloseWakeCounter.WithLabelValues("send_failed")
	clientCloseWakeNoResidentCounter = clientCloseWakeCounter.WithLabelValues("no_resident")
)

func init() {
	prometheus.MustRegister(clientCloseWakeCounter)
}

// How long the publish of one wake may take.
const clientCloseWakePublishTimeout = time.Second

// The sharded channel that wakes one exchange process for the close requests of
// its residents' clients: the host, service and block a resident registration
// names (NetworkClientResident), which are the process's own. The format is
// part of the wire format between senders and connect. It is not the channel of
// the process's removal notices (ClientRemovedProcessChannel), on which a plain
// client id says that the client was removed.
func ClientCloseWakeChannel(residentHost string, residentService string, residentBlock string) string {
	return fmt.Sprintf("client-close:v1:{%s.%s.%s}", residentHost, residentService, residentBlock)
}

// The channel of the exchange process a resident registration names.
func ClientCloseWakeChannelForResident(resident *NetworkClientResident) string {
	return ClientCloseWakeChannel(resident.ResidentHost, resident.ResidentService, resident.ResidentBlock)
}

// The client id one wake carries, and whether it is one.
func ParseClientCloseWake(payload string) (server.Id, bool) {
	clientId, err := server.ParseId(payload)
	if err != nil {
		return server.Id{}, false
	}
	return clientId, true
}

// What one client is asked to close: contracts, and every sequence with the
// peers.
type ClientCloseRequest struct {
	ClientId    server.Id
	ContractIds []server.Id
	PeerIds     []server.Id
}

// Sends close requests. The functions are its Redis side, which tests replace.
type ClientCloseSender struct {
	// adds a client's requests to its set
	Add func(ctx context.Context, clientId server.Id, contractIds []server.Id, peerIds []server.Id)
	// the client's resident record, nil when it has none
	Resident func(ctx context.Context, clientId server.Id) *NetworkClientResident
	// publishes a client's wake on the channel of an exchange process
	Publish func(ctx context.Context, channel string, clientId server.Id) error
}

func DefaultClientCloseSender() *ClientCloseSender {
	return &ClientCloseSender{
		Add: AddClientCloseRequests,
		Resident: func(ctx context.Context, clientId server.Id) *NetworkClientResident {
			return GetResidentForClient(ctx, clientId, 0)
		},
		Publish: func(ctx context.Context, channel string, clientId server.Id) error {
			return publishClientWake(ctx, channel, clientId, clientCloseWakePublishTimeout)
		},
	}
}

// Adds every request, and then wakes each client's exchange process. All the
// adds go first, so a context that ends early costs wakes and not requests. Best
// effort: it raises nothing. A request whose add raised may still be in the set,
// so its client is woken too.
func (self *ClientCloseSender) Send(ctx context.Context, requests ...*ClientCloseRequest) {
	for _, request := range requests {
		server.HandleError(func() {
			self.Add(ctx, request.ClientId, request.ContractIds, request.PeerIds)
		})
	}
	for _, request := range requests {
		if ctx.Err() != nil {
			return
		}
		server.HandleError(func() {
			self.wake(ctx, request.ClientId)
		})
	}
}

// Wakes the exchange process that the client's resident record names. A client
// without one has no listener to wake: its next resident takes the set.
func (self *ClientCloseSender) wake(ctx context.Context, clientId server.Id) {
	resident := self.Resident(ctx, clientId)
	if resident == nil {
		clientCloseWakeNoResidentCounter.Inc()
		return
	}
	if err := self.Publish(ctx, ClientCloseWakeChannelForResident(resident), clientId); err != nil {
		clientCloseWakeSendFailedCounter.Inc()
		if glog.V(1) {
			glog.Infof("[ccm]close wake not published = %v\n", err)
		}
		return
	}
	clientCloseWakeSentCounter.Inc()
}

// Publishes the client id once on the sharded channel of one exchange process,
// within the timeout. An error is the publish's: the wake is advisory, so the
// callers only record it.
func publishClientWake(ctx context.Context, channel string, clientId server.Id, timeout time.Duration) (returnErr error) {
	publishCtx, publishCancel := context.WithTimeout(ctx, timeout)
	defer publishCancel()
	if r := server.HandleError(func() {
		server.Redis(publishCtx, func(r server.RedisClient) {
			returnErr = r.SPublish(publishCtx, channel, clientId.String()).Err()
		}, server.OptNoRetry())
	}); r != nil {
		returnErr = fmt.Errorf("the client wake was not published: %v", r)
	}
	return
}
