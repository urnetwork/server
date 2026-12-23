// Client close (CLIENTCLOSE.md). Residents deliver their clients' close requests;
// the exchange closes transports of clients removed through the api.
package connect

import (
	"context"
	"maps"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

var (
	clientCloseSequencesSent = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "urnetwork_client_close_sequences_sent_total",
		Help: "CloseSequences frames residents sent to their clients",
	})
	clientCloseRequestsSent = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_client_close_requests_sent_total",
		Help: "close requests residents sent to their clients, by kind (contract, peer)",
	}, []string{"kind"})
	clientCloseWakesDispatched = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "urnetwork_client_close_wakes_dispatched_total",
		Help: "client close-request wakes dispatched to registered listeners",
	})
	clientRemovedCloses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_client_removed_closes_total",
		Help: "transports closed because their client was removed through the api",
	}, []string{"kind"})
)

func init() {
	prometheus.MustRegister(
		clientCloseSequencesSent,
		clientCloseRequestsSent,
		clientCloseWakesDispatched,
		clientRemovedCloses,
	)
}

// The wakes of an exchange process's close request listeners
// (model/client_close_wake.go). A wake kicks the client's listener as the
// keyspace event of its requests does. A request then has two kicks, and the
// second take finds the set empty.
func newClientCloseWakes(
	ctx context.Context,
	channel string,
	subscriptionSettings *server.RedisShardSubscriptionSettings,
	subscriptionSource *server.RedisShardSubscriptionSource,
	resyncSpreadTimeout time.Duration,
) *clientWakes {
	return newClientWakes(
		ctx,
		channel,
		model.ParseClientCloseWake,
		clientCloseWakesDispatched,
		subscriptionSettings,
		subscriptionSource,
		resyncSpreadTimeout,
	)
}

// Takes up to limit of a client's pending close requests, each once.
type clientCloseTake func(ctx context.Context, clientId server.Id, limit int) *model.ClientCloseRequests

// Delivers a resident client's close requests: each kick takes the pending
// requests and sends them as `CloseSequences`. Kicks coalesce while a
// delivery runs, so the dispatch of key events and wakes never blocks on it.
type clientCloseListener struct {
	ctx       context.Context
	cancel    context.CancelFunc
	clientId  server.Id
	batchSize int
	take      clientCloseTake
	send      func(*protocol.Frame)
	kick      chan struct{}
	done      chan struct{}
}

// The shared control sender can coalesce 3,300 payload bytes and 16 frame
// wrappers into one carrier. Its ordinary 4 KiB envelope is a compatibility
// floor: shrinking this listener's batches cannot constrain unrelated frames.
const clientCloseMinCarrierSize = 4 * 1024

// Starts the resident-owned worker with a batch that fits both exchange and
// client framing. The send callback takes ownership of the frame bytes.
func newClientCloseListener(ctx context.Context, clientId server.Id, send func(*protocol.Frame), settings *ExchangeSettings) *clientCloseListener {
	return newClientCloseListenerWithTake(ctx, clientId, model.TakeClientCloseRequests, send, settings)
}

