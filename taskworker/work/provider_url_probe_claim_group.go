// A URL pass claims its due providers in groups.
//
// The claim is one statement with an ordered branch for each hash slot of the
// pass's shard, and most of its cost is the statement's own: planning and
// starting it costs the same for one provider as for sixteen. A full pass whose
// every ended turn claimed one successor paid that cost once a probe. It waits
// instead until a group of slots is free, or until the first of them has been
// free for MaxWait, and claims for every free slot at once.
//
// Nothing is claimed ahead: a claim never asks for more than the free slots,
// and each claimed provider starts at once. A process that stops therefore
// leaves the claims of its running turns to their expiry, as before, and no
// others.
//
// A group's empty slots are the price. A pass whose slots are all in use has
// on average half a group empty while its groups fill, so a larger group
// probes less: in a model of a full 64-slot pass, a group of 4 makes about a
// quarter of the claims for 2% fewer probes, a group of 8 an eighth for 5%
// fewer.
package work

import (
	"time"
)

type providerUrlProbeClaimGroupSettings struct {
	// One slot of a group for each this many slots of the pass. Non-positive
	// claims after every ended turn.
	PassSlotsPerGroupSlot int
	// The most slots a group waits for, whatever the pass's size. Non-positive
	// claims after every ended turn.
	MaxGroupSlots int
	// The longest a group's first free slot waits for the others. Non-positive
	// claims after every ended turn.
	MaxWait time.Duration
}

// The settings every pass uses.
func defaultProviderUrlProbeClaimGroupSettings() *providerUrlProbeClaimGroupSettings {
	return &providerUrlProbeClaimGroupSettings{
		// 4 of 64 slots; a pass of fewer than 32 claims after every ended turn
		PassSlotsPerGroupSlot: 16,
		MaxGroupSlots:         16,
		// a group of a full pass fills within a second; only a pass with few
		// or slow turns waits this long
		MaxWait: 2 * time.Second,
	}
}

// The ended turns that make a claim due before MaxWait, at least one.
func (self *providerUrlProbeClaimGroupSettings) groupSlots(passSlots int) int {
	if self.PassSlotsPerGroupSlot <= 0 || self.MaxWait <= 0 {
		return 1
	}
	return max(1, min(passSlots/self.PassSlotsPerGroupSlot, self.MaxGroupSlots))
}
