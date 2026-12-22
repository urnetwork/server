//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the runner asks of CACHE-6 to CACHE-10 and the line each answers with.
package sidecare2e

import (
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
)

// One scheduled run of a cache case, whose seed draws what the case leaves open; its report is silent outside the runner.
type userCacheStockRun struct {
	name      string
	scheduled bool
	seed      uint64
	chaos     bool
	random    *rand.Rand
	done      bool
}

// Reads the runner's settings. Every one of these cases has the default stack variant alone and plans no outage.
func readUserCacheStockRun(t testing.TB, name string) *userCacheStockRun {
	t.Helper()
	self := &userCacheStockRun{name: name, seed: 1}
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if legSet || variantSet || chaosSet {
		seedText := os.Getenv(worldBurstSeedEnv)
		seed, err := strconv.ParseUint(seedText, 10, 64)
		if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
			t.Fatalf("%s needs the default stack variant, an explicit chaos mode and a canonical decimal seed", name)
		}
		self.scheduled, self.seed, self.chaos = true, seed, chaos == "1"
	}
	self.random = rand.New(rand.NewPCG(self.seed, uint64(len(name))))
	return self
}

// Marks the whole journey done, so a case that returned early never reports one.
func (self *userCacheStockRun) finish() {
	self.done = true
}

// Prints the line the runner reads, once the world has closed.
func (self *userCacheStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.done {
		t.Fatalf("%s did not finish its journey", self.name)
	}
	if self.scheduled {
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":"%d","chaos":%t,"faults":0}`,
			self.name, self.seed, self.chaos)
	}
}
