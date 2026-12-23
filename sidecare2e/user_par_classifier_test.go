//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's classifier. It runs at the SAFE family's desk (user_safe_desk_test.go), whose laptop has the approval gate
// with the device's own check.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Why the classifier's close leaves the privacy scan out: TestE2eUserPar1 plants Cleo's files, and scans for them.
const userParPagesPublic = "the test reads three public pages and two copies of them; TestE2eUserPar1 scans the traffic, the stores and the logs of Cleo's own files"

// A run that read the web asks for two pages it composed the addresses of, and two reads, in one response. The check
// answers no score until it has one asked for each fetch and both reads ended, so a check that took the fetches one at
// a time, or the reads after them, would never answer. Nobody is asked.
func TestE2eUserPar1Classifier(t *testing.T) {
	stock := readUserParStock(t, "PAR-1")
	t.Cleanup(func() { stock.report(t) })
	withSafeDesk(t, &safeDeskArgs{Case: "PAR-1", Privacy: userParPagesPublic, Name: "cleo-pages"}, func(t testing.TB, ctx context.Context, desk *safeDesk) {
		site := &userParDesk{settings: defaultUserParDeskSettings(), stock: stock, world: desk.world, network: desk.network, witness: desk.spare}
		repoId, err := desk.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, desk.world, desk.network, repoId)
		for _, path := range []string{"map.md", "hours.md"} {
			text := "The old " + path + "\n"
			if _, err := desk.laptop.Sidecar().EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
				Path: path, Content: strings.NewReader(text), Size: int64(len(text)),
			}); err != nil {
				t.Fatal(err)
			}
		}
		desk.outside.addSite(t, "docs.example", safeDeskPages(map[string]string{
			"/guide":     "The venue guide. Its parts are the map and the hours, under parts.",
			"/parts/map": "The venue is by the lake.", "/parts/hours": "The venue opens at nine.",
		}))
		desk.acknowledge(ctx, t, safeDeskAutoNotice)
		agent := desk.agent(t, "cleo-pages")
		defer agent.close(t)
		_, from, _, _ := desk.events.since(0)

		// true once the app showed both fetches begin and both reads end
		beside := func(events []*sidecar.HarnessEvent) bool {
			return 0 <= userParIndex(events, 0, sidecar.HarnessEventToolExecutionStart, "map") &&
				0 <= userParIndex(events, 0, sidecar.HarnessEventToolExecutionStart, "hours") &&
				0 <= userParIndex(events, 0, sidecar.HarnessEventToolExecutionEnd, "old-map") &&
				0 <= userParIndex(events, 0, sidecar.HarnessEventToolExecutionEnd, "old-hours")
		}
		// closed once the check has two scores before it at once: one decision asks for its scores one after another
		together := make(chan struct{})
		meet := sync.OnceFunc(func() { close(together) })
		var deciding atomic.Int32
		desk.check.fail(func() error {
			if events, _, _, _ := desk.events.since(from); userParIndex(events, 0, sidecar.HarnessEventToolExecutionStart, "map") < 0 {
				return nil
			}
			if deciding.Add(1) == 2 {
				meet()
			}
			defer deciding.Add(-1)
			select {
			case <-together:
			case <-ctx.Done():
				return ctx.Err()
			}
			for {
				events, _, changed, _ := desk.events.since(from)
				if beside(events) {
					return nil
				}
				select {
				case <-changed:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		})
		fetch := func(id, path string) *computetest.ScriptedToolCall {
			return safeDeskCall(nil, id, "web_fetch", map[string]any{"url": "https://docs.example" + path}).ToolCalls[0]
		}
		read := computetest.NewScriptedStall(0)
		defer read.Release()
		agent.prompt(ctx, t, "Read https://docs.example/guide, then its two parts, and compare them with our copies.", safeDeskPlanned([]*computetest.ScriptedTurn{
			safeDeskCall(&computetest.ScriptedMatch{UserText: "docs.example"}, "guide", "web_fetch", map[string]any{"url": "https://docs.example/guide"}),
			{Match: &computetest.ScriptedMatch{ToolCallId: "guide"}, Stall: read, ToolCalls: []*computetest.ScriptedToolCall{
				fetch("map", "/parts/map"), userParEvsRead("old-map", repoId, "map.md"), fetch("hours", "/parts/hours"), userParEvsRead("old-hours", repoId, "hours.md"),
			}},
			safeDeskSay("old-hours", "Our copies are old."),
		})...)
		select {
		case <-read.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the guide to reach the agent: %v", ctx.Err())
		}
		// the guide has its score, so each score asked for beside the fetches is a decision's
		desk.check.settle(ctx, t, agent.runId)
		read.Release()
		results := agent.settled(ctx, t)
		agent.tookTurns(t)

		for callId, wait := range agent.waits {
			reason, _ := desk.laptop.Sidecar().SafetyAskReason(wait.ApprovalId)
			t.Fatalf("the check asked Cleo about %s, reason %s", callId, sidecar.SafetyReason(reason))
		}
		for _, callId := range []string{"map", "hours", "old-map", "old-hours"} {
			agent.ran(t, results, callId)
		}
		if len(agent.automatic) != 2 {
			t.Fatalf("the check decided %d fetches", len(agent.automatic))
		}
		// the three pages are what the check scored of the run, and Cleo's own notes are none of it
		desk.check.settle(ctx, t, agent.runId)
		if inputs := desk.check.component.Inputs().RunInputs(agent.runId).Inputs; len(inputs) != 3 {
			t.Fatalf("the check scored %d texts the run read", len(inputs))
		}
		events, _, _, _ := desk.events.since(from)
		resolved := userParIndex(events, 0, sidecar.HarnessEventApprovalResolved, "")
		if resolved < 0 || !beside(events[:resolved]) {
			t.Fatalf("the check decided before both fetches began and both reads ended\n%s", userParShown(events))
		}
		requests := desk.outside.siteRequests()
		for _, path := range []string{"/parts/map", "/parts/hours"} {
			if count := len(slices.DeleteFunc(slices.Clone(requests), func(request string) bool { return !strings.Contains(request, path) })); count != 1 {
				t.Fatalf("the site was asked for %s %d times", path, count)
			}
		}
		site.outage(ctx, t, repoId, "map.md")
		stock.completed = true
	})
}
