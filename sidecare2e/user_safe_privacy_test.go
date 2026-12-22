//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// What every server of the world keeps and logs, scanned for the words Dana's agents read and wrote.
type safePrivacy struct {
	desk          *safeDesk
	capture       *sidecartest.PrivacyCapture
	authorization *sidecartest.PrivacyCapture
}

// Watches evs's requests and the world's stores for canaries, each a text no server of ours may see.
func watchSafePrivacy(t testing.TB, desk *safeDesk, canaries ...string) *safePrivacy {
	t.Helper()
	privacy := &safePrivacy{desk: desk, capture: desk.world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
	for _, canary := range canaries {
		for _, view := range []*sidecartest.PrivacyCapture{privacy.capture, privacy.authorization} {
			view.Forbid("safe: "+canary, []byte(canary))
		}
	}
	captureUserRecordEvs(t, desk.world, privacy.capture, privacy.authorization)
	return privacy
}

// Holds that nothing captured since holds a canary or a key.
func (self *safePrivacy) check(t testing.TB) {
	t.Helper()
	checkUserRecordApprovalPrivacy(t, self.desk.world, self.capture, self.authorization)
}
