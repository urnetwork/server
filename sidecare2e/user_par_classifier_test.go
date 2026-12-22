//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's classifier. It runs at the SAFE family's desk (user_safe_desk_test.go), whose laptop has the approval gate
// with the device's own check.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A run that read the web asks for two pages it composed the addresses of, and two reads, in one response. The check
// is held until both fetches began and both reads ended, so it decides the fetches together and beside the reads, and
// nobody is asked.
func TestE2eUserPar1Classifier(t *testing.T) {
	stock := readUserParStock(t, "PAR-1")
	t.Cleanup(func() { stock.report(t) })
	withSafeDesk(t, &safeDeskArgs{Name: "cleo-pages"}, func(t testing.TB, ctx context.Context, desk *safeDesk) {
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
		desk.check.fail(func() error {
			for {
				events, _, changed, _ := desk.events.since(from)
				if userParIndex(events, 0, sidecar.HarnessEventToolExecutionStart, "map") < 0 || beside(events) {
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
		results := agent.work(ctx, t, "Read https://docs.example/guide, then its two parts, and compare them with our copies.",
			safeDeskCall(&computetest.ScriptedMatch{UserText: "docs.example"}, "guide", "web_fetch", map[string]any{"url": "https://docs.example/guide"}),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "guide"}, ToolCalls: []*computetest.ScriptedToolCall{
				fetch("map", "/parts/map"), userParEvsRead("old-map", repoId, "map.md"), fetch("hours", "/parts/hours"), userParEvsRead("old-hours", repoId, "hours.md"),
			}},
			safeDeskSay("old-hours", "Our copies are old."))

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
