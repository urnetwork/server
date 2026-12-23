package connect

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// What a client's wake kicks: a listener of the client's resident. Kick never
// blocks.
type clientWakeListener interface {
	Kick()
}

// The wakes of an exchange process's residents on one sharded channel of its
// own. A sender leaves something for a client in Redis, and then publishes the
// client id on the channel of the exchange process that the client's resident
// registration names. The process subscribes its own channel alone and kicks
// that client's listeners. So no process matches a pattern against the keyspace
// notification of every set on Main to find what is there for its residents.
//
// A wake is advisory. One published while the process had no subscription is
// gone, so every start of the subscription kicks every listener, trickled over
// the resync spread, and every listener is kicked once as its resident
// registers.
//
// The subscription starts with the first listener, so a process that holds no
// resident opens no socket for it.
type clientWakes struct {
	ctx     context.Context
	channel string
	// the client id of a wake's payload, and whether it is one
	parseWake func(payload string) (server.Id, bool)
	// counts the kicks that wakes made; nil counts none
	kickedCounter prometheus.Counter
	// the shard subscription's liveness bounds and its socket source, a
	// synthetic one in a test
	subscriptionSettings *server.RedisShardSubscriptionSettings
	subscriptionSource   *server.RedisShardSubscriptionSource
	// the spread a start of the subscription kicks every listener over
	resyncSpreadTimeout time.Duration

	stateLock      sync.Mutex
	nextListenerId int64
	listeners      map[server.Id]map[int64]clientWakeListener
	startOnce      sync.Once
}

func newClientWakes(
	ctx context.Context,
	channel string,
	parseWake func(payload string) (server.Id, bool),
	kickedCounter prometheus.Counter,
	subscriptionSettings *server.RedisShardSubscriptionSettings,
	subscriptionSource *server.RedisShardSubscriptionSource,
	resyncSpreadTimeout time.Duration,
) *clientWakes {
	return &clientWakes{
		ctx:                  ctx,
		channel:              channel,
		parseWake:            parseWake,
		kickedCounter:        kickedCounter,
		subscriptionSettings: subscriptionSettings,
		subscriptionSource:   subscriptionSource,
		resyncSpreadTimeout:  resyncSpreadTimeout,
		listeners:            map[server.Id]map[int64]clientWakeListener{},
	}
}

// AddListener registers a resident client's listener for its client's wakes,
// starting the subscription with the first one.
func (self *clientWakes) AddListener(clientId server.Id, listener clientWakeListener) (remove func()) {
	listenerId := func() int64 {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		listenerId := self.nextListenerId
		self.nextListenerId += 1
		clientListeners, ok := self.listeners[clientId]
		if !ok {
			clientListeners = map[int64]clientWakeListener{}
			self.listeners[clientId] = clientListeners
		}
		clientListeners[listenerId] = listener
		return listenerId
	}()
	self.startOnce.Do(func() {
		go server.HandleError(self.run)
	})
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		clientListeners := self.listeners[clientId]
		delete(clientListeners, listenerId)
		if len(clientListeners) == 0 {
			delete(self.listeners, clientId)
		}
	}
}

// Keeps the subscription to the process's channel until the exchange ends
// (server.RunRedisShardSubscription). Its handler never blocks: a kick never
// waits, and a resync trickles from a goroutine of its own.
func (self *clientWakes) run() {
	server.RunRedisShardSubscription(
		self.ctx,
		self.channel,
		self.subscriptionSettings,
		self.subscriptionSource,
		&server.RedisShardSubscriptionHandler{
			Subscribed: func(resubscribed bool) {
				self.resync()
			},
			Message: func(message server.RedisMessage) bool {
				if message.Channel != self.channel {
					return false
				}
				clientId, ok := self.parseWake(message.Payload)
				if !ok {
					return false
				}
				self.kick(clientId)
				return true
			},
		},
	)
}

// Kicks the listeners of one client.
func (self *clientWakes) kick(clientId server.Id) {
	listeners := func() []clientWakeListener {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		listeners := []clientWakeListener{}
		for _, listener := range self.listeners[clientId] {
			listeners = append(listeners, listener)
		}
		return listeners
	}()
	for _, listener := range listeners {
		listener.Kick()
		if self.kickedCounter != nil {
			self.kickedCounter.Inc()
		}
	}
}

// Kicks every listener, trickled over the resync spread: what a sender left
// while the process had no subscription has no wake of its own.
func (self *clientWakes) resync() {
	listeners := func() []clientWakeListener {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		listeners := []clientWakeListener{}
		for _, clientListeners := range self.listeners {
			for _, listener := range clientListeners {
				listeners = append(listeners, listener)
			}
		}
		return listeners
	}()
	if len(listeners) == 0 {
		return
	}
	spacing := self.resyncSpreadTimeout / time.Duration(len(listeners))
	go server.HandleError(func() {
		for _, listener := range listeners {
			listener.Kick()
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(spacing):
			}
		}
	})
}
