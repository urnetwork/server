package proxy

// A hosted proxy that sends to SMTP's port 25 warns its network first, and
// bans it on a repeat (owner 2026-12-20: "Warn first, ban on repeat"; before,
// 2026-12-08: "Auto-ban on any attempt"). The device's multi client blocks
// every such packet, and reports the first one, then the first after each
// interval, with nothing of it (connect NeverLocalSmtpAttempt and
// NeverLocalSmtpAttemptInterval, sdk HostedSmtpAttempt). The manager then
// records the attempt for the network that holds the proxy's client
// (model.RecordNetworkSmtpAttemptOfClient): a first attempt warns the network
// (a warning record and its email; the network keeps working); a repeat in
// the warning's fix window changes nothing; a repeat after it, while the
// warning lasts, bans the network as before (its hosted proxies removed on
// every host, and every credential it asks for after it refused); and an
// attempt after the warning ended warns again. Nothing of the packet is
// stored, logged or counted, and no id is logged.
//
// The report runs on the device's send path, so it only queues the client: one
// worker records the attempts, off the packet path. A client is queued once
// while it waits, however many of its devices and windows report, and not at
// all while its last record says a report changes nothing: until its
// network's fix window ends, and ever again once its network is banned or no
// network holds it. The database keeps one warning and one ban per network in
// any case.

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A quiet time that never ends: a client of a banned network, or one no
// network holds.
var proxyDeviceBansForever = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

type proxyDeviceBans struct {
	ctx      context.Context
	tryCount int
	retry    time.Duration
	// records one attempt of the client at now, and returns until when later
	// reports of the client change nothing (quiet);
	// recordProxyDeviceSmtpAttempt by default
	recordAttempt func(ctx context.Context, clientId server.Id, now time.Time) (quietUntil time.Time)
	// the worker's clock; server.NowUtc by default
	now func() time.Time
	// Tests observe each client the worker finished, recorded or not. Set
	// before the first report; nil is a production no-op.
	afterRecordForTest func(clientId server.Id, recorded bool)

	stateLock sync.Mutex
	// clients reported and not yet recorded, oldest first
	pending []server.Id
	// the clients in pending, or being recorded
	queued map[server.Id]bool
	// clients whose reports change nothing until the time
	quietUntil map[server.Id]time.Time

	wake chan struct{}
	done chan struct{}
}

// Starts the worker, which ends with ctx.
func newProxyDeviceBans(ctx context.Context, settings *ProxyDeviceManagerSettings) *proxyDeviceBans {
	warningSettings := settings.NetworkBanWarning
	if warningSettings == nil {
		warningSettings = model.DefaultNetworkBanWarningSettings()
	}
	bans := &proxyDeviceBans{
		ctx:      ctx,
		tryCount: max(1, settings.NetworkBanTryCount),
		retry:    settings.NetworkBanRetryTimeout,
		recordAttempt: func(ctx context.Context, clientId server.Id, now time.Time) time.Time {
			return recordProxyDeviceSmtpAttempt(ctx, clientId, now, warningSettings)
		},
		now:        server.NowUtc,
		queued:     map[server.Id]bool{},
		quietUntil: map[server.Id]time.Time{},
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	go server.HandleError(bans.run)
	return bans
}

// Records the attempt for the client's network, and returns until when the
// client's later reports change nothing: the end of the warning's fix window
// for a warned network, and forever for a banned network or a client no
// network holds.
func recordProxyDeviceSmtpAttempt(
	ctx context.Context,
	clientId server.Id,
	now time.Time,
	settings *model.NetworkBanWarningSettings,
) time.Time {
	_, attempt, found := model.RecordNetworkSmtpAttemptOfClient(ctx, clientId, now, settings)
	if !found {
		return proxyDeviceBansForever
	}
	switch attempt.Outcome {
	case model.NetworkSmtpAttemptWarned, model.NetworkSmtpAttemptFixWindow:
		return attempt.Warning.RepeatBanStartTime
	default:
		return proxyDeviceBansForever
	}
}

// Queues the attempt of the client's network. Never blocks: it runs on the
// reporting device's send path.
func (self *proxyDeviceBans) report(clientId server.Id) {
	now := self.now()
	queued := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.queued[clientId] {
			return false
		}
		if quietUntil, ok := self.quietUntil[clientId]; ok {
			if now.Before(quietUntil) {
				return false
			}
			delete(self.quietUntil, clientId)
		}
		self.queued[clientId] = true
		self.pending = append(self.pending, clientId)
		return true
	}()
	if !queued {
		return
	}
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

// Records one attempt, trying a failed write again up to the try count.
// Returns whether it was recorded. Either way the client can be queued again:
// after its quiet time once recorded, and at once after the last failed try.
func (self *proxyDeviceBans) record(clientId server.Id) bool {
	for try := 1; ; try += 1 {
		var quietUntil time.Time
		failed := server.HandleError(func() {
			quietUntil = self.recordAttempt(self.ctx, clientId, self.now())
		}) != nil
		if !failed {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				delete(self.queued, clientId)
				self.quietUntil[clientId] = quietUntil
			}()
			return true
		}
		if self.tryCount <= try {
			// no id. A later report of the network, from any of its devices,
			// records the attempt
			glog.Errorf("[proxy]a network smtp attempt was not recorded after %d tries\n", try)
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
