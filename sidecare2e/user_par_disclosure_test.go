//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's parked call with no approval of its own: a task for Cleo's coding harness, whose disclosure she has yet to
// acknowledge. Her second device hosts a recorded session of that harness and offers it, so the only part that is no
// product code is the harness's own process.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userParHarnessNotice = "harness:claude"

// Has a device trust a signed test release whose policy also names disclosures, as it would trust the build's own.
func userParRelease(t testing.TB, disclosures ...string) func(settings *sidecar.SidecarSettings) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "user-par", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	for _, id := range disclosures {
		policy.Disclosures = append(policy.Disclosures, release.Disclosure(id, 1, release.Start()))
	}
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	keys := []ssh.PublicKey{release.Keys().Release.PublicKey()}
	return func(settings *sidecar.SidecarSettings) {
		settings.Attest.FetchBaseUrls = nil
		settings.Attest.SetTestReleaseForTest(keys, false, signed.Document, signed.Signature)
	}
}

// Nobody acknowledges the harness's disclosure, so the task parked on it is never sent, and a day later the agent hears
// why.
func TestE2eUserPar1Disclosure(t *testing.T) {
	const model = "asking"
	closing := newUserParCaseClose(t, "PAR-1", "the case reads that no task was ever recorded for the other computer, and TestE2eUserPar1 a run's signed record",
		"each step reads the notice, what waits on it and what came of it in the app")
	// the recorded session answers over its hooks, as a live run that passed at a commit would
	sidecar.OpenAttachedReleaseForTest(t, strings.Repeat("5e", 20), sidecar.AttachedReleasePathForTest{Binary: "claude", Version: "2.1.334", Path: "hook"})
	args := &userParDeskArgs{Close: closing, Who: "cleo", Roomy: true, Calendar: true, Device: userParRelease(t, userParHarnessNotice),
		// Cleo's agents and her sessions make their repos in one minute here, over her plan's rate
		World: func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 600
			settings.ProSidecarLimits["config_bases_per_min"] = 600
		},
		Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-1", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		const path = "docs/setup.md"
		repoId := desk.repo(ctx, t, map[string]string{path: desk.canary("Setup: install the tools") + "\n"})
		host, inboxId, withdraw := desk.offerSession(ctx, t)
		defer withdraw()
		agent := desk.laptop.open(ctx, t, "cleo-asks", userParDeskModelName(model))

		const prompt, answer = "Have my session on the other computer check the site.", "The task was never sent: nobody read the notice."
		desk.private(prompt, answer)
		task, err := json.Marshal(map[string]string{
			"model": "harness/claude/claude-opus-5-5", "effort": "max", "task": desk.canary("Check the site's links"),
		})
		if err != nil {
			t.Fatal(err)
		}
		script := desk.planned(t,
			agent.prompted(prompt, &computetest.ScriptedToolCall{Id: "session", Name: "harness_run", Arguments: string(task)},
				userParEvsRead("setup", repoId, path)),
			agent.after("setup", &computetest.ScriptedTurn{Text: []string{"It waits on you to read the notice."}}))
		from := agent.prompt(t, prompt)
		parked, _ := agent.awaitParked(t, from, sidecar.HarnessEventCallParked, "session")
		events := agent.settled(t, from)
		call := userParCallOf(t, events, from, "session")
		if call.failed || parked.Row != "K-1" || parked.ToolName != "harness_run" || parked.ApprovalId != (sidecar.Id{}) ||
			!strings.Contains(parked.WaitingOn, userParHarnessNotice) || parked.Expires.Sub(parked.ParkedAt) != 24*time.Hour ||
			!strings.Contains(call.text, parked.Id.String()) || !strings.Contains(call.text, "This hasn't happened yet.") {
			t.Fatalf("the task parked as %+v and answered %q", parked, call.text)
		}
		userParResults(t, script.request(t, 1), "session", "setup")
		agent.feed.await(t, "the notice to be asked for", func(events []*sidecar.HarnessEvent) bool {
			for _, event := range events[from:] {
				if request := event.UiRequest(); request != nil && request.Method == sidecar.HarnessUiDisclosure && request.DisclosureId == userParHarnessNotice {
					return true
				}
			}
			return false
		})
		agent.awaitActivity(ctx, t, "the run to wait on Cleo for the notice", func(run *sidecar.HarnessRunActivity) bool {
			return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWaiting && run.Activity.NeedsYou == 1 &&
				len(run.Parked) == 1 && run.Parked[0].Id == parked.Id
		})
		desk.outage(ctx, t, repoId, path)

		agent.expireParked(ctx, t, parked, string(sidecar.InferErrorDisclosureRequired), "Did my session check the site?", answer)
		threads, err := host.Threads(ctx, inboxId)
		if err != nil || len(threads) != 0 {
			t.Fatalf("the other computer got %d tasks: %v", len(threads), err)
		}
	})
}

// Has the witness host a recorded session of the harness and offer it to the person's devices, and answers its agents
// client, the inbox a task for the session would come to, and what withdraws the session.
func (self *userParDesk) offerSession(ctx context.Context, t testing.TB) (*sidecar.AgentsClient, sidecar.Id, func()) {
	t.Helper()
	me, err := userBotAgentsClient(t, self.laptop.device).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, me.AgentsRepoId, me.InboxRepoId)
	host := userBotAgentsClient(t, self.witness)
	registration, err := host.Register(ctx, &sidecar.AgentRegisterArgs{Name: "floor-review", Harness: "claude", Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, registration.InboxRepoId)
	session, err := sidecar.NewRecordedFloorSessionForTest(self.laptop.core, self.witness.Sidecar(), registration)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Offer(ctx); err != nil {
		t.Fatalf("offer the session: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the laptop to list the session", func(ctx context.Context) (bool, error) {
		listing, err := self.laptop.core.InferModels(ctx, &sidecar.InferModelsFilter{Harness: true}, nil)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
			return entry.Provider == userParHarnessNotice && entry.Unavailable == ""
		}), nil
	})
	return host, registration.InboxRepoId, func() {
		if err := session.Close(ctx); err != nil {
			t.Errorf("withdraw the session: %v", err)
		}
	}
}
