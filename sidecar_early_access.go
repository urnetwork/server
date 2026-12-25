// Each process reads all admitted networks once per gate interval. A caller
// may already hold a database connection when it asks for the current gates.
// Refresh independently and let hot callers read immutable snapshots.
package server

import (
	"context"
	"maps"
	"sync/atomic"
	"time"
)

// One read combines the unchanged file with the current admitted set. Expiry
// sheds that set even if a later database read fails.
type sidecarAdmissionRead struct {
	file    *SidecarConfig
	config  *SidecarConfig
	members map[Id]bool
	expires time.Time
}

// A refresh has one owner. Availability may wait for that owner to finish.
type sidecarAdmissionRefresh struct {
	done chan struct{}
}

// The process owns one reader, installed by the model at initialization.
type sidecarAdmissionReader struct {
	settings   *SidecarConfigSettings
	load       func(context.Context) map[Id]bool
	now        func() time.Time
	latest     atomic.Pointer[sidecarAdmissionRead]
	refreshing atomic.Pointer[sidecarAdmissionRefresh]
}

// Nil in a binary that does not use the account model.
var sidecarAdmissions *sidecarAdmissionReader

// Register the database read once at process initialization. The server root
// cannot depend on its model package.
func RegisterSidecarAdmissions(load func(context.Context) map[Id]bool) {
	if sidecarAdmissions != nil {
		panic("sidecar admissions already registered")
	}
	sidecarAdmissions = &sidecarAdmissionReader{settings: DefaultSidecarConfigSettings(), load: load, now: time.Now}
}

// The read that still stands for file at now, nil for none. A method and no
// closure: every contract asks, and a closure that the refresh keeps too would
// be allocated on each call.
func (self *sidecarAdmissionReader) fresh(file *SidecarConfig, now time.Time) *SidecarConfig {
	if read := self.latest.Load(); read != nil && read.file == file && now.Before(read.expires) {
		return read.config
	}
	return nil
}

// The gate snapshot. A hot path passes wait=false and never waits for a
// connection. A failed or missing first file read opens nothing.
func (self *sidecarAdmissionReader) get(file *SidecarConfig, wait bool) *SidecarConfig {
	if self == nil || !file.parsed {
		return file
	}
	now := self.now()
	if config := self.fresh(file, now); config != nil {
		return config
	}
	refresh := self.refreshing.Load()
	if refresh == nil {
		candidate := &sidecarAdmissionRefresh{done: make(chan struct{})}
		if self.refreshing.CompareAndSwap(nil, candidate) {
			refresh = candidate
			go func() {
				defer close(refresh.done)
				defer self.refreshing.Store(nil)
				if self.fresh(file, now) != nil {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), self.settings.AdmissionTimeout)
				defer cancel()
				var members map[Id]bool
				HandleError(func() { members = self.load(ctx) })
				config := file.withAdmissions(members)
				self.latest.Store(&sidecarAdmissionRead{file: file, config: config, members: members, expires: now.Add(self.settings.RereadInterval)})
			}()
		} else {
			refresh = self.refreshing.Load()
		}
	}
	if wait && refresh != nil {
		<-refresh.done
	}
	if config := self.fresh(file, now); config != nil {
		return config
	}
	// A hot caller must not briefly revoke the entire beta on every
	// refresh. Overlay only the old member set on the current file. Never
	// retain it after a failed refresh or beyond its bounded read window.
	if !wait {
		if read := self.latest.Load(); read != nil && now.Before(read.expires.Add(self.settings.AdmissionTimeout)) {
			if read.file == file {
				return read.config
			}
			return file.withAdmissions(read.members)
		}
	}
	return file
}

// Only listing changes. Enabled, writes, percent and every switch stay as
// the operator set them. The host adapter also gets the enlarged network list.
func (self *SidecarConfig) withAdmissions(members map[Id]bool) *SidecarConfig {
	if !self.parsed || len(members) == 0 {
		return self
	}
	config := *self
	config.admittedNetworkIds = members
	adapt := func(gate *SidecarServiceGate) *SidecarServiceGate {
		if !gate.Enabled() {
			return gate
		}
		copyGate := *gate
		copyGate.admitted = members
		return &copyGate
	}
	config.serviceGates = maps.Clone(self.serviceGates)
	for name, gate := range self.serviceGates {
		config.serviceGates[name] = adapt(gate)
	}
	if self.format2 != nil {
		format := *self.format2
		format.gate = adapt(format.gate)
		config.format2 = &format
	}
	return &config
}

// The pre-enrollment read holds no database connection and may wait for a
// cold set. Other gate users get the latest snapshot without waiting.
func CurrentSidecarRollout() *SidecarConfig {
	return sidecarAdmissions.get(defaultSidecarConfigReader.get(), true)
}
