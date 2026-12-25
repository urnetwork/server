//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The TEE compute world with a person's picker in it, for the PICK cases that read what a call costs or what a service is
// asked: Chutes' open models are answered by its stand-in's instances through the broker, which holds and charges each
// call. The figures are user_pick_projections_test.go's.
package sidecare2e

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userPickTeeQwen    = "qwen3.8-27b-tee"
	userPickTeeQwenBig = "qwen3.5-397b-tee"

	// The day of userPickTeeBench's bench.
	userPickTeeMeasuredDate = "2027-01-14"
)

// The picker's world with a compute service whose rooms are TEEs.
type userPickTeeWorld struct {
	*userPickWorld
	tee *teeComputeWorld
}

// Runs one case in the world, whose broker lists models of Chutes' beside the fixture's own, each at Qwen3.8 27B's prices.
// The devices' build ships userPickRelease.
func runUserPickTee(t *testing.T, closing *caseClose, models []string, run func(ctx context.Context, t testing.TB, world *userPickTeeWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	sidecar.UseInferReleaseManifestForTest(t, newUserPickEngine(t, userPickDesktop).Manifest())
	sidecar.UseInferReleaseProjectionsForTest(t, userPickRelease())
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		configureComputeLedgerWorld(settings, "")
		closing.join(settings)
		ledger := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		teeSettings := defaultTeeComputeWorldSettings()
		teeSettings.More = models
		teeSettings.ContextWindow, teeSettings.MaxOutput = 200*1024, 4096
		teeSettings.InputMicroUsdPerMillion, teeSettings.OutputMicroUsdPerMillion, teeSettings.CachedInputMicroUsdPerMillion = 30_000, 1_250_000, 0
		teeSettings.CatalogModel = func(row *protocol.InferCatalogModel) {
			row.Tools, row.Efforts, row.DefaultEffort = true, []string{"high"}, "high"
		}
		teeSettings.Clock = &directFixtureClock{}
		ctx, cancel := ledger.StepContext(t.Context(), teeSettings.Timeout)
		defer cancel()
		tee := newTeeComputeWorld(t, ctx, ledger, teeSettings)
		defer func() {
			if t.Failed() {
				tee.logCalls()
			}
		}()
		run(ctx, t, &userPickTeeWorld{tee: tee, userPickWorld: &userPickWorld{executable: executable, engines: map[*userPlanDevice]*computetest.ScriptedModel{},
			userPlanWorld: &userPlanWorld{directComputeWorld: tee.directComputeWorld, store: &userPlanHostedStore{world: ledger.World}}}})
	})
}

// Seats a person at a device of theirs whose calls go through the world's broker, once their vault stands.
func (self *userPickTeeWorld) sit(t testing.TB, ctx context.Context, closing *caseClose, name string, caller *directComputeCaller, capabilities sidecar.InferDeviceCapabilities) *userPickSeat {
	t.Helper()
	core := caller.device.Sidecar()
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	record, err := core.Record()
	if err == nil {
		err = record.BindMemberReplica(caller.device.Follower().Client(), core.EvsClient())
	}
	if err == nil {
		err = record.PrepareDirectWrites(ctx)
	}
	if err != nil {
		t.Fatalf("open the person's record on %s: %v", name, err)
	}
	device := &userPlanDevice{T3Device: caller.device, Name: caller.device.Name, core: core, world: self.userPlanWorld,
		infer: caller.EnrolledDirectInferTest, policy: caller.policyDevice}
	self.devices = append(self.devices, device)
	return self.seat(t, ctx, closing, name, device, capabilities)
}

// Has Chutes' instances answer the next call with text, for a call that reads 1,000 tokens and writes 800.
func (self *userPickTeeWorld) answerTee(t testing.TB, text string) {
	t.Helper()
	if err := self.tee.chutes.Script(&computetest.FakeTeeTurn{Text: text, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 800}}); err != nil {
		t.Fatal(err)
	}
}

