package proxy

import (
	"context"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Closes the hosted devices of a client removed through the api
// (CLIENTCLOSE.md section 5). After a removal commits, the process that removed
// the client sets its `{<clientId>}c_removed` flag and sends its removal notice
// on the client's bucket channel, which reaches every proxy process. A hosted
// proxy's retirement of its own window client, which no proxy holds as a
// device, goes to connect alone (model.WithClientRemovedOwnRetirement). Before
// this, a removed client's device served until its 90-minute idle timeout.

var (
	clientRemovedDeviceClosesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "client_removed_device_closes_total",
		Help:      "Installed devices closed because their client was removed through the api, by what found the removal",
	}, []string{"trigger"})
	clientRemovedHolderEndsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "client_removed_openvpn_session_ends_total",
		Help:      "OpenVPN sessions ended because their proxy's client was removed through the api, by what found the removal",
	}, []string{"trigger"})
	clientRemovedReadFailuresCounter = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "client_removed_read_failures_total",
		Help:      "Removed flag reads of newly installed devices that failed; their devices wait for the next subscription or their idle timeout",
	})
)

func init() {
	prometheus.MustRegister(
		clientRemovedDeviceClosesCounter,
		clientRemovedHolderEndsCounter,
		clientRemovedReadFailuresCounter,
	)
}

func DefaultClientRemovedSettings() *ClientRemovedSettings {
	return &ClientRemovedSettings{
		CheckTimeout: 5 * time.Second,
		Notices:      model.DefaultClientRemovedNoticeSettings(),
	}
}

type ClientRemovedSettings struct {
	// bounds the removed flag read of a newly installed device
	CheckTimeout time.Duration
	// the subscriptions to the removal notices
	Notices *model.ClientRemovedNoticeSettings

	// The flag read. Nil uses Redis; tests replace it.
	isClientRemoved func(ctx context.Context, clientId server.Id) bool
}

// One per device manager. It holds the subscriptions to every client's removal
// notices (model.ClientRemovedNotices), and cancels the installed devices of a
// removed client, as an idle device is canceled; each device's own worker then
// uninstalls and closes it. A device is canceled once, however many reports of
// the removal come.
//
// Every (re)established subscription checks the flags of the installed
// devices' clients: what was published while unsubscribed is gone, and a device
// has no other prompt backstop.
type clientRemovedSubscriber struct {
	manager         *ProxyDeviceManager
	settings        *ClientRemovedSettings
	isClientRemoved func(ctx context.Context, clientId server.Id) bool
	notices         *model.ClientRemovedNotices
}

func newClientRemovedSubscriber(
	ctx context.Context,
	manager *ProxyDeviceManager,
	settings *ClientRemovedSettings,
) *clientRemovedSubscriber {
	subscriber := &clientRemovedSubscriber{
		manager:         manager,
		settings:        settings,
		isClientRemoved: settings.isClientRemoved,
	}
	if subscriber.isClientRemoved == nil {
		subscriber.isClientRemoved = model.IsClientRemoved
	}
	subscriber.notices = model.NewClientRemovedNotices(ctx, settings.Notices, &model.ClientRemovedNoticeHandler{
		Removed:       subscriber.cancelClientDevices,
		HeldClientIds: manager.clientRemovedHeldClientIds,
	})
	return subscriber
}

// Closed when the subscriptions have ended, after the context.
func (self *clientRemovedSubscriber) Done() <-chan struct{} {
	return self.notices.Done()
}

// A device's install found its client removed.
const clientRemovedTriggerInstall model.ClientRemovedTrigger = "install"

// Reads the removed flag of a device's client once the device is installed.
// A dial whose session was minted before the removal committed can install
// its device after the removal's notice found nothing to cancel. Installed
// first, the device is canceled by any later notice, and this read finds an
// earlier removal, whose flag was set before its notice.
func (self *clientRemovedSubscriber) checkInstalledDevice(pd *ProxyDevice) {
	if removed, _ := self.readClientRemoved(pd.ctx, pd.clientId); removed {
		self.cancelClientDevices(pd.clientId, clientRemovedTriggerInstall)
	}
}

