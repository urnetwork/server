package proxy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"maps"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
	// "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	// "github.com/urnetwork/server/v2026/router"
)

// this is used to migrate from older configurations that mistakenly used the fully qualified host
const DebugWatchFqHost = true

// ProxyClientsFunction delivers newly changed proxy clients. A non-nil error
// means the delivery failed and the same clients will be delivered again on
// the next poll (the notification does not advance past them).
type ProxyClientsFunction = func(proxyClients []*model.ProxyClient) error

// ProxyClientsFullSyncFunction delivers the full set of proxy clients for the
// watched hosts/block, read from the db starting at syncStartTime. Used to
// reconcile state that must be bounded by the current set (e.g. wg peers).
type ProxyClientsFullSyncFunction = func(proxyClients []*model.ProxyClient, syncStartTime time.Time)

// Registers an ingress for change deliveries and full snapshots.
type ProxyClientWatch = func(*proxyClientNotification) func()

type proxyClientNotification struct {
	ctx    context.Context
	cancel context.CancelFunc

	settings *ProxySettings

	// opens the change channel subscriptions (synthetic sockets in tests)
	subscriptionSource *server.RedisShardSubscriptionSource
	// reads the proxy client changes (a fixture in tests)
	getProxyClientsSince func(ctx context.Context, proxyHost string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error)

	// the hosts whose WireGuard and OpenVPN clients this host also serves
	// (proxy_alias_hosts.go)
	aliasHosts []string
	// reads an alias host's WireGuard and OpenVPN clients of a block, and its
	// newest change from before the read (a fixture in tests)
	getProxyTunnelClients func(ctx context.Context, proxyHost string, block string) (map[server.Id]*model.ProxyClient, int64, error)

	proxyClientsCallbacks *connect.CallbackList[ProxyClientsFunction]
	fullSyncCallbacks     *connect.CallbackList[ProxyClientsFullSyncFunction]

	// initial sync tracking (PROXYDRAIN1.md §3.1): the readiness gate needs
	// to know when every watch stream has completed its first successful
	// read-and-deliver cycle, i.e. the wg peer set has been restored from
	// the db. initialSyncPending counts the watches not yet done;
	// initialSyncNotify closes when it reaches zero.
	initialSyncLock    sync.Mutex
	initialSyncPending int
	initialSyncNotify  chan struct{}
}

// Starts the change streams after every initial ingress is subscribed.
func NewProxyClientNotification(ctx context.Context, settings *ProxySettings, watches ...ProxyClientWatch) *proxyClientNotification {
	return newProxyClientNotificationWithAliasHosts(
		ctx,
		settings,
		server.DefaultRedisShardSubscriptionSource(),
		model.GetProxyClientsSince,
		hostProxyAliasHosts(),
		model.GetActiveProxyTunnelClients,
		watches...,
	)
}

// The subscription source and the change reader are parameters so tests can
// run the watches without Redis or PostgreSQL.
func newProxyClientNotification(
	ctx context.Context,
	settings *ProxySettings,
	subscriptionSource *server.RedisShardSubscriptionSource,
	getProxyClientsSince func(ctx context.Context, proxyHost string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error),
	watches ...ProxyClientWatch,
) *proxyClientNotification {
	return newProxyClientNotificationWithAliasHosts(ctx, settings, subscriptionSource, getProxyClientsSince, nil, nil, watches...)
}

// As newProxyClientNotification, also serving the tunnel clients of the alias
// hosts, which getProxyTunnelClients reads.
func newProxyClientNotificationWithAliasHosts(
	ctx context.Context,
	settings *ProxySettings,
	subscriptionSource *server.RedisShardSubscriptionSource,
	getProxyClientsSince func(ctx context.Context, proxyHost string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error),
	aliasHosts []string,
	getProxyTunnelClients func(ctx context.Context, proxyHost string, block string) (map[server.Id]*model.ProxyClient, int64, error),
	watches ...ProxyClientWatch,
) *proxyClientNotification {
	cancelCtx, cancel := context.WithCancel(ctx)
	p := &proxyClientNotification{
		ctx:                   cancelCtx,
		cancel:                cancel,
		settings:              settings,
		subscriptionSource:    subscriptionSource,
		getProxyClientsSince:  getProxyClientsSince,
		aliasHosts:            slices.Clone(aliasHosts),
		getProxyTunnelClients: getProxyTunnelClients,
		proxyClientsCallbacks: connect.NewCallbackList[ProxyClientsFunction](),
		fullSyncCallbacks:     connect.NewCallbackList[ProxyClientsFullSyncFunction](),
		initialSyncNotify:     make(chan struct{}),
	}
	// The first delivery advances a shared cursor. A later subscriber would
	// miss the profiles that the earlier subscribers have already received.
	for _, watch := range watches {
		watch(p)
	}
	go server.HandleError(p.run, cancel)
	return p
}