// newClientCloseListener with where the requests are taken from.
func newClientCloseListenerWithTake(
	ctx context.Context,
	clientId server.Id,
	take clientCloseTake,
	send func(*protocol.Frame),
	settings *ExchangeSettings,
) *clientCloseListener {
	cancelCtx, cancel := context.WithCancel(ctx)
	listener := &clientCloseListener{
		ctx:       cancelCtx,
		cancel:    cancel,
		clientId:  clientId,
		batchSize: clientCloseBatchSize(settings),
		take:      take,
		send:      send,
		kick:      make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	go server.HandleError(listener.run)
	return listener
}

// The batch size the last measured settings give, by the two settings values
// the measurement reads (clientCloseBatchSize).
type clientCloseBatchSizeMemo struct {
	configuredBatchSize int
	maxMessageLen       int
	batchSize           int
}

// The last measurement, shared by every resident's listener. Each resident
// starts a listener, and a measurement builds carriers of a whole batch (about
// 13.5 KB and one id per request at the defaults), so only a change of the
// settings values measures again.
var clientCloseBatchSizeLast atomic.Pointer[clientCloseBatchSizeMemo]

// The batch size for settings: measured once for each change of
// ClientCloseBatchSize or FramerSettings.MaxMessageLen, the settings values
// the measurement reads, and remembered for the listeners after it.
func clientCloseBatchSize(settings *ExchangeSettings) int {
	configuredBatchSize := settings.ClientCloseBatchSize
	maxMessageLen := settings.FramerSettings.MaxMessageLen
	if memo := clientCloseBatchSizeLast.Load(); memo != nil && memo.configuredBatchSize == configuredBatchSize && memo.maxMessageLen == maxMessageLen {
		return memo.batchSize
	}
	batchSize := measureClientCloseBatchSize(configuredBatchSize, maxMessageLen)
	clientCloseBatchSizeLast.Store(&clientCloseBatchSizeMemo{
		configuredBatchSize: configuredBatchSize,
		maxMessageLen:       maxMessageLen,
		batchSize:           batchSize,
	})
	return batchSize
}

// Measures the larger legacy control envelope, including maximum sequence
// and RTT tags. Control packs have no contract or peer-encryption envelope.
// Halving oversized batches also bounds scratch space for custom settings.
// Reads only its arguments and protocol facts, so the same arguments measure
// the same size.
func measureClientCloseBatchSize(configuredBatchSize int, maxMessageLen int) int {
	batchSize := configuredBatchSize
	if batchSize <= 0 {
		batchSize = DefaultExchangeSettings().ClientCloseBatchSize
	}
	messageLimit := min(maxMessageLen, int(connect.DefaultClientSettings().MinimumMessageLenLimit()))
	if messageLimit < clientCloseMinCarrierSize {
		// Keep the Redis requests for another listener or the expiry backstop;
		// taking them cannot produce a safe carrier on this configuration.
		return 0
	}
	id := server.Id{}
	request := &protocol.CloseSequences{ContractIds: [][]byte{id.Bytes()}}
	batchSize = min(batchSize, messageLimit/proto.Size(request))
	for 0 < batchSize {
		requests := &protocol.CloseSequences{ContractIds: make([][]byte, batchSize)}
		for i := range requests.ContractIds {
			requests.ContractIds[i] = id.Bytes()
		}
		frame := connect.RequireToFrameWithDefaultProtocolVersion(requests)
		packFrame := connect.RequireToFrameWithDefaultProtocolVersion(&protocol.Pack{
			MessageId:      id.Bytes(),
			SequenceId:     id.Bytes(),
			SequenceNumber: math.MaxUint64,
			Head:           true,
			Frames:         []*protocol.Frame{frame},
			Tag:            &protocol.Tag{SendTime: math.MaxUint64},
		})
		carrierSize := proto.Size(&protocol.TransferFrame{
			TransferPath: &protocol.TransferPath{SourceId: connect.ControlId.Bytes(), DestinationId: id.Bytes()},
			Frame:        packFrame,
		})
		connect.MessagePoolReturn(packFrame.MessageBytes)
		connect.MessagePoolReturn(frame.MessageBytes)
		if carrierSize <= messageLimit {
			return batchSize
		}
		batchSize /= 2
	}
	return 0
}

// Coalesces hints without blocking the shared dispatchers of key events and
// wakes.
func (self *clientCloseListener) Kick() {
	select {
	case self.kick <- struct{}{}:
	default:
	}
}

// Serializes pending-set reads and blocking control sends for this resident.
func (self *clientCloseListener) run() {
	defer close(self.done)
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.kick:
		}
		self.deliver()
	}
}

// Takes and sends until a take comes back short of the limit. A taken request
// whose send fails is gone; its contract closes at its deadline.
func (self *clientCloseListener) deliver() {
	if self.batchSize <= 0 {
		return
	}
	for {
		if self.ctx.Err() != nil {
			return
		}
		var requests *model.ClientCloseRequests
		server.HandleError(func() {
			requests = self.take(self.ctx, self.clientId, self.batchSize)
		})
		if requests == nil || requests.Empty() {
			return
		}
		closeSequences := &protocol.CloseSequences{}
		for _, contractId := range requests.ContractIds {
			closeSequences.ContractIds = append(closeSequences.ContractIds, contractId.Bytes())
		}
		for _, peerId := range requests.PeerIds {
			closeSequences.PeerIds = append(closeSequences.PeerIds, peerId.Bytes())
		}
		self.send(connect.RequireToFrameWithDefaultProtocolVersion(closeSequences))
		clientCloseSequencesSent.Inc()
		clientCloseRequestsSent.WithLabelValues("contract").Add(float64(len(requests.ContractIds)))
		clientCloseRequestsSent.WithLabelValues("peer").Add(float64(len(requests.PeerIds)))
		if len(requests.ContractIds)+len(requests.PeerIds) < self.batchSize {
			return
		}
	}
}

