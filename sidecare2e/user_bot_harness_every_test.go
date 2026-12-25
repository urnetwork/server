//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-6 (INTEGRATION.md) over all six harnesses, as sessions recorded at the hook and the relay.
// user_bot_harness_run_test.go has the journey with harness processes.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const userBot6WhileBusy = "while all six sessions are busy"

// The six harnesses Dana has open, each at the release its hook path is pinned
// to and on the model of her plan with that vendor.
var userBot6Harnesses = []*userPar12Harness{
	{binary: "claude", client: "claude-code", version: "2.1.334", project: "website", model: "claude-opus-5-5"},
	{binary: "codex", client: "codex-mcp-client", version: "0.172.0", project: "api", model: "gpt-5.5-codex"},
	{binary: "grok", client: "grok-shell-recorded", version: "1.0.97", project: "tools", model: "grok-4.5"},
	{binary: "agy", client: "antigravity-client", version: "1.5.24", project: "app", model: "gemini-3.5-pro"},
	{binary: "gemini", client: "gemini-cli-mcp-client", version: "0.71.1", project: "docs", model: "gemini-3.5-pro"},
	{binary: "copilot", client: "copilot-cli", version: "1.0.118", project: "atlas", model: "claude-opus-5-5"},
}

// The names the harnesses go by beside their models.
var userBot6HarnessNames = map[string]string{"claude": "Claude Code", "codex": "Codex", "grok": "Grok Build", "agy": "Antigravity",
	"gemini": "Gemini CLI", "copilot": "GitHub Copilot CLI"}