// Signs the world's policy again as its next version, with results as its bench, and has the broker and each seat verify
// it: a call prepared under another version than the broker's is refused.
func (self *userPickTeeWorld) publishBench(t testing.TB, ctx context.Context, results *sidecar.PickerResults, seats ...*userPickSeat) {
	t.Helper()
	policy := *self.policy.Policy
	policy.Version++
	policy.Tags = results
	publishUserPlanPolicy(t, self.directComputeWorld, &policy)
	verifier, err := self.fakePolicy.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(self.policy.Document, self.policy.Signature, self.clock.Now())
	if err != nil {
		t.Fatalf("the broker verifies the bench's results: %v", err)
	}
	self.tee.verified.Store(verified)
	for _, seat := range seats {
		if err := seat.device.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("%s verifies the bench's results: %v", seat.name, err)
		}
	}
}

// A bench of Operations with recorded runs of the baseline and of Qwen, whose counts the bench's own checks put together,
// and how many runs it asked for. Each run keeps one of its two equal calls. Qwen fails a quarter of its runs.
func userPickTeeBench(t testing.TB, ctx context.Context) (*sidecar.PickerResults, *int) {
	t.Helper()
	const bench = "pick-prices-bench"
	fixtures, held := userPickTagFixtures(t), sidecar.DefaultPickerSettings().HoldoutCount
	commitments, err := harnessbench.TagCommitments(fixtures[:held], fixtures[held:])
	if err != nil {
		t.Fatal(err)
	}
	tags, err := harnessbench.NewTagBench(bench, commitments)
	if err != nil {
		t.Fatal(err)
	}
	runs := new(int)
	for _, id := range []string{userPickBaseline, userPickQwen} {
		inCell := 0
		provider, _, _ := strings.Cut(id, "-")
		cell := sidecar.PickerMeasurement{Task: sidecar.PickerOps, Combination: id, Bench: bench, Date: userPickTeeMeasuredDate,
			Worker: sidecar.PickerSetup{Provider: provider, Serving: "fixture", Quantization: "fixture", Effort: "high", Strength: "weak"}}
		if err := tags.Measure(ctx, cell, fixtures, nil, func(context.Context, harnessbench.TagFixture, sidecar.PickerMeasurement, int64, int64) (harnessbench.TagTrial, error) {
			*runs++
			inCell++
			trial := harnessbench.TagTrial{Checker: harnessbench.CheckerPass, Record: harnessbench.RecordClean, ChargeNanoUsd: 150_000_000}
			binary.BigEndian.PutUint64(trial.Id[:], uint64(*runs))
			usage := sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 10_000, Output: 1000}, ActiveMs: 5000}
			trial.CallRecord = harnessbench.RecordedRun{ElapsedMs: 15_000, Kept: []string{"second"}, Calls: []harnessbench.RecordedCall{{Id: "first", Usage: usage}, {Id: "second", Usage: usage}}}
			if id == userPickQwen && inCell%4 == 0 {
				trial.Checker = harnessbench.CheckerFail
			}
			return trial, nil
		}); err != nil {
			t.Fatalf("measure %s: %v", id, err)
		}
	}
	return &tags.Results, runs
}

// What a device's picker says of every row on every type: its tag, or why it has none.
func (self *userPickSeat) tags(t testing.TB) map[string]string {
	t.Helper()
	tags := map[string]string{}
	for _, task := range sidecar.PickerTasks() {
		for _, row := range self.picker(t, task, true).Rows {
			tag := row.Tag.Display
			if tag == "" {
				tag = row.Tag.Status
			}
			tags[string(task)+" "+row.Id] = tag
		}
	}
	return tags
}

// The rows want and got tell apart, for a failure.
func userPickChanged(want, got map[string]string) []string {
	changed := []string{}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if tag, listed := got[key]; !listed || tag != want[key] {
			changed = append(changed, fmt.Sprintf("%s: %q, was %q", key, tag, want[key]))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if _, listed := want[key]; !listed {
			changed = append(changed, fmt.Sprintf("%s: %q is new", key, got[key]))
		}
	}
	return changed
}

// The tags of tags whose key keep holds for.
func userPickOnly(tags map[string]string, keep func(key string) bool) map[string]string {
	kept := maps.Clone(tags)
	maps.DeleteFunc(kept, func(key, _ string) bool { return !keep(key) })
	return kept
}
