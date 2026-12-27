// One read of the member set serves every gate, including the host adapter.
package server

import (
	"context"
	"slices"
	"testing"
	"time"
)

// Exercise the cold read, the interval boundary and failure to renew.
func TestEarlyAccessRefreshesOneSetForAllGates(t *testing.T) {
	member, other := NewId(), NewId()
	file, err := parseSidecarConfig([]byte(`sidecar:
  evs: {enabled: true, writes: false}
  gkm: {enabled: false, percent: 100}
  format2: {enabled: true}
  sockets: {enabled: true, percent: 100}
`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	reads := 0
	admitted := false
	reader := &sidecarAdmissionReader{
		settings: DefaultSidecarConfigSettings(),
		now:      func() time.Time { return now },
		load: func(context.Context) map[Id]bool {
			reads++
			if admitted {
				return map[Id]bool{member: true}
			}
			return nil
		},
	}
	if reader.get(&SidecarConfig{}, true).PreviewNetwork(member) || reads != 0 {
		t.Fatal("absent file read the membership set")
	}
	if reader.get(file, true).PreviewNetwork(member) {
		t.Fatal("unlisted member admitted")
	}
	admitted = true
	now = now.Add(time.Minute)
	for range 100 {
		cfg := reader.get(file, true)
		gate := cfg.Service(SidecarGateEvs)
		if cfg.previewNetworkIds[member] {
			t.Fatal("the membership set was copied into the file list")
		}
		if !cfg.PreviewNetwork(member) || cfg.PreviewNetwork(other) || !gate.Admits(member) || gate.Admits(other) || gate.Writes() || !cfg.Format2().Admits(member) ||
			!slices.Contains(gate.NetworkIds(), member) || cfg.Service(SidecarGateGkm).Admits(member) || !cfg.Service(SidecarGateSockets).Admits(other) {
			t.Fatal("member listing bypassed a gate or failed to reach one")
		}
	}
	if reads != 2 || file.PreviewNetwork(member) {
		t.Fatalf("%d reads or mutated file", reads)
	}
	admitted = false
	now = now.Add(time.Minute)
	if cfg := reader.get(file, true); cfg.PreviewNetwork(member) || cfg.Format2().Admits(member) || cfg.Service(SidecarGateEvs).Admits(member) || reads != 3 {
		t.Fatalf("left member still listed after %d reads", reads)
	}
}

// While the database is busy the hot reader sees only file-based access.
func TestEarlyAccessHotGateNeverWaitsForDatabase(t *testing.T) {
	file, err := parseSidecarConfig([]byte("sidecar: {evs: {enabled: true}}"))
	if err != nil {
		t.Fatal(err)
	}
	member := NewId()
	release := make(chan struct{})
	entered := make(chan struct{})
	reader := &sidecarAdmissionReader{
		settings: DefaultSidecarConfigSettings(), now: time.Now,
		load: func(context.Context) map[Id]bool {
			close(entered)
			<-release
			return map[Id]bool{member: true}
		},
	}
	if reader.get(file, false) != file {
		t.Fatal("cold set opened a gate")
	}
	<-entered
	if reader.get(file, false).PreviewNetwork(member) {
		t.Error("partial set visible")
	}
	close(release)
	if !reader.get(file, true).PreviewNetwork(member) {
		t.Fatal("completed set was unavailable")
	}
}

// A slow refresh should not flap all member gates once per minute. Changed
// operator settings take effect immediately, even while the refresh runs.
func TestEarlyAccessRefreshKeepsMembersWithoutKeepingDisabledGates(t *testing.T) {
	enabled, err := parseSidecarConfig([]byte("sidecar: {evs: {enabled: true}}"))
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := parseSidecarConfig([]byte("sidecar: {evs: {enabled: false}}"))
	if err != nil {
		t.Fatal(err)
	}
	member := NewId()
	release, entered := make(chan struct{}), make(chan struct{})
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	first := true
	reader := &sidecarAdmissionReader{
		settings: DefaultSidecarConfigSettings(), now: func() time.Time { return now },
		load: func(context.Context) map[Id]bool {
			if first {
				first = false
				return map[Id]bool{member: true}
			}
			close(entered)
			<-release
			return nil
		},
	}
	if !reader.get(enabled, true).Service(SidecarGateEvs).Admits(member) {
		t.Fatal("cold set did not load")
	}
	now = now.Add(time.Minute)
	pending := reader.get(enabled, false)
	<-entered
	if !pending.Service(SidecarGateEvs).Admits(member) {
		t.Error("existing member lost access during refresh")
	}
	if reader.get(disabled, false).Service(SidecarGateEvs).Admits(member) {
		t.Error("cached set reopened a disabled gate")
	}
	close(release)
	if reader.get(enabled, true).PreviewNetwork(member) {
		t.Error("member retained after leaving")
	}
}

// The file is read again while a refresh for its earlier read is under way: a caller that waits gets its own set, and a
// member isn't told that they are out.
func TestEarlyAccessWaitsForItsOwnFilesSet(t *testing.T) {
	parse := func() *SidecarConfig {
		file, err := parseSidecarConfig([]byte("sidecar: {evs: {enabled: true}}"))
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	member := NewId()
	release, entered := make(chan struct{}), make(chan struct{}, 2)
	reader := &sidecarAdmissionReader{
		settings: DefaultSidecarConfigSettings(), now: time.Now,
		load: func(context.Context) map[Id]bool {
			entered <- struct{}{}
			<-release
			return map[Id]bool{member: true}
		},
	}
	reader.get(parse(), false)
	<-entered
	answers := make(chan bool)
	go func() { answers <- reader.get(parse(), true).PreviewNetwork(member) }()
	select {
	case <-answers:
		t.Fatal("a caller that waits got an answer before the set was read")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if !<-answers {
		t.Fatal("a member was told that they are out")
	}
}
