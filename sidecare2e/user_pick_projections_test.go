//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The projections a release ships, as the PICK cases need them: DESIGN-COMPUTE 40.4's figures for the catalog's models,
// and for the rows it leaves out, figures that put each device's own model where 40.4 ranks it. A figure here is what a
// person reads. The fixture works out the usage that gives it, so the picker computes each tag as it would a release's.
package sidecare2e

import (
	"math"
	"strings"

	"github.com/urnetwork/sidecar"
)

// The fixture's combinations, by the names the picker lists them under.
const (
	userPickBaseline     = "anthropic-opus-5.5-high"
	userPickBaselineName = "Opus 5.5"
	userPickPriceDate    = "2026-12-08"
	userPickPrices       = "Prices of Dec 8"
	userPickAnalysis     = "goodput analysis, definition v3"
	// Where the release's projections are published. An app opens a tag's source as a link only on ur.io.
	userPickSource = "https://ur.io/docs/bench/pick-fixture"

	userPickGemma26b = "local-gemma-4-26b-a4b-off"
	userPickGemmaE4b = "local-gemma-4-e4b-off"
	// A phone's own model, which no projection covers.
	userPickGemmaE2b = "local-gemma-4-e2b-off"
	userPickQwen     = "chutes-qwen3.8-27b-tee-high"
	userPickQwenBig  = "chutes-qwen3.5-397b-tee-high"
	userPickLuna     = "chatgpt-gpt-6-luna-high"
	userPickSol      = "chatgpt-gpt-6.2-sol-high"
	userPickAstra    = "chatgpt-gpt-6.2-astra-high"
	userPickGrok     = "grok-grok-4.3-high"
	userPickGrokBig  = "grok-grok-4.7-high"
	userPickEngy     = "engy-" + directFixtureOther + "-off"

	userPickMentor   = "+mentor:"
	userPickFallback = "+fallback:"
)

// One combination on one task type beside the baseline alone: its success in percent, its tag's ratio, the minutes of a
// finished task as a multiple of the baseline's, and how many times less a finished task costs. A cost of 0 leaves the
// combination as much useful work as the baseline, so that price and speed alone make the ratio.
type userPickFigure struct {
	combination string
	successPct  float64
	ratio       float64
	minutes     float64
	cost        float64
}

// What Opus 5.5 finishes alone, in percent (40.4).
var userPickBaselinePcts = map[sidecar.PickerTask]float64{
	sidecar.PickerChat: 95, sidecar.PickerQuickFix: 97, sidecar.PickerHardBug: 70, sidecar.PickerBuild: 70,
	sidecar.PickerFiles: 91, sidecar.PickerOps: 81, sidecar.PickerResearch: 71,
}

