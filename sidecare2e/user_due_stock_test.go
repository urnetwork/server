//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What DUE-26 to DUE-30 share with the scheduled runs: the seed and mode a run
// was asked for, one EVS outage at a moment the seed picks, and the search of
// everything the servers hold for what Dana typed.
package sidecare2e

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One scheduled run of a case. Nil for a direct run of the test.
type due26StockRun struct {
	name      string
	seedText  string
	seed      uint64
	chaos     bool
	moments   int
	passed    int
	outages   int
	completed bool
}

// Reads the schedule's mode and reports the run once it has passed. The case
// passes a fixed number of moments, and under chaos one of them has an outage.
func newDue26StockRun(t *testing.T, name string, moments int) *due26StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s's schedule requires the default stack variant, an explicit chaos mode and a canonical decimal seed", name)
	}
	self := &due26StockRun{name: name, seedText: seedText, seed: seed, chaos: chaos == "1", moments: moments}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		want := map[bool]int{false: 0, true: 1}[self.chaos]
		if !self.completed || self.passed != self.moments || self.outages != want {
			t.Fatalf("%s completed=%t after %d of %d moments with %d verified outages, want %d",
				name, self.completed, self.passed, self.moments, self.outages, want)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
			name, seedText, self.chaos, self.outages)
	})
	return self
}

// Marks the case as run to its end.
func (self *due26StockRun) finish() {
	if self != nil {
		self.completed = true
	}
}

// One moment an outage may fall on. The reader sees EVS refuse for now, and the
// same signed file again once it is back. What waits on Dana has to survive it.
func (self *due26StockRun) moment(ctx context.Context, t testing.TB, world *World, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	if self == nil {
		return
	}
	at := self.passed
	self.passed++
	if !self.chaos || uint64(at) != self.seed%uint64(self.moments) {
		return
	}
	read := func() ([]byte, *sidecar.EvsFileInfo, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return userProgramRead(readCtx, repo, path)
	}
	held, before, err := read()
	if err != nil {
		t.Fatalf("read %s before the outage: %v", path, err)
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS: %v", err)
	}
	data, file, err := read()
	refused, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(data) != 0 || !ok || refused.Status != http.StatusServiceUnavailable || !refused.RefusesNothing() {
		t.Fatalf("the reader did not see a retryable outage: %v", err)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start private EVS again: %v", err)
	}
	data, after, err := read()
	if err != nil || evs.RunCount() != runs+1 || string(data) != string(held) || after.Version != before.Version || after.PushId != before.PushId {
		t.Fatalf("%s did not read the same after the outage: %v", path, err)
	}
	self.outages++
	t.Logf("%s passed an EVS outage at moment %d", self.name, at)
}

// Everything the servers were sent or hold, searched for what Dana typed.
type due26Privacy struct {
	world   *World
	servers *sidecartest.PrivacyCapture
	bearers *sidecartest.PrivacyCapture
}

// Watches the hosted traffic from before the first account.
func openDue26Privacy(t testing.TB, world *World) *due26Privacy {
	t.Helper()
	self := &due26Privacy{world: world, servers: world.T3().Net().Capture(), bearers: sidecartest.NewPrivacyCapture()}
	captureUserRecordEvs(t, world, self.servers, self.bearers)
	return self
}

// A text no server may ever hold.
func (self *due26Privacy) secret(label string) string {
	value := self.servers.CanaryText(label)
	self.bearers.Forbid(label, []byte(value))
	return value
}

// Reads every store and searches it, with the traffic, for each secret.
func (self *due26Privacy) check(t testing.TB) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.servers, self.bearers} {
		for _, finding := range capture.Scan() {
			t.Errorf("the servers hold %s in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || self.bearers.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatalf("searched %d hosted objects, %d Redis keys and %d rows, errors %v", objects, keys, rows, stores.Errors())
	}
	t.Logf("searched %d hosted objects, %d Redis keys and %d Postgres rows", objects, keys, rows)
}
