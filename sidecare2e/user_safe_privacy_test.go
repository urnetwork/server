//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// What every server of the world keeps and logs, scanned for what Dana and her agents read and wrote.
type safePrivacy struct {
	world         *World
	capture       *sidecartest.PrivacyCapture
	authorization *sidecartest.PrivacyCapture
}

// Watches evs's requests and the world's stores for canaries, each a text no server of ours may see.
func watchSafePrivacy(t testing.TB, world *World, canaries ...string) *safePrivacy {
	t.Helper()
	privacy := &safePrivacy{world: world, capture: world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
	for _, canary := range canaries {
		for _, view := range []*sidecartest.PrivacyCapture{privacy.capture, privacy.authorization} {
			view.Forbid("safe: "+canary, []byte(canary))
		}
	}
	// the key a listener's tickets are admitted by, which the socket service keeps in that listener's lease and gives it
	// (DESIGN D-SOCK-23)
	for _, view := range []*sidecartest.PrivacyCapture{privacy.capture, privacy.authorization} {
		if err := view.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"); err != nil {
			t.Fatal(err)
		}
	}
	captureUserRecordEvs(t, world, privacy.capture, privacy.authorization)
	return privacy
}

// Holds that nothing captured since holds a canary or a key.
func (self *safePrivacy) check(t testing.TB) {
	t.Helper()
	checkUserRecordApprovalPrivacy(t, self.world, self.capture, self.authorization)
}