// Joins the worker after withdrawing its Redis and send context.
func (self *clientCloseListener) CloseAndWait() {
	self.cancel()
	<-self.done
}

// Registers a transport's typed authorization close, which an api removal
// calls with the code the lease recheck would send. It must not block.
func (self *Exchange) registerConnectionAuthorizationClose(connectionId server.Id, closeAuthorization func(code int)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.connectionAuthorizationCloses == nil {
		self.connectionAuthorizationCloses = map[server.Id]func(int){}
	}
	self.connectionAuthorizationCloses[connectionId] = closeAuthorization
}

// Hears of a client's removal (CLIENTCLOSE.md section 4): from its notice, or
// from a check of its removed flag. The reports of one removal can come together
// and in any order, and each transport closes once. It must not block, so the
// closes run off it.
func (self *Exchange) handleClientRemoved(clientId server.Id) model.ClientRemovedOutcome {
	closes, held := self.takeRemovedClientCloses(clientId)
	if 0 < len(closes) {
		go server.HandleError(func() {
			closeRemovedClient(closes)
		})
		return model.ClientRemovedClosed
	}
	if held {
		return model.ClientRemovedAlreadyClosed
	}
	return model.ClientRemovedNotHeld
}

// The closes of the client's transports on this process that no removal has
// closed yet, which are then this caller's to run. Each is the authorization
// close the transport's lease recheck would send. held is whether the client
// has any transport here, closed ones that have not ended yet included.
func (self *Exchange) takeRemovedClientCloses(clientId server.Id) (closes []func(), held bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for connectionId, handleCancel := range self.connections[clientId] {
		held = true
		if _, ok := self.removedConnections[connectionId]; ok {
			continue
		}
		if self.removedConnections == nil {
			self.removedConnections = map[server.Id]struct{}{}
		}
		self.removedConnections[connectionId] = struct{}{}
		if closeAuthorization, ok := self.connectionAuthorizationCloses[connectionId]; ok {
			closes = append(closes, func() {
				closeAuthorization(session.AuthorizationRejectedCloseCode)
			})
		} else {
			closes = append(closes, handleCancel)
		}
	}
	return
}

// Closes transports of a client removed through the api. A transport that
// registers after them is refused by its lease's final admission check.
//
// The resident is left to end at its idle ttl, as it did before the removal
// closes. Canceling it while peers still sent to the client left each of their
// forwards retrying the resident lookup every second until the forward idled
// out; at about 370 removals per second that saturated redis (2026-10-28).
func closeRemovedClient(closes []func()) {
	for _, closeTransport := range closes {
		server.HandleError(closeTransport)
	}
	clientRemovedCloses.WithLabelValues("transport").Add(float64(len(closes)))
}

// The notice settings of an exchange process: its own channel alone
// (processChannel), on which every sender publishes the removals of the
// clients connected to it. The bucket channels carry every removal to every
// process, about 400 a second each of which about 3 closed anything (CPUOPT20
// connect 6); the proxies still read them.
func exchangeClientRemovedNoticeSettings(settings *model.ClientRemovedNoticeSettings, processChannel string) *model.ClientRemovedNoticeSettings {
	exchangeSettings := *settings
	exchangeSettings.ProcessChannel = processChannel
	exchangeSettings.ReadBucketChannels = false
	return &exchangeSettings
}

// The exchange's side of the removal notices.
func (self *Exchange) clientRemovedNoticeHandler() *model.ClientRemovedNoticeHandler {
	return &model.ClientRemovedNoticeHandler{
		Removed: func(clientId server.Id, _ model.ClientRemovedTrigger) model.ClientRemovedOutcome {
			return self.handleClientRemoved(clientId)
		},
		HeldClientIds: self.connectionClientIds,
	}
}

// The clients with transports on this process.
func (self *Exchange) connectionClientIds() []server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Collect(maps.Keys(self.connections))
}
