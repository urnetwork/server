//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-7: what a TEE provider's disclosure says of the provider and of the external audit still pending, on both of the
// person's devices, and that it never asks. The production pipeline makes each version.
//
// chutes plays the stand-in provider, since it is the one TEE seller the broker buys from, so its text is also the
// case's Also. The policy names a second seller beside it, whose text carries the same line and loses it with it.
package sidecare2e

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How the line starts that names the provider itself among what could be exposed.
const userTeepProviderLine = "Chutes itself."

// Every question the app was asked to put to the person so far.
func (self *userTeePerson) questions() []*sidecar.HarnessUiRequest {
	self.events.stateLock.Lock()
	defer self.events.stateLock.Unlock()
	requests := []*sidecar.HarnessUiRequest{}
	for _, events := range self.events.agents {
		for _, event := range events {
			if request := event.UiRequest(); request != nil {
				requests = append(requests, request)
			}
		}
	}
	return requests
}

// See INTEGRATION.md, TEEP-7.
func runUserTeep7(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	args := userTeepRotaArgs(t, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second},
		answer, "Checked.", "The hours are right.", "At nine.", "Until nine.")
	runUserTeeCaseOf(t, "TEEP-7", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		pending := userTeePublishedText(t, userTeeDisclosure)
		if !slices.Contains(pending.Exposed, sidecar.ComputePolicyExternalAuditLine) {
			t.Fatal("the published text does not say that the external audit is pending")
		}
		ptest := world.addBeside(pending)
		rota := newUserTeepRota(world)
		dana := world.addPerson(ctx, "user-teep-7-dana")
		phone := net6SdkApp(t, ctx, dana.network.Clients[1].Sidecar(), sidecar.DaemonComputeDisclosureMethods(nil))
		shown := &userTeepShown{world: world, dana: dana, apps: map[string]*sdk.Sidecar{"the laptop": dana.app, "the phone": phone}}

		// Step 1: the summary on the model's row, the whole text behind it, and no question before the first message.
		texts := map[string]*sidecar.ComputePolicyDisclosureText{userTeeDisclosure: pending, userTeepOtherDisclosure: userTeepNamed(pending, userTeepOtherName)}
		shown.require(ctx, 1, 0, texts)
		agent := dana.newAgent("harbor-notes", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		shown.requireTerminal(ctx, agent, pending.Summary)
		for name, app := range shown.apps {
			if err := app.OpenDisclosure(userTeeDisclosure); err != nil {
				t.Fatalf("open the text on %s: %v", name, err)
			}
		}
		world.reached("the first text")

		// Step 2: neither a child agent nor another harness's call waits for an acknowledgment.
		checkUserTeepUnasked(ctx, world, dana, agent)
		world.cutAt(ctx, 0, 2, dana)

		// A change of words alone is a revision, which marks nothing. The pipeline takes neither that for a change of
		// facts nor a fact for a change of words.
		reworded := userTeepText(t, pending, userTeepProviderLine, "Chutes itself, whose code inside the TEE the check does not cover.")
		words := func(text *sidecar.ComputePolicyDisclosureText, version uint32, revision uint32) *sidecar.ComputePolicyChangeSet {
			return &sidecar.ComputePolicyChangeSet{Disclosures: []*sidecar.ComputePolicyDisclosureChange{{
				Change: sidecar.ComputePolicyDisclosureWords, Disclosure: &sidecar.ComputePolicyDisclosure{
					Id: userTeeDisclosure, Version: version, Revision: revision, GraceDays: world.verified.Load().Disclosure(userTeeDisclosure).GraceDays,
					Locales: []*sidecar.ComputePolicyDisclosureText{text},
				},
			}}}
		}
		rota.requireRefused(words(reworded, 2, 0), "a version rises only when a fact changes")
		passed := userTeepText(t, pending, sidecar.ComputePolicyExternalAuditLine)
		rota.requireRefused(words(passed, 1, 1), "the audit's state is a fact, so a new version")
		rota.publish(ctx, words(reworded, 1, 1), dana)
		texts[userTeeDisclosure] = reworded
		shown.require(ctx, 1, 1, map[string]*sidecar.ComputePolicyDisclosureText{userTeeDisclosure: reworded})
		shown.requireChanged(ctx, false, false, userTeeDisclosure)

		// Step 3, and the Also: the audit passes. Until it has, no release leaves the line out; from then on none carries
		// it, for either provider, and the direct one's text, which waited for the same audit, drops its own line.
		direct := userTeepText(t, world.verified.Load().Disclosure(directFixtureDisclosure).English(), sidecar.ComputePolicyDirectAuditLine)
		both := func(text *sidecar.ComputePolicyDisclosureText) *sidecar.ComputePolicyChangeSet {
			return &sidecar.ComputePolicyChangeSet{Disclosures: []*sidecar.ComputePolicyDisclosureChange{
				rota.fact(userTeeDisclosure, text), rota.fact(userTeepOtherDisclosure, userTeepNamed(text, userTeepOtherName)),
				rota.fact(directFixtureDisclosure, direct),
			}}
		}
		rota.requireRefused(both(passed), "does not say the external audit is pending")
		rota.auditPassed = true
		rota.requireRefused(&sidecar.ComputePolicyChangeSet{Disclosures: both(passed).Disclosures[:1]}, "inference:"+userTeepOther)
		rota.publish(ctx, both(passed), dana)
		texts = map[string]*sidecar.ComputePolicyDisclosureText{userTeeDisclosure: passed, userTeepOtherDisclosure: userTeepNamed(passed, userTeepOtherName)}
		shown.require(ctx, 2, 0, texts)
		shown.requireChanged(ctx, true, true, userTeeDisclosure, userTeepOtherDisclosure)
		// nothing asks while it is marked, and a use leaves the mark
		agent.requireServed(ctx, "And when does it close?", "At nine.", userTeeRegion)
		shown.requireChanged(ctx, true, true, userTeeDisclosure)
		if err := dana.app.OpenDisclosure(userTeeDisclosure); err != nil {
			t.Fatal(err)
		}
		shown.requireChanged(ctx, false, true, userTeeDisclosure)
		if err := phone.OpenDisclosure(userTeeDisclosure); err != nil {
			t.Fatal(err)
		}
		shown.requireChanged(ctx, false, false, userTeeDisclosure)
		shown.requireChanged(ctx, true, true, userTeepOtherDisclosure)
		world.reached("the audit's version")
		world.cutAt(ctx, 1, 2, dana)

		// Step 4: the evidence covers the serving code too. The label is a fact the text states, so it moves with a new
		// version or not at all.
		measured := *world.verified.Load().Provider(userTeeSlug)
		measured.Label = sidecar.ComputeLabelA1
		covered := userTeepText(t, passed, userTeepProviderLine)
		covered.Summary = "In a TEE on a machine a miner you don't know holds, somewhere Chutes doesn't say. The check covers all the code that reads your conversation."
		changes := &sidecar.ComputePolicyChangeSet{Providers: []*sidecar.ComputePolicyProvider{&measured}}
		rota.requireRefused(changes, "label moved from AP to A1")
		row := rota.record(ctx, &computeservice.ComputeProviderGateResult{
			Gate: computeservice.ComputeProviderGateAny, Passed: true, Evidence: "a synthetic check of the serving code's measurements",
		})
		if row.Status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("the gate's new pass left %+v", row)
		}
		changes.Disclosures = []*sidecar.ComputePolicyDisclosureChange{rota.fact(userTeeDisclosure, covered)}
		rota.publish(ctx, changes, dana)
		world.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				if model.GetProvider() == userTeeSlug {
					model.Label, model.ServingCodeUnmeasured = string(sidecar.ComputeLabelA1), false
				}
			}
		})
		shown.require(ctx, 3, 0, map[string]*sidecar.ComputePolicyDisclosureText{userTeeDisclosure: covered})
		shown.requireChanged(ctx, true, true, userTeeDisclosure)
		dana.awaitEntry(ctx, userTeeModel, "at A1", func(entry *sidecar.InferModelsEntry) bool {
			return entry != nil && entry.Label == sidecar.ComputeLabelA1 && entry.DisclosureLine == covered.Summary
		})
		world.script("Until nine.")
		turn := agent.prompt(ctx, "Until when tonight?")
		if turn.failure != "" || turn.answer != "Until nine." || len(turn.attestations) != 1 || turn.attestations[0].GetLabel() != string(sidecar.ComputeLabelA1) {
			t.Fatalf("the message at A1 was answered %q, %q with %v", turn.answer, turn.failure, turn.attestations)
		}
		shown.requireTerminal(ctx, agent, covered.Summary)

		for _, question := range dana.questions() {
			t.Errorf("the app asked %s %q (%s)", question.Method, question.Title, question.DisclosureId)
		}
		world.requireUntaken(ptest)
		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-7 prompt": "Juniper canary", "TEEP-7 answer": "Maple canary"})
	})
}

