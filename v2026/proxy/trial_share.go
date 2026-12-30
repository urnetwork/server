package proxy

// The part of a process's devices that may take part in a comparison which a
// release carries. The release fixes the most it can be and the hours in which
// a device may be drawn. proxy.yml gives the part in force, a whole percentage
// under the comparison's key:
//
//	KEY: 20
//
// The config can only lower what the release allows. A greater value is the
// release's; a missing resource or key, or a value that is not a percentage, is
// none. So without its entry a comparison is off, and a mistake in the entry
// ends it.
//
// The process reads the entry again while it runs, so a config release ends a
// comparison without a restart. That must be a config release that restarts
// nothing (warpctl build --config_restart=no): any other restarts every running
// service.
//
// The hours are clock times and not durations, so that all processes begin and
// end together, one that starts again does not begin anew, and a comparison
// nobody watches any more still ends.

import (
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

type proxyTrialShareSettings struct {
	// The entry in proxy.yml, and the comparison's name in the log.
	Key string
	// The greatest percentage of the devices the config can give.
	MaxPercent int
	// Devices opened from From until just before Until may be drawn.
	From  time.Time
	Until time.Time
	// None are drawn before the process is this old: the devices a restart
	// closed open again all at once, and a process without its idle devices
	// does not compare with one that has them.
	MinProcessAge time.Duration
	// How old the entry in force may be before it is read again.
	ConfigReadInterval time.Duration
}

// Safe for concurrent use.
type proxyTrialShare struct {
	settings     *proxyTrialShareSettings
	processStart time.Time

	stateLock sync.Mutex
	// when the entry was read, zero before, and what it gave; guarded by
	// stateLock
	readTime      time.Time
	configPercent int
}

func newProxyTrialShare(settings *proxyTrialShareSettings, processStart time.Time) *proxyTrialShare {
	return &proxyTrialShare{
		settings:     settings,
		processStart: processStart,
	}
}

// The percentage of the devices opened at now that takes part.
func (self *proxyTrialShare) percent(now time.Time) int {
	if now.Before(self.settings.From) || !now.Before(self.settings.Until) ||
		now.Before(self.processStart.Add(self.settings.MinProcessAge)) {
		return 0
	}
	return self.configured(now)
}

// The config's percentage, within the release's, whatever the hour. Logs it when
// it is first read and when it changes.
func (self *proxyTrialShare) configured(now time.Time) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.readTime.IsZero() && !now.Before(self.readTime) && now.Before(self.readTime.Add(self.settings.ConfigReadInterval)) {
		return self.configPercent
	}
	percent := self.read()
	if self.readTime.IsZero() || percent != self.configPercent {
		glog.Infof(
			"[proxy]proxy.yml: %s = %d%% from %s until %s\n",
			self.settings.Key,
			percent,
			self.settings.From.UTC().Format(time.RFC3339),
			self.settings.Until.UTC().Format(time.RFC3339),
		)
	}
	self.readTime = now
	self.configPercent = percent
	return percent
}

func (self *proxyTrialShare) read() int {
	key := self.settings.Key
	resource, err := server.Config.SimpleResource("proxy.yml")
	if err != nil {
		// an absent resource is none; an unreadable one is reported
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[proxy]proxy.yml is unreadable; %s is off\n", key)
		}
		return 0
	}
	values, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[proxy]proxy.yml does not parse; %s is off\n", key)
		return 0
	}
	value, ok := values[key]
	if !ok {
		return 0
	}
	percent, ok := value.(int)
	if !ok || percent < 0 || 100 < percent {
		glog.Errorf("[proxy]proxy.yml: %s must be an integer from 0 to 100, not %v (%T); it is off\n", key, value, value)
		return 0
	}
	return min(percent, self.settings.MaxPercent)
}