// InitialSyncDone is closed once every watched (host, block) stream has
// completed its first successful read and delivery — the point where the wg
// peer set has been restored and the instance can take the traffic flip.
func (self *proxyClientNotification) InitialSyncDone() <-chan struct{} {
	return self.initialSyncNotify
}

func (self *proxyClientNotification) addInitialSyncWatch() {
	self.initialSyncLock.Lock()
	defer self.initialSyncLock.Unlock()
	self.initialSyncPending += 1
}

func (self *proxyClientNotification) initialSyncWatchDone() {
	self.initialSyncLock.Lock()
	defer self.initialSyncLock.Unlock()
	self.initialSyncPending -= 1
	if self.initialSyncPending == 0 {
		close(self.initialSyncNotify)
	}
}

func (self *proxyClientNotification) run() {
	defer self.cancel()

	block := server.RequireBlock()
	hosts := proxyOwnHosts()
	aliasHosts := self.watchedAliasHosts(hosts)

	// register every watch with the initial-sync gate BEFORE starting any of
	// them, so a fast first watch cannot close the gate while another watch
	// has yet to register. An alias host's load is one more watch: the gate
	// waits for its clients as for the host's own.
	for range hosts {
		self.addInitialSyncWatch()
	}
	for range aliasHosts {
		self.addInitialSyncWatch()
	}
	for _, host := range hosts {
		go server.HandleError(func() {
			self.watch(host, block, self.readProxyClientsSince)
		})
	}
	for _, aliasHost := range aliasHosts {
		go server.HandleError(func() {
			self.watch(aliasHost, block, self.readAliasProxyClientsSince)
		})
	}

	go server.HandleError(func() {
		self.reconcile(hosts, block)
	})

	select {
	case <-self.ctx.Done():
	}
}

// The names this host's proxy_client rows carry: its host name and, for a
// name without a domain, its fully qualified name (DebugWatchFqHost).
func proxyOwnHosts() []string {
	proxyHost := server.RequireHost()

	hosts := []string{proxyHost}

	if DebugWatchFqHost && !strings.Contains(proxyHost, ".") {
		fqProxyHost := fmt.Sprintf("%s.%s", proxyHost, server.RequireDomain())
		hosts = append(hosts, fqProxyHost)
	}
	return hosts
}

// The alias hosts this notification serves next to the host's own names: none
// without a reader of their clients.
func (self *proxyClientNotification) watchedAliasHosts(hosts []string) []string {
	if self.getProxyTunnelClients == nil {
		return nil
	}
	return servedAliasHosts(self.aliasHosts, hosts)
}

// Reads an alias host's changes for its watch. The first read is the alias's
// WireGuard and OpenVPN clients, not its change rows, which also hold every
// client without either. From then on it reads the changes, since an alias takes
// no new proxy clients, but the ones it has can get new configs, and their owners
// load them at once. A removed client's peer goes at the reconcile, as the host's
// own.
func (self *proxyClientNotification) readAliasProxyClientsSince(
	aliasHost string,
	block string,
	changeId int64,
) (proxyClients map[server.Id]*model.ProxyClient, maxChangeId int64, returnErr error) {
	if 0 < changeId {
		return self.readProxyClientsSince(aliasHost, block, changeId)
	}
	proxyClients, maxChangeId, returnErr = self.readProxyTunnelClients(aliasHost, block)
	if 0 < len(proxyClients) {
		glog.Infof("[proxy]alias %s: %d tunnel proxy clients in %s\n", aliasHost, len(proxyClients), block)
	}
	return
}