// One flag read, bounded by CheckTimeout. A failed read counts as not
// removed: the next (re)subscribe reads the flag again, and the idle timeout
// remains.
func (self *clientRemovedSubscriber) readClientRemoved(ctx context.Context, clientId server.Id) (removed bool, ok bool) {
	readCtx, readCancel := context.WithTimeout(ctx, self.settings.CheckTimeout)
	defer readCancel()
	defer func() {
		if r := recover(); r != nil {
			if ctx.Err() == nil {
				clientRemovedReadFailuresCounter.Inc()
				if glog.V(1) {
					glog.Infof("[proxy][%s]client removed read err=%v\n", clientId, r)
				}
			}
			removed = false
			ok = false
		}
	}()
	return self.isClientRemoved(readCtx, clientId), true
}

// Cancels the client's installed devices that no report of its removal has
// canceled yet, and returns what it found. Removals are client driven: counted,
// and logged only at V(1).
func (self *clientRemovedSubscriber) cancelClientDevices(clientId server.Id, trigger model.ClientRemovedTrigger) model.ClientRemovedOutcome {
	canceledCount, installedCount := self.manager.cancelClientDevices(clientId)
	endedCount := self.manager.endClientRemovedHolders(clientId)
	if 0 < endedCount {
		clientRemovedHolderEndsCounter.WithLabelValues(string(trigger)).Add(float64(endedCount))
	}
	if 0 < canceledCount {
		clientRemovedDeviceClosesCounter.WithLabelValues(string(trigger)).Add(float64(canceledCount))
		if glog.V(1) {
			glog.Infof("[proxy][%s]client removed; closing %d devices (%s)\n", clientId, canceledCount, trigger)
		}
		return model.ClientRemovedClosed
	}
	if 0 < endedCount {
		return model.ClientRemovedClosed
	}
	if 0 < installedCount {
		return model.ClientRemovedAlreadyClosed
	}
	return model.ClientRemovedNotHeld
}

// Another holder of what a client's removal ends, beside the installed
// devices: the OpenVPN bridge, whose sessions of a proxy outlive its device
// (an idle device closes while its client stays connected) and which, unlike
// a device, can tell the client to stop.
type clientRemovedHolder interface {
	// Ends what it holds of the client. Returns how many it ended.
	endRemovedClient(clientId server.Id) int
	// The clients it holds something of, whose removed flags a check reads.
	removedHeldClientIds() []server.Id
}

// Adds a holder. Returns its removal.
func (self *ProxyDeviceManager) addClientRemovedHolder(holder clientRemovedHolder) func() {
	self.clientRemovedHoldersLock.Lock()
	defer self.clientRemovedHoldersLock.Unlock()
	self.clientRemovedHolders = append(self.clientRemovedHolders, holder)
	return func() {
		self.clientRemovedHoldersLock.Lock()
		defer self.clientRemovedHoldersLock.Unlock()
		self.clientRemovedHolders = slices.DeleteFunc(self.clientRemovedHolders, func(h clientRemovedHolder) bool {
			return h == holder
		})
	}
}

func (self *ProxyDeviceManager) clientRemovedHolderList() []clientRemovedHolder {
	self.clientRemovedHoldersLock.Lock()
	defer self.clientRemovedHoldersLock.Unlock()
	return slices.Clone(self.clientRemovedHolders)
}

func (self *ProxyDeviceManager) endClientRemovedHolders(clientId server.Id) int {
	endedCount := 0
	for _, holder := range self.clientRemovedHolderList() {
		endedCount += holder.endRemovedClient(clientId)
	}
	return endedCount
}

// The clients with installed devices, and those the holders hold.
func (self *ProxyDeviceManager) clientRemovedHeldClientIds() []server.Id {
	clientIds := self.deviceClientIds()
	holders := self.clientRemovedHolderList()
	if len(holders) == 0 {
		return clientIds
	}
	held := map[server.Id]bool{}
	for _, clientId := range clientIds {
		held[clientId] = true
	}
	for _, holder := range holders {
		for _, clientId := range holder.removedHeldClientIds() {
			if !held[clientId] {
				held[clientId] = true
				clientIds = append(clientIds, clientId)
			}
		}
	}
	return clientIds
}