// Each ratio sits between two values that show alike, so that no rounding of whole tokens moves a tag.
var userPickFigures = map[sidecar.PickerTask][]userPickFigure{
	sidecar.PickerChat: {
		{combination: userPickGemma26b, successPct: 90, ratio: 64.5, minutes: 1.3},
		{combination: userPickGemmaE4b, successPct: 84, ratio: 42.5, minutes: 1.6},
		{combination: userPickQwen, successPct: 90, ratio: 21.5, minutes: 0.9},
		{combination: userPickQwenBig, successPct: 92, ratio: 8.55, minutes: 1},
		{combination: userPickLuna, successPct: 91, ratio: 51.5, minutes: 0.6},
		{combination: userPickSol, successPct: 93, ratio: 5.95, minutes: 0.8},
		{combination: userPickAstra, successPct: 95, ratio: 0.555, minutes: 1},
		{combination: userPickGrok, successPct: 90, ratio: 14.5, minutes: 0.8},
		{combination: userPickGrokBig, successPct: 94, ratio: 2.15, minutes: 0.9},
		{combination: userPickEngy, successPct: 88, ratio: 5.55, minutes: 1},
	},
	sidecar.PickerQuickFix: {
		{combination: userPickGemma26b, successPct: 88, ratio: 9.45, minutes: 3},
		{combination: userPickGemmaE4b, successPct: 40, ratio: 6.55, minutes: 5},
		{combination: userPickQwen, successPct: 90, ratio: 8.35, minutes: 0.9},
		{combination: userPickQwenBig, successPct: 92, ratio: 4.55, minutes: 0.9},
		{combination: userPickLuna, successPct: 93, ratio: 34.5, minutes: 0.6, cost: 25.5},
		{combination: userPickSol, successPct: 94, ratio: 3.55, minutes: 0.8},
		{combination: userPickAstra, successPct: 96, ratio: 0.385, minutes: 1},
		{combination: userPickGrok, successPct: 91, ratio: 7.25, minutes: 0.8},
		{combination: userPickGrokBig, successPct: 95, ratio: 1.95, minutes: 0.9},
		{combination: userPickEngy, successPct: 88, ratio: 4.15, minutes: 1},
		{combination: userPickGemma26b + userPickFallback + userPickLuna, successPct: 92, ratio: 15.5, minutes: 1.8},
		{combination: userPickGemma26b + userPickMentor + userPickLuna, successPct: 91, ratio: 12.5, minutes: 2.2},
		{combination: userPickQwen + userPickFallback + userPickLuna, successPct: 92, ratio: 11.5, minutes: 1},
	},
	sidecar.PickerHardBug: {
		{combination: userPickGemma26b, successPct: 22, ratio: 9.55, minutes: 4},
		{combination: userPickGemmaE4b},
		{combination: userPickQwen, successPct: 48, ratio: 4.05, minutes: 1.1},
		{combination: userPickQwenBig, successPct: 52, ratio: 2.65, minutes: 1},
		{combination: userPickLuna, successPct: 26, ratio: 9.55, minutes: 0.8},
		{combination: userPickSol, successPct: 58, ratio: 2.25, minutes: 0.9},
		{combination: userPickAstra, successPct: 69, ratio: 0.525, minutes: 1},
		{combination: userPickGrok, successPct: 30, ratio: 3.55, minutes: 0.9},
		{combination: userPickGrokBig, successPct: 64, ratio: 1.35, minutes: 0.9},
		{combination: userPickEngy, successPct: 40, ratio: 2.45, minutes: 1},
		{combination: userPickQwen + userPickFallback + userPickGrokBig, successPct: 61, ratio: 3.81, minutes: 1.2},
	},
	sidecar.PickerBuild: {
		{combination: userPickGemma26b, successPct: 24, ratio: 8.55, minutes: 4},
		{combination: userPickGemmaE4b},
		{combination: userPickQwen, successPct: 45, ratio: 5.95, minutes: 1.2},
		{combination: userPickQwenBig, successPct: 50, ratio: 2.75, minutes: 1},
		{combination: userPickLuna, successPct: 38, ratio: 5.25, minutes: 0.8},
		{combination: userPickSol, successPct: 55, ratio: 2.45, minutes: 0.9},
		{combination: userPickAstra, successPct: 68, ratio: 0.505, minutes: 1},
		{combination: userPickGrok, successPct: 37, ratio: 4.15, minutes: 0.9},
		{combination: userPickGrokBig, successPct: 62, ratio: 1.45, minutes: 0.9},
		{combination: userPickEngy, successPct: 38, ratio: 2.35, minutes: 1},
		{combination: userPickGemma26b + userPickMentor + userPickGrokBig, successPct: 41, ratio: 7.75, minutes: 2.5},
		{combination: userPickGemmaE4b + userPickMentor + userPickQwenBig},
	},
	sidecar.PickerFiles: {
		{combination: userPickGemma26b, successPct: 72, ratio: 35.5, minutes: 4},
		{combination: userPickGemmaE4b, successPct: 55, ratio: 13.5, minutes: 8},
		{combination: userPickQwen, successPct: 83, ratio: 20.5, minutes: 1.9, cost: 17.5},
		{combination: userPickQwenBig, successPct: 88, ratio: 8.55, minutes: 1},
		{combination: userPickLuna, successPct: 86, ratio: 33.5, minutes: 1},
		{combination: userPickSol, successPct: 90, ratio: 3.81, minutes: 0.9},
		{combination: userPickAstra, successPct: 93, ratio: 0.465, minutes: 1.1},
		{combination: userPickGrok, successPct: 84, ratio: 11.5, minutes: 0.9},
		{combination: userPickGrokBig, successPct: 90, ratio: 2.15, minutes: 0.9},
		{combination: userPickEngy, successPct: 80, ratio: 4.65, minutes: 1},
		{combination: userPickGemma26b + userPickMentor + userPickLuna, successPct: 72, ratio: 36.5, minutes: 4, cost: 158.5},
		{combination: userPickGemma26b + userPickMentor + userPickQwenBig, successPct: 80, ratio: 35.2, minutes: 4},
		{combination: userPickGemma26b + userPickFallback + userPickLuna, successPct: 85, ratio: 28.5, minutes: 3},
		{combination: userPickGemmaE4b + userPickMentor + userPickLuna, successPct: 80, ratio: 24.5, minutes: 5},
		{combination: userPickGemmaE4b + userPickFallback + userPickLuna, successPct: 78, ratio: 22.5, minutes: 4},
		{combination: userPickGemmaE4b + userPickMentor + userPickQwen, successPct: 70, ratio: 17.5, minutes: 6},
		{combination: userPickGemmaE4b + userPickFallback + userPickQwen, successPct: 69, ratio: 16.5, minutes: 5},
		{combination: userPickQwen + userPickMentor + userPickLuna, successPct: 85, ratio: 19.87, minutes: 1.2},
		{combination: userPickQwen + userPickFallback + userPickLuna, successPct: 85, ratio: 23.5, minutes: 1.1},
		{combination: userPickQwen + userPickMentor + userPickQwenBig, successPct: 85, ratio: 14.5, minutes: 1.2},
		{combination: userPickQwen + userPickFallback + userPickQwenBig, successPct: 85, ratio: 15.5, minutes: 1.1},
		{combination: userPickQwen + userPickMentor + userPickGrokBig, successPct: 88, ratio: 9.15, minutes: 1.5},
		{combination: userPickQwen + userPickMentor + userPickSol, successPct: 91, ratio: 7.55, minutes: 1.3},
	},
	sidecar.PickerOps: {
		{combination: userPickGemma26b, successPct: 70, ratio: 35.5, minutes: 3},
		{combination: userPickGemmaE4b, successPct: 30, ratio: 8.55, minutes: 6},
		{combination: userPickQwen, successPct: 68, ratio: 9.45, minutes: 1},
		{combination: userPickQwenBig, successPct: 72, ratio: 4.45, minutes: 1},
		{combination: userPickLuna, successPct: 62, ratio: 6.15, minutes: 0.7},
		{combination: userPickSol, successPct: 74, ratio: 2.85, minutes: 0.9},
		{combination: userPickAstra, successPct: 80, ratio: 0.505, minutes: 1},
		{combination: userPickGrok, successPct: 72, ratio: 5.55, minutes: 0.9},
		{combination: userPickGrokBig, successPct: 78, ratio: 1.55, minutes: 0.9},
		{combination: userPickEngy, successPct: 60, ratio: 3.15, minutes: 1},
		{combination: userPickGemma26b + userPickMentor + userPickGrok, successPct: 75, ratio: 10.5, minutes: 4},
	},
	sidecar.PickerResearch: {
		{combination: userPickGemma26b, successPct: 55, ratio: 20.5, minutes: 3},
		{combination: userPickGemmaE4b, successPct: 25, ratio: 7.55, minutes: 6},
		{combination: userPickQwen, successPct: 58, ratio: 8.75, minutes: 1},
		{combination: userPickQwenBig, successPct: 60, ratio: 4.15, minutes: 1},
		{combination: userPickLuna, successPct: 52, ratio: 7.15, minutes: 0.7},
		{combination: userPickSol, successPct: 62, ratio: 2.65, minutes: 0.9},
		{combination: userPickAstra, successPct: 70, ratio: 0.495, minutes: 1},
		{combination: userPickGrok, successPct: 54, ratio: 5.25, minutes: 0.9},
		{combination: userPickGrokBig, successPct: 66, ratio: 1.65, minutes: 0.9},
		{combination: userPickEngy, successPct: 50, ratio: 2.95, minutes: 1},
		{combination: userPickQwen + userPickMentor + userPickGrokBig, successPct: 63, ratio: 8.55, minutes: 1.3},
	},
}

