package evshost

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
)

// The block's format2 modes over server's reader of sidecar.yml, as sidecarhost builds a block's gates: each file is a
// process's first read. A mode deletes only when it is exactly `on`; an absent file, an absent line and a file that does
// not parse observe, and a rollout's old keys say nothing.
func TestHostFormat2GateReadsServersSidecarYml(t *testing.T) {
	for _, c := range []struct {
		name  string
		file  string
		purge sidecar.Format2Mode
		drop  sidecar.Format2Mode
	}{
		{name: "no file", file: "", purge: sidecar.Format2Observe, drop: sidecar.Format2Observe},
		{name: "no format2 line", file: "sidecar:\n  evs: {enabled: true, percent: 100, blocks: 1}\n", purge: sidecar.Format2Observe, drop: sidecar.Format2Observe},
		{name: "a file that does not parse", file: "sidecar:\n  format2: {purge: on, drop: on\n", purge: sidecar.Format2Observe, drop: sidecar.Format2Observe},
		{name: "the released file", file: "sidecar:\n  format2: {purge: on, drop: on}\n", purge: sidecar.Format2On, drop: sidecar.Format2On},
		{name: "a rollout's keys, disabled", file: "sidecar:\n  format2: {enabled: false, networks: [], percent: 0, purge: on, drop: on}\n", purge: sidecar.Format2On, drop: sidecar.Format2On},
		{name: "purge on", file: "sidecar:\n  format2: {purge: on}\n", purge: sidecar.Format2On, drop: sidecar.Format2Observe},
		{name: "drop on", file: "sidecar:\n  format2: {drop: \"on\"}\n", purge: sidecar.Format2Observe, drop: sidecar.Format2On},
		{name: "modes that are not on", file: "sidecar:\n  format2: {purge: \"On\", drop: delete}\n", purge: sidecar.Format2Observe, drop: sidecar.Format2Observe},
	} {
		pop := server.Testing_PushSidecarConfig(c.file)
		evsHost := newHostTestHost(t, func(host *sidecar.ServiceHost, deps *HostDeps) {
			host.Gates = sidecarhost.NewGates(t.Context(), nil)
		})
		gate := evsHost.Format2Gate()
		if gate.PurgeMode() != c.purge || gate.DropMode() != c.drop {
			t.Errorf("%s: purge %s drop %s, want %s and %s", c.name, gate.PurgeMode(), gate.DropMode(), c.purge, c.drop)
		}
		pop()
	}
}

// A host given no gates deletes nothing, and says so: its purge is missing, so the block is not ready.
func TestHostFormat2GateWithoutGatesIsClosed(t *testing.T) {
	evsHost := newHostTestHost(t, func(host *sidecar.ServiceHost, deps *HostDeps) {
		host.Gates = nil
	})
	gate := evsHost.Format2Gate()
	if gate.PurgeMode() != sidecar.Format2Observe || gate.DropMode() != sidecar.Format2Observe {
		t.Fatal("a host with no gates deletes")
	}
	if missing := evsHost.Missing(); evsHost.Purger() != nil || len(missing) != 1 || !strings.Contains(missing[0], "gates") {
		t.Fatalf("a host with no gates is missing %v", missing)
	}
}
