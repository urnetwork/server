// §19.11's format2 modes at the evs block (EVS2-M10-05; §11.13's gates row, D-OPS-10; owner decision 1585): whether the
// purge and the drops delete or only observe. The engine reads them through ServiceHost.Gates, which
// sidecarhost.NewServiceHost builds on server's reader of config/<env>/sidecar.yml and renews every 60 s. This file adds
// no reader of its own, so the block and every other process answer one file by one rule: `purge` and `drop` read
// observe unless exactly `on`, an absent or unparsable file among them, so every failure keeps content. The format itself
// has no gate: every repo is format 2.
//
// A job in this process that deletes for format 2 (EVSB-M10-01's purge, EVSB-M10-03's drops) asks the same modes
// through Host.Format2Gate, never a copy of the file.

package evshost

import (
	"github.com/urnetwork/sidecar/evsservice"
)

// The modes the block's purge and drops run in, read per call from the host's gates.
func (self *Host) Format2Gate() evsservice.Format2Gate {
	return self.engine.Format2Gate()
}