// The figure of a combination on task, or nil.
func userPickFigureOf(task sidecar.PickerTask, combination string) *userPickFigure {
	for _, figure := range userPickFigures[task] {
		if figure.combination == combination {
			return &figure
		}
	}
	return nil
}

// The release's price lines, in nano-USD a token, or watts for a model on the person's own device.
func userPickModels() []sidecar.PickerModel {
	model := func(id, route, provider, family string, input, output, watts int64) sidecar.PickerModel {
		return sidecar.PickerModel{Id: id, Route: route, Provider: provider, Family: family, Serving: "fixture", Open: route == "local" || route == "tee",
			Price: sidecar.PickerPrice{NanoUsd: sidecar.PickerClasses{Fresh: input, Output: output}, Watts: watts}}
	}
	return []sidecar.PickerModel{
		model(userPickBaseline, "direct", "anthropic", "claude", 5000, 25_000, 0),
		model(userPickGemma26b, "local", "local", "gemma", 0, 0, 200),
		model(userPickGemmaE4b, "local", "local", "gemma", 0, 0, 100),
		model(userPickQwen, "tee", userTeeProvider, "qwen", 30, 1250, 0),
		model(userPickQwenBig, "tee", userTeeProvider, "qwen", 600, 3600, 0),
		model(userPickLuna, "plan", sidecar.PlanIdChatGpt, "openai", 50, 400, 0),
		model(userPickSol, "plan", sidecar.PlanIdChatGpt, "openai", 1250, 10_000, 0),
		model(userPickAstra, "plan", sidecar.PlanIdChatGpt, "openai", 5000, 30_000, 0),
		model(userPickGrok, "plan", sidecar.PlanIdGrok, "grok", 200, 1000, 0),
		model(userPickGrokBig, "plan", sidecar.PlanIdGrok, "grok", 3000, 15_000, 0),
		model(userPickEngy, "direct", "engy", "", 2000, 2000, 0),
	}
}