// Where one person meets the disclosures: her app on each device, and ur.
type userTeepShown struct {
	world *userTeeWorld
	dana  *userTeePerson
	apps  map[string]*sdk.Sidecar
}

// What each surface lists, by where.
func (self *userTeepShown) views(ctx context.Context) map[string]map[string]*sidecar.ComputeDisclosureView {
	self.world.t.Helper()
	surfaces := map[string]map[string]*sidecar.ComputeDisclosureView{
		"ur": userTeepNotices(self.world.t, self.dana.ur(ctx, "disclosures", "--json"), nil),
	}
	for name, app := range self.apps {
		encoded, err := app.Disclosures()
		surfaces[name] = userTeepNotices(self.world.t, encoded, err)
	}
	return surfaces
}

// Every surface shows exactly the texts the newest signed policy carries, at version and revision, asking nothing, and
// each model's row its provider's summary.
func (self *userTeepShown) require(ctx context.Context, version uint32, revision uint32, texts map[string]*sidecar.ComputePolicyDisclosureText) {
	t := self.world.t
	t.Helper()
	for name, views := range self.views(ctx) {
		for id, text := range texts {
			view := views[id]
			if view == nil || view.Version != version || view.Revision != revision || view.Asks || view.AsksText != "asks nothing" || !view.Covered {
				t.Fatalf("%s shows %+v, wanted %s at version %d revision %d asking nothing", name, view, id, version, revision)
			}
			if view.Summary != text.Summary || !slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) {
				t.Fatalf("%s shows a text of %s that is not the policy's: %q %q %q", name, id, view.Summary, view.Exposed, view.Private)
			}
		}
	}
	listing := self.dana.listing()
	for id, text := range texts {
		_, slug, _ := strings.Cut(id, ":")
		entry := userTeepEntry(listing, slug+"-"+userTeeModelPart+"-off")
		if entry == nil || entry.DisclosureId != id || entry.DisclosureLine != text.Summary {
			t.Fatalf("the model's row does not carry %s's summary: %+v", id, entry)
		}
	}
}

