//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "testing"

// MAIL-4's day limit, through the hosted edge and the app's send result: the send past it waits, says when the day
// ends, and reaches no server. The day's count is the network's, so a service that restarts keeps it.
func TestE2eUserMail4DailyQuota(t *testing.T) {
	qualification := newUserVariantRun(t, "MAIL-4", string(userVariantHosted))
	closing := newCaseClose(t, "MAIL-4", nil)
	runUserMailDailyQuotaWith(t, closing, nil, func(t testing.TB, world *World) {
		(&userMailCut{run: qualification, world: world, points: 1, blocks: []string{WorldBlockEvs, WorldBlockSmtpedge}}).point(t)
	})
	if !t.Failed() && !t.Skipped() {
		qualification.Complete()
	}
}
