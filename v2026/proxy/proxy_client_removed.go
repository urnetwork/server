package proxy

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Closes the hosted devices of a client removed through the api
// (CLIENTCLOSE.md section 5). After a removal commits, the process that removed
// the client sets its `{<clientId>}c_removed` flag and sends its removal notice
// (model.SetClientsRemoved), which reaches every proxy process. Before this, a
// removed client's device served until its 90-minute idle timeout.

var (
	clientRemovedDeviceClosesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "client_removed_device_closes_total",
		Help:      "Installed devices closed because their client was removed through the api, by what found the removal",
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
		HeldClientIds: manager.deviceClientIds,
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
	if 0 < canceledCount {
		clientRemovedDeviceClosesCounter.WithLabelValues(string(trigger)).Add(float64(canceledCount))
		if glog.V(1) {
			glog.Infof("[proxy][%s]client removed; closing %d devices (%s)\n", clientId, canceledCount, trigger)
		}
		return model.ClientRemovedClosed
	}
	if 0 < installedCount {
		return model.ClientRemovedAlreadyClosed
	}
	return model.ClientRemovedNotHeld
}
