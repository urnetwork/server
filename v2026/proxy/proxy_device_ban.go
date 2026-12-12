package proxy

// A hosted proxy that sends to SMTP's port 25 bans its network (owner
// 2026-12-08: "Auto-ban on any attempt"). The device's multi client blocks the
// packet and reports the first one, with nothing of it (connect
// NeverLocalSmtpAttempt, sdk HostedSmtpAttempt). The manager then records the
// ban of the network that holds the proxy's client (model.BanNetworkOfClient):
// the record is the network, the reason and the time; the network's hosted
// proxies are removed on every host; and every credential the network asks
// for after it is refused, so it signs in to nothing and no proxy host builds
// a device for it. Nothing of the packet is stored, logged or counted, and no
// id is logged.
//
// The report runs on the device's send path, so it only queues the client: one
// worker records the bans, off the packet path. A client is queued once per
// process, however many of its devices and windows report, and the database
// keeps one ban per network in any case.

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

type proxyDeviceBans struct {
	ctx      context.Context
	tryCount int
	retry    time.Duration
	// records one ban; model.BanNetworkOfClient by default
	ban func(ctx context.Context, clientId server.Id)
	// Tests observe each client the worker finished, recorded or not. Set
	// before the first report; nil is a production no-op.
	afterRecordForTest func(clientId server.Id, recorded bool)

	stateLock sync.Mutex
	// clients reported and not yet recorded, oldest first
	pending []server.Id
	// every client ever queued, so each is queued once
	queued map[server.Id]bool

	wake chan struct{}
	done chan struct{}
}

// Starts the worker, which ends with ctx.
func newProxyDeviceBans(ctx context.Context, settings *ProxyDeviceManagerSettings) *proxyDeviceBans {
	bans := &proxyDeviceBans{
		ctx:      ctx,
		tryCount: max(1, settings.NetworkBanTryCount),
		retry:    settings.NetworkBanRetryTimeout,
		ban: func(ctx context.Context, clientId server.Id) {
			model.BanNetworkOfClient(ctx, clientId, model.NetworkBanReasonHostedProxySmtp)
		},
		queued: map[server.Id]bool{},
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go server.HandleError(bans.run)
	return bans
}

// Queues the ban of the client's network. Never blocks: it runs on the
// reporting device's send path.
func (self *proxyDeviceBans) report(clientId server.Id) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.queued[clientId] {
			return
		}
		self.queued[clientId] = true
		self.pending = append(self.pending, clientId)
	}()
	select {
	case self.wake <- struct{}{}:
	default:
	}
}

func (self *proxyDeviceBans) next() (clientId server.Id, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.pending) == 0 {
		return
	}
	clientId = self.pending[0]
	self.pending = self.pending[1:]
	return clientId, true
}

func (self *proxyDeviceBans) run() {
	defer close(self.done)
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.wake:
		}
		for {
			clientId, ok := self.next()
			if !ok {
				break
			}
			recorded := self.record(clientId)
			if self.afterRecordForTest != nil {
				self.afterRecordForTest(clientId, recorded)
			}
		}
	}
}

// Records one ban, trying a failed write again up to the try count. Returns
// whether it was recorded.
func (self *proxyDeviceBans) record(clientId server.Id) bool {
	for try := 1; ; try += 1 {
		failed := server.HandleError(func() {
			self.ban(self.ctx, clientId)
		}) != nil
		if !failed {
			return true
		}
		if self.tryCount <= try {
			// no id. The client can be queued again: a later report of the
			// network, from any of its devices, records the ban
			glog.Errorf("[proxy]a network ban was not recorded after %d tries\n", try)
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				delete(self.queued, clientId)
			}()
			return false
		}
		select {
		case <-self.ctx.Done():
			return false
		case <-time.After(self.retry):
		}
	}
}
