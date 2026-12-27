package model

import (
	"sync/atomic"

	"github.com/urnetwork/server"
)

// The preview gate (D-TRUST-3, D-PHASE-3, §7.4's preview row): until stage 2 is
// live in an environment, POST /network/enroll and POST /network/auth-client
// refuse strict_exp: true outside config/<env>/sidecar.yml's preview_networks.
// Stage 2 removes it (TEAM-M3-01): once SidecarStage2Live, every network may
// hold sidecar clients.
//
// Stage 2 is live in a binary built with the sidecar_stage2 tag
// (sidecar_stage2_on.go), which waits for D-SDK-11's desktop app and extension
// releases; every other binary keeps stage 1's routes and this gate
// (sidecar_stage2_off.go). The switch is question team-m1-07-stage2-switch.
// It waits for sidecar.yml's full_sign_ins_since too: without that time no old
// sign-in is known to be limited, and any of them could set up a device
// (session/limited_sign_in.go).

// The refusal's text. A client tells the refusal apart by its code, not_preview,
// never by this text: enroll's 403 and auth-client's error object both carry it
// (owner decision 326).
const SidecarPreviewRefusedMessage = "This network cannot hold sidecar clients yet."

// Whether the network may hold strict_exp clients now: only one sidecar.yml's
// preview_networks lists. An absent file lists none, and a file that cannot be
// read on a process's first read lists none either, so both refuse; a later
// failed read keeps the last good list (server/sidecar_config.go).
func SidecarPreviewAllowed(networkId server.Id) bool {
	return sidecarPreviewAllowed(networkId, nil)
}

// Uses the supplied snapshot when a caller also checks its service gates.
func sidecarPreviewAllowed(networkId server.Id, config *server.SidecarConfig) bool {
	if SidecarStage2Live() {
		return true
	}
	if config == nil {
		config = server.CurrentSidecarConfig()
	}
	return config.PreviewNetwork(networkId)
}

// A test's stage 2 state in place of the build's, nil for the build's.
var sidecarStage2Override atomic.Pointer[bool]

// Whether §7.4's stage 2 is live in this binary: enrollment is open to every
// network. It takes the build's tag and a full_sign_ins_since that has passed.
// The six moved routes refuse every client token whatever its state, since
// AUTHZ1.md's step 1 (2026-12-12).
func SidecarStage2Live() bool {
	if override := sidecarStage2Override.Load(); override != nil {
		return *override
	}
	if !sidecarStage2Build {
		return false
	}
	_, sinceSet := server.CurrentSidecarConfig().FullSignInsSince(server.NowUtc())
	return sinceSet
}

// Sets stage 2's state for a test until the returned restore.
func Testing_SetSidecarStage2Live(live bool) func() {
	previous := sidecarStage2Override.Swap(&live)
	return func() {
		sidecarStage2Override.Store(previous)
	}
}
