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

// The eval suite drafts an edit of a rule from a quarter of the history, measures it on the rest, and its pull request
// waits for Dana's tap (user_himp_drafts_test.go).
func TestE2eUserHimp7(t *testing.T) { testHimp7(t) }

// A month of Dana's runs changes nothing of hers by itself, and the bench's search holds nothing of hers
// (user_himp_month_test.go).
func TestE2eUserHimp8(t *testing.T) {
	closing := newUserParDeskClose(t, "HIMP-8", "default", &userParDeskReads{
		Once:   "the models' script holds each turn to one request, and the case counts the month's requests, the memory's entries by their runs and the versions of Dana's files (testHimp8)",
		Money:  himpNoCharge,
		Record: "the case reads each entry's runs back from the record, and Dana's settings by the push that wrote them (checkEvidence, testHimp8)",
		Screen: "the case compares the memory and the instructions in Settings on the laptop and on the phone with what each run left (testHimp8)",
	})
	container := newUserParContainer(t)
	var public *userPublicNet
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: himp8Models(t), Build: container, World: himpMarket(t, &public, "<p>"+himp8Asked+"</p>"),
		Device: func(settings *sidecar.SidecarSettings) { settings.Skill.StatusMinInterval = time.Second }}
	withUserParDesk(t, "HIMP-8", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		public.start(ctx, desk.world)
		defer public.close()
		public.expectWindowEnds(closing.caseClose, userBot12Windows)
		public.awaitPolicy(ctx, desk.laptop.core)
		testHimp8(ctx, t, desk, container, public)
	})
}

// A memory note keeps its cue, its lesson and its evidence, and none is written without a checked repair
// (user_himp_memory_test.go).
func TestE2eUserHimp9(t *testing.T) {
	closing := newUserParDeskClose(t, "HIMP-9", "default", &userParDeskReads{
		Once:   "the models' script holds each turn to one request, and a turn left over fails the desk; the case counts the memory's entries by their kinds and runs (testHimp9)",
		Money:  himpNoCharge,
		Record: "the case reads a note's evidence back from the signed runs it names (checkEvidence)",
		Screen: "each step compares the memory in Settings on the laptop and on the phone with what the run left",
	})
	var public *userPublicNet
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: userBot12Models()[:1], Team: true, World: himpMarket(t, &public, "")}
	withUserParDesk(t, "HIMP-9", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		public.start(ctx, desk.world)
		defer public.close()
		public.expectWindowEnds(closing.caseClose, userBot12Windows)
		public.awaitPolicy(ctx, desk.laptop.core)
		testHimp9(ctx, t, desk, public)
	})
}

// A pack's skills load by their line, a pack keeps its always-on text small, and a broken one never runs
// (user_himp_pack_test.go).
func TestE2eUserHimp10(t *testing.T) { testHimp10(t) }

// Why a case at Dana's desk has no money to read.
const himpNoCharge = "the models run on Dana's own machines and the world has no broker, so nothing can be charged"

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
