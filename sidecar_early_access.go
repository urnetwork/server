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
	// the read of sidecar.yml that the set is for
	file *SidecarConfig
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
	refresh := self.refresh(file, now)
	// a refresh under way may be an earlier file's, whose set doesn't stand for this one: the next is this file's
	for wait && refresh.file != file && self.fresh(file, now) == nil {
		<-refresh.done
		refresh = self.refresh(file, now)
	}
	if wait {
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

// The refresh under way, or a new one for file where none is.
func (self *sidecarAdmissionReader) refresh(file *SidecarConfig, now time.Time) *sidecarAdmissionRefresh {
	refresh := self.refreshing.Load()
	for refresh == nil {
		candidate := &sidecarAdmissionRefresh{file: file, done: make(chan struct{})}
		if !self.refreshing.CompareAndSwap(nil, candidate) {
			refresh = self.refreshing.Load()
			continue
		}
		go self.read(candidate, now)
		return candidate
	}
	return refresh
}

// Reads the set for refresh's file, and ends the refresh.
func (self *sidecarAdmissionReader) read(refresh *sidecarAdmissionRefresh, now time.Time) {
	defer close(refresh.done)
	defer self.refreshing.Store(nil)
	if self.fresh(refresh.file, now) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), self.settings.AdmissionTimeout)
	defer cancel()
	var members map[Id]bool
	HandleError(func() { members = self.load(ctx) })
	config := refresh.file.withAdmissions(members)
	self.latest.Store(&sidecarAdmissionRead{file: refresh.file, config: config, members: members, expires: now.Add(self.settings.RereadInterval)})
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