// The projections the build ships.
func userPickRelease() *sidecar.PickerRelease {
	const (
		// the useful work of a finished task: ten tokens read for each one written
		usefulOutput = 10_000
		// a finished task by the baseline alone, in minutes and in nano-USD an attempt, which reads and writes twice that
		baselineMinutes = 8
		baselineCharge  = 1_500_000_000
		// $0.15 a kilowatt-hour
		kwhNanoUsd = 150_000_000
		// a mentor's part of what a pair spends
		mentorShare = 0.25
	)
	release := &sidecar.PickerRelease{
		Version: "pick-fixture", Analysis: userPickAnalysis, Baseline: userPickBaseline, BaselineName: userPickBaselineName,
		BaselineSetup: sidecar.PickerSetup{Provider: "anthropic", Serving: "fixture", Quantization: "fixture", Effort: "high", Strength: "weak"},
		PriceDate:     userPickPriceDate, PriceSource: "the release's price table", Models: userPickModels(),
		Rates: sidecar.PickerReferenceRates(sidecar.PickerClasses{Fresh: 30, Output: 1250}, kwhNanoUsd),
	}
	prices := map[string]sidecar.PickerPrice{}
	for _, model := range release.Models {
		prices[model.Id] = model.Price
	}
	// ten tokens read and one written, as often as charge pays for at price
	spend := func(price sidecar.PickerPrice, charge float64) sidecar.PickerClasses {
		count := int64(math.Round(charge / float64(10*price.NanoUsd.Fresh+price.NanoUsd.Output)))
		return sidecar.PickerClasses{Fresh: 10 * count, Output: count}
	}
	paid := func(price sidecar.PickerPrice, tokens sidecar.PickerClasses) float64 {
		return float64(tokens.Fresh)*float64(price.NanoUsd.Fresh) + float64(tokens.Output)*float64(price.NanoUsd.Output)
	}
	add := func(task sidecar.PickerTask, combination string, successPct float64, counts sidecar.PickerCounts) {
		counts.Passed = true
		estimate := func(share float64) sidecar.PickerEstimate {
			return sidecar.PickerEstimate{SuccessPpm: int64(math.Round(min(1_000_000, 10_000*successPct*share))), Counts: counts}
		}
		release.Projections = append(release.Projections, sidecar.PickerProjection{Task: task, Combination: combination, Source: userPickSource,
			Low: estimate(0.9), Central: estimate(1), High: estimate(1.08)})
	}
	for _, task := range sidecar.PickerTasks() {
		basePct := userPickBaselinePcts[task]
		elapsedMs := int64(math.Round(baselineMinutes * basePct / 100 * 60_000))
		add(task, userPickBaseline, basePct, sidecar.PickerCounts{ElapsedMs: elapsedMs,
			Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 20 * usefulOutput, Output: 2 * usefulOutput}, ActiveMs: elapsedMs},
			Useful: sidecar.PickerUseful{Tokens: sidecar.PickerClasses{Fresh: 10 * usefulOutput, Output: usefulOutput}, ActiveMs: elapsedMs / 2}})
		for _, figure := range userPickFigures[task] {
			if figure.successPct == 0 {
				// it ends nothing, so what it spends comes to no tag
				add(task, figure.combination, 0, sidecar.PickerCounts{ElapsedMs: elapsedMs,
					Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 10 * usefulOutput, Output: usefulOutput}, ActiveMs: elapsedMs}})
				continue
			}
			// a ratio is the cost's times the time's, times the useful work's twice: once in tokens and once in minutes
			cost, work := figure.cost, 1.0
			if cost == 0 {
				cost = figure.ratio * figure.minutes
			} else {
				work = math.Sqrt(figure.ratio * figure.minutes / cost)
			}
			success := figure.successPct / 100
			charge := baselineCharge / (basePct / 100) / cost * success
			counts := sidecar.PickerCounts{ElapsedMs: int64(math.Round(baselineMinutes * figure.minutes * success * 60_000))}
			worker, pair, paired := strings.Cut(figure.combination, "+")
			if paired {
				_, mentor, _ := strings.Cut(pair, ":")
				counts.Mentor.Tokens = spend(prices[mentor], mentorShare*charge)
				charge -= paid(prices[mentor], counts.Mentor.Tokens)
			}
			if watts := prices[worker].Watts; 0 < watts {
				counts.Worker = sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 30 * usefulOutput, Output: 3 * usefulOutput},
					ActiveMs: int64(math.Round(charge * 3.6e9 / float64(watts*kwhNanoUsd)))}
			} else {
				counts.Worker = sidecar.PickerUsage{Tokens: spend(prices[worker], charge), ActiveMs: counts.ElapsedMs}
			}
			counts.Useful = sidecar.PickerUseful{ActiveMs: min(counts.ElapsedMs, counts.Worker.ActiveMs) / 2,
				Tokens: sidecar.PickerClasses{Fresh: int64(math.Round(10 * usefulOutput * work)), Output: int64(math.Round(usefulOutput * work))}}
			add(task, figure.combination, figure.successPct, counts)
		}
	}
	return release
}