// Dana names a model, and whichever of the six harnesses she has open offers
// it: one runs the task, two ask her to pick, and each session takes only its
// own, as its own turn. TestE2eUserBot6 has the rest of the journey with
// harness processes. `ur install` sets three of the six up in no release yet,
// so these sessions are recorded at the hook and the relay, on the device's own
// host, queue, record and signed runs.
func TestE2eUserBot6EveryHarness(t *testing.T) {
	schedule := readUserBotSchedule(t, "BOT-6", []string{"recorded-harnesses"}, []string{userBot6WhileBusy})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-6", nil)
	closing.leaveOut("the case gives each session one task, and reads in each session's record that it started that one alone", sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
	closing.leaveOut("each session's own plan pays for its task", sidecartest.CaseCheckMoney)
	withUserPar12Harnesses(t, "dana-bot-6-every", &directComputeExtension{}, userBot6Harnesses, func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		phone := &userFlPhone{app: desk.app, cli: desk.cli}
		sessions, closers, names := map[string]*userPar12Session{}, []func(){}, []string{}
		for index, harness := range userBot6Harnesses {
			session, closeSession := desk.open(ctx, t, 73+index, harness)
			sessions[harness.binary], closers, names = session, append(closers, closeSession), append(names, session.name)
		}
		offers := map[string]userFlOffer{}
		for _, offer := range phone.awaitOffers(t, ctx, names...) {
			offers[strings.TrimPrefix(offer.Session, "recorded-")] = offer
		}
		listed := desk.cli.converse(ctx, nil, "models", "--harness")
		if listed.err != nil {
			t.Fatalf("ur models --harness: %v\n%s", listed.err, listed.output)
		}
		showUserBotOutput(closing, "phone", "terminal", listed.output, "Claude Code", "website")
		for _, harness := range userBot6Harnesses {
			offer := offers[harness.binary]
			if offer.Harness != userBot6HarnessNames[harness.binary] || offer.Project != harness.project || offer.Name != sessions[harness.binary].model || !offer.Disclosure.Acknowledged {
				t.Fatalf("%s's session is offered as %+v", harness.binary, offer)
			}
			if !slices.ContainsFunc(strings.Split(listed.output, "\n"), func(line string) bool {
				return strings.Contains(line, userBot6HarnessNames[harness.binary]) && strings.Contains(line, harness.project)
			}) {
				t.Fatalf("ur models --harness does not list %s in %s:\n%s", userBot6HarnessNames[harness.binary], harness.project, listed.output)
			}
		}

		// a model two harnesses offer is hers to place, however she says its name
		for said, binaries := range map[string][]string{"opus 5.5": {"claude", "copilot"}, "gemini 3.5 pro": {"agy", "gemini"}} {
			raw, err := phone.app.HarnessRuns().Start(string(userProgramJson(t, map[string]any{"model": said, "task": "Name the slow pages."})))
			if err != nil {
				t.Fatalf("send a task to %s: %v", said, err)
			}
			answer := struct {
				Run     string   `json:"run"`
				Matches []string `json:"matches"`
			}{}
			if err := json.Unmarshal([]byte(raw), &answer); err != nil {
				t.Fatalf("read the app's answer %s: %v", raw, err)
			}
			want := []string{}
			for _, binary := range binaries {
				want = append(want, offers[binary].Id)
			}
			slices.Sort(want)
			slices.Sort(answer.Matches)
			if answer.Run != "" || !slices.Equal(answer.Matches, want) {
				t.Fatalf("a task for %s opened %q and offered %v, want %v", said, answer.Run, answer.Matches, want)
			}
		}

		// every session is in a turn of its own, so each task waits behind it
		runs, tasks := map[string]string{}, map[string]string{}
		for _, harness := range userBot6Harnesses {
			binary := harness.binary
			tasks[binary] = "Fix the flaky test of " + harness.project + "."
			request := map[string]any{"offer": offers[binary].Id, "task": tasks[binary], "when_busy": "queue"}
			if binary == "codex" || binary == "grok" {
				// one harness offers these, so their names are enough
				delete(request, "offer")
				request["model"] = strings.ReplaceAll(harness.model, "-", " ")
			}
			runs[binary] = desk.phone.start(ctx, t, request)
			if card := desk.phone.awaitQueued(ctx, t, sessions[binary], runs[binary], 1, userPar12Waits); card.Harness != userBot6HarnessNames[binary] || card.Project != harness.project {
				t.Fatalf("the task for %s waits as %+v", binary, card)
			}
		}
		schedule.at(ctx, t, desk.world, userBot6WhileBusy, func(ctx context.Context) (string, error) {
			listing, err := desk.sender.Sidecar().EvsClient().Repo(desk.vaultId).List(ctx, &sidecar.EvsReadArgs{Path: "offers", Fresh: true})
			if err != nil {
				return "", err
			}
			files := []string{}
			for _, entry := range listing.Entries {
				files = append(files, string(entry.Name))
			}
			return strings.Join(files, " "), nil
		})
		for binary, session := range sessions {
			if started := session.started(); len(started) != 0 {
				t.Fatalf("the busy %s session started %v", binary, started)
			}
		}

		for _, harness := range userBot6Harnesses {
			binary := harness.binary
			session, answer := sessions[binary], "Fixed by "+userBot6HarnessNames[binary]+"."
			session.work(ctx, t, runs[binary], tasks[binary], answer)
			if card := desk.phone.await(ctx, t, session, runs[binary], "the task's result", userPar12Over); card.State != "finished" || card.Result != answer {
				t.Fatalf("%s's finished task reads %+v, want %q", binary, card, answer)
			}
			session.rest(ctx, t)
		}
		// each session's record names the one task it took, and whose it was
		for binary, session := range sessions {
			if started := session.started(); !slices.Equal(started, []string{runs[binary]}) {
				t.Fatalf("the record of the %s session names the runs %v, want %s alone", binary, started, runs[binary])
			}
			if origin := session.recorded[0]; origin.SidecarId != desk.sender.Sidecar().Identity().SidecarId || origin.MemberId != desk.sender.MemberId || origin.Agent != "" || origin.Tainted {
				t.Fatalf("the record of the %s session gives its task the origin %+v", binary, origin)
			}
		}

		answers := []string{}
		for _, harness := range userBot6Harnesses {
			answer := "Fixed by " + userBot6HarnessNames[harness.binary] + "."
			answers = append(answers, answer)
			closing.Plant(closing.currentCapture(), "a task's answer", answer)
		}
		userAttach8Shows(t, desk, closing, "the finished tasks", answers...)
		for _, closeSession := range closers {
			closeSession()
		}
		phone.awaitOffers(t, ctx)
		schedule.finish(t)
		closing.finish(ctx, t)
	})
}
