//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "testing"

// Acme's indexer on cpu-1 receives a burst of 100 messages and then a day of hourly ones over five mailboxes of five
// years each, makes every one searchable within ten minutes, answers "search more" from Cleo's phone, and stays inside
// the shape's memory. What the setup's sheet shows is TestE2eUserTier12Setup's.
//
// Its bounds are a release's, so run it on an optimized build (e2e run --optimized): an indexer may spend two seconds of
// its one processor on a page (Search.PageCpu) and the phone waits three (Search.RemoteTimeout), which a build without
// optimization can overrun here, and Cleo's phone then answers offline.
func TestE2eUserTier12(t *testing.T) {
	run := readTierRun(t, "TIER-12")
	runTierIndexer(t, 5*365, 100, 24, func(t testing.TB, world *World, checkpoint int) {
		run.checkpoint(t, world, WorldBlockEvs, checkpoint, 2)
		run.completed = checkpoint == 1
	})
	run.reportWithout(t, "TestE2eUserTier12Setup")
}
