package work

// The uptime probe's way back (connect/EXTENDER.md C3,
// model/network_extender_recovery_model.go).
//
// An address the probes deactivated is probed again, in the same passes and
// with the same dial, for ExtenderProbeSettings.RecoveryWindow after it last
// worked, and is restored the first time it answers: an active address again,
// and a revoked extender active again with a record queued that supersedes its
// revocation. Released activators re-activate on their own only on their daily
// tick, a restart or a network change, or when gossip brings them their own
// revocation, so without this an extender revoked by a passing fault stayed
// out of every directory for up to a day.
//
// The probe for the return is cheap and backs off: every pass while the
// address last worked within RecoveryEveryPassWindow, which covers the faults
// that pass within minutes, then once a wait after its last probe. Its
// failures change nothing but that schedule, and they never count toward the
// pass's verdict, which is about the addresses that are active. Probes for a
// return run after the active addresses, so a pass that runs short spends its
// time on those.
//
// The wait is RecoveryInterval, moved either way by up to RecoveryJitter with
// an offset hashed from the address and its last probe. Without the offset an
// address came due exactly an interval after the pass that last probed it, so
// the addresses one pass probed came due together in every pass after, and
// nothing set them apart again: a pass that probed more than its share -- the
// first after a restart, which probes every address that came due while the
// prober was down, or one after a long gap -- kept that share for as long as
// its addresses stayed dead. On 2026-12-13 the taskworker restarts gathered
// the addresses on webrtc alone into one pass in four, which then carried
// about 6.7 thousand webrtc probes of the 8,192 its probe window holds. With
// the offset, the addresses of one pass come due over the passes of twice
// RecoveryJitter, and each probe draws a new offset.
//
// An address accepted on webrtc alone also backs off for as long as it stays
// dead (WebRtcRecoveryMaxInterval): a failed webrtc probe holds its worker
// for the whole address budget, and the long-dead were most of a big pass's
// webrtc probes for a return. Past the every-pass window its wait is the time
// its back-off has run at its last probe, at least RecoveryInterval, so each
// failed probe for its return doubles it, up to the cap. A probe that answers
// restores it, and should it be deactivated again its back-off starts over
// from the probe that answered, its new last work. Other addresses keep the
// interval (owner, 2026-12-14): they are probed on the fixed pool, where a
// dial to a closed tcp port fails at once.
//
// The removal is untouched. An extender that is dead or unreachable fails its
// six probes and is revoked half an hour after it stopped answering, as
// before, and an extender that never answers again is never restored.

import (
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// Whether a pass at now probes the address for its return. Pure.
func (self *ExtenderProbeSettings) recoveryDue(target *model.NetworkExtenderRecoveryProbeTarget, now time.Time) bool {
	sinceWork := now.Sub(target.LastWorkTime)
	if self.RecoveryWindow <= sinceWork {
		return false
	}
	if sinceWork < self.RecoveryEveryPassWindow || target.LastProbeTime == nil {
		return true
	}
	return self.recoveryWait(target) <= now.Sub(*target.LastProbeTime)
}

// The wait from the last probe of an address with one to its next probe for
// its return, past the every-pass window: RecoveryInterval, or for an address
// accepted on webrtc alone the time its back-off has run at its last probe,
// between RecoveryInterval and WebRtcRecoveryMaxInterval less the jitter;
// then moved by the address's offset. Pure.
func (self *ExtenderProbeSettings) recoveryWait(target *model.NetworkExtenderRecoveryProbeTarget) time.Duration {
	if self.RecoveryInterval <= 0 {
		return 0
	}
	jitter := max(0, min(self.RecoveryJitter, self.RecoveryInterval))
	wait := self.RecoveryInterval
	// as the activation's cap and the webrtc pool count it
	if model.ExtenderAddressWebRtcOnly(target.Carriers) {
		// the back-off starts where the every-pass window ends
		backedOff := target.LastProbeTime.Sub(target.LastWorkTime.Add(self.RecoveryEveryPassWindow))
		maxWait := max(wait, self.WebRtcRecoveryMaxInterval-jitter)
		wait = min(max(wait, backedOff), maxWait)
	}
	return wait + extenderProbeRecoveryOffset(target, jitter)
}

// An offset in [-jitter, jitter) hashed from the address and its last probe.
// It is the same in every pass until the address is probed again, whichever
// taskworker runs the pass, and a new one after. Hashed rather than drawn so
// the passes of every taskworker decide alike; it is no secret, since an
// address that answers is probed every pass from then on. Pure.
func extenderProbeRecoveryOffset(target *model.NetworkExtenderRecoveryProbeTarget, jitter time.Duration) time.Duration {
	if jitter <= 0 || target.LastProbeTime == nil {
		return 0
	}
	hashInput := make([]byte, 0, 16+1+8)
	hashInput = append(hashInput, target.ExtenderId.Bytes()...)
	hashInput = append(hashInput, byte(target.IpVersion))
	// microseconds, as the column keeps it
	hashInput = binary.BigEndian.AppendUint64(hashInput, uint64(target.LastProbeTime.UnixMicro()))
	sum := sha256.Sum256(hashInput)
	return time.Duration(binary.BigEndian.Uint64(sum[:8])%uint64(2*jitter)) - jitter
}

// The addresses a pass at now probes for their return, in the order given.
func (self *ExtenderProbeSettings) dueRecoveryTargets(
	targets []*model.NetworkExtenderRecoveryProbeTarget,
	now time.Time,
) []*model.NetworkExtenderRecoveryProbeTarget {
	due := []*model.NetworkExtenderRecoveryProbeTarget{}
	for _, target := range targets {
		if self.recoveryDue(target, now) {
			due = append(due, target)
		}
	}
	return due
}