// Reads an alias host's WireGuard and OpenVPN clients for its watch and the
// reconcile, returning a raised read as an error, as readProxyClientsSince does,
// so both stay on their retry paths.
func (self *proxyClientNotification) readProxyTunnelClients(
	aliasHost string,
	block string,
) (proxyClients map[server.Id]*model.ProxyClient, maxChangeId int64, returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			proxyClients = nil
			maxChangeId = 0
			returnErr = fmt.Errorf("alias proxy client read raised: %v", r)
		}
	}()
	return self.getProxyTunnelClients(self.ctx, aliasHost, block)
}

// reconcile periodically reads the full set of proxy clients for the watched
// hosts and delivers it to the full sync callbacks. This heals clients that
// were dropped from an earlier delivery (e.g. a partial wg restore) and lets
// the wg server remove peers whose proxy client no longer exists. The set
// includes the alias hosts' WireGuard and OpenVPN clients, without which the
// servers would remove their peers and profiles.
func (self *proxyClientNotification) reconcile(hosts []string, block string) {
	if self.settings.ReconcileTimeout <= 0 {
		return
	}
	aliasHosts := self.watchedAliasHosts(hosts)
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.ReconcileTimeout):
		}

		syncStartTime := server.NowUtc()
		allProxyClients := map[server.Id]*model.ProxyClient{}
		ok := true
		for _, host := range hosts {
			proxyClients, _, err := self.readProxyClientsSince(host, block, 0)
			if err != nil {
				// never reconcile from partial data, since the full sync is
				// used to remove stale state
				glog.Infof("[proxy]reconcile err=%s (skipping round)\n", err)
				ok = false
				break
			}
			maps.Copy(allProxyClients, proxyClients)
		}
		if ok {
			for _, aliasHost := range aliasHosts {
				proxyClients, _, err := self.readProxyTunnelClients(aliasHost, block)
				if err != nil {
					glog.Infof("[proxy]reconcile alias %s err=%s (skipping round)\n", aliasHost, err)
					ok = false
					break
				}
				maps.Copy(allProxyClients, proxyClients)
			}
		}
		if !ok {
			continue
		}
		glog.Infof("[proxy]reconcile %d proxy clients\n", len(allProxyClients))
		self.fullSyncProxyClients(slices.Collect(maps.Values(allProxyClients)), syncStartTime)
	}
}

