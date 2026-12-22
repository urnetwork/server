//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The improvement loops' cases (HIMP): the bench's search, a person's eval drafts, their memory and a model's packs.
package sidecare2e

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A change the bench's search finds ships because the held-out tasks gained by it, and Dana's next run works by it
// (user_himp_pass_test.go, on the bench of user_himp_bench_test.go).
func TestE2eUserHimp1(t *testing.T) { testHimp1(t) }

// A costlier change is held to its goodput, and every report shows the unchanged harness's own spread.
func TestE2eUserHimp2(t *testing.T) { testHimp2(t) }

// The pinned set, code beside a prompt and a failed check: what never runs, what is left out, what comes back once.
func TestE2eUserHimp3(t *testing.T) { testHimp3(t) }

// A page that asks for a key moves no session and gets nothing out of a probe's enclave.
func TestE2eUserHimp4(t *testing.T) { testHimp4(t) }

// No session sees a checker's file, its output or a held-out task, and a trip stops one task's search alone.
func TestE2eUserHimp5(t *testing.T) { testHimp5(t) }

// The bench's search spends within the family's cap: failing and split tasks first, one round each, every session and run
// in its report (user_himp_search_test.go).
func TestE2eUserHimp6(t *testing.T) { testHimp6(t) }

// HIMP-7 whole.
func TestE2eUserHimp7(t *testing.T) {
	t.Skip("not run. TestE2eUserHimp7Report covers turning drafts on and off with their cost, the draw of 9 and 27 tasks, what the drafting model reads, both verdicts and the helping draft's diff, " +
		"over a stand-in for the enclave's provider and a scripted agent's runs. " +
		"Missing in the product: a provider behind the evals template (ProgramTemplateProvider has no implementation outside tests); " +
		"the miner that makes tasks of merged pull requests; any caller of the drafting phase and the evaluation " +
		"(NewProgramEvalDraftPlan, Drafts and Compare, and templateEvalPlan's prepare and evaluate, are called by tests alone), so no preview of the rule's tasks and arms, " +
		"no kind 21 raise, no rule-as-written runs for the drafting model to read and no arms in enclaves without a remote; and the writer that puts a helping draft and its report on the template's branch as a pull request")
}

// A month of Dana's runs changes nothing of hers by itself, and the bench's search holds nothing of hers
// (user_himp_month_test.go).
func TestE2eUserHimp8(t *testing.T) {
	container := newUserParContainer(t)
	var public *userPublicNet
	args := &userParDeskArgs{Who: "dana", Models: himp8Models(t), Build: container, World: himpMarket(t, &public, "<p>"+himp8Asked+"</p>"),
		Device: func(settings *sidecar.SidecarSettings) { settings.Skill.StatusMinInterval = time.Second }}
	withUserParDesk(t, "HIMP-8", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		public.start(ctx, desk.world)
		defer public.close()
		public.awaitPolicy(ctx, desk.laptop.core)
		testHimp8(ctx, t, desk, container, public)
	})
}

// A memory note keeps its cue, its lesson and its evidence, and none is written without a checked repair
// (user_himp_memory_test.go).
func TestE2eUserHimp9(t *testing.T) {
	var public *userPublicNet
	args := &userParDeskArgs{Who: "dana", Models: userBot12Models()[:1], Team: true, World: himpMarket(t, &public, "")}
	withUserParDesk(t, "HIMP-9", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		public.start(ctx, desk.world)
		defer public.close()
		public.awaitPolicy(ctx, desk.laptop.core)
		testHimp9(ctx, t, desk, public)
	})
}

// A pack's skills load by their line, a pack keeps its always-on text small, and a broken one never runs
// (user_himp_pack_test.go).
func TestE2eUserHimp10(t *testing.T) { testHimp10(t) }

// Puts the market's price page, with more on it, on a public web beside the world.
func himpMarket(t *testing.T, public **userPublicNet, more string) func(settings *WorldSettings) {
	return func(settings *WorldSettings) {
		*public = newUserPublicNet(t, nil)
		(*public).addSite(userBot12Site, netip.MustParseAddr("203.0.113.62"), map[string]*computetest.FakeWebPage{
			userBot12Page: userTool2Page(`<!doctype html><html lang="en"><title>Prices</title><p>Apples cost 2.10 a kilo.</p>` + more + `</html>`),
		})
		(*public).configureWorld(settings)
	}
}
