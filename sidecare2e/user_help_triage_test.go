//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HELP-1 with the workspace's optional model (INTEGRATION.md): what a provider may read, by the notice each message
// was sent under.

package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Gives each of Sam's devices the network's next policy, whose notice, at version, names providers, as a release's
// fetch would.
func (self *help1Desk) renotice(t testing.TB, version uint32, providers ...string) {
	t.Helper()
	policy := self.release.NewPolicy(uint64(version))
	help1Policy(t, policy, help1Host, version, providers...)
	signed, err := self.release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.signed = signed
	for index, device := range self.policies {
		if taken, err := device.Store.Offer(signed.Document, signed.Signature); err != nil || taken == nil {
			t.Fatalf("device %d refuses the network's next policy: %v", index, err)
		}
	}
}

// HELP-1, with the workspace's optional model. The provider Sam was told of may read what was sent under the notice that
// names it, under those exact terms alone, and a person sends the answer. Then the policy names another provider: no
// message of anyone's leaves, one already waiting included, until Sam has read the new notice and accepted it, and what
// went under the old notice stays closed to the new provider.
func TestE2eUserHelp1Triage(t *testing.T) {
	const (
		nextProvider = "Second fixture provider"
		agentText    = "The export of the panel ends empty in the build too."
		heldText     = "I write this while support is away."
		nextText     = "The panel's export still ends empty."
		nextAgent    = "The export still ends empty in the build."
	)
	run := newSafeQualification(t, "HELP-1", "default", 1)
	t.Cleanup(func() { run.report(t) })
	withHelp1Desk(t, &help1DeskArgs{Name: "sam-triage", StepTimeout: 6 * time.Minute}, func(t testing.TB, ctx context.Context, desk *help1Desk) {
		privacy := watchSafePrivacy(t, desk.world, help1Token(), userHelpPersonText, agentText, heldText, nextText, nextAgent)
		phone, support := desk.phone.app, desk.support
		desk.accept(ctx, t, 1, help1Provider)
		builder := desk.agent(t, "builder")
		person := desk.arrived(ctx, t, help1Queued(t, userHelpPersonSend(t, phone, userHelpPersonText)))
		results := builder.work(ctx, t, "Tell support that the export ends empty.",
			safeUserTurn("the export ends empty", "t-first", "support_send", map[string]any{"text": agentText, "kind": "bug"}),
			safeDeskSay("t-first", "Support has it."))
		agent := desk.arrived(ctx, t, help1SentOf(t, builder.ran(t, results, "t-first").Text).queued(t))

		// the model reads under the terms the workspace authorized, and under no others
		terms := sidecartest.FakeSupportTriageTerms{
			Provider: help1Provider, Account: "support-fixture", Endpoint: "https://triage.provider.example/v1", Retention: "no retention", DisclosureVersion: 1,
		}
		unauthorized := func(entry string, terms sidecartest.FakeSupportTriageTerms) {
			t.Helper()
			if body, err := support.Triage(entry, terms); body != nil || !errors.Is(err, sidecartest.ErrFakeSupportTriageUnauthorized) {
				t.Fatalf("%s's model reads #%s: %v", terms.Provider, entry, err)
			}
		}
		unauthorized(person.Entry, terms)
		support.AuthorizeTriage(terms)
		nextTerms := terms
		nextTerms.Provider = nextProvider
		unauthorized(person.Entry, nextTerms)
		for _, message := range []*sidecartest.FakeSupportMessage{person, agent} {
			if body, err := support.Triage(message.Entry, terms); err != nil || body.Text != message.Body.Text {
				t.Fatalf("the authorized model reads #%s as %+v: %v", message.Entry, body, err)
			}
		}
		if _, err := desk.human.Reply(ctx, person.Entry, userHelpReply); err != nil {
			t.Fatal(err)
		}
		help1Await(ctx, t, "the answer on Sam's phone", func() (bool, error) {
			item := help1ItemOf(t, phone, person.Entry)
			return item != nil && slices.Equal(item.lines(), []string{"you: " + userHelpPersonText, "reply of support: " + userHelpReply}), nil
		})
		run.pass(t, desk.world, 0)

		// the policy names another provider while a message of Sam's waits
		session := desk.openMcp(ctx, t)
		support.Party().SetDown(true)
		held := help1Queued(t, userHelpPersonSend(t, phone, heldText))
		desk.renotice(t, 2, help1Provider, nextProvider)
		support.Party().SetDown(false)
		count := len(support.Messages())
		if answer := userHelpPersonSend(t, phone, nextText); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
			t.Fatalf("Sam's phone sent before he read the new notice: %+v", answer)
		}
		results = builder.work(ctx, t, "Tell support that the build's export is still empty.",
			safeUserTurn("the build's export is still empty", "t-stopped", "support_send", map[string]any{"text": nextAgent, "kind": "bug"}),
			safeDeskSay("t-stopped", "Sam has to read support's notice first."))
		if refused := results["t-stopped"]; refused == nil || !refused.Error || !strings.Contains(refused.Text, string(sidecar.SupportRefusalDisclosureRequired)) {
			t.Fatalf("the agent's message under the old notice came to %+v", refused)
		}
		help1McpRefused(ctx, t, session, nextText, sidecar.SupportRefusalDisclosureRequired)
		// the waiting one was written under the old notice, so no acceptance of the new one lets it go
		waits := func(when string) {
			t.Helper()
			help1Await(ctx, t, "the message written under the old notice to be held "+when, func() (bool, error) {
				if _, err := phone.Support().Resend(held); err != nil {
					return false, err
				}
				items, _ := help1Conversation(t, phone)
				for _, item := range items {
					for _, waiting := range item.Outbox {
						if waiting.ClientRef == held && waiting.Hold == sidecar.SupportHoldNewDraft && waiting.Text == heldText {
							return true, nil
						}
					}
				}
				return false, nil
			})
			if support.AttemptCount(held) != 0 {
				t.Fatalf("a message written under the old notice left %s", when)
			}
		}
		waits("before Sam read the new one")
		if len(support.Messages()) != count {
			t.Fatal("a message left between two notices")
		}

		desk.accept(ctx, t, 2, nextProvider)
		waits("once Sam accepted the new one")
		if err := phone.Support().Discard(held); err != nil {
			t.Fatalf("discard the old draft: %v", err)
		}
		next := desk.arrived(ctx, t, help1Queued(t, userHelpPersonSend(t, phone, nextText)))
		results = builder.work(ctx, t, "Now tell support about the build's export.",
			safeUserTurn("about the build's export", "t-next", "support_send", map[string]any{"text": nextAgent, "kind": "bug"}),
			safeDeskSay("t-next", "Support has it."))
		again := desk.arrived(ctx, t, help1SentOf(t, builder.ran(t, results, "t-next").Text).queued(t))
		if next.Body.Disclosure != 2 || again.Body.Disclosure != 2 || support.AttemptCount(held) != 0 || len(support.Messages()) != count+2 {
			t.Fatalf("under the new notice the workspace holds %d messages, Sam's under version %d and his agent's under %d",
				len(support.Messages()), next.Body.Disclosure, again.Body.Disclosure)
		}

		// the new provider reads what was sent under the notice that names it, and nothing from before
		nextTerms.DisclosureVersion = 2
		support.AuthorizeTriage(nextTerms)
		unauthorized(person.Entry, nextTerms)
		unauthorized(next.Entry, terms)
		if body, err := support.Triage(next.Entry, nextTerms); err != nil || body.Text != nextText {
			t.Fatalf("the new provider's model reads #%s as %+v: %v", next.Entry, body, err)
		}
		support.WithdrawTriage(nextTerms)
		unauthorized(again.Entry, nextTerms)
		reads := []string{}
		for _, read := range support.TriageReads() {
			reads = append(reads, read.Terms.Provider+" "+read.Entry)
		}
		if want := []string{help1Provider + " " + person.Entry, help1Provider + " " + agent.Entry, nextProvider + " " + next.Entry}; !slices.Equal(reads, want) {
			t.Fatalf("models read %q, not %q", reads, want)
		}
		if _, errs := support.wakes(); len(errs) != 0 {
			t.Fatalf("the push refused %v", errs)
		}
		if err := support.Party().Check(); err != nil {
			t.Fatal(err)
		}
		privacy.check(t)
	})
}