// Whether ids are marked changed on the laptop, which ur shares, and on the phone.
func (self *userTeepShown) requireChanged(ctx context.Context, laptop bool, phone bool, ids ...string) {
	t := self.world.t
	t.Helper()
	views := self.views(ctx)
	for _, id := range ids {
		for name, want := range map[string]bool{"the laptop": laptop, "ur": laptop, "the phone": phone} {
			if views[name][id].Changed != want {
				t.Fatalf("%s marks %s changed %t, wanted %t", name, id, views[name][id].Changed, want)
			}
		}
	}
	listed := ""
	for line := range strings.Lines(self.dana.ur(ctx, "disclosures")) {
		if strings.HasPrefix(line, ids[0]+"  ") {
			listed = strings.TrimSpace(line)
		}
	}
	if listed == "" || strings.HasSuffix(listed, "  changed") != laptop {
		t.Fatalf("ur disclosures lists %q, wanted it marked changed %t", listed, laptop)
	}
}

// The terminal's badge ends with summary.
func (self *userTeepShown) requireTerminal(ctx context.Context, agent *userTeeAgent, summary string) {
	self.world.t.Helper()
	self.world.script("Noted.")
	output := agent.terminal(ctx, "Note that.")
	if !strings.Contains(output, "Noted.") || !strings.Contains(output, "── "+userTeeModel+" · ") || !strings.Contains(output, " · "+summary) {
		self.world.t.Fatalf("the terminal's badge does not end with the disclosure's summary %q:\n%s", summary, output)
	}
}

// Step 2: agent launches a child, and the person's Codex calls the gateway. Both are answered, and nothing asked.
func checkUserTeepUnasked(ctx context.Context, world *userTeeWorld, dana *userTeePerson, agent *userTeeAgent) {
	t := world.t
	t.Helper()
	harness, err := dana.running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	dana.turnReviewsOff()
	world.scriptPlan("The hours are checked")
	world.scriptTool(sidecar.HarnessToolAgentLaunch, map[string]any{"name": "hours-check", "model": userTeeModel, "instructions": "Check the hours again.", "hedge": "off"})
	// The child's answer waits until its parent settled, so it always wakes the parent for one call more.
	const ask = "Have the hours checked."
	settled := make(chan struct{})
	for range 2 {
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "Checked.", OnOpen: func(body []byte) {
			if !strings.Contains(string(body), ask) {
				select {
				case <-settled:
				case <-ctx.Done():
				}
			}
		}})
	}
	world.script("The hours are right.")
	after := agent.send(ask)
	launched := agent.await(ctx, after)
	close(settled)
	children := slices.DeleteFunc(harness.Agents(), func(child sidecar.HarnessAgent) bool { return child.Name() != "hours-check" })
	if launched.failure != "" || len(children) != 1 {
		t.Fatalf("the agent launched %d children: %q, its tools answered %q", len(children), launched.failure, launched.toolAnswers())
	}
	child := &userTeeAgent{person: dana, id: children[0].Id().String(), runId: children[0].Run().Id(), agent: children[0]}
	if checked := child.await(ctx, 0); checked.failure != "" || checked.answer != "Checked." || len(checked.attestations) != 1 {
		t.Fatalf("the child was answered %q, %q", checked.answer, checked.failure)
	}
	if woken := agent.await(ctx, after+len(launched.events)); woken.answer != "The hours are right." {
		t.Fatalf("the parent was answered %q, %q", woken.answer, woken.failure)
	}

	gateway := dana.openGateway(ctx)
	defer gateway.close()
	token, exit := gateway.codex(ctx)
	defer exit()
	world.script("From the gateway.")
	if status, answer, err := gateway.call(ctx, token, "Answer the question.", ""); err != nil || status != http.StatusOK || !strings.Contains(answer, "From the gateway.") {
		t.Fatalf("the gateway answered %d %s, %v", status, answer, err)
	}
	if questions := dana.questions(); len(questions) != 0 {
		t.Fatalf("the app was asked %s %q", questions[0].Method, questions[0].Title)
	}
}