// Polls the (host, block) proxy client changes, woken early by the change
// channel. The subscription follows the channel's slot across cluster moves
// (server.RunRedisShardSubscription). A lost wake only delays a change until
// the next poll; a new subscription also wakes the poll, since wakes published
// before it are gone. readSince reads the changes at or after a change id, and
// at 0 the full set.
func (self *proxyClientNotification) watch(
	host string,
	block string,
	readSince func(host string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error),
) {
	monitor := connect.NewMonitor()

	go server.HandleError(func() {
		defer self.cancel()

		// at most one pending wake; the loop below coalesces a burst
		event := make(chan struct{}, 1)
		wake := func() {
			select {
			case event <- struct{}{}:
			default:
			}
		}
		channel := model.ProxyClientChannel(host, block)
		// A raise ends the wakes only; the watch still polls every
		// NotificationTimeout. Canceling the notification would end every
		// watch and the reconcile for the life of the process, since nothing
		// restarts them, and the proxy would stop adding new clients' peers.
		go server.HandleError(func() {
			server.RunRedisShardSubscription(
				self.ctx,
				channel,
				server.DefaultRedisShardSubscriptionSettings(),
				self.subscriptionSource,
				&server.RedisShardSubscriptionHandler{
					Subscribed: func(resubscribed bool) {
						wake()
					},
					Message: func(message server.RedisMessage) bool {
						if message.Channel != channel {
							return false
						}
						wake()
						return true
					},
				},
			)
		})

		for {
			select {
			case <-self.ctx.Done():
				return
			case <-event:
				// coealsce remaining events into a single event
				func() {
					rateLimit := time.After(self.settings.EventRateLimitTimeout)
					for {
						select {
						case <-self.ctx.Done():
							return
						case <-event:
						case <-rateLimit:
							return
						}
					}
				}()
				func() {
					for {
						select {
						case <-self.ctx.Done():
							return
						case <-event:
						default:
							return
						}
					}
				}()
				select {
				case <-self.ctx.Done():
					return
				default:
					glog.V(2).Infof("[proxy]notify\n")
					monitor.NotifyAll()
				}
			}
		}
	})

	nextChangeId := int64(0)
	initialSyncDone := false
	for {
		notify := monitor.NotifyChannel()
		proxyClients, maxChangeId, err := readSince(host, block, nextChangeId)
		if err != nil {
			glog.Infof("[proxy]err=%s\n", err)
		} else if 0 < len(proxyClients) {
			glog.Infof("[proxy]found %d new proxy clients (%d..%d)\n", len(proxyClients), nextChangeId, maxChangeId)
			if err := self.proxyClients(slices.Collect(maps.Values(proxyClients))); err == nil {
				nextChangeId = maxChangeId + 1
				if !initialSyncDone {
					// the first successful read AND delivery: the full set
					// since change id 0 has been applied (wg peers restored)
					initialSyncDone = true
					self.initialSyncWatchDone()
				}
			} else {
				// do not advance past a failed delivery;
				// the same range is retried on the next poll
				glog.Infof("[proxy]proxy clients callback err=%s (will retry)\n", err)
			}
		} else {
			// nothing to deliver: any change read belongs to a proxy that can
			// never be delivered (its client is deactivated, or its row is
			// removed), so the next poll starts at the newest of them instead
			// of re-reading the range
			if nextChangeId < maxChangeId {
				nextChangeId = maxChangeId
			}
			if !initialSyncDone {
				// an empty successful read IS a complete initial sync: this
				// host/block has no proxy clients to restore
				initialSyncDone = true
				self.initialSyncWatchDone()
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case <-notify:
		case <-time.After(self.settings.NotificationTimeout):
		}
	}
}

// Reads one change range for the watch and reconcile loops, which no other
// path restarts. server.Db raises a refused read, such as a pooler wait
// timeout or a database that is shutting down, instead of returning it.
// Returning the raise as an error keeps both loops on their retry path; left
// raised, it ended the loop for the life of the process.
func (self *proxyClientNotification) readProxyClientsSince(
	host string,
	block string,
	changeId int64,
) (proxyClients map[server.Id]*model.ProxyClient, maxChangeId int64, returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			proxyClients = nil
			maxChangeId = changeId
			returnErr = fmt.Errorf("proxy client change read raised: %v", r)
		}
	}()
	return self.getProxyClientsSince(self.ctx, host, block, changeId)
}

func (self *proxyClientNotification) proxyClients(proxyClients []*model.ProxyClient) (returnErr error) {
	proxyClientsCallbacks := self.proxyClientsCallbacks.Get()
	if len(proxyClientsCallbacks) == 0 {
		// the watch may win the race with callback registration at startup.
		// Failing the delivery retries it on the next poll instead of
		// consuming the change range with no listener.
		return fmt.Errorf("no proxy clients callbacks registered")
	}
	for _, proxyClientsCallback := range proxyClientsCallbacks {
		var err error
		if r := server.HandleError(func() {
			err = proxyClientsCallback(proxyClients)
		}); r != nil {
			err = errors.Join(err, fmt.Errorf("proxy clients callback panic: %v", r))
		}
		returnErr = errors.Join(returnErr, err)
	}
	return
}

func (self *proxyClientNotification) fullSyncProxyClients(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
	for _, fullSyncCallback := range self.fullSyncCallbacks.Get() {
		server.HandleError(func() {
			fullSyncCallback(proxyClients, syncStartTime)
		})
	}
}

func (self *proxyClientNotification) AddProxyClientsCallback(proxyClientsCallback ProxyClientsFunction) func() {
	callbackId := self.proxyClientsCallbacks.Add(proxyClientsCallback)
	return func() {
		self.proxyClientsCallbacks.Remove(callbackId)
	}
}

func (self *proxyClientNotification) AddProxyClientsFullSyncCallback(fullSyncCallback ProxyClientsFullSyncFunction) func() {
	callbackId := self.fullSyncCallbacks.Add(fullSyncCallback)
	return func() {
		self.fullSyncCallbacks.Remove(callbackId)
	}
}
