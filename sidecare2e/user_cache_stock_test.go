//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the runner asks of CACHE-6 to CACHE-10 and the line each answers with, the shared close they end in, and the
// signed record they are read back from.
package sidecare2e

import (
	"context"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One scheduled run of a cache case, whose seed draws what the case leaves open and, under chaos, where the broker goes
// down; its report is silent outside the runner.
type userCacheStockRun struct {
	name      string
	scheduled bool
	seed      uint64
	chaos     bool
	random    *rand.Rand
	faults    int
	done      bool
}

// Reads the runner's settings. Every one of these cases has the default stack variant alone. The report is a cleanup, so
// a close made after this one's run is read withholds the line by its own findings.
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
	// the scheduler's seed, so that a failed run can be made again as it was
	self.random = rand.New(rand.NewPCG(self.seed, uint64(len(name))))
	t.Cleanup(func() { self.report(t) })
	return self
}

// Calls cut, which takes the broker down between two calls and brings it back, where the seed picks this one of the
// case's count checkpoints: once a run under chaos, never without it.
func (self *userCacheStockRun) at(checkpoint uint64, count uint64, cut func()) {
	if self.chaos && self.seed%count == checkpoint {
		cut()
		self.faults++
	}
}

// Marks the whole journey done, so a case that returned early never reports one.
func (self *userCacheStockRun) finish(t testing.TB) {
	t.Helper()
	want := 0
	if self.chaos {
		want = 1
	}
	if self.faults != want {
		t.Fatalf("%s cut the broker %d times, not %d", self.name, self.faults, want)
	}
	self.done = true
}

// Prints the line the runner reads, once the world and the close have ended.
func (self *userCacheStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.done {
		t.Fatalf("%s did not finish its journey", self.name)
	}
	if self.scheduled {
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":"%d","chaos":%t,"faults":%d}`,
			self.name, self.seed, self.chaos, self.faults)
	}
}

// The case's shared close (INTEGRATION.md 10.3), made once its run is read and before everything else. The checks it
// leaves out are the case's own, each with where the case makes it.
func newUserCacheClose(t *testing.T, stock *userCacheStockRun) *caseClose {
	t.Helper()
	closing := newCaseClose(t, stock.name, nil)
	closing.leaveOut("the case holds each call the seller answered to one call of its runs, one charge and one signed entry", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds what each network paid to the seller's own counts, to the nano-USD (checkCharges, requireLedger)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the person's other device rebuilds every signed call from the hosted store (requireUserCacheRecord)", sidecartest.CaseCheckRecord)
	return closing
}

// Hands needles, texts the case chose, to the close as canaries: nothing it scans of the services may hold one, and some
// screen it was given must, but for those unshown gives the reason of.
func plantUserCache(closing *caseClose, capture *sidecartest.PrivacyCapture, needles map[string]string, unshown map[string]string) {
	for name, needle := range needles {
		closing.Plant(capture, name, needle)
		if reason, ok := unshown[name]; ok {
			closing.settings.Privacy.UnshownKindReasons[name] = reason
		}
	}
}

// Reads the model calls signed in vaultId on the person's other device, whose record witness is: count of them, each of
// which rebuilds there, exact and verified, to the request writer's device signed. Returns the text of each request.
func requireUserCacheRecord(t testing.TB, ctx context.Context, vaultId sidecar.Id, writer *sidecar.SidecarRecord, witness *sidecar.SidecarRecord, count int) []string {
	t.Helper()
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatalf("publish the record: %v", err)
	}
	if err := witness.Reader().Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync the record on the other device: %v", err)
	}
	entries, _ := witness.Reader().EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	made := map[sidecar.Id]int{}
	for _, entry := range entries {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatalf("a signed call names no run: %v", err)
		}
		made[runId]++
	}
	if len(entries) != count {
		t.Errorf("the other device reads %d signed calls of %d: by run, %v", len(entries), count, made)
	}
	open := func(ctx context.Context, runId sidecar.Id) (*sidecar.SessionRunView, error) {
		return witness.SessionReader().Open(ctx, vaultId, runId)
	}
	texts := []string{}
	for runId, calls := range made {
		run, err := open(ctx, runId)
		if err != nil || len(run.Calls) != calls {
			t.Fatalf("the other device opens run %s without its %d calls: %v", runId, calls, err)
		}
		for index, call := range run.Calls {
			rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: run, Call: call, OtherRun: open})
			switch {
			case err != nil:
				t.Errorf("rebuild call %d of run %s: %v", index+1, runId, err)
			case rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil:
				t.Errorf("call %d of run %s to %s rebuilds as %s, exact %t: %s %s", index+1, runId, call.Body.GetModel(), rebuilt.Check,
					rebuilt.Exact, rebuilt.Fault, rebuilt.Why)
			default:
				texts = append(texts, cache11RequestText(rebuilt.Request))
			}
		}
	}
	return texts
}
