package controller

// Connect's readiness under sidecar.yml's acl_contract_gate. A gate that has never read which networks have a head row
// refuses every contract, the plain VPN's too, since any network might have one (sidecar.AclContractGate). A process
// with such a gate must take no traffic, so connect's start waits here for the first read before it builds its
// exchange, and one that waited in vain reports not ready: warpctl leaves the old container serving and tries again
// with a new one (router.StartupReadiness).
//
// What the gate decides is the same with this wait as without it. It is a startup check, one-shot as the others are: a
// gate that has read the heads once keeps its last snapshot, whatever fails later, and its process stays ready.
//
// The heads are network_acl_head's, which the process reads from Postgres itself, once a gate is installed: connect
// installs none without its internal gate credential (InstallConnectAuthorization). api is not waited for. While it does
// not answer, a new process refuses the networks that have a head row, whose state it cannot load, and no other, and
// waiting for it would keep the plain VPN from starting.

import (
	"context"
	"errors"
	"time"
)

// Why connect is not ready with the switch on. Each names the log line that has the cause.
var (
	ErrAclContractGateNotInstalled = errors.New("acl_contract_gate is on and no contract gate is installed, see [connect-authorization] in the log")
	ErrAclContractGateHeadsUnread  = errors.New("acl_contract_gate is on and its networks have never been read, see [acl_contract] in the log")
)

// Settings of WaitAclContractGateReady.
type AclContractGateReadySettings struct {
	// How long to wait for the first heads read: 60 s, a dozen of the gate's reads, and half of warpctl's 120 s for a
	// new container, which is to hear why this one is not ready. Non-positive asks once.
	Timeout time.Duration
	// How often to ask whether the read has come. Must be positive.
	PollInterval time.Duration
}

func DefaultAclContractGateReadySettings() *AclContractGateReadySettings {
	return &AclContractGateReadySettings{
		Timeout:      60 * time.Second,
		PollInterval: 100 * time.Millisecond,
	}
}

// Answers nil once the process's contract gate has read its heads, at once while the switch is off. Otherwise why it has
// not within the settings' timeout, or ctx's error when that ends first. settings may be nil for the defaults.
func WaitAclContractGateReady(ctx context.Context, settings *AclContractGateReadySettings) error {
	if settings == nil {
		settings = DefaultAclContractGateReadySettings()
	}
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		changed := AclContractGateChanges()
		err := aclContractGateUnready()
		if err == nil {
			return nil
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case <-changed:
		case <-time.After(settings.PollInterval):
		}
	}
}

// Why the gate that CreateContract consults now would refuse every network, nil when it would not.
func aclContractGateUnready() error {
	gate := ActiveAclContractGate()
	switch {
	case gate == nil || gate.Ready():
		return nil
	case !AclContractGateInstalled():
		return ErrAclContractGateNotInstalled
	default:
		return ErrAclContractGateHeadsUnread
	}
}
