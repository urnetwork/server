//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How strong each model of IREV-6 is on two task types, as a release's own
// projections say it. Without them every model scores zero, and Auto's
// strongest is only the first name.
package sidecare2e

import (
	"math"
	"testing"

	"github.com/urnetwork/sidecar"
)

// What a sheet and a card say where Auto found no other family.
const irevSameFamily = "Same family as the worker: no other is allowed here"

// The success of each model on each task type in percent, by its family. The
// strongest of another family than Qwen and Grok is GLM in a chat and Kimi on
// a hard bug, neither the first nor the last by name. Of Qwen and Grok it is
// Qwen in a chat and Grok on a hard bug.
var irevStrengths = map[sidecar.PickerTask]map[string]int64{
	sidecar.PickerChat:    {"qwen": 95, "grok": 93, "glm": 90, "kimi": 85, "gemma": 80, "gpt": 70},
	sidecar.PickerHardBug: {"qwen": 64, "grok": 66, "glm": 50, "kimi": 62, "gemma": 55, "gpt": 45},
}

// Ships projections that give the model of each family its strength. modelIds
// has the models by family, all on one route, and no two differ in price or
// speed. It follows the manifest the case installs.
func useUserReviewStrengths(t testing.TB, route string, modelIds map[string]string) {
	t.Helper()
	const baseline, source = "anthropic-opus-5.5-high", "review fixture"
	price := sidecar.PickerPrice{NanoUsd: sidecar.PickerClasses{Fresh: 30, Output: 1250}}
	release := &sidecar.PickerRelease{
		Version: "review-fixture", Analysis: source, Baseline: baseline, BaselineName: "Opus 5.5",
		BaselineSetup: sidecar.PickerSetup{Provider: "anthropic", Serving: "fixture", Quantization: "fixture", Effort: "high", Strength: "strong"},
		PriceDate:     "2026-12-08", PriceSource: "the release's price table",
		Rates:  sidecar.PickerReferenceRates(price.NanoUsd, 150_000_000),
		Models: []sidecar.PickerModel{{Id: baseline, Route: "direct", Provider: "anthropic", Family: "claude", Serving: "fixture", Price: price}},
	}
	if route == "local" {
		price = sidecar.PickerPrice{Watts: 100}
	}
	for family, id := range modelIds {
		release.Models = append(release.Models, sidecar.PickerModel{Id: id, Route: route, Provider: route, Family: family, Serving: "fixture", Price: price})
	}
	// one finished task, the same for every model, so that success alone tells them apart
	counts := sidecar.PickerCounts{Passed: true, ElapsedMs: 480_000,
		Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 200_000, Output: 20_000}, ActiveMs: 480_000},
		Useful: sidecar.PickerUseful{Tokens: sidecar.PickerClasses{Fresh: 100_000, Output: 10_000}, ActiveMs: 240_000}}
	add := func(task sidecar.PickerTask, id string, percent int64) {
		estimate := func(ppmPerPercent int64) sidecar.PickerEstimate {
			return sidecar.PickerEstimate{SuccessPpm: percent * ppmPerPercent, Counts: counts}
		}
		release.Projections = append(release.Projections, sidecar.PickerProjection{Task: task, Combination: id, Source: source,
			Low: estimate(9_000), Central: estimate(10_000), High: estimate(10_500)})
	}
	for task, strengths := range irevStrengths {
		add(task, baseline, 95)
		for family, id := range modelIds {
			add(task, id, strengths[family])
		}
	}
	sidecar.UseInferReleaseProjectionsForTest(t, release)
}

// Dana's picker shows each of modelIds with its own strength on task, so Auto
// had them all to choose from.
func checkUserReviewStrengths(t testing.TB, view *sidecar.InferPicker, task sidecar.PickerTask, modelIds map[string]string) {
	t.Helper()
	shown := map[string]float64{}
	for _, row := range view.Rows {
		if row != nil && row.Worker != nil && row.Mentor == nil && !row.WholeTask && row.Disabled == "" && !row.Tag.Disabled &&
			row.Worker.Signed && row.Worker.Unavailable == "" && row.Tag.Task == task {
			shown[row.Worker.Name] = row.Tag.Worker.Success
		}
	}
	for family, id := range modelIds {
		if success, ok := shown[id]; !ok || 1e-9 < math.Abs(success-float64(irevStrengths[task][family])/100) {
			t.Fatalf("the picker shows %s with a success of %v on %s (listed %t), want %d%%", id, success, task, ok, irevStrengths[task][family])
		}
	}
}
