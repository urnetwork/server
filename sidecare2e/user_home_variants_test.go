//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-9, HOME-10 and HOME-11 on the variants their headers list: Community's store on a network's own indexer and on a
// phone's or laptop's island. The older private-holder and shared-mailbox journeys run under names of their own.
package sidecare2e

import "testing"

// Sam's mail comes in through one receiver, his laptop, and his phone, paired with it or joined to the store it holds,
// reads, searches and answers it. While the laptop sleeps the phone shows what it kept and the senders try again.
func TestE2eUserHome9(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantIsland, userVariantStore)
	switch run.Variant {
	case userVariantIsland:
		runUserHome9Island(t, run)
	default:
		runUserHome9Store(t, run)
	}
}

// Sam's policy narrows a guest and narrows it again while the guest is connected, then he revokes a tablet. No server
// enforces any of it: the devices and the holder do.
func TestE2eUserHome10(t *testing.T) {
	run := newUserVariantRun(t, "HOME-10", userVariantStore, userVariantIsland)
	switch run.Variant {
	case userVariantIsland:
		runUserHome10Island(t, run)
	default:
		runUserHome10Store(t, run)
	}
}

// Sam's phone is lost with its island in the phone's own backup, and a new phone starts from the copy.
func TestE2eUserHome11(t *testing.T) {
	runUserHome11Island(t, newUserVariantRun(t, "HOME-11", userVariantIsland))
}
